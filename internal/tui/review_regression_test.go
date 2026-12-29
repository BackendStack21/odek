package tui

import (
	"context"
	"testing"

	ktui "github.com/BackendStack21/kTerminalUI"
)

func TestBrowserMouseClicksBlockedWhileModalFormOpen(t *testing.T) {
	d := newDriver(t, 100, 24)
	d.events(ready)
	d.pages[Sessions] = Page{
		Rows: []Row{
			{
				Key:  "s1",
				Text: "first session",
				Actions: []Action{{
					Key:     'd',
					Label:   "delete",
					Confirm: "Delete first session?",
					Do:      func(context.Context, map[string]string) (Result, error) { return Result{}, nil },
				}},
			},
			{Key: "s2", Text: "second session"},
		},
	}
	d.pages[Now] = Page{Rows: []Row{{Key: "n1", Text: "now item"}}}
	d.typ("/sessions")
	d.key(ktui.KeyEnter)
	screen := d.settle()
	want(t, screen, "first session")

	// Open modal confirmation form over the browser.
	d.key('d')
	screen = d.draw()
	if d.u.form == nil {
		t.Fatal("expected modal form to be open")
	}
	tabBefore := d.u.browser.tab
	cursorBefore := d.u.browser.page().list.Cursor

	// Click on the "Now" tab in the browser tab bar while modal form is open.
	x, y := findPos(t, screen, "Now")
	d.mouse(ktui.MouseLeft, x, y)
	d.mouse(ktui.MouseRelease, x, y)
	if d.u.browser.tab != tabBefore {
		t.Fatalf("browser tab switched to %v while modal form was open", d.u.browser.tab)
	}

	// Click on the second session row while modal form is open.
	x2, y2 := findPos(t, screen, "second session")
	d.mouse(ktui.MouseLeft, x2, y2)
	d.mouse(ktui.MouseRelease, x2, y2)
	if d.u.browser.page().list.Cursor != cursorBefore {
		t.Fatalf("browser cursor moved to %d while modal form was open", d.u.browser.page().list.Cursor)
	}
}

func TestTranscriptDoubleClickFreezesAutoScroll(t *testing.T) {
	d := newDriver(t, 100, 24)
	d.events(ready, UserText{Text: "hello"}, Text{Text: "alpha beta gamma"})
	screen := d.draw()
	if d.u.transcript.free {
		t.Fatal("expected transcript auto-scroll to be active initially")
	}
	x, y := findPos(t, screen, "beta")
	d.mouse(ktui.MouseLeft, x, y)
	d.mouse(ktui.MouseRelease, x, y)
	d.mouse(ktui.MouseLeft, x, y)
	d.mouse(ktui.MouseRelease, x, y)
	if !d.u.sel.active {
		t.Fatal("expected double-click to activate word selection")
	}
	if !d.u.transcript.free {
		t.Fatal("expected double-click selection in transcript to freeze auto-scroll")
	}
}
