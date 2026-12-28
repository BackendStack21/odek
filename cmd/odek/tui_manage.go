package main

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"

	ktui "github.com/BackendStack21/kTerminalUI"

	"github.com/BackendStack21/odek/internal/bgproc"
	"github.com/BackendStack21/odek/internal/config"
	"github.com/BackendStack21/odek/internal/danger"
	"github.com/BackendStack21/odek/internal/loop"
	"github.com/BackendStack21/odek/internal/maintenance"
	"github.com/BackendStack21/odek/internal/memory"
	"github.com/BackendStack21/odek/internal/resource"
	"github.com/BackendStack21/odek/internal/schedule"
	"github.com/BackendStack21/odek/internal/session"
	"github.com/BackendStack21/odek/internal/skills"
	"github.com/BackendStack21/odek/internal/tui"
)

// Page implements tui.Backend. Everything here reads what is on disk or in
// the registries of the process and does not touch the agent.
func (b *tuiBackend) Page(ctx context.Context, tab tui.Tab) (tui.Page, error) {
	env := b.env.Load()
	if env == nil {
		if tab == tui.Settings {
			return tui.Page{}, nil
		}
		return tui.Page{}, errTUIStarting
	}
	switch tab {
	case tui.Sessions:
		return b.sessionsPage(env)
	case tui.Now:
		return b.nowPage(env)
	case tui.Results:
		return b.resultsPage(env)
	case tui.Knowledge:
		return b.knowledgePage(env)
	case tui.Schedules:
		return b.schedulesPage(env)
	case tui.System:
		return b.systemPage(env)
	case tui.Settings:
		return b.settingsPage(env)
	}
	return tui.Page{}, nil
}

type actionFunc = func(ctx context.Context, values map[string]string) (tui.Result, error)

// changed is the result of an action after which the page is out of date.
func changed(notice string) tui.Result { return tui.Result{Notice: notice, Reload: true} }

// act is an action that needs no values.
func act(do func(ctx context.Context) (tui.Result, error)) actionFunc {
	return func(ctx context.Context, _ map[string]string) (tui.Result, error) { return do(ctx) }
}

func heading(s string) tui.Row { return tui.Row{Head: true, Text: s} }

func ago(t time.Time) string {
	if t.IsZero() {
		return "never"
	}
	d := time.Since(t)
	if d < time.Minute {
		return "now"
	}
	if d < time.Hour {
		return strconv.Itoa(int(d.Minutes())) + "m ago"
	}
	if d < 48*time.Hour {
		return strconv.Itoa(int(d.Hours())) + "h ago"
	}
	return strconv.Itoa(int(d.Hours()/24)) + "d ago"
}

// countOf writes n and what it counts.
func countOf(n int, what string) string {
	if n == 1 {
		return "1 " + what
	}
	return strconv.Itoa(n) + " " + what + "s"
}

// facts writes names and values as lines, leaving out what is empty.
func facts(pairs ...string) string {
	var out strings.Builder
	for i := 0; i+1 < len(pairs); i += 2 {
		if pairs[i+1] != "" {
			fmt.Fprintf(&out, "%-12s %s\n", pairs[i], pairs[i+1])
		}
	}
	return out.String()
}

// dataDoc shows a value by the names that it has in JSON.
func dataDoc(title string, v any) tui.Doc {
	var fields map[string]any
	data, err := json.Marshal(v)
	if err == nil {
		err = json.Unmarshal(data, &fields)
	}
	if err != nil {
		return tui.Doc{Title: title, Text: err.Error()}
	}
	return tui.Doc{Title: title, Text: danger.EscapeTerminalText(readable(fields, 0))}
}

// ── Sessions ────────────────────────────────────────────────────────────

func (b *tuiBackend) sessionsPage(env *tuiEnv) (tui.Page, error) {
	list, err := env.store.List(0)
	if err != nil {
		return tui.Page{}, err
	}
	here := b.info.currentSessionID()
	page := tui.Page{Empty: "No sessions yet. Write what odek should do and there will be one."}
	page.Actions = []tui.Action{{Key: 'n', Label: "new", Do: act(func(context.Context) (tui.Result, error) {
		return tui.Result{New: true}, nil
	})}}
	for _, s := range arrangeSessions(list, "") {
		row := tui.Row{Key: s.ID, Text: shownTitle(&s), Meta: ago(s.UpdatedAt)}
		if s.Pinned {
			row.Mark, row.Tone = "★", tui.Strong
		}
		if s.ID == here {
			row.Mark, row.Tone = "●", tui.Good
		}
		id, title, pinned := s.ID, s.Task, s.Pinned
		row.Detail = func(context.Context) (tui.Doc, error) { return sessionDoc(env, id) }
		pin := "pin"
		if pinned {
			pin = "unpin"
		}
		row.Actions = []tui.Action{
			{Key: ktui.KeyEnter, Label: "continue", Do: act(func(context.Context) (tui.Result, error) { return tui.Result{Open: id}, nil })},
			{Key: 'p', Label: pin, Do: act(func(context.Context) (tui.Result, error) {
				_, err := env.store.UpdateMeta(id, func(s *session.Session) { s.Pinned = !pinned })
				return changed(pin + "ned"), err
			})},
			{Key: 'r', Label: "rename", Fields: []tui.Field{{Name: "title", Label: "Title", Value: shownTitle(&s)}},
				Do: func(_ context.Context, v map[string]string) (tui.Result, error) {
					name := strings.TrimSpace(v["title"])
					if name == "" {
						return tui.Result{}, errors.New("a session needs a title")
					}
					if len([]rune(name)) > maxSessionTitleRunes {
						return tui.Result{}, fmt.Errorf("at most %d characters", maxSessionTitleRunes)
					}
					_, err := env.store.UpdateMeta(id, func(s *session.Session) { s.Task = name })
					return changed("renamed"), err
				}},
			{Key: 'e', Label: "export", Fields: []tui.Field{{Name: "format", Label: "Format", Value: "md", Options: []string{"md", "json"}}},
				Do: func(_ context.Context, v map[string]string) (tui.Result, error) {
					return exportSession(env, id, v["format"])
				}},
			{Key: 'd', Label: "delete", Confirm: "Delete “" + clipText(title, 60) + "” for good?",
				Do: act(func(ctx context.Context) (tui.Result, error) { return b.deleteSession(ctx, env, id) })},
		}
		page.Rows = append(page.Rows, row)
	}
	return page, nil
}

func clipText(s string, n int) string {
	r := []rune(danger.SanitizeInline(s))
	if len(r) > n {
		return string(r[:n]) + "…"
	}
	return string(r)
}

func sessionDoc(env *tuiEnv, id string) (tui.Doc, error) {
	s, err := env.store.Load(id)
	if err != nil {
		return tui.Doc{}, err
	}
	where := "on the host"
	if s.Sandbox {
		where = "in a sandbox"
	}
	about := []string{danger.SanitizeInline(s.Model), countOf(s.Turns, "turn") + " " + where}
	if s.InputTokens+s.OutputTokens > 0 {
		about = append(about, tokenCount(float64(s.InputTokens))+" in, "+tokenCount(float64(s.OutputTokens))+" out")
	}
	text := strings.Join(about, " · ") + "\n\n" + s.CreatedAt.Local().Format("2006-01-02 15:04") + " to " +
		s.UpdatedAt.Local().Format("2006-01-02 15:04") + "\n\n`" + s.ID + "`\n\n---\n\n"
	// The end of a conversation says best what it was about.
	for _, m := range slices.Backward(s.Messages) {
		if m.Role == "user" && !session.IsSyntheticUserName(m.Name) {
			text += "**" + clipText(strings.Join(strings.Fields(promptText(m)), " "), 400) + "**\n\n"
			break
		}
	}
	if answer, ok := turnAnswer(s.Messages); ok {
		text += shownText(answer)
	}
	return tui.Doc{Title: shownTitle(s), Text: text, Markdown: true}, nil
}

