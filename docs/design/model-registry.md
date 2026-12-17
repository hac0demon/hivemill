# Design: a model registry per project, resolved to an endpoint or a CLI call

Status: proposal (no code yet). Today a model is a bare string in the factory `config` table (`model`,
`risk_model`, `simple_model`) and its resolution is hard-coded per runtime in `session.go` / `judge.go`.

## Today (what the code actually does)

| piece | where | behaviour |
| --- | --- | --- |
| model names | `hm/config` table | `model`, `risk_model`, `risk_model_tier`, `effort`, `simple_model`, `simple_runtime`, `simple_effort`, `judge_runtime`, `local_base_url`, `simple_base_url` |
| task argv | `hm/session.go` `StartSession` | per-runtime switch: claude flags, `pi --model … --append-system-prompt … --approve`, `omp … --auto-approve`, `agy --model <AgyModelID> --effort … --mode auto --dangerously-skip-permissions`, `codex exec …` |
| judge argv | `hm/judge.go` `runHeadlessJudge` | agy: `agy -p … --model AgyModelID(model,effort) --effort … --mode plan --sandbox --output-format json`; omp: `omp -p … --model <model> --auto-approve --no-session --thinking <effort>`; pi/codex similar |
| model → agy id | `hm/routing.go` `AgyModelID` | appends `-<tier>` only for `claude-sonnet-5-5`, `claude-opus-5-5`, `gemini-4-neon`, `gemini-4-carbon`, `gemini-4-hydrogen`; anything else is passed through (so `gemini-pro-orchestrator` stays suffix-free) |
| endpoint routing | `hm/session.go` + `hm/routing.go` `IsLocalModel` | `local_base_url` is set as `HIVEMILL_LOCAL_BASE_URL` (pi/omp/agy) or `ANTHROPIC_BASE_URL` (claude) when the model is `local/*`, `ollama/*`, or any non `claude-`/`gemini-` id |

Consequences seen in practice:
- `risk_model = claude-opus-5-5` with `judge_runtime = omp` gives `omp -p … --model claude-opus-5-5`, and omp has no
  Anthropic credential: it prints `Working...`, exits 1, and the judge records `invalid: true` (T-0001 hit this twice).
- `agy` has cloud models and an explicit `gemini-pro-orchestrator` family; `omp`/pi only have the local server. A model
  name therefore means different things per runtime, and nothing records which.

## Proposal: one registry row per (project, model name)

New table (additive, created by `hivemill init` and by opening an old DB):

    CREATE TABLE hm_models (
      project    TEXT NOT NULL,          -- project id, '' = every project (a default row)
      name       TEXT NOT NULL,          -- the name config/roles refer to, e.g. "carbon-high", "deepseek-flash"
      runtime    TEXT NOT NULL,          -- claude | pi | omp | agy | codex
      kind       TEXT NOT NULL,          -- endpoint | cli
      model_id   TEXT NOT NULL,          -- what the runtime resolves: agy id, omp model, endpoint model id
      base_url   TEXT,                   -- endpoint only: OpenAI-compatible base URL
      api_key_env TEXT,                  -- endpoint only: env var holding the key ('' = none, e.g. llama.cpp)
      effort     TEXT,                   -- default effort for this model
      argv       TEXT,                   -- cli only: JSON array template with {prompt} {prompt_file} {model} {effort} {cwd}
      env        TEXT,                   -- JSON object of extra session env
      roles      TEXT,                   -- JSON array: task | judge | simple | risk (which roles may pick it)
      price_in_mtok        REAL,         -- USD per 1,000,000 input tokens (NULL = unknown, 0 = free/local)
      price_out_mtok       REAL,         -- USD per 1,000,000 output tokens
      price_cache_read_mtok REAL,        -- USD per 1,000,000 cache-read (prompt-cache hit) tokens
      price_cache_write_mtok REAL,       -- USD per 1,000,000 cache-write tokens
      notes      TEXT,
      PRIMARY KEY (project, name)
    );

