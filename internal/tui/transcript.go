package tui

import (
	"strconv"
	"strings"
	"time"

	ktui "github.com/BackendStack21/kTerminalUI"
)

type kind uint8

const (
	prompt kind = iota
	answer
	thought
	draft // an answer that was replaced
	tool
	agent
	notice
	stats
)

const (
	gutter    = 2   // columns left of the text
	textWidth = 100 // longer lines are hard to read
	preview   = 12  // lines of an opened step
	logLines  = 200 // kept of a sub-agent
)

// item is a part of the transcript. Its text is laid out by a widget that
// remembers how, so drawing it again costs next to nothing.
type item struct {
	kind   kind
	src    strings.Builder
	open   bool
	live   bool // more is coming
	bad    bool
	id     string
	title  string
	args   string
	short  string // what a step is about, if that is not the first line of args
	meta   string
	said   string // what the operator decided about it
	status string // of a step: "" while it runs
	begin  time.Time

	md    ktui.Markdown // of an answer
	plain ktui.Viewport // of anything else
	shown string        // the part of src that was laid out last
	whole bool          // shown is all of src, which will not grow
	next  time.Time     // when to do that again
	log   []string
	tint  tint
}

// transcript is a list of items that is laid out from an anchor: the first
// visible item and how many of its lines are hidden above the view. Nothing
// out of sight has to be measured, so its length does not matter, and what is
// at the top stays there when the width changes.
type transcript struct {
	items  []*item
	top    int
	skip   int
	free   bool // the operator scrolled away from the end
	unseen int  // items added since then
	cur    int
	rows   []row // what the last frame shows
	h      int
}

type row struct{ item, y, h int }

func (t *transcript) add(k kind) *item {
	it := &item{kind: k}
	t.items = append(t.items, it)
	if t.free {
		t.unseen++
	}
	return it
}

func (t *transcript) last() *item {
	if len(t.items) == 0 {
		return nil
	}
	return t.items[len(t.items)-1]
}

// settle marks the item that text was added to as complete.
func (t *transcript) settle() {
	if it := t.last(); it != nil {
		it.live = false
	}
}

// write adds text to the last item if it is a live one of that kind, or to a
// new one.
func (t *transcript) write(k kind, text []byte, now time.Time) {
	it := t.last()
	if it == nil || it.kind != k || !it.live {
		if len(strings.TrimSpace(string(text))) == 0 {
			return
		}
		t.settle()
		it = t.add(k)
		it.live, it.begin = true, now
	}
	it.src.Write(text)
}

// supersede folds the answer that was streamed since the last step.
func (t *transcript) supersede(reason string) {
	for i := len(t.items) - 1; i >= 0; i-- {
		switch it := t.items[i]; it.kind {
		case answer:
			it.kind, it.live, it.title = draft, false, reason
		case prompt, tool, agent, thought, draft:
			return
		}
	}
}

func (t *transcript) step(k kind, id string) *item {
	if id == "" {
		return nil
	}
	for i := len(t.items) - 1; i >= 0; i-- {
		if it := t.items[i]; it.kind == k && it.id == id {
			return it
		}
	}
	return nil
}

func (t *transcript) end() { t.free, t.unseen = false, 0 }

// scroll moves the view by d lines.
func (t *transcript) scroll(u *UI, d int) {
	if d < 0 {
		t.free = true
	}
	w := u.transcriptWidth
	t.skip += d
	for t.skip < 0 && t.top > 0 {
		t.top--
		t.skip += t.height(u, t.top, w)
	}
	t.skip = max(t.skip, 0)
	for t.top < len(t.items)-1 {
		h := t.height(u, t.top, w)
		if t.skip < h {
			break
		}
		t.skip -= h
		t.top++
	}
	if top, skip := t.bottom(u, w, t.h); t.top > top || t.top == top && t.skip >= skip {
		t.end() // also when there is nothing to scroll
	}
}

// bottom returns the anchor that shows the end.
func (t *transcript) bottom(u *UI, w, h int) (top, skip int) {
	for i := len(t.items) - 1; i >= 0; i-- {
		ih := t.height(u, i, w)
		if ih >= h {
			return i, ih - h
		}
		h -= ih
	}
	return 0, 0
}

func (t *transcript) selectable(i int) bool {
	return i >= 0 && i < len(t.items) && t.items[i].kind != stats
}

// move puts the cursor on the next item in direction d. An item that extends
// beyond the view is scrolled through first.
func (t *transcript) move(u *UI, d int, want func(*item) bool) {
	if want == nil {
		for _, r := range t.rows {
			if r.item == t.cur && (d > 0 && r.y+r.h > t.h || d < 0 && r.y < 0) {
				t.scroll(u, 3*d)
				return
			}
		}
	}
	for i := t.cur + d; i >= 0 && i < len(t.items); i += d {
		if t.selectable(i) && (want == nil || want(t.items[i])) {
			t.cur = i
			t.reveal(u)
			return
		}
	}
	if d > 0 {
		t.end()
	} else {
		t.free, t.top, t.skip = true, 0, 0
	}
}