// deleteSession removes a session. The one that the agent works on has to be
// left first.
func (b *tuiBackend) deleteSession(ctx context.Context, env *tuiEnv, id string) (tui.Result, error) {
	remove := func() error {
		if err := env.store.Delete(id); err != nil {
			return err
		}
		danger.ForgetReadLedger(id)
		return nil
	}
	b.mu.Lock()
	canFast := id != b.info.currentSessionID() && b.opening[id] == 0 && !b.creating
	b.mu.Unlock()
	if canFast {
		return changed("deleted"), remove() // whatever goes on in the open one
	}
	err := b.inOrder(ctx, func() error {
		if b.conv.sess != nil && b.conv.sess.ID == id {
			// It is not worth remembering anything of it.
			b.conv.ranOn = ""
			// Prompts that are on their way were meant for it. If yet
			// another session was asked for, they are out of date already.
			if e := b.shown.Load(); b.wanted.CompareAndSwap(e, e+1) {
				b.shown.Store(e + 1)
			}
			b.open(0, "")
		}
		return remove()
	})
	return changed("deleted"), err
}

// ── Now ─────────────────────────────────────────────────────────────────

const continuePrompt = "Continue the original task from the saved conversation. Inspect the current workspace and recorded outcomes first. Avoid repeating completed actions; reconcile uncertain side effects before proceeding."

func (b *tuiBackend) nowPage(env *tuiEnv) (tui.Page, error) {
	id := b.info.currentSessionID()
	page := tui.Page{Every: 2 * time.Second, Empty: "Nothing is going on. This shows the plan, jobs, agents and budget of the session."}
	if id == "" {
		return page, nil
	}
	sess, err := env.store.Load(id)
	if err != nil {
		return page, err
	}
	busy := b.info.isBusy()
	page.Rows = append(page.Rows, heading("Session"))
	state, tone := "waits for you", tui.Quiet
	if busy {
		state, tone = "working", tui.Good
	}
	page.Rows = append(page.Rows, tui.Row{Key: "status", Mark: "●", Tone: tone, Text: shownTitle(sess), Meta: state,
		Detail: func(context.Context) (tui.Doc, error) { return sessionDoc(env, id) }})
	if !busy && interrupted(sess) {
		page.Rows = append(page.Rows, b.recoveryRow(env, id))
	}
	page.Rows = append(page.Rows, planRows(sess)...)
	page.Rows = append(page.Rows, jobRows(env, id)...)
	page.Rows = append(page.Rows, agentRows(id)...)
	page.Rows = append(page.Rows, budgetRow(env, sess))
	return page, nil
}

// interrupted tells whether the last turn has not come to its end.
func interrupted(s *session.Session) bool {
	for i := len(s.Messages) - 1; i >= 0; i-- {
		switch m := s.Messages[i]; {
		case m.Role == "assistant":
			return m.Name == session.TurnAbortNoteName || len(m.ToolCalls) > 0
		case m.Role == "tool":
			return true
		case m.Role == "user" && !session.IsSyntheticUserName(m.Name):
			return true
		}
	}
	return false
}

func (b *tuiBackend) recoveryRow(env *tuiEnv, id string) tui.Row {
	read := func(ctx context.Context) (map[string]any, error) {
		ctx, cancel := context.WithTimeout(ctx, 2*time.Second)
		defer cancel()
		release, err := env.store.AcquireExecution(ctx, id)
		if err != nil {
			return nil, errors.New("the work is still settling, try again in a moment")
		}
		defer release()
		sess, err := env.store.Load(id)
		if err != nil {
			return nil, err
		}
		return recoveryView(sess), nil
	}
	return tui.Row{Key: "recovery", Mark: "!", Tone: tui.Bad, Text: "The last turn did not finish", Meta: "review",
		Detail: func(ctx context.Context) (tui.Doc, error) {
			v, err := read(ctx)
			if err != nil {
				return tui.Doc{}, err
			}
			var text strings.Builder
			for _, part := range []struct{ key, title string }{
				{"uncertain", "May or may not have happened"}, {"failed", "Failed"}, {"completed", "Returned a result"},
			} {
				actions, _ := v[part.key].([]recoveryAction)
				if len(actions) == 0 {
					continue
				}
				fmt.Fprintf(&text, "%s\n", part.title)
				for _, a := range actions {
					fmt.Fprintf(&text, "  · %s\n", danger.SanitizeInline(a.Name))
				}
				text.WriteByte('\n')
			}
			warning, _ := v["warning"].(string)
			return tui.Doc{Title: "What is known about the last turn", Text: text.String() + warning}, nil
		},
		Actions: []tui.Action{
			{Key: 'c', Label: "continue", Do: act(func(ctx context.Context) (tui.Result, error) {
				v, err := read(ctx)
				if err != nil {
					return tui.Result{}, err
				}
				r := &tui.Recovery{}
				r.Revision, _ = v["revision"].(uint64)
				r.Generation, _ = v["generation"].(string)
				return tui.Result{Prompt: continuePrompt, Resume: r, Notice: "enter continues from what is saved"}, nil
			})},
			{Key: 'a', Label: "run again", Do: act(func(ctx context.Context) (tui.Result, error) {
				v, err := read(ctx)
				if err != nil {
					return tui.Result{}, err
				}
				original, _ := v["original_prompt"].(string)
				if original == "" {
					return tui.Result{}, errors.New("the prompt cannot be restored: write it again and attach its files")
				}
				return tui.Result{Prompt: original, Notice: "this may repeat what was done; files have to be attached again"}, nil
			})},
		}}
}

func planRows(sess *session.Session) []tui.Row {
	plan, ok := loop.ExtractPlan(sess.Messages)
	if !ok || len(plan.Steps) == 0 {
		// Of a plan that is complete the session keeps only the number of steps.
		for _, m := range slices.Backward(sess.Messages) {
			if found := planHeader.FindStringSubmatch(m.Content); m.Role == "system" && found != nil && found[3] != "" {
				return []tui.Row{heading("Plan " + found[3] + "/" + found[3]), {Key: "plan", Mark: "✓", Tone: tui.Good, Text: "all steps are done"}}
			}
		}
		return nil
	}
	p := planProgress(plan.Steps)
	rows := []tui.Row{heading(fmt.Sprintf("Plan %d/%d", p.Done, p.Total))}
	for i, s := range plan.Steps {
		row := tui.Row{Key: "plan:" + s.ID, Text: danger.SanitizeInline(s.Title)}
		if i == 0 {
			row.Key = "plan"
		}
		switch s.Status {
		case loop.StepDone:
			row.Mark, row.Tone = "✓", tui.Good
		case loop.StepInProgress:
			row.Mark, row.Tone, row.Meta = "●", tui.Strong, "in progress"
		case loop.StepBlocked:
			row.Mark, row.Tone, row.Meta = "✗", tui.Bad, "blocked"
			row.Actions = []tui.Action{{Key: 'a', Label: "ask to resolve it", Do: act(func(context.Context) (tui.Result, error) {
				return tui.Result{Prompt: "Help resolve blocked step " + s.ID + ": " + s.Title}, nil
			})}}
		default:
			row.Mark, row.Tone = "·", tui.Quiet
		}
		text := ""
		if s.Note != "" {
			text = shownText(s.Note) + "\n\n"
		}
		for _, c := range s.Checks {
			text += string(c.Status) + "  " + danger.SanitizeInline(c.Description) + "\n"
		}
		if text == "" {
			text = "No notes."
		}
		row.Detail = tui.Doc{Title: danger.SanitizeInline(s.Title), Text: text}.Detail
		rows = append(rows, row)
	}
	return rows
}

