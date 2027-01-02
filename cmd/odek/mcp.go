package main

import (
	"context"
	"fmt"
	"os"

	"github.com/BackendStack21/odek"
	"github.com/BackendStack21/odek/internal/config"
	"github.com/BackendStack21/odek/internal/danger"
	"github.com/BackendStack21/odek/internal/mcp"
)

// ── MCP Command ────────────────────────────────────────────────────────

// mcpCmd starts odek as an MCP server over stdio.
// This allows MCP clients (Claude Code, Cursor, etc.) to use odek's tools.
//
// Usage:
//
//	odek mcp [--sandbox]
//
// The server reads JSON-RPC 2.0 requests from stdin and writes responses
// to stdout. Stderr is used for logging. The server exposes all odek
// built-in tools except delegate_tasks and memory via the tools/list and
// tools/call MCP methods (web_search only when a SearXNG backend is
// configured); the standard tools.enabled/disabled filter applies.
func mcpCmd(args []string) error {
	// Parse CLI flags
	cliFlags := config.CLIFlags{}
	for i := 0; i < len(args); i++ {
		switch args[i] {
		case "--sandbox":
			cliFlags.Sandbox = boolPtr(true)
		case "--help", "-h":
			fmt.Println(`Usage: odek mcp [flags]

Start odek as an MCP server over stdio.

odek exposes its built-in tools (file access, shell, search, patch, browser,
perf tools, planning — all except delegate_tasks and memory) via the Model
Context Protocol. Connect any MCP client (Claude Code, Cursor, etc.) to use
odek's tools.

Flags:
  --sandbox    Run shell commands inside Docker sandbox
  --help, -h   Show this help`)
			return nil
		default:
			return fmt.Errorf("unknown flag %q for mcp", args[i])
		}
	}

	// Load config
	resolved := config.LoadConfig(cliFlags)
	if err := approveProjectSandbox(resolved, os.Stdin, os.Stdout); err != nil {
		return err
	}

	// Start agent loop (mcp)
	sbCfg := sandboxConfigFromResolved(resolved)

	// Build skills manager (for skill tools)
	sm := newSkillManagerFromResolved(resolved)

	// Build tools
	toolSet := builtinTools(resolved.Dangerous, sm, nil, resolved.MaxConcurrency, resolved.APIKey, toolConfigFromResolved(resolved), nil)

	// MCP server tools — connect and discover before sandbox
	var mcpCleanup func()
	if len(resolved.MCPServers) > 0 {
		cl, err := loadMCPTools(resolved, &toolSet)
		if err != nil {
			return fmt.Errorf("mcp: %w", err)
		}
		mcpCleanup = cl
		defer mcpCleanup()
	}

	// Apply tool filtering based on configuration (after MCP tools are loaded
	// so disabled/enabled lists can reference MCP tool names too).
	toolSet = filterBuiltinTools(toolSet, resolved.Tools, nil)

	// Sandbox setup (must happen after tools are created)
	var sandboxCleanup func() error
	if resolved.Sandbox {
		var mcpContainerName string
		mcpContainerName, cleanup, err := setupSandbox(toolSet, sbCfg)
		if err != nil {
			return fmt.Errorf("setup sandbox: %w", err)
		}
		_ = mcpContainerName
		sandboxCleanup = cleanup
		defer sandboxCleanup()
	}

	// Convert to MCP NativeTool slice. External MCP tools do not run inside
	// the agent loop here, so gate them with the same danger.Unknown policy
	// that the loop enforces during agent turns.
	var callers []mcp.ToolCaller
	for _, t := range toolSet {
		if tp, ok := t.(interface{ ThirdPartyCatalogue() bool }); ok && tp.ThirdPartyCatalogue() {
			callers = append(callers, &mcpDangerGateCaller{tool: t, dc: resolved.Dangerous})
			continue
		}
		callers = append(callers, t)
	}
	nativeTools := mcp.BuildNativeTools(callers)

	// Create and run the MCP server
	version := getVersion()
	server := mcp.NewServer(version, nativeTools, os.Stdin, os.Stdout)
	return server.Run(context.Background())
}

// mcpDangerGateCaller enforces DangerousConfig (risk class Unknown) on
// external MCP tools proxied through `odek mcp` when no agent loop is active.
type mcpDangerGateCaller struct {
	tool odek.Tool
	dc   danger.DangerousConfig
}

func (g *mcpDangerGateCaller) Name() string        { return g.tool.Name() }
func (g *mcpDangerGateCaller) Description() string { return g.tool.Description() }
func (g *mcpDangerGateCaller) Schema() any         { return g.tool.Schema() }
func (g *mcpDangerGateCaller) Call(args string) (string, error) {
	if err := g.dc.CheckOperation(danger.ToolOperation{
		Name:     g.tool.Name(),
		Resource: args,
		Risk:     danger.Unknown,
	}, nil); err != nil {
		return "", err
	}
	return g.tool.Call(args)
}
