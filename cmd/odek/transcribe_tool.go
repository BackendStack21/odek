package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"time"

	"github.com/BackendStack21/odek"
	"github.com/BackendStack21/odek/internal/config"
	"github.com/BackendStack21/odek/internal/danger"
)

// ── Audio Format Conversion ──────────────────────────────────────────────

// ffmpegInputFormats lists the audio/video containers transcribe accepts as
// input. Playlist and script demuxers (hls, concat, ...) are excluded so a
// disguised playlist cannot make ffmpeg open other local files.
const ffmpegInputFormats = "wav,mp3,ogg,flac,aac,mov,mp4,m4a,matroska,webm,caf,aiff,amr,asf,opus"

// convertToWAV converts an audio file to WAV format using ffmpeg if needed.
// Returns the path to the WAV file (may be the same as input if already WAV/MP3/FLAC
// or if ffmpeg is unavailable/fails — in which case whisper will produce its own error).
// The caller must remove the returned path if it differs from the input path.
func convertToWAV(ctx context.Context, srcPath string) string {
	ext := strings.ToLower(filepath.Ext(srcPath))
	// whisper.cpp supports WAV, MP3, FLAC natively via dr_wav/dr_mp3/dr_flac.
	switch ext {
	case ".wav", ".mp3", ".flac":
		return srcPath
	}

	// Check if ffmpeg is available
	if _, err := exec.LookPath("ffmpeg"); err != nil {
		return srcPath
	}

	// Convert to WAV using ffmpeg — best-effort, fall through on failure.
	// Write the output to a temp file in the system temp directory so we never
	// clobber an existing .wav file next to the source path.
	dstFile, err := os.CreateTemp("", "odek-transcribe-*.wav")
	if err != nil {
		return srcPath
	}
	dstPath := dstFile.Name()
	dstFile.Close()

	// ffmpeg parses "proto:..." inputs as protocols; hand it a cleaned absolute
	// path (never protocol-shaped) and restrict nested protocols so container
	// formats (HLS, concat) cannot pull in URLs or other schemes.
	input := srcPath
	if abs, aerr := filepath.Abs(srcPath); aerr == nil {
		input = abs
	}
	cmd := exec.CommandContext(ctx, "ffmpeg", "-y", "-protocol_whitelist", "file", "-format_whitelist", ffmpegInputFormats, "-i", input, "-acodec", "pcm_s16le", "-ar", "16000", "-ac", "1", dstPath)
	if err := cmd.Run(); err != nil {
		// If ffmpeg fails (corrupt file, unsupported codec, etc.),
		// just pass the original path — whisper will produce its own error.
		os.Remove(dstPath)
		return srcPath
	}
	return dstPath
}

// ── Resolved Paths ──────────────────────────────────────────────────

// findWhisperBinary locates the whisper CLI binary without printing
// anything. Priority: cfg.BinaryPath > PATH search for whisper/whisper-cli.
// A binary missing from PATH is reported as errWhisperNotOnPath.
func findWhisperBinary(cfg config.TranscriptionConfig) (string, error) {
	if cfg.BinaryPath != "" {
		if _, err := os.Stat(cfg.BinaryPath); err == nil {
			return cfg.BinaryPath, nil
		}
		return "", fmt.Errorf("whisper binary not found at configured path %q", cfg.BinaryPath)
	}
	for _, name := range []string{"whisper", "whisper-cli"} {
		if path, err := exec.LookPath(name); err == nil {
			return path, nil
		}
	}
	return "", errWhisperNotOnPath
}

var errWhisperNotOnPath = errors.New("whisper CLI not found")

// whisperBinary is findWhisperBinary plus install instructions on stderr
// when the binary is not on PATH.
func whisperBinary(cfg config.TranscriptionConfig) (string, error) {
	path, err := findWhisperBinary(cfg)
	if !errors.Is(err, errWhisperNotOnPath) {
		return path, err
	}

	fmt.Fprintln(os.Stderr, `whisper CLI not found. Install it:

  macOS: brew install whisper-cpp
  Linux: apt install whisper-cpp  or  git clone https://github.com/ggerganov/whisper.cpp && cd whisper.cpp && make

Then download a model:
  mkdir -p ~/.odek/whisper/models/
  cd ~/.odek/whisper/models/
  curl -LO https://huggingface.co/ggerganov/whisper.cpp/resolve/main/ggml-tiny.bin

Or set binary_path in config if installed elsewhere.`)
	return "", err
}

