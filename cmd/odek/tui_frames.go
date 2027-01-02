package main

import (
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"net/url"
	"os"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/BackendStack21/odek/internal/bgproc"
	"github.com/BackendStack21/odek/internal/danger"
	"github.com/BackendStack21/odek/internal/loop"
	"github.com/BackendStack21/odek/internal/session"
	"github.com/BackendStack21/odek/internal/tui"
)

// current tells whether what the agent does now belongs to the session that
// the interface shows.
func (b *tuiBackend) isCurrent() bool { return b.wanted.Load() == b.shown.Load() }

func (b *tuiBackend) emit(ev any) {
	if b.isCurrent() {
		b.put(ev)
	}
}

// stopped tells whether the running turn was cancelled.
func (b *tuiBackend) stopped() bool {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.current != nil && b.current.turn && b.current.ctx.Err() != nil
}

// frame turns what would be sent to a browser into events. It is called from
// the goroutines of the tools too.
func (b *tuiBackend) frame(m map[string]any) {
	str := func(k string) string { s, _ := m[k].(string); return s }
	num := func(k string) float64 { return frameNumber(m[k]) }
	switch str("type") {
	case "session":
		id := str("session_id")
		if id != "" && b.announced != id && b.isCurrent() {
			b.announced = id
			b.put(tui.Session{ID: id, Title: danger.SanitizeInline(b.promptOfTurn)})
		}
	case "turn_started":
		b.emit(tui.Started{Wake: str("initiated") == "system"})
	case "token", "token_delta":
		// The end of the turn says whether the checks have failed.
		b.emit(tui.Text{Text: strings.TrimPrefix(str("content"), loop.VerifyFailedMarker+"\n\n")})
	case "thinking", "thinking_delta":
		b.emit(tui.Text{Text: str("content"), Thought: true})
	case "answer_superseded":
		b.emit(tui.Superseded{Reason: supersededText(str("reason"))})
	case "tool_call":
		b.emit(tui.ToolCall{ID: str("call_id"), Name: str("name"), Args: toolArguments(str("name"), str("data")), Brief: toolBrief(str("name"), str("data"))})
	case "tool_result":
		b.emit(tui.ToolResult{ID: str("call_id"), Name: str("name"), Output: toolOutput(str("name"), str("data")), Outcome: str("outcome")})
		if str("name") == "plan" {
			b.reportPlanResult(str("data"))
			b.emit(tui.Refresh{Tab: tui.Now})
		}
	case "subagent_state":
		e := tui.Subagent{ID: str("task_id"), Goal: shownText(str("goal")), Phase: str("phase"), Tool: str("tool"), Step: int(num("step"))}
		if e.Phase == "finished" {
			e.Status = str("status")
			if e.Status == "" {
				e.Status = "finished"
			}
		}
		b.emit(e)
		b.emit(tui.Refresh{Tab: tui.Now})
	case "subagent_log":
		if line := subagentLogLine(str("event"), str("name"), str("data")); line != "" {
			b.emit(tui.Subagent{ID: str("task_id"), Log: line})
		}
	case "usage":
		b.reportContext(num("windowTokens"), num("maxContextTokens"))
	case "done":
		b.reportContext(num("windowTokens"), num("maxContextTokens"))
		b.emit(tui.Done{Stats: turnStats(m), Unverified: str("verified") == "fail"})
	case "error":
		if b.stopped() {
			b.emit(tui.Failed{Text: "stopped", Cancelled: true})
			return
		}
		b.emit(tui.Failed{Text: shownText(str("message")) + whatNow(str("message"))})
	case "artifact":
		if a, ok := m["artifact"].(browserArtifact); ok {
			b.emit(tui.Notice{Text: "artifact · " + danger.SanitizeInline(a.Name) + " · " + byteCount(int64(a.Size)) + " · /results"})
			b.emit(tui.Refresh{Tab: tui.Results})
		}
	case "skill_event":
		b.emit(tui.Refresh{Tab: tui.Knowledge})
	case "memory_event":
		if str("event") == "episode_pending_review" {
			b.emit(tui.Notice{Text: "an episode waits for your review · /memory"})
		}
		b.emit(tui.Refresh{Tab: tui.Knowledge})
	case "agent_signal":
		b.signal(str("event"), str("tool"), shownText(str("detail")))
	case "bg_job":
		b.job(m)
	case "approval_ack", "clarify_ack":
		b.put(tui.Gone{ID: str("id")})
	case "approval_expired", "clarify_expired":
		b.put(tui.Gone{ID: str("id"), Expired: true})
	case "clarify_rejected":
		b.put(tui.Gone{ID: str("id"), Reason: shownText(str("reason"))})
	}
}

