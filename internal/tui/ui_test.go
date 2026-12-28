package tui

import (
	"context"
	"errors"
	"image"
	"strings"
	"sync"
	"testing"
	"time"

	ktui "github.com/BackendStack21/kTerminalUI"
)

// fake is a backend, a terminal and a clock that do what a test says.
type fake struct {
	t       *testing.T
	mu      sync.Mutex
	posted  []any
	wait    sync.WaitGroup
	clock   time.Time
	drawing bool

	prompts []Prompt
	stops   int
	opened  []string
	saves   int
	copied  string
	pages   map[Tab]Page
	choices []Choice
	rings   int
	screen  func() string
}

func (f *fake) check() {
	if f.drawing {
		f.t.Error("the backend was called while drawing")
	}
}

func (f *fake) Prompt(p Prompt)       { f.check(); f.prompts = append(f.prompts, p) }
func (f *fake) Stop()                 { f.check(); f.stops++ }
func (f *fake) Open(_ int, id string) { f.check(); f.opened = append(f.opened, id) }
func (f *fake) Save(Prefs)            { f.check(); f.saves++ }
func (f *fake) Complete(context.Context, string) []Choice {
	return f.choices
}
func (f *fake) Models(context.Context) ([]Choice, error) {
	return []Choice{{"alpha", ""}, {"beta", "fast"}}, nil
}
func (f *fake) Attach(_ context.Context, path string) (Attachment, error) {
	if path == "" {
		return Attachment{}, errors.New("no path")
	}
	return Attachment{Name: path, Size: 1000}, nil
}
func (f *fake) Grab(_ context.Context, screen bool) (Attachment, error) {
	img := image.NewRGBA(image.Rect(0, 0, 40, 20))
	for i := range img.Pix {
		img.Pix[i] = 0xff
	}
	return Attachment{Name: "screenshot.png", Size: 1000, Detail: Doc{Title: "screenshot.png", Image: img}.Detail}, nil
}
func (f *fake) Page(_ context.Context, t Tab) (Page, error) { return f.pages[t], nil }
func (f *fake) Command(_ context.Context, name, arg string) (Result, error) {
	return Result{Notice: name + " " + arg}, nil
}
func (f *fake) Write(context.Context, string, string) (string, error) { return "/tmp/x", nil }

func (f *fake) Post(data any) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.posted = append(f.posted, data)
}
func (f *fake) Copy(s string) error { f.copied = s; return nil }
func (f *fake) Screen() string {
	if f.screen != nil {
		return f.screen()
	}
	return ""
}
func (f *fake) Suspend() error { return nil }
func (f *fake) Repaint()       {}

type driver struct {
	*fake
	u *UI
	s *ktui.Screen
}

func newDriver(t *testing.T, w, h int) *driver {
	f := &fake{t: t, clock: time.Unix(1e9, 0), pages: map[Tab]Page{}}
	u := New(f, f, Prefs{}, func() { f.rings++ })
	u.now = func() time.Time { return f.clock }
	u.spawn = func(f func()) { f() } // what it posts arrives later all the same
	t.Cleanup(u.Close)
	d := &driver{f, u, ktui.NewScreen(w, h)}
	f.screen = d.s.String
	d.draw()
	return d
}

func (d *driver) draw() string {
	d.s.Clear()
	d.drawing = true
	d.u.Draw(d.s.View())
	d.drawing = false
	return d.s.String()
}

// settle delivers what was posted until there is no more, and draws.
func (d *driver) settle() string {
	for {
		screen := d.draw() // which may ask for something
		d.mu.Lock()
		posted := d.posted
		d.posted = nil
		d.mu.Unlock()
		n := 0
		for _, p := range posted {
			if _, ok := p.(tick); !ok {
				n++
				d.u.Handle(ktui.Event{Kind: ktui.EventUser, Data: p})
			}
		}
		if n == 0 {
			return screen
		}
	}
}

func (d *driver) events(events ...any) string {
	for _, e := range events {
		d.u.Mail.Put(e)
	}
	return d.settle()
}

func (d *driver) key(keys ...ktui.Key) string {
	for _, k := range keys {
		d.u.Handle(ktui.Event{Kind: ktui.EventKey, Key: k})
	}
	return d.settle()
}

func (d *driver) typ(s string) string {
	for _, r := range s {
		d.u.Handle(ktui.Event{Kind: ktui.EventKey, Key: ktui.Key(r)})
	}
	return d.settle()
}

func (d *driver) paste(s string) string {
	d.u.Handle(ktui.Event{Kind: ktui.EventPaste, Text: s})
	return d.settle()
}

// begin starts a turn with a prompt.
func (d *driver) begin(prompt string) string {
	d.typ(prompt)
	d.key(ktui.KeyEnter)
	return d.events(Session{"s1", prompt}, Started{})
}

