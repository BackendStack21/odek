// Package bgproc manages background processes started by the agent.
//
// The manager is deliberately process-scoped, not agent-scoped: agents are
// created per run (serve headless), per message (Telegram), and per REPL
// session, while background jobs must outlive the turn that started them.
// One Manager lives for the lifetime of the odek process; jobs are keyed by
// session id so concurrent sessions never see each other's jobs.
//
// Lifecycle contract (v1):
//   - A job runs until it exits, its timeout fires, or it is stopped.
//   - StopAll(session) runs at session teardown; Shutdown() at process exit.
//   - There is no detach mode: every job is killed when its session or the
//     process ends. Detached processes are an explicit non-goal (v1).
//
// Security contract:
//   - Output is captured into a bounded in-memory ring — never spilled to
//     disk, never persisted, never included in events (arg-hash discipline
//     lives in the events package).
//   - All addressing calls take the session id; a foreign session gets the
//     same "not found" answer as a stale id (no existence oracle).
//   - Stop signals the process GROUP (SIGTERM, then SIGKILL after a grace
//     window) so shell-spawned children die with the job; sandbox mode wraps
//     the command via the caller-supplied SandboxWrap (the shell tool's
//     pidfile mechanism) and runs the follow-up kill after a forced stop.
package bgproc

import (
	"context"
	"errors"
	"fmt"
	"math"
	"os"
	"os/exec"
	"strings"
	"sync"
	"syscall"
	"time"
	"unicode/utf8"
)

// Status is the lifecycle state of a background job.
type Status string

const (
	StatusRunning Status = "running"
	StatusExited  Status = "exited" // exit code 0
	StatusFailed  Status = "failed" // non-zero exit or external kill
	StatusTimeout Status = "timeout"
	StatusKilled  Status = "killed" // stopped via Stop/StopAll/Shutdown
)

const (
	// stopGrace is how long Stop waits after SIGTERM before SIGKILL.
	stopGrace = 5 * time.Second
	// maxTailBytes bounds the output tail carried in a Notice.
	maxTailBytes = 500
	// maxFinishedPerSession bounds memory held by finished job records.
	maxFinishedPerSession = 64
	// maxNoticesPerSession bounds the pending completion-notice queue.
	maxNoticesPerSession = 256
)

// ErrTooManyJobs is returned by Start when the session already has
// MaxJobsPerSession jobs running.
var ErrTooManyJobs = errors.New("background job limit reached for session")

// Job is a snapshot of a background job's state.
type Job struct {
	ID          string
	SessionID   string
	Command     string
	Status      Status
	ExitCode    int    // meaningful once ended (bash semantics; -1 when signaled)
	Err         string // terminal error detail, when applicable
	StartedAt   time.Time
	EndedAt     time.Time
	Timeout     time.Duration // 0 = until session end
	OutputBytes int64         // logical output size (dropped-front + retained); populated by Get snapshots
}

// Notice reports a job that reached a terminal state. It is delivered to the
// session's completion-notice queue (drained by the agent loop at the top of
// the next iteration) and to the Observer.
type Notice struct {
	JobID       string
	SessionID   string
	Command     string
	Status      Status
	ExitCode    int
	Duration    time.Duration
	OutputBytes int64
	Tail        string // last output, rune-boundary-safe
}

// Observer receives job lifecycle callbacks. Implementations must be
// non-blocking; they are invoked from the manager's waiter goroutines
// without the manager lock held.
type Observer interface {
	BGStarted(Job)
	BGExited(Notice)
}

