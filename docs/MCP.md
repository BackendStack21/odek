# MCP

odek speaks Model Context Protocol in both directions, in one binary:

- **Server** — `odek mcp` exposes odek's built-in tools over stdio to Claude Code, Cursor, or any MCP client.
- **Client** — `mcp_servers` in config spawns external MCP servers and registers their tools on the agent as `<server>__<tool>`.

The [odek-extension/v1](EXTENSIONS.md) contract is optional on top of plain MCP: per-server limits, artifact refs, events, and budgets. A server that only implements MCP `2025-03-26` still works.

---

## Server (`odek mcp`)

```bash
odek mcp
```

JSON-RPC 2.0 on stdin/stdout. Logs go to stderr.

### Connect a client

**Claude Code** — user scope in `~/.claude.json`, or project scope in `.mcp.json` at the repo root (not `.claude/settings.json`):

```json
{
  "mcpServers": {
    "odek": {
      "command": "odek",
      "args": ["mcp"]
    }
  }
}
```

**Cursor** — the same `mcpServers` object in `~/.cursor/mcp.json` (all projects) or `.cursor/mcp.json` (this repo).

### Exposed tools

`odek mcp` exposes the built-in tool set through `tools/list` / `tools/call`, after `tools.enabled` / `tools.disabled`. Two tools are never served: `delegate_tasks` and `memory`. Surface-only tools (`clarify`, `send_message`, `bg_*`) are not on this path either.

| Always (default config) | Conditional |
|-------------------------|-------------|
| `shell`, `patch` | `web_search` — only when `web_search.base_url` is set |
| `read_file`, `write_file`, `search_files`, `glob`, `file_info` | `plan` — only when planning is enabled (on by default) |
| `browser`, `http_request` | |
| `diff`, `tree`, `head_tail`, `checksum`, `base64`, `json_query`, `math_eval` | |
| `session_search`, `transcribe`, `vision` | |
| `skill_load`, `skill_list`, `artifact_read`, `list_subagent_profiles` | |
| `config_view`, `list_tools` | |

`transcribe` and `vision` always register; a missing binary fails at call time, not at `tools/list`.

Configured `mcp_servers` are loaded into `odek mcp` too, so a client talking to odek also sees those `<server>__<tool>` names. `tools.enabled` / `tools.disabled` apply after that load.

### Sandbox

```bash
odek mcp --sandbox
```

Sandbox is **opt-in** here (`--sandbox` or config `sandbox: true`). That is not the same as `odek run`, which defaults the sandbox on. The project-sandbox approval gate still runs. Shell then uses Docker with `--cap-drop ALL`, `--security-opt no-new-privileges`, resource limits, and noexec tmpfs.

### Security

Same `DangerousConfig` as `odek run`. There is no TTY, so prompt-class operations use `non_interactive` (built-in default **`read_only`**: inspection proceeds, writes / exec / egress deny). `"deny"` blocks prompted work including reads; `"allow"` runs everything.

```json
{
  "dangerous": {
    "non_interactive": "read_only"
  }
}
```

### Protocol

Stdio JSON-RPC 2.0. Two generations of client are supported:

- **`2026-07-28`** is stateless and has no handshake. Every request except the `server/discover` probe declares `io.modelcontextprotocol/protocolVersion` **and** `io.modelcontextprotocol/clientCapabilities` in `params._meta`; one that leaves out the capabilities gets `-32602`.
- **Older clients** send `initialize`. odek echoes `2024-11-05`, `2025-03-26`, `2025-06-18`, or `2025-11-25` when asked, and answers `2025-11-25` otherwise.

| Method | Role |
|--------|------|
| `server/discover` | Stateless protocol / capability discovery |
| `initialize` / `initialized` | Handshake (older clients only; `-32601` for `2026-07-28`) |
| `tools/list`, `tools/call` | Tool catalog and invocation |
| `ping` | Health check, empty object (older clients only; `-32601` for `2026-07-28`) |
| `resources/*`, `prompts/*` | Compatibility; odek registers none, so lists are empty |

Requests are capped at 10 MiB. Malformed JSON-RPC is rejected. Tool-handler panics return `tool handler panicked` with no panic value on the wire or stderr.

A `tools/call` without that metadata is accepted only after a successful `initialize`. Calling an unknown tool is a `-32602` error for `2026-07-28` clients and an `isError` result for older ones.

---

## Client (`mcp_servers`)