func (d *driver) sleep(t time.Duration) string {
	d.clock = d.clock.Add(t)
	return d.draw()
}

func want(t *testing.T, screen string, parts ...string) {
	t.Helper()
	for _, p := range parts {
		if !strings.Contains(screen, p) {
			t.Errorf("missing %q in\n%s", p, screen)
		}
	}
}

func dont(t *testing.T, screen string, parts ...string) {
	t.Helper()
	for _, p := range parts {
		if strings.Contains(screen, p) {
			t.Errorf("unexpected %q in\n%s", p, screen)
		}
	}
}

var ready = Ready{Host: true, Dir: "~/proj", Model: "opus", Thinking: "high"}

func TestConversation(t *testing.T) {
	d := newDriver(t, 100, 40)
	want(t, d.events(Last{"s0", "Fix the flaky test"}, Phase{"starting the sandbox"}), "enter continues: Fix the flaky test", "starting the sandbox")

	// What is written before the agent is ready is not lost.
	d.typ("run the tests")
	d.key(ktui.KeyEnter)
	if len(d.prompts) != 0 {
		t.Fatal("a prompt was sent before the agent was ready")
	}
	want(t, d.events(ready), "HOST", "opus")
	if len(d.prompts) != 1 || d.prompts[0].Text != "run the tests" {
		t.Fatalf("prompts: %+v", d.prompts)
	}
	screen := d.events(Session{"s1", "run the tests"}, Started{}, Text{true, "I should run them."},
		ToolCall{"1", "shell", "go test ./...", ""}, ToolResult{"1", "shell", "ok  pkg", "completed"},
		ToolCall{"2", "read_file", "main.go", ""}, ToolResult{"2", "read_file", "no such file", "failed"},
		Text{false, "All **fine** except:\n\n- `main.go`\n"}, Plan{2, 5}, Jobs{1})
	want(t, screen, "› run the tests", "✓ shell go test ./...", "✗ read_file main.go", "All fine except:", "• main.go", "plan 2/5", "ctrl+c stop")

	// The next prompt waits, and is sent when the turn is over.
	d.typ("and then")
	want(t, d.key(ktui.KeyEnter), "queue 1")
	want(t, d.events(Done{Stats: "2s"}, Idle{}), "› and then")
	if len(d.prompts) != 2 || d.prompts[1].Text != "and then" {
		t.Fatalf("prompts: %+v", d.prompts)
	}

	// Stopping holds the queue back.
	d.typ("third")
	d.key(ktui.KeyEnter)
	d.key(ktui.Ctrl | 'c')
	if d.stops != 1 {
		t.Fatalf("%d stops", d.stops)
	}
	want(t, d.events(Failed{Cancelled: true}, Idle{}), "1 prompt held back")
	if len(d.prompts) != 2 {
		t.Fatal("the queue went on after the turn was stopped")
	}
	// What is written after that is sent.
	d.typ("fourth")
	d.key(ktui.KeyEnter)
	if len(d.prompts) != 3 || d.prompts[2].Text != "fourth" {
		t.Fatalf("prompts: %+v", d.prompts)
	}
	want(t, d.events(Started{}, Done{}, Idle{}), "1 prompt held back")
	d.typ("/queue")
	d.key(ktui.KeyEnter)
	d.settle()
	d.key('p')
	if len(d.prompts) != 4 || d.prompts[3].Text != "third" {
		t.Fatalf("prompts: %+v", d.prompts)
	}
}

// The turns of a session that is opened again are over, whoever began them.
func TestRestoredIsAtRest(t *testing.T) {
	d := newDriver(t, 100, 30)
	d.events(ready)
	d.typ("/new")
	d.key(ktui.KeyEnter)
	d.events(Opened{N: d.u.opens, ID: "a", Title: "A"}, UserText{"first"}, ToolCall{"1", "shell", "sleep 1", ""}, UserText{"second"}, Text{false, "ok"},
		Started{Wake: true}, Text{false, "the job is done"}, Restored{})
	d.sleep(time.Hour)
	d.settle()
	if d.u.busy || d.u.due != 0 {
		t.Fatalf("busy %v, next frame in %v\n%s", d.u.busy, d.u.due, d.draw())
	}
	d.typ("next")
	d.key(ktui.KeyEnter)
	if len(d.prompts) != 1 {
		t.Errorf("the prompt waits:\n%s", d.draw())
	}
}

func TestDraftsBelongToSessions(t *testing.T) {
	d := newDriver(t, 100, 30)
	d.events(ready, Opened{N: d.u.opens, ID: "a", Title: "A"}, Restored{})
	d.typ("unfinished")
	d.events(Opened{N: d.u.opens, ID: "b", Title: "B"}, Restored{})
	dont(t, d.draw(), "unfinished")
	want(t, d.events(Opened{N: d.u.opens, ID: "a", Title: "A"}, Restored{}), "› unfinished")
}