func (b *tuiBackend) signal(event, tool, detail string) {
	switch event {
	case "tool_running":
		if detail == "" {
			detail = "running"
		}
		b.emit(tui.Activity{Text: strings.TrimPrefix(tool+" · "+detail, " · ")})
	case "llm_retry":
		if detail != "" {
			detail = " · " + detail
		}
		b.emit(tui.Activity{Text: "provider error, trying again" + detail})
	case "provider_learn_fallback":
		b.emit(tui.Notice{Text: detail})
	}
}

func (b *tuiBackend) job(m map[string]any) {
	status, _ := m["status"].(string)
	head, _ := m["command_head"].(string)
	if status != string(bgproc.StatusRunning) {
		text := "job " + status + " · " + danger.SanitizeInline(head)
		if code := frameNumber(m["exit_code"]); code != 0 {
			text += " · exit " + strconv.Itoa(int(code))
		}
		b.emit(tui.Notice{Text: text + " · /jobs", Bad: status != string(bgproc.StatusExited)})
	}
	b.reportJobs()
	b.emit(tui.Refresh{Tab: tui.Now})
}

// request puts a question of the running turn into the interface.
func (b *tuiBackend) request(v any) error {
	a := b.approver.Load()
	if b.stopped() || !b.isCurrent() || a == nil {
		if a != nil {
			a.Cancel() // nobody will answer
		}
		return errors.New("stopped")
	}
	switch q := v.(type) {
	case approvalRequest:
		b.put(b.approval(q, func(action string) {
			if !a.HandleResponse(q.ID, action) {
				b.put(tui.Gone{ID: q.ID, Expired: true})
			}
		}))
	case clarifyRequest:
		b.put(tui.Question{ID: q.ID, Text: q.Question, Timeout: time.Duration(q.TimeoutSeconds) * time.Second,
			Answer: func(text string, skip bool) {
				if skip {
					a.HandleClarifySkip(q.ID)
				} else {
					a.HandleClarifyResponse(q.ID, text)
				}
			}})
	default:
		// Other structs are the same as a frame of that form.
		data, err := json.Marshal(v)
		if err != nil {
			return err
		}
		var m map[string]any
		if err := json.Unmarshal(data, &m); err != nil {
			return err
		}
		b.send(m)
	}
	return nil
}

// riskMeaning says what may happen for each class of risk.
var riskMeaning = map[danger.RiskClass]string{
	danger.LocalWrite:         "Writes or deletes files in the working directory.",
	danger.SystemWrite:        "Changes system files or settings outside of the working directory.",
	danger.Destructive:        "Destroys data for good. This cannot be undone.",
	danger.NetworkEgress:      "Sends data out to the network.",
	danger.NetworkUpload:      "Sends local files or data out, uses credentials, or opens a listener or tunnel.",
	danger.CodeExecution:      "Runs arbitrary code.",
	danger.Install:            "Installs packages or dependencies.",
	danger.Persistence:        "Writes something that runs later: a shell profile, git hook, CI workflow, cron job or service.",
	danger.UnreadExec:         "Runs a script whose contents were not read in this session.",
	danger.UntrustedArgsClass: "An argument was first seen in untrusted content. Check that it is what you asked for.",
	danger.Unknown:            "This command is not recognized.",
	danger.Blocked:            "This operation is blocked and cannot be undone.",
	danger.Safe:               "Only reads.",
}

var toolQuestion = map[string]string{
	"read_file":  "Read this file?",
	"write_file": "Write this file?",
	"patch":      "Edit this file?",
}

