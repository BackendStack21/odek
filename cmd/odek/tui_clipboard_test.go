//go:build linux || darwin

package main

import (
	"context"
	"errors"
	"slices"
	"sync"
	"testing"
	"time"
)

func TestClipboardCommands(t *testing.T) {
	darwin := clipboardCommands("darwin")
	if len(darwin) != 1 || !slices.Equal(darwin[0].args, []string{"pbcopy"}) {
		t.Fatalf("darwin commands: %+v", darwin)
	}

	linux := clipboardCommands("linux")
	env := map[string]string{"DISPLAY": ":0"}
	have := map[string]bool{"xclip": true, "wl-copy": true}
	getenv := func(k string) string { return env[k] }
	look := func(name string) (string, error) {
		if have[name] {
			return "/usr/bin/" + name, nil
		}
		return "", errors.New("missing")
	}
	i := slices.IndexFunc(linux, func(c clipboardCmd) bool { return c.usable(getenv, look) })
	if i < 0 || linux[i].args[0] != "xclip" {
		t.Fatalf("X11 selected %+v, want xclip", linux)
	}

	env["WAYLAND_DISPLAY"] = "wayland-0"
	i = slices.IndexFunc(linux, func(c clipboardCmd) bool { return c.usable(getenv, look) })
	if i < 0 || linux[i].args[0] != "wl-copy" {
		t.Fatalf("Wayland selected %+v, want wl-copy", linux)
	}
}

func TestIsLocalClipboard(t *testing.T) {
	if !isLocalClipboard(func(string) string { return "" }) {
		t.Fatal("empty env should be local")
	}
	for _, k := range []string{"SSH_CONNECTION", "SSH_TTY", "SSH_CLIENT"} {
		if isLocalClipboard(func(v string) string {
			if v == k {
				return "1"
			}
			return ""
		}) {
			t.Errorf("%s set should not be local", k)
		}
	}
}

func TestTUIClipboardCoalescesAndSerializes(t *testing.T) {
	started := make(chan struct{}, 1)
	release := make(chan struct{})
	var mu sync.Mutex
	var got []string

	c := &tuiClipboard{
		run: func(_ context.Context, text string) error {
			mu.Lock()
			first := len(got) == 0
			got = append(got, text)
			mu.Unlock()
			if first {
				started <- struct{}{}
				<-release
			}
			return nil
		},
	}

	c.write("first")
	<-started
	c.write("stale-1")
	c.write("stale-2")
	c.write("latest")
	close(release)
	c.wait(2 * time.Second)

	mu.Lock()
	defer mu.Unlock()
	if !slices.Equal(got, []string{"first", "latest"}) {
		t.Fatalf("wrote %q, want [first latest]", got)
	}
}
