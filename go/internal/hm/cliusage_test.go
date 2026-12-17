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

// agyEnvelope is agy -p --output-format json: the result, the usage counters and (with the statusLine hook) the cost.
var agyEnvelope = agyEnvelopeWith("```json\n{\"verdict\":\"MERGE\",\"reasons\":[\"ok\"],\"changes\":[]}\n```")

// agyEnvelopeWith builds agy -p --output-format json's envelope: the result, the usage counters and the cost payload.
func agyEnvelopeWith(result string) string {
	b, _ := json.Marshal(map[string]any{
		"result": result,
		"usage": map[string]any{"input_tokens": 40000, "output_tokens": 3000, "thinking_tokens": 2000, "cache_read_tokens": 9000, "total_tokens": 54000},
		"cost": map[string]any{"total_usd": 0.1234, "subagent_usd": 0.0101},
	})
	return string(b)
}

func TestParseCliUsageAgy(t *testing.T) {
	u := ParseCliUsage(RuntimeAgy, agyEnvelope)
	if u == nil {
		t.Fatalf("agy envelope reported no usage")
	}
	if u.In != 40000 || u.Out != 5000 || u.CacheRead != 9000 {
		t.Fatalf("agy usage = in %d out %d cache %d, want 40000 5000 9000 (thinking counts as output)", u.In, u.Out, u.CacheRead)
	}
	if u.USD == nil || *u.USD != 0.1234 {
		t.Fatalf("agy USD = %v, want 0.1234 from cost.total_usd", u.USD)
	}
}

func TestParseCliUsageClaude(t *testing.T) {
	out := `{"type":"result","subtype":"success","total_cost_usd":0.25,
  "usage":{"input_tokens":1200,"output_tokens":300,"cache_read_input_tokens":700,"cache_creation_input_tokens":100}}`
	u := ParseCliUsage(RuntimeClaude, out)
	if u == nil {
		t.Fatalf("claude result envelope reported no usage")
	}
	if u.In != 1200 || u.Out != 300 || u.CacheRead != 700 || u.CacheWrite != 100 {
		t.Fatalf("claude usage = %+v", u)
	}
	if u.USD == nil || *u.USD != 0.25 {
		t.Fatalf("claude USD = %v, want 0.25 from total_cost_usd", u.USD)
	}
}

func TestParseCliUsageCodexJSONL(t *testing.T) {
	out := strings.Join([]string{
		`{"type":"thread.started","thread_id":"t1"}`,
		`{"type":"item.completed","item":{"type":"agent_message","text":"Working..."}}`,
		`{"type":"turn.completed","usage":{"input_tokens":900,"output_tokens":40,"cached_input_tokens":500}}`,
	}, "\n")
	u := ParseCliUsage(RuntimeCodex, out)
	if u == nil {
		t.Fatalf("codex JSONL reported no usage")
	}
	if u.In != 900 || u.Out != 40 || u.CacheRead != 500 {
		t.Fatalf("codex usage = %+v, want the turn.completed totals", u)
	}
	if u.USD != nil {
		t.Fatalf("codex USD = %v, want nil (codex reports tokens, not USD)", *u.USD)
	}
}

// A text-only runtime (omp, pi) reports no usage: nil, not zero usage, so the budget reports unpriced.
func TestParseCliUsageTextIsNil(t *testing.T) {
	for _, rt := range []string{RuntimeOmp, RuntimePi} {
		if u := ParseCliUsage(rt, "Working...\n```json\n{\"verdict\":\"MERGE\"}\n```\n"); u != nil {
			t.Fatalf("%s text output gave usage %+v, want nil", rt, u)
		}
	}
	if u := ParseCliUsage(RuntimeAgy, ""); u != nil {
		t.Fatalf("empty output gave usage %+v, want nil", u)
	}
}

// The statusLine hook stores agy's cost payload; AgyCostUSD reads cost.total_usd from it, and nil when it never fired.
func TestAgyCostCapture(t *testing.T) {
	home := t.TempDir()
	args, path := AgyCostCapture(home, "agy-judge-t-0001-r1-a1")
	if len(args) != 2 || args[0] != "--settings" || !strings.Contains(args[1], "statusLine") {
		t.Fatalf("AgyCostCapture args = %v, want --settings with statusLine", args)
	}
	if path == "" {
		t.Fatalf("AgyCostCapture gave no cost path")
	}
	var settings struct {
		StatusLine struct{ Type, Command string }
	}
	if json.Unmarshal([]byte(args[1]), &settings) != nil || settings.StatusLine.Type != "command" {
		t.Fatalf("settings JSON unreadable: %s", args[1])
	}
	hook := strings.Trim(strings.Fields(settings.StatusLine.Command)[0], "'")
	if st, err := os.Stat(hook); err != nil || st.Mode()&0o111 == 0 {
		t.Fatalf("hook %s is not an executable file: %v", hook, err)
	}
	if got := AgyCostUSD(path); got != nil {
		t.Fatalf("AgyCostUSD before the hook fired = %v, want nil", *got)
	}
	if err := os.WriteFile(path, []byte(`{"cost":{"total_usd":0.42,"subagent_usd":0.02},"quota":{"used":1}}`), 0o600); err != nil {
		t.Fatal(err)
	}
	if got := AgyCostUSD(path); got == nil || *got != 0.42 {
		t.Fatalf("AgyCostUSD = %v, want 0.42", got)
	}
}

