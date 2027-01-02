package tui

import (
	"cmp"
	"context"
	"fmt"
	"strconv"
	"strings"
	"time"

	ktui "github.com/BackendStack21/kTerminalUI"
)

// sheet is a panel above the composer that asks for something.
type sheet interface {
	draw(u *UI, v ktui.View, focus bool)
	height(u *UI, w int) int
	handle(u *UI, ev ktui.Event)
	hints() string
}

// What makes an approval count. It has to be about what the operator has
// read, so the sheet is armed only after all of its lines were on the screen,
// it had the keyboard, and got no key for a while: a key that was
// meant for something else cannot be an answer, and neither can text that is
// pasted or typed by a program.
const (
	armAfter    = 750 * time.Millisecond
	armFriction = 1500 * time.Millisecond
	minSheet    = 40                     // columns, for all that has to be said
	holdFor     = 40 * time.Millisecond  // keys that come together are no answer
	typeAtLeast = 300 * time.Millisecond // and nobody types a word faster
)

// calm measures for how long a sheet has been in sight without input. Drawing
// it is not enough: a key that came before the frame has reached the terminal
// is only read after that. What is posted while drawing arrives later still.
type calm struct {
	since time.Time // zero as long as it has not begun
	round int       // counts the attempts to begin
	wait  bool
}

func (c *calm) begin(u *UI) {
	if c.wait || !c.since.IsZero() {
		return
	}
	c.wait = true
	c.round++
	round := c.round
	u.term.Post(func() {
		if c.wait && c.round == round {
			c.wait, c.since = false, u.now()
		}
	})
}

func (c *calm) end() { c.wait, c.since = false, time.Time{} }

// lasts reports whether it has gone on for d, and asks for a frame when that
// will be the case.
func (c *calm) lasts(u *UI, d time.Duration) bool {
	if c.since.IsZero() {
		return false
	}
	left := d - u.now().Sub(c.since)
	if left > 0 {
		u.after(left)
	}
	return left <= 0
}

type approvalSheet struct {
	Approval
	calm
	deadline time.Time
	seen     bool // all lines were on the screen
	read     int  // that many were, without a gap
	page     int  // how many fit
	size     [2]int
	text     string
	lines    []commandLine
	top      int
	word     ktui.Input
	typed    time.Time // when the word was begun
	held     string    // an answer that waits for whether other keys follow
	heldAt   time.Time
}

// commandLine is a part of the command, or of what is said about it, that fits
// on the screen. If it continues a line that does not, that is marked, so that
// a long line cannot pass for several.
type commandLine struct {
	mark string
	text string
}

// The marks of what is not the command. No command can imitate them, as each
// of its lines has one of its own.
const (
	markLine  = "│"
	markMore  = "↪"
	markFact  = "!"
	markClaim = " "
)

func newApproval(a Approval, now time.Time) *approvalSheet {
	s := &approvalSheet{Approval: a}
	if a.Timeout > 0 {
		s.deadline = now.Add(a.Timeout)
	}
	s.text = strings.TrimRight(a.Command, "\n")
	return s
}

func (s *approvalSheet) quiet() time.Duration {
	if s.Friction {
		return armFriction
	}
	return armAfter
}

func (s *approvalSheet) armed(u *UI) bool { return s.seen && s.lasts(u, s.quiet()) }

func (s *approvalSheet) disarm() {
	s.end()
	s.held = ""
	s.word.Set("")
}

func (s *approvalSheet) wrap(w int) {
	s.lines = s.lines[:0]
	add := func(line, mark, more string) {
		for {
			part, rest := ktui.Wrap(line, max(w, 1))
			s.lines = append(s.lines, commandLine{mark, part})
			if rest == "" {
				return
			}
			line, mark = rest, more
		}
	}
	for line := range strings.SplitSeq(s.text, "\n") {
		add(line, markLine, markMore)
	}
	if s.Fact != "" {
		add(oneLine(s.Fact), markFact, markFact)
	}
	if s.Explanation != "" {
		// What the agent says about it must not look like a fact.
		add("agent's explanation, not verified: "+oneLine(s.Explanation), markClaim, markClaim)
	}
}

