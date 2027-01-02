package main

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/BackendStack21/odek/internal/config"
	"github.com/BackendStack21/odek/internal/danger"
	"github.com/BackendStack21/odek/internal/llmclient"
)

type recordingDenyApprover struct {
	ops []danger.ToolOperation
}

func (a *recordingDenyApprover) PromptCommand(_ danger.RiskClass, _, _ string) error {
	return errors.New("denied")
}

func (a *recordingDenyApprover) PromptOperation(op danger.ToolOperation) error {
	a.ops = append(a.ops, op)
	return errors.New("denied")
}

func TestHTTPRequestAndBrowser_URLUserinfoEscalatesAndRedacts(t *testing.T) {
	const rawURL = "https://alice:supersecret@example.com/private"

	if !danger.URLHasUserinfo(rawURL) {
		t.Fatal("URLHasUserinfo returned false for credentialed URL")
	}
	if got := danger.RedactURLUserinfo(rawURL); strings.Contains(got, "supersecret") {
		t.Fatalf("RedactURLUserinfo leaked password: %q", got)
	}

	// http_request: network_egress allowed, network_upload prompted (and denied).
	approver := &recordingDenyApprover{}
	dc := danger.DangerousConfig{
		Classes: map[danger.RiskClass]danger.Action{
			danger.NetworkEgress: danger.Allow,
			danger.NetworkUpload: danger.Prompt,
		},
		Approver: approver,
	}
	ht := newHTTPRequestTool(dc)
	out, err := ht.Call(`{"url":"` + rawURL + `","method":"GET"}`)
	if err == nil && !strings.Contains(out, "denied") {
		t.Fatalf("http_request unexpectedly allowed credentialed URL: out=%s err=%v", out, err)
	}
	if strings.Contains(out, "supersecret") || (err != nil && strings.Contains(err.Error(), "supersecret")) {
		t.Fatalf("http_request output leaked password: out=%s err=%v", out, err)
	}
	foundUpload := false
	for _, op := range approver.ops {
		if strings.Contains(op.Resource, "supersecret") {
			t.Fatalf("http_request approval resource leaked password: %q", op.Resource)
		}
		if op.Risk == danger.NetworkUpload {
			foundUpload = true
		}
	}
	if !foundUpload {
		t.Fatalf("http_request with URL userinfo did not escalate to network_upload: ops=%+v", approver.ops)
	}

	// browser: network_egress allowed, network_upload prompted (and denied).
	bApprover := &recordingDenyApprover{}
	bdc := danger.DangerousConfig{
		Classes: map[danger.RiskClass]danger.Action{
			danger.NetworkEgress: danger.Allow,
			danger.NetworkUpload: danger.Prompt,
		},
		Approver: bApprover,
	}
	bt := newBrowserTool(bdc)
	bout, err := bt.Call(`{"action":"navigate","url":"` + rawURL + `"}`)
	if err == nil && !strings.Contains(bout, "denied") {
		t.Fatalf("browser unexpectedly allowed credentialed URL: out=%s err=%v", bout, err)
	}
	if strings.Contains(bout, "supersecret") || (err != nil && strings.Contains(err.Error(), "supersecret")) {
		t.Fatalf("browser output leaked password: out=%s err=%v", bout, err)
	}
	if len(bApprover.ops) != 1 || bApprover.ops[0].Risk != danger.NetworkUpload {
		t.Fatalf("browser navigate with URL userinfo ops = %+v, want single NetworkUpload", bApprover.ops)
	}
	if strings.Contains(bApprover.ops[0].Resource, "supersecret") {
		t.Fatalf("browser approval resource leaked password: %q", bApprover.ops[0].Resource)
	}
}

func TestOdekExportsDirIsProtected(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	exportPath := filepath.Join(home, ".odek", "exports", "session.md")
	if got := danger.ClassifyPath(exportPath); got != danger.SystemWrite {
		t.Fatalf("ClassifyPath(%q) = %s, want system_write", exportPath, got)
	}
}

