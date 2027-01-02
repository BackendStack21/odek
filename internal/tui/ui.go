package tui

import (
	"cmp"
	"context"
	"fmt"
	"slices"
	"strconv"
	"strings"
	"time"

	ktui "github.com/BackendStack21/kTerminalUI"
)

type focus uint8

const (
	onComposer focus = iota
	onTranscript
	onSheet
)

// Terminal is what the interface needs of a ktui.Term besides drawing.
type Terminal interface {
	Post(data any)
	Copy(text string) error
	Screen() string
	Suspend() error
	Repaint()
}

// UI is the whole interface. Everything but Mail.Put happens on the goroutine
// that runs the terminal.
type UI struct {
	Mail Mail

	backend Backend
	term    Terminal
	ring    func() // draws attention
	ctx     context.Context
	cancel  context.CancelFunc
	now     func() time.Time
	spawn   func(func())
	timer   *time.Timer
	due     time.Duration // until something changes on its own, 0 means never

	theme *theme
	prefs Prefs
	w, h  int

	transcript      transcript
	transcriptWidth int
	composer        composer
	browser         browser
	browserTop      int
	viewer          *viewer
	form            *form
	asks            []sheet
	focus           focus
	palette         bool
	stash           saved // the draft while the palette is open
	drafts          map[string]saved

	ready, host     bool
	phase           string
	dir             string
	model, thinking string
	last            *Last
	session, title  string
	draft           int  // counts the changes to the draft of another session
	opening         bool // until what was asked for last is there
	opens           int  // calls of Backend.Open
	restoring       bool

	busy, stopping bool
	began          time.Time
	activity       string
	queue          []Prompt
	prompts        int // that were ever written
	lastPrompt     Prompt
	plan           Plan
	jobs           int
	context        Context

	notice    string
	noticeBad bool
	noticeAt  time.Time
	lastKey   time.Time
	sheetTop  int // the lines that the sheet took in the last frame
	sheetEnd  int
	quitAt    time.Time // when ctrl+c was pressed with nothing to stop
	quit      bool

	find    ktui.Input
	finding bool

	sel          selection
	regions      []region
	composerRect region
	sheetDrag    *ktui.TextArea

	models   []Choice
	pathsFor string
	pathList []Choice
}

// New returns the interface. Ring draws the attention of the operator to the
// terminal; it is only called if they want that.
func New(b Backend, t Terminal, p Prefs, ring func()) *UI {
	u := &UI{backend: b, term: t, prefs: p, ring: ring, now: time.Now, spawn: func(f func()) { go f() }, theme: themeNamed(p.Theme), drafts: map[string]saved{}}
	u.ctx, u.cancel = context.WithCancel(context.Background())
	u.Mail.Post = t.Post
	u.phase = "starting"
	return u
}

// Close stops what runs in the background.
func (u *UI) Close() {
	u.cancel()
	if u.timer != nil {
		u.timer.Stop()
	}
}

type tick struct{}

// after asks for another frame after d. A frame that nobody asks for is not
// drawn, so an idle interface does not wake up at all.
func (u *UI) after(d time.Duration) {
	d = max(d, 5*time.Millisecond)
	if u.due == 0 || d < u.due {
		u.due = d
	}
}

func (u *UI) spin() string {
	u.after(ktui.SpinMiniDot.Every)
	return ktui.SpinMiniDot.Frame(u.now())
}

// async runs work on a goroutine of its own and what it returns on that of
// the interface.
func (u *UI) async(work func(ctx context.Context) func()) {
	u.spawn(func() {
		done, err := safely(func() (func(), error) { return work(u.ctx), nil })
		if err != nil {
			done = func() { u.fail(err) }
		}
		if done != nil {
			u.term.Post(done)
		}
	})
}

func (u *UI) say(s string)  { u.notice, u.noticeBad, u.noticeAt = s, false, u.now() }
func (u *UI) warn(s string) { u.notice, u.noticeBad, u.noticeAt = s, true, u.now() }
func (u *UI) fail(err error) {
	if u.ctx.Err() == nil {
		u.warn(oneLine(err.Error()))
	}
}

// Draw draws a frame. It never waits for anything.
func (u *UI) Draw(v ktui.View) {
	u.due = 0
	u.settleHeldApproval()
	if u.w != v.W || u.h != v.H {
		u.sel.clear()
	}
	u.w, u.h = v.W, v.H
	u.regions = u.regions[:0]
	u.composerRect = region{}
	if u.theme.base != (ktui.Style{}) {
		v = v.Paint(u.theme.base)
	}
	root := v
	v = v.Inset(1, 0)
	target := u.target()
	foot := v.CutBottom(1)
	u.drawFooter(foot)
	full := u.browser.open || u.viewer != nil
	if !full {
		comp := v.CutBottom(u.composer.height(u, v.W))
		compTop := v.H
		u.composer.draw(u, comp, target == &u.composer)
		areaTop := compTop
		if len(u.composer.files) > 0 {
			areaTop++
		}
		u.composerRect = region{x0: 1 + gutter, hitX0: 1, y0: areaTop, x1: max(u.w-1, 1+gutter), y1: compTop + comp.H}
		if n := u.composer.popup(); n > 0 {
			u.composer.drawPopup(u, v.CutBottom(min(n, max(v.H-1, 0))))
			v.CutBottom(1)
		}
	}
	if s := u.sheet(); s != nil {
		// At least a line stays above it.
		u.sheetEnd = v.H
		panel := v.CutBottom(min(s.height(u, v.W)+2, max(v.H-1, 0)))
		u.sheetTop = v.H
		line := panel.CutTop(1)
		for x := range line.W {
			line.Set(x, 0, u.theme.quiet, '─')
		}
		panel.CutBottom(1)
		s.draw(u, panel, target == s)
	}
	u.drawRail(v.CutBottom(1))
	if v.H > 12 {
		v.CutBottom(1)
	}
	switch {
	case u.viewer != nil:
		u.viewer.draw(u, v)
	case u.browser.open:
		u.browserTop = 0
		u.browser.draw(u, v, target == &u.browser)
	case len(u.transcript.items) == 0:
		u.transcript.rows, u.transcript.h, u.transcriptWidth = nil, v.H, v.W
		u.addRegion(region{x0: 1, hitX0: 1, y0: 0, x1: max(u.w-1, 1), y1: v.H})
		u.drawWelcome(v)
	default:
		u.addRegion(region{x0: 1 + gutter, hitX0: 1, y0: 0, x1: max(u.w-1, 1+gutter), y1: v.H, isTranscript: true})
		u.transcript.draw(u, v, u.focus == onTranscript && target == &u.transcript)
	}
	if u.sel.active {
		u.sel.draw(root, u.term.Screen(), u.theme.mark)
	}
	u.schedule()
}

