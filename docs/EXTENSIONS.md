# Extensions

This document is the **normative, versioned contract** for third-party
extension servers that interoperate with odek. An extension server is an MCP
server (see [MCP.md](MCP.md)) that additionally follows the conventions below.

- **Contract version:** `odek-extension/v1`
- **MCP protocol version:** `2025-03-26`

Everything in this document is additive over plain MCP. A server that only
implements MCP `2025-03-26` still works with odek; the extension contract only
adds optional capabilities (artifact references, bounded results, structured
events).

## Compatibility rule

**All schemas in this contract are additive.** Producers may add new fields in
future versions; **consumers MUST ignore fields they do not recognize** and
MUST NOT fail on them. Fields are never removed or re-typed within a `/v1`
schema. A breaking change ships as a new schema name (e.g.
`odek.artifact-ref/v2`).

---

## Transport and protocol

Extension servers use the standard odek MCP client transport: **JSON-RPC 2.0
over stdio**, one message per line:

- `initialize` — handshake; odek sends `protocolVersion: "2025-03-26"`, the
  server should answer with the same or a compatible version
- `tools/list` — discover tools
- `tools/call` — invoke a tool
- `ping` — health check

Logging goes to **stderr**; stdin/stdout are reserved for the protocol.

## Tool-name rules

Tool names returned by `tools/list` must be:

- 1–64 characters
- ASCII letters, digits, `_`, `-` only
- free of the substring `__` (reserved as odek's `<server>__<tool>` qualifier
  separator)

odek rejects a server whose `tools/list` contains an invalid name. Servers
must also tolerate unknown arguments in `tools/call` params (same additive
rule).

## Server configuration

Extension servers are declared in `mcp_servers` in `~/.odek/config.json`
(operator-trusted) or `./odek.json` (project-level). Server-spawn approval
applies to project entries; per-tool approval applies to every server —
see [MCP.md](MCP.md). `auto_approve` is operator config, not part of this
contract.

```json
{
  "mcp_servers": {
    "log-analyzer": {
      "command": "/usr/local/bin/log-analyzer-mcp",
      "args": ["--serve"],
      "env": { "LOG_LEVEL": "info" },
      "timeout_seconds": 120,
      "max_response_bytes": 2097152,
      "max_result_chars": 100000,
      "artifact_roots": ["/var/ci-artifacts"]
    }
  }
}
```

| Field | Type | Default | Since | Meaning |
|-------|------|---------|-------|---------|
| `command` | string | — (required) | MCP base | Executable to spawn |
| `args` | string[] | `[]` | MCP base | Command-line arguments |
| `env` | object | `{}` | MCP base | Env overrides; secret-looking keys are stripped |
| `timeout_seconds` | int | `30` | **odek-extension/v1** | Per-request timeout; clamped to a hard cap of 3600 |
| `max_response_bytes` | int | `10485760` (10 MiB) | **odek-extension/v1** | Max bytes for a single JSON-RPC response line; absolute ceiling 64 MiB |
| `max_result_chars` | int | `200000` | **odek-extension/v1** | Max characters of tool result text forwarded to the model; hard cap 1000000 |
| `artifact_roots` | string[] | `[]` | **odek-extension/v1** | Directories under which `file://` artifact refs are accepted. **Empty ⇒ every artifact ref is rejected (fail closed).** |

Unknown fields in the server config are ignored (additive rule).

## Timeout and limit behavior

- A call that exceeds `timeout_seconds` fails with a deadline error; the server
  process is left running and may be reused.
- A single response line larger than `max_response_bytes` **fails closed**:
  the response is dropped and the connection is closed. odek never buffers an
  unbounded line in memory. The cap is exact for any configured value (also
  below 64 KiB), and once the reader has exited every later call to that
  server fails immediately with the recorded reason instead of waiting for
  `timeout_seconds`.
