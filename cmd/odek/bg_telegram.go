package main

import (
	"context"
	"fmt"
	"strings"
	"sync"
	"time"

	"github.com/BackendStack21/odek/internal/bgproc"
	"github.com/BackendStack21/odek/internal/config"
	"github.com/BackendStack21/odek/internal/redact"
	"github.com/BackendStack21/odek/internal/telegram"
)

// bgChatNotifier handles background-job exit events for a chat. With wake
// enabled (wake != nil), an exit on an idle chat routes to a system-initiated
// wake turn (see bg_telegram_wake.go) and the raw push is suppressed; busy
// chats and wake-disabled setups keep the legacy push. BGStarted is
// deliberately silent: the chat already saw the request.
type bgChatNotifier struct {
	chatID    int64
	bot       *telegram.Bot
	wake      *tgWakeController
	announced *bgExitAnnouncer // shared with the chat's exit watcher; nil = no dedup
}

// bgExitAnnouncer is the single dedup point for a chat runtime's job-exit
// announcements. The exit observer (BGExited) and the polling watcher
// (watchBGNotices) both report exits; whichever claims a job first owns its
// announcement, so each exit reaches the chat at most once. A nil announcer
// claims everything.
type bgExitAnnouncer struct {
	mu   sync.Mutex
	seen map[string]bool
}

func newBGExitAnnouncer() *bgExitAnnouncer {
	return &bgExitAnnouncer{seen: map[string]bool{}}
}

// claim reports whether the caller is the first to announce jobID.
func (a *bgExitAnnouncer) claim(jobID string) bool {
	if a == nil || jobID == "" {
		return true
	}
	a.mu.Lock()
	defer a.mu.Unlock()
	if a.seen[jobID] {
		return false
	}
	// Bounded: job ids are unique per runtime, so a reset only forgets
	// long-since-announced exits.
	if len(a.seen) >= 4096 {
		a.seen = map[string]bool{}
	}
	a.seen[jobID] = true
	return true
}

func (n *bgChatNotifier) BGStarted(j bgproc.Job) {}

func (n *bgChatNotifier) BGExited(ex bgproc.Notice) {
	if n.bot == nil {
		return
	}
	text := formatOneNotice(ex)
	if text == "" {
		return
	}
	// The watcher may have announced this exit already (it polls job state).
	if !n.announced.claim(ex.JobID) {
		return
	}
	// Wake path: idle chat + wake enabled + under the spend cap → dispatch
	// one coalesced system-initiated turn; the model reads the completion
	// notice from the loop's drain during that turn. A raw push would
	// duplicate the notice in the chat without ever reaching the model.
	if n.wake != nil && n.wake.reserve(ex.JobID) {
		return
	}
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	_, _ = n.bot.SendMessageContext(ctx, n.chatID, "📋 "+text, nil)
}

// bgChatRuntimes tracks one background runtime per Telegram chat. Chats run
// one agent per message; jobs must survive across messages, so the runtime
// lives for the bot's lifetime (shutdownAllBGRuntimes at bot shutdown).
var bgChatRuntimes sync.Map // chatID int64 -> *bgRuntime

var bgWatchers sync.Map // chatID int64 -> bool (watcher running)

// bgChatAnnouncers holds each chat runtime's exit announcer, shared by the
// runtime's exit observer and the chat's watcher.
var bgChatAnnouncers sync.Map // chatID int64 -> *bgExitAnnouncer

// wakeControllers tracks the per-chat wake controller so /new and shutdown
// can stop pending coalesce timers.
var wakeControllers sync.Map // chatID int64 -> *tgWakeController

func stopWakeControllerForChat(chatID int64) {
	if ctl, ok := wakeControllers.LoadAndDelete(chatID); ok {
		ctl.(*tgWakeController).stop()
	}
}

// bgRuntimeForChat returns the chat's long-lived background runtime, creating
// it (and the exit-notification watcher) on first use. Returns nil when the
// background section is disabled. wakeDispatch (may be nil) starts the wake
// turn for the chat when background.wake_on_complete routes an exit to a
// system-initiated turn.
func bgRuntimeForChat(chatID int64, resolved config.ResolvedConfig, sessID string, bot *telegram.Bot,
	wakeDispatch func(chatID int64, text string)) *bgRuntime {
	if cached, ok := bgChatRuntimes.Load(chatID); ok {
		rt := cached.(*bgRuntime)
		ensureBGWatcher(chatID, rt, bot)
		return rt
	}
	var wake *tgWakeController
	if wakeDispatch != nil && telegramWakeAllowed(resolved) {
		wake = newTGWakeController(chatID,
			time.Duration(resolved.Background.WakeCoalesceMS)*time.Millisecond,
			resolved.Background.MaxWakesPerHour, 2*time.Second, wakeDispatch)
		wakeControllers.Store(chatID, wake)
	}
	announced := newBGExitAnnouncer()
	rt := newBackgroundRuntime(backgroundSettingsFromResolved(resolved), sessID, "", nil, nil,
		&bgChatNotifier{chatID: chatID, bot: bot, wake: wake, announced: announced})
	if rt == nil {
		return nil
	}
	bgChatAnnouncers.Store(chatID, announced)
	bgChatRuntimes.Store(chatID, rt)
	ensureBGWatcher(chatID, rt, bot)
	return rt
}

