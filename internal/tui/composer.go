package tui

import (
	"cmp"
	"context"
	"slices"
	"strconv"
	"strings"

	ktui "github.com/BackendStack21/kTerminalUI"
)

const (
	maxHistory = 200
	maxPrompt  = 1 << 20 // bytes, which is what the agent accepts
	popupRows  = 8
)

// composer is where prompts are written. What it completes is listed above it.
type composer struct {
	area   ktui.TextArea
	files  []Attachment
	coming int // files that are being read
	resume *Recovery

	back  int    // how far into the history, 0 is the draft
	draft string // the text before going there

	choices  []Choice
	list     ktui.List
	from     int    // where the word that is completed begins
	query    string // the @ query that choices are for or on their way
	hushed   string // the text for which the list was dismissed
	dragging bool   // mouse drag selection inside area
}

// draft is what was not sent yet in a session.
type saved struct {
	text   string
	files  []Attachment
	resume *Recovery
}

func (c *composer) set(text string) {
	c.area.Text, c.area.Pos = text, len(text)
	c.back, c.choices = 0, nil
}

func (c *composer) empty() bool { return c.area.Text == "" && len(c.files) == 0 }

func (c *composer) rows(u *UI, w int) int {
	most := 8
	if u.h < 20 {
		most = 3
	}
	return min(max(c.area.Lines(w-gutter), 1), most)
}

func (c *composer) height(u *UI, w int) int {
	n := c.rows(u, w)
	if len(c.files) > 0 {
		n++
	}
	return n
}

func (c *composer) draw(u *UI, v ktui.View, focus bool) {
	th := u.theme
	if len(c.files) > 0 {
		line, x := v.CutTop(1), gutter
		for _, f := range c.files {
			x = line.Print(x, 0, th.accent, "+ "+clip(oneLine(f.Name), 40)) + 1
			x = line.Print(x, 0, th.quiet, size(f.Size)) + 3
		}
		if hint := "ctrl+o look · ctrl+r remove"; line.W-x > len(hint) {
			line.PrintRight(0, th.quiet, hint)
		}
	}
	st := th.quiet
	if focus {
		st = th.accent
	}
	v.CutLeft(gutter).Print(0, 0, st, "›")
	c.area.Hint = "Message odek"
	switch {
	case !focus && u.focus == onTranscript:
		c.area.Hint = "tab to write"
	case u.busy:
		c.area.Hint = "Message odek · enter puts it in the queue"
	}
	c.area.Draw(v, focus)
}

// popup returns how many rows the list of completions takes.
func (c *composer) popup() int { return min(len(c.choices), popupRows) }

func (c *composer) drawPopup(u *UI, v ktui.View) {
	th := u.theme
	w := 0
	for _, ch := range c.choices {
		w = max(w, min(ktui.Width(ch.Text), v.W/2))
	}
	c.list.Sel = th.strong
	c.list.Draw(v, len(c.choices), func(v ktui.View, i int) {
		if i == c.list.Cursor {
			v.Print(0, 0, th.accent, "▎")
		}
		v.Sub(gutter, 0, w, 1).PrintFit(0, 0, th.text, c.choices[i].Text)
		v.PrintFit(gutter+w+2, 0, th.quiet, oneLine(c.choices[i].Help))
	})
}

// word returns the word before the cursor and where it begins.
func (c *composer) word() (string, int) {
	head := c.area.Text[:min(c.area.Pos, len(c.area.Text))]
	i := strings.LastIndexAny(head, " \t\n") + 1
	return head[i:], i
}

