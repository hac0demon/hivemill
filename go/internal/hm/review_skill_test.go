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

// omp runs a skill in a nested session with its own id; the gate finds it by the worktree the session records as cwd.
func TestWorktreeSkillRan(t *testing.T) {
	home := t.TempDir()
	wt := filepath.Join(home, "worktrees", "G-001-T-0001")
	dir := filepath.Join(home, ".omp", "agent", "sessions", "-worktrees-G-001-T-0001")
	if err := os.MkdirAll(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	rec := `{"type":"session","version":3,"id":"01a2","cwd":"` + wt + `"}` + "\n" +
		`{"type":"custom_message","customType":"skill-prompt","content":"[IMPORTANT: User invoked the \"code-review\" skill; follow its instructions.]"}` + "\n"
	f := filepath.Join(dir, "2026-01-01T00-00-00-000Z_01a27dd0-07de-720a-8f3e-29c22e66848b.jsonl")
	if err := os.WriteFile(f, []byte(rec), 0o600); err != nil {
		t.Fatal(err)
	}
	r := &Runner{Env: Env{UserHome: home}}
	since := time.Now().Add(-time.Minute)
	if !r.worktreeSkillRan(wt, since, "code-review") {
		t.Fatal("the nested session record was not seen")
	}
	if r.worktreeSkillRan(filepath.Join(home, "worktrees", "other"), since, "code-review") {
		t.Fatal("another worktree matched")
	}
	if r.worktreeSkillRan("", since, "code-review") {
		t.Fatal("an empty worktree matched")
	}
	if r.worktreeSkillRan(wt, since, "h-reason") {
		t.Fatal("another skill matched code-review")
	}
}

// omp and pi have no slash commands: they load a skill's instructions, so a session log that names the skill's SKILL.md
// (or its skill:// URL) counts as the skill having run in this round.
func TestSessionSkillRead(t *testing.T) {
	home := t.TempDir()
	sid := "aaaaaaaa-bbbb-cccc-dddd-eeeeeeeeeeee"
	dir := filepath.Join(home, ".omp", "agent", "sessions", "-wt")
	if err := os.MkdirAll(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	read := `{"type":"message","message":{"role":"toolResult","content":[{"type":"text","text":"# Code review\nRead /home/main/.claude/skills/code-review/SKILL.md before reviewing."}]}}`
	if err := os.WriteFile(filepath.Join(dir, "2026-01-01T00-00-00-000Z_"+sid+".jsonl"), []byte(read+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	r := &Runner{Env: Env{UserHome: home}}
	since := time.Now().Add(-time.Minute)
	if !r.sessionSkillRan(sid, since, "code-review") {
		t.Fatal("the loaded code-review SKILL.md was not seen")
	}
	if r.sessionSkillRan(sid, since, "h-reason") {
		t.Fatal("another skill's read matched code-review")
	}
	url := filepath.Join(home, ".pi", "agent", "sessions", "-wt")
	if err := os.MkdirAll(url, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(url, "2026-01-01T00-00-00-000Z_"+sid+".jsonl"), []byte(`{"type":"message","message":{"content":"read skill://code-review"}}`+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if !r.sessionSkillRan(sid, since, "code-review") {
		t.Fatal("the skill:// URL read was not seen")
	}
}
