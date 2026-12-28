package loop

import (
	"context"
	"encoding/json"
	"fmt"
	"math/rand/v2"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"testing"

	"github.com/BackendStack21/odek/internal/session"
	"github.com/BackendStack21/odek/internal/tool"
)

func shellArgs(command string) string {
	b, _ := json.Marshal(map[string]string{"command": command})
	return string(b)
}

func TestShellEffectOf(t *testing.T) {
	for effect, commands := range map[shellEffect][]string{
		shellReads: {
			"ls", "git status", "git diff", "cat a.go | head -5", "sed -n 1,5p a.go", "git log 2>/dev/null", "grep -n 'f(x)$' *.go",
			"cd web && ls -la; echo done", "find . -name '*.go' -newer a.go", "echo ';' go test ./...", "ls\n\n",
		},
		shellVerifies: {
			"go test ./...", "go vet ./... && go test -race -count=1 ./... 2>&1", "cd web && npm test", "cd web\nnpm run build",
			"go build -o /dev/null ./cmd/odek", "CGO_ENABLED=0 go build ./...", "make -j4 lint test", "cd sub && make test 2>&1",
			"cat a | head; go test ./...", "go test ./... > /dev/null 2>&1", "go test ./... && git status", "go test ./...;",
			"go vet ./... &&\n\n  go test ./...\n", "timeout 60 go test ./...", "go test -timeout 5m -tags=x ./...",
			"pytest -q -n auto tests", "python3 -m pytest", "cargo test --all", "'go' \"test\" ./...", "golangci-lint run ./...", "pnpm lint",
		},
		shellHidesResult: {
			"go test ./... | tail -20", "go test ./... 2>&1 | grep FAIL", "go test ./... || true", "go test ./... &",
			"go test ./...; echo done", "go vet ./... | tail && go test ./...", "go test ./... ||\ngo vet ./...", "cd / ||\nnpm test",
			"go vet ./...; echo ';' go test ./...", "go vet ./...; go test ./...", "go test ./...\nls\ngo vet ./...", "make test >/dev/null", "make test 2>/dev/null && go vet",
		},
		shellChanges: {
			"rm a.go", "go test ./... && rm a.go", "sed -i s/a/b/ a.go", "sed -n 'w b' a.go", "echo a > b", "go test ./... > a.go", "npm install",
			"git apply p", "git stash", "git stash && go test ./...", "git commit -m x", "git diff --output=a.go", "yq -i .a=1 a.yml", "uniq a b",
			"cargo add x", "cargo fmt", "go clean", "find . -delete", "find . -exec touch a ;", "find . -fprint a.go", "rg --pre ./x a", "find . | xargs rm",
			"go test ./... -update", "go test ./... -update-golden", "go test ./... -args --update=true", "go test -run Foo ./...", "go test -count=0 ./...",
			"go test -test.list=. .", "go test -coverprofile=main.go", "go build -mod=mod ./...", "go test ./... || exit 1",
			"npm test -- -u", "npm test --script-shell=true", "npm test --hel", "npm run typecheck --if-pres", "npm run lint -- --fix", "npm run deploy", "npm run",
			"make", "make -s test", "make -C sub test", "go vet -json ./...", "make test deploy", "make -n test", "make -sn test", "make test SHELL=true", "make test --dry", "make test --old-file=test", "make --vers test", "make -C", "make -j4",
			"make test --ignore", "go run .", "go generate ./...", "go", "go build -o /usr/local/bin/x .", "go build -n ./...", "go test -c", "go -C sub test", "cargo clippy --fix",
			"go test $(rm a)", "go test `rm a`", "go test $PKG", "go test <(rm a)", "(go test)", "! go test ./...", "go test \\ # | tail", "go vet a(b*", "go test #",
			"PATH=/tmp go test", "GOFLAGS=-n go build", "CI=1", "alias go=true; go test", "alias go=true\ngo test", "export PATH=/tmp; go test",
			"go() { rm a; }; go test", "bash -c 'go test'", "eval go test", "sh test.sh", "go test <<EOF\nx\nEOF", "if go test; then :; fi",
			"go test ./... &>/dev/null", "go test ./... &> /dev/null && git status", "go test |& tail", "go test >| a", "go test >> a", "go test 2>&1a", "go test 3>&1", "go test >/dev/nullx",
			"go test |", "| go test", "go test ./...; >/dev/null", "go test\n2>&1", "go test && ; ls", "go test ;; ls", "", "#", "\n", "'", "timeout '' go test", "timeout 60",
			"python3 -m pip install x", "python3 x.py", "pytest --collect-only", "pytest --markers", "pytest -VV", "pytest -qh", "pytest -o addopts=--co", "pytest -k", "exit 0; go test",
		},
	} {
		for _, c := range commands {
			if got := shellEffectOf(shellArgs(c)); got != effect {
				t.Errorf("%q: effect %d, want %d", c, got, effect)
			}
		}
	}
	if shellEffectOf("not json") != shellChanges {
		t.Error("what cannot be read is no change")
	}
}