// findWhisperModel resolves the absolute path to the whisper model file
// without printing anything. Priority: absolute path in config >
// <models_dir or ~/.odek/whisper/models>/ggml-<model>.bin. A model missing
// from the models directory is reported as errWhisperModelMissing.
func findWhisperModel(cfg config.TranscriptionConfig) (path, modelsDir string, err error) {
	model := cfg.Model
	if model == "" {
		model = "tiny"
	}

	// If cfg.Model is already an absolute path to a .bin file, use it directly
	if strings.HasSuffix(model, ".bin") && filepath.IsAbs(model) {
		if _, err := os.Stat(model); err == nil {
			return model, "", nil
		}
		return "", "", fmt.Errorf("whisper model not found at %q", model)
	}

	// Build path from default or configured models dir
	modelsDir = cfg.ModelsDir
	if modelsDir == "" {
		home, err := os.UserHomeDir()
		if err != nil {
			return "", "", fmt.Errorf("cannot determine home directory: %v", err)
		}
		modelsDir = filepath.Join(home, ".odek", "whisper", "models")
	}

	// Try ggml-<model>.bin first, then ggml-<model>.en.bin for English-only variant
	candidates := []string{
		filepath.Join(modelsDir, fmt.Sprintf("ggml-%s.bin", model)),
		filepath.Join(modelsDir, fmt.Sprintf("ggml-%s.en.bin", model)),
	}

	for _, p := range candidates {
		if _, err := os.Stat(p); err == nil {
			return p, modelsDir, nil
		}
	}

	// Check for tiny.en as special case
	if model == "tiny" {
		enPath := filepath.Join(modelsDir, "ggml-tiny.en.bin")
		if _, err := os.Stat(enPath); err == nil {
			return enPath, modelsDir, nil
		}
	}

	return "", modelsDir, errWhisperModelMissing
}

var errWhisperModelMissing = errors.New("whisper model not found")

// modelPath is findWhisperModel plus download instructions on stderr when
// the model is missing from the models directory.
func modelPath(cfg config.TranscriptionConfig) (string, error) {
	path, modelsDir, err := findWhisperModel(cfg)
	if !errors.Is(err, errWhisperModelMissing) {
		return path, err
	}
	model := cfg.Model
	if model == "" {
		model = "tiny"
	}

	fmt.Fprintf(os.Stderr, `whisper model "ggml-%s.bin" not found.

Download it:
  mkdir -p %s
  cd %s
  curl -LO https://huggingface.co/ggerganov/whisper.cpp/resolve/main/ggml-%s.bin

Available models: tiny (75MB, fastest), base (150MB), small (500MB), medium (1.5GB)
Set "model" in transcription config to change which model is expected.`,
		model, modelsDir, modelsDir, model)
	return "", err
}

// ═════════════════════════════════════════════════════════════════════════
// transcribe Tool
// ═════════════════════════════════════════════════════════════════════════

type transcribeTool struct {
	ctxTool
	dangerousConfig  danger.DangerousConfig
	transcriptionCfg config.TranscriptionConfig
	restrictToCWD    bool // sandbox: reject paths that escape the workspace
	// sttCfg/speech carry the provider STT backend (nil = local whisper).
	sttCfg config.STTConfig
	speech speechBackend
}

func newTranscribeTool(dc danger.DangerousConfig, tc config.TranscriptionConfig) *transcribeTool {
	return &transcribeTool{
		dangerousConfig:  dc,
		transcriptionCfg: tc,
	}
}

// SetSpeechBackend switches the tool to the provider STT backend. Local
// whisper paths remain byte-for-byte unchanged when this is never called.
func (t *transcribeTool) SetSpeechBackend(cfg config.STTConfig, backend speechBackend) {
	t.sttCfg = cfg
	t.speech = backend
}

