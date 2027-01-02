package main

import (
	"bufio"
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"hash"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/BackendStack21/odek"
	"github.com/BackendStack21/odek/internal/danger"
	"github.com/BackendStack21/odek/internal/tool"
)

// ── ReadFile Tool ──────────────────────────────────────────────────────

const maxLines = 2000

// maxReadBytes caps the content returned by read_file to prevent
// memory exhaustion from huge files.
const maxReadBytes = 1 << 20 // 1 MiB

// maxWriteFileContentBytes caps the content argument of write_file to prevent
// disk exhaustion and memory pressure from a single enormous tool call.
const maxWriteFileContentBytes = maxReadBytes // 1 MiB

// maxSearchLimit caps the number of matches returned by search_files to
// prevent unbounded result JSON from exhausting memory.
const maxSearchLimit = 500

// maxSearchResultBytes caps the total returned content bytes for a single
// search_files content query.
const maxSearchResultBytes = maxReadBytes

// maxGlobMatches caps the number of paths returned by the glob tool to prevent
// unbounded JSON responses from broad patterns.
const maxGlobMatches = 1000

// maxGlobWalkMatches bounds the confinedGlob walk itself. Matches are
// collected up to this hard cap, sorted by mtime, and only THEN truncated to
// the caller-visible limit: truncating during the walk kept the
// lexically-first entries, so a recently modified file late in the walk was
// dropped before the newest-first sort ever ran.
const maxGlobWalkMatches = 20000

// confinedGlob walks root and returns up to limit paths matching pattern
// without using filepath.Glob, sorted newest-first. It is workspace-confined:
// it resolves root to an absolute path, rejects patterns containing ".." or
// absolute prefixes, skips every symlink (files and directories), and
// verifies every match stays inside root. This closes the path-traversal
// vector described in finding #22. Truncation to limit happens only after
// the newest-first sort (bounded by maxGlobWalkMatches), so the newest
// matches win regardless of their position in the lexical walk order.
func confinedGlob(root, pattern string, limit int, includeDirs bool) ([]string, error) {
	return confinedGlobSkip(root, pattern, limit, includeDirs, nil)
}

// confinedGlobSkip is confinedGlob with a per-entry filter: an entry (and, for
// a directory, its subtree) for which skip returns true is not walked or
// returned.
func confinedGlobSkip(root, pattern string, limit int, includeDirs bool, skip func(path string) bool) ([]string, error) {
	if limit <= 0 {
		limit = maxGlobMatches
	}
	// Reject patterns that could escape the workspace. filepath.Match itself
	// does not match "..", but a pattern like "../.ssh/id_*" combined with
	// filepath.Glob would traverse upward. We block it explicitly.
	if strings.Contains(pattern, "..") {
		return nil, fmt.Errorf("pattern cannot contain parent directory references")
	}
	if filepath.IsAbs(pattern) {
		return nil, fmt.Errorf("pattern cannot be absolute")
	}

	absRoot, err := filepath.Abs(root)
	if err != nil {
		return nil, fmt.Errorf("resolve root: %w", err)
	}
	// A root that is itself a symlink to a directory (macOS /tmp, a user's
	// linked project dir) is walked at its target; matches are reported
	// under the root as given. Symlinks below the root are still skipped.
	walkRoot := absRoot
	if target, ok := fileToolSymlinkDirRoot(absRoot); ok {
		walkRoot = target
	}
	// Ensure walkRoot ends with a separator so strings.HasPrefix cannot be
	// tricked by a sibling directory with a matching prefix.
	rootPrefix := walkRoot + string(filepath.Separator)

	// Build the matcher based on pattern syntax.
	var matcher func(rel string, isDir bool) bool
	switch {
	case strings.Contains(pattern, "**"):
		globRe, err := globToRegex(pattern)
		if err != nil {
			return nil, fmt.Errorf("invalid glob pattern: %w", err)
		}
		matcher = func(rel string, isDir bool) bool {
			return globRe.MatchString(rel)
		}
	case strings.Contains(pattern, "/") || strings.Contains(pattern, string(filepath.Separator)):
		matcher = func(rel string, isDir bool) bool {
			ok, _ := filepath.Match(pattern, rel)
			return ok
		}
	default:
		matcher = func(rel string, isDir bool) bool {
			ok, _ := filepath.Match(pattern, filepath.Base(rel))
			return ok
		}
	}

	var matches []string
	walkErr := filepath.WalkDir(walkRoot, func(path string, d fs.DirEntry, err error) error {
		if err != nil || d == nil {
			return nil
		}
		// Skip the root itself.
		if path == walkRoot {
			return nil
		}
		// Skip every symlink, including symlinked directories. WalkDir uses
		// Lstat, so a symlink-to-directory has type symlink, not directory.
		if d.Type()&fs.ModeSymlink != 0 {
			return nil
		}
		if skip != nil && skip(path) {
			if d.IsDir() {
				return fs.SkipDir
			}
			return nil
		}
		// Skip hidden directories and build-artifact directories.
		if d.IsDir() {
			if strings.HasPrefix(d.Name(), ".") && d.Name() != "." {
				return fs.SkipDir
			}
			if skipDir(d.Name()) {
				return fs.SkipDir
			}
			if !includeDirs {
				return nil
			}
		}
		// Verify the path is inside root.
		absPath, err := filepath.Abs(path)
		if err != nil {
			return nil
		}
		if absPath != walkRoot && !strings.HasPrefix(absPath, rootPrefix) {
			return nil
		}
		rel, err := filepath.Rel(walkRoot, absPath)
		if err != nil {
			return nil
		}
		if matcher(rel, d.IsDir()) {
			matches = append(matches, filepath.Join(absRoot, rel))
			if len(matches) >= maxGlobWalkMatches {
				// Memory bound only — the caller-visible limit is applied
				// after the newest-first sort below.
				return fs.SkipAll
			}
		}
		return nil
	})
	if walkErr != nil {
		return nil, walkErr
	}
	// Newest first (Lstat so entry metadata, not a symlink target, is used —
	// the walk already excludes symlinks, but stay defensive), then truncate.
	sortNewestFirst(matches, func(p string) string { return p }, os.Lstat)
	if len(matches) > limit {
		matches = matches[:limit]
	}
	return matches, nil
}

// fileToolSymlinkDirRoot reports the resolved target when root itself is a
// symlink to a directory. Walkers Lstat their root, so without this such a
// root is never descended and the search silently finds nothing.
func fileToolSymlinkDirRoot(root string) (string, bool) {
	li, err := os.Lstat(root)
	if err != nil || li.Mode()&os.ModeSymlink == 0 {
		return "", false
	}
	si, err := os.Stat(root)
	if err != nil || !si.IsDir() {
		return "", false
	}
	target, err := filepath.EvalSymlinks(root)
	if err != nil {
		return "", false
	}
	if abs, err := filepath.Abs(target); err == nil {
		target = abs
	}
	return target, true
}

// globToRegex converts a glob pattern with ** to a regex. A trailing
// `**` matches any characters including path separators; a leading or
// slash-separated `**/` matches ZERO or more directories (standard
// globstar semantics), so `**/*.txt` also matches root-level files; `*`
// and `?` match within a single path segment.
func globToRegex(pattern string) (*regexp.Regexp, error) {
	var reStr strings.Builder
	reStr.WriteString("^")
	for i := 0; i < len(pattern); i++ {
		ch := pattern[i]
		switch {
		case ch == '*' && i+1 < len(pattern) && pattern[i+1] == '*':
			// Collapse the whole ** run.
			for i+1 < len(pattern) && pattern[i+1] == '*' {
				i++
			}
			if i+1 < len(pattern) && pattern[i+1] == '/' {
				// `**/` — zero or more directory levels.
				i++
				reStr.WriteString("(?:.*/)?")
			} else {
				reStr.WriteString(".*")
			}
		case ch == '*':
			reStr.WriteString("[^/]*")
		case ch == '?':
			reStr.WriteString("[^/]")
		case ch == '[':
			class, next, err := globClassToRegex(pattern, i)
			if err != nil {
				return nil, err
			}
			reStr.WriteString(class)
			i = next - 1
		case ch == '\\' && i+1 < len(pattern):
			// Backslash escapes the next character, as in filepath.Match.
			r, size := utf8.DecodeRuneInString(pattern[i+1:])
			reStr.WriteString(regexp.QuoteMeta(string(r)))
			i += size
		case ch == '.' || ch == '+' || ch == '^' || ch == '$' || ch == '|' || ch == '(' || ch == ')' || ch == ']' || ch == '{' || ch == '}' || ch == '\\':
			reStr.WriteByte('\\')
			reStr.WriteByte(ch)
		default:
			reStr.WriteByte(ch)
		}
	}
	reStr.WriteString("$")
	return regexp.Compile(reStr.String())
}

