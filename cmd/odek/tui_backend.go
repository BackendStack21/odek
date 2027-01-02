package main

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"runtime/debug"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"time"

	ktui "github.com/BackendStack21/kTerminalUI"

	"github.com/BackendStack21/odek"
	"github.com/BackendStack21/odek/internal/bgproc"
	"github.com/BackendStack21/odek/internal/config"
	"github.com/BackendStack21/odek/internal/danger"
	"github.com/BackendStack21/odek/internal/guard"
	"github.com/BackendStack21/odek/internal/llmclient"
	"github.com/BackendStack21/odek/internal/resource"
	"github.com/BackendStack21/odek/internal/session"
	"github.com/BackendStack21/odek/internal/tui"
)

// tuiBackend runs the agent for the full-screen interface, in this process
// and without a server. It is the counterpart of handleWS: one long-lived
// goroutine, run, owns the agent and the conversation and does everything
// that has to happen in order. The frames that the agent shares with the
// WebSocket become events of the interface.
type tuiBackend struct {
	resolved config.ResolvedConfig // as configured; never changes
	resume   string                // the session to open first
	put      func(ev any)          // hands an event to the interface
	output   *tuiOutput
	prompter *tuiPrompter
	started  time.Time

	ctx    context.Context
	cancel context.CancelFunc
	done   chan struct{} // closed when run has returned

	env      atomic.Pointer[tuiEnv]
	approver atomic.Pointer[wsApprover]
	info     *wsConnInfo

	mu       sync.Mutex
	ops      []*tuiOp
	current  *tuiOp
	refs     map[string]string // tokens of the sessions that completion has offered
	opening  map[string]int    // sessions queued or actively being opened
	creating bool              // a turn is creating a brand-new session
	poke     chan struct{}
	wakes    chan []byte

	// Frames of a session that the operator has left are dropped: wanted is
	// bumped when another one is asked for, shown follows when it is there.
	wanted, shown atomic.Int64

	prefs tuiPrefsFile

	// Only run uses these.
	agent        *odek.Agent
	bg           *bgRuntime
	guard        guard.Guard
	cleanup      []func()
	conv         *conversation
	deltas       wsDeltaCounters
	turn         wsTurnAnnotator
	send         func(map[string]any)
	live         config.ResolvedConfig // with the model of the last turn
	failure      error                 // why odek quits, to print at the end
	announced    string                // the session that the interface knows of
	promptOfTurn string
}

// tuiEnv is what the pages need besides the agent. It is there before that.
type tuiEnv struct {
	resolved  config.ResolvedConfig
	system    string
	store     *session.Store
	resources *resource.Registry
	bg        *bgproc.Manager
	models    modelLister
	workspace string
	home      string
}

// tuiOp is something for run to do. Stop cancels those that are turns.
type tuiOp struct {
	do     func(ctx context.Context)
	ctx    context.Context
	cancel context.CancelFunc
	turn   bool
}

var errTUIStarting = errors.New("odek is still starting")

func newTUIBackend(resolved config.ResolvedConfig, resume string) *tuiBackend {
	b := &tuiBackend{
		resolved: resolved, resume: resume, started: time.Now(),
		done: make(chan struct{}), poke: make(chan struct{}, 1), wakes: make(chan []byte, 8),
		refs: map[string]string{}, opening: map[string]int{},
	}
	b.ctx, b.cancel = context.WithCancel(context.Background())
	b.prompter = newTUIPrompter(b.ctx, func(ev any) { b.put(ev) })
	b.info = &wsConnInfo{ID: newWSConnID(), Model: resolved.Model, RemoteAddr: "terminal", ConnectedAt: time.Now().UTC(), sink: b.frame}
	b.send = b.turn.wrap(func(m map[string]any) {
		if m["type"] == "session" {
			if sid, _ := m["session_id"].(string); sid != "" {
				b.info.setLive(sid, true)
			}
		}
		b.frame(m)
	})
	return b
}

// ── The interface's side ────────────────────────────────────────────────

// Prompt implements tui.Backend.
func (b *tuiBackend) Prompt(p tui.Prompt) {
	epoch := b.wanted.Load()
	b.enqueue(true, func(ctx context.Context) {
		if epoch == b.wanted.Load() {
			b.prompt(ctx, p)
		}
	})
}