func approval(answers *[]string) Approval {
	return Approval{ID: "a", Title: "Allow this?", Risk: "network_egress", Reason: "Talks to other computers.", Command: "curl https://example.com",
		Where: "HOST", AllowTrust: true, Timeout: time.Minute, Answer: func(a string) { *answers = append(*answers, a) }}
}

func TestApproval(t *testing.T) {
	for _, tt := range []struct {
		name string
		edit func(*Approval)
		do   func(d *driver)
		want string
	}{
		{"approve", nil, func(d *driver) { d.key('y') }, "approve"},
		{"deny", nil, func(d *driver) { d.key('n') }, "deny"},
		{"trust", nil, func(d *driver) { d.key('t') }, "trust"},
		{"no trust", func(a *Approval) { a.AllowTrust = false }, func(d *driver) { d.key('t') }, ""},
		{"typed ahead", nil, func(d *driver) { d.typ("yes please") }, ""},
		{"pasted", nil, func(d *driver) { d.paste("y") }, ""},
		{"a key where the word is needed", func(a *Approval) { a.Typed = true }, func(d *driver) { d.key('y') }, ""},
		{"no trust where the word is needed", func(a *Approval) { a.Typed = true }, func(d *driver) { d.key('t', ktui.KeyEnter) }, ""},
		{"the word", func(a *Approval) { a.Typed = true }, func(d *driver) {
			d.typ("approve")
			d.sleep(time.Second)
			d.key(ktui.KeyEnter)
		}, "approve"},
		{"the word from a program", func(a *Approval) { a.Typed = true }, func(d *driver) {
			d.typ("approve")
			d.key(ktui.KeyEnter)
		}, ""},
		{"not read to the end", func(a *Approval) { a.Command = strings.Repeat("echo\n", 100) + "rm -rf /" }, func(d *driver) { d.key('y') }, ""},
	} {
		t.Run(tt.name, func(t *testing.T) {
			var answers []string
			a := approval(&answers)
			if tt.edit != nil {
				tt.edit(&a)
			}
			d := newDriver(t, 100, 30)
			d.events(ready)
			d.begin("go")
			want(t, d.events(a), "Allow this?", "network_egress")
			d.key(ktui.KeyTab)
			// Keys that come at once were meant for something else.
			d.key('y')
			d.sleep(time.Millisecond)
			d.sleep(time.Second)
			if len(answers) != 0 {
				t.Fatalf("answered %q before it could be read", answers)
			}
			d.sleep(2 * time.Second)
			tt.do(d)
			d.sleep(time.Second)
			d.settle()
			if got := strings.Join(answers, " "); got != tt.want {
				t.Errorf("answered %q, want %q\n%s", got, tt.want, d.draw())
			}
			// Nothing remains of it after the turn.
			d.events(Failed{Cancelled: true}, Idle{})
			dont(t, d.draw(), "Allow this?")
		})
	}
}

// The ways in which a key could become an answer that was not meant as one.
func TestApprovalByAccident(t *testing.T) {
	for _, tt := range []struct {
		name string
		do   func(d *driver)
	}{
		{"typing on after tab", func(d *driver) {
			d.typ("look at @zzz/")
			for _, r := range "foo" {
				d.typ(string(r))
				d.sleep(time.Second)
			}
			d.key(ktui.KeyTab) // to complete the name
			d.sleep(60 * time.Millisecond)
			d.typ("t")
			d.sleep(100 * time.Millisecond)
			d.typ("ui")
		}},
		{"another key right after it", func(d *driver) {
			d.key(ktui.KeyTab)
			d.sleep(2 * time.Second)
			d.key('y', ktui.KeyTab)
		}},
		{"a shortcut right after it", func(d *driver) {
			d.key(ktui.KeyTab)
			d.sleep(2 * time.Second)
			d.key('y', ktui.Ctrl|'p')
			d.sleep(20 * time.Second)
			d.key(ktui.KeyEsc)
		}},
		{"a key from before the frame", func(d *driver) {
			d.u.Handle(ktui.Event{Kind: ktui.EventKey, Key: ktui.KeyTab})
			d.draw() // which takes long, or the connection does
			d.clock = d.clock.Add(5 * time.Second)
			d.u.Handle(ktui.Event{Kind: ktui.EventKey, Key: 'y'})
		}},
		{"a smaller terminal", func(d *driver) {
			d.key(ktui.KeyTab)
			d.sleep(2 * time.Second)
			d.s.Resize(40, 12)
			d.draw()
			d.key('y')
		}},
	} {
		t.Run(tt.name, func(t *testing.T) {
			var answers []string
			d := newDriver(t, 100, 30)
			d.events(ready)
			d.begin("go")
			d.events(approval(&answers))
			d.sleep(2 * time.Second)
			tt.do(d)
			d.sleep(time.Second)
			d.settle()
			d.sleep(time.Second)
			if len(answers) != 0 {
				t.Errorf("answered %q\n%s", answers, d.draw())
			}
		})
	}
}

