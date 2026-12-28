package main

import (
	"context"
	"encoding/json"
	"fmt"
	"image"
	"image/png"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"regexp"
	"runtime"
	"slices"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	"github.com/BackendStack21/odek/internal/config"
	"github.com/BackendStack21/odek/internal/session"
	"github.com/BackendStack21/odek/internal/tui"
)

var markPattern = regexp.MustCompile(`#[a-z]+[0-9]+#`)

// tuiLLM is a provider that does what the words of the last prompt say, and
// repeats its mark, like #m1#, in the answer.
func tuiLLM(t testing.TB) *httptest.Server {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodGet {
			w.Header().Set("Content-Type", "application/json")
			fmt.Fprint(w, `{"data":[{"id":"mock-a"},{"id":"mock-b"}]}`)
			return
		}
		var req struct {
			Messages []struct {
				Role    string
				Content any
			}
		}
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil || len(req.Messages) == 0 {
			http.Error(w, "bad request", http.StatusBadRequest)
			return
		}
		prompt := ""
		for _, m := range req.Messages {
			if text := fmt.Sprint(m.Content); m.Role == "user" && markPattern.MatchString(text) {
				prompt = text
			}
		}
		mark := markPattern.FindString(prompt)
		after := req.Messages[len(req.Messages)-1].Role == "tool"
		if strings.Contains(prompt, "fail") {
			http.Error(w, `{"error":{"message":"no such thing"}}`, http.StatusBadRequest)
			return
		}
		w.Header().Set("Content-Type", "text/event-stream")
		send := func(delta map[string]any, finish any) {
			data, _ := json.Marshal(map[string]any{"choices": []any{map[string]any{"index": 0, "delta": delta, "finish_reason": finish}}})
			fmt.Fprintf(w, "data: %s\n\n", data)
			w.(http.Flusher).Flush()
		}
		call := func(name string, args map[string]any) {
			data, _ := json.Marshal(args)
			send(map[string]any{"tool_calls": []any{map[string]any{"index": 0, "id": fmt.Sprintf("call_%d", len(req.Messages)), "type": "function",
				"function": map[string]any{"name": name, "arguments": string(data)}}}}, nil)
			send(map[string]any{}, "tool_calls")
		}
		switch {
		case strings.Contains(prompt, "run") && !after:
			send(map[string]any{"reasoning_content": "thinking " + mark}, nil)
			call("shell", map[string]any{"command": "echo " + mark})
		case strings.Contains(prompt, "terminal") && !after:
			call("shell", map[string]any{"command": "if (echo x > /dev/tty) 2>/dev/null; then echo it is REACHED; else echo it is BARRED; fi"})
		case strings.Contains(prompt, "ask") && !after:
			call("clarify", map[string]any{"question": "which one " + mark + "?"})
		case strings.Contains(prompt, "slow"):
			for i := range 200 {
				if r.Context().Err() != nil {
					return
				}
				send(map[string]any{"content": fmt.Sprintf("%s%d ", mark, i)}, nil)
				time.Sleep(2 * time.Millisecond)
			}
			send(map[string]any{}, "stop")
		default:
			for _, s := range []string{"echo ", mark, " done"} {
				send(map[string]any{"content": s}, nil)
			}
			send(map[string]any{}, "stop")
		}
		fmt.Fprint(w, "data: {\"choices\":[],\"usage\":{\"prompt_tokens\":120,\"completion_tokens\":12}}\n\ndata: [DONE]\n\n")
	}))
	t.Cleanup(srv.Close)
	return srv
}

// tuiClient stands in for the interface. It keeps the events and checks that
// they keep what tui.Backend promises.
type tuiClient struct {
	t testing.TB
	b *tuiBackend

	mu        sync.Mutex
	events    []any
	ready     bool
	busy      bool // a prompt was sent, or a turn reported, and there was no Idle
	turn      bool // between Started and Done or Failed
	ended     bool // between those and Idle
	opens     int  // calls of Open
	opening   bool // until the last of them was answered
	restoring bool
	session   string
	marks     map[string]string // the session of each mark
	waiting   []any             // approvals and questions
	problems  []string
}

