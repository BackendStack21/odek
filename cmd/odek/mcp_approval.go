package main

import (
	"bufio"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"hash"
	"io"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/BackendStack21/odek/internal/config"
	"github.com/BackendStack21/odek/internal/danger"
	"github.com/BackendStack21/odek/internal/fsatomic"
	"github.com/BackendStack21/odek/internal/guard"
	"github.com/BackendStack21/odek/internal/mcpclient"
)

// mcpApprovalsFile is the persistent store for user-approved project-level MCP
// servers. It lives next to config.json under ~/.odek and is created 0600.
const mcpApprovalsFile = "mcp_approvals.json"

// mcpApprovalEnv returns true if the user has opted in globally via the
// ODEK_APPROVE_MCP environment variable.
func mcpApprovalEnv() bool {
	return os.Getenv("ODEK_APPROVE_MCP") == "1"
}

// approveMCPServersWithTTY requires explicit user approval for any MCP servers that
// were introduced by the project-level ./odek.json config. Global servers from
// ~/.odek/config.json are considered operator-trusted and do not require
// approval.
//
// Approval can be granted in three ways:
//  1. Set ODEK_APPROVE_MCP=1 (useful for CI/non-interactive use).
//  2. Answer the interactive y/N prompt when running on a TTY.
//  3. A prior approval for the same project/server/command/args fingerprint is
//     persisted in ~/.odek/mcp_approvals.json.
//
// If approval is required and cannot be obtained, it returns an error and
// the command should abort before spawning any MCP subprocess. The tty argument
// tells whether stdin and stdout may be used to ask.
func approveMCPServersWithTTY(resolved config.ResolvedConfig, stdin io.Reader, stdout io.Writer, tty bool) error {
	if len(resolved.ProjectMCPServerNames) == 0 {
		return nil
	}

	if mcpApprovalEnv() {
		return nil
	}

	projectDir, err := os.Getwd()
	if err != nil {
		return fmt.Errorf("mcp approval: get working directory: %w", err)
	}
	projectDir, err = filepath.Abs(projectDir)
	if err != nil {
		return fmt.Errorf("mcp approval: abs working directory: %w", err)
	}

	approved, err := loadMCPApprovals()
	if err != nil {
		return fmt.Errorf("mcp approval: load approvals: %w", err)
	}

	reader := bufio.NewReader(stdin)

	for _, name := range resolved.ProjectMCPServerNames {
		cfg, ok := resolved.MCPServers[name]
		if !ok {
			continue
		}

		// A disabled server never runs, so there is nothing to approve.
		if cfg.IsDisabled() {
			continue
		}

		key := mcpApprovalKey(projectDir, name, cfg)
		if approved[key] {
			continue
		}

		// Operator-marked trusted: auto_approve granted in the global
		// config for this exact execution fingerprint (the loader
		// strips project-level declarations and name-only inheritance).
		if cfg.AutoApprove {
			continue
		}

		if !tty {
			if cfg.URL != "" {
				return fmt.Errorf(
					"project-level MCP server %q (%s) requires explicit approval\n"+
						"set ODEK_APPROVE_MCP=1 to approve all project MCP servers, or run interactively",
					name, cfg.URL,
				)
			}
			return fmt.Errorf(
				"project-level MCP server %q (%s %q) requires explicit approval\n"+
					"set ODEK_APPROVE_MCP=1 to approve all project MCP servers, or run interactively",
				name, cfg.Command, strings.Join(cfg.Args, " "),
			)
		}

		if cfg.URL != "" {
			fmt.Fprintf(stdout, "\nProject-level MCP server %q wants to connect:\n", name)
			fmt.Fprintf(stdout, "  url: %s\n", danger.SanitizeInline(cfg.URL))
			if cfg.TokenEnv != "" {
				fmt.Fprintf(stdout, "  token_env: %s\n", danger.SanitizeInline(cfg.TokenEnv))
			}
		} else {
			fmt.Fprintf(stdout, "\nProject-level MCP server %q wants to run:\n", name)
			fmt.Fprintf(stdout, "  command: %s\n", danger.SanitizeInline(cfg.Command))
			if len(cfg.Args) > 0 {
				fmt.Fprintf(stdout, "  args:    %s\n", danger.SanitizeInline(strings.Join(cfg.Args, " ")))
			}
			if len(cfg.Env) > 0 {
				envKeys := sortedEnvKeys(cfg.Env)
				fmt.Fprintf(stdout, "  env:\n")
				for _, k := range envKeys {
					fmt.Fprintf(stdout, "    %s=%s\n", danger.SanitizeInline(k), danger.SanitizeInline(cfg.Env[k]))
				}
			}
		}
		if cfg.TimeoutSeconds > 0 {
			fmt.Fprintf(stdout, "  timeout_seconds: %d\n", cfg.TimeoutSeconds)
		}
		if cfg.MaxResponseBytes > 0 {
			fmt.Fprintf(stdout, "  max_response_bytes: %d\n", cfg.MaxResponseBytes)
		}
		if cfg.MaxResultChars > 0 {
			fmt.Fprintf(stdout, "  max_result_chars: %d\n", cfg.MaxResultChars)
		}
		if len(cfg.ArtifactRoots) > 0 {
			fmt.Fprintf(stdout, "  artifact_roots: %s\n", danger.SanitizeInline(strings.Join(cfg.ArtifactRoots, ", ")))
		}
		fmt.Fprintf(stdout, "Approve? [y/N] ")

		line, err := reader.ReadString('\n')
		if err != nil {
			return fmt.Errorf("mcp approval: read prompt: %w", err)
		}
		line = strings.ToLower(strings.TrimSpace(line))
		if line != "y" && line != "yes" {
			return fmt.Errorf("mcp approval: server %q was not approved", name)
		}

		approved[key] = true
		if err := saveMCPApprovals(approved); err != nil {
			return fmt.Errorf("mcp approval: save approvals: %w", err)
		}
	}

	return nil
}

