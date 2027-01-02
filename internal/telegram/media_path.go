package telegram

import (
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync"

	"github.com/BackendStack21/odek/internal/danger"
)

// ResolveMediaPath validates and resolves an agent-supplied media path before
// it is uploaded to Telegram.
//
// Allowed base directories are:
//   - the current working directory,
//   - the odek media directory (~/.odek/media), and
//   - the system temporary directory.
//
// The input path is expanded to an absolute, cleaned path, any symlinks are
// resolved, and the final resolved path must be a regular file inside one of
// the allowed base directories. The final path component itself must not be a
// symlink.
//
// Additionally, paths inside well-known secret subtrees (for example ~/.ssh,
// ~/.aws, ~/.gnupg, ~/.odek trust anchors) and any file whose basename starts
// with ".env" are rejected even when the containing base directory is
// otherwise allowed. This prevents a prompt-injected agent from exfiltrating
// arbitrary files such as /home/user/.ssh/id_rsa via MEDIA:... or
// send_message(file=...), especially when the bot was launched from $HOME or /.
//
// For Telegram callers that know the originating chat, use
// ResolveMediaPathForChat instead. It scopes the ~/.odek/media directory to
// files whose names contain the chat-specific "_chat<chatID>_" tag, preventing
// one chat from requesting media downloaded for another chat.
func ResolveMediaPath(path string) (string, error) {
	return resolveMediaPath(path, 0)
}

// ResolveMediaPathForChat is like ResolveMediaPath but additionally binds files
// inside ~/.odek/media to the supplied chat ID. Files downloaded from Telegram
// are named with a "_chat<chatID>_" prefix (e.g. "doc_chat12345_report.pdf"),
// so a path inside ~/.odek/media is accepted only when its basename contains
// that prefix or it lives under ~/.odek/media/chat<chatID>/. This prevents a
// chat from re-disclosing documents or media that originated in another chat.
//
// A chatID of 0 disables the chat-scoped check and behaves like
// ResolveMediaPath. Real Telegram chat IDs are never zero, so callers should
// pass the actual chat ID whenever it is available.
func ResolveMediaPathForChat(path string, chatID int64) (string, error) {
	return resolveMediaPath(path, chatID)
}

// resolveMediaPath implements the shared validation for ResolveMediaPath and
// ResolveMediaPathForChat. When chatID != 0, paths inside the odek media
// directory must be scoped to that chat.
func resolveMediaPath(path string, chatID int64) (string, error) {
	if path == "" {
		return "", fmt.Errorf("media path is empty")
	}

	// Expand a leading ~ to the user's home directory.
	if strings.HasPrefix(path, "~") {
		home, err := os.UserHomeDir()
		if err != nil {
			return "", fmt.Errorf("media path: resolve home: %w", err)
		}
		path = filepath.Join(home, strings.TrimPrefix(path, "~"))
	}

	// Resolve to an absolute, cleaned path.
	abs, err := filepath.Abs(path)
	if err != nil {
		return "", fmt.Errorf("media path: resolve absolute: %w", err)
	}
	abs = filepath.Clean(abs)

	// The final component must not be a symlink and must be a regular file.
	// On Unix this is done with an atomic O_NOFOLLOW open + fstat to prevent
	// a TOCTOU race where a directory is swapped for a symlink between lstat
	// and the subsequent read.
	if err := verifyRegularFile(abs); err != nil {
		return "", err
	}

	// Resolve any symlinks in the path (but not the final component, which we
	// already verified is a regular file). Any symlink that escapes the
	// allowlist is caught by the containment check below.
	resolved, err := filepath.EvalSymlinks(abs)
	if err != nil {
		return "", fmt.Errorf("media path: resolve symlinks: %w", err)
	}
	resolved = filepath.Clean(resolved)

	allowed, mediaDir, err := mediaBaseDirs()
	if err != nil {
		return "", fmt.Errorf("media path: allowed dirs: %w", err)
	}

	for _, base := range allowed {
		if isPathInside(resolved, base) {
			if err := checkMediaPathSensitivity(resolved); err != nil {
				return "", err
			}
			// Enforce per-chat isolation inside the shared media directory.
			if chatID != 0 && mediaDir != "" && isPathInsideFold(resolved, mediaDir) {
				if err := checkChatMediaScope(resolved, mediaDir, chatID); err != nil {
					return "", err
				}
			}
			return resolved, nil
		}
	}

	return "", fmt.Errorf("media path outside allowed directories: %s", resolved)
}

