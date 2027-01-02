// Package resource implements @-prefixed resource discovery and
// inline resolution. When a user types "@path/to/file" or "@sess:id"
// in a prompt, the reference is resolved to its content before the
// LLM sees it.
//
// Resolvers are composable — add a new resolver by implementing the
// Resolver interface and registering it.
package resource

import (
	"cmp"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"slices"
	"sort"
	"strings"
	"syscall"
	"time"
	"unicode/utf8"

	"github.com/BackendStack21/odek/internal/danger"
	"github.com/BackendStack21/odek/internal/pathutil"
	"github.com/BackendStack21/odek/internal/session"
)

// escapeGlob escapes glob metacharacters in s so it is treated as a literal
// string when concatenated into a filepath.Glob pattern.
func escapeGlob(s string) string {
	var b strings.Builder
	for _, r := range s {
		switch r {
		case '\\', '*', '?', '[', ']', '^', '{', '}':
			b.WriteByte('\\')
		}
		b.WriteRune(r)
	}
	return b.String()
}

// maxResourceFileBytes caps how much of a file the @-resource resolver will
// read into memory. It still truncates the returned content to 50 KB, but this
// guard prevents OOM from files larger than 1 MiB.
const maxResourceFileBytes = 1 << 20 // 1 MiB

// maxResourceSearchLimit caps the number of autocomplete results any caller can
// request. This prevents a prompt-injected or attacker-controlled `limit`
// value from forcing an unbounded directory walk / scan.
const maxResourceSearchLimit = 100

// maxResourceQueryLength caps the length of an autocomplete query. Long queries
// are not useful for filename completion and can be abused to construct
// expensive glob patterns or force long walks.
const maxResourceQueryLength = 256

// MaxExpandedPromptBytes bounds the complete prompt after @-references have
// been inlined. Keeping this in the resource package lets CLI and serve share
// the same allocation guard.
const MaxExpandedPromptBytes = 12 << 20

// Resource is a discovered resource returned by a Resolver.
type Resource struct {
	ID      string `json:"id"`     // Full @ reference (e.g. "@src/main.go")
	Type    string `json:"type"`   // "file", "session", "skill"
	Label   string `json:"label"`  // Display label (e.g. "src/main.go")
	Detail  string `json:"detail"` // One-line description (e.g. "Go source, 142 lines")
	Content string `json:"-"`      // Full content (not sent in search results)
}

// A Resolver discovers and loads resources by type.
type Resolver interface {
	// Prefix is the resource prefix (e.g. "sess:" for @sess:...).
	// Empty string means the resolver handles bare @references (like files).
	Prefix() string
	// Search finds resources matching the query. Called for autocomplete.
	Search(ctx context.Context, query string, limit int) ([]Resource, error)
	// Load retrieves the full content of a resource by its full ID (e.g. "@src/main.go").
	Load(ctx context.Context, id string) (string, error)
}

// Registry holds all available resource resolvers.
type Registry struct {
	resolvers []Resolver
}

// NewRegistry creates a resource registry with the given resolvers.
func NewRegistry(resolvers ...Resolver) *Registry {
	return &Registry{resolvers: resolvers}
}

// Search queries all resolvers and merges results.
func (r *Registry) Search(ctx context.Context, query string, limit int) ([]Resource, error) {
	if limit <= 0 {
		limit = 10
	}
	if limit > maxResourceSearchLimit {
		limit = maxResourceSearchLimit
	}
	var results []Resource
	for _, res := range r.resolvers {
		matches, err := res.Search(ctx, query, limit)
		if err != nil {
			continue
		}
		results = append(results, matches...)
	}
	if len(results) > limit {
		results = results[:limit]
	}
	return results, nil
}

// Load resolves a full @reference (e.g. "@src/main.go" or "@sess:abc123")
// to its content by routing to the correct resolver.
func (r *Registry) Load(ctx context.Context, ref string) (string, error) {
	ref = strings.TrimPrefix(ref, "@")
	for _, res := range r.resolvers {
		prefix := res.Prefix()
		if prefix == "" {
			// Bare resolver handles anything not claimed by others
			if !hasPrefixMatch(ref, r.resolvers) {
				return res.Load(ctx, ref)
			}
			continue
		}
		if strings.HasPrefix(ref, prefix) {
			return res.Load(ctx, strings.TrimPrefix(ref, prefix))
		}
	}
	return "", fmt.Errorf("resource: no resolver for %q", ref)
}

