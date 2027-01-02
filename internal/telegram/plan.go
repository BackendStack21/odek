package telegram

import (
	"fmt"
	"io"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"syscall"
	"time"
	"unicode"
	"unicode/utf8"
)

// maxPlanBytes caps the size of a plan file that odek will read into memory
// or inject into a session context. A prompt-injected agent could otherwise
// write a multi-hundred-megabyte plan and OOM the next /plan_view or
// /plan_resume.
const maxPlanBytes = 1 * 1024 * 1024 // 1 MiB

// ── Plan Manager ───────────────────────────────────────────────────────
//
// Plans are stored as .md files in ~/.odek/plans/. Each plan is a
// markdown file named <slug>.md where the slug is derived from the
// user's description. The PlanManager provides CRUD operations:
//
//   ListPlans   — enumerate plans sorted by modification time (newest first)
//   ReadPlan    — load a plan by slug prefix match
//   DeletePlan  — remove a plan by slug prefix match
//   MostRecentPlan — returns the most recently modified plan's content
//
// Slug generation collapses the description into a lowercase, hyphen-
// separated identifier (max 60 chars, alphanumeric + hyphens only).

// PlanInfo is a lightweight summary of a plan file.
type PlanInfo struct {
	Slug    string    // filename without .md extension
	Path    string    // full filesystem path
	ModTime time.Time // last modification time
	Preview string    // first line or ~80 chars of content
}

// plansRoot returns the root plans directory path (~/.odek/plans/).
func plansRoot() (string, error) {
	home, err := os.UserHomeDir()
	if err != nil {
		return "", fmt.Errorf("plans: home dir: %w", err)
	}
	return filepath.Join(home, ".odek", "plans"), nil
}

// plansDirForChat returns the plans directory for chatID. ChatID 0 is a
// special global/admin scope that maps to the root plans directory; real
// Telegram chat IDs are non-zero, so production plans are always isolated
// under ~/.odek/plans/chat<chatID>/.
func plansDirForChat(chatID int64) (string, error) {
	root, err := plansRoot()
	if err != nil {
		return "", err
	}
	if chatID == 0 {
		return root, nil
	}
	return filepath.Join(root, fmt.Sprintf("chat%d", chatID)), nil
}

// ensurePlansDir creates the per-chat plans directory if it doesn't exist.
func ensurePlansDir(chatID int64) (string, error) {
	dir, err := plansDirForChat(chatID)
	if err != nil {
		return "", err
	}
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return "", fmt.Errorf("plans: mkdir: %w", err)
	}
	return dir, nil
}

// openPlanRegular opens a plan file without following a final symlink or
// blocking on a FIFO, and verifies it is a regular file.
func openPlanRegular(path string) (*os.File, os.FileInfo, error) {
	f, err := os.OpenFile(path, os.O_RDONLY|syscall.O_NOFOLLOW|syscall.O_NONBLOCK, 0)
	if err != nil {
		return nil, nil, err
	}
	info, err := f.Stat()
	if err != nil {
		f.Close()
		return nil, nil, err
	}
	if !info.Mode().IsRegular() {
		f.Close()
		return nil, nil, fmt.Errorf("plan file %q is not a regular file", filepath.Base(path))
	}
	return f, info, nil
}

// readPlanFile reads a plan file after verifying it is a regular file within the size cap.
func readPlanFile(path string) ([]byte, error) {
	f, info, err := openPlanRegular(path)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	if info.Size() > maxPlanBytes {
		return nil, fmt.Errorf("plan file %q is too large (%d bytes, max %d)", filepath.Base(path), info.Size(), maxPlanBytes)
	}
	data, err := io.ReadAll(io.LimitReader(f, maxPlanBytes+1))
	if err != nil {
		return nil, err
	}
	if len(data) > maxPlanBytes {
		return nil, fmt.Errorf("plan file %q is too large (max %d bytes)", filepath.Base(path), maxPlanBytes)
	}
	return data, nil
}