// checkMediaPathSensitivity rejects well-known secret subtrees and .env* files
// that must never be uploaded as Telegram media, even when they sit inside an
// otherwise allowed base directory (e.g. CWD == $HOME).
func checkMediaPathSensitivity(resolved string) error {
	// Re-use the same path sensitivity model as the danger classifier. Anything
	// ranked at system_write or above (~/.ssh, ~/.aws, ~/.gnupg, /etc, ~/.odek
	// trust anchors, etc.) is treated as too sensitive for outbound media.
	cls := danger.ClassifyPath(resolved)
	if danger.Rank(cls) >= danger.Rank(danger.SystemWrite) {
		return fmt.Errorf("media path: rejected sensitive path (%s): %s", cls, resolved)
	}

	// Also reject .env* files anywhere in the tree — they routinely contain API
	// keys and secrets and may live inside an allowed project directory.
	base := danger.FoldPathCase(filepath.Base(resolved))
	if strings.HasPrefix(base, ".env") {
		return fmt.Errorf("media path: rejected .env file: %s", resolved)
	}

	if isCredentialFile(resolved) {
		return fmt.Errorf("media path: rejected credential file: %s", resolved)
	}

	// Share the credential model used for file reads: private keys, PEM/key
	// files, Terraform state, vault tokens, service-account JSON, ... Name-
	// based rules apply everywhere. Directory-name rules (a "secrets" folder)
	// apply only below the bot's working directory, and are skipped for
	// ordinary media files so project images and recordings in such folders
	// can still be sent.
	cwd, _ := os.Getwd()
	root := cwd
	if mediaExtensions[strings.ToLower(filepath.Ext(resolved))] || cwd == "" || !isPathInside(resolved, cwd) {
		root = filepath.Dir(resolved)
	}
	if danger.IsSensitiveReadPath(root, resolved) {
		return fmt.Errorf("media path: rejected credential file: %s", resolved)
	}

	return nil
}

// mediaExtensions are ordinary image, video and audio file types, which are
// never credential material by themselves.
var mediaExtensions = map[string]bool{
	".png": true, ".jpg": true, ".jpeg": true, ".gif": true, ".webp": true, ".bmp": true,
	".mp4": true, ".mov": true, ".webm": true, ".mkv": true,
	".mp3": true, ".ogg": true, ".oga": true, ".opus": true, ".wav": true, ".m4a": true,
}

// credentialBasenames are well-known credential files identified by name alone.
var credentialBasenames = map[string]bool{
	".netrc":           true,
	"_netrc":           true,
	".git-credentials": true,
	".npmrc":           true,
	".pypirc":          true,
	".pgpass":          true,
	".boto":            true,
	".s3cfg":           true,
}

// credentialPathSuffixes are credential files identified by their trailing
// path components (matched case-insensitively on whole components).
var credentialPathSuffixes = [][]string{
	{".docker", "config.json"},
	{".kube", "config"},
	{".config", "gcloud", "application_default_credentials.json"},
	{".config", "gcloud", "credentials.db"},
	{".config", "gcloud", "access_tokens.db"},
	{".config", "gh", "hosts.yml"},
	{".azure", "accessTokens.json"},
	{".azure", "msal_token_cache.json"},
	{".composer", "auth.json"},
	{".config", "composer", "auth.json"},
}

// isCredentialFile reports whether resolved names a common credential file in
// a user's home, independent of how the danger classifier ranks the path.
func isCredentialFile(resolved string) bool {
	parts := strings.Split(filepath.ToSlash(resolved), "/")
	if len(parts) == 0 {
		return false
	}
	if credentialBasenames[danger.FoldPathCase(parts[len(parts)-1])] {
		return true
	}
	for _, suffix := range credentialPathSuffixes {
		if len(parts) < len(suffix) {
			continue
		}
		tail := parts[len(parts)-len(suffix):]
		match := true
		for i, want := range suffix {
			if danger.FoldPathCase(tail[i]) != danger.FoldPathCase(want) {
				match = false
				break
			}
		}
		if match {
			return true
		}
	}
	return false
}

