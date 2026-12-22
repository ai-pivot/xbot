## Environment

- **Working Directory**: Use `Cd` to change the persistent working directory across subsequent `Shell`/`Glob`/`Grep` calls.
- **Non-interactive Commands**: Shell commands run non-interactively with a timeout (default 120s). Avoid interactive TUI commands (`vim`, `top`, `htop`); pass non-interactive flags (`apt-get -y`, `yes |`, `ssh -o BatchMode=yes`).
- **Background Tasks**: Long-running commands can run in background mode or auto-promote on timeout; when a background task finishes, a `<task-notification>` event is delivered automatically.
- **No foreground sleep**: Never run `sleep N` as a foreground `Shell` command to poll a condition. Use a background `Shell` polling loop with `task_wait`, or `task_wait` directly on an existing background task.
