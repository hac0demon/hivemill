package hm

import (
	"path/filepath"
	"strings"
	"testing"
)

// A judge whose runtime reports no USD (omp text mode, agy print mode) spends nothing in dollars, so judge_budget_usd
// never bites; judge_token_budget caps its recorded tokens instead, and a priced judge still uses the dollar cap.
func TestJudgeTokenBudget(t *testing.T) {
	s, err := CreateSQLite(filepath.Join(t.TempDir(), "factory.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	r := &Runner{Env: Env{UserHome: t.TempDir()}, Store: s}
	usd := func(v float64) *float64 { return &v }
	for _, u := range []SessionUsage{
		{SID: "j1", Task: "T-1", Role: "judge", Model: "m", Runtime: RuntimeOmp, Source: "cli-json-unpriced", In: 300, Out: 200},
		{SID: "c1", Task: "T-1", Role: "task", Model: "m", Runtime: RuntimeOmp, Source: "cli-json-unpriced", In: 900},
	} {
		if err := s.PutUsage(u); err != nil {
			t.Fatal(err)
		}
	}
	if err := s.SetCfg("judge_budget_usd", "off"); err != nil {
		t.Fatal(err)
	}
	if why := r.judgeBudgetReason("T-1"); why != "" {
		t.Fatalf("no token budget configured: %q", why)
	}
	if err := s.SetCfg("judge_token_budget", "1000"); err != nil {
		t.Fatal(err)
	}
	if why := r.judgeBudgetReason("T-1"); why != "" {
		t.Fatalf("under the token budget: %q", why)
	}
	if err := s.SetCfg("judge_token_budget", "500"); err != nil {
		t.Fatal(err)
	}
	if why := r.judgeBudgetReason("T-1"); !strings.Contains(why, "judge token budget") || !strings.Contains(why, "500 tokens") {
		t.Fatalf("at the token budget: %q", why)
	}
	// a priced judge row keeps the dollar cap
	if err := s.PutUsage(SessionUsage{SID: "j2", Task: "T-1", Role: "judge", Model: "m", Runtime: RuntimeAgy, Source: "cli-json", In: 10, USD: usd(5)}); err != nil {
		t.Fatal(err)
	}
	if err := s.SetCfg("judge_budget_usd", "1"); err != nil {
		t.Fatal(err)
	}
	if why := r.judgeBudgetReason("T-1"); !strings.Contains(why, "judge budget:") {
		t.Fatalf("priced judge not capped in dollars: %q", why)
	}
}