// globClassToRegex translates the filepath.Match character class starting
// at pattern[start] ('[') into a regex class and returns the index just past
// its closing ']'. Syntax follows filepath.Match: optional leading '^' for
// negation, 'lo-hi' ranges, '\' escapes. Like '*' and '?', a class never
// matches the path separator. A malformed class is an error.
func globClassToRegex(pattern string, start int) (string, int, error) {
	i := start + 1
	negated := false
	if i < len(pattern) && pattern[i] == '^' {
		negated = true
		i++
	}
	readChar := func() (rune, error) {
		if i >= len(pattern) {
			return 0, fmt.Errorf("unterminated character class")
		}
		if pattern[i] == '-' || pattern[i] == ']' {
			return 0, fmt.Errorf("malformed character class")
		}
		if pattern[i] == '\\' {
			i++
			if i >= len(pattern) {
				return 0, fmt.Errorf("unterminated character class")
			}
		}
		r, size := utf8.DecodeRuneInString(pattern[i:])
		i += size
		return r, nil
	}
	type runeRange struct{ lo, hi rune }
	var ranges []runeRange
	for {
		if i >= len(pattern) {
			return "", 0, fmt.Errorf("unterminated character class")
		}
		if pattern[i] == ']' && len(ranges) > 0 {
			i++
			break
		}
		lo, err := readChar()
		if err != nil {
			return "", 0, err
		}
		hi := lo
		if i < len(pattern) && pattern[i] == '-' {
			i++
			if hi, err = readChar(); err != nil {
				return "", 0, err
			}
			if hi < lo {
				return "", 0, fmt.Errorf("malformed character class range")
			}
		}
		ranges = append(ranges, runeRange{lo, hi})
	}

	var sb strings.Builder
	sb.WriteByte('[')
	if negated {
		sb.WriteString(`^/`)
	}
	members := 0
	writeRange := func(lo, hi rune) {
		if lo > hi {
			return
		}
		members++
		fmt.Fprintf(&sb, `\x{%x}`, lo)
		if hi != lo {
			fmt.Fprintf(&sb, `-\x{%x}`, hi)
		}
	}
	for _, r := range ranges {
		if negated {
			writeRange(r.lo, r.hi)
			continue
		}
		// Carve the separator out of a positive class.
		if r.lo <= '/' && '/' <= r.hi {
			writeRange(r.lo, '/'-1)
			writeRange('/'+1, r.hi)
			continue
		}
		writeRange(r.lo, r.hi)
	}
	sb.WriteByte(']')
	if !negated && members == 0 {
		// A class that could only match the separator matches nothing.
		return `[^\x00-\x{10FFFF}]`, i, nil
	}
	return sb.String(), i, nil
}

type readFileTool struct {
	ctxTool
	dangerousConfig danger.DangerousConfig
	restrictToCWD   bool // sandbox: reject paths that escape the workspace
}

func (t *readFileTool) Name() string { return "read_file" }

func (t *readFileTool) CallContext(ctx context.Context, args string) (string, error) {
	call := &readFileTool{dangerousConfig: t.dangerousConfig, restrictToCWD: t.restrictToCWD}
	call.SetContext(ctx)
	return call.Call(args)
}

func (t *readFileTool) Description() string {
	return `Read a text file with line numbers and pagination.
Replaces shell cat / sed -n 'X,Yp' / head — zero forks, line-numbered, size-capped output.
Returns file content prefixed with line numbers (LINE_NUM|CONTENT).
Use offset and limit to read specific sections of large files.
Cannot read binary files — use base64 or checksum for binary content.`
}

func (t *readFileTool) Schema() any {
	return map[string]any{
		"type": "object",
		"properties": map[string]any{
			"path": map[string]any{
				"type":        "string",
				"description": "Path to the file to read (absolute or relative).",
			},
			"offset": map[string]any{
				"type":        "integer",
				"description": "Line number to start reading from (1-indexed, default: 1).",
				"default":     1,
			},
			"limit": map[string]any{
				"type":        "integer",
				"description": "Maximum number of lines to return (default: 500, max: 2000).",
				"default":     500,
			},
		},
		"required": []string{"path"},
	}
}

type readFileArgs struct {
	Path   string `json:"path"`
	Offset int    `json:"offset"`
	Limit  int    `json:"limit"`
}

type readFileResult struct {
	Content    string `json:"content"`
	TotalLines int    `json:"total_lines"`
	Error      string `json:"error,omitempty"`
}

func (t *readFileTool) Call(argsJSON string) (string, error) {
	var args readFileArgs
	if err := json.Unmarshal([]byte(argsJSON), &args); err != nil {
		return jsonError("invalid arguments: " + err.Error())
	}
	if args.Path == "" {
		return jsonError("path is required")
	}
	if args.Offset < 0 {
		return jsonError("offset must be a positive integer (1-indexed)")
	}
	if args.Offset == 0 {
		args.Offset = 1 // default
	}
	if args.Limit <= 0 {
		args.Limit = 500
	}
	if args.Limit > maxLines {
		args.Limit = maxLines
	}

	if t.restrictToCWD {
		if _, err := confineToCWD(args.Path); err != nil {
			return jsonError(err.Error())
		}
	}
	if err := checkTelegramMediaRead(t.toolCtx(), args.Path); err != nil {
		return jsonError(err.Error())
	}

	// Security: resolve directory symlinks before classification so a path that
	// traverses a symlinked directory is classified by its real target.
	resolvedPath, err := resolveReadPath(args.Path)
	if err != nil {
		return jsonError(err.Error())
	}

	// Security: check if this path requires approval
	risk := danger.ClassifyPath(resolvedPath)
	if err := t.dangerousConfig.CheckOperation(danger.ToolOperation{
		Name: "read_file", Resource: resolvedPath, Risk: risk,
	}, nil); err != nil {
		return jsonError(err.Error())
	}

	// Security: open the file without following symlinks (O_NOFOLLOW).
	// This atomically handles the existence check, type check, and open
	// in a single syscall — eliminating the TOCTOU window between
	// os.Stat (check) and os.Open (use). If the path is a symlink, the
	// open fails with ELOOP.
	f, err := openRegularNoFollow(resolvedPath)
	if err != nil {
		if os.IsNotExist(err) {
			return jsonError(fmt.Sprintf("file not found: %s", args.Path))
		}
		// ELOOP means the path is a symlink — refuse to follow it
		return jsonError(fmt.Sprintf("cannot open %q: %v", args.Path, err))
	}
	defer f.Close()

	// Check it's a regular file, not a directory
	info, err := f.Stat()
	if err != nil {
		return jsonError(fmt.Sprintf("cannot stat %q: %v", args.Path, err))
	}
	if info.IsDir() {
		return jsonError(fmt.Sprintf("%q is a directory — use tree or search_files(target='files') to list its contents, or glob(pattern='*', path=%q) to find files inside it", args.Path, args.Path))
	}

	// Single pass: binary check from sample → seek → read+count
	sample := make([]byte, 8192)
	n, _ := f.Read(sample)
	if isBinary(sample[:n]) {
		return jsonError(fmt.Sprintf("%q appears to be a binary file — use shell to read it", args.Path))
	}

	// Seek back to start for the full scan
	if _, err := f.Seek(0, 0); err != nil {
		return jsonError(fmt.Sprintf("cannot seek %q: %v", args.Path, err))
	}

	content, totalLines, receipt, err := readLinesWithReceipt(io.LimitReader(f, maxFileReadBytes), args.Offset, args.Limit)
	if err != nil {
		return jsonError(fmt.Sprintf("cannot read %q: %v", args.Path, err))
	}

	// Only a FULL-file read licenses later execution of this file:
	// a partial read (offset/limit window over a longer
	// file) showed the model a prefix — the payload could ride below.
	if receipt.complete {
		danger.RecordReadContentCtx(t.toolCtx(), resolvedPath, receipt.size, receipt.digest)
	}

	result := readFileResult{
		Content:    wrapUntrusted(t.toolCtx(), resolvedPath, content),
		TotalLines: totalLines,
	}
	return jsonResult(result)
}

// ── WriteFile Tool ─────────────────────────────────────────────────────

type writeFileTool struct {
	ctxTool
	dangerousConfig danger.DangerousConfig
	trustedClasses  map[danger.RiskClass]bool
	restrictToCWD   bool // when true, reject paths escaping the working directory
	// containerName, when set, routes writes through the sandbox container so
	// that read-only workspace mounts are enforced.
	containerName string
}

func (t *writeFileTool) Name() string { return "write_file" }

func (t *writeFileTool) Description() string {
	return `Write content to a file, completely replacing existing content.
Creates parent directories automatically. OVERWRITES the entire file.
Use patch for targeted edits; never simplify or drop directories from the path.`
}

func (t *writeFileTool) Schema() any {
	return map[string]any{
		"type": "object",
		"properties": map[string]any{
			"path": map[string]any{
				"type":        "string",
				"description": "Path to the file to write (will be created/overwritten). Use the EXACT path from the task — never drop or simplify directories.",
			},
			"content": map[string]any{
				"type":        "string",
				"description": "Complete content to write to the file.",
			},
		},
		"required": []string{"path", "content"},
	}
}

type writeFileArgs struct {
	Path    string `json:"path"`
	Content string `json:"content"`
}

type writeFileResult struct {
	Success bool   `json:"success"`
	Path    string `json:"path,omitempty"`
	Error   string `json:"error,omitempty"`
}

