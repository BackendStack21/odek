//go:build linux || darwin

package main

import (
	"bytes"
	"cmp"
	"errors"
	"fmt"
	"math/rand/v2"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"
	"unicode/utf8"

	"golang.org/x/sys/unix"
	"golang.org/x/term"
)

// terminal is as much of a terminal as it takes to read what odek draws.
type terminal struct {
	t     *testing.T
	ptmx  *os.File
	slave *os.File
	cmd   *exec.Cmd

	mu     sync.Mutex
	cells  [][]rune
	x, y   int
	top    int // of the lines that scroll
	end    int
	raw    []byte
	rest   []byte
	exited chan error
}

func (v *terminal) write(p []byte) {
	v.mu.Lock()
	defer v.mu.Unlock()
	v.raw = append(v.raw, p...)
	p = append(v.rest, p...)
	v.rest = nil
	h, w := len(v.cells), len(v.cells[0])
	for len(p) > 0 {
		if p[0] == 0x1b {
			n := v.escape(p)
			if n == 0 {
				v.rest = bytes.Clone(p)
				return
			}
			p = p[n:]
			continue
		}
		if !utf8.FullRune(p) {
			v.rest = bytes.Clone(p)
			return
		}
		r, n := utf8.DecodeRune(p)
		p = p[n:]
		switch r {
		case '\r':
			v.x = 0
		case '\n':
			v.y = min(v.y+1, h-1)
		case '\b':
			v.x = max(v.x-1, 0)
		default:
			if r >= ' ' && v.x < w {
				v.cells[v.y][v.x] = r
				v.x++
			}
		}
	}
}

// escape handles the sequence at the start of p and returns its length, or 0
// if it is not complete.
func (v *terminal) escape(p []byte) int {
	if len(p) < 2 {
		return 0
	}
	switch p[1] {
	case ']':
		for i := 2; i < len(p); i++ {
			if p[i] == 7 {
				return i + 1
			}
			if p[i] == 0x1b && i+1 < len(p) {
				return i + 2
			}
		}
		return 0
	case '[':
	default:
		return 2
	}
	at := bytes.IndexFunc(p[2:], func(r rune) bool { return r >= '@' && r <= '~' })
	if at < 0 {
		return 0
	}
	args := strings.Split(string(p[2:2+at]), ";")
	arg := func(i, def int) int {
		if i < len(args) {
			if n, err := strconv.Atoi(args[i]); err == nil {
				return n
			}
		}
		return def
	}
	h, w := len(v.cells), len(v.cells[0])
	clear := func(y, from, to int) {
		for x := from; x < to; x++ {
			v.cells[y][x] = ' '
		}
	}
	switch p[2+at] {
	case 'H':
		v.y, v.x = min(max(arg(0, 1)-1, 0), h-1), min(max(arg(1, 1)-1, 0), w-1)
	case 'A':
		v.y = max(v.y-arg(0, 1), 0)
	case 'B':
		v.y = min(v.y+arg(0, 1), h-1)
	case 'C':
		v.x = min(v.x+arg(0, 1), w-1)
	case 'D':
		v.x = max(v.x-arg(0, 1), 0)
	case 'K':
		clear(v.y, v.x, w)
	case 'X':
		clear(v.y, v.x, min(v.x+arg(0, 1), w))
	case 'r': // the lines that M and L move
		v.top, v.end = arg(0, 1)-1, arg(1, h)
		v.x, v.y = 0, 0
	case 'M', 'L':
		if end := cmp.Or(v.end, h); v.y >= v.top && v.y < end {
			lines := v.cells[v.y:end]
			n := min(arg(0, 1), len(lines))
			if p[2+at] == 'L' {
				n = len(lines) - n
			}
			copy(lines, append(slices.Clone(lines[n:]), lines[:n]...))
			fresh := lines[len(lines)-n:]
			if p[2+at] == 'L' {
				fresh = lines[:len(lines)-n]
			}
			for _, line := range fresh {
				for x := range line {
					line[x] = ' '
				}
			}
		}
	case 'J':
		for y := range h {
			clear(y, 0, w)
		}
	}
	return at + 3
}

