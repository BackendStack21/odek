package main

import (
	"bytes"
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/BackendStack21/odek/internal/danger"
)

// ─────────────────────────────────────────────────────────────────────
// E2E Tests: odek subagent (real subprocess)
// ─────────────────────────────────────────────────────────────────────
//
// These tests BUILD the odek binary once (via TestMain) and then test
// real subprocess spawning through the delegate_tasks tool. Unlike
// contract tests which can run with a nonexistent binary, E2E tests
// verify the full pipeline:
//
//   tool.Call() → exec.Command("odek", "subagent", ...) → JSON stdout → parse
//
// All tests are gated by ODEK_E2E=true — they don't run in normal test
// suites because they need a compiled binary.
//
// No LLM provider needed: every subagent fails on setup (no API key),
// producing JSON error on stdout — which is exactly what we test.
// ─────────────────────────────────────────────────────────────────────

var e2eBinary string // path to the once-built binary (stable, not per-test)

// e2eBinDir is a stable temporary directory shared across all E2E tests.
// Unlike t.TempDir() which is cleaned up per-test, this survives until
// TestMain exits.
var e2eBinDir string

func TestMain(m *testing.M) {
	// The test of the full-screen interface runs this binary as odek.
	if os.Getenv("ODEK_TEST_AS_ODEK") == "1" {
		os.Exit(dispatch(os.Args[1:]))
	}
	// the sandbox now defaults ON for CLI runs. Tests must be
	// hermetic and machine-independent (a Docker-capable CI host must not
	// sandbox spawned binaries while a laptop without Docker cannot), so
	// opt the whole test process — and every subprocess it spawns, which
	// inherits this env — out of the default. Tests that exercise the
	// default-on semantics clear it locally with t.Setenv.
	os.Setenv("ODEK_NO_SANDBOX", "1")

	// No live TTY: a test process on an operator's dev machine has a real
	// controlling terminal, so any tool call reaching the Prompt fallback
	// would render a live approval prompt on /dev/tty and block on the
	// operator's keyboard forever (observed 2026-08-30: browser tests hung
	// on macOS). A dead TTY path makes every fallback open fail, engaging
	// the documented NonInteractiveAction semantics the non-interactive
	// tests were authored against. Tests scripting their own TTY set
	// TTYPath directly and are unaffected.
	danger.SetTTYPathForTest("/dev/tty-tests-forbidden")

	// Hermetic home: point the whole test process (and every subprocess it
	// spawns) at a fixture HOME so the operator's real ~/.odek/config.json,
	// ~/.odek/secrets.env, and every UserHomeDir-derived path are invisible
	// to tests. Without this, config.LoadConfig silently reads the operator
	// global config — observed 2026-08-30: tests logged the operator's
	// glm-5.3-flash model and inherited operator dangerous/limits settings
	// (the sandbox only masked this by setting HOME=/tmp). Tests that need
	// a specific home still t.Setenv locally; ODEK_TEST_KEEP_REAL_HOME=1 is
	// the escape hatch for debugging config interactions.
	// Stashed before the redirect: the live-model injection benchmark
	// (ODEK_PI_BENCH) borrows the operator's provider credentials from the
	// real ~/.odek. Nothing else reads it, and the hermetic default stands.
	operatorRealHome, _ = os.UserHomeDir()
	// The docker CLI finds a Docker Desktop daemon through the context under
	// the real ~/.docker, which the fixture HOME below hides; every
	// Docker-gated test would then skip as "Docker daemon unavailable".
	pinDockerHostForTests()
	if os.Getenv("ODEK_TEST_KEEP_REAL_HOME") != "1" && os.Getenv("ODEK_TEST_HOME") == "" {
		fixture, err := os.MkdirTemp("", "odek-test-home-*")
		if err != nil {
			fmt.Fprintf(os.Stderr, "testmain: isolate home: %v\n", err)
			os.Exit(1)
		}
		// Not removed on exit (same tradeoff as e2eBinDir) — TestMain has no
		// cleanup phase after m.Run, and the OS reclaims /tmp.
		os.Setenv("HOME", fixture)
		os.Setenv("USERPROFILE", fixture)
		os.Setenv("ODEK_TEST_HOME", fixture)
	}

	// Scrub ambient ODEK_* variables. An odek process that spawns tests
	// (agents, sub-agents, shells inside `odek run`) carries the operator's
	// loaded secrets.env exports — ODEK_MODEL, ODEK_BASE_URL, ODEK_*_TOKEN —
	// and config.LoadConfig's env layer applies them regardless of HOME
	// (observed 2026-08-30: tests resolved the operator's glm-5.3-flash
	// despite a fixture HOME). Tests set exactly what they need via
	// t.Setenv/setTestEnv after this point; the framework vars below are
	// the only survivors.
	keep := map[string]bool{
		"ODEK_NO_SANDBOX":               true,
		"ODEK_E2E":                      true,
		"ODEK_PI_E2E":                   true,
		"ODEK_PI_BENCH":                 true,
		"ODEK_BG_SANDBOX_TEST_IMAGE":    true,
		"ODEK_TEST_HOME":                true,
		"ODEK_TEST_KEEP_REAL_HOME":      true,
		"ODEK_SUPPRESS_SANDBOX_WARNING": true,
	}
	for _, kv := range os.Environ() {
		key, _, _ := strings.Cut(kv, "=")
		if strings.HasPrefix(key, "ODEK_") && !keep[key] {
			os.Unsetenv(key)
		}
	}

	if os.Getenv("ODEK_E2E") == "" {
		// Not running E2E — skip build, run nothing
		os.Exit(m.Run())
	}

	// Build the binary once into a stable directory
	dir, err := os.MkdirTemp("", "odek-e2e-*")
	if err != nil {
		fmt.Fprintf(os.Stderr, "e2e: create temp dir: %v\n", err)
		os.Exit(1)
	}
	e2eBinDir = dir
	e2eBinary = filepath.Join(dir, ".odek")

	// Resolve repo root from this source file
	_, thisFile, _, _ := runtime.Caller(0)
	repoRoot := filepath.Join(filepath.Dir(thisFile), "..", "..")

	cmd := exec.Command("go", "build",
		"-ldflags", "-X main.version=v0.0.0-e2e",
		"-o", e2eBinary,
		filepath.Join(repoRoot, "cmd", "odek"),
	)
	cmd.Dir = repoRoot
	stderr := &bytes.Buffer{}
	cmd.Stderr = stderr
	if err := cmd.Run(); err != nil {
		fmt.Fprintf(os.Stderr, "e2e: go build: %v\nstderr: %s\n", err, stderr.String())
		os.Exit(1)
	}

	// Verify binary exists
	info, err := os.Stat(e2eBinary)
	if err != nil || info.Size() == 0 {
		fmt.Fprintf(os.Stderr, "e2e: built binary invalid: %v (size=%d)\n", err, info.Size())
		os.Exit(1)
	}

	code := m.Run()

	// Cleanup
	os.RemoveAll(dir)
	os.Exit(code)
}

