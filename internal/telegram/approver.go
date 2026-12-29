package telegram

import (
	"crypto/rand"
	"encoding/hex"
	"fmt"
	"strconv"
	"strings"
	"sync"
	"time"
	"unicode/utf8"

	"github.com/BackendStack21/odek/internal/danger"
)

// ── Constants ──────────────────────────────────────────────────────────────

// approvalTimeout is how long the agent blocks waiting for a user response
// via inline keyboard. If the user doesn't respond in time, the operation
// is denied with a timeout error.
// approvalTimeout is how long an approval prompt waits for a response.
// A variable so tests can shrink it. On expiry the prompt message is
// visibly marked expired and its buttons removed.
var approvalTimeout = 120 * time.Second

// approvalDeadlineText renders the human-readable deadline shown in prompts.
func approvalDeadlineText() string {
	return approvalTimeout.Truncate(time.Second).String()
}

// callbackDataPrefixes
const (
	cbPrefixApprove = "apr:"
	cbPrefixDeny    = "den:"
	cbPrefixTrust   = "trs:"
)

// ── TelegramApprover ───────────────────────────────────────────────────────

// pendingRequest holds the response channel and the message ID for a
// pending approval request, so HandleCallback can edit the message
// text and remove the inline keyboard after the user responds.
type pendingRequest struct {
	resp       chan string
	messageID  int
	userID     int64 // originating user; 0 means unknown (legacy allow-all)
	class      danger.RiskClass
	allowTrust bool
}

// TelegramApprover implements danger.Approver by sending approval requests
// via Telegram inline keyboards. The agent loop calls PromptCommand which:
//
//  1. Sends the command details + [Approve] [Deny] [Trust] keyboard
//  2. Blocks on a channel waiting for the user's callback response
//  3. Returns nil on approve/trust, error on deny/timeout
//
// The poller goroutine calls HandleCallback when a callback query arrives.
// The callback data encodes the action and request ID so HandleCallback
// can wake the correct blocked goroutine.
//
// Thread-safe: PromptCommand and HandleCallback are safe to call concurrently.
type TelegramApprover struct {
	bot         *Bot
	pending     map[string]*pendingRequest // requestID -> pending request
	mu          sync.Mutex
	trusted     map[danger.RiskClass]bool
	trustAll    bool                // when true, all PromptCommand calls auto-approve
	batchGrants []danger.BatchGrant // scoped one-shot grants from an approved batch card
	// batchElided records whether the batch card the user approved most
	// recently was shortened. It is set when the approval arrives, from that
	// card's own prompt, so another card built or denied meanwhile never
	// changes it. While set, SetTrustAll(true) is ignored: approving a
	// shortened card never grants blanket trust for the entries it cut.
	batchElided bool
	log         Logger
	cancelOnce  sync.Once
	cancel      chan struct{} // closed by Cancel() to interrupt waiting PromptCommand

	// ChatID is the Telegram chat where approval prompts are sent.
	ChatID int64

	// userID is the originating Telegram user whose approval requests this
	// approver will accept. Callbacks from other users are rejected to prevent
	// group-chat approval hijacking. Zero means unknown (legacy allow-all).
	userID int64

	// requireUser makes a zero userID mean "nobody may answer" instead of
	// "anyone may answer". Set on system-initiated turns (background-job
	// wake turns), which have no originating message to bind to.
	requireUser bool

	// FrictionThreshold is the number of approvals of the same class within
	// FrictionWindow that triggers high-friction mode. In friction mode the
	// Trust Session shortcut is hidden for that class, forcing a per-call
	// approval and breaking reflexive tap-through. Zero disables friction.
	FrictionThreshold int
	FrictionWindow    time.Duration

	// approvalLog records approval timestamps per class for friction detection.
	approvalLog map[danger.RiskClass][]time.Time
}

// NewTelegramApprover creates a TelegramApprover for the given chat and
// originating user. Callbacks are only accepted from userID; use 0 to allow
// callbacks from any user (legacy behavior, not recommended for groups).
func NewTelegramApprover(bot *Bot, chatID, userID int64) *TelegramApprover {
	return &TelegramApprover{
		bot:               bot,
		ChatID:            chatID,
		userID:            userID,
		pending:           make(map[string]*pendingRequest),
		trusted:           make(map[danger.RiskClass]bool),
		log:               NewNopLogger(),
		cancel:            make(chan struct{}),
		FrictionThreshold: 3,
		FrictionWindow:    60 * time.Second,
		approvalLog:       make(map[danger.RiskClass][]time.Time),
	}
}