func (u *UI) addRegion(r region) {
	if !r.empty() {
		u.regions = append(u.regions, r)
	}
}

func (u *UI) findRegion(x, y int) region {
	for _, r := range u.regions {
		if r.contains(x, y) {
			return r
		}
	}
	return region{x0: 1, hitX0: 0, y0: 0, x1: max(u.w-1, 1), y1: max(u.h, 1)}
}

func (u *UI) schedule() {
	switch {
	case u.due == 0:
		if u.timer != nil {
			u.timer.Stop()
		}
	case u.timer == nil:
		u.timer = time.AfterFunc(u.due, func() { u.term.Post(tick{}) })
	default:
		u.timer.Reset(u.due)
	}
}

// sheet returns the panel that is visible, if any.
func (u *UI) sheet() sheet {
	if u.form != nil {
		return u.form
	}
	if len(u.asks) > 0 && (u.focus == onSheet || !u.browser.open && u.viewer == nil && len(u.composer.choices) == 0) {
		return u.asks[0]
	}
	return nil
}

// target returns what the keyboard belongs to: a sheet, *viewer, *browser,
// *transcript or *composer.
func (u *UI) target() any {
	switch {
	case u.form != nil:
		return sheet(u.form)
	case u.focus == onSheet && len(u.asks) > 0:
		return u.asks[0]
	case u.viewer != nil:
		return u.viewer
	case u.browser.open:
		return &u.browser
	case u.focus == onTranscript:
		return &u.transcript
	}
	return &u.composer
}

func (u *UI) drawWelcome(v ktui.View) {
	v.CutTop(v.H / 3)
	v.PrintCenter(0, u.theme.strong, "What should odek do?")
	if u.dir != "" {
		v.PrintCenter(1, u.theme.quiet, u.dir)
	}
	if u.last != nil && u.last.ID != u.session {
		v.PrintCenter(3, u.theme.quiet, "enter continues: "+clip(oneLine(u.last.Title), max(v.W-20, 10)))
	}
}

func (u *UI) drawFooter(v ktui.View) {
	th := u.theme
	left := ""
	switch t := u.target().(type) {
	case *viewer:
		left = t.hints()
	case *browser:
		left = t.hints()
	case *transcript:
		left = "tab write · enter open · o read · / find · y copy · ctrl+s save · [ ] turn"
		if u.finding {
			left = "enter keep · esc clear"
		}
	case *composer:
		left = "/ commands   @ files   ? help"
		if u.palette {
			left = "enter run · esc back"
		}
	case sheet:
		left = t.hints()
	}
	// Where the tools run is the last thing to give way.
	where := "sandbox"
	if u.host {
		where = "HOST"
	}
	model, effort := cmp.Or(u.prefs.Model, u.model), cmp.Or(u.prefs.Thinking, u.thinking, "default")
	full, empty, amount := u.gauge()
	bar := full + empty
	if !u.ready {
		where, model, effort, bar, amount = "", "", "", "", ""
	} else {
		if model != "" {
			model = " · " + model
		}
		effort = " · effort " + effort
		bar = " · ctx " + bar
		if t := u.target(); t == &u.browser || t == &u.transcript || t == u.viewer {
			model, effort, bar, amount = "", "", "", "" // the keys matter more here
		}
	}
	for _, part := range []*string{&bar, &effort, &amount, &model} {
		if ktui.Width(where+model+effort+bar+amount) <= v.W*3/5 {
			break
		}
		*part = ""
		if part == &bar {
			full, empty = "", ""
			if amount != "" {
				amount = " · ctx " + strings.TrimSpace(amount)
			}
		}
	}
	w := ktui.Width(model + effort + bar + amount)
	at := v.W - w - ktui.Width(where)
	x := v.Print(at+ktui.Width(where), 0, th.quiet, model+effort)
	if bar != "" {
		x = v.Print(x, 0, th.quiet, " · ctx ")
		st := th.accent
		if u.context.Window > 0 && u.context.Used*5 >= u.context.Window*4 {
			st = th.bad // it will be compacted soon
		}
		x = v.Print(x, 0, st, full)
		x = v.Print(x, 0, th.quiet, empty)
	}
	v.Print(x, 0, th.quiet, amount)
	st := th.quiet
	if u.host {
		st = th.strong
	}
	v.Print(at, 0, st, where)
	v.Sub(0, 0, max(at-2, 0), 1).PrintFit(0, 0, th.quiet, left)
}

// gauge returns how full the context window is, as a bar and as a number. If
// the size of the window is not known, there is no bar to speak of.
func (u *UI) gauge() (full, empty, amount string) {
	const cells = 6
	c := u.context
	if c.Used <= 0 {
		return "", strings.Repeat("▱", cells), ""
	}
	if c.Window <= 0 {
		return "", "", tokens(c.Used)
	}
	n := min(max((c.Used*cells+c.Window/2)/c.Window, 1), cells)
	return strings.Repeat("▰", n), strings.Repeat("▱", cells-n), " " + strconv.Itoa(min((c.Used*100+c.Window/2)/c.Window, 999)) + "%"
}

func tokens(n int) string {
	if n < 1000 {
		return strconv.Itoa(n)
	}
	return strconv.FormatFloat(float64(n)/1000, 'f', 1, 64) + "k"
}