func (v *terminal) screen() string {
	v.mu.Lock()
	defer v.mu.Unlock()
	var out strings.Builder
	for _, row := range v.cells {
		out.WriteString(strings.TrimRight(string(row), " ") + "\n")
	}
	return out.String()
}

func (v *terminal) until(parts ...string) string {
	v.t.Helper()
	for end := time.Now().Add(20 * time.Second); ; time.Sleep(5 * time.Millisecond) {
		s := v.screen()
		missing := ""
		for _, p := range parts {
			if !strings.Contains(s, p) {
				missing = p
			}
		}
		if missing == "" {
			return s
		}
		if time.Now().After(end) {
			v.t.Fatalf("no %q on the screen:\n%s", missing, s)
		}
	}
}

func (v *terminal) press(s string) {
	v.t.Helper()
	if _, err := v.ptmx.WriteString(s); err != nil {
		v.t.Fatal(err)
	}
}

func (v *terminal) wait() int {
	v.t.Helper()
	select {
	case err := <-v.exited:
		var exit *exec.ExitError
		if err != nil && !errors.As(err, &exit) {
			v.t.Fatal(err)
		}
		time.Sleep(50 * time.Millisecond) // for the last output
		return v.cmd.ProcessState.ExitCode()
	case <-time.After(30 * time.Second):
		v.t.Fatalf("odek does not end:\n%s", v.screen())
		return 0
	}
}

func newTerminal(t *testing.T) *terminal {
	v := &terminal{t: t, exited: make(chan error, 1)}
	v.ptmx, v.slave = openPTY(t)
	for range 30 {
		v.cells = append(v.cells, []rune(strings.Repeat(" ", 110)))
	}
	if err := unix.IoctlSetWinsize(int(v.slave.Fd()), unix.TIOCSWINSZ, &unix.Winsize{Row: 30, Col: 110}); err != nil {
		t.Fatal(err)
	}
	return v
}

// run starts odek in the terminal. If leader is set, it is the leader of the
// session, as with "xterm -e odek", and else the child of a shell.
func (v *terminal) run(leader bool, env []string, args ...string) {
	v.t.Helper()
	exe, err := os.Executable()
	if err != nil {
		v.t.Fatal(err)
	}
	v.cmd = exec.Command(exe, args...)
	if !leader {
		// The shell must not replace itself by its only command.
		v.cmd = exec.Command("/bin/sh", append([]string{"-c", `"$0" "$@"; exit $?`, exe}, args...)...)
	}
	v.start(env)
}

func (v *terminal) start(env []string) {
	v.t.Helper()
	v.cmd.Env = append(append(os.Environ(), "ODEK_TEST_AS_ODEK=1", "TERM=xterm-256color", "ODEK_SUPPRESS_SANDBOX_WARNING=1"), env...)
	v.cmd.Stdin, v.cmd.Stdout, v.cmd.Stderr = v.slave, v.slave, v.slave
	v.cmd.SysProcAttr = &syscall.SysProcAttr{Setsid: true, Setctty: true}
	if err := v.cmd.Start(); err != nil {
		v.t.Fatal(err)
	}
	go func() {
		buf := make([]byte, 64<<10)
		for {
			n, err := v.ptmx.Read(buf)
			v.write(buf[:n])
			if err != nil {
				return
			}
		}
	}()
	go func() { v.exited <- v.cmd.Wait() }()
	v.t.Cleanup(func() { _ = v.cmd.Process.Kill() })
}

