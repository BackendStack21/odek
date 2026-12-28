# Interface gallery

These pictures show the real `odek` terminal interface: the built binary in a
104 × 29 terminal, captured with tmux and drawn with JetBrains Mono on `#0b0c10`.
Each file is 2560 × 1440 and shown at 1280 × 720. The model was a local script
and the Docker CLI a stand-in, the project (`~/ledger`) is made up, and nothing
was sent anywhere. They contain no credentials or private session data, and the
model name in the status line is only the configured name.

To refresh, open `odek` in a small Go project with a failing test and capture:

- `tui-turn.png` — the finished answer to a prompt that asks for the fix.
- `tui-approval.png` — a `network_upload` approval that is ready to be answered.
- `tui-results.png` — `/results` with the changed file selected.
- `tui-image.png` — `ctrl+o` after attaching an image.
- `tui-agents.png` — `/agents` while three sub-agents run.
- `tui-commands.png` — the command list (`ctrl+p`).

Keep names and dimensions consistent with the landing page.
