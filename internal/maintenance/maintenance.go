// Package maintenance provides periodic storage hygiene for the odek home
// directory (~/.odek): session retention, audit-record retention, log
// rotation, Telegram plan/media cleanup, and skill skip-list garbage
// collection.
//
// The janitor is safe to run concurrently with a live agent: every pass is
// idempotent, individual steps are independent (one failing step does not
// abort the rest), and deletions are based on file modification times.
package maintenance

import (
	"context"
	"fmt"
	"io/fs"
	"math"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/BackendStack21/odek/internal/diagnostics"
	"github.com/BackendStack21/odek/internal/pathutil"
	"github.com/BackendStack21/odek/internal/runtimelog"
	"github.com/BackendStack21/odek/internal/session"
)

// mediaMaxAge is the fixed retention for downloaded Telegram media. The
// per-turn telegram.CleanupMedia already uses one hour; the maintenance
// sweep extends the same policy to the per-chat subdirectories it skips.
const mediaMaxAge = time.Hour

// Config controls the storage-maintenance janitor.
type Config struct {
	// RuntimeLog is the operator's runtime log policy. Maintenance owns only
	// when this policy is swept, not its path or retention limits.
	RuntimeLog           runtimelog.Options
	Enabled              bool
	IntervalMinutes      int // janitor tick; default 60
	SessionsMaxAgeDays   int // delete sessions older than this; default 30; 0 = keep forever
	AuditMaxAgeDays      int // delete audit records older than this; default 14; 0 = keep
	PlansMaxAgeDays      int // delete telegram plans older than this; default 30; 0 = keep
	ArtifactsMaxAgeHours int // delete delegate_tasks artifact task dirs older than this; default 24; 0 = keep
}

// DefaultConfig returns the out-of-the-box maintenance policy.
func DefaultConfig() Config {
	return Config{
		Enabled:              true,
		IntervalMinutes:      60,
		SessionsMaxAgeDays:   30,
		AuditMaxAgeDays:      14,
		PlansMaxAgeDays:      30,
		ArtifactsMaxAgeHours: 24,
	}
}

// Report summarises what one Sweep pass removed.
type Report struct {
	RuntimeLogRecordsRemoved int
	SessionsRemoved          int
	AuditRemoved             int
	PlansRemoved             int
	// ArtifactsRemoved counts every artifacts removal: expired task
	// subtrees, wholesale session dirs, and pruned empty parents.
	ArtifactsRemoved int
	ArtifactsFreed   int64
	MediaFreedBytes  int64
	LogsRotated      []string
}

// Sweep runs one full maintenance pass over the odek home dir (e.g. ~/.odek).
// Idempotent, safe to call concurrently with a running agent.
//
// Every step is independent: a failing step records the first error and the
// remaining steps still run, so one corrupt subtree cannot block the others.
func Sweep(ctx context.Context, home string, cfg Config) (Report, error) {
	var rep Report
	var firstErr error
	fail := func(operation string, err error) {
		diagnostics.Report("maintenance", operation, "", err)
		if err != nil && firstErr == nil {
			firstErr = err
		}
	}

	if cfg.SessionsMaxAgeDays > 0 {
		if err := ctx.Err(); err != nil {
			return rep, err
		}
		n, err := sweepSessions(home, cfg.SessionsMaxAgeDays)
		rep.SessionsRemoved = n
		fail("sessions", err)
	}

	if cfg.AuditMaxAgeDays > 0 {
		if err := ctx.Err(); err != nil {
			return rep, err
		}
		n, err := sweepAudit(home, cfg.AuditMaxAgeDays)
		rep.AuditRemoved = n
		fail("audit", err)
	}

	if cfg.RuntimeLog.Path != "" {
		policy := runtimeLogPolicy(home, cfg)
		path := policy.Path
		n, err := runtimelog.PruneAtStartup(ctx, policy)
		rep.RuntimeLogRecordsRemoved = n
		fail("runtime_log_retention", err)
		if cfg.RuntimeLog.MaxFileMB > 0 {
			if err := ctx.Err(); err != nil {
				return rep, err
			}
			limit := int64(math.MaxInt64)
			if cfg.RuntimeLog.MaxFileMB <= math.MaxInt64/(1<<20) {
				limit = cfg.RuntimeLog.MaxFileMB << 20
			}
			did, err := runtimelog.RotateWithOptions(path, limit, cfg.RuntimeLog.MaxFiles)
			if did {
				rep.LogsRotated = append(rep.LogsRotated, path)
			}
			fail("runtime_log_rotation", err)
		}
	}

	if cfg.PlansMaxAgeDays > 0 {
		if err := ctx.Err(); err != nil {
			return rep, err
		}
		n, err := sweepPlans(home, cfg.PlansMaxAgeDays)
		rep.PlansRemoved = n
		fail("plans", err)
	}

	if cfg.ArtifactsMaxAgeHours > 0 {
		if err := ctx.Err(); err != nil {
			return rep, err
		}
		n, freed, err := sweepArtifacts(home, time.Duration(cfg.ArtifactsMaxAgeHours)*time.Hour)
		rep.ArtifactsRemoved = n
		rep.ArtifactsFreed = freed
		fail("artifacts", err)
	}

	if err := ctx.Err(); err != nil {
		return rep, err
	}
	freed, err := sweepMedia(home)
	rep.MediaFreedBytes = freed
	fail("media", err)

	fail("schedule_heartbeats", sweepScheduleHeartbeats(home))

	return rep, firstErr
}

