package main

import (
	"io"
	"os"
	"sync/atomic"

	"golang.org/x/term"

	"github.com/BackendStack21/odek"
)

// agentSurface adapts the engine shared by the interactive surfaces
// (newServeAgent, handlePrompt, headless runs) to the one that hosts it. The
// zero state, no surface installed, is the Web UI.
//
// It is process-wide like the background manager: every agent the process
// builds, headless runs included, talks to the same operator.
type agentSurface struct {
	// logSurface names the surface in operational logs.
	logSurface string
	// runtimeContext tells the model where its answers are shown.
	runtimeContext func(sandboxed bool) string
	// prompt asks the startup questions (project sandbox, MCP servers and
	// tools): a question is written to it, one line of answer is read back.
	// Several agents may ask at the same time, so each gets one of its own.
	prompt func() io.ReadWriter
}

var activeSurface atomic.Pointer[agentSurface]

// surfaceRuntimeContext is the runtime context of a new agent.
func surfaceRuntimeContext(sandboxed bool) string {
	if s := activeSurface.Load(); s != nil {
		return s.runtimeContext(sandboxed)
	}
	if sandboxed {
		return "You are running in a sandboxed web UI. " +
			"Your shell commands execute inside an isolated Docker container — " +
			"the hostname, filesystem paths, and processes you see are container-scoped, " +
			"not the host machine. " +
			"Responses are streamed to the browser via WebSocket in real-time. " +
			"Markdown (headings, lists, code blocks, bold, links) is fully rendered. " +
			"Keep responses concise and visual."
	}
	return odek.BuildRuntimeContext("web")
}

func surfaceLogName() string {
	if s := activeSurface.Load(); s != nil {
		return s.logSurface
	}
	return "serve"
}

// startupPrompt returns where startup approvals are asked, and whether there
// is somebody to answer them.
func startupPrompt() (in io.Reader, out io.Writer, interactive bool) {
	if s := activeSurface.Load(); s != nil {
		p := s.prompt()
		return p, p, true
	}
	return os.Stdin, os.Stdout, term.IsTerminal(int(os.Stdin.Fd()))
}