// reasons returns how many lines the reason takes.
func (s *approvalSheet) reasons(w int) int {
	if s.Reason == "" {
		return 0
	}
	return min(ktui.View{W: max(w-2, 1)}.Text(ktui.Style{}, s.Reason, 0), 3)
}

// height is what it takes to show everything, up to half of the screen.
func (s *approvalSheet) height(u *UI, w int) int {
	s.wrap(w - 4)
	fixed := 3 + s.reasons(w) // the title, the place and the keys
	return fixed + min(len(s.lines), max(3, u.h/2-fixed))
}

func (s *approvalSheet) draw(u *UI, v ktui.View, focus bool) {
	th, now := u.theme, u.now()
	if size := [2]int{v.W, v.H}; size != s.size {
		s.size, s.seen, s.read = size, false, 0
		s.disarm()
	}
	if !focus {
		s.disarm()
		s.word.Set("")
	}
	title := v.CutTop(1)
	right := ""
	if n := len(u.asks); n > 1 {
		right = "1 of " + strconv.Itoa(n) + " · "
	}
	if left := s.deadline.Sub(now); !s.deadline.IsZero() {
		right += seconds(max(left, 0)+time.Second-1) + " "
		u.after(max(left%time.Second, 50*time.Millisecond))
	}
	title.PrintRight(0, th.quiet, right)
	title = title.Sub(0, 0, title.W-ktui.Width(right)-1, 1)
	x := title.Print(0, 0, th.bad, "! ")
	x = title.Print(x, 0, th.strong, s.Title)
	if s.Risk != "" {
		title.PrintFit(x+2, 0, th.bad, s.Risk)
	}
	reasonRows := min(s.reasons(v.W), max(v.H-3, 0))
	if reasonRows > 0 { // the command comes first
		v.CutTop(reasonRows).Inset(2, 0).Text(th.quiet, s.Reason, 0)
	}

	keys := v.CutBottom(1)
	where := v.CutBottom(1)
	cmdTop := u.sheetTop + 2 + reasonRows
	cmdBottom := cmdTop + v.H
	u.addRegion(region{x0: 5, hitX0: 3, y0: cmdTop, x1: max(u.w-1, 5), y1: cmdBottom, joinMark: '↪'})
	if cmdTop > u.sheetTop+1 {
		u.addRegion(region{x0: 1, hitX0: 1, y0: u.sheetTop + 1, x1: max(u.w-1, 1), y1: cmdTop})
	}
	s.wrap(v.W - 4)
	s.page = v.H
	s.top = s.within(s.top)
	end := v.H > 0 && s.top+v.H >= len(s.lines)
	fits := v.W >= minSheet
	if fits && v.H > 0 {
		s.read = max(s.read, s.top+v.H)
		s.seen = s.read >= len(s.lines)
	}
	if s.seen && focus {
		s.begin(u)
	}
	for y := range min(v.H, len(s.lines)-s.top) {
		line, st := s.lines[s.top+y], th.text
		switch line.mark {
		case markFact:
			st = th.strong
		case markClaim:
			st = th.quiet
		}
		v.Print(2, y, th.bad, line.mark)
		v.Print(4, y, st, line.text)
		for _, span := range foreign(line.text, th.mark) {
			v.Print(4+ktui.Width(line.text[:span.From]), y, th.mark, line.text[span.From:span.To])
		}
	}
	facts := fmt.Sprintf("%s · %s, %d bytes", cmp.Or(s.Where, "this computer"), count(strings.Count(s.text, "\n")+1, "line"), len(s.text))
	if !end {
		facts = "↓ more below, read to the end · " + facts
	}
	where.PrintFit(2, 0, th.quiet, facts)

	if s.held != "" {
		// Always schedule a follow-up tick while held (u.after clamps <=0 to a
		// short non-zero delay) so a mid-frame expiry between settleHeldApproval
		// and draw can never leave the sheet frozen waiting for another event.
		u.after(holdFor - now.Sub(s.heldAt))
	}
	keys.CutLeft(2)
	st := th.quiet
	switch {
	case !fits:
		keys.PrintFit(0, 0, th.accent, "too narrow to decide")
		return
	case !focus:
		keys.PrintFit(0, 0, th.accent, "tab to decide")
		return
	case s.Typed && s.seen:
		x = keys.Print(0, 0, th.text, "type ")
		x = keys.Print(x, 0, th.strong, "approve")
		x = keys.Print(x, 0, th.text, " and enter: ")
		s.word.Limit = 10
		s.word.Draw(keys.Sub(x, 0, 12, 1), true)
		keys.PrintFit(x+13, 0, th.quiet, "esc later · ctrl+x deny")
		s.armed(u)
		return
	case s.armed(u):
		st = th.text
	}
	yes := "y approve once   "
	if s.Keep {
		yes = "y approve   "
	}
	x = keys.Print(0, 0, st, yes)
	if s.trustable() {
		x = keys.Print(x, 0, st, "t "+cmp.Or(s.Trust, "trust "+s.Risk+" in this session")+"   ")
	}
	keys.PrintFit(x, 0, th.text, "n deny   esc later")
}

