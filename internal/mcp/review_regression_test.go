package mcp

import (
	"bytes"
	"context"
	"encoding/json"
	"strings"
	"testing"
)

func TestLegacyInitializedToolsCallWithMetaProtocolVersion(t *testing.T) {
	called := false
	tools := []NativeTool{{
		Name:        "ping",
		Description: "ping tool",
		Schema:      map[string]any{"type": "object"},
		CallFn: func(args string) (string, error) {
			called = true
			return "pong", nil
		},
	}}
	input := strings.Join([]string{
		`{"jsonrpc":"2.0","id":1,"method":"initialize","params":{"protocolVersion":"2025-06-18","capabilities":{},"clientInfo":{"name":"test","version":"1.0"}}}`,
		`{"jsonrpc":"2.0","id":2,"method":"tools/call","params":{"name":"ping","arguments":{},"_meta":{"io.modelcontextprotocol/protocolVersion":"2025-06-18"}}}`,
	}, "\n") + "\n"

	var out bytes.Buffer
	srv := NewServer("1.0.0", tools, strings.NewReader(input), &out)
	if err := srv.Run(context.Background()); err != nil {
		t.Fatalf("Run: %v", err)
	}
	if !called {
		t.Fatalf("expected legacy initialized tools/call with _meta.protocolVersion to succeed; output=%s", out.String())
	}
	lines := strings.Split(strings.TrimSpace(out.String()), "\n")
	if len(lines) < 2 {
		t.Fatalf("expected 2 responses, got %d: %s", len(lines), out.String())
	}
	var resp map[string]any
	if err := json.Unmarshal([]byte(lines[1]), &resp); err != nil {
		t.Fatalf("decode response: %v", err)
	}
	if resp["error"] != nil {
		t.Fatalf("unexpected JSON-RPC error: %v", resp["error"])
	}
}