func (t *writeFileTool) Call(argsJSON string) (string, error) {
	var args writeFileArgs
	if err := json.Unmarshal([]byte(argsJSON), &args); err != nil {
		return jsonError("invalid arguments: " + err.Error())
	}
	if args.Path == "" {
		return jsonError("path is required")
	}
	if len(args.Content) > maxWriteFileContentBytes {
		return jsonError(fmt.Sprintf("content too large (%d bytes, max %d)", len(args.Content), maxWriteFileContentBytes))
	}

	// Path confinement: when restrictToCWD is enabled, reject paths that
	// escape the working directory via ".." traversal or absolute paths.
	if err := checkTelegramMediaRead(t.toolCtx(), args.Path); err != nil {
		return jsonError(err.Error())
	}
	if t.restrictToCWD {
		resolved, err := confineToCWD(args.Path)
		if err != nil {
			return jsonError(err.Error())
		}
		args.Path = resolved
	}

	// Resolve directory symlinks so the classifier — and the write itself —
	// target the real location: a workspace symlink "etc -> /etc" must make
	// a write to "etc/cron.d/x" classify as system_write, not local_write.
	resolved, err := resolveWritePath(args.Path)
	if err != nil {
		return jsonError(err.Error())
	}
	args.Path = resolved

	// Security: classify and check write operation. Write targets use the
	// write-aware classifier: deferred-execution targets (shell profiles,
	// git hooks, CI workflows, cron/systemd/launchd definitions) escalate
	// to the persistence class, and content sniffing catches
	// lifecycle hooks planted into package.json.
	risk := danger.ClassifyPathWrite(args.Path)
	if escalated, isHook := danger.LifecycleContentClass(args.Path, args.Content, risk); isHook {
		risk = escalated
	}
	if err := t.dangerousConfig.CheckOperation(danger.ToolOperation{
		Name: "write_file", Resource: args.Path, Risk: risk,
	}, t.trustedClasses); err != nil {
		return jsonError(err.Error())
	}

	// Preserve the original file's mode when overwriting a regular file, so a
	// temp file created with default permissions does not widen permissions
	// (e.g., making a 0640 file world-readable) or inherit a symlink target's mode.
	var origMode os.FileMode = 0644
	if st, err := os.Lstat(args.Path); err == nil && st.Mode().IsRegular() {
		origMode = st.Mode().Perm()
	}

	// When sandbox mode is active, route the write through the container so a
	// read-only workspace mount is actually enforced.
	if t.containerName != "" {
		if err := sandboxWriteFile(t.containerName, args.Path, []byte(args.Content), origMode); err != nil {
			return jsonError(fmt.Sprintf("cannot write %q via sandbox: %v", args.Path, err))
		}
		// Content authored this session is content the agent has seen.
		danger.RecordReadContentCtx(t.toolCtx(), args.Path, int64(len(args.Content)), sha256.Sum256([]byte(args.Content)))
		return jsonResult(writeFileResult{
			Success: true,
			Path:    args.Path,
		})
	}

	// Create parent directories
	dir := filepath.Dir(args.Path)
	if dir != "." && dir != "/" {
		if err := os.MkdirAll(dir, 0755); err != nil {
			return jsonError(fmt.Sprintf("cannot create directory %q: %v", dir, err))
		}
	}

	// Atomic write via temp file + rename to prevent TOCTOU symlink races.
	// os.CreateTemp creates the file in the same directory (same filesystem),
	// and os.Rename atomically replaces the directory entry without following
	// symlinks — closing the window between check and write.
	tmpFile, err := os.CreateTemp(dir, ".tmp_write_*")
	if err != nil {
		return jsonError(fmt.Sprintf("cannot create temp file: %v", err))
	}
	tmpPath := tmpFile.Name()

	if _, err := tmpFile.Write([]byte(args.Content)); err != nil {
		tmpFile.Close()
		os.Remove(tmpPath)
		return jsonError(fmt.Sprintf("cannot write %q: %v", args.Path, err))
	}
	if err := tmpFile.Chmod(origMode); err != nil {
		tmpFile.Close()
		os.Remove(tmpPath)
		return jsonError(fmt.Sprintf("cannot set permissions %q: %v", args.Path, err))
	}
	if err := tmpFile.Close(); err != nil {
		os.Remove(tmpPath)
		return jsonError(fmt.Sprintf("cannot close temp file: %v", err))
	}

	// Atomic rename — replaces target directory entry without following symlinks
	if err := os.Rename(tmpPath, args.Path); err != nil {
		os.Remove(tmpPath)
		return jsonError(fmt.Sprintf("cannot rename %q: %v", args.Path, err))
	}

	// Content authored this session is content the agent has seen.
	danger.RecordReadContentCtx(t.toolCtx(), args.Path, int64(len(args.Content)), sha256.Sum256([]byte(args.Content)))
	return jsonResult(writeFileResult{
		Success: true,
		Path:    args.Path,
	})
}

// skipDir returns true for directories that should be excluded from
// recursive file searches (.git is already excluded by the hidden-dir
// check — these are non-hidden build/cache/artifact directories).
func skipDir(name string) bool {
	switch name {
	case "node_modules", "vendor", "__pycache__", "target", "dist", "build", ".next", ".venv":
		return true
	}
	return false
}

// ── SearchFiles Tool ───────────────────────────────────────────────────

const maxMatches = 50

type searchFilesTool struct {
	ctxTool
	dangerousConfig danger.DangerousConfig
	restrictToCWD   bool // sandbox: reject roots that escape the workspace
}

func (t *searchFilesTool) Name() string { return "search_files" }

func (t *searchFilesTool) Description() string {
	return `Search file contents or find files by name.
Two modes: target="content" searches inside files for a regex pattern,
target="files" finds files by glob pattern.
Results are sorted by modification time (newest first).
For independent patterns, emit separate search_files calls in the same response.
Always pass file_glob ('*.go', '*.py', …) and a narrow path; without
file_glob every file in the tree is scanned.`
}

func (t *searchFilesTool) Schema() any {
	return map[string]any{
		"type": "object",
		"properties": map[string]any{
			"pattern": map[string]any{
				"type":        "string",
				"description": "Regex pattern for content search, or glob pattern for file search.",
			},
			"target": map[string]any{
				"type":        "string",
				"enum":        []string{"content", "files"},
				"description": "'content' searches inside files, 'files' searches by filename (default: 'content').",
			},
			"path": map[string]any{
				"type":        "string",
				"description": "Directory or file to search in (default: '.'). Narrow to the most specific directory possible. NEVER use '/' or '/root' without file_glob.",
			},
			"file_glob": map[string]any{
				"type":        "string",
				"description": "Filter files by pattern in content mode (e.g. '*.go'; a pattern with '/' or '**' such as 'src/**/*.go' matches the path relative to the search root; a malformed pattern is an error). ALWAYS use this on broad paths — without it every file is scanned (slow on large trees).",
			},
			"limit": map[string]any{
				"type":        "integer",
				"description": "Maximum results (default: 50, max: 500). The walk stops silently at the cap — raise to 200+ when completeness matters.",
			},
		},
		"required": []string{"pattern"},
	}
}

type searchFilesArgs struct {
	Pattern  string `json:"pattern"`
	Target   string `json:"target"`
	Path     string `json:"path"`
	FileGlob string `json:"file_glob"`
	Limit    int    `json:"limit"`
}

// sortStat and sortLstat fetch the modification times used to order glob and
// search_files results. Variables so tests can count the calls.
var (
	sortStat  = os.Stat
	sortLstat = os.Lstat
)

// sortNewestFirst orders items by the modification time of their path, newest
// first, fetching each time once (the comparator runs O(n log n) times). Items
// whose path cannot be stat'ed fall back to path order against any other item.
func sortNewestFirst[T any](items []T, pathOf func(T) string, stat func(string) (os.FileInfo, error)) {
	type keyed struct {
		item T
		path string
		mt   time.Time
		ok   bool
	}
	keys := make([]keyed, len(items))
	for i, it := range items {
		k := keyed{item: it, path: pathOf(it)}
		if fi, _ := stat(k.path); fi != nil {
			k.mt, k.ok = fi.ModTime(), true
		}
		keys[i] = k
	}
	sort.Slice(keys, func(i, j int) bool {
		if !keys[i].ok || !keys[j].ok {
			return keys[i].path < keys[j].path
		}
		return keys[i].mt.After(keys[j].mt)
	})
	for i := range keys {
		items[i] = keys[i].item
	}
}

type searchMatch struct {
	Path    string `json:"path"`
	Line    int    `json:"line,omitempty"`
	Content string `json:"content,omitempty"`
}

type searchFilesResult struct {
	Matches []searchMatch `json:"matches"`
	Skipped []string      `json:"skipped,omitempty"`
	Error   string        `json:"error,omitempty"`
}

func (t *searchFilesTool) Call(argsJSON string) (string, error) {
	var args searchFilesArgs
	if err := json.Unmarshal([]byte(argsJSON), &args); err != nil {
		return jsonError("invalid arguments: " + err.Error())
	}
	if args.Pattern == "" {
		return jsonError("pattern is required")
	}
	if args.Target == "" {
		args.Target = "content"
	}
	if args.Path == "" {
		args.Path = "."
	}
	if args.Limit <= 0 {
		args.Limit = maxMatches
	}
	if args.Limit > maxSearchLimit {
		args.Limit = maxSearchLimit
	}

	if err := checkTelegramMediaRead(t.toolCtx(), args.Path); err != nil {
		return jsonError(err.Error())
	}
	if t.restrictToCWD {
		confined, err := confineToCWD(args.Path)
		if err != nil {
			return jsonError(err.Error())
		}
		args.Path = confined
	}

	// Security: resolve directory symlinks — including a symlinked root
	// directory itself (`./link -> ~/.ssh`) — before classifying and prompting
	// so the approval card shows the real target, while keeping args.Path
	// intact so matches are reported under the requested root.
	classifyTarget := resolveWalkRoot(args.Path)
	risk := danger.ClassifyPath(classifyTarget)
	if err := t.dangerousConfig.CheckOperation(danger.ToolOperation{
		Name: "search_files", Resource: classifyTarget, Risk: risk,
	}, nil); err != nil {
		return jsonError(err.Error())
	}

	switch args.Target {
	case "content":
		return t.searchContent(args)
	case "files":
		return t.searchFiles(args)
	default:
		return jsonError(fmt.Sprintf("invalid target %q: must be 'content' or 'files'", args.Target))
	}
}

