// Package mcp implements a Model Context Protocol server over stdio.
//
// This is a thin adapter over github.com/BackendStack21/go-mcp/v2, which provides
// the core MCP protocol implementation. This package converts odek's tool
// interface to go-mcp's Tool type and manages transport.
//
// Architecture:
//
//	MCP Client (Claude Code)       odek mcp (this package → go-mcp)
//	┌─────────────────────┐        ┌─────────────────────────────────┐
//	│  tools/list ─────────────►  │  go-mcp dispatches to handlers  │
//	│                     │        │                                 │
//	│  tools/call ─────────────►  │  go-mcp calls Tool.Handler      │
//	│                     │        │                                 │
//	│  ◄────── result ────│        │                                 │
//	└─────────────────────┘        └─────────────────────────────────┘
//	       stdin/stdout                   stdin/stdout
//
// Security: uses the same DangerousConfig + Approver system as CLI mode.
// In MCP mode there's no TTY — the NonInteractiveAction fallback applies.
package mcp

import (
	"bufio"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"sync/atomic"
	"unicode/utf8"

	"github.com/BackendStack21/go-mcp/v2/gomcp"
)

// ── Tool Adapter ───────────────────────────────────────────────────────

// NativeTool wraps a odek Tool interface for MCP exposure.
type NativeTool struct {
	Name        string
	Description string
	Schema      any
	CallFn      func(args string) (string, error)
	// CallContextFn is preferred when set so request cancellation reaches
	// context-aware odek tools. CallFn remains for context-free callers.
	CallContextFn func(ctx context.Context, args string) (string, error)
}

// ── Server ─────────────────────────────────────────────────────────────

// Server implements the MCP protocol over stdio transport.
// It reads JSON-RPC requests from stdin and writes responses to stdout.
// Internally delegates to gomcp.Server.
type Server struct {
	version string
	tools   []NativeTool
	gmcp    *gomcp.Server
	reader  io.Reader
	writer  io.Writer
}

type protocolState struct {
	legacyInitialized atomic.Bool
	toolCallAllowed   atomic.Bool
}

// NewServer creates an MCP server that reads from the given reader
// and writes responses to the given writer. For stdio transport, pass
// os.Stdin and os.Stdout. Tests can pass pipes or buffers.
func NewServer(version string, tools []NativeTool, reader io.Reader, writer io.Writer) *Server {
	gmcpSrv := gomcp.NewServer("odek", version)
	protocol := &protocolState{}

	for _, t := range tools {
		// Capture loop variable
		tool := t
		gmcpSrv.AddTool(gomcp.Tool{
			Name:        tool.Name,
			Description: tool.Description,
			InputSchema: tool.Schema,
			Handler: func(ctx context.Context, args map[string]any) (string, error) {
				if !protocol.toolCallAllowed.Load() {
					return "", fmt.Errorf("protocol negotiation required before tools/call")
				}
				argsJSON, err := json.Marshal(args)
				if err != nil {
					return "", fmt.Errorf("marshal args: %w", err)
				}
				return callNativeTool(ctx, tool, string(argsJSON))
			},
		})
	}

	return &Server{
		version: version,
		tools:   tools,
		gmcp:    gmcpSrv,
		reader:  newProtocolReader(reader, protocol),
		writer:  writer,
	}
}

type protocolReader struct {
	reader     *bufio.Reader
	closer     io.Closer
	state      *protocolState
	pending    []byte
	pendingErr error
	line       []byte
	overflow   bool
}

func newProtocolReader(reader io.Reader, state *protocolState) io.Reader {
	var closer io.Closer
	if c, ok := reader.(io.Closer); ok {
		closer = c
	}
	return &protocolReader{reader: bufio.NewReader(reader), closer: closer, state: state}
}

func (r *protocolReader) Close() error {
	if r.closer == nil {
		return nil
	}
	return r.closer.Close()
}

func (r *protocolReader) Read(p []byte) (int, error) {
	if len(p) == 0 {
		return 0, nil
	}
	if len(r.pending) == 0 {
		fragment, err := r.reader.ReadSlice('\n')
		r.pending = append(r.pending[:0], fragment...)
		if !r.overflow {
			if len(r.line)+len(fragment) <= int(gomcp.DefaultMaxRequestBytes) {
				r.line = append(r.line, fragment...)
			} else {
				r.line = r.line[:0]
				r.overflow = true
			}
		}
		complete := len(fragment) > 0 && fragment[len(fragment)-1] == '\n'
		if err == io.EOF && len(fragment) > 0 {
			complete = true
		}
		if complete {
			if r.overflow {
				r.state.toolCallAllowed.Store(false)
			} else {
				r.state.observe(r.line)
			}
			r.line = r.line[:0]
			r.overflow = false
		}
		if err == bufio.ErrBufferFull {
			err = nil
		}
		r.pendingErr = err
		if len(r.pending) == 0 {
			return 0, err
		}
	}
	n := copy(p, r.pending)
	r.pending = r.pending[n:]
	if len(r.pending) == 0 {
		err := r.pendingErr
		r.pendingErr = nil
		return n, err
	}
	return n, nil
}