// Stop implements tui.Backend. A prompt that has not started yet is stopped
// as well.
func (b *tuiBackend) Stop() {
	b.mu.Lock()
	if b.current != nil && b.current.turn {
		b.current.cancel()
	}
	for _, op := range b.ops {
		if op.turn {
			op.cancel()
		}
	}
	b.mu.Unlock()
	// Waiting for an approval does not end with the context.
	if a := b.approver.Load(); a != nil {
		a.Cancel()
	}
}

// Open implements tui.Backend.
func (b *tuiBackend) Open(n int, id string) {
	epoch := b.wanted.Add(1)
	if id != "" {
		b.mu.Lock()
		b.opening[id]++
		b.mu.Unlock()
	}
	b.enqueue(false, func(context.Context) {
		if id != "" {
			defer func() {
				b.mu.Lock()
				if b.opening[id] <= 1 {
					delete(b.opening, id)
				} else {
					b.opening[id]--
				}
				b.mu.Unlock()
			}()
		}
		if epoch == b.wanted.Load() {
			b.shown.Store(epoch)
			b.open(n, id)
		}
	})
	b.Stop() // after that, so that no turn can come in between
}

func (b *tuiBackend) enqueue(turn bool, do func(ctx context.Context)) {
	op := &tuiOp{do: do, turn: turn}
	op.ctx, op.cancel = context.WithCancel(b.ctx)
	b.mu.Lock()
	b.ops = append(b.ops, op)
	b.mu.Unlock()
	select {
	case b.poke <- struct{}{}:
	default:
	}
}

// inOrder stops the turn, runs do before the next one and waits for it.
func (b *tuiBackend) inOrder(ctx context.Context, do func() error) error {
	result := make(chan error, 1)
	b.enqueue(false, func(context.Context) { result <- do() })
	b.Stop() // after that, so that no turn can come in between
	select {
	case err := <-result:
		return err
	case <-ctx.Done():
		return ctx.Err()
	case <-b.done:
		return errors.New("odek is quitting")
	}
}

// ── The agent's side ────────────────────────────────────────────────────

// run prepares everything, does what it is told and cleans up when the
// context of the backend is cancelled.
func (b *tuiBackend) run() {
	defer close(b.done)
	defer b.release()
	defer func() {
		if v := recover(); v != nil {
			b.crash(v)
		}
	}()
	if err := b.prepare(); err != nil {
		b.quit(err)
		return
	}
	for {
		err := b.connect()
		if err == nil {
			break
		}
		if b.ctx.Err() != nil || !b.recoverStart(err) {
			return
		}
	}
	if b.resume != "" {
		b.open(0, b.resume)
	}
	b.put(tui.Ready{Host: !b.live.Sandbox, Dir: danger.SanitizeInline(homeRelative(b.env.Load().workspace)), Model: cmp.Or(b.resolved.Model, "deepseek-v4-flash"), Thinking: b.resolved.Thinking})
	for op := b.next(); op != nil; op = b.next() {
		op.do(op.ctx)
		op.cancel()
	}
}

// quit ends the interface. The reason is printed after it is gone.
func (b *tuiBackend) quit(err error) {
	if b.ctx.Err() == nil {
		b.mu.Lock()
		b.failure = err
		b.mu.Unlock()
	}
	b.put(tui.Bye{})
}

func (b *tuiBackend) getFailure() error {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.failure
}

func (b *tuiBackend) crash(v any) {
	fmt.Fprintf(os.Stderr, "panic: %v\n%s\n", v, debug.Stack())
	b.quit(fmt.Errorf("internal error: %v", v))
}

// next waits for something to do. It returns nil if there will be nothing.
func (b *tuiBackend) next() *tuiOp {
	for {
		if b.ctx.Err() != nil {
			return nil
		}
		b.mu.Lock()
		b.current = nil
		if len(b.ops) > 0 {
			b.current, b.ops = b.ops[0], b.ops[1:]
		}
		op := b.current
		b.mu.Unlock()
		if op != nil {
			return op
		}
		select {
		case <-b.poke:
		case data := <-b.wakes:
			if op := b.wake(data); op != nil {
				return op
			}
		case <-b.ctx.Done():
		}
	}
}