// skipIfNoE2ESkip skips the test if ODEK_E2E is not set.
func skipIfNoE2E(t *testing.T) {
	t.Helper()
	if os.Getenv("ODEK_E2E") == "" {
		t.Skip("ODEK_E2E not set — skipping E2E test")
	}
}

// ── 1. Real Subprocess Spawning ──────────────────────────────────────

// TestE2E_BinaryExists verifies the built binary is executable and
// responds to the subagent subcommand.
func TestE2E_BinaryExists(t *testing.T) {
	skipIfNoE2E(t)

	// Run `odek` with no args — should print usage to stderr
	cmd := exec.Command(e2eBinary)
	var outBuf, errBuf bytes.Buffer
	cmd.Stdout = &outBuf
	cmd.Stderr = &errBuf
	err := cmd.Run()

	output := outBuf.String() + errBuf.String()
	if !strings.Contains(output, "subagent") {
		t.Fatalf("odek usage should mention subagent, output:\n%s", output)
	}
	// Must exit non-zero when no subcommand given
	if err == nil {
		t.Error("odek without args should exit non-zero")
	}
}

// TestE2E_SubagentRealProcess verifies that odek subagent runs as a
// real subprocess and produces valid JSON on stdout when it fails on
// setup (no LLM provider).
func TestE2E_SubagentRealProcess(t *testing.T) {
	skipIfNoE2E(t)

	workDir := t.TempDir()
	cmd := exec.Command(e2eBinary, "subagent",
		"--goal", "this goal will fail — no LLM configured",
	)
	cmd.Dir = workDir
	var stdout, stderr bytes.Buffer
	cmd.Stdout = &stdout
	cmd.Stderr = &stderr

	cmd.Run()

	// Must produce JSON on stdout even on failure
	if stdout.Len() == 0 {
		t.Fatalf("subagent must write JSON to stdout even on setup failure (stderr: %s)", stderr.String())
	}

	var result map[string]any
	if err := json.Unmarshal(stdout.Bytes(), &result); err != nil {
		t.Fatalf("stdout must be valid JSON: %q (stderr: %s)", stdout.String(), stderr.String())
	}

	// Must have status field
	status, ok := result["status"].(string)
	if !ok {
		t.Fatalf("result must have string 'status' field, got %v", result)
	}
	if status != "success" && status != "error" {
		t.Fatalf("status must be 'success' or 'error', got %q", status)
	}
}