// drawRail draws the line that tells what is going on. It is blank if that is
// nothing.
func (u *UI) drawRail(v ktui.View) {
	th, now := u.theme, u.now()
	if u.finding || u.find.Text != "" && u.focus == onTranscript && u.target() == &u.transcript {
		x := v.Print(0, 0, th.accent, "/ ")
		u.find.Draw(v.Sub(x, 0, v.W-x, 1), u.finding)
		return
	}
	right := ""
	if u.transcript.unseen > 0 && !u.browser.open && u.viewer == nil {
		right = "↓ " + strconv.Itoa(u.transcript.unseen) + " new"
	} else if u.busy && !u.stopping {
		right = "ctrl+c stop"
	}
	v.PrintRight(0, th.quiet, right)
	v = v.Sub(0, 0, v.W-ktui.Width(right)-2, 1)
	if len(u.asks) > 0 && u.sheet() != u.asks[0] {
		what := "a question waits"
		if a, ok := u.asks[0].(*approvalSheet); ok {
			what = "approval"
			if !a.deadline.IsZero() {
				what += " · " + seconds(max(a.deadline.Sub(now), 0)+time.Second-1)
				u.after(time.Second)
			}
		}
		x := v.Print(0, 0, th.bad, "! ")
		x = v.Print(x, 0, th.strong, what)
		v.Print(x, 0, th.quiet, " · tab to decide")
		return
	}
	if u.notice != "" {
		age := now.Sub(u.noticeAt)
		if u.noticeBad || age < 4*time.Second {
			st := th.good
			if u.noticeBad {
				st = th.bad
			} else {
				u.after(4*time.Second - age)
			}
			v.PrintFit(0, 0, st, u.notice)
			return
		}
		u.notice = ""
	}
	var parts []string
	x := 0
	switch {
	case !u.ready && u.phase != "":
		x = v.Print(0, 0, th.accent, u.spin()) + 1
		parts = append(parts, u.phase)
	case u.opening:
		x = v.Print(0, 0, th.accent, u.spin()) + 1
		parts = append(parts, "opening")
	case u.busy:
		x = v.Print(0, 0, th.accent, u.spin()) + 1
		what := cmp.Or(u.activity, "working")
		if len(u.asks) > 0 {
			what = "waiting for you"
		}
		if u.stopping {
			what = "stopping"
		}
		parts = append(parts, what, seconds(now.Sub(u.began)))
	}
	if u.plan.Total > 0 && u.busy {
		parts = append(parts, fmt.Sprintf("plan %d/%d", u.plan.Done, u.plan.Total))
	}
	if u.jobs > 0 {
		parts = append(parts, count(u.jobs, "job"))
	}
	if n := len(u.queue); n > 0 {
		held := u.held()
		if n -= held; n > 0 {
			s := "queue " + strconv.Itoa(n)
			if !u.ready {
				s += " · sent when ready"
			}
			parts = append(parts, s)
		}
		if held > 0 {
			parts = append(parts, count(held, "prompt")+" held back · /queue")
		}
	}
	v.PrintFit(x, 0, th.quiet, strings.Join(parts, " · "))
}

// Handle processes an event. It returns false to quit.
func (u *UI) Handle(ev ktui.Event) bool {
	u.handle(ev)
	if u.finding && u.target() != any(&u.transcript) {
		u.finding = false // the keys go elsewhere now
	}
	u.disarm(false)
	return !u.quit
}

func (u *UI) handle(ev ktui.Event) {
	switch ev.Kind {
	case ktui.EventUser:
		switch d := ev.Data.(type) {
		case mailed:
			for _, e := range d.m.take() {
				u.apply(e)
			}
		case func():
			d()
		case tick:
			u.settleHeldApproval()
		}
	case ktui.EventResize:
		u.sel.clear()
	case ktui.EventKey, ktui.EventPaste, ktui.EventMouse:
		if ev.Kind != ktui.EventMouse {
			if u.noticeBad {
				u.notice, u.noticeBad = "", false
			}
			u.lastKey = u.now()
		}
		u.input(ev)
	}
}

// disarm lets the quiet time of the approvals begin again: of all, or of those
// that the operator does not see with the keyboard on them.
func (u *UI) disarm(all bool) {
	target := u.target()
	for _, s := range u.asks {
		if a, ok := s.(*approvalSheet); ok && (all || target != any(a) || u.sheet() != s) {
			a.disarm()
		}
	}
}

func (u *UI) input(ev ktui.Event) {
	target := u.target()
	if a, ok := target.(*approvalSheet); ok && a.held != "" {
		a.disarm() // whatever comes now, the answer was not a single key
	}
	if ev.Kind == ktui.EventMouse {
		u.handleMouse(ev, target)
		return
	}
	switch ev.Key {
	case ktui.Ctrl | ktui.Shift | 'c':
		if u.copySelected() {
			return
		}
	case ktui.Ctrl | 'c':
		if !u.busy && u.copySelected() {
			return
		}
		u.sel.clear()
		u.interrupt()
		return
	case ktui.Ctrl | 'l':
		u.term.Repaint()
		return
	case ktui.Ctrl | 'z':
		u.sel.clear()
		if err := u.term.Suspend(); err != nil {
			u.fail(err)
		}
		u.disarm(true) // whatever was typed at the shell is not an answer
		return
	case ktui.Ctrl | 'p':
		u.sel.clear()
		u.openPalette()
		return
	case ktui.KeyEsc:
		if u.sel.active {
			u.sel.clear()
			return
		}
	case 'y':
		if u.sel.active && !u.typingText(target) {
			if a, ok := target.(*approvalSheet); ok {
				a.disarm()
			}
			u.copySelected()
			return
		}
	case ktui.KeyTab, ktui.Shift | ktui.KeyTab:
		if u.form == nil && (target != &u.composer || len(u.composer.choices) == 0) {
			u.sel.clear()
			u.tab()
			return
		}
	}
	if u.sel.active {
		u.sel.clear()
	}
	switch t := target.(type) {
	case sheet:
		t.handle(u, ev)
	case *viewer:
		t.handle(u, ev)
	case *browser:
		t.handle(u, ev)
	case *transcript:
		u.handleTranscript(ev)
	case *composer:
		t.handle(u, ev)
	}
}

// typingText reports whether plain letter keys currently enter text.
func (u *UI) typingText(target any) bool {
	switch t := target.(type) {
	case *composer, *questionSheet, *form:
		return true
	case *transcript:
		return u.finding
	case *viewer:
		return t.typing
	case *browser:
		return t.page().typing
	case *approvalSheet:
		return t.Typed && t.seen
	}
	return false
}

// copySelected copies the active screen selection or TextArea selection.
func (u *UI) copySelected() bool {
	if u.sel.active {
		text := u.sel.extract(u.term.Screen())
		u.sel.clear()
		if text != "" {
			u.copy(text)
			return true
		}
		return false
	}
	if area := u.activeTextArea(); area != nil {
		if sel := area.Selected(); sel != "" {
			u.copy(sel)
			area.Select(area.Pos, area.Pos)
			return true
		}
	}
	return false
}

func (u *UI) activeTextArea() *ktui.TextArea {
	switch t := u.target().(type) {
	case *composer:
		return &t.area
	case *questionSheet:
		return &t.area
	case *form:
		if t.cur >= 0 && t.cur < len(t.inputs) && t.inputs[t.cur].Lines {
			return &t.inputs[t.cur].area
		}
	}
	return nil
}

const mouseMods = ktui.Shift | ktui.Alt | ktui.Ctrl