// UserID returns the user whose callbacks this approver accepts (0 = none
// bound).
func (a *TelegramApprover) UserID() int64 {
	return a.userID
}

// RequireBoundUser makes the approver fail closed when it has no bound user:
// PromptCommand denies without sending a prompt, and no callback is accepted
// for a request with no originating user. Without it a zero user is the
// legacy "any chat member may answer" mode, which must never apply to a turn
// no chat member started.
func (a *TelegramApprover) RequireBoundUser() {
	a.mu.Lock()
	a.requireUser = true
	a.mu.Unlock()
}

// SetLogger sets the logger for this approver. If nil, a NopLogger is used.
func (a *TelegramApprover) SetLogger(l Logger) {
	if l == nil {
		a.log = NewNopLogger()
		return
	}
	a.log = l
}

// Cancel interrupts any pending PromptCommand by closing the cancel channel.
// Safe to call concurrently or multiple times — subsequent calls are no-ops.
func (a *TelegramApprover) Cancel() {
	a.cancelOnce.Do(func() {
		close(a.cancel)
	})
}

// shouldFriction reports whether the user has approved at least
// FrictionThreshold operations of cls within FrictionWindow. As a side effect
// it prunes stale entries from the per-class approval log.
func (a *TelegramApprover) shouldFriction(cls danger.RiskClass) bool {
	if a.FrictionThreshold <= 0 || a.FrictionWindow <= 0 {
		return false
	}

	a.mu.Lock()
	defer a.mu.Unlock()

	cutoff := time.Now().Add(-a.FrictionWindow)
	log := a.approvalLog[cls]
	kept := log[:0]
	for _, ts := range log {
		if ts.After(cutoff) {
			kept = append(kept, ts)
		}
	}
	a.approvalLog[cls] = kept
	return len(kept) >= a.FrictionThreshold
}

// recordApproval logs an approval timestamp for the given class.
func (a *TelegramApprover) recordApproval(cls danger.RiskClass) {
	a.mu.Lock()
	defer a.mu.Unlock()
	if a.approvalLog == nil {
		a.approvalLog = make(map[danger.RiskClass][]time.Time)
	}
	a.approvalLog[cls] = append(a.approvalLog[cls], time.Now())
}

// PromptCommand sends an approval request with inline keyboard and waits
// for the user to respond. Returns nil on approve/trust, error on deny/timeout.
// allowTrustForClass is the Telegram face of danger.TrustShortcutAllowed:
// destructive, blocked, unknown, persistence, unread_exec, and the synthetic
// tool_batch class must never be session-trusted. A forged or stale Trust
// callback for those classes is denied (same as a tap on Deny).
func allowTrustForClass(cls danger.RiskClass) bool {
	return danger.TrustShortcutAllowed(cls)
}

func (a *TelegramApprover) PromptCommand(cls danger.RiskClass, cmd, description string) error {
	return a.promptCommandWithBatch(cls, cmd, description, false, nil)
}

// PromptBatch prompts for a batch card while checking and recording friction
// across every underlying risk class represented on the card.
func (a *TelegramApprover) PromptBatch(classes []danger.RiskClass, card string) error {
	return a.promptCommandWithBatch(danger.ToolBatchClass, card, "", false, classes)
}

func (a *TelegramApprover) consumeBatchGrantLocked(cls danger.RiskClass, resource string) bool {
	if !danger.TrustShortcutAllowed(cls) {
		return false
	}
	for i, g := range a.batchGrants {
		if g.Matches(cls, resource) {
			a.batchGrants = append(a.batchGrants[:i], a.batchGrants[i+1:]...)
			return true
		}
	}
	return false
}

// promptCommand is PromptCommand with an optional per-call mode: when
// perCall is set the per-class session trust cache is ignored and the prompt
// carries no Trust Session button, so a class-level trust earned on other
// operations never approves the call. Only the user's explicit blanket
// trust-all still does.
func (a *TelegramApprover) promptCommand(cls danger.RiskClass, cmd, description string, perCall bool) error {
	return a.promptCommandWithBatch(cls, cmd, description, perCall, nil)
}

