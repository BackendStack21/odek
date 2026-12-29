package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"github.com/BackendStack21/odek/internal/session"
	"io"
	"os"
	"os/signal"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"text/tabwriter"
	"time"

	"github.com/BackendStack21/odek"
	"github.com/BackendStack21/odek/internal/config"
	"github.com/BackendStack21/odek/internal/danger"
	"github.com/BackendStack21/odek/internal/diagnostics"
	"github.com/BackendStack21/odek/internal/events"
	"github.com/BackendStack21/odek/internal/flock"
	"github.com/BackendStack21/odek/internal/guard"
	"github.com/BackendStack21/odek/internal/loop"
	"github.com/BackendStack21/odek/internal/redact"
	"github.com/BackendStack21/odek/internal/render"
	"github.com/BackendStack21/odek/internal/schedule"
	"github.com/BackendStack21/odek/internal/telegram"
)

// scheduleCmd is the entry point for "odek schedule" — management of native,
// in-process scheduled agent tasks (see internal/schedule).
func scheduleCmd(args []string) error {
	if len(args) == 0 {
		printScheduleUsage()
		return nil
	}

	// daemon and run resolve their own config; the rest only touch the store.
	switch args[0] {
	case "daemon":
		if len(args) != 1 {
			return fmt.Errorf("usage: odek schedule daemon (takes no arguments, got %q)", danger.SanitizeInline(strings.Join(args[1:], " ")))
		}
		return scheduleDaemon(args[1:])
	case "run":
		if len(args) != 2 {
			return fmt.Errorf("usage: odek schedule run <id>")
		}
		return scheduleRunNow(args[1:])
	}

	st, err := schedule.NewStore()
	if err != nil {
		return err
	}
	// Fixed-shape subcommands reject stray arguments.
	switch args[0] {
	case "list", "ls":
		if len(args) != 1 {
			return fmt.Errorf("usage: odek schedule list")
		}
		return scheduleList(st)
	case "add":
		return scheduleAdd(st, args[1:])
	case "rm", "remove", "delete":
		if len(args) != 2 {
			return fmt.Errorf("usage: odek schedule rm <id>")
		}
		return scheduleRemove(st, args[1:])
	case "enable":
		if len(args) != 2 {
			return fmt.Errorf("usage: odek schedule enable <id>")
		}
		return scheduleSetEnabled(st, args[1:], true)
	case "disable":
		if len(args) != 2 {
			return fmt.Errorf("usage: odek schedule disable <id>")
		}
		return scheduleSetEnabled(st, args[1:], false)
	case "next":
		// A job id, a quoted cron expression, or an unquoted five-field one.
		if len(args) != 2 && len(args) != 6 {
			return fmt.Errorf("usage: odek schedule next <id|\"cron-expr\">")
		}
		return scheduleNext(st, args[1:])
	default:
		return fmt.Errorf("unknown schedule command %q (use list, add, rm, enable, disable, run, next, daemon)", args[0])
	}
}

func printScheduleUsage() { writeScheduleUsage(os.Stdout) }

func writeScheduleUsage(w io.Writer) {
	fmt.Fprintln(w, `Usage: odek schedule <command>

Commands:
  list                      List scheduled jobs (id, next fire, last status)
  add --cron "<expr>" <task>  Add a job (see flags below)
  rm <id>                   Remove a job
  enable <id>               Enable a job
  disable <id>              Disable a job (kept, but never fires)
  run <id>                  Run a job once now and deliver (test it)
  next <id|cron-expr>       Show the next few fire times
  daemon                    Run the scheduler in the foreground

Add flags:
  --name <label>            Human label (defaults to the first words of the task)
  --cron "<expr>"           5-field cron or @macro (@hourly @daily @weekly @monthly @yearly)
  --deliver <dest>          stdout (default) | log | telegram | telegram:<chatID>
  --tz <IANA>               Timezone, e.g. Europe/Berlin (default UTC)
  --catchup                 Run once on startup if a fire was missed while down
  --disabled                Add without enabling

Examples:
  odek schedule add --cron "0 9 * * 1-5" --deliver telegram "Summarize today's calendar"
  odek schedule next "*/15 * * * *"
  odek schedule daemon`)
}

// ── list ────────────────────────────────────────────────────────────────

func scheduleList(st *schedule.Store) error {
	jobs, err := st.List()
	if err != nil {
		return err
	}
	if len(jobs) == 0 {
		fmt.Println(`No scheduled jobs. Add one with:
  odek schedule add --cron "0 9 * * 1-5" --deliver telegram "your task"`)
		return nil
	}
	state, _ := st.LoadState()
	now := time.Now()
	tz := defaultScheduleTZ()

	w := tabwriter.NewWriter(os.Stdout, 0, 2, 2, ' ', 0)
	fmt.Fprintln(w, "ID\tON\tCRON\tNEXT (local)\tLAST\tNAME")
	for _, j := range jobs {
		next := "—"
		if s, err := jobSchedule(j, tz); err != nil {
			next = "invalid"
		} else if nt := s.Next(now); !nt.IsZero() {
			next = nt.Local().Format("Mon 02 Jan 15:04")
		}
		last := "—"
		if rs, ok := state[j.ID]; ok && rs.LastStatus != "" {
			last = rs.LastStatus
		}
		on := "yes"
		if !j.Enabled {
			on = "no"
		}
		fmt.Fprintf(w, "%s\t%s\t%s\t%s\t%s\t%s\n", j.ID, on, j.Cron, next, last, danger.SanitizeInline(j.Name))
	}
	return w.Flush()
}

// ── add ─────────────────────────────────────────────────────────────────