// reveal scrolls as little as possible to show the item at the cursor.
func (t *transcript) reveal(u *UI) {
	for _, r := range t.rows {
		if r.item == t.cur {
			switch {
			case r.y < 0 || r.h > t.h:
				t.scroll(u, r.y)
			case r.y+r.h > t.h:
				t.scroll(u, r.y+r.h-t.h)
			}
			return
		}
	}
	first := len(t.rows) == 0 || t.cur < t.rows[0].item
	t.free, t.top, t.skip = true, t.cur, 0
	if !first {
		t.scroll(u, min(0, t.height(u, t.cur, u.transcriptWidth)-t.h))
	}
	t.scroll(u, 0)
	if top, skip := t.bottom(u, u.transcriptWidth, t.h); t.top > top || t.top == top && t.skip >= skip {
		t.end()
	}
}

// focus puts the cursor on the last visible item that has something to it.
func (t *transcript) focus() {
	for i := len(t.rows) - 1; i >= 0; i-- {
		if t.selectable(t.rows[i].item) {
			t.cur = t.rows[i].item
			return
		}
	}
}

func (t *transcript) draw(u *UI, v ktui.View, focus bool) {
	t.h = v.H
	u.transcriptWidth = v.W
	if v.H <= 0 || v.W <= 0 {
		t.rows = t.rows[:0]
		return
	}
	if !t.free {
		t.top, t.skip = t.bottom(u, v.W, v.H)
	}
	t.top = min(t.top, max(0, len(t.items)-1))
	t.rows = t.rows[:0]
	y := -t.skip
	for i := t.top; i < len(t.items) && y < v.H; i++ {
		h := t.height(u, i, v.W)
		skip := max(0, -y)
		if skip < h {
			t.drawItem(u, v.Sub(0, max(y, 0), v.W, v.H-max(y, 0)), i, skip, focus && i == t.cur)
			t.rows = append(t.rows, row{i, y, h})
		} else if i == t.top {
			// It became shorter than what is scrolled past.
			t.skip = 0
			t.drawItem(u, v, i, 0, focus && i == t.cur)
			t.rows = append(t.rows, row{i, 0, h})
			y = h
			continue
		}
		y += h
	}
}

func isStep(k kind) bool { return k == thought || k == tool || k == agent || k == draft }

// gap returns the number of blank lines above an item. Steps form a block.
func (t *transcript) gap(i int) int {
	k := t.items[i].kind
	if i == 0 || k == stats || k == t.items[i-1].kind && k == notice || isStep(k) && isStep(t.items[i-1].kind) {
		return 0
	}
	return 1
}

func (t *transcript) height(u *UI, i, w int) int {
	it := t.items[i]
	return t.gap(i) + it.head() + it.body(u, ktui.View{W: w - gutter}, 0)
}

func (t *transcript) drawItem(u *UI, v ktui.View, i, skip int, cur bool) {
	it, th := t.items[i], u.theme
	gap := t.gap(i)
	if skip < gap {
		v.CutTop(gap - skip)
		skip = 0
	} else {
		skip -= gap
	}
	margin := v.CutLeft(gutter)
	if it.kind == prompt && skip == 0 {
		margin.Print(0, 0, th.accent, "›")
	}
	headed := it.head() > 0 && skip == 0
	if it.head() > 0 {
		if headed {
			it.drawHead(u, v.CutTop(1), margin, cur)
		} else {
			skip--
		}
	}
	if cur {
		// The bar covers the item as far as it is visible.
		h := t.height(u, i, v.W+gutter) - gap - it.head() - skip
		if headed {
			h++
		}
		for y := 0; y < min(h, margin.H); y++ {
			margin.Print(0, y, th.accent, "▎")
		}
	}
	it.body(u, v, skip)
}

func (it *item) head() int {
	if isStep(it.kind) {
		return 1
	}
	return 0
}

