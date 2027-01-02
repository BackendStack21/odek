//go:build linux || darwin

package main

import (
	"errors"
	"fmt"
	"io"
	"log"
	"os"
	"os/signal"
	"slices"
	"sync"
	"syscall"
	"time"

	ktui "github.com/BackendStack21/kTerminalUI"
	"golang.org/x/term"

	"github.com/BackendStack21/odek/internal/config"
	"github.com/BackendStack21/odek/internal/diagnostics"
	"github.com/BackendStack21/odek/internal/events"
	"github.com/BackendStack21/odek/internal/session"
	"github.com/BackendStack21/odek/internal/tui"
)

// tuiAvailable tells whether there is a terminal to show the interface in.
func tuiAvailable() bool {
	return term.IsTerminal(int(os.Stdin.Fd())) && term.IsTerminal(int(os.Stdout.Fd())) && os.Getenv("TERM") != "dumb"
}

// tuiCmd shows the full-screen interface.
func tuiCmd(args []string) error {
	if !tuiAvailable() {
		return errors.New("the full-screen interface needs a terminal: use odek run, or odek serve")
	}
	mouse := true
	if i := slices.Index(args, "--no-mouse"); i >= 0 {
		mouse, args = false, slices.Delete(slices.Clone(args), i, i+1)
	}
	f, err := parseReplFlags(args)
	if err != nil {
		return err
	}
	resolved := config.LoadConfig(f.config())
	// What makes it pointless to start is said in the terminal as it is.
	if err := requireAPIKey(resolved); err != nil {
		return err
	}
	if f.ID != "" {
		store, err := session.NewStore()
		if err != nil {
			return fmt.Errorf("session store: %w", err)
		}
		if _, err := store.Load(f.ID); err != nil {
			return fmt.Errorf("load session: %w", err)
		}
	}
	t, err := ktui.Open(ktui.Options{Mouse: mouse})
	if err != nil {
		return err
	}
	defer t.Close()
	bell, closeBell := openBell()
	defer closeBell()
	// Nothing that runs from now on may reach the terminal except through
	// the interface.
	if err := detachTerminal(); err != nil {
		return err
	}
	origStderr := os.Stderr
	output := &tuiOutput{}
	restore, err := captureOutput(output)
	if err != nil {
		return err
	}
	defer restore()

	b := newTUIBackend(resolved, f.ID)
	b.output = output
	b.prefs.path = expandHome("~/.odek/tui.json")
	clip := newTUIClipboard()
	ui := tui.New(b, tuiTerm{Term: t, clip: clip}, b.prefs.loadFor(f.Model, f.Thinking), bell)
	b.put = ui.Mail.Put
	activeSurface.Store(&agentSurface{logSurface: "tui", runtimeContext: tuiRuntimeContext, prompt: b.prompter.own})
	diagnostics.Emit(events.Event{Type: "service_started", Data: map[string]any{"component": "tui"}})
	defer diagnostics.Emit(events.Event{Type: "service_stopped", Data: map[string]any{"component": "tui"}})
	go b.run()

	// Once the terminal is given back, ctrl+c is a signal again. It must not
	// end odek before everything is cleaned up.
	signals := make(chan os.Signal, 1)
	signal.Notify(signals, os.Interrupt, syscall.SIGTERM, syscall.SIGHUP)
	err = t.Run(ui.Draw, ui.Handle)
	select {
	case <-signals: // it was the reason to quit
	default:
	}
	ui.Close()
	clip.wait(200 * time.Millisecond)
	_ = t.Close()
	output.passOn(origStderr)
	b.shutdown(signals)
	if id := b.info.currentSessionID(); id != "" {
		fmt.Fprintln(origStderr, "Continue with: odek tui --id "+id)
	}
	if errors.Is(err, ktui.ErrTerminated) {
		err = nil
	}
	return errors.Join(b.getFailure(), err)
}

// maxOSC52Bytes caps the text written inline to the terminal via OSC 52 so
// copying a huge tool result never stalls stdout with a multi-megabyte base64
// escape sequence; local clipboard helpers still receive the full text.
const maxOSC52Bytes = 64 << 10

// tuiTerm is the terminal without job control by the kernel, which ends when
// odek gives up its controlling terminal.
type tuiTerm struct {
	*ktui.Term
	clip *tuiClipboard
}

// Screen returns the text drawn in the current frame.
func (t tuiTerm) Screen() string { return t.String() }

// Copy writes text via OSC 52 (bounded to maxOSC52Bytes) and, on local
// sessions, also to the system clipboard so terminals that ignore OSC 52 still
// receive it.
func (t tuiTerm) Copy(text string) error {
	if len(text) > maxOSC52Bytes && t.clip == nil {
		return errors.New("too large for terminal clipboard (use ctrl+s to save)")
	}
	var err error
	if len(text) <= maxOSC52Bytes {
		err = t.Term.Copy(text)
	}
	t.clip.write(text)
	return err
}

// Suspend returns to the shell until that brings odek back to the foreground.
// Until then it must not touch the terminal: what is typed at the shell would
// be taken for prompts and answers.
func (t tuiTerm) Suspend() error {
	if front, known := inForeground(); !known || !front {
		return errors.New("there is no shell to return to")
	}
	cont := make(chan os.Signal, 1)
	signal.Notify(cont, syscall.SIGCONT)
	defer signal.Stop(cont)
	return t.Pause(func() {
		for {
			_ = syscall.Kill(0, syscall.SIGTSTP)
			select {
			case <-cont:
			case <-time.After(100 * time.Millisecond):
				return // the kernel ignores the signal if nobody could continue odek
			}
			// The shell takes a moment to hand over the terminal.
			for range 20 {
				if front, known := inForeground(); front || !known {
					return
				}
				time.Sleep(10 * time.Millisecond)
			}
		}
	})
}

// captureOutput sends what is printed from now on to w instead of to the
// terminal, by this process and by those that it starts. The function that it
// returns waits until all of it has arrived.
func captureOutput(w io.Writer) (func(), error) {
	r, pipe, err := os.Pipe()
	if err != nil {
		return nil, err
	}
	stdout, stderr := os.Stdout, os.Stderr
	os.Stdout, os.Stderr = pipe, pipe
	log.SetOutput(pipe)
	done := make(chan struct{})
	go func() {
		defer close(done)
		defer r.Close()
		_, _ = io.Copy(w, r)
	}()
	return func() {
		os.Stdout, os.Stderr = stdout, stderr
		log.SetOutput(stderr)
		_ = pipe.Close()
		// A process that was left behind may keep the pipe open; closing r
		// after the grace window unblocks io.Copy so neither FD nor goroutine leaks.
		select {
		case <-done:
		case <-time.After(200 * time.Millisecond):
			_ = r.Close()
		}
	}, nil
}

// openBell returns a function that draws attention to the terminal and a
// closer for its /dev/tty handle. It has a handle of its own as the terminal
// cannot be opened again later.
func openBell() (ring func(), closeFn func()) {
	f, err := os.OpenFile("/dev/tty", os.O_WRONLY|syscall.O_NOCTTY|syscall.O_NONBLOCK, 0)
	if err != nil {
		return nil, func() {}
	}
	ch := make(chan struct{}, 1)
	stop := make(chan struct{})
	var closeOnce sync.Once
	go func() {
		defer f.Close()
		for {
			select {
			case <-ch:
				_, _ = f.WriteString("\a")
			case <-stop:
				return
			}
		}
	}()
	return func() {
			select {
			case ch <- struct{}{}:
			default:
			}
		}, func() {
			closeOnce.Do(func() { close(stop) })
		}
}
