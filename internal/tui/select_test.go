package tui

import (
	"bytes"
	"strings"
	"testing"
	"time"

	ktui "github.com/BackendStack21/kTerminalUI"
)

func findPos(t *testing.T, screen, sub string) (x, y int) {
	t.Helper()
	for row, line := range strings.Split(screen, "\n") {
		if idx := strings.Index(line, sub); idx >= 0 {
			return ktui.Width(line[:idx]), row
		}
	}
	t.Fatalf("missing %q in\n%s", sub, screen)
	return 0, 0
}

func (d *driver) mouse(k ktui.Key, x, y int) string {
	d.u.Handle(ktui.Event{Kind: ktui.EventMouse, Key: k, X: x, Y: y})
	return d.settle()
}

func (d *driver) drag(x0, y0, x1, y1 int) string {
	d.u.Handle(ktui.Event{Kind: ktui.EventMouse, Key: ktui.MouseLeft, X: x0, Y: y0})
	d.u.Handle(ktui.Event{Kind: ktui.EventMouse, Key: ktui.MouseDrag, X: x1, Y: y1})
	d.u.Handle(ktui.Event{Kind: ktui.EventMouse, Key: ktui.MouseRelease, X: x1, Y: y1})
	return d.settle()
}

func TestTranscriptDragSelectAndCopy(t *testing.T) {
	d := newDriver(t, 100, 30)
	d.events(ready)
	d.begin("fix alpha_beta")
	screen := d.events(
		ToolCall{"1", "shell", "go test ./internal/tui", ""},
		ToolResult{"1", "shell", "ok  internal/tui", "completed"},
		Text{false, "First line with alpha_beta value.\n\nSecond line with gamma_delta here.\n"},
		Done{}, Idle{},
	)

	// Single-line drag left-to-right copies the exact substring.
	x, y := findPos(t, screen, "alpha_beta")
	d.drag(x, y, x+len("alpha_beta")-1, y)
	if d.copied != "alpha_beta" {
		t.Fatalf("copied %q, want %q", d.copied, "alpha_beta")
	}
	want(t, d.draw(), "sent to the clipboard")

	// Reverse drag (right-to-left) copies the same substring.
	d.copied = ""
	d.drag(x+len("alpha_beta")-1, y, x, y)
	if d.copied != "alpha_beta" {
		t.Fatalf("reverse drag copied %q, want %q", d.copied, "alpha_beta")
	}

	// Drag starting in the gutter over '›' excludes the gutter mark.
	px, py := findPos(t, screen, "fix alpha_beta")
	d.copied = ""
	d.drag(1, py, px+len("fix alpha_beta")-1, py)
	if d.copied != "fix alpha_beta" {
		t.Fatalf("gutter drag copied %q, want %q", d.copied, "fix alpha_beta")
	}

	// Multi-line drag copies across lines cleanly with trailing blanks trimmed.
	_, y2 := findPos(t, screen, "Second line")
	d.copied = ""
	d.drag(x, y, x+len("Second line")-1, y2)
	if !strings.Contains(d.copied, "alpha_beta value.") || !strings.Contains(d.copied, "\n") {
		t.Fatalf("multi-line drag copied %q", d.copied)
	}
	for line := range strings.SplitSeq(d.copied, "\n") {
		if strings.HasSuffix(line, " ") {
			t.Fatalf("trailing space in copied line %q", line)
		}
	}

	// Dragging across a collapsed step copies text without toggling it open.
	sx, sy := findPos(t, screen, "go test ./internal/tui")
	d.copied = ""
	d.drag(sx, sy, sx+len("go test")-1, sy)
	if d.copied != "go test" {
		t.Fatalf("step drag copied %q, want %q", d.copied, "go test")
	}
	dont(t, d.draw(), "ok  internal/tui")

	// Clicking and releasing without dragging still toggles the step open.
	d.mouse(ktui.MouseLeft, sx, sy)
	d.mouse(ktui.MouseRelease, sx, sy)
	want(t, d.draw(), "ok  internal/tui")
}

