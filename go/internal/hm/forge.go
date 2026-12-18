package hm

import (
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"strconv"
	"strings"
)

// The forge seam (docs/design/forge-api-base.md): hm_forges holds one row per project: the forge (github, gitea or
// forgejo), its API and web bases, the token env and the PR path. An absent row is GitHub, so no project changes
// behaviour until it opts in. The GitHub client keeps today's gh argv; gitea and forgejo speak REST with
// Authorization: token $TOKEN. The token is read from the runner's environment at call time, never from a session.

// ForgeRow is one hm_forges row; an empty field takes the GitHub default.
type ForgeRow struct {
	Project, Forge, APIBase, WebBase, TokenEnv, PRPath, Notes string
}

const (
	ForgeGitHub  = "github"
	ForgeGitea   = "gitea"
	ForgeForgejo = "forgejo"
)

// ForgeDefaults is what an absent row means.
var ForgeDefaults = ForgeRow{Forge: ForgeGitHub, APIBase: "https://api.github.com", WebBase: "https://github.com",
	TokenEnv: "GH_TOKEN", PRPath: "/OWNER/REPO/pull/{index}"}

// CheckForgeRow refuses a row a forge client cannot use.
func CheckForgeRow(f ForgeRow) error {
	switch f.Forge {
	case ForgeGitHub, ForgeGitea, ForgeForgejo:
	default:
		return fmt.Errorf("forge %q refused: use github, gitea or forgejo", f.Forge)
	}
	if f.APIBase != "" && !strings.HasPrefix(f.APIBase, "http://") && !strings.HasPrefix(f.APIBase, "https://") {
		return fmt.Errorf("forge %s: api_base %q must start with http:// or https://", f.Project, f.APIBase)
	}
	if f.WebBase != "" && !strings.HasPrefix(f.WebBase, "http://") && !strings.HasPrefix(f.WebBase, "https://") {
		return fmt.Errorf("forge %s: web_base %q must start with http:// or https://", f.Project, f.WebBase)
	}
	if strings.ContainsAny(f.TokenEnv, " \t\r\n") {
		return fmt.Errorf("forge %s: token_env %q is not an env var name", f.Project, f.TokenEnv)
	}
	return nil
}

// ForgeFor is a project's forge row, with the GitHub defaults filled in.
func (r *Runner) ForgeFor(project string) ForgeRow {
	if r.Store == nil { // a bare runner (a by-hand command's tests): GitHub
		return ForgeDefaults
	}
	f, ok, err := r.Store.ForgeRow(project)
	if err != nil || !ok {
		return ForgeDefaults
	}
	if f.Forge == "" {
		f.Forge = ForgeDefaults.Forge
	}
	if f.APIBase == "" {
		f.APIBase = ForgeDefaults.APIBase
	}
	if f.WebBase == "" {
		f.WebBase = ForgeDefaults.WebBase
	}
	if f.TokenEnv == "" {
		f.TokenEnv = forgeTokenEnv(f.Forge)
	}
	if f.PRPath == "" {
		f.PRPath = forgePRPath(f.Forge)
	}
	return *f
}

// forgeTokenEnv is the token env a forge reads: GH_TOKEN, GITEA_TOKEN or FORGEJO_TOKEN.
func forgeTokenEnv(forge string) string {
	switch forge {
	case ForgeGitea:
		return "GITEA_TOKEN"
	case ForgeForgejo:
		return "FORGEJO_TOKEN"
	}
	return ForgeDefaults.TokenEnv
}

// forgePRPath is the PR link shape a forge's PR URLs take.
func forgePRPath(forge string) string {
	switch forge {
	case ForgeGitea, ForgeForgejo:
		return "/OWNER/REPO/pulls/{index}"
	}
	return ForgeDefaults.PRPath
}