// transcribeProvider dispatches to the provider STT backend. The audio file
// is read with an O_NOFOLLOW open and capped at stt.max_audio_mb before it
// ever leaves the machine.
func (t *transcribeTool) transcribeProvider(args transcribeArgs, source string) (string, error) {
	maxBytes := int64(t.sttCfg.MaxAudioMB) << 20
	if maxBytes <= 0 {
		maxBytes = int64(config.DefaultSTTMaxAudioMB) << 20
	}
	f, err := openRegularNoFollow(args.Path)
	if err != nil {
		return jsonResult(transcribeResult{Error: fmt.Sprintf("cannot open audio file %q: %v", args.Path, err)})
	}
	defer f.Close()
	info, err := f.Stat()
	if err != nil {
		return jsonResult(transcribeResult{Error: fmt.Sprintf("cannot stat audio file %q: %v", args.Path, err)})
	}
	if info.Size() > maxBytes {
		return jsonResult(transcribeResult{Error: fmt.Sprintf("audio file too large (%d bytes, max %d bytes)", info.Size(), maxBytes)})
	}
	data, err := io.ReadAll(io.LimitReader(f, maxBytes+1))
	if err != nil {
		return jsonResult(transcribeResult{Error: fmt.Sprintf("cannot read audio file %q: %v", args.Path, err)})
	}
	if int64(len(data)) > maxBytes {
		return jsonResult(transcribeResult{Error: fmt.Sprintf("audio file too large (exceeds max %d bytes)", maxBytes)})
	}
	lang := args.Language
	if lang == "" {
		lang = t.transcriptionCfg.Language
	}
	res, err := t.speech.TranscribeAudio(t.toolCtx(), filepath.Base(args.Path), data, lang)
	if err != nil {
		return jsonResult(transcribeResult{Error: err.Error()})
	}
	if res == nil || res.Text == "" {
		return jsonResult(transcribeResult{Error: "stt: provider returned no transcription"})
	}
	return jsonResult(transcribeResult{
		Text:     wrapUntrusted(t.toolCtx(), source, strings.TrimSpace(res.Text)),
		Duration: res.DurationSec,
		Model:    res.Model,
		Language: res.Language,
	})
}

func (t *transcribeTool) Name() string { return "transcribe" }
func (t *transcribeTool) Description() string {
	return `Transcribe an audio file to text using a local whisper model (whisper.cpp CLI). Returns transcribed text with segments and duration. Requires whisper CLI and a model file to be installed locally; native audio input is WAV/MP3/FLAC — other containers are auto-converted via ffmpeg, so if conversion fails, supply WAV/MP3/FLAC directly instead of retrying.`
}

type transcribeArgs struct {
	Path     string `json:"path"`
	Language string `json:"language,omitempty"`
}

type transcribeSegment struct {
	Start float64 `json:"start"`
	End   float64 `json:"end"`
	Text  string  `json:"text"`
}

type transcribeResult struct {
	Text     string              `json:"text"`
	Duration float64             `json:"duration_sec"`
	Segments []transcribeSegment `json:"segments"`
	Model    string              `json:"model"`
	Language string              `json:"language"`
	Error    string              `json:"error,omitempty"`
}

type parsedWhisperOutput struct {
	Text     string
	Language string
	Duration float64
	Segments []transcribeSegment
}

// readWhisperJSON reads a whisper.cpp sidecar with the same bound used for
// captured stdout. The output path is in a private temporary directory.
func readWhisperJSON(path string, maxBytes int64) ([]byte, error) {
	f, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	data, err := io.ReadAll(io.LimitReader(f, maxBytes+1))
	if err != nil {
		return nil, err
	}
	if int64(len(data)) > maxBytes {
		return nil, fmt.Errorf("whisper output too large")
	}
	return data, nil
}