func jobRows(env *tuiEnv, session string) []tui.Row {
	if env.bg == nil {
		return nil
	}
	jobs := env.bg.List(session)
	if len(jobs) == 0 {
		return nil
	}
	rows := []tui.Row{heading("Jobs")}
	for _, j := range slices.Backward(jobs) {
		id := j.ID
		row := tui.Row{Key: "job:" + id, Mark: "●", Tone: tui.Good, Text: danger.SanitizeInline(bgClientCommandHead(j.Command)),
			Meta: string(j.Status) + " " + shortDuration(time.Duration(jobRuntimeSeconds(j))*time.Second)}
		switch j.Status {
		case bgproc.StatusRunning:
			row.Actions = []tui.Action{{Key: 'x', Label: "stop", Confirm: "Stop this job?", Do: act(func(context.Context) (tui.Result, error) {
				if _, ok := env.bg.Stop(session, id); !ok {
					return tui.Result{}, errors.New("the job is gone")
				}
				return changed("stopped"), nil
			})}}
		case bgproc.StatusExited:
			row.Mark = "✓"
		default:
			row.Mark, row.Tone = "✗", tui.Bad
		}
		row.Detail = func(context.Context) (tui.Doc, error) { return jobDoc(env, session, id) }
		rows = append(rows, row)
	}
	return rows
}

// jobDoc shows the end of the output of a job.
func jobDoc(env *tuiEnv, session, id string) (tui.Doc, error) {
	j, ok := env.bg.Get(session, id)
	if !ok {
		return tui.Doc{}, errors.New("the job is gone")
	}
	const tail = 256 << 10
	from := max(j.OutputBytes-tail, 0)
	out, _, err := env.bg.Output(session, id, from, tail)
	if err != nil {
		return tui.Doc{}, err
	}
	head := string(j.Status)
	if j.Status != bgproc.StatusRunning {
		head += ", exit " + strconv.Itoa(j.ExitCode)
	}
	if from > 0 {
		head += ", the last " + byteCount(tail) + " of " + byteCount(j.OutputBytes)
	}
	if out == "" {
		out = "No output."
	}
	return tui.Doc{Title: danger.SanitizeInline(bgClientCommandHead(j.Command)), Text: head + "\n\n" + shownText(out)}, nil
}

func agentRows(session string) []tui.Row {
	keys := subagentRunKeysForSession(session)
	var rows []tui.Row
	for _, e := range subagentRegistrySnapshot("") {
		if !subagentEntryOwnedBy(e, session, keys) {
			continue
		}
		if rows == nil {
			rows = append(rows, heading("Agents"))
		}
		id := e.TaskID
		row := tui.Row{Key: "agent:" + id, Mark: "●", Tone: tui.Good, Text: cmp.Or(danger.SanitizeInline(e.Goal), "agent"),
			Meta: strings.TrimSpace(cmp.Or(e.Status, e.Phase))}
		if e.Phase != "finished" {
			row.Actions = []tui.Action{{Key: 'x', Label: "stop", Confirm: "Stop this agent?", Do: act(func(context.Context) (tui.Result, error) {
				if !subagentTaskOwnedBySession(id, session) || !cancelSubagentTask(id) {
					return tui.Result{}, errors.New("the agent has ended")
				}
				return changed("stopping"), nil
			})}}
		} else if e.Status == "success" {
			row.Mark = "✓"
		} else {
			row.Mark, row.Tone = "✗", tui.Bad
		}
		var took, tokens, cost string // unknown while it runs
		if e.DurationSeconds > 0 {
			took = shortDuration(time.Duration(e.DurationSeconds * float64(time.Second)))
		}
		if e.TokensUsed > 0 {
			tokens = tokenCount(float64(e.TokensUsed))
		}
		if e.CostUSD > 0 {
			cost = fmt.Sprintf("$%.4f", e.CostUSD)
		}
		row.Detail = tui.Doc{Title: cmp.Or(danger.SanitizeInline(e.Goal), "Agent"), Text: facts("phase", e.Phase, "status", e.Status,
			"step", strconv.Itoa(max(e.Step, e.Iterations)), "last tool", danger.SanitizeInline(e.LastTool),
			"time", took, "tokens", tokens, "cost", cost,
			"profile", danger.SanitizeInline(e.Profile), "max risk", e.MaxRisk, "id", id) + "\n" + shownText(e.Goal)}.Detail
		rows = append(rows, row)
	}
	return rows
}

func budgetRow(env *tuiEnv, sess *session.Session) tui.Row {
	meta := "" // the session learns of them at the end of the turn
	if sess.InputTokens+sess.OutputTokens > 0 {
		meta = tokenCount(float64(sess.InputTokens)) + " in · " + tokenCount(float64(sess.OutputTokens)) + " out"
	}
	return tui.Row{Key: "budget", Text: "Tokens", Meta: meta,
		Detail: dataDoc("Budget of a turn, as configured", env.resolved.Limits).Detail}
}

// ── Results ─────────────────────────────────────────────────────────────

// toolRecord is a call of a session with its result.
type toolRecord struct {
	id, name, args, output, outcome string
}

func toolRecords(sess *session.Session) []toolRecord {
	var out []toolRecord
	at := map[string]int{}
	for _, m := range sess.Messages {
		for _, c := range m.ToolCalls {
			at[c.ID] = len(out)
			out = append(out, toolRecord{id: c.ID, name: c.Function.Name, args: c.Function.Arguments})
		}
		if i, ok := at[m.ToolCallID]; ok && m.Role == "tool" {
			out[i].output, out[i].outcome = m.Content, cmp.Or(m.ToolOutcome, "unknown")
		}
	}
	return out
}

func (r toolRecord) doc() tui.Doc {
	args, output := toolArguments(r.name, r.args), toolOutput(r.name, r.output)
	if r.name == "patch" && strings.HasPrefix(output, "@@ -") {
		args, _, _ = strings.Cut(args, "\n") // the diff says the rest
	}
	return tui.Doc{Title: r.name, Text: args + "\n\n" + output}
}