func (a *TelegramApprover) promptCommandWithBatch(cls danger.RiskClass, cmd, description string, perCall bool, batchClasses []danger.RiskClass) error {
	// Check session trust cache. Trust-all is gated by the same class rule
	// as the per-class trust shortcut: destructive/blocked/unknown prompts
	// always require an explicit user decision.
	frictionCls := cls
	friction := a.shouldFriction(cls)
	for _, bc := range batchClasses {
		if a.shouldFriction(bc) {
			friction = true
			frictionCls = bc
			break
		}
	}
	recordAll := func() {
		a.recordApproval(cls)
		seen := map[danger.RiskClass]bool{cls: true}
		for _, bc := range batchClasses {
			if !seen[bc] {
				seen[bc] = true
				a.recordApproval(bc)
			}
		}
	}
	select {
	case <-a.cancel:
		return fmt.Errorf("operation cancelled: %s", danger.SanitizeInline(cmd))
	default:
	}
	a.mu.Lock()
	if a.requireUser && a.userID == 0 {
		a.mu.Unlock()
		return fmt.Errorf("operation denied: approval unavailable on a system-initiated turn with no bound user: %s", danger.SanitizeInline(cmd))
	}
	if !perCall && a.consumeBatchGrantLocked(cls, cmd) {
		a.mu.Unlock()
		return nil
	}
	if (!perCall && a.trusted[cls] && !friction) || (a.trustAll && danger.TrustShortcutAllowed(cls)) {
		a.mu.Unlock()
		return nil
	}
	a.mu.Unlock()

	id := a.newID()
	allowTrust := allowTrustForClass(cls) && !perCall

	// Approval-fatigue mitigation: after FrictionThreshold approvals of the
	// same class within FrictionWindow, force a per-call approval by hiding
	// the Trust Session shortcut and surfacing a warning. This breaks the
	// reflexive tap-through pattern that an injected batch of benign-looking
	// operations is designed to exploit.
	if friction {
		allowTrust = false
		// The warning joins the description, which is shown through
		// danger.SanitizeForDisplay: no emoji presentation selector
		// (U+FE0F), which would show as \ufe0f.
		warning := fmt.Sprintf("⚠ You have approved %d %s operations in the last %s. Trust Session is disabled for this request.", a.FrictionThreshold, frictionCls, a.FrictionWindow)
		if description != "" {
			description = warning + "\n" + description
		} else {
			description = warning
		}
	}

	// Build the approval message — the full command is always shown so the
	// user can make an informed decision.
	text, elided := buildApprovalTextElided(cls, cmd, description)

	// Send with inline keyboard. Hide the Trust Session button for classes
	// that must be approved per-call.
	var keyboard [][]InlineKeyboardButton
	if allowTrust {
		keyboard = [][]InlineKeyboardButton{
			{
				{Text: "✅ Approve", CallbackData: cbPrefixApprove + id},
				{Text: "❌ Deny", CallbackData: cbPrefixDeny + id},
			},
			{
				{Text: "🔒 Trust Session", CallbackData: cbPrefixTrust + id},
			},
		}
	} else {
		keyboard = [][]InlineKeyboardButton{
			{
				{Text: "✅ Approve", CallbackData: cbPrefixApprove + id},
				{Text: "❌ Deny", CallbackData: cbPrefixDeny + id},
			},
		}
	}
	markup := InlineKeyboardMarkup{InlineKeyboard: keyboard}

	// Register the pending request BEFORE sending so a fast tap racing the
	// SendMessage round-trip is not silently dropped (the callback used to
	// find no pending entry yet, acknowledge with a toast, and the approval
	// then timed out despite the user having acted).
	pr := &pendingRequest{resp: make(chan string, 1), userID: a.userID, class: cls, allowTrust: allowTrust}
	a.mu.Lock()
	a.pending[id] = pr
	a.mu.Unlock()

	if msg, err := a.bot.SendMessage(a.ChatID, text, &SendOpts{
		ParseMode:   ParseModeMarkdownV2,
		ReplyMarkup: &markup,
	}); err != nil {
		a.mu.Lock()
		delete(a.pending, id)
		a.mu.Unlock()
		return fmt.Errorf("telegram approver: send prompt: %w", err)
	} else {
		pr.messageID = msg.ID
	}

	defer func() {
		a.mu.Lock()
		delete(a.pending, id)
		a.mu.Unlock()
	}()

	// Wait for response, cancellation, or timeout.
	select {
	case action := <-pr.resp:
		select {
		case <-a.cancel:
			if err := a.bot.EditMessageText(a.ChatID, pr.messageID,
				"🚫 *Cancelled* — the operation was not executed",
				&SendOpts{ParseMode: ParseModeMarkdownV2, ReplyMarkup: &InlineKeyboardMarkup{InlineKeyboard: [][]InlineKeyboardButton{}}}); err != nil {
				a.log.Warn("telegram approver: cancel prompt edit failed", "message_id", pr.messageID, "error", err)
			}
			return fmt.Errorf("operation cancelled: %s", danger.SanitizeInline(cmd))
		default:
		}
		// Edit the approval message to remove buttons and show the actual
		// decision (never report "Trusted" when trust-session is disallowed).
		answerText := ""
		switch action {
		case "approve":
			answerText = "✅ *Approved*"
		case "trust":
			if allowTrust {
				answerText = fmt.Sprintf("🔒 *Trusted:* `%s`", cls)
			} else {
				answerText = "❌ *Denied*"
			}
		case "deny":
			answerText = "❌ *Denied*"
		default:
			answerText = "⏭ *Skipped*"
		}
		if answerText != "" {
			a.bot.EditMessageText(a.ChatID, pr.messageID, answerText,
				&SendOpts{ParseMode: ParseModeMarkdownV2, ReplyMarkup: &InlineKeyboardMarkup{InlineKeyboard: [][]InlineKeyboardButton{}}})
		}

		switch action {
		case "approve":
			recordAll()
			if cls == danger.ToolBatchClass {
				// Trust-all / batch grants follow the card the user approved:
				// this one, whatever other card was built or answered meanwhile.
				// Recorded before PromptCommand returns so SetBatchGrants /
				// SetTrustAll sees it.
				a.mu.Lock()
				a.batchElided = elided
				a.mu.Unlock()
			}
			return nil
		case "trust":
			if !allowTrust {
				return fmt.Errorf("operation denied: trust-session not available for %s", cls)
			}
			recordAll()
			a.mu.Lock()
			a.trusted[cls] = true
			a.mu.Unlock()
			return nil
		case "deny":
			return fmt.Errorf("operation denied by user: %s", danger.SanitizeInline(cmd))
		default:
			return fmt.Errorf("operation denied: %s", danger.SanitizeInline(cmd))
		}
	case <-a.cancel:
		// Strip the buttons so a stale keyboard can't be tapped after the
		// prompt was withdrawn.
		if err := a.bot.EditMessageText(a.ChatID, pr.messageID,
			"🚫 *Cancelled* — the operation was not executed",
			&SendOpts{ParseMode: ParseModeMarkdownV2, ReplyMarkup: &InlineKeyboardMarkup{InlineKeyboard: [][]InlineKeyboardButton{}}}); err != nil {
			a.log.Warn("telegram approver: cancel prompt edit failed", "message_id", pr.messageID, "error", err)
		}
		return fmt.Errorf("approval cancelled: %s", danger.SanitizeInline(cmd))
	case <-time.After(approvalTimeout):
		// Mark the prompt visibly expired and strip the buttons so a stale
		// keyboard can't be tapped after the wait window closed.
		if err := a.bot.EditMessageText(a.ChatID, pr.messageID,
			fmt.Sprintf("⏰ *Expired* — no response within %s · the operation was not executed", approvalDeadlineText()),
			&SendOpts{ParseMode: ParseModeMarkdownV2, ReplyMarkup: &InlineKeyboardMarkup{InlineKeyboard: [][]InlineKeyboardButton{}}}); err != nil {
			a.log.Warn("telegram approver: expire prompt edit failed", "message_id", pr.messageID, "error", err)
		}
		return fmt.Errorf("approval timeout: %s", danger.SanitizeInline(cmd))
	}
}

