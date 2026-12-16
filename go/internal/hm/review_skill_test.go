package hm

import (
	"os"
	"path/filepath"
	"testing"
	"time"
)

// pi and omp record a skill run as a skill-prompt custom message, so ReviewRan reads that record too.
func TestSessionSkillRan(t *testing.T) {
	home := t.TempDir()
	sid := "11111111-2222-3333-4444-555555555555"
	line := `{"type":"custom_message","customType":"skill-prompt","content":"[IMPORTANT: User invoked the \"code-review\" skill; follow its instructions.]"}`
	dir := filepath.Join(home, ".omp", "agent", "sessions", "-wt")
	if err := os.MkdirAll(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	f := filepath.Join(dir, "2026-01-01T00-00-00-000Z_"+sid+".jsonl")
	if err := os.WriteFile(f, []byte(line+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	r := &Runner{Env: Env{UserHome: home}}
	since := time.Now().Add(-time.Minute)
	if !r.sessionSkillRan(sid, since, "code-review") {
		t.Fatal("the omp skill-prompt record was not seen")
	}
	if r.sessionSkillRan(sid, since, "h-reason") {
		t.Fatal("another skill matched code-review")
	}
	if r.sessionSkillRan(sid, time.Now().Add(time.Hour), "code-review") {
		t.Fatal("a record older than the round start matched")
	}
	if r.sessionSkillRan("", since, "code-review") {
		t.Fatal("an empty session id matched")
	}
	// pi writes the same record under its own agent directory
	pdir := filepath.Join(home, ".pi", "agent", "sessions", "-wt")
	if err := os.MkdirAll(pdir, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(pdir, "2026-01-01T00-00-00-000Z_"+sid+".jsonl"), []byte(line+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if !r.sessionSkillRan(sid, since, "code-review") {
		t.Fatal("the pi skill-prompt record was not seen")
	}
}

// omp is a supported runtime for the task and the judge.
func TestOmpRuntimeAccepted(t *testing.T) {
	for _, key := range []string{"runtime", "judge_runtime", "simple_runtime"} {
		if err := checkRoutingCfg(key, RuntimeOmp); err != nil {
			t.Fatal(err)
		}
	}
	if validRuntime("omp2") {
		t.Fatal("omp2 was accepted")
	}
}