func (r toolRecord) row(key, text string) tui.Row {
	row := tui.Row{Key: key + r.id, Text: danger.SanitizeInline(text), Meta: r.outcome, Detail: func(context.Context) (tui.Doc, error) { return r.doc(), nil },
		Actions: []tui.Action{{Key: ktui.KeyEnter, Label: "go to it", Do: act(func(context.Context) (tui.Result, error) { return tui.Result{Show: r.id}, nil })}}}
	switch r.outcome {
	case "completed":
		row.Mark, row.Tone, row.Meta = "✓", tui.Good, ""
	case "":
		row.Mark, row.Tone, row.Meta = "●", tui.Quiet, "running"
	default:
		row.Mark, row.Tone = "✗", tui.Bad
	}
	return row
}

func (b *tuiBackend) resultsPage(env *tuiEnv) (tui.Page, error) {
	id := b.info.currentSessionID()
	page := tui.Page{Empty: "Nothing yet. This shows the files that were changed, the checks that ran, artifacts and your decisions."}
	if id == "" {
		return page, nil
	}
	sess, err := env.store.Load(id)
	if err != nil {
		return page, err
	}
	records := toolRecords(sess)
	page.Rows = append(page.Rows, artifactRows(id)...)
	page.Rows = append(page.Rows, evidenceRows(records)...)
	if len(sess.Decisions) > 0 {
		page.Rows = append(page.Rows, heading("Decisions"))
		for _, d := range slices.Backward(sess.Decisions) {
			row := tui.Row{Key: "decision:" + d.ID, Mark: "✓", Tone: tui.Good, Text: danger.SanitizeInline(d.Command), Meta: cmp.Or(decided[d.Action], d.Action, d.State)}
			if d.Action == "deny" || d.State != "accepted" {
				row.Mark, row.Tone = "·", tui.Quiet
			}
			row.Detail = tui.Doc{Title: d.Kind, Text: facts("decision", cmp.Or(d.Action, d.State), "risk", d.Risk,
				"at", d.At.Local().Format("2006-01-02 15:04:05")) + "\n" + shownText(d.Command)}.Detail
			page.Rows = append(page.Rows, row)
		}
	}
	if len(records) > 0 {
		page.Rows = append(page.Rows, heading("All steps"))
		for _, r := range slices.Backward(records) {
			brief, _, _ := strings.Cut(toolArguments(r.name, r.args), "\n")
			page.Rows = append(page.Rows, r.row("step:", r.name+" "+brief))
		}
	}
	return page, nil
}

var decided = map[string]string{"approve": "approved", "deny": "denied", "trust": "trusted"}

func artifactRows(id string) []tui.Row {
	browserArtifacts.Lock()
	var items []browserArtifact
	for _, a := range browserArtifacts.entries {
		if a.SessionID == id {
			items = append(items, a)
		}
	}
	browserArtifacts.Unlock()
	if len(items) == 0 {
		return nil
	}
	slices.SortFunc(items, func(a, b browserArtifact) int { return b.Created.Compare(a.Created) })
	rows := []tui.Row{heading("Artifacts")}
	for _, a := range items {
		rows = append(rows, tui.Row{Key: "artifact:" + a.ID, Text: danger.SanitizeInline(a.Name), Meta: byteCount(int64(a.Size)),
			Detail: func(ctx context.Context) (tui.Doc, error) {
				return fileDoc(ctx, danger.SanitizeInline(a.Name), a.MediaType, a.data), nil
			},
			Actions: []tui.Action{{Key: 's', Label: "save", Do: act(func(context.Context) (tui.Result, error) {
				path, err := writeExport(a.Name, a.data)
				return tui.Result{Notice: "written to " + path}, err
			})}}})
	}
	return rows
}

var (
	checkCommand = regexp.MustCompile(`\b(go test|pytest|npm test|node --test|cargo test|make test)\b`)
	checkFailed  = regexp.MustCompile(`(?m)^FAIL\b|^--- FAIL:|^not ok\b|^# fail [1-9]\d*\b|\b[1-9]\d* (?:failed|errors?)\b`)
	checkPassed  = regexp.MustCompile(`(?mi)^ok\s+\S+\s+(?:[\d.]+s\b|\(cached\))|\b[1-9]\d*\s+passed\b|^test result: ok\b`)
	tapPassed    = regexp.MustCompile(`(?m)^# pass [1-9]\d*$`)
	tapClean     = regexp.MustCompile(`(?m)^# fail 0$`)
)

// mentionsCheck saves most lines the cost of the expressions above.
func mentionsCheck(line string) bool {
	for _, word := range [...]string{"ok", "OK", "Ok", "pass", "PASS", "Pass", "fail", "FAIL", "Fail", "error"} {
		if strings.Contains(line, word) {
			return true
		}
	}
	return false
}

// checkState tells what a test command has shown: passed, failed or, if its
// output does not say, unverified. It is "" for other commands.
func checkState(r toolRecord, command, output string) string {
	if r.name != "shell" {
		return ""
	}
	isCheck := checkCommand.MatchString(command)
	passed, failed, points, clean := false, false, false, false
	for line := range strings.Lines(output) {
		if !mentionsCheck(line) {
			continue
		}
		passed = passed || checkPassed.MatchString(line)
		failed = failed || checkFailed.MatchString(line)
		points = points || tapPassed.MatchString(line)
		clean = clean || tapClean.MatchString(line)
	}
	passed = passed || points && clean
	switch {
	case !isCheck && !passed:
		return "" // some other command, which may mention a failure
	case r.outcome == "failed" || failed:
		return "failed"
	case r.outcome == "completed" && passed:
		return "passed"
	}
	return "unverified"
}

// evidenceRows lists the files that were edited and the last result of each
// check.
func evidenceRows(records []toolRecord) []tui.Row {
	var files, checks []string
	byFile, byCheck, state := map[string]toolRecord{}, map[string]toolRecord{}, map[string]string{}
	for _, r := range records {
		var args struct{ Path, File, Command string }
		_ = json.Unmarshal([]byte(r.args), &args)
		switch r.name {
		case "patch", "write_file":
			path := cmp.Or(args.Path, args.File)
			var result struct {
				Success *bool  `json:"success"`
				Error   string `json:"error"`
			}
			_ = json.Unmarshal([]byte(stripUntrustedEnvelopes(unframed(r.output))), &result)
			if path == "" || r.outcome != "completed" || result.Error != "" || result.Success != nil && !*result.Success {
				continue
			}
			if _, seen := byFile[path]; !seen {
				files = append(files, path)
			}
			byFile[path] = r
		case "shell":
			s := checkState(r, args.Command, plainText(stripUntrustedEnvelopes(unframed(r.output))))
			if s == "" {
				continue
			}
			if _, seen := byCheck[args.Command]; !seen {
				checks = append(checks, args.Command)
			}
			byCheck[args.Command], state[args.Command] = r, s
		}
	}
	var rows []tui.Row
	if len(files) > 0 {
		rows = append(rows, heading("Changed files"))
		for _, f := range files {
			row := byFile[f].row("file:", f)
			row.Mark, row.Tone = "±", tui.Strong
			rows = append(rows, row)
		}
	}
	if len(checks) > 0 {
		rows = append(rows, heading("Checks"))
		for _, c := range checks {
			row := byCheck[c].row("check:", c)
			row.Meta = state[c]
			switch state[c] {
			case "passed":
				row.Mark, row.Tone = "✓", tui.Good
			case "failed":
				row.Mark, row.Tone = "✗", tui.Bad
			default:
				row.Mark, row.Tone = "?", tui.Quiet
			}
			rows = append(rows, row)
		}
	}
	return rows
}

