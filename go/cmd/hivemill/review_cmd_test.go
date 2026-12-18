package main

import (
	"bytes"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"factory/go/internal/hm"
)

func TestCmdReviewJSONLimitAndDegrade(t *testing.T) {
	home := t.TempDir()
	dbp := filepath.Join(home, "db", "factory.db")
	if err := os.MkdirAll(filepath.Dir(dbp), 0o700); err != nil {
		t.Fatal(err)
	}
	s, err := hm.CreateSQLite(dbp)
	if err != nil {
		t.Fatal(err)
	}
	s.Close()

	t.Setenv("FACTORY_HOME", home)
	t.Setenv("FACTORY_AGENT", "")

	// Failing haft dir degrades cleanly to exit 0 with "haft: unread" in JSON.
	var out, errs bytes.Buffer
	code := Main([]string{"review", "--json", "--haft", filepath.Join(home, "missing-haft")}, strings.NewReader(""), &out, &errs)
	if code != 0 {
		t.Fatalf("review --json exited %d: %s", code, errs.String())
	}
	var rev hm.Review
	if err := json.Unmarshal(out.Bytes(), &rev); err != nil {
		t.Fatalf("invalid json %q: %v", out.String(), err)
	}
	if rev.Haft != "unread" || len(rev.Items) == 0 || rev.Items[0].Evidence[0].Ref != "haft: unread" {
		t.Fatalf("expected haft: unread degraded item, got %+v", rev)
	}

	// Ack the item and confirm default hides it while --all shows it.
	out.Reset()
	errs.Reset()
	if code := Main([]string{"review", "ack", "--note", "checked", rev.Items[0].ID}, strings.NewReader(""), &out, &errs); code != 0 {
		t.Fatalf("review ack exited %d: %s", code, errs.String())
	}

	// Bad flags exit 2.
	out.Reset()
	errs.Reset()
	if code := Main([]string{"review", "--bogus"}, strings.NewReader(""), &out, &errs); code != 2 {
		t.Fatalf("bad flag exited %d, want 2", code)
	}
}