// PromptOperation implements danger.Approver for tool operations.
func (a *TelegramApprover) PromptOperation(op danger.ToolOperation) error {
	a.mu.Lock()
	if (!a.requireUser || a.userID != 0) && a.consumeBatchGrantLocked(op.Risk, op.Resource) {
		a.mu.Unlock()
		return nil
	}
	a.mu.Unlock()
	desc := fmt.Sprintf("%s (%s)", op.Resource, op.Name)
	return a.PromptCommand(op.Risk, desc, "")
}

// PromptMedia asks the user to approve an outbound Telegram media upload.
// It is always asked per call (class-level trust never covers it). The file
// path is shown in full and, when the bot was launched from a broad
// base such as $HOME or /, an explicit warning is added to the prompt.
func (a *TelegramApprover) PromptMedia(path string) error {
	desc := "Outbound Telegram media upload"
	if w := BroadBaseWarning(); w != "" {
		// Plain warning sign: the description is display-sanitized.
		desc += "\n⚠ " + w
	}
	return a.promptCommand(danger.NetworkUpload, path, desc, true)
}

// HandleCallback processes a callback query from an inline keyboard approval.
// It parses the callback data, looks up the pending request, and unblocks
// the waiting goroutine. Callbacks are only accepted from the originating
// user (or any user if userID is unknown/0). Returns true if the callback
// was handled (was an approval callback), false if it should fall through to
// OnCallbackQuery.
func (a *TelegramApprover) HandleCallback(data string, userID int64) bool {
	return a.resolveCallback(data, userID) != callbackNotApproval
}

