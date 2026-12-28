package tui

import (
	"cmp"
	"context"
	"regexp"
	"slices"
	"strings"

	ktui "github.com/BackendStack21/kTerminalUI"
)

// command is what can be typed after a slash, which is also what ctrl+p lists.
type command struct {
	name  string
	alias string // more names, separated by spaces
	help  string
	args  func(u *UI, arg string) []Choice // possible arguments
	free  bool                             // takes an argument of any kind
	now   func(u *UI) string               // which of args is in effect
	run   func(u *UI, arg string)
}

// ModelID and MaxModelID tell what the backend takes for the name of a model.
var ModelID = regexp.MustCompile(`^[A-Za-z0-9_.:/@-]+$`)

const MaxModelID = 128

var thinkingLevels = []Choice{{"default", "as configured"}, {"disabled", ""}, {"low", ""}, {"medium", ""}, {"high", ""}}

var commands []command

func init() {
	tab := func(name, alias, help string, t Tab, key string) command {
		return command{name: name, alias: alias, help: help, run: func(u *UI, _ string) { u.browser.show(u, t, key) }}
	}
	commands = []command{
		{name: "new", alias: "clear", help: "start a new session", run: func(u *UI, _ string) { u.openSession("") }},
		tab("sessions", "session", "continue, rename, pin, export or delete a session", Sessions, ""),
		{name: "stop", alias: "cancel", help: "stop the running turn", run: func(u *UI, _ string) { u.stop() }},
		{name: "retry", help: "edit the last prompt and send it again", run: func(u *UI, _ string) { u.retry() }},
		{name: "attach", help: "send a file along with the prompt", args: func(u *UI, arg string) []Choice { return u.paths(arg) }, run: func(u *UI, arg string) {
			if arg != "" {
				u.attach(arg)
			}
		}},
		{name: "paste", alias: "image clipboard", help: "send the image in the clipboard along, as ctrl+v does", run: func(u *UI, _ string) { u.grab(false) }},
		{name: "screenshot", alias: "capture", help: "select a part of the screen to send along", run: func(u *UI, _ string) { u.grab(true) }},
		{name: "model", help: "choose the model", args: func(u *UI, arg string) []Choice { return u.modelChoices(arg) }, now: func(u *UI) string { return cmp.Or(u.prefs.Model, "default") }, run: func(u *UI, arg string) {
			if arg == "" || arg == "default" {
				arg = ""
			}
			if arg != "" && (len(arg) > MaxModelID || !ModelID.MatchString(arg)) {
				u.warn("this cannot be the name of a model")
				return
			}
			u.prefs.Model = arg
			u.savePrefs("model: " + cmp.Or(arg, u.model))
		}},
		{name: "effort", alias: "thinking reasoning", help: "choose how much the model reasons", args: func(*UI, string) []Choice { return thinkingLevels }, now: func(u *UI) string { return cmp.Or(u.prefs.Thinking, "default") }, run: func(u *UI, arg string) {
			if !slices.ContainsFunc(thinkingLevels, func(c Choice) bool { return c.Text == arg }) {
				u.warn("effort is default, disabled, low, medium or high")
				return
			}
			if arg == "default" {
				arg = ""
			}
			u.prefs.Thinking = arg
			u.savePrefs("effort: " + cmp.Or(arg, u.thinking, "default"))
		}},
		{name: "limits", help: "tighten the budget of the next turns", run: func(u *UI, _ string) { u.browser.show(u, Settings, "limits") }},
		{name: "queue", help: "prompts that wait", run: func(u *UI, _ string) { u.browser.show(u, Now, "queue:") }},
		tab("now", "session-status outputs", "status, plan, jobs, agents and budget of this session", Now, ""),
		tab("plan", "", "the plan of the agent", Now, "plan"),
		tab("jobs", "", "background jobs", Now, "job:"),
		tab("agents", "", "sub-agents", Now, "agent:"),
		tab("results", "activity artifacts", "files, checks, artifacts and decisions", Results, ""),
		tab("memory", "", "facts and episodes that odek remembers", Knowledge, ""),
		tab("skills", "", "review skills", Knowledge, "skill:"),
		tab("schedules", "", "tasks that run on their own", Schedules, ""),
		tab("system", "manage ops", "tools, servers, runs, events, usage", System, ""),
		tab("tools", "", "what the agent can use", System, "tool:"),
		tab("runs", "", "runs in the background", System, "run:"),
		tab("events", "", "what happened in this process", System, "events"),
		tab("config", "", "the configuration in effect", System, "config"),
		tab("maintenance", "", "remove old records", System, "maintenance"),
		tab("stats", "usage", "tokens and time", System, "usage"),
		tab("settings", "preferences", "theme, notifications, permissions", Settings, ""),
		{name: "theme", help: "choose the colours", args: func(*UI, string) []Choice {
			var c []Choice
			for _, n := range themeNames() {
				c = append(c, Choice{Text: n})
			}
			return c
		}, now: func(u *UI) string { return u.theme.name }, run: func(u *UI, arg string) {
			if !slices.Contains(themeNames(), arg) {
				u.warn("themes: " + strings.Join(themeNames(), ", "))
				return
			}
			u.setTheme(arg)
		}},
		{name: "notify", help: "ring when a long turn ends or needs you", run: func(u *UI, _ string) {
			u.prefs.Notify = !u.prefs.Notify
			u.savePrefs("notifications " + onOff(u.prefs.Notify))
		}},
		{name: "copy", help: "send the last answer to the clipboard", run: func(u *UI, _ string) { u.copyLast() }},
		{name: "export", help: "write the session to a file", args: func(*UI, string) []Choice {
			return []Choice{{"md", "to read"}, {"json", "the raw record"}}
		}, run: func(u *UI, arg string) { u.command("export", arg) }},
		{name: "find", help: "search the transcript", free: true, run: func(u *UI, arg string) { u.startFind(arg) }},
		{name: "help", help: "keys and how things work", run: func(u *UI, _ string) { u.read(helpDoc()) }},
		{name: "quit", alias: "exit shutdown", help: "leave odek", run: func(u *UI, _ string) { u.askQuit() }},
	}
}