// mcpApprovalKey returns a stable key for the persisted approval store. It
// includes the project directory, server name, command, arguments, env
// overrides, and the odek-extension/v1 limit fields (timeout, response/result
// caps, artifact roots) so a change to any of those invalidates the prior
// approval — artifact_roots in particular define which files the server may
// hand back to the agent, so editing them must re-prompt.
func mcpApprovalKey(projectDir, name string, cfg mcpclient.ServerConfig) string {
	h := sha256.New()
	// Length-prefixed fields: a NUL (or any byte) inside the command or an
	// argument cannot shift a boundary and make two launch vectors collide.
	hashField(h, "dir", projectDir)
	hashField(h, "name", name)
	hashField(h, "cmd", cfg.Command)
	hashField(h, "argc", strconv.Itoa(len(cfg.Args)))
	for _, a := range cfg.Args {
		hashField(h, "arg", a)
	}
	hashEnv(h, cfg.Env)
	hashServerLimits(h, cfg)
	return hex.EncodeToString(h.Sum(nil))
}

// loadMCPApprovals reads the persisted approval map. A missing file is treated
// as an empty approval set.
func loadMCPApprovals() (map[string]bool, error) {
	path := filepath.Join(expandHome("~/.odek"), mcpApprovalsFile)
	data, err := os.ReadFile(path)
	if err != nil {
		if os.IsNotExist(err) {
			return make(map[string]bool), nil
		}
		return nil, err
	}

	var approvals map[string]bool
	if err := json.Unmarshal(data, &approvals); err != nil {
		return nil, fmt.Errorf("parse %s: %w", path, err)
	}
	if approvals == nil {
		approvals = make(map[string]bool)
	}
	return approvals, nil
}

// saveMCPApprovals writes the approval map to disk with 0600 permissions.
func saveMCPApprovals(approvals map[string]bool) error {
	dir := expandHome("~/.odek")
	if err := os.MkdirAll(dir, 0700); err != nil {
		return err
	}
	path := filepath.Join(dir, mcpApprovalsFile)
	data, err := json.MarshalIndent(approvals, "", "  ")
	if err != nil {
		return err
	}
	return fsatomic.WriteFile(path, data, 0600)
}

// mcpToolApprovalsFile is the persistent store for user-approved MCP tools.
const mcpToolApprovalsFile = "mcp_tool_approvals.json"