// complete looks up what the text before the cursor could become.
func (c *composer) complete(u *UI) {
	text := c.area.Text
	if text != c.hushed {
		c.hushed = "\x00"
	}
	word, from := c.word()
	set := func(choices []Choice) {
		c.choices, c.from = choices, from
		c.list.Cursor = 0
	}
	switch {
	case text == c.hushed:
		set(nil)
	case c.command():
		c.query = ""
		name, arg, spaced := strings.Cut(text[1:], " ")
		if !spaced {
			set(matchCommands(name))
			return
		}
		cmd := findCommand(name)
		if cmd == nil || cmd.args == nil {
			set(nil)
			return
		}
		from = len(text) - len(arg)
		var hits []Choice
		for _, ch := range cmd.args(u, arg) {
			if arg == "" || strings.Contains(lower(ch.Text), lower(arg)) {
				hits = append(hits, ch)
			}
		}
		set(hits)
		if arg == "" && cmd.now != nil {
			c.list.Cursor = max(slices.IndexFunc(hits, func(ch Choice) bool { return ch.Text == cmd.now(u) }), 0)
		}
	case strings.HasPrefix(word, "@") && len(word) < 500:
		if c.query == word {
			c.from = from
			return
		}
		c.query = word
		u.async(func(ctx context.Context) func() {
			choices := u.backend.Complete(ctx, word[1:])
			// What has a space in it cannot be referred to.
			choices = slices.DeleteFunc(choices, func(ch Choice) bool { return strings.ContainsAny(ch.Text, " \t") })
			return func() {
				if c.query == word && u.composer.area.Text != c.hushed {
					if now, at := c.word(); now == word {
						c.choices, c.from, c.list.Cursor = choices, at, 0
					}
				}
			}
		})
	default:
		c.query = ""
		set(nil)
	}
}

// command reports whether the draft is a command. A prompt of several lines is
// none, whatever it begins with.
func (c *composer) command() bool { return isCommand(c.area.Text) }

func isCommand(text string) bool {
	return strings.HasPrefix(text, "/") && !strings.Contains(text, "\n")
}

// typed returns what the chosen completion would replace: the last argument of
// a command, or the word up to the cursor.
func (c *composer) typed() string {
	if c.from < 0 || c.from > len(c.area.Text) {
		return ""
	}
	if c.command() {
		return c.area.Text[c.from:]
	}
	pos := min(max(c.area.Pos, c.from), len(c.area.Text))
	return c.area.Text[c.from:pos]
}

// accept puts the chosen completion in place. It reports whether that is a
// command that can run as it is.
func (c *composer) accept() bool {
	ch := c.choices[min(c.list.Cursor, len(c.choices)-1)]
	command := c.command()
	text := ch.Text
	c.choices, c.query = nil, ""
	from := min(max(c.from, 0), len(c.area.Text))
	pos := min(max(c.area.Pos, from), len(c.area.Text))
	if command && from == 0 {
		c.area.Text = text
		if strings.HasPrefix(text, "/") {
			if cmd := findCommand(text[1:]); cmd != nil && cmd.args == nil && !cmd.free {
				c.area.Pos = len(c.area.Text)
				return true
			}
		}
		c.area.Text += " "
		c.area.Pos = len(c.area.Text)
		return false
	}
	if command {
		c.area.Text = c.area.Text[:from] + text
		c.area.Pos = len(c.area.Text)
		return true
	}
	rest := c.area.Text[pos:]
	if !strings.HasPrefix(rest, " ") {
		text += " "
	}
	c.area.Text = c.area.Text[:from] + text + rest
	c.area.Pos = from + len(text)
	return false
}

