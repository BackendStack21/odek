package tui

import (
	"strings"
	"time"
	"unicode"
	"unicode/utf8"

	ktui "github.com/BackendStack21/kTerminalUI"
)

const multiClick = 400 * time.Millisecond

type point struct{ x, y int }

func (p point) before(q point) bool { return p.y < q.y || p.y == q.y && p.x < q.x }

// region is a selectable rectangle of the screen, [x0, x1) × [y0, y1).
// hitX0 may lie to the left of x0 so drags starting in a gutter still select
// inside the content area without picking up margin symbols.
type region struct {
	x0, y0, x1, y1 int
	hitX0          int
	joinMark       rune // mark at x0-2 indicating a wrapped continuation line
	isTranscript   bool
}

func (r region) empty() bool { return r.x1 <= r.x0 || r.y1 <= r.y0 }

func (r region) contains(x, y int) bool {
	return !r.empty() && x >= r.hitX0 && x < r.x1 && y >= r.y0 && y < r.y1
}

func (r region) clamp(x, y int) point {
	return point{
		x: min(max(x, r.x0), r.x1-1),
		y: min(max(y, r.y0), r.y1-1),
	}
}

// selection tracks mouse-driven text selection across the rendered screen.
type selection struct {
	region region
	anchor point
	head   point

	down   bool // left button currently held
	drag   bool // pointer moved while held
	active bool // a non-empty highlight is shown

	word   bool // double-click word mode
	wordY  int
	wordLo int // anchor word start column (inclusive)
	wordHi int // anchor word end column (exclusive)
	line   bool

	clicks  int
	clickAt time.Time
	clickPt point

	pendingClick func()
}

func (s *selection) clear() {
	s.clearKeepClicks()
	s.clicks = 0
	s.clickAt = time.Time{}
}

func (s *selection) clearKeepClicks() {
	s.down, s.drag, s.active = false, false, false
	s.word, s.line = false, false
	s.pendingClick = nil
}

// recordClick updates the multi-click count (1, 2 or 3) for a press at (x, y).
func (s *selection) recordClick(x, y int, now time.Time) int {
	dx := x - s.clickPt.x
	if dx < 0 {
		dx = -dx
	}
	if !s.clickAt.IsZero() && now.Sub(s.clickAt) <= multiClick && dx <= 1 && y == s.clickPt.y {
		s.clicks = s.clicks%3 + 1
	} else {
		s.clicks = 1
	}
	s.clickAt, s.clickPt = now, point{x, y}
	return s.clicks
}

// begin starts tracking a press inside r.
func (s *selection) begin(r region, x, y int, clicks int, screen string, pending func()) {
	s.clearKeepClicks()
	if r.empty() {
		return
	}
	pt := r.clamp(x, y)
	s.region = r
	s.anchor, s.head = pt, pt
	s.down = true
	switch clicks {
	case 2:
		line := screenLine(screen, pt.y)
		lo, hi := wordSpan(line, pt.x, r.x0, r.x1)
		if lo < hi {
			s.word, s.wordY, s.wordLo, s.wordHi = true, pt.y, lo, hi
			s.anchor = point{lo, pt.y}
			s.head = point{hi - 1, pt.y}
			s.active = true
		}
	case 3:
		s.line = true
		s.anchor = point{r.x0, pt.y}
		s.head = point{r.x1 - 1, pt.y}
		s.active = true
	default:
		s.pendingClick = pending
	}
}

// extend updates the selection while dragging, or on Shift+Click.
func (s *selection) extend(x, y int, screen string) {
	if s.region.empty() {
		return
	}
	pt := s.region.clamp(x, y)
	if !s.drag && pt != s.anchor {
		s.drag = true
		s.active = true
		s.pendingClick = nil
		s.clicks = 0
		s.clickAt = time.Time{}
	}
	switch {
	case s.line:
		s.active = true
		if pt.y < s.anchor.y {
			s.anchor.x = s.region.x1 - 1
			s.head = point{s.region.x0, pt.y}
		} else {
			s.anchor.x = s.region.x0
			s.head = point{s.region.x1 - 1, pt.y}
		}
	case s.word:
		s.active = true
		line := screenLine(screen, pt.y)
		wlo, whi := wordSpan(line, pt.x, s.region.x0, s.region.x1)
		switch {
		case pt.y < s.wordY || pt.y == s.wordY && pt.x < s.wordLo:
			s.anchor = point{s.wordHi - 1, s.wordY}
			if wlo < whi {
				s.head = point{wlo, pt.y}
			} else {
				s.head = pt
			}
		case pt.y > s.wordY || pt.y == s.wordY && pt.x >= s.wordHi:
			s.anchor = point{s.wordLo, s.wordY}
			if wlo < whi {
				s.head = point{whi - 1, pt.y}
			} else {
				s.head = pt
			}
		default:
			s.anchor = point{s.wordLo, s.wordY}
			s.head = point{s.wordHi - 1, s.wordY}
		}
	default:
		s.head = pt
	}
}