// ── Knowledge ───────────────────────────────────────────────────────────

func (b *tuiBackend) knowledgePage(env *tuiEnv) (tui.Page, error) {
	dir := expandHome("~/.odek/memory")
	view, err := readMemoryView(dir, env.resolved.Memory)
	if err != nil {
		return tui.Page{}, err
	}
	var page tui.Page
	targets := []string{"user", "env"}
	page.Actions = []tui.Action{
		{Key: 'a', Label: "add a fact", Fields: []tui.Field{
			{Name: "target", Label: "About", Value: "user", Options: targets},
			{Name: "text", Label: "Fact", Lines: true},
		}, Do: func(_ context.Context, v map[string]string) (tui.Result, error) {
			if strings.TrimSpace(v["text"]) == "" {
				return tui.Result{}, errors.New("write the fact first")
			}
			return changed("remembered"), addMemoryFact(dir, env.resolved.Memory, env.resolved.Guard, v["target"], v["text"])
		}},
		{Key: 'm', Label: "merge facts", Fields: []tui.Field{{Name: "target", Label: "About", Value: "user", Options: targets}},
			Do: func(_ context.Context, v map[string]string) (tui.Result, error) {
				return mergeFacts(dir, env.resolved, v["target"])
			}},
	}
	page.Rows = append(page.Rows, pendingRows(dir, view.Pending)...)
	page.Rows = append(page.Rows, factRows(dir, env.resolved.Memory, "user", "About you", view.User, view.UserCap)...)
	page.Rows = append(page.Rows, factRows(dir, env.resolved.Memory, "env", "About this computer", view.Env, view.EnvCap)...)
	page.Rows = append(page.Rows, skillRows(env)...)
	page.Empty = "odek remembers nothing yet. a adds a fact."
	return page, nil
}

func factRows(dir string, cfg memory.MemoryConfig, target, title string, list []string, limit int) []tui.Row {
	used := 0
	for _, f := range list {
		used += len(f)
	}
	rows := []tui.Row{heading(fmt.Sprintf("%s · %d%% full", title, used*100/max(limit, 1)))}
	for _, f := range list {
		rows = append(rows, tui.Row{Key: target + ":" + f, Mark: "·", Tone: tui.Quiet, Text: danger.SanitizeInline(f),
			Detail: tui.Doc{Title: title, Text: shownText(f)}.Detail,
			Actions: []tui.Action{{Key: 'd', Label: "forget", Confirm: "Forget this fact?", Do: act(func(context.Context) (tui.Result, error) {
				return changed("forgotten"), newServeMemoryManager(dir, cfg).RemoveFact(target, f)
			})}}})
	}
	return rows
}

// mergeFacts asks the model to merge what is alike. Nothing is stored before
// the operator has seen the result.
func mergeFacts(dir string, resolved config.ResolvedConfig, target string) (tui.Result, error) {
	mm, closeGuard, err := newConsolidator(dir, resolved)
	defer closeGuard()
	if err != nil {
		return tui.Result{}, err
	}
	p, err := mm.PreviewConsolidation(target)
	if err != nil {
		return tui.Result{}, err
	}
	var text strings.Builder
	list := func(title string, facts []string) {
		fmt.Fprintf(&text, "%s\n", title)
		for _, f := range facts {
			fmt.Fprintf(&text, "  · %s\n", strings.ReplaceAll(danger.EscapeTerminalText(f), "\n", "\n    "))
		}
	}
	list(countOf(len(p.After), "fact")+" afterwards", p.After)
	text.WriteByte('\n')
	list(countOf(len(p.Before), "fact")+" now", p.Before)
	return tui.Result{Ask: &tui.Approval{
		ID: "merge-" + target, Title: "Replace the facts?", Reason: "The model wrote this.", Command: text.String(), Where: "in memory", Keep: true,
		Do: func(context.Context) (tui.Result, error) {
			return changed("merged"), applyConsolidation(dir, resolved, target, p)
		},
	}}, nil
}

func pendingRows(dir string, list []pendingEpisodeView) []tui.Row {
	if len(list) == 0 {
		return nil
	}
	rows := []tui.Row{heading("Episodes that wait for your review")}
	for _, e := range list {
		row := tui.Row{Key: "episode:" + e.SessionID, Mark: "!", Tone: tui.Bad, Text: danger.SanitizeInline(e.Summary), Meta: ago(e.CreatedAt),
			Detail: tui.Doc{Title: "Episode", Text: facts("session", e.SessionID, "sources", danger.SanitizeInline(strings.Join(e.Provenance.Sources, ", "))) + "\n" + e.Summary}.Detail}
		if e.SummarySHA256 != "" {
			row.Actions = append(row.Actions, tui.Action{Key: 'r', Label: "review", Do: act(func(context.Context) (tui.Result, error) {
				return tui.Result{Ask: &tui.Approval{
					ID: "episode-" + e.SessionID, Title: "Remember this episode?", Command: e.Summary, Where: "in memory", Keep: true,
					Reason: "It came from untrusted sources. Later sessions will rely on it.",
					Do: func(context.Context) (tui.Result, error) {
						_, err := memory.NewEpisodeStore(dir, nil).PromoteIfHash(e.SessionID, e.SummarySHA256)
						return changed("remembered"), err
					},
				}}, nil
			})})
		}
		row.Actions = append(row.Actions, tui.Action{Key: 'd', Label: "discard", Confirm: "Discard this episode?", Do: act(func(context.Context) (tui.Result, error) {
			return changed("discarded"), memory.NewEpisodeStore(dir, nil).Discard(e.SessionID)
		})})
		rows = append(rows, row)
	}
	return rows
}

func skillRows(env *tuiEnv) []tui.Row {
	list := scanSkills(env.resolved.Skills)
	if len(list) == 0 {
		return nil
	}
	rows := []tui.Row{heading("Skills")}
	for _, s := range list {
		sum := summarizeSkill(s)
		row := tui.Row{Key: "skill:" + s.Source.Path, Mark: "·", Tone: tui.Quiet, Text: danger.SanitizeInline(s.Name)}
		if sum.UsageCount > 0 {
			row.Meta = "used " + countOf(sum.UsageCount, "time")
		}
		row.Detail = func(context.Context) (tui.Doc, error) {
			data, err := reviewSkill(s)
			if err != nil {
				return tui.Doc{}, err
			}
			return tui.Doc{Title: danger.SanitizeInline(s.Name), Text: danger.EscapeTerminalText(string(data))}, nil
		}
		if sum.NeedsReview {
			row.Mark, row.Tone, row.Meta = "!", tui.Bad, "needs review"
			row.Actions = []tui.Action{{Key: 'r', Label: "review", Do: act(func(context.Context) (tui.Result, error) { return reviewSkillSheet(s, sum) })}}
		}
		rows = append(rows, row)
	}
	return rows
}

