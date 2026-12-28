//go:build linux || darwin

package main

import (
	"context"
	"os"
	"os/exec"
	"runtime"
	"slices"
	"strings"
	"sync"
	"time"
)

type clipboardCmd struct {
	env  string
	args []string
}

func clipboardCommands(goos string) []clipboardCmd {
	if goos == "darwin" {
		return []clipboardCmd{{args: []string{"pbcopy"}}}
	}
	return []clipboardCmd{
		{env: "WAYLAND_DISPLAY", args: []string{"wl-copy"}},
		{env: "DISPLAY", args: []string{"xclip", "-selection", "clipboard", "-in"}},
		{env: "DISPLAY", args: []string{"xsel", "--clipboard", "--input"}},
	}
}

func (c clipboardCmd) usable(getenv func(string) string, lookPath func(string) (string, error)) bool {
	if c.env != "" && getenv(c.env) == "" {
		return false
	}
	_, err := lookPath(c.args[0])
	return err == nil
}

func isLocalClipboard(getenv func(string) string) bool {
	return getenv("SSH_CONNECTION") == "" && getenv("SSH_TTY") == "" && getenv("SSH_CLIENT") == ""
}

// tuiClipboard writes copied text to the local OS clipboard (pbcopy / wl-copy /
// xclip / xsel) without blocking the UI goroutine. If several copies arrive
// back-to-back, only the newest text is written next.
type tuiClipboard struct {
	run func(ctx context.Context, text string) error

	mu      sync.Mutex
	next    string
	pending bool
	writing bool
	done    sync.WaitGroup
}

func newTUIClipboard() *tuiClipboard {
	if !isLocalClipboard(os.Getenv) {
		return nil
	}
	cmds := clipboardCommands(runtime.GOOS)
	i := slices.IndexFunc(cmds, func(c clipboardCmd) bool { return c.usable(os.Getenv, exec.LookPath) })
	if i < 0 {
		return nil
	}
	args := cmds[i].args
	return &tuiClipboard{
		run: func(ctx context.Context, text string) error {
			cmd := exec.CommandContext(ctx, args[0], args[1:]...)
			cmd.Stdin = strings.NewReader(text)
			// Leave Stdout/Stderr nil (/dev/null) so xclip and wl-copy background
			// helpers never inherit an open pipe and hang Wait.
			cmd.WaitDelay = time.Second
			return cmd.Run()
		},
	}
}

func (c *tuiClipboard) write(text string) {
	if c == nil || c.run == nil {
		return
	}
	c.mu.Lock()
	c.next = text
	c.pending = true
	if c.writing {
		c.mu.Unlock()
		return
	}
	c.writing = true
	c.done.Add(1)
	c.mu.Unlock()
	go c.loop()
}

func (c *tuiClipboard) loop() {
	defer c.done.Done()
	for {
		c.mu.Lock()
		if !c.pending {
			c.writing = false
			c.mu.Unlock()
			return
		}
		text := c.next
		c.next, c.pending = "", false
		c.mu.Unlock()
		ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		_ = c.run(ctx, text)
		cancel()
	}
}

func (c *tuiClipboard) wait(timeout time.Duration) {
	if c == nil {
		return
	}
	done := make(chan struct{})
	go func() {
		defer close(done)
		c.done.Wait()
	}()
	select {
	case <-done:
	case <-time.After(timeout):
	}
}