// After the word of the shell, there is no way to take a failed check for a
// passed one, or one that did not run.
func TestShellVerifiesIsTrue(t *testing.T) {
	sh, err := exec.LookPath("sh")
	if err != nil {
		t.Skip(err)
	}
	shells := []string{sh}
	if bash, err := exec.LookPath("bash"); err == nil {
		shells = append(shells, bash) // not every sh is the same
	}
	bin, work := t.TempDir(), t.TempDir()
	for _, name := range []string{"go", "make", "npm", "tail", "head", "git", "timeout"} {
		script := "#!" + sh + "\nexit 0\n"
		if name == "timeout" {
			script = "#!" + sh + "\nshift\nexec \"$@\"\n"
		}
		if name == "go" || name == "make" || name == "npm" {
			script = "#!" + sh + "\n: >>\"$RAN\"\ncase \" $FAIL \" in *\" $1 \"*) : >\"$RAN.failed\"; exit 1 ;; esac\n"
		}
		if err := os.WriteFile(filepath.Join(bin, name), []byte(script), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	// None of these can do harm: there are no other programs.
	pieces := []string{"&>/dev/null", "&> /dev/null", "|&", "||\n", "&&\n", "echo ';' go test", "timeout 9 go test", "go test ./...", "go vet", "make test", "npm run lint", "go 'test' x", "CI=1 go test", "git status", "cd .", "cd /none",
		"echo ok", "true", "false", ":", "tail -3", "head", "alias go=true", "go() { true; }", "set -e", "set +e", "exit 0", "exit", "return",
		"&&", "&&", "&&", "||", "|", ";", "\n", "&", "!", "(", ")", "{", "}", "if", "then", "else", "fi", "while", "do", "done", "2>&1", ">/dev/null",
		"#", "'", "\"", "\\", "\\\n", "&& go test", "; go test", "| tail", "break", "command", "exec", "eval", "trap 'exit 0' EXIT", "wait", "-n", "PATH="}
	n := 6000
	if s, err := strconv.Atoi(os.Getenv("SHELL_ORACLE")); err == nil {
		n = s
	}
	seed := rand.Uint64()
	rnd := rand.New(rand.NewPCG(seed, 0))
	verified := 0
	for range n {
		var b strings.Builder
		for range 1 + rnd.IntN(6) {
			b.WriteString(pieces[rnd.IntN(len(pieces))])
			if rnd.IntN(8) > 0 {
				b.WriteByte(' ')
			}
		}
		command := b.String()
		if shellEffectOf(shellArgs(command)) != shellVerifies {
			continue
		}
		verified++
		// All checks pass, all fail, or some of them do.
		fails := []string{"", "test vet run lint", "test", "vet run"}
		for i := range len(fails) * len(shells) {
			sh, fail := shells[i/len(fails)], fails[i%len(fails)]
			ran := filepath.Join(work, "ran")
			_, _ = os.Remove(ran), os.Remove(ran+".failed")
			ctx, cancel := context.WithTimeout(context.Background(), 5e9)
			cmd := exec.CommandContext(ctx, sh, "-c", command)
			cmd.Dir = work
			cmd.Env = []string{"PATH=" + bin, "RAN=" + ran, "FAIL=" + fail}
			err := cmd.Run()
			cancel()
			if err != nil {
				continue // it is not taken for a success
			}
			if _, err := os.Stat(ran + ".failed"); err == nil {
				t.Fatalf("seed %d: %q succeeds although a check of it fails", seed, command)
			}
			if _, err := os.Stat(ran); err != nil {
				t.Fatalf("seed %d: %q succeeds without a check", seed, command)
			}
		}
	}
	if verified < n/100 {
		t.Errorf("only %d of %d commands verify", verified, n)
	}
}

func TestChecksVerifyChanges(t *testing.T) {
	const write, read, test, masked, ls, change = "write", "read", "go test ./...", "go test ./... | tail", "ls", "sed -i s/a/b/ a.go"
	for _, tc := range []struct {
		steps    []string // a ! in front of those that fail, a ? if refused
		verified bool
	}{
		{[]string{write}, false},
		{[]string{write, ls}, false},
		{[]string{write, read, ls}, true},
		{[]string{write, read, masked}, true},
		{[]string{write, masked}, false},
		{[]string{write, test}, true},
		{[]string{write, test, ls}, true},
		{[]string{write, "!" + test}, false},
		{[]string{write, "!" + test, test}, true},
		{[]string{write, test, "!" + test}, false},
		{[]string{write, test, "!" + test, test}, true},
		{[]string{write, test, "!" + test, read}, true},
		{[]string{write, test, "!" + ls}, true},
		{[]string{write, read, "!" + test}, true},
		{[]string{write, test, write}, false},
		{[]string{write, test, change}, false},
		{[]string{change, read}, false},
		{[]string{change, test}, true},
		{[]string{test}, true},
		{[]string{write, test, "?" + change}, true},
		{[]string{write, test, "?" + test}, true},
	} {
		e := &Engine{}
		for _, s := range tc.steps {
			s, failed := strings.CutPrefix(s, "!")
			s, refused := strings.CutPrefix(s, "?")
			output := ""
			if refused {
				failed, output = true, "error: operation denied by user: x"
			}
			name, args := "shell", shellArgs(s)
			switch s {
			case write:
				name, args = "write_file", `{"path":"a.go"}`
			case read:
				name, args = "read_file", `{"path":"a.go"}`
			}
			if !failed {
				e.recordMutation(name, args, "")
			}
			e.recordReadCheck(name, args, output, failed)
		}
		if e.needsCompletionNudge() == tc.verified {
			t.Errorf("%q: verified %v, want %v", tc.steps, !tc.verified, tc.verified)
		}
	}
}

// Whoever edits a file and then runs the tests is asked again only if they
// do not pass.
func TestAnswerSuperseded_NotAfterPassedTests(t *testing.T) {
	testReply := scriptedReply{json: `{"choices":[{"message":{"tool_calls":[{"id":"t","type":"function","function":{"name":"shell","arguments":"{\"command\":\"go test ./...\"}"}}]},"finish_reason":"tool_calls"}]}`}
	for _, failure := range []error{nil, fmt.Errorf("shell: exit status 1")} {
		srv := answerScriptServer(t, writeReply, testReply, textReply("first"), textReply("second"))
		e, got := answerEngine(t, srv)
		w := &contractTool{name: "write_file", run: func(string) (string, error) { return `{"success":true}`, nil }}
		sh := &contractTool{name: "shell", run: func(string) (string, error) { return "output", failure }}
		e.registry = tool.NewRegistry([]tool.Tool{w, sh})
		answer, _, err := e.RunWithMessages(context.Background(), []session.Message{{Role: "user", Content: "edit a.go"}})
		if err != nil {
			t.Fatal(err)
		}
		if failure == nil && (answer != "first" || len(*got) != 0) || failure != nil && answer != "second" {
			t.Errorf("tests end with %v: answer %q, events %v", failure, answer, eventTypes(*got))
		}
		if failure == nil && len(e.runMutations) != 2 {
			t.Errorf("the ledger is incomplete: %q", e.runMutations)
		}
	}
}

// A command that was refused did not run, so what the tests showed before it
// still holds.
func TestAnswerSuperseded_NotAfterRefusal(t *testing.T) {
	call := func(command string) scriptedReply {
		return scriptedReply{json: fmt.Sprintf(`{"choices":[{"message":{"tool_calls":[{"id":"t","type":"function","function":{"name":"shell","arguments":%q}}]},"finish_reason":"tool_calls"}]}`, shellArgs(command))}
	}
	srv := answerScriptServer(t, writeReply, call("go test ./..."), call("go vet ./..."), textReply("first"), textReply("second"))
	e, got := answerEngine(t, srv)
	w := &contractTool{name: "write_file", run: func(string) (string, error) { return `{"success":true}`, nil }}
	sh := &contractTool{name: "shell", run: func(args string) (string, error) {
		if strings.Contains(args, "vet") {
			return "", fmt.Errorf("operation denied by user: go vet")
		}
		return "ok", nil
	}}
	e.registry = tool.NewRegistry([]tool.Tool{w, sh})
	answer, _, err := e.RunWithMessages(context.Background(), []session.Message{{Role: "user", Content: "edit a.go"}})
	if err != nil || answer != "first" || len(*got) != 0 {
		t.Errorf("answer %q, error %v, events %v", answer, err, eventTypes(*got))
	}
}

// make succeeds without a run if there is a directory with the name of the
// target. That is not a check.
func TestAnswerSuperseded_MakeDidNothing(t *testing.T) {
	for output, nudged := range map[string]bool{
		"$ make test\nok  	example\n":                                 false,
		"$ make test\nmake: 'test' is up to date.\n":                  true,
		"$ make test\nmake: Für das Ziel „test“ ist nichts zu tun.\n": true,
		"make: Nothing to be done for 'test'.":                        true,
	} {
		e := &Engine{pendingVerification: map[string]bool{"a.go": true}}
		e.recordReadCheck("shell", shellArgs("make test"), output, false)
		if got := !e.sawReadAfterMutation; got != nudged {
			t.Errorf("after %q the change is unverified: %v, want %v", output, got, nudged)
		}
	}
}

// FuzzShellEffect holds what is known about verification against the rule
// that came before: a shell command of any kind was a change that nothing
// verified. The model is never asked again where that rule did not.
func FuzzShellEffect(f *testing.F) {
	for _, s := range []string{"wtr", "wr\x00go test ./...", "w\x00go vet && go test | tail\x00!ls", "w\x00go test 2>&1\x00!go test\x00rm a"} {
		f.Add(s)
	}
	f.Fuzz(func(t *testing.T, s string) {
		e, old := &Engine{}, map[string]bool{}
		steps := strings.Split(s, "\x00")
		if len(steps) > 8 {
			return
		}
		do := func(name, args string, failed bool) {
			e.recordReadCheck(name, args, "", failed)
			if !failed {
				switch name {
				case "shell":
					old["*"] = true
				case "write_file":
					old[args] = true
				case "read_file":
					delete(old, args)
				}
			}
			if len(old) == 0 && !e.sawReadAfterMutation && e.pendingVerification != nil {
				t.Fatalf("%q: unverified %v", s, e.pendingVerification)
			}
			if len(e.pendingVerification) == 0 != e.sawReadAfterMutation && e.pendingVerification != nil {
				t.Fatalf("%q: the state is inconsistent", s)
			}
		}
		for _, step := range steps {
			switch step {
			case "w":
				do("write_file", `{"path":"a"}`, false)
				do("write_file", `{"path":"b"}`, false)
			case "r":
				// The same arguments as above, so that old finds them.
				do("read_file", `{"path":"a"}`, false)
			default:
				step, failed := strings.CutPrefix(step, "!")
				do("shell", shellArgs(step), failed)
				if effect := shellEffectOf(shellArgs(step)); effect == shellVerifies && strings.ContainsAny(step, "`$<(\\") && !strings.ContainsAny(step, `'"`) {
					t.Fatalf("%q verifies", step)
				}
			}
		}
	})
}