func (s *approvalSheet) trustable() bool { return s.AllowTrust && !s.Typed }

func (s *approvalSheet) hints() string { return "↑↓ read" }

func (s *approvalSheet) handle(u *UI, ev ktui.Event) {
	now := u.now()
	if ev.Kind == ktui.EventMouse {
		if ev.Key == ktui.WheelUp || ev.Key == ktui.WheelDown {
			s.scroll(ev.Key)
			s.disarm()
		}
		return // a click is no answer
	}
	if ev.Kind == ktui.EventPaste {
		s.disarm()
		s.word.Set("")
		return
	}
	if ev.Kind != ktui.EventKey {
		return
	}
	armed := s.armed(u)
	switch ev.Key {
	case ktui.KeyEsc:
		s.word.Set("")
		s.disarm()
		u.blurSheet()
		return
	case ktui.Ctrl | 'x':
		if s.Typed {
			u.settleApproval(s, "deny")
			return
		}
	}
	if s.Typed {
		ready := s.seen && s.size[0] >= minSheet
		switch {
		case ev.Key == ktui.KeyEnter:
			if ready && s.word.Text == "approve" && now.Sub(s.typed) >= typeAtLeast {
				u.settleApproval(s, "approve")
				return
			}
			s.word.Set("")
		case ev.Key.Rune() != 0 && s.word.Text == "":
			if ready && armed {
				s.typed = now
				s.word.Handle(ev)
				return
			}
		case ev.Key.Rune() != 0 || ev.Key == ktui.KeyBackspace:
			if ready && s.word.Text != "" {
				s.word.Handle(ev)
			}
			return
		}
	} else if armed {
		switch ev.Key {
		case 'y':
			s.held, s.heldAt = "approve", now
		case 't':
			if s.trustable() {
				s.held, s.heldAt = "trust", now
			}
		case 'n':
			s.held, s.heldAt = "deny", now
		}
		if s.held != "" {
			return
		}
	}
	s.scroll(ktui.Vi(ev).Key)
	s.disarm()
}

func (s *approvalSheet) scroll(k ktui.Key) {
	switch k {
	case ktui.KeyUp, ktui.WheelUp:
		s.top--
	case ktui.KeyDown, ktui.WheelDown:
		s.top++
	case ktui.KeyPgUp:
		s.top -= max(s.page-1, 1)
	case ktui.KeyPgDn, ' ':
		s.top += max(s.page-1, 1)
	case ktui.KeyHome:
		s.top = 0
	case ktui.KeyEnd:
		s.top = len(s.lines)
	}
	s.top = s.within(s.top)
}

