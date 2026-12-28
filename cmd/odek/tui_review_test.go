//go:build linux || darwin

package main

import (
	"bytes"
	"context"
	"fmt"
	"image"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/BackendStack21/odek/internal/bgproc"
	"github.com/BackendStack21/odek/internal/config"
	"github.com/BackendStack21/odek/internal/session"
	"github.com/BackendStack21/odek/internal/tui"
)

// A session takes its jobs along when it is deleted, also after odek went on
// without the sandbox.
func TestTUIDeleteStopsJobs(t *testing.T) {
	c := startTUI(t, "", func(r *config.ResolvedConfig) { r.Background.Enabled = true })
	defer c.quit()
	for _, host := range []bool{false, true} {
		if host {
			c.b.useHost()
		}
		env := c.b.env.Load()
		s, err := env.store.Create([]session.Message{{Role: "user", Content: "x"}}, "m", "t")
		if err != nil {
			t.Fatal(err)
		}
		j, err := env.bg.Start(s.ID, "sleep 30", "", 0)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := c.b.deleteSession(t.Context(), env, s.ID); err != nil {
			t.Fatal(err)
		}
		for end := time.Now().Add(5 * time.Second); ; time.Sleep(10 * time.Millisecond) {
			if got, ok := env.bg.Get(s.ID, j.ID); !ok || got.Status != bgproc.StatusRunning {
				break
			}
			if time.Now().After(end) {
				t.Fatalf("host %v: the job still runs", host)
			}
		}
	}
}

func TestTUIAttachmentsAreCheckedFirst(t *testing.T) {
	c := startTUI(t, "", nil)
	defer c.quit()
	dir := t.TempDir()
	attach := func(name string, data []byte) (tui.Attachment, error) {
		path := filepath.Join(dir, name)
		if err := os.WriteFile(path, data, 0o600); err != nil {
			t.Fatal(err)
		}
		return c.b.Attach(t.Context(), path)
	}
	picture := pngOf(t, image.NewRGBA(image.Rect(0, 0, 4, 4)))
	if _, err := attach("b.bmp", append([]byte("BM"), make([]byte, 100)...)); err == nil {
		t.Error("a BMP image is taken, but could not be sent")
	}
	long, err := attach(strings.Repeat("ü", 110)+".png", picture)
	if err != nil || len(long.Name) > maxUploadName || filepath.Ext(long.Name) != ".png" {
		t.Errorf("a long name becomes %q, %v", long.Name, err)
	}
	var many []tui.Attachment
	for i := range 3 {
		a, err := attach(fmt.Sprint(i, ".txt"), bytes.Repeat([]byte("x"), 4<<20))
		if err != nil {
			t.Fatal(err)
		}
		many = append(many, a)
	}
	c.prompt("say #a1#", append([]tui.Attachment{long}, many...)...)
	c.rest()
	if !c.has(func(ev any) bool { f, ok := ev.(tui.Failed); return ok && strings.Contains(f.Text, "in total") }) {
		t.Errorf("not refused:\n%s", c.dump())
	}
	if l, _ := c.b.env.Load().store.List(0); len(l) != 0 {
		t.Errorf("what was refused leaves %d sessions", len(l))
	}
	// A session is named after the prompt, and not all of it.
	c.prompt("say #a2# "+strings.Repeat("long text ", 200), long)
	c.rest()
	l, _ := c.b.env.Load().store.List(0)
	if len(l) != 1 || !strings.HasPrefix(l[0].Task, "say #a2#") || len(l[0].Task) > 70 {
		t.Errorf("sessions: %+v", l)
	}
}

func TestTUIPrompterOwn(t *testing.T) {
	asked := make(chan tui.Approval, 2)
	p := newTUIPrompter(t.Context(), func(ev any) {
		if a, ok := ev.(tui.Approval); ok {
			asked <- a
		}
	})
	a, b := p.own(), p.own()
	fmt.Fprint(a, "first ")
	fmt.Fprint(b, "second ")
	fmt.Fprint(a, "one\nApprove? [y/N]: ")
	fmt.Fprint(b, "one\nApprove? [y/N]: ")
	got := make(chan string)
	for _, q := range []interface{ Read([]byte) (int, error) }{a, b} {
		go func() {
			line := make([]byte, 8)
			n, _ := q.Read(line)
			got <- string(line[:n])
		}()
	}
	one, two := <-asked, <-asked
	if one.Command+two.Command != "first onesecond one" && one.Command+two.Command != "second onefirst one" || one.ID == two.ID {
		t.Errorf("asked %q (%s) and %q (%s)", one.Command, one.ID, two.Command, two.ID)
	}
	one.Answer("approve")
	if s := <-got; s != "y\n" {
		t.Errorf("answered %q", s)
	}
	two.Answer("deny")
	if s := <-got; s != "n\n" {
		t.Errorf("answered %q", s)
	}
}

// What a screenshot program has started ends with it.
func TestTUIGrabStopsAll(t *testing.T) {
	dir := t.TempDir()
	pid := filepath.Join(dir, "pid")
	ctx, cancel := context.WithTimeout(t.Context(), 500*time.Millisecond)
	defer cancel()
	if _, err := (grabber{args: []string{"sh", "-c", `area=$(echo $$ >"$0"; sleep 20 & echo $! >>"$0"; wait); echo "$area"`, pid}}).run(ctx); err == nil {
		t.Error("it was not stopped")
	}
	data, err := os.ReadFile(pid)
	if err != nil {
		t.Fatal(err)
	}
	for _, s := range strings.Fields(string(data)) {
		n, _ := strconv.Atoi(s)
		for end := time.Now().Add(5 * time.Second); syscall.Kill(n, 0) == nil && !isZombie(n); time.Sleep(10 * time.Millisecond) {
			if time.Now().After(end) {
				t.Errorf("process %d still runs", n)
				break
			}
		}
	}
}

func isZombie(pid int) bool {
	stat, err := os.ReadFile(fmt.Sprintf("/proc/%d/stat", pid))
	return err == nil && strings.Contains(string(stat), ") Z ")
}