- `max_result_chars` is an absolute cap on the model-facing result, including `isError` text and the `message` of a JSON-RPC `error` returned for `tools/call`. Values below the floor (the longest possible truncation notice, about 250 chars, plus 64) are raised to the floor with a startup warning naming the server, so a truncated result always carries content beyond the notice. Stdio responses without an `id` (or `id: null`) answer no call and are dropped. No text result (single item, multi-item, envelope text, trailing items or `isError` text) can forge `- artifact` metadata lines: such lines are indented by one space.
- Result text longer than `max_result_chars` is not silently mangled: malformed
  JSON is rejected outright, and valid-but-oversized structured results get a
  structured truncation notice that retains any artifact references. The notice
  has the exact form (intentionally free of angle brackets so it cannot be
  confused with the untrusted-content wrapper):

  ```
  [odek: result truncated — server "<server>" tool "<tool>" produced <observed> chars, exceeding the configured max_result_chars=<limit>; the full result is available via the retained artifact references, if any]
  ```

  For `odek.tool-result/v1` envelopes the notice applies to the envelope `text`;
  artifact refs are validated first and rendered as metadata lines regardless.
- Errors name the server, the tool, the configured limit, and the observed
  size.

## Tool-result envelope (`odek.tool-result/v1`)

A tool whose full output is too large or too binary for the model context
returns a compact text summary plus **artifact references** by emitting this
envelope as the JSON text of a single `content` item:

```json
{
  "schema": "odek.tool-result/v1",
  "text": "Analyzed 1284 test cases: 1280 passed, 4 failed. Full report attached as artifact report-1.",
  "artifacts": [
    {
      "schema": "odek.artifact-ref/v1",
      "id": "report-1",
      "uri": "file:///var/ci-artifacts/run-4821/junit.xml",
      "media_type": "application/xml",
      "sha256": "9f2c…",
      "size_bytes": 21453211,
      "summary": "Full CI test results (JUnit XML)"
    }
  ]
}
```

The envelope is detected by its `schema` field. Unknown fields are ignored.
A plain (non-envelope) text result is always valid and needs no schema field.

## Artifact-ref schema (`odek.artifact-ref/v1`)

| Field | Required | Meaning |
|-------|----------|---------|
| `schema` | yes | Exactly `odek.artifact-ref/v1` |
| `id` | yes | Ref identifier, unique within the envelope |
| `uri` | yes | `file://` URI only; absolute, clean path. The path is percent-decoded, so reserved characters in a filename must be encoded (`#` → `%23`, `?` → `%3F`, `%` → `%25`, space → `%20`); refs odek builds itself (sub-agent artifacts, WebUI uploads) are encoded this way |
| `media_type` | yes | MIME type of the artifact |
| `sha256` | optional | Lowercase hex digest; verified when present |
| `size_bytes` | optional | Verified against the real file when present |
| `summary` | optional | One-line human description shown to the model |

Validation **fails closed** on any violation: the resolved path (after symlink
evaluation) must lie inside a configured `artifact_roots` entry; traversal
(`..`), symlink escapes, non-`file://` URIs, non-regular files (FIFOs/devices,
opened with `O_NOFOLLOW | O_NONBLOCK` on Unix so a named pipe cannot stall
validation), files above the 64 MiB validation ceiling (checked before hashing
even when `size_bytes` is omitted), hash/size mismatches, and missing files are
all rejected. Artifact **content is never auto-read into the model
context** — the model sees only the compact text plus per-artifact metadata
lines (id, media type, size, short hash, summary).

Each metadata field is flattened onto one line: control characters (including
tab, CR and LF), bidi controls (U+061C, U+200E/F, U+202A-E, U+2066-9), the line
and paragraph separators and the BOM become spaces. Joiners (ZWJ, ZWNJ) and the
soft hyphen are kept so Persian and Indic text and emoji sequences render
intact.

## Event schema (`odek.event/v1`)

odek can emit a structured runtime event stream: **one JSON object per line
(JSONL)**, e.g. via `odek run --events-jsonl <path>`:

```json
{"schema":"odek.event/v1","type":"tool_call_completed","run_id":"…","session_id":"…","iteration":3,"tool":"log-analyzer__summarize","timestamp":"2026-08-07T12:00:00Z","data":{"duration_ms":412,"result_bytes":812,"artifact_count":1}}
```

- `type` is one of: `run_started`, `iteration_completed`,
  `tool_call_started`, `tool_call_completed`, `tool_call_failed`,
  `session_saved`, `context_trimmed`, `budget_exceeded`, `run_completed`,
  `run_failed`, `plan_created`, `plan_updated`, `plan_blocked`, `plan_reassessment`, `plan_validation_failed`, `subagent_denied`,
  `subagent_spawned`, `subagent_completed`, `subagent_concurrency_wait`,
  `side_call_usage`, `taint_escalated`.