// Config bounds the manager.
type Config struct {
	// RequireSandbox rejects launches without a trusted command wrapper.
	RequireSandbox bool
	// MaxJobsPerSession caps concurrently running jobs per session.
	// <= 0 means unlimited (not recommended; callers should clamp).
	MaxJobsPerSession int
	// MaxOutputBytes caps the per-job output ring. <= 0 means 1 MiB.
	MaxOutputBytes int
	// MaxTimeout, when > 0, clamps the per-job timeout passed to Start.
	MaxTimeout time.Duration
	// SandboxWrap, when set, rewrites the command into a sandboxed argv
	// (e.g. the shell tool's docker-exec pidfile wrapper) and returns a
	// follow-up func invoked after the job is forcibly stopped. When nil,
	// commands run on the host via "sh -c". A wrapper that returns ErrRunOnHost
	// selects that host path for one spawn (refused under RequireSandbox).
	SandboxWrap func(command string) (argv []string, followUp func(), err error)
	// StripEnvNames, when non-empty, is removed from the environment of
	// host-mode job processes (the sandbox client process keeps it; the
	// dangerous.strip_secrets_env_children knob, on by default, feeds
	// secrets.env names here). Empty/nil inherits the parent environment unchanged.
	StripEnvNames []string
}

// SpawnOptions is supplied by the trusted runtime, never by tool arguments.
// Release runs exactly once, on launch failure or after process cleanup.
type SpawnOptions struct {
	Wrap    func(string) ([]string, func(), error)
	Release func()
}

type jobEntry struct {
	release       func()
	job           Job
	reason        Status // pending terminal reason for a forced stop (killed/timeout)
	ring          outputRing
	stopping      bool
	exited        chan struct{} // closed once cleanup completes
	processExited chan struct{} // closed immediately after Wait, before cleanup
	groupStopped  chan struct{} // closed after group teardown, independently of leader exit
	stopErr       error

	cmd      *exec.Cmd
	followUp func()
	timer    *time.Timer
}

// Manager owns every background job of the process.
type Manager struct {
	cfg      Config
	obs      Observer
	mu       sync.Mutex
	sess     map[string][]*jobEntry // session -> jobs in creation order
	out      map[string][]Notice    // session -> pending completion notices
	closed   bool
	deleted  map[string]bool
	draining map[*jobEntry]string
	seq      int
}

// NewManager returns a manager with the given bounds and observer (both may
// be zero/nil, applying defaults).
func NewManager(cfg Config, obs Observer) *Manager {
	if cfg.MaxOutputBytes <= 0 {
		cfg.MaxOutputBytes = 1 << 20
	}
	return &Manager{
		cfg:  cfg,
		obs:  obs,
		sess: make(map[string][]*jobEntry),
		out:  make(map[string][]Notice),
	}
}

// Start spawns command in the given session and returns immediately.
// timeout > 0 kills the job (StatusTimeout) when it elapses; 0 means the job
// runs until session end. The returned snapshot has Status running.
func (m *Manager) Start(sessionID, command, cwd string, timeout time.Duration) (*Job, error) {
	return m.StartWithOptions(sessionID, command, cwd, timeout, SpawnOptions{})
}

