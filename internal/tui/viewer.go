package tui

import (
	"strconv"
	"strings"

	ktui "github.com/BackendStack21/kTerminalUI"
)

// viewer shows one text on the whole screen.
type viewer struct {
	doc    Doc
	img    picture
	md     ktui.Markdown
	plain  ktui.Viewport
	find   ktui.Input
	typing bool
	back   *viewer
	from   sheet // gets the keyboard back, if it is still there
	tint   tint
}

func (r *viewer) port() *ktui.Viewport {
	if r.doc.Markdown {
		return &r.md.Viewport
	}
	return &r.plain
}

func (r *viewer) drawText(u *UI, v ktui.View) {
	if r.doc.Image != nil {
		if r.doc.Text != "" {
			v.CutTop(1).PrintFit(0, 0, u.theme.quiet, oneLine(r.doc.Text))
			v.CutTop(1)
		}
		r.img.draw(r.doc.Image, v)
		return
	}
	if r.doc.Markdown {
		v.W = min(v.W, textWidth)
		r.md.Code, r.md.Heading = u.theme.code, u.theme.strong
		r.md.Draw(v, r.doc.Text)
		markCut(v, &r.md.Viewport, r.md.Shown(), u.theme.quiet)
		return
	}
	r.plain.Wrap = true
	r.plain.Style = r.tint.style(u.theme, r.doc.Text, ktui.Style{})
	r.plain.Draw(v, r.doc.Text)
}

func (r *viewer) draw(u *UI, v ktui.View) {
	th := u.theme
	head := v.CutTop(1)
	head.Sub(0, 0, head.W-6, 1).PrintFit(0, 0, th.strong, oneLine(r.doc.Title))
	if r.typing || r.find.Text != "" {
		line := v.CutBottom(1)
		x := line.Print(0, 0, th.accent, "/")
		at, n := r.port().Highlighted()
		s := "no match"
		if n > 0 {
			s = strconv.Itoa(at+1) + "/" + strconv.Itoa(n)
		}
		if r.find.Text != "" {
			line.PrintRight(0, th.quiet, s)
		}
		r.find.Draw(line.Sub(x, 0, line.W-x-10, 1), r.typing)
	}
	v.CutTop(1)
	u.addRegion(region{x0: 1, hitX0: 1, y0: 2, x1: max(u.w-1, 1), y1: 2 + v.H})
	r.drawText(u, v)
	if r.doc.Image == nil {
		head.PrintRight(0, th.quiet, strconv.Itoa(r.port().Percent())+"%")
	}
}

func (r *viewer) search() {
	text := r.doc.Text
	if r.doc.Markdown {
		text = r.md.Shown()
	}
	r.port().Highlight(matches(text, r.find.Text))
}

// matches finds pattern in text, ignoring the case of ASCII letters.
func matches(text, pattern string) [][]int {
	if pattern == "" {
		return nil
	}
	text, pattern = lower(text), lower(pattern)
	var found [][]int
	for from := 0; len(found) < 10000; {
		i := strings.Index(text[from:], pattern)
		if i < 0 {
			break
		}
		found = append(found, []int{from + i, from + i + len(pattern)})
		from += i + len(pattern)
	}
	return found
}

// lower keeps every byte in its place, unlike strings.ToLower.
func lower(s string) string {
	b := []byte(s)
	for i, c := range b {
		if 'A' <= c && c <= 'Z' {
			b[i] = c + 'a' - 'A'
		}
	}
	return string(b)
}

func (r *viewer) hints() string {
	if r.typing {
		return "enter keep · esc clear"
	}
	if r.doc.Image != nil {
		return "esc back"
	}
	if r.doc.Markdown {
		return "esc back · / find · y copy · ctrl+s save · ←→ long lines"
	}
	return "esc back · / find · y copy · ctrl+s save"
}

func (r *viewer) handle(u *UI, ev ktui.Event) {
	if r.typing {
		switch ev.Key {
		case ktui.KeyEsc:
			r.typing = false
			r.find.Set("")
			r.search()
		case ktui.KeyEnter:
			r.typing = false
		default:
			if r.find.Handle(ev) {
				r.search()
			}
		}
		return
	}
	switch ev.Key {
	case ktui.KeyEsc, 'q':
		u.viewer = r.back
		if r.from != nil && len(u.asks) > 0 && u.asks[0] == r.from {
			u.focus = onSheet
		}
		return
	}
	if r.doc.Image != nil {
		return
	}
	switch ev.Key {
	case '/', ktui.Ctrl | 'f':
		r.typing = true
	case 'n':
		r.port().Next(1)
	case 'N':
		r.port().Next(-1)
	case 'y':
		u.copy(r.doc.Text)
	case ktui.Ctrl | 's':
		u.write(r.doc.Title, r.doc.Text)
	default:
		r.port().Handle(ktui.Vi(ev))
	}
}