// Forge is the remote surface the runner drives for one project.
type Forge interface {
	PRView(url string) (*PR, error)
	PRCreate(repo, head, base, title, body string, draft bool) (string, error)
	PREdit(url, title, body string) error // an empty title leaves it unchanged
	PRComment(url, body string) error
	PRMerge(url, sha, method string) error
	PRReady(url, branch, repo string, undo bool) error // a URL, or the branch with its repo
	PRReopen(url string) error
	PRClose(url, comment string) error
	PRFind(repo, head string) (string, error) // the open PR of the repo's own head branch ("" = none)
	Label(url, name string) error
	CIRuns(repo, branch string) ([]CIRun, error) // the branch's workflow runs, newest first (the Actions list)
	Rerun(repo, runID string, failedOnly bool) error
	LogFailed(repo, runID, jobID string) (string, error)
}

// CIRun is one workflow run of a branch: its id, status, conclusion and head sha (GitHub's --json names).
type CIRun struct {
	ID, Status, Conclusion, HeadSHA, Name, URL string
}

// forgeForRepo is the forge of the project whose gh repo is slug (GitHub when no project carries it): the CI calls of a
// by-hand merge name only the repo.
func (r *Runner) forgeForRepo(slug string) Forge {
	if s, ok := r.Store.(*SQLite); ok {
		var id string
		// one column read: a project row without the runner's other columns still resolves its forge
		if err := s.db.QueryRow("SELECT id FROM projects WHERE lower(gh_repo)=lower(?)", slug).Scan(&id); err == nil && id != "" {
			return r.forge(id)
		}
	}
	return r.forge("")
}

// forge is a project's client: gitea and forgejo speak REST, everything else (github, absent row) keeps today's gh.
func (r *Runner) forge(project string) Forge {
	row := r.ForgeFor(project)
	if row.Forge == ForgeGitea || row.Forge == ForgeForgejo {
		return &restForge{row: row}
	}
	return ghForge{t: r.Tools}
}

// lastURLLine is the URL a gh create/edit prints on its last line.
func lastURLLine(out string) string {
	out = strings.TrimSpace(out)
	if i := strings.LastIndex(out, "\n"); i >= 0 {
		return strings.TrimSpace(out[i+1:])
	}
	return out
}

// ghForge is the GitHub client: today's gh argv, unchanged.
type ghForge struct{ t Tools }

func (g ghForge) PRView(url string) (*PR, error) { return PRView(g.t, url) }

func (g ghForge) PRCreate(repo, head, base, title, body string, draft bool) (string, error) {
	args := []string{"pr", "create", "-R", repo, "--head", head, "--base", base, "--title", title, "--body-file", "-"}
	if draft {
		args = append(args, "--draft")
	}
	rc, out, errs := g.t.GH(body, args...)
	if rc != 0 {
		return "", fmt.Errorf("gh pr create: %s", firstLine(errs))
	}
	return lastURLLine(out), nil // gh prints the PR's URL; empty output is no URL, as before (a create that failed exits 1)
}

func (g ghForge) PREdit(url, title, body string) error {
	args := []string{"pr", "edit", url}
	if title != "" {
		args = append(args, "--title", title)
	}
	args = append(args, "--body-file", "-")
	rc, _, errs := g.t.GH(body, args...)
	if rc != 0 {
		return fmt.Errorf("gh pr edit %s: %s", url, firstLine(errs))
	}
	return nil
}

func (g ghForge) PRComment(url, body string) error {
	rc, _, errs := g.t.GH(body, "pr", "comment", url, "--body-file", "-")
	if rc != 0 {
		return fmt.Errorf("gh pr comment %s: %s", url, firstLine(errs))
	}
	return nil
}

func (g ghForge) PRMerge(url, sha, method string) error {
	flag := map[string]string{"squash": "--squash", "merge": "--merge", "rebase": "--rebase"}[method]
	if flag == "" {
		return fmt.Errorf("merge method %q must be squash, merge or rebase", method)
	}
	args := []string{"pr", "merge", url, flag, "--delete-branch"}
	if sha != "" {
		args = append(args, "--match-head-commit", sha)
	}
	rc, _, errs := g.t.GH("", args...)
	if rc != 0 {
		return fmt.Errorf("gh pr merge %s: %s", url, firstLine(errs))
	}
	return nil
}