func hasPrefixMatch(ref string, resolvers []Resolver) bool {
	for _, res := range resolvers {
		p := res.Prefix()
		if p != "" && strings.HasPrefix(ref, p) {
			return true
		}
	}
	return false
}

// ── @ reference parsing ────────────────────────────────────────────────

// Ref represents a single @reference found in text.
type Ref struct {
	Start int    // Byte offset of "@"
	End   int    // Byte offset after the last character of the reference
	Raw   string // Full matched string including "@"
	Path  string // Content after "@" (e.g. "src/main.go")
}

// refTrailingPunct lists sentence punctuation that is dropped from the end of
// a reference token.
const refTrailingPunct = ".,?!:;"

// ParseRefs extracts all @references from text. A reference starts with
// @ and continues until whitespace, end-of-string, or a closing
// bracket/paren. Sentence punctuation at the end of that token (. , ? ! : ;)
// is not part of the reference.
func ParseRefs(text string) []Ref {
	var refs []Ref
	for i := 0; i < len(text); i++ {
		if text[i] != '@' {
			continue
		}
		// Must have a non-@ character after; a doubled "@@" means the first @
		// does not start a ref — the second one does (pinned by
		// TestParseRefs_DoubleAt: "@@world" yields the ref "@world").
		if i+1 >= len(text) || text[i+1] == '@' {
			continue
		}
		start := i
		i++ // skip @
		// Read until whitespace, EOF, or closing chars
		for i < len(text) {
			ch := text[i]
			if ch == ' ' || ch == '\t' || ch == '\n' || ch == '\r' ||
				ch == ')' || ch == ']' || ch == '}' || ch == ',' || ch == ';' {
				break
			}
			i++
		}
		end := i
		// Trailing sentence punctuation ends the sentence, not the path:
		// "review @main.go." references main.go. Only the run at the end of the
		// token is dropped, and the path keeps at least one character.
		for end-start > 1 && strings.IndexByte(refTrailingPunct, text[end-1]) >= 0 {
			end--
		}
		i = end
		raw := text[start:end]
		if len(raw) <= 1 {
			continue
		}
		refs = append(refs, Ref{
			Start: start,
			End:   end,
			Raw:   raw,
			Path:  raw[1:],
		})
	}
	return refs
}

// ReplaceRefs replaces all @references in text with inline content
// blocks. The resolved map is keyed by the full @reference string
// (e.g. "@src/main.go"). Unresolved references are left as-is.
func ReplaceRefs(text string, resolved map[string]string) string {
	result, err := ReplaceRefsBounded(text, resolved, MaxExpandedPromptBytes)
	if err != nil {
		// Preserve the historical, non-error API. Callers that accept untrusted
		// input should use ReplaceRefsBounded and surface the error.
		return text
	}
	return result
}

// ReplaceRefsBounded replaces references while computing the final size before
// allocating the output. It also writes once, avoiding the quadratic growth of
// repeated append/slice replacement for prompts containing many references.
func ReplaceRefsBounded(text string, resolved map[string]string, maxBytes int) (string, error) {
	refs := ParseRefs(text)
	if len(refs) == 0 {
		if maxBytes > 0 && len(text) > maxBytes {
			return "", fmt.Errorf("resource: expanded prompt exceeds %d bytes", maxBytes)
		}
		return text, nil
	}
	total := len(text)
	blocks := make(map[string]string)
	for _, ref := range refs {
		content, ok := resolved[ref.Raw]
		if !ok || content == "" {
			continue
		}
		block, exists := blocks[ref.Raw]
		if !exists {
			block = fmt.Sprintf("\n\n--- %s ---\n%s\n--- end %s ---\n", ref.Raw, content, ref.Raw)
			blocks[ref.Raw] = block
		}
		total += len(block) - (ref.End - ref.Start)
		if maxBytes > 0 && total > maxBytes {
			return "", fmt.Errorf("resource: expanded prompt exceeds %d bytes", maxBytes)
		}
	}
	if maxBytes > 0 && len(text) > maxBytes {
		return "", fmt.Errorf("resource: expanded prompt exceeds %d bytes", maxBytes)
	}
	var b strings.Builder
	b.Grow(total)
	last := 0
	for _, ref := range refs {
		block, ok := blocks[ref.Raw]
		if !ok {
			continue
		}
		b.WriteString(text[last:ref.Start])
		b.WriteString(block)
		last = ref.End
	}
	b.WriteString(text[last:])
	return b.String(), nil
}