// reviewSkillSheet asks whether the agent may use a skill. The answer is
// about exactly the bytes that are shown.
func reviewSkillSheet(s skills.Skill, sum skillSummary) (tui.Result, error) {
	data, err := reviewSkill(s)
	if err != nil {
		return tui.Result{}, err
	}
	reason := "The agent follows what it says."
	if sum.RequiresForce {
		reason = "It comes from an untrusted source, and the agent follows what it says."
	}
	hash := sha256Hex(string(data))
	return tui.Result{Ask: &tui.Approval{
		ID: "skill-" + hash, Title: "Use this skill?", Reason: reason, Command: danger.EscapeTerminalText(string(data)),
		Where: danger.SanitizeInline(s.Source.Path), Typed: sum.RequiresForce, Keep: true,
		Do: func(context.Context) (tui.Result, error) {
			return changed("in use from the next session on"), promoteSkillAt(expandHome("~/.odek/skills"), s.Name, s.Source.Path, hash, sum.RequiresForce)
		},
	}}, nil
}

// ── Schedules ───────────────────────────────────────────────────────────

func scheduleFields(j schedule.Job) []tui.Field {
	yesNo := []string{"yes", "no"}
	flag := func(b bool) string {
		if b {
			return "yes"
		}
		return "no"
	}
	chat := ""
	if j.Deliver.ChatID != 0 {
		chat = strconv.FormatInt(j.Deliver.ChatID, 10)
	}
	return []tui.Field{
		{Name: "name", Label: "Name", Value: j.Name},
		{Name: "cron", Label: "When", Value: j.Cron, Hint: "@daily, @hourly or minute hour day month weekday"},
		{Name: "timezone", Label: "Time zone", Value: j.Timezone, Hint: "UTC, or a name like Europe/Berlin"},
		{Name: "task", Label: "Task", Value: j.Task, Lines: true},
		{Name: "deliver", Label: "Result to", Value: cmp.Or(j.Deliver.Kind, schedule.DeliverLog), Options: []string{schedule.DeliverLog, schedule.DeliverStdout, schedule.DeliverTelegram}},
		{Name: "chat", Label: "Chat", Value: chat, Hint: "for telegram, else as configured"},
		{Name: "enabled", Label: "Enabled", Value: flag(j.Enabled), Options: yesNo},
		{Name: "catchup", Label: "Catch up", Value: flag(j.Catchup), Options: yesNo},
	}
}

func saveScheduleForm(store *schedule.Store, id string, v map[string]string) (tui.Result, error) {
	j := schedule.Job{Name: strings.TrimSpace(v["name"]), Cron: strings.TrimSpace(v["cron"]), Task: strings.TrimSpace(v["task"]),
		Timezone: strings.TrimSpace(v["timezone"]), Enabled: v["enabled"] == "yes", Catchup: v["catchup"] == "yes",
		Deliver: schedule.Delivery{Kind: v["deliver"]}}
	if j.Task == "" {
		return tui.Result{}, errors.New("write the task first")
	}
	if c := strings.TrimSpace(v["chat"]); c != "" {
		n, err := strconv.ParseInt(c, 10, 64)
		if err != nil {
			return tui.Result{}, errors.New("a chat is a number")
		}
		j.Deliver.ChatID = n
	}
	next, loc, err := previewSchedule(j.Cron, j.Timezone)
	if err != nil {
		return tui.Result{}, err
	}
	if _, err := saveSchedule(store, id, j); err != nil {
		return tui.Result{}, err
	}
	return changed("saved, next at " + next[0].In(loc).Format("Mon 2006-01-02 15:04 MST")), nil
}

func (b *tuiBackend) schedulesPage(env *tuiEnv) (tui.Page, error) {
	dir := filepath.Join(env.home, ".odek")
	store, err := schedule.NewStoreAt(dir)
	if err != nil {
		return tui.Page{}, err
	}
	jobs, err := store.List()
	if err != nil {
		return tui.Page{}, err
	}
	states, err := store.LoadState()
	if err != nil {
		return tui.Page{}, err
	}
	page := tui.Page{Empty: "Nothing is scheduled. a adds a task that runs on its own."}
	page.Actions = []tui.Action{{Key: 'a', Label: "add", Fields: scheduleFields(schedule.Job{Cron: "@daily", Enabled: true}),
		Do: func(_ context.Context, v map[string]string) (tui.Result, error) {
			return saveScheduleForm(store, "", v)
		}}}
	// Schedules are not run by this process, which is easy to miss.
	health := schedule.ReadHostHealth(dir, time.Now())
	host := tui.Row{Key: "host", Mark: "●", Tone: tui.Good, Text: "Scheduler", Meta: health.Status, Detail: tui.Doc{Title: "Scheduler",
		Text: "Tasks are run by `odek schedule daemon` or `odek telegram`, not by this window.\n\n" +
			facts("status", health.Status, "processes", strconv.Itoa(health.Hosts), "last sign", ago(health.LastHeartbeat))}.Detail}
	if health.Hosts == 0 {
		host.Mark, host.Tone = "!", tui.Bad
	}
	if len(jobs) > 0 {
		page.Rows = append(page.Rows, host, heading("Tasks"))
	}
	for _, j := range jobs {
		id, state := j.ID, states[j.ID]
		row := tui.Row{Key: id, Mark: "●", Tone: tui.Good, Text: cmp.Or(danger.SanitizeInline(j.Name), clipText(j.Task, 60)), Meta: danger.SanitizeInline(j.Cron)}
		toggle := "disable"
		if !j.Enabled {
			row.Mark, row.Tone, row.Meta, toggle = "·", tui.Quiet, "disabled", "enable"
		} else if state.LastStatus == schedule.StatusError {
			row.Mark, row.Tone = "✗", tui.Bad
		}
		next := ""
		if at := nextFire(j); !at.IsZero() {
			next = at.Format("Mon 2006-01-02 15:04 MST")
		}
		row.Detail = tui.Doc{Title: cmp.Or(danger.SanitizeInline(j.Name), "Task"), Text: facts("when", danger.SanitizeInline(j.Cron), "time zone", cmp.Or(j.Timezone, "UTC"),
			"next", next, "result to", j.Deliver.Kind, "last run", ago(state.LastRun), "status", state.LastStatus, "runs", strconv.Itoa(state.Runs),
			"error", danger.SanitizeInline(state.LastError)) + "\n" + shownText(j.Task) + "\n\n" + shownText(state.LastResult)}.Detail
		enabled := j.Enabled
		row.Actions = []tui.Action{
			{Key: ktui.KeyEnter, Label: "edit", Fields: scheduleFields(j), Do: func(_ context.Context, v map[string]string) (tui.Result, error) {
				return saveScheduleForm(store, id, v)
			}},
			{Key: 't', Label: toggle, Do: act(func(context.Context) (tui.Result, error) {
				return changed(toggle + "d"), store.SetEnabled(id, !enabled)
			})},
			{Key: 'd', Label: "delete", Confirm: "Delete this task?", Do: act(func(context.Context) (tui.Result, error) { return changed("deleted"), store.Remove(id) })},
		}
		page.Rows = append(page.Rows, row)
	}
	return page, nil
}

// ── System ──────────────────────────────────────────────────────────────