// checkSearchPath classifies a discovered path the same way the root path was
// classified. If the path is more restrictive (e.g. a file under ~/.odek
// discovered while searching $HOME), it returns skip=true so the walker does
// not silently read sensitive files.
func (t *searchFilesTool) checkSearchPath(path string) (skip bool, reason string) {
	risk := classifyResolvedPath(path)
	if err := t.dangerousConfig.CheckOperation(danger.ToolOperation{
		Name: "search_files", Resource: path, Risk: risk,
	}, nil); err != nil {
		return true, err.Error()
	}
	return false, ""
}

func (t *searchFilesTool) searchContent(args searchFilesArgs) (string, error) {
	otherChatMedia := telegramMediaSkipper(t.toolCtx())
	re, err := regexp.Compile(args.Pattern)
	if err != nil {
		return jsonError(fmt.Sprintf("invalid regex pattern %q: %v", args.Pattern, err))
	}

	// file_glob without a separator or "**" matches the file name; one with
	// either matches the path relative to the search root, as the glob tool
	// does. A malformed pattern is an error, never a silent empty result.
	var globRe *regexp.Regexp
	if args.FileGlob != "" {
		if strings.Contains(args.FileGlob, "/") || strings.Contains(args.FileGlob, "**") {
			globRe, err = globToRegex(args.FileGlob)
			if err != nil {
				return jsonError(fmt.Sprintf("invalid file_glob %q: %v", args.FileGlob, err))
			}
		} else if _, err := filepath.Match(args.FileGlob, ""); err != nil {
			return jsonError(fmt.Sprintf("invalid file_glob %q: %v", args.FileGlob, err))
		}
	}

	var matches []searchMatch
	var skipped []string
	limit := args.Limit
	resultBytes := 0
	// One initial line buffer shared by the sequential per-file scans; the
	// scanner still grows it up to the 1 MiB line cap on demand.
	scanBuf := make([]byte, 64*1024)

	// A root that is itself a symlink to a directory is walked at its
	// target, with discovered paths reported under the root as given.
	walkRoot := args.Path
	if target, ok := fileToolSymlinkDirRoot(args.Path); ok {
		walkRoot = target
	}
	ctx := t.toolCtx()
	err = filepath.Walk(walkRoot, func(path string, info os.FileInfo, err error) error {
		if ctx.Err() != nil {
			return filepath.SkipAll
		}
		if err != nil {
			return nil // skip inaccessible files
		}
		if walkRoot != args.Path {
			rel, relErr := filepath.Rel(walkRoot, path)
			if relErr != nil || rel == ".." || strings.HasPrefix(rel, ".."+string(filepath.Separator)) {
				return nil
			}
			if rel == "." {
				path = args.Path
			} else {
				path = filepath.Join(args.Path, rel)
			}
		}
		if info.IsDir() {
			// The explicit search root is never skipped for its own name:
			// searching ".github" or "node_modules" on purpose must work.
			if path != args.Path {
				// Skip hidden directories
				if strings.HasPrefix(info.Name(), ".") && info.Name() != "." {
					return filepath.SkipDir
				}
				// Skip known-large build/artifact directories
				if skipDir(info.Name()) {
					return filepath.SkipDir
				}
			}
			// Security: a broad search root may contain a sensitive subtree
			// (e.g. ~/.odek under $HOME). Classify the directory before
			// descending; if it would require approval/denial, skip it.
			if skip, reason := t.checkSearchPath(path); skip {
				skipped = append(skipped, path+": "+reason)
				return filepath.SkipDir
			}
			// A broad root may contain the shared Telegram media directory;
			// another chat's downloads are never searched.
			if otherChatMedia(path) {
				skipped = append(skipped, path+": another chat's media")
				return filepath.SkipDir
			}
			return nil
		}
		if otherChatMedia(path) {
			return nil
		}
		// Skip symlinks — prevents TOCTOU on the path and avoids listing
		// files the agent can't read (O_NOFOLLOW opens would fail anyway).
		if info.Mode()&os.ModeSymlink != 0 {
			return nil
		}

		// Apply file_glob filter first: a file the glob excludes is never
		// read or returned, so it needs no classification.
		if args.FileGlob != "" {
			var match bool
			if globRe != nil {
				rel, relErr := filepath.Rel(args.Path, path)
				match = relErr == nil && globRe.MatchString(filepath.ToSlash(rel))
			} else {
				match, _ = filepath.Match(args.FileGlob, info.Name())
			}
			if !match {
				return nil
			}
		}

		// Security: classify each file before reading. This prevents a broad
		// search from silently returning files that read_file would gate.
		if skip, reason := t.checkSearchPath(path); skip {
			skipped = append(skipped, path+": "+reason)
			return nil
		}

		// Bound per-file work to match read_file's size limit so huge files
		// cannot stall or monopolize a search turn.
		if info.Size() > maxFileReadBytes {
			skipped = append(skipped, fmt.Sprintf("%s: exceeds %d-byte scan cap", path, maxFileReadBytes))
			return nil
		}

		// Skip binary files — single open for check then search
		f, err := openRegularNoFollow(path)
		if err != nil {
			// Surface the miss instead of silently dropping the file —
			// under fd pressure (or a permissions change) silent drops
			// make results quietly incomplete.
			skipped = append(skipped, fmt.Sprintf("%s: %v", path, err))
			return nil
		}
		// Per-invocation close: defers inside a Walk callback run when the
		// CALLBACK returns, so every path below (binary skip, seek error,
		// normal scan completion) releases the fd — no stacking across files.
		defer f.Close()

		sample := make([]byte, 512)
		n, _ := f.Read(sample)
		if isBinary(sample[:n]) {
			return nil
		}

		// Seek back to start for content search
		if _, err := f.Seek(0, 0); err != nil {
			return nil
		}

		// Search line by line, bounded to maxFileReadBytes even if the file
		// grows while being scanned.
		scanner := bufio.NewScanner(io.LimitReader(f, maxFileReadBytes))
		scanner.Buffer(scanBuf, 1024*1024)
		lineNum := 0
		for scanner.Scan() {
			if ctx.Err() != nil {
				return filepath.SkipAll
			}
			lineNum++
			line := scanner.Text()
			if re.MatchString(line) {
				trimmed := strings.TrimSpace(line)
				if resultBytes+len(trimmed) > maxSearchResultBytes {
					limit = len(matches)
					break
				}
				resultBytes += len(trimmed)
				matches = append(matches, searchMatch{
					Path:    path,
					Line:    lineNum,
					Content: trimmed,
				})
				if len(matches) >= limit {
					break
				}
			}
		}
		if err := scanner.Err(); err != nil {
			// The scan aborted early (e.g. a line over the 1 MiB cap):
			// report the file instead of silently missing matches.
			skipped = append(skipped, fmt.Sprintf("%s: %v", path, err))
		}
		if len(matches) >= limit {
			return filepath.SkipAll
		}
		return nil
	})

	if err != nil && len(matches) == 0 {
		return jsonError(fmt.Sprintf("search failed: %v", err))
	}

	t.wrapContentMatches(matches)
	return jsonResult(searchFilesResult{Matches: matches, Skipped: t.wrapSkipped(skipped)})
}

// wrapContentMatches marks every matched path and line as untrusted. All
// elements are scanned and audit-recorded as one batch; each keeps its own
// wrapper labelled with its file (and line).
func (t *searchFilesTool) wrapContentMatches(matches []searchMatch) {
	if len(matches) == 0 {
		return
	}
	sources := make([]string, 0, 2*len(matches))
	contents := make([]string, 0, 2*len(matches))
	for _, m := range matches {
		sources = append(sources, m.Path, fmt.Sprintf("%s:%d", m.Path, m.Line))
		contents = append(contents, m.Path, m.Content)
	}
	wrapped := wrapUntrustedBatch(t.toolCtx(), "search_files:content", sources, contents)
	for i := range matches {
		matches[i].Path = wrapped[2*i]
		matches[i].Content = wrapped[2*i+1]
	}
}

func (t *searchFilesTool) searchFiles(args searchFilesArgs) (string, error) {
	// Use the pattern as a glob
	pattern := args.Pattern
	searchDir := args.Path

	paths, err := confinedGlobSkip(searchDir, pattern, args.Limit, false, telegramMediaSkipper(t.toolCtx()))
	if err != nil {
		return jsonError(fmt.Sprintf("invalid search pattern %q: %v", pattern, err))
	}

	var matches []searchMatch
	var skipped []string
	for _, p := range paths {
		// Security: each discovered path is classified the same way the root
		// path is. Sensitive files (e.g. under ~/.odek, /etc) are skipped
		// rather than returned silently.
		if skip, reason := t.checkSearchPath(p); skip {
			skipped = append(skipped, p+": "+reason)
			continue
		}
		matches = append(matches, searchMatch{Path: p})
	}

	// confinedGlob already returned the paths newest first (Lstat, so a
	// symlink's own metadata counts) and the filter above kept that order.
	if len(matches) > 0 {
		sources := make([]string, len(matches))
		contents := make([]string, len(matches))
		for i, m := range matches {
			sources[i] = "search_files:" + m.Path
			contents[i] = m.Path
		}
		wrapped := wrapUntrustedBatch(t.toolCtx(), "search_files:"+searchDir, sources, contents)
		for i := range matches {
			matches[i].Path = wrapped[i]
		}
	}

	return jsonResult(searchFilesResult{Matches: matches, Skipped: t.wrapSkipped(skipped)})
}