// shutdownAllBGRuntimes kills every chat's running jobs at bot shutdown.
func shutdownAllBGRuntimes() {
	wakeControllers.Range(func(k, v any) bool {
		v.(*tgWakeController).stop()
		wakeControllers.Delete(k)
		return true
	})
	bgWatchers.Range(func(k, v any) bool {
		if ch, ok := v.(chan struct{}); ok && bgWatchers.CompareAndDelete(k, v) {
			close(ch)
		}
		return true
	})
	bgChatRuntimes.Range(func(_, v any) bool {
		v.(*bgRuntime).Shutdown()
		return true
	})
}

// dropBGRuntimeForChat kills the chat's running jobs and forgets the runtime
// (used by /new: the fresh session must not see the old session's jobs).
func dropBGRuntimeForChat(chatID int64) {
	// Stop wake controller and watcher BEFORE killing jobs so their exits
	// never schedule a wake or emit raw notices for a reset chat.
	stopWakeControllerForChat(chatID)
	if v, ok := bgWatchers.LoadAndDelete(chatID); ok {
		if ch, ok := v.(chan struct{}); ok {
			close(ch)
		}
	}
	bgChatAnnouncers.Delete(chatID)
	if cached, ok := bgChatRuntimes.LoadAndDelete(chatID); ok {
		cached.(*bgRuntime).Shutdown()
	}
}

// ensureBGWatcher starts the single per-chat exit-pusher goroutine if none
// is running. The watcher exits on its own after a quiet period.
func ensureBGWatcher(chatID int64, rt *bgRuntime, bot *telegram.Bot) {
	if rt == nil || bot == nil {
		return
	}
	stopCh := make(chan struct{})
	if _, loaded := bgWatchers.LoadOrStore(chatID, stopCh); loaded {
		return
	}
	go func() {
		defer bgWatchers.CompareAndDelete(chatID, stopCh)
		var announced *bgExitAnnouncer
		if a, ok := bgChatAnnouncers.Load(chatID); ok {
			announced = a.(*bgExitAnnouncer)
		}
		watchBGNotices(chatID, rt, bot, wakeControllerForChat(chatID), announced, stopCh)
	}()
}

// wakeControllerForChat returns the chat's wake controller, or nil.
func wakeControllerForChat(chatID int64) *tgWakeController {
	if ctl, ok := wakeControllers.Load(chatID); ok {
		return ctl.(*tgWakeController)
	}
	return nil
}

// watchBGNotices pushes a human-readable line to the chat when a job exits,
// so the user hears about completions between messages. The agent still gets
// the full observe-phase notice from its own drain — this watcher never
// touches the agent's notice queue. It stops after ~30s with nothing running.
func watchBGNotices(chatID int64, rt *bgRuntime, bot *telegram.Bot, wake *tgWakeController, announced *bgExitAnnouncer, stopCh <-chan struct{}) {
	ticker := time.NewTicker(10 * time.Second)
	defer ticker.Stop()
	// Snapshot the exit states the watcher has already inspected so a job is
	// considered once (the queue belongs to the agent; this polls state).
	// Whether it is pushed is decided by the shared announcer, which the
	// runtime's exit observer also claims from.
	inspected := map[string]bool{}
	idle := 0
	for {
		select {
		case <-stopCh:
			return
		case <-ticker.C:
		}
		pushed := false
		for _, j := range rt.mgr.List(rt.session) {
			if j.Status == bgproc.StatusRunning || inspected[j.ID] {
				continue
			}
			inspected[j.ID] = true
			// Jobs routed to a wake turn are covered: the wake turn's
			// notice drain delivers the facts to the model and the wake
			// reply reaches the chat — a raw line here would duplicate it.
			if wake != nil && wake.wakeRouted(j.ID) {
				continue
			}
			// The exit observer usually announced it already.
			if !announced.claim(j.ID) {
				continue
			}
			end := j.EndedAt
			if end.IsZero() {
				end = time.Now()
			}
			if text := formatOneNotice(bgproc.Notice{
				JobID:    j.ID,
				Status:   j.Status,
				ExitCode: j.ExitCode,
				Command:  j.Command,
				Duration: end.Sub(j.StartedAt),
			}); text != "" {
				pushed = true
				ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
				_, _ = bot.SendMessageContext(ctx, chatID, "📋 "+text, nil)
				cancel()
			}
		}
		if pushed {
			idle = 0
			continue
		}
		running := false
		for _, j := range rt.mgr.List(rt.session) {
			if j.Status == bgproc.StatusRunning {
				running = true
				break
			}
		}
		if running {
			idle = 0
			continue
		}
		idle++
		if idle >= 3 {
			return
		}
	}
}

// formatBGJobsForChat renders the chat's job list for the /jobs command.
func formatBGJobsForChat(rt *bgRuntime) string {
	jobs := rt.mgr.List(rt.session)
	if len(jobs) == 0 {
		return ""
	}
	var b strings.Builder
	b.WriteString("📋 Background jobs:\n")
	for _, j := range jobs {
		if j.Status == bgproc.StatusRunning {
			fmt.Fprintf(&b, "• %s — %s — running (%.0fs)\n", j.ID, headString(redact.RedactSecrets(j.Command), 48), jobRuntimeSeconds(j))
		} else {
			fmt.Fprintf(&b, "• %s — %s — %s (exit %d)\n", j.ID, headString(redact.RedactSecrets(j.Command), 48), j.Status, j.ExitCode)
		}
	}
	return strings.TrimRight(b.String(), "\n")
}