// ── File resolver ──────────────────────────────────────────────────────

// FileResolver resolves @path/to/file references by glob-matching
// against a root directory.
type FileResolver struct {
	root string
}

// NewFileResolver creates a file resolver rooted at the given directory.
func NewFileResolver(root string) *FileResolver {
	return &FileResolver{root: root}
}

func (f *FileResolver) Prefix() string { return "" } // bare references

func (f *FileResolver) Search(ctx context.Context, query string, limit int) ([]Resource, error) {
	if query == "" {
		return nil, nil
	}
	if len(query) > maxResourceQueryLength {
		return nil, fmt.Errorf("resource: search query too long (max %d)", maxResourceQueryLength)
	}

	// Reject traversal attempts before touching the filesystem. A query is a
	// bare filename/prefix for autocomplete, not a path expression.
	if err := validateSearchQuery(query); err != nil {
		return nil, err
	}

	// Escape glob metacharacters so the query is treated as a literal prefix.
	// Without this, a query like "foo*bar" would expand into an unintended glob.
	safeQuery := escapeGlob(query)

	// Try exact match first
	pattern := filepath.Join(f.root, safeQuery)
	matches, err := filepath.Glob(pattern + "*")
	if err != nil {
		return nil, nil
	}

	// If no match, try recursive by walking the directory tree
	if len(matches) == 0 {
		matches = f.walkAndMatch(ctx, safeQuery, limit)
	}

	// Resolve the root once so every match can be confined to it.
	absRoot, err := filepath.Abs(f.root)
	if err != nil {
		return nil, nil
	}
	absRoot = filepath.Clean(absRoot)
	rootPrefix := absRoot
	if !strings.HasSuffix(rootPrefix, string(os.PathSeparator)) {
		rootPrefix += string(os.PathSeparator)
	}

	var resources []Resource
	for _, match := range matches {
		if len(resources) >= limit {
			break
		}
		cleanMatch, merr := pathutil.CleanAbs(match)
		if merr != nil || (cleanMatch != absRoot && !strings.HasPrefix(cleanMatch, rootPrefix)) {
			continue
		}
		if !pathutil.WithinRoot(absRoot, cleanMatch) {
			continue
		}
		if protectedTarget(f.root, pathutil.ResolveDirSymlinks(cleanMatch)) {
			continue
		}
		rel, _ := filepath.Rel(f.root, cleanMatch)
		// Use Lstat so that symlinks do not leak metadata from their targets.
		info, err := os.Lstat(cleanMatch)
		if err != nil {
			continue
		}
		if info.IsDir() {
			continue
		}
		detail := describeFile(info)
		resources = append(resources, Resource{
			ID:     "@" + rel,
			Type:   "file",
			Label:  rel,
			Detail: detail,
		})
	}
	return resources, nil
}

// maxMatchedFiles bounds how much of a large tree Match looks at.
const maxMatchedFiles = 50000