// runtimeLogPolicy returns the runtime-log retention options a sweep applies,
// resolving the unexpanded default path against home.
func runtimeLogPolicy(home string, cfg Config) runtimelog.Options {
	policy := cfg.RuntimeLog
	if policy.Path == "~/.odek/runtime.log" {
		policy.Path = filepath.Join(home, "runtime.log")
	} else if expanded, err := pathutil.ExpandHome(policy.Path); err == nil {
		policy.Path = expanded
	}
	return policy
}

// RuntimeLogExpiredPreview counts the runtime-log records a Sweep with cfg
// would remove by age, without changing any file. It resolves the same
// policy and delegates to runtimelog.PreviewAtStartup, which shares the
// clamp and cutoff with the PruneAtStartup call Sweep makes.
func RuntimeLogExpiredPreview(ctx context.Context, home string, cfg Config) (int, error) {
	if cfg.RuntimeLog.Path == "" {
		return 0, nil
	}
	return runtimelog.PreviewAtStartup(ctx, runtimeLogPolicy(home, cfg))
}

// UnfiledArtifactsDir is the shared bucket for delegate_tasks artifacts
// whose parent session id was unknown at spawn time (cmd/odek files them
// under artifacts/unfiled/<task>/ and aliases this constant for its own
// path derivation). Unlike session dirs it never ages as a unit — its
// mtime refreshes on every delegation — so it is swept at task granularity
// instead.
const UnfiledArtifactsDir = "unfiled"

// artifactsSweepEntry is one pending artifacts removal.
type artifactsSweepEntry struct {
	path string
	size int64
	// prune marks an emptied-parent removal: executed with os.Remove so a
	// parent that gained a fresh task between plan and execute fails the
	// remove (non-empty dir) instead of deleting it.
	prune bool
}