// StartWithOptions pins execution routing and resource ownership to this job.
func (m *Manager) StartWithOptions(sessionID, command, cwd string, timeout time.Duration, opts SpawnOptions) (*Job, error) {
	started := false
	defer func() {
		if !started && opts.Release != nil {
			opts.Release()
		}
	}()
	wrap := opts.Wrap
	if wrap == nil {
		wrap = m.cfg.SandboxWrap
	}
	if m.cfg.RequireSandbox && wrap == nil {
		return nil, errors.New("bgproc: sandbox routing required")
	}
	if sessionID == "" {
		return nil, errors.New("bgproc: empty session id")
	}
	if len(command) == 0 || isBlank(command) {
		return nil, errors.New("bgproc: empty command")
	}
	if m.cfg.MaxTimeout > 0 && timeout > m.cfg.MaxTimeout {
		timeout = m.cfg.MaxTimeout
	}
	if timeout < 0 {
		timeout = 0
	}

	cmd, followUp, err := m.buildCommand(command, cwd, wrap)
	if err != nil {
		return nil, fmt.Errorf("bgproc: %w", err)
	}

	m.mu.Lock()
	if m.closed || m.deleted[sessionID] {
		m.mu.Unlock()
		return nil, errors.New("bgproc: manager shut down")
	}
	// Enforce the per-session concurrency cap under the lock so concurrent
	// Starts cannot race past it.
	running := 0
	for _, e := range m.sess[sessionID] {
		if e.job.Status == StatusRunning {
			running++
		}
	}
	if m.cfg.MaxJobsPerSession > 0 && running >= m.cfg.MaxJobsPerSession {
		m.mu.Unlock()
		return nil, ErrTooManyJobs
	}
	m.pruneLocked(sessionID)

	e := &jobEntry{
		job: Job{
			ID:        m.newIDLocked(),
			SessionID: sessionID,
			Command:   command,
			Status:    StatusRunning,
			StartedAt: time.Now().UTC(),
			Timeout:   timeout,
		},
		reason:        StatusRunning, // sentinel: no forced stop pending
		exited:        make(chan struct{}),
		processExited: make(chan struct{}),
		groupStopped:  make(chan struct{}),
		cmd:           cmd,
		followUp:      followUp,
		release:       opts.Release,
	}
	e.ring.limit = min(m.cfg.MaxOutputBytes, maxRingBytes)
	cmd.Stdout = &e.ring
	cmd.Stderr = &e.ring // interleaved, matching shell tool semantics
	if err := cmd.Start(); err != nil {
		m.mu.Unlock()
		return nil, fmt.Errorf("bgproc: spawn: %w", err)
	}
	started = true
	m.sess[sessionID] = append(m.sess[sessionID], e)
	if m.draining == nil {
		m.draining = make(map[*jobEntry]string)
	}
	m.draining[e] = sessionID
	snapshot := e.job
	m.mu.Unlock()

	if timeout > 0 {
		e.timer = time.AfterFunc(timeout, func() { m.forceStop(sessionID, e, StatusTimeout) })
	}
	if m.obs != nil {
		m.obs.BGStarted(snapshot)
	}
	go m.wait(sessionID, e)
	return &snapshot, nil
}

// buildCommand assembles the exec.Cmd for host or sandbox mode.
func (m *Manager) buildCommand(command, cwd string, wrap func(string) ([]string, func(), error)) (*exec.Cmd, func(), error) {
	stripEnv := func(c *exec.Cmd) {
		if len(m.cfg.StripEnvNames) == 0 {
			return
		}
		strip := make(map[string]bool, len(m.cfg.StripEnvNames))
		for _, n := range m.cfg.StripEnvNames {
			strip[n] = true
		}
		env := os.Environ()
		out := make([]string, 0, len(env))
		for _, kv := range env {
			name, _, _ := strings.Cut(kv, "=")
			if !strip[name] {
				out = append(out, kv)
			}
		}
		c.Env = out
	}
	// Both host and sandbox children run as their own process-group leader
	// so Stop can tear the whole tree down with one group signal (mirrors
	// the shell tool's Setpgid semantics).
	attrs := &syscall.SysProcAttr{Setpgid: true}
	if wrap != nil {
		argv, followUp, err := wrap(command)
		switch {
		case errors.Is(err, ErrRunOnHost):
			if m.cfg.RequireSandbox {
				return nil, nil, errors.New("bgproc: sandbox routing required")
			}
			return m.hostCommand(command, cwd, attrs, stripEnv), nil, nil
		case err != nil:
			return nil, nil, err
		}
		if len(argv) == 0 {
			return nil, nil, errors.New("sandbox wrapper returned empty argv")
		}
		// No strip here: argv runs the host container client, which may
		// need DOCKER_* or proxy settings, and the container never sees
		// the host environment.
		cmd := exec.Command(argv[0], argv[1:]...)
		cmd.SysProcAttr = attrs
		cmd.Dir = cwd
		cmd.WaitDelay = 3 * time.Second
		return cmd, followUp, nil
	}
	return m.hostCommand(command, cwd, attrs, stripEnv), nil, nil
}

// ErrRunOnHost, returned by a SandboxWrap, runs that spawn on the host via
// "sh -c" with the host-mode environment strip applied.
var ErrRunOnHost = errors.New("bgproc: run on host")

// hostCommand builds the host-mode child: "sh -c" with StripEnvNames removed.
func (m *Manager) hostCommand(command, cwd string, attrs *syscall.SysProcAttr, stripEnv func(*exec.Cmd)) *exec.Cmd {
	cmd := exec.Command("sh", "-c", command)
	stripEnv(cmd)
	cmd.SysProcAttr = attrs
	cmd.Dir = cwd
	cmd.WaitDelay = 3 * time.Second
	return cmd
}