func (g ghForge) PRReady(url, branch, repo string, undo bool) error {
	args := []string{"pr", "ready"}
	switch {
	case url != "":
		args = append(args, url)
	case branch != "" && repo != "":
		args = append(args, branch, "--repo", repo)
	default:
		return fmt.Errorf("pr ready: no PR URL, or branch and repo")
	}
	if undo {
		args = append(args, "--undo")
	}
	rc, _, errs := g.t.GH("", args...)
	if rc != 0 {
		return fmt.Errorf("gh pr ready %s: %s", or(url, branch), firstLine(errs))
	}
	return nil
}

// PRFind is today's same-repo-only lookup: a fork's branch of the same name is not the factory's to adopt.
func (g ghForge) PRFind(repo, head string) (string, error) {
	rc, out, errs := g.t.GH("", "pr", "list", "-R", repo, "--head", head, "--state", "open", "--json", "url,isCrossRepository",
		"-q", "[.[]|select(.isCrossRepository|not)][0].url")
	if rc != 0 {
		return "", fmt.Errorf("gh pr list %s --head %s: exit %d: %s", repo, head, rc, firstLine(errs))
	}
	return strings.TrimSpace(out), nil
}

func (g ghForge) PRReopen(url string) error {
	rc, _, errs := g.t.GH("", "pr", "reopen", url)
	if rc != 0 {
		return fmt.Errorf("gh pr reopen %s: %s", url, firstLine(errs))
	}
	return nil
}

func (g ghForge) PRClose(url, comment string) error {
	args := []string{"pr", "close", url}
	if comment != "" {
		args = append(args, "--comment", comment)
	}
	rc, _, errs := g.t.GH("", args...)
	if rc != 0 {
		return fmt.Errorf("gh pr close %s: %s", url, firstLine(errs))
	}
	return nil
}

// CIRuns is today's `gh run list` argv: the workflow's push runs of the branch, newest first.
func (g ghForge) CIRuns(repo, branch string) ([]CIRun, error) {
	rc, out, errs := g.t.GH("", "run", "list", "-R", repo, "--workflow", "tests.yml", "--branch", branch, "--event", "push",
		"--limit", "10", "--json", "status,conclusion,headSha")
	if rc != 0 {
		return nil, fmt.Errorf("gh run list %s: exit %d: %s", repo, rc, firstLine(errs))
	}
	var runs []struct{ Status, Conclusion, HeadSha string }
	if err := json.Unmarshal([]byte(out), &runs); err != nil {
		return nil, fmt.Errorf("gh run list %s: %w", repo, err)
	}
	rows := make([]CIRun, 0, len(runs))
	for _, x := range runs {
		rows = append(rows, CIRun{Status: x.Status, Conclusion: x.Conclusion, HeadSHA: x.HeadSha})
	}
	return rows, nil
}

// Rerun is today's `gh run rerun` argv: the whole run, or only its failed jobs.
func (g ghForge) Rerun(repo, runID string, failedOnly bool) error {
	args := []string{"run", "rerun", runID}
	if failedOnly {
		args = append(args, "--failed")
	}
	args = append(args, "-R", repo)
	rc, _, errs := g.t.GH("", args...)
	if rc != 0 {
		return fmt.Errorf("gh run rerun %s: exit %d: %s", runID, rc, firstLine(errs))
	}
	return nil
}

// LogFailed is today's `gh run view --log-failed`: the run's failed log, or the job's when a job is named.
func (g ghForge) LogFailed(repo, runID, jobID string) (string, error) {
	args := []string{"run", "view"}
	if jobID != "" {
		args = append(args, "--job", jobID)
	} else {
		args = append(args, runID)
	}
	rc, out, errs := g.t.GH("", append(args, "--log-failed", "--repo", repo)...)
	if rc != 0 {
		return "", fmt.Errorf("gh run view exit %d: %s", rc, firstLine(errs))
	}
	return out, nil
}

func (g ghForge) Label(url, name string) error {
	rc, _, errs := g.t.GH("", "pr", "edit", url, "--add-label", name)
	if rc != 0 {
		return fmt.Errorf("gh pr edit %s --add-label: %s", url, firstLine(errs))
	}
	return nil
}

