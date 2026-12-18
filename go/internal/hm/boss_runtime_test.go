package hm

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// TestBossRuntimeLaunchesItsRuntime: the boss runs on boss_runtime, and its model is checked against that runtime (a
// deepseek id is refused on the claude boss and accepted on omp), so a host without the claude binary still opens it.
func TestBossRuntimeLaunchesItsRuntime(t *testing.T) {
	r, s, f := plannerRunner(t, "")
	if err := s.SetCfg("boss_runtime", "nope"); err == nil {
		t.Fatal("boss_runtime accepted an unknown runtime")
	}
	if err := s.SetCfg("boss_model", "deepseek-v4.1-flash"); err == nil {
		t.Fatal("boss_model accepted a deepseek id on the claude boss")
	}
	if err := s.SetCfg("boss_runtime", RuntimeOmp); err != nil {
		t.Fatal(err)
	}
	if err := s.SetCfg("boss_model", "deepseek-v4.1-flash"); err != nil {
		t.Fatalf("boss_model refused a deepseek id on an omp boss: %v", err)
	}
	f.terms = []Terminal{{Name: BossName, Agent: "omp", Status: "idle"}} // ready, not yet live
	if err := r.BossStart(); err != nil {
		t.Fatal(err)
	}
	script, err := os.ReadFile(filepath.Join(r.Env.StateDir(), "spawn", "boss.sh"))
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{"omp", "--model deepseek-v4.1-flash", "--thinking medium",
		"--hook " + filepath.Join(r.Env.StateDir(), "boss", ".omp", "hooks", "hivemill-boss.ts")} {
		if !strings.Contains(string(script), want) {
			t.Errorf("boss spawn script lacks %q: %s", want, script)
		}
	}
	if rt, err := r.bossRuntime(); err != nil || rt != RuntimeOmp {
		t.Fatalf("bossRuntime %q, %v", rt, err)
	}
}