// observe reads one inbound line ahead of go-mcp and decides whether it may
// run a tool. It must read the line exactly as go-mcp does (UTF-8 only, keys
// matched by case, last duplicate wins): otherwise a handshake that go-mcp
// refuses could still unlock tools/call.
func (s *protocolState) observe(line []byte) {
	s.toolCallAllowed.Store(false)
	if !utf8.Valid(line) {
		return
	}
	req, reqOK := decodeObject(line)
	params, paramsOK := decodeObject(req["params"])
	meta, metaOK := decodeObject(params["_meta"])
	if !reqOK || !paramsOK || !metaOK || decodeString(req["jsonrpc"]) != "2.0" {
		return
	}
	rawVersion, declared := meta["io.modelcontextprotocol/protocolVersion"]
	version := decodeString(rawVersion)

	switch decodeString(req["method"]) {
	case "initialize":
		// 2026-07-28 has no handshake, so go-mcp refuses initialize there.
		legacy := !declared ||
			version != gomcp.ProtocolVersion20260728 && supportedProtocolVersion(version)
		if legacy && validRequestID(req["id"]) {
			s.legacyInitialized.Store(true)
		}
	case "tools/call":
		if !declared {
			s.toolCallAllowed.Store(s.legacyInitialized.Load())
			return
		}
		if version != gomcp.ProtocolVersion20260728 {
			// go-mcp v2 accepts a supported legacy protocolVersion in _meta on
			// an already-initialized legacy session.
			s.toolCallAllowed.Store(supportedProtocolVersion(version) && s.legacyInitialized.Load())
			return
		}
		var capabilities map[string]json.RawMessage
		capabilitiesOK := json.Unmarshal(meta["io.modelcontextprotocol/clientCapabilities"], &capabilities) == nil &&
			capabilities != nil
		s.toolCallAllowed.Store(capabilitiesOK)
	}
}

// decodeObject decodes a JSON object without folding key case, which decoding
// into a struct would do. A missing or null value is an empty object, and so
// is [], which some clients send for an empty map.
func decodeObject(raw json.RawMessage) (map[string]json.RawMessage, bool) {
	if len(raw) == 0 {
		return nil, true
	}
	if raw[0] == '[' {
		var list []json.RawMessage
		return nil, json.Unmarshal(raw, &list) == nil && len(list) == 0
	}
	var obj map[string]json.RawMessage
	err := json.Unmarshal(raw, &obj)
	return obj, err == nil
}

// decodeString returns "" for anything but a JSON string.
func decodeString(raw json.RawMessage) string {
	var v string
	if json.Unmarshal(raw, &v) != nil {
		return ""
	}
	return v
}

// maxRequestIDBytes is go-mcp's limit; it refuses requests with a longer id.
const maxRequestIDBytes = 1024

func validRequestID(raw json.RawMessage) bool {
	if len(raw) == 0 || len(raw) > maxRequestIDBytes {
		return false
	}
	var id any
	if err := json.Unmarshal(raw, &id); err != nil {
		return false
	}
	switch id.(type) {
	case string, float64:
		return true
	default:
		return false
	}
}

func supportedProtocolVersion(version string) bool {
	for _, supported := range gomcp.SupportedProtocolVersions {
		if version == supported {
			return true
		}
	}
	return false
}

func callNativeTool(ctx context.Context, tool NativeTool, args string) (result string, err error) {
	defer func() {
		if recover() != nil {
			// Do not let the dependency's outer recovery log a potentially
			// secret-bearing panic value to stderr.
			result = ""
			err = fmt.Errorf("tool handler panicked")
		}
	}()
	if tool.CallContextFn != nil {
		return tool.CallContextFn(ctx, args)
	}
	if tool.CallFn == nil {
		return "", fmt.Errorf("tool has no handler")
	}
	return tool.CallFn(args)
}

// Run reads requests from stdin and processes them until EOF.
func (s *Server) Run(ctx context.Context) error {
	// Log startup to stderr (stdin/stdout are for MCP protocol)
	fmt.Fprintf(os.Stderr, "odek mcp ⚡  MCP server starting (v%s)\n", s.version)
	fmt.Fprint(os.Stderr, "  Tools: ")
	for i, t := range s.tools {
		if i > 0 {
			fmt.Fprint(os.Stderr, ", ")
		}
		fmt.Fprint(os.Stderr, t.Name)
	}
	fmt.Fprintln(os.Stderr)

	if ctx == nil {
		ctx = context.Background()
	}
	stop := make(chan struct{})
	watcherDone := make(chan struct{})
	if closer, ok := s.reader.(io.Closer); ok {
		go func() {
			defer close(watcherDone)
			select {
			case <-ctx.Done():
				_ = closer.Close()
			case <-stop:
			}
		}()
	} else {
		close(watcherDone)
	}
	err := s.gmcp.RunWithIOContext(ctx, s.reader, s.writer)
	close(stop)
	<-watcherDone
	if ctxErr := ctx.Err(); ctxErr != nil {
		return ctxErr
	}
	return err
}

// ── ToolCaller Interface ───────────────────────────────────────────────

// ToolCaller is the interface a tool must implement to be exposed via MCP.
type ToolCaller interface {
	Name() string
	Description() string
	Schema() any
	Call(args string) (string, error)
}

// BuildNativeTools wraps a slice of odek.Tool-compatible values as
// MCP NativeTool entries for the server. Skips tools that don't make
// sense in MCP context (delegate_tasks, memory).
func BuildNativeTools(callers []ToolCaller) []NativeTool {
	var tools []NativeTool
	for _, t := range callers {
		// Skip tools not useful in MCP context
		if t.Name() == "delegate_tasks" || t.Name() == "memory" {
			continue
		}
		tool := t
		native := NativeTool{
			Name:        t.Name(),
			Description: t.Description(),
			Schema:      t.Schema(),
			CallFn:      t.Call,
		}
		if contextTool, ok := t.(interface{ SetContext(context.Context) }); ok {
			native.CallContextFn = func(ctx context.Context, args string) (string, error) {
				contextTool.SetContext(ctx)
				return tool.Call(args)
			}
		}
		tools = append(tools, native)
	}
	return tools
}