// hm_session_usage stores one row per session and UsageUSD splits judge and coding spend; a row without USD is unpriced.
func TestUsageStoreSplitsByRole(t *testing.T) {
	s, err := CreateSQLite(filepath.Join(t.TempDir(), "factory.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	usd := func(v float64) *float64 { return &v }
	for _, u := range []SessionUsage{
		{SID: "s1", Task: "T-1", Role: "judge", Model: "m", Runtime: RuntimeAgy, Source: "cli-json", In: 10, USD: usd(0.5)},
		{SID: "s2", Task: "T-1", Role: "task", Model: "m", Runtime: RuntimeAgy, Source: "cli-json", In: 10, USD: usd(0.25)},
		{SID: "s3", Task: "T-1", Role: "judge", Model: "m", Runtime: RuntimeOmp, Source: "cli-json-unpriced", In: 10},
	} {
		if err := s.PutUsage(u); err != nil {
			t.Fatal(err)
		}
	}
	if err := s.PutUsage(SessionUsage{SID: "s1", Task: "T-1", Role: "judge", Model: "m", Runtime: RuntimeAgy, Source: "cli-json", In: 20, USD: usd(0.75)}); err != nil {
		t.Fatal(err)
	}
	rows, err := s.Usage("T-1")
	if err != nil || len(rows) != 3 {
		t.Fatalf("Usage rows = %d (%v), want 3 (one per sid)", len(rows), err)
	}
	coding, judge, unpriced, err := s.UsageUSD("T-1")
	if err != nil {
		t.Fatal(err)
	}
	if judge != 0.75 || coding != 0.25 || unpriced != 1 {
		t.Fatalf("UsageUSD = judge %.2f coding %.2f unpriced %d, want 0.75 0.25 1", judge, coding, unpriced)
	}
}

// A headless agy judge records its usage row for the judge session, so judge_budget_usd counts it.
func TestAgyJudgeRecordsUsage(t *testing.T) {
	home := t.TempDir()
	wt := filepath.Join(home, "wt")
	if err := os.MkdirAll(wt, 0o755); err != nil {
		t.Fatal(err)
	}
	s, err := CreateSQLite(filepath.Join(home, "factory.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	if _, err := s.db.Exec(`INSERT INTO projects(id,name,repo_path,gh_repo,created) VALUES('p1','p1',?,'o/r','2026-12-13T00:00:00Z')`, wt); err != nil {
		t.Fatal(err)
	}
	if _, err := s.db.Exec(`INSERT INTO goals(id,project_id,title,status,created,updated) VALUES('G-001','p1','g','active','2026-12-13T00:00:00Z','2026-12-13T00:00:00Z')`); err != nil {
		t.Fatal(err)
	}
	if _, err := s.db.Exec(`INSERT INTO tasks(id,goal_id,title,spec,acceptance,status,created,updated) VALUES('T-0001','G-001','t','s','1. ok - cmd:true => exit 0','in_review','2026-12-13T00:00:00Z','2026-12-13T00:00:00Z')`); err != nil {
		t.Fatal(err)
	}
	run := &Run{Task: "T-0001", Goal: "G-001", Project: "p1", Repo: "o/r", Base: "main", Worktree: wt,
		Branch: "factory/t-0001", State: Gated, Head: "abc1234", PRURL: "https://github.com/o/r/pull/1"}
	if err := s.PutRun(run); err != nil {
		t.Fatal(err)
	}
	r := &Runner{
		Env:   Env{Home: home, UserHome: t.TempDir()},
		Store: s,
		Log:   Log{Path: filepath.Join(home, "events.jsonl")},
		Out:   io.Discard,
		Tools: Tools{Sh: func(dir string, timeout time.Duration, env []string, argv ...string) (int, string) {
			if len(argv) == 0 || argv[0] != "agy" {
				t.Fatalf("expected agy invocation, got %v", argv)
			}
			// the judge is a user command: HOME and PATH come from the runner's env, and the run marker is appended
			var home, marker bool
			for _, kv := range env {
				home = home || strings.HasPrefix(kv, "HOME=")
				marker = marker || strings.HasPrefix(kv, runMarkerVar+"=T-0001/")
			}
			if !home || !marker {
				t.Fatalf("judge env lacks HOME or the run marker: %v", env)
			}
			return 0, agyEnvelope
		}},
	}
	if err := r.runHeadlessJudge(run, RuntimeAgy, "agy-judge-t-0001-r1", "gemini-4-carbon", "high",
		".hivemill/judge-packet-r1.md", "packet", false, ""); err != nil {
		t.Fatal(err)
	}
	rows, err := s.Usage("T-0001")
	if err != nil || len(rows) != 1 {
		t.Fatalf("judge usage rows = %d (%v), want 1", len(rows), err)
	}
	u := rows[0]
	if u.Role != "judge" || u.Runtime != RuntimeAgy || u.In != 40000 || u.Out != 5000 {
		t.Fatalf("judge usage row = %+v", u)
	}
	if u.USD == nil || *u.USD != 0.1234 {
		t.Fatalf("judge USD = %v, want 0.1234 from the envelope cost", u.USD)
	}
	coding, judge, unpriced, err := s.UsageUSD("T-0001")
	if err != nil || judge != 0.1234 || coding != 0 || unpriced != 0 {
		t.Fatalf("UsageUSD = judge %.4f coding %.4f unpriced %d (%v)", judge, coding, unpriced, err)
	}
}