// restForge is the gitea/forgejo client: the REST surface with Authorization: token $TOKEN.
type restForge struct {
	row  ForgeRow
	http *http.Client
}

func (f *restForge) call(method, path, body string) ([]byte, error) {
	req, err := http.NewRequest(method, strings.TrimRight(f.row.APIBase, "/")+path, strings.NewReader(body))
	if err != nil {
		return nil, err
	}
	if tok := strings.TrimSpace(os.Getenv(f.row.TokenEnv)); tok != "" {
		req.Header.Set("Authorization", "token "+tok)
	}
	if body != "" {
		req.Header.Set("Content-Type", "application/json")
	}
	c := f.http
	if c == nil {
		c = http.DefaultClient
	}
	resp, err := c.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	b, _ := io.ReadAll(resp.Body)
	if resp.StatusCode/100 != 2 {
		return b, fmt.Errorf("%s %s: HTTP %d: %s", method, path, resp.StatusCode, firstLine(string(b)))
	}
	return b, nil
}

// forgeIndex parses a PR URL (web_base + /OWNER/REPO/pulls/N or /pull/N) into its repo and index.
func forgeIndex(row ForgeRow, url string) (owner, repo string, index int, err error) {
	u := strings.TrimPrefix(strings.TrimSpace(url), strings.TrimRight(row.WebBase, "/")+"/")
	parts := strings.Split(u, "/")
	if len(parts) >= 4 {
		for i := 2; i+1 < len(parts); i++ {
			if parts[i] != "pull" && parts[i] != "pulls" {
				continue
			}
			n, err := strconv.Atoi(parts[i+1])
			if err != nil {
				return "", "", 0, fmt.Errorf("forge: %s: %q is not a PR index", url, parts[i+1])
			}
			return parts[0], parts[1], n, nil
		}
	}
	return "", "", 0, fmt.Errorf("forge: %s is not a pull request link of %s", url, row.WebBase)
}

func splitRepo(repo string) (owner, name string, err error) {
	parts := strings.Split(strings.TrimSpace(repo), "/")
	if len(parts) != 2 || parts[0] == "" || parts[1] == "" {
		return "", "", fmt.Errorf("repo %q is not OWNER/NAME", repo)
	}
	return parts[0], parts[1], nil
}

func (f *restForge) PRView(url string) (*PR, error) {
	owner, repo, idx, err := forgeIndex(f.row, url)
	if err != nil {
		return nil, err
	}
	b, err := f.call("GET", fmt.Sprintf("/repos/%s/%s/pulls/%d", owner, repo, idx), "")
	if err != nil {
		return nil, err
	}
	var g struct {
		Number    int    `json:"number"`
		State     string `json:"state"`
		Merged    bool   `json:"merged"`
		Draft     bool   `json:"draft"`
		Mergeable bool   `json:"mergeable"`
		Title     string `json:"title"`
		Body      string `json:"body"`
		HTMLURL   string `json:"html_url"`
		MergedAt  string `json:"merged_at"`
		ClosedAt  string `json:"closed_at"`
		Head      struct {
			Ref string `json:"ref"`
			SHA string `json:"sha"`
		} `json:"head"`
		Base struct {
			Ref string `json:"ref"`
		} `json:"base"`
	}
	if err := json.Unmarshal(b, &g); err != nil {
		return nil, fmt.Errorf("forge: PR %s: %w", url, err)
	}
	pr := &PR{Number: g.Number, State: strings.ToUpper(g.State), HeadRefOid: g.Head.SHA, HeadRefName: g.Head.Ref,
		BaseRefName: g.Base.Ref, Title: g.Title, Body: g.Body, URL: or(g.HTMLURL, url), IsDraft: g.Draft,
		Mergeable: map[bool]string{true: "clean", false: "dirty"}[g.Mergeable], MergedAt: g.MergedAt, ClosedAt: g.ClosedAt}
	if g.Merged {
		pr.State = "MERGED"
	}
	// the head commit's statuses are this forge's CI verdict (GitHub check runs do not exist here)
	if checks, err := f.checks(owner, repo, pr.HeadRefOid); err == nil {
		pr.Checks = checks
	}
	return pr, nil
}

