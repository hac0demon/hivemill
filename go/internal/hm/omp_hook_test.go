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
	hook, err := RenderOmpWorkspace(Env{}, "coder", dir)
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
	judgeHook, err := RenderOmpWorkspace(Env{}, "task-judge", dir)
	if err != nil {
		t.Fatal(err)
	}
	jb, _ := os.ReadFile(judgeHook)
	if !strings.Contains(string(jb), `"judge hook"`) || strings.Contains(string(jb), `"gate hook"`) {
		t.Fatalf("judge hook file is not the judge one:\n%s", jb)
	}
}