Resolution, one function used by both session and judge paths:

    type ResolvedModel struct { Runtime, Kind, ModelID, Effort, BaseURL, APIKeyEnv, Argv []string, Env map[string]string }

    func (r *Runner) ResolveModel(project, name string) (ResolvedModel, error)
      1. SELECT the row for project, else the row for project='' , else refuse with the name and both misses.
      2. kind=endpoint: ModelID stays as stored; the session/judge gets BaseURL and APIKeyEnv (per-runtime env key:
         ANTHROPIC_BASE_URL for claude, HIVEMILL_LOCAL_BASE_URL for pi/omp/agy) — this replaces today's IsLocalModel guess.
      3. kind=cli: Argv is substituted ({prompt}/{prompt_file}/{model}/{effort}/{cwd}) and the runtime binary is argv[0].
      4. effort: the role's effort (config effort / simple_effort) wins over the row default, so a row can pin one.
      5. roles filter: a name is usable for a role only if the row lists it (or lists none = all).

Selection: keep today's role sources as the default (`model`, `risk_model`, `simple_model`, `judge_runtime`), then let a
project row bind its own names — add per-project columns or a small `hm_project_models(project, role, name)` table, so a
project can say `judge = carbon-high` while the factory default stays `deepseek-flash`.

## Why this shape

- **One resolver, not five switches.** `StartSession` and `runHeadlessJudge` both call `ResolveModel`; the per-runtime
  argv code collapses into "template + substitution", which also makes an unusual CLI (agy) a data row, not a code path.
- **Endpoint vs CLI is explicit.** Today the endpoint decision is a heuristic (`IsLocalModel`); the registry makes it a
  column, so a model that is a CLI on agy can also be an endpoint on the local server under the same factory.
- **Per project, per role.** The T-0001 lesson was a judge that no runtime could run; with a registry the judge row would
  have said `runtime=omp, kind=endpoint, model_id=deepseek-v4.1-flash` and the failure could not happen.
- **Cost stays visible.** `caps.go` and the spend report keep the resolved model id, so `judge 4/90` style budgets still
  count per role.

## Cost: price per million tokens, computed from usage

Today spend comes only from Claude Code's own transcripts: `report.go` calls `spend.SessionCosts` on
`~/.claude/projects` and reads `costUSD`/`total_cost_usd`. Endpoint and CLI runtimes report **tokens**, not USD, so
their sessions count as zero spend — that is why a judge under `omp` never moves the budget.

The registry row carries the price, and a second table carries the usage, so cost is arithmetic instead of a guess:

    CREATE TABLE hm_session_usage (
      sid         TEXT PRIMARY KEY,      -- hm_sessions.sid
      task        TEXT NOT NULL,
      role        TEXT NOT NULL,         -- task | judge | review | planner
      model       TEXT NOT NULL,         -- the registry row's name
      input_tokens      INTEGER NOT NULL DEFAULT 0,
      output_tokens     INTEGER NOT NULL DEFAULT 0,
      cache_read_tokens INTEGER NOT NULL DEFAULT 0,
      cache_write_tokens INTEGER NOT NULL DEFAULT 0,
      usd         REAL,                  -- NULL = the row has no price (unpriced)
      source      TEXT NOT NULL          -- claude-transcript | endpoint-usage | cli-json
    );

    usd = input/1e6*price_in + output/1e6*price_out
        + cache_read/1e6*price_cache_read + cache_write/1e6*price_cache_write

Where the token counts come from, per kind:

- **endpoint** (llama.cpp / any OpenAI-compatible `/v1/chat/completions`): the response's `usage` object —
  `prompt_tokens`, `completion_tokens`, and `prompt_tokens_details.cached_tokens` when the server reports it. The runner
  has to read it (omp/pi print mode does not surface it today; the resolver's endpoint path adds `--mode json` or an
  equivalent and parses `usage` from the last event).
- **cli** (agy): run the judge/session with `--output-format json` (agy already supports it) and read `usage` from the
  result object; the existing agy judge argv uses `--output-format json`, so the count is already in the output.
- **cli** (omp/pi/codex): `--mode json` / `--json` output emits per-turn usage events; record the final totals.
- **claude**: keep `spend.SessionCosts` as the source (`source=claude-transcript`); registry prices are then only needed
  for the runtimes that cannot report USD.

Rules that keep budgets honest:

1. A row with `price_*` NULL means **unpriced**: `usd` stays NULL and the budget reports "unpriced model", never a
   silent $0. A row with price `0` means free (local llama.cpp) and `usd = 0` is correct.
2. `judge_budget_usd` / `task_budget_usd` sum `usd` for the role's sessions; an unpriced judge falls back to a token
   budget (`judge_token_budget`, proposed) so the cap still bites.
3. Prices live on the (project, name) row, so the same name on another project can price differently, and the report
   keeps the model name next to the USD line.