func TestSearchFiles_HonorsCanceledContextAndCapsOversizedFile(t *testing.T) {
	dir := t.TempDir()
	small := filepath.Join(dir, "small.txt")
	if err := os.WriteFile(small, []byte("needle here\n"), 0600); err != nil {
		t.Fatal(err)
	}
	huge := filepath.Join(dir, "huge.txt")
	f, err := os.Create(huge)
	if err != nil {
		t.Fatal(err)
	}
	if err := f.Truncate(maxFileReadBytes + 4096); err != nil {
		f.Close()
		t.Fatal(err)
	}
	f.Close()

	dc := danger.DangerousConfig{
		Classes: map[danger.RiskClass]danger.Action{
			danger.LocalWrite:  danger.Allow,
			danger.SystemWrite: danger.Allow,
		},
	}
	t.Chdir(dir)
	st := &searchFilesTool{dangerousConfig: dc}

	// Canceled context returns immediately with no matches.
	canceled, cancel := context.WithCancel(context.Background())
	cancel()
	st.SetContext(canceled)
	out, err := st.Call(`{"path":"` + dir + `","pattern":"needle"}`)
	if err != nil {
		t.Fatal(err)
	}
	var res searchFilesResult
	if err := json.Unmarshal([]byte(out), &res); err != nil {
		t.Fatal(err)
	}
	if len(res.Matches) != 0 {
		t.Fatalf("canceled search_files returned %d matches, want 0", len(res.Matches))
	}

	// Normal context skips huge.txt cleanly and matches small.txt.
	st.SetContext(context.Background())
	out, err = st.Call(`{"path":"` + dir + `","pattern":"needle"}`)
	if err != nil {
		t.Fatal(err)
	}
	res = searchFilesResult{}
	if err := json.Unmarshal([]byte(out), &res); err != nil {
		t.Fatal(err)
	}
	if len(res.Matches) != 1 {
		t.Fatalf("expected 1 match from small.txt, got %d", len(res.Matches))
	}
	foundHugeSkip := false
	for _, s := range res.Skipped {
		if strings.Contains(s, "huge.txt") && strings.Contains(s, "scan cap") {
			foundHugeSkip = true
		}
	}
	if !foundHugeSkip {
		t.Fatalf("expected huge.txt in skipped list, got %v", res.Skipped)
	}
}

type fakeTranscribeBackend struct {
	gotLen int
}

func (f *fakeTranscribeBackend) TranscribeAudio(_ context.Context, _ string, data []byte, _ string) (*llmclient.TranscribeResult, error) {
	f.gotLen = len(data)
	return &llmclient.TranscribeResult{Text: "hello world", Model: "whisper-1"}, nil
}

func (f *fakeTranscribeBackend) SpeakAudio(_ context.Context, _ string) (*llmclient.SpeakResult, error) {
	return nil, nil
}

func TestTranscribeProvider_HonorsMaxAudioMBOverLocal10MiBCap(t *testing.T) {
	dir := t.TempDir()
	audioPath := filepath.Join(dir, "clip.mp3")
	f, err := os.Create(audioPath)
	if err != nil {
		t.Fatal(err)
	}
	// 11 MiB: exceeds local maxFileReadBytes (10 MiB), well under stt.max_audio_mb (25 MiB).
	const size = 11 << 20
	if err := f.Truncate(size); err != nil {
		f.Close()
		t.Fatal(err)
	}
	f.Close()

	dc := danger.DangerousConfig{
		Classes: map[danger.RiskClass]danger.Action{
			danger.LocalWrite:    danger.Allow,
			danger.NetworkEgress: danger.Allow,
		},
	}
	t.Chdir(dir)
	tt := newTranscribeTool(dc, config.TranscriptionConfig{})
	backend := &fakeTranscribeBackend{}
	tt.SetSpeechBackend(config.STTConfig{Provider: "openai", MaxAudioMB: 25}, backend)

	out, err := tt.Call(`{"path":"` + audioPath + `"}`)
	if err != nil {
		t.Fatal(err)
	}
	var res transcribeResult
	if err := json.Unmarshal([]byte(out), &res); err != nil {
		t.Fatal(err)
	}
	if res.Error != "" {
		t.Fatalf("provider transcribe rejected 11 MiB file: %s", res.Error)
	}
	if backend.gotLen != size {
		t.Fatalf("provider received %d bytes, want %d", backend.gotLen, size)
	}
}