// wrapSkipped marks skipped entries as untrusted: they carry repository file
// names and error text, which are as attacker-controlled as matched paths.
func (t *searchFilesTool) wrapSkipped(skipped []string) []string {
	if len(skipped) == 0 {
		return skipped
	}
	sources := make([]string, len(skipped))
	for i, s := range skipped {
		sources[i] = "search_files:skipped:" + s
	}
	return wrapUntrustedBatch(t.toolCtx(), "search_files:skipped", sources, skipped)
}

// ── Patch Tool ─────────────────────────────────────────────────────────

type patchTool struct {
	ctxTool
	dangerousConfig danger.DangerousConfig
	trustedClasses  map[danger.RiskClass]bool
	restrictToCWD   bool // when true, reject paths escaping the working directory
	// containerName, when set, routes writes through the sandbox container so
	// that read-only workspace mounts are enforced.
	containerName string
}

func (t *patchTool) Name() string { return "patch" }

func (t *patchTool) Description() string {
	return `Find and replace text in a file. Replaces the first occurrence by default.
Use replace_all=true to replace all occurrences. Returns a unified diff showing changes.
Use empty new_string to delete matched text.`
}

func (t *patchTool) Schema() any {
	return map[string]any{
		"type": "object",
		"properties": map[string]any{
			"path": map[string]any{
				"type":        "string",
				"description": "File path to edit.",
			},
			"old_string": map[string]any{
				"type":        "string",
				"description": "Text to find and replace. Must be unique in the file unless replace_all=true.",
			},
			"new_string": map[string]any{
				"type":        "string",
				"description": "Replacement text. Pass empty string to delete the matched text.",
			},
			"replace_all": map[string]any{
				"type":        "boolean",
				"description": "Replace all occurrences instead of just the first (default: false).",
			},
		},
		"required": []string{"path", "old_string"},
	}
}

type patchArgs struct {
	Path       string `json:"path"`
	OldString  string `json:"old_string"`
	NewString  string `json:"new_string"`
	ReplaceAll bool   `json:"replace_all"`
}

type patchResult struct {
	Success bool   `json:"success"`
	Diff    string `json:"diff,omitempty"`
	Error   string `json:"error,omitempty"`
}

func (t *patchTool) Call(argsJSON string) (string, error) {
	var args patchArgs
	if err := json.Unmarshal([]byte(argsJSON), &args); err != nil {
		return jsonError("invalid arguments: " + err.Error())
	}
	if args.Path == "" {
		return jsonError("path is required")
	}
	if args.OldString == "" {
		return jsonError("old_string is required")
	}

	// Path confinement: same as write_file — reject paths that escape the
	// working directory via ".." traversal or absolute paths.
	if err := checkTelegramMediaRead(t.toolCtx(), args.Path); err != nil {
		return jsonError(err.Error())
	}
	if t.restrictToCWD {
		resolved, err := confineToCWD(args.Path)
		if err != nil {
			return jsonError(err.Error())
		}
		args.Path = resolved
	}

	// Resolve directory symlinks so the classifier — and the write itself —
	// target the real location, same as write_file.
	resolved, err := resolveWritePath(args.Path)
	if err != nil {
		return jsonError(err.Error())
	}
	args.Path = resolved

	// Security: classify and check patch operation. Write-aware classifier
	// deferred-execution targets escalate to persistence, and the
	// new content is sniffed for lifecycle hooks (package.json scripts,
	// conftest.py autouse).
	risk := danger.ClassifyPathWrite(args.Path)
	if escalated, isHook := danger.LifecycleContentClass(args.Path, args.NewString, risk); isHook {
		risk = escalated
	}
	if err := t.dangerousConfig.CheckOperation(danger.ToolOperation{
		Name: "patch", Resource: args.Path, Risk: risk,
	}, t.trustedClasses); err != nil {
		return jsonError(err.Error())
	}

	// Read the file without following symlinks
	f, err := openRegularNoFollow(args.Path)
	if err != nil {
		if os.IsNotExist(err) {
			return jsonError(fmt.Sprintf("file not found: %s", args.Path))
		}
		return jsonError(fmt.Sprintf("cannot read %q: %v", args.Path, err))
	}
	defer f.Close()

	// Reject files that would exhaust memory during the read/edit/write cycle.
	info, err := f.Stat()
	if err != nil {
		return jsonError(fmt.Sprintf("cannot stat %q: %v", args.Path, err))
	}
	if info.Size() > maxFileReadBytes {
		return jsonError(fmt.Sprintf("file too large (%d bytes, max %d)", info.Size(), maxFileReadBytes))
	}
	origMode := info.Mode().Perm()

	// Read content through the opened fd (not re-opening the path)
	originalBytes, err := readCapped(f, maxFileReadBytes)
	if err != nil {
		return jsonError(fmt.Sprintf("cannot read %q: %v", args.Path, err))
	}
	original := string(originalBytes)

	// read_file and search_files show CRLF lines without their '\r', so a
	// multi-line old_string built from them uses bare '\n'. When such a
	// string is not found verbatim in a CRLF file, match it (and write the
	// replacement) with CRLF line endings instead.
	if !strings.Contains(original, args.OldString) && strings.Contains(original, "\r\n") {
		if crlfOld := patchToCRLF(args.OldString); crlfOld != args.OldString && strings.Contains(original, crlfOld) {
			args.OldString = crlfOld
			args.NewString = patchToCRLF(args.NewString)
		}
	}

	// Check that old_string exists
	if !strings.Contains(original, args.OldString) {
		return jsonError(fmt.Sprintf("old_string not found in %q. Use search_files to find the correct string.", args.Path))
	}
	n := strings.Count(original, args.OldString)
	if !args.ReplaceAll && n > 1 {
		return jsonError(fmt.Sprintf("old_string is not unique in %q (%d occurrences). Provide a larger unique snippet or set replace_all=true.", args.Path, n))
	}

	// Bound the result before building it: replace_all over many matches
	// with a long replacement would otherwise allocate the full expansion
	// just to reject it.
	replacements := 1
	if args.ReplaceAll {
		replacements = n
	}
	resultSize := int64(len(original)) + int64(replacements)*(int64(len(args.NewString))-int64(len(args.OldString)))
	if resultSize > maxFileReadBytes {
		return jsonError(fmt.Sprintf("patch result too large (%d bytes, max %d)", resultSize, maxFileReadBytes))
	}

	var modified string
	if args.ReplaceAll {
		modified = strings.ReplaceAll(original, args.OldString, args.NewString)
	} else {
		modified = strings.Replace(original, args.OldString, args.NewString, 1)
	}

	// Re-check lifecycle hooks against the full resulting file content: a
	// patch that edits an existing hook's command body or splits a hook key
	// across edits may not match on args.NewString alone.
	if escalated, isHook := danger.LifecycleContentClass(args.Path, modified, risk); isHook && danger.Rank(escalated) > danger.Rank(risk) {
		if err := t.dangerousConfig.CheckOperation(danger.ToolOperation{
			Name: "patch", Resource: args.Path, Risk: escalated,
		}, t.trustedClasses); err != nil {
			return jsonError(err.Error())
		}
	}

	diff := patchUnifiedDiff(args.Path, original, modified)

	// When sandbox mode is active, route the write through the container so a
	// read-only workspace mount is actually enforced.
	if t.containerName != "" {
		if err := sandboxWriteFile(t.containerName, args.Path, []byte(modified), origMode); err != nil {
			return jsonError(fmt.Sprintf("cannot write %q via sandbox: %v", args.Path, err))
		}
		return jsonResult(patchResult{
			Success: true,
			Diff:    wrapUntrusted(t.toolCtx(), "patch:"+args.Path, diff),
		})
	}

	// Atomic write via temp file + rename to prevent TOCTOU symlink races.
	// The temp file is created in the same directory (same filesystem),
	// and os.Rename atomically replaces the directory entry without
	// following symlinks.
	dir := filepath.Dir(args.Path)
	tmpFile, err := os.CreateTemp(dir, ".tmp_patch_*")
	if err != nil {
		return jsonError(fmt.Sprintf("cannot create temp file: %v", err))
	}
	tmpPath := tmpFile.Name()

	if _, err := tmpFile.Write([]byte(modified)); err != nil {
		tmpFile.Close()
		os.Remove(tmpPath)
		return jsonError(fmt.Sprintf("cannot write %q: %v", args.Path, err))
	}
	if err := tmpFile.Chmod(origMode); err != nil {
		tmpFile.Close()
		os.Remove(tmpPath)
		return jsonError(fmt.Sprintf("cannot set permissions %q: %v", args.Path, err))
	}
	if err := tmpFile.Close(); err != nil {
		os.Remove(tmpPath)
		return jsonError(fmt.Sprintf("cannot close temp file: %v", err))
	}

	// Atomic rename — replaces target directory entry without following symlinks
	if err := os.Rename(tmpPath, args.Path); err != nil {
		os.Remove(tmpPath)
		return jsonError(fmt.Sprintf("cannot write %q: %v", args.Path, err))
	}

	// A patch shows only the changed fragments; it does not license execution
	// of the remaining file. A complete read can grant a new receipt.
	return jsonResult(patchResult{
		Success: true,
		Diff:    wrapUntrusted(t.toolCtx(), "patch:"+args.Path, diff),
	})
}