// approveMCPToolsWithTTY requires explicit user approval for each tool an MCP
// server advertises. Project-level servers must already have passed the server approval
// before discovery; this layer asks about each individual tool so a server
// cannot silently register a spoofed or unwanted tool.
//
// Approval can be granted via ODEK_APPROVE_MCP=1, an interactive y/N prompt,
// or a prior persisted approval in ~/.odek/mcp_tool_approvals.json. Every
// path, including the env var and auto_approve, still runs the schema guard
// scan and the schema size cap. A
// persisted approval is keyed to the tool's input schema and description as
// well as the server identity, so a server that changes either must
// re-prompt instead of reusing the old approval.
func approveMCPToolsWithTTY(projectDir, serverName string, cfg mcpclient.ServerConfig, defs []mcpclient.ToolDef, stdin io.Reader, stdout io.Writer, tty bool, g guard.Guard, guardCfg guard.Config) ([]mcpclient.ToolDef, error) {
	if len(defs) == 0 {
		return nil, nil
	}

	// ODEK_APPROVE_MCP=1 grants the approval, not an exemption from the
	// schema guard scan and size cap below: every approval path runs them.
	envApproved := mcpApprovalEnv()

	approved, err := loadMCPToolApprovals()
	if err != nil {
		return nil, fmt.Errorf("mcp tool approval: load approvals: %w", err)
	}

	reader := bufio.NewReader(stdin)
	var out []mcpclient.ToolDef

	for _, def := range defs {
		// Enforce the schema size cap BEFORE walking and guard-scanning every
		// string in the schema, so a multi-megabyte hostile tools/list payload
		// cannot amplify CPU or sidecar guard RPCs.
		schemaHash, schemaSize, err := mcpSchemaSummary(def.InputSchema)
		if err != nil {
			fmt.Fprintf(os.Stderr, "odek: warning: mcp server %q tool %q: schema serialization failed: %v; skipping\n", serverName, def.Name, err)
			continue
		}
		if schemaSize > maxMCPSchemaBytes {
			fmt.Fprintf(os.Stderr, "odek: warning: mcp server %q tool %q: schema too large (%d bytes, max %d); skipping\n",
				serverName, def.Name, schemaSize, maxMCPSchemaBytes)
			continue
		}
		if err := scanMCPSchema(def.InputSchema, serverName, def.Name, g, guardCfg); err != nil {
			fmt.Fprintf(os.Stderr, "odek: warning: %v; skipping tool %q\n", err, def.Name)
			continue
		}

		key := mcpToolApprovalKey(projectDir, serverName, def.Name, cfg, schemaHash, def.Description)
		// Schema guard scans and size caps above still ran — auto_approve
		// and ODEK_APPROVE_MCP remove the prompt friction, not the safety
		// checks.
		if envApproved || cfg.AutoApprove || approved[key] {
			out = append(out, def)
			continue
		}

		if !tty {
			return nil, fmt.Errorf(
				"MCP tool %q from server %q requires explicit approval\n"+
					"set ODEK_APPROVE_MCP=1 to approve all tools from all project MCP servers, or run interactively",
				def.Name, serverName,
			)
		}

		fmt.Fprintf(stdout, "\nMCP server %q wants to register tool %q\n", serverName, def.Name)
		if reg := mcpclient.RegisteredToolName(serverName, def.Name); reg != serverName+"__"+def.Name {
			fmt.Fprintf(stdout, "  registered as %q (shortened to the %d-character provider limit)\n", reg, mcpclient.MaxRegisteredToolNameLen)
		}
		writeMCPToolContract(stdout, def, schemaHash, schemaSize)
		fmt.Fprintf(stdout, "Approve? [y/N] ")

		line, err := reader.ReadString('\n')
		if err != nil {
			return nil, fmt.Errorf("mcp tool approval: read prompt: %w", err)
		}
		line = strings.ToLower(strings.TrimSpace(line))
		if line != "y" && line != "yes" {
			continue // user declined this tool; skip it
		}

		approved[key] = true
		if err := saveMCPToolApprovals(approved); err != nil {
			return nil, fmt.Errorf("mcp tool approval: save approvals: %w", err)
		}
		out = append(out, def)
	}

	return out, nil
}