odek spawns each configured server as a subprocess, sends `initialize` with protocol `2025-03-26`, then the `notifications/initialized` notification (best-effort, on stdio and HTTP alike), then `tools/list`, and registers each tool as `<server>__<tool>`. A `tools/list` response that repeats a tool name is rejected as a whole. On stdio, a server-to-client `ping` request is answered with an empty result and any other server request with JSON-RPC method-not-found (`-32601`), so a server that waits on such a reply never stalls a call; server notifications get no reply. Replies use their own small bounded queue and odek's own requests are always written first, so a server flooding requests cannot delay a call; replies that do not fit are dropped.

### Where it loads

| Surface | MCP client |
|---------|------------|
| `odek run`, `continue`, `repl`, `serve`, `mcp` | Yes. Connect / discover failure aborts the process. |
| `odek schedule daemon` / `schedule run` | Yes. Same fail-closed. |
| Trusted / capped sub-agents | Yes. |
| Untrusted sub-agents | **No.** Adapters do not danger-classify MCP tools. |
| `odek telegram` chat agent | **No.** |
| Scheduler embedded in `odek telegram` | Yes, but a connect failure is non-fatal (the bot keeps running without those tools). |

A run with any MCP tool registered is treated as tainted for delegation: `delegate_tasks` clamps every child to `untrusted`, because server-supplied tool descriptions and schemas are third-party text the model reads. Trusted delegation needs a run without MCP servers (see [SUBAGENTS.md](SUBAGENTS.md)).

### Configuration

Put `mcp_servers` in `~/.odek/config.json` (operator-trusted) or `./odek.json` (project; extra approval). The `command` / `args` / `env` shape matches Claude Code's `mcpServers` object. odek does **not** expand `${VAR}` in `mcp_servers.*.env`.

A server entry may instead set `url` to use the **Streamable HTTP transport** — no subprocess. JSON-RPC messages are posted to the endpoint; responses arrive as plain JSON or as an SSE stream (multi-event streams are handled: notification frames are skipped, and the frame whose id matches the request is used). When the server assigns a session in its `initialize` response (`Mcp-Session-Id` header, visible ASCII, at most 1 KiB), that id is sent on every later request and notification, so stateful servers work; an invalid id is ignored. The id and the Bearer token are removed from a request that a redirect sends to a different scheme, host or port than the configured `url` (so an https-to-http downgrade or a cross-port redirect never carries the token). Per-server limits, tool-name validation, and per-tool approvals apply identically. Set `token_env` to the name of an environment variable (resolved from the operator environment, e.g. `~/.odek/secrets.env`) holding the Bearer token; the variable must be uppercase `MCP_`-prefixed (e.g. `MCP_REMOTE_TOKEN`) — no other secret can be reached through this field — and the token itself never enters config files. Project-level servers get no SSRF host exemption: their URLs may only target public addresses and always require the operator approval prompt, which displays the URL.

```json
{
  "mcp_servers": {
    "playwright": {
      "command": "npx",
      "args": ["@playwright/mcp"]
    },
    "fetch": {
      "command": "uvx",
      "args": ["mcp-server-fetch"],
      "env": { "LOG_LEVEL": "debug" },
      "timeout_seconds": 120,
      "max_response_bytes": 2097152,
      "max_result_chars": 100000,
      "artifact_roots": ["/var/ci-artifacts"]
    },
    "remote": {
      "url": "https://mcp.example.com/rpc",
      "token_env": "MCP_REMOTE_TOKEN",
      "timeout_seconds": 60
    }
  }
}
```

| Field | Default | Notes |
|-------|---------|-------|
| `command` | required* | Executable to spawn. *Required unless `url` is set; when `url` is set, `command`/`args`/`env` are ignored. |
| `url` | — | `http(s)` endpoint for the Streamable HTTP transport. Only absolute `http`/`https` URLs with no embedded credentials are accepted. Operator-configured (global) servers' hosts are dialed through odek's SSRF guard with the host allow-listed (internal services reachable); project-configured servers get no host exemption — internal-IP refusal applies — and always require the approval prompt. |
| `args` | `[]` | |
| `env` | `{}` | Overrides; empty string unsets. Secret-looking keys are stripped even here. |
| `timeout_seconds` | `30` | Per-request; clamped to 3600 (warning). |
| `max_response_bytes` | 10 MiB | One JSON-RPC response line. Config above 64 MiB is rejected and the server is not started. Oversized line: drop it and close the connection. |
| `max_result_chars` | `200000` | Model-facing result text; clamped to 1_000_000 (warning); values below the floor (truncation notice length + 64 chars) are raised to it (warning). Oversized valid results get a structured truncation notice, never a silent cut. |
| `artifact_roots` | `[]` | Directories that may host `file://` artifact refs. **Empty rejects every ref.** |
| `auto_approve` | `false` | Skip server and per-tool prompts. Honored only from `~/.odek/config.json`. |