// bounds returns the normalized start and end points (lo <= hi).
func (s *selection) bounds() (lo, hi point) {
	if s.head.before(s.anchor) {
		return s.head, s.anchor
	}
	return s.anchor, s.head
}

// rowRange returns the half-open column range [col0, col1) selected on row y.
func (s *selection) rowRange(y int) (col0, col1 int, ok bool) {
	if !s.active || s.region.empty() {
		return 0, 0, false
	}
	lo, hi := s.bounds()
	if y < lo.y || y > hi.y {
		return 0, 0, false
	}
	if s.line {
		return s.region.x0, s.region.x1, true
	}
	switch {
	case lo.y == hi.y:
		return lo.x, min(hi.x+1, s.region.x1), true
	case y == lo.y:
		return lo.x, s.region.x1, true
	case y == hi.y:
		return s.region.x0, min(hi.x+1, s.region.x1), true
	default:
		return s.region.x0, s.region.x1, true
	}
}

// extract returns the selected text from the rendered screen snapshot.
func (s *selection) extract(screen string) string {
	if !s.active {
		return ""
	}
	lines := strings.Split(screen, "\n")
	lo, hi := s.bounds()
	if lo.y >= len(lines) {
		return ""
	}
	var out strings.Builder
	last := min(hi.y, len(lines)-1)
	prevEnd := 0
	for y := max(lo.y, 0); y <= last; y++ {
		col0, col1, ok := s.rowRange(y)
		if !ok {
			continue
		}
		startCol, part, _ := sliceCols(lines[y], col0, col1)
		part = strings.TrimRight(part, " ")
		if y > lo.y {
			joined := s.region.joinMark != 0 && s.region.x0 >= 2 && runeAtCol(lines[y], s.region.x0-2) == s.region.joinMark
			firstW := 1
			if r, _ := utf8.DecodeRuneInString(part); r != utf8.RuneError && part != "" {
				firstW = max(ktui.Width(string(r)), 1)
			}
			switch {
			case !joined:
				out.WriteByte('\n')
			case prevEnd > s.region.x0 && prevEnd+firstW <= s.region.x1 && part != "":
				out.WriteByte(' ')
			}
		}
		out.WriteString(part)
		prevEnd = startCol + ktui.Width(part)
	}
	res := out.String()
	if strings.TrimSpace(res) == "" {
		return ""
	}
	return res
}

// draw highlights the selected cells over the already-drawn frame.
func (s *selection) draw(v ktui.View, screen string, st ktui.Style) {
	if !s.active || v.W <= 0 || v.H <= 0 {
		return
	}
	lines := strings.Split(screen, "\n")
	lo, hi := s.bounds()
	last := min(hi.y, min(v.H-1, len(lines)-1))
	for y := max(lo.y, 0); y <= last; y++ {
		col0, col1, ok := s.rowRange(y)
		if !ok || col0 >= col1 {
			continue
		}
		startCol, part, _ := sliceCols(lines[y], col0, col1)
		if part != "" {
			v.Print(startCol, y, st, part)
		} else if y < hi.y {
			v.Print(col0, y, st, " ")
		}
	}
}

func screenLine(screen string, y int) string {
	if y < 0 || screen == "" {
		return ""
	}
	for range y {
		i := strings.IndexByte(screen, '\n')
		if i < 0 {
			return ""
		}
		screen = screen[i+1:]
	}
	if i := strings.IndexByte(screen, '\n'); i >= 0 {
		return screen[:i]
	}
	return screen
}

// nextCell splits the first display cell (grapheme cluster) off s and returns
// it together with its terminal column width.
func nextCell(s string) (cell string, width int) {
	if s[0] < utf8.RuneSelf && (len(s) == 1 || s[1] < utf8.RuneSelf) {
		return s[:1], 1
	}
	r, end := utf8.DecodeRuneInString(s)
	if r >= 0x1f1e6 && r <= 0x1f1ff && end < len(s) {
		if c, m := utf8.DecodeRuneInString(s[end:]); c >= 0x1f1e6 && c <= 0x1f1ff {
			end += m
		}
	}
	for end < len(s) {
		c, m := utf8.DecodeRuneInString(s[end:])
		switch {
		case c == 0x200d: // zero-width joiner
			end += m
			if end < len(s) {
				_, m2 := utf8.DecodeRuneInString(s[end:])
				end += m2
			}
		case ktui.RuneWidth(c) == 0 || (c >= 0x1f3fb && c <= 0x1f3ff):
			end += m
		default:
			goto done
		}
	}
done:
	return s[:end], ktui.Width(s[:end])
}