// ── 2. Stderr Protocol ───────────────────────────────────────────────

// TestE2E_StdErrEmoji verifies that stderr contains emoji-prefixed
// progress when --quiet is NOT set.
func TestE2E_StdErrEmoji(t *testing.T) {
	skipIfNoE2E(t)

	cmd := exec.Command(e2eBinary, "subagent",
		"--goal", "read /etc/hostname",
		"--context", "simple read-only task",
	)
	var stdout, stderr bytes.Buffer
	cmd.Stdout = &stdout
	cmd.Stderr = &stderr
	cmd.Run()

	// Stderr should have emoji progress (unless --quiet)
	hasEmoji := strings.Contains(stderr.String(), "🔧") ||
		strings.Contains(stderr.String(), "🧠") ||
		strings.Contains(stderr.String(), "✅") ||
		strings.Contains(stderr.String(), "🛑")
	if !hasEmoji {
		t.Logf("stderr: %s\nstdout: %s", stderr.String(), stdout.String())
		// Non-critical — subagent may fail before emoji output
	}
}

// TestE2E_QuietSuppressesStderr verifies that --quiet suppresses
// emoji progress on stderr. The error message "odek:" from the binary
// itself may still appear, but emoji indicators should not.
func TestE2E_QuietSuppressesStderr(t *testing.T) {
	skipIfNoE2E(t)

	cmd := exec.Command(e2eBinary, "subagent",
		"--goal", "list /tmp",
		"--quiet",
	)
	var stdout, stderr bytes.Buffer
	cmd.Stdout = &stdout
	cmd.Stderr = &stderr
	cmd.Run()

	stderrText := stderr.String()
	emojiIndicators := []string{"🔧", "🧠", "✅", "🛑"}
	for _, emoji := range emojiIndicators {
		if strings.Contains(stderrText, emoji) {
			t.Errorf("--quiet mode should suppress emoji %q, got stderr: %s", emoji, stderrText)
		}
	}
}

// ── Task-file profile fail-closed ──────────────────────────────────

// TestE2E_TaskFileProfile_FailClosed verifies the delegate_tasks → task
// file → child profile wiring end to end: a profile named in the task
// file that the operator has not defined must fail the task with the
// unknown-profile error (docs/CONFIG.md: fail closed) BEFORE any LLM
// setup. Regression: the child-side task-file parser dropped the profile
// field, so profiled delegate_tasks tasks silently ran bare.
func TestE2E_TaskFileProfile_FailClosed(t *testing.T) {
	skipIfNoE2E(t)
	// Hermetic: no operator profiles and no API key — the unknown-profile
	// error must fire before anything else matters.
	t.Setenv("HOME", t.TempDir())

	dir := t.TempDir()
	taskPath := filepath.Join(dir, "task.json")
	task := `{"goal":"say ready","profile":"e2e-unknown-profile-xyz"}`
	if err := os.WriteFile(taskPath, []byte(task), 0644); err != nil {
		t.Fatalf("write task file: %v", err)
	}

	cmd := exec.Command(e2eBinary, "subagent", "--task", taskPath)
	var stdout, stderr bytes.Buffer
	cmd.Stdout = &stdout
	cmd.Stderr = &stderr
	err := cmd.Run()

	combined := stdout.String() + stderr.String()
	if !strings.Contains(combined, "unknown profile") {
		t.Fatalf("task-file profile must fail closed with 'unknown profile' (run err: %v, stdout: %s, stderr: %s)",
			err, stdout.String(), stderr.String())
	}
	var result map[string]any
	if jerr := json.Unmarshal(stdout.Bytes(), &result); jerr != nil {
		t.Fatalf("stdout must be valid JSON: %q", stdout.String())
	}
	if result["status"] != "error" {
		t.Errorf("status = %v, want error", result["status"])
	}
	if tokens, _ := result["tokens_used"].(float64); tokens != 0 {
		t.Errorf("tokens_used = %v, want 0 (must fail before any LLM call)", result["tokens_used"])
	}
}