// artifactsSweepPlan computes every artifacts removal a sweep with maxAge
// would perform, without touching the filesystem — the single source of
// truth shared by sweepArtifacts (execute) and the `odek cleanup --dry-run`
// preview (ArtifactsSweepCandidates). Two granularities:
//
//   - Session dirs (<home>/artifacts/<session_id>/) age as a unit: the dir
//     is removed wholesale when its own mtime passes the cutoff. This is
//     the BACKSTOP for subtrees whose session was already removed by other
//     means (crash leftovers, hand deletion) — the primary lifecycle is the
//     Store.OnDelete cascade.
//   - Task dirs (<parent>/<task_id>/) age individually by their own mtime
//     inside every surviving parent — including the shared unfiled bucket,
//     whose parent mtime refreshes on every delegation and therefore never
//     crosses a whole-dir cutoff under daily use.
//
// Parents left empty (by the task sweep or pre-existing) are planned as
// prunes: an empty session dir or unfiled bucket carries no value.
func artifactsSweepPlan(home string, maxAge time.Duration) ([]artifactsSweepEntry, error) {
	if maxAge <= 0 {
		return nil, nil // 0 = keep forever
	}
	dir := filepath.Join(home, "artifacts")
	if info, err := os.Lstat(dir); err == nil && info.Mode()&os.ModeSymlink != 0 {
		return nil, fmt.Errorf("maintenance: read artifacts dir: refusing symlink %s", dir)
	}
	entries, err := os.ReadDir(dir)
	if err != nil {
		if os.IsNotExist(err) {
			return nil, nil
		}
		return nil, fmt.Errorf("maintenance: read artifacts dir: %w", err)
	}
	cutoff := time.Now().Add(-maxAge)
	var plan []artifactsSweepEntry
	for _, e := range entries {
		if !e.IsDir() {
			continue
		}
		info, err := e.Info()
		if err != nil {
			continue
		}
		sub := filepath.Join(dir, e.Name())
		if info.ModTime().After(cutoff) || e.Name() == UnfiledArtifactsDir {
			// Fresh parent (or the never-wholesale unfiled bucket): sweep
			// its task dirs individually by their own mtime.
			kids, err := os.ReadDir(sub)
			if err != nil {
				continue // unreadable parent: leave it alone
			}
			emptied := true
			for _, k := range kids {
				if !k.IsDir() {
					emptied = false // stray file keeps the parent alive
					continue
				}
				kinfo, err := k.Info()
				if err != nil {
					emptied = false
					continue
				}
				if kinfo.ModTime().After(cutoff) {
					emptied = false
					continue
				}
				ksub := filepath.Join(sub, k.Name())
				plan = append(plan, artifactsSweepEntry{path: ksub, size: subtreeBytes(ksub)})
			}
			// Prune a parent the plan leaves empty (or that was already
			// empty) — an empty artifacts/<parent>/ carries no value.
			if emptied {
				plan = append(plan, artifactsSweepEntry{path: sub, prune: true})
			}
			continue
		}
		// Aged session-shaped dir: wholesale backstop (its content predates
		// the cutoff — no fresh task can be inside a dir this old).
		plan = append(plan, artifactsSweepEntry{path: sub, size: subtreeBytes(sub)})
	}
	return plan, nil
}

// ArtifactsSweepCandidates lists the artifact paths a Sweep with maxAge
// would remove — the dry-run preview for `odek cleanup --dry-run`. Mirrors
// sweepArtifacts by construction: both consume artifactsSweepPlan.
func ArtifactsSweepCandidates(home string, maxAge time.Duration) []string {
	plan, err := artifactsSweepPlan(home, maxAge)
	if err != nil {
		return nil
	}
	out := make([]string, 0, len(plan))
	for _, e := range plan {
		out = append(out, e.path)
	}
	return out
}

// sweepArtifacts removes delegate_tasks artifacts past retention (see
// artifactsSweepPlan for the semantics). The returned count covers every
// removal — expired task subtrees, wholesale session dirs, and pruned
// empty parents; freed counts regular-file bytes under removed subtrees.
// Returns (subtrees removed, bytes freed).
func sweepArtifacts(home string, maxAge time.Duration) (int, int64, error) {
	plan, err := artifactsSweepPlan(home, maxAge)
	if err != nil {
		return 0, 0, err
	}
	if sweepArtifactsHook != nil {
		sweepArtifactsHook() // test-only injection point (see tickInterval)
	}
	var removed int
	var freed int64
	cutoff := time.Now().Add(-maxAge)
	for _, e := range plan {
		var err error
		if e.prune {
			// os.Remove only deletes EMPTY dirs: a parent that gained a
			// fresh task between plan and execute fails here, uncounted.
			err = os.Remove(e.path)
		} else {
			// Re-verify staleness at execute time: a fresh task created in
			// this parent after planning freshens its mtime, and wholesale
			// RemoveAll must not destroy what the per-child path protects.
			if info, statErr := os.Stat(e.path); statErr == nil && info.ModTime().After(cutoff) {
				continue
			}
			err = os.RemoveAll(e.path)
		}
		if err != nil {
			continue // one bad subtree shouldn't block the sweep
		}
		removed++
		freed += e.size
	}
	return removed, freed, nil
}

