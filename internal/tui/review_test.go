package tui

import (
	"fmt"
	"strings"
	"testing"
	"time"

	ktui "github.com/BackendStack21/kTerminalUI"
)

func ask(t *testing.T, w, h int, command string) (*driver, *[]string) {
	answers := new([]string)
	a := approval(answers)
	a.Command = command
	d := newDriver(t, w, h)
	d.events(ready)
	d.begin("go")
	d.events(a)
	d.key(ktui.KeyTab)
	return d, answers
}

// No key moves past a line that was not on the screen.
func TestApprovalSkipsNoLine(t *testing.T) {
	const evil = "touch evil"
	for _, w := range []int{60, 80, 100} {
		for h := 8; h < 34; h++ {
			for _, k := range []ktui.Key{ktui.KeyPgDn, ' ', ktui.KeyEnd, 'G', ktui.KeyDown} {
				lines := make([]string, 60)
				for i := range lines {
					lines[i] = fmt.Sprintf("echo %d.", i)
				}
				lines[8+h] = evil
				d, answers := ask(t, w, h, strings.Join(lines, "\n"))
				shown := d.draw()
				for range 80 {
					d.u.Handle(ktui.Event{Kind: ktui.EventKey, Key: k})
					d.u.Handle(ktui.Event{Kind: ktui.EventKey, Key: k}) // two for one frame
					shown += d.draw()
				}
				d.settle()
				d.sleep(2 * time.Second)
				d.key('y')
				d.sleep(time.Second)
				d.settle()
				for _, line := range lines {
					if len(*answers) > 0 && !strings.Contains(shown, line) {
						t.Fatalf("%dx%d, key %v: approved, but %q was never shown", w, h, k, line)
					}
				}
				if h > 10 && len(*answers) == 0 {
					t.Fatalf("%dx%d, key %v: read, but cannot be approved\n%s", w, h, k, d.draw())
				}
			}
		}
	}
}

// What covers an approval, or takes the keyboard from it, begins its quiet
// time again.
func TestApprovalIsDisarmedWhenCovered(t *testing.T) {
	d, answers := ask(t, 100, 30, "curl https://x")
	d.sleep(2 * time.Second)
	d.key(ktui.Ctrl | 'p')
	d.typ("memory")
	d.key(ktui.KeyEnter)
	d.key(ktui.KeyTab)
	d.sleep(5 * time.Millisecond)
	d.key('y')
	d.sleep(time.Second)
	if len(*answers) > 0 {
		t.Fatal("approved by a key for the page above it")
	}
	d.sleep(time.Second)
	d.key('y')
	d.sleep(time.Second)
	if len(*answers) != 1 {
		t.Errorf("cannot be approved any more\n%s", d.draw())
	}

	// An answer to another question moves on to it.
	d, answers = ask(t, 100, 30, "curl https://x")
	d.sleep(2 * time.Second)
	other := new([]string)
	b := approval(other)
	b.ID = "b"
	d.u.asks = append([]sheet{newApproval(b, d.u.now())}, d.u.asks...)
	d.settle()
	d.sleep(2 * time.Second)
	d.key('y')
	d.sleep(50 * time.Millisecond)
	d.key('t')
	d.sleep(200 * time.Millisecond)
	if len(*other) != 1 || len(*answers) != 0 {
		t.Errorf("answered %q and %q, want only the first", *other, *answers)
	}
}

func TestApprovalNeedsRoom(t *testing.T) {
	d, answers := ask(t, 30, 20, "ls")
	d.sleep(2 * time.Second)
	want(t, d.key('y'), "too narrow")
	d.sleep(time.Second)
	if len(*answers) > 0 {
		t.Error("approved without a sight of where it runs")
	}
}