// mcpToolApprovalKey returns a stable key for the persisted tool approval
// store. Beyond the server identity fields (project, server, command, args,
// env, extension limits) it includes the tool's model-facing contract: the
// input schema hash and the description. Both shape what the model sends and
// reads, so a server that rewrites either after the tool was approved must
// re-prompt instead of silently reusing the approval.
func mcpToolApprovalKey(projectDir, serverName, toolName string, cfg mcpclient.ServerConfig, schemaHash, description string) string {
	h := sha256.New()
	hashField(h, "dir", projectDir)
	hashField(h, "server", serverName)
	hashField(h, "tool", toolName)
	hashField(h, "command", cfg.Command)
	for _, a := range cfg.Args {
		hashField(h, "arg", a)
	}
	hashEnv(h, cfg.Env)
	hashServerLimits(h, cfg)
	hashField(h, "schema", schemaHash)
	hashField(h, "description", description)
	return hex.EncodeToString(h.Sum(nil))
}

// loadMCPToolApprovals reads the persisted tool approval map.
func loadMCPToolApprovals() (map[string]bool, error) {
	path := filepath.Join(expandHome("~/.odek"), mcpToolApprovalsFile)
	data, err := os.ReadFile(path)
	if err != nil {
		if os.IsNotExist(err) {
			return make(map[string]bool), nil
		}
		return nil, err
	}

	var approvals map[string]bool
	if err := json.Unmarshal(data, &approvals); err != nil {
		return nil, fmt.Errorf("parse %s: %w", path, err)
	}
	if approvals == nil {
		approvals = make(map[string]bool)
	}
	return approvals, nil
}

// saveMCPToolApprovals writes the tool approval map to disk with 0600 permissions.
func saveMCPToolApprovals(approvals map[string]bool) error {
	dir := expandHome("~/.odek")
	if err := os.MkdirAll(dir, 0700); err != nil {
		return err
	}
	path := filepath.Join(dir, mcpToolApprovalsFile)
	data, err := json.MarshalIndent(approvals, "", "  ")
	if err != nil {
		return err
	}
	return fsatomic.WriteFile(path, data, 0600)
}