// readPlanPreview reads the first few kilobytes of a plan file for the plan
// list preview. It does not load arbitrarily large files or block on FIFOs.
func readPlanPreview(path string, maxLen int) (string, error) {
	f, _, err := openPlanRegular(path)
	if err != nil {
		return "", err
	}
	defer f.Close()

	// 8 KiB is plenty for a first-line preview.
	const previewBufBytes = 8 * 1024
	buf := make([]byte, previewBufBytes)
	n, err := io.ReadFull(f, buf)
	if err != nil && err != io.EOF && err != io.ErrUnexpectedEOF {
		return "", err
	}
	return firstLine(string(buf[:n]), maxLen), nil
}

// Slugify converts a description into a filesystem-safe slug.
// Rules: lowercase, max 60 chars, only [a-z0-9] and hyphens,
// multiple hyphens collapsed, no leading/trailing hyphens.
func Slugify(desc string) string {
	return slugify(desc)
}

// slugify is the internal implementation.
func slugify(desc string) string {
	desc = strings.TrimSpace(desc)
	if desc == "" {
		return "plan"
	}

	// Lowercase and limit length.
	runes := []rune(strings.ToLower(desc))
	if len(runes) > 60 {
		runes = runes[:60]
	}

	var b strings.Builder
	var lastHyphen bool
	for _, r := range runes {
		if r <= 127 && (unicode.IsLetter(r) || unicode.IsDigit(r)) {
			b.WriteRune(r)
			lastHyphen = false
		} else if !lastHyphen {
			b.WriteRune('-')
			lastHyphen = true
		}
	}

	slug := strings.Trim(b.String(), "-")
	if slug == "" {
		return "plan"
	}
	return slug
}

// planPath returns the full path for a plan file belonging to chatID.
func planPath(chatID int64, slug string) (string, error) {
	dir, err := plansDirForChat(chatID)
	if err != nil {
		return "", err
	}
	return filepath.Join(dir, slug+".md"), nil
}

// ── CRUD ────────────────────────────────────────────────────────────────

// ListPlans returns all .md plan files for chatID sorted by modification time
// (newest first). If limit > 0, only the most recent `limit` plans are
// returned. Returns an empty slice if the chat's plans directory doesn't exist.
func ListPlans(chatID int64, limit int) ([]PlanInfo, error) {
	dir, err := plansDirForChat(chatID)
	if err != nil {
		return nil, err
	}
	entries, err := os.ReadDir(dir)
	if os.IsNotExist(err) {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("list plans: read dir: %w", err)
	}

	infos := make([]PlanInfo, 0, len(entries))
	for _, e := range entries {
		if e.IsDir() || !strings.HasSuffix(e.Name(), ".md") {
			continue
		}
		fi, err := e.Info()
		if err != nil {
			continue
		}
		slug := strings.TrimSuffix(e.Name(), ".md")
		path := filepath.Join(dir, e.Name())
		preview := ""
		if p, err := readPlanPreview(path, 80); err == nil {
			preview = p
		}
		infos = append(infos, PlanInfo{
			Slug:    slug,
			Path:    path,
			ModTime: fi.ModTime(),
			Preview: preview,
		})
	}

	// Sort newest first.
	sort.Slice(infos, func(i, j int) bool {
		return infos[i].ModTime.After(infos[j].ModTime)
	})

	if limit > 0 && len(infos) > limit {
		infos = infos[:limit]
	}

	return infos, nil
}