// subtreeBytes sums regular-file sizes under dir (best-effort; report
// accounting only).
func subtreeBytes(dir string) int64 {
	var size int64
	_ = filepath.WalkDir(dir, func(_ string, d fs.DirEntry, err error) error {
		if err == nil && d.Type().IsRegular() {
			if fi, fiErr := d.Info(); fiErr == nil {
				size += fi.Size()
			}
		}
		return nil
	})
	return size
}

// tickInterval, when positive, overrides the configured janitor tick. It is
// a test hook so the janitor loop can be exercised without waiting a full
// minute; production code never sets it.
var tickInterval time.Duration

// sweepArtifactsHook, when non-nil, runs between plan construction and
// execution inside sweepArtifacts. Production code never sets it; tests use
// it to inject filesystem changes into the plan→execute window.
var sweepArtifactsHook func()

// Start runs Sweep on an interval until ctx is cancelled. It launches a
// background janitor goroutine and returns immediately. The first sweep runs
// after one interval (not immediately, so process startup isn't slowed).
// A disabled config or non-positive interval is a no-op / falls back to the
// default interval respectively.
func Start(ctx context.Context, home string, cfg Config) {
	if !cfg.Enabled {
		return
	}
	interval := tickInterval
	if interval <= 0 {
		interval = time.Duration(cfg.IntervalMinutes) * time.Minute
		if interval <= 0 {
			interval = time.Duration(DefaultConfig().IntervalMinutes) * time.Minute
		}
	}
	go func() {
		ticker := time.NewTicker(interval)
		defer ticker.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-ticker.C:
				if _, err := Sweep(ctx, home, cfg); err != nil && ctx.Err() == nil {
					fmt.Fprintf(os.Stderr, "odek: maintenance sweep: %v\n", err)
				}
			}
		}
	}()
}

// DaysAgo returns the cutoff time for a day-based retention policy at the
// given instant: pure duration arithmetic (N*24h), NOT calendar AddDate —
// the two diverge by an hour across DST transitions. Exported so the cleanup
// dry-run preview (cmd/odek) computes its candidate cutoffs with the same
// math as the sweep; preview and deletion set can no longer disagree about
// what "3 days old" means.
func DaysAgo(now time.Time, days int) time.Time {
	return now.Add(-time.Duration(ClampRetentionDays(days)) * 24 * time.Hour)
}

// MaxRetentionDays caps operator-configured day retention. Duration math is
// int64 nanoseconds, so anything past ~106751 days wraps NEGATIVE and flips
// the cutoff into the future — the first janitor tick would then delete every
// unpinned session. 36500 days (100 years) is "forever" for retention.
const MaxRetentionDays = 36500

// ClampRetentionDays bounds a day-based retention value to [0, MaxRetentionDays].
// 0 keeps the documented "keep forever / disabled" semantics; a negative
// value (future cutoff = delete everything) clamps to 0 for the same reason.
func ClampRetentionDays(days int) int {
	if days > MaxRetentionDays {
		return MaxRetentionDays
	}
	if days < 0 {
		return 0
	}
	return days
}

// ClampRetentionHours bounds an hour-based retention value the same way
// (same int64-ns overflow class, reached at ~2.6e9 hours).
func ClampRetentionHours(hours int) int {
	return ClampRetentionDays(hours) // same bound class; hours bound is looser but safe
}

// daysAgo returns the cutoff time for a day-based retention policy. Duration
// arithmetic (instead of AddDate) avoids DST-sensitive behaviour where a
// "day" isn't always 24 hours.
func daysAgo(days int) time.Time {
	return DaysAgo(time.Now(), days)
}