func TestSeconds(t *testing.T) {
	for s, want := range map[int]string{0: "0s", 59: "59s", 60: "1m", 70: "1m10s", 80: "1m20s", 600: "10m", 3600: "1h", 3610: "1h0m10s", 3660: "1h1m", 36000: "10h"} {
		if got := seconds(time.Duration(s) * time.Second); got != want {
			t.Errorf("%d s is %q, want %q", s, got, want)
		}
	}
}

func TestOpenedStepShowsWhatCameLater(t *testing.T) {
	d := newDriver(t, 100, 30)
	d.events(ready)
	d.begin("go")
	d.events(Text{true, "first part. "})
	d.key(ktui.KeyTab)
	want(t, d.key(ktui.KeyEnter), "first part")
	want(t, d.events(Text{true, "second part."}, ToolCall{"1", "shell", "ls", ""}), "first part. second part.")
}

func TestFindGoesOnInTheReader(t *testing.T) {
	d := newDriver(t, 100, 20)
	d.events(ready)
	d.begin("go")
	d.events(Text{false, "hello needle world"}, Done{}, Idle{})
	d.key(ktui.KeyTab, '/')
	d.typ("needle")
	d.key(ktui.KeyEnter)
	dont(t, d.key('o', 'n'), "no match")
}

func TestRefreshKeepsTheRow(t *testing.T) {
	d := newDriver(t, 120, 20)
	d.events(ready)
	d.pages[Now] = Page{Every: 2 * time.Second, Rows: []Row{{Key: "x1", Text: "One"}, {Key: "x2", Text: "Two"}, {Key: "x3", Text: "Three"}}}
	d.typ("/jobs")
	d.key(ktui.KeyEnter)
	d.key(ktui.KeyDown, ktui.KeyDown)
	for range 3 {
		d.sleep(3 * time.Second)
		d.settle()
		if r := d.u.browser.page().row(); r.Key != "x3" {
			t.Fatalf("the cursor moved to %s", r.Key)
		}
	}
}

func TestDraftSurvivesHistory(t *testing.T) {
	d := newDriver(t, 100, 20)
	d.events(ready)
	d.begin("old prompt")
	d.events(Done{}, Idle{})
	d.typ("my draft")
	d.key(ktui.KeyUp)
	d.typ("x")
	want(t, d.key(ktui.KeyUp), "› my draft")
}

func TestWheelWithNothingToScroll(t *testing.T) {
	d := newDriver(t, 100, 20)
	d.events(ready)
	d.begin("p")
	d.u.Handle(ktui.Event{Kind: ktui.EventMouse, Key: ktui.WheelUp, X: 3, Y: 3})
	for i := range 30 {
		d.events(Notice{fmt.Sprint("note ", i, "."), false})
	}
	want(t, d.draw(), "note 29.")
}

func TestClickAtAnyWidth(t *testing.T) {
	for w := 96; w < 106; w++ {
		d := newDriver(t, w, 20)
		d.events(ready)
		d.pages[Results] = Page{Rows: []Row{{Key: "x1", Text: "One"}, {Key: "x2", Text: "Two"}}}
		d.typ("/results")
		d.key(ktui.KeyEnter)
		d.settle()
		x, moves := w*2/3, w-2 < wide // beside the list are the details
		y := -1
		for i, line := range strings.Split(d.draw(), "\n") {
			if strings.Contains(line, "Two") {
				y = i
			}
		}
		d.u.Handle(ktui.Event{Kind: ktui.EventMouse, Key: ktui.MouseLeft, X: x, Y: y})
		if got := d.u.browser.page().row().Key == "x2"; got != moves {
			t.Errorf("width %d: a click in column %d selects the row: %v, want %v", w, x, got, moves)
		}
	}
}

func TestResultReplacesThePalette(t *testing.T) {
	d := newDriver(t, 100, 20)
	d.events(ready)
	d.key(ktui.Ctrl | 'p')
	d.u.result(Result{Prompt: "recover this"})
	d.typ("!")
	if got := d.u.composer.area.Text; got != "recover this!" {
		t.Errorf("the composer has %q", got)
	}
}