// ── Helpers ────────────────────────────────────────────────────────────

func jsonError(msg string) (string, error) {
	data, _ := json.Marshal(map[string]string{"error": msg})
	return string(data), tool.NewPermanentError(msg)
}

func jsonResult(v any) (string, error) {
	data, err := json.Marshal(v)
	if err != nil {
		return jsonError("marshal error: " + err.Error())
	}
	if outcome, ok := v.(nativeToolOutcome); ok {
		if msg := outcome.nativeError(); msg != "" {
			return string(data), tool.NewPermanentError(msg)
		}
	}
	return string(data), nil
}

// binarySampleLen caps how much input isBinary examines: the first 8 KiB is
// enough to classify content without scanning arbitrarily large buffers.
const binarySampleLen = 8000

// isBinary checks if a byte slice looks like binary content, sampling at most
// the first binarySampleLen bytes. The sample is binary if it contains a NUL
// byte, if more than 30% of its bytes are ASCII control characters
// (excluding the whitespace range 0x09-0x0D), or if it is not valid UTF-8.
// Multi-byte UTF-8 (Cyrillic, CJK, emoji, …) is text: bytes >= 0x7F are rune
// halves, not non-printable garbage, so they are no longer counted.
func isBinary(data []byte) bool {
	if len(data) == 0 {
		return false
	}
	sample := data
	if len(sample) > binarySampleLen {
		sample = sample[:binarySampleLen]
	}
	if bytes.IndexByte(sample, 0) >= 0 {
		return true
	}
	nonPrintable := 0
	for _, b := range sample {
		if b < 0x09 || (b > 0x0d && b < 0x20) || b == 0x7f {
			nonPrintable++
		}
	}
	if float64(nonPrintable)/float64(len(sample)) > 0.30 {
		return true
	}
	// The sample cut can split a trailing multi-byte rune; trim it (at most
	// utf8.UTFMax-1 bytes) before judging validity, otherwise clean text is
	// misread as invalid UTF-8. Still invalid after trimming → binary.
	for i := 0; i < utf8.UTFMax-1 && len(sample) > 0 && !utf8.Valid(sample); i++ {
		sample = sample[:len(sample)-1]
	}
	return !utf8.Valid(sample)
}

// readLinesWithCount reads lines from an open file, returning content
// and total line count in a single pass. offset is 1-based, limit caps lines.
// The returned content is capped at maxReadBytes to avoid unbounded memory
// consumption from huge lines or huge limits.
func readLinesWithCount(f *os.File, offset, limit int) (string, int, error) {
	content, lines, _, err := readLinesWithReceipt(f, offset, limit)
	return content, lines, err
}

// readCapped copies at most max bytes from r. A file that grows past the
// cap after Stat is still rejected — the limit is enforced on the read,
// not the earlier size snapshot.
func readCapped(r io.Reader, max int64) ([]byte, error) {
	data, err := io.ReadAll(io.LimitReader(r, max+1))
	if err != nil {
		return nil, err
	}
	if int64(len(data)) > max {
		return nil, fmt.Errorf("file too large (%d bytes, max %d)", len(data), max)
	}
	return data, nil
}

type fileReadReceipt struct {
	complete bool
	size     int64
	digest   [32]byte
}

func readLinesWithReceipt(r io.Reader, offset, limit int) (string, int, fileReadReceipt, error) {
	var out strings.Builder
	// Only a read that starts at the top and covers the whole file yields a
	// receipt, so the digest is computed only while that is still possible.
	digest := &gatedHash{h: sha256.New(), on: offset <= 1}
	count := &countingReader{reader: io.TeeReader(r, digest)}
	scanner := bufio.NewScanner(count)
	scanner.Buffer(make([]byte, 64*1024), 1024*1024)
	lineNum := 0
	start := offset
	end := offset + limit - 1
	truncated := false

	for scanner.Scan() {
		lineNum++
		if lineNum < start {
			continue
		}
		if lineNum > end {
			digest.on = false // the window ended: this read can no longer be complete
			continue          // count total even beyond limit
		}
		line := scanner.Text()
		formatted := fmt.Sprintf("%d|%s\n", lineNum, line)
		if !truncated && out.Len()+len(formatted) > maxReadBytes {
			out.WriteString("... [truncated]\n")
			truncated = true
			digest.on = false
			// Continue scanning only to count total lines.
			continue
		}
		if !truncated {
			out.WriteString(formatted)
		}
	}

	receipt := fileReadReceipt{complete: !truncated && scanner.Err() == nil && offset <= 1 && limit >= lineNum, size: count.size}
	if receipt.complete {
		copy(receipt.digest[:], digest.h.Sum(nil))
	}
	return strings.TrimSuffix(out.String(), "\n"), lineNum, receipt, scanner.Err()
}

// gatedHash hashes writes only while on is set.
type gatedHash struct {
	h  hash.Hash
	on bool
}

func (g *gatedHash) Write(p []byte) (int, error) {
	if g.on {
		g.h.Write(p)
	}
	return len(p), nil
}

type countingReader struct {
	reader io.Reader
	size   int64
}

func (r *countingReader) Read(p []byte) (int, error) {
	n, err := r.reader.Read(p)
	r.size += int64(n)
	return n, err
}

// resolveReadPath resolves symlinks in the directory components of path,
// leaving the final path component untouched. This prevents intermediate
// directory symlinks from bypassing risk classification: a path like
// "workspace/link_to_etc/passwd" where link_to_etc -> /etc resolves to
// "/etc/passwd" and is classified as system_write instead of local_write.
//
// The final component is kept unresolved so callers can still open with
// O_NOFOLLOW, preserving the existing policy of rejecting symlink final
// components. If the directory part does not exist, the original path is
// returned (the open will fail with a not-found error).
// resolveWalkRoot resolves a directory-walker root path for security
// classification and prompting. Unlike resolveReadPath (which intentionally
// leaves the final component unresolved for O_NOFOLLOW file readers), walkers
// follow a symlinked root directory, so if the resolved leaf is itself a
// symlink to a directory, return its real target.
func resolveWalkRoot(path string) string {
	resolved, err := resolveReadPath(path)
	if err != nil {
		return path
	}
	if target, ok := fileToolSymlinkDirRoot(resolved); ok {
		return target
	}
	return resolved
}

func resolveReadPath(path string) (string, error) {
	if path == "" {
		return "", fmt.Errorf("path is empty")
	}

	// Work with an absolute, cleaned path.
	abs := path
	if !filepath.IsAbs(abs) {
		cwd, err := os.Getwd()
		if err != nil {
			return "", fmt.Errorf("cannot determine working directory: %v", err)
		}
		abs = filepath.Join(cwd, path)
	}
	abs = filepath.Clean(abs)

	dir := filepath.Dir(abs)
	base := filepath.Base(abs)

	// Resolve only directory symlinks; keep the final component as-is.
	resolvedDir, err := filepath.EvalSymlinks(dir)
	if err != nil {
		// The directory part doesn't exist. Return the original path so the
		// caller can produce a sensible "not found" error.
		return path, nil
	}

	return filepath.Join(resolvedDir, base), nil
}

// resolveWritePath resolves directory symlinks in path for write operations
// (write_file, patch). Like resolveReadPath it leaves the final
// component untouched — writes go through temp+rename, which replaces the
// directory entry instead of following a final symlink — but it also handles
// targets that do not exist yet: the path is walked up to its deepest
// existing ancestor, that ancestor is resolved with EvalSymlinks, and the
// missing suffix is re-attached (missing components cannot be symlinks, so
// they cannot redirect the write). Classifying the resolved path is what
// makes "workspace/etc/cron.d/x" (with etc -> /etc) surface as system_write
// instead of local_write; callers must use the returned path for the actual
// write so that what was classified is what gets written.
func resolveWritePath(path string) (string, error) {
	if path == "" {
		return "", fmt.Errorf("path is empty")
	}

	abs := path
	if !filepath.IsAbs(abs) {
		cwd, err := os.Getwd()
		if err != nil {
			return "", fmt.Errorf("cannot determine working directory: %v", err)
		}
		abs = filepath.Join(cwd, path)
	}
	abs = filepath.Clean(abs)

	cur := filepath.Dir(abs)
	for cur != "/" && cur != "" {
		if r, err := filepath.EvalSymlinks(cur); err == nil {
			return filepath.Join(r, strings.TrimPrefix(abs, cur)), nil
		}
		cur = filepath.Dir(cur)
	}
	return abs, nil
}

// classifyResolvedPath resolves directory symlinks in path (leaving the final
// component untouched) and returns the danger classification of the resolved
// path. Read-only tools use this so that a symlinked directory pointing outside
// the workspace is classified by its real target rather than by the lexical
// workspace path.
func classifyResolvedPath(path string) danger.RiskClass {
	resolved, err := resolveReadPath(path)
	if err != nil {
		return danger.ClassifyPath(path)
	}
	return danger.ClassifyPath(resolved)
}

