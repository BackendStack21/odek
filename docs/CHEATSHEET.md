# odek Cheat Sheet

## CLI Quick Reference

```bash
odek --version                       # Version (aliases: `odek version`, `-v`)
odek run "build a REST API"          # Single-shot task
odek run --ctx schema.sql "query"     # Single-shot with file context
odek run -c main.go,lib.go "compare"  # Multiple files via short flag
odek repl                            # Interactive session
odek repl --id <uuid>                # Resume session
odek                                 # full-screen terminal interface (docs/TUI.md)
odek serve                           # Web UI (http://127.0.0.1:8080)
odek serve --open                    # Web UI + auto-open browser
odek subagent --goal "review auth"   # Spawn subagent
odek mcp                             # Expose tools via MCP stdio
odek telegram                        # Telegram bot (also hosts the scheduler)

# Scheduled tasks (native cron — see docs/SCHEDULES.md)
odek schedule add --cron "0 9 * * 1-5" --deliver telegram "stand-up nudge"
odek schedule list                   # List jobs (id, next fire, last status)
odek schedule next "*/15 * * * *"    # Preview upcoming fire times
odek schedule daemon                 # Run the scheduler headless

# Memory management (see docs/MEMORY.md, docs/EXTENDED_MEMORY.md)
odek memory list [--all]             # Episodes pending review; --all: every episode with its state
odek memory promote <session-id>...  # Approve pending episodes for recall
odek memory discard <session-id>...  # Delete pending episodes
odek memory facts [user|env]         # Show the fact files (add/replace/remove edit them)
odek memory extended stats           # Extended-memory store + persisted index statistics
odek memory extended prune --dry-run # Expired ephemeral atoms, orphan chunks (drop --dry-run to delete)
odek memory extended triage <regexp> # Find live atoms by pattern (--quarantine moves them for review)
odek memory extended pending         # List pending user-model inferences
odek memory extended confirm <id>    # Apply a pending inference
odek memory extended forget <id>     # Delete an atom

# Sandbox (ON by default for run/repl/serve; continue pins — see Sandbox section)
odek run --sandbox "build safely"     # Explicit: hard-fails if Docker is unavailable
odek run --no-sandbox "quick task"    # Explicit opt-out
odek serve --sandbox --sandbox-readonly --sandbox-network none
odek repl --sandbox --sandbox-image python:3.12

# Auditable event stream (odek.event/v1 JSONL)
odek run --session --events-jsonl events.jsonl "task"              # call_id + args_summary per tool call
odek run --events-jsonl events.jsonl --events-include-args "task"  # + raw (redacted) args, for incident review
```

> **Strict flags:** unknown flags are a hard error — they are never folded
> into the task text. If the task itself starts with `-`, pass it after an
> explicit `--` separator: `odek run -- "-dash-prefixed task"`.


## Configuration (odek.json / ~/.odek/config.json)

```json
{
  "model": "deepseek-v4-flash",
  "max_iterations": 30,
  "sandbox": true,
  "sandbox_image": "alpine:latest",
  "sandbox_network": "none",
  "max_concurrency": 3,

  "skills": {
    "max_auto_load": 5
  },

  "memory": {
    "enabled": true,
    "facts_limit_user": 1500,
    "facts_limit_env": 2500,
    "merge_on_write": true,
    "merge_threshold": 0.7,
    "add_threshold": 0.3
  },

  "dangerous": {
    "non_interactive": "read_only",
    "classes": {
      "persistence": "prompt",
      "unread_exec": "prompt"
    }
  },

  "mcp_servers": {
    "playwright": {
      "command": "npx",
      "args": ["@playwright/mcp"]
    }
  }
}
```