// within limits a position to where the text ends, and until all of it was on
// the screen to where the next lines are new: no key skips any.
func (s *approvalSheet) within(top int) int {
	top = min(top, len(s.lines)-s.page)
	if !s.seen {
		top = min(top, s.read)
	}
	return max(top, 0)
}

// settleHeldApproval settles any front approval whose hold window elapsed
// before the frame is drawn so dismissed sheets never render half-drawn.
func (u *UI) settleHeldApproval() {
	for len(u.asks) > 0 {
		s, ok := u.asks[0].(*approvalSheet)
		if !ok || s.held == "" || u.now().Sub(s.heldAt) < holdFor {
			return
		}
		u.settleApproval(s, s.held)
	}
}

// settleApproval gives the answer, once, and goes on to the next question.
func (u *UI) settleApproval(s *approvalSheet, action string) {
	if !u.dropSheet(s) {
		return
	}
	if s.Answer != nil {
		s.Answer(action)
	}
	if do := s.Do; do != nil && action != "deny" {
		u.perform(&Action{Do: func(ctx context.Context, _ map[string]string) (Result, error) { return do(ctx) }}, nil, nil)
	}
	what := map[string]string{"approve": "approved", "trust": "trusted " + s.Risk, "deny": "denied"}[action]
	if s.Keep {
		u.say(what) // it does not belong to the conversation
		return
	}
	// It belongs to the step that asked, if that can be told.
	command := oneLine(s.Command)
	for i := len(u.transcript.items) - 1; i >= 0; i-- {
		it := u.transcript.items[i]
		if it.kind == prompt {
			break
		}
		if it.kind == tool && it.status == "" && it.said == "" && command != "" && strings.HasPrefix(oneLine(it.args), command) {
			it.said = what
			return
		}
	}
	u.record(what, s.Command)
}

// record leaves a trace of a decision in the transcript.
func (u *UI) record(what, about string) {
	it := u.transcript.add(notice)
	it.src.WriteString(what + " · " + clip(oneLine(about), 120))
}

// questionSheet asks for an answer in words.
type questionSheet struct {
	Question
	deadline time.Time
	area     ktui.TextArea
	err      string
	sent     bool
}

func (s *questionSheet) lines(w int) int {
	return ktui.View{W: max(w-2, 1)}.Text(ktui.Style{}, s.Text, 0)
}

func (s *questionSheet) height(u *UI, w int) int {
	return min(s.lines(w), max(2, u.h/3)) + 2 + min(max(s.area.Lines(w-4), 1), 6)
}

func (s *questionSheet) draw(u *UI, v ktui.View, focus bool) {
	th := u.theme
	title := v.CutTop(1)
	if left := s.deadline.Sub(u.now()); !s.deadline.IsZero() {
		title.PrintRight(0, th.quiet, seconds(max(left, 0)+time.Second-1)+" ")
		u.after(max(left%time.Second, 50*time.Millisecond))
	}
	title.PrintFit(title.Print(0, 0, th.accent, "? "), 0, th.strong, "odek asks")
	foot := v.CutBottom(1)
	in := v.CutBottom(min(max(s.area.Lines(v.W-4), 1), 6))
	textTop := u.sheetTop + 2
	u.addRegion(region{x0: 3, hitX0: 1, y0: textTop, x1: max(u.w-1, 3), y1: textTop + v.H})
	v.CutLeft(2)
	n := s.lines(v.W + 2)
	v.Text(th.text, s.Text, 0)
	if n > v.H && v.H > 0 {
		v.Sub(0, v.H-1, v.W, 1).PrintFit(0, 0, th.accent, "… ctrl+o to read all")
	}
	in.Print(2, 0, th.accent, "›")
	in.CutLeft(4)
	s.area.Limit = 32000
	s.area.Hint = "Your answer"
	s.area.Draw(in, focus)
	switch {
	case s.err != "":
		foot.PrintFit(2, 0, th.bad, s.err)
	case focus:
		foot.PrintFit(2, 0, th.quiet, "enter answer · ctrl+x skip · esc later")
	default:
		foot.PrintFit(2, 0, th.accent, "tab to answer")
	}
}

