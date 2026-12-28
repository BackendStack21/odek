package tui

import (
	"context"
	"fmt"
	"strings"
	"testing"
	"time"

	ktui "github.com/BackendStack21/kTerminalUI"
)

// FuzzUI sends keys, events and sizes in any order and checks what must
// always hold.
func FuzzUI(f *testing.F) {
	f.Add([]byte("\x00\x01\x02\x03\x04\x05\x06\x07\x08\x09\x0a\x0b\x0c\x0d\x0e\x0f"))
	f.Add([]byte(strings.Repeat("\x20hello\x0d\x01\x05\x06\x10\x11\x02\x12", 4)))
	f.Add([]byte("\x40/now\x0d\x1b\x40/settings\x0d\x0e\x0f\x1b\x1b\x03\x03"))
	keys := []ktui.Key{ktui.KeyEnter, ktui.KeyEsc, ktui.KeyTab, ktui.KeyUp, ktui.KeyDown, ktui.KeyLeft, ktui.KeyRight, ktui.KeyPgUp, ktui.KeyPgDn,
		ktui.KeyBackspace, ktui.KeyHome, ktui.KeyEnd, ktui.Ctrl | 'c', ktui.Ctrl | 'p', ktui.Ctrl | 'o', ktui.Ctrl | 'r', ktui.Ctrl | 'v', ktui.Ctrl | 'x',
		ktui.Ctrl | 'j', '/', '@', '[', ']', 'y', 't', 'n', 'c', 'w', 'o', 'd', 'a', 'x', ' '}
	f.Fuzz(func(t *testing.T, script []byte) {
		if len(script) > 300 {
			script = script[:300]
		}
		d := newDriver(t, 80, 24)
		page := Page{Rows: []Row{{Head: true, Text: "H"}, {Key: "a", Text: "row", Detail: Doc{Title: "T", Text: "x\ny"}.Detail, Actions: []Action{
			{Key: 'd', Label: "delete", Confirm: "Sure?"}, {Key: 'x', Label: "word", Word: "yes", Confirm: "Sure?"},
			{Key: 'a', Label: "form", Fields: []Field{{Name: "a", Label: "A"}, {Name: "b", Label: "B", Options: []string{"1", "2"}}, {Name: "c", Label: "C", Lines: true}}}}}}}
		for i := range page.Rows[1].Actions {
			page.Rows[1].Actions[i].Do = func(context.Context, map[string]string) (Result, error) {
				return Result{Notice: "done", Reload: true}, nil
			}
		}
		for i := range tabs {
			d.pages[i] = page
		}
		d.choices = []Choice{{"@main.go", ""}, {"@sess:x", ""}}
		d.events(ready)

		pending := map[string]bool{} // approvals that were asked for and not settled
		n, turns := 0, 0
		answer := func(id string, typed, trust bool) func(string) {
			return func(a string) {
				if !pending[id] {
					t.Fatalf("%s was answered %q but is not pending", id, a)
				}
				if a == "trust" && (!trust || typed) {
					t.Fatalf("%s was trusted", id)
				}
				delete(pending, id)
			}
		}
		for i := 0; i < len(script); i++ {
			b := script[i]
			busy := d.u.busy
			switch {
			case b < 0x60:
				d.key(keys[int(b)%len(keys)])
			case b < 0x68:
				d.sleep(time.Duration(b-0x5f) * 400 * time.Millisecond)
			case b < 0x70:
				d.s.Resize(1+int(b&7)*23, 1+int(b&3)*9)
			case b < 0x78:
				d.typ("héllo 世界"[:6])
			case b < 0x80:
				d.paste("pasted\ntext /a.png")
			case b < 0x90:
				d.events(Text{b&1 == 0, "some *text* `x\n\n- "})
			case b < 0xa0:
				d.events(ToolCall{fmt.Sprint(b & 3), "shell", "ls", ""})
			case b < 0xb0:
				d.events(ToolResult{fmt.Sprint(b & 3), "shell", "out\nput", "completed"})
			case b < 0xc0 && busy:
				n++
				id := fmt.Sprint("a", n)
				typed, trust := b&1 == 0, b&2 == 0
				pending[id] = true
				d.events(Approval{ID: id, Title: "Allow?", Risk: "r", Command: strings.Repeat("line\n", int(b&15)*3), Typed: typed, AllowTrust: trust,
					Friction: b&4 == 0, Timeout: time.Hour, Answer: answer(id, typed, trust)})
			case b < 0xc8 && busy:
				d.events(Question{ID: "q", Text: "Well?", Timeout: time.Minute, Answer: func(string, bool) {}}, Gone{ID: "q", Reason: "too long"})
			case b < 0xcc:
				d.events(Superseded{"revised"}, Notice{"note", b&1 == 0}, Plan{1, 2}, Jobs{int(b & 3)}, Activity{"again"}, Context{int(b) * 100, 40000})
			case b < 0xd0:
				d.events(Subagent{ID: "s", Goal: "look", Phase: "running", Step: 2, Log: "→ ls"})
			case b < 0xe0 && busy:
				// The end of a turn is the end of what it asked.
				clear(pending)
				if b&1 == 0 {
					d.events(Done{Stats: "1s"}, Idle{})
				} else {
					d.events(Failed{Text: "no"}, Idle{})
				}
			case b >= 0xe0:
				if d.u.opens > 0 {
					// An answer to an earlier call changes nothing.
					o := Opened{N: d.u.opens - int(b>>2&1), ID: fmt.Sprint("s", b&3), Title: "title"}
					if b&8 == 0 {
						o = Opened{N: o.N, Error: "gone"}
					}
					late := d.u.opening && o.N != d.u.opens
					if o.N == 0 || !d.u.opening && o.N != d.u.opens {
						break
					}
					if !late {
						clear(pending)
					}
					d.events(o)
					if d.u.opening != late {
						t.Fatalf("opening is %v after the answer to call %d of %d", d.u.opening, o.N, d.u.opens)
					}
					if o.Error == "" {
						d.events(UserText{"earlier"}, Text{false, "answer"}, Restored{})
					}
				}
			}
			if d.u.busy && !busy {
				turns++
			}
			if d.u.quit {
				return
			}
			if d.u.finding && d.u.target() != any(&d.u.transcript) {
				t.Fatalf("the search is open, but the keys go elsewhere\n%s", d.draw())
			}
		}
		// It comes to rest: no turn, no question, no spinner.
		clear(pending)
		if d.u.opening {
			d.events(Opened{N: d.u.opens, ID: "end"}, Restored{})
		}
		d.events(Idle{}, Jobs{0})
		d.u.queue = nil
		d.events(Failed{Cancelled: true}, Idle{})
		for range 8 {
			d.key(ktui.KeyEsc)
		}
		d.sleep(time.Minute)
		d.settle()
		if d.u.busy || len(d.u.asks) > 0 || d.u.due != 0 {
			t.Fatalf("no rest: busy %v, %d questions, next frame in %v\n%s", d.u.busy, len(d.u.asks), d.u.due, d.draw())
		}
		if d.u.target() != any(&d.u.composer) {
			t.Fatalf("esc does not lead back\n%s", d.draw())
		}
		// A size that was seen before leaves no traces, except in a text with
		// more lines than there is room for: where that is scrolled to
		// depends on where it was.
		if d.u.composer.area.Lines(31) > 3 {
			d.u.composer.set("")
		}
		d.s.Resize(80, 24)
		d.draw()
		first := d.draw()
		d.s.Resize(33, 9)
		d.draw()
		d.s.Resize(80, 24)
		d.draw()
		if again := d.draw(); again != first {
			t.Fatalf("the screen differs after a resize:\n%s\n---\n%s", first, again)
		}
	})
}

func FuzzDropped(f *testing.F) {
	for _, s := range []string{"/a.png", `'/a b.png' "/c.pdf"`, `/a\`, "file:///%2", `"`} {
		f.Add(s)
	}
	f.Fuzz(func(t *testing.T, s string) {
		for _, p := range dropped(s) {
			if p == "" || strings.Contains(p, "\n") {
				t.Errorf("dropped(%q) has %q", s, p)
			}
		}
	})
}