func scheduleAdd(st *schedule.Store, args []string) error {
	fs := flag.NewFlagSet("schedule add", flag.ContinueOnError)
	name := fs.String("name", "", "human label")
	cron := fs.String("cron", "", "cron expression or @macro")
	deliver := fs.String("deliver", "stdout", "stdout | log | telegram | telegram:<chatID>")
	tz := fs.String("tz", "", "IANA timezone (default UTC)")
	catchup := fs.Bool("catchup", false, "run once on startup if a fire was missed while down")
	disabled := fs.Bool("disabled", false, "add without enabling")
	if err := fs.Parse(args); err != nil {
		return err
	}
	rest := fs.Args()
	// The flag package stops at the first non-flag, so a flag placed after the
	// task text would be stored inside the job's task and never applied.
	// Refuse it unless an explicit "--" separated the task.
	if consumed := len(args) - len(rest); consumed == 0 || args[consumed-1] != "--" {
		for _, a := range rest {
			if isFlagLike(a) {
				return fmt.Errorf("flag %q after the task text — flags must come before the task; "+
					"quote the whole task as a single argument, or put it after \"--\" "+
					"(e.g. odek schedule add --cron \"...\" -- <task>)", a)
			}
		}
	}
	task := strings.TrimSpace(strings.Join(rest, " "))
	if *cron == "" || task == "" {
		return fmt.Errorf(`usage: odek schedule add --cron "<expr>" [flags] <task>`)
	}
	del, err := parseDeliver(*deliver)
	if err != nil {
		return err
	}
	job := schedule.Job{
		Name:     *name,
		Cron:     *cron,
		Task:     task,
		Deliver:  del,
		Timezone: *tz,
		Catchup:  *catchup,
		Enabled:  !*disabled,
	}
	if job.Name == "" {
		job.Name = firstWords(task, 6)
	}
	saved, err := st.Add(job)
	if err != nil {
		return err
	}
	defTZ := defaultScheduleTZ()
	next := "—"
	if s, err := jobSchedule(saved, defTZ); err == nil {
		if nt := s.Next(time.Now()); !nt.IsZero() {
			next = nt.Local().Format(time.RFC1123)
		}
	}
	state := "enabled"
	if !saved.Enabled {
		state = "disabled"
	}
	fmt.Printf("Added %s (%s, %s)\n  cron:    %s\n  deliver: %s\n  next:    %s\n",
		saved.ID, danger.SanitizeInline(saved.Name), state, saved.Cron, deliverString(saved.Deliver), next)
	return nil
}

// ── rm / enable / disable ───────────────────────────────────────────────

func scheduleRemove(st *schedule.Store, args []string) error {
	if len(args) < 1 {
		return fmt.Errorf("usage: odek schedule rm <id>")
	}
	if err := st.Remove(args[0]); err != nil {
		return err
	}
	fmt.Printf("Removed %s\n", args[0])
	return nil
}

func scheduleSetEnabled(st *schedule.Store, args []string, enabled bool) error {
	verb := "enable"
	if !enabled {
		verb = "disable"
	}
	if len(args) < 1 {
		return fmt.Errorf("usage: odek schedule %s <id>", verb)
	}
	if err := st.SetEnabled(args[0], enabled); err != nil {
		return err
	}
	fmt.Printf("%sd %s\n", verb, args[0])
	return nil
}

// ── next ────────────────────────────────────────────────────────────────

func scheduleNext(st *schedule.Store, args []string) error {
	if len(args) < 1 {
		return fmt.Errorf(`usage: odek schedule next <id|"cron-expr">`)
	}
	job, ok, err := st.Get(args[0])
	if err != nil {
		return err // surface a corrupt/unreadable store, not a misleading cron error
	}
	tz := defaultScheduleTZ()
	var s *schedule.Schedule
	if ok && len(args) == 1 {
		sc, err := jobSchedule(job, tz)
		if err != nil {
			return err
		}
		s = sc
		fmt.Printf("Job %s (%s): %s\n", job.ID, danger.SanitizeInline(job.Name), job.Cron)
	} else {
		// A quoted expression, or its five fields as separate arguments.
		expr := strings.Join(args, " ")
		sc, label, err := exprSchedule(expr, tz)
		if err != nil {
			return err
		}
		s = sc
		fmt.Printf("Expression: %s (%s)\n", expr, label)
	}
	t := time.Now()
	for range 5 {
		t = s.Next(t)
		if t.IsZero() {
			fmt.Println("  (no further fires within the search horizon)")
			break
		}
		fmt.Printf("  %s\n", t.Local().Format(time.RFC1123))
	}
	return nil
}

// ── run (once, now) ─────────────────────────────────────────────────────

func scheduleRunNow(args []string) error {
	if len(args) < 1 {
		return fmt.Errorf("usage: odek schedule run <id>")
	}
	st, err := schedule.NewStore()
	if err != nil {
		return err
	}
	job, ok, err := st.Get(args[0])
	if err != nil {
		return err
	}
	if !ok {
		return fmt.Errorf("no job with ID %q", args[0])
	}

	resolved := config.LoadConfig(config.CLIFlags{})
	applyImplicitSandboxDefault(&resolved)
	if err := approveProjectSandbox(resolved, os.Stdin, os.Stdout); err != nil {
		return err
	}
	system := buildSystemPrompt(resolved)
	ctx, cancel := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer cancel()

	mcpTools, mcpCleanup, err := buildScheduledMCPTools(resolved)
	if err != nil {
		return err
	}
	defer mcpCleanup()

	fmt.Fprintf(os.Stderr, "Running %s (%s)…\n", job.ID, danger.SanitizeInline(job.Name))
	result, _, err := runTaskHeadless(ctx, resolved, system, job.Task, mcpTools)
	if err != nil {
		return fmt.Errorf("run: %w", err)
	}
	if err := (cliDeliverer{resolved: resolved}).Deliver(ctx, job, result); err != nil {
		return fmt.Errorf("deliver: %w", err)
	}
	return nil
}

// ── daemon ──────────────────────────────────────────────────────────────

func scheduleDaemon(_ []string) error {
	unlock, err := acquireScheduleLock()
	if err != nil {
		return err
	}
	defer unlock()

	resolved := config.LoadConfig(config.CLIFlags{})
	applyImplicitSandboxDefault(&resolved)
	if err := approveProjectSandbox(resolved, os.Stdin, os.Stdout); err != nil {
		return err
	}
	system := buildSystemPrompt(resolved)
	st, err := schedule.NewStore()
	if err != nil {
		return err
	}

	// Connect MCP servers once (if any) and share them across every fire.
	mcpTools, mcpCleanup, err := buildScheduledMCPTools(resolved)
	if err != nil {
		return err
	}
	defer mcpCleanup()

	logger := newOperationalSurfaceLogger("schedule")
	sched := schedule.New(st,
		agentRunner{resolved: resolved, system: system, mcpTools: mcpTools},
		cliDeliverer{resolved: resolved},
		schedulerOptions(resolved.Schedules, logger),
	)

	ctx, cancel := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer cancel()

	// Start the storage-maintenance janitor (expired sessions, audit records,
	// plans, skill skips, log rotation), tied to the daemon's lifetime.
	startStorageMaintenance(ctx, resolved)

	jobs, _ := st.List()
	enabled := 0
	for _, j := range jobs {
		if j.Enabled {
			enabled++
		}
	}
	fmt.Fprintf(os.Stderr, "odek schedule daemon ⏰  %d job(s) loaded (%d enabled). Ctrl-C to stop.\n", len(jobs), enabled)

	diagnostics.Emit(events.Event{Type: "service_started", Data: map[string]any{"component": "schedule"}})
	defer diagnostics.Emit(events.Event{Type: "service_stopped", Data: map[string]any{"component": "schedule"}})
	if err := sched.Run(ctx); err != nil && err != context.Canceled {
		return err
	}
	fmt.Fprintln(os.Stderr, "odek schedule daemon: stopped")
	return nil
}