func TestTUIInTerminal(t *testing.T) {
	for _, leader := range []bool{false, true} {
		t.Run(map[bool]string{false: "from a shell", true: "as session leader"}[leader], func(t *testing.T) {
			tuiHome(t)
			llm := tuiLLM(t)
			v := newTerminal(t)
			// Asked of the other end: macOS revokes the slave when the leader of
			// the session ends.
			before, err := term.GetState(int(v.ptmx.Fd()))
			if err != nil {
				t.Fatal(err)
			}
			v.run(leader, []string{"DEEPSEEK_API_KEY=sk-mock", "ODEK_BASE_URL=" + llm.URL, "ODEK_NO_SANDBOX=1"})
			v.until("What should odek do?", "HOST")
			v.press("say #a1#\r")
			v.until("› say #a1#", "echo #a1# done")

			// Not even an approved command can reach the terminal, through which
			// it could answer the next approval.
			v.press("terminal #a2#\r")
			s := v.until("echo #a2# done")
			if strings.Contains(s, "Allow") {
				t.Fatalf("not expected to ask:\n%s", s)
			}
			v.press("\t")
			time.Sleep(50 * time.Millisecond)
			v.press("k")
			time.Sleep(50 * time.Millisecond)
			v.press("\r") // opens the step
			s = v.until("it is ")
			if !strings.Contains(s, "it is BARRED") {
				t.Fatalf("a command reached the terminal:\n%s", s)
			}

			// odek follows the size of the terminal, and then draws everything.
			v.mu.Lock()
			drawn := len(v.raw)
			v.mu.Unlock()
			if err := unix.IoctlSetWinsize(int(v.slave.Fd()), unix.TIOCSWINSZ, &unix.Winsize{Row: 29, Col: 100}); err != nil {
				t.Fatal(err)
			}
			for end := time.Now().Add(20 * time.Second); ; time.Sleep(5 * time.Millisecond) {
				v.mu.Lock()
				again := bytes.Contains(v.raw[drawn:], []byte("HOST"))
				v.mu.Unlock()
				if again {
					break
				}
				if time.Now().After(end) {
					t.Fatalf("odek does not follow the size of the terminal:\n%s", v.screen())
				}
			}

			v.press("\x03")
			v.until("ctrl+c again to quit")
			v.press("\x03")
			if code := v.wait(); code != 0 {
				t.Errorf("exit code %d\n%s", code, v.screen())
			}
			after, err := term.GetState(int(v.ptmx.Fd()))
			if err != nil {
				t.Fatal(err)
			}
			if *before != *after {
				t.Errorf("the terminal was not restored: %+v, was %+v", after, before)
			}
			v.mu.Lock()
			raw := string(v.raw)
			v.mu.Unlock()
			i := strings.LastIndex(raw, "\x1b[?1049l")
			if i < 0 || !strings.Contains(raw[i:], "Continue with: odek tui --id ") {
				t.Errorf("the end of the output: %q", raw[max(len(raw)-400, 0):])
			}
			prefs, err := os.ReadFile(filepath.Join(os.Getenv("HOME"), ".odek", "tui.json"))
			if err != nil || !strings.Contains(string(prefs), "say #a1#") {
				t.Errorf("preferences: %s, %v", prefs, err)
			}
		})
	}
}

func TestTUITerminated(t *testing.T) {
	for _, sig := range []syscall.Signal{syscall.SIGTERM, syscall.SIGHUP} {
		t.Run(sig.String(), func(t *testing.T) {
			tuiHome(t)
			llm := tuiLLM(t)
			v := newTerminal(t)
			v.run(true, []string{"DEEPSEEK_API_KEY=sk-mock", "ODEK_BASE_URL=" + llm.URL, "ODEK_NO_SANDBOX=1"})
			v.until("What should odek do?", "HOST")
			v.press("slow #a1#\r")
			v.until("#a1#3 ")
			if err := v.cmd.Process.Signal(sig); err != nil {
				t.Fatal(err)
			}
			v.wait()
			v.mu.Lock()
			defer v.mu.Unlock()
			if !bytes.Contains(v.raw, []byte("\x1b[?1049l")) {
				t.Error("the screen was not restored")
			}
		})
	}
}

