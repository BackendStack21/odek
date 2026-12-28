package tui

import (
	"context"
	"slices"
	"strings"
	"time"

	ktui "github.com/BackendStack21/kTerminalUI"
)

// wide is the width from which details are shown beside the list.
const wide = 100

// browser shows the records of odek: a page per tab, which is a list of rows,
// and the details of the one at the cursor.
type browser struct {
	side  int // the column where the details begin, 0 if they are not beside the list
	open  bool
	tab   Tab
	pages [tabs]*pageView
	tabAt [tabs][2]int // columns of the tab line
}

type pageView struct {
	page    Page
	loaded  bool
	loading bool
	stale   bool // load again when the current load is done
	err     string
	list    ktui.List
	filter  ktui.Input
	typing  bool   // into the filter
	hits    []int  // the rows that it lets through
	key     string // the row whose detail is shown or on its way
	want    string // the row to go to once it is there
	docErr  string
	have    bool
	since   time.Time // when the cursor came to the row
	view    viewer
	fetches int
	old     bool // the page was loaded again since the detail was
	cancel  context.CancelFunc
	at      time.Time // of the last load
}

func (b *browser) page() *pageView {
	if b.pages[b.tab] == nil {
		b.pages[b.tab] = &pageView{}
	}
	return b.pages[b.tab]
}

// show opens the browser on a tab, at the row with that key if it is not "".
func (b *browser) show(u *UI, tab Tab, key string) {
	u.sel.clear()
	if tab == Sessions && key == "" && !b.open {
		key = u.session
	}
	b.open, b.tab = true, tab
	p := b.page()
	p.want = key
	p.typing = false
	if p.filter.Text != "" {
		p.filter.Set("")
		p.sift(key)
	}
	b.load(u)
}

// load asks for the current page without taking away what is shown.
func (b *browser) load(u *UI) {
	p, tab := b.page(), b.tab
	if p.loading {
		p.stale = true
		return
	}
	p.loading, p.stale = true, false
	u.async(func(ctx context.Context) func() {
		page, err := safely(func() (Page, error) { return u.backend.Page(ctx, tab) })
		return func() {
			p.loading, p.loaded, p.at = false, true, u.now()
			p.err = ""
			if err != nil {
				p.err = err.Error()
			} else {
				if tab == Settings {
					page.Rows = append(u.settingRows(), page.Rows...)
				}
				if tab == Now {
					page.Rows = append(u.queueRows(), page.Rows...)
				}
				p.set(page)
			}
			if p.stale && b.open && b.tab == tab {
				b.load(u)
			}
		}
	})
}

// set replaces the rows. The cursor stays on the one it is on.
func (p *pageView) set(page Page) {
	key, at := p.want, p.list.Cursor
	here := ""
	if r := p.row(); r != nil {
		here = r.Key
	}
	p.page = page
	p.old = true
	if key != "" && p.sift(key) {
		return
	}
	if !p.stale {
		p.want = "" // it is not there, and moves nobody later
	}
	if !p.sift(here) && at > 0 {
		// The row is gone, so go on with what is in its place.
		p.list.Cursor = max(min(at, len(p.hits)-1), 0)
		p.skipHead(1)
	}
}

// skipHead moves the cursor off a heading, in direction d first.
func (p *pageView) skipHead(d int) {
	for _, d := range [2]int{d, -d} {
		for i := p.list.Cursor; i >= 0 && i < len(p.hits); i += d {
			if !p.page.Rows[p.hits[i]].Head {
				p.list.Cursor = i
				return
			}
		}
	}
}

// sift applies the filter and puts the cursor on the row with that key, or on
// the first one. A key that ends with a colon stands for the first row whose
// key begins like that. It returns whether there is such a row.
func (p *pageView) sift(key string) bool {
	p.hits = p.hits[:0]
	words := strings.Fields(lower(p.filter.Text))
	first, at := -1, -1
rows:
	for i, r := range p.page.Rows {
		text := lower(r.Text + " " + r.Meta)
		for _, w := range words {
			if r.Head || !strings.Contains(text, w) {
				continue rows
			}
		}
		if !r.Head && first < 0 {
			first = len(p.hits)
		}
		if !r.Head && at < 0 && (r.Key == key || strings.HasSuffix(key, ":") && strings.HasPrefix(r.Key, key)) {
			at, p.want = len(p.hits), ""
		}
		p.hits = append(p.hits, i)
	}
	p.list.Cursor = max(at, 0)
	if at < 0 {
		p.list.Cursor = max(first, 0)
	}
	return at >= 0
}

// unfilter shows all rows again and stays on the same one.
func (p *pageView) unfilter() {
	key := ""
	if r := p.row(); r != nil {
		key = r.Key
	}
	p.filter.Set("")
	p.sift(key)
}