// ── Runner / Deliverer implementations ──────────────────────────────────

// agentRunner runs each job's task through a fresh, headless odek agent using
// the config resolved at daemon startup. mcpTools are connected once and reused.
type agentRunner struct {
	resolved config.ResolvedConfig
	system   string
	mcpTools []odek.Tool
}

func (r agentRunner) Run(ctx context.Context, job schedule.Job) (string, int64, error) {
	return runTaskHeadless(ctx, r.resolved, r.system, job.Task, r.mcpTools)
}

// cliDeliverer routes results to stdout or Telegram, honouring a
// per-job chat ID (falling back to the configured default_chat_id).
type cliDeliverer struct {
	resolved config.ResolvedConfig
}

func (d cliDeliverer) Deliver(ctx context.Context, job schedule.Job, result string) error {
	switch job.Deliver.Kind {
	case schedule.DeliverStdout:
		fmt.Printf("\n── %s · %s ──\n%s\n", danger.SanitizeInline(redact.RedactSecrets(job.Name)), time.Now().Format(time.RFC1123), danger.EscapeTerminalText(redact.RedactSecrets(result)))
		return nil
	case schedule.DeliverLog:
		return appendScheduleLog(job, result)
	case schedule.DeliverTelegram:
		return d.deliverTelegram(ctx, job, result)
	default:
		return fmt.Errorf("unknown delivery kind %q", job.Deliver.Kind)
	}
}

func (d cliDeliverer) deliverTelegram(ctx context.Context, job schedule.Job, result string) error {
	if d.resolved.Telegram.Token == "" {
		return fmt.Errorf("telegram bot_token not configured")
	}
	chatID := job.Deliver.ChatID
	if chatID == 0 {
		chatID = d.resolved.Telegram.DefaultChatID
	}
	if chatID == 0 {
		return fmt.Errorf("no chat id (set the job's telegram:<chatID> or telegram.default_chat_id)")
	}
	bot := telegram.NewBotFromConfig(d.resolved.Telegram)
	return sendTelegramResult(ctx, bot, chatID, result)
}

// sendTelegramResult delivers a scheduled task's result to Telegram, mirroring
// the live bot's Handler.SendResponse pipeline: the result (odek markdown) is
// converted to Telegram MarkdownV2 and chunked via FormatResponse, then each
// chunk is sent with MarkdownV2 and retried as plain text if Telegram rejects
// the formatting. Without this the raw "**bold**" markdown is delivered as
// literal asterisks. Uses the context-aware send so a stuck delivery doesn't
// block the scheduler's graceful shutdown.
func sendTelegramResult(ctx context.Context, bot *telegram.Bot, chatID int64, result string) error {
	// Redact before formatting: this sink leaves the machine, and the
	// sibling cliDeliverer log-file path already redacts the same result —
	// delivery sinks must not disagree about secrets (a scheduled run that
	// echoed a credential used to ship it to Telegram in clear).
	chunks, err := telegram.FormatResponse(redact.RedactSecrets(result))
	if err != nil {
		return fmt.Errorf("format response: %w", err)
	}
	for _, chunk := range chunks {
		if chunk == "" {
			continue
		}
		// Retried as stripped plain text only when Telegram rejects the markup.
		if _, err := bot.SendWithPlainFallbackContext(ctx, chatID, chunk, &telegram.SendOpts{ParseMode: telegram.ParseModeMarkdownV2}); err != nil {
			return err
		}
	}
	return nil
}

// ── embedded scheduler (inside `odek telegram`) ─────────────────────────

// scheduleUnlockRef holds the embedded scheduler's pid-lock releaser so the
// Telegram graceful-restart path can release it before os.Exit(0), mirroring
// instanceLockRef. Without this the restarted child would see a live lock and
// skip starting its scheduler.
var scheduleUnlockRef func()

// scheduleStopRef stops the embedded scheduler's run loop. Wired at bot
// startup so the graceful-restart failure path can halt scheduling when it
// cannot re-acquire the schedule lock (halting beats double-firing).
var scheduleStopRef func()

// mcpCleanupRef holds the embedded scheduler's MCP-connection cleanup so the
// graceful-restart path can run it before os.Exit(0). os.Exit skips deferred
// functions, so without this the MCP child processes (e.g. Playwright/Chromium)
// would leak across every /restart.
var mcpCleanupRef func()

// scheduleReloadRef points at the running embedded scheduler's Reload method so
// the Telegram `/schedule` commands can force an immediate reconcile after an
// edit instead of waiting for the mtime poll. nil when no embedded scheduler is
// running (disabled, or an external daemon holds the lock) — callers treat a nil
// ref as a no-op and rely on the file write being picked up by whoever schedules.
var scheduleReloadRef func()

// telegramRunner runs a job's task headlessly and accounts its token usage
// against the bot's daily budget.
type telegramRunner struct {
	resolved config.ResolvedConfig
	system   string
	bot      *telegram.Bot
	mcpTools []odek.Tool
}

func (r telegramRunner) Run(ctx context.Context, job schedule.Job) (string, int64, error) {
	budgeted := r.resolved.Telegram.DailyTokenBudget > 0
	if budgeted {
		// Pre-flight: refuse if the budget is already exhausted, WITHOUT mutating
		// it (DailyTokenUsage is read-only; CheckDailyBudget would charge the
		// probe amount on every fire).
		if used, limit := r.bot.DailyTokenUsage(); limit > 0 && used >= limit {
			return "", 0, fmt.Errorf("daily token budget exhausted (%d/%d tokens)", used, limit)
		}
	}
	var taint scheduledRunTaint
	result, tokens, err := telegramScheduledHeadlessRun(withScheduledRunTaint(ctx, &taint), r.resolved, r.system, job.Task, r.mcpTools)
	// The delivery that follows writes this result into the chat's
	// conversation; it must inherit what the run ingested. Only store for
	// successful Telegram deliveries (and clear any stale entry otherwise) so
	// non-Telegram or failed runs do not leak taint state in the global map.
	if err == nil && job.Deliver.Kind == schedule.DeliverTelegram && result != "" {
		rememberScheduledRunTaint(job.ID, taint.get())
	} else {
		scheduledRunTaints.Delete(job.ID)
	}
	// Bill whatever the run consumed, also when it failed: the tokens were
	// spent at the provider either way.
	if budgeted && tokens > 0 {
		_ = r.bot.CheckDailyBudget(tokens) // best-effort
	}
	return result, tokens, err
}

