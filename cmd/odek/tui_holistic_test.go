//go:build linux || darwin

package main

import (
	"context"
	"image"
	"strings"
	"testing"

	"github.com/BackendStack21/odek/internal/tui"
)

func TestTUIDeleteSessionNoRaceWithOpen(t *testing.T) {
	c := startTUI(t, "", nil)
	defer c.quit()

	c.prompt("say #d1#")
	c.rest()
	sid := c.b.info.currentSessionID()
	if sid == "" {
		t.Fatal("no session created")
	}

	// Switch to a blank session so info.currentSessionID() is "".
	c.open("")
	c.rest()

	// Block b.run() briefly so Open(sid) and Open("missing") are queued,
	// simulating the window where Open(sid) is in flight while a newer Open
	// overwrote b.target.
	gate := make(chan struct{})
	entered := make(chan struct{})
	c.b.enqueue(false, func(context.Context) {
		close(entered)
		<-gate
	})
	<-entered

	// Queue Open(sid), then delete sid while a subsequent Open("20200101-missing")
	// overwrites the single target pointer.
	c.open(sid)
	c.open("20200101-doesnotexist")

	// Release the gate once deleteSession starts or after deleting.
	env := c.b.env.Load()
	delDone := make(chan error, 1)
	go func() {
		_, err := c.b.deleteSession(t.Context(), env, sid)
		delDone <- err
	}()
	close(gate)
	if err := <-delDone; err != nil {
		t.Fatalf("deleteSession: %v", err)
	}
	c.rest()

	// Next prompt must succeed (must not be stuck on the deleted session).
	c.prompt("say #d2#")
	c.rest()
	if !strings.Contains(c.text(), "echo #d2# done") {
		t.Fatalf("subsequent prompt failed after concurrent delete+open:\n%s", c.dump())
	}
}

func TestTUIAddAttachmentsFailureClearsBusy(t *testing.T) {
	c := startTUI(t, "", nil)
	defer c.quit()

	pic := pngOf(t, image.NewRGBA(image.Rect(0, 0, 4, 4)))
	// First attachment is valid media (starts a new session); second has an
	// invalid Data payload or triggers storeUpload failure after the first
	// attachment sets Busy=true. Here we exceed maxUploadsPerSession by passing
	// one valid media + one oversized/unsupported media type that passes
	// addAttachments pre-check but fails storeUpload (unknown media bytes).
	badMedia := &tuiFile{data: []byte("not-a-valid-image-or-pdf"), media: true}
	goodMedia := &tuiFile{data: pic, media: true}

	c.prompt("say #att1#",
		tui.Attachment{Name: "ok.png", Size: len(pic), Data: goodMedia},
		tui.Attachment{Name: "bad.bin", Size: len(badMedia.data), Data: badMedia},
	)
	c.rest()
	if c.b.info.wireCopy().Busy {
		t.Fatal("b.info.Busy stayed true after second attachment failed in addAttachments")
	}
}

func TestTUIOpenFailureReannouncesAttachedSession(t *testing.T) {
	c := startTUI(t, "", nil)
	defer c.quit()

	// Create a session from blank state, then simulate a failed Open whose
	// opening window drops an in-flight Session event before failing to load.
	c.prompt("say #op1#")
	c.rest()
	if c.b.info.currentSessionID() == "" {
		t.Fatal("expected first prompt to create a session")
	}

	// Simulate the UI having cleared/missed c.session before a failed Open.
	c.mu.Lock()
	c.session = ""
	c.mu.Unlock()

	c.open("20200101-nonexistent-session")
	c.rest()

	// Follow-up prompt must not emit tui.Text with c.session == "".
	c.prompt("say #op2#")
	c.rest()
	if !strings.Contains(c.text(), "echo #op2# done") {
		t.Fatalf("follow-up prompt failed after failed Open:\n%s", c.dump())
	}
}
