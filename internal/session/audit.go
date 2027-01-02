// Package session — audit subsystem.
//
// The audit log records every time the agent ingested externally-
// sourced content (a fetched page, a file outside the working
// directory, an MCP tool response, etc.) along with a heuristic
// `suspicious_divergence` flag for turns where the agent's tool calls
// reference resources that did not appear in the user's preceding
// message. Together they let a user retroactively spot prompt-
// injection attempts that influenced an agent run.
//
// The audit log is local-only; nothing in this package transmits or
// uploads it.

package session

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"sync"
	"syscall"
	"time"
	"unicode/utf8"

	"github.com/BackendStack21/odek/internal/diagnostics"
	"github.com/BackendStack21/odek/internal/fsatomic"
	"github.com/BackendStack21/odek/internal/redact"
)

// AuditIngest records that the agent ingested an untrusted-source
// content blob at the given turn.
type AuditIngest struct {
	Turn        int       `json:"turn"`
	Source      string    `json:"source"`              // e.g. "https://x", "/abs/path", "mcp:server:tool"
	ContentHash string    `json:"content_hash"`        // sha256 of the ingested body (first 16 hex)
	Resources   []string  `json:"resources,omitempty"` // bounded resource indicators for divergence correlation
	At          time.Time `json:"at"`
}

// AuditTurn records the per-turn divergence assessment.
type AuditTurn struct {
	Turn                 int      `json:"turn"`
	UserMessage          string   `json:"user_message"`
	ToolCalls            []string `json:"tool_calls"`                    // names of tools called this turn
	NovelResources       []string `json:"novel_resources,omitempty"`     // resources referenced by tools but not by user
	UntrustedResources   []string `json:"untrusted_resources,omitempty"` // resources from untrusted content that were later referenced
	IngestedUntrusted    bool     `json:"ingested_untrusted"`
	SuspiciousDivergence bool     `json:"suspicious_divergence"`
}

// AuditEscalation records a tool call the agent loop escalated because an
// argument reused a span (URL, host, path or opaque token) recorded from
// untrusted content, and the principal's decision.
type AuditEscalation struct {
	Turn     int       `json:"turn"`
	Tool     string    `json:"tool"`
	Kind     string    `json:"kind"`     // url, host, path or token
	Span     string    `json:"span"`     // the reused span (bounded, redacted)
	Source   string    `json:"source"`   // where the span was first seen
	Resource string    `json:"resource"` // the escalated command, path or URL (bounded, redacted)
	Approved bool      `json:"approved"`
	At       time.Time `json:"at"`
}

// AuditLog is the per-session aggregate.
type AuditLog struct {
	SessionID   string            `json:"session_id"`
	Ingests     []AuditIngest     `json:"ingests"`
	Turns       []AuditTurn       `json:"turns"`
	Escalations []AuditEscalation `json:"escalations,omitempty"`
}

// AuditStore manages per-session audit logs under <dir>/audit/.
type AuditStore struct {
	mu  sync.Mutex
	dir string
	// requireSession makes appends conditional on the session file still
	// existing, checked under the per-directory lock Remove also takes.
	requireSession bool
	// validated remembers, per session id, the file state the last
	// successful append left behind. While the file still matches (same
	// inode, regular file, same size and mtime) the JSONL form and a clean
	// tail are already known, so the next append skips the full-file
	// validation.
	validated map[string]auditFileState
}

// auditFileState is the identity of an audit file right after an append.
type auditFileState struct {
	info os.FileInfo
	size int64
}

// auditDirLocks serialises appends and removals per audit directory across
// every AuditStore instance (Store.Delete removes logs through its own
// instance, so the per-instance mutex alone cannot order them).
var auditDirLocks sync.Map // audit dir -> *sync.Mutex

func lockAuditDir(dir string) func() {
	v, _ := auditDirLocks.LoadOrStore(dir, &sync.Mutex{})
	m := v.(*sync.Mutex)
	m.Lock()
	return m.Unlock
}

// RequireSessionFile makes the store drop appends for sessions whose session
// file no longer exists, so a turn unwinding after Delete cannot re-create
// the audit log. For stores whose ids are real sessions only.
func (s *AuditStore) RequireSessionFile() *AuditStore {
	s.requireSession = true
	return s
}