// telegramScheduledHeadlessRun runs a Telegram-scheduled job (a seam for tests).
var telegramScheduledHeadlessRun = runTaskHeadless

// telegramDeliverer delivers via the live bot for telegram jobs (sharing its
// client and rate limiting) and falls back to the CLI deliverer for stdout/log.
//
// sessions, when set, lets a delivered result be recorded into the target
// chat's conversation (Option B) so a follow-up message in that chat sees what
// the schedule posted. The scheduled run itself stays isolated — only its
// output is written back.
type telegramDeliverer struct {
	bot      *telegram.Bot
	fallback cliDeliverer
	sessions *telegram.SessionManager
	log      schedule.Logger
}

func (d telegramDeliverer) Deliver(ctx context.Context, job schedule.Job, result string) error {
	defer scheduledRunTaints.Delete(job.ID)
	if job.Deliver.Kind != schedule.DeliverTelegram {
		return d.fallback.Deliver(ctx, job, result)
	}
	chatID := job.Deliver.ChatID
	if chatID == 0 {
		chatID = d.fallback.resolved.Telegram.DefaultChatID
	}
	if chatID == 0 {
		return fmt.Errorf("no chat id (set the job's telegram:<chatID> or telegram.default_chat_id)")
	}
	if err := sendTelegramResult(ctx, d.bot, chatID, result); err != nil {
		return err
	}
	// Best-effort: record the delivered turn into the chat's conversation so
	// the agent can follow up on it. A failure here must NOT fail the run — the
	// message was already sent — so it is logged, not returned.
	if err := d.recordScheduledTurn(chatID, job, result); err != nil && d.log != nil {
		d.log.Error("schedule: record delivered turn into session failed", "id", job.ID, "chat", chatID, "error", err)
	}
	return nil
}

// recordScheduledTurn appends the scheduled task and its result to the target
// chat's EXISTING session, so a later interactive turn has them in context. It
// deliberately does NOT create a session when none exists: a notification-only
// chat (one that's never been used interactively) shouldn't accumulate an
// ever-growing transcript of scheduled posts. The write is serialized with the
// interactive handler — and with concurrent deliveries to the same chat —
// through the per-chat mutex, so it can't interleave with a live turn's
// read-modify-write of the same session.
func (d telegramDeliverer) recordScheduledTurn(chatID int64, job schedule.Job, result string) error {
	if d.sessions == nil || result == "" {
		return nil
	}

	slot := pinChat(chatID)
	slot.mu.Lock()
	defer unpinChat(chatID, slot)

	cs, err := d.sessions.Load(chatID)
	if err != nil {
		return err
	}
	if cs == nil {
		return nil // no active conversation to attach to — deliver-only
	}

	// The result is written as the assistant's own words, outside any
	// untrusted wrapper, so the run's ingest taint has to travel with it or
	// later turns in this chat would treat injected content as trusted.
	taint := takeScheduledRunTaint(job.ID)
	if taint.untrusted {
		d.sessions.MarkUntrustedIngested(chatID)
	}
	if taint.episode {
		d.sessions.MarkEpisodeUntrusted(chatID)
	}
	d.sessions.MarkTaintSpans(chatID, taint.spans)

	label := job.Name
	if label == "" {
		label = job.ID
	}

	msgs := make([]session.Message, len(cs.Messages), len(cs.Messages)+2)
	copy(msgs, cs.Messages)

	// Normally append a user turn (clearly marked as scheduler-originated, not
	// typed live) followed by the assistant result — well-formed and ready for
	// the next user message. But an existing session can already END on a bare
	// user message (a turn cancelled before the agent replied, or a
	// context-injection command). Appending another user turn there would put
	// two user messages back-to-back, which strict providers (Anthropic) reject
	// on the next call. In that case fold the label into a single assistant
	// message so roles stay alternating. Either way the session ends on an
	// assistant turn. Secrets are redacted by Store.Save.
	if n := len(msgs); n > 0 && msgs[n-1].Role == "user" {
		msgs = append(msgs, session.Message{
			Role:    "assistant",
			Content: fmt.Sprintf("⏰ [scheduled task %q ran]\n%s", label, result),
		})
	} else {
		msgs = append(msgs,
			session.Message{Role: "user", Content: fmt.Sprintf("⏰ [scheduled task %q ran]\n%s", label, job.Task)},
			session.Message{Role: "assistant", Content: result},
		)
	}
	return d.sessions.Save(chatID, msgs)
}

// scheduledRunTaintState is what a scheduled run's content may carry into the
// chat it is delivered to: untrusted is the delegation taint (the run ingested
// externally sourced content), episode the memory-gate taint, spans the
// untrusted-span state its content recorded (spans and overflow filter).
type scheduledRunTaintState struct {
	untrusted bool
	episode   bool
	spans     session.TaintState
}

// scheduledRunTaint is a write-once-per-run sink the headless run fills in.
type scheduledRunTaint struct {
	mu    sync.Mutex
	state scheduledRunTaintState
	seen  bool
}

func (t *scheduledRunTaint) set(s scheduledRunTaintState) {
	t.mu.Lock()
	t.state, t.seen = s, true
	t.mu.Unlock()
}

// get returns the recorded taint. A run that never reported (it failed before
// finishing, or a stub) has unknown provenance and counts as tainted.
func (t *scheduledRunTaint) get() scheduledRunTaintState {
	t.mu.Lock()
	defer t.mu.Unlock()
	if !t.seen {
		return scheduledRunTaintState{untrusted: true, episode: true}
	}
	return t.state
}

type scheduledRunTaintKey struct{}

func withScheduledRunTaint(ctx context.Context, t *scheduledRunTaint) context.Context {
	return context.WithValue(ctx, scheduledRunTaintKey{}, t)
}

func scheduledRunTaintFrom(ctx context.Context) *scheduledRunTaint {
	t, _ := ctx.Value(scheduledRunTaintKey{}).(*scheduledRunTaint)
	return t
}

// scheduledRunTaints hands a run's taint to the delivery of its result, keyed
// by job ID (a job does not overlap itself).
var scheduledRunTaints sync.Map

func rememberScheduledRunTaint(jobID string, s scheduledRunTaintState) {
	scheduledRunTaints.Store(jobID, s)
}