Priority: `~/.odek/secrets.env` ← `~/.odek/config.json` ← `./odek.json` ← `ODEK_*` env ← CLI flags. (The `dangerous` section is operator-only: a project `./odek.json` cannot set it, so a cloned repo can't lower its own guardrails.)

### Risk Classes & Approvals

Every shell command and file write is danger-classified; per-class action is allow / prompt / deny (default below, override via `dangerous.classes`):

| Class | Default | Covers |
|-------|---------|--------|
| `safe` | allow | reads, `ls`, `cat`, `grep`, `command -v`, ordinary git verbs in an unarmed repo |
| `local_write` | allow | workspace writes, writes below your own home |
| `install` | prompt | `pip install`, `npm install`, … |
| `network_egress` | **allow** | `curl`, `wget`, `git push origin main`, browser (set `prompt` to gate every fetch) |
| `network_upload` | prompt | local content leaving or a channel opening: `curl -d @f`/`-T`/`-u`/`-X POST`, `scp f host:`, `rsync src/ host:`, `cat f \| nc`, `ssh -L`/`-R`, `nc -l` (also carries `network_egress`) |
| `code_execution` | prompt | `bash -c`, `source`, pipe-to-shell, `go run`; `git commit`/`checkout`/… only in a repo armed with hooks, drivers or `core.hooksPath` |
| `system_write` | prompt | `/etc`, `~/.ssh`, `~/.odek` trust anchors, `git reset --hard`, env dumps, secret reads |
| `unread_exec` | prompt | executing a script whose contents were not read this session |
| `persistence` | prompt | deferred-execution writes: shell profiles, `.envrc`, git hooks, CI workflows, cron/systemd/launchd, lifecycle scripts |
| `unknown` / `destructive` / `blocked` | deny | unrecognised verbs and anything over 64 KiB; `rm -rf ~/x`, wipe verbs; fork bombs |

Rows are in severity order; the strictest class a command triggers wins. Sub-agent `max_risk` uses the same order (`safe` < `local_write` < `install` < `network_egress` < `network_upload` < `code_execution` < `system_write` < `persistence` < `unknown` < `destructive` < `blocked`).

- **Now prompts** (used to pass): uploads and listeners (`curl -d @f`, `scp f host:`, `nc -l`), reading secrets (`$API_TOKEN`, `${!v}`, `cat .env`, `*.pem`, `id_*`, `.netrc`), env dumps incl. bare `export`/`declare`, `export PATH=…`/`LD_PRELOAD=…`, and unread scripts fed through pipes or `-f` options.
- **No longer prompts**: ordinary git verbs (`status`, `add`, `commit`, `checkout`, `merge`) in an unarmed repo, `command -v tool`, loops and conditionals, here-documents, `$((…))` arithmetic.
- **Denylist** entries are token prefixes tried at every command position (chains, pipes, wrappers, `-c` payloads, substitutions; `git -C dir` global options stripped; known variables resolved). `rm -rf /` no longer matches `rm -rf /tmp`, and `rm -fr /` is a separate entry.
- **Headless default is `non_interactive: "read_only"`** — `safe` shell commands and native read tools proceed without a TTY; writes/exec/egress fail closed. `"deny"` blocks everything prompted; `"allow"` runs everything. An invalid explicit value fails closed to `deny`.
- **Approval prompts** show the command with control, escape and bidi characters escaped; continuation lines are indented.
- **Trust shortcuts never apply** to `persistence`, `unread_exec`, `destructive`, `blocked`, `unknown`, or a multi-tool batch — each write/script is reviewed individually.
- Reads of CI workflows / hook files stay frictionless; only **writes** escalate to `persistence`. A full-file `read_file` (or authoring the content yourself) satisfies the `unread_exec` gate; a partial or failed read licenses nothing.

### Audio Transcription
- **`transcribe`** tool uses local whisper.cpp CLI — no cloud APIs
- Model files cached in `~/.odek/whisper/models/ggml-<model>.bin` (default: `tiny`, ~75 MB)
- Configure via `transcription` section in config:

```json
{
  "transcription": {
    "model": "tiny",
    "language": "en",
    "auto_transcribe": true,
    "models_dir": "~/.odek/whisper/models",
    "binary_path": "/usr/local/bin/whisper"
  }
}
```

Settings: `model` (tiny/base/small/medium), `language` (ISO code, empty=auto), `auto_transcribe` (Telegram voice → text, default false), `models_dir` (model directory), `binary_path` (whisper binary path).

### Image & Video Understanding
- **`vision`** tool uses local MiniCPM-V 4.6 (1.3B) via `llama-mtmd-cli` — no cloud APIs
- Accepts images (JPEG, PNG, GIF, WebP, BMP) and videos (MP4, MOV, AVI, MKV, WebM)
- Videos are sampled into evenly-spaced frames with ffmpeg; all frames analysed in one call
- Model files: `model.gguf` (~529 MB, Q4\_K\_M) + `mmproj.gguf` (~1.1 GB) — bundled in the Docker image at `/usr/local/share/minicpm-v/models/`
- **Telegram photos auto-describe** (`auto_describe`, default off; on in the Docker configs): a received photo is run through the vision model first to extract a description, then the agent answers using it. Any caption you send with the photo becomes your request and focuses the extraction.
- Configure via `vision` section in config:

```json
{
  "vision": {
    "auto_describe": true,
    "models_dir": "~/.odek/minicpm-v/models",
    "binary_path": "/usr/local/bin/llama-mtmd-cli",
    "video_frames": 8
  }
}
```

Settings: `auto_describe` (Telegram photo → description before the agent answers, default false), `models_dir` (dir with `model.gguf` + `mmproj.gguf`), `binary_path` (llama-mtmd-cli path), `video_frames` (frames to sample from video, default 8).

### Web Search
- **`web_search`** tool queries a self-hosted **SearXNG** metasearch instance — no cloud search API, no keys
- Returns ranked results (title, url, snippet, engine) + direct answers; results are wrapped as untrusted content
- The agent then fetches page content with `browser`; `http_request` checks status and size only
- **Registered only when `web_search.base_url` is set.** The Docker compose setup runs a SearXNG sidecar and sets it automatically; outside Docker, run SearXNG yourself and point `base_url` at it
- Gated as `network_egress` (allowed by default; prompts only if you set `network_egress` to `prompt`) — the backend URL is fixed config, so there is no SSRF surface
- Configure via `web_search` section:

```json
{
  "web_search": {
    "base_url": "http://searxng:8080",
    "categories": "general",
    "language": "en",
    "max_results": 10,
    "timeout_seconds": 15
  }
}
```

Settings: `base_url` (SearXNG instance; empty = tool disabled), `categories` (optional SearXNG categories), `language` (optional language code), `max_results` (default 10), `timeout_seconds` (default 15).

**Run SearXNG standalone (outside the bundled Compose):** the only non-default
requirement is enabling the JSON API — SearXNG ships HTML-only, so a stock
instance returns HTTP 403 for `format=json`. Reuse the repo's ready-made minimal
config (`docker/searxng/settings.yml` — JSON API on, anti-bot limiter off so no
Redis/Valkey is needed). Run from the **repo root** so the relative volume path
resolves (the image tag matches the one pinned in `docker/docker-compose.yml`):

```bash
docker run -d --name searxng -p 8888:8080 \
  -e SEARXNG_SECRET="$(openssl rand -hex 32)" \
  -v "$PWD/docker/searxng/settings.yml:/etc/searxng/settings.yml:ro" \
  searxng/searxng:2026.6.8-f3fab143b
```

Then point odek at it in global `~/.odek/config.json` (`web_search` in `./odek.json` is ignored):

```json
{ "web_search": { "base_url": "http://127.0.0.1:8888" } }
```

If you bring your own `settings.yml`, the two settings that matter are
`search.formats: [html, json]` (enables the API) and, for a private single-user
instance, `server.limiter: false` (drops the Redis/Valkey dependency).

## Memory System Architecture

### Three Tiers

```
~/.odek/memory/
├── user.md                → User profile (default cap: 4,000 chars)
├── env.md                 → Environment facts (default cap: 8,000 chars)
├── <session-id>.md        → LLM-extracted session summaries (episodes)
├── index.json             → Episode metadata (turns, preview, provenance)
├── episodes_vectors.gob   → Persisted episode vector index (+ embedder, meta)
└── extended/              → Extended Memory atoms
```

### Durability Model

| Component | Persists? | Source of truth |
|-----------|-----------|-----------------|
| Fact text (user.md, env.md) | ✅ Plain markdown | The text is the durable state |
| Episode summaries | ✅ Markdown files | Durable |
| Episode index | ✅ JSON | Durable |
| go-vector RP embeddings | ❌ Ephemeral | Rebuilt from text via `Fit()` |

**Key insight:** go-vector `RandomProjections` is stateless. `Fit(corpus)` builds vocabulary deterministically — same text → same embeddings. Rebuilt on every fact mutation. No persistent state to save or restore.

**Restart flow:**
1. Fact text loads from disk
2. MergeDetector starts empty
3. First mutation calls `Fit()` with all persisted facts → full merge protection
4. Until then, `Classify()` returns `"nobody"` → entry added directly (no merge check — optimization, not correctness)

### Merge-on-Write (go-vector)

```
RP.embed(newEntry) → cosine similarity vs each existing entry

  cos > 0.7  ─────→ simple merge (no LLM — substring or concatenation)
  cos < 0.3  ─────→ auto-add
  0.3–0.7   ─────→ auto-add (deferred to session-end consolidation)
```

AddFact makes zero LLM calls. Near-duplicate dedup happens at session end
via background consolidation (`consolidate_on_end`, default true).

### Memory Tool

Single `memory` tool, 16 actions: `add`, `replace`, `remove`, `consolidate`, `read`, `search`, `view`, `stats`, `add_atom`, `search_atoms`, `forget_atom`, `pin_atom`, `list_quarantine`, `list_pending_review`, `confirm_pending_review`, `reject_pending_review`. Targets: `user` or `env`. Facts are frozen in system prompt at session start — live writes appear next session.

## Subagents

```bash
# Spawn from CLI
odek subagent --goal "audit security" --context "repo in /workspace"

# From agent tool
delegate_tasks tasks=[{goal: "task A", context: "..."}, {goal: "task B"}]
```

- Max 8 tasks per `delegate_tasks` call
- Max concurrency: configurable via `max_concurrency` / `ODEK_MAX_CONCURRENCY` (default 3)
- 30m default timeout per subagent (hard max 30m)
- Subagents get read-only fact snapshot, no `memory` tool
- Results collated into summary, returned to calling agent

## Sandbox

**On by default** for `odek` / `odek run` / `odek repl` / `odek serve` — the container is the control for "agent ran attacker-controlled code", so isolation is what you get unless you deliberately give it up.

```bash
odek run "install deps"                        # default-on: sandboxed when Docker is up
odek run --sandbox --sandbox-image node:20 "install deps"   # explicit: hard-fails without Docker
odek run --no-sandbox "quick task"             # explicit opt-out (same as ODEK_NO_SANDBOX=1)
odek serve --sandbox --sandbox-readonly --sandbox-network none
odek repl --sandbox --sandbox-memory 2g --sandbox-cpus 2
```

- **Implicit default + Docker unavailable** (or unapproved project `Dockerfile.odek`) → degrades to unsandboxed with a loud notice, instead of breaking Docker-less machines.
- **`ODEK_REQUIRE_SANDBOX=1`** → any unsandboxed outcome is fatal, including explicit opt-outs (the hard constraint outranks contradictory flags).
- `odek continue` pins the session's original sandbox posture — no mid-conversation containment flips. It does not accept `--no-sandbox`; override with `ODEK_SANDBOX=false` / trusted `"sandbox": false`. `ODEK_NO_SANDBOX=1` does not override the pin.

Flags (`run` / `repl` / `serve`): `--sandbox`, `--no-sandbox`, `--sandbox-image`, `--sandbox-network`, `--sandbox-readonly`, `--sandbox-memory`, `--sandbox-cpus`, `--sandbox-user`.

Env vars: `ODEK_SANDBOX=true`, `ODEK_SANDBOX_IMAGE`, `ODEK_SANDBOX_NETWORK`, `ODEK_NO_SANDBOX=1`, `ODEK_REQUIRE_SANDBOX=1`, etc.

> **Project config approval:** sandbox knobs set in `./odek.json` (`sandbox_env`, `sandbox_image`, `sandbox_network`, `sandbox_volumes`) require an interactive approval prompt. Use `ODEK_APPROVE_PROJECT_SANDBOX=1` in CI/scripts, or set sandbox config via `~/.odek/config.json` / env vars / CLI flags instead. A project config can enable the sandbox but never disable it.

Default network: `none` (air-gapped). Set `bridge` for internet access.

## Telegram Bot

- Requires `ODEK_TELEGRAM_BOT_TOKEN` env var
- Slash commands: `/start`, `/help`, `/new`, `/plan`, `/plans`, `/plan_view`, `/plan_delete`, `/plan_resume`, `/plan_status`, `/sessions`, `/resume`, `/prune`, `/stats`, `/jobs`, `/stop`, `/mode`, `/restart`, `/schedules`, `/schedule`
- Plans: stored as `~/.odek/plans/chat<chatID>/<slug>.md`; `/plan` generates via agent, `/plan_resume` injects most recent plan into session; `/plan_status` shows the agent's structured loop plan (distinct concept — see docs/PLANNING.md)
- Voice messages: automatically processed via `DownloadVoice` → OGG files in `~/.odek/media/`
- Photos: automatically processed via `DownloadPhoto` → JPG files in `~/.odek/media/`
- Conversations persist across bot restarts (`tg-<chatID>` sessions)
- Session TTL: 24h default (configurable)
- Daily token budget tracking in `~/.odek/telegram_token_usage_<date>`
- Spawn+exit restart: SIGHUP spawns child process then exits — no binary overwrite races, fresh connections
- Singleton lock: advisory `flock` on `~/.odek/telegram.lock` prevents duplicate polling instances
- Restart marker (`~/.odek/restart.json`) written with `0600` to protect active chat IDs
- Fallback API URLs for regions where `api.telegram.org` is blocked
- Access control: restrict by chat ID or user ID
- Incoming message/caption length enforced in UTF-16 code units, matching Telegram's limits
- `send_message` tool escapes text for Telegram MarkdownV2 before sending, so prompt-injected formatting cannot hide links or fake buttons
- Operational logging: query local metadata-only records with `odek logs`; see [Runtime logging](LOGGING.md)

See [docs/TELEGRAM.md](TELEGRAM.md) for full documentation.


## Sessions

- Stored in `~/.odek/sessions/<uuid>.json`
- `odek repl --id <uuid>` to resume
- `odek session show` renders TOOL CALL / TOOL RESULT pairs with matching `#call-id` labels — batched parallel calls can be paired programmatically
- Buffer preserved across resumption
- Sessions with ≥3 turns get episode extraction on close

## MCP

```bash
# Client — uses mcp_servers from ~/.odek/config.json and/or ./odek.json
odek run "analyze this page"

# Server — expose odek tools over stdio (sandbox opt-in)
odek mcp
odek mcp --sandbox
```

## Env Vars

| Variable | Maps to |
|----------|---------|
| `ODEK_PROVIDER` | provider |
| `ODEK_MODEL` | model |
| `ODEK_BASE_URL` | selected-provider URL override |
| `ODEK_API_KEY` | selected-provider key override (v1 alias) |
| `ODEK_THINKING` | thinking (`disabled`/`low`/`medium`/`high`; `enabled`/`on` → `medium`) |
| `ODEK_MAX_ITER` | max_iterations |
| `ODEK_SANDBOX` | sandbox |
| `ODEK_SANDBOX_IMAGE` | sandbox_image |
| `ODEK_SANDBOX_NETWORK` | sandbox_network |
| `ODEK_SANDBOX_READONLY` | sandbox_readonly |
| `ODEK_SANDBOX_MEMORY` | sandbox_memory |
| `ODEK_SANDBOX_CPUS` | sandbox_cpus |
| `ODEK_SANDBOX_USER` | sandbox_user |
| `ODEK_NO_SANDBOX` | `=1` opts out of the sandbox default |
| `ODEK_REQUIRE_SANDBOX` | `=1` makes any unsandboxed run fatal |
| `ODEK_APPROVE_PROJECT_SANDBOX` | auto-approve project-level sandbox config (CI) |
| `ODEK_SYSTEM` | system |
| `ODEK_NO_COLOR` | no_color |
| `ODEK_NO_AGENTS` | no_agents |
| `ODEK_PROMPT_CACHING` | prompt_caching (default on) |
| `ODEK_ANNOUNCE_BUDGET` | announce_budget (default on; parent hints, not `subagent.announce_budget`) |
| `ODEK_STREAM` | stream (default on) |
| `ODEK_MAX_CONCURRENCY` | max_concurrency |
| `DEEPSEEK_API_KEY` | `providers.deepseek` (default provider) |
| `OPENAI_API_KEY` | `providers.openai` (also DeepSeek leftover) |
| `ANTHROPIC_API_KEY` | `providers.anthropic` |
| `GEMINI_API_KEY` / `GOOGLE_API_KEY` | `providers.gemini` |
| `ZAI_API_KEY` | `providers.zai` |
| `KIMI_API_KEY` / `MOONSHOT_API_KEY` | `providers.kimi` |
| `OPENROUTER_API_KEY` | `providers.openrouter` |

## Key Design Properties

- **Minimal Go dependencies** — 8 direct modules: 4 from 21no.de (go-llm-sdk, go-mcp, go-vector, kTerminalUI) and 4 from golang.org/x
- **~20 MB static binary**
- **One loop, one interface** — tool implementers write `func Call(args string) (string, error)`
- **File-based config** — no YAML, no DSL, no schema generation
- **Sandbox on by default** (CLI) with loud unsandboxed fallback when Docker is missing — no container runtime *required*, isolation unless you opt out
- **Auditable by construction** — `--events-jsonl` carries a stable `call_id` per tool call (batched calls pair correctly), a structured `args_summary` (argv0 / target / class), and secrets-redacted output

## Native Tools Reference

### File I/O (zero-fork, O_NOFOLLOW gated)
| Tool | Description |
|------|-------------|
| `read_file` | Read with line numbers, offset/limit pagination |
| `write_file` | Atomic temp+rename write, path confinement |
| `patch` | Find-and-replace with unified diff output |
| `glob` | Find files by glob pattern |
| `file_info` | Stat metadata (size, mod_time, mode, type) |
| `head_tail` | First/last N lines of one file; bounded scan reports total lines |
| `search_files` | Regex content search or glob file find; sensitive discovered paths are returned in `skipped` (files excluded by `file_glob` are filtered before classification and never listed) |

### Data Processing (in-process, no shell fork)
| Tool | Description |
|------|-------------|
| `math_eval` | Arithmetic via go/parser AST (`42*17+256/10 = 97`) |
| `diff` | LCS structured line diff |
| `json_query` | Dot-path query with array indexing (`users[0].name`, nested `matrix[0][1]`) |
| `base64` | Encode files/strings, decode base64 |
| `checksum` | SHA-256, SHA-1, MD5 hashing of one file |
| `tree` | Structured directory tree listing (skips dependency/build dirs, capped at 2000 entries) |

> **Size limits:** file inputs for `head_tail`, `diff`, `json_query`,
> `base64`, and `checksum` are
> capped at 10 MiB. Inline `string`/`content` arguments for `base64` are
> also capped at 10 MiB to prevent prompt-injected multi-hundred-megabyte
> payloads from OOMing the process.

### Search
| Tool | Description |
|------|-------------|
| `search_files` | Single-pattern content/file search |

### Execution (shell replacement)
| Tool | Description |
|------|-------------|
| `shell` | Single command, danger-classified |
| `http_request` | One URL status/size check; response body discarded |
| `browser` | HTTP fetch + regex HTML extraction; link URLs wrapped as untrusted |

### Agent Infrastructure
| Tool | Description |
|------|-------------|
| `delegate_tasks` | Spawn sub-agent OS processes |
| `memory` | Persistent fact CRUD with cosine-merge |
| `session_search` | Browse, search, and recall past sessions (semantic vector search) |
| `clarify` | Ask the user a question (terminal interface, CLI/REPL TTY, Web UI, Telegram) |
| `send_message` | Send text/photo/document to Telegram |
| `skill_load`, `skill_list` | Read the loaded skill / list available skills |
| `list_subagent_profiles` | Discover operator-defined sub-agent capability profiles (+ built-in default) |
| `config_view` | Read the sanitized resolved config (security posture, sub-agent budgets, limits; secrets excluded) |
| `list_tools` | List the live tool registry, filter state, and MCP server posture (credential argv redacted) |
| `artifact_read` | Read a sub-agent result artifact by id |