// callbackOutcome is what happened to an approval-button press.
type callbackOutcome int

const (
	callbackNotApproval     callbackOutcome = iota // not an approval callback
	callbackAccepted                               // delivered to the waiting request
	callbackWrongUser                              // pressed by someone who may not answer
	callbackStale                                  // request no longer pending, or already answered
	callbackTrustDisallowed                        // trust callback sent for a prompt where trust-session is disallowed
)

// resolveCallback is HandleCallback with the outcome kept, so the caller can
// acknowledge a rejected or stale press truthfully instead of with the
// toast for the chosen action.
func (a *TelegramApprover) resolveCallback(data string, userID int64) callbackOutcome {
	// Parse callback data: "apr:<id>", "den:<id>", "trs:<id>"
	var action string
	var id string

	switch {
	case strings.HasPrefix(data, cbPrefixApprove):
		action = "approve"
		id = strings.TrimPrefix(data, cbPrefixApprove)
	case strings.HasPrefix(data, cbPrefixDeny):
		action = "deny"
		id = strings.TrimPrefix(data, cbPrefixDeny)
	case strings.HasPrefix(data, cbPrefixTrust):
		action = "trust"
		id = strings.TrimPrefix(data, cbPrefixTrust)
	default:
		return callbackNotApproval
	}

	a.mu.Lock()
	pr, ok := a.pending[id]
	requireUser := a.requireUser
	a.mu.Unlock()

	if !ok {
		return callbackStale
	}
	// Reject callbacks from users other than the one who initiated the
	// operation, unless no originating user was recorded (userID == 0)
	// and the approver does not require one.
	if pr.userID == 0 && requireUser {
		return callbackWrongUser
	}
	if pr.userID != 0 && pr.userID != userID {
		return callbackWrongUser
	}
	trustDisallowed := action == "trust" && !pr.allowTrust
	// Non-blocking send: the buffered channel has a single-shot reader.
	// A duplicate callback (double-tap, Telegram retry) arriving after
	// the reader consumed the action must not block HandleCallback —
	// it runs on the serialized update loop, so a blocking send would
	// freeze the whole bot for every chat.
	select {
	case pr.resp <- action:
		if trustDisallowed {
			return callbackTrustDisallowed
		}
		return callbackAccepted
	default:
		return callbackStale
	}
}

// telegramMaxMsgLen is Telegram's hard per-message character limit. The
// approval text must fit within it or the send fails.
const telegramMaxMsgLen = 4096

