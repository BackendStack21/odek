package tui

import (
	"fmt"
	"strings"
	"testing"
	"time"

	ktui "github.com/BackendStack21/kTerminalUI"
)

// long is an interface with a long conversation in it.
func long(t testing.TB, items int) *driver {
	f := &fake{clock: time.Unix(1e9, 0), pages: map[Tab]Page{}}
	u := New(f, f, Prefs{}, nil)
	u.now = func() time.Time { return f.clock }
	t.Cleanup(u.Close)
	d := &driver{f, u, ktui.NewScreen(200, 60)}
	f.screen = d.s.String
	d.events(ready, Opened{ID: "s", Title: "long"})
	for i := range items / 5 {
		d.u.Mail.Put(UserText{fmt.Sprint("prompt ", i)})
		d.u.Mail.Put(ToolCall{fmt.Sprint(i), "shell", "go test ./...", ""})
		d.u.Mail.Put(ToolResult{fmt.Sprint(i), "shell", strings.Repeat("ok pkg\n", 50), "completed"})
		d.u.Mail.Put(Text{true, "thinking about it"})
		d.u.Mail.Put(Text{false, "The **answer** is `x`:\n\n- one\n- two\n\n```go\nfunc f() {}\n```\n"})
	}
	d.events(Restored{})
	return d
}

func best(n int, f func()) time.Duration {
	least := time.Hour
	for range n {
		began := time.Now()
		f()
		least = min(least, time.Since(began))
	}
	return least
}

// TestFrameTime pins what makes the interface feel instant. The limits are ten
// times what a slow computer needs, so that only a change of kind fails.
func TestFrameTime(t *testing.T) {
	if testing.Short() || raceEnabled {
		t.Skip("measures time")
	}
	d := long(t, 500)
	if took := best(30, func() { d.draw() }); took > 20*time.Millisecond {
		t.Errorf("a frame without changes takes %v", took)
	}
	d.typ("go")
	d.key(ktui.KeyEnter)
	d.events(Started{})
	text := strings.Repeat("A line of an answer that has **some** markup.\n\n", 1000)
	d.events(Text{false, text})
	if took := best(30, func() {
		d.clock = d.clock.Add(time.Second)
		d.u.Mail.Put(Text{false, "word "})
		for _, p := range d.posted {
			d.u.Handle(ktui.Event{Kind: ktui.EventUser, Data: p})
		}
		d.posted = nil
		d.draw()
	}); took > 100*time.Millisecond {
		t.Errorf("a frame that adds to an answer of %d KB takes %v", len(text)>>10, took)
	}
}

func TestFrameAllocates(t *testing.T) {
	d := long(t, 500)
	d.u.Draw(d.s.View())
	if n := testing.AllocsPerRun(50, func() { d.u.Draw(d.s.View()) }); n > 20 {
		t.Errorf("a frame without changes allocates %v times", n)
	}
}

// TestIdle makes sure that nothing wakes up an interface that waits.
func TestIdle(t *testing.T) {
	d := long(t, 50)
	d.sleep(time.Minute)
	d.draw()
	if d.u.due != 0 {
		t.Errorf("an idle interface asks for a frame in %v", d.u.due)
	}
}

func BenchmarkFrame(b *testing.B) {
	d := long(b, 500)
	b.ReportAllocs()
	for b.Loop() {
		d.u.Draw(d.s.View())
	}
}

func BenchmarkStream(b *testing.B) {
	d := long(b, 500)
	d.typ("go")
	d.key(ktui.KeyEnter)
	d.events(Started{}, Text{false, strings.Repeat("A line of an answer that has **some** markup.\n\n", 1000)})
	for b.Loop() {
		d.clock = d.clock.Add(16 * time.Millisecond)
		d.u.Mail.Put(Text{false, "word "})
		for _, p := range d.posted {
			d.u.Handle(ktui.Event{Kind: ktui.EventUser, Data: p})
		}
		d.posted = nil
		d.u.Draw(d.s.View())
	}
}