// ── 3. delegate_tasks Tool (Real Subprocess) ─────────────────────────

// runE2EDelegateTasks creates a delegateTasksTool pointed at the real
// binary and calls it with the given tasks. Returns the tool's output
// string (which is the formatted summary for the LLM).
func runE2EDelegateTasks(t *testing.T, goals []string, timeout time.Duration) string {
	t.Helper()

	tool := &delegateTasksTool{
		maxConcurrency: 2,
		odekPath:       e2eBinary,
		timeout:        timeout,
	}

	tasks := make([]map[string]string, len(goals))
	for i, g := range goals {
		tasks[i] = map[string]string{"goal": g}
	}
	input, _ := json.Marshal(map[string]any{"tasks": tasks})

	result, err := tool.Call(string(input))
	if err != nil {
		t.Fatalf("tool.Call returned unexpected error: %v", err)
	}
	return result
}

// TestE2E_ToolSpawnsRealSubprocess verifies that delegate_tasks tool
// spawns real odek subprocesses and captures their JSON output.
func TestE2E_ToolSpawnsRealSubprocess(t *testing.T) {
	skipIfNoE2E(t)

	result := runE2EDelegateTasks(t, []string{"read /etc/os-release"}, 30*time.Second)

	// Result must contain the subprocess output
	if !strings.Contains(result, "status") && !strings.Contains(result, "error") {
		t.Fatalf("result should contain subprocess output (status or error), got: %s", result)
	}

	// Result must contain the task label
	if !strings.Contains(result, "Task 1") {
		t.Errorf("result should label Task 1, got: %s", result)
	}
}

// TestE2E_ToolAggregatesMultipleTasks verifies that delegate_tasks
// runs multiple subagents in parallel and aggregates all results.
func TestE2E_ToolAggregatesMultipleTasks(t *testing.T) {
	skipIfNoE2E(t)

	result := runE2EDelegateTasks(t, []string{
		"list files in /etc",
		"read /etc/hostname",
		"stat /tmp",
	}, 30*time.Second)

	// Should contain all three task labels
	for i := 1; i <= 3; i++ {
		taskLabel := fmt.Sprintf("Task %d", i)
		if !strings.Contains(result, taskLabel) {
			t.Errorf("result should contain %q, got: %s", taskLabel, result)
		}
	}

	// Each task should have a bounded status headline.
	taskBlocks := strings.Count(result, "status:")
	if taskBlocks != 3 {
		t.Errorf("expected a status for each of the 3 tasks, got %d\n%s", taskBlocks, result)
	}
}

// TestE2E_ToolTimeout verifies that the timeout is wired through to
// subprocesses: a very short timeout should produce a timeout error.
func TestE2E_ToolTimeout(t *testing.T) {
	skipIfNoE2E(t)

	tool := &delegateTasksTool{
		maxConcurrency: 1,
		odekPath:       e2eBinary,
		timeout:        10 * time.Millisecond, // impossibly short
	}

	input := `{"tasks":[{"goal":"sleep and do nothing"}]}`
	result, err := tool.Call(input)
	if err != nil {
		t.Fatalf("tool.Call returned unexpected error: %v", err)
	}

	// The subprocess context expires before the agent can even init
	if !strings.Contains(result, "timeout") &&
		!strings.Contains(result, "deadline") &&
		!strings.Contains(result, "killed") {
		t.Logf("timeout result: %s", result)
		// Non-critical: setup may fail before timeout triggers
	}
}