- `run_id` is a random 128-bit hex identifier generated per agent run and
  stamped on every event of that run. `session_id` appears once the session
  is known; earlier events omit it. `iteration` is the 1-based loop
  iteration; `tool` is the tool name for tool-call events.
- `data` carries per-type fields (below). Tool arguments are **never** logged
  raw by default — only a SHA-256 hash, sizes, and a structured
  `args_summary`. Human-readable fields pass through odek's secret redaction.
  No environment variables or credentials are ever included. As an explicit
  opt-in for incident review, `odek run --events-include-args` (or Go API
  `Config.EventsIncludeArgs`) adds the raw, still-redacted `args` to
  `tool_call_started` events — without it, the stream stays secret-safe.
- Unknown `type` values and unknown fields must be ignored by consumers.

Per-type `data` fields:

| `type` | `data` fields |
|--------|---------------|
| `run_started` | `model`, `sandbox` (bool), `max_iterations` |
| `iteration_completed` | `input_tokens`, `output_tokens` (cumulative), `tools_called`, plus per-call speed fields when measured: `call_duration_ms`, `ttft_ms`, `generation_ms`, `call_input_tokens`, `call_output_tokens`, `tokens_per_second`, `generation_tokens_per_second` (all omitted when zero / unknown — do not divide cumulative `output_tokens` by `call_duration_ms`) |
| `tool_call_started` | `call_id`, `args_sha256`, `args_bytes`, `args_summary`, `args` (opt-in) |
| `tool_call_completed` | `call_id`, `duration_ms`, `result_bytes`, `artifact_count` |
| `tool_call_failed` | `call_id`, `duration_ms`, `error_class` |
| `session_saved` | `message_count` |
| `context_trimmed` | `mode` (`proactive`/`survival`), `dropped_groups`, `truncated_results` |
| `side_call_usage` | `kind` (`compaction`/`progress_summary`/`main_partial`), `input_tokens`, `output_tokens`, `cache_read`, `cache_create` — `compaction`/`progress_summary` are side-call cost emitted separately from main-path token accounting; `main_partial` covers a failed main-path call's partial tokens (pre-existing charging, now observable) |
| `budget_exceeded` | `limit_name` (`runtime`/`tool_calls`/`input_tokens`/`output_tokens`/`cost_usd`), `observed`, `limit` |
| `run_completed` | `duration_ms` (run wall clock, tools included), `input_tokens`, `output_tokens` (run totals), `llm_duration_ms` (sum of main think-step LLM calls), `tokens_per_second` (think-step output / `llm_duration_ms`; omitted when unknown) |
| `run_failed` | `duration_ms`, `error_class`, plus the same `llm_duration_ms` / `tokens_per_second` as `run_completed` when at least one think step was measured before the failure |
| `plan_created` | `steps` (total count), `version` |
| `plan_updated` | `steps`, `done`, `in_progress`, `blocked`, `pending`, `version` |
| `plan_blocked` | `steps`, `blocked`, `version` |
| `plan_reassessment` | `reason`, `failure_batches` (always `3`) |
| `plan_validation_failed` | `verb`, `class` (coarse failure class; never raw arguments or plan content) |
| `taint_escalated` | `call_id`, `span_kind` (`url`, `host`, `path`, `token`), `span_sha256`, `span_bytes`, `approved` (bool) — a tool call whose arguments reuse a span recorded from untrusted content was put before the principal; the span itself is never emitted |
| `subagent_denied` | `task_index`, `class`, `reason_sha256`, `reason_bytes` (the reason text can embed the denied command, so only its digest and size are emitted; emitted by `delegate_tasks` for each policy denial a child reports) |
| `subagent_spawned` | `task_id`, `pid`, `depth`, `timeout_seconds`, `goal_sha256` (16 hex chars: first 8 bytes of SHA-256 of the goal; the goal itself is never logged) |
| `subagent_completed` | `task_id`, `status`, plus optional `iterations`, `duration_seconds`, `tokens_used`, `artifact_count` when the child result carried them |
| `subagent_concurrency_wait` | `task_index`, `waited_ms` |