// buildApprovalText renders the approval prompt. The full shell command is
// ALWAYS shown inside a fenced code block — earlier versions hid the command
// entirely whenever a model-supplied description was present, or silently cut
// it at 200 bytes, both of which left the user approving a command they could
// not fully see. The model description (when present) is shown as a separate
// labelled line so it complements rather than replaces the command.
//
// The command is only ever truncated when the whole message would otherwise
// exceed telegramMaxMsgLen, and when it is, the cut is explicit ("… [truncated]")
// and made on a rune boundary.
func buildApprovalText(cls danger.RiskClass, cmd, description string) string {
	text, _ := buildApprovalTextElided(cls, cmd, description)
	return text
}

// approvalDescriptionMax caps the model-supplied description shown in a
// prompt, so a long description can never crowd the command out of the
// message.
const approvalDescriptionMax = 400

// approvalTailBytes is the minimum tail of an over-long command that stays
// visible: payloads sit at the end of a command, so the cut keeps head and
// tail around an explicit marker with the omitted byte count.
const approvalTailBytes = 1024

// buildApprovalTextElided is buildApprovalText that also reports whether any
// part of the command was left out of the message.
func buildApprovalTextElided(cls danger.RiskClass, cmd, description string) (string, bool) {
	// Control and bidi/invisible format characters in model-supplied text can
	// make the chat show a different command from the one that runs; they are
	// replaced by visible escapes before any Markdown handling. A batch card
	// is sanitized row by row as it is fitted (fitBatchCard), so its entries
	// are counted before the display cap could cut any of them.
	description = danger.SanitizeForDisplay(description)
	var b strings.Builder
	b.WriteString("⚠️ *Approval Required*\n\n")
	fmt.Fprintf(&b, "Risk: `%s`\n", escapeCodeBlock(string(cls)))
	if d := strings.TrimSpace(description); d != "" {
		if len(d) > approvalDescriptionMax {
			d = strings.TrimSpace(truncateRunes(d, approvalDescriptionMax)) + "…"
		}
		b.WriteString("Why: " + EscapeMarkdown(d) + "\n")
	}

	// Reserve room for the fixed parts (including the expiry footer) so the
	// command body can be budgeted against Telegram's hard limit. The fences
	// are accounted for here; the command itself is cut head+tail to fit.
	const openFence = "```\n"
	const closeFence = "\n```"
	footer := fmt.Sprintf("\n\n⏳ _This request expires in %s — after that it is denied and nothing runs_", approvalDeadlineText())
	overhead := b.Len() + len(openFence) + len(closeFence) + len(footer)

	budget := telegramMaxMsgLen - overhead
	var body string
	var elided bool
	if cls == danger.ToolBatchClass {
		body, elided = fitBatchCard(cmd, budget)
	} else {
		body, elided = elideMiddle(danger.SanitizeForDisplay(cmd), budget)
	}

	b.WriteString(openFence)
	b.WriteString(body)
	b.WriteString(closeFence)
	b.WriteString(footer)
	return b.String(), elided
}

// elideMiddle escapes s for a code block. When the escaped text exceeds
// maxEsc bytes it keeps the head and the tail (at least approvalTailBytes
// where the budget allows) around an "…[N more bytes]" marker. The second
// result reports whether anything was left out.
func elideMiddle(s string, maxEsc int) (string, bool) {
	return elideMiddleWith(s, maxEsc, escapeCodeBlock)
}

// elideMiddleWith is elideMiddle with the rendering of the kept text given:
// esc renders each piece that is shown (the head and the tail, never the
// marker). esc must never make text shorter.
func elideMiddleWith(s string, maxEsc int, esc func(string) string) (string, bool) {
	if len(s) <= maxEsc {
		if e := esc(s); len(e) <= maxEsc {
			return e, false
		}
	}
	keep := maxEsc
	// The marker's own width (its count has at most as many digits as len(s)),
	// so a small budget is not over-reserved at the cost of the head.
	markerLen := len(fmt.Sprintf("…[%d more bytes]", len(s)))
	for keep > 0 {
		tail := approvalTailBytes
		if tail > keep/3 {
			tail = keep / 3
		}
		head := keep - tail - markerLen
		if head < 0 {
			head = 0
		}
		if head > len(s) {
			head = len(s)
		}
		for head > 0 && head < len(s) && !utf8.RuneStart(s[head]) {
			head--
		}
		tailStart := len(s) - tail
		if tailStart < head {
			tailStart = head
		}
		for tailStart < len(s) && !utf8.RuneStart(s[tailStart]) {
			tailStart++
		}
		out := esc(s[:head]) +
			fmt.Sprintf("…[%d more bytes]", tailStart-head) +
			esc(s[tailStart:])
		if len(out) <= maxEsc {
			return out, true
		}
		keep = keep*9/10 - 1
	}
	return fmt.Sprintf("…[%d more bytes]", len(s)), true
}