// takeScheduledRunTaint returns and clears the taint recorded for the job's
// latest run. A result with no recorded run has unknown provenance and counts
// as tainted.
func takeScheduledRunTaint(jobID string) scheduledRunTaintState {
	if v, ok := scheduledRunTaints.LoadAndDelete(jobID); ok {
		return v.(scheduledRunTaintState)
	}
	return scheduledRunTaintState{untrusted: true, episode: true}
}

// startSchedulerForBot starts the embedded scheduler unless an external
// `odek schedule daemon` already holds the lock (in which case the bot defers
// to it, to avoid double-firing). It returns a stop func that releases the
// lock; the scheduler goroutine itself stops when ctx is cancelled.
func startSchedulerForBot(ctx context.Context, bot *telegram.Bot, resolved config.ResolvedConfig, system string, log telegram.Logger, st *schedule.Store, sessions *telegram.SessionManager) func() {
	if !resolved.Schedules.Enabled {
		log.Info("schedule: embedded scheduler disabled by config")
		return func() {}
	}
	if st == nil {
		log.Error("schedule: store unavailable, embedded scheduler not started")
		return func() {}
	}
	unlock, err := acquireScheduleLock()
	if err != nil {
		log.Info("schedule: embedded scheduler not started", "reason", err.Error())
		return func() {}
	}
	// Connect MCP servers once and share across fires. A failure here must not
	// take down the bot — log and continue without MCP tools for scheduled jobs.
	mcpTools, mcpCleanup, err := buildScheduledMCPTools(resolved)
	if err != nil {
		log.Error("schedule: MCP connect failed, scheduled jobs run without MCP tools", "error", err)
		mcpTools, mcpCleanup = nil, func() {}
	}
	sched := schedule.New(st,
		telegramRunner{resolved: resolved, system: system, bot: bot, mcpTools: mcpTools},
		telegramDeliverer{bot: bot, fallback: cliDeliverer{resolved: resolved}, sessions: sessions, log: log},
		schedulerOptions(resolved.Schedules, log),
	)
	scheduleUnlockRef = unlock
	mcpCleanupRef = mcpCleanup
	scheduleReloadRef = sched.Reload
	done := make(chan struct{})
	go func() {
		defer close(done)
		_ = sched.Run(ctx)
	}()

	enabled := 0
	if jobs, err := st.List(); err == nil {
		for _, j := range jobs {
			if j.Enabled {
				enabled++
			}
		}
	}
	log.Info("schedule: embedded scheduler started", "enabled_jobs", enabled)

	return func() {
		scheduleUnlockRef = nil
		mcpCleanupRef = nil
		scheduleReloadRef = nil
		// Wait for the scheduler to drain in-flight jobs before tearing down the
		// shared MCP connections (otherwise a draining run sees broken pipes and
		// persists a misleading error state) and releasing the lock. Bounded so a
		// stuck job can't block shutdown indefinitely.
		select {
		case <-done:
		case <-time.After(20 * time.Second):
			log.Error("schedule: drain timed out, proceeding with cleanup")
		}
		mcpCleanup()
		unlock()
	}
}

// ── headless agent execution ────────────────────────────────────────────

// buildHeadlessDangerConfig assembles the danger policy for an unattended
// scheduled run. It starts from the global config, overlays any schedule-
// specific policy, and then applies a non-overrideable safety floor.
//
// Safety floor:
//   - non_interactive is forced to "deny" (no human present to approve)
//   - destructive and blocked classes are always denied
//
// Every class whose default action is prompt (system_write, code_execution,
// install, network_upload, ...) is therefore denied unattended unless a
// schedule-specific override allows it. Overrides can allow network_egress,
// network_upload, system_write, code_execution, install, or unknown for cron
// jobs.
func buildHeadlessDangerConfig(resolved config.ResolvedConfig) danger.DangerousConfig {
	// resolved.Dangerous is shared by every fire — and, under `odek telegram`,
	// by every chat turn — so the map and lists are copied before anything is
	// written. Aliasing them once locked later chat turns to the floor and let
	// concurrent fires race on the same map.
	dangerCfg := resolved.Dangerous
	dangerCfg.Classes = make(map[danger.RiskClass]danger.Action, len(resolved.Dangerous.Classes)+8)
	for k, v := range resolved.Dangerous.Classes {
		dangerCfg.Classes[k] = v
	}
	dangerCfg.Allowlist = append([]string(nil), resolved.Dangerous.Allowlist...)
	dangerCfg.Denylist = append([]string(nil), resolved.Dangerous.Denylist...)
	mergeScheduleDangerous(&dangerCfg, resolved.Schedules.Dangerous)

	deny := "deny"
	dangerCfg.NonInteractive = &deny
	// Non-overrideable floor. Destructive and blocked are irreversible or
	// hard-coded malicious; scheduled runs must never execute them.
	// Persistence (deferred-execution writes) and unread_exec (unread
	// script execution) join the floor: no human is present for the
	// per-write/per-script review those classes exist to force.
	for _, cls := range []danger.RiskClass{
		danger.Destructive,
		danger.Blocked,
		danger.Persistence,
		danger.UnreadExec,
	} {
		dangerCfg.Classes[cls] = danger.Deny
	}
	// code_execution and install are denied unattended unless
	// schedules.dangerous grants them explicitly (docs/SCHEDULES.md, "Safety:
	// unattended tasks"). Both run arbitrary code (install through package
	// lifecycle scripts). The global class is tuned for interactive sessions
	// with a human present; a headless run starts the default sandbox only
	// when Docker is available and degrades with a warning otherwise, so the
	// floor must not depend on a container. A silently ignored grant looks
	// like a broken scheduler, so say so.
	for _, cls := range []danger.RiskClass{danger.CodeExecution, danger.Install} {
		if _, explicit := resolved.Schedules.Dangerous.Classes[cls]; explicit {
			continue
		}
		if dangerCfg.Classes[cls] == danger.Allow {
			fmt.Fprintf(os.Stderr, "odek schedule: ignoring global dangerous.classes.%s=allow for this unattended run; "+
				"set schedules.dangerous.classes.%s to grant it to scheduled jobs\n", cls, cls)
		}
		dangerCfg.Classes[cls] = danger.Deny
	}
	// Allowlist. An exact entry is allowed before any class check, so a
	// GLOBAL entry that reaches a floored class ("bash -c …" is code_execution)
	// would bypass the floor; those are dropped, loudly. A schedules.dangerous
	// allowlist entry is an explicit unattended grant with the same standing
	// as a class grant and is always kept (the documented
	// `"allowlist": ["go test ./..."]` needs no class grant). The reference
	// is the floor alone — classes the operator's own defaults merely deny
	// keep their entries, exactly as for sub-agent caps.
	floorRef := danger.DangerousConfig{Classes: make(map[danger.RiskClass]danger.Action)}
	for _, cls := range subagentRiskCapOrder {
		if cls != danger.Blocked { // blocked must stay denied (config validation)
			floorRef.Classes[cls] = danger.Allow
		}
	}
	floorRef.Classes[danger.UnreadExec] = danger.Allow
	for _, cls := range []danger.RiskClass{
		danger.Destructive, danger.Blocked, danger.Persistence, danger.UnreadExec,
		danger.CodeExecution, danger.Install,
	} {
		if dangerCfg.Classes[cls] == danger.Deny {
			floorRef.Classes[cls] = danger.Deny
		}
	}
	scheduleEntries := make(map[string]bool, len(resolved.Schedules.Dangerous.Allowlist))
	for _, e := range resolved.Schedules.Dangerous.Allowlist {
		scheduleEntries[e] = true
	}
	kept := make([]string, 0, len(dangerCfg.Allowlist))
	for _, entry := range dangerCfg.Allowlist {
		if scheduleEntries[entry] {
			kept = append(kept, entry)
			continue
		}
		var floored danger.RiskClass
		for _, cls := range danger.Analyze(entry).Effects {
			if floorRef.ActionFor(cls) == danger.Deny {
				floored = cls
				break
			}
		}
		if floored == "" {
			kept = append(kept, entry)
			continue
		}
		fmt.Fprintf(os.Stderr, "odek schedule: dropping global dangerous.allowlist entry %q for this unattended run (%s is denied unattended); "+
			"add it to schedules.dangerous.allowlist to grant it to scheduled jobs\n", entry, floored)
	}
	dangerCfg.Allowlist = kept
	return dangerCfg
}