`budget_warning` and `reply_ledger_mismatch` are `loop.SignalEvent`s (`Config.AgentSignalHandler`, WebSocket `agent_signal`). The Agent also forwards metadata-only `budget_warning` and `tool_recovery` runtime events; raw signal detail text is excluded. `reply_ledger_mismatch` remains signal-only.

`call_id` is the stable correlation key between a `tool_call_started` and
its matching `tool_call_completed`/`tool_call_failed` event: the provider's
tool-call ID when present, else a deterministic `it<iteration>-call<index>`
synthetic ID. Batched parallel calls MUST be paired via `call_id` — never
by positional order. `args_summary` is structured, low-cardinality audit
metadata extracted from the arguments — for shell tools the program name
(`argv0`: words split quote-aware, leading env assignments skipped, the name ends at the first unquoted command operator, empty when a quote is left open or an assignment is cut by an operator, so no part of an assignment value appears) plus the danger `class` (the
summary class of the command: the highest-ranked of its effects, one of `safe`,
`local_write`, `system_write`, `persistence`, `destructive`, `network_egress`,
`network_upload`, `code_execution`, `install`, `blocked`, `unknown`); for
path tools the target `path`/`path` list and `class`; for browser/http
tools the URL `host` only (full URLs can embed credentials). It is always
present for recognized tools; values pass through secret redaction like
every other string field.

`args_sha256` correlates a `tool_call_started` with the model call that
produced it; pair it with `call_id` to match a
completion. `error_class` is a stable low-cardinality string
(`context_canceled`, `deadline_exceeded`, `tool_error`, `error`) — raw error
text is never emitted. On budget exhaustion `budget_exceeded` is always
emitted before the closing `run_failed`. `session_saved` is emitted by
surfaces that persist sessions per completed step (currently the `odek run
--session` persist callback, with `message_count`). The plan events are
emitted once per effective version-bumping mutation of the built-in `plan`
tool (see [PLANNING.md](PLANNING.md)): `create` — including wholesale
replace — maps to `plan_created`, every other bumping mutation to
`plan_updated`. Three consecutive `blocked` status transitions also emit
`plan_blocked`. Payloads carry aggregate counts and the version ONLY — never
step titles or notes. A note-only update bumps the version and therefore
emits `plan_updated` with unchanged counts (the version stream stays
gapless). Plan events carry no `iteration`: mutations fire inside parallel
tool goroutines, so consumers correlate via the surrounding
`tool_call_started`/`tool_call_completed` pair for the `plan` tool.
`plan_reassessment` is emitted when an active open plan reaches one of the
initial bounded failure triggers; its data contains only `reason` and
`failure_batches: 3`. The corresponding hint is delivered on the next normal
model request, with no side model call, tool execution, or automatic plan
mutation.

Sink behavior (`--events-jsonl`): the file is created (and hardened) with
`0600` permissions, the parent directory must already exist, a symlink at the
target path is refused (and the subsequent open itself passes `O_NOFOLLOW`,
so a symlink swapped in between the check and the open cannot redirect the
stream), and every event is flushed to stable storage before the write
returns. Event dispatch from the agent loop is non-blocking: events flow over
a buffered channel drained by a dedicated goroutine — when the buffer fills,
new events are dropped (never blocking the loop), and a panicking consumer
cannot crash the agent.

## External-state-ref schema

Sessions may carry operator-supplied pointers to state that lives outside odek
(CI runs, dashboards, object stores). odek **stores and transports these refs
but never dereferences them**:

```json
{
  "kind": "ci-run",
  "uri": "https://ci.example.test/runs/4821",
  "created_by": "ci-orchestrator",
  "read_only": true,
  "created_at": "2026-08-07T12:00:00Z"
}
```

- `kind`: 1–64 chars, `[a-z0-9_-]`
- `uri`: 1–2048 chars, no control characters
- `created_by`: 1–128 chars
- Refs are deduplicated on `(kind, uri, created_by)`.

## Budget exit behavior

When a configured execution budget (runtime, tool calls, tokens, or cost) is
exhausted, odek emits a `budget_exceeded` event, persists the latest safe
session state, and exits with a distinguishable status:

| Exit code | Meaning |
|-----------|---------|
| `0` | success |
| `1` | task/model/tool error |
| `2` | overall timeout (currently used by `odek subagent`) |
| `3` | setup/contract error (currently used by `odek subagent`) |
| `4` | **execution budget exhausted** (odek-extension/v1; `odek run`, `odek subagent`) |

Budget errors are surfaced as typed errors naming the limit, the observed
value, and the configured maximum, so orchestrators can tell a budget stop
apart from a model or tool failure. Cost estimation uses operator-configured
per-million prices: an exact `model_prices` key match for the run's model ID
overrides the flat `input/output_cost_per_million_usd` pair (each missing
price in the entry falls back individually); unknown models use the flat
pair. Budget enforcement is wired into `odek run` and `odek subagent` — the
sub-agent enforces the operator limits (clamped by any parent-inherited
budget when `subagent.budget_inherit` is `"share"`) and reports
`status: "budget_exhausted"` with exit code 4. In share mode the task
file's `budget` block carries the parent's remaining `max_runtime_seconds`,
`max_tool_calls`, and `max_cost_usd` plus explicit `runtime_exhausted`,
`tool_calls_exhausted`, and `cost_exhausted` flags — a remaining of 0 is
wire-ambiguous with an unconfigured limit, the flags are not. An exhausted
parent dimension is a hard cap of 0 for the child: the spawn fails fast
with the typed budget error and exit code 4 instead of starting an
unbounded child. `continue` enforces limits like `run` (config section plus
the `--max-*` flags, exit code 4); REPL, `serve`, and
Telegram do not yet enforce limits, and there is no `ODEK_*` env-var layer
for limits — sources are the `limits` config section (project configs may
only *lower* global values, and project-set prices — flat or per-model — are
rejected outright) and the `--max-*` CLI flags.

## Building a compatible server

A minimal compatible server only needs: stdio JSON-RPC, `initialize` /
`tools/list` / `tools/call`, valid tool names, and text results. Everything
else in this document is opt-in. A reference mock implementing every fixture
tool (`echo`, `large_result`, `artifact_result`, `bad_artifact`, `slow`,
`error_result`) lives at `internal/mcpclient/testdata/artifact_server.go` and
is exercised by `internal/mcpclient/contract_test.go`.

## Sub-agent result artifacts

The same artifact schemas power the `delegate_tasks` result channel (no MCP
server involved). The task envelope carries an `artifact_root` naming the
per-task directory the parent created; the child runner relocates staged
workspace files there, measures `sha256`/`size_bytes` itself, and returns
`odek.artifact-ref/v1` references in `subagentResult.artifacts`. The parent
validates every ref fail-closed against the per-task root before rendering —
metadata-only lines in the model context, content inlined for text artifacts
≤ 32 KiB, everything else readable by the parent via the `artifact_read`
tool (id-keyed; paths never enter the model context). See
`docs/SUBAGENTS.md — Result artifacts` and `docs/SECURITY.md` for the
invariants.

## Runtime logging event additions

This section describes additions to the existing `odek.event/v1` extension
stream. The local operational file is a separate `odek.log/v1` JSONL format
configured under `logging` and queried with `odek logs`; it does not change the
Go `EventHandler` or `--events-jsonl` contract. See [Runtime logging](LOGGING.md).

The additive event envelope also carries `turn_id`, `root_run_id`,
`parent_run_id`, `parent_turn_id`, `task_id`, `parent_task_id`, and
`source_task_id` when applicable. `run_id` identifies an Agent instance;
`turn_id` distinguishes repeated Run/RunWithMessages calls on that instance.
Additional types include `turn_started`, `llm_call_started/completed/failed`,
`tool_call_executing`, `tool_execution_completed`, `subagent_queued`,
`subagent_slot_acquired`, `subagent_started`, `subagent_running`,
`subagent_failed`, and `logging_dropped`. Consumers must ignore unknown fields
and types. Parent relay preserves child run IDs and stamps the owning session.
See [Runtime logging](LOGGING.md) for timing and correlation semantics.

The local operational log additionally emits `operation_failed`, `operation_warning`,
and `panic_recovered`, with component/operation labels and typed error metadata
(no raw error text). Operational log records include writer `process_id` and
`pid`; these fields are additions to the log envelope, not required event-stream fields.
See [failure diagnostics](LOGGING.md#investigating-failures) for coverage and limits.