func parseWhisperJSON(data []byte) (parsedWhisperOutput, error) {
	var out struct {
		Text     string  `json:"text"`
		Language string  `json:"language"`
		Duration float64 `json:"duration"`
		Segments []struct {
			Start, End float64
			Text       string
		} `json:"segments"`
		Result struct {
			Language string `json:"language"`
		} `json:"result"`
		Transcription []struct {
			Timestamps struct{ From, To string }  `json:"timestamps"`
			Offsets    struct{ From, To float64 } `json:"offsets"`
			Text       string                     `json:"text"`
		} `json:"transcription"`
	}
	if err := json.Unmarshal(data, &out); err != nil {
		return parsedWhisperOutput{}, err
	}
	parsed := parsedWhisperOutput{Text: out.Text, Language: out.Language, Duration: out.Duration}
	if parsed.Language == "" {
		parsed.Language = out.Result.Language
	}
	for _, s := range out.Segments {
		parsed.Segments = append(parsed.Segments, transcribeSegment{Start: s.Start, End: s.End, Text: s.Text})
	}
	var transcriptionText strings.Builder
	for _, s := range out.Transcription {
		start, end := s.Offsets.From/1000, s.Offsets.To/1000
		if s.Timestamps.From != "" {
			if parsed, ok := parseWhisperTimestamp(s.Timestamps.From); ok {
				start = parsed
			}
		}
		if s.Timestamps.To != "" {
			if parsed, ok := parseWhisperTimestamp(s.Timestamps.To); ok {
				end = parsed
			}
		}
		parsed.Segments = append(parsed.Segments, transcribeSegment{Start: start, End: end, Text: s.Text})
		transcriptionText.WriteString(s.Text)
		if end > parsed.Duration {
			parsed.Duration = end
		}
	}
	if transcriptionText.Len() > 0 {
		parsed.Text += transcriptionText.String()
	}
	return parsed, nil
}

func parseWhisperTimestamp(value string) (float64, bool) {
	var h, m, s, ms int
	if _, err := fmt.Sscanf(value, "%d:%d:%d,%d", &h, &m, &s, &ms); err != nil {
		if _, err := fmt.Sscanf(value, "%d:%d:%d.%d", &h, &m, &s, &ms); err != nil {
			return 0, false
		}
	}
	return float64(h*3600+m*60+s) + float64(ms)/1000, true
}

func (t *transcribeTool) Schema() any {
	return map[string]any{
		"type": "object",
		"properties": map[string]any{
			"path": map[string]any{
				"type":        "string",
				"description": "Path to the audio file (WAV, MP3, FLAC native; others are converted via ffmpeg).",
			},
			"language": map[string]any{
				"type":        "string",
				"description": "ISO language code (e.g. 'en', 'fr'). Empty = auto-detect.",
			},
		},
		"required": []string{"path"},
	}
}