func TestDragPausesTranscriptAutoScroll(t *testing.T) {
	d := newDriver(t, 100, 20)
	d.events(ready)
	d.begin("stream")
	screen := d.events(Text{false, "early target line\n"})
	x, y := findPos(t, screen, "target")
	d.mouse(ktui.MouseLeft, x, y)
	d.mouse(ktui.MouseDrag, x+5, y)
	if !d.u.transcript.free {
		t.Fatal("dragging in transcript did not pause auto-scroll")
	}
	// Incoming lines while dragging must not move the selected text away.
	d.events(Text{false, strings.Repeat("more output line\n", 30)})
	d.mouse(ktui.MouseRelease, x+5, y)
	if d.copied != "target" {
		t.Fatalf("copied %q after streaming during drag, want %q", d.copied, "target")
	}
}

func TestDoubleAndTripleClickSelect(t *testing.T) {
	d := newDriver(t, 100, 30)
	d.events(ready)
	d.begin("go")
	screen := d.events(Text{false, "Check function_name and another_word now.\n"}, Done{}, Idle{})

	x, y := findPos(t, screen, "function_name")
	// Double-click selects the word.
	d.mouse(ktui.MouseLeft, x+3, y)
	d.mouse(ktui.MouseRelease, x+3, y)
	d.clock = d.clock.Add(100 * time.Millisecond)
	d.mouse(ktui.MouseLeft, x+3, y)
	d.mouse(ktui.MouseRelease, x+3, y)
	if d.copied != "function_name" {
		t.Fatalf("double-click copied %q, want %q", d.copied, "function_name")
	}

	// Triple-click selects the whole line.
	d.clock = d.clock.Add(100 * time.Millisecond)
	d.mouse(ktui.MouseLeft, x+3, y)
	d.mouse(ktui.MouseRelease, x+3, y)
	if d.copied != "Check function_name and another_word now." {
		t.Fatalf("triple-click copied %q", d.copied)
	}

	// Double-click + drag extends selection by whole words.
	d.clock = d.clock.Add(time.Second)
	d.copied = ""
	ax, _ := findPos(t, screen, "another_word")
	d.mouse(ktui.MouseLeft, x+2, y)
	d.mouse(ktui.MouseRelease, x+2, y)
	d.clock = d.clock.Add(100 * time.Millisecond)
	d.mouse(ktui.MouseLeft, x+2, y)
	d.mouse(ktui.MouseDrag, ax+3, y)
	d.mouse(ktui.MouseRelease, ax+3, y)
	if d.copied != "function_name and another_word" {
		t.Fatalf("double-click drag copied %q, want %q", d.copied, "function_name and another_word")
	}
}

func TestWideRuneAndClusterSelection(t *testing.T) {
	d := newDriver(t, 100, 20)
	d.events(ready)
	d.begin("go")
	screen := d.events(Text{false, "hi 世界 cafe\u0301 ok\n"}, Done{}, Idle{})

	x, y := findPos(t, screen, "世界")
	// Start on the right half of '世' (x+1) and drag to '界' (x+2): both wide runes stay intact.
	d.drag(x+1, y, x+2, y)
	if d.copied != "世界" {
		t.Fatalf("wide drag copied %q, want %q", d.copied, "世界")
	}

	cx, cy := findPos(t, screen, "cafe\u0301")
	d.drag(cx, cy, cx+3, cy)
	if d.copied != "cafe\u0301" {
		t.Fatalf("combining mark drag copied %q, want %q", d.copied, "cafe\u0301")
	}
}

