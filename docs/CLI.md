# CLI Reference

## Commands

| Command | Description |
|---------|-------------|
| `odek`, `odek tui [flags]` | Full-screen terminal interface ([TUI.md](TUI.md)). Flags are those of `odek repl` and `--no-mouse`; they also work without `tui`. Without a terminal, bare `odek` prints the usage and exits with 1 |
| `odek run [flags] <task>` | Execute a task with the agent loop (single-shot by default) |
| `odek run --session [flags] <task>` | Execute and save conversation as a multi-turn session |
| `odek continue [--id <id>] [flags] <task>` | Continue the most recent session (or by `--id`). Accepts the run flags that shape one turn (`--max-iter`, `--thinking`, `--thinking-budget`, `--temperature`, `--tool` / `--no-tool`, `--ctx`, `--no-color`, `--no-agents`, `--stream` / `--no-stream`, `--prompt-caching` / `--no-prompt-caching`, `--compaction` / `--no-compaction`, `--planning` / `--no-planning`, `--announce-budget` / `--no-announce-budget`, `--events-jsonl`, `--events-include-args`, `--external-ref`, `--deliver`, the budget caps, memory-extended and guard flags) with the same syntax as `odek run`. Budget caps exit with code 4 like `run`. The session keeps its provider, model, endpoint, system prompt and sandbox posture: `--model`, `--provider`, `--base-url`, `--system`, `--sandbox` / `--no-sandbox`, `--sandbox-*` and `--session` are rejected with an error. Sessions persist per completed step: Ctrl-C/SIGTERM resumes from the last step; SIGKILL may lose the in-flight step |
| `odek repl [flags]` | Interactive REPL mode (persistent multi-turn session). Flags: `--id`, `--model`, `--thinking`, `--thinking-budget`, `--sandbox`, `--sandbox-*`, `--prompt-caching` / `--no-prompt-caching`, `--stream` / `--no-stream`, `--compaction`, `--announce-budget` / `--no-announce-budget`, `--planning` / `--no-planning`, `--interaction-mode`. Unrecognized flags are rejected with an error — in particular `--tool` / `--no-tool` are **not** supported in repl (use `odek run`, `serve`, or the `tools` config instead). Line history (`~/.odek/repl_history`, 0600) is written with secrets redacted, like sessions and logs. Ctrl-C during a turn cancels that turn only (partial history is kept and the next prompt works); further Ctrl-C presses while the turn unwinds are absorbed so background jobs, MCP servers, the sandbox and the partial history are cleaned up normally; only a turn still stuck 5 seconds after a repeated Ctrl-C triggers a bounded cleanup (background jobs, MCP, agent close) and exit code 130. |
| `odek session list` | List sessions |
| `odek session show [id]` | Show session details (default: latest) |
| `odek session delete <id>` | Delete a session (an unknown id is an error) |
| `odek session trim <id> <n>` | Keep only the `n` most recent messages |
| `odek session cleanup <days>` | Delete sessions older than N whole days; non-integer values are rejected (see also: automatic storage maintenance below) |
| `odek cleanup [--dry-run]` | One-shot storage sweep of `~/.odek`: expired sessions, audit records, plans, artifacts, media, and runtime-log retention. `--dry-run` previews without changing files. The same sweep runs automatically in long-lived services when maintenance is enabled. See [MAINTENANCE.md](MAINTENANCE.md) |
| `odek logs [filters]` | Query, follow, or display the local operational log (`--help` lists the filters). See [Runtime logging](LOGGING.md) for filters and examples. |
| `odek skill list` | List all available skills |
| `odek skill view <name>` | View a skill's full content (the copy the loader selects; other files carrying the name are listed on stderr) |
| `odek skill view --path <SKILL.md>` | Show one skill file exactly as stored, with its review state (trusted / pending review) |
| `odek skill delete <name>` | Delete a skill |
| `odek skill promote <name> [--force]` | Clear `NeedsReview` on a tainted skill so it can trigger-load and load via `skill_load`. Refused when several `SKILL.md` files carry the name: the error lists each with its state |
| `odek skill promote --path <SKILL.md> [--force]` | Promote exactly that file. It must be a `SKILL.md` in a skill directory of `./.odek/skills` or `~/.odek/skills`, not a symlink |
| `odek skill import <uri> [flags]` | Import a skill from file:// or https:// |
| `odek memory list [--all]` | List episodes pending human review (full text, escaped); `--all` lists every episode with its state (trusted, approved, auto-approved, pending). Aliases `ls`, `pending` |
| `odek memory promote <session-id>...` | Approve pending episodes for recall; a trusted or already approved episode is refused. The approval is bound to the exact text printed (`odek memory list` shows its `sha256`); `--sha256 <hash>` (one id) refuses a summary that changed after review |
| `odek memory discard <session-id>...` | Delete pending episodes (alias `reject`); trusted or approved episodes are refused |
| `odek memory facts [user\|env]` | Show the fact files (numbered entries, bytes used / cap) |
| `odek memory facts add\|replace\|remove <user\|env> ...` | Edit a fact file from the CLI: `add <text>`, `replace <old-substring> <text>`, `remove <old-substring>`. Same filters as the `memory` tool (2048-byte field bound, injection scan incl. the configured guard sidecar, redaction, pipe-to-shell filter); merge-on-write off |
| `odek memory extended <stats\|compact\|prune [--dry-run]\|triage [--quarantine] <regexp>\|quarantine\|promote\|forget\|pin\|pending\|confirm\|reject\|consolidate\|nudges> [args]` | Extended-memory operations. `stats` reports the persisted vector index; `compact` rebuilds it and waits; `prune` deletes TTL-expired ephemeral atoms, orphan chunk files and expired quarantine entries; `triage` lists live atoms by pattern and `--quarantine` moves them to quarantine for review. See [EXTENDED_MEMORY.md](EXTENDED_MEMORY.md) |
| `odek memory help` | Print the memory usage (also `odek memory extended help`); every subcommand rejects stray arguments |
| `odek audit <session-id>` | Print the prompt-injection audit log for a session (JSON; empty for a session with no recorded ingests) |
| `odek audit --list` | List sessions with non-zero ingest counts and divergence flags |
| `odek serve [--addr <addr>] [--open] [--no-sandbox] [--trusted-proxies <ips/cidrs>]` | Web UI server (default `127.0.0.1:8080`). Sandbox is on by default; disable it with `--no-sandbox`, `ODEK_NO_SANDBOX=1`, or `"sandbox": false` in trusted config (an opt-out combined with `ODEK_REQUIRE_SANDBOX=1` is an error). Flags: `--tool` / `--no-tool` (repeatable), `--prompt-caching` / `--no-prompt-caching`, `--compaction` / `--no-compaction`, `--announce-budget` / `--no-announce-budget`, `--planning` / `--no-planning`, `--stream` / `--no-stream`. Binding to a non-loopback address prints a loud warning because anyone with the token can drive the agent. `--trusted-proxies` honours `X-Forwarded-For`/`X-Real-Ip` only from those addresses. |
| `odek subagent --goal <string> [flags]` | Run a focused sub-task; outputs JSON on stdout. Spawned by `delegate_tasks` tool. Flags: `--goal`, `--task <file>`, `--context`, `--timeout` (≤1800s), `--max-iter` (≤100) — values above the caps are clamped and the clamp is reported on stderr, `--profile <name>`, `--parent-session <id>`, `--quiet`, `--stream`. |
| `odek init [--global|--local] [--force]` | Create a config file template (never writes through a symlinked `./odek.json`; scope-aware: full schema globally, project-safe fields locally). `--global` also creates a commented, `0600` `~/.odek/secrets.env` stub when none exists (never rewritten, even with `--force`) and prints where the API key goes. Nothing the templates enable needs more than the binary and one API key |
| `odek mcp [--sandbox]` | MCP server over stdio (built-in tools minus `delegate_tasks` / `memory`). Also loads `mcp_servers`. Sandbox is opt-in (`--sandbox`), unlike `odek run`. See [MCP.md](MCP.md) |
| `odek telegram` | Start the Telegram bot (long-polling). Hosts the embedded scheduler unless `schedules.enabled=false` |
| `odek schedule <subcommand>` | Manage native in-process scheduled tasks (cron): `list`, `add`, `rm`, `enable`, `disable`, `run`, `next`, `daemon`. See [Schedules](SCHEDULES.md) |
| `odek upgrade [--check] [--skip-signature]` | Self-upgrade to the latest GitHub release. Downloads have no whole-body deadline: connection and header waits are bounded, a transfer is abandoned after 30 seconds without receiving a byte, and the whole command stops after 5 minutes. Auto-detects OS/arch (`odek-<goos>-<goarch>` asset), verifies the release `checksums.txt` against its Sigstore bundle (`checksums.txt.bundle`: Fulcio chain, certificate identity pinned to `release.yml@refs/tags/<tag>` with the GitHub Actions OIDC issuer, Rekor entry), verifies the download against `checksums.txt` (SHA-256), and installs it atomically over the current binary; any verification failure, or a release without a bundle, refuses the upgrade. `--check` reports the latest version without installing. `--skip-signature` (unsafe) falls back to checksum-only with a warning, for when the embedded Sigstore trust root can no longer verify newer releases — see [SECURITY.md](SECURITY.md). A GitHub 401/403/429 on the REST latest endpoint falls back to the HTML releases page; set `GITHUB_TOKEN` / `GH_TOKEN` to authenticate the API lookup |
| `odek version` / `odek --version` / `odek -v` | Print version and exit |
| `odek help` / `odek --help` / `odek -h` | Print the usage and exit 0 (an unknown command prints it and exits 1). `odek session`, `odek skill`, `odek schedule` (incl. `daemon`, `run`), `odek memory`, `odek audit`, `odek logs` reject stray or unknown arguments with a usage error; `odek telegram` takes no arguments (`--help` prints its usage). `-h` / `--help` (and `help` for `session`, `skill`, `schedule`) exits 0 and prints usage on stdout for every command, including `run`, `continue`, `repl`, `init`, `subagent` and subcommands such as `schedule add --help`; `--help` is only recognised in the leading argument position, never inside task text |