// Match lists the files whose path contains query in any case, those first
// whose name begins with it. Unlike Search it takes a part of a path, and
// everything matches an empty query, the files at the top coming first. It
// only reads directories below the root, follows no symbolic links, and leaves
// out what Load refuses to read.
func (f *FileResolver) Match(ctx context.Context, query string, limit int) ([]Resource, error) {
	if len(query) > maxResourceQueryLength {
		return nil, fmt.Errorf("resource: search query too long (max %d)", maxResourceQueryLength)
	}
	limit = max(1, min(limit, maxResourceSearchLimit))
	query = strings.ToLower(query)
	type hit struct {
		rel  string
		rank int
	}
	better := func(a, b hit) int {
		return cmp.Or(a.rank-b.rank, strings.Count(a.rel, "/")-strings.Count(b.rel, "/"), len(a.rel)-len(b.rel), strings.Compare(a.rel, b.rel))
	}
	var hits []hit
	seen := 0
	err := filepath.WalkDir(f.root, func(path string, d os.DirEntry, err error) error {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		if seen++; seen > maxMatchedFiles {
			return filepath.SkipAll
		}
		if err != nil {
			return nil // what cannot be read has nothing to offer
		}
		if d.IsDir() {
			if path != f.root && skipDir(d.Name()) {
				return filepath.SkipDir
			}
			return nil
		}
		if !d.Type().IsRegular() {
			return nil
		}
		rel, err := filepath.Rel(f.root, path)
		if err != nil {
			return nil
		}
		rel = filepath.ToSlash(rel)
		low := strings.ToLower(rel)
		name := low[strings.LastIndexByte(low, '/')+1:]
		rank := 3
		switch {
		case strings.HasPrefix(name, query):
			rank = 0
		case strings.HasPrefix(low, query):
			rank = 1
		case strings.Contains(name, query):
			rank = 2
		case !strings.Contains(low, query):
			return nil
		}
		hits = append(hits, hit{rel, rank})
		return nil
	})
	if err != nil {
		return nil, err
	}
	slices.SortFunc(hits, better)
	var found []Resource
	for _, h := range hits {
		if len(found) == limit {
			break
		}
		path := filepath.Join(f.root, h.rel)
		info, err := os.Lstat(path)
		if err != nil || protectedTarget(f.root, pathutil.ResolveDirSymlinks(path)) {
			continue
		}
		found = append(found, Resource{ID: "@" + h.rel, Type: "file", Label: h.rel, Detail: describeFile(info)})
	}
	return found, nil
}

// validateSearchQuery rejects queries that could escape the configured root.
// Search queries are autocomplete prefixes, not filesystem paths.
func validateSearchQuery(query string) error {
	if filepath.IsAbs(query) {
		return fmt.Errorf("resource: search query must not be an absolute path")
	}
	if strings.Contains(query, "..") {
		return fmt.Errorf("resource: search query must not contain parent references")
	}
	if strings.ContainsAny(query, "/\\") {
		return fmt.Errorf("resource: search query must not contain path separators")
	}
	return nil
}

// protectedTarget reports whether path is one @-references must neither read
// nor advertise: odek trust anchors, home credential directories, shell rc
// files, credential-shaped file names and system secret files.
func protectedTarget(root, path string) bool {
	resolvedRoot := pathutil.ResolveDirSymlinks(root)
	if abs, err := pathutil.CleanAbs(root); err == nil {
		if eval, err := filepath.EvalSymlinks(abs); err == nil {
			resolvedRoot = eval
		}
	}
	return danger.IsSensitiveReadPath(resolvedRoot, path)
}