func (c *composer) handle(u *UI, ev ktui.Event) {
	if len(c.choices) > 0 && ev.Kind == ktui.EventKey {
		switch ev.Key {
		case ktui.KeyUp, ktui.KeyDown:
			c.list.Handle(ev)
			return
		case ktui.KeyEsc:
			c.choices, c.query, c.hushed = nil, "", c.area.Text
			if u.palette {
				u.closePalette()
			}
			return
		case ktui.KeyTab, ktui.KeyEnter:
			// What was typed in full already needs no completion.
			ch := c.choices[min(c.list.Cursor, len(c.choices)-1)]
			whole := c.typed() == ch.Text
			if ev.Key == ktui.KeyEnter && whole {
				if c.from > 0 || !strings.HasPrefix(ch.Text, "/") {
					break
				}
				if cmd := findCommand(ch.Text[1:]); cmd == nil || cmd.args == nil {
					break
				}
			}
			run := c.accept()
			if run && ev.Key == ktui.KeyEnter {
				u.submit()
				return
			}
			c.complete(u)
			return
		}
	}
	if ev.Kind == ktui.EventPaste && !u.palette {
		// Some terminals paste nothing if there is only an image.
		if ev.Text == "" {
			u.grab(false)
			return
		}
		if paths := dropped(ev.Text); paths != nil {
			u.attachDropped(paths)
			return
		}
	}
	switch ev.Key {
	case ktui.KeyEsc:
		if u.palette {
			u.closePalette()
			return
		}
		if c.area.Selected() != "" {
			c.area.Select(c.area.Pos, c.area.Pos)
		}
		return
	case ktui.Ctrl | 'v':
		u.grab(false)
		return
	case ktui.Ctrl | 'o':
		if n := len(c.files); n > 0 && c.files[n-1].Detail != nil {
			u.readDetail(c.files[n-1].Detail)
		}
		return
	case ktui.KeyEnter:
		u.submit()
		return
	case ktui.Ctrl | 'j', ktui.Alt | ktui.KeyEnter, ktui.Shift | ktui.KeyEnter:
		ev = ktui.Event{Kind: ktui.EventKey, Key: ktui.KeyEnter}
	case ktui.Ctrl | 'r':
		if n := len(c.files); n > 0 {
			c.files = c.files[:n-1]
			return
		}
	case ktui.KeyUp:
		if line, _ := c.area.Cursor(); line == 0 || c.back > 0 {
			if c.recall(u, 1) {
				return
			}
		}
	case ktui.KeyDown:
		if c.back > 0 && c.recall(u, -1) {
			return
		}
	case ktui.KeyPgUp:
		u.transcript.scroll(u, 2-u.transcript.h)
		return
	case ktui.KeyPgDn:
		u.transcript.scroll(u, u.transcript.h-2)
		return
	case '?':
		if c.empty() {
			u.read(helpDoc())
			return
		}
	}
	before := c.area.Text
	c.area.Handle(ev)
	if c.area.Text != before && c.back > 0 {
		c.back = 0 // this is the draft now, and the one before is not lost
		u.remember(strings.TrimSpace(c.draft))
	}
	if u.palette && !strings.HasPrefix(c.area.Text, "/") {
		u.closePalette()
		return
	}
	c.complete(u)
}

// click chooses from the list of completions. It returns false if ev is not
// about that.
func (c *composer) click(u *UI, ev ktui.Event) bool {
	if len(c.choices) == 0 || !c.list.Handle(ev) {
		return false
	}
	c.handle(u, ktui.Event{Kind: ktui.EventKey, Key: ktui.KeyEnter})
	return true
}

// recall goes through the prompts of the past. The draft waits at the end.
func (c *composer) recall(u *UI, d int) bool {
	h := u.prefs.History
	at := c.back + d
	if at < 0 || at > len(h) {
		return at > len(h) && c.back > 0
	}
	if c.back == 0 {
		c.draft = c.area.Text
	}
	text := c.draft
	if at > 0 {
		text = h[len(h)-at]
	}
	c.set(text)
	c.back = at
	if d > 0 {
		c.area.Pos = 0 // so that the next one is one key away
	}
	return true
}

// submit sends what is in the composer, runs it if it is a command, or puts
// it into the queue.
func (u *UI) submit() {
	c := &u.composer
	text := strings.TrimSpace(c.area.Text)
	palette := u.palette // the draft is back already then
	if palette {
		u.closePalette()
		if text == "/" {
			return
		}
	}
	if isCommand(text) {
		name, arg, _ := strings.Cut(text[1:], " ")
		if cmd := findCommand(name); cmd != nil {
			if !palette {
				c.set("")
			}
			cmd.run(u, strings.TrimSpace(arg))
			return
		}
		if !strings.ContainsAny(name, "/.") {
			u.warn("there is no command /" + clip(name, 40))
			return
		}
	}
	if c.coming > 0 {
		u.warn("a file is still being read")
		return
	}
	if text == "" && len(c.files) == 0 {
		if u.last != nil && len(u.transcript.items) == 0 {
			u.openSession(u.last.ID)
		}
		return
	}
	if len(text) > maxPrompt {
		u.warn("the prompt is longer than 1 MiB")
		return
	}
	p := Prompt{Text: text, Attachments: c.files, Recovery: c.resume,
		Model: u.prefs.Model, Thinking: u.prefs.Thinking, Limits: u.prefs.Limits}
	c.files, c.resume = nil, nil
	c.set("")
	u.remember(text)
	u.transcript.end()
	u.prompts++
	p.id = u.prompts
	u.queue = append(u.queue, p)
	u.pump()
}