// ReadPlan loads a plan for chatID by slug prefix match. Returns the slug,
// content, and any error. If multiple plans match the prefix, the first exact
// match is preferred, then the first prefix match. Returns an error if no
// match is found.
func ReadPlan(chatID int64, slugPrefix string) (string, string, error) {
	slugPrefix = strings.ToLower(strings.TrimSpace(slugPrefix))
	if slugPrefix == "" {
		return "", "", fmt.Errorf("plan slug required")
	}

	dir, err := plansDirForChat(chatID)
	if err != nil {
		return "", "", err
	}

	entries, err := os.ReadDir(dir)
	if os.IsNotExist(err) {
		return "", "", fmt.Errorf("no plans found for this chat")
	}
	if err != nil {
		return "", "", fmt.Errorf("read plan: %w", err)
	}

	// Collect matching slugs.
	var exactMatch string
	var prefixMatches []string
	for _, e := range entries {
		if e.IsDir() || !strings.HasSuffix(e.Name(), ".md") {
			continue
		}
		slug := strings.TrimSuffix(e.Name(), ".md")
		if strings.EqualFold(slug, slugPrefix) {
			exactMatch = slug
			break
		}
		if strings.HasPrefix(strings.ToLower(slug), slugPrefix) {
			prefixMatches = append(prefixMatches, slug)
		}
	}

	match := exactMatch
	if match == "" && len(prefixMatches) == 1 {
		match = prefixMatches[0]
	} else if match == "" && len(prefixMatches) > 1 {
		return "", "", fmt.Errorf("multiple plans match %q: %s", slugPrefix,
			strings.Join(prefixMatches, ", "))
	} else if match == "" {
		return "", "", fmt.Errorf("no plan matching %q found — use /plans to list", slugPrefix)
	}

	data, err := readPlanFile(filepath.Join(dir, match+".md"))
	if err != nil {
		return "", "", fmt.Errorf("read plan %q: %w", match, err)
	}
	return match, string(data), nil
}

// DeletePlan removes a plan file for chatID by slug prefix match. Uses the
// same matching logic as ReadPlan. Returns the slug of the deleted plan.
func DeletePlan(chatID int64, slugPrefix string) (string, error) {
	slugPrefix = strings.ToLower(strings.TrimSpace(slugPrefix))
	if slugPrefix == "" {
		return "", fmt.Errorf("plan slug required")
	}

	dir, err := plansDirForChat(chatID)
	if err != nil {
		return "", err
	}

	entries, err := os.ReadDir(dir)
	if os.IsNotExist(err) {
		return "", fmt.Errorf("no plans found for this chat")
	}
	if err != nil {
		return "", fmt.Errorf("delete plan: %w", err)
	}

	var exactMatch string
	var prefixMatches []string
	for _, e := range entries {
		if e.IsDir() || !strings.HasSuffix(e.Name(), ".md") {
			continue
		}
		slug := strings.TrimSuffix(e.Name(), ".md")
		if strings.EqualFold(slug, slugPrefix) {
			exactMatch = slug
			break
		}
		if strings.HasPrefix(strings.ToLower(slug), slugPrefix) {
			prefixMatches = append(prefixMatches, slug)
		}
	}

	match := exactMatch
	if match == "" && len(prefixMatches) == 1 {
		match = prefixMatches[0]
	} else if match == "" && len(prefixMatches) > 1 {
		return "", fmt.Errorf("multiple plans match %q: %s — be more specific",
			slugPrefix, strings.Join(prefixMatches, ", "))
	} else if match == "" {
		return "", fmt.Errorf("no plan matching %q found", slugPrefix)
	}

	path := filepath.Join(dir, match+".md")
	if err := os.Remove(path); err != nil {
		return "", fmt.Errorf("delete plan %q: %w", match, err)
	}
	return match, nil
}

// MostRecentPlan returns the slug and full content of the most recently
// modified plan file for chatID. Returns an error if no plans exist.
func MostRecentPlan(chatID int64) (string, string, error) {
	infos, err := ListPlans(chatID, 1)
	if err != nil {
		return "", "", err
	}
	if len(infos) == 0 {
		return "", "", fmt.Errorf("no plans found — create one with /plan <description>")
	}

	data, err := readPlanFile(infos[0].Path)
	if err != nil {
		return "", "", fmt.Errorf("read plan: %w", err)
	}
	return infos[0].Slug, string(data), nil
}

// ── Helpers ─────────────────────────────────────────────────────────────

// firstLine returns the first non-empty line of text, truncated to maxLen.
func firstLine(text string, maxLen int) string {
	lines := strings.SplitN(text, "\n", 2)
	first := strings.TrimSpace(lines[0])
	// Skip markdown headings prefix.
	first = strings.TrimLeft(first, "# ")
	if len(first) > maxLen {
		// Back off to a rune boundary so the cut never splits a character.
		cut := maxLen
		for cut > 0 && !utf8.RuneStart(first[cut]) {
			cut--
		}
		return first[:cut] + "…"
	}
	return first
}