## Run flags

Vision settings are operator-only configuration. The default `vision.backend`
is `local`; set it to `provider` with a `vision.model` to use the resolved
main provider (or `vision.provider` as an override). Provider credentials,
endpoint, and format come from the existing `providers` entry, and the shared
`llm.request_timeout_seconds` applies.

Unknown flags are a **hard error** — they are never folded into the task text (a typo'd flag must not silently corrupt the prompt, and nothing that controls odek's argv should gain an injection vector). If your task text itself starts with `-`, pass it after an explicit `--` separator: `odek run -- "--dash-prefixed task"`.

| Flag | Type | Default | Description |
|------|------|---------|-------------|
| `--provider <id>` | string | `deepseek` | LLM provider registry id (`deepseek`, `openai`, `anthropic`, `gemini`, `zai`, `kimi`, `openrouter`, or a custom id). See [Providers](PROVIDERS.md). |
| `--model <name>` | string | `deepseek-v4-flash` | LLM model id. No auto-thinking / auto-timeout from the name. |
| `--base-url <url>` | string | (SDK default for provider) | Override the **selected** provider's API endpoint |
| `--max-iter <n>` | int | `90` | Max think→act cycles (a positive integer; `0` is an error) |
| `--thinking <level>` | string | (unset) | Reasoning depth: `disabled`/`low`/`medium`/`high`. Aliases: `enabled`/`on` → `medium`, `off` → `disabled`, `mid` → `medium`, `max` → `high`. Not inferred from the model name. |
| `--thinking-budget <n>` | int | `5000` | Max thinking tokens for extended thinking (Anthropic budget_tokens). Only applied when `--thinking` is set. |
| `--temperature <n>` | float | `0` | LLM sampling temperature (0.0–2.0). Forced to 1 when Anthropic extended thinking is active. |
| `--sandbox` | bool | default on | Execute shell commands inside Docker container. Defaults ON when no layer sets it; degrades loudly to unsandboxed only when the Docker daemon is unreachable or the image cannot be pulled (fatal with `ODEK_REQUIRE_SANDBOX=1`); a configuration error (bad network, image reference, limit or user) is always fatal. Explicit `--sandbox` keeps the hard-fail behavior. |
| `--no-sandbox` | bool | — | Explicitly disable the sandbox (same as `ODEK_NO_SANDBOX=1`); silences the default-on behavior. |
| `--deliver` | bool | false | Deliver the agent's final response to the configured Telegram `default_chat_id`. Requires `telegram.bot_token` + `telegram.default_chat_id` in config. Handy for host-cron one-shots; for recurring tasks prefer the native scheduler (`odek schedule`, see [Schedules](SCHEDULES.md)). |
| `--interaction-mode <mode>` | string | `engaging` | Tool-call rendering: `engaging` (emoji narration), `enhance` (persistent), `verbose` (raw tool output), or `off` |
| `--no-color` | bool | false | Disable colored terminal output |
| `--prompt-caching` | bool | `true` | Enable Anthropic-format `cache_control` markers (system + memory + first user + last tool). On by default. OpenAI-format providers are unaffected — they rely on prefix stability. See [CACHING.md](CACHING.md) |
| `--no-prompt-caching` | bool | `false` | Disable prompt caching (overrides config/default) |
| `--stream` | bool | `true` | Stream reasoning and answer text to the terminal as it arrives. On by default for `run` / `repl` / `serve`. Telegram does not print incrementally. See [STREAMING.md](STREAMING.md) |
| `--no-stream` | bool | `false` | Disable streaming (overrides config/default). Accepted by `run`, `repl`, and `serve` |
| `--compaction` | bool | `true` | Enable rolling compaction of trimmed context (extractive sketch now, model digest later). On by default |
| `--no-compaction` | bool | `false` | Disable rolling compaction (overrides config/default) |
| `--announce-budget` | bool | `true` | Enable parent 50/75/90% budget-awareness hints (iteration, wall-clock, tool-calls, tokens, cost). On by default. Distinct from `subagent.announce_budget`. |
| `--no-announce-budget` | bool | `false` | Disable parent budget-awareness hints (overrides config/default) |
| `--planning` | bool | `true` | Enable the plan tool and protected plan message. On by default; accepted by `run`, `repl`, and `serve` |
| `--no-planning` | bool | `false` | Disable planning (overrides config/default) |
| `--memory-extended-enabled` | bool | config | Turn on Extended Memory for this run (see [EXTENDED_MEMORY.md](EXTENDED_MEMORY.md)) |
| `--memory-extended-max-size-mb <n>` | int | config | Store size-cap override |
| `--memory-extended-atom-max-chars <n>` | int | config | Per-atom size-cap override |
| `--memory-extended-memory-budget-chars <n>` | int | config | Prompt-injection budget override |
| `--memory-extended-user-state-turn-interval <n>` / `--memory-extended-user-state-max-pending <n>` | int | config | User-state inference cadence and pending-queue cap overrides |
| `--memory-extended-associations-enabled` / `-disabled` | bool | config | Toggle atom associations; `--memory-extended-association-semantic-top-k <n>` caps semantic neighbors per atom |
| `--memory-extended-proactive-return-after-break` / `-no-proactive-return-after-break` | bool | config | Toggle the return-after-break summary |
| `--memory-extended-style-mirroring-enabled` / `-disabled` | bool | config | Toggle user-style mirroring |
| `--memory-extended-anaphora-resolution-enabled` / `-disabled` | bool | config | Toggle anaphora resolution |
| `--memory-extended-follow-up-anticipation-enabled` / `-disabled` | bool | config | Toggle follow-up anticipation |
| `--no-agents` | bool | false | Skip loading AGENTS.md |
| `--session` | bool | false | Save conversation as a multi-turn session |
| `--events-jsonl <path>` | string | — | Append the structured runtime event stream (schema `odek.event/v1`, one JSON object per line). File is created/hardened `0600`; the parent directory must already exist; a symlink at the target path is refused. See [Extensions](EXTENSIONS.md) |
| `--events-include-args` | bool | false | With `--events-jsonl`: include raw (secret-redacted) tool-call arguments in `tool_call_started` events, for incident review. Without it the stream carries only digests plus the structured `args_summary` (program name, target, class). |
| `--external-ref <ref>` | string | — | Attach an external-state reference to the session (repeatable; also on `odek continue`). Forms: `kind=...,uri=...,created_by=...[,read_only=...]` or shorthand `kind=uri` (`created_by` defaults to `cli`; the URI may contain commas, e.g. `ci=https://ci.test/runs?ids=1,2`). A spec whose first key is `kind`, `uri`, `created_by` or `read_only` is the key/value form. odek stores refs verbatim and never dereferences them. Persisted only with `--session` (a warning is printed otherwise). See [Sessions](SESSIONS.md#external-state-references) |
| `--max-runtime <sec>` | int | — | Hard execution budget: max wall-clock seconds per run (a plain integer; a unit suffix such as `5m` is rejected, not read as 5 seconds). The other numeric budget, guard and memory-extended flags are parsed just as strictly: trailing text or a non-numeric value is an error |
| `--max-tool-calls <n>` | int | — | Hard execution budget: max total tool calls |
| `--max-input-tokens <n>` | int | — | Hard execution budget: max cumulative input tokens |
| `--max-output-tokens <n>` | int | — | Hard execution budget: max cumulative output tokens |
| `--max-cost-usd <n>` | float | — | Hard execution budget: max estimated cost in USD (requires configured per-million prices — see [CONFIG.md → limits](CONFIG.md#execution-budgets-limits)). Budget exhaustion exits with code 4 |
| `--tool <name>` | string | — | Enable a specific tool for the LLM (repeatable). Highest-priority layer for the tool whitelist. |
| `--no-tool <name>` | string | — | Disable a specific tool for the LLM (repeatable). Merges with lower-priority disabled lists. |
| `--system <prompt>` | string | built-in | Override system prompt |
| `--ctx <files>` / `-c` | string | — | Attach comma-separated files as context blocks |
| `--guard-provider <local|piguard>` | string | `local` | Prompt-injection guard provider |
| `--guard-url <url>` | string | — | Guard sidecar single-text endpoint |
| `--guard-batch-url <url>` | string | — | Guard sidecar batch endpoint |
| `--guard-long-url <url>` | string | — | Guard sidecar long-text endpoint |
| `--guard-socket-path <path>` | string | — | Guard sidecar Unix socket path |
| `--guard-threshold <score>` | float | `0.9` | Injection score threshold |
| `--guard-timeout <seconds>` | int | `1` | Guard sidecar request timeout |
| `--guard-fallback` / `--guard-no-fallback` | bool | `true` | Fall back to local scan if sidecar fails |
| `--guard-scan-memory` / `--guard-no-scan-memory` | bool | `true` | Guard legacy/Extended Memory surfaces |
| `--guard-scan-system-prompt` / `--guard-no-scan-system-prompt` | bool | `true` | Guard system-prompt sources |
| `--guard-scan-mcp` / `--guard-no-scan-mcp` | bool | `true` | Guard MCP tool descriptions |
| `--guard-scan-skills` / `--guard-no-scan-skills` | bool | `false` | Guard skill bodies (load time and import) |
| `--guard-scan-tool-outputs` / `--guard-no-scan-tool-outputs` | bool | `false` | Guard external tool outputs (warning-only) |
| `--guard-scan-telegram` / `--guard-no-scan-telegram` | bool | `false` | Guard Telegram captions/transcripts |

## Execution budgets

`odek run` supports hard execution budgets (odek-extension/v1): wall-clock runtime, total tool calls, cumulative input/output tokens, and estimated cost. Sources: the `limits` section of `~/.odek/config.json` (a project `./odek.json` may only *lower* them — see [CONFIG.md → limits](CONFIG.md#execution-budgets-limits)) and the five `--max-*` flags above. There is no `ODEK_*` env-var layer for limits.

Enforcement points: runtime is checked before every LLM call and around the tool batch (a deadline context cancels context-aware tools when remaining wall-clock budget elapses); token totals and estimated cost after every LLM response; tool-call count before each batch is scheduled — overflow calls in a batch that would exceed the cap are skipped rather than discarding the whole plan.

On exhaustion odek:

1. emits a `budget_exceeded` runtime event (`limit_name`, `observed`, `limit`) — visible via `--events-jsonl`,
2. persists the latest safe session state (when `--session` is active),
3. returns a typed budget error naming the limit, observed value, and maximum, and exits with code **4**.

A partial-progress summary is produced only when the tool-call budget fired and the other budgets still have headroom. The marker names which budget fired: `[Execution budget reached — partial summary]` (tool-call/token/cost budget), `[Time budget reached — partial summary]` (wall-clock runtime), and `[Iteration budget reached — partial summary]` (iteration cap exhausted — the engine makes one final tool-less call for the summary instead of discarding progress).

Cost enforcement is active only when `max_cost_usd` **and** both per-million prices (`input_cost_per_million_usd`, `output_cost_per_million_usd`) are configured; otherwise a stderr warning is printed and the token budgets stay active. odek never hard-codes provider prices.

**Current limitation:** budgets apply to `odek run`, `odek continue` and `odek subagent` only — not the REPL, `serve`, or Telegram.

## Exit codes

| Code | Meaning | Commands |
|------|---------|----------|
| `0` | Success | all |
| `1` | Task/model/tool error | all |
| `2` | Overall timeout (killed by parent/context, or the wall-clock budget fired and the sub-agent concluded with a `partial` time-budget report) | `subagent` |
| `3` | Setup/contract error | `subagent` |
| `4` | Execution budget exhausted (typed `budget.Error`) | `run`, `subagent` |

## File attachments

Attach files to any task prompt to provide the agent with context — no tool calls needed. File content is injected as **context blocks** before the prompt.

### `--ctx` / `-c` (CLI)

```bash
# Single file
odek run --ctx data.csv "analyze this"

# Multiple files (comma-separated)
odek run --ctx main.go,lib.go "compare these files"

# Short flag
odek run -c config.json "validate"

# With session persistence
odek run --session --ctx schema.sql "design the migration"
```

### `@file` inline references

Reference files directly in the task text — works in `odek run`, `odek continue`, REPL, the terminal interface, and Web UI:

```bash
odek run "@README.md summarize this project"
odek run --session "@auth.go review the security"
odek continue --id 20260518-abc123 "@auth.go now add rate limiting"
```

A reference ends at whitespace, a closing `)`, `]` or `}`, or a `,` or `;`. Sentence punctuation at the end of the token (`.`, `?`, `!`, `:`) is not part of the path, so `review @main.go.` references `main.go`.

When `@ref` resolution fails (file not found), the reference is left as-is in the prompt.

`@` references expand without an approval step, so protected paths are refused ("is a protected path and cannot be referenced") and hidden from completion: odek's trust anchors under `~/.odek`; home credential locations (`~/.ssh`, `~/.gnupg`, `~/.aws`, `~/.kube`, `~/.azure`, the credential files and tool directories under `~/.config` (gcloud, gh, hub, rclone, github-copilot, op, ...), `~/.docker/config.json`, `~/.cargo/credentials`, `~/.gem/credentials`, `~/.terraform.d/credentials.tfrc.json`, `~/.password-store`, `~/.gitconfig`, `~/.netrc`, `~/.npmrc`, `~/.pypirc`, `~/.pgpass`, `~/.my.cnf`, `~/.git-credentials`, `~/.vault-token`), shell rc and history files; credential-shaped file names anywhere (`.env` files other than examples, `*.pem`, key material such as `server.key`, `id_rsa`, credential files); and system secret files such as `/etc/shadow`. See [SECURITY.md](SECURITY.md).

### Terminal interface

In `odek`: `/attach path`, `ctrl+v` for an image in the clipboard, `/screenshot`, or drop a file on the terminal. See [TUI.md](TUI.md#files-images-and-screenshots).

### Web UI

In `odek serve`:
- **Paperclip button** next to the input to pick files
- **Drag-and-drop** files onto the chat area
- **Attached file chips** show filename, size, and a remove button
- **`@` autocomplete** dropdown for files and sessions
- 5 MB per file, 10 MB total per prompt

### Implementation

Files are read client-side in the Web UI and server-side in the CLI through `enrichTask()` in the `cmd/odek/refs.go` package. The `resource` package handles resolution: file content is wrapped in `--- filename ---` / `--- end filename ---` markers and prepended to the task.

### Sandbox file injection

When `--sandbox` is active, `--ctx` files are automatically **copied into the sandbox container** via `docker cp`, placed at `/workspace/<relative-path>`. Files outside the working directory use their basename. This means the agent can use tools (`read_file`, `shell cat`, `patch`) on the same files it sees in context — no "content visible but file doesn't exist" gap. Directories and missing files are silently skipped.

## Shell tool schema

```json
{
  "command": "rm -rf /var/log",
  "description": "Clear stale nginx logs before restarting"
}
```

## `delegate_tasks` tool schema

Spawn focused sub-agents. Each task carries parent-side trust signals:

```json
{
  "tasks": [
    {
      "goal": "Find and fix the failing test",
      "context": "The test in internal/foo/bar_test.go started failing after commit abc123.",
      "guidance": "Use grep and go test only; do not edit files outside internal/foo.",
      "trust_level": "untrusted",
      "max_risk": "local_write"
    }
  ]
}
```

- `trust_level`: `"untrusted"` (default when omitted) or `"trusted"`. **Every** sub-agent runs non-interactive (`non_interactive: deny` is forced — trusted ones never prompt either). Untrusted tasks additionally deny `destructive`, `code_execution`, `install`, `system_write`, `persistence`, `unread_exec`, `network_egress`, `network_upload`, `unknown`, and `blocked`.
- `max_risk`: highest risk class the sub-agent may execute. Anything ranked above it is forced to `deny`. Order: `safe` < `local_write` < `install` < `network_egress` < `network_upload` < `code_execution` < `system_write` < `persistence` < `unknown` < `destructive` < `blocked` — so `max_risk: "network_egress"` allows fetches but not uploads or code execution.
- **Trust is non-increasing downward**: the delegate tool stamps the parent's own effective trust into the task (`parent_trust`), and the child runs at `min(parent_trust, trust_level)`. A task tree rooted in untrusted content cannot spawn trusted children.
- **Sub-agents never prompt for approvals.** Every sub-agent runs non-interactive — prompt-class operations are denied even for trusted sub-agents; the operator `allowlist` (exact pre-approved invocations) is the only path to prompt-class operations. Denied operations are reported in the result's `denials` array (`{tool, class, reason}`, capped at 20 with `denials_total` carrying the full count) and surfaced as `subagent_denied` runtime events, so the parent can adapt or escalate instead of failing blind.

MCP servers are not loaded into untrusted sub-agents, because MCP tool adapters do not perform their own danger classification.

## Dangerous operations

When running without `--sandbox`, odek classifies every shell command by risk and prompts for high-risk operations:

| Class | Default | Examples |
|-------|---------|----------|
| 🟢 safe | allow | `ls`, `cat`, `grep`, `go build`, `command -v tool`, `git status` in an unarmed repository |
| 🟡 local_write | allow | `rm file`, `mv`, `echo > file`, writes below your own home |
| 🟠 install | **prompt** | `npm install`, `pip install`, `go install <path>` |
| 🔴 network_egress | **allow** | `curl`, `wget`, `git push origin main`, `ssh host cmd`, `scp host:f .`, `gh pr list` (set `"network_egress": "prompt"` to gate every fetch) |
| 🔴 network_upload | **prompt** | local content leaving or a channel opening: `curl -d @file`, `curl -T`, `curl -u`, `curl -X POST`, `scp file host:`, `rsync src/ host:dst`, `cat f \| nc host`, `ssh -L`/`-R`, `nc -l`. Also carries `network_egress` |
| 🔴 code_execution | **prompt** | `curl url \| bash`, `eval`, `bash -c`, `node -e`, `go run`; `git commit`/`checkout`/`merge`/… only when the repository has an executable hook, `core.hooksPath`, a filter/diff/merge driver or similar |
| 🟠 system_write | **prompt** | `sudo`, writes to `/etc/`, `~/.ssh`, `~/.odek`, `chmod -R 777 /`, `git reset --hard`, `git clean -fdx`, force pushes, `env` / bare `export` dumps, reading `$API_TOKEN`-style variables or credential files (`.env`, `*.pem`, `id_*`, `.netrc`) |
| 🟠 unread_exec | **prompt** | executing a script whose contents were not read this session |
| 🟠 persistence | **prompt** | writes to shell profiles, git hooks, CI workflows, cron/systemd |
| 🔴 unknown | **deny** | any command whose program name isn't recognised; MCP tools (`<server>__<tool>`); pipe-fed `xargs <verb>` whose stdin payload isn't statically determinable; unterminated quotes or constructs; any command over 64 KiB |
| 🔴 destructive | **deny** | `rm -rf ~/x`, `find -delete`, `dd of=/dev/sda`, `mkfs` |
| ⬛ blocked | **deny** | Fork bombs and other hard-coded malicious shapes |

Rows are in severity order, lowest to highest. A command carries every class it triggers, so
`curl -d @f host` is judged as both an upload and an egress and the stricter action wins. Compound
commands (loops, conditionals, `case`, groups, functions, here-documents, `$((…))`) are parsed and
every simple command inside is classified, so they prompt only for what they actually run.

odek **fails closed**: a command or MCP tool whose name matches no known-safe or known-dangerous
pattern is classified `unknown` and denied by default. Permit a specific tool by adding
its exact invocation to `allowlist`, or soften the class with `"unknown": "prompt"`.

The approval prompt shows the command with control characters, escape sequences, bidi overrides and
invisible characters rendered as visible escapes (`\x1b`, `\u202e`), so what you read is what runs; a
multi-line command is shown with its continuation lines indented, and an over-long one keeps its head
and tail around an explicit `…[N more bytes]` marker. It accepts:

- `A` — Approve once
- `D` — Deny (returns error to agent)
- `T` — Trust all commands of this class for this session (not offered for `destructive`, `blocked`,
  `unknown`, `persistence`, `unread_exec`, or a multi-tool batch; approving the same class three times
  in a minute switches to a type-`approve` prompt with a pause)
- `?` — Show full context

Configurable via the `dangerous` section in `~/.odek/config.json` (operator-only; `./odek.json` is ignored with a warning):

```json
{
  "dangerous": {
    "non_interactive": "read_only",
    "classes": {
      "destructive": "prompt",
      "network_egress": "prompt"
    },
    "allowlist": ["git push origin main"],
    "denylist": ["rm -rf /"]
  }
}
```

`allowlist` entries match the whole command line exactly. `denylist` entries are token prefixes tried at every command position (pipe stages, `&&` chains, wrappers, `bash -c` payloads, substitutions, with a tool's global options such as `git -C dir` stripped and statically known variables resolved), so `rm -rf /` no longer matches `rm -rf /tmp` and `rm -fr /` needs its own entry; see [CONFIG.md](CONFIG.md#denylist-matching).

Valid `non_interactive` values are `"read_only"` (built-in default: shell commands classified `safe` and native read tools proceed; writes/exec/egress deny), `"deny"` (block all prompted operations), and `"allow"` (run everything). Anything else — including the previously accepted `"prompt"` — is rejected at load time with a warning and treated as `"deny"`.

See [docs/SECURITY.md](SECURITY.md) for details.

## Skills

The **skills system** provides just-in-time domain knowledge to the agent. Skills are SKILL.md files
with YAML frontmatter that define trigger keywords, quality metadata, and markdown body content.

### How skills work

1. Skills are stored in `~/.odek/skills/<name>/SKILL.md` (user-global) or `./.odek/skills/<name>/SKILL.md` (project). Names are at most 64 characters of letters, combining marks, digits, single spaces and `- _ . : + # @ ( ) ' &`; a SKILL.md with another name is skipped with a logged warning. When two directories hold a skill of the same name, a trusted copy wins over one pending review (an unpromoted project skill, or an imported or flagged one); otherwise the project copy is scanned first and wins
2. A names-only catalog (promoted: name + one-line description; skills pending review are only counted, never named) is appended to the first system block so the model can see what exists without busting the prompt-cache prefix
3. Skills with `auto_load: true` are injected into the system prompt on start
4. Lazy skills are loaded on demand when the user's own words match their trigger keywords (topic × action; attachments, `@`-references and other untrusted-wrapped content never trigger a skill — except that a Telegram voice transcript or photo/document caption the user sent, which the message wraps, is matched as the user's words, a forwarded one never — and a message longer than 2000 characters is matched on its first and last 1000), and rematched against remaining plan step titles after `plan(create)` — titles only, not notes. Load a body with `skill_load`.

### Skill commands

```bash
# List all skills
odek skill list

# View a skill's full content
odek skill view docker-build

# Delete a skill
odek skill delete docker-build

# Promote a tainted skill so it can trigger-load.
# Skills derived from sessions that ingested untrusted content
# (browser fetch, file outside CWD, MCP response, audio) are
# saved with NeedsReview=true and pinned to the Lazy set.
# Review the body first, then promote.
odek skill view my-skill
odek skill promote my-skill

# When several files carry the name, inspect and promote one by path.
odek skill view --path .odek/skills/my-skill/SKILL.md
odek skill promote --path .odek/skills/my-skill/SKILL.md --force

# Import a skill from a file or URL
odek skill import ./skills/my-skill.md
odek skill import https://example.com/skills/deploy.md

# Import with flags
odek skill import https://example.com/skills/deploy.md --basic   # skip LLM risk assessment
odek skill import https://example.com/skills/deploy.md --yes     # auto-approve (scripting)
```

### Skill file format

```yaml
---
name: docker-build
description: Build and optimize Docker images
version: 1.0.0
author: odek
odek:
  trigger:
    topic: docker container image
    action: build optimize
  auto_load: false
  quality: verified
---
## Overview

Procedure for building optimized Docker images.

## Step-by-Step

1. Write a `.dockerignore` file
2. Use multi-stage builds
3. Run `docker build -t <name> .`

## Common Pitfalls

- Forgetting `.dockerignore` leads to large build contexts
- Not pinning base image versions causes build drift

## Verification

- `docker build` exits with code 0
- `docker images` shows the new image
```

## Sandbox flags

| Flag | Default | Description |
|------|---------|-------------|
| `--sandbox-image <img>` | pinned `alpine:3.22` digest | Docker image |
| `--sandbox-network <mode>` | `none` | Network: `none`/`bridge`. Any other value (`host`, `container:…`, a network name) stops the run with a configuration error; `ODEK_SANDBOX_NETWORK_LENIENT=1` downgrades it to `none` instead. |
| `--sandbox-networks <list>` | — | Attach existing user-defined Docker networks (comma-separated; local bridge networks only, at most 8). Replaces `none`. See [SANDBOXING.md](SANDBOXING.md#network-modes) |
| `--sandbox-compose <project>` | — | Attach every network of a running Compose project, found by its `com.docker.compose.project` label |
| `--sandbox-pids-limit <n>` | `4096` | Process limit inside the container |
| `--sandbox-readonly` | false | Mount working directory read-only |
| `--sandbox-memory <s>` | — | Memory limit (e.g. `512m`, `2g`) |
| `--sandbox-cpus <n>` | — | CPU limit (e.g. `0.5`, `2`) |
| `--sandbox-user <s>` | — | Run as user (`uid:gid`) |
| `--no-sandbox` | — | Disable the default-on sandbox for `run` / `repl` / `serve` (same as `ODEK_NO_SANDBOX=1`). Prints a warning unless `ODEK_SUPPRESS_SANDBOX_WARNING=1`. `odek continue` does **not** accept this flag. |

`odek`, `odek run`, `repl`, and `serve` default the sandbox **on**. `odek continue` pins the session's stored sandbox bit (it does not inherit a new default-on). To override that pin, set `ODEK_SANDBOX=false` or `"sandbox": false` in **trusted** config (`~/.odek/config.json`) — those mark the policy explicit *before* the pin. `ODEK_NO_SANDBOX=1` does **not** override a sandboxed session on continue (it is only consulted when nothing has set `SandboxExplicit`). `odek continue` does not accept `--no-sandbox`, and project `./odek.json` `"sandbox": false` is ignored. `odek mcp` is opt-in (`--sandbox`). `odek serve` hard-fails if Docker is missing. `run` / `repl` implicit default-on degrades loudly to unsandboxed unless `ODEK_REQUIRE_SANDBOX=1`. A sandboxed `continue` is an explicit want, so a missing Docker is fatal.

**Project-level sandbox approval:** if `./odek.json` sets `sandbox_env`, `sandbox_image`, `sandbox_network`, `sandbox_networks`, `sandbox_compose_project`, `sandbox_pids_limit`, or `sandbox_volumes`, odek prompts for approval before applying them. In CI or scripted invocations, set `ODEK_APPROVE_PROJECT_SANDBOX=1` to auto-approve, or place sandbox config in `~/.odek/config.json` / `ODEK_*` env vars / CLI flags instead, which do not require approval.

## Audit log

`odek audit` reads the per-session prompt-injection audit log written under `<sessions>/audit/<id>.json`. Every time the agent ingests externally-sourced content (browser fetch, file read, MCP tool response, audio transcript) the log records:

- the source (URL / path / `mcp:<server>:<tool>`)
- a 16-hex SHA-256 prefix of the content
- the turn it landed on

After each turn, odek runs a divergence heuristic and sets `suspicious_divergence=true` when the agent ingested untrusted content **and** its actions or final response reference resources that either (a) did not appear in the user's preceding message, or (b) were introduced by the untrusted content itself. This catches classic prompt injection, response-only exfiltration, and reused-resource injection. Resources are URLs, absolute paths, file/domain-like tokens, and bare IPv4 / bracketed IPv6 addresses (the `nc`/`ssh` exfiltration targets that have no scheme or domain).

```bash
odek audit --list
# Session                Ingests  Turns  Suspicious  First-Ingest-Source
# 20260527-a1b2c3            12      4           1   https://example.com/blog
# 20260527-d4e5f6             3      2           0   /tmp/spec.md

odek audit 20260527-a1b2c3
# JSON: { "session_id": "...", "ingests": [...], "turns": [...] }

odek audit 20260527-a1b2c3 | jq '.turns[] | select(.suspicious_divergence)'
```

The audit log is local-only — nothing in odek transmits it.

See [SECURITY.md](SECURITY.md) for the full threat model.

## Init flags

| Flag | Description |
|------|-------------|
| `--global`, `-g` | Create global config at `~/.odek/config.json` |
| `--local`, `-l` | Create project config at `./odek.json` |
| `--force`, `-f` | Overwrite existing file without prompting |

## Background commands

Headless `odek run` is one run, one session, one process: background jobs
started with `bg_start` are killed when the run ends (including budget
exhaustion). Cross-turn scenarios — start a dev server in one turn, curl it
in the next — belong on the interactive surfaces (repl, serve, telegram),
where jobs are scoped to the session and killed when the session or the
process ends. `--events-jsonl` includes `bg_started`/`bg_exited` events
(command content is hashed, never included). `/jobs` lists live jobs in the
REPL.

## Examples

```bash
# Quick task (single-shot, no session saved)
odek run "How many Go files in this project?"

# Save as session for follow-up
odek run --session "Refactor the auth module"

# Continue a session
odek continue "Now add error handling to the refactored auth"

# Continue a specific session by ID
odek continue --id 20260518-abc123 "Add unit tests"

# List all sessions
odek session list

# Show latest session transcript
odek session show

# Show a specific session
odek session show 20260518-abc123

# Trim session to last 10 messages (preserves system prompt)
odek session trim 20260518-abc123 10

# Delete sessions older than 30 days
odek session cleanup 30

# Wipe all sessions
odek session cleanup 0

# Sweep all expired storage (sessions, audit, plans, log rotation)
odek cleanup

# Preview the sweep without deleting anything
odek cleanup --dry-run

# OpenAI
odek run --provider openai --model gpt-4o "Explain this code"

# Sandboxed execution
odek run --sandbox "npm test"

# Custom sandbox image
odek run --sandbox --sandbox-image node:20-alpine "node --version"

# Reach services of a running Compose project (redis, postgres, …) by name
docker compose up -d
odek run --sandbox --sandbox-compose myapp "run the integration tests"

# Interactive REPL with sandbox
odek repl --sandbox --model deepseek-v4-pro

# Sandbox REPL with custom image and no network
odek repl --sandbox --sandbox-image node:20-alpine --sandbox-network none

# Resume a sandboxed session in REPL mode
odek repl --id 20260518-abc123

# Custom system prompt
odek run --system "You are a Go expert. Answer with code only." "Write HTTP server"

# Simple one-shot run
odek run "Set up CI with GitHub Actions"

# File attachments
odek run --ctx go.mod "check go version"
odek run -c main.go,util.go "refactor both files"
odek run "&#64;schema.sql design a migration plan"

# Bounded run with event stream + external ref (CI orchestration)
odek run --session --events-jsonl /tmp/odek-events.jsonl \
  --max-runtime 300 --max-tool-calls 50 --max-cost-usd 0.25 \
  --external-ref ci-run=https://ci.example.test/runs/4821 \
  "Summarize the failing tests in this repo"

# Cron integration: deliver agent result to Telegram
odek run --deliver "Daily weather forecast for Berlin"
odek run --deliver "Check the CI pipeline status"

# Systemd cron example (crontab -e):
# */5 * * * * /usr/local/bin/odek run "Say hello" --deliver >> /tmp/odek-cron.log 2>&1
```

## Config priority

Config sources from lowest to highest priority:

```
1.  ~/.odek/secrets.env    ← API keys (never committed)
2.  ~/.odek/config.json    ← Global defaults
3.  ./odek.json            ← Project overrides (untrusted; sensitive sections ignored)
4.  ODEK_* env vars        ← Runtime overrides
5.  CLI flags              ← Explicit invocation (highest)
```

See [Configuration](CONFIG.md) for details.