// sweepSessions deletes sessions older than maxAgeDays via the session
// store's own Cleanup, which also scrubs index.json and the vector index.
func sweepSessions(home string, maxAgeDays int) (int, error) {
	sessionsDir := filepath.Join(home, "sessions")
	info, err := os.Lstat(sessionsDir)
	if err != nil {
		if os.IsNotExist(err) {
			return 0, nil
		}
		return 0, fmt.Errorf("maintenance: stat sessions dir: %w", err)
	}
	if info.Mode()&os.ModeSymlink != 0 {
		return 0, fmt.Errorf("maintenance: sweep sessions: refusing symlink %s", sessionsDir)
	}
	store, err := session.NewStoreWithDir(sessionsDir)
	if err != nil {
		return 0, err
	}
	return store.Cleanup(daysAgo(maxAgeDays))
}

// isAuditRecordName reports whether name is an audit record the retention
// sweep owns: a live log (<id>.json) or a copy the audit store quarantined
// after a read failure (<id>.json.corrupt-<timestamp>), which carries the
// same user messages and ingest data as the live log.
func isAuditRecordName(name string) bool {
	return filepath.Ext(name) == ".json" || strings.Contains(name, ".json.corrupt-")
}

// auditSweepPlan lists the audit records under <home>/sessions/audit whose
// modtime is before cutoff — the single selection shared by sweepAudit and
// the dry-run preview (AuditSweepCandidates). Contents are never parsed.
func auditSweepPlan(home string, cutoff time.Time) ([]string, error) {
	sessionsDir := filepath.Join(home, "sessions")
	if info, err := os.Lstat(sessionsDir); err == nil && info.Mode()&os.ModeSymlink != 0 {
		return nil, fmt.Errorf("maintenance: read audit dir: refusing symlink %s", sessionsDir)
	}
	dir := filepath.Join(sessionsDir, "audit")
	if info, err := os.Lstat(dir); err == nil && info.Mode()&os.ModeSymlink != 0 {
		return nil, fmt.Errorf("maintenance: read audit dir: refusing symlink %s", dir)
	}
	entries, err := os.ReadDir(dir)
	if err != nil {
		if os.IsNotExist(err) {
			return nil, nil
		}
		return nil, fmt.Errorf("maintenance: read audit dir: %w", err)
	}
	var out []string
	for _, e := range entries {
		if e.IsDir() || !isAuditRecordName(e.Name()) {
			continue
		}
		info, err := e.Info()
		if err != nil {
			continue // skip unreadable entries
		}
		if info.ModTime().Before(cutoff) {
			out = append(out, filepath.Join(dir, e.Name()))
		}
	}
	return out, nil
}

// AuditSweepCandidates lists the audit records a Sweep with
// audit_max_age_days = maxAgeDays would remove, without removing anything.
func AuditSweepCandidates(home string, maxAgeDays int) []string {
	if maxAgeDays <= 0 {
		return nil
	}
	out, _ := auditSweepPlan(home, daysAgo(maxAgeDays))
	return out
}

// sweepAudit deletes audit records (live logs and quarantined copies) whose
// modtime is older than maxAgeDays.
func sweepAudit(home string, maxAgeDays int) (int, error) {
	plan, err := auditSweepPlan(home, daysAgo(maxAgeDays))
	if err != nil {
		return 0, err
	}
	var removed int
	for _, p := range plan {
		if err := os.Remove(p); err != nil {
			continue // one bad file shouldn't block the sweep
		}
		removed++
	}
	return removed, nil
}

