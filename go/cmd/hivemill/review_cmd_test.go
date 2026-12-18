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

	// Seed a budget decision in hm_task_budget so review ack has a persistent item.
	s, err = hm.OpenSQLite(dbp)
	if err != nil {
		t.Fatal(err)
	}
	if err := s.Event("boss", "task", "T-0001", "boss-decision", "boss set task_budget_usd 5 -> 18: zz-test"); err != nil {
		t.Fatal(err)
	}
	s.Close()

	// Default review lists the seeded item; ack hides it.
	out.Reset()
	errs.Reset()
	if code := Main([]string{"review", "--json", "--limit", "5"}, strings.NewReader(""), &out, &errs); code != 0 {
		t.Fatalf("review --json exited %d: %s", code, errs.String())
	}
	var rev2 hm.Review
	if err := json.Unmarshal(out.Bytes(), &rev2); err != nil || len(rev2.Items) == 0 {
		t.Fatalf("expected seeded item, got err=%v rev=%+v", err, rev2)
	}

	out.Reset()
	errs.Reset()
	if code := Main([]string{"review", "ack", rev2.Items[0].ID, "--note", "checked"}, strings.NewReader(""), &out, &errs); code != 0 {
		t.Fatalf("review ack exited %d: %s", code, errs.String())
	}

	// Bad flags exit 2.
	out.Reset()
	errs.Reset()
	if code := Main([]string{"review", "--bogus"}, strings.NewReader(""), &out, &errs); code != 2 {
		t.Fatalf("bad flag exited %d, want 2", code)
	}
}
