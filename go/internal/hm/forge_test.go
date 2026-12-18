package hm

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"
)

func writeJSON(w http.ResponseWriter, v any) {
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(v)
}

// An absent forge row is GitHub, so no project changes behaviour until it opts in; a row names its forge, the token env
// and the PR path that forge uses.
func TestForgeRowAndDefaults(t *testing.T) {
	s, err := CreateSQLite(filepath.Join(t.TempDir(), "factory.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	r := &Runner{Store: s}
	if got := r.ForgeFor("www"); got.Forge != ForgeGitHub || got.APIBase != "https://api.github.com" ||
		got.WebBase != "https://github.com" || got.TokenEnv != "GH_TOKEN" || got.PRPath != "/OWNER/REPO/pull/{index}" {
		t.Fatalf("absent row: %+v", got)
	}
	if err := s.PutForgeRow(ForgeRow{Project: "www", Forge: ForgeGitea, APIBase: "https://git.example/api/v1",
		WebBase: "https://git.example"}); err != nil {
		t.Fatal(err)
	}
	got := r.ForgeFor("www")
	if got.Forge != ForgeGitea || got.TokenEnv != "GITEA_TOKEN" || got.PRPath != "/OWNER/REPO/pulls/{index}" {
		t.Fatalf("gitea row: %+v", got)
	}
	if err := s.PutForgeRow(ForgeRow{Project: "www", Forge: "svn"}); err == nil {
		t.Fatal("an unknown forge was written")
	}
	if err := s.PutForgeRow(ForgeRow{Project: "www", Forge: ForgeGitea, APIBase: "git.example/api/v1"}); err == nil {
		t.Fatal("a base without http(s) was written")
	}
	if removed, err := s.RemoveForgeRow("www"); err != nil || !removed {
		t.Fatalf("remove: %v %v", removed, err)
	}
	if got := r.ForgeFor("www"); got.Forge != ForgeGitHub {
		t.Fatalf("after remove: %+v", got)
	}
}

// The GitHub client keeps today's gh argv: pr view/merge/create, unchanged, so a github project behaves as before.
func TestGitHubForgeKeepsTodayArgv(t *testing.T) {
	var calls []string
	tools := Tools{GH: func(input string, args ...string) (int, string, string) {
		calls = append(calls, strings.Join(args, " "))
		switch {
		case len(args) >= 2 && args[0] == "pr" && args[1] == "view":
			return 0, "{\"number\":1,\"state\":\"OPEN\",\"headRefOid\":\"h1\"}", ""
		case len(args) >= 2 && args[0] == "pr" && args[1] == "merge":
			return 0, "", ""
		case len(args) >= 2 && args[0] == "pr" && args[1] == "create":
			return 0, "https://github.com/o/r/pull/2\n", ""
		case len(args) >= 2 && args[0] == "pr" && args[1] == "list":
			return 0, "https://github.com/o/r/pull/1\n", ""
		case len(args) >= 2 && args[0] == "run" && args[1] == "list":
			return 0, "[{\"status\":\"completed\",\"conclusion\":\"success\",\"headSha\":\"h1\"}]", ""
		case len(args) >= 2 && args[0] == "run" && args[1] == "rerun":
			return 0, "", ""
		case len(args) >= 2 && args[0] == "run" && args[1] == "view":
			return 0, "log line\n", ""
		}
		return 0, "", ""
	}}
	s, err := CreateSQLite(filepath.Join(t.TempDir(), "factory.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	r := &Runner{Store: s, Tools: tools}
	f := r.forge("www")
	pr, err := f.PRView("https://github.com/o/r/pull/1")
	if err != nil || pr.State != "OPEN" || pr.HeadRefOid != "h1" {
		t.Fatalf("PRView: %+v (%v)", pr, err)
	}
	url, err := f.PRCreate("o/r", "t-1", "main", "T-1: x", "body", false)
	if err != nil || url != "https://github.com/o/r/pull/2" {
		t.Fatalf("PRCreate: %q (%v)", url, err)
	}
	if err := f.PRMerge("https://github.com/o/r/pull/1", "h1", "squash"); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(strings.Join(calls, ";"), "pr merge https://github.com/o/r/pull/1 --squash --delete-branch --match-head-commit h1") {
		t.Fatalf("gh argv changed: %v", calls)
	}
	if got, err := f.PRFind("o/r", "t-1"); err != nil || got != "https://github.com/o/r/pull/1" {
		t.Fatalf("PRFind: %q (%v)", got, err)
	}
	if !strings.Contains(strings.Join(calls, ";"), "pr list -R o/r --head t-1 --state open --json url,isCrossRepository -q ") {
		t.Fatalf("PRFind argv changed: %v", calls)
	}
	if _, err := f.PRCreate("o/r", "t-1", "main", "T-1: x", "body", true); err != nil ||
		!strings.Contains(strings.Join(calls, ";"), "pr create -R o/r --head t-1 --base main --title T-1: x --body-file - --draft") {
		t.Fatalf("a draft create is not gh's --draft: %v (%v)", calls, err)
	}
	if err := f.PREdit("https://github.com/o/r/pull/1", "", "body"); err != nil ||
		!strings.Contains(strings.Join(calls, ";"), "pr edit https://github.com/o/r/pull/1 --body-file -") {
		t.Fatalf("an edit without a title: %v (%v)", calls, err)
	}
	// the CI calls keep today's gh argv
	runs, err := f.CIRuns("o/r", "main")
	if err != nil || len(runs) != 1 || runs[0].HeadSHA != "h1" || runs[0].Conclusion != "success" {
		t.Fatalf("CIRuns: %+v (%v)", runs, err)
	}
	if !strings.Contains(strings.Join(calls, ";"), "run list -R o/r --workflow tests.yml --branch main --event push --limit 10 --json status,conclusion,headSha") {
		t.Fatalf("CIRuns argv changed: %v", calls)
	}
	if err := f.Rerun("o/r", "42", true); err != nil ||
		!strings.Contains(strings.Join(calls, ";"), "run rerun 42 --failed -R o/r") {
		t.Fatalf("Rerun argv changed: %v (%v)", calls, err)
	}
	if out, err := f.LogFailed("o/r", "42", "22"); err != nil || out != "log line\n" ||
		!strings.Contains(strings.Join(calls, ";"), "run view --job 22 --log-failed --repo o/r") {
		t.Fatalf("LogFailed argv changed: %q (%v)", out, err)
	}
	if err := f.PRMerge("https://github.com/o/r/pull/1", "h1", "octopus"); err == nil {
		t.Fatal("an unknown merge method was accepted")
	}
}

// The gitea client speaks the REST surface: PR view maps to the runner's PR (state, head, base, mergeable) and the head
// commit's statuses become the CI rows; create returns the forge's PR URL; merge posts the squash with the head guard.
func TestGiteaForgeClient(t *testing.T) {
	prTitle, prBody := "T-1: x", "b"
	var calls []string
	var srv *httptest.Server
	srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		calls = append(calls, req.Method+" "+req.URL.Path)
		if got := req.Header.Get("Authorization"); got != "token gitea-tok" {
			t.Errorf("%s %s: Authorization %q", req.Method, req.URL.Path, got)
		}
		switch {
		case req.Method == "GET" && req.URL.Path == "/api/v1/repos/o/r/pulls/7":
			writeJSON(w, map[string]any{"number": 7, "state": "open", "draft": false, "mergeable": true,
				"title": prTitle, "body": prBody, "html_url": srv.URL + "/o/r/pulls/7",
				"head": map[string]any{"ref": "t-1", "sha": "abc123"}, "base": map[string]any{"ref": "main"}})
		case req.Method == "GET" && req.URL.Path == "/api/v1/repos/o/r/pulls":
			if req.URL.Query().Get("state") != "open" {
				t.Errorf("PRFind query %q", req.URL.RawQuery)
			}
			writeJSON(w, []map[string]any{
				{"number": 3, "html_url": srv.URL + "/fork/r/pulls/3", "head": map[string]any{"ref": "t-1",
					"repo": map[string]any{"full_name": "fork/r"}}},
				{"number": 7, "html_url": srv.URL + "/o/r/pulls/7", "head": map[string]any{"ref": "t-1",
					"repo": map[string]any{"full_name": "o/r"}}},
				{"number": 9, "html_url": srv.URL + "/o/r/pulls/9", "head": map[string]any{"ref": "other",
					"repo": map[string]any{"full_name": "o/r"}}}})
		case req.Method == "PATCH" && strings.HasPrefix(req.URL.Path, "/api/v1/repos/o/r/pulls/"):
			var body map[string]any
			_ = json.NewDecoder(req.Body).Decode(&body)
			if t, ok := body["title"].(string); ok {
				prTitle = t
			}
			if b, ok := body["body"].(string); ok {
				prBody = b
			}
			writeJSON(w, map[string]any{})
		case req.Method == "GET" && req.URL.Path == "/api/v1/repos/o/r/commits/abc123/statuses":
			writeJSON(w, []map[string]any{
				{"context": "ci/gate", "status": "success", "target_url": "https://ci/1"},
				{"context": "ci/review", "status": "pending"}})
		case req.Method == "POST" && req.URL.Path == "/api/v1/repos/o/r/pulls":
			var body map[string]any
			_ = json.NewDecoder(req.Body).Decode(&body)
			if body["head"] != "t-1" || body["base"] != "main" {
				t.Errorf("create payload %v", body)
			}
			writeJSON(w, map[string]any{"html_url": srv.URL + "/o/r/pulls/8"})
		case req.Method == "POST" && req.URL.Path == "/api/v1/repos/o/r/pulls/7/merge":
			var body map[string]any
			_ = json.NewDecoder(req.Body).Decode(&body)
			if body["Do"] != "squash" || body["head_commit_id"] != "abc123" {
				t.Errorf("merge payload %v", body)
			}
			writeJSON(w, map[string]any{})
		case req.Method == "POST" && req.URL.Path == "/api/v1/repos/o/r/issues/7/comments":
			var body map[string]any
			_ = json.NewDecoder(req.Body).Decode(&body)
			if body["body"] != "hello" {
				t.Errorf("comment payload %v", body)
			}
			writeJSON(w, map[string]any{})
		default:
			http.NotFound(w, req)
		}
	}))
	defer srv.Close()
	t.Setenv("GITEA_TOKEN", "gitea-tok")
	s, err := CreateSQLite(filepath.Join(t.TempDir(), "factory.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	if err := s.PutForgeRow(ForgeRow{Project: "www", Forge: ForgeGitea, APIBase: srv.URL + "/api/v1", WebBase: srv.URL}); err != nil {
		t.Fatal(err)
	}
	f := (&Runner{Store: s}).forge("www")
	url := srv.URL + "/o/r/pulls/7"
	pr, err := f.PRView(url)
	if err != nil {
		t.Fatal(err)
	}
	if pr.State != "OPEN" || pr.HeadRefOid != "abc123" || pr.BaseRefName != "main" || pr.Mergeable != "clean" || pr.Number != 7 {
		t.Fatalf("PRView: %+v", pr)
	}
	if verdict, _ := CIVerdict(pr.Checks); verdict != "pending" {
		t.Fatalf("statuses verdict %q, want pending", verdict)
	}
	created, err := f.PRCreate("o/r", "t-1", "main", "T-1: x", "body", false)
	if err != nil || created != srv.URL+"/o/r/pulls/8" {
		t.Fatalf("PRCreate: %q (%v)", created, err)
	}
	if err := f.PRMerge(url, "abc123", "squash"); err != nil {
		t.Fatal(err)
	}
	if err := f.PRMerge(url, "other-head", "squash"); err == nil || !strings.Contains(err.Error(), "head moved") {
		t.Fatalf("a moved head was merged: %v", err)
	}
	if err := f.PRComment(url, "hello"); err != nil {
		t.Fatal(err)
	}
	// the open PR of the repo's own head branch, newest and not a fork's
	if got, err := f.PRFind("o/r", "t-1"); err != nil || got != url {
		t.Fatalf("PRFind: %q (%v)", got, err)
	}
	if got, err := f.PRFind("o/r", "gone"); err != nil || got != "" {
		t.Fatalf("PRFind of a missing branch: %q (%v)", got, err)
	}
	// ready by branch (the caller names no URL): the draft is the WIP title, and undo removes it
	if err := f.PRReady("", "t-1", "o/r", false); err != nil || prTitle != "WIP: T-1: x" {
		t.Fatalf("PRReady false: %q (%v)", prTitle, err)
	}
	if err := f.PRReady("", "t-1", "o/r", true); err != nil || prTitle != "T-1: x" {
		t.Fatalf("PRReady undo: %q (%v)", prTitle, err)
	}
	if err := f.PRReady("", "gone", "o/r", false); err == nil || !strings.Contains(err.Error(), "no open PR") {
		t.Fatalf("PRReady of a missing branch: %v", err)
	}
	// a draft create is the same WIP title on the forge's PR
	if _, err := f.PRCreate("o/r", "t-1", "main", "T-1: x", "body", true); err != nil || prTitle != "WIP: T-1: x" {
		t.Fatalf("draft create: %q (%v)", prTitle, err)
	}
	// a github link under a gitea web base is refused rather than read as a gitea PR
	if _, err := f.PRView("https://github.com/o/r/pull/7"); err == nil {
		t.Fatal("a foreign PR link was accepted")
	}
	if len(calls) == 0 {
		t.Fatal("no REST call was made")
	}
}