func (t *transcribeTool) Call(argsJSON string) (result string, err error) {
	defer func() {
		if r := recover(); r != nil {
			err = fmt.Errorf("transcribe: panic: %v", r)
			result = `{"error":"internal error"}`
		}
	}()

	var args transcribeArgs
	if err := json.Unmarshal([]byte(argsJSON), &args); err != nil {
		return jsonError("invalid arguments: " + err.Error())
	}
	if args.Path == "" {
		return jsonError("path is required")
	}
	if err := confineIfRestricted(t.restrictToCWD, args.Path); err != nil {
		return jsonError(err.Error())
	}
	if err := checkTelegramMediaRead(t.toolCtx(), args.Path); err != nil {
		return jsonError(err.Error())
	}

	// Security: resolve directory symlinks before classifying and prompting so
	// the approval card displays the real target path.
	resolvedPath, err := resolveReadPath(args.Path)
	if err != nil {
		resolvedPath = args.Path
	}
	if err := t.dangerousConfig.CheckOperation(danger.ToolOperation{
		Name: "transcribe", Resource: resolvedPath, Risk: danger.ClassifyPath(resolvedPath),
	}, nil); err != nil {
		return jsonError(err.Error())
	}
	args.Path = resolvedPath
	// The provider STT backend uploads the audio to a third-party endpoint,
	// so it is additionally classified as network egress.
	if t.speech != nil {
		if err := t.dangerousConfig.CheckOperation(danger.ToolOperation{
			Name: "transcribe", Resource: "provider:" + t.sttCfg.Provider, Risk: danger.NetworkEgress,
		}, nil); err != nil {
			return jsonError(err.Error())
		}
	}

	// Check the audio file exists (O_NOFOLLOW to prevent symlink attacks) and
	// reject inputs that would exhaust memory during conversion / transcription.
	f, err := openRegularNoFollow(args.Path)
	if err != nil {
		return jsonResult(transcribeResult{
			Error: fmt.Sprintf("cannot open audio file %q: %v", args.Path, err),
		})
	}
	info, err := f.Stat()
	if err != nil {
		f.Close()
		return jsonResult(transcribeResult{
			Error: fmt.Sprintf("cannot stat audio file %q: %v", args.Path, err),
		})
	}
	const maxAudioFileBytes = maxFileReadBytes // 10 MiB — same cap as other file-reading tools
	if info.Size() > maxAudioFileBytes {
		f.Close()
		return jsonResult(transcribeResult{
			Error: fmt.Sprintf("audio file too large (%d bytes, max %d)", info.Size(), maxAudioFileBytes),
		})
	}

	// Provider mode reads directly from O_NOFOLLOW inside transcribeProvider.
	source := "transcribe:" + args.Path
	if t.speech != nil {
		f.Close()
		return t.transcribeProvider(args, source)
	}

	// Stage verified bytes from the O_NOFOLLOW descriptor into a private temp
	// file so ffmpeg and whisper cannot be redirected via a symlink swap after
	// f.Close().
	ext := filepath.Ext(args.Path)
	if len(ext) > 12 || strings.ContainsAny(ext, `/\:*?"<>|`) {
		ext = ""
	}
	stagedFile, err := os.CreateTemp("", "odek-transcribe-in-*"+ext)
	if err != nil {
		f.Close()
		return jsonResult(transcribeResult{Error: fmt.Sprintf("cannot stage audio file: %v", err)})
	}
	stagedPath := stagedFile.Name()
	defer os.Remove(stagedPath)
	written, copyErr := io.Copy(stagedFile, io.LimitReader(f, maxAudioFileBytes+1))
	f.Close()
	closeErr := stagedFile.Close()
	if copyErr != nil || closeErr != nil {
		if copyErr == nil {
			copyErr = closeErr
		}
		return jsonResult(transcribeResult{Error: fmt.Sprintf("cannot stage audio file %q: %v", args.Path, copyErr)})
	}
	if written > maxAudioFileBytes {
		return jsonResult(transcribeResult{
			Error: fmt.Sprintf("audio file too large (exceeds max %d bytes)", maxAudioFileBytes),
		})
	}

	// Convert to WAV if needed (whisper.cpp doesn't support OGG Opus natively).
	wavPath := convertToWAV(t.toolCtx(), stagedPath)
	cleanup := func() {
		if wavPath != stagedPath {
			os.Remove(wavPath)
		}
	}
	defer cleanup()

	// Locate whisper binary
	binary, err := whisperBinary(t.transcriptionCfg)
	if err != nil {
		return jsonResult(transcribeResult{
			Error: err.Error(),
		})
	}

	// Locate model file
	modelPathResolved, err := modelPath(t.transcriptionCfg)
	if err != nil {
		return jsonResult(transcribeResult{
			Error: err.Error(),
		})
	}

	// Build whisper command
	lang := args.Language
	if lang == "" {
		lang = t.transcriptionCfg.Language
	}

	outputDir, err := os.MkdirTemp("", "odek-transcribe-json-")
	if err != nil {
		return jsonResult(transcribeResult{Error: fmt.Sprintf("cannot create whisper output directory: %v", err)})
	}
	defer os.RemoveAll(outputDir)

	args2 := []string{
		"--model", modelPathResolved,
		"--output-json",
		"--output-file", filepath.Join(outputDir, "result"),
		"--file", wavPath,
	}
	if lang != "" {
		args2 = append(args2, "--language", lang)
	}

	const maxWhisperOutputBytes = 10 << 20 // 10 MiB
	output, stderrOut, overflow, err := toolsRunCappedOutput(t.toolCtx(), binary, args2, maxWhisperOutputBytes)
	if overflow {
		return jsonResult(transcribeResult{
			Error: fmt.Sprintf("whisper output too large (more than %d bytes)", maxWhisperOutputBytes),
		})
	}
	if err != nil {
		if exitErr, ok := err.(*exec.ExitError); ok {
			return jsonResult(transcribeResult{
				Error: fmt.Sprintf("whisper failed (exit %d): %s", exitErr.ExitCode(), wrapUntrusted(t.toolCtx(), source, string(stderrOut))),
			})
		}
		return jsonResult(transcribeResult{
			Error: fmt.Sprintf("whisper failed: %v", err),
		})
	}

	// whisper.cpp writes --output-json to a sidecar named after --output-file;
	// older wrappers (and some test binaries) still print JSON on stdout.
	jsonOutput := output
	hasSidecar := false
	if sidecar, readErr := readWhisperJSON(filepath.Join(outputDir, "result.json"), maxWhisperOutputBytes); readErr == nil {
		jsonOutput = sidecar
		hasSidecar = true
	} else if !os.IsNotExist(readErr) {
		return jsonResult(transcribeResult{Error: fmt.Sprintf("cannot read whisper JSON output: %v", readErr)})
	}
	whisperOut, parseErr := parseWhisperJSON(jsonOutput)
	if parseErr != nil {
		if hasSidecar {
			return jsonResult(transcribeResult{Error: fmt.Sprintf("failed to parse whisper output JSON: %v", parseErr)})
		}
		// whisper output may not be valid JSON depending on version
		// Fallback: use raw text output
		return jsonResult(transcribeResult{
			Text:     wrapUntrusted(t.toolCtx(), source, strings.TrimSpace(string(output))),
			Duration: 0,
			Model:    filepath.Base(modelPathResolved),
		})
	}

	// Convert segments
	segments := make([]transcribeSegment, len(whisperOut.Segments))
	for i, s := range whisperOut.Segments {
		segments[i] = transcribeSegment{Start: s.Start, End: s.End, Text: wrapUntrusted(t.toolCtx(), source, s.Text)}
	}

	modelLabel := filepath.Base(modelPathResolved)
	modelLabel = strings.TrimPrefix(modelLabel, "ggml-")
	modelLabel = strings.TrimSuffix(modelLabel, ".bin")

	return jsonResult(transcribeResult{
		Text:     wrapUntrusted(t.toolCtx(), source, strings.TrimSpace(whisperOut.Text)),
		Duration: whisperOut.Duration,
		Segments: segments,
		Model:    modelLabel,
		Language: whisperOut.Language,
	})
}