func (u *UI) handleMouse(ev ktui.Event, target any) {
	base := ev.Key &^ mouseMods
	switch base {
	case ktui.WheelUp, ktui.WheelDown:
		u.sel.clear()
		if target == &u.composer || target == &u.transcript {
			d := 3
			if base == ktui.WheelUp {
				d = -3
			}
			u.transcript.scroll(u, d)
			return
		}
		switch t := target.(type) {
		case sheet:
			t.handle(u, ev)
		case *viewer:
			t.handle(u, ev)
		case *browser:
			t.handle(u, ev)
		}
		return
	case ktui.MouseDrag:
		if u.composer.dragging {
			u.sel.clicks, u.sel.clickAt = 0, time.Time{}
			u.composer.area.Handle(ev)
			u.composer.complete(u)
			return
		}
		if u.sheetDrag != nil {
			u.sel.clicks, u.sel.clickAt = 0, time.Time{}
			u.sheetDrag.Handle(ev)
			return
		}
		if u.sel.down {
			wasDrag := u.sel.drag
			u.sel.extend(ev.X, ev.Y, u.term.Screen())
			if !wasDrag && u.sel.drag && u.sel.region.isTranscript {
				u.transcript.free = true
			}
		}
		return
	case ktui.MouseRelease:
		if u.composer.dragging {
			u.composer.dragging = false
			u.composer.area.Handle(ev)
			if sel := u.composer.area.Selected(); sel != "" {
				u.copy(sel)
			}
			return
		}
		if u.sheetDrag != nil {
			area := u.sheetDrag
			u.sheetDrag = nil
			area.Handle(ev)
			if sel := area.Selected(); sel != "" {
				u.copy(sel)
			}
			return
		}
		if u.sel.down {
			u.sel.down = false
			if u.sel.active {
				if text := u.sel.extract(u.term.Screen()); text != "" {
					u.copy(text)
				} else {
					u.sel.clear()
				}
			} else if fn := u.sel.pendingClick; fn != nil {
				u.sel.pendingClick = nil
				fn()
			}
		}
		return
	case ktui.MouseLeft:
		u.composer.dragging = false
		u.sheetDrag = nil
		shift := ev.Key&ktui.Shift != 0
		clicks := 1
		if !shift {
			clicks = u.sel.recordClick(ev.X, ev.Y, u.now())
		}
		if shift && u.sel.active && u.sel.region.contains(ev.X, ev.Y) {
			u.sel.down = true
			u.sel.extend(ev.X, ev.Y, u.term.Screen())
			if u.sel.region.isTranscript {
				u.transcript.free = true
			}
			return
		}
		u.sel.clearKeepClicks()
		// Sheet above the composer (including modal forms and approvals).
		if s := u.sheet(); s != nil && ev.Y >= u.sheetTop && ev.Y < u.sheetEnd {
			if u.form == nil {
				u.focus = onSheet // which is no answer
			}
			if q, ok := s.(*questionSheet); ok && q.area.Handle(ev) {
				u.sheetDrag = &q.area
				switch clicks {
				case 2:
					selectAreaWord(&q.area)
				case 3:
					selectAreaLine(&q.area)
				}
				return
			}
			if f, ok := s.(*form); ok && f.mouseDown(ev, clicks, &u.sheetDrag) {
				return
			}
			u.sel.begin(u.findRegion(ev.X, ev.Y), ev.X, ev.Y, clicks, u.term.Screen(), nil)
			return
		}
		full := u.browser.open || u.viewer != nil
		// Composer completion popup.
		if !full && target == &u.composer && u.composer.click(u, ev) {
			return
		}
		// Composer text area: click positions cursor, drag/multi-click selects.
		if !full && u.form == nil && u.composerRect.contains(ev.X, ev.Y) {
			if u.focus != onComposer {
				u.focus = onComposer
			}
			if u.composer.area.Handle(ev) {
				u.composer.dragging = true
				switch clicks {
				case 2:
					selectAreaWord(&u.composer.area)
				case 3:
					selectAreaLine(&u.composer.area)
				}
				u.composer.complete(u)
				return
			}
		}
		switch {
		case u.viewer != nil:
			u.sel.begin(u.findRegion(ev.X, ev.Y), ev.X, ev.Y, clicks, u.term.Screen(), nil)
		case u.browser.open:
			if u.form != nil {
				u.sel.begin(u.findRegion(ev.X, ev.Y), ev.X, ev.Y, clicks, u.term.Screen(), nil)
				return
			}
			if ev.Y == u.browserTop {
				u.browser.handle(u, ev)
				return
			}
			if u.browser.side > 0 && ev.X >= u.browser.side {
				u.sel.begin(u.findRegion(ev.X, ev.Y), ev.X, ev.Y, clicks, u.term.Screen(), nil)
				return
			}
			p := u.browser.page()
			before := p.list.Cursor
			if p.list.Handle(ev) {
				if p.list.Cursor != before {
					p.skipHead(1)
					u.sel.begin(u.findRegion(ev.X, ev.Y), ev.X, ev.Y, 1, u.term.Screen(), nil)
					return
				}
				u.browser.handle(u, ktui.Event{Kind: ktui.EventKey, Key: ktui.KeyEnter})
				return
			}
			u.sel.begin(u.findRegion(ev.X, ev.Y), ev.X, ev.Y, clicks, u.term.Screen(), nil)
		default:
			var pending func()
			if clicks == 1 && (target == &u.composer || target == &u.transcript) {
				pending = func() { u.click(ev) }
			}
			r := u.findRegion(ev.X, ev.Y)
			u.sel.begin(r, ev.X, ev.Y, clicks, u.term.Screen(), pending)
			if u.sel.active && r.isTranscript {
				u.transcript.free = true
			}
		}
	}
}

func (u *UI) tab() {
	switch {
	case len(u.asks) > 0 && u.focus != onSheet:
		u.focus = onSheet
	case u.focus == onSheet:
		u.blurSheet()
	case u.viewer != nil || u.browser.open:
	case u.focus == onTranscript:
		u.focus = onComposer
	case len(u.transcript.items) > 0:
		u.focus = onTranscript
		u.transcript.focus()
	}
}

func (u *UI) click(ev ktui.Event) {
	for _, r := range u.transcript.rows {
		if ev.Y >= r.y && ev.Y < r.y+r.h && ev.Y < u.transcript.h && u.transcript.selectable(r.item) {
			it := u.transcript.items[r.item]
			if isStep(it.kind) {
				it.open = !it.open
			}
			u.transcript.cur = r.item
			return
		}
	}
	u.focus = onComposer
}

// interrupt is what ctrl+c does: it stops the turn, else clears the draft,
// else quits if it is pressed twice.
func (u *UI) interrupt() {
	switch {
	case u.busy && !u.stopping:
		u.stop()
		return
	case u.form != nil:
		u.form = nil
		return
	case !u.busy && !u.composer.empty() && u.target() == &u.composer:
		if u.palette {
			u.closePalette()
			return
		}
		u.remember(strings.TrimSpace(u.composer.area.Text))
		u.composer.restore(saved{})
		return
	}
	if !u.quitAt.IsZero() && u.now().Sub(u.quitAt) < 2*time.Second {
		u.quit = true
		return
	}
	u.quitAt = u.now()
	s := "ctrl+c again to quit"
	if w := u.casualties(); w != "" {
		s += ", which stops " + w
	}
	u.say(s)
}