## Migration steps (small, testable)

1. Schema: add `hm_models` (+ optional role bindings) in `factorySchema`, with a migration for existing DBs.
2. Seed defaults from today's config: `local/*` → endpoint (local_base_url, no key), `claude-*`/`gemini-4-*` → cli with
   the agy argv, `gemini-pro-orchestrator` → cli (agy, suffix-free id).
3. `ResolveModel` + tests: agy cli (carbon-high), omp endpoint (deepseek), pi endpoint, project override wins, role
   filter, missing row refuses with a readable error.
4. Replace the argv switches in `session.go` and `judge.go` with the resolver; keep the current argv as the fallback row.
5. `hivemill config model` / `risk_model` keep working: they name a row; an unknown name is refused at set time.
6. Pricing: fill `price_*` on the seed rows (local llama.cpp = 0, agy cloud models = their published per-MTok price,
   NULL where unknown), add `hm_session_usage`, and wire `report.go`/`caps.go` to sum it per role — the status line's
   `judge 24/90` then means USD, not an unknown counter.

## Implemented now (usage capture, first slice of the proposal)

The pricing half is live; the registry table (`hm_models`) is still proposal.

| piece | where | behaviour |
| --- | --- | --- |
| usage table | `hm/store.go` | `hm_session_usage` (sid, task, role, model, runtime, source, four counters, `usd` NULL = unpriced) created by the schema and by opening an old DB |
| parser | `hm/cliusage.go` `ParseCliUsage` | agy/claude JSON envelope → `usage` counters (agy's `thinking_tokens` counts as output); codex JSONL → the last `turn.completed` usage; text-only omp/pi → nil (no usage reported, not zero) |
| USD | `usdOf` / `AgyCostUSD` | `total_cost_usd` (claude), `cost_usd`, `cost.total_usd` (agy statusLine payload) |
| agy cost hook | `AgyCostCapture` | writes a one-shot `statusLine` command that stores agy's cost/quota payload and passes `--settings`; `AgyCostUSD` reads it after the run |
| judge capture | `hm/judge.go` `runHeadlessJudge` | agy gets the cost hook; codex runs `exec --json -o <file>` (usage from events, verdict from the file); the run's usage is recorded for the judge sid even when the verdict is invalid |
| budget | `hm/caps.go` `taskSpendOf` | transcript costs plus `UsageUSD` (judge rows vs coding rows); unpriced rows are counted, not summed |

### What the CLIs actually report (measured 2026-12-17)

- **agy** `-p --output-format json` returns `{conversation_id,status,response,duration_seconds,num_turns,usage{input_tokens,output_tokens,thinking_tokens,cache_read_tokens,total_tokens}}`.
  It carries **no USD**. The `statusLine` hook is **not fired in print mode** (a probe with a hook left no cost file), so agy USD is unpriced
  unless the hook fires in UI/hub mode; `agy usage` is the quota view on a subscription plan.
- **agy** `--model <tiered-id> --effort <e>` must agree: `--model gemini-4-carbon-high --effort low` is refused (`conflicts with --effort`), which is why
  `AgyModelID` appends the tier.
- **agy** has no local model: `agy models` lists only `gemini-4-*`, `gemini-pro-orchestrator*` and `claude-*-5-5`. A `deepseek-*` judge under
  `judge_runtime=agy` would be an invalid model, so the judge must name an agy row.
- **codex** `exec --json` prints JSONL events; `turn.completed` carries `{input_tokens,output_tokens,cached_input_tokens}` and no USD. Locally the
  codex login is expired (401 refresh_token_expired), so that path is unverified here.
- **claude** `-p --output-format json` returns `total_cost_usd` plus `usage` (incl. cache read/write); the binary is not installed on this machine,
  and claude judges run through `StartSession`, where `spend.SessionCosts` already reads the transcript.

## Open questions

- Where the orchestrator sits: `gemini-pro-orchestrator` is a *model* on agy (planner role in agy's own settings), not a
  hivemill runtime. A registry row `runtime=agy, kind=cli, model_id=gemini-pro-orchestrator` is enough; the planner/executor
  split (carbon-high planner + hydrogen-low executor) is agy's `settings.json` `orchestrator` block, which hivemill can
  pass through `env`/settings, not something hivemill orchestrates itself.
- Endpoint cost/limits: a llama.cpp endpoint reports no USD spend, so `judge_budget_usd` needs a token-based fallback.