// sliceCols returns the substring of line that overlaps display columns
// [col0, col1), together with its starting and ending columns. Wide cells that
// straddle either edge are included whole.
func sliceCols(line string, col0, col1 int) (startCol int, text string, endCol int) {
	if col0 >= col1 || line == "" {
		return col0, "", col0
	}
	col, byteStart, byteEnd := 0, -1, 0
	startCol, endCol = col0, col0
	for i := 0; i < len(line); {
		cell, w := nextCell(line[i:])
		if w <= 0 {
			i += len(cell)
			continue
		}
		if col+w <= col0 {
			col += w
			i += len(cell)
			continue
		}
		if col >= col1 {
			break
		}
		if byteStart < 0 {
			byteStart, startCol = i, col
		}
		byteEnd, endCol = i+len(cell), col+w
		col += w
		i += len(cell)
	}
	if byteStart < 0 {
		return col0, "", col0
	}
	return startCol, line[byteStart:byteEnd], endCol
}

func runeAtCol(line string, target int) rune {
	_, part, _ := sliceCols(line, target, target+1)
	if part == "" {
		return 0
	}
	r, _ := utf8.DecodeRuneInString(part)
	return r
}

func wordClass(r rune) int {
	switch {
	case unicode.IsSpace(r):
		return 0
	case unicode.IsLetter(r) || unicode.IsDigit(r) || r == '_' || r >= 0x300:
		return 1
	default:
		return 2
	}
}

// wordSpan returns the half-open column span [lo, hi) of the word at col on
// line, bounded to [minCol, maxCol).
func wordSpan(line string, col, minCol, maxCol int) (lo, hi int) {
	type cellSpan struct {
		lo, hi int
		cls    int
	}
	var cells []cellSpan
	at, target := 0, -1
	for i := 0; i < len(line) && at < maxCol; {
		cell, w := nextCell(line[i:])
		i += len(cell)
		if w <= 0 {
			continue
		}
		if at+w > minCol {
			r, _ := utf8.DecodeRuneInString(cell)
			idx := len(cells)
			cells = append(cells, cellSpan{lo: max(at, minCol), hi: min(at+w, maxCol), cls: wordClass(r)})
			if at <= col && col < at+w {
				target = idx
			}
		}
		at += w
	}
	if target < 0 {
		return col, col
	}
	cls := cells[target].cls
	l, r := target, target
	for l > 0 && cells[l-1].cls == cls && cells[l-1].hi == cells[l].lo {
		l--
	}
	for r+1 < len(cells) && cells[r+1].cls == cls && cells[r].hi == cells[r+1].lo {
		r++
	}
	return cells[l].lo, cells[r].hi
}

// selectAreaWord selects the word around the cursor in a TextArea.
func selectAreaWord(a *ktui.TextArea) {
	text := a.Text
	if text == "" {
		return
	}
	pos := min(max(a.Pos, 0), len(text))
	if pos == len(text) && pos > 0 {
		_, n := utf8.DecodeLastRuneInString(text)
		pos -= n
	}
	r, n := utf8.DecodeRuneInString(text[pos:])
	if n == 0 {
		return
	}
	cls := wordClass(r)
	lo, hi := pos, pos+n
	for lo > 0 {
		pr, pn := utf8.DecodeLastRuneInString(text[:lo])
		if wordClass(pr) != cls {
			break
		}
		lo -= pn
	}
	for hi < len(text) {
		nr, nn := utf8.DecodeRuneInString(text[hi:])
		if wordClass(nr) != cls {
			break
		}
		hi += nn
	}
	a.Select(lo, hi)
}

// selectAreaLine selects the line containing the cursor in a TextArea.
func selectAreaLine(a *ktui.TextArea) {
	text := a.Text
	if text == "" {
		return
	}
	pos := min(max(a.Pos, 0), len(text))
	lo := strings.LastIndexByte(text[:pos], '\n') + 1
	hi := len(text)
	if i := strings.IndexByte(text[pos:], '\n'); i >= 0 {
		hi = pos + i
	}
	a.Select(lo, hi)
}