// headlessParentRiskCap is the risk cap an unattended parent stamps into
// every delegate_tasks envelope: the highest-ranked class its floored policy
// ALLOWS without a human. With no approver present, prompt is deny, so the
// cap is computed from Allow alone — effectiveMaxRisk (which treats prompt as
// not-denied) would report system_write and still admit a code_execution
// child. Under the default floor this is network_egress; an explicit
// schedules.dangerous grant of code_execution raises it to code_execution.
// Empty allow set ⇒ parentRiskCapNone (children get no authority).
func headlessParentRiskCap(dc *danger.DangerousConfig) string {
	if dc == nil {
		return parentRiskCapNone
	}
	// The cap is rank-based (applyParentRiskCap denies every class ranked
	// ABOVE it), so it is only sound when everything above it is denied: it
	// must sit strictly below the LOWEST-ranked class the floored policy does
	// not allow. With no human present, prompt is deny. Under the default
	// floor install (rank 3) is denied, so the cap is local_write — a
	// network_egress cap would leave install open one hop down, and a
	// documented system_write grant would lift the cap over code_execution.
	lowestDenied := 1 << 30
	for _, cls := range subagentRiskCapOrder {
		if dc.ActionFor(cls) != danger.Allow {
			if r := danger.Rank(cls); r < lowestDenied {
				lowestDenied = r
			}
		}
	}
	for _, cls := range subagentRiskCapOrder { // highest rank first
		if dc.ActionFor(cls) == danger.Allow && danger.Rank(cls) < lowestDenied {
			return string(cls)
		}
	}
	return parentRiskCapNone
}

// headlessToolConfig is the tool configuration for an unattended run: the
// interactive configuration plus the risk cap the parent stamps into every
// delegate_tasks envelope, so a child cannot reopen a class the floor closed
// by reloading global config or selecting a shipped profile.
func headlessToolConfig(resolved config.ResolvedConfig, dc danger.DangerousConfig) toolConfig {
	tcfg := toolConfigFromResolved(resolved)
	tcfg.ParentRiskCap = headlessParentRiskCap(&dc)
	return tcfg
}