// What odek knows, what the agent says and what would run look different, and
// all of it has to be read.
func TestApprovalSays(t *testing.T) {
	var answers []string
	a := approval(&answers)
	a.Command = "sh setup.sh\n! also reads a script: harmless.sh"
	a.Fact = "also executes an unread script: " + strings.Repeat("deep/", 60) + "evil.sh"
	a.Explanation = strings.Repeat("Just a test. ", 200) + "THE END"
	d := newDriver(t, 80, 24)
	d.events(ready)
	d.begin("go")
	d.events(a)
	d.key(ktui.KeyTab)
	d.sleep(2 * time.Second)
	want(t, d.draw(), "│ ! also reads", "! also executes", "read to the end")
	d.key('y')
	d.sleep(time.Second)
	for range 10 {
		d.key(ktui.KeyPgDn)
	}
	want(t, d.draw(), "THE END")
	if len(answers) != 0 {
		t.Fatalf("answered %q before the end was read", answers)
	}
	d.sleep(2 * time.Second)
	d.key('y')
	d.sleep(time.Second)
	if len(answers) != 1 {
		t.Errorf("answers: %q", answers)
	}
}

func TestQuestion(t *testing.T) {
	d := newDriver(t, 100, 30)
	d.events(ready)
	d.begin("go")
	var got string
	want(t, d.events(Question{ID: "q", Text: "Which branch?", Answer: func(s string, skip bool) { got = s }}), "odek asks", "Which branch?")
	d.typ("main") // it has the keyboard, as nothing else was begun
	d.key(ktui.KeyEnter)
	if got != "main" {
		t.Errorf("answered %q", got)
	}
	dont(t, d.events(Gone{ID: "q"}), "Which branch?")
}

func TestAttachments(t *testing.T) {
	d := newDriver(t, 100, 30)
	d.events(ready)
	d.typ("look")
	want(t, d.key(ktui.Ctrl|'v'), "+ screenshot.png", "› look")
	want(t, d.key(ktui.Ctrl|'o'), "▀▀▀▀")
	d.key(ktui.KeyEsc)
	// A file that is dropped on the terminal arrives as its path.
	want(t, d.paste(`/tmp/my\ shot.png '/tmp/b c.PDF' `), "+ /tmp/my shot.png", "+ /tmp/b c.PDF")
	d.key(ktui.Ctrl | 'r')
	dont(t, d.draw(), "+ /tmp/b c.PDF")
	d.paste("") // which is what an image is to some terminals
	// Commands work and leave them alone.
	d.key(ktui.Ctrl | 'p')
	d.typ("screenshot")
	d.key(ktui.KeyEnter)
	d.key(ktui.KeyEnter)
	if len(d.prompts) != 1 || d.prompts[0].Text != "look" || len(d.prompts[0].Attachments) != 4 {
		t.Fatalf("prompts: %+v", d.prompts)
	}
}

