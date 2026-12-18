package hm

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

// The CI calls of a by-hand merge and of a pass go through the project's forge: mainRun's run list, the rerun of a
// cancelled run and the failed-log tail are REST calls to the forge, never gh.
func TestCICallsGoThroughTheProjectForge(t *testing.T) {
	r, s := testRunner(t, "")
	var ghCalls int
	r.Tools.GH = func(_ string, args ...string) (int, string, string) {
		ghCalls++
		return 0, "", ""
	}
	var srv *httptest.Server
	srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		switch {
		case req.Method == "GET" && req.URL.Path == "/api/v1/repos/zz-test/www/actions/runs":
			if req.URL.Query().Get("branch") != "main" {
				t.Errorf("runs query %q", req.URL.RawQuery)
			}
			writeJSON(w, map[string]any{"workflow_runs": []map[string]any{
				{"id": 5, "name": "tests.yml", "status": "completed", "conclusion": "success", "head_sha": "aaaa",
					"html_url": srv.URL + "/zz-test/www/actions/runs/5"}}})
		case req.Method == "POST" && req.URL.Path == "/api/v1/repos/zz-test/www/actions/runs/42/rerun":
			writeJSON(w, map[string]any{})
		case req.Method == "GET" && req.URL.Path == "/api/v1/repos/zz-test/www/actions/runs/42/jobs":
			writeJSON(w, map[string]any{"jobs": []map[string]any{
				{"id": 22, "name": "unit", "conclusion": "failure"}, {"id": 23, "name": "lint", "conclusion": "success"}}})
		case req.Method == "GET" && req.URL.Path == "/api/v1/repos/zz-test/www/actions/jobs/22/logs":
			_, _ = w.Write([]byte("first line\nsecond line\n"))
		default:
			http.NotFound(w, req)
		}
	}))
	defer srv.Close()
	if err := s.PutForgeRow(ForgeRow{Project: "www", Forge: ForgeGitea, APIBase: srv.URL + "/api/v1", WebBase: srv.URL}); err != nil {
		t.Fatal(err)
	}
	t.Setenv("GITEA_TOKEN", "tok")
	// mainRun: the newest tests.yml push run on the base head, by hand (no pass poll)
	r.Tools.Git = func(_ string, args ...string) (int, string, string) {
		if args[0] == "rev-parse" {
			return 0, "aaaa\n", ""
		}
		return 1, "", "no"
	}
	if got := r.mainRun("zz-test/www", "/wt", "main"); got != "green" {
		t.Fatalf("mainRun %q, want green", got)
	}
	// a cancelled run is re-run through the forge
	run := &Run{Task: "T-0001", Project: "www", Repo: "zz-test/www", Base: "main", State: Working}
	r.rerunCancelled(run, []map[string]any{{"name": "unit", "status": "COMPLETED", "conclusion": "CANCELLED",
		"detailsUrl": srv.URL + "/zz-test/www/actions/runs/42"}})
	// the failed log tail is the forge's failed job log
	tail := r.failedLog(run, map[string]any{"detailsUrl": srv.URL + "/zz-test/www/actions/runs/42"}, 4096)
	if !strings.Contains(tail, "second line") {
		t.Fatalf("failed log %q", tail)
	}
	if ghCalls != 0 {
		t.Errorf("gh was called for a gitea project: %d", ghCalls)
	}
}
