package guard

import (
	"bytes"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func runAgyAdapterTest(t *testing.T, args []string, payload string) (int, map[string]any) {
	t.Helper()
	var out, errs bytes.Buffer
	code := AgyAdapter(args, strings.NewReader(payload), &out, &errs, inProcessGuard)
	var doc map[string]any
	if err := json.Unmarshal(bytes.TrimSpace(out.Bytes()), &doc); err != nil {
		t.Fatalf("invalid stdout JSON %q: %v (stderr: %q)", out.String(), err, errs.String())
	}
	return code, doc
}

func TestAgyAdapterRunCommandAllowAndDeny(t *testing.T) {
	code, doc := runAgyAdapterTest(t, []string{"--role", "coder"},
		`{"conversationId":"c1","cwd":"/tmp","hookEventName":"PreToolUse","toolCall":{"id":"t1","name":"run_command","args":{"CommandLine":"echo ok"}}}`)
	if code != 0 || doc["decision"] != "allow" {
		t.Fatalf("allow: code=%d doc=%v", code, doc)
	}

	code, doc = runAgyAdapterTest(t, []string{"--role", "coder"},
		`{"conversationId":"c1","cwd":"/tmp","hookEventName":"PreToolUse","toolCall":{"id":"t2","name":"run_command","args":{"CommandLine":"sudo id"}}}`)
	if code != 0 || doc["decision"] != "deny" {
		t.Fatalf("deny: code=%d doc=%v", code, doc)
	}
	if reason, _ := doc["reason"].(string); !strings.Contains(reason, "blocked") {
		t.Fatalf("expected blocked reason, got %q", reason)
	}
}

func TestAgyAdapterLiveHomeWriteDeniedWorktreeAllowed(t *testing.T) {
	live := t.TempDir()
	t.Setenv("WORKER_GUARD_LIVE_HOME", live)
	wt := filepath.Join(live, "worktrees", "G-1-T-1")
	if err := os.MkdirAll(wt, 0o755); err != nil {
		t.Fatal(err)
	}

	liveFile := filepath.Join(live, "go", "main.go")
	code, doc := runAgyAdapterTest(t, []string{"--role", "coder"},
		`{"cwd":"`+live+`","toolCall":{"name":"write_file","args":{"Path":"`+liveFile+`"}}}`)
	if code != 0 || doc["decision"] != "deny" {
		t.Fatalf("live home write: code=%d doc=%v", code, doc)
	}

	wtFile := filepath.Join(wt, "main.go")
	code, doc = runAgyAdapterTest(t, []string{"--role", "coder"},
		`{"cwd":"`+wt+`","toolCall":{"name":"write_file","args":{"Path":"`+wtFile+`"}}}`)
	if code != 0 || doc["decision"] != "allow" {
		t.Fatalf("worktree write: code=%d doc=%v", code, doc)
	}
}

func TestAgyAdapterMalformedJSONDeniesWithExitZero(t *testing.T) {
	code, doc := runAgyAdapterTest(t, []string{"--role", "coder"}, `{not-json`)
	if code != 0 || doc["decision"] != "deny" {
		t.Fatalf("malformed: code=%d doc=%v", code, doc)
	}
}

func TestCheckApplyPatchLiveHome(t *testing.T) {
	liveHome := t.TempDir()
	t.Setenv("WORKER_GUARD_LIVE_HOME", liveHome)
	t.Setenv("FACTORY_HOME", liveHome)
	t.Setenv("FACTORY_LIVE_HOME", liveHome)
	t.Setenv("HIVEMILL_LIVE_HOME", liveHome)

	// Patch targeting live home must be blocked.
	code, msg := checkApplyPatchLiveHome(map[string]any{
		"cwd": liveHome,
		"tool_input": map[string]any{
			"input": "*** Begin Patch\n*** Update File: go/internal/guard/hookmain.go\n@@\n*** End Patch\n",
		},
	})
	if code != 2 || msg == "" {
		t.Fatalf("expected block (code=2) for live-home patch, got code=%d msg=%q", code, msg)
	}

	// Patch targeting a worktree outside live home must be allowed.
	code, msg = checkApplyPatchLiveHome(map[string]any{
		"cwd": "/tmp/worktree-123",
		"tool_input": map[string]any{
			"input": "*** Begin Patch\n*** Update File: go/internal/guard/hookmain.go\n@@\n*** End Patch\n",
		},
	})
	if code != 0 || msg != "" {
		t.Fatalf("expected allow (code=0) for worktree patch, got code=%d msg=%q", code, msg)
	}
}