// Whoever presses ctrl+c more often than needed still gets an orderly end.
func TestTUIImpatient(t *testing.T) {
	for _, leader := range []bool{true, false} {
		tuiHome(t)
		llm := tuiLLM(t)
		v := newTerminal(t)
		// The kernel drops output that was not read yet when ctrl+c arrives,
		// which at this rate can be all that odek says at the end.
		stty := exec.Command("stty", "noflsh")
		stty.Stdin = v.slave
		if out, err := stty.CombinedOutput(); err != nil {
			t.Fatalf("stty: %v: %s", err, out)
		}
		v.run(leader, []string{"DEEPSEEK_API_KEY=sk-mock", "ODEK_BASE_URL=" + llm.URL, "ODEK_NO_SANDBOX=1"})
		v.until("What should odek do?", "HOST")
		v.press("slow #a1#\r")
		v.until("#a1#3 ")
		gone, stopped := make(chan struct{}), make(chan struct{})
		go func() {
			defer close(stopped)
			for {
				select {
				case <-gone:
					return
				case <-time.After(500 * time.Microsecond):
					_, _ = v.ptmx.WriteString("\x03")
				}
			}
		}()
		code := v.wait()
		close(gone)
		<-stopped
		v.mu.Lock()
		// The shell in between ends as it likes, but odek says goodbye.
		if leader && code != 0 || !bytes.Contains(v.raw, []byte("Continue with: ")) {
			t.Errorf("leader %v: exit code %d, output %q", leader, code, v.raw[max(len(v.raw)-300, 0):])
		}
		v.mu.Unlock()
	}
}

// What is wrong from the start is said in the terminal as it is.
func TestTUIWithoutKey(t *testing.T) {
	tuiHome(t)
	v := newTerminal(t)
	v.run(true, []string{"DEEPSEEK_API_KEY=", "ODEK_NO_SANDBOX=1"})
	if code := v.wait(); code == 0 {
		t.Error("exit code 0")
	}
	v.mu.Lock()
	defer v.mu.Unlock()
	if bytes.Contains(v.raw, []byte("\x1b[?1049h")) || !bytes.Contains(v.raw, []byte("API key")) && !bytes.Contains(v.raw, []byte("API_KEY")) {
		t.Errorf("output: %q", v.raw)
	}
}

