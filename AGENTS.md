# AGENTS.md

Shared workspace instructions for `pi`, `agy` (Antigravity CLI), and Hivemill agents.

## Architecture (100% Go)

- `go/cmd/hivemill`: Main runner, CLI, daemon, gate, judge, and `wf` (story workflow engine) subcommands.
- `go/internal/hm`: Option B runner, SQLite store, caps/routing (`claude`, `pi`, `agy`, `local/*`), and headless judge.
- `go/internal/guard`: `worker-guard` PreToolUse policy engine, Cursor adapter (`--cursor-adapter`), and Antigravity adapter (`--agy-adapter`).
- `go/internal/tsr` & `go/internal/workflow`: Taskosaur HTTP client and story workflow engine.
- `roles/hivemill/`: Native role prompts and settings templates (embedded into `go/internal/hm/assets/` via `go generate ./internal/hm`).

## Commands

```sh
cd go && GOTOOLCHAIN=local go test -count=1 ./internal/hm ./internal/guard ./cmd/hivemill
cd go && GOTOOLCHAIN=local go vet ./... && GOTOOLCHAIN=local go build ./...
hivemill affected --base origin/main --run
```

## Rules for Changes

- **No Python**: Do not add `.py` files (`ci/no-new-python` enforces 100% Go).
- **Deny rules**: In `roles/**/*.json.in`, use only `Edit(...)` path rules (never `Write(...)`, `MultiEdit(...)`, or `NotebookEdit(...)`), and run `cd go && GOTOOLCHAIN=local go generate ./internal/hm` after editing `roles/hivemill/*`.
- **CLI usage & tests**: When adding a `hivemill` subcommand in `go/cmd/hivemill/main.go`, also register it in `rolesCommandTree` in `go/cmd/hivemill/roles_commands_test.go`.
- **Public text**: Never commit real home paths, LAN IPs, or personal emails; use `/home/user`, `127.0.0.1`, and `example.com`.

## Codex CLI & Declarative Bridge Configuration

- `.pi/cli-bridges.json` (with optional gitignored `.pi/cli-bridges.local.json` overrides) configures `agy`, `codex`, and `localRouter` defaults, including `defaultContextFiles` (`["AGENTS.md"]`).
- `.pi/extensions/codex.ts` exposes `codex_consult` (read-only), `codex_exec` (workspace-write), `/codex`, `/codex-models`, and `/bridges`.
- `.codex/hooks.json` wires Codex `PreToolUse` (`Bash|apply_patch`) to `hivemill guard --home <home> --role <role>` (and task/judge worktree `Stop` hooks to `hivemill gate hook` / `hivemill judge hook`) so live-checkout writes and unverified stops are blocked.