// checks maps a commit's statuses to the rollup rows CIVerdict reads (status COMPLETED/IN_PROGRESS + conclusion).
func (f *restForge) checks(owner, repo, sha string) ([]map[string]any, error) {
	if sha == "" {
		return nil, nil
	}
	b, err := f.call("GET", fmt.Sprintf("/repos/%s/%s/commits/%s/statuses", owner, repo, sha), "")
	if err != nil {
		return nil, err
	}
	var rows []struct {
		Context     string `json:"context"`
		State       string `json:"status"`
		TargetURL   string `json:"target_url"`
		Description string `json:"description"`
	}
	if err := json.Unmarshal(b, &rows); err != nil {
		return nil, fmt.Errorf("forge: statuses of %s: %w", sha, err)
	}
	var out []map[string]any
	for _, s := range rows {
		state := strings.ToLower(s.State)
		status := map[string]string{"success": "COMPLETED", "failure": "COMPLETED", "error": "COMPLETED", "warning": "COMPLETED", "pending": "IN_PROGRESS"}[state]
		conclusion := map[string]string{"success": "SUCCESS", "failure": "FAILURE", "error": "FAILURE", "warning": "NEUTRAL"}[state]
		out = append(out, map[string]any{"context": s.Context, "name": s.Context, "status": or(status, "PENDING"),
			"conclusion": conclusion, "detailsUrl": s.TargetURL, "description": s.Description})
	}
	return out, nil
}

func (f *restForge) PRCreate(repo, head, base, title, body string, draft bool) (string, error) {
	owner, name, err := splitRepo(repo)
	if err != nil {
		return "", err
	}
	payload, _ := json.Marshal(map[string]any{"head": head, "base": base, "title": title, "body": body})
	b, err := f.call("POST", fmt.Sprintf("/repos/%s/%s/pulls", owner, name), string(payload))
	if err != nil {
		return "", err
	}
	var r struct {
		HTMLURL string `json:"html_url"`
	}
	if err := json.Unmarshal(b, &r); err != nil || r.HTMLURL == "" {
		return "", fmt.Errorf("forge: the PR was created without a URL")
	}
	if draft { // this forge has no draft flag at create: the WIP title is its draft, as PRReady adds it
		dOwner, dName, dIdx, derr := forgeIndex(f.row, r.HTMLURL)
		if derr != nil {
			return r.HTMLURL, derr
		}
		wip, _ := json.Marshal(map[string]any{"title": "WIP: " + strings.TrimSpace(title)})
		if _, derr := f.call("PATCH", fmt.Sprintf("/repos/%s/%s/pulls/%d", dOwner, dName, dIdx), string(wip)); derr != nil {
			return r.HTMLURL, fmt.Errorf("forge: the PR was created as a draft: %w", derr)
		}
	}
	return r.HTMLURL, nil
}

func (f *restForge) PREdit(url, title, body string) error {
	owner, repo, idx, err := forgeIndex(f.row, url)
	if err != nil {
		return err
	}
	payload := map[string]any{"body": body}
	if title != "" { // an empty title leaves the PR's title as it is
		payload["title"] = title
	}
	raw, _ := json.Marshal(payload)
	_, err = f.call("PATCH", fmt.Sprintf("/repos/%s/%s/pulls/%d", owner, repo, idx), string(raw))
	return err
}

func (f *restForge) PRComment(url, body string) error {
	owner, repo, idx, err := forgeIndex(f.row, url)
	if err != nil {
		return err
	}
	payload, _ := json.Marshal(map[string]any{"body": body})
	_, err = f.call("POST", fmt.Sprintf("/repos/%s/%s/issues/%d/comments", owner, repo, idx), string(payload))
	return err
}