func (p *pageView) row() *Row {
	if p.list.Cursor < 0 || p.list.Cursor >= len(p.hits) {
		return nil
	}
	if r := &p.page.Rows[p.hits[p.list.Cursor]]; !r.Head {
		return r
	}
	return nil
}

// actions returns what can be done here, those of the row first.
func (p *pageView) actions() []Action {
	var all []Action
	if r := p.row(); r != nil {
		all = append(all, r.Actions...)
	}
	return append(all, p.page.Actions...)
}

func (b *browser) draw(u *UI, v ktui.View, focus bool) {
	th, p := u.theme, b.page()
	line := v.CutTop(1)
	x := 0
	for t := range tabs {
		st := th.quiet
		if t == b.tab {
			st = th.sel
		}
		b.tabAt[t] = [2]int{x + 1, x + 1 + len(t.String())}
		x = line.Print(x, 0, st, t.String()) + 2
	}
	if x > line.W {
		// Not all of them fit, so show where in the line we are.
		b.tabAt = [tabs][2]int{}
		line = line.Paint(ktui.Style{})
		x = line.Print(0, 0, th.sel, b.tab.String())
		line.PrintFit(x+2, 0, th.quiet, "[ ] other tabs")
	}
	v.CutTop(1)
	if p.page.Every > 0 && !p.loading {
		if left := p.page.Every - u.now().Sub(p.at); left > 0 {
			u.after(left)
		} else {
			b.load(u)
		}
	}
	list := v
	b.side = 0
	if v.W >= wide {
		listW := v.W * 2 / 5
		b.side = listW + 1 // the margin of the screen counts
		u.addRegion(region{x0: 1, hitX0: 1, y0: 2, x1: 1 + listW, y1: 2 + v.H})
		u.addRegion(region{x0: 1 + listW + 2, hitX0: 1 + listW + 2, y0: 2, x1: max(u.w-1, 1+listW+2), y1: 2 + v.H})
		list = v.CutLeft(listW)
		v.CutLeft(2)
		b.drawDetail(u, v)
	} else {
		u.addRegion(region{x0: 1, hitX0: 1, y0: 2, x1: max(u.w-1, 1), y1: 2 + v.H})
	}
	if p.typing || p.filter.Text != "" {
		l := list.CutTop(1)
		x := l.Print(0, 0, th.accent, "/ ")
		p.filter.Draw(l.Sub(x, 0, l.W-x, 1), focus && p.typing)
	}
	switch {
	case p.err != "":
		list.Text(th.bad, p.err, 0)
		return
	case !p.loaded:
		list.Print(0, 0, th.quiet, u.spin()+" loading")
		return
	case len(p.page.Rows) == 0:
		list.Text(th.quiet, p.page.Empty, 0)
		return
	case len(p.hits) == 0:
		list.Print(0, 0, th.quiet, "nothing matches")
		return
	}
	p.list.Sel = th.strong
	p.list.Draw(list, len(p.hits), func(v ktui.View, i int) {
		r := &p.page.Rows[p.hits[i]]
		if r.Head {
			v.PrintFit(0, 0, th.accent, r.Text)
			return
		}
		if i == p.list.Cursor {
			v.Print(0, 0, th.accent, "▎")
		}
		v.CutLeft(2)
		if r.Mark != "" {
			v.Print(0, 0, th.tone(r.Tone), r.Mark)
		}
		v.CutLeft(2)
		if r.Meta != "" {
			mw := ktui.Width(r.Meta)
			if mw < v.W/2 || mw+2+ktui.Width(r.Text) <= v.W {
				v.PrintRight(0, th.quiet, r.Meta)
				v.CutRight(mw + 2)
			}
		}
		st := th.text
		if r.Mark == "" {
			st = th.tone(r.Tone)
		}
		v.PrintFit(0, 0, st, oneLine(r.Text))
	})
}

func (b *browser) drawDetail(u *UI, v ktui.View) {
	p := b.page()
	r := p.row()
	if r == nil || r.Detail == nil {
		return
	}
	if p.key != r.Key {
		p.key, p.have, p.docErr, p.since, p.old = r.Key, false, "", u.now(), true
	}
	if p.old {
		// What is shown stays until there is something newer.
		p.old = false
		if p.cancel != nil {
			p.cancel()
			p.cancel = nil
		}
		p.fetch(u, r)
	}
	if p.docErr != "" {
		v.Text(u.theme.bad, p.docErr, 0)
		return
	}
	if !p.have {
		if u.now().Sub(p.since) > 300*time.Millisecond {
			v.Print(0, 0, u.theme.quiet, u.spin()+" loading")
		} else {
			u.after(300 * time.Millisecond)
		}
		return
	}
	if p.view.doc.Title != "" {
		v.CutTop(1).PrintFit(0, 0, u.theme.strong, oneLine(p.view.doc.Title))
		v.CutTop(1)
	}
	p.view.drawText(u, v)
}