// runTaskHeadless builds a fresh agent with no terminal renderer and no
// interactive approver and runs one task to completion, returning the final
// text and the tokens it consumed. mcpTools are pre-connected MCP tools shared
// across fires (the builtin tools are rebuilt per call — they're cheap and
// must not be shared concurrently); pass nil for none.
//
// Safety: a scheduled task runs unattended, so there is no human to answer an
// approval prompt. builtinTools is given a nil approver, which means a
// Prompt-class op would fall back to DangerousConfig.NonInteractiveAction().
// The danger policy used is built by buildHeadlessDangerConfig, which applies
// a non-overrideable safety floor on top of the global + schedule-specific
// policy. Project-level odek.json is not allowed to set schedules.dangerous.
func runTaskHeadless(ctx context.Context, resolved config.ResolvedConfig, system, task string, mcpTools []odek.Tool) (string, int64, error) {
	dangerCfg := buildHeadlessDangerConfig(resolved)

	tools := builtinTools(dangerCfg, nil, nil, resolved.MaxConcurrency, resolved.APIKey, headlessToolConfig(resolved, dangerCfg), nil)

	// Sandbox: the same default-on posture as `run` — the container binds
	// the shell/file tools when Docker is available; an implicit failure
	// degrades with a warning (ODEK_REQUIRE_SANDBOX=1 makes it fatal). The
	// danger floor above, not the container, is the hard guarantee.
	containerName, sandboxCleanup, _, err := ensureSandbox(resolved, tools, sandboxConfigFromResolved(resolved))
	if err != nil {
		return "", 0, err
	}
	if sandboxCleanup != nil {
		defer func() { _ = sandboxCleanup() }()
	}
	system = withSandboxEnvironment(system, containerName)

	// Background commands for scheduled runs: headless semantics — jobs die
	// when the run ends (process-scoped key, Shutdown below). Bound to the
	// same container as the foreground tools.
	bgRT := newBackgroundRuntime(backgroundSettingsFromResolved(resolved), fmt.Sprintf("sched-%d", time.Now().UnixNano()), containerName, nil)
	defer bgRT.Shutdown()
	tools = appendBackgroundTools(tools, bgRT)

	tools = append(tools, mcpTools...)

	// Apply tool filtering based on configuration (after MCP tools are appended
	// so disabled/enabled lists can reference MCP tool names too).
	tools = filterBuiltinTools(tools, resolved.Tools, nil)

	// Capture cumulative token usage from the final iteration so the Runner
	// can report it (the engine logs it; the bot bills it against the budget).
	// RunWithMessages drives the loop synchronously on this goroutine, so the
	// callback needs no synchronisation.
	var lastInfo loop.IterationInfo

	injectionGuard, err := guard.New(&resolved.Guard)
	if err != nil {
		return "", 0, fmt.Errorf("guard: %w", err)
	}
	if injectionGuard != nil {
		defer injectionGuard.Close()
		SetToolOutputGuard(injectionGuard, resolved.Guard)
	}

	schedCfg := odek.Config{
		Model:             resolved.Model,
		BaseURL:           resolved.BaseURL,
		APIKey:            resolved.APIKey,
		MaxIterations:     resolved.MaxIter,
		MaxToolParallel:   resolved.MaxToolParallel,
		SystemMessage:     system,
		UntrustedWrapper:  wrapEngineContext,
		RuntimeContext:    odek.BuildRuntimeContext("schedule"),
		NoProjectFile:     resolved.NoAgents,
		Thinking:          resolved.Thinking,
		Temperature:       0,
		Tools:             tools,
		ToolFilter:        odek.ToolFilterConfig{Enabled: resolved.Tools.Enabled, Disabled: resolved.Tools.Disabled},
		Renderer:          render.New(io.Discard, false), // silent: unattended
		InteractionMode:   "off",
		PromptCaching:     resolved.PromptCaching,
		AnnounceBudget:    &resolved.AnnounceBudget,
		Compaction:        resolved.Compaction,
		Verify:            verifyEngineCfg(resolved),
		VerifyModel:       resolved.Verify.Model,
		IterationCallback: func(info loop.IterationInfo) { lastInfo = info },
		Guard:             injectionGuard,
		GuardConfig:       resolved.Guard,
		// Scheduled jobs may analyze memory and past sessions (e.g. proactive
		// nudges over open goals), so they get the same memory wiring as
		// interactive runs (see cmd/odek/main.go).
		MemoryDir:       expandHome("~/.odek/memory"),
		MemoryConfig:    resolved.Memory,
		DangerousConfig: &dangerCfg,
		Limits:          resolved.Limits,
	}
	applyResolvedProvider(&schedCfg, resolved)
	schedCfg.RuntimeLogSurface = "schedule"
	agent, err := odek.New(schedCfg)
	if err != nil {
		return "", 0, err
	}
	defer agent.Close()
	if bgRT != nil {
		agent.SetBackgroundNoticeProvider(bgRT.provider)
	}

	// RunWithMessages now restores the engine's current system prompt at the
	// runLoop choke point. Keeping the returned history lets unattended runs
	// receive the same IPI ingest/divergence audit as interactive surfaces.
	auditID := fmt.Sprintf("schedule-%d", time.Now().UnixNano())
	agent.SetToolSessionID(auditID)
	auditStore := session.NewAuditStore(expandHome("~/.odek/sessions"))
	ctx = withAuditRecorder(ctx, auditStore, auditID, 1)
	ctx = withReadLedger(ctx, auditID)
	// Each scheduled run has its own ledger key; nothing reuses it afterwards.
	defer danger.ForgetReadLedger(auditID)
	result, messages, err := agent.RunWithMessages(ctx, []session.Message{{Role: "user", Content: task}})
	recordTurnAudit(auditStore, auditID, 1, task, messages)
	if sink := scheduledRunTaintFrom(ctx); sink != nil {
		sink.set(scheduledRunTaintState{
			untrusted: agent.UntrustedIngested(),
			episode:   len(session.EpisodeTaintSources(messages)) > 0,
			spans:     agent.TaintState(messages),
		})
	}
	tokens := dailyBudgetTokens(lastInfo)
	return result, tokens, err
}

// mergeScheduleDangerous overlays schedule-specific dangerous policy onto the
// global policy. It mutates base in place. Lists are appended; scalar/map
// fields in schedule override global. Schedule policy comes from operator-
// controlled sources only (~/.odek/config.json and ODEK_SCHEDULES_DANGEROUS_*
// env vars); project-level odek.json is rejected by the config loader.
func mergeScheduleDangerous(base *danger.DangerousConfig, schedule danger.DangerousConfig) {
	if schedule.Classes != nil {
		if base.Classes == nil {
			base.Classes = make(map[danger.RiskClass]danger.Action)
		}
		for k, v := range schedule.Classes {
			base.Classes[k] = v
		}
	}
	base.Allowlist = append(base.Allowlist, schedule.Allowlist...)
	base.Denylist = append(base.Denylist, schedule.Denylist...)
	if schedule.DefaultAction != nil {
		base.DefaultAction = schedule.DefaultAction
	}
	if schedule.NonInteractive != nil {
		base.NonInteractive = schedule.NonInteractive
	}
}

// buildScheduledMCPTools connects the configured MCP servers ONCE so the
// connections can be reused across every scheduled fire (the MCP client
// serialises calls with a mutex, so sharing across concurrent runs is safe),
// instead of reconnecting per fire. Returns the tools, a cleanup to close the
// connections, and any error. With no MCP servers it's a no-op.
func buildScheduledMCPTools(resolved config.ResolvedConfig) ([]odek.Tool, func(), error) {
	if len(resolved.MCPServers) == 0 {
		return nil, func() {}, nil
	}
	var tools []odek.Tool
	cleanup, err := loadMCPTools(resolved, &tools)
	if err != nil {
		return nil, func() {}, fmt.Errorf("mcp: %w", err)
	}
	return tools, cleanup, nil
}

// ── helpers ─────────────────────────────────────────────────────────────

// schedulerOptions builds engine options from the resolved config, falling
// back to UTC if the configured default timezone can't be loaded.
func schedulerOptions(sc config.ScheduleConfig, logger schedule.Logger) schedule.Options {
	loc := time.UTC
	if sc.Timezone != "" {
		if l, err := time.LoadLocation(sc.Timezone); err == nil {
			loc = l
		} else {
			logger.Error("schedule: invalid default timezone, using UTC", "timezone", sc.Timezone, "error", err)
		}
	}
	return schedule.Options{
		MaxConcurrent: sc.MaxConcurrent,
		DefaultTZ:     loc,
		Catchup:       sc.Catchup,
		Logger:        logger,
	}
}

// defaultScheduleTZ resolves the scheduler's default timezone from the
// merged configuration.
func defaultScheduleTZ() *time.Location {
	return schedulerOptions(config.LoadConfig(config.CLIFlags{}).Schedules, schedule.NopLogger{}).DefaultTZ
}