func (b *tuiBackend) approval(q approvalRequest, answer func(string)) tui.Approval {
	risk := danger.RiskClass(q.Risk)
	reason := riskMeaning[risk]
	a := tui.Approval{
		ID: q.ID, Title: "Allow this?", Risk: q.Risk, Reason: reason, Command: q.Command,
		Where: "sandbox on", AllowTrust: q.AllowTrust, Friction: q.Friction,
		Timeout: time.Duration(q.TimeoutSeconds) * time.Second, Answer: answer,
	}
	if !b.env.Load().resolved.Sandbox {
		a.Where = "HOST, no sandbox"
	}
	switch title := toolQuestion[q.about.Tool]; {
	case title != "":
		a.Title = title
	case q.about.Tool != "":
		a.Title = "Allow " + q.about.Tool + "?"
	case risk == danger.ToolBatchClass:
		a.Title, a.Risk = "Allow all of this?", ""
	case risk != danger.UntrustedArgsClass:
		a.Title = "Run this command?" // every other tool says its name
	}
	a.Fact, a.Explanation = q.about.Fact, q.about.Claim
	if q.about == (approvalAbout{}) && q.Description != "" {
		a.Fact = q.Description
	}
	cut := displayCut.MatchString(q.Command + a.Fact)
	if q.Friction {
		a.Reason = fmt.Sprintf("You approved %d of these within a minute. %s", q.FrictionApprovals, reason)
	} else if cut {
		a.Reason = "Not all of it can be shown. " + reason
	}
	a.Typed = q.Friction || cut || risk == danger.Destructive || risk == danger.Blocked || risk == danger.Unknown
	return a
}

// displayCut is the mark of danger.SanitizeForDisplay for text left out.
var displayCut = regexp.MustCompile(`…\[\d+ more bytes\]`)

func (b *tuiBackend) reportContext(used, window float64) {
	if used > 0 {
		b.emit(tui.Context{Used: int(used), Window: int(max(window, 0))})
	}
}

func (b *tuiBackend) reportJobs() {
	env, id := b.env.Load(), b.info.currentSessionID()
	if env.bg == nil {
		return
	}
	n := 0
	for _, j := range env.bg.List(id) {
		if j.Status == bgproc.StatusRunning {
			n++
		}
	}
	b.emit(tui.Jobs{Running: n})
}

func (b *tuiBackend) reportPlan(sess *session.Session) {
	if sess == nil {
		return
	}
	if p, ok := loop.ExtractPlan(sess.Messages); ok {
		b.emit(planProgress(p.Steps))
	}
}

// reportPlanResult takes the progress from what the plan tool returned, as
// the session does not have it before the end of the turn.
func (b *tuiBackend) reportPlanResult(output string) {
	if m := planHeader.FindStringSubmatch(output); m != nil {
		done, _ := strconv.Atoi(m[1])
		total, _ := strconv.Atoi(m[2] + m[3])
		if m[3] != "" {
			done = total
		}
		b.emit(tui.Plan{Done: done, Total: total})
	}
}

// homeRelative writes a path as one would type it.
func homeRelative(path string) string {
	if home, err := os.UserHomeDir(); err == nil && home != "/" {
		if rest, ok := strings.CutPrefix(path, home); ok && (rest == "" || rest[0] == '/') {
			return "~" + rest
		}
	}
	return path
}

// planHeader is the first line of a plan as the agent sees it.
var planHeader = regexp.MustCompile(`\[Current plan: v\d+ — (?:(\d+)/(\d+) done|all (\d+) steps complete)`)

func planProgress(steps []loop.PlanStep) tui.Plan {
	p := tui.Plan{Total: len(steps)}
	for _, s := range steps {
		if s.Status == loop.StepDone {
			p.Done++
		}
	}
	return p
}

// ── History ─────────────────────────────────────────────────────────────

// historyEvents tells the interface about the turns of a saved session, as if
// they happened again.
func historyEvents(sess *session.Session) []any {
	var out []any
	names := map[string]string{}
	for _, m := range sess.Messages {
		switch m.Role {
		case "user":
			switch {
			case m.Name == "bg-wake":
				out = append(out, tui.Started{Wake: true})
			case session.IsSyntheticUserName(m.Name):
			default:
				if text := promptText(m); text != "" {
					out = append(out, tui.UserText{Text: text})
				}
			}
		case "assistant":
			out = append(out, assistantEvents(m)...)
			for _, c := range m.ToolCalls {
				names[c.ID] = c.Function.Name
				if c.Function.Name != "delegate_tasks" {
					out = append(out, tui.ToolCall{ID: c.ID, Name: c.Function.Name, Args: toolArguments(c.Function.Name, c.Function.Arguments), Brief: toolBrief(c.Function.Name, c.Function.Arguments)})
				}
			}
			// The agents of a call are told apart by their number.
			for _, c := range m.ToolCalls {
				if c.Function.Name == "delegate_tasks" {
					out = append(out, tui.ToolCall{ID: c.ID, Name: "delegate_tasks", Args: toolArguments(c.Function.Name, c.Function.Arguments), Brief: toolBrief(c.Function.Name, c.Function.Arguments)})
				}
			}
		case "tool":
			name := names[m.ToolCallID]
			if name == "" {
				name = m.Name
			}
			out = append(out, tui.ToolResult{ID: m.ToolCallID, Name: name, Output: toolOutput(name, m.Content), Outcome: m.ToolOutcome})
		}
	}
	return out
}