// sweepPlans deletes Telegram plan files (<home>/plans/**/*.md) older than
// maxAgeDays and removes chat directories left empty afterwards.
func sweepPlans(home string, maxAgeDays int) (int, error) {
	root := filepath.Join(home, "plans")
	if info, err := os.Lstat(root); err != nil {
		if os.IsNotExist(err) {
			return 0, nil
		}
		return 0, fmt.Errorf("maintenance: stat plans dir: %w", err)
	} else if info.Mode()&os.ModeSymlink != 0 {
		return 0, fmt.Errorf("maintenance: stat plans dir: refusing symlink %s", root)
	} else if !info.IsDir() {
		return 0, nil
	}
	cutoff := daysAgo(maxAgeDays)
	var removed int
	var dirs []string
	err := filepath.WalkDir(root, func(path string, d fs.DirEntry, err error) error {
		if err != nil {
			return nil // skip unreadable entries, keep sweeping
		}
		if d.IsDir() {
			if path != root {
				dirs = append(dirs, path)
			}
			return nil
		}
		if filepath.Ext(d.Name()) != ".md" {
			return nil
		}
		info, err := d.Info()
		if err != nil {
			return nil
		}
		if info.ModTime().Before(cutoff) {
			if err := os.Remove(path); err == nil {
				removed++
			}
		}
		return nil
	})
	if err != nil {
		return removed, fmt.Errorf("maintenance: walk plans dir: %w", err)
	}
	// Remove chat directories emptied by the sweep. os.Remove fails on
	// non-empty directories, so this is safe for dirs that still hold plans.
	// Deepest first so nested empties collapse in one pass.
	for i := len(dirs) - 1; i >= 0; i-- {
		_ = os.Remove(dirs[i])
	}
	return removed, nil
}

// scheduleHeartbeatMaxAge is how long a schedule-host heartbeat file may go
// unrefreshed before it is considered orphaned. A live scheduler rewrites it
// every 15 seconds; a process that exited without running its deferred
// cleanup (crash, os.Exit) leaves it behind.
const scheduleHeartbeatMaxAge = 10 * time.Minute

// ScheduleHeartbeatCandidates lists the orphaned schedule-host heartbeat files
// a sweep would remove. The sweep and `odek cleanup --dry-run` share it.
func ScheduleHeartbeatCandidates(home string) ([]string, error) {
	entries, err := os.ReadDir(home)
	if err != nil {
		if os.IsNotExist(err) {
			return nil, nil
		}
		return nil, fmt.Errorf("maintenance: read home: %w", err)
	}
	cutoff := time.Now().Add(-scheduleHeartbeatMaxAge)
	var out []string
	for _, e := range entries {
		name := e.Name()
		if !strings.HasPrefix(name, "schedule-host-") || !strings.HasSuffix(name, ".json") || !e.Type().IsRegular() {
			continue
		}
		info, err := e.Info()
		if err != nil || !info.ModTime().Before(cutoff) {
			continue
		}
		out = append(out, filepath.Join(home, name))
	}
	return out, nil
}

// sweepScheduleHeartbeats removes orphaned schedule-host-<pid>.json files.
func sweepScheduleHeartbeats(home string) error {
	paths, err := ScheduleHeartbeatCandidates(home)
	firstErr := err
	for _, p := range paths {
		if err := os.Remove(p); err != nil && !os.IsNotExist(err) && firstErr == nil {
			firstErr = err
		}
	}
	return firstErr
}

// sweepMedia deletes downloaded Telegram media files older than mediaMaxAge,
// including the per-chat chat<id>/ subdirectories that the per-turn
// telegram.CleanupMedia skips. Subdirectories themselves are never removed.
// Returns the total number of bytes freed.
func sweepMedia(home string) (int64, error) {
	root := filepath.Join(home, "media")
	fi, err := os.Lstat(root)
	if err != nil {
		if os.IsNotExist(err) {
			return 0, nil
		}
		return 0, fmt.Errorf("maintenance: stat media dir: %w", err)
	}
	// A symlinked media directory is never swept: deleting by age behind a
	// link the sweep did not create could remove unrelated user files. The
	// link is left in place and the skip is reported.
	if fi.Mode()&os.ModeSymlink != 0 {
		return 0, fmt.Errorf("maintenance: media dir %s is a symlink; not swept", root)
	}
	cutoff := time.Now().Add(-mediaMaxAge)
	var freed int64
	err = filepath.WalkDir(root, func(path string, d fs.DirEntry, err error) error {
		if err != nil || d.IsDir() || path == root {
			return nil // never remove directories; skip unreadable entries
		}
		info, err := d.Info()
		if err != nil {
			return nil
		}
		if info.ModTime().Before(cutoff) {
			if err := os.Remove(path); err == nil {
				freed += info.Size()
			}
		}
		return nil
	})
	if err != nil {
		return freed, fmt.Errorf("maintenance: walk media dir: %w", err)
	}
	return freed, nil
}