// TestTUIMonkey presses keys at random while turns run and the size of the
// terminal changes. Whatever that leads to, odek goes on to answer and to
// quit. TUI_MONKEY sets for how long, and the seed.
func TestTUIMonkey(t *testing.T) {
	d, seed := 2*time.Second, uint64(1)
	if s := os.Getenv("TUI_MONKEY"); s != "" {
		if _, err := fmt.Sscan(strings.ReplaceAll(s, ",", " "), &seed); err != nil {
			t.Fatal(err)
		}
		d = time.Minute
	}
	tuiHome(t)
	llm := tuiLLM(t)
	v := newTerminal(t)
	config := `{"dangerous": {"action": "prompt"}}`
	if err := os.MkdirAll(filepath.Join(os.Getenv("HOME"), ".odek"), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(os.Getenv("HOME"), ".odek", "config.json"), []byte(config), 0o600); err != nil {
		t.Fatal(err)
	}
	v.run(true, []string{"DEEPSEEK_API_KEY=sk-mock", "ODEK_BASE_URL=" + llm.URL, "ODEK_NO_SANDBOX=1"})
	v.until("What should odek do?", "HOST")
	r := rand.New(rand.NewPCG(seed, 2))
	n := 0
	for end := time.Now().Add(d); time.Now().Before(end); time.Sleep(time.Duration(r.IntN(4)) * time.Millisecond) {
		switch k := r.IntN(100); {
		case k < 12:
			n++
			v.press(fmt.Sprintf("%s #k%d#\r", []string{"say", "run", "ask", "slow", "fail"}[r.IntN(5)], n))
		case k < 20:
			v.press("/" + []string{"now", "results", "sessions", "memory", "schedules", "system", "settings", "model", "effort high", "new", "help", "queue", "find x", "theme dark", "retry", "copy"}[r.IntN(16)] + "\r")
		case k < 24:
			v.press("\x1b[200~pasted\ntext\x1b[201~")
		case k < 30:
			w, h := 1+r.IntN(110), 1+r.IntN(30)
			if err := unix.IoctlSetWinsize(int(v.slave.Fd()), unix.TIOCSWINSZ, &unix.Winsize{Row: uint16(h), Col: uint16(w)}); err != nil {
				t.Fatal(err)
			}
		case k < 33:
			time.Sleep(900 * time.Millisecond)
			v.press([]string{"y", "n", "t"}[r.IntN(3)])
		default:
			// Neither ctrl+c nor ctrl+z, which would end the test.
			v.press([]string{"\x1b", "\t", "\r", "\x1b[A", "\x1b[B", "\x1b[C", "\x1b[D", "\x1b[5~", "\x1b[6~", "\x10", "\x0f", "\x12", "\x18", "[", "]", "/",
				"@", "o", "j", "k", "e", "p", " ", "\x7f", "\x1b[<64;10;10M", "\x1b[<65;10;10M", "\x1b[<0;10;3M", "\x1b[<0;10;3m"}[r.IntN(28)])
		}
		select {
		case <-v.exited:
			t.Fatalf("odek has ended by itself (seed %d):\n%s", seed, v.screen())
		default:
		}
	}
	if err := unix.IoctlSetWinsize(int(v.slave.Fd()), unix.TIOCSWINSZ, &unix.Winsize{Row: 30, Col: 110}); err != nil {
		t.Fatal(err)
	}
	for range 10 {
		v.press("\x1b")
		time.Sleep(60 * time.Millisecond)
	}
	// The draft may have several lines, and the cursor may be in any of them.
	v.press(strings.Repeat("\x1b[B", 40) + "\x05" + strings.Repeat("\x15\x7f", 40))
	time.Sleep(100 * time.Millisecond)
	v.press("\x15/stop\r")
	time.Sleep(300 * time.Millisecond)
	v.press("\x1b")
	time.Sleep(60 * time.Millisecond)
	v.press("\x15/new\r")
	time.Sleep(300 * time.Millisecond)
	v.press("y") // to stop what waits, if it asks
	time.Sleep(200 * time.Millisecond)
	v.press("\x15say #end1#\r")
	v.until("echo #end1# done")
	v.press("\x03")
	time.Sleep(50 * time.Millisecond)
	v.press("\x03")
	time.Sleep(50 * time.Millisecond)
	v.press("\x03")
	if code := v.wait(); code != 0 {
		t.Errorf("exit code %d (seed %d)", code, seed)
	}
}

// While another job has the terminal, odek neither reads from it nor draws,
// although the kernel does not stop it from doing so.
func TestTUIInBackground(t *testing.T) {
	if _, err := os.Stat("/bin/bash"); err != nil {
		t.Skip("no bash")
	}
	tuiHome(t)
	llm := tuiLLM(t)
	v := newTerminal(t)
	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	v.cmd = exec.Command("/bin/bash", "--norc", "--noprofile", "--noediting", "-i")
	v.start([]string{"PS1=ready> ", "DEEPSEEK_API_KEY=sk-mock", "ODEK_BASE_URL=" + llm.URL, "ODEK_NO_SANDBOX=1"})
	v.until("ready>")
	v.press("'" + exe + "'\r")
	v.until("What should odek do?", "HOST")
	v.press("say #a1#\r")
	v.until("echo #a1# done")
	v.press("\x1a")
	v.until("Stopped")
	v.press("bg\r")
	time.Sleep(500 * time.Millisecond)
	v.press("echo $((40+2))-is-the-answer\r")
	s := v.until("42-is-the-answer")
	if strings.Contains(s, "effort") {
		t.Errorf("odek draws in the background:\n%s", s)
	}
	v.press("fg\r")
	s = v.until("echo #a1# done", "effort")
	if strings.Contains(s, "› fg") || strings.Contains(s, "› echo $") {
		t.Errorf("odek has read what was meant for the shell:\n%s", s)
	}
	time.Sleep(200 * time.Millisecond)
	v.press("say #a2#\r")
	v.until("echo #a2# done")
	time.Sleep(300 * time.Millisecond) // until the turn is over
	v.press("\x03")
	v.until("ctrl+c again to quit")
	v.press("\x03")
	v.until("Continue with")
	v.press("exit\r")
	v.wait()
}