// partialAnswer is how the loop marks an answer that was cut short.
var partialAnswer = regexp.MustCompile(`^\[Partial response: ([^\]\n]{1,80})\]\s*`)

func assistantEvents(m session.Message) []any {
	if m.Name == session.TurnAbortNoteName {
		return []any{tui.Notice{Text: shownText(strings.Trim(m.Content, "[]")), Bad: true}}
	}
	var out []any
	if m.ReasoningContent != "" {
		out = append(out, tui.Text{Thought: true, Text: m.ReasoningContent})
	}
	content, partial := m.Content, partialAnswer.FindStringSubmatch(m.Content)
	if partial != nil {
		content = content[len(partial[0]):]
	}
	text, unverified := strings.CutPrefix(content, loop.VerifyFailedMarker+"\n\n")
	if text != "" {
		out = append(out, tui.Text{Text: text})
	}
	if partial != nil {
		out = append(out, tui.Notice{Text: "the answer ends here · " + shownText(partial[1])})
	}
	if m.Superseded {
		out = append(out, tui.Superseded{Reason: supersededText(m.SupersededReason)})
	}
	if unverified {
		out = append(out, tui.Notice{Text: "✗ the checks of this answer have failed", Bad: true})
	}
	return out
}

func supersededText(reason string) string {
	switch reason {
	case loop.SupersededCompletionNudge:
		return "odek asked it to finish or check its work"
	case loop.SupersededVerifyRetry:
		return "its checks failed"
	}
	return "replaced"
}

// promptText returns what the operator wrote, with the names of the files
// that came with it instead of their contents.
func promptText(m session.Message) string {
	var files []string
	for _, src := range session.WrapperSources(m.Content) {
		if name, ok := strings.CutPrefix(src, "attachment:"); ok {
			files = append(files, "+ "+danger.SanitizeInline(name))
		}
	}
	text := ""
	if m.PrincipalPrompt != nil {
		text = *m.PrincipalPrompt
	} else {
		text = session.StripUntrustedBodies(m.Content)
	}
	return strings.TrimSpace(strings.Join(files, "\n") + "\n\n" + strings.TrimSpace(text))
}

func shownTitle(sess *session.Session) string {
	if t := strings.TrimSpace(sess.Task); t != "" {
		return danger.SanitizeInline(t)
	}
	return "untitled"
}

// ── Text ────────────────────────────────────────────────────────────────

// terminalCodes are the escape sequences of colours, titles and the like.
var terminalCodes = regexp.MustCompile("\x1b\\[[0-?]*[ -/]*[@-~]|\x1b\\][^\x07\x1b]*(?:\x07|\x1b\\\\)?|\x1b[ -/]*[0-~]")

// shownText is text for people: without colours, and with everything else
// that could deceive them made visible.
func shownText(s string) string {
	return danger.EscapeTerminalText(plainText(s))
}

func plainText(s string) string {
	if strings.ContainsAny(s, "\x1b\r") {
		s = terminalCodes.ReplaceAllString(s, "")
		s = strings.ReplaceAll(s, "\r\n", "\n")
		s = strings.ReplaceAll(s, "\r", "\n")
	}
	return s
}

// maxShown is how much of the output of a tool the interface gets.
const maxShown = 512 << 10

// toolArguments says what a call is about: what matters most in the first
// line, the rest below.
func toolArguments(name, raw string) string {
	var args map[string]any
	if json.Unmarshal([]byte(raw), &args) != nil || len(args) == 0 {
		return shownText(raw)
	}
	head := ""
	for _, k := range []string{"command", "path", "query", "pattern", "url", "verb", "goal", "name", "id"} {
		if s, ok := args[k].(string); ok && s != "" {
			head = s
			delete(args, k)
			break
		}
	}
	if tasks, ok := args["tasks"].([]any); ok && name == "delegate_tasks" {
		head = strconv.Itoa(len(tasks)) + " tasks"
		if len(tasks) == 1 {
			head = "1 task"
		}
	}
	return shownText(cutShown(strings.TrimSpace(head + "\n\n" + readable(args, 0))))
}

