package hm

import (
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"testing"
)

// forgejo is the same REST surface as gitea (it is Gitea's fork): one client, one set of paths, only the token env and
// the PR path differ. The fake answers the PR view and the statuses read with the same JSON.
func TestForgejoSharesTheGiteaClient(t *testing.T) {
	var paths []string
	var srv *httptest.Server
	srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		paths = append(paths, req.URL.Path)
		if got := req.Header.Get("Authorization"); got != "token forgejo-tok" {
			t.Errorf("Authorization %q", got)
		}
		writeJSON(w, map[string]any{"number": 1, "state": "open", "mergeable": true, "title": "T-1: x",
			"html_url": srv.URL + "/o/r/pulls/1",
			"head":     map[string]any{"ref": "t-1", "sha": "h1"}, "base": map[string]any{"ref": "main"}})
	}))
	defer srv.Close()
	t.Setenv("FORGEJO_TOKEN", "forgejo-tok")
	s, err := CreateSQLite(filepath.Join(t.TempDir(), "factory.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	if err := s.PutForgeRow(ForgeRow{Project: "www", Forge: ForgeForgejo, APIBase: srv.URL + "/api/v1", WebBase: srv.URL}); err != nil {
		t.Fatal(err)
	}
	r := &Runner{Store: s}
	row := r.ForgeFor("www")
	if row.Forge != ForgeForgejo || row.TokenEnv != "FORGEJO_TOKEN" || row.PRPath != "/OWNER/REPO/pulls/{index}" {
		t.Fatalf("forgejo row: %+v", row)
	}
	pr, err := r.forge("www").PRView(srv.URL + "/o/r/pulls/1")
	if err != nil || pr.State != "OPEN" || pr.HeadRefOid != "h1" {
		t.Fatalf("forgejo PRView: %+v (%v)", pr, err)
	}
	if len(paths) < 2 || paths[0] != "/api/v1/repos/o/r/pulls/1" || paths[1] != "/api/v1/repos/o/r/commits/h1/statuses" {
		t.Fatalf("forgejo paths %v", paths)
	}
}