func onOff(b bool) string {
	if b {
		return "on"
	}
	return "off"
}

func findCommand(name string) *command {
	for i := range commands {
		if c := &commands[i]; c.name == name || slices.Contains(strings.Fields(c.alias), name) {
			return c
		}
	}
	return nil
}

func matchCommands(name string) []Choice {
	type hit struct {
		score int
		c     Choice
	}
	var hits []hit
	for i := range commands {
		c := &commands[i]
		best, ok := 0, false
		for _, n := range append([]string{c.name}, strings.Fields(c.alias)...) {
			if s, found := ktui.Fuzzy(name, n); found {
				if strings.HasPrefix(n, name) {
					s = 1000 // in the order of the list, which begins with what matters
				}
				if n == c.name {
					s += 100
				}
				best, ok = max(best, s), true
			}
		}
		if ok {
			hits = append(hits, hit{best, Choice{"/" + c.name, c.help}})
		}
	}
	if name != "" {
		slices.SortStableFunc(hits, func(a, b hit) int { return b.score - a.score })
	}
	out := make([]Choice, len(hits))
	for i, h := range hits {
		out[i] = h.c
	}
	return out
}

// openPalette lists the commands without losing the draft.
func (u *UI) openPalette() {
	c := &u.composer
	u.viewer, u.form, u.browser.open = nil, nil, false
	u.focus = onComposer
	if !u.palette {
		u.palette = true
		u.stash = saved{c.area.Text, c.files, c.resume}
	}
	c.files, c.resume = nil, nil
	c.set("/")
	c.complete(u)
}

func (u *UI) closePalette() {
	u.palette = false
	u.composer.restore(u.stash)
	u.stash = saved{}
}

func (c *composer) restore(s saved) {
	c.set(s.text)
	c.files, c.resume, c.query = s.files, s.resume, ""
}

// command lets the backend run a command.
func (u *UI) command(name, arg string) {
	u.perform(&Action{Label: name, Do: func(ctx context.Context, _ map[string]string) (Result, error) {
		return u.backend.Command(ctx, name, arg)
	}}, nil, nil)
}

func (u *UI) retry() {
	if u.lastPrompt.Text == "" {
		u.warn("there is no prompt to retry")
		return
	}
	u.compose(u.lastPrompt.Text, nil)
	u.composer.files = append(slices.Clone(u.composer.files), u.lastPrompt.Attachments...)
}