func (s *questionSheet) hints() string { return "" }

func (s *questionSheet) handle(u *UI, ev ktui.Event) {
	switch ev.Key {
	case ktui.KeyEnter:
		if strings.TrimSpace(s.area.Text) != "" && !s.sent {
			s.sent = true
			s.Answer(s.area.Text, false)
			u.say("answer sent")
		}
	case ktui.Ctrl | 'x':
		if u.dropSheet(s) {
			s.Answer("", true)
			u.record("skipped the question", s.Text)
		}
	case ktui.Ctrl | 'o':
		u.blurSheet() // for the keys that scroll
		u.read(Doc{Title: "Question", Text: s.Text})
		u.viewer.from = s
	case ktui.KeyEsc:
		u.blurSheet()
	case ktui.Ctrl | 'j', ktui.Alt | ktui.KeyEnter, ktui.Shift | ktui.KeyEnter:
		s.area.Handle(ktui.Event{Kind: ktui.EventKey, Key: ktui.KeyEnter})
	default:
		s.area.Handle(ev)
		s.err = ""
	}
}

// askSheet shows a text and the actions to choose from.
type askSheet struct {
	Ask
	calm
	view ktui.Viewport
}

// askAfter is how long keys may still have been meant for something else.
const askAfter = 400 * time.Millisecond

func (s *askSheet) height(u *UI, w int) int {
	s.view.Wrap = true
	s.view.Draw(ktui.View{W: max(w-2, 1)}, s.Text)
	return 2 + min(s.view.Lines(), max(2, u.h/3))
}

func (s *askSheet) draw(u *UI, v ktui.View, focus bool) {
	th := u.theme
	title := v.CutTop(1)
	title.PrintFit(title.Print(0, 0, th.accent, "! "), 0, th.strong, s.Title)
	foot := v.CutBottom(1)
	u.addRegion(region{x0: 3, hitX0: 1, y0: u.sheetTop + 2, x1: max(u.w-1, 3), y1: u.sheetTop + 2 + v.H})
	v.CutLeft(2)
	s.view.Draw(v, s.Text)
	if !focus {
		s.end()
		foot.PrintFit(2, 0, th.accent, "tab to decide")
		return
	}
	s.begin(u)
	x := drawActions(foot, 2, th, s.Actions)
	if !s.view.AtEnd() {
		foot.PrintFit(x, 0, th.accent, "↓ more")
	}
}

func (s *askSheet) hints() string { return "" }

func (s *askSheet) handle(u *UI, ev ktui.Event) {
	if ev.Key == ktui.KeyEsc {
		if s.Must {
			u.blurSheet()
		} else {
			u.dropSheet(s)
		}
		return
	}
	calm := s.lasts(u, askAfter)
	if ev.Kind != ktui.EventMouse {
		s.end()
	}
	for i := range s.Actions {
		if a := &s.Actions[i]; calm && ev.Kind == ktui.EventKey && ev.Key == a.Key {
			u.start(a, func() { u.dropSheet(s) })
			return
		}
	}
	if ev.Kind == ktui.EventPaste || ev.Kind == ktui.EventKey && ev.Key.Rune() != 0 {
		// Somebody is writing a prompt, which can wait until this is settled.
		u.blurSheet()
		if u.target() == &u.composer {
			u.composer.handle(u, ev)
		}
		return
	}
	s.view.Handle(ev)
}