// remember adds text to the history.
func (u *UI) remember(text string) {
	h := u.prefs.History
	if text == "" || len(h) > 0 && h[len(h)-1] == text {
		return
	}
	h = append(h, text)
	u.prefs.History = append([]string(nil), h[max(0, len(h)-maxHistory):]...)
	u.backend.Save(u.prefs)
}

// hold keeps the prompts that wait now from being sent, or lets them go.
// Those that are written later are not concerned.
func (u *UI) hold(on bool) {
	for i := range u.queue {
		u.queue[i].held = on
	}
}

func (u *UI) held() int {
	n := 0
	for _, p := range u.queue {
		if p.held {
			n++
		}
	}
	return n
}

// pump starts the next prompt of the queue if nothing is in the way.
func (u *UI) pump() {
	if !u.ready || u.busy || u.opening || u.restoring {
		return
	}
	next := slices.IndexFunc(u.queue, func(p Prompt) bool { return !p.held })
	if next < 0 {
		return
	}
	p := u.queue[next]
	u.queue = slices.Delete(slices.Clone(u.queue), next, next+1)
	text := p.Text
	for _, f := range p.Attachments {
		text = strings.TrimSpace("+ " + f.Name + "\n" + text)
	}
	u.transcript.settle()
	u.transcript.add(prompt).src.WriteString(text)
	u.lastPrompt = p
	u.busy, u.stopping, u.began, u.activity = true, false, u.now(), ""
	u.backend.Prompt(p)
}

func (u *UI) attach(path string) {
	u.receive(func(ctx context.Context) (Attachment, error) { return u.backend.Attach(ctx, path) }, nil)
}

// attachDropped attaches files one after the other, so that they stay in order.
// Of those that cannot be read the name is inserted, like that of any other.
func (u *UI) attachDropped(paths []string) {
	if len(paths) == 0 {
		return
	}
	u.receive(func(ctx context.Context) (Attachment, error) { return u.backend.Attach(ctx, paths[0]) }, func(ok bool) {
		if !ok {
			u.composer.area.Handle(ktui.Event{Kind: ktui.EventPaste, Text: paths[0] + " "})
		}
		u.attachDropped(paths[1:])
	})
}

// grab attaches the image in the clipboard, or a screenshot.
func (u *UI) grab(screen bool) {
	if screen {
		u.say("select what to send")
	}
	u.receive(func(ctx context.Context) (Attachment, error) { return u.backend.Grab(ctx, screen) }, nil)
}

// receive attaches a file once it was read. Then, if set, is called next and
// told whether that went well.
func (u *UI) receive(read func(context.Context) (Attachment, error), then func(ok bool)) {
	u.composer.coming++
	draft := u.draft
	u.async(func(ctx context.Context) func() {
		a, err := safely(func() (Attachment, error) { return read(ctx) })
		return func() {
			u.composer.coming--
			if draft != u.draft {
				u.warn(cmp.Or(a.Name, "the file") + " was meant for the other session: attach it again")
				return
			}
			if then != nil {
				defer func() { then(err == nil) }()
			}
			if err != nil {
				u.fail(err)
				return
			}
			files := &u.composer.files
			if u.palette {
				files = &u.stash.files // where the draft is
			}
			total := a.Size
			for _, f := range *files {
				total += f.Size
			}
			if total > 10<<20 {
				u.warn("attachments are limited to 10 MiB in total")
				return
			}
			*files = append(*files, a)
			if u.palette {
				u.say("attached " + a.Name) // the draft that shows it is out of sight
			}
		}
	})
}

func size(n int) string {
	switch {
	case n < 1<<10:
		return strconv.Itoa(n) + " B"
	case n < 1<<20:
		return strconv.FormatFloat(float64(n)/(1<<10), 'f', 1, 64) + " KB"
	}
	return strconv.FormatFloat(float64(n)/(1<<20), 'f', 1, 64) + " MB"
}
