# Terminal interface (`odek`)

Type `odek` in a project and the full-screen interface opens:

```bash
cd my-project
odek
```

It runs the agent in its own process. There is no server, no port, no token and no browser: what the [Web UI](WEBUI.md) does through `odek serve` happens here through function calls. The screen is drawn by [kTerminalUI](https://github.com/BackendStack21/kTerminalUI), a 21no.de module that needs nothing but `golang.org/x`.

`odek tui` is the same with flags. It takes those of `odek repl` (`--id`, `--model`, `--thinking`, `--sandbox`, `--no-sandbox`, `--sandbox-*`, …) and `--no-mouse`. Flags also work without the word: `odek --id 20261228-…`. Without a terminal, `odek` prints its usage and exits with 1, as before. Linux and macOS are supported; elsewhere use `odek serve` or `odek repl`.

## The screen

```
 › The totals test fails. Find out why and fix it.

   ✗ shell go test ./...                                          approved · 5s
   ✓ read_file internal/totals/totals.go
   ✓ patch internal/totals/totals.go                                      +1 −1
   ⠙ shell go vet ./... && go test ./...                                     6s

 ⠙ waiting for you · 12s · plan 2/3                                 ctrl+c stop
 ──────────────────────────────────────────────────────────────────────────────
 ! Run this command?  code_execution                                       54s
   Runs arbitrary code.
   │ go vet ./... && go test ./...
     agent's explanation, not verified: vet and test everything
   sandbox on · 1 line, 29 bytes
   y approve once   t trust code_execution in this session   n deny   esc later

 › Message odek · enter puts it in the queue
 ↑↓ read                                    sandbox · deepseek-v4-pro · ctx 34%
```

- **Transcript**: prompts, answers and one line per step. A step opens to its arguments and output.
- **Line above the composer**: what goes on, for how long, the progress of the plan, waiting prompts, background jobs.
- **Footer**: whether commands run in the sandbox or on the `HOST`, the model, the effort, and how much of the context window is in use.

## Keys

`/help` shows this list as well.

| Where | Key | Does |
|---|---|---|
| anywhere | `ctrl+c` | copies selected text (when idle); otherwise stops the turn, clears the draft, then quits |
| | `ctrl+shift+c` | copies the active text selection |
| | `ctrl+p`, or `/` in an empty composer | lists all commands |
| | `tab` | goes to a waiting question, or between composer and transcript |
| | `esc` | clears a selection, or goes back; never stops anything |
| | `pgup` `pgdn`, wheel | scroll the transcript |
| | mouse drag, double/triple-click | selects text (character, word, line) and copies on release |
| | `ctrl+z` | suspends odek (`fg` brings it back) |
| composer | `enter` | sends, or puts the prompt in the queue while a turn runs |
| | `ctrl+j` | begins a new line |
| | `shift+arrows`, `ctrl+g` | selects text in the draft |
| | `@` | completes files and sessions |
| | `up` `down` | go through earlier prompts |
| | `ctrl+v` | attaches the image in the clipboard |
| | `ctrl+o`, `ctrl+r` | show the last attachment, take it back |
| transcript | `up` `down`, `j` `k` | go from item to item |
| | `[` `]` | go from turn to turn |
| | `enter`, `o` | open a step here, or on the whole screen |
| | `/`, `n`, `N` | find, next, previous |
| | `y`, `ctrl+s` | copy selection or item, save to a file |
| browser | `[` `]`, `left` `right` | change the tab |
| | `/`, `o`, `y` | filter, show the details on the whole screen, copy details |

Drag with the mouse anywhere in the interface to select text and copy it on release. Hold `shift` (`option` in some terminals) to use the terminal's own selection instead, or start with `--no-mouse`.

## Commands

| Command | Opens or does |
|---|---|
| `/new`, `/sessions` | a new session; continue, rename, pin, export or delete one |
| `/model`, `/effort`, `/limits` | the model, how much it reasons, a tighter budget for the next turns |
| `/attach`, `/paste`, `/screenshot` | files and images for the next prompt |
| `/stop`, `/retry`, `/queue` | the running turn, the last prompt, the waiting ones |
| `/now`, `/plan`, `/jobs`, `/agents` | the state of this session, its background jobs and sub-agents |
| `/results` | changed files, checks, artifacts and decisions |
| `/memory`, `/skills`, `/schedules` | what odek remembers, skills to review, scheduled tasks |
| `/system`, `/tools`, `/runs`, `/events`, `/config`, `/stats`, `/maintenance` | the process, its tools and MCP servers, usage, old records |
| `/find`, `/copy`, `/export` | the transcript |
| `/settings`, `/theme`, `/notify` | preferences, kept in `~/.odek/tui.json` with the last 200 prompts and the drafts you cleared (credentials that odek recognises are redacted) |
| `/help`, `/quit` | |

Themes: `terminal` (the colours of the terminal, default), `dark`, `light`, `mono`. Nothing is told by colour alone.

## Files, images and screenshots

- `@path` in a prompt refers to a file of the project, `@sess:id` to a session.
- `/attach path` sends any file along; dropping a file on the terminal does the same for images, PDFs and audio.
- `ctrl+v` or `/paste` takes the image in the clipboard, `/screenshot` lets you select a part of the screen. macOS needs nothing for that. Linux needs `wl-paste` or `xclip` for the clipboard and one of `grim` with `slurp`, `gnome-screenshot`, `spectacle`, `maim` or `import` for screenshots.
- `ctrl+o` shows the last attachment, images included.

A file may have 5 MiB, a prompt 10 MiB in total. Larger images are made smaller. Files that usually hold credentials are refused, and so are symbolic links. The content reaches the model as untrusted, like any other file.

Locally, copying writes to both the system clipboard (`pbcopy` on macOS; `wl-copy`, `xclip`, or `xsel` on Linux) and the terminal (OSC 52, capped at 64 KiB so copying huge outputs never stalls stdout; local clipboard helpers still receive the full text). Over SSH, `/copy`, `y`, and mouse selection use the terminal (OSC 52) and reach yours, if the terminal allows it.

## Approvals

What needs approval is shown whole, however long it is; `↓ more` tells that there is something to scroll to, and nothing can be approved before all of it was on the screen. No key skips a line of it. The keyboard must also have been quiet for a moment, so that a letter you were typing never counts as an answer. `esc` leaves the question for later, and it is denied when its time is over.

After several approvals in a row, and for destructive or unrecognised commands, the word `approve` has to be typed. **Trust** lasts for the class of risk and this session.

If Docker is missing, odek asks whether to try again, to go on without a sandbox, or to quit. It never falls back to the host on its own.

[SECURITY.md](SECURITY.md#terminal-interface-odek) describes what protects the answers.

## While it works

- Prompts wait in the queue. `ctrl+c` and a failed turn hold them back; `/queue` sends, changes or removes them.
- `/notify` rings the bell when a long turn ends or needs you.
- A background job that ends can start a turn of its own, as in the Web UI.
- Quitting stops the turn, the background jobs of the process and the sandbox containers, and prints how to continue the session.

## Limits

- What needs the terminal itself (`sudo` asking for a password, editors) fails, because commands have no access to it.
- Budgets from `/limits` hold for turns that begin afterwards. The interface shows tokens and not costs.
- `odek serve` keeps its own runs and connections. Two processes can use the same sessions, but not work on one at the same time.

## For developers

`internal/tui` knows how to show things and what the operator wants. Everything that touches the agent, the disk or the network is behind its `Backend` interface, whose rules are written down and fuzzed (`FuzzUI`, `FuzzTUIBackend`). `cmd/odek/tui_*.go` implements it on the same functions that the handlers of `odek serve` use.

```bash
go test ./internal/tui ./cmd/odek -run 'TUI|UI'
go test ./internal/tui -fuzz FuzzUI -fuzztime 60s -fuzzminimizetime 1x
go test -race ./cmd/odek -run xxx -fuzz FuzzTUIBackend -fuzztime 60s -fuzzminimizetime 1x
TUI_MONKEY=7 go test ./cmd/odek -run Monkey -v    # a minute of random keys in a real terminal; the number is the seed
```