// prepare does what does not need the agent. An error means to quit.
func (b *tuiBackend) prepare() error {
	b.put(tui.Phase{Text: "starting"})
	store, err := session.NewStore()
	if err != nil {
		return fmt.Errorf("session store: %w", err)
	}
	cwd, err := os.Getwd()
	if err != nil {
		return err
	}
	home, _ := os.UserHomeDir()
	resolved := b.resolved
	// The default has to be in effect before the approval, which looks at
	// whether there will be a sandbox.
	applyImplicitSandboxDefault(&resolved)
	sandboxOn, _, err := serveSandboxPolicy(resolved)
	if err != nil {
		return err
	}
	resolved.Sandbox = sandboxOn
	in, out, tty := startupPrompt()
	if err := approveProjectSandboxWithTTY(resolved, in, out, tty); err != nil {
		return err
	}
	b.live = resolved
	env := &tuiEnv{
		resolved: resolved, system: buildSystemPrompt(resolved), store: store, workspace: cwd, home: home,
		resources: resource.NewRegistry(resource.NewFileResolver(cwd), resource.NewSessionResolver(filepath.Join(home, ".odek", "sessions"))),
		models:    newServeModelLister(resolved),
		bg:        newServeBGManager(resolved),
	}
	setServeBGManager(env.bg)
	jobs := func() *bgproc.Manager { return b.env.Load().bg } // see useHost
	wireServeSessionCleanup(store, jobs, cwd)
	openServeRunAdmission()
	b.env.Store(env)
	if recent, err := store.List(1); err == nil && len(recent) > 0 && b.resume == "" {
		b.put(tui.Last{ID: recent[0].ID, Title: shownTitle(&recent[0])})
	}
	startStorageMaintenance(b.ctx, resolved)
	go startServeRetention(b.ctx, store, cwd, jobs)
	return nil
}

// connect builds the agent, which starts the sandbox and the MCP servers.
func (b *tuiBackend) connect() error {
	env := b.env.Load()
	what := "starting the agent"
	if b.live.Sandbox {
		what = "starting the sandbox"
	}
	b.put(tui.Phase{Text: what})
	agent, bg, sandboxCleanup, mcpCleanup, guardCleanup, g, approver, err := newServeAgent(b.live, env.system, b.info.ID, func(v any) error {
		if m, ok := v.(map[string]any); ok {
			b.send(m)
			return nil
		}
		return b.request(v)
	}, &b.deltas, true, b.info.currentSessionID)
	if err != nil {
		return err
	}
	b.agent, b.bg, b.guard = agent, bg, g
	b.approver.Store(approver)
	unregister := llmclient.RegisterLearnSink(func(ev llmclient.LearnEvent) { b.send(learnSignalFrame(ev)) })
	b.cleanup = []func(){unregister}
	if mcpCleanup != nil {
		b.cleanup = append(b.cleanup, mcpCleanup)
	}
	if sandboxCleanup != nil {
		b.cleanup = append(b.cleanup, func() { _ = sandboxCleanup() })
	}
	if guardCleanup != nil {
		b.cleanup = append(b.cleanup, func() { _ = guardCleanup() })
	}
	b.cleanup = append(b.cleanup, func() { _ = agent.Close() })
	b.conv = &conversation{store: env.store, agent: agent, info: b.info}
	wsConnRegister(b.info)
	token := newWakeToken()
	b.info.bindWakeSlot(newConnWakeSlot(b.wakes, token), token)
	return nil
}

// recoverStart asks what to do about an agent that cannot start. It returns
// false to quit.
func (b *tuiBackend) recoverStart(cause error) bool {
	type choice struct{ retry, host bool }
	picked := make(chan choice, 1)
	pick := func(c choice) func(context.Context, map[string]string) (tui.Result, error) {
		return func(context.Context, map[string]string) (tui.Result, error) {
			select {
			case picked <- c:
			default:
			}
			return tui.Result{}, nil
		}
	}
	// No letter does anything: a prompt that is being written begins with one.
	actions := []tui.Action{{Key: ktui.KeyEnter, Label: "try again", Do: pick(choice{retry: true})}}
	title, text := "The agent cannot start", shownText(cause.Error())
	if b.mayUseHost(cause) {
		title = "Docker is not running"
		text = "Start it and try again, or go on without a sandbox: then commands of the agent run on this computer with your permissions.\n\nDetails: " + text
		actions = append(actions, tui.Action{Key: ktui.Ctrl | 'u', Label: "use the host", Word: "host",
			Confirm: "Run without a sandbox until odek quits?", Do: pick(choice{retry: true, host: true})})
	}
	actions = append(actions, tui.Action{Key: ktui.Ctrl | 'q', Label: "quit", Do: pick(choice{})})
	b.put(tui.Phase{})
	b.put(tui.Ask{Title: title, Text: text, Actions: actions, Must: true})
	select {
	case c := <-picked:
		if !c.retry {
			b.quit(cause)
			return false
		}
		if c.host {
			b.useHost()
		}
		return true
	case <-b.ctx.Done():
		return false
	}
}

