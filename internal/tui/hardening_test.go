package tui

import (
	"strings"
	"testing"
	"time"

	ktui "github.com/BackendStack21/kTerminalUI"
)

func TestExpandedRunningToolCardUpdatesOnToolResult(t *testing.T) {
	d := newDriver(t, 80, 24)
	d.u.apply(ToolCall{ID: "t1", Name: "shell", Args: `{"command":"echo hi"}`, Brief: "echo hi"})
	it := d.u.transcript.step(tool, "t1")
	if it == nil {
		t.Fatal("tool item missing")
	}
	it.open = true
	d.draw()

	// Deliver ToolResult and redraw; output must be rendered (not blank).
	d.u.apply(ToolResult{ID: "t1", Name: "shell", Output: "hello-from-tool", Outcome: "ok"})
	d.draw()
	if !strings.Contains(it.shown, "hello-from-tool") {
		t.Fatalf("expanded tool card went blank after ToolResult: shown=%q whole=%v", it.shown, it.whole)
	}
}

func TestTypedApprovalCannotConfirmWhenNarrowOrDisarmed(t *testing.T) {
	d := newDriver(t, 80, 24)
	var answer string
	d.u.apply(Approval{
		ID:      "a1",
		Title:   "Run this command?",
		Risk:    "destructive",
		Command: "rm -rf /tmp/foo",
		Typed:   true,
		Answer:  func(a string) { answer = a },
	})
	d.draw()
	d.clock = d.clock.Add(2 * time.Second)
	d.draw()
	for _, r := range "approve" {
		d.u.Handle(ktui.Event{Kind: ktui.EventKey, Key: ktui.Key(r)})
	}
	d.clock = d.clock.Add(500 * time.Millisecond)

	// Resize narrower than minSheet (40 cols); sheet must disarm and clear typed word.
	d.s = ktui.NewScreen(30, 24)
	d.draw()
	d.u.Handle(ktui.Event{Kind: ktui.EventKey, Key: ktui.KeyEnter})
	if answer != "" {
		t.Fatalf("typed approval confirmed while too narrow: answer=%q", answer)
	}
}

func TestSelectionExtractMidLineWrapDoesNotInjectSpace(t *testing.T) {
	// Region x0=5..x1=15 (10 cols wide). Row 0 fills cols 5..15 with "abcdefghij",
	// row 1 has joinMark '↪' at col 3 (x0-2) and continues with "klmno".
	// Selecting from mid-line col 8 on row 0 ("defghij") to col 9 on row 1 ("klmno")
	// must join as "defghijklmno" without a spurious space.
	row0 := "     abcdefghij"
	row1 := "   ↪ klmno     "
	screen := row0 + "\n" + row1
	s := selection{
		active: true,
		region: region{x0: 5, hitX0: 3, y0: 0, x1: 15, y1: 2, joinMark: '↪'},
		anchor: point{x: 8, y: 0},
		head:   point{x: 9, y: 1},
	}
	got := s.extract(screen)
	if got != "defghijklmno" {
		t.Fatalf("mid-line wrapped extract = %q, want %q", got, "defghijklmno")
	}
}
