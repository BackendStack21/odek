package tui

import (
	"image"
	"strings"
	"testing"
	"time"

	ktui "github.com/BackendStack21/kTerminalUI"
)

func TestComposerClickWithCompletionOpenDoesNotPanic(t *testing.T) {
	d := newDriver(t, 100, 24)
	d.events(ready)
	d.choices = []Choice{{"@README.md", "file"}}
	screen := d.typ("hello @REA")
	want(t, screen, "@README.md")

	// Clicking before '@' moves cursor left of c.from.
	x, y := findPos(t, screen, "hello @REA")
	d.mouse(ktui.MouseLeft, x+1, y)
	d.mouse(ktui.MouseRelease, x+1, y)

	// Pressing Tab or Enter must not panic with slice bounds out of range.
	d.key(ktui.KeyTab)
	d.key(ktui.KeyEnter)
}

func TestComposerEnterEmptyChoiceDoesNotPanic(t *testing.T) {
	d := newDriver(t, 100, 24)
	d.events(ready)
	d.u.models = []Choice{{Text: "", Help: "empty"}}
	d.typ("/model ")
	// Pressing Enter with an empty choice text must not panic on ch.Text[1:].
	d.key(ktui.KeyEnter)
}

func TestApprovalSettledOnTickNotHalfDrawn(t *testing.T) {
	d := newDriver(t, 100, 24)
	d.events(ready)
	answered := ""
	d.events(Approval{
		ID:      "keep1",
		Title:   "Apply memory update?",
		Risk:    "memory",
		Command: "promote fact",
		Keep:    true,
		Answer:  func(a string) { answered = a },
	})
	d.sleep(2 * time.Second)
	d.key('n')
	d.clock = d.clock.Add(holdFor + 10*time.Millisecond)
	d.u.Handle(ktui.Event{Kind: ktui.EventUser, Data: tick{}})
	screen := d.draw()
	if answered != "deny" {
		t.Fatalf("answered = %q, want deny", answered)
	}
	dont(t, screen, "Apply memory update?", "promote fact")
}

func TestOpenedClearsRecoveryAndHoldsQueueOnError(t *testing.T) {
	d := newDriver(t, 100, 24)
	d.events(ready)
	d.u.session = "s1"
	d.u.compose("resume work", &Recovery{Revision: 3, Generation: "g1"})
	// Opening a new session (ID == "") must drop the old session's Recovery checkpoint.
	d.u.openSession("")
	d.events(Opened{N: d.u.opens, ID: ""}, Restored{})
	if d.u.composer.resume != nil {
		t.Fatalf("composer.resume leaked into new session: %+v", d.u.composer.resume)
	}

	// Queueing a prompt while opening, then receiving an Open error, must hold
	// the queued prompt instead of leaving it unheld and unpumped forever.
	d.u.openSession("missing")
	d.typ("for missing session")
	d.key(ktui.KeyEnter)
	d.events(Opened{N: d.u.opens, Error: "session not found"})
	if len(d.prompts) != 0 {
		t.Fatalf("prompt was sent to wrong session: %+v", d.prompts)
	}
	if len(d.u.queue) != 1 || !d.u.queue[0].held {
		t.Fatalf("queued prompt should be held after failed Open: %+v", d.u.queue)
	}
}

func TestBrowserTabClickRespectsInsetAndCollapse(t *testing.T) {
	d := newDriver(t, 100, 24)
	d.events(ready)
	d.typ("/sessions")
	screen := d.key(ktui.KeyEnter)

	// Clicking the LAST character of "Now" must activate the Now tab.
	nx, ny := findPos(t, screen, "Now")
	d.mouse(ktui.MouseLeft, nx+len("Now")-1, ny)
	if d.u.browser.tab != Now {
		t.Fatalf("clicking last column of Now left tab on %v", d.u.browser.tab)
	}

	// When narrow so tabs collapse into "[ ] other tabs", clicking where
	// hidden tabs used to sit must not switch tabs.
	d.s.Resize(36, 20)
	narrow := d.draw()
	want(t, narrow, "[ ] other tabs")
	ox, oy := findPos(t, narrow, "other")
	d.mouse(ktui.MouseLeft, ox, oy)
	if d.u.browser.tab != Now {
		t.Fatalf("clicking collapsed tab hint switched tab to %v", d.u.browser.tab)
	}
}

func TestPictureAtClampsOvershoot(t *testing.T) {
	p := &picture{scaled: image.NewRGBA(image.Rect(0, 0, 1, 1))}
	// Simulate Catmull-Rom overshoot: R=255, G=255, B=255 with alpha=128 (so ch*255/a = 508 > 255).
	p.scaled.Pix[0], p.scaled.Pix[1], p.scaled.Pix[2], p.scaled.Pix[3] = 255, 0, 0, 128
	got, ok := p.at(0, 0)
	if !ok {
		t.Fatal("expected solid pixel")
	}
	if want := ktui.RGB(0xff0000); got != want {
		t.Fatalf("at() = %#x, want %#x (unclamped channel overflow)", uint32(got), uint32(want))
	}
	// Also check green channel doesn't overflow into red.
	p.scaled.Pix[0], p.scaled.Pix[1], p.scaled.Pix[2], p.scaled.Pix[3] = 0, 255, 0, 128
	got, _ = p.at(0, 0)
	if want := ktui.RGB(0x00ff00); got != want {
		t.Fatalf("at() green = %#x, want %#x", uint32(got), uint32(want))
	}
}

// Keep unused import check clean if strings is used in future assertions.
var _ = strings.Contains
