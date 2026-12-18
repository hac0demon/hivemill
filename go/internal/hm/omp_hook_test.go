package hm

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// omp reads its own hook file (not agy's .agents/hooks.json): RenderOmpWorkspace writes a session_stop module that
// forwards the stop to the runner's gate hook, and excludes /.omp/ from the worktree.
func TestRenderOmpWorkspace(t *testing.T) {
	dir := t.TempDir()
	if err := os.MkdirAll(filepath.Join(dir, ".git", "info"), 0o755); err != nil {
		t.Fatal(err)
	}
	hook, err := RenderOmpWorkspace(Env{}, "coder", dir, "")
	if err != nil {
		t.Fatal(err)
	}
	if want := filepath.Join(dir, ".omp", "hooks", "hivemill-stop.ts"); hook != want {
		t.Fatalf("hook path = %q, want %q", hook, want)
	}
	b, err := os.ReadFile(hook)
	if err != nil {
		t.Fatal(err)
	}
	s := string(b)
	for _, want := range []string{`pi.on("session_stop"`, `export default function`, `"gate hook"`, `session_id`, `last_assistant_message`, `stop_hook_active`} {
		if !strings.Contains(s, want) {
			t.Fatalf("hook file lacks %q:\n%s", want, s)
		}
	}
	ex, err := os.ReadFile(filepath.Join(dir, ".git", "info", "exclude"))
	if err != nil || !strings.Contains(string(ex), "/.omp/") {
		t.Fatalf("git exclude = %q (%v), want /.omp/", ex, err)
	}
	// a judge session gets the judge hook, so the verdict is recorded from the stop
	judgeHook, err := RenderOmpWorkspace(Env{}, "task-judge", dir, "")
	if err != nil {
		t.Fatal(err)
	}
	jb, _ := os.ReadFile(judgeHook)
	if !strings.Contains(string(jb), `"judge hook"`) || strings.Contains(string(jb), `"gate hook"`) {
		t.Fatalf("judge hook file is not the judge one:\n%s", jb)
	}
	// the boss gets its own hook: omp's input event forwards the owner's prompt, with the session id StartSession gave it
	bossHook, err := RenderOmpWorkspace(Env{}, BossName, dir, "sid-boss")
	if err != nil {
		t.Fatal(err)
	}
	if want := filepath.Join(dir, ".omp", "hooks", "hivemill-boss.ts"); bossHook != want {
		t.Fatalf("boss hook path = %q, want %q", bossHook, want)
	}
	bb, _ := os.ReadFile(bossHook)
	bs := string(bb)
	for _, want := range []string{`pi.on("input"`, `["boss", "hook"]`, `const SID = "sid-boss"`, "hook_event_name"} {
		if !strings.Contains(bs, want) {
			t.Fatalf("boss hook file lacks %q:\n%s", want, bs)
		}
	}
	if strings.Contains(bs, "session_stop") {
		t.Fatalf("the boss hook registered a stop hook (the boss runs no run):\n%s", bs)
	}
}

// A session that ended without its Stop hook (its terminal is "done") is gated by the runner itself, once per session
// end. An idle terminal is waiting at its prompt, and a lost one goes to the resume path instead.
func TestFinishedWithoutStop(t *testing.T) {
	r := &Runner{}
	run := &Run{Task: "T-1", Agent: "claude-coder-t-1", State: Working}
	done := []Terminal{{Name: run.Agent, State: "live", Status: "done"}}
	if !r.finishedWithoutStop(run, done) {
		t.Fatal("a finished session was not seen")
	}
	for _, st := range []string{"idle", "working"} {
		if r.finishedWithoutStop(run, []Terminal{{Name: run.Agent, State: "live", Status: st}}) {
			t.Fatalf("%s terminal treated as a finished session", st)
		}
	}
	run.StopHookAt = nowISO()
	if r.finishedWithoutStop(run, done) {
		t.Fatal("a second stop for the same session end")
	}
	run.StopHookAt = ""
	run.State = Gated
	if r.finishedWithoutStop(run, done) {
		t.Fatal("a run that is not working was advanced")
	}
	run.State = Working
	if r.finishedWithoutStop(run, []Terminal{{Name: "other", State: "live", Status: "done"}}) {
		t.Fatal("another session terminal matched")
	}
	if r.finishedWithoutStop(run, []Terminal{{Name: run.Agent, State: "gone", Status: "done"}}) {
		t.Fatal("a lost terminal took the gate path instead of the resume path")
	}
}

// A resumed session runs the run's own runtime: a Launch without Runtime starts claude, which failed an omp resume
// ("env: claude: No such file or directory"). A judge resume takes the judge runtime.
func TestResumeRuntime(t *testing.T) {
	s, err := CreateSQLite(filepath.Join(t.TempDir(), "factory.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	r := &Runner{Store: s}
	run := &Run{Task: "T-1", Runtime: RuntimeOmp}
	if got := r.resumeRuntime(run, "claude-coder-t-1-a1"); got != RuntimeOmp {
		t.Fatalf("resume runtime = %q, want omp", got)
	}
	run.Runtime = ""
	if got := r.resumeRuntime(run, "claude-coder-t-1-a1"); got != "" {
		t.Fatalf("resume runtime = %q, want the run empty runtime", got)
	}
	if err := s.SetCfg("judge_runtime", RuntimeAgy); err != nil {
		t.Fatal(err)
	}
	run.Runtime = RuntimeOmp
	if got := r.resumeRuntime(run, "claude-task-judge-t-1-r1"); got != RuntimeAgy {
		t.Fatalf("judge resume runtime = %q, want agy", got)
	}
}