func (b *tuiBackend) systemPage(env *tuiEnv) (tui.Page, error) {
	page := tui.Page{Every: 3 * time.Second}
	page.Actions = []tui.Action{{Key: 'a', Label: "start a run", Fields: []tui.Field{{Name: "task", Label: "Task", Lines: true}},
		Do: func(_ context.Context, v map[string]string) (tui.Result, error) {
			_, err := startServeRun(env.resolved, env.system, env.store, env.resources, promptRequest{Content: v["task"]})
			return changed("started"), err
		}}}
	usage := usageView(env.resolved)
	page.Rows = append(page.Rows, heading("odek"),
		tui.Row{Key: "usage", Text: "Usage", Meta: "up " + shortDuration(time.Since(b.started)), Detail: dataDoc("Since odek was started", usage).Detail},
		tui.Row{Key: "config", Text: "Configuration", Detail: dataDoc("Configuration in effect", buildConfigView(env.resolved)).Detail},
		tui.Row{Key: "events", Text: "Events", Detail: func(context.Context) (tui.Doc, error) { return eventsDoc(), nil }},
		tui.Row{Key: "output", Text: "Messages of odek and its servers", Detail: func(context.Context) (tui.Doc, error) {
			return tui.Doc{Title: "Messages", Text: cmp.Or(shownText(b.output.String()), "None.")}, nil
		}},
		maintenanceRow(env))
	page.Rows = append(page.Rows, b.runRows(env)...)
	if servers := buildMCPServersView(env.resolved); len(servers) > 0 {
		page.Rows = append(page.Rows, heading("MCP servers"))
		for _, s := range servers {
			row := tui.Row{Key: "server:" + s.Name, Mark: "●", Tone: tui.Good, Text: danger.SanitizeInline(s.Name), Detail: dataDoc(s.Name, s).Detail}
			if !s.Enabled {
				row.Mark, row.Tone, row.Meta = "·", tui.Quiet, "disabled"
			}
			page.Rows = append(page.Rows, row)
		}
	}
	page.Rows = append(page.Rows, heading("Tools"))
	for _, t := range toolSummaries(env.resolved) {
		row := tui.Row{Key: "tool:" + t.Name, Mark: "✓", Tone: tui.Good, Text: t.Name}
		if !t.Enabled {
			row.Mark, row.Tone, row.Meta = "·", tui.Quiet, "off"
		}
		schema, _ := json.MarshalIndent(t.Schema, "", "  ")
		row.Detail = tui.Doc{Title: t.Name, Text: strings.TrimSpace(t.Reason+"\n\n"+t.Description) + "\n\n" + string(schema)}.Detail
		page.Rows = append(page.Rows, row)
	}
	return page, nil
}

func eventsDoc() tui.Doc {
	var text strings.Builder
	for _, e := range slices.Backward(serveEvents.snapshot(500, "", "")) {
		fmt.Fprintf(&text, "%s  %s %s\n", e.Timestamp.Local().Format("15:04:05"), strings.ReplaceAll(e.Type, "_", " "), e.Tool)
		for _, k := range slices.Sorted(maps.Keys(e.Data)) {
			// What is nothing or has parts of its own says little here.
			switch v := fmt.Sprint(e.Data[k]); {
			case v == "", v == "0", v == "false", strings.HasPrefix(v, "{"), strings.HasPrefix(v, "map["):
			default:
				fmt.Fprintf(&text, "            %s %s\n", strings.ReplaceAll(k, "_", " "), v)
			}
		}
	}
	return tui.Doc{Title: "Events, the latest first", Text: cmp.Or(danger.EscapeTerminalText(text.String()), "None.")}
}

func maintenanceRow(env *tuiEnv) tui.Row {
	c := env.resolved.Maintenance
	days := func(n int) string {
		if n == 0 {
			return "kept"
		}
		return "removed after " + countOf(n, "day")
	}
	return tui.Row{Key: "maintenance", Text: "Old records", Detail: tui.Doc{Title: "Old records", Text: facts(
		"sessions", days(c.SessionsMaxAgeDays), "audit", days(c.AuditMaxAgeDays), "plans", days(c.PlansMaxAgeDays)) +
		"\nc removes now what is older."}.Detail,
		Actions: []tui.Action{{Key: 'c', Label: "clean up", Word: "cleanup", Confirm: "Remove records that are too old?", Do: act(func(ctx context.Context) (tui.Result, error) {
			report, err := maintenance.Sweep(ctx, filepath.Join(env.home, ".odek"), maintenanceConfig(env.resolved))
			d := dataDoc("Removed", report)
			return tui.Result{Doc: &d, Reload: true}, err
		})}}}
}

func (b *tuiBackend) runRows(env *tuiEnv) []tui.Row {
	runs := listRunsWire(100)
	rows := []tui.Row{heading("Runs in the background")}
	if len(runs) == 0 {
		rows = append(rows, tui.Row{Key: "run:", Text: "none", Tone: tui.Quiet})
	}
	for _, r := range runs {
		str := func(k string) string { s, _ := r[k].(string); return s }
		id, status := str("id"), str("status")
		row := tui.Row{Key: "run:" + id, Mark: "●", Tone: tui.Good, Text: danger.SanitizeInline(str("task")), Meta: status,
			Detail: func(context.Context) (tui.Doc, error) {
				run := lookupRun(id)
				if run == nil {
					return tui.Doc{}, errors.New("the run is gone")
				}
				return runDoc(run.snapshot(true)), nil
			}}
		if pending, _ := r["pending_approvals"].([]map[string]any); len(pending) > 0 {
			row.Mark, row.Tone, row.Meta = "!", tui.Bad, "asks"
			row.Actions = append(row.Actions, tui.Action{Key: ktui.KeyEnter, Label: "decide", Do: act(func(context.Context) (tui.Result, error) { return b.runApproval(id) })})
		}
		if !runStatusTerminal(status) {
			row.Actions = append(row.Actions, tui.Action{Key: 'x', Label: "stop", Confirm: "Stop this run?", Do: act(func(context.Context) (tui.Result, error) {
				if run := lookupRun(id); run != nil {
					cancelRun(run)
				}
				return changed("stopping"), nil
			})})
		} else if status == "completed" {
			row.Mark = "✓"
		} else {
			row.Mark, row.Tone = "✗", tui.Bad
		}
		if sid := str("session_id"); sid != "" && runStatusTerminal(status) {
			row.Actions = append(row.Actions, tui.Action{Key: ktui.KeyEnter, Label: "open its session", Do: act(func(context.Context) (tui.Result, error) { return tui.Result{Open: sid}, nil })})
		}
		rows = append(rows, row)
	}
	return rows
}

func runDoc(r map[string]any) tui.Doc {
	str := func(k string) string { s, _ := r[k].(string); return s }
	started, _ := r["started_at"].(time.Time)
	text := facts("status", str("status"), "model", danger.SanitizeInline(str("model")), "started", started.Local().Format("15:04:05"),
		"tokens", tokenCount(frameNumber(r["input_tokens"]))+" in, "+tokenCount(frameNumber(r["output_tokens"]))+" out",
		"error", danger.SanitizeInline(str("error")), "id", str("id")) + "\n" + shownText(str("task")) + "\n"
	if s := str("result"); s != "" {
		text += "\n" + shownText(s) + "\n"
	}
	if events, _ := r["events"].([]map[string]any); len(events) > 0 {
		text += "\n"
		for _, e := range events {
			kind, _ := e["type"].(string)
			name, _ := e["name"].(string)
			data, _ := e["data"].(string)
			if kind == "tool_call" {
				line, _, _ := strings.Cut(toolArguments(name, data), "\n")
				text += "→ " + danger.SanitizeInline(name) + " " + line + "\n"
			}
		}
	}
	return tui.Doc{Title: "Run", Text: text}
}