// BroadBaseWarning returns a non-empty warning when the current working
// directory is an unusually broad base ($HOME or /). Launching the Telegram
// bot from these directories makes the CWD allowlist cover a large amount of
// sensitive filesystem territory, so callers should surface this in any
// approval prompt.
func BroadBaseWarning() string {
	cwd, err := os.Getwd()
	if err != nil {
		return ""
	}
	cwd = filepath.Clean(cwd)

	if cwd == "/" {
		return "The bot's working directory is /, so the media allowlist covers the whole filesystem."
	}

	home, err := os.UserHomeDir()
	if err != nil {
		return ""
	}
	home = filepath.Clean(home)
	if cwd == home {
		return "The bot's working directory is $HOME, so the media allowlist covers your entire home directory."
	}

	return ""
}

// checkChatMediaScope rejects media files inside ~/.odek/media that do not
// belong to the requesting chat. Telegram downloads are tagged with
// "_chat<chatID>_" in the basename; future per-chat subdirectories are also
// allowed under ~/.odek/media/chat<chatID>/.
func checkChatMediaScope(resolved, mediaDir string, chatID int64) error {
	// Allow files under a per-chat subdirectory.
	chatSubdir := filepath.Join(mediaDir, fmt.Sprintf("chat%d", chatID))
	if isPathInsideFold(resolved, chatSubdir) {
		return nil
	}

	// Allow files directly inside mediaDir whose basename contains the chat
	// tag (e.g. ~/.odek/media/doc_chat12345_x.pdf). Files inside another
	// chat's per-chat subdirectory (~/.odek/media/chat999/...) must never
	// match by basename alone.
	parentDir := filepath.Clean(filepath.Dir(resolved))
	cleanMedia := filepath.Clean(mediaDir)
	if samePathFold(parentDir, cleanMedia) {
		base := filepath.Base(resolved)
		tag := fmt.Sprintf("_chat%d_", chatID)
		if strings.Contains(base, tag) {
			return nil
		}
	}

	return fmt.Errorf("media path: file belongs to a different chat: %s", resolved)
}

// mediaBaseDirs returns the resolved, cleaned allowed base directories for
// outbound media paths and the resolved odek media directory (empty string if
// it cannot be located). Errors retrieving individual directories are ignored
// where safe to do so (a directory that cannot be located cannot contain a
// valid media file), but the current working directory and temp directory are
// always included.
func mediaBaseDirs() (dirs []string, mediaDir string, err error) {
	cwd, err := os.Getwd()
	if err != nil {
		return nil, "", fmt.Errorf("getwd: %w", err)
	}

	dirs = []string{cwd}

	if md, err := MediaDir(); err == nil {
		mediaDir = md
		dirs = append(dirs, mediaDir)
	}

	dirs = append(dirs, os.TempDir())

	resolved := make([]string, 0, len(dirs))
	for _, d := range dirs {
		d = filepath.Clean(d)
		if real, err := filepath.EvalSymlinks(d); err == nil {
			d = filepath.Clean(real)
		}
		resolved = append(resolved, d)
	}
	// Return the resolved media dir, not the unresolved one.
	if mediaDir != "" {
		mediaDir = filepath.Clean(mediaDir)
		if real, err := filepath.EvalSymlinks(mediaDir); err == nil {
			mediaDir = filepath.Clean(real)
		}
	}
	return resolved, mediaDir, nil
}

// pathsCaseInsensitive reports whether the platform's default filesystems
// match names without regard to letter case. A variable so tests can exercise
// both behaviours on any platform.
var pathsCaseInsensitive = runtime.GOOS == "darwin" || runtime.GOOS == "windows"

// isPathInsideFold is isPathInside compared the way the platform's filesystem
// matches names. filepath.EvalSymlinks does not canonicalise letter case, so
// on case-insensitive filesystems (APFS, NTFS) a case-variant spelling of the
// media directory names the same files and scope decisions must treat it as
// inside. On case-sensitive filesystems names are compared exactly.
func isPathInsideFold(child, parent string) bool {
	if pathsCaseInsensitive {
		child, parent = danger.FoldPathCase(child), danger.FoldPathCase(parent)
	}
	return isPathInside(child, parent)
}

func samePathFold(a, b string) bool {
	if pathsCaseInsensitive {
		a, b = danger.FoldPathCase(a), danger.FoldPathCase(b)
	}
	return filepath.Clean(a) == filepath.Clean(b)
}

