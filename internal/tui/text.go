package tui

import (
	"fmt"
	"strconv"
	"strings"
	"unicode"
	"unicode/utf8"

	ktui "github.com/BackendStack21/kTerminalUI"
)

func oneLine(s string) string { return strings.Join(strings.Fields(s), " ") }

// clip shortens s to n characters.
func clip(s string, n int) string {
	for i := range s {
		if n--; n < 0 {
			return s[:i] + "…"
		}
	}
	return s
}

func count(n int, what string) string {
	if n == 1 {
		return "1 " + what
	}
	return strconv.Itoa(n) + " " + what + "s"
}

// foreign marks the characters of a line that are not ASCII: some look just
// like one that is.
func foreign(line string, st ktui.Style) []ktui.Span {
	var spans []ktui.Span
	for i, r := range line {
		if r < 0x80 {
			continue
		}
		end := i + utf8.RuneLen(r)
		if n := len(spans); n > 0 && spans[n-1].To == i {
			spans[n-1].To = end
		} else {
			spans = append(spans, ktui.Span{From: i, To: end, Style: st})
		}
	}
	return spans
}

// clean removes what could do harm in another program from text that goes to
// the clipboard: control characters, and marks that are invisible or change
// the direction of the text.
func clean(s string) string {
	return strings.Map(func(r rune) rune {
		if r == '\n' || r == '\t' {
			return r
		}
		if unicode.In(r, unicode.Cc, unicode.Cf) || r == '\u2028' || r == '\u2029' || r == unicode.ReplacementChar {
			return -1
		}
		return r
	}, s)
}

// tint colours the lines of a text that is or contains a diff.
type tint struct {
	src   string
	lines []byte // the first character of each
}

func (t *tint) style(th *theme, src string, rest ktui.Style) func(int) ktui.Style {
	if t.src != src {
		t.src, t.lines = src, t.lines[:0]
		if strings.Contains(src, "@@ -") {
			head := true // of a file, where + and - mean something else
			for line := range strings.SplitSeq(src, "\n") {
				c := byte(' ')
				switch {
				case strings.HasPrefix(line, "@@ -"):
					head, c = false, '@'
				case strings.HasPrefix(line, "--- ") || strings.HasPrefix(line, "diff "):
					head = true
				case !head && line != "":
					c = line[0]
				}
				t.lines = append(t.lines, c)
			}
		}
	}
	return func(i int) ktui.Style {
		if i < len(t.lines) {
			switch t.lines[i] {
			case '+':
				return th.good
			case '-':
				return th.bad
			case '@':
				return th.accent
			}
		}
		return rest
	}
}

// changed counts the lines that were added and removed.
func (t *tint) changed(src string) (added, removed int) {
	t.style(&themes[0], src, ktui.Style{})
	for _, c := range t.lines {
		switch c {
		case '+':
			added++
		case '-':
			removed++
		}
	}
	return added, removed
}

// markCut puts a mark on the visible lines that go on to the right of v, in
// which p has drawn text.
func markCut(v ktui.View, p *ktui.Viewport, text string, st ktui.Style) {
	for range p.Top {
		_, text, _ = strings.Cut(text, "\n")
	}
	for y := 0; y < v.H && text != ""; y++ {
		var line string
		line, text, _ = strings.Cut(text, "\n")
		if len(line) <= v.W+p.Left {
			continue
		}
		if _, rest := ktui.Wrap(line, v.W+p.Left); rest != "" {
			v.Print(v.W-1, y, st, "…")
		}
	}
}

// safely turns a panic into an error: the terminal must not be left as it is
// because a page could not be made.
func safely[T any](f func() (T, error)) (v T, err error) {
	defer func() {
		if p := recover(); p != nil {
			err = fmt.Errorf("internal error: %v", p)
		}
	}()
	return f()
}