// toolBrief picks what a call is about if the first line does not say it: of a
// script that is the first line that does something.
func toolBrief(name, raw string) string {
	var args struct{ Command string }
	if name != "shell" || json.Unmarshal([]byte(raw), &args) != nil {
		return ""
	}
	lines := strings.Split(strings.TrimSpace(args.Command), "\n")
	if len(lines) < 2 {
		return ""
	}
	at := slices.IndexFunc(lines, func(line string) bool {
		word, _, _ := strings.Cut(strings.TrimSpace(line), " ")
		return word != "" && word != "set" && word[0] != '#'
	})
	return shownText(strings.TrimSpace(lines[max(at, 0)])) + " … +" + countOf(len(lines)-1, "line")
}

// whatNow is advice about an error of the provider.
func whatNow(message string) string {
	switch {
	case authError.MatchString(message):
		return "\nCheck the API key of the provider and start odek again."
	case strings.Contains(message, "\n"):
		return ""
	}
	return " · /retry sends the prompt again"
}

var authError = regexp.MustCompile(`(?i)\b401\b|incorrect api key|invalid api key|authentication`)

// innerFrame is an envelope of untrusted content within another one, in which
// it was made harmless.
var innerFrame = regexp.MustCompile(`(?s)[<‹]untrusted[_·]content_([0-9a-f]+) source="[^"]*">\n?(.*?)\n?[<‹]/untrusted[_·]content_([0-9a-f]+)>`)

// unwrapped takes off what tells the model where text comes from.
func unwrapped(s string) string {
	s = stripUntrustedEnvelopes(s)
	if !strings.Contains(s, "untrusted") {
		return s
	}
	return innerFrame.ReplaceAllStringFunc(s, func(frame string) string {
		if m := innerFrame.FindStringSubmatch(frame); m[1] == m[3] {
			return m[2]
		}
		return frame
	})
}

// toolOutput makes the result of a tool readable: most of them return JSON.
func toolOutput(name, raw string) string {
	raw = unframed(cutShown(raw))
	text := unwrapped(raw)
	for _, s := range []string{raw, text} {
		var data map[string]any
		if s = strings.TrimSpace(s); strings.HasPrefix(s, "{") && json.Unmarshal([]byte(s), &data) == nil {
			if diff, ok := data["diff"].(string); ok && name == "patch" && data["success"] == true && diff != "" {
				text = strings.Trim(unwrapped(diff), "\n")
				if at := strings.Index(text, "@@ -"); at > 0 {
					text = text[at:] // the call says which file it is
				}
			} else {
				text = readable(data, 0)
			}
			break
		}
	}
	return shownText(cutShown(text))
}

func cutShown(s string) string {
	if len(s) > maxShown {
		s = strings.ToValidUTF8(s[:maxShown], "") + "\n… cut here"
	}
	return s
}

// unframed takes off the frame that the loop puts around results which it
// keeps in a session.
func unframed(s string) string {
	head, rest, ok := strings.Cut(s, "\n")
	i := strings.LastIndexByte(rest, '\n')
	if !ok || i < 0 || !strings.HasPrefix(head, "┌── TOOL RESULT: ") || !strings.HasSuffix(head, " ──┐") {
		return s
	}
	label, _, _ := strings.Cut(strings.TrimPrefix(head, "┌── "), " ── ")
	if !strings.HasPrefix(rest[i+1:], "└── END "+label+" ─") {
		return s
	}
	return rest[:i]
}

// readable writes an object as lines: short values by their names, then the
// long ones as they are. What is nested deeper than anybody reads stays JSON:
// every level is indented again.
func readable(data map[string]any, depth int) string {
	if depth > 5 {
		text, _ := json.Marshal(data)
		return string(text)
	}
	var short, long []string
	for _, k := range slices.Sorted(maps.Keys(data)) {
		label := strings.ReplaceAll(k, "_", " ")
		switch v := data[k].(type) {
		case nil:
		case string:
			v = unwrapped(v)
			switch {
			case v == "":
			case strings.Contains(v, "\n") || len(v) > 200:
				long = append(long, strings.Trim(v, "\n"))
			default:
				short = append(short, label+": "+v)
			}
		case []any:
			if len(v) == 0 {
				short = append(short, label+": none")
				continue
			}
			var lines []string
			for _, e := range v {
				lines = append(lines, readableItem(e, depth+1))
			}
			long = append(long, strings.Join(lines, "\n"))
		case map[string]any:
			if text := readable(v, depth+1); text != "" {
				long = append(long, label+":\n  "+strings.ReplaceAll(text, "\n", "\n  "))
			}
		case float64:
			short = append(short, label+": "+strconv.FormatFloat(v, 'f', -1, 64))
		default:
			short = append(short, fmt.Sprintf("%s: %v", label, v))
		}
	}
	return strings.TrimSpace(strings.Join(short, "\n") + "\n\n" + strings.Join(long, "\n\n"))
}