func (f *FileResolver) Load(ctx context.Context, id string) (string, error) {
	// Reject absolute paths and traversal segments before touching the
	// filesystem so untrusted @-references cannot probe paths outside f.root.
	if id == "" || filepath.IsAbs(id) || strings.Contains(id, "..") || !filepath.IsLocal(id) {
		return "", fmt.Errorf("resource: path %q is outside root", id)
	}
	absRoot, err := pathutil.CleanAbs(f.root)
	if err != nil {
		return "", err
	}
	// id is the path after @ (e.g. "src/main.go")
	target := filepath.Clean(filepath.Join(absRoot, id))
	rootPrefix := absRoot
	if !strings.HasSuffix(rootPrefix, string(os.PathSeparator)) {
		rootPrefix += string(os.PathSeparator)
	}
	if target != absRoot && !strings.HasPrefix(target, rootPrefix) {
		return "", fmt.Errorf("resource: path %q is outside root", id)
	}

	// Security: resolve symlinks in the directory components of the path and
	// verify the resolved location stays within the root. This prevents an
	// attacker from using a symlinked directory inside the workspace (e.g.
	// workspace/link -> /etc) to read files outside the workspace via
	// @link/passwd. The final path component is left unresolved so the
	// O_NOFOLLOW open below still rejects symlink final components.
	resolvedTarget := pathutil.ResolveDirSymlinks(target)
	if !pathutil.WithinRoot(f.root, resolvedTarget) {
		return "", fmt.Errorf("resource: path %q is outside root", id)
	}

	// An @-reference expands into the prompt with no approval step, so it
	// must not read what the file tools gate: odek's trust anchors under
	// ~/.odek (secrets, config, sessions, ...), credential files and other
	// system-sensitive paths. This matters when the workspace is $HOME.
	if protectedTarget(f.root, resolvedTarget) {
		return "", fmt.Errorf("resource: %q is a protected path and cannot be referenced", id)
	}

	// Open confined to the resolved root via os.OpenRoot so an intermediate
	// directory component cannot be swapped to a symlink between the check
	// above and the open (eliminating the TOCTOU window that plain O_NOFOLLOW
	// leaves on non-final path segments). O_NONBLOCK prevents blocking on a
	// FIFO before Stat verifies IsRegular.
	resolvedRoot := absRoot
	if eval, evalErr := filepath.EvalSymlinks(absRoot); evalErr == nil {
		resolvedRoot = eval
	}
	rel, err := filepath.Rel(resolvedRoot, resolvedTarget)
	if err != nil || !filepath.IsLocal(rel) {
		return "", fmt.Errorf("resource: path %q is outside root", id)
	}
	rootDir, err := os.OpenRoot(resolvedRoot)
	if err != nil {
		return "", err
	}
	defer rootDir.Close()

	fd, err := rootDir.OpenFile(rel, os.O_RDONLY|syscall.O_NOFOLLOW|syscall.O_NONBLOCK, 0)
	if err != nil {
		return "", err
	}
	defer fd.Close()

	info, err := fd.Stat()
	if err != nil {
		return "", err
	}
	if !info.Mode().IsRegular() {
		return "", fmt.Errorf("resource: %q is not a regular file", id)
	}
	if info.Size() > maxResourceFileBytes {
		return "", fmt.Errorf("resource: file too large (%d bytes, max %d)", info.Size(), maxResourceFileBytes)
	}

	data, err := io.ReadAll(io.LimitReader(fd, maxResourceFileBytes+1))
	if err != nil {
		return "", err
	}
	if len(data) > maxResourceFileBytes {
		return "", fmt.Errorf("resource: file grew beyond size cap")
	}

	// Truncate at 50KB to avoid context overflow
	maxSize := 50 * 1024
	content := string(data)
	if len(content) > maxSize {
		// Back up to a rune boundary so a multi-byte sequence straddling the
		// limit is dropped whole instead of leaving invalid UTF-8.
		cut := maxSize
		for cut > 0 && !utf8.RuneStart(content[cut]) {
			cut--
		}
		content = content[:cut] + "\n... [truncated at 50KB]"
	}

	return content, nil
}

func (f *FileResolver) walkAndMatch(ctx context.Context, searchTerm string, limit int) []string {
	base := f.root

	// The searchTerm has already been validated as a safe literal prefix, but
	// unescape the glob backslashes so the substring match works on real paths.
	literalTerm := strings.ReplaceAll(searchTerm, "\\", "")

	// Only the shortest paths can be returned, so keep a bounded, ordered
	// window instead of collecting and sorting every match. Slack covers
	// matches the caller later drops (vanished files).
	keep := limit * 2
	if keep < 16 {
		keep = 16
	}
	results := make([]string, 0, keep)
	_ = filepath.WalkDir(base, func(path string, d os.DirEntry, err error) error {
		if ctx != nil && ctx.Err() != nil {
			return filepath.SkipAll
		}
		if err != nil {
			return nil
		}
		// Skip symlinks — resource resolver uses O_NOFOLLOW on Load,
		// so symlinks are unreadable anyway. Skip symlinked directories
		// entirely so traversal cannot follow them.
		if d.Type()&os.ModeSymlink != 0 {
			if d.IsDir() {
				return filepath.SkipDir
			}
			return nil
		}
		if d.IsDir() {
			if skipDir(d.Name()) {
				return filepath.SkipDir
			}
			return nil
		}
		if !strings.Contains(relSuffix(base, path), literalTerm) {
			return nil
		}
		// Insert keeping ascending length order; ties keep walk order.
		if len(results) == keep && len(path) >= len(results[keep-1]) {
			return nil
		}
		i := sort.Search(len(results), func(i int) bool { return len(results[i]) > len(path) })
		if len(results) < keep {
			results = append(results, "")
		}
		copy(results[i+1:], results[i:])
		results[i] = path
		return nil
	})
	return results
}