// drawActions lists actions with their keys and returns where that ends.
func drawActions(v ktui.View, x int, th *theme, actions []Action) int {
	for i := range actions {
		if a := &actions[i]; a.Label != "" {
			if x+ktui.Width(a.Key.String())+ktui.Width(a.Label)+1 > v.W {
				return x
			}
			x = v.Print(x, 0, th.text, a.Key.String())
			x = v.Print(x+1, 0, th.quiet, a.Label) + 2
		}
	}
	return x
}

// form asks for the values that an action needs, or whether it is meant.
type form struct {
	title  string
	action *Action
	begun  time.Time
	inputs []*fieldInput
	cur    int
	word   ktui.Input
	err    string
	busy   bool
	done   func()
}

const confirmAfter = 150 * time.Millisecond

type fieldInput struct {
	Field
	line ktui.Input
	area ktui.TextArea
}

func (f *fieldInput) value() string {
	if f.Lines {
		return f.area.Text
	}
	return f.line.Text
}

func newForm(a *Action, now time.Time, done func()) *form {
	f := &form{title: a.Label, action: a, begun: now, done: done}
	for _, fd := range a.Fields {
		in := &fieldInput{Field: fd}
		if fd.Lines {
			in.area.Text, in.area.Pos, in.area.Hint = fd.Value, len(fd.Value), fd.Hint
		} else {
			in.line.Set(fd.Value)
			in.line.Hint = fd.Hint
		}
		f.inputs = append(f.inputs, in)
	}
	return f
}

func (f *form) fieldRows(in *fieldInput, w int) int {
	if in.Lines {
		return min(max(in.area.Lines(w), 1), 5)
	}
	return 1
}

func (f *form) labelWidth() int {
	w := 0
	for _, in := range f.inputs {
		w = max(w, ktui.Width(in.Label))
	}
	return w + 4
}

func (f *form) height(u *UI, w int) int {
	n := 2
	for _, in := range f.inputs {
		n += f.fieldRows(in, w-f.labelWidth())
	}
	if f.action.Word != "" || f.action.Confirm != "" {
		n++
	}
	return n
}

func (f *form) draw(u *UI, v ktui.View, focus bool) {
	th := u.theme
	v.CutTop(1).PrintFit(0, 0, th.strong, f.title)
	foot := v.CutBottom(1)
	lw := f.labelWidth()
	for i, in := range f.inputs {
		r := v.CutTop(f.fieldRows(in, v.W-lw))
		on := focus && i == f.cur
		st := th.quiet
		if on {
			st = th.accent
		}
		r.CutLeft(lw).PrintFit(2, 0, st, in.Label)
		switch {
		case in.Options != nil:
			s := in.line.Text
			if s == "" {
				s = "as configured"
			}
			x := r.Print(0, 0, st, "‹ ")
			x = r.Print(x, 0, th.text, s)
			r.Print(x, 0, st, " ›")
		case in.Lines:
			in.area.Draw(r, on)
		default:
			in.line.Draw(r, on)
		}
	}
	switch {
	case f.action.Word != "":
		r := v.CutTop(1)
		x := r.Print(2, 0, th.text, f.action.Confirm+" Type ")
		x = r.Print(x, 0, th.strong, f.action.Word)
		x = r.Print(x, 0, th.text, ": ")
		f.word.Draw(r.Sub(x, 0, r.W-x, 1), focus && f.cur == len(f.inputs))
	case f.action.Confirm != "":
		v.CutTop(1).PrintFit(2, 0, th.text, f.action.Confirm)
	}
	switch {
	case f.busy:
		foot.PrintFit(2, 0, th.quiet, u.spin()+" working")
	case f.err != "":
		foot.PrintFit(2, 0, th.bad, f.err)
	case f.action.Confirm != "" && f.action.Word == "":
		foot.PrintFit(2, 0, th.quiet, "y yes · esc no")
	case len(f.inputs) > 1:
		foot.PrintFit(2, 0, th.quiet, "enter save · tab next field · esc cancel")
	default:
		foot.PrintFit(2, 0, th.quiet, "enter ok · esc cancel")
	}
}