// mayUseHost tells whether the operator may go on without a sandbox. Only a
// sandbox that nobody asked for may be given up, and only because Docker is
// not there: never because of how it is configured.
func (b *tuiBackend) mayUseHost(cause error) bool {
	_, explicit := sandboxIntent(b.resolved)
	var setup *sandboxSetupError
	return b.live.Sandbox && !explicit && errors.As(cause, &setup) && !errors.Is(cause, errSandboxConfig) &&
		os.Getenv("ODEK_REQUIRE_SANDBOX") != "1" && !dockerReachable()
}

func (b *tuiBackend) useHost() {
	b.live.Sandbox = false
	env := *b.env.Load()
	env.resolved.Sandbox = false
	env.system = buildSystemPrompt(env.resolved)
	// The manager decided at its creation where jobs run.
	env.bg = newServeBGManager(env.resolved)
	setServeBGManager(env.bg)
	b.env.Store(&env)
}

// release cleans up after the last turn.
func (b *tuiBackend) release() {
	wsConnUnregister(b.info.ID)
	if b.info.wakeSlot != nil {
		b.info.wakeSlot.close()
	}
	if a := b.approver.Load(); a != nil {
		a.Close()
	}
	if b.agent == nil {
		return
	}
	func() {
		defer func() {
			if v := recover(); v != nil {
				b.crash(v)
			}
		}()
		b.conv.leave("")
	}()
	for _, f := range b.cleanup {
		f()
	}
}

// open attaches a session, or none if id is "", in answer to the call of Open
// with that number.
func (b *tuiBackend) open(n int, id string) {
	a := b.approver.Load()
	if id == "" {
		b.conv.detach()
		a.RevokeTrust()
		b.announced = ""
		b.put(tui.Opened{N: n})
		b.put(tui.Restored{})
		return
	}
	sess, err := b.env.Load().store.Load(id)
	if err != nil {
		b.put(tui.Opened{N: n, Error: "The session cannot be opened: " + danger.SanitizeForDisplay(err.Error())})
		// While Open was in flight, the UI discarded any tui.Session emitted
		// for a newly created session. Re-announce the session that remains
		// attached so the UI and backend stay in sync.
		if b.conv.sess != nil {
			b.announced = b.conv.sess.ID
			b.put(tui.Session{ID: b.conv.sess.ID, Title: shownTitle(b.conv.sess)})
		} else {
			b.announced = ""
		}
		return
	}
	b.conv.attach(sess)
	a.RevokeTrust()
	b.info.setLive(sess.ID, false)
	bindBGRuntime(b.bg, sess.ID)
	b.announced = sess.ID
	b.put(tui.Opened{N: n, ID: sess.ID, Title: shownTitle(sess)})
	for _, ev := range historyEvents(sess) {
		b.put(ev)
	}
	b.reportPlan(sess)
	b.reportJobs()
	b.put(tui.Restored{})
	if sess.Sandbox && !b.live.Sandbox {
		b.put(tui.Notice{Text: "This session ran in a sandbox, which odek does without now. It can be read but not continued.", Bad: true})
	}
}

// refuse ends a prompt that does not become a turn.
func (b *tuiBackend) refuse(text string) {
	b.emit(tui.Failed{Text: danger.SanitizeForDisplay(text)})
}