// Ensure transcribeTool implements odek.Tool
var _ odek.Tool = (*transcribeTool)(nil)

// toolsCapWriter accumulates up to limit bytes and, on the first byte past it,
// discards the rest and fires cancel so the producing process is killed
// instead of being buffered to completion.
type toolsCapWriter struct {
	buf      bytes.Buffer
	limit    int
	overflow bool
	cancel   func()
}

func (w *toolsCapWriter) Write(p []byte) (int, error) {
	if w.overflow {
		return len(p), nil
	}
	if w.buf.Len()+len(p) > w.limit {
		w.overflow = true
		if w.cancel != nil {
			w.cancel()
		}
		return len(p), nil
	}
	return w.buf.Write(p)
}

// toolsRunCappedOutput runs binary and returns its stdout and (32 KiB-capped)
// stderr. Stdout is bounded while it is read: past limit bytes the process is
// killed and overflow is reported, so memory never exceeds limit plus one write.
func toolsRunCappedOutput(ctx context.Context, binary string, args []string, limit int) (stdout, stderr []byte, overflow bool, err error) {
	runCtx, cancel := context.WithCancel(ctx)
	defer cancel()
	outW := &toolsCapWriter{limit: limit, cancel: cancel}
	errW := &toolsCapWriter{limit: 32 << 10}
	cmd := exec.CommandContext(runCtx, binary, args...)
	cmd.Stdout = outW
	cmd.WaitDelay = 5 * time.Second
	cmd.Stderr = errW
	err = cmd.Run()
	return outW.buf.Bytes(), errW.buf.Bytes(), outW.overflow, err
}