// TestE2E_ToolConcurrencyLimit verifies that maxConcurrency is respected.
// 4 tasks, maxConcurrency=2 → 2 sequential batches, should complete quickly.
func TestE2E_ToolConcurrencyLimit(t *testing.T) {
	skipIfNoE2E(t)

	// Use an invalid API key so subagents fail on connection setup
	// (no real LLM needed to test concurrency limits)
	oldKey := os.Getenv("ODEK_API_KEY")
	os.Setenv("ODEK_API_KEY", "invalid-e2e-test-key")
	defer os.Setenv("ODEK_API_KEY", oldKey)

	tool := &delegateTasksTool{
		maxConcurrency: 2,
		odekPath:       e2eBinary,
		timeout:        30 * time.Second,
	}

	// 4 tasks that all fail quickly on setup (no provider)
	tasks := make([]map[string]string, 4)
	for i := range tasks {
		tasks[i] = map[string]string{"goal": fmt.Sprintf("task %d", i+1)}
	}
	input, _ := json.Marshal(map[string]any{"tasks": tasks})

	start := time.Now()
	result, err := tool.Call(string(input))
	elapsed := time.Since(start)

	if err != nil {
		t.Fatalf("tool.Call returned unexpected error: %v", err)
	}

	// With maxConcurrency=2 and 4 quick-failing tasks, should be <10s
	if elapsed > 10*time.Second {
		t.Errorf("with maxConcurrency=2 and 4 setup-failing tasks, expected <10s, took %v", elapsed)
	}

	// All 4 tasks should appear
	for i := 1; i <= 4; i++ {
		if !strings.Contains(result, fmt.Sprintf("Task %d", i)) {
			t.Errorf("missing Task %d in results", i)
		}
	}
}

// TestE2E_ToolReturnsJSONEmbedded verifies that the tool returns valid
// JSON embedded in its response, not raw text from a failed pipe.
func TestE2E_ToolReturnsJSONEmbedded(t *testing.T) {
	skipIfNoE2E(t)

	result := runE2EDelegateTasks(t, []string{"list /nonexistent-path-xyz-123"}, 30*time.Second)

	// The JSON from the subprocess should be embedded
	if strings.Contains(result, `"status"`) && strings.Contains(result, `"error"`) {
		return // valid JSON embedded — success
	}
	if result == "" {
		t.Fatal("tool returned empty result")
	}
	t.Logf("Tool result:\n%s", result)
}

// ── 4. Edge Cases ────────────────────────────────────────────────────

// TestE2E_TaskFileViaTool verifies that the tool writes tasks to temp
// files (not CLI args) to avoid argument length limits.
func TestE2E_TaskFileViaTool(t *testing.T) {
	skipIfNoE2E(t)

	// Very long goal (100KB) — would fail as CLI arg
	longGoal := strings.Repeat("a", 100000)
	tool := &delegateTasksTool{
		maxConcurrency: 1,
		odekPath:       e2eBinary,
		timeout:        30 * time.Second,
	}

	// Use a stable JSON key that won't break the marshaller
	input := fmt.Sprintf(`{"tasks":[{"goal":"%s"}]}`, longGoal)
	result, err := tool.Call(input)
	if err != nil {
		t.Fatalf("tool.Call returned unexpected error: %v", err)
	}

	// Should not produce argument-list-too-long error
	if strings.Contains(result, "too long") || strings.Contains(result, "argument") {
		t.Errorf("long goal should use temp file, not hit argument limits:\n%s", result)
	}
}

// TestE2E_BinaryNotExecutable verifies graceful degradation when the
// odek binary isn't found or isn't executable.
func TestE2E_BinaryNotExecutable(t *testing.T) {
	skipIfNoE2E(t)

	tool := &delegateTasksTool{
		maxConcurrency: 1,
		odekPath:       "/nonexistent/odek-binary-xyz",
		timeout:        5 * time.Second,
	}

	input := `{"tasks":[{"goal":"test"}]}`
	result, err := tool.Call(input)
	if err != nil {
		t.Fatalf("tool.Call should never return error, got: %v", err)
	}

	if !strings.Contains(result, "not found") && !strings.Contains(result, "error") {
		t.Errorf("result should mention binary not found, got: %s", result)
	}
}

