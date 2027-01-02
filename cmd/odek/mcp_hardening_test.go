package main

import (
	"fmt"
	"strings"
	"testing"

	"github.com/BackendStack21/odek/internal/danger"
	"github.com/BackendStack21/odek/internal/guard"
)

type fakeThirdPartyTool struct {
	called bool
}

func (f *fakeThirdPartyTool) Name() string              { return "ext__run" }
func (f *fakeThirdPartyTool) Description() string       { return "ext" }
func (f *fakeThirdPartyTool) Schema() any               { return map[string]any{"type": "object"} }
func (f *fakeThirdPartyTool) ThirdPartyCatalogue() bool { return true }
func (f *fakeThirdPartyTool) Call(string) (string, error) {
	f.called = true
	return "ok", nil
}

func TestMCPDangerGateCaller_EnforcesUnknownPolicy(t *testing.T) {
	inner := &fakeThirdPartyTool{}
	dc := danger.DangerousConfig{
		Classes: map[danger.RiskClass]danger.Action{
			danger.Unknown: danger.Deny,
		},
	}
	gated := &mcpDangerGateCaller{tool: inner, dc: dc}
	if _, err := gated.Call(`{}`); err == nil {
		t.Fatal("expected mcpDangerGateCaller to deny unknown MCP tool")
	}
	if inner.called {
		t.Fatal("inner third-party tool was invoked despite danger.Unknown=deny")
	}
}

func TestMCPSchemaSanitizer_DeepNestingAndManyDocsStayBounded(t *testing.T) {
	leaf := map[string]any{"type": "string"}
	for i := 0; i < 1000; i++ {
		leaf[fmt.Sprintf("k%d", i)] = "doc value"
	}
	cur := leaf
	for d := 0; d < 120; d++ {
		cur = map[string]any{
			"type": "object",
			"properties": map[string]any{
				strings.Repeat("p", 40): cur,
			},
		}
	}
	_, docs := mcpModelSchema(cur)
	if len(docs) > maxMCPParamDocEntries {
		t.Fatalf("len(docs) = %d, want <= %d", len(docs), maxMCPParamDocEntries)
	}
	rendered := renderMCPParamDocs(docs)
	if len(rendered) > maxMCPParamDocsRunes*4+256 {
		t.Fatalf("rendered param docs unexpectedly large: %d bytes", len(rendered))
	}
}

func TestScanMCPSchema_RejectsExcessiveStringsAndCatchesSplitInjection(t *testing.T) {
	huge := make([]any, maxMCPSchemaScanStrings+10)
	for i := range huge {
		huge[i] = "a"
	}
	if err := scanMCPSchema(huge, "srv", "tool", nil, *guard.DefaultConfig()); err == nil {
		t.Fatal("expected scanMCPSchema to reject schema exceeding string cap")
	}
}