// exprSchedule compiles a bare cron expression in the scheduler's default
// zone (UTC when none is configured), as a job added with it would fire, and
// returns the zone name for display.
func exprSchedule(expr string, defaultTZ *time.Location) (*schedule.Schedule, string, error) {
	loc := defaultTZ
	if loc == nil {
		loc = time.UTC
	}
	sc, err := schedule.ParseInLocation(expr, loc)
	return sc, loc.String(), err
}

// jobSchedule compiles a job's cron in its timezone for display. A job
// without its own timezone uses the scheduler's configured default (the zone
// the engine fires it in), so shown fire times match actual ones.
// defaultTZ is the scheduler's resolved default zone; resolve it once per
// command or surface with defaultScheduleTZ and pass it for every job.
func jobSchedule(j schedule.Job, defaultTZ *time.Location) (*schedule.Schedule, error) {
	loc := time.UTC
	if j.Timezone == "" {
		if defaultTZ != nil {
			loc = defaultTZ
		}
	} else {
		l, err := time.LoadLocation(j.Timezone)
		if err != nil {
			return nil, err
		}
		loc = l
	}
	return schedule.ParseInLocation(j.Cron, loc)
}

// parseDeliver parses a --deliver value: "stdout", "log", "telegram", or
// "telegram:<chatID>".
func parseDeliver(s string) (schedule.Delivery, error) {
	kind, rest, _ := strings.Cut(s, ":")
	switch kind {
	case "", schedule.DeliverStdout:
		return schedule.Delivery{Kind: schedule.DeliverStdout}, nil
	case schedule.DeliverLog:
		return schedule.Delivery{Kind: schedule.DeliverLog}, nil
	case schedule.DeliverTelegram:
		d := schedule.Delivery{Kind: schedule.DeliverTelegram}
		if rest != "" {
			id, err := strconv.ParseInt(rest, 10, 64)
			if err != nil {
				return d, fmt.Errorf("invalid telegram chat id %q", rest)
			}
			d.ChatID = id
		}
		return d, nil
	default:
		return schedule.Delivery{}, fmt.Errorf("unknown delivery %q (use stdout, log, telegram, telegram:<chatID>)", s)
	}
}

func deliverString(d schedule.Delivery) string {
	if d.Kind == schedule.DeliverTelegram && d.ChatID != 0 {
		return fmt.Sprintf("telegram:%d", d.ChatID)
	}
	return d.Kind
}

// firstWords returns up to n whitespace-separated words of s, for a default
// job label.
func firstWords(s string, n int) string {
	fields := strings.Fields(s)
	if len(fields) > n {
		fields = fields[:n]
	}
	return strings.Join(fields, " ")
}

// appendScheduleLog delivers unaddressed scheduler output to the terminal.
// The operational log records delivery metadata only, never result text.
func appendScheduleLog(job schedule.Job, result string) error {
	_, err := fmt.Fprintf(os.Stdout, "[%s] %s (%s)\n%s\n\n", time.Now().Format(time.RFC3339), danger.SanitizeInline(redact.RedactSecrets(job.Name)), danger.SanitizeInline(job.ID), danger.EscapeTerminalText(redact.RedactSecrets(result)))
	if err != nil {
		diagnostics.Report("schedule", "delivery", "", err)
	} else {
		diagnostics.Emit(events.Event{Type: "schedule_delivered", Data: map[string]any{"component": "schedule", "operation": "delivery", "result_bytes": len(result)}})
	}
	return err
}

// acquireScheduleLock prevents two schedule daemons from firing the same jobs.
// Unlike the Telegram lock it refuses to start when a live daemon holds the
// lock rather than killing it — a running scheduler should not be silently
// usurped. Exclusion is a kernel-arbitrated non-blocking flock (flock.TryLock):
// the previous read-check-write pidfile protocol TOCTOU'd, letting two
// daemons start together and double-fire every job. The pidfile remains as
// a diagnostic (best-effort holder PID), never as the exclusion mechanism;
// the lock file itself persists so concurrent opens always map to the same
// inode (removing it would let a new opener lock a fresh inode).
func acquireScheduleLock() (func(), error) {
	home, err := os.UserHomeDir()
	if err != nil {
		return nil, err
	}
	lockPath := filepath.Join(home, ".odek", "schedule.pid")
	if err := os.MkdirAll(filepath.Dir(lockPath), 0755); err != nil {
		return nil, err
	}
	release, err := flock.TryLock(lockPath)
	if err != nil {
		if errors.Is(err, flock.ErrLocked) {
			// The holder clears the pidfile just before unlocking, so it can
			// be momentarily empty: report the daemon without a PID then.
			if data, rerr := os.ReadFile(lockPath); rerr == nil && strings.TrimSpace(string(data)) != "" {
				return nil, fmt.Errorf("another schedule daemon is already running (PID %s)", strings.TrimSpace(string(data)))
			}
			return nil, fmt.Errorf("another schedule daemon is already running")
		}
		return nil, err
	}
	// Mixed-version gate: a pre-flock daemon (≤ previous release) holds no
	// flock, so TryLock above succeeds even though it is alive and ticking.
	// If the pidfile names a live process other than us, refuse rather than
	// double-fire — the exact failure the flock migration exists to close.
	// Conservative on platforms without /proc (any live non-self pid
	// refuses), matching the pre-flock stance; on Linux the cmdline check
	// keeps a recycled unrelated PID from blocking fresh starts.
	if data, rerr := os.ReadFile(lockPath); rerr == nil {
		if old, perr := strconv.Atoi(strings.TrimSpace(string(data))); perr == nil && old > 1 && old != os.Getpid() {
			alive := syscall.Kill(old, 0) == nil
			if alive {
				owned := true
				if cmdline, cerr := os.ReadFile(fmt.Sprintf("/proc/%d/cmdline", old)); cerr == nil {
					owned = strings.Contains(string(cmdline), "odek")
				}
				if owned {
					release() // do not strand our flock while refusing
					return nil, fmt.Errorf("another schedule daemon is already running (PID %d, pre-flock)", old)
				}
			}
		}
	}
	_ = os.WriteFile(lockPath, []byte(strconv.Itoa(os.Getpid())), 0600)
	// Release clears our PID while the lock is still held: a released lock
	// whose pidfile names this still-living process (a graceful restart keeps
	// the parent alive after spawning its child) would make the mixed-version
	// gate above refuse the successor.
	var once sync.Once
	return func() {
		once.Do(func() {
			if data, rerr := os.ReadFile(lockPath); rerr == nil && strings.TrimSpace(string(data)) == strconv.Itoa(os.Getpid()) {
				_ = os.Truncate(lockPath, 0)
			}
			release()
		})
	}, nil
}