func (c *tuiClient) problem(format string, args ...any) {
	c.problems = append(c.problems, fmt.Sprintf(format, args...))
}

func (c *tuiClient) put(ev any) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.events = append(c.events, ev)
	if c.opening {
		// As in the interface: what comes before the answer to the last call
		// of Open belongs to what was left.
		if o, ok := ev.(tui.Opened); !ok || o.N != c.opens {
			return
		}
	}
	marked := func(text string) {
		for _, m := range markPattern.FindAllString(text, -1) {
			if c.session == "" {
				c.problem("%T with %s although there is no session", ev, m)
			} else if at, ok := c.marks[m]; ok && at != c.session {
				c.problem("%T of %s arrived in %s", ev, at, c.session)
			}
			c.marks[m] = c.session
		}
	}
	during := func() {
		if !c.busy && !c.restoring {
			c.problem("%T %+v outside of a turn", ev, ev)
		}
	}
	switch e := ev.(type) {
	case tui.Ready:
		c.ready = true
	case tui.Opened:
		c.opening, c.busy, c.turn, c.waiting = false, false, false, nil
		if e.Error == "" {
			c.session, c.restoring = e.ID, true
		}
	case tui.Restored:
		if !c.restoring {
			c.problem("Restored without Opened")
		}
		c.restoring = false
	case tui.Session:
		if e.ID == "" || c.restoring {
			c.problem("%+v", e)
		}
		c.session = e.ID
	case tui.Started:
		if c.restoring {
			return
		}
		if c.turn {
			c.problem("a turn started within another")
		}
		c.turn, c.busy = true, true
	case tui.Text:
		during()
		marked(e.Text)
	case tui.ToolCall:
		during()
		marked(e.Args)
	case tui.ToolResult:
		during()
		marked(e.Output)
	case tui.Approval, tui.Question:
		during()
		c.waiting = append(c.waiting, ev)
	case tui.Gone:
		c.waiting = slices.DeleteFunc(c.waiting, func(w any) bool { return waitID(w) == e.ID && e.Reason == "" })
	case tui.Done:
		if !c.turn {
			c.problem("Done without a turn")
		}
		c.turn, c.ended = false, true
	case tui.Failed:
		during()
		if c.ended {
			c.problem("a turn ended twice")
		}
		c.turn, c.ended = false, true
	case tui.Idle:
		if c.turn || !c.ended {
			c.problem("Idle before the end of a turn")
		}
		c.busy, c.waiting, c.ended = false, nil, false
	}
}

func waitID(w any) string {
	switch w := w.(type) {
	case tui.Approval:
		return w.ID
	case tui.Question:
		return w.ID
	}
	return ""
}

func (c *tuiClient) prompt(text string, files ...tui.Attachment) {
	c.mu.Lock()
	c.busy = true
	c.mu.Unlock()
	c.b.Prompt(tui.Prompt{Text: text, Attachments: files})
}

func (c *tuiClient) open(id string) {
	c.mu.Lock()
	c.opens++
	c.opening, c.restoring, c.waiting = true, false, nil
	c.ended = false
	n := c.opens
	c.mu.Unlock()
	c.b.Open(n, id)
}

// until waits for cond, which is called with the lock held.
func (c *tuiClient) until(what string, cond func() bool) {
	c.t.Helper()
	for end := time.Now().Add(20 * time.Second); ; time.Sleep(time.Millisecond) {
		c.mu.Lock()
		ok := cond()
		c.mu.Unlock()
		if ok {
			return
		}
		if time.Now().After(end) {
			buf := make([]byte, 1<<20)
			c.t.Fatalf("no %s; events:\n%s\n%s", what, c.dump(), buf[:runtime.Stack(buf, true)])
		}
	}
}

func (c *tuiClient) rest() {
	c.t.Helper()
	c.until("rest", func() bool { return !c.busy && !c.opening && !c.restoring })
}

func (c *tuiClient) dump() string {
	c.mu.Lock()
	defer c.mu.Unlock()
	var out strings.Builder
	for _, e := range c.events[max(len(c.events)-60, 0):] {
		s := fmt.Sprintf("%T %+v", e, e)
		fmt.Fprintln(&out, s[:min(len(s), 200)])
	}
	return out.String()
}