// prompt runs a turn.
func (b *tuiBackend) prompt(ctx context.Context, p tui.Prompt) {
	defer b.settle()
	if ctx.Err() != nil {
		b.emit(tui.Failed{Text: "stopped", Cancelled: true})
		return
	}
	if b.conv.sess != nil && b.conv.sess.Sandbox && !b.live.Sandbox {
		b.refuse("This session ran in a sandbox and cannot be continued without one.")
		return
	}
	msg := wsClientMsg{Type: "prompt", Content: p.Text, Model: p.Model, Thinking: p.Thinking}
	if msg.Model == "" {
		msg.Model = b.resolved.Model
	}
	if msg.Thinking == "" {
		msg.Thinking = b.resolved.Thinking
	}
	if len(msg.Model) > maxModelIDBytes || msg.Model != "" && !modelIDPattern.MatchString(msg.Model) {
		b.refuse("The name of the model is not valid. Choose another one with /model.")
		return
	}
	if _, _, err := resolveServeThinking(msg.Thinking); err != nil {
		b.refuse(err.Error())
		return
	}
	if p.Limits != (tui.Limits{}) {
		l := p.Limits
		msg.Limits = &serveRunLimits{Runtime: l.Seconds, Tools: l.Tools, Input: l.Input, Output: l.Output, Cost: l.Cost}
	}
	if p.Recovery != nil {
		msg.RecoveryRevision, msg.RecoveryGeneration = &p.Recovery.Revision, p.Recovery.Generation
	}
	b.promptOfTurn = p.Text
	if err := b.addAttachments(&msg, p.Attachments); err != nil {
		b.refuse(err.Error())
		return
	}
	if b.conv.sess != nil {
		msg.SessionID, msg.AuthToken = b.conv.sess.ID, b.conv.sess.AuthToken
	}
	b.addReferences(&msg)
	accept := func() {
		if msg.Model != "" && msg.Model != b.live.Model {
			b.live.Model = msg.Model
			// Looking up the model can take a while. Keep the session busy
			// so that no background job starts a turn meanwhile.
			now := b.info.wireCopy()
			b.info.setLive(now.SessionID, true)
			defer b.info.setLive(now.SessionID, now.Busy)
			b.agent.SwitchModel(msg.Model)
			b.info.setModel(msg.Model)
		}
		b.agent.SwitchThinking(msg.Thinking)
	}
	b.runTurn(context.WithValue(ctx, serveAcceptSwitchKey{}, accept), msg)
	b.info.recordPrompt()
}

// addAttachments moves what the interface has read into the message.
func (b *tuiBackend) addAttachments(msg *wsClientMsg, files []tui.Attachment) error {
	env, total := b.env.Load(), 0
	// What is refused has to be refused before the first upload, which begins
	// a session.
	for _, f := range files {
		file, ok := f.Data.(*tuiFile)
		if !ok {
			return fmt.Errorf("%s: not a file", f.Name)
		}
		if total += len(file.data); total > maxTotalAttachmentBytes {
			return errors.New("the attachments may have up to " + byteCount(maxTotalAttachmentBytes) + " in total")
		}
	}
	for _, f := range files {
		file := f.Data.(*tuiFile)
		if !file.media {
			msg.Attachments = append(msg.Attachments, wsAttachment{Name: f.Name, Content: string(file.data)})
			continue
		}
		stored, err := storeUpload(env.store, b.conv.sess, b.live, env.workspace, cmp.Or(sessionTitle(msg.Content), f.Name), f.Name, file.data)
		if err != nil {
			return fmt.Errorf("%s: %w", f.Name, err)
		}
		if b.conv.sess == nil {
			b.conv.attach(stored.sess)
			b.info.setLive(stored.sess.ID, false)
			b.frame(map[string]any{"type": "session", "session_id": stored.sess.ID})
		}
		msg.Attachments = append(msg.Attachments, wsAttachment{Name: stored.name, UploadID: stored.id})
	}
	return nil
}

// addReferences adds the tokens of the sessions that the prompt refers to, of
// those that completion has offered.
func (b *tuiBackend) addReferences(msg *wsClientMsg) {
	b.mu.Lock()
	defer b.mu.Unlock()
	for id, token := range b.refs {
		if strings.Contains(msg.Content, "@sess:"+id) {
			if msg.ReferenceTokens == nil {
				msg.ReferenceTokens = map[string]string{}
			}
			msg.ReferenceTokens[id] = token
		}
	}
}