func (f *restForge) PRMerge(url, sha, method string) error {
	owner, repo, idx, err := forgeIndex(f.row, url)
	if err != nil {
		return err
	}
	if method != "squash" && method != "merge" && method != "rebase" {
		return fmt.Errorf("merge method %q must be squash, merge or rebase", method)
	}
	// the same guard gh's --match-head-commit gives: the PR must still be on the head the checks ran on
	if sha != "" {
		pr, err := f.PRView(url)
		if err != nil {
			return err
		}
		if pr.HeadRefOid != "" && pr.HeadRefOid != sha {
			return fmt.Errorf("forge: the PR head moved to %.12s, not the judged %.12s", pr.HeadRefOid, sha)
		}
	}
	payload, _ := json.Marshal(map[string]any{"Do": method, "head_commit_id": sha, "delete_branch_after_merge": true})
	_, err = f.call("POST", fmt.Sprintf("/repos/%s/%s/pulls/%d/merge", owner, repo, idx), string(payload))
	return err
}

// PRReady keeps the draft semantics where the forge has them: gitea has no draft flag, so "WIP: " in the title is
// the closest equivalent (added by undo=false, removed by undo=true).
func (f *restForge) PRReady(url, branch, repo string, undo bool) error {
	if url == "" { // the caller named a branch: find its open PR first
		u, err := f.PRFind(repo, branch)
		if err != nil {
			return err
		}
		if u == "" {
			return fmt.Errorf("forge: no open PR for %s in %s", branch, repo)
		}
		url = u
	}
	owner, name, idx, err := forgeIndex(f.row, url)
	if err != nil {
		return err
	}
	pr, err := f.PRView(url)
	if err != nil {
		return err
	}
	const wip = "WIP: "
	title := strings.TrimSpace(pr.Title)
	switch {
	case undo && strings.HasPrefix(title, wip):
		title = strings.TrimSpace(strings.TrimPrefix(title, wip))
	case !undo && !strings.HasPrefix(title, wip):
		title = wip + title
	default:
		return nil
	}
	payload, _ := json.Marshal(map[string]any{"title": title})
	_, err = f.call("PATCH", fmt.Sprintf("/repos/%s/%s/pulls/%d", owner, name, idx), string(payload))
	return err
}

// PRFind is the open PR whose head is the repo's own branch, newest first; a fork's branch of the same name is not the
// factory's to adopt.
func (f *restForge) PRFind(repo, head string) (string, error) {
	owner, name, err := splitRepo(repo)
	if err != nil {
		return "", err
	}
	b, err := f.call("GET", fmt.Sprintf("/repos/%s/%s/pulls?state=open&limit=50", owner, name), "")
	if err != nil {
		return "", err
	}
	var prs []struct {
		Number  int    `json:"number"`
		HTMLURL string `json:"html_url"`
		Head    struct {
			Ref  string `json:"ref"`
			Repo struct {
				FullName string `json:"full_name"`
			} `json:"repo"`
		} `json:"head"`
	}
	if err := json.Unmarshal(b, &prs); err != nil {
		return "", fmt.Errorf("forge: the open PRs of %s: %w", repo, err)
	}
	best, bestN := "", -1
	for _, p := range prs {
		if p.Head.Ref != head || p.HTMLURL == "" || p.Number <= bestN {
			continue
		}
		if p.Head.Repo.FullName != "" && !strings.EqualFold(p.Head.Repo.FullName, repo) {
			continue
		}
		best, bestN = p.HTMLURL, p.Number
	}
	return best, nil
}

func (f *restForge) PRReopen(url string) error {
	return f.setState(url, "open")
}

func (f *restForge) PRClose(url, comment string) error {
	if err := f.setState(url, "closed"); err != nil {
		return err
	}
	if comment != "" {
		return f.PRComment(url, comment)
	}
	return nil
}

func (f *restForge) setState(url, state string) error {
	owner, repo, idx, err := forgeIndex(f.row, url)
	if err != nil {
		return err
	}
	payload, _ := json.Marshal(map[string]any{"state": state})
	_, err = f.call("PATCH", fmt.Sprintf("/repos/%s/%s/pulls/%d", owner, repo, idx), string(payload))
	return err
}