// fetch loads the detail of a row.
func (p *pageView) fetch(u *UI, r *Row) {
	detail := r.Detail
	ctx, cancel := context.WithCancel(u.ctx)
	p.cancel = cancel
	p.fetches++
	n := p.fetches
	u.async(func(context.Context) func() {
		defer cancel()
		doc, err := safely(func() (Doc, error) { return detail(ctx) })
		return func() {
			if p.fetches != n {
				return // there is a newer one on its way
			}
			p.docErr = ""
			if err != nil {
				p.docErr = err.Error()
				return
			}
			if !p.have {
				p.view = viewer{}
			}
			p.have, p.view.doc = true, doc
		}
	})
}

func (b *browser) hints() string {
	p := b.page()
	if p.typing {
		return "enter keep · esc clear"
	}
	s := "esc back"
	for _, a := range p.actions() {
		if a.Label != "" {
			s += " · " + a.Key.String() + " " + a.Label
		}
	}
	if r := p.row(); r != nil {
		if r.Detail != nil {
			s += " · o read"
		}
		s += " · y copy"
	}
	return s + " · / find · [ ] tab"
}

func (b *browser) turn(u *UI, d Tab) {
	b.show(u, (b.tab+d+tabs)%tabs, "")
}

func (b *browser) handle(u *UI, ev ktui.Event) {
	p := b.page()
	if p.typing {
		switch ev.Key {
		case ktui.KeyEsc:
			p.typing = false
			p.unfilter()
		case ktui.KeyEnter:
			p.typing = false
		case ktui.KeyUp, ktui.KeyDown:
			p.list.Handle(ev)
		default:
			if p.filter.Handle(ev) {
				p.sift("")
			}
		}
		return
	}
	if ev.Kind == ktui.EventMouse {
		if ev.Key == ktui.MouseLeft && ev.Y == u.browserTop {
			for t, at := range b.tabAt {
				if ev.X >= at[0] && ev.X < at[1] {
					b.show(u, Tab(t), "")
				}
			}
			return
		}
		if b.side > 0 && ev.X >= b.side {
			p.view.port().Handle(ev)
			return
		}
		before := p.list.Cursor
		if p.list.Handle(ev) && ev.Key == ktui.MouseLeft {
			if p.list.Cursor != before {
				p.skipHead(1)
				return
			}
			ev = ktui.Event{Kind: ktui.EventKey, Key: ktui.KeyEnter} // clicked again
		}
	}
	if ev.Kind != ktui.EventKey {
		return
	}
	for _, a := range p.actions() {
		if ev.Key == a.Key {
			u.start(&a, nil)
			if r := p.row(); u.form != nil && r != nil && slices.ContainsFunc(r.Actions, func(b Action) bool { return b.Key == a.Key }) {
				u.form.title += " · " + oneLine(r.Text)
			}
			return
		}
	}
	switch ev.Key {
	case ktui.KeyEsc, 'q':
		if p.filter.Text != "" {
			p.unfilter()
			return
		}
		b.open = false
	case ']', ktui.KeyRight:
		b.turn(u, 1)
	case '[', ktui.KeyLeft:
		b.turn(u, -1)
	case '/', ktui.Ctrl | 'f':
		p.typing = true
	case ktui.KeyEnter, 'o', ' ':
		if r := p.row(); r != nil && r.Detail != nil {
			u.readDetail(r.Detail)
		}
	case 'y':
		b.copyRow(u)
	case ktui.KeyPgUp, ktui.KeyPgDn:
		if b.side > 0 && p.have {
			p.view.port().Handle(ev)
			return
		}
		p.list.Handle(ev)
	default:
		// The keys of a list, stepping over the headings.
		before := p.list.Cursor
		p.list.Handle(ktui.Vi(ev))
		d := 1
		if p.list.Cursor < before {
			d = -1
		}
		if p.skipHead(d); (p.list.Cursor-before)*d < 0 {
			p.list.Cursor = before
		}
	}
}

func (b *browser) copyRow(u *UI) {
	p := b.page()
	r := p.row()
	if r == nil {
		return
	}
	if p.have && p.key == r.Key && p.view.doc.Text != "" {
		u.copy(p.view.doc.Text)
		return
	}
	if r.Detail != nil {
		detail := r.Detail
		fallback := r.Text
		u.async(func(ctx context.Context) func() {
			doc, err := detail(ctx)
			return func() {
				if err != nil {
					u.fail(err)
					return
				}
				text := doc.Text
				if text == "" {
					text = fallback
				}
				u.copy(text)
			}
		})
		return
	}
	u.copy(r.Text)
}