// compose puts text into the composer for the operator to send. A draft that
// is in the way goes to the history.
func (u *UI) compose(text string, resume *Recovery) {
	u.browser.open, u.viewer, u.focus = false, nil, onComposer
	if u.palette {
		u.closePalette()
	}
	if old := strings.TrimSpace(u.composer.area.Text); old != "" && old != text {
		u.remember(old)
		u.say("your draft is in the history, one key up")
	}
	u.composer.set(text)
	u.composer.resume = resume
}

func (u *UI) copyLast() {
	for i := len(u.transcript.items) - 1; i >= 0; i-- {
		if it := u.transcript.items[i]; it.kind == answer {
			u.copy(it.text())
			return
		}
	}
	u.warn("there is no answer to copy")
}

// paths lists files for a command, which take no @ and no sessions.
func (u *UI) paths(arg string) []Choice {
	if u.pathsFor != arg || u.pathList == nil {
		u.pathsFor = arg
		u.async(func(ctx context.Context) func() {
			found := u.backend.Complete(ctx, arg)
			return func() {
				if u.pathsFor != arg {
					return
				}
				u.pathList = []Choice{}
				for _, c := range found {
					if p, ok := strings.CutPrefix(c.Text, "@"); ok && !strings.HasPrefix(p, "sess:") {
						u.pathList = append(u.pathList, Choice{p, c.Help})
					}
				}
				if strings.HasPrefix(u.composer.area.Text, "/attach ") {
					u.composer.complete(u)
				}
			}
		})
	}
	return u.pathList
}

func (u *UI) modelChoices(arg string) []Choice {
	if u.models == nil {
		u.models = []Choice{{"default", "as configured"}}
		u.async(func(ctx context.Context) func() {
			found, err := u.backend.Models(ctx)
			return func() {
				if err != nil {
					u.models = nil
					u.fail(err)
					return
				}
				u.models = append(u.models, found...)
				if strings.HasPrefix(u.composer.area.Text, "/model ") {
					u.composer.complete(u)
				}
			}
		})
	}
	return u.models
}

const helpText = `Write what you want and press **enter**. While odek works you can go on writing: prompts wait in the queue.

## Anywhere

- **ctrl+c** copies selected text when nothing runs; otherwise stops the turn, clears the draft, then quits
- **ctrl+shift+c** copies the active text selection
- **ctrl+p** or **/** lists all commands
- **tab** goes to a question that waits, or between composer and transcript
- **esc** clears a selection, or goes back; never stops anything
- **pgup**, **pgdn** or the wheel scroll the transcript
- drag with the mouse to select text anywhere and copy it on release; double-click selects a word, triple-click selects a line

## Composer

- **ctrl+j** begins a new line
- **shift+arrows** or **ctrl+g** select text; **ctrl+c** or **ctrl+shift+c** copies it
- **@** completes files and sessions
- **up**, **down** go through earlier prompts
- **/attach** sends a file along; an image, PDF or sound can also be dropped on the terminal
- **ctrl+v** sends the image in the clipboard along, **/screenshot** takes one
- **ctrl+o** shows what is attached, **ctrl+r** takes the last one back

## Transcript

- **up**, **down** or **j**, **k** go from item to item, **[** and **]** from turn to turn
- **enter** opens a step, **o** shows all of an item on the whole screen
- **/** finds, **n** and **N** go on
- **y** copies the selection or the current item, **ctrl+s** saves to a file
- **g**, **G** go to the beginning and the end
- other letters go to the composer

## Browser

- **[** and **]** or **left**, **right** change the tab, **/** filters
- **o** shows the details on the whole screen, **y** copies them
- the line at the bottom shows what else there is

## Approvals

A question cannot be answered before all of it was on the screen and the keyboard was quiet for a moment, so that nothing you type for another reason counts. **tab** goes to it, **esc** leaves it for later. It counts as denied when its time is over.

Hold **shift** (**option** in some terminals) for the terminal's own selection, or start with --no-mouse.
`

func helpDoc() Doc { return Doc{Title: "Help", Text: helpText, Markdown: true} }