// casualties names what does not survive that odek quits.
func (u *UI) casualties() string {
	var parts []string
	if u.busy {
		parts = append(parts, "the running turn")
	}
	if u.jobs > 0 {
		parts = append(parts, count(u.jobs, "job"))
	}
	if len(u.queue) > 0 {
		parts = append(parts, count(len(u.queue), "waiting prompt"))
	}
	return strings.Join(parts, " and ")
}

func (u *UI) askQuit() {
	w := u.casualties()
	if w == "" {
		u.quit = true
		return
	}
	u.start(&Action{Label: "quit", Confirm: "This stops " + w + ". Quit?", local: func(u *UI, _ map[string]string) { u.quit = true }}, nil)
}

func (u *UI) stop() {
	if !u.busy {
		u.warn("nothing is running")
		return
	}
	u.stopping = true
	u.hold(true) // they were written for a turn that went on
	u.dropTurnSheets()
	u.backend.Stop()
}

// openSession goes to another session, or to a new one if id is "".
func (u *UI) openSession(id string) {
	open := func(u *UI, _ map[string]string) {
		if u.busy {
			u.stop()
		}
		u.browser.open, u.viewer, u.focus = false, nil, onComposer
		u.opening, u.queue = true, nil
		u.dropTurnSheets()
		u.opens++
		u.backend.Open(u.opens, id)
	}
	var stops []string
	if u.busy {
		stops = append(stops, "the running turn")
	}
	if len(u.queue) > 0 {
		stops = append(stops, count(len(u.queue), "waiting prompt"))
	}
	if here := id != "" && id == u.session && !u.opening; !u.ready || here {
		if here {
			u.browser.open = false
			return
		}
		u.warn("odek is not ready yet")
		return
	}
	if len(stops) > 0 {
		u.start(&Action{Label: "switch session", Confirm: "This stops " + strings.Join(stops, " and ") + ". Switch?", local: open}, nil)
		return
	}
	open(u, nil)
}

// start does an action, or shows the form for what it needs to know first.
func (u *UI) start(a *Action, done func()) {
	if len(a.Fields) > 0 || a.Confirm != "" || a.Word != "" {
		u.form = newForm(a, u.now(), done)
		return
	}
	u.perform(a, nil, func(err error) {
		if err != nil {
			u.fail(err)
		} else if done != nil {
			done()
		}
	})
}

// perform does an action. Done is called at the end, with the error if there
// is one.
func (u *UI) perform(a *Action, values map[string]string, done func(error)) {
	if a.local != nil {
		a.local(u, values)
		if done != nil {
			done(nil)
		}
		return
	}
	do := a.Do
	u.async(func(ctx context.Context) func() {
		res, err := safely(func() (Result, error) { return do(ctx, values) })
		return func() {
			if done != nil {
				done(err)
			} else if err != nil {
				u.fail(err)
			}
			if err == nil {
				u.result(res)
			}
		}
	})
}

func (u *UI) result(r Result) {
	if r.Notice != "" {
		u.say(r.Notice)
	}
	if r.Copy != "" {
		u.copy(r.Copy)
	}
	if r.Doc != nil {
		u.read(*r.Doc)
	}
	if r.Prompt != "" {
		u.compose(r.Prompt, r.Resume)
	}
	if r.Ask != nil {
		u.asks = append([]sheet{newApproval(*r.Ask, u.now())}, u.asks...)
		u.focus = onSheet
	}
	if r.Open != "" || r.New {
		u.openSession(r.Open)
	}
	if r.Show != "" {
		u.show(r.Show)
	}
	if r.Reload && u.browser.open {
		u.browser.load(u)
	}
}

// show goes to a step in the transcript.
func (u *UI) show(id string) {
	t := &u.transcript
	for i, it := range t.items {
		if it.id == id {
			u.browser.open, u.viewer, u.focus = false, nil, onTranscript
			it.open = true
			t.focus()
			t.cur = i
			t.reveal(u)
			return
		}
	}
	u.warn("this step is not part of the transcript")
}

func (u *UI) read(d Doc) {
	u.sel.clear()
	u.viewer = &viewer{doc: d, back: u.viewer}
}

func (u *UI) copy(text string) {
	text = clean(text)
	if text == "" {
		return
	}
	if err := u.term.Copy(text); err != nil {
		u.fail(err)
		return
	}
	// Terminals do not tell whether they accept it.
	u.say("sent to the clipboard")
}

func (u *UI) write(name, text string) {
	u.async(func(ctx context.Context) func() {
		path, err := u.backend.Write(ctx, name, text)
		return func() {
			if err != nil {
				u.fail(err)
				return
			}
			u.say("written to " + path)
		}
	})
}

func (u *UI) setTheme(name string) {
	u.prefs.Theme, u.theme = name, themeNamed(name)
	u.savePrefs("theme: " + name)
}

func (u *UI) savePrefs(notice string) {
	u.backend.Save(u.prefs)
	u.say(notice)
	if u.browser.open && u.browser.tab == Settings {
		u.browser.load(u)
	}
}

// ask adds a sheet. It gets the keyboard only if the operator is not in the
// middle of something.
func (u *UI) ask(s sheet, must bool) {
	u.asks = append(u.asks, s)
	_, question := s.(*questionSheet) // needs an answer in words, not a key
	idle := u.form == nil && u.viewer == nil && !u.browser.open && u.composer.empty() && !u.finding &&
		(question || u.now().Sub(u.lastKey) > time.Second)
	if len(u.asks) == 1 && (idle || must && u.composer.empty()) {
		u.focus = onSheet
	}
	u.attention()
}

func (u *UI) attention() {
	if u.prefs.Notify && u.ring != nil {
		u.ring()
	}
}

func (u *UI) blurSheet() {
	if u.focus == onSheet {
		u.focus = onComposer
	}
}

func (u *UI) dropSheet(s sheet) bool {
	for i, a := range u.asks {
		if a == s {
			u.asks = append(u.asks[:i:i], u.asks[i+1:]...)
			if len(u.asks) == 0 {
				u.blurSheet()
			}
			return true
		}
	}
	return false
}