// runApproval asks what the oldest pending approval of a run is about.
func (b *tuiBackend) runApproval(id string) (tui.Result, error) {
	run := lookupRun(id)
	if run == nil {
		return tui.Result{}, errors.New("the run is gone")
	}
	pending, _ := run.snapshot(false)["pending_approvals"].([]map[string]any)
	if len(pending) == 0 {
		return changed("already settled"), nil
	}
	q, ok := approvalRequestFromMap(pending[0])
	if !ok {
		return tui.Result{}, errApprovalGone
	}
	a := b.approval(*q, nil)
	a.Title, a.Keep, a.Timeout = "Allow this in a run?", true, 0
	a.Answer = func(action string) {
		// Answering does not wait for anything but the lock of the run.
		if _, err := answerRunApproval(run, q.ID, action); err != nil {
			b.put(tui.Notice{Text: err.Error(), Bad: true})
		}
	}
	return tui.Result{Ask: &a}, nil
}

// ── Settings ────────────────────────────────────────────────────────────

func (b *tuiBackend) settingsPage(env *tuiEnv) (tui.Page, error) {
	var page tui.Page
	where, tone := "on", tui.Good
	if !env.resolved.Sandbox {
		where, tone = "off", tui.Bad
	}
	page.Rows = append(page.Rows, heading("Workspace"),
		tui.Row{Key: "dir", Text: danger.SanitizeInline(env.workspace)},
		tui.Row{Key: "provider", Text: "Provider", Meta: cmp.Or(env.resolved.Provider, hostOf(env.resolved.BaseURL))},
		tui.Row{Key: "sandbox", Mark: "●", Tone: tone, Text: "Sandbox", Meta: where, Detail: dataDoc("Sandbox", sandboxPostureView(env.resolved)).Detail})
	page.Rows = append(page.Rows, heading("You trust in this session"))
	var classes []string
	if a := b.approver.Load(); a != nil {
		classes = a.TrustClasses()
	}
	if len(classes) == 0 {
		page.Rows = append(page.Rows, tui.Row{Key: "trust", Text: "nothing: each time you are asked", Tone: tui.Quiet})
	}
	for _, c := range classes {
		page.Rows = append(page.Rows, tui.Row{Key: "trust:" + c, Mark: "✓", Tone: tui.Good, Text: c, Meta: "always allowed",
			Actions: []tui.Action{{Key: 'x', Label: "revoke all", Do: act(func(context.Context) (tui.Result, error) {
				b.approver.Load().RevokeTrust()
				return changed("revoked"), nil
			})}}})
	}
	page.Rows = append(page.Rows, heading("What happens by default"))
	policy := permissionPolicy(env.resolved)
	for _, risk := range slices.Sorted(maps.Keys(policy)) {
		page.Rows = append(page.Rows, tui.Row{Key: "policy:" + risk, Text: risk, Meta: strings.Replace(policy[risk], "prompt", "ask", 1),
			Detail: tui.Doc{Title: risk, Text: riskMeaning[danger.RiskClass(risk)] + "\n\nThis is set in the configuration."}.Detail})
	}
	return page, nil
}

// ── Commands and files ──────────────────────────────────────────────────

// Command implements tui.Backend.
func (b *tuiBackend) Command(_ context.Context, name, arg string) (tui.Result, error) {
	env := b.env.Load()
	if env == nil {
		return tui.Result{}, errTUIStarting
	}
	if name == "export" {
		id := b.info.currentSessionID()
		if id == "" {
			return tui.Result{}, errors.New("there is no session to export yet")
		}
		return exportSession(env, id, arg)
	}
	return tui.Result{}, fmt.Errorf("unknown command %q", name)
}

func exportSession(env *tuiEnv, id, format string) (tui.Result, error) {
	sess, err := env.store.Load(id)
	if err != nil {
		return tui.Result{}, err
	}
	var data []byte
	switch format {
	case "", "md":
		format, data = "md", []byte(exportSessionMarkdown(sess))
	case "json":
		if data, err = json.MarshalIndent(exportSessionRecord(sess), "", "  "); err != nil {
			return tui.Result{}, err
		}
	default:
		return tui.Result{}, errors.New("the format is md or json")
	}
	path, err := writeExport("session-"+shortID(id)+"."+format, data)
	if err != nil {
		return tui.Result{}, err
	}
	return tui.Result{Notice: "written to " + path}, nil
}

// Write implements tui.Backend.
func (b *tuiBackend) Write(_ context.Context, name, text string) (string, error) {
	return writeExport(name+".txt", []byte(text))
}

// Models implements tui.Backend.
func (b *tuiBackend) Models(ctx context.Context) ([]tui.Choice, error) {
	env := b.env.Load()
	if env == nil {
		return nil, errTUIStarting
	}
	var out []tui.Choice
	for _, m := range availableModels(ctx, env.resolved.Model, env.models, env.resolved.Provider) {
		help := m.Description
		if m.MaxContext > 0 {
			help = strings.TrimSpace(tokenCount(float64(m.MaxContext)) + " context  " + help)
		}
		out = append(out, tui.Choice{Text: danger.SanitizeInline(m.ID), Help: danger.SanitizeInline(help)})
	}
	return out, nil
}

// Complete implements tui.Backend.
func (b *tuiBackend) Complete(ctx context.Context, query string) []tui.Choice {
	env := b.env.Load()
	if env == nil {
		return nil
	}
	var out []tui.Choice
	if !strings.HasPrefix(query, "sess:") {
		files, _ := resource.NewFileResolver(env.workspace).Match(ctx, query, 40)
		for _, r := range files {
			// Leave out a name that would not be what it looks like.
			if danger.SanitizeInline(r.ID) == r.ID {
				out = append(out, tui.Choice{Text: r.ID, Help: r.Detail})
			}
		}
	}
	if list, err := env.store.List(0); err == nil {
		query = strings.ToLower(strings.TrimPrefix(query, "sess:"))
		n := 0
		for i := range list {
			s := &list[i]
			ref, title := "sess:"+s.ID, shownTitle(s)
			if !strings.HasPrefix(ref, query) && !strings.Contains(s.ID, query) && !strings.Contains(strings.ToLower(title), query) {
				continue
			}
			if n++; n > 10 || ctx.Err() != nil {
				break
			}
			b.offer(env, s.ID)
			out = append(out, tui.Choice{Text: "@" + ref, Help: clipText(title, 60) + " · " + ago(s.UpdatedAt)})
		}
	}
	return out
}

// offer remembers the token of a session that completion lists, without
// which a prompt cannot refer to it.
func (b *tuiBackend) offer(env *tuiEnv, id string) {
	b.mu.Lock()
	known := b.refs[id] != ""
	b.mu.Unlock()
	if known {
		return
	}
	sess, err := env.store.Load(id)
	if err != nil {
		return
	}
	token := sess.AuthToken
	if token == "" {
		// Sessions of old versions have none yet.
		if token, _ = validateSessionToken(env.store, sess, ""); token == "" {
			return
		}
	}
	b.mu.Lock()
	b.refs[id] = token
	b.mu.Unlock()
}

func exportDir() (string, error) {
	home, err := os.UserHomeDir()
	if err != nil {
		return "", err
	}
	dir := filepath.Join(home, ".odek", "exports")
	return dir, os.MkdirAll(dir, 0o700)
}