func readableItem(e any, depth int) string {
	m, ok := e.(map[string]any)
	if !ok {
		if s, ok := e.(string); ok {
			return unwrapped(s)
		}
		data, _ := json.Marshal(e)
		return string(data)
	}
	// A place in a file, as compilers write it.
	path, _ := m["path"].(string)
	if path != "" {
		path = unwrapped(path)
		if line := frameNumber(m["line"]); line > 0 {
			path += ":" + strconv.Itoa(int(line))
		}
		if text, ok := m["content"].(string); ok {
			return path + ": " + strings.TrimSpace(unwrapped(text))
		}
		if dir, _ := m["is_dir"].(bool); dir {
			return path + "/"
		}
		if len(m) <= 3 {
			return path
		}
	}
	if s := readable(m, depth); s != "" {
		return "- " + strings.ReplaceAll(s, "\n", "\n  ")
	}
	return "-"
}

func subagentLogLine(event, name, data string) string {
	first, _, _ := strings.Cut(strings.TrimSpace(toolOutput(name, data)), "\n")
	switch event {
	case "tool_call":
		first, _, _ = strings.Cut(toolArguments(name, data), "\n")
		return strings.TrimSpace("→ " + danger.SanitizeInline(name) + " " + first)
	case "tool_result":
		return strings.TrimSpace("  " + first)
	case "":
		return ""
	}
	return strings.TrimSpace(event + " " + first)
}

func frameNumber(v any) float64 {
	switch n := v.(type) {
	case float64:
		return n
	case int:
		return float64(n)
	case int64:
		return float64(n)
	}
	return 0
}

// turnStats sums a turn up in one line.
func turnStats(m map[string]any) string {
	var parts []string
	if s := frameNumber(m["latency"]); s > 0 {
		parts = append(parts, shortDuration(time.Duration(s*float64(time.Second))))
	}
	in, out := frameNumber(m["inputTokens"]), frameNumber(m["outputTokens"])
	if in+out > 0 {
		parts = append(parts, tokenCount(in)+" in", tokenCount(out)+" out")
	}
	if ms := frameNumber(m["llmDurationMs"]); ms >= 500 && out > 0 {
		parts = append(parts, strconv.Itoa(int(out/ms*1000))+" tok/s")
	}
	if c := max(frameNumber(m["cacheReadTokens"]), frameNumber(m["cachedTokens"])); c > 0 && in > 0 {
		parts = append(parts, strconv.Itoa(min(int(c/in*100), 100))+"% cached")
	}
	return strings.Join(parts, " · ")
}

func shortDuration(d time.Duration) string {
	switch {
	case d < 10*time.Second:
		return strconv.FormatFloat(d.Seconds(), 'f', 1, 64) + "s"
	case d < time.Minute:
		return strconv.Itoa(int(d.Seconds())) + "s"
	case d < time.Hour:
		return fmt.Sprintf("%dm%02ds", int(d.Minutes()), int(d.Seconds())%60)
	case d < 48*time.Hour:
		return fmt.Sprintf("%dh%02dm", int(d.Hours()), int(d.Minutes())%60)
	}
	return strconv.Itoa(int(d.Hours()/24)) + "d"
}

func tokenCount(n float64) string {
	switch {
	case n >= 1e6:
		return strconv.FormatFloat(n/1e6, 'f', 1, 64) + "M"
	case n >= 1e3:
		return strconv.FormatFloat(n/1e3, 'f', 1, 64) + "k"
	}
	return strconv.Itoa(int(n))
}

func byteCount(n int64) string {
	switch {
	case n >= 1<<20:
		return strconv.FormatFloat(float64(n)/(1<<20), 'f', 1, 64) + " MB"
	case n >= 1<<10:
		return strconv.FormatFloat(float64(n)/(1<<10), 'f', 1, 64) + " KB"
	}
	return strconv.FormatInt(n, 10) + " B"
}

// hostOf names the server of an address, for one line.
func hostOf(raw string) string {
	if u, err := url.Parse(raw); err == nil && u.Host != "" {
		return u.Host
	}
	return raw
}