func (b *tuiBackend) runTurn(ctx context.Context, msg wsClientMsg) {
	env, a := b.env.Load(), b.approver.Load()
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	stop := func() {
		cancel()
		a.Cancel()
	}
	sid := msg.SessionID
	if sid == "" {
		b.mu.Lock()
		b.creating = true
		b.mu.Unlock()
		defer func() {
			b.mu.Lock()
			b.creating = false
			b.mu.Unlock()
		}()
	}
	b.info.setLive(sid, true)
	defer func() {
		if b.conv.sess != nil {
			sid = b.conv.sess.ID
		}
		b.info.setLive(sid, false)
	}()
	b.conv.ran(handlePrompt(context.WithValue(ctx, serveApproverKey{}, a), b.send, env.store, env.resources, b.live, b.agent, b.guard,
		b.conv.sess, msg, &b.conv.inputTokens, &b.conv.outputTokens, stop, &b.deltas, b.bg, &b.turn))
}

// settle reports the end of a turn, unless there is another one already that
// the interface believes to be running.
func (b *tuiBackend) settle() {
	b.reportPlan(b.conv.sess)
	b.reportJobs()
	b.emit(tui.Refresh{Tab: tui.Now})
	b.emit(tui.Refresh{Tab: tui.Results})
	b.mu.Lock()
	defer b.mu.Unlock()
	for _, op := range b.ops {
		if op.turn {
			return
		}
	}
	b.current = nil
	b.emit(tui.Idle{})
}

// wake returns the turn for a background job that has finished, if it is
// still wanted.
func (b *tuiBackend) wake(data []byte) *tuiOp {
	var msg wsClientMsg
	if json.Unmarshal(data, &msg) != nil || !validWakeToken(msg.WakeToken, b.info.wakeToken) ||
		b.conv.sess == nil || b.conv.sess.ID != msg.SessionID || b.conv.sess.Sandbox && !b.live.Sandbox {
		return nil
	}
	op := &tuiOp{turn: true, do: func(ctx context.Context) {
		defer b.settle()
		b.promptOfTurn = ""
		b.runTurn(ctx, wsClientMsg{Type: "bg_wake", Content: bgWakePreamble, SessionID: msg.SessionID, SystemInitiated: true})
	}}
	op.ctx, op.cancel = context.WithCancel(b.ctx)
	b.mu.Lock()
	defer b.mu.Unlock()
	if len(b.ops) > 0 {
		// The next turn learns about the job anyway.
		op.cancel()
		return nil
	}
	b.current = op
	return op
}

// ── The end ──────────────────────────────────────────────────────────────

// tuiQuit is how long odek takes at most to clean up when it quits.
const tuiQuit = 25 * time.Second

// shutdown stops everything and waits for it, within limits. The terminal is
// free by then, and ctrl+c ends the waiting, but only after odek has said so:
// before that it is one that was meant to quit.
func (b *tuiBackend) shutdown(signals <-chan os.Signal) {
	b.cancel()
	if a := b.approver.Load(); a != nil {
		a.Close()
	}
	finished := make(chan struct{})
	go func() {
		defer close(finished)
		cancelActiveServeRuns()
		shutdownServeBG()
		<-b.done
		drainServeWork(10 * time.Second)
		retrySandboxCleanup()
		b.prefs.done.Wait()
	}()
	offer, limit, offered := time.After(700*time.Millisecond), time.After(tuiQuit), false
	for {
		select {
		case <-finished:
			return
		case <-offer:
			offered = true
			fmt.Fprintln(os.Stderr, "odek: cleaning up, ctrl+c to leave at once")
		case s := <-signals:
			// A closed terminal sends several, one from the kernel and one from
			// the shell, and nobody waits there.
			if s == syscall.SIGHUP || !offered {
				continue
			}
			fmt.Fprintln(os.Stderr, "odek: left before everything was cleaned up")
			return
		case <-limit:
			fmt.Fprintln(os.Stderr, "odek: cleaning up took too long, some containers may still be running")
			return
		}
	}
}

func tuiRuntimeContext(sandboxed bool) string {
	where := "You talk to the operator through odek's full-screen terminal interface. " +
		"Markdown is rendered: headings, lists, tables, code blocks, bold and links. " +
		"Lines are at most 100 columns wide, so keep answers concise and code short."
	if sandboxed {
		return where + " Your shell commands execute inside an isolated Docker container: " +
			"the hostname, paths and processes you see are those of the container and not of the host."
	}
	return where
}

// ── Preferences ─────────────────────────────────────────────────────────

// Save implements tui.Backend.
func (b *tuiBackend) Save(p tui.Prefs) { b.prefs.save(p) }