// batchMinEntryBytes is the smallest per-entry share a batch card shows. When
// the entries cannot all get at least this much, only the leading and the
// trailing ones are listed and a line between them states how many were left
// out.
const batchMinEntryBytes = 96

// batchMoreLine states how many entries a shortened card leaves out.
func batchMoreLine(n int) string {
	return fmt.Sprintf("… and %d more entries not shown", n)
}

// batchDisplay renders batch-card text for the prompt: control, bidi and
// invisible characters made visible by danger.SanitizeForDisplay, then
// escaped for the code block.
func batchDisplay(s string) string {
	return escapeCodeBlock(danger.SanitizeForDisplay(s))
}

// batchCardParts splits a batch card into lines. A card laid out by the agent
// loop (a header line, a blank line, the entries "  1. …", "  2. …" in order
// and optionally a blank line and a note) has its header and note lines
// returned apart from the entries: they are always shown and never counted as
// entries. Any other text, such as a single multi-line command prompted as a
// batch, is all entries, one per line. A trailing newline ends the last line;
// it is not a line of its own.
func batchCardParts(card string) (lead, entries, trail []string) {
	lines := strings.Split(strings.TrimSuffix(card, "\n"), "\n")
	if len(lines) < 3 || lines[1] != "" {
		return nil, lines, nil
	}
	j := 2
	for j < len(lines) && strings.HasPrefix(lines[j], "  "+strconv.Itoa(j-1)+". ") {
		j++
	}
	rest := lines[j:]
	if j == 2 || (len(rest) != 0 && (len(rest) != 2 || rest[0] != "")) {
		return nil, lines, nil
	}
	return lines[:2], lines[2:j], rest
}

// fitBatchCard fits a batch approval card, as received, into maxEsc bytes by
// giving every shown line a fair share of the room (short lines keep theirs
// whole, the surplus goes to the longer ones), so each entry stays visible: a
// long first entry can never push a later one out of the prompt. When the
// share would fall below batchMinEntryBytes the card lists as many entries as
// fit at that minimum, a leading run and a trailing run that ends with the
// last entry, with a line stating the exact number of entries left out
// between them. Entries are chosen and counted on the card as received;
// only the text shown is sanitized (batchDisplay). The result never exceeds
// maxEsc bytes and is reported elided unless the card is shown whole.
func fitBatchCard(card string, maxEsc int) (string, bool) {
	// Escapes only ever lengthen text, so a card longer than the room cannot
	// fit and is never sanitized whole.
	if len(card) <= maxEsc {
		if e := batchDisplay(card); len(e) <= maxEsc {
			return e, false
		}
	}
	lead, entries, trail := batchCardParts(card)
	pinned := 0 // the least room the header and note lines are planned with
	for _, l := range lead {
		pinned += batchRowCost(l)
	}
	for _, l := range trail {
		pinned += batchRowCost(l)
	}
	shown := entries
	more, at := "", 0
	if pinned+len(entries)*(batchMinEntryBytes+1) > maxEsc+1 {
		// Room for the hidden-entries line (its count has at most 20 digits).
		reserve := len(batchMoreLine(0)) + 20 + 1
		k := (maxEsc + 1 - pinned - reserve) / (batchMinEntryBytes + 1)
		if k < 2 {
			k = 2 // the first and the last entry are always listed
		}
		if k < len(entries) {
			// Payloads sit at the end, so the omission is cut from the
			// middle: a leading run, then a trailing run that ends with the
			// last entry.
			head := k / 2
			more, at = batchMoreLine(len(entries)-k), len(lead)+head
			shown = append(entries[:head:head], entries[len(entries)-(k-head):]...)
		}
	}
	rows := make([]string, 0, len(lead)+len(shown)+len(trail))
	rows = append(append(append(rows, lead...), shown...), trail...)
	room := maxEsc - (len(rows) - 1) // newlines between rows
	if more != "" {
		room -= len(more) + 1
	}
	out := fitBatchRows(rows, room)
	if more != "" {
		out = append(out[:at], append([]string{more}, out[at:]...)...)
	}
	return strings.Join(out, "\n"), true
}

