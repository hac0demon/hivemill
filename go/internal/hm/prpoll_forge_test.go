package hm

import (
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"
)

// A gitea project's PR is polled through its forge (REST PRView, whose head commit statuses are the checks), never gh;
// a forge read that fails is an error for that PR, not a silent miss.
func TestPollReadsAGiteaPRThroughItsForge(t *testing.T) {
	s, err := CreateSQLite(filepath.Join(t.TempDir(), "factory.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	var ghCalls int
	r := &Runner{Store: s, Tools: Tools{GH: func(_ string, args ...string) (int, string, string) {
		ghCalls++
		return 0, "", ""
	}}}
	var srv *httptest.Server
	srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		switch {
		case req.Method == "GET" && req.URL.Path == "/api/v1/repos/zz-test/www/pulls/7":
			writeJSON(w, map[string]any{"number": 7, "state": "open", "mergeable": true, "title": "T-1: x",
				"html_url": srv.URL + "/zz-test/www/pulls/7",
				"head":     map[string]any{"ref": "factory/t-0001", "sha": "h7"}, "base": map[string]any{"ref": "main"}})
		case req.Method == "GET" && req.URL.Path == "/api/v1/repos/zz-test/www/commits/h7/statuses":
			writeJSON(w, []map[string]any{{"context": "ci/gate", "status": "success"}})
		default:
			http.NotFound(w, req)
		}
	}))
	defer srv.Close()
	if err := s.PutForgeRow(ForgeRow{Project: "www", Forge: ForgeGitea, APIBase: srv.URL + "/api/v1", WebBase: srv.URL}); err != nil {
		t.Fatal(err)
	}
	t.Setenv("GITEA_TOKEN", "tok")
	url := srv.URL + "/zz-test/www/pulls/7"
	r.poll = r.pollPRs([]Run{{Task: "T-1", Project: "www", Repo: "zz-test/www", Base: "main", PRURL: url, State: Working}})
	pr := r.poll.prs[url]
	if pr == nil || pr.State != "OPEN" || pr.HeadRefOid != "h7" {
		t.Fatalf("polled PR %+v (errs %v)", pr, r.poll.errs[url])
	}
	if verdict, _ := CIVerdict(pr.Checks); verdict != "green" {
		t.Fatalf("checks verdict %q, want green", verdict)
	}
	if ghCalls != 0 {
		t.Errorf("gh was called for a gitea project: %d", ghCalls)
	}
	// a PR the forge cannot read is an error for that PR
	bad := srv.URL + "/zz-test/www/pulls/8"
	r.poll = r.pollPRs([]Run{{Task: "T-1", Project: "www", Repo: "zz-test/www", Base: "main", PRURL: bad, State: Working}})
	if r.poll.prs[bad] != nil || r.poll.errs[bad] == nil || !strings.Contains(r.poll.errs[bad].Error(), "404") {
		t.Fatalf("a failed forge read: prs %v errs %v", r.poll.prs[bad], r.poll.errs[bad])
	}
}