// confineIfRestricted applies confineToCWD when restrict is set (sandbox
// host-side readers). Empty paths are left to the caller.
func confineIfRestricted(restrict bool, path string) error {
	if !restrict || path == "" {
		return nil
	}
	_, err := confineToCWD(path)
	return err
}

// resolvePathNoDanglingSymlink resolves symlinks along abs. If abs or a
// descendant does not exist yet, it resolves the deepest existing ancestor
// and checks the next missing component with os.Lstat so a dangling symlink
// (for example, a workspace symlink whose target exists only inside a sandbox
// container) is rejected instead of falling through as a lexical path.
func resolvePathNoDanglingSymlink(abs string) (string, error) {
	cur := abs
	for cur != "" {
		if r, err := filepath.EvalSymlinks(cur); err == nil {
			suffix := strings.TrimPrefix(abs, cur)
			if suffix == "" {
				return r, nil
			}
			rel := strings.TrimPrefix(suffix, string(filepath.Separator))
			first := rel
			if idx := strings.IndexByte(rel, filepath.Separator); idx >= 0 {
				first = rel[:idx]
			}
			if first != "" {
				probe := filepath.Join(r, first)
				if fi, lerr := os.Lstat(probe); lerr == nil {
					if fi.Mode()&os.ModeSymlink != 0 {
						return "", fmt.Errorf("path traverses dangling symlink %q", probe)
					}
					return "", fmt.Errorf("cannot resolve path %q", abs)
				} else if !os.IsNotExist(lerr) {
					return "", fmt.Errorf("cannot stat %q: %w", probe, lerr)
				}
			}
			return filepath.Join(r, rel), nil
		}
		parent := filepath.Dir(cur)
		if parent == cur {
			break
		}
		cur = parent
	}
	return abs, nil
}

// confineToCWD resolves path relative to the current working directory and
// rejects paths that escape the working directory via ".." traversal or are
// absolute paths outside the CWD. Returns the cleaned absolute path on success.
func confineToCWD(path string) (string, error) {
	cwd, err := os.Getwd()
	if err != nil {
		return "", fmt.Errorf("cannot determine working directory: %v", err)
	}
	cwdResolved, err := filepath.EvalSymlinks(cwd)
	if err != nil {
		return "", fmt.Errorf("cannot resolve working directory: %v", err)
	}

	// Resolve to absolute path
	var abs string
	if filepath.IsAbs(path) {
		abs = filepath.Clean(path)
	} else {
		abs = filepath.Join(cwd, path)
	}

	// Resolve symlinks so a path that is lexically under CWD but traverses a
	// symlink cannot escape (e.g., cwd/link -> /etc, cwd/link/file would
	// resolve to /etc/file). Also reject dangling symlinks (e.g., a workspace
	// symlink pointing to a path that does not exist on the host but may exist
	// inside a sandbox container).
	absResolved, err := resolvePathNoDanglingSymlink(abs)
	if err != nil {
		return "", fmt.Errorf("path %q: %w", path, err)
	}

	// Allow paths under ~/.odek/ even when outside CWD — the agent
	// frequently writes memory and other state to this directory. The
	// carve-out deliberately EXCLUDES odek's trust anchors (config.json,
	// secrets.env, skills/): a confined agent that can rewrite its own
	// config can disable the sandbox or enable YOLO mode on the next run,
	// and a dropped SKILL.md is auto-loaded into future prompts. Skills
	// are legitimately written through the dedicated skill_save/skill_patch
	// tools, not the generic file tools. Case-folded: ~/.ODEK is the same
	// directory as ~/.odek on case-insensitive filesystems (macOS APFS).
	home, homeErr := os.UserHomeDir()
	if homeErr == nil {
		// absResolved has symlinks resolved; $HOME may itself be a symlinked
		// path (macOS temp dirs), so compare against both spellings.
		homes := []string{home}
		if rh, rerr := filepath.EvalSymlinks(home); rerr == nil && rh != home {
			homes = append(homes, rh)
		}
		for _, h := range homes {
			odekPrefix := h + "/.odek/"
			foldedAbs, foldedPrefix := danger.FoldPathCase(absResolved), danger.FoldPathCase(odekPrefix)
			if strings.HasPrefix(foldedAbs, foldedPrefix) {
				if isProtectedOdekPath(foldedAbs[len(foldedPrefix):]) {
					return "", fmt.Errorf("path %q is a protected odek configuration path and cannot be written by file tools", path)
				}
				return abs, nil
			}
		}
	}

	// Check that the resolved path is within CWD
	if !strings.HasPrefix(absResolved, cwdResolved+string(filepath.Separator)) && absResolved != cwdResolved {
		return "", fmt.Errorf("path %q escapes the working directory", path)
	}

	return abs, nil
}

// isProtectedOdekPath reports whether rel (a path relative to ~/.odek/,
// already cleaned by confineToCWD) names one of odek's trust anchors that
// must not be writable through the generic file tools. Keep in sync with
// the SystemWrite escalation in danger.ClassifyPath (both use one table).
func isProtectedOdekPath(rel string) bool {
	return danger.IsOdekTrustAnchorRel(rel)
}

// patchToCRLF turns every bare '\n' in s into "\r\n", leaving existing
// "\r\n" pairs alone.
func patchToCRLF(s string) string {
	if !strings.Contains(s, "\n") {
		return s
	}
	return strings.ReplaceAll(strings.ReplaceAll(s, "\r\n", "\n"), "\n", "\r\n")
}

// Bounds for the patch result diff: lines of context around the edited
// region, lines shown per side, and characters shown per line.
const (
	patchDiffContext   = 1
	patchDiffMaxLines  = 40
	patchDiffLineChars = 200
)

// patchUnifiedDiff renders one unified-diff hunk covering the region where
// original and modified differ (the span between their common leading and
// trailing lines), with real line numbers. Output is bounded: at most
// patchDiffMaxLines lines per side, each cut to patchDiffLineChars.
func patchUnifiedDiff(path, original, modified string) string {
	a := patchDiffLines(original)
	b := patchDiffLines(modified)

	prefix := 0
	for prefix < len(a) && prefix < len(b) && a[prefix] == b[prefix] {
		prefix++
	}
	suffix := 0
	for suffix < len(a)-prefix && suffix < len(b)-prefix && a[len(a)-1-suffix] == b[len(b)-1-suffix] {
		suffix++
	}

	start := prefix - patchDiffContext
	if start < 0 {
		start = 0
	}
	trail := suffix
	if trail > patchDiffContext {
		trail = patchDiffContext
	}
	endA := len(a) - suffix + trail
	endB := len(b) - suffix + trail

	var sb strings.Builder
	fmt.Fprintf(&sb, "--- a/%s\n+++ b/%s\n@@ -%s +%s @@\n", path, path,
		patchHunkRange(start, endA-start), patchHunkRange(start, endB-start))

	writeLines := func(lines []string, mark byte) {
		for i, line := range lines {
			if i == patchDiffMaxLines {
				fmt.Fprintf(&sb, "%c... (%d more lines)\n", mark, len(lines)-i)
				return
			}
			sb.WriteByte(mark)
			sb.WriteString(truncateDiff(line, patchDiffLineChars))
			sb.WriteByte('\n')
		}
	}
	writeLines(a[start:prefix], ' ')
	writeLines(a[prefix:len(a)-suffix], '-')
	writeLines(b[prefix:len(b)-suffix], '+')
	writeLines(a[len(a)-suffix:endA], ' ')
	return sb.String()
}

// patchDiffLines splits text into lines; a final newline terminates the
// last line rather than starting an empty one.
func patchDiffLines(s string) []string {
	if s == "" {
		return nil
	}
	return strings.Split(strings.TrimSuffix(s, "\n"), "\n")
}

// patchHunkRange formats a unified-diff range from a 0-based start and a
// line count ("3" for one line, "2,4" otherwise, "1,0" for an empty side
// that follows line 1).
func patchHunkRange(start, count int) string {
	if count == 1 {
		return strconv.Itoa(start + 1)
	}
	if count == 0 {
		return strconv.Itoa(start) + ",0"
	}
	return strconv.Itoa(start+1) + "," + strconv.Itoa(count)
}

func truncateDiff(s string, maxLen int) string {
	// Take first line for diff display
	firstLine := strings.SplitN(s, "\n", 2)[0]
	if len(firstLine) > maxLen {
		// Back off to a UTF-8 rune boundary so a multibyte character cut in
		// half never renders as U+FFFD mojibake in the diff preview.
		cut := maxLen
		for cut > 0 && !utf8.RuneStart(firstLine[cut]) {
			cut--
		}
		return firstLine[:cut] + "..."
	}
	return firstLine
}

// ── Glob Tool ─────────────────────────────────────────────────────────
//
// glob finds files matching a pattern. Uses filepath.Glob for simple
// patterns (avoiding a full directory walk). For complex patterns with
// path separators, falls back to filepath.Walk. Returns files sorted
// by modification time (newest first).

type globTool struct {
	ctxTool
	dangerousConfig danger.DangerousConfig
	restrictToCWD   bool // sandbox: reject roots that escape the workspace
}

func (t *globTool) Name() string { return "glob" }