func TestSelectionHighlightsAndClears(t *testing.T) {
	d := newDriver(t, 80, 20)
	d.events(ready)
	d.begin("go")
	screen := d.events(Text{false, "highlight me please\n"}, Done{}, Idle{})

	// Baseline render has no reverse-video selection attribute.
	d.s.Repaint()
	d.draw()
	before := d.s.Render(nil)
	if bytes.Contains(before, []byte("\x1b[7m")) {
		t.Fatal("unexpected reverse video before selection")
	}

	x, y := findPos(t, screen, "highlight")
	d.drag(x, y, x+len("highlight")-1, y)
	d.s.Repaint()
	d.draw()
	during := d.s.Render(nil)
	if !bytes.Contains(during, []byte(";7m")) && !bytes.Contains(during, []byte("\x1b[7m")) {
		t.Fatalf("selection did not emit reverse highlight: %q", during)
	}

	// Esc clears selection without changing focus or quitting.
	d.key(ktui.KeyEsc)
	if d.u.sel.active {
		t.Fatal("esc did not clear selection")
	}
	d.s.Repaint()
	d.draw()
	after := d.s.Render(nil)
	if bytes.Contains(after, []byte("\x1b[7m")) {
		t.Fatal("reverse video remained after clearing selection")
	}

	// Wheel scroll clears selection.
	d.drag(x, y, x+4, y)
	if !d.u.sel.active {
		t.Fatal("selection not active")
	}
	d.mouse(ktui.WheelUp, x, y)
	if d.u.sel.active {
		t.Fatal("wheel scroll did not clear selection")
	}

	// Resize clears selection.
	d.drag(x, y, x+4, y)
	d.s.Resize(60, 20)
	d.draw()
	if d.u.sel.active {
		t.Fatal("resize did not clear selection")
	}
}

func TestShiftClickExtendsSelection(t *testing.T) {
	d := newDriver(t, 100, 20)
	d.events(ready)
	d.begin("go")
	screen := d.events(Text{false, "hello brave world\n"}, Done{}, Idle{})

	x, y := findPos(t, screen, "hello")
	d.drag(x, y, x+4, y)
	if d.copied != "hello" {
		t.Fatalf("initial drag copied %q", d.copied)
	}
	wx, _ := findPos(t, screen, "world")
	d.copied = ""
	d.mouse(ktui.Shift|ktui.MouseLeft, wx+4, y)
	d.mouse(ktui.MouseRelease, wx+4, y)
	if d.copied != "hello brave world" {
		t.Fatalf("shift-click copied %q, want %q", d.copied, "hello brave world")
	}
}

func TestComposerMouseAndKeyboardSelection(t *testing.T) {
	d := newDriver(t, 100, 20)
	d.events(ready)
	screen := d.typ("copy this phrase")

	// Drag inside composer selects and copies on release.
	x, y := findPos(t, screen, "this")
	d.drag(x, y, x+4, y)
	if d.copied != "this" {
		t.Fatalf("composer drag copied %q, want %q", d.copied, "this")
	}
	// Clicking places cursor inside the draft without losing text.
	d.mouse(ktui.MouseLeft, x, y)
	d.mouse(ktui.MouseRelease, x, y)
	if d.u.composer.area.Pos != len("copy ") {
		t.Fatalf("cursor pos %d, want %d", d.u.composer.area.Pos, len("copy "))
	}

	// Double-click in composer selects a word and copies on release.
	d.copied = ""
	d.clock = d.clock.Add(100 * time.Millisecond)
	d.mouse(ktui.MouseLeft, x+1, y)
	d.mouse(ktui.MouseRelease, x+1, y)
	if d.copied != "this" {
		t.Fatalf("composer double-click copied %q, want %q", d.copied, "this")
	}

	// Keyboard Shift+Right selects text; Ctrl+C when idle copies without clearing draft.
	d.copied = ""
	d.key(ktui.KeyHome)
	d.key(ktui.Shift|ktui.KeyRight, ktui.Shift|ktui.KeyRight, ktui.Shift|ktui.KeyRight, ktui.Shift|ktui.KeyRight)
	d.key(ktui.Ctrl | 'c')
	if d.copied != "copy" {
		t.Fatalf("ctrl+c copied %q, want %q", d.copied, "copy")
	}
	if d.u.composer.area.Text != "copy this phrase" {
		t.Fatalf("ctrl+c with selection cleared draft: %q", d.u.composer.area.Text)
	}
	// Second Ctrl+C (no selection left) clears the draft as usual.
	d.key(ktui.Ctrl | 'c')
	if d.u.composer.area.Text != "" {
		t.Fatalf("second ctrl+c did not clear draft: %q", d.u.composer.area.Text)
	}

	// While a turn is running, Ctrl+C still stops the turn immediately even with a selection,
	// while Ctrl+Shift+C copies the selection without stopping.
	d.begin("work")
	d.typ("next draft")
	d.key(ktui.Ctrl | 'g') // select all in composer
	d.copied = ""
	d.key(ktui.Ctrl | ktui.Shift | 'c')
	if d.copied != "next draft" || d.stops != 0 {
		t.Fatalf("ctrl+shift+c copied %q, stops %d", d.copied, d.stops)
	}
	d.key(ktui.Ctrl | 'g')
	d.key(ktui.Ctrl | 'c')
	if d.stops != 1 {
		t.Fatalf("ctrl+c while busy did not stop turn (stops=%d)", d.stops)
	}
}