func (it *item) drawHead(u *UI, v, margin ktui.View, cur bool) {
	th := u.theme
	mark, st := "✓", th.quiet
	title := it.title
	switch it.kind {
	case thought:
		mark, title = "∙", "thought"
		if it.live {
			title = "thinking"
		}
	case draft:
		mark, title = "⋯", "draft revised"
		if it.title != "" {
			title += " · " + it.title
		}
	default:
		switch it.status {
		case "":
			mark, st = u.spin(), th.accent
		case "completed", "done", "success", "ok":
		case "denied", "cancelled", "interrupted", "skipped", "killed", "stopped":
			mark = "⊘"
		case "unknown":
			mark = "·"
		default:
			mark, st = "✗", th.bad
		}
	}
	x := v.Print(0, 0, st, mark) + 1
	name := th.quiet
	if cur {
		name = th.text
	}
	x = v.Print(x, 0, name, title)
	meta := it.meta
	if it.status == "" && !it.begin.IsZero() && (it.kind == tool || it.kind == agent) {
		if d := u.now().Sub(it.begin); d >= 2*time.Second {
			meta = strings.TrimSpace(meta + " " + seconds(d))
			u.after(time.Second - d%time.Second)
		}
	}
	if it.said != "" {
		meta = strings.TrimSuffix(it.said+" · "+meta, " · ")
	}
	w := min(v.W, textWidth)
	if meta != "" {
		mw := ktui.Width(meta)
		if x+mw+3 < w {
			v.Sub(0, 0, w, 1).PrintRight(0, th.quiet, meta)
			w -= mw + 2
		}
	}
	v.Sub(0, 0, w, 1).PrintFit(x+1, 0, th.quiet, it.brief())
}

// brief is the part of the arguments that says what a step is about.
func (it *item) brief() string {
	if it.kind != tool && it.kind != agent {
		return ""
	}
	if it.short != "" {
		return it.short
	}
	line, _, _ := strings.Cut(strings.TrimSpace(it.args), "\n")
	return line
}

// text returns what there is to read or copy.
func (it *item) text() string {
	switch it.kind {
	case tool:
		s := it.args
		if it.isDiff() {
			s, _, _ = strings.Cut(s, "\n") // the rest is what the diff is made of
		}
		if out := strings.TrimRight(it.src.String(), "\n"); out != "" {
			if s != "" {
				s += "\n\n"
			}
			s += out
		}
		return s
	case agent:
		return strings.TrimSpace(it.args + "\n\n" + strings.Join(it.log, "\n"))
	}
	return it.src.String()
}

// body draws the text without its first skip lines and returns how many lines
// it has. On a view without rows it only counts them.
func (it *item) body(u *UI, v ktui.View, skip int) int {
	th := u.theme
	v.W = min(v.W, textWidth)
	if isStep(it.kind) && !it.open {
		return 0
	}
	switch it.kind {
	case answer, draft:
		it.md.Code, it.md.Heading = th.code, th.strong
		s := it.src.String()
		if it.live && len(s) != len(it.shown) && u.now().Before(it.next) {
			// Reading Markdown takes time in proportion to all of it. Doing
			// that for every word of a long answer would leave none for the
			// keyboard, so it gets a tenth of it.
			u.after(it.next.Sub(u.now()))
			s = it.shown
		}
		begin, changed := time.Now(), len(s) != len(it.shown)
		it.md.Draw(ktui.View{W: v.W}, s)
		if changed {
			it.next = u.now().Add(10 * time.Since(begin))
			it.shown = s
		}
		n := it.md.Lines()
		if v.H > 0 {
			it.md.Top = skip
			v = v.Sub(0, 0, v.W, n-skip)
			it.md.Draw(v, s)
			markCut(v, &it.md.Viewport, it.md.Shown(), th.quiet)
		}
		return n
	case stats:
		if v.H > 0 {
			v.PrintFit(0, 0, th.quiet, it.src.String())
		}
		return 1
	}
	st := th.quiet
	switch {
	case it.kind == prompt:
		st = th.strong
	case it.bad:
		st = th.bad
	}
	it.plain.Wrap = true
	it.plain.Style = func(int) ktui.Style { return st }
	if it.kind == tool {
		it.plain.Style = it.tint.style(th, it.shown, st)
	}
	step := isStep(it.kind)
	if step {
		v.CutLeft(gutter)
	}
	if it.live || !it.whole {
		it.shown, it.whole = it.text(), !it.live
	}
	it.plain.Draw(ktui.View{W: v.W}, it.shown)
	total := it.plain.Lines()
	// An opened step shows its first lines, or its last ones while it goes on.
	n, from := total, 0
	if step {
		n = min(total, preview)
		if it.kind != tool && it.live {
			from = total - n
		}
	}
	if v.H > 0 {
		it.plain.Top = from + skip
		it.plain.Draw(v.Sub(0, 0, v.W, n-skip), it.shown)
	}
	if total > n {
		if v.H > n-skip {
			v.PrintFit(0, n-skip, th.accent, strconv.Itoa(total-n)+" more lines · o to read")
		}
		n++
	}
	return n
}

// isDiff tells whether a step has changed a file and shows how.
func (it *item) isDiff() bool {
	return it.title == "patch" && strings.HasPrefix(it.src.String(), "@@ -")
}

func seconds(d time.Duration) string {
	if d < time.Minute {
		return strconv.Itoa(int(d/time.Second)) + "s"
	}
	s := d.Truncate(time.Second).String()
	if strings.HasSuffix(s, "m0s") {
		s = strings.TrimSuffix(s, "0s")
	}
	if strings.HasSuffix(s, "h0m") {
		s = strings.TrimSuffix(s, "0m")
	}
	return s
}