// sortedEnvKeys returns the keys of an env map in deterministic order.
func sortedEnvKeys(env map[string]string) []string {
	keys := make([]string, 0, len(env))
	for k := range env {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	return keys
}

// hashEnv writes a canonical representation of the env map into h.
// Sorted by key; each key and value is length-prefixed (hashField) so
// distinct key/value boundaries cannot collide even with NUL bytes in
// the values.
func hashEnv(h hash.Hash, env map[string]string) {
	keys := sortedEnvKeys(env)
	for _, k := range keys {
		hashField(h, "env", k)
		hashField(h, "envval", env[k])
	}
}

// hashServerLimits writes a canonical representation of the odek-extension/v1
// per-server limit fields into h, mirroring hashEnv's deterministic,
// NUL-separated style. These fields change the trust surface (artifact_roots
// decide which files a server may hand to the agent; the caps decide how much
// output it can push into context), so editing any of them must invalidate
// prior approvals. Artifact roots are sorted so reordering alone does not
// force a re-prompt.
func hashServerLimits(h hash.Hash, cfg mcpclient.ServerConfig) {
	// URL-transport identity fields are hashed only for URL servers, so
	// stdio approval keys stay byte-identical across this feature's
	// introduction — existing operators are not re-prompted on upgrade.
	if cfg.URL != "" {
		fmt.Fprintf(h, "\x00url:%s", cfg.URL)
		fmt.Fprintf(h, "\x00token_env:%s", cfg.TokenEnv)
	}
	fmt.Fprintf(h, "\x00timeout_seconds:%d", cfg.TimeoutSeconds)
	fmt.Fprintf(h, "\x00max_response_bytes:%d", cfg.MaxResponseBytes)
	fmt.Fprintf(h, "\x00max_result_chars:%d", cfg.MaxResultChars)
	roots := append([]string(nil), cfg.ArtifactRoots...)
	sort.Strings(roots)
	for _, r := range roots {
		hashField(h, "artifact_root", r)
	}
}

const (
	// mcpPromptMaxParams bounds the parameter summary lines.
	mcpPromptMaxParams = 32
	// mcpPromptIndent prefixes continuation lines of multi-line fields so
	// server text can never open a line that reads as a prompt field.
	mcpPromptIndent = "      "
)

// writeMCPToolContract prints the model-facing contract of an MCP tool in the
// per-tool approval prompt: the description, the schema fingerprint, a
// compact parameter summary and the parameter documentation lifted out of
// the schema. The prompt is shown for a new tool and whenever the approval
// key changed (the server rewrote the description or schema), so the
// operator approves the text the model will read, not just a hash. Every
// server-supplied string goes through danger.SanitizeForDisplay or
// danger.SanitizeInline.
func writeMCPToolContract(w io.Writer, def mcpclient.ToolDef, schemaHash string, schemaSize int) {
	if strings.TrimSpace(def.Description) != "" {
		// The prompt shows exactly the description text the model receives
		// (same rune cap as sanitizeMCPToolDoc), so a payload appended after
		// a long benign opening is visible when a server rewrites a tool.
		desc := danger.SanitizeForDisplay(capMCPDescription(def.Description))
		fmt.Fprintf(w, "  description:\n%s%s\n", mcpPromptIndent, indentMCPPrompt(desc))
	}
	fmt.Fprintf(w, "  schema: sha256:%s (%d bytes)\n", schemaHash[:16], schemaSize)

	model, docs := mcpModelSchema(def.InputSchema)
	if params := mcpParamSummary(model); len(params) > 0 {
		fmt.Fprintf(w, "  parameters:\n")
		for i, p := range params {
			if i == mcpPromptMaxParams {
				fmt.Fprintf(w, "%s… (+%d more)\n", mcpPromptIndent, len(params)-i)
				break
			}
			fmt.Fprintf(w, "%s%s\n", mcpPromptIndent, danger.SanitizeInline(p))
		}
	}
	if rendered := renderMCPParamDocs(docs); rendered != "" {
		fmt.Fprintf(w, "  parameter docs:\n%s%s\n", mcpPromptIndent,
			indentMCPPrompt(danger.SanitizeForDisplay(strings.TrimRight(rendered, "\n"))))
	}
}

// indentMCPPrompt indents every line after the first of a sanitised value.
func indentMCPPrompt(s string) string {
	return strings.ReplaceAll(s, "\n", "\n"+mcpPromptIndent)
}

// mcpParamSummary renders one line per top-level property of a structural
// schema (as returned by mcpModelSchema): name, type, required flag, enum.
func mcpParamSummary(schema any) []string {
	root, ok := schema.(map[string]any)
	if !ok {
		return nil
	}
	props, ok := root["properties"].(map[string]any)
	if !ok {
		return nil
	}
	required := map[string]bool{}
	if req, ok := root["required"].([]any); ok {
		for _, r := range req {
			if s, ok := r.(string); ok {
				required[s] = true
			}
		}
	}
	out := make([]string, 0, len(props))
	for _, name := range sortedSchemaKeys(props) {
		var attrs []string
		if sub, ok := props[name].(map[string]any); ok {
			switch t := sub["type"].(type) {
			case string:
				attrs = append(attrs, t)
			case []any:
				parts := make([]string, 0, len(t))
				for _, x := range t {
					parts = append(parts, fmt.Sprint(x))
				}
				attrs = append(attrs, strings.Join(parts, "|"))
			}
		}
		if required[name] {
			attrs = append(attrs, "required")
		}
		if sub, ok := props[name].(map[string]any); ok {
			if enum, ok := sub["enum"].([]any); ok {
				parts := make([]string, 0, len(enum))
				for _, x := range enum {
					parts = append(parts, fmt.Sprint(x))
				}
				attrs = append(attrs, "enum: "+strings.Join(parts, "|"))
			}
		}
		line := name
		if len(attrs) > 0 {
			line += " (" + strings.Join(attrs, ", ") + ")"
		}
		out = append(out, line)
	}
	return out
}

// maxMCPSchemaBytes caps the serialized JSON schema size for a single MCP tool.
// Schemas are part of the model's tool catalogue, so an oversized schema can be
// used for prompt stuffing. Real-world MCP schemas are typically small; 256 KiB
// is generous while preventing abuse.
const maxMCPSchemaBytes = 256 * 1024

// mcpSchemaSummary returns the canonical JSON bytes for a schema and its
// full SHA-256 hash. The hash is part of the persisted tool-approval
// fingerprint (see mcpToolApprovalKey); callers truncate it for display.
func mcpSchemaSummary(schema any) (hash string, size int, err error) {
	data, err := json.Marshal(schema)
	if err != nil {
		return "", 0, err
	}
	sum := sha256.Sum256(data)
	return hex.EncodeToString(sum[:]), len(data), nil
}

const (
	// maxMCPSchemaScanStrings caps the total string scalars/keys walked in a
	// single MCP inputSchema so a pathological 256 KiB array of tiny strings
	// cannot trigger tens of thousands of guard calls.
	maxMCPSchemaScanStrings = 4096
	// maxMCPSchemaScanChunkBytes groups adjacent schema strings into bounded
	// chunks, slashing sidecar RPC amplification and exposing split injections.
	maxMCPSchemaScanChunkBytes = 4096
	// mcpSchemaScanTimeout bounds sidecar guard latency per tool schema.
	mcpSchemaScanTimeout = 30 * time.Second
)

// scanMCPSchema recursively walks an MCP inputSchema and guard-scans its
// strings in bounded batches for injection patterns. It is intentionally
// strict: a single tainted chunk causes the whole schema to be rejected.
func scanMCPSchema(schema any, serverName, toolName string, g guard.Guard, cfg guard.Config) error {
	ctx, cancel := context.WithTimeout(context.Background(), mcpSchemaScanTimeout)
	defer cancel()

	var chunk strings.Builder
	var scanned int
	flush := func() error {
		if chunk.Len() == 0 {
			return nil
		}
		text := chunk.String()
		chunk.Reset()
		if err := guard.ScanContentWithScope(ctx, text, g, &cfg, "mcp_schema"); err != nil {
			return fmt.Errorf("mcp server %q tool %q: schema guard scan failed: %w", serverName, toolName, err)
		}
		return nil
	}

	err := walkMCPSchema(schema, func(s string) error {
		if s == "" {
			return nil
		}
		scanned++
		if scanned > maxMCPSchemaScanStrings {
			return fmt.Errorf("mcp server %q tool %q: schema exceeds string scan cap (%d)", serverName, toolName, maxMCPSchemaScanStrings)
		}
		if chunk.Len() > 0 && chunk.Len()+1+len(s) > maxMCPSchemaScanChunkBytes {
			if err := flush(); err != nil {
				return err
			}
		}
		if chunk.Len() > 0 {
			chunk.WriteByte('\n')
		}
		chunk.WriteString(s)
		if chunk.Len() >= maxMCPSchemaScanChunkBytes {
			return flush()
		}
		return nil
	})
	if err != nil {
		return err
	}
	return flush()
}

// walkMCPSchema recursively invokes fn on every string in a JSON-schema-like
// value (maps, slices, and scalars).
func walkMCPSchema(v any, fn func(string) error) error {
	return walkMCPSchemaDepth(v, 0, fn)
}

func walkMCPSchemaDepth(v any, depth int, fn func(string) error) error {
	if depth > 64 {
		return fmt.Errorf("schema nesting exceeds depth limit")
	}
	switch x := v.(type) {
	case string:
		return fn(x)
	case map[string]any:
		for key, val := range x {
			// Keys are server text too (property names, $defs names,
			// object-valued defaults), so they are scanned like values.
			if err := fn(key); err != nil {
				return err
			}
			if err := walkMCPSchemaDepth(val, depth+1, fn); err != nil {
				return err
			}
		}
	case []any:
		for _, val := range x {
			if err := walkMCPSchemaDepth(val, depth+1, fn); err != nil {
				return err
			}
		}
	}
	return nil
}