func (t *globTool) Description() string {
	return `Find files by glob pattern. Returns matching file paths sorted by modification time (newest first). "**" spans directories (e.g. "**/*.py" finds Python files recursively), "*" does not.
Returns an array of {path, size, is_dir} for each match, wrapped as {"matches":[…]}; an empty result is {"matches":null} — that means zero matches, not an error.`
}

type globArgs struct {
	Pattern string `json:"pattern"`
	Path    string `json:"path"`
	Limit   int    `json:"limit"`
}

type globMatch struct {
	Path  string `json:"path"`
	Size  int64  `json:"size"`
	IsDir bool   `json:"is_dir"`
}

type globResult struct {
	Matches []globMatch `json:"matches"`
	Error   string      `json:"error,omitempty"`
}

func (t *globTool) Schema() any {
	return map[string]any{
		"type": "object",
		"properties": map[string]any{
			"pattern": map[string]any{
				"type":        "string",
				"description": "Glob pattern to match (e.g. '*.go', '**/*.py', 'test_*').",
			},
			"path": map[string]any{
				"type":        "string",
				"description": "Root directory to search in (default: current directory '.').",
			},
			"limit": map[string]any{
				"type":        "integer",
				"description": "Maximum results (default: 50, max: 1000). Silently truncated, newest first — raise before concluding a file doesn't exist.",
			},
		},
		"required": []string{"pattern"},
	}
}

func (t *globTool) Call(argsJSON string) (result string, err error) {
	defer func() {
		if r := recover(); r != nil {
			err = fmt.Errorf("glob: panic: %v", r)
			result = `{"error":"internal tool error"}`
		}
	}()
	var args globArgs
	if err := json.Unmarshal([]byte(argsJSON), &args); err != nil {
		return jsonError("invalid arguments: " + err.Error())
	}
	if args.Pattern == "" {
		return jsonError("pattern is required")
	}
	if args.Path == "" {
		args.Path = "."
	}
	if args.Limit <= 0 {
		args.Limit = maxMatches
	}
	if args.Limit > maxGlobMatches {
		args.Limit = maxGlobMatches
	}

	if err := checkTelegramMediaRead(t.toolCtx(), args.Path); err != nil {
		return jsonError(err.Error())
	}
	if t.restrictToCWD {
		confined, err := confineToCWD(args.Path)
		if err != nil {
			return jsonError(err.Error())
		}
		args.Path = confined
	}

	// Security: resolve directory symlinks — including a symlinked root
	// directory itself (`./link -> ~/.ssh`) — before classifying and prompting.
	classifyTarget := resolveWalkRoot(args.Path)
	risk := danger.ClassifyPath(classifyTarget)
	if err := t.dangerousConfig.CheckOperation(danger.ToolOperation{
		Name: "glob", Resource: classifyTarget, Risk: risk,
	}, nil); err != nil {
		return jsonError(err.Error())
	}

	// Compose per-entry non-interactive risk filtering into confinedGlobSkip so
	// sensitive files under broad roots (e.g. $HOME/.env, ~/.bashrc, *.pem) are
	// excluded BEFORE args.Limit truncation, without triggering interactive
	// prompt storms or re-prompting inside an already-approved sensitive root.
	otherChatMedia := telegramMediaSkipper(t.toolCtx())
	entrySkip := func(p string) bool {
		if otherChatMedia != nil && otherChatMedia(p) {
			return true
		}
		entryRisk := classifyResolvedPath(p)
		action := t.dangerousConfig.ActionFor(entryRisk)
		if action == danger.Deny {
			return true
		}
		if danger.Rank(entryRisk) > danger.Rank(risk) && action != danger.Allow {
			return true
		}
		return false
	}

	paths, err := confinedGlobSkip(args.Path, args.Pattern, args.Limit, true, entrySkip)
	if err != nil {
		return jsonError(fmt.Sprintf("invalid glob %q: %v", args.Pattern, err))
	}

	var matches []globMatch
	for _, p := range paths {
		// Use Lstat so symlinks are not followed to their targets.
		info, err := os.Lstat(p)
		if err != nil {
			continue
		}
		matches = append(matches, globMatch{
			Path:  p,
			Size:  info.Size(),
			IsDir: info.IsDir(),
		})
	}

	// confinedGlobSkip already sorted paths newest-first using os.Lstat, so
	// preserve that order without re-stating symlink targets.

	if len(matches) > 0 {
		contents := make([]string, len(matches))
		for i, m := range matches {
			contents[i] = m.Path
		}
		wrapped := wrapUntrustedBatch(t.toolCtx(), "glob:"+args.Path, nil, contents)
		for i := range matches {
			matches[i].Path = wrapped[i]
		}
	}

	return jsonResult(globResult{Matches: matches})
}

// ── FileInfo Tool ─────────────────────────────────────────────────────
//
// file_info returns metadata about a file or directory without reading
// content. Uses Lstat (does NOT follow symlinks) for the stat call,
// with an O_NOFOLLOW open to atomically confirm the target exists.
// Replaces shell: ls -la / stat / test -f forks.

type fileInfoTool struct {
	ctxTool
	dangerousConfig danger.DangerousConfig
	restrictToCWD   bool // when true, reject paths escaping the working directory
}

func (t *fileInfoTool) Name() string { return "file_info" }

func (t *fileInfoTool) Description() string {
	return `Get file or directory metadata without reading content.
Replaces shell stat / du / ls -l metadata checks — exact bytes + mode.
Returns size, modification time, file mode, and type flags.
Uses Lstat — does NOT follow symlinks.`
}

type fileInfoArgs struct {
	Path string `json:"path"`
}

type fileInfoResult struct {
	Path      string `json:"path"`
	Size      int64  `json:"size"`
	ModTime   string `json:"mod_time"` // ISO8601
	Mode      string `json:"mode"`     // e.g. -rw-r--r--
	IsDir     bool   `json:"is_dir"`
	IsSymlink bool   `json:"is_symlink"`
	IsRegular bool   `json:"is_regular"`
	Error     string `json:"error,omitempty"`
}

func (t *fileInfoTool) Schema() any {
	return map[string]any{
		"type": "object",
		"properties": map[string]any{
			"path": map[string]any{
				"type":        "string",
				"description": "Path to the file or directory to stat. Uses Lstat (does not follow symlinks).",
			},
		},
		"required": []string{"path"},
	}
}

func (t *fileInfoTool) Call(argsJSON string) (result string, err error) {
	defer func() {
		if r := recover(); r != nil {
			err = fmt.Errorf("file_info: panic: %v", r)
			result = `{"error":"internal tool error"}`
		}
	}()
	var args fileInfoArgs
	if err := json.Unmarshal([]byte(argsJSON), &args); err != nil {
		return jsonError("invalid arguments: " + err.Error())
	}
	if args.Path == "" {
		return jsonError("path is required")
	}

	// Path confinement: when restrictToCWD is enabled, reject paths that
	// escape the working directory via ".." traversal or absolute paths.
	if err := checkTelegramMediaRead(t.toolCtx(), args.Path); err != nil {
		return jsonError(err.Error())
	}
	if t.restrictToCWD {
		resolved, err := confineToCWD(args.Path)
		if err != nil {
			return jsonError(err.Error())
		}
		args.Path = resolved
	}

	// Security: classify path. Like every sibling read tool, classification
	// resolves directory symlinks first — file_info through a symlinked
	// dir into /etc must gate on /etc/<name>, not on the harmless-looking
	// workspace path. The unresolved path is still what gets Lstat'ed and
	// reported below (file_info deliberately surfaces the symlink itself).
	resolvedPath, rerr := resolveReadPath(args.Path)
	classifyPath := args.Path
	if rerr == nil {
		classifyPath = resolvedPath
	}
	risk := danger.ClassifyPath(classifyPath)
	if err := t.dangerousConfig.CheckOperation(danger.ToolOperation{
		Name: "file_info", Resource: classifyPath, Risk: risk,
	}, nil); err != nil {
		return jsonError(err.Error())
	}

	// The reported path is wrapped as untrusted on every branch: the Web UI
	// shows this field without its envelope, so it must always have one.
	wrappedPath := func() string { return wrapUntrusted(t.toolCtx(), "file_info:"+args.Path, args.Path) }

	// Lstat — doesn't follow symlinks, tells us if it's a symlink
	lInfo, err := os.Lstat(args.Path)
	if err != nil {
		if os.IsNotExist(err) {
			return jsonResult(fileInfoResult{
				Path:  wrappedPath(),
				Error: fmt.Sprintf("file not found: %s", args.Path),
			})
		}
		return jsonResult(fileInfoResult{
			Path:  wrappedPath(),
			Error: fmt.Sprintf("cannot stat %q: %v", args.Path, err),
		})
	}

	// file_info output originates from the filesystem trust boundary, so
	// the returned path is marked as untrusted.
	return jsonResult(fileInfoResult{
		Path:      wrappedPath(),
		Size:      lInfo.Size(),
		ModTime:   lInfo.ModTime().UTC().Format(time.RFC3339),
		Mode:      lInfo.Mode().String(),
		IsDir:     lInfo.IsDir(),
		IsSymlink: lInfo.Mode()&os.ModeSymlink != 0,
		IsRegular: lInfo.Mode().IsRegular(),
	})
}

// Ensure tools implement odek.Tool
var (
	_ odek.Tool = (*globTool)(nil)
	_ odek.Tool = (*fileInfoTool)(nil)
)