// isPathInside reports whether child is equal to or inside parent, using
// filepath-aware separator matching to avoid false positives from path
// prefixes.
func isPathInside(child, parent string) bool {
	if child == parent {
		return true
	}
	sep := string(filepath.Separator)
	if !strings.HasSuffix(parent, sep) {
		parent += sep
	}
	return strings.HasPrefix(child+sep, parent)
}

// CheckChatMediaRead reports whether chatID may read path. A path inside the
// shared media directory (after ~ expansion, symlink resolution and, on
// case-insensitive platforms, case folding) must belong to the chat; any
// other path is not this check's concern and passes. A path that cannot be
// resolved is judged by its lexical absolute form, so a missing file cannot
// be used to dodge the scope.
func CheckChatMediaRead(path string, chatID int64) error {
	if chatID == 0 || path == "" {
		return nil
	}
	mediaDir, err := MediaDir()
	if err != nil {
		return nil
	}
	if resolvedMedia, err := filepath.EvalSymlinks(mediaDir); err == nil {
		mediaDir = resolvedMedia
	}
	mediaDir = filepath.Clean(mediaDir)
	if strings.HasPrefix(path, "~") {
		if home, err := os.UserHomeDir(); err == nil {
			path = filepath.Join(home, strings.TrimPrefix(path, "~"))
		}
	}
	abs, err := filepath.Abs(path)
	if err != nil {
		return fmt.Errorf("media path: resolve absolute: %w", err)
	}
	abs = filepath.Clean(abs)
	candidates := []string{abs}
	// Resolve symlinks through the deepest existing ancestor so a file that
	// does not exist yet is still compared in the media directory's spelling.
	existing, rest := abs, ""
	for {
		if resolved, err := filepath.EvalSymlinks(existing); err == nil {
			candidates = append(candidates, filepath.Clean(filepath.Join(resolved, rest)))
			break
		}
		parent := filepath.Dir(existing)
		if parent == existing {
			break
		}
		rest = filepath.Join(filepath.Base(existing), rest)
		existing = parent
	}
	for _, c := range candidates {
		if isPathInsideFold(c, mediaDir) {
			if err := checkChatMediaScope(c, mediaDir, chatID); err != nil {
				return err
			}
		}
	}
	return nil
}

// ChatMediaSkipper returns a filter for directory listings: it reports true
// for a path inside another chat's media. The media directory is resolved
// once, and only paths lexically inside it (in either spelling) pay for the
// full check, so walking a broad root costs no per-entry symlink resolution.
func ChatMediaSkipper(chatID int64) func(path string) bool {
	if chatID == 0 {
		return func(string) bool { return false }
	}
	mediaDir, err := MediaDir()
	if err != nil {
		return func(string) bool { return false }
	}
	dirs := []string{filepath.Clean(mediaDir)}
	if resolved, err := filepath.EvalSymlinks(mediaDir); err == nil && filepath.Clean(resolved) != dirs[0] {
		dirs = append(dirs, filepath.Clean(resolved))
	}
	// Parent directories are resolved once each (walks visit many entries per
	// directory), so a root reached through a symlink is judged by where its
	// entries really live.
	var mu sync.Mutex
	parents := map[string]string{}
	resolveParent := func(dir string) string {
		mu.Lock()
		defer mu.Unlock()
		if r, ok := parents[dir]; ok {
			return r
		}
		r := dir
		if resolved, err := filepath.EvalSymlinks(dir); err == nil {
			r = filepath.Clean(resolved)
		}
		parents[dir] = r
		return r
	}
	return func(path string) bool {
		if path == "" {
			return false
		}
		abs, err := filepath.Abs(path)
		if err != nil {
			return false
		}
		abs = filepath.Clean(abs)
		real := filepath.Join(resolveParent(filepath.Dir(abs)), filepath.Base(abs))
		for _, d := range dirs {
			if isPathInsideFold(abs, d) || isPathInsideFold(real, d) {
				return CheckChatMediaRead(abs, chatID) != nil
			}
		}
		// A symlink sitting outside mediaDir can still point into another
		// chat's media file; inspect symlink entries only so normal walks stay
		// cheap.
		if info, lerr := os.Lstat(abs); lerr == nil && info.Mode()&os.ModeSymlink != 0 {
			if target, terr := filepath.EvalSymlinks(abs); terr == nil {
				target = filepath.Clean(target)
				for _, d := range dirs {
					if isPathInsideFold(target, d) {
						return CheckChatMediaRead(abs, chatID) != nil
					}
				}
			}
		}
		return false
	}
}