// relSuffix returns path relative to base without allocating when path was
// produced by walking base, falling back to filepath.Rel otherwise.
func relSuffix(base, path string) string {
	if base != "." && strings.HasPrefix(path, base) {
		rest := path[len(base):]
		if rest == "" {
			return ""
		}
		if rest[0] == filepath.Separator {
			return rest[1:]
		}
		if strings.HasSuffix(base, string(filepath.Separator)) {
			return rest
		}
	}
	rel, _ := filepath.Rel(base, path)
	return rel
}

// skipDir returns true for directories that should be excluded from
// recursive file searches (.git, node_modules, vendor, etc.).
func skipDir(name string) bool {
	switch name {
	case ".git", "node_modules", "vendor", ".venv", "__pycache__", "target", "dist", "build", ".next":
		return true
	}
	return false
}

func describeFile(info os.FileInfo) string {
	size := info.Size()
	switch {
	case size < 1024:
		return fmt.Sprintf("%d B", size)
	case size < 1024*1024:
		return fmt.Sprintf("%.1f KB", float64(size)/1024)
	default:
		return fmt.Sprintf("%.1f MB", float64(size)/(1024*1024))
	}
}

// ── Session resolver ───────────────────────────────────────────────────

// SessionResolver resolves @sess:id references from a session store.
type SessionResolver struct {
	dir string // ~/.odek/sessions/
}

// NewSessionResolver creates a session resolver.
func NewSessionResolver(sessionDir string) *SessionResolver {
	return &SessionResolver{dir: sessionDir}
}

func (s *SessionResolver) Prefix() string { return "sess:" }

func (s *SessionResolver) Search(ctx context.Context, query string, limit int) ([]Resource, error) {
	query = strings.TrimPrefix(strings.TrimPrefix(strings.TrimSpace(query), "@"), "sess:")
	entries, err := os.ReadDir(s.dir)
	if err != nil {
		return nil, err
	}

	var resources []Resource
	for _, e := range entries {
		if len(resources) >= limit {
			break
		}
		if e.IsDir() || e.Type()&os.ModeSymlink != 0 || !strings.HasSuffix(e.Name(), ".json") {
			continue
		}
		id := strings.TrimSuffix(e.Name(), ".json")
		// Session directories can contain auxiliary JSON (indexes, plans,
		// metadata). Only advertise files that decode as a session with the
		// same validated ID.
		if err := session.ValidateSessionID(id); err != nil {
			continue
		}
		if query != "" && !strings.Contains(id, query) {
			continue
		}
		path := filepath.Join(s.dir, e.Name())
		fd, openErr := os.OpenFile(path, os.O_RDONLY|syscall.O_NOFOLLOW|syscall.O_NONBLOCK, 0)
		if openErr != nil {
			continue
		}
		info, statErr := fd.Stat()
		if statErr != nil || !info.Mode().IsRegular() || info.Size() > maxResourceFileBytes {
			fd.Close()
			continue
		}
		gotID, probeOK := probeSessionID(io.LimitReader(fd, maxResourceFileBytes+1))
		fd.Close()
		if !probeOK || gotID != id {
			continue
		}
		if query == "" || strings.Contains(id, query) {
			info, _ := e.Info()
			detail := "session"
			if info != nil {
				detail = fmt.Sprintf("updated %s ago", formatDuration(time.Since(info.ModTime())))
			}
			resources = append(resources, Resource{
				ID:     "@sess:" + id,
				Type:   "session",
				Label:  id,
				Detail: detail,
			})
		}
	}
	return resources, nil
}