The four limit fields are **odek-extension/v1**; semantics live in [EXTENSIONS.md](EXTENSIONS.md).

**Environment.** Children get a small allowlist (`PATH`, `HOME`, `USER`, `LOGNAME`, `SHELL`, `TMPDIR`, `LANG`, the listed `LC_*` locale variables, `TZ`, `TERM`) plus `env` overrides. Names matching secret patterns (`APIKEY`, `TOKEN`, `SECRET`, `PASSWORD`, `PASSWD`, `PASSPHRASE`, `CREDENTIAL`, `CREDS`, `PRIVATEKEY`, `ACCESSKEY`, `COOKIE`, `AUTHORIZATION` after uppercasing and stripping `-`/`_`) are removed even from `env`. Pass auth via the server's own config file or argv, not the parent environment. Child stderr is inherited, so server crashes show up in odek's log. Details: [SECURITY.md — MCP hardening](SECURITY.md#mcp-hardening).

### Naming

Registered name is `<server>__<tool>` (`playwright__navigate`). Server and tool names must be 1–64 ASCII letters, digits, `_`, or `-`, and must not contain `__`. Invalid names or a collision with a built-in tool (`shell`, `clarify`, …) **abort startup** — they are not skipped with a warning.

### Approvals

Two layers, both fail closed when no TTY and nothing else grants trust.

**1. Server spawn** — project-level servers only (`./odek.json`). Global servers in `~/.odek/config.json` skip this. Stored in `~/.odek/mcp_approvals.json` (0600). The key hashes project directory, server name, command, args, env, and the four extension limit fields (`timeout_seconds`, `max_response_bytes`, `max_result_chars`, `artifact_roots`); for URL-configured servers it hashes `url` and `token_env` instead of command/args/env. Schema and description are **not** in this key. Fields are length-prefixed, so no byte sequence in a command or argument (including NUL) can make two different launch vectors share a key. Upgrading from a release that used the older key layout asks once to re-approve each persisted project server.

**2. Per-tool register** — **every** server, including global. Stored in `~/.odek/mcp_tool_approvals.json` (0600). The key hashes project directory, server name, tool name, command, args, env, the four limit fields (or `url`/`token_env` for HTTP servers), the canonical-JSON SHA-256 of `inputSchema`, and the full description. The TTY prompt shows what the model will read — the description (the same 8192-rune-capped text the model receives), `schema: sha256:… (N bytes)`, a one-line-per-parameter summary (name, type, required, enum) and the parameter documentation lifted out of the schema — with every server string escaped by `danger.SanitizeForDisplay`/`SanitizeInline` (control, bidi and invisible characters shown as visible escapes). Because the key covers the description and schema, a server that rewrites either re-prompts with the new text, not just a new hash. The env map is not shown here. Env values are shown on the **server** prompt.

Ways to approve:

1. Interactive `Approve? [y/N]` on a TTY.
2. `ODEK_APPROVE_MCP=1` for that invocation (all project servers **and** all tools). Like `auto_approve`, it removes the prompt only: the schema guard scan and the 256 KiB schema cap still run, and a tool that fails either is skipped.
3. A matching persisted key (any hashed field change re-prompts; older odek keys that omitted the limit fields re-prompt once after upgrade).
4. `auto_approve: true` in the **global** config (see below).

Declining a single tool skips that tool; the rest still load. If server approval is required and cannot be obtained, odek aborts before spawning any MCP server.

### `auto_approve`

Removes both prompts. Schema scans, size caps, name checks, env sanitization, and artifact-ref validation still run.

- **`~/.odek/config.json`** — honored, and only when the execution fingerprint matches: same command, args, env, timeout, response/result caps, and `artifact_roots`.
- **`./odek.json`** — stripped with a warning. A cloned repo cannot pre-approve its own servers.
- A command-less global `{ "auto_approve": true }` is **not** a name wildcard. It is dropped (not a connectable server) and does not bless a project-defined command of the same name. If a project entry swaps command/args/env/limits, global `auto_approve` does not follow.

### Tool schemas

Before a tool is registered, every string and map key in `inputSchema` is injection-scanned (`mcp_schema` scope). A hit skips the tool (stderr warning). Serialized schemas over 256 KiB are skipped. Description hits withhold the description (placeholder) but keep the tool callable by name. Passing descriptions are still wrapped as untrusted data.

**Tool names and pagination.** The model-facing name is `<server>__<tool>`; providers reject names over 64 characters, so a longer combination is shortened deterministically to `<server-part>__<tool-part>_<hash8>` (each part truncated separately, 8 hex digits of a SHA-256 over server and tool, so the `__` that marks an MCP tool is always present) (the approval prompt shows `registered as …`; dispatch still uses the server's own tool name). `tools/list` follows `nextCursor` (stopping on a repeated cursor) for at most 64 pages and 2048 tools per server (a warning is printed when a cap is hit). Closing an HTTP-transport client cancels in-flight requests and refuses later ones; non-200 response bodies in errors are flattened, control characters removed and capped at 512 runes. A pair whose join would be ambiguous (a server name ending in `_`, or a tool name starting with `_`) always carries the hash suffix, so distinct pairs never share a name (tool allow/deny entries for such names must use the suffixed form shown in the approval prompt); two tools that still register the same name abort loading with an error.

The schema the provider receives is a structural copy: only JSON-Schema keywords that shape the call (`type`, `properties`, `required`, `items`, `prefixItems`, `anyOf`/`oneOf`/`allOf`/`not`, `additionalProperties`, `patternProperties`, local `#` / `#/$defs/<name>` / `#/definitions/<name>` `$ref`s, numeric and boolean bounds, standard `format` names, structural `pattern`s, number/boolean/null `default`s, and short scalar `enum`/`const` values) are kept. Every free-text field — `description`, `title`, `examples`, string, object and array `default`s, `$comment`, `$schema`/`$id`, vendor or unknown keys, enum/const strings over 64 runes, with a newline, or with more than three spaces, `format` values outside the JSON Schema standard names (`date-time`, `date`, `time`, `duration`, `email`, `idn-email`, `hostname`, `idn-hostname`, `ipv4`, `ipv6`, `uri`, `uri-reference`, `iri`, `iri-reference`, `uuid`, `uri-template`, `json-pointer`, `relative-json-pointer`, `regex`), `$ref`s other than `#` or `#/$defs|definitions/<identifier ≤ 64>`, and patterns over 64 runes, with any whitespace, with a literal run (letters, digits, `_`, `.`, `-`) over 16 characters, with more than three runs holding a word of four or more letters, or with two or more runs of five or more consecutive letters; enum/const/default strings with more than three words of three or more letters are lifted as well. Residual: property, `required` and `$defs` names (identifier-shaped, ≤ 64 characters) must stay in the schema and can still spell a few hyphen- or underscore-joined words (escapes such as `\x20` count as separators) — is removed at every nesting level and rendered as bounded parameter documentation (512 runes per value, 64-rune labels, 4 KiB total, newlines flattened) appended inside the tool's wrapped untrusted description block. Map keys are server text too: property names, `$defs`/`definitions`/`dependentSchemas` names, `dependentRequired` keys and `required` entries must match `[A-Za-z0-9_.$@:-]{1,64}`; a non-matching property name is lifted into the wrapped docs and dropped from the schema, and `required` only names properties that survived. `patternProperties` regex keys must satisfy the same structural rule as `pattern` and contain no whitespace. Lifted `format`/`$ref`/`pattern` values appear in the `parameter docs` section of the approval prompt. The approval-time scan covers map keys as well as values. The approval key still hashes the original, unmodified schema.

### Lifecycle

On startup: spawn → `initialize` (`2025-03-26`) → `tools/list` → approve → register. On exit, stdin is closed, the process is given 5s, then killed. Default per-request timeout is 30s when neither the caller nor `timeout_seconds` sets one.

Connect or discover errors are fatal on `run` / `continue` / `repl` / `serve` / `mcp` / standalone schedule — odek shuts down servers already started and aborts rather than running with a partial set. The Telegram-embedded scheduler is the exception (soft-fail).

Stderr from MCP children is shown on odek's stderr. There is no `odek: connected MCP server "…"` success line.

### Artifacts

A server can return an `odek.tool-result/v1` envelope with `file://` refs instead of bulk content. Validation is fail-closed (schema, absolute path, symlink-resolved containment in `artifact_roots`, hash/size, 64 MiB / 64 refs). The model sees metadata only — never the path or file bytes. Empty `artifact_roots` (or one holding only blank strings) rejects every ref. Rendered metadata (`media_type`, `summary`) has control, bidi and line-separator characters flattened to spaces. See [EXTENSIONS.md](EXTENSIONS.md).

Any stdio MCP server that implements `tools/list` and `tools/call` works (Playwright, Fetch, GitHub, filesystem, …).