func (f *form) hints() string { return "" }

func (f *form) mouseDown(ev ktui.Event, clicks int, drag **ktui.TextArea) bool {
	if f.busy {
		return false
	}
	for i, in := range f.inputs {
		switch {
		case in.Options != nil:
		case in.Lines:
			if in.area.Handle(ev) {
				f.cur = i
				*drag = &in.area
				switch clicks {
				case 2:
					selectAreaWord(&in.area)
				case 3:
					selectAreaLine(&in.area)
				}
				return true
			}
		default:
			if in.line.Handle(ev) {
				f.cur = i
				return true
			}
		}
	}
	if f.action.Word != "" && f.word.Handle(ev) {
		f.cur = len(f.inputs)
		return true
	}
	return false
}

func (f *form) handle(u *UI, ev ktui.Event) {
	if ev.Key == ktui.KeyEsc {
		u.form = nil
		return
	}
	if f.busy {
		return
	}
	n := len(f.inputs)
	if f.action.Word != "" {
		n++
	}
	switch ev.Key {
	case ktui.KeyTab, ktui.Shift | ktui.KeyTab:
		if n > 0 {
			d := 1
			if ev.Key != ktui.KeyTab {
				d = n - 1
			}
			f.cur = (f.cur + d) % n
		}
		return
	case ktui.KeyEnter:
		if f.action.Word != "" {
			if f.word.Text != f.action.Word {
				f.err = "type " + f.action.Word + " to confirm"
				f.cur = len(f.inputs)
				return
			}
		} else if f.action.Confirm != "" {
			return
		}
		f.submit(u)
		return
	}
	if n == 0 {
		// Words that were typed in the wrong place must not confirm anything.
		switch {
		case ev.Kind != ktui.EventKey || u.now().Sub(f.begun) < confirmAfter:
		case ev.Key == 'y':
			f.submit(u)
		default:
			u.form = nil
		}
		return
	}
	f.err = ""
	if f.cur >= len(f.inputs) {
		if f.action.Word != "" {
			f.word.Handle(ev)
		}
		return
	}
	in := f.inputs[f.cur]
	switch {
	case in.Options != nil:
		d := 0
		switch ev.Key {
		case ktui.KeyRight, ' ', 'l':
			d = 1
		case ktui.KeyLeft, 'h':
			d = len(in.Options) - 1
		}
		for i, o := range in.Options {
			if o == in.line.Text {
				in.line.Text = in.Options[(i+d)%len(in.Options)]
				return
			}
		}
		in.line.Text = in.Options[0]
	case in.Lines:
		if ev.Key == ktui.Ctrl|'j' || ev.Key == ktui.Alt|ktui.KeyEnter || ev.Key == ktui.Shift|ktui.KeyEnter {
			ev.Key = ktui.KeyEnter
		}
		in.area.Handle(ev)
	default:
		if !in.line.Handle(ev) && (ev.Key == ktui.KeyUp || ev.Key == ktui.KeyDown) {
			d := 1
			if ev.Key == ktui.KeyUp {
				d = n - 1
			}
			f.cur = (f.cur + d) % n
		}
	}
}

func (f *form) submit(u *UI) {
	values := map[string]string{}
	for _, in := range f.inputs {
		values[in.Name] = in.value()
	}
	f.busy, f.err = true, ""
	u.perform(f.action, values, func(err error) {
		if err != nil {
			f.busy, f.err = false, err.Error()
			for i, in := range f.inputs {
				if strings.HasPrefix(f.err, in.Name+":") {
					f.cur = i
				}
			}
			return
		}
		if u.form == f {
			u.form = nil
		}
		if f.done != nil {
			f.done()
		}
	})
}