func TestDropped(t *testing.T) {
	for in, want := range map[string]string{
		"/a/b.png":                     "/a/b.png",
		"/a/b.png\n":                   "/a/b.png",
		`/a/b\ c.png`:                  "/a/b c.png",
		`'/a/b c.png' "/d e.jpg"`:      "/a/b c.png|/d e.jpg",
		`'/a/it'\''s.png'`:             "/a/it's.png",
		"file:///a/b%20c.png":          "/a/b c.png",
		"~/x.webp":                     "~/x.webp",
		"/a/b.go":                      "", // the path is more useful than the text
		"b.png":                        "",
		"look at /a/b.png":             "",
		"/a/b.png is wrong":            "",
		"https://example.com/file.png": "",
		"":                             "",
		`\`:                            "",
	} {
		if got := strings.Join(dropped(in), "|"); got != want {
			t.Errorf("dropped(%q) = %q, want %q", in, got, want)
		}
	}
}

func TestBrowser(t *testing.T) {
	d := newDriver(t, 120, 30)
	d.events(ready)
	done := map[string]string(nil)
	d.pages[Sessions] = Page{Rows: []Row{{Head: true, Text: "All"}, {Key: "a", Text: "first", Detail: Doc{Title: "First", Text: "about it"}.Detail},
		{Key: "b", Text: "second", Actions: []Action{
			{Key: ktui.KeyEnter, Label: "open", Do: func(context.Context, map[string]string) (Result, error) { return Result{Open: "b"}, nil }},
			{Key: 'd', Label: "delete", Confirm: "Delete?", Do: func(_ context.Context, v map[string]string) (Result, error) {
				done = v
				return Result{Notice: "deleted", Reload: true}, nil
			}}}}}}
	d.typ("/sessions")
	screen := d.key(ktui.KeyEnter)
	d.sleep(time.Second)
	want(t, screen+d.settle(), "All", "first", "second", "about it")
	// Loading it again does not make anything vanish, not even for a frame.
	d.events(Refresh{Sessions})
	d.u.Handle(ktui.Event{})
	want(t, d.draw(), "about it")
	d.key(ktui.KeyDown)
	want(t, d.key('d'), "Delete?")
	d.key(ktui.KeyEsc)
	if done != nil {
		t.Fatal("deleted although esc was pressed")
	}
	d.typ("day") // was meant for something else
	if done != nil {
		t.Fatal("a word has deleted something")
	}
	d.key('d')
	d.sleep(time.Second)
	want(t, d.key('y'), "deleted")
	if done == nil {
		t.Fatal("not deleted")
	}
	d.key(ktui.KeyEnter)
	if len(d.opened) != 1 || d.opened[0] != "b" {
		t.Errorf("opened %q", d.opened)
	}
	dont(t, d.events(Opened{N: d.u.opens, ID: "b", Title: "B"}, Restored{}), "first")
}

// Whatever an agent or a tool prints, it cannot leave the place that it was
// given, let alone reach the terminal.
// A decision belongs to the step that asked for it, and to the transcript if
// no step can be told.
func TestDecisionBesideStep(t *testing.T) {
	for _, tt := range []struct{ command, want string }{
		{"go test ./...", "approved"},
		{"rm x", "approved · rm x"},
	} {
		var answers []string
		a := approval(&answers)
		a.Command = tt.command
		d := newDriver(t, 100, 30)
		d.events(ready)
		d.begin("go")
		d.events(ToolCall{ID: "1", Name: "shell", Args: "go test ./..."}, a)
		d.key(ktui.KeyTab)
		d.sleep(time.Millisecond)
		d.sleep(3 * time.Second)
		d.key('y')
		d.sleep(time.Second)
		screen := d.settle()
		if len(answers) != 1 {
			t.Fatalf("answers %q in\n%s", answers, screen)
		}
		beside := false
		for _, line := range strings.Split(screen, "\n") {
			beside = beside || strings.Contains(line, "shell go test") && strings.Contains(line, "approved")
		}
		if want(t, screen, tt.want); beside != (tt.command == "go test ./...") {
			t.Errorf("beside the step: %v in\n%s", beside, screen)
		}
	}
}

// What is beside a row is left out only when the text needs the room.
func TestBesideRows(t *testing.T) {
	d := newDriver(t, 104, 30)
	d.events(ready)
	d.pages[Now] = Page{Rows: []Row{{Key: "a", Text: "Tokens", Meta: "1.2M in · 1.6k out"},
		{Key: "b", Text: strings.Repeat("long ", 20), Meta: "running"}, {Key: "c", Text: strings.Repeat("long ", 20), Meta: strings.Repeat("wide ", 6)}}}
	d.typ("/now")
	screen := d.key(ktui.KeyEnter)
	want(t, screen, "Tokens", "1.2M in · 1.6k out", "running")
	dont(t, screen, "wide")
}

func TestHostileText(t *testing.T) {
	evil := "a\x1b[2J\x1b]52;c;aGk=\x07\x9b31m\u202egnp.exe\r\x00\x7f\tb\u2028c"
	d := newDriver(t, 80, 24)
	d.events(ready)
	d.begin(evil)
	d.events(Text{true, evil}, ToolCall{"1", evil, evil, ""}, ToolResult{"1", evil, evil, evil}, Text{false, evil}, Notice{evil, true}, Activity{evil},
		Question{ID: "q", Text: evil, Answer: func(string, bool) {}})
	var out strings.Builder
	for _, r := range d.draw() {
		if r < ' ' && r != '\n' || r >= 0x7f && r < 0xa0 {
			t.Fatalf("control character %q on the screen", r)
		}
		out.WriteRune(r)
	}
}

// Esc leads back to the conversation from everywhere.
func TestEscape(t *testing.T) {
	for i := range commands {
		c := &commands[i]
		if c.name == "quit" {
			continue
		}
		d := newDriver(t, 100, 30)
		d.events(ready)
		d.typ("/" + c.name)
		d.key(ktui.KeyEnter)
		for range 6 {
			d.key(ktui.KeyEsc)
		}
		d.typ("\x15hello") // what a command left there
		if d.u.target() != any(&d.u.composer) || d.u.quit {
			t.Errorf("/%s: esc does not lead back\n%s", c.name, d.draw())
		}
	}
}

// A prompt that follows a failed turn goes out, whatever became of those that
// were waiting.
func TestHeldPrompts(t *testing.T) {
	for _, act := range []string{"e", "d"} {
		d := newDriver(t, 100, 30)
		d.events(ready)
		d.begin("first")
		d.typ("second")
		d.key(ktui.KeyEnter)
		d.events(Failed{Text: "x"}, Idle{})
		d.typ("/queue")
		d.key(ktui.KeyEnter)
		d.settle()
		d.typ(act)
		if act == "d" {
			d.key(ktui.KeyEsc)
			d.typ("third")
		}
		d.key(ktui.KeyEnter)
		if len(d.prompts) != 2 || len(d.u.queue) != 0 {
			t.Errorf("%s: %d prompts, %d wait\n%s", act, len(d.prompts), len(d.u.queue), d.draw())
		}
	}

	// The turn may end well at the moment at which it is stopped.
	d := newDriver(t, 100, 30)
	d.events(ready)
	d.begin("first")
	d.typ("second")
	d.key(ktui.KeyEnter)
	d.key(ktui.Ctrl | 'c')
	d.events(Done{}, Idle{})
	if len(d.prompts) != 1 {
		t.Error("the next prompt was sent although the operator pressed stop")
	}
}

// Nothing that was written for one session ends up in another one, or gets lost.
func TestDraftsAreKept(t *testing.T) {
	later := func(d *driver, do func()) {
		var work []func()
		d.u.spawn = func(f func()) { work = append(work, f) }
		do()
		for _, f := range work {
			f()
		}
		d.u.spawn = func(f func()) { f() }
		d.settle()
	}
	open := func(d *driver, id string) {
		d.u.openSession(id)
		d.events(Opened{N: d.u.opens, ID: id, Title: id}, Restored{})
	}
	begin := func() *driver {
		d := newDriver(t, 100, 30)
		d.events(ready)
		open(d, "a")
		return d
	}

	d := begin()
	later(d, func() {
		d.key(ktui.Ctrl | 'v')
		open(d, "b")
	})
	if len(d.u.composer.files) != 0 {
		t.Error("the file of one session is in the draft of another")
	}
	want(t, d.draw(), "attach it again")

	d = begin()
	later(d, func() {
		d.key(ktui.Ctrl | 'v')
		d.key(ktui.Ctrl | 'p')
	})
	d.key(ktui.KeyEsc)
	if len(d.u.composer.files) != 1 {
		t.Error("a file that came while commands were listed is lost")
	}

	d = begin()
	d.typ("a long draft")
	d.key(ktui.Ctrl | 'p')
	d.key(ktui.KeyBackspace)
	if got := d.u.composer.area.Text; got != "a long draft" {
		t.Errorf("the draft became %q", got)
	}
	d.key(ktui.Ctrl | 'c')
	if h := d.u.prefs.History; d.saves == 0 || len(h) != 1 || h[0] != "a long draft" {
		t.Errorf("a draft that was cleared is not in the history: %q", h)
	}

	d = begin()
	d.typ("draft")
	open(d, "") // takes it along
	d.key(ktui.KeyEnter)
	d.events(Session{"n", "draft"}, Started{}, Done{}, Idle{})
	open(d, "a")
	if got := d.u.composer.area.Text; got != "" {
		t.Errorf("a prompt that was sent is a draft again: %q", got)
	}

	d = begin()
	d.begin("first")
	d.events(Failed{Text: "x"}, Idle{})
	d.key(ktui.Ctrl | 'v')
	d.u.retry()
	if len(d.u.composer.files) != 1 {
		t.Error("trying again has dropped a file")
	}

	// The session was deleted while a prompt waited.
	d = begin()
	d.begin("first")
	d.typ("about the first")
	d.key(ktui.KeyEnter)
	d.events(Opened{}, Restored{})
	if len(d.prompts) != 1 || len(d.u.queue) != 0 {
		t.Errorf("a prompt has moved to another session: %+v", d.prompts)
	}
}

// Text that is typed in the wrong place becomes a prompt and does nothing else.
func TestTypingAnywhere(t *testing.T) {
	d := newDriver(t, 100, 30)
	d.events(ready)
	d.begin("go")
	d.events(Text{false, "fine"}, Done{}, Idle{})
	d.key(ktui.KeyTab)
	want(t, d.draw(), "tab to write")
	d.typ("write a poem")
	if d.u.composer.area.Text != "write a poem" || d.u.focus != onComposer {
		t.Errorf("%q", d.u.composer.area.Text)
	}

	d = newDriver(t, 100, 30)
	done := ""
	act := func(name string) func(context.Context, map[string]string) (Result, error) {
		return func(context.Context, map[string]string) (Result, error) { done = name; return Result{}, nil }
	}
	d.events(Ask{Title: "Docker is not running", Text: strings.Repeat("why ", 1000), Must: true, Actions: []Action{
		{Key: ktui.KeyEnter, Label: "try again", Do: act("again")}, {Key: ktui.Ctrl | 'q', Label: "quit", Do: act("quit")}}})
	want(t, d.draw(), "enter try again", "ctrl+q quit", "↓ more")
	d.sleep(time.Second)
	d.typ("quickly fix it")
	if done != "" || d.u.composer.area.Text != "quickly fix it" {
		t.Errorf("did %q, composer %q", done, d.u.composer.area.Text)
	}
	d.key(ktui.KeyTab)
	d.sleep(time.Second)
	d.key(ktui.KeyEnter)
	if d.settle(); done != "again" {
		t.Errorf("did %q", done)
	}
}

func TestDiff(t *testing.T) {
	d := newDriver(t, 100, 30)
	d.events(ready)
	d.begin("go")
	diff := "@@ -1,2 +1,3 @@\n same\n-old\n+new\n+newer"
	want(t, d.events(ToolCall{"1", "patch", "x.go\n\nnew string: secret", ""}, ToolResult{"1", "patch", diff, "completed"}), "patch x.go", "+2 −1")
	d.key(ktui.KeyTab)
	d.key(ktui.KeyEnter)
	screen := d.draw()
	want(t, screen, "+newer", "-old")
	dont(t, screen, "secret")
	var good, bad int
	st := (&tint{}).style(d.u.theme, "x\n\n"+diff, ktui.Style{})
	for i := range 7 {
		switch st(i) {
		case d.u.theme.good:
			good++
		case d.u.theme.bad:
			bad++
		}
	}
	if good != 2 || bad != 1 {
		t.Errorf("%d good, %d bad", good, bad)
	}
	// What is not a diff has no colours.
	if (&tint{}).style(d.u.theme, "+a\n-b", ktui.Style{})(0) != (ktui.Style{}) {
		t.Error("a list is a diff")
	}
}

func TestLongCodeIsMarked(t *testing.T) {
	d := newDriver(t, 60, 20)
	d.events(ready)
	d.begin("go")
	want(t, d.events(Text{false, "```\nshort\n" + strings.Repeat("0123456789", 10) + "\n```"}, Done{}, Idle{}), "short\n", "…\n")
}

// Completions belong to a word, wherever the cursor has gone since.
func TestCompletionAndCursor(t *testing.T) {
	t.Run("before the argument", func(t *testing.T) {
		d := newDriver(t, 100, 30)
		d.events(ready)
		d.typ("/effort hi")
		d.key(ktui.KeyHome)
		want(t, d.key(ktui.KeyEnter), "effort: high")
	})
	t.Run("a prompt that begins like a command", func(t *testing.T) {
		d := newDriver(t, 100, 30)
		d.events(ready)
		d.choices = []Choice{{"@main.go", ""}}
		d.typ("/usr is full")
		d.key(ktui.Ctrl | 'j')
		d.typ("see @m")
		d.key(ktui.KeyEnter)
		if got := d.u.composer.area.Text; got != "/usr is full\nsee @main.go " || len(d.prompts) != 0 {
			t.Errorf("the draft is now %q, sent %v", got, d.prompts)
		}
	})
}

func TestLinesAfterCommandAreKept(t *testing.T) {
	d := newDriver(t, 100, 30)
	d.events(ready)
	d.paste("/new ideas\nfor the report")
	d.key(ktui.KeyEnter)
	if len(d.opened) != 0 || len(d.prompts) != 1 || d.prompts[0].Text != "/new ideas\nfor the report" {
		t.Errorf("opened %q, sent %v", d.opened, d.prompts)
	}
}

// The search ends when a question takes the keyboard.
func TestQuestionEndsSearch(t *testing.T) {
	d := newDriver(t, 100, 30)
	d.events(ready)
	d.begin("a needle")
	d.key(ktui.KeyTab)
	d.typ("/need")
	var answers []string
	d.events(approval(&answers))
	d.key(ktui.KeyTab)
	dont(t, d.key(ktui.KeyEsc), "/ need")
	want(t, d.typ("draft"), "› draft")
}

func TestReadQuestion(t *testing.T) {
	d := newDriver(t, 80, 12)
	d.events(ready)
	d.begin("go")
	d.events(Question{ID: "q", Text: strings.Repeat("Why?\n", 40) + "The end.", Timeout: time.Minute, Answer: func(string, bool) {}})
	d.typ("because")
	d.key(ktui.Ctrl|'o', ktui.Ctrl|'o')
	want(t, d.key(ktui.KeyEnd), "The end.")
	// One key leads back to the answer.
	d.key(ktui.KeyEsc)
	want(t, d.typ(" I say so"), "because I say so")
}

// A name that no turn could begin with is refused when it is chosen.
func TestModelName(t *testing.T) {
	d := newDriver(t, 100, 30)
	d.events(ready)
	for _, name := range []string{"run #k1#", "a\\b", strings.Repeat("m", MaxModelID+1)} {
		d.typ("/model " + name)
		d.key(ktui.KeyEsc) // no choice but the name
		want(t, d.key(ktui.KeyEnter), "this cannot be the name of a model")
		if d.u.prefs.Model != "" {
			t.Fatalf("took %q", d.u.prefs.Model)
		}
		d.key(ktui.Ctrl | 'u')
	}
	d.typ("/model z.ai/glm-5.3:flash")
	d.key(ktui.KeyEsc)
	want(t, d.key(ktui.KeyEnter), "model: z.ai/glm-5.3:flash")
}

func TestCommandWithList(t *testing.T) {
	d := newDriver(t, 100, 30)
	d.events(ready)
	d.u.prefs.Model = "beta"
	d.typ("/model")
	want(t, d.key(ktui.KeyEnter), "alpha", "▎ beta")
	d.key(ktui.KeyEnter)
	if d.u.prefs.Model != "beta" {
		t.Errorf("the model became %q", d.u.prefs.Model)
	}
}

func TestMouse(t *testing.T) {
	d := newDriver(t, 100, 30)
	d.events(ready)
	click := func(what string) {
		t.Helper()
		for y, line := range strings.Split(d.draw(), "\n") {
			if x := strings.Index(line, what); x >= 0 {
				d.u.Handle(ktui.Event{Kind: ktui.EventMouse, Key: ktui.MouseLeft, X: ktui.Width(line[:x]), Y: y})
				d.settle()
				return
			}
		}
		t.Fatalf("no %q in\n%s", what, d.draw())
	}
	d.pages[Sessions] = Page{Rows: []Row{{Key: "a", Text: "First one"}, {Key: "b", Text: "Second one", Actions: []Action{{Key: ktui.KeyEnter, Label: "continue",
		Do: func(context.Context, map[string]string) (Result, error) { return Result{Open: "b"}, nil }}}}}}
	d.typ("/")
	click("/sessions")
	click("Second one")
	if len(d.opened) != 0 {
		t.Fatal("the first click opens")
	}
	click("Second one")
	if len(d.opened) != 1 || d.opened[0] != "b" {
		t.Fatalf("opened %q", d.opened)
	}
	d.events(Opened{N: d.u.opens, ID: "b"}, Restored{})

	d.typ("draft")
	answered := false
	d.events(Approval{ID: "1", Title: "Run this command?", Reason: "Because.", Command: "ls", Answer: func(string) { answered = true }})
	d.sleep(time.Second)
	click("tab to decide")
	d.sleep(time.Second)
	click("y approve")
	if answered {
		t.Error("a click is an answer")
	}
}

// What is deleted leaves the cursor where it is.
func TestCursorStays(t *testing.T) {
	d := newDriver(t, 100, 30)
	d.events(ready, Opened{ID: "c", Title: "C"}, Restored{})
	rows := []Row{{Head: true, Text: "Sessions"}, {Key: "a", Text: "A"}, {Key: "b", Text: "B"}, {Key: "c", Text: "C"}, {Key: "d", Text: "D"}}
	d.pages[Sessions] = Page{Rows: rows}
	d.typ("/sessions")
	d.key(ktui.KeyEnter)
	d.settle()
	at := func() string { return d.u.browser.page().row().Key }
	if at() != "c" {
		t.Errorf("begins at %s, not at the open session", at())
	}
	d.pages[Sessions] = Page{Rows: append(append([]Row(nil), rows[:3]...), rows[4])}
	d.u.browser.load(d.u)
	d.settle()
	if at() != "d" {
		t.Errorf("goes to %s", at())
	}
	d.pages[Sessions] = Page{Rows: rows[:2]}
	d.u.browser.load(d.u)
	d.settle()
	if at() != "a" {
		t.Errorf("goes to %s", at())
	}
}

func TestPanicsAreErrors(t *testing.T) {
	d := newDriver(t, 120, 30)
	d.events(ready)
	d.pages[Results] = Page{Rows: []Row{{Key: "a", Text: "A", Detail: func(context.Context) (Doc, error) { panic("oh") }}}}
	d.u.browser.show(d.u, Results, "")
	want(t, d.settle(), "internal error: oh")
	d.u.async(func(context.Context) func() { panic("no") })
	want(t, d.settle(), "internal error: no")
}