// wait reaps the process and finalizes the job exactly once.
func (m *Manager) wait(sessionID string, e *jobEntry) {
	err := e.cmd.Wait()
	close(e.processExited)
	if e.timer != nil {
		e.timer.Stop()
	}
	// The leader can exit while children remain. Keep the job owned until
	// group cleanup settles, including after an otherwise normal exit.
	m.forceStop(sessionID, e, StatusRunning)
	<-e.groupStopped

	m.mu.Lock()
	now := time.Now().UTC()
	e.job.EndedAt = now
	// ProcessState is authoritative once Wait returns. It survives
	// exec.ErrWaitDelay — a grandchild kept the output pipes open and the
	// WaitDelay drain timed out: output truncation, not process failure
	// (B3-TOOLS-2). It also outranks a pending killed/timeout reason
	// recorded by a Stop that raced a self-completing process. The exception
	// is a clean exit 0, or the conventional 128+SIGTERM / 128+SIGKILL exit
	// (143 / 137), while a forced stop was pending: that is a process that
	// handled the termination signal, so report the forced reason with the
	// real exit code.
	exitCode := -1
	if e.cmd.ProcessState != nil {
		exitCode = e.cmd.ProcessState.ExitCode()
	}
	forced := e.reason == StatusKilled || e.reason == StatusTimeout
	switch {
	case forced && (exitCode == 0 || exitCode == 128+15 || exitCode == 128+9):
		e.job.ExitCode = exitCode
		e.job.Status = e.reason
	case exitCode >= 0:
		e.job.ExitCode = exitCode
		if exitCode == 0 {
			e.job.Status = StatusExited
		} else {
			e.job.Status = StatusFailed
			if err != nil && !errors.Is(err, exec.ErrWaitDelay) {
				e.job.Err = err.Error()
			} else {
				e.job.Err = fmt.Sprintf("exit status %d", exitCode)
			}
		}
	case e.reason == StatusKilled || e.reason == StatusTimeout:
		e.job.Status = e.reason
	case err == nil:
		// Unreachable in practice (a nil Wait error implies a completed
		// exit); kept as a fail-safe.
		e.job.Status = StatusExited
		e.job.ExitCode = 0
	default:
		e.job.Status = StatusFailed
		if ee, ok := err.(*exec.ExitError); ok {
			e.job.ExitCode = ee.ExitCode()
		} else {
			e.job.ExitCode = -1
		}
		e.job.Err = err.Error()
	}
	if e.stopErr != nil {
		e.job.Status = StatusFailed
		e.job.Err = fmt.Sprintf("process-group cleanup: %v", e.stopErr)
	}
	notice := Notice{
		JobID:       e.job.ID,
		SessionID:   sessionID,
		Command:     e.job.Command,
		Status:      e.job.Status,
		ExitCode:    e.job.ExitCode,
		Duration:    now.Sub(e.job.StartedAt),
		OutputBytes: e.ring.dropped + int64(len(e.ring.buf)),
		Tail:        e.ring.tail(maxTailBytes),
	}
	m.enqueueNoticeLocked(sessionID, notice)
	obs := m.obs
	m.mu.Unlock()

	// Sandbox mode: the group signal only reaches the host-side docker-exec
	// client, so container-side descendants (including those left behind by a
	// naturally exiting job) are reaped only by the pidfile follow-up.
	m.runFollowUp(e)
	if e.release != nil {
		e.release()
	}
	m.mu.Lock()
	delete(m.draining, e)
	if m.deleted[sessionID] {
		delete(m.sess, sessionID)
		delete(m.out, sessionID)
	}
	close(e.exited)
	m.mu.Unlock()
	if obs != nil {
		obs.BGExited(notice)
	}
}

// runFollowUp invokes the sandbox follow-up kill (best-effort, bounded by the
// wrapper's own timeout — see shell.go's sandboxKillFollowupTimeout).
func (m *Manager) runFollowUp(e *jobEntry) {
	if e.followUp != nil {
		e.followUp()
	}
}

