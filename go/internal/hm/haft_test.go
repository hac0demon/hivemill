package hm

import (
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func haftTestRunner(t *testing.T, haftOut map[string]string, haftRC int) (*Runner, *SQLite, string) {
	t.Helper()
	home := t.TempDir()
	s, err := CreateSQLite(filepath.Join(home, "factory.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { s.Close() })
	sh := func(dir string, _ time.Duration, _ []string, argv ...string) (int, string) {
		if len(argv) < 2 || argv[0] != haftBin() {
			return 0, ""
		}
		if out, ok := haftOut[argv[1]]; ok {
			return haftRC, out
		}
		return haftRC, ""
	}
	return &Runner{Env: Env{Home: home, UserHome: t.TempDir()}, Store: s, Out: io.Discard, Tools: Tools{Sh: sh}}, s, home
}

const haftGoverningJSON = "{\"authority_frontier\":{\"current_decision_refs\":[{\"id\":\"dec-1\",\"status\":\"active\",\"title\":\"pick A\",\"subject\":\"T-0001\",\"valid_until\":\"2026-12-31\"},{\"id\":\"dec-2\",\"status\":\"active\",\"subject\":\"T-9999\"}]}}"

const haftCheckJSON = "{\"stale\":[],\"drifted\":[],\"unassessed\":[{\"id\":\"dec-3\",\"message\":\"decision dec-3 has no subject\",\"ref\":\"T-0001\"}],\"coverage_gaps\":[],\"spec_health\":[{\"code\":\"spec_section_needs_baseline\",\"message\":\"ledger-wide\"}]}"

func TestHaftDecisionsAndCheckScopeToTask(t *testing.T) {
	r, _, _ := haftTestRunner(t, map[string]string{"decision": haftGoverningJSON, "check": haftCheckJSON}, 0)
	decisions, err := r.haftDecisions("T-0001")
	if err != nil {
		t.Fatal(err)
	}
	if len(decisions) != 1 || !strings.Contains(decisions[0], "dec-1") || !strings.Contains(decisions[0], "status=active") {
		t.Fatalf("decisions = %v", decisions)
	}
	probs, err := r.haftCheckProblems("T-0001")
	if err != nil {
		t.Fatal(err)
	}
	if len(probs) != 1 || !strings.HasPrefix(probs[0], "unassessed:") || !strings.Contains(probs[0], "dec-3") {
		t.Fatalf("check problems = %v", probs)
	}
	if strings.Contains(strings.Join(probs, "\n"), "ledger-wide") {
		t.Fatalf("ledger-wide spec_health leaked into the scoped gate: %v", probs)
	}
	section := r.haftPacketSection("T-0001")
	for _, want := range []string{"## Decisions (haft)", "dec-1", "governance: unassessed", "dec-3"} {
		if !strings.Contains(section, want) {
			t.Fatalf("packet section lacks %q:\n%s", want, section)
		}
	}
	if strings.Contains(section, "dec-2") {
		t.Fatalf("another task's decision leaked into the section:\n%s", section)
	}
}

func TestHaftPacketSectionWhenHaftIsUnavailable(t *testing.T) {
	r, _, _ := haftTestRunner(t, map[string]string{"decision": "haft: not a haft project", "check": "haft: not a haft project"}, 1)
	section := r.haftPacketSection("T-0001")
	if !strings.Contains(section, "haft unavailable") {
		t.Fatalf("section should say haft is unavailable:\n%s", section)
	}
}

func TestHaftGateBlocksOnlyTaskFindings(t *testing.T) {
	r, _, _ := haftTestRunner(t, map[string]string{"check": haftCheckJSON}, 0)
	rec := &GateRecord{Checks: map[string]string{}}
	r.haftGate(rec, "T-0001")
	if len(rec.Problems) != 1 || !strings.HasPrefix(rec.Problems[0], "haft: unassessed:") || !strings.Contains(rec.Problems[0], "dec-3") {
		t.Fatalf("gate problems = %v", rec.Problems)
	}
	if !strings.Contains(rec.Checks["haft"], "1 governance finding") {
		t.Fatalf("gate check note = %q", rec.Checks["haft"])
	}
	other := &GateRecord{Checks: map[string]string{}}
	r.haftGate(other, "T-9999")
	if len(other.Problems) != 0 {
		t.Fatalf("another task's finding blocked the gate: %v", other.Problems)
	}
	miss, _, _ := haftTestRunner(t, map[string]string{"check": "haft: not a haft project"}, 1)
	norec := &GateRecord{Checks: map[string]string{}}
	miss.haftGate(norec, "T-0001")
	if len(norec.Problems) != 0 || !strings.Contains(norec.Checks["haft"], "not checked") {
		t.Fatalf("missing haft should only note it: %v %q", norec.Problems, norec.Checks["haft"])
	}
}

func TestHaftPRBodyAppendsDecisionsOnce(t *testing.T) {
	r, _, _ := haftTestRunner(t, map[string]string{"decision": haftGoverningJSON}, 0)
	body := "## Summary\nchange\n"
	got := r.haftPRBody(body, "T-0001")
	for _, want := range []string{"<details>", "## Decisions (haft)", "dec-1", "</details>"} {
		if !strings.Contains(got, want) {
			t.Fatalf("PR body lacks %q:\n%s", want, got)
		}
	}
	if again := r.haftPRBody(got, "T-0001"); again != got {
		t.Fatalf("a second call appended the block again:\n%s", again)
	}
	if plain := r.haftPRBody(body, "T-7777"); plain != body {
		t.Fatalf("a task without decisions changed the body:\n%s", plain)
	}
}

func TestHaftCheckParsesFindingsAtExitOne(t *testing.T) {
	r, _, _ := haftTestRunner(t, map[string]string{"check": haftCheckJSON}, 1)
	probs, err := r.haftCheckProblems("T-0001")
	if err != nil {
		t.Fatal(err)
	}
	if len(probs) != 1 || !strings.Contains(probs[0], "dec-3") {
		t.Fatalf("findings at exit 1 = %v", probs)
	}
}

func TestHaftDecisionsAcceptsSubjectScopedBareRefs(t *testing.T) {
	r, _, _ := haftTestRunner(t, map[string]string{"decision": "{\"authority_frontier\":{\"current_decision_refs\":[\"dec-20261215-51601874\"]}}"}, 0)
	decisions, err := r.haftDecisions("T-0001")
	if err != nil {
		t.Fatal(err)
	}
	if len(decisions) != 1 || !strings.Contains(decisions[0], "dec-20261215-51601874") {
		t.Fatalf("subject-scoped bare refs = %v", decisions)
	}
}

func TestLinkHaftLedger(t *testing.T) {
	home := t.TempDir()
	ledger := filepath.Join(home, ".haft")
	if err := os.MkdirAll(ledger, 0o755); err != nil {
		t.Fatal(err)
	}
	wt := t.TempDir()
	gitDir := filepath.Join(wt, ".git")
	if err := os.MkdirAll(filepath.Join(gitDir, "info"), 0o755); err != nil {
		t.Fatal(err)
	}
	r := &Runner{Env: Env{Home: home}, Tools: Tools{Git: func(string, ...string) (int, string, string) { return 0, ".git", "" }}}
	if err := r.linkHaftLedger(&Run{Worktree: wt}); err != nil {
		t.Fatal(err)
	}
	target, err := os.Readlink(filepath.Join(wt, ".haft"))
	if err != nil || target != ledger {
		t.Fatalf("link %q (%v), want %q", target, err, ledger)
	}
	if err := r.linkHaftLedger(&Run{Worktree: wt}); err != nil {
		t.Fatal(err)
	}
	ex, err := os.ReadFile(filepath.Join(gitDir, "info", "exclude"))
	if err != nil || !strings.Contains(string(ex), "/.haft/") {
		t.Fatalf("exclude %q (%v)", ex, err)
	}

	wt2 := t.TempDir()
	r2 := &Runner{Env: Env{Home: t.TempDir()}, Tools: Tools{}}
	if err := r2.linkHaftLedger(&Run{Worktree: wt2}); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Lstat(filepath.Join(wt2, ".haft")); !os.IsNotExist(err) {
		t.Fatalf("no ledger in home must not link: %v", err)
	}

	existing := t.TempDir()
	if err := os.MkdirAll(filepath.Join(existing, ".haft"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := r.linkHaftLedger(&Run{Worktree: existing}); err != nil {
		t.Fatal(err)
	}
	if fi, err := os.Lstat(filepath.Join(existing, ".haft")); err != nil || fi.Mode()&os.ModeSymlink != 0 {
		t.Fatalf("an existing .haft was replaced: %v %v", fi, err)
	}
}

func TestJudgePacketCarriesHaftDecisions(t *testing.T) {
	r, s, home := haftTestRunner(t, map[string]string{"decision": haftGoverningJSON, "check": haftCheckJSON}, 0)
	for _, q := range []string{
		"INSERT INTO projects(id,name,repo_path,gh_repo,created) VALUES('p1','p1','" + home + "','o/r','2026-12-15T00:00:00Z')",
		"INSERT INTO goals(id,project_id,title,status,created,updated) VALUES('G-001','p1','g','active','2026-12-15T00:00:00Z','2026-12-15T00:00:00Z')",
		"INSERT INTO tasks(id,goal_id,title,spec,acceptance,status,created,updated) VALUES('T-0001','G-001','t','FILES: a.go','1. ok - cmd:true => exit 0','in_review','2026-12-15T00:00:00Z','2026-12-15T00:00:00Z')",
	} {
		if _, err := s.db.Exec(q); err != nil {
			t.Fatal(err)
		}
	}
	r.Tools.Git = func(string, ...string) (int, string, string) { return 0, "", "" }
	run := &Run{Task: "T-0001", Goal: "G-001", Project: "p1", Repo: "o/r", Base: "main", Worktree: home,
		Branch: "factory/t-0001", Head: "abc1234", PRURL: "https://github.com/o/r/pull/1", State: Gated}
	if err := s.PutRun(run); err != nil {
		t.Fatal(err)
	}
	packet, err := r.Packet(run)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(packet, "## Decisions (haft)") || !strings.Contains(packet, "dec-1") {
		t.Fatalf("judge packet lacks the haft decision section:\n%s", packet)
	}
}