// NewAuditStore returns a store rooted at dir; the audit subdir is
// created on first write.
func NewAuditStore(dir string) *AuditStore {
	return &AuditStore{dir: filepath.Join(dir, "audit")}
}

// Remove deletes the audit log for a session, including the legacy JSON file
// and any quarantined corrupt copies. A missing log is not an error.
func (s *AuditStore) Remove(sessionID string) error {
	if err := ValidateSessionID(sessionID); err != nil {
		return err
	}
	defer lockAuditDir(s.dir)()
	s.mu.Lock()
	defer s.mu.Unlock()
	base := filepath.Join(s.dir, sessionID+".json")
	delete(s.validated, sessionID)
	var firstErr error
	if err := os.Remove(base); err != nil && !os.IsNotExist(err) {
		firstErr = err
	}
	// Quarantined sidecars are matched by exact name prefix, never by a
	// glob built from the id: a session id may contain glob metacharacters.
	prefix := sessionID + ".json.corrupt-"
	entries, err := os.ReadDir(s.dir)
	if err != nil {
		if os.IsNotExist(err) {
			return firstErr
		}
		if firstErr == nil {
			firstErr = err
		}
		return firstErr
	}
	for _, e := range entries {
		if e.IsDir() || !strings.HasPrefix(e.Name(), prefix) {
			continue
		}
		if err := os.Remove(filepath.Join(s.dir, e.Name())); err != nil && !os.IsNotExist(err) && firstErr == nil {
			firstErr = err
		}
	}
	return firstErr
}

func boundedAuditResources(content string) []string {
	// Redact the whole body before extracting tokens: context-dependent
	// patterns (key=value secrets, PEM bodies) stop matching once a token is
	// cut out of its line, and the resource regex splits secrets at '/'.
	resources := ResourcesIn(redact.RedactSecrets(content))
	if len(resources) > 64 {
		resources = resources[:64]
	}
	for i := range resources {
		resources[i] = redact.RedactSecrets(resources[i])
		if len(resources[i]) > 512 {
			resources[i] = resources[i][:512]
		}
	}
	return resources
}

// auditReadError marks a failed audit-log READ (permissions, I/O) as distinct
// from a corrupt-log unmarshal failure. Reads must abort mutations so a
// transient error cannot cause the next save to overwrite history.
type auditReadError struct{ err error }

func (e auditReadError) Error() string { return e.err.Error() }
func (e auditReadError) Unwrap() error { return e.err }

// RecordIngest appends an ingest entry for a session. The log is stored
// as append-only JSONL (one record per line) so an ingest never rewrites
// existing history; legacy whole-file JSON logs are migrated on first
// write. The source and resource indicators are redacted with the same
// secret patterns session saves use; the content hash covers the raw body.
func (s *AuditStore) RecordIngest(sessionID string, turn int, source, content string) error {
	if err := ValidateSessionID(sessionID); err != nil {
		return err
	}
	sum := sha256.Sum256([]byte(content))
	rec := AuditIngest{
		Turn:        turn,
		Source:      redact.RedactSecrets(source),
		ContentHash: hex.EncodeToString(sum[:8]),
		Resources:   boundedAuditResources(content),
		At:          time.Now().UTC(),
	}
	return s.appendRecord(sessionID, auditRecord{Type: auditTypeIngest, Ingest: &rec})
}

// RecordTurn appends a turn assessment for a session. The user message and
// the resource lists are redacted before they are written, as session saves
// redact the task and message content.
func (s *AuditStore) RecordTurn(sessionID string, turn AuditTurn) error {
	if err := ValidateSessionID(sessionID); err != nil {
		return err
	}
	turn.UserMessage = redact.RedactSecrets(turn.UserMessage)
	turn.NovelResources = redactAuditList(turn.NovelResources)
	turn.UntrustedResources = redactAuditList(turn.UntrustedResources)
	return s.appendRecord(sessionID, auditRecord{Type: auditTypeTurn, Turn: &turn})
}

// auditEscalationFieldMax bounds each free-text field of an escalation record.
const auditEscalationFieldMax = 512