// forceStop signals the process group and records the pending terminal
// reason. Used by Stop (killed) and the timeout timer (timeout).
func (m *Manager) forceStop(sessionID string, e *jobEntry, reason Status) {
	m.mu.Lock()
	if e.job.Status != StatusRunning || e.stopping {
		m.mu.Unlock()
		return
	}
	e.stopping = true
	e.reason = reason
	pid := e.cmd.Process.Pid
	m.mu.Unlock()

	go func() {
		err := stopProcessGroup(pid, stopGrace)
		m.mu.Lock()
		e.stopErr = err
		close(e.groupStopped)
		m.mu.Unlock()
	}()
}

// stopProcessGroup follows the group's lifetime, not just its leader. Once
// the group is absent we never retry or fall back to a potentially reused PID.
func stopProcessGroup(pid int, grace time.Duration) error {
	if err := syscall.Kill(-pid, syscall.SIGTERM); err != nil {
		if errors.Is(err, syscall.ESRCH) {
			return nil
		}
		return fmt.Errorf("terminate group %d: %w", pid, err)
	}
	deadline := time.NewTimer(grace)
	defer deadline.Stop()
	tick := time.NewTicker(20 * time.Millisecond)
	defer tick.Stop()
	for {
		if err := syscall.Kill(-pid, 0); err != nil {
			if errors.Is(err, syscall.ESRCH) {
				return nil
			}
			// A permission result during exit is not proof that the group
			// has disappeared. Continue waiting through the escalation
			// deadline; only ESRCH permits early completion.
			if !errors.Is(err, syscall.EPERM) {
				return fmt.Errorf("probe group %d: %w", pid, err)
			}
		}
		select {
		case <-tick.C:
		case <-deadline.C:
			err := syscall.Kill(-pid, syscall.SIGKILL)
			if errors.Is(err, syscall.ESRCH) {
				return nil
			}
			if err != nil {
				return fmt.Errorf("kill group %d: %w", pid, err)
			}
			return nil
		}
	}
}