// dropTurnSheets removes the questions of a turn that is over. Those that
// were cancelled are not reported on their own.
func (u *UI) dropTurnSheets() {
	for i := len(u.asks) - 1; i >= 0; i-- {
		switch s := u.asks[i].(type) {
		case *approvalSheet:
			if !s.Keep {
				u.dropSheet(s)
			}
		case *questionSheet:
			u.dropSheet(s)
		}
	}
}

// apply takes in an event of the backend.
func (u *UI) apply(ev any) {
	t := &u.transcript
	if u.opening {
		switch e := ev.(type) {
		case Opened:
			if e.N != u.opens {
				return
			}
		case Phase, Ready, Last, Ask, Refresh, Bye:
		case Approval:
			if !e.Keep {
				return
			}
		default:
			return // of the session that is being left
		}
	}
	switch e := ev.(type) {
	case *textRun:
		k := answer
		if e.thought {
			k = thought
			u.activity = "thinking"
		} else {
			u.activity = "answering"
		}
		if it := t.last(); it != nil && it.live && it.kind != k {
			u.settle()
		}
		t.write(k, e.text, u.now())
		if u.restoring {
			t.settle()
		}
	case Phase:
		u.phase = e.Text
	case Ready:
		u.ready, u.host, u.dir, u.model, u.thinking = true, e.Host, e.Dir, e.Model, e.Thinking
		u.phase = ""
		u.pump()
	case Last:
		u.last = &e
	case Opened:
		u.opened(e)
	case Session:
		if d, ok := u.drafts[u.session]; ok && u.session == "" {
			delete(u.drafts, "")
			u.drafts[e.ID] = d
		}
		u.session, u.title = e.ID, e.Title
	case UserText:
		u.finish()
		t.add(prompt).src.WriteString(e.Text)
		u.lastPrompt = Prompt{Text: e.Text}
	case Restored:
		u.restoring = false
		u.finish()
		u.busy, u.stopping, u.activity = false, false, "" // turns of the past
		t.end()
		u.pump()
	case Started:
		u.busy, u.stopping = true, u.stopping && u.busy
		if e.Wake {
			u.began, u.activity, u.stopping = u.now(), "", false
			u.settle()
			t.add(notice).src.WriteString("woken by a background job")
		}
	case Superseded:
		u.settle()
		t.supersede(e.Reason)
		u.activity = "revising"
	case ToolCall:
		u.settle()
		it := t.add(tool)
		it.id, it.title, it.args, it.short = e.ID, oneLine(e.Name), e.Args, oneLine(e.Brief)
		if !u.restoring {
			it.begin = u.now()
			u.activity = it.title
		}
		u.late()
	case ToolResult:
		it := t.step(tool, e.ID)
		if it == nil {
			it = t.add(tool)
			it.id, it.title = e.ID, oneLine(e.Name)
		}
		it.src.Reset()
		it.src.WriteString(e.Output)
		it.status, it.shown, it.whole = cmp.Or(e.Outcome, "unknown"), "", false
		if !it.begin.IsZero() {
			if d := u.now().Sub(it.begin); d >= 2*time.Second {
				it.meta = seconds(d)
			}
		}
		if it.isDiff() {
			if added, removed := it.tint.changed(e.Output); added+removed > 0 {
				it.meta = strings.TrimSuffix(fmt.Sprintf("+%d −%d · %s", added, removed, it.meta), " · ")
			}
		}
		u.activity = "thinking"
	case Subagent:
		u.subagent(e)
		u.late()
	case Notice:
		it := t.last()
		if it != nil && it.kind == notice && it.src.String() == e.Text {
			return
		}
		u.settle()
		it = t.add(notice)
		it.bad = e.Bad
		it.src.WriteString(e.Text)
	case Activity:
		u.activity = e.Text
	case Done:
		u.finish()
		if e.Unverified {
			it := t.add(notice)
			it.bad = true
			it.src.WriteString("✗ the checks of this answer have failed")
		}
		if e.Stats != "" {
			t.add(stats).src.WriteString(e.Stats)
		}
		if u.now().Sub(u.began) > 10*time.Second {
			u.attention()
		}
	case Failed:
		u.finish()
		it := t.add(notice)
		it.bad = !e.Cancelled
		it.src.WriteString(e.Text)
		// What comes next was written for a turn that went well.
		u.hold(true)
	case Idle:
		u.finish()
		u.busy, u.stopping, u.activity = false, false, ""
		u.pump()
	case Context:
		u.context = e
	case Plan:
		u.plan = e
	case Jobs:
		u.jobs = e.Running
	case Approval:
		if u.stopping && !e.Keep {
			return
		}
		u.ask(newApproval(e, u.now()), e.Keep)
	case Question:
		if u.stopping {
			return
		}
		s := &questionSheet{Question: e}
		if e.Timeout > 0 {
			s.deadline = u.now().Add(e.Timeout)
		}
		u.ask(s, false)
	case Ask:
		u.ask(&askSheet{Ask: e}, e.Must)
	case Gone:
		u.gone(e)
	case Refresh:
		if u.browser.open && u.browser.tab == e.Tab {
			u.browser.load(u)
		}
	case Bye:
		u.quit = true
	}
}

func (u *UI) opened(e Opened) {
	if !u.opening && e.Error == "" {
		u.queue = nil // the session that they were for was deleted
	}
	u.opening = false
	u.busy, u.stopping, u.activity = false, false, ""
	if e.Error != "" {
		u.finish()
		u.hold(true)
		it := u.transcript.add(notice)
		it.bad = true
		it.src.WriteString(e.Error)
		return
	}
	if u.palette {
		u.closePalette()
	}
	c := &u.composer
	if e.ID != u.session || e.ID == "" {
		delete(u.drafts, u.session)
		// A new session takes the draft along: it may be why there is one.
		if e.ID != "" {
			if !c.empty() {
				u.drafts[u.session] = saved{c.area.Text, c.files, c.resume}
			}
			c.restore(u.drafts[e.ID])
			u.draft++
		} else {
			c.resume = nil
		}
	}
	u.dropTurnSheets()
	u.sel.clear()
	u.transcript = transcript{h: u.transcript.h}
	u.session, u.title = e.ID, e.Title
	u.restoring = true
	u.plan, u.jobs, u.context = Plan{}, 0, Context{}
	u.lastPrompt = Prompt{}
	u.find.Set("")
	u.finding = false
	if u.focus == onTranscript {
		u.focus = onComposer
	}
	for i, p := range u.browser.pages {
		if p != nil && (Tab(i) == Now || Tab(i) == Results) {
			u.browser.pages[i] = nil
		}
	}
	if u.browser.open {
		u.browser.load(u)
	}
}