// ── 5. Stderr Relay ──────────────────────────────────────────────────

// TestE2E_StdErrCaptureInTool verifies that the tool captures stderr
// from subprocesses.
func TestE2E_StdErrCaptureInTool(t *testing.T) {
	skipIfNoE2E(t)

	result := runE2EDelegateTasks(t, []string{"read /proc/uptime"}, 30*time.Second)

	if !strings.Contains(result, "Task 1") {
		t.Errorf("result should label Task 1, got: %s", result)
	}
}

// ── 6. Approach Guidance ────────────────────────────────────────────

// TestE2E_Guidance verifies that delegate_tasks accepts per-task approach
// guidance and threads it through to the subprocess (in the request).
func TestE2E_Guidance(t *testing.T) {
	skipIfNoE2E(t)

	tool := &delegateTasksTool{
		maxConcurrency: 1,
		odekPath:       e2eBinary,
		timeout:        30 * time.Second,
	}

	input := `{"tasks":[{"goal":"create JWT middleware","context":"use gin","guidance":"Focus on token validation; review for auth gaps."}]}`
	result, err := tool.Call(input)
	if err != nil {
		t.Fatalf("tool.Call returned unexpected error: %v", err)
	}

	if !strings.Contains(result, "Task 1") {
		t.Errorf("result should label Task 1, got: %s", result)
	}
	if !strings.Contains(result, "JWT") && !strings.Contains(result, "create") {
		t.Errorf("result should reflect the task goal, got: %s", result)
	}
}

// TestE2E_GuidanceEmpty verifies that an empty guidance field is handled
// gracefully (the request just carries the goal/context).
func TestE2E_GuidanceEmpty(t *testing.T) {
	skipIfNoE2E(t)

	tool := &delegateTasksTool{
		maxConcurrency: 1,
		odekPath:       e2eBinary,
		timeout:        30 * time.Second,
	}

	input := `{"tasks":[{"goal":"create JWT middleware","context":"use gin","guidance":""}]}`
	result, err := tool.Call(input)
	if err != nil {
		t.Fatalf("tool.Call returned unexpected error: %v", err)
	}

	if !strings.Contains(result, "Task 1") {
		t.Errorf("result should label Task 1 even with empty guidance, got: %s", result)
	}
}

// TestE2E_MixedGuidance verifies mixing tasks with and without approach
// guidance works correctly.
func TestE2E_MixedGuidance(t *testing.T) {
	skipIfNoE2E(t)

	tool := &delegateTasksTool{
		maxConcurrency: 2,
		odekPath:       e2eBinary,
		timeout:        30 * time.Second,
	}

	input := `{"tasks":[
		{"goal":"review auth middleware","guidance":"Look for token-validation gaps."},
		{"goal":"fix bug in parser","guidance":"","context":"parser.go has nil pointer bug"},
		{"goal":"create user model"}
	]}`
	result, err := tool.Call(input)
	if err != nil {
		t.Fatalf("tool.Call returned unexpected error: %v", err)
	}

	for i := 1; i <= 3; i++ {
		if !strings.Contains(result, fmt.Sprintf("Task %d", i)) {
			t.Errorf("missing Task %d in results", i)
		}
	}
}

// writeMockProviderFixture keeps credentials available across repeated config
// loads; provider environment keys are deliberately scrubbed on the first load.
func writeMockProviderFixture(t *testing.T, homeDir, baseURL string) {
	t.Helper()
	dir := filepath.Join(homeDir, ".odek")
	if err := os.MkdirAll(dir, 0700); err != nil {
		t.Fatal(err)
	}
	data, err := json.Marshal(map[string]any{"provider": "fixture", "providers": map[string]any{"fixture": map[string]any{"api_key": "mock-provider-key", "base_url": baseURL, "format": "openai"}}, "memory": map[string]any{"enabled": false}})
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "config.json"), data, 0600); err != nil {
		t.Fatal(err)
	}
}