func (c *tuiClient) has(match func(ev any) bool) bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	return slices.ContainsFunc(c.events, match)
}

// text returns the answers so far.
func (c *tuiClient) text() string {
	c.mu.Lock()
	defer c.mu.Unlock()
	var out strings.Builder
	for _, e := range c.events {
		if e, ok := e.(tui.Text); ok && !e.Thought {
			out.WriteString(e.Text)
		}
	}
	return out.String()
}

// answer settles the oldest question.
func (c *tuiClient) answer(action string) bool {
	c.mu.Lock()
	if len(c.waiting) == 0 {
		c.mu.Unlock()
		return false
	}
	w := c.waiting[0]
	c.waiting = c.waiting[1:]
	c.mu.Unlock()
	switch w := w.(type) {
	case tui.Approval:
		w.Answer(action)
	case tui.Question:
		w.Answer("that one", action == "deny")
	}
	return true
}

// quit does what tuiCmd does after the interface is gone.
func (c *tuiClient) quit() {
	c.t.Helper()
	began := time.Now()
	c.b.shutdown(nil)
	if d := time.Since(began); d > 15*time.Second {
		c.t.Errorf("quitting took %v", d)
	}
	select {
	case <-c.b.done:
	default:
		c.t.Error("the worker still runs")
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	for _, p := range c.problems {
		c.t.Error(p)
	}
}

// startTUI starts a backend without a terminal, in a home and a project of
// its own.
func startTUI(t testing.TB, resume string, edit func(*config.ResolvedConfig)) *tuiClient {
	t.Helper()
	llm := tuiLLM(t)
	t.Setenv("DEEPSEEK_API_KEY", "sk-mock")
	t.Setenv("ODEK_BASE_URL", llm.URL)
	if resume == "" {
		tuiHome(t)
	}
	resolved := config.LoadConfig(config.CLIFlags{})
	resolved.Stream = true
	ask := "prompt"
	resolved.Dangerous.DefaultAction = &ask
	if edit != nil {
		edit(&resolved)
	}
	b := newTUIBackend(resolved, resume)
	b.output = &tuiOutput{}
	c := &tuiClient{t: t, b: b, marks: map[string]string{}}
	b.put = c.put
	activeSurface.Store(&agentSurface{logSurface: "tui", runtimeContext: tuiRuntimeContext, prompt: b.prompter.own})
	t.Cleanup(func() {
		activeSurface.Store(nil)
		openServeRunAdmission() // which quitting ends for the whole process
	})
	go b.run()
	c.until("Ready", func() bool {
		return c.ready
	})
	return c
}

// Ctrl+C that was meant to quit does not cut the cleaning up short. Only the
// one after the offer does.
func TestTUIShutdownIsNotCutShort(t *testing.T) {
	tuiHome(t)
	t.Cleanup(openServeRunAdmission)
	b := newTUIBackend(config.LoadConfig(config.CLIFlags{}), "") // which does not run, so there is no end
	signals, left := make(chan os.Signal), make(chan struct{})
	go func() {
		defer close(left)
		b.shutdown(signals)
	}()
	signals <- os.Interrupt
	signals <- syscall.SIGTERM
	signals <- syscall.SIGHUP
	select {
	case <-left:
		t.Fatal("it left at once")
	case <-time.After(900 * time.Millisecond):
	}
	signals <- syscall.SIGHUP // nobody is there who would press ctrl+c
	select {
	case <-left:
		t.Fatal("it left because the terminal is gone")
	case <-time.After(100 * time.Millisecond):
	}
	signals <- os.Interrupt
	select {
	case <-left:
	case <-time.After(5 * time.Second):
		t.Fatal("it did not leave when asked to")
	}
	close(b.done)
}

// The interface and the backend must agree on what can be a model.
func TestTUIModelNames(t *testing.T) {
	if tui.ModelID.String() != modelIDPattern.String() || tui.MaxModelID != maxModelIDBytes {
		t.Error("tui.ModelID is not what a prompt is checked with")
	}
}

func TestTUIBackendTurn(t *testing.T) {
	c := startTUI(t, "", nil)
	defer c.quit()
	c.prompt("run it #a1#")
	c.until("approval", func() bool { return len(c.waiting) > 0 })
	c.mu.Lock()
	a, ok := c.waiting[0].(tui.Approval)
	c.mu.Unlock()
	if !ok || a.Command != "echo #a1#" || a.Where != "HOST, no sandbox" || a.Timeout <= 0 {
		t.Fatalf("approval: %+v", a)
	}
	c.answer("approve")
	c.rest()
	if text := c.text(); !strings.Contains(text, "echo #a1# done") {
		t.Errorf("answer: %q", text)
	}
	if !c.has(func(ev any) bool {
		r, ok := ev.(tui.ToolResult)
		// The rest of the line is a comment for the shell, so there is nothing,
		// and in particular not what tells the model where text comes from.
		return ok && r.Outcome == "completed" && strings.TrimSpace(r.Output) == ""
	}) {
		t.Errorf("no result of the command:\n%s", c.dump())
	}
	if !c.has(func(ev any) bool { d, ok := ev.(tui.Done); return ok && d.Stats != "" }) {
		t.Error("no stats")
	}
	if !c.has(func(ev any) bool { u, ok := ev.(tui.Context); return ok && u.Used == 120 }) {
		t.Errorf("the size of the context is not reported:\n%s", c.dump())
	}
}

func TestTUIBackendDenied(t *testing.T) {
	c := startTUI(t, "", nil)
	defer c.quit()
	c.prompt("run it #a1#")
	c.until("approval", func() bool { return len(c.waiting) > 0 })
	c.answer("deny")
	c.rest()
	if c.has(func(ev any) bool {
		r, ok := ev.(tui.ToolResult)
		return ok && r.Outcome == "completed"
	}) {
		t.Errorf("a command ran that was denied:\n%s", c.dump())
	}
}

func TestTUIBackendQuestion(t *testing.T) {
	c := startTUI(t, "", nil)
	defer c.quit()
	c.prompt("ask me #a1#")
	c.until("question", func() bool { return len(c.waiting) > 0 })
	c.answer("")
	c.rest()
	if !c.has(func(ev any) bool {
		r, ok := ev.(tui.ToolResult)
		return ok && strings.Contains(r.Output, "that one")
	}) {
		t.Errorf("the answer did not arrive:\n%s", c.dump())
	}
}

func TestTUIBackendStop(t *testing.T) {
	for _, what := range []string{"slow", "run", "ask"} {
		t.Run(what, func(t *testing.T) {
			c := startTUI(t, "", nil)
			defer c.quit()
			c.prompt(what + " #a1#")
			c.until("output", func() bool {
				return len(c.waiting) > 0 || slices.ContainsFunc(c.events, func(ev any) bool { e, ok := ev.(tui.Text); return ok && !e.Thought })
			})
			began := time.Now()
			c.b.Stop()
			c.rest()
			if d := time.Since(began); d > 5*time.Second {
				t.Errorf("stopping took %v", d)
			}
			if !c.has(func(ev any) bool { f, ok := ev.(tui.Failed); return ok && f.Cancelled }) {
				t.Errorf("the end is not reported:\n%s", c.dump())
			}
			c.prompt("say #a2#")
			c.rest()
			if !strings.Contains(c.text(), "echo #a2# done") {
				t.Errorf("no turn after a stopped one:\n%s", c.dump())
			}
		})
	}
}

// A session that is opened again shows what the live one did.
func TestTUIBackendHistory(t *testing.T) {
	c := startTUI(t, "", nil)
	defer c.quit()
	c.prompt("run it #a1#")
	c.until("approval", func() bool { return len(c.waiting) > 0 })
	c.answer("approve")
	c.rest()
	c.mu.Lock()
	id, live := c.session, slices.Clone(c.events)
	c.mu.Unlock()
	c.open("")
	c.rest()
	c.prompt("say #b1#")
	c.rest()
	c.mu.Lock()
	other := c.session
	c.events = nil
	c.mu.Unlock()
	if other == id || other == "" {
		t.Fatalf("a new session has the ID %q", other)
	}
	c.open(id)
	c.rest()

	steps := func(events []any) (out []string) {
		text := ""
		flush := func() {
			if strings.TrimSpace(text) != "" {
				out = append(out, "text "+strings.TrimSpace(text))
			}
			text = ""
		}
		for _, ev := range events {
			switch e := ev.(type) {
			case tui.Text:
				if !e.Thought {
					text += e.Text
				}
			case tui.ToolCall:
				flush()
				out = append(out, "call "+e.Name+" "+e.Args)
			case tui.ToolResult:
				out = append(out, "result "+e.Name+" "+e.Outcome+" "+e.Output)
			}
		}
		flush()
		return out
	}
	c.mu.Lock()
	again := slices.Clone(c.events)
	c.mu.Unlock()
	if a, b := steps(live), steps(again); !slices.Equal(a, b) {
		t.Errorf("live:\n%s\n\nopened again:\n%s", strings.Join(a, "\n"), strings.Join(b, "\n"))
	}
	if !slices.ContainsFunc(again, func(ev any) bool { u, ok := ev.(tui.UserText); return ok && u.Text == "run it #a1#" }) {
		t.Error("the prompt is missing")
	}
}

func TestTUIBackendAttachments(t *testing.T) {
	c := startTUI(t, "", nil)
	defer c.quit()
	write := func(name string, data []byte) string {
		p, err := filepath.Abs(name)
		if err == nil {
			err = os.WriteFile(p, data, 0o600)
		}
		if err != nil {
			t.Fatal(err)
		}
		return p
	}
	text := write("notes.txt", []byte("hello"))
	f, err := os.Create("shot.png")
	if err != nil {
		t.Fatal(err)
	}
	if err := png.Encode(f, image.NewRGBA(image.Rect(0, 0, 30, 20))); err != nil {
		t.Fatal(err)
	}
	f.Close()

	var files []tui.Attachment
	for _, p := range []string{text, "shot.png"} {
		a, err := c.b.Attach(t.Context(), p)
		if err != nil {
			t.Fatalf("%s: %v", p, err)
		}
		files = append(files, a)
	}
	if doc, err := files[1].Detail(t.Context()); err != nil || doc.Image == nil || doc.Image.Bounds().Dx() != 30 {
		t.Errorf("preview: %+v, %v", doc, err)
	}
	c.mu.Lock()
	c.busy = true
	c.mu.Unlock()
	c.b.Prompt(tui.Prompt{Text: "say #a1#", Attachments: files})
	c.rest()
	c.mu.Lock()
	id := c.session
	c.mu.Unlock()
	stored, _ := filepath.Glob(filepath.Join(".odek-artifacts", "uploads", id, "*.png"))
	if len(stored) != 1 {
		t.Errorf("stored images: %q\n%s", stored, c.dump())
	}
	sess, err := c.b.env.Load().store.Load(id)
	if err != nil {
		t.Fatal(err)
	}
	if ev := historyEvents(sess); !slices.ContainsFunc(ev, func(ev any) bool {
		u, ok := ev.(tui.UserText)
		return ok && strings.Contains(u.Text, "+ notes.txt") && strings.Contains(u.Text, "+ shot.png") && strings.Contains(u.Text, "say #a1#")
	}) {
		t.Errorf("history: %+v", ev)
	}

	home, _ := os.UserHomeDir()
	if err := os.MkdirAll(filepath.Join(home, ".ssh"), 0o700); err != nil {
		t.Fatal(err)
	}
	secret := write(filepath.Join(home, ".ssh", "id_rsa"), []byte("secret"))
	if err := os.Symlink(secret, "innocent.txt"); err != nil {
		t.Fatal(err)
	}
	for name, p := range map[string]string{
		"credentials": secret, "a link to them": "innocent.txt", "a directory": ".", "nothing": "missing", "no name": "",
		"binary data": write("data.bin", []byte{0, 1, 2, 3}), "an empty file": write("empty", nil),
		"a large file": write("large.txt", []byte(strings.Repeat("x", maxTUIFile+1))), "a device": "/dev/zero",
	} {
		if a, err := c.b.Attach(t.Context(), p); err == nil {
			t.Errorf("%s was attached: %s, %d bytes", name, a.Name, a.Size)
		}
	}
}

// Every page has to work with an empty home and with a used one, and every
// row of it.
func TestTUIBackendPages(t *testing.T) {
	c := startTUI(t, "", nil)
	defer c.quit()
	visit := func() {
		for tab := tui.Sessions; tab <= tui.Settings; tab++ {
			page, err := c.b.Page(t.Context(), tab)
			if err != nil {
				t.Errorf("%s: %v", tab, err)
				continue
			}
			keys := map[string]bool{}
			for _, r := range page.Rows {
				if r.Head {
					continue
				}
				if r.Key == "" || keys[r.Key] {
					t.Errorf("%s: the key %q of %q is not unique", tab, r.Key, r.Text)
				}
				keys[r.Key] = true
				if r.Detail != nil {
					doc, err := r.Detail(t.Context())
					if err != nil {
						t.Errorf("%s, %s: %v", tab, r.Key, err)
					}
					if strings.ContainsAny(doc.Text+doc.Title+r.Text+r.Meta, "\x1b\x07") {
						t.Errorf("%s, %s: control characters", tab, r.Key)
					}
				}
				used := map[string]bool{}
				for _, a := range slices.Concat(r.Actions, page.Actions) {
					if a.Label == "" || a.Do == nil || used[a.Key.String()] {
						t.Errorf("%s, %s: the action %q on %s is not usable", tab, r.Key, a.Label, a.Key)
					}
					// These belong to the browser itself.
					if strings.Contains(" o j k q g G / [ ] ", " "+a.Key.String()+" ") {
						t.Errorf("%s, %s: %s is taken", tab, r.Key, a.Key)
					}
					used[a.Key.String()] = true
				}
			}
		}
	}
	visit()
	c.prompt("run it #a1#")
	c.until("approval", func() bool { return len(c.waiting) > 0 })
	visit() // while a turn waits
	c.answer("approve")
	c.rest()
	do := func(tab tui.Tab, key, label string, values map[string]string) tui.Result {
		t.Helper()
		page, err := c.b.Page(t.Context(), tab)
		if err != nil {
			t.Fatal(err)
		}
		actions := page.Actions
		for _, r := range page.Rows {
			if r.Key == key {
				actions = append(slices.Clone(r.Actions), actions...)
			}
		}
		for _, a := range actions {
			if a.Label == label {
				r, err := a.Do(t.Context(), values)
				if err != nil {
					t.Fatalf("%s %s: %v", label, key, err)
				}
				return r
			}
		}
		t.Fatalf("%s: there is no action %q for %q", tab, label, key)
		return tui.Result{}
	}
	do(tui.Knowledge, "", "add a fact", map[string]string{"target": "user", "text": "likes brevity"})
	do(tui.Schedules, "", "add", map[string]string{"name": "n", "cron": "@daily", "task": "check", "deliver": "log", "enabled": "yes", "catchup": "no"})
	do(tui.System, "", "start a run", map[string]string{"task": "say #r1#"})
	c.mu.Lock()
	id := c.session
	c.mu.Unlock()
	do(tui.Sessions, id, "rename", map[string]string{"title": "renamed"})
	do(tui.Sessions, id, "pin", nil)
	r := do(tui.Sessions, id, "export", map[string]string{"format": "md"})
	path := strings.TrimPrefix(r.Notice, "written to ")
	if st, err := os.Stat(path); err != nil || st.Mode().Perm() != 0o600 || st.Size() == 0 {
		t.Errorf("export %q: %v, %v", path, st, err)
	}
	visit()
	do(tui.Knowledge, "user:likes brevity", "forget", nil)
	if r := do(tui.Sessions, id, "delete", nil); r.Notice != "deleted" {
		t.Errorf("delete: %+v", r)
	}
	if _, err := c.b.env.Load().store.Load(id); err == nil {
		t.Error("the session still exists")
	}
	c.rest()
	c.prompt("say #z1#")
	c.rest()
	visit()
}

// A stale answer must not reach another question, and no two sessions may
// share trust.
func TestTUIBackendTrustEndsWithSession(t *testing.T) {
	c := startTUI(t, "", nil)
	defer c.quit()
	c.prompt("run it #a1#")
	c.until("approval", func() bool { return len(c.waiting) > 0 })
	c.mu.Lock()
	old := c.waiting[0].(tui.Approval)
	c.mu.Unlock()
	c.answer("trust")
	c.rest()
	c.prompt("run it #a2#") // trusted now
	c.rest()
	c.open("")
	c.rest()
	c.prompt("run it #b1#")
	c.until("approval", func() bool { return len(c.waiting) > 0 })
	old.Answer("approve")
	time.Sleep(50 * time.Millisecond)
	if c.has(func(ev any) bool { r, ok := ev.(tui.ToolResult); return ok && strings.Contains(r.Output, "#b1#") }) {
		t.Fatal("an old answer approved something else")
	}
	c.answer("deny")
	c.rest()
}

func TestTUIBackendQuitsWhileItWaits(t *testing.T) {
	for _, what := range []string{"slow", "run", "ask", "say"} {
		t.Run(what, func(t *testing.T) {
			c := startTUI(t, "", nil)
			c.prompt(what + " #a1#")
			c.until("start", func() bool { return c.turn || !c.busy })
			began := time.Now()
			c.quit()
			if d := time.Since(began); d > 5*time.Second {
				t.Errorf("took %v", d)
			}
		})
	}
}

// What a sandbox has run is not continued without one.
func TestTUIBackendSandboxedSessionStaysThere(t *testing.T) {
	c := startTUI(t, "", nil)
	defer c.quit()
	store := c.b.env.Load().store
	sess, err := store.Create([]session.Message{{Role: "user", Content: "hello"}}, "m", "boxed")
	if err != nil {
		t.Fatal(err)
	}
	sess.Sandbox = true
	if err := store.Save(sess); err != nil {
		t.Fatal(err)
	}
	c.open(sess.ID)
	c.rest()
	c.prompt("say #a1#")
	c.rest()
	if strings.Contains(c.text(), "echo") || !c.has(func(ev any) bool { _, ok := ev.(tui.Failed); return ok }) {
		t.Errorf("a turn ran:\n%s", c.dump())
	}
}

// FuzzTUIBackend does what an operator could do, in any order and at any
// moment, and checks the promises of tui.Backend.
func FuzzTUIBackend(f *testing.F) {
	// Deletes another session while a question waits.
	f.Add([]byte{0, 0x1f, 2, 0x1f, 6, 0x1f, 2, 0xfe, 13, 29})
	f.Add([]byte{0, 1, 2, 3, 4, 5, 6, 7, 8, 9, 10, 11, 12, 13})
	f.Add([]byte{1, 14, 7, 5, 3, 14, 5, 0, 6, 9, 0, 2, 14, 7, 1, 5, 5, 6})
	f.Add([]byte{3, 5, 3, 5, 3, 6, 3, 6, 4, 10, 0, 9, 1, 14, 9, 0})
	f.Fuzz(func(t *testing.T, script []byte) {
		if len(script) > 40 {
			script = script[:40]
		}
		c := startTUI(t, "", nil)
		n := 0
		var last tui.Tab
		for _, op := range script {
			c.mu.Lock()
			// What the interface may do: see tui.Backend.
			free := !c.busy && !c.opening && !c.restoring
			var ids []string
			for _, id := range c.marks {
				ids = append(ids, id)
			}
			slices.Sort(ids)
			ids = slices.Compact(ids)
			c.mu.Unlock()
			switch op % 16 {
			case 0, 1, 2, 3, 4:
				if free {
					n++
					c.prompt(fmt.Sprintf("%s #m%d#", []string{"say", "run", "ask", "slow", "fail"}[op%16], n))
				}
			case 5:
				c.b.Stop()
			case 6:
				c.open("")
			case 7:
				c.answer("approve")
			case 8:
				c.answer("deny")
			case 9:
				if len(ids) > 0 {
					c.open(ids[int(op/16)%len(ids)])
				}
			case 10:
				last = tui.Tab(op/16) % (tui.Settings + 1)
				if _, err := c.b.Page(t.Context(), last); err != nil {
					t.Errorf("%s: %v", last, err)
				}
			case 11:
				c.b.Save(tui.Prefs{History: []string{fmt.Sprint(n)}})
				c.b.Complete(t.Context(), "sess")
			case 12:
				c.open("20200101-doesnotexist")
			case 13:
				if len(ids) > 0 {
					page, err := c.b.Page(t.Context(), tui.Sessions)
					if err != nil {
						t.Fatal(err)
					}
					id := ids[int(op/16)%len(ids)]
					for _, r := range page.Rows {
						for _, a := range r.Actions {
							if r.Key == id && a.Label == "delete" {
								ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
								if _, err := a.Do(ctx, nil); err != nil {
									t.Errorf("delete: %v", err)
								}
								cancel()
							}
						}
					}
				}
			case 14:
				time.Sleep(time.Duration(op/16) * 2 * time.Millisecond)
			case 15:
				if op&16 == 0 {
					c.answer("trust")
				} else {
					for end := time.Now().Add(300 * time.Millisecond); time.Now().Before(end) && !c.has(func(any) bool { return !c.busy }); {
						time.Sleep(time.Millisecond)
					}
				}
			}
		}
		if len(script)%3 == 0 {
			c.quit() // whatever it does
			return
		}
		c.b.Stop()
		c.rest()
		c.prompt("say #end1#")
		c.rest()
		if !strings.Contains(c.text(), "echo #end1# done") {
			t.Errorf("it does not work any more:\n%s", c.dump())
		}
		c.quit()
	})
}

// A prompt for the open session does not run in the one that replaces it when
// it is deleted.
func TestTUIDeleteAgainstPrompt(t *testing.T) {
	c := startTUI(t, "", nil)
	defer c.quit()
	c.prompt("say #a1#")
	c.rest()
	id := c.b.info.currentSessionID()
	hold := make(chan struct{})
	c.b.enqueue(false, func(context.Context) { <-hold })
	deleted := make(chan error, 1)
	go func() {
		_, err := c.b.deleteSession(context.Background(), c.b.env.Load(), id)
		deleted <- err
	}()
	for n := 0; n == 0; time.Sleep(time.Millisecond) {
		c.b.mu.Lock()
		n = len(c.b.ops)
		c.b.mu.Unlock()
	}
	c.prompt("say #a2#")
	close(hold)
	if err := <-deleted; err != nil {
		t.Fatal(err)
	}
	c.rest()
	c.prompt("say #a3#")
	c.rest()
	if text := c.text(); strings.Contains(text, "#a2#") || !strings.Contains(text, "#a3#") {
		t.Errorf("%q", text)
	}
}

func TestTUIComplete(t *testing.T) {
	c := startTUI(t, "", nil)
	defer c.quit()
	c.prompt("Fix the flaky build #a1#")
	c.rest()
	id := c.b.info.currentSessionID()
	env := c.b.env.Load()
	if err := os.MkdirAll(filepath.Join(env.workspace, "src", "deep"), 0o755); err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{"README.md", "src/deep/Main.go", ".env"} {
		if err := os.WriteFile(filepath.Join(env.workspace, name), []byte("x"), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	for query, want := range map[string]string{
		"": "@README.md", "src/": "@src/deep/Main.go", "main": "@src/deep/Main.go", "sess": "@sess:" + id, "flaky": "@sess:" + id, "sess:" + id[:4]: "@sess:" + id,
	} {
		found := c.b.Complete(t.Context(), query)
		if len(found) == 0 || found[0].Text != want {
			t.Errorf("%q: %+v, want %s", query, found, want)
		}
	}
	for _, ch := range c.b.Complete(t.Context(), "") {
		if ch.Text == "@.env" {
			t.Error("a file that cannot be read is offered")
		}
		if ch.Text == "@sess:"+id && !strings.Contains(ch.Help, "Fix the flaky build") {
			t.Errorf("a session without its title: %q", ch.Help)
		}
	}
}