// batchRowCost is the least room a header or note line is planned with.
func batchRowCost(l string) int {
	if l == "" {
		return 1
	}
	return batchMinEntryBytes + 1
}

// fitBatchRows renders rows within room bytes in total (newlines not
// included) by giving each a fair share: rows that fit the share are shown
// whole and the surplus goes to the longer ones, which keep their head and
// tail around a "…[N more bytes]" marker.
func fitBatchRows(rows []string, room int) []string {
	size := make([]int, len(rows))
	for i, l := range rows {
		size[i] = room + 1 // longer than the room: never shown whole
		if len(l) <= room {
			size[i] = len(batchDisplay(l))
		}
	}
	share := make([]int, len(rows))
	done := make([]bool, len(rows))
	left := len(rows)
	for changed := true; changed && left > 0; {
		changed = false
		per := room / left
		for i := range rows {
			if !done[i] && size[i] <= per {
				share[i], done[i] = size[i], true
				room -= size[i]
				left--
				changed = true
			}
		}
	}
	out := make([]string, len(rows))
	for i, l := range rows {
		if !done[i] {
			share[i] = room / left
		}
		out[i], _ = elideMiddleWith(l, share[i], batchDisplay)
	}
	return out
}

// escapeCodeBlock escapes the two characters that are special inside a
// Telegram MarkdownV2 code block: backslash and backtick. Without this a
// command containing ``` or a literal backslash would close the block early
// and mangle the rendered command. EscapeMarkdown deliberately leaves code
// spans untouched, so it cannot be used for content destined for a fence.
func escapeCodeBlock(s string) string {
	s = strings.ReplaceAll(s, `\`, `\\`)
	s = strings.ReplaceAll(s, "`", "\\`")
	return s
}

// truncateRunes returns s shortened to at most maxBytes bytes without
// splitting a multi-byte UTF-8 rune.
func truncateRunes(s string, maxBytes int) string {
	if maxBytes <= 0 {
		return ""
	}
	if len(s) <= maxBytes {
		return s
	}
	for maxBytes > 0 && !utf8.RuneStart(s[maxBytes]) {
		maxBytes--
	}
	return s[:maxBytes]
}

// newID generates a unique request ID.
func (a *TelegramApprover) newID() string {
	b := make([]byte, 8)
	rand.Read(b)
	return hex.EncodeToString(b)
}

// IsTrusted reports whether the given risk class is already trusted for
// this session. Primarily used for testing.
func (a *TelegramApprover) IsTrusted(cls danger.RiskClass) bool {
	a.mu.Lock()
	defer a.mu.Unlock()
	return a.trusted[cls]
}

// ResetTrust clears all trusted risk classes. Used by /new command.
func (a *TelegramApprover) ResetTrust() {
	a.mu.Lock()
	a.trusted = make(map[danger.RiskClass]bool)
	a.mu.Unlock()
}

// SetTrustAll enables or disables blanket trust for all risk classes.
// When enabled, PromptCommand returns nil for every call without prompting.
// Enabling is refused while the batch card approved most recently was
// shortened; disabling clears that record.
func (a *TelegramApprover) SetTrustAll(enabled bool) {
	a.mu.Lock()
	if !enabled {
		a.batchElided = false
	}
	a.trustAll = enabled && !a.batchElided
	a.mu.Unlock()
}

// SetBatchGrants installs scoped one-shot grants for only the (Risk, Resource)
// items explicitly displayed on an approved batch card. Refused while the
// approved batch card was elided; passing nil clears grants and batchElided.
func (a *TelegramApprover) SetBatchGrants(grants []danger.BatchGrant) {
	a.mu.Lock()
	if len(grants) == 0 {
		a.batchGrants = nil
		a.batchElided = false
	} else if !a.batchElided {
		a.batchGrants = append([]danger.BatchGrant(nil), grants...)
	}
	a.mu.Unlock()
}