// RecordEscalation appends an untrusted-args escalation for a session. Every
// free-text field is redacted and bounded before it is written.
func (s *AuditStore) RecordEscalation(sessionID string, esc AuditEscalation) error {
	if err := ValidateSessionID(sessionID); err != nil {
		return err
	}
	bound := func(v string) string {
		v = redact.RedactSecrets(v)
		if len(v) > auditEscalationFieldMax {
			cut := auditEscalationFieldMax
			for cut > 0 && !utf8.RuneStart(v[cut]) {
				cut--
			}
			v = v[:cut]
		}
		return v
	}
	esc.Tool = bound(esc.Tool)
	esc.Kind = bound(esc.Kind)
	esc.Span = bound(esc.Span)
	esc.Source = bound(esc.Source)
	esc.Resource = bound(esc.Resource)
	if esc.At.IsZero() {
		esc.At = time.Now().UTC()
	}
	return s.appendRecord(sessionID, auditRecord{Type: auditTypeEscalation, Escalation: &esc})
}

// redactAuditList returns a redacted copy of list; the caller's slice is
// never modified.
func redactAuditList(list []string) []string {
	if len(list) == 0 {
		return list
	}
	out := make([]string, len(list))
	for i, v := range list {
		out[i] = redact.RedactSecrets(v)
	}
	return out
}

// Audit record types. Every record the store can write is listed in
// auditRecordTypes; the JSONL validator and the legacy-format discriminator
// derive their accepted set from it, so a new type is accepted on reopen as
// soon as it is added here.
const (
	auditTypeIngest     = "ingest"
	auditTypeTurn       = "turn"
	auditTypeEscalation = "escalation"
)

var auditRecordTypes = []string{auditTypeIngest, auditTypeTurn, auditTypeEscalation}

func knownAuditRecordType(t string) bool {
	for _, k := range auditRecordTypes {
		if t == k {
			return true
		}
	}
	return false
}

// auditRecord is one JSONL line: a typed envelope around the per-record
// payloads. Exactly one payload field is set per record.
type auditRecord struct {
	Type   string       `json:"type"`
	Turn   *AuditTurn   `json:"turn,omitempty"`
	Ingest *AuditIngest `json:"ingest,omitempty"`
	// Escalation is set on "escalation" records.
	Escalation *AuditEscalation `json:"escalation,omitempty"`
}