func (u *UI) gone(e Gone) {
	for _, s := range u.asks {
		switch s := s.(type) {
		case *approvalSheet:
			if s.ID == e.ID {
				u.dropSheet(s)
				if e.Expired {
					u.record("denied, nobody answered in time", s.Command)
				}
				return
			}
		case *questionSheet:
			if s.ID == e.ID {
				if e.Reason != "" {
					s.sent, s.err = false, e.Reason
					return
				}
				u.dropSheet(s)
				if e.Expired {
					u.record("nobody answered in time", s.Text)
				} else if s.sent {
					u.record("answered", s.area.Text)
				}
				return
			}
		}
	}
}

// settle closes the item that text goes to.
func (u *UI) settle() {
	if it := u.transcript.last(); it != nil && it.live && it.kind == thought {
		if d := u.now().Sub(it.begin); d >= time.Second && !u.restoring {
			it.meta = seconds(d)
		}
	}
	u.transcript.settle()
}

// finish marks steps as over that nothing more can come from.
func (u *UI) finish() {
	u.settle()
	u.dropTurnSheets()
	for i := len(u.transcript.items) - 1; i >= 0; i-- {
		it := u.transcript.items[i]
		if it.kind == prompt {
			break
		}
		if (it.kind == tool || it.kind == agent) && it.status == "" {
			it.status, it.live = "interrupted", false
		}
	}
}

// late ends a step that was reported after the end of its turn: nothing would
// do so any more.
func (u *UI) late() {
	if !u.busy && !u.restoring {
		u.finish()
	}
}

func (u *UI) subagent(e Subagent) {
	it := u.transcript.step(agent, e.ID)
	if it == nil {
		u.settle()
		it = u.transcript.add(agent)
		it.id, it.title = e.ID, "agent"
		if !u.restoring {
			it.begin = u.now()
		}
	}
	if e.Goal != "" {
		it.args = e.Goal
	}
	if e.Log != "" {
		it.log = append(it.log, e.Log)
		if len(it.log) > logLines {
			it.log = append(it.log[:0:0], it.log[len(it.log)-logLines:]...)
		}
	}
	it.live = e.Status == ""
	if e.Status != "" {
		it.status = e.Status
	}
	if e.Phase != "" || e.Tool != "" || e.Step > 0 {
		it.meta = e.Phase
		if e.Step > 0 {
			it.meta = "step " + strconv.Itoa(e.Step)
		}
		if e.Tool != "" && it.live {
			it.meta += " " + e.Tool
		}
	}
	it.shown, it.whole = "", false
}

// readDetail opens the viewer on what detail returns.
func (u *UI) readDetail(detail func(context.Context) (Doc, error)) {
	u.async(func(ctx context.Context) func() {
		doc, err := detail(ctx)
		return func() {
			if err != nil {
				u.fail(err)
				return
			}
			u.read(doc)
		}
	})
}

func (u *UI) startFind(pattern string) {
	if len(u.transcript.items) == 0 {
		return
	}
	u.browser.open, u.viewer, u.focus = false, nil, onTranscript
	u.transcript.focus()
	u.find.Set(pattern)
	u.finding = pattern == ""
	if pattern != "" {
		u.findNext(-1, true)
	}
}

func (u *UI) findNext(d int, stay bool) {
	pattern := lower(u.find.Text)
	if pattern == "" {
		return
	}
	hit := func(it *item) bool {
		return strings.Contains(lower(it.title+" "+it.args), pattern) || strings.Contains(lower(it.src.String()), pattern)
	}
	t := &u.transcript
	if stay && t.selectable(t.cur) && hit(t.items[t.cur]) {
		return
	}
	n := len(t.items)
	for i := 1; i <= n; i++ {
		at := ((t.cur+d*i)%n + n) % n
		if t.selectable(at) && hit(t.items[at]) {
			t.cur = at
			t.reveal(u)
			return
		}
	}
	u.say("not found")
}

func (u *UI) handleTranscript(ev ktui.Event) {
	t := &u.transcript
	if u.finding {
		switch ev.Key {
		case ktui.KeyEsc:
			u.finding = false
			u.find.Set("")
		case ktui.KeyEnter:
			u.finding = false
		default:
			before := u.find.Text
			u.find.Handle(ev)
			if u.find.Text != before {
				u.findNext(-1, true)
			}
		}
		return
	}
	if ev.Kind == ktui.EventPaste {
		u.focus = onComposer
		u.composer.handle(u, ev)
		return
	}
	if ev.Kind != ktui.EventKey || len(t.items) == 0 {
		return
	}
	t.cur = min(t.cur, len(t.items)-1)
	it := t.items[t.cur]
	isPrompt := func(it *item) bool { return it.kind == prompt }
	switch ev.Key {
	case ktui.KeyEsc:
		if u.find.Text != "" {
			u.find.Set("")
			return
		}
		u.focus = onComposer
	case ktui.KeyUp, 'k':
		t.move(u, -1, nil)
	case ktui.KeyDown, 'j':
		t.move(u, 1, nil)
	case '[':
		t.move(u, -1, isPrompt)
	case ']':
		t.move(u, 1, isPrompt)
	case 'g', ktui.KeyHome:
		t.free, t.top, t.skip, t.cur = true, 0, 0, 0
	case 'G', ktui.KeyEnd:
		t.end()
		t.cur = len(t.items) - 1
		if !t.selectable(t.cur) && t.cur > 0 {
			t.cur--
		}
	case ktui.KeyPgUp, ktui.Ctrl | 'u':
		t.scroll(u, 2-t.h)
		u.follow()
	case ktui.KeyPgDn, ktui.Ctrl | 'd', ' ':
		t.scroll(u, t.h-2)
		u.follow()
	case ktui.KeyEnter:
		if isStep(it.kind) {
			it.open = !it.open
			return
		}
		u.readItem(it)
	case 'o':
		u.readItem(it)
	case 'y':
		u.copy(it.text())
	case ktui.Ctrl | 's':
		u.write(cmp.Or(it.title, "odek"), it.text())
	case '/', ktui.Ctrl | 'f':
		u.finding = true
		u.find.Set("")
	case '?':
		u.read(helpDoc())
	default:
		if u.find.Text != "" && (ev.Key == 'n' || ev.Key == 'N') {
			u.findNext(map[ktui.Key]int{'n': 1, 'N': -1}[ev.Key], false)
			return
		}
		if ev.Key.Rune() != 0 { // the beginning of a prompt
			u.focus = onComposer
			u.composer.handle(u, ev)
		}
	}
}

// follow keeps the cursor on something that is visible after scrolling.
func (u *UI) follow() {
	t := &u.transcript
	for i := t.top; i < len(t.items); i++ {
		if t.selectable(i) {
			t.cur = i
			return
		}
	}
}