// probeSessionID streams the top-level object of a session file and returns
// its "id" field without decoding the (potentially huge) message history that
// follows it.
func probeSessionID(r io.Reader) (string, bool) {
	dec := json.NewDecoder(r)
	if tok, err := dec.Token(); err != nil || tok != json.Delim('{') {
		return "", false
	}
	for dec.More() {
		tok, err := dec.Token()
		key, ok := tok.(string)
		if err != nil || !ok {
			return "", false
		}
		if key == "id" {
			var id string
			if dec.Decode(&id) != nil {
				return "", false
			}
			return id, true
		}
		var skip json.RawMessage
		if dec.Decode(&skip) != nil {
			return "", false
		}
	}
	return "", false
}

func (s *SessionResolver) Load(ctx context.Context, id string) (string, error) {
	// id is the session ID (without "sess:" prefix)
	// Security: validate session ID to prevent path traversal.
	if err := session.ValidateSessionID(id); err != nil {
		return "", fmt.Errorf("resource: invalid session ID: %w", err)
	}

	// Same hardening as FileResolver.Load: resolve symlinks in the path and
	// refuse anything that escapes the sessions dir — a planted symlink
	// (sessions/x.json -> ~/.ssh/id_ed25519) must not inline arbitrary
	// files into model context. Open through os.OpenRoot with O_NOFOLLOW to
	// enforce root containment and reject symlinked final components without
	// an Lstat/open TOCTOU.
	name := filepath.Base(id + ".json")
	if name != id+".json" || strings.ContainsAny(id, "/\\") || strings.Contains(id, "..") {
		return "", fmt.Errorf("resource: invalid session ID: %q", id)
	}
	resolvedDir, dirErr := filepath.EvalSymlinks(s.dir)
	if dirErr != nil {
		return "", dirErr
	}
	root, err := os.OpenRoot(resolvedDir)
	if err != nil {
		return "", err
	}
	defer root.Close()
	if info, lerr := root.Lstat(name); lerr != nil {
		return "", lerr
	} else if !info.Mode().IsRegular() {
		return "", fmt.Errorf("resource: session file is not a regular file")
	}
	fd, err := root.OpenFile(name, os.O_RDONLY|syscall.O_NOFOLLOW|syscall.O_NONBLOCK, 0)
	if err != nil {
		return "", err
	}
	defer fd.Close()
	info, err := fd.Stat()
	if err != nil {
		return "", err
	}
	if !info.Mode().IsRegular() {
		return "", fmt.Errorf("resource: session file is not a regular file")
	}
	if info.Size() > maxResourceFileBytes {
		return "", fmt.Errorf("resource: session file too large (%d bytes, max %d)", info.Size(), maxResourceFileBytes)
	}
	data, err := io.ReadAll(io.LimitReader(fd, maxResourceFileBytes+1))
	if err != nil {
		return "", err
	}
	if len(data) > maxResourceFileBytes {
		return "", fmt.Errorf("resource: session file grew beyond size cap")
	}

	// Allowlist the transcript fields. In particular AuthToken and all other
	// session metadata must never enter model context through @sess refs.
	var transcript struct {
		ID       string          `json:"id"`
		Messages json.RawMessage `json:"messages"`
	}
	if err := json.Unmarshal(data, &transcript); err != nil || transcript.ID == "" {
		return "", fmt.Errorf("resource: invalid session transcript")
	}
	if len(transcript.Messages) == 0 {
		transcript.Messages = json.RawMessage("[]")
	}
	out, err := json.Marshal(transcript)
	if err != nil {
		return "", err
	}
	return string(out), nil
}

func formatDuration(d time.Duration) string {
	switch {
	case d < time.Minute:
		return "just now"
	case d < time.Hour:
		return fmt.Sprintf("%dm", int(d.Minutes()))
	case d < 24*time.Hour:
		return fmt.Sprintf("%dh", int(d.Hours()))
	default:
		return fmt.Sprintf("%dd", int(d.Hours()/24))
	}
}
