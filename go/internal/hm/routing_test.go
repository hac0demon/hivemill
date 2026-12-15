package hm

import (
	"encoding/json"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestSimpleTaskClassification(t *testing.T) {
	home := t.TempDir()
	simple := &Task{
		ID:         "T-0001",
		Tier:       "T1",
		Spec:       "FILES: go/internal/hm/routing.go",
		Acceptance: "1. works - cmd:true => exit 0",
	}
	if !SimpleTask(home, simple) {
		t.Fatal("expected SimpleTask=true for 1 criterion, 1 file, T1")
	}

	manyCriteria := &Task{
		ID:         "T-0002",
		Tier:       "T1",
		Spec:       "FILES: go/internal/hm/routing.go",
		Acceptance: "1. a - cmd:true => exit 0\n2. b - cmd:true => exit 0\n3. c - cmd:true => exit 0\n4. d - cmd:true => exit 0",
	}
	if SimpleTask(home, manyCriteria) {
		t.Fatal("expected SimpleTask=false for 4 criteria")
	}

	t3 := &Task{
		ID:         "T-0003",
		Tier:       "T3",
		Spec:       "FILES: go/internal/hm/routing.go",
		Acceptance: "1. a - cmd:true => exit 0",
	}
	if SimpleTask(home, t3) {
		t.Fatal("expected SimpleTask=false for T3")
	}
}

func TestRoutingSimpleModelAndRound2Escalation(t *testing.T) {
	home := t.TempDir()
	s, err := CreateSQLite(filepath.Join(home, "factory.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	if err := s.SetCfg("simple_model", "local/qwen2.5-coder"); err != nil {
		t.Fatal(err)
	}
	if err := s.SetCfg("simple_runtime", "pi"); err != nil {
		t.Fatal(err)
	}
	r := &Runner{Env: Env{Home: home, UserHome: t.TempDir()}, Store: s, Out: io.Discard}
	task := &Task{
		ID:         "T-0001",
		Tier:       "T1",
		Spec:       "FILES: README.md",
		Acceptance: "1. works - cmd:true => exit 0",
	}

	rt, model, _, simple, risky, _, err := r.TaskRoute(task, 1, nil)
	if err != nil || rt != RuntimePi || model != "local/qwen2.5-coder" || !simple || risky {
		t.Fatalf("round 1: rt=%q model=%q simple=%v risky=%v err=%v", rt, model, simple, risky, err)
	}

	// Quota bypass: even with 99% 5h usage, local/pi route is not blocked.
	pct99, pct50 := 99.0, 50.0
	caps := Caps{Usage: Usage{FiveHour: &pct99, SevenDay: &pct50, Found: true, AgeS: 0}, MemMB: 8192, MemMin: 1024}
	if why := caps.DispatchBlockForRuntime(s, "p1", rt, model); why != "" {
		t.Fatalf("expected quota bypass for local/pi, got %q", why)
	}
	if why := caps.DispatchBlock(s, "p1"); !strings.Contains(why, "5h") {
		t.Fatalf("expected standard claude route to block at 99%%, got %q", why)
	}

	// Round 2 escalates back to cloud claude-sonnet-5-5.
	rt2, model2, _, simple2, _, _, err := r.TaskRoute(task, 2, nil)
	if err != nil || rt2 != RuntimeClaude || model2 != "claude-sonnet-5-5" || simple2 {
		t.Fatalf("round 2: rt=%q model=%q simple=%v err=%v", rt2, model2, simple2, err)
	}
}

func TestInklingSimpleRouteDefaults(t *testing.T) {
	home := t.TempDir()
	s, err := CreateSQLite(filepath.Join(home, "factory.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	for _, c := range []struct{ key, want string }{
		{"simple_model", "local/inkling-2-mini"},
		{"simple_runtime", RuntimePi},
		{"simple_effort", "low"},
		{"simple_base_url", "http://127.0.0.1:8081/v1"},
	} {
		if got := s.Cfg(c.key); got != c.want {
			t.Fatalf("%s = %q, want %q", c.key, got, c.want)
		}
	}
	if err := s.SetCfg("simple_base_url", "ftp://x"); err == nil {
		t.Fatal("simple_base_url accepted ftp://")
	}
	if err := s.SetCfg("simple_effort", "huge"); err == nil {
		t.Fatal("simple_effort accepted huge")
	}
	r := &Runner{Env: Env{Home: home, UserHome: t.TempDir()}, Store: s, Out: io.Discard}
	task := &Task{ID: "T-0001", Tier: "T1", Spec: "FILES: README.md", Acceptance: "1. works - cmd:true => exit 0"}
	rt, model, effort, simple, risky, why, err := r.TaskRoute(task, 1, nil)
	if err != nil || rt != RuntimePi || model != "local/inkling-2-mini" || effort != "low" || !simple || risky || why != "simple task" {
		t.Fatalf("simple route: rt=%q model=%q effort=%q simple=%v risky=%v why=%q err=%v", rt, model, effort, simple, risky, why, err)
	}
	if base := r.localBaseURL(&Run{Simple: true}); base != "http://127.0.0.1:8081/v1" {
		t.Fatalf("simple endpoint = %q", base)
	}
	if base := r.localBaseURL(&Run{}); base != "" {
		t.Fatalf("cloud endpoint = %q, want empty", base)
	}
}

func TestRenderAgyWorkspaceCreatesHooksAndExcludes(t *testing.T) {
	home := t.TempDir()
	wt := t.TempDir()
	if err := os.MkdirAll(filepath.Join(wt, ".git", "info"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := RenderAgyWorkspace(Env{Home: home}, "task", wt, "# Role: task\n"); err != nil {
		t.Fatal(err)
	}
	ex, err := os.ReadFile(filepath.Join(wt, ".git", "info", "exclude"))
	if err != nil || !strings.Contains(string(ex), "/.agents/") {
		t.Fatalf("exclude missing /.agents/: %q (%v)", string(ex), err)
	}
	rule, err := os.ReadFile(filepath.Join(wt, ".agents", "rules", "hivemill-role.md"))
	if err != nil || string(rule) != "# Role: task\n" {
		t.Fatalf("role rule: %q (%v)", string(rule), err)
	}
	raw, err := os.ReadFile(filepath.Join(wt, ".agents", "hooks.json"))
	if err != nil {
		t.Fatal(err)
	}
	var doc map[string]map[string]any
	if err := json.Unmarshal(raw, &doc); err != nil {
		t.Fatal(err)
	}
	if _, ok := doc["hivemill-guard"]["PreToolUse"].([]any); !ok {
		t.Fatalf("PreToolUse not array: %v", doc)
	}
	if _, ok := doc["hivemill-guard"]["Stop"].([]any); !ok {
		t.Fatalf("Stop not array: %v", doc)
	}
}

func TestHeadlessJudgeAgyVerdict(t *testing.T) {
	home := t.TempDir()
	wt := t.TempDir()
	s, err := CreateSQLite(filepath.Join(home, "factory.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	if err := s.SetCfg("judge_runtime", "agy"); err != nil {
		t.Fatal(err)
	}
	if _, err := s.db.Exec(`INSERT INTO projects(id,name,repo_path,gh_repo,created) VALUES('p1','p1',?,'o/r','2026-12-13T00:00:00Z')`, wt); err != nil {
		t.Fatal(err)
	}
	if _, err := s.db.Exec(`INSERT INTO goals(id,project_id,title,status,created,updated) VALUES('G-001','p1','g','active','2026-12-13T00:00:00Z','2026-12-13T00:00:00Z')`); err != nil {
		t.Fatal(err)
	}
	if _, err := s.db.Exec(`INSERT INTO tasks(id,goal_id,title,spec,acceptance,status,created,updated) VALUES('T-0001','G-001','t','s','1. ok - cmd:true => exit 0','in_review','2026-12-13T00:00:00Z','2026-12-13T00:00:00Z')`); err != nil {
		t.Fatal(err)
	}
	run := &Run{
		Task:     "T-0001",
		Goal:     "G-001",
		Project:  "p1",
		Repo:     "o/r",
		Base:     "main",
		Worktree: wt,
		Branch:   "factory/t-0001",
		State:    Gated,
		Head:     "abc1234",
		PRURL:    "https://github.com/o/r/pull/1",
	}
	if err := s.PutRun(run); err != nil {
		t.Fatal(err)
	}
	verdictResp, _ := json.Marshal(map[string]string{
		"response": "```json\n{\"verdict\":\"MERGE\",\"reasons\":[\"all criteria met\"],\"changes\":[{\"file\":\"a.go\",\"change\":\"fix\",\"criterion\":\"1. ok\"}]}\n```",
	})
	r := &Runner{
		Env:   Env{Home: home, UserHome: t.TempDir()},
		Store: s,
		Log:   Log{Path: filepath.Join(home, "events.jsonl")},
		Out:   io.Discard,
		Tools: Tools{
			Sh: func(dir string, timeout time.Duration, env []string, argv ...string) (int, string) {
				if len(argv) == 0 || argv[0] != "agy" {
					t.Fatalf("expected agy invocation, got %v", argv)
				}
				return 0, string(verdictResp)
			},
		},
	}
	if err := r.runHeadlessJudge(run, RuntimeAgy, "agy-judge-t-0001-r1", "claude-sonnet-5-5", "medium", ".hivemill/judge-packet-r1.md", "packet", false, ""); err != nil {
		t.Fatal(err)
	}
	if run.State != Judged {
		t.Fatalf("run.State = %q, want %q", run.State, Judged)
	}
}

func TestCodexRoutingAndWorkspace(t *testing.T) {
	if !validRuntime(RuntimeCodex) {
		t.Fatalf("expected %q to be a valid runtime", RuntimeCodex)
	}
	if err := checkRoutingCfg("runtime", RuntimeCodex); err != nil {
		t.Fatalf("checkRoutingCfg(runtime, codex) unexpected error: %v", err)
	}
	if err := checkRoutingCfg("judge_runtime", RuntimeCodex); err != nil {
		t.Fatalf("checkRoutingCfg(judge_runtime, codex) unexpected error: %v", err)
	}
	if got := CodexEffort("max"); got != "high" {
		t.Fatalf("CodexEffort(max) = %q, want high", got)
	}
	if got := CodexModelArg("local/gpt-5.4-mini"); got != "gpt-5.4-mini" {
		t.Fatalf("CodexModelArg = %q, want gpt-5.4-mini", got)
	}

	dir := t.TempDir()
	if err := RenderCodexWorkspace(Env{}, "coder", dir, "# Task\nDo work\n"); err != nil {
		t.Fatalf("RenderCodexWorkspace failed: %v", err)
	}
	if _, err := os.Stat(filepath.Join(dir, "AGENTS.md")); err != nil {
		t.Fatalf("missing AGENTS.md: %v", err)
	}
	hooksRaw, err := os.ReadFile(filepath.Join(dir, ".codex", "hooks.json"))
	if err != nil {
		t.Fatalf("missing .codex/hooks.json: %v", err)
	}
	hooksStr := string(hooksRaw)
	if !strings.Contains(hooksStr, "guard --home") || !strings.Contains(hooksStr, "gate hook") {
		t.Fatalf("unexpected .codex/hooks.json content:\n%s", hooksStr)
	}
	if strings.Contains(hooksStr, "--agy-adapter") {
		t.Fatalf(".codex/hooks.json should not use --agy-adapter:\n%s", hooksStr)
	}
}
