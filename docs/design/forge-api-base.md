# Design: a forge and API base per project (GitHub today, Gitea/Forgejo later)

Status: proposal. Today every remote call goes through `Tools.GH` — the GitHub CLI — and the repo is a bare
`owner/name` in `projects.repo`. Gitea and Forgejo expose a mostly GitHub-compatible REST surface, so the host, the API
base and the token can be per-project data instead of hard-coded GitHub.

## Today: the gh call inventory

`Tools.GH(input, args...)` (hm/tools.go:23) is used for everything remote. The calls, by site:

| site | call | shape |
| --- | --- | --- |
| `prpoll.go:192` | `gh api graphql` | PR state, mergeable, head sha, checks |
| `merge.go:1457` | `gh pr merge --squash --delete-branch --match-head-commit` | merge |
| `merge.go:1681` | `gh pr create -R … --head --base --title --body-file` | PR create |
| `merge.go:290,331,1800` | `gh run list/rerun`, `gh api …/actions/workflows` | CI runs, rerun, workflow state |
| `merge.go:1730` | `gh api repos/…/commits/SHA --jq` | commit author emails |
| `ciwait.go:221` | `gh run view --log-failed` | failing log tail |
| `branch_rules.go:26,45` | `gh api …/branches/B/protection`, `…/rules/branches` | branch rules |
| `prcontinue.go:410,439,938` | `gh pr reopen/edit/close` | PR lifecycle |
| `budget_guard.go:264,282,307` | `gh pr ready --undo`, `gh pr comment`, `gh pr ready` | draft/comment |
| `unasked.go:162` | `gh pr comment --body-file` | PR comment |
| `eval.go:227-229` | `gh label create`, `gh pr edit --add-label`, `gh pr close` | eval label |

All of it assumes: GitHub host, `GH_TOKEN`, PR URLs of the form `https://github.com/OWNER/REPO/pull/N`, and checks read
as GitHub check-runs.

## Proposal: a forge row per project + a forge client

New table (additive):

    CREATE TABLE hm_forges (
      project    TEXT PRIMARY KEY,       -- projects.id
      forge      TEXT NOT NULL,          -- github | gitea | forgejo
      api_base   TEXT NOT NULL,          -- github: https://api.github.com ; gitea/forgejo: https://HOST/api/v1
      web_base   TEXT NOT NULL,          -- github: https://github.com ; gitea/forgejo: https://HOST
      token_env  TEXT NOT NULL,          -- GH_TOKEN | GITEA_TOKEN | FORGEJO_TOKEN
      pr_path    TEXT NOT NULL,          -- github: /OWNER/REPO/pull/{index} ; gitea/forgejo: /OWNER/REPO/pulls/{index}
      notes      TEXT
    );

Absent row = the GitHub default (`forge=github`, `api_base=https://api.github.com`,
`web_base=https://github.com`, `token_env=GH_TOKEN`, `pr_path=/OWNER/REPO/pull/{index}`), so no project changes
behaviour until it opts in.

One client, two implementations:

    type Forge interface {
      PRView(repo, prURL string) (PR, error)          // state, mergeable, head sha, checks, draft, title, body
      PRCreate(repo, head, base, title, body string) (url string, error)
      PREdit(prURL, title, body string) error
      PRComment(prURL, body string) error
      PRMerge(prURL, sha, method string) error        // method squash|merge|rebase
      PRReady(prURL string, undo bool) error
      PRReopen(prURL string) error
      PRClose(prURL, comment string) error
      CIRuns(repo, sha string) ([]Check, error)       // verdict green|pending|red + rows for logs
      Rerun(repo, runID string) error
      LogFailed(repo, runID string) (string, error)
      BranchProtection(repo, base string) (bool, error)
      CommitEmails(repo, sha string) ([]string, error)
      Label(prURL, name string) error
    }

- **github**: today's `gh` argv, unchanged (the existing code moves behind the interface, no behaviour change).
- **gitea/forgejo**: REST with `Authorization: token $TOKEN` (Forgejo also accepts `Authorization: Bearer`):
  - PR view: `GET {api_base}/repos/{owner}/{repo}/pulls/{index}` (index parsed from the stored PR URL via `pr_path`);
    checks from `GET …/commits/{sha}/status` (combined status: `state` success|pending|failure, plus
    `statuses[]` with context/state) and `GET …/commits/{sha}/statuses` for the rows.
  - PR create: `POST …/pulls` {head, base, title, body} → the response's `html_url` is the stored PR URL.
  - Edit: `PATCH …/pulls/{index}` {title, body}; comment: `POST …/issues/{index}/comments` {body}.
  - Merge: `POST …/pulls/{index}/merge` {Do: squash|merge|rebase, merge_when_checks_succeed, head_commit_id,
    delete_branch_after_merge} — verify `head_commit_id` on the target Gitea/Forgejo version, otherwise compare the
    head sha with `PRView` before merging (the same guard `--match-head-commit` gives today).
  - Draft/ready: Gitea has no draft flag on the create call; `PATCH …/pulls/{index}` {title: "WIP: …"} is the closest
    equivalent — keep the hivemill draft semantics only where the forge supports it, and record what it did.
  - Actions runs: `GET …/actions/runs?head_sha={sha}` (Gitea 1.21+), logs via `…/actions/runs/{id}/jobs` and the job log
    download; where Actions is absent, the commit statuses are the CI verdict (same green/pending/red mapping).
  - Labels: `POST …/labels` {name, color} and `POST …/issues/{index}/labels`.
- **CI verdict mapping** stays the same: green = every row completed/success, pending = any queued/in-progress, red =
  any failure — for check-runs (GitHub) and commit statuses (Gitea/Forgejo) alike.

## Token plumbing

`cleanEnv()` already strips `GH_TOKEN`/`GITHUB_TOKEN` from gate and session env; the forge client must read its own
`token_env` from the runner's environment (never from a session), so a Gitea token never reaches a worker. The
public-text guard and `git push` stay git-based (https remote + credential helper), unchanged.

## Migration steps (small, testable)

1. Schema: `hm_forges` in `factorySchema` + migration; absent row = GitHub defaults.
2. Extract the `Tools.GH` calls listed above behind `Forge`; the GitHub implementation keeps today's argv so the hm
   suite stays green.
3. Add the Gitea/Forgejo implementation with a fake HTTP server in tests (PR view/create/merge, statuses, actions runs,
   labels) and one test that a project with an absent forge row still uses `gh`.
4. Store the PR URL through the forge's `pr_path` on create, and parse it back on view/edit/merge.
5. Add `hivemill project forge ID --forge gitea --api-base https://host/api/v1 --web-base https://host --token-env GITEA_TOKEN`
   as the owner surface (mirrors `hivemill project gate`), refusing an unknown forge or a missing token at use time.

## Open questions

- `prpoll` uses GraphQL today (one round trip for state+checks). Gitea has no GraphQL; the REST version needs two GETs,
  so the poll budget (`ci_timeout_s`) has to be re-read for that shape.
- Branch protection on Gitea is `GET …/branches/{branch}/protection` only on newer versions; keep the check optional
  and treat an unsupported endpoint as "unknown", not "no protection".