func TestViewerAndBrowserSelectionAndCopy(t *testing.T) {
	d := newDriver(t, 120, 24)
	d.events(ready)
	d.pages[Results] = Page{Rows: []Row{
		{Key: "r1", Text: "LEFT_ROW_ONE", Detail: Doc{Title: "Details", Text: "RIGHT_LINE_ONE\nRIGHT_LINE_TWO"}.Detail},
		{Key: "r2", Text: "LEFT_ROW_TWO"},
	}}
	d.typ("/results")
	d.key(ktui.KeyEnter)
	screen := d.settle()

	// Drag across two lines in the right detail pane must NOT include left list text.
	rx1, ry1 := findPos(t, screen, "RIGHT_LINE_ONE")
	rx2, ry2 := findPos(t, screen, "RIGHT_LINE_TWO")
	d.drag(rx1, ry1, rx2+len("RIGHT_LINE_TWO")-1, ry2)
	if d.copied != "RIGHT_LINE_ONE\nRIGHT_LINE_TWO" {
		t.Fatalf("detail pane drag copied %q", d.copied)
	}
	if strings.Contains(d.copied, "LEFT_ROW") {
		t.Fatalf("detail pane selection bled into left pane: %q", d.copied)
	}

	// Esc clears selection without closing the browser.
	d.key(ktui.KeyEsc)
	if !d.u.browser.open {
		t.Fatal("first esc closed browser instead of clearing selection")
	}

	// 'y' in browser copies the selected row's detail text.
	d.copied = ""
	d.key('y')
	if d.copied != "RIGHT_LINE_ONE\nRIGHT_LINE_TWO" {
		t.Fatalf("browser y copied %q", d.copied)
	}

	// Open full-screen viewer ('o') and drag-select inside it.
	screen = d.key('o')
	vx, vy := findPos(t, screen, "RIGHT_LINE_TWO")
	d.copied = ""
	d.drag(vx, vy, vx+len("RIGHT_LINE")-1, vy)
	if d.copied != "RIGHT_LINE" {
		t.Fatalf("viewer drag copied %q, want %q", d.copied, "RIGHT_LINE")
	}
	// 'y' while selection is active copies the selection and clears it;
	// pressing 'y' again copies the full document.
	d.copied = ""
	d.key('y')
	if d.copied != "RIGHT_LINE" {
		t.Fatalf("viewer y with selection copied %q", d.copied)
	}
	d.copied = ""
	d.key('y')
	if d.copied != "RIGHT_LINE_ONE\nRIGHT_LINE_TWO" {
		t.Fatalf("viewer y without selection copied %q", d.copied)
	}
}

func TestApprovalSheetSelectionIsSafe(t *testing.T) {
	longCmd := "echo " + strings.Repeat("abcdefghij", 10)
	d, answers := ask(t, 60, 24, longCmd)
	d.sleep(2 * time.Second)
	screen := d.draw()

	// Find the wrapped command lines (second and third lines have '↪').
	x1, y1 := findPos(t, screen, "│ echo")
	_, y2 := findPos(t, screen, "↪ efghij")
	d.drag(x1, y1, 58, y2)
	if len(*answers) > 0 {
		t.Fatalf("dragging in approval sheet answered it: %v", *answers)
	}
	if d.copied != longCmd {
		t.Fatalf("approval drag copied %q, want unwrapped %q", d.copied, longCmd)
	}

	// Pressing 'y' while a selection is active on an armed approval copies
	// the selection and disarms instead of approving.
	d.copied = ""
	d.key('y')
	d.sleep(time.Second)
	if len(*answers) > 0 {
		t.Fatalf("y with active selection approved the command: %v", *answers)
	}
	if d.copied != longCmd {
		t.Fatalf("y with active selection copied %q, want %q", d.copied, longCmd)
	}
}