// CIRuns lists the branch's workflow runs (the Actions API); the caller filters the workflow and the head sha itself.
func (f *restForge) CIRuns(repo, branch string) ([]CIRun, error) {
	owner, name, err := splitRepo(repo)
	if err != nil {
		return nil, err
	}
	b, err := f.call("GET", fmt.Sprintf("/repos/%s/%s/actions/runs?branch=%s&limit=10", owner, name, url.QueryEscape(branch)), "")
	if err != nil {
		return nil, err
	}
	var doc struct {
		WorkflowRuns []struct {
			ID         int    `json:"id"`
			Name       string `json:"name"`
			Status     string `json:"status"`
			Conclusion string `json:"conclusion"`
			HeadSHA    string `json:"head_sha"`
			HTMLURL    string `json:"html_url"`
		} `json:"workflow_runs"`
	}
	if err := json.Unmarshal(b, &doc); err != nil {
		return nil, fmt.Errorf("forge: the runs of %s: %w", repo, err)
	}
	rows := make([]CIRun, 0, len(doc.WorkflowRuns))
	for _, r := range doc.WorkflowRuns {
		rows = append(rows, CIRun{ID: strconv.Itoa(r.ID), Status: r.Status, Conclusion: r.Conclusion, HeadSHA: r.HeadSHA,
			Name: r.Name, URL: r.HTMLURL})
	}
	return rows, nil
}

// Rerun re-runs a workflow run. This forge has no failed-only flag: the whole run re-runs (a superset of the failed
// jobs, so the caller's intent holds), and the body carries the hint for a forge that does support it.
func (f *restForge) Rerun(repo, runID string, failedOnly bool) error {
	owner, name, err := splitRepo(repo)
	if err != nil {
		return err
	}
	body := "{}"
	if failedOnly {
		body = "{\"failed_only\":true}"
	}
	_, err = f.call("POST", fmt.Sprintf("/repos/%s/%s/actions/runs/%s/rerun", owner, name, runID), body)
	return err
}

// LogFailed reads the failed log of a job (the caller's job id), or finds the run's failed job first: the run's jobs,
// then the job's log text.
func (f *restForge) LogFailed(repo, runID, jobID string) (string, error) {
	owner, name, err := splitRepo(repo)
	if err != nil {
		return "", err
	}
	job := jobID
	if job == "" {
		b, err := f.call("GET", fmt.Sprintf("/repos/%s/%s/actions/runs/%s/jobs", owner, name, runID), "")
		if err != nil {
			return "", err
		}
		var doc struct {
			Jobs []struct {
				ID         int    `json:"id"`
				Name       string `json:"name"`
				Conclusion string `json:"conclusion"`
			} `json:"jobs"`
		}
		if err := json.Unmarshal(b, &doc); err != nil {
			return "", fmt.Errorf("forge: the jobs of run %s: %w", runID, err)
		}
		for _, j := range doc.Jobs {
			if strings.EqualFold(j.Conclusion, "failure") {
				job = strconv.Itoa(j.ID)
				break
			}
		}
		if job == "" && len(doc.Jobs) > 0 {
			job = strconv.Itoa(doc.Jobs[0].ID)
		}
		if job == "" {
			return "", fmt.Errorf("forge: run %s has no jobs", runID)
		}
	}
	b, err := f.call("GET", fmt.Sprintf("/repos/%s/%s/actions/jobs/%s/logs", owner, name, job), "")
	if err != nil {
		return "", err
	}
	return string(b), nil
}

func (f *restForge) Label(url, name string) error {
	owner, repo, idx, err := forgeIndex(f.row, url)
	if err != nil {
		return err
	}
	create, _ := json.Marshal(map[string]any{"name": name, "color": "#ededed"})
	if _, err := f.call("POST", fmt.Sprintf("/repos/%s/%s/labels", owner, repo), string(create)); err != nil {
		// a label that exists already is fine: the issue call below is the one that must succeed
		if !strings.Contains(err.Error(), "HTTP 409") && !strings.Contains(err.Error(), "HTTP 422") {
			return err
		}
	}
	add, _ := json.Marshal(map[string]any{"labels": []string{name}})
	_, err = f.call("POST", fmt.Sprintf("/repos/%s/%s/issues/%d/labels", owner, repo, idx), string(add))
	return err
}