// Stop stops the job if it is running and owned by sessionID. It returns the
// job snapshot and whether the job was found under that session. Stopping an
// already-finished job is not an error and does not change its status.
func (m *Manager) Stop(sessionID, jobID string) (Job, bool) {
	m.mu.Lock()
	e := m.findLocked(sessionID, jobID)
	if e == nil {
		m.mu.Unlock()
		return Job{}, false
	}
	running := e.job.Status == StatusRunning
	m.mu.Unlock()

	if running {
		m.forceStop(sessionID, e, StatusKilled)
		// Wait for the reaper so callers see the terminal status —
		// bg_stop reports "killed", not "still running". WaitDelay (3s)
		// bounds cmd.Wait once the process is gone; the safety net here
		// covers the SIGTERM grace window plus margin.
		select {
		case <-e.exited:
		case <-time.After(stopGrace + 4*time.Second):
		}
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	return e.job, true
}

// StopAll stops every running job of the session and returns the killed
// jobs. Jobs of other sessions are untouched.
func (m *Manager) StopAll(sessionID string) []Job {
	return m.stopMany(func(e *jobEntry) bool { return true }, sessionID)
}

// Shutdown stops every running job across all sessions (process exit).
func (m *Manager) Shutdown() []Job {
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	jobs, err := m.ShutdownContext(ctx)
	if err != nil {
		fmt.Fprintf(os.Stderr, "bgproc: cleanup drain: %v\n", err)
	}
	return jobs
}

// ShutdownContext rejects new jobs and drains process and resource cleanup,
// including jobs whose status is terminal or whose stop is already underway.
func (m *Manager) ShutdownContext(ctx context.Context) ([]Job, error) {
	m.mu.Lock()
	m.closed = true
	targets := make(map[*jobEntry]string, len(m.draining))
	for e, sid := range m.draining {
		targets[e] = sid
	}
	m.mu.Unlock()
	return m.drain(ctx, targets)
}

// DeleteSession makes deletion final for job launches, even if a tool was
// awaiting approval when its session was removed. Other sessions are untouched.
func (m *Manager) DeleteSession(ctx context.Context, sid string) error {
	m.mu.Lock()
	if m.deleted == nil {
		m.deleted = make(map[string]bool)
	}
	m.deleted[sid] = true
	// Active entries remain owned by draining until their waiters finish.
	delete(m.sess, sid)
	delete(m.out, sid)
	targets := make(map[*jobEntry]string)
	for e, owner := range m.draining {
		if owner == sid {
			targets[e] = owner
		}
	}
	m.mu.Unlock()
	_, err := m.drain(ctx, targets)
	return err
}

func (m *Manager) drain(ctx context.Context, targets map[*jobEntry]string) ([]Job, error) {
	// Signal all jobs first: shutdown latency must not scale with job count.
	for e, sid := range targets {
		m.forceStop(sid, e, StatusKilled)
	}
	var jobs []Job
	for e := range targets {
		select {
		case <-e.exited:
		case <-ctx.Done():
			return jobs, ctx.Err()
		}
		m.mu.Lock()
		jobs = append(jobs, e.job)
		m.mu.Unlock()
	}
	return jobs, nil
}

// stopMany stops running jobs of sessionID matched by the entry filter.
// All matched running jobs (including any already in their stop grace window)
// are signaled first and then awaited concurrently under a shared deadline.
func (m *Manager) stopMany(match func(*jobEntry) bool, sessionID string) []Job {
	m.mu.Lock()
	var targets []*jobEntry
	for _, e := range m.sess[sessionID] {
		if e.job.Status == StatusRunning && match(e) {
			targets = append(targets, e)
		}
	}
	m.mu.Unlock()
	if len(targets) == 0 {
		return nil
	}
	for _, e := range targets {
		m.forceStop(sessionID, e, StatusKilled)
	}
	ctx, cancel := context.WithTimeout(context.Background(), stopGrace+4*time.Second)
	defer cancel()
	var killed []Job
	for _, e := range targets {
		select {
		case <-e.exited:
		case <-ctx.Done():
		}
		m.mu.Lock()
		killed = append(killed, e.job)
		m.mu.Unlock()
	}
	return killed
}

// List returns a snapshot of the session's jobs in creation order.
func (m *Manager) List(sessionID string) []Job {
	m.mu.Lock()
	defer m.mu.Unlock()
	out := make([]Job, 0, len(m.sess[sessionID]))
	for _, e := range m.sess[sessionID] {
		out = append(out, e.job)
	}
	return out
}

// Get returns the job snapshot; ok is false for unknown or foreign ids.
// The snapshot carries the job's logical output size so callers can judge
// whether reading the output is worthwhile (B3-TOOLS-3).
func (m *Manager) Get(sessionID, jobID string) (Job, bool) {
	m.mu.Lock()
	defer m.mu.Unlock()
	e := m.findLocked(sessionID, jobID)
	if e == nil {
		return Job{}, false
	}
	job := e.job
	job.OutputBytes = e.ring.size() // ring lock nested under m.mu; no reverse order exists
	return job, true
}

// Output returns up to limit bytes of output recorded after the absolute
// byte offset since (limit <= 0 = no cap), plus the cursor for the next
// read. When the ring has dropped bytes from the front, a truncation marker
// precedes the retained window. Foreign or unknown ids yield an error
// identical in shape for both cases.
func (m *Manager) Output(sessionID, jobID string, since int64, limit int) (string, int64, error) {
	if since < 0 {
		since = 0
	}
	m.mu.Lock()
	e := m.findLocked(sessionID, jobID)
	if e == nil {
		m.mu.Unlock()
		return "", 0, fmt.Errorf("unknown background job %q", jobID)
	}
	m.mu.Unlock()

	chunk, next := e.ring.readFrom(since, limit)
	return chunk, next, nil
}

// DrainNotices pops all pending completion notices for the session.
func (m *Manager) DrainNotices(sessionID string) []Notice {
	m.mu.Lock()
	defer m.mu.Unlock()
	n := m.out[sessionID]
	delete(m.out, sessionID)
	return n
}

// ── internal helpers ─────────────────────────────────────────────────────

func (m *Manager) findLocked(sessionID, jobID string) *jobEntry {
	for _, e := range m.sess[sessionID] {
		if e.job.ID == jobID {
			return e
		}
	}
	return nil
}

func (m *Manager) newIDLocked() string {
	for {
		m.seq++
		id := fmt.Sprintf("bg_%08x", m.seq)
		if m.seq == 1<<31 {
			m.seq = 0
		}
		dup := false
		for _, jobs := range m.sess {
			for _, e := range jobs {
				if e.job.ID == id {
					dup = true
					break
				}
			}
			if dup {
				break
			}
		}
		if !dup {
			return id
		}
	}
}

// pruneLocked drops the oldest finished jobs of the session when the record
// count exceeds the finished cap plus the concurrency cap. Caller holds mu.
func (m *Manager) pruneLocked(sessionID string) {
	jobs := m.sess[sessionID]
	limit := maxFinishedPerSession + m.cfg.MaxJobsPerSession
	if limit <= 0 {
		limit = maxFinishedPerSession
	}
	for len(jobs) > limit {
		idx := -1
		for i, e := range jobs {
			if e.job.Status != StatusRunning {
				idx = i
				break
			}
		}
		if idx < 0 {
			return // all running; the concurrency cap will gate Starts
		}
		jobs = append(jobs[:idx], jobs[idx+1:]...)
	}
	m.sess[sessionID] = jobs
}

func (m *Manager) enqueueNoticeLocked(sessionID string, n Notice) {
	q := append(m.out[sessionID], n)
	if len(q) > maxNoticesPerSession {
		q = q[len(q)-maxNoticesPerSession:]
	}
	m.out[sessionID] = q
}

func isBlank(s string) bool {
	for _, r := range s {
		if r != ' ' && r != '\t' && r != '\n' && r != '\r' {
			return false
		}
	}
	return true
}

// ── output ring ──────────────────────────────────────────────────────────

// outputRing is a WriteCloser-free bounded byte ring that keeps the most
// recent output: once the cap is hit, the OLDEST bytes are dropped from the
// front and counted, so readers always see the freshest window plus an
// explicit marker for what was dropped. Front-dropping steps back at most
// utf8.UTFMax-1 bytes to a rune boundary, so valid multibyte characters
// are never split; binary (invalid UTF-8) output has no boundary, and the
// byte cap stays authoritative — the ring is bounded unconditionally.
// maxRingBytes bounds both the configured window and any single write the
// ring will consider, so every size computation below stays far from
// overflowing.
const maxRingBytes = 1 << 30

// ringInitialCap is the backing-array size of a ring's first write.
const ringInitialCap = 4096

type outputRing struct {
	mu      sync.Mutex
	buf     []byte // live window, a subslice of store
	store   []byte // backing array (capacity only) reused across writes
	limit   int
	dropped int64
}

// appendLocked appends p to the live window r.buf. The window is a slice of a
// larger backing array whose front is released as old bytes are dropped; when
// the tail is exhausted the window is compacted to the front of the array
// instead of reallocating, so a full ring reuses one array (amortised
// O(1) per byte, no allocation in steady state).
func (r *outputRing) appendLocked(p []byte) {
	n := len(r.buf)
	// room is the free space behind the window inside the backing array.
	if len(p) <= cap(r.buf)-n {
		r.buf = append(r.buf, p...)
		return
	}
	if len(p) <= cap(r.store)-n {
		// Compact: the window slides to the start of the backing array.
		copy(r.store[:n], r.buf)
		r.buf = r.store[:n]
		r.buf = append(r.buf, p...)
		return
	}
	// Grow the backing array geometrically with the output, so a job that
	// prints a line pins a few KiB, not a window. Once the array is a
	// window long it is sized to two windows, so the next compaction, not
	// the next write, is the common case and a full ring settles into
	// steady state. Capacity is requested as one bounded size, never
	// computed as a sum, so no size arithmetic can overflow; a write larger
	// than the array simply lets append regrow it once.
	headroom := r.limit
	if headroom > maxRingBytes {
		headroom = maxRingBytes
	}
	want := cap(r.store)
	switch {
	case want >= headroom:
		want = headroom * 2
	case want < ringInitialCap:
		want = min(ringInitialCap, headroom*2)
	default:
		want *= 2
	}
	store := make([]byte, 0, want)
	store = append(store, r.buf...)
	r.buf = append(store, p...)
	r.store = r.buf[:0]
}

func (r *outputRing) Write(p []byte) (int, error) {
	origLen := len(p)
	r.mu.Lock()
	defer r.mu.Unlock()
	if len(p) > maxRingBytes {
		// Only the tail can ever be retained (limit <= maxRingBytes); the
		// rest is dropped output like any other front cut below.
		r.dropped += int64(len(p) - maxRingBytes)
		p = p[len(p)-maxRingBytes:]
	}
	r.appendLocked(p)
	if len(r.buf) > r.limit {
		cut := len(r.buf) - r.limit
		// Walk back at most utf8.UTFMax-1 bytes to a rune boundary so a
		// multibyte character is never split. Invalid UTF-8 (binary
		// output) has no boundary — the cap is unconditional, so cut
		// where the arithmetic lands rather than growing the ring
		// unbounded (B3-TOOLS-1).
		for i := 0; i < utf8.UTFMax-1 && cut > 0 && !utf8.RuneStart(r.buf[cut]); i++ {
			cut--
		}
		r.dropped += int64(cut)
		r.buf = r.buf[cut:]
	}
	return origLen, nil
}

// size returns the logical output size: bytes dropped from the front of
// the ring plus the retained window.
func (r *outputRing) size() int64 {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.dropped + int64(len(r.buf))
}

// readFrom returns up to limit bytes, or one complete rune when it exceeds
// the limit, of output after absolute offset since, plus the cursor for the
// next read. The cursor is an absolute offset into the logical stream:
// marker bytes are not counted.
func (r *outputRing) readFrom(since int64, limit int) (string, int64) {
	r.mu.Lock()
	defer r.mu.Unlock()
	end := r.dropped + int64(len(r.buf))
	if since >= end {
		return "", end
	}
	start := since
	marker := ""
	if start < r.dropped {
		marker = fmt.Sprintf("... [%d earlier output bytes truncated]\n", r.dropped)
		start = r.dropped
	}
	// Explicit bound checks keep the int64→int conversion provably
	// bounded (overflow-safe on 32-bit platforms).
	rel := start - r.dropped
	if rel < 0 {
		rel = 0
	}
	if rel > int64(len(r.buf)) {
		rel = int64(len(r.buf))
	}
	if rel > math.MaxInt32 {
		rel = math.MaxInt32
	}
	window := r.buf[int(rel):]
	if limit > 0 && len(window) > limit {
		cut := limit
		// Walk complete runes rather than testing continuation bytes:
		// invalid UTF-8 is a one-byte RuneError, so binary output advances
		// too. Always return at least one rune to avoid a stuck cursor.
		boundary := 0
		for boundary < cut {
			_, width := utf8.DecodeRune(window[boundary:])
			if boundary+width > cut {
				if boundary == 0 {
					boundary = width
				}
				break
			}
			boundary += width
		}
		window = window[:boundary]
	}
	return marker + string(window), start + int64(len(window))
}

// tail returns the last n bytes of output, cut forward to a rune boundary.
func (r *outputRing) tail(n int) string {
	r.mu.Lock()
	defer r.mu.Unlock()
	if len(r.buf) == 0 {
		return ""
	}
	if len(r.buf) <= n {
		return string(r.buf)
	}
	cut := len(r.buf) - n
	for cut < len(r.buf) && !utf8.RuneStart(r.buf[cut]) {
		cut++
	}
	return string(r.buf[cut:])
}

// ActiveSessions returns owners of jobs whose process or cleanup is unfinished.
func (m *Manager) ActiveSessions() []string {
	m.mu.Lock()
	defer m.mu.Unlock()
	seen := make(map[string]bool)
	for _, sid := range m.draining {
		seen[sid] = true
	}
	sessions := make([]string, 0, len(seen))
	for sid := range seen {
		sessions = append(sessions, sid)
	}
	return sessions
}