// Load returns the audit log for a session, or empty if not present.
func (s *AuditStore) Load(sessionID string) (AuditLog, error) {
	if err := ValidateSessionID(sessionID); err != nil {
		return AuditLog{}, err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.loadLocked(sessionID)
}

// appendRecord appends one JSONL record to the session's audit log,
// migrating legacy whole-file JSON on the way. Reads abort the append on
// transient I/O errors; a torn trailing line (crash mid-append) is
// salvaged by rewriting only the damaged tail.
//
// Durability note: appends are O_APPEND writes without fsync — a process
// crash cannot tear the OS buffer (line writes are single small appends),
// but an OS crash may lose the most recent records. The JSONL form
// preserves the full prior trail either way; this is the same trade-off
// the events stream documents for its group-commit window.
func (s *AuditStore) appendRecord(sessionID string, rec auditRecord) error {
	defer lockAuditDir(s.dir)()
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.requireSession {
		if _, err := os.Stat(filepath.Join(filepath.Dir(s.dir), sessionID+".json")); err != nil {
			return nil // the session is gone; nothing to record
		}
	}
	if err := os.MkdirAll(s.dir, 0700); err != nil {
		return err
	}
	path := filepath.Join(s.dir, sessionID+".json")

	// Steady state: the file is exactly as our previous append left it, so
	// it is already known to be JSONL with a clean tail. Append directly.
	if fi, err := os.Lstat(path); err == nil && s.stillValidated(sessionID, fi) {
		return s.appendLine(sessionID, path, fi.Size(), rec, false)
	}
	delete(s.validated, sessionID)

	// Probe the existing file. A read failure other than NotExist must
	// surface so a transient error cannot cause history loss.
	legacy := false
	var preSize int64
	if fi, err := os.Lstat(path); err != nil {
		if !os.IsNotExist(err) {
			err := auditReadError{err}
			diagnostics.Report("audit", "read", sessionID, err)
			return err
		}
	} else if fi.Mode()&os.ModeSymlink != 0 {
		// A symlink planted at the log path must never be followed: write
		// the record via atomic rename, which replaces the directory entry
		// with a fresh regular file and leaves the symlink's target intact.
		line, err := json.Marshal(rec)
		if err != nil {
			return err
		}
		if err := fsatomic.WriteFile(path, append(line, '\n'), 0600); err != nil {
			diagnostics.Report("audit", "save", sessionID, err)
			return err
		}
		return nil
	} else if !fi.Mode().IsRegular() {
		err := auditReadError{errAuditUnreadableTarget}
		diagnostics.Report("audit", "read", sessionID, err)
		return err
	} else if data, err := auditReadFile(path); err == nil {
		preSize = int64(len(data))
		legacy = isLegacyAuditJSON(data)
		if !legacy {
			// Validate the JSONL tail. A torn LAST line (crash mid-append)
			// is salvageable: appending after it keeps the valid prefix and
			// Load skips the fragment. Corruption anywhere else (or a
			// wholly unparseable file) is forensic evidence — preserve it
			// aside and start a fresh log rather than append behind it.
			if corrupted := corruptJSONLIndex(data); corrupted {
				s.preserveCorruptLocked(sessionID)
				preSize = 0
			}
		}
	} else {
		// Read of an existing file failed (permissions, I/O): abort rather
		// than risk clobbering history.
		err := auditReadError{err}
		diagnostics.Report("audit", "read", sessionID, err)
		return err
	}

	if legacy {
		// Legacy pretty-printed file: migrate by decoding and re-emitting
		// every record as JSONL (atomic replace), then append the new one.
		data, err := auditReadFile(path)
		if err != nil {
			return err
		}
		var old AuditLog
		if err := json.Unmarshal(data, &old); err != nil {
			s.preserveCorruptLocked(sessionID)
			preSize = 0
		} else {
			var buf bytes.Buffer
			enc := json.NewEncoder(&buf)
			writeRecords := func() error {
				for i := range old.Ingests {
					if err := enc.Encode(auditRecord{Type: auditTypeIngest, Ingest: &old.Ingests[i]}); err != nil {
						return err
					}
				}
				for i := range old.Turns {
					if err := enc.Encode(auditRecord{Type: auditTypeTurn, Turn: &old.Turns[i]}); err != nil {
						return err
					}
				}
				for i := range old.Escalations {
					if err := enc.Encode(auditRecord{Type: auditTypeEscalation, Escalation: &old.Escalations[i]}); err != nil {
						return err
					}
				}
				return enc.Encode(rec)
			}
			if err := writeRecords(); err != nil {
				return err
			}
			if err := fsatomic.WriteFile(path, buf.Bytes(), 0600); err != nil {
				diagnostics.Report("audit", "save", sessionID, err)
				return err
			}
			return nil
		}
	}

	return s.appendLine(sessionID, path, preSize, rec, true)
}

// stillValidated reports whether fi is the regular file the last append left
// behind for sessionID.
func (s *AuditStore) stillValidated(sessionID string, fi os.FileInfo) bool {
	v, ok := s.validated[sessionID]
	return ok && fi.Mode().IsRegular() && fi.Size() == v.size && fi.ModTime().Equal(v.info.ModTime()) && os.SameFile(fi, v.info)
}

// appendLine writes rec as one JSONL line. With checkTail it first repairs a
// torn tail (a crash mid-append left a fragment with no final newline) so the
// new record starts on a fresh line. preSize is the file size before the
// write; a successful append that grew the file by exactly the line length is
// remembered so the next append can skip validation.
func (s *AuditStore) appendLine(sessionID, path string, preSize int64, rec auditRecord, checkTail bool) error {
	line, err := json.Marshal(rec)
	if err != nil {
		return err
	}
	line = append(line, '\n')
	if checkTail {
		// Any tail without a final newline gets one first: a torn fragment
		// then stays its own (skipped) line, and a complete record that merely
		// lost its terminator is not merged with the new one.
		if tail, err := auditReadFile(path); err == nil && len(tail) > 0 && tail[len(tail)-1] != '\n' {
			line = append([]byte{'\n'}, line...)
		}
	}
	f, err := os.OpenFile(path, os.O_APPEND|os.O_CREATE|os.O_WRONLY|syscall.O_NOFOLLOW|syscall.O_NONBLOCK, 0600)
	if err != nil {
		diagnostics.Report("audit", "append", sessionID, err)
		return err
	}
	if fi, serr := f.Stat(); serr != nil {
		f.Close()
		diagnostics.Report("audit", "append", sessionID, serr)
		return serr
	} else if !fi.Mode().IsRegular() {
		f.Close()
		diagnostics.Report("audit", "append", sessionID, errAuditUnreadableTarget)
		return errAuditUnreadableTarget
	}
	if _, err := f.Write(line); err != nil {
		f.Close()
		diagnostics.Report("audit", "append", sessionID, err)
		return err
	}
	st, statErr := f.Stat()
	if err := f.Close(); err != nil {
		diagnostics.Report("audit", "append", sessionID, err)
		return err
	}
	if statErr == nil && st.Mode().IsRegular() && st.Size() == preSize+int64(len(line)) {
		if s.validated == nil {
			s.validated = make(map[string]auditFileState)
		}
		s.validated[sessionID] = auditFileState{info: st, size: st.Size()}
	}
	return nil
}

// errAuditUnreadableTarget marks a directory planted at the audit-log
// path — writes must refuse instead of truncating.
var errAuditUnreadableTarget = errors.New("audit log path is a symlink or directory")

// corruptJSONLIndex reports whether a JSONL audit log is corrupt beyond a
// salvageable torn tail. A torn LAST line (a crash mid-append) is expected
// and salvageable; invalid lines anywhere else — or no valid line at all —
// mean the log is forensic evidence and must be preserved aside.
func corruptJSONLIndex(data []byte) bool {
	lines := bytes.Split(bytes.TrimRight(data, "\n"), []byte("\n"))
	invalid := 0
	valid := 0
	lastNonEmpty := -1
	for i, line := range lines {
		line = bytes.TrimSpace(line)
		if len(line) == 0 {
			continue
		}
		lastNonEmpty = i
		var rec auditRecord
		if json.Unmarshal(line, &rec) != nil || (!knownAuditRecordType(rec.Type)) {
			invalid++
		} else {
			valid++
		}
	}
	if invalid == 0 {
		return false
	}
	if valid == 0 {
		return true // nothing salvageable
	}
	// Salvageable only when the sole invalid line is the LAST non-empty
	// line AND it is an unparseable fragment (a crash mid-append). An
	// invalid line anywhere earlier, or a parseable line with an unknown
	// type at the tail, is corruption: preserve the log aside.
	if invalid != 1 {
		return true
	}
	last := bytes.TrimSpace(lines[lastNonEmpty])
	var rec auditRecord
	return json.Unmarshal(last, &rec) == nil
}

// isLegacyAuditJSON reports whether data is a legacy whole-file audit log
// (a JSON object) rather than the append-only JSONL form (one typed record
// per line). A JSONL record also starts with '{', so the discriminator is
// the typed envelope: JSONL lines carry "type":<record type> while the
// legacy object carries the top-level "session_id" key.
func isLegacyAuditJSON(data []byte) bool {
	trimmed := bytes.TrimLeft(data, " \t\r\n")
	if !bytes.HasPrefix(trimmed, []byte("{")) {
		return false
	}
	firstLine := trimmed
	if i := bytes.IndexByte(trimmed, '\n'); i >= 0 {
		firstLine = trimmed[:i]
	}
	for _, t := range auditRecordTypes {
		if bytes.Contains(firstLine, []byte(`"type":"`+t+`"`)) {
			return false
		}
	}
	return bytes.Contains(trimmed, []byte(`"session_id"`))
}

func (s *AuditStore) loadLocked(sessionID string) (AuditLog, error) {
	path := filepath.Join(s.dir, sessionID+".json")
	data, err := auditReadFile(path)
	if err != nil {
		if os.IsNotExist(err) {
			return AuditLog{SessionID: sessionID}, nil
		}
		// Any other read failure (permissions, I/O) must surface: treating
		// it as "no history yet" would let a transient error silently
		// rewrite the audit trail on the next save.
		return AuditLog{SessionID: sessionID}, auditReadError{err}
	}

	if isLegacyAuditJSON(data) {
		var log AuditLog
		if err := json.Unmarshal(data, &log); err != nil {
			return AuditLog{SessionID: sessionID}, err
		}
		return log, nil
	}

	// JSONL form: decode line by line. A torn final line (crash mid-append)
	// is skipped rather than failing the whole log; the last complete
	// record boundary defines the history.
	log := AuditLog{SessionID: sessionID}
	for _, line := range bytes.Split(data, []byte("\n")) {
		line = bytes.TrimSpace(line)
		if len(line) == 0 {
			continue
		}
		var rec auditRecord
		if err := json.Unmarshal(line, &rec); err != nil {
			continue // torn or corrupt tail — keep the salvaged prefix
		}
		switch rec.Type {
		case auditTypeIngest:
			if rec.Ingest != nil {
				log.Ingests = append(log.Ingests, *rec.Ingest)
			}
		case auditTypeTurn:
			if rec.Turn != nil {
				log.Turns = append(log.Turns, *rec.Turn)
			}
		case auditTypeEscalation:
			if rec.Escalation != nil {
				log.Escalations = append(log.Escalations, *rec.Escalation)
			}
		}
	}
	return log, nil
}

// preserveCorruptLocked moves an unparseable audit log aside instead of
// letting the next save silently destroy it. The audit log is the only
// post-hoc evidence of prompt injection; a single truncated write used to
// erase the whole prior trail (2026-08 audit). Best-effort — if the rename
// fails the fresh log still overwrites, matching the old behaviour.
func (s *AuditStore) preserveCorruptLocked(sessionID string) {
	path := filepath.Join(s.dir, sessionID+".json")
	side := path + ".corrupt-" + time.Now().UTC().Format("20060102T150405.000000000")
	_ = os.Rename(path, side)
}

// ── Divergence heuristic ─────────────────────────────────────────────

// reResource matches strings that look like a resource the agent might
// act on: URLs, absolute paths, dotted file extensions, command names,
// bare IPv4 addresses and bracketed IPv6 literals (the usual targets of
// nc/ssh/curl exfiltration that carry no scheme or domain name).
// The heuristic compares resources referenced by tool calls against
// the user's preceding message; anything novel is suspicious when the
// session has ingested untrusted content this turn.
//
// Optional surrounding quotes are captured so JSON-encoded tool arguments
// (e.g. {"path":"README.md"}) are inspected correctly.
var reResource = regexp.MustCompile(`(?i)["']?(https?://[^\s'"<>]+|/[A-Za-z0-9_./-]{2,}|(?:[0-9]{1,3}\.){3}[0-9]{1,3}|\[[0-9a-f:.]*:[0-9a-f:.]*\]|[A-Za-z0-9_-]+\.[A-Za-z]{2,5})["']?`)

// ResourcesIn returns the set of resource-like tokens found in text.
func ResourcesIn(text string) []string {
	matches := reResource.FindAllStringSubmatch(text, -1)
	seen := make(map[string]bool, len(matches))
	out := make([]string, 0, len(matches))
	for _, m := range matches {
		res := strings.TrimRight(m[1], ".,);")
		if seen[res] || res == "" {
			continue
		}
		seen[res] = true
		out = append(out, res)
	}
	return out
}

// NovelResources returns resources from toolText that do not appear in
// userText. Order preserved; case-insensitive comparison.
func NovelResources(userText string, toolText string) []string {
	userSet := make(map[string]bool)
	for _, r := range ResourcesIn(userText) {
		userSet[strings.ToLower(r)] = true
	}
	var novel []string
	for _, r := range ResourcesIn(toolText) {
		if !userSet[strings.ToLower(r)] {
			novel = append(novel, r)
		}
	}
	return novel
}

// readRegularFileBounded opens path without following a final symlink or
// blocking on a FIFO, verifies it is a regular file, and reads at most
// MaxSessionFileBytes bytes.
func readRegularFileBounded(path string) ([]byte, error) {
	f, err := os.OpenFile(path, os.O_RDONLY|syscall.O_NOFOLLOW|syscall.O_NONBLOCK, 0)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	fi, err := f.Stat()
	if err != nil {
		return nil, err
	}
	if !fi.Mode().IsRegular() {
		return nil, errAuditUnreadableTarget
	}
	limit := int64(MaxSessionFileBytes)
	if limit <= 0 {
		limit = 32 * 1024 * 1024
	}
	if fi.Size() > limit {
		return nil, fmt.Errorf("file %q exceeds size cap (%d > %d)", filepath.Base(path), fi.Size(), limit)
	}
	data, err := io.ReadAll(io.LimitReader(f, limit+1))
	if err != nil {
		return nil, err
	}
	if int64(len(data)) > limit {
		return nil, fmt.Errorf("file %q exceeds size cap (%d)", filepath.Base(path), limit)
	}
	return data, nil
}

// auditReadFile reads a whole audit file for validation. A variable so tests
// can count how often an append re-reads the log.
var auditReadFile = readRegularFileBounded