func (u *UI) readItem(it *item) {
	title := map[kind]string{prompt: "Prompt", answer: "Answer", thought: "Reasoning", draft: "Draft", notice: "Notice"}[it.kind]
	u.read(Doc{Title: cmp.Or(title, it.title), Text: it.text(), Markdown: it.kind == answer || it.kind == draft})
	if u.find.Text != "" {
		u.viewer.find.Set(u.find.Text)
		u.viewer.drawText(u, ktui.View{W: u.w - 2}) // what Markdown shows is known only then
		u.viewer.search()
	}
}

// queueRows are the prompts that wait, at the top of the page about now.
func (u *UI) queueRows() []Row {
	if len(u.queue) == 0 {
		return nil
	}
	reload := func(u *UI) { u.browser.load(u) }
	// The queue moves on while it is looked at, so a prompt is known by what
	// it is and not by where.
	at := func(u *UI, p *Prompt) int {
		for i := range u.queue {
			if u.queue[i].id == p.id {
				return i
			}
		}
		return -1
	}
	label, held := "hold back", u.held() > 0
	if held {
		label = "send"
	}
	rows := []Row{{Head: true, Text: "Queue"}}
	for i := range u.queue {
		p := u.queue[i]
		do := func(f func(u *UI, i int)) func(*UI, map[string]string) {
			return func(u *UI, _ map[string]string) {
				if i := at(u, &p); i >= 0 {
					f(u, i)
				}
				reload(u)
			}
		}
		meta := strings.TrimSpace(p.Model + " " + p.Thinking)
		if p.held {
			meta = "held back"
		}
		rows = append(rows, Row{Key: "queue:" + strconv.Itoa(p.id), Text: p.Text, Meta: meta, Mark: "·",
			Detail: Doc{Title: "Waiting prompt", Text: p.Text}.Detail,
			Actions: []Action{
				{Key: 'e', Label: "edit", local: do(func(u *UI, i int) {
					u.queue = append(u.queue[:i:i], u.queue[i+1:]...)
					u.compose(p.Text, p.Recovery)
					u.composer.files = append(slices.Clone(u.composer.files), p.Attachments...)
				})},
				{Key: 'u', Label: "up", local: do(func(u *UI, i int) {
					if i > 0 {
						u.queue[i], u.queue[i-1] = u.queue[i-1], u.queue[i]
					}
				})},
				{Key: 'd', Label: "remove", local: do(func(u *UI, i int) { u.queue = append(u.queue[:i:i], u.queue[i+1:]...) })},
				{Key: 'p', Label: label, local: func(u *UI, _ map[string]string) {
					u.hold(!held)
					u.pump()
					reload(u)
				}},
			}})
	}
	return rows
}

// settingRows are the preferences, at the top of the page about settings.
func (u *UI) settingRows() []Row {
	p := u.prefs
	pick := func(name, label, value string, options []string, set func(u *UI, v string)) []Action {
		return []Action{{Key: ktui.KeyEnter, Label: "change", Fields: []Field{{Name: name, Label: label, Value: value, Options: options}},
			local: func(u *UI, v map[string]string) { set(u, v[name]) }}}
	}
	run := func(name string) func(u *UI, v string) {
		return func(u *UI, v string) { findCommand(name).run(u, v) }
	}
	levels := make([]string, len(thinkingLevels))
	for i, c := range thinkingLevels {
		levels[i] = c.Text
	}
	number := func(n int64) string {
		if n == 0 {
			return ""
		}
		return strconv.FormatInt(n, 10)
	}
	cost := ""
	if p.Limits.Cost > 0 {
		cost = strconv.FormatFloat(p.Limits.Cost, 'f', -1, 64)
	}
	limits := "as configured"
	if p.Limits != (Limits{}) {
		limits = "tightened"
	}
	return []Row{
		{Head: true, Text: "Preferences"},
		{Key: "theme", Text: "Theme", Meta: u.theme.name, Actions: pick("theme", "Theme", u.theme.name, themeNames(), run("theme"))},
		{Key: "notify", Text: "Ring when a turn needs you", Meta: onOff(p.Notify), Actions: []Action{{Key: ktui.KeyEnter, Label: "toggle",
			local: func(u *UI, _ map[string]string) { findCommand("notify").run(u, "") }}}},
		{Key: "model", Text: "Model", Meta: cmp.Or(p.Model, u.model), Actions: []Action{{Key: ktui.KeyEnter, Label: "choose",
			local: func(u *UI, _ map[string]string) {
				u.openPalette()
				u.composer.set("/model ")
				u.composer.complete(u)
			}}}},
		{Key: "thinking", Text: "Effort", Meta: cmp.Or(p.Thinking, u.thinking, "default"),
			Actions: pick("thinking", "Effort", cmp.Or(p.Thinking, "default"), levels, run("thinking"))},
		{Key: "limits", Text: "Limits of a turn", Meta: limits, Actions: []Action{{Key: ktui.KeyEnter, Label: "change",
			Fields: []Field{
				{Name: "seconds", Label: "Seconds", Value: number(p.Limits.Seconds), Hint: "as configured"},
				{Name: "tools", Label: "Tool calls", Value: number(p.Limits.Tools), Hint: "as configured"},
				{Name: "input", Label: "Input tokens", Value: number(p.Limits.Input), Hint: "as configured"},
				{Name: "output", Label: "Output tokens", Value: number(p.Limits.Output), Hint: "as configured"},
				{Name: "cost", Label: "US dollars", Value: cost, Hint: "as configured"},
			},
			Do: func(_ context.Context, v map[string]string) (Result, error) {
				l, err := parseLimits(v)
				if err != nil {
					return Result{}, err
				}
				u.term.Post(func() {
					u.prefs.Limits = l
					u.savePrefs("limits can only tighten what is configured")
				})
				return Result{}, nil
			}}}},
	}
}

func parseLimits(v map[string]string) (Limits, error) {
	var l Limits
	for name, to := range map[string]*int64{"seconds": &l.Seconds, "tools": &l.Tools, "input": &l.Input, "output": &l.Output} {
		s := strings.TrimSpace(v[name])
		if s == "" {
			continue
		}
		n, err := strconv.ParseInt(s, 10, 64)
		if err != nil || n <= 0 {
			return l, fmt.Errorf("%s: %q is not a positive number", name, clip(s, 20))
		}
		*to = n
	}
	if s := strings.TrimSpace(v["cost"]); s != "" {
		n, err := strconv.ParseFloat(s, 64)
		if err != nil || !(n > 0 && n < 1e9) {
			return l, fmt.Errorf("cost: %q is not a positive number", clip(s, 20))
		}
		l.Cost = n
	}
	return l, nil
}
