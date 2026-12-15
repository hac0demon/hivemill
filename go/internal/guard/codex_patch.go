package guard

import (
	"fmt"
	"strings"
)

// checkApplyPatchLiveHome inspects Codex's apply_patch tool payload and blocks
// any patch targeting the live checkout (as determined by agyLiveHomeWrite).
func checkApplyPatchLiveHome(data map[string]any) (int, string) {
	cwd, _ := data["cwd"].(string)
	ti, _ := data["tool_input"].(map[string]any)
	patch, _ := ti["input"].(string)
	if patch == "" {
		patch, _ = ti["patch"].(string)
	}
	if patch == "" {
		patch, _ = data["input"].(string)
	}
	for _, line := range strings.Split(patch, "\n") {
		var p string
		switch {
		case strings.HasPrefix(line, "*** Add File: "):
			p = strings.TrimSpace(strings.TrimPrefix(line, "*** Add File: "))
		case strings.HasPrefix(line, "*** Update File: "):
			p = strings.TrimSpace(strings.TrimPrefix(line, "*** Update File: "))
		case strings.HasPrefix(line, "*** Delete File: "):
			p = strings.TrimSpace(strings.TrimPrefix(line, "*** Delete File: "))
		case strings.HasPrefix(line, "*** Move to: "):
			p = strings.TrimSpace(strings.TrimPrefix(line, "*** Move to: "))
		}
		if p != "" && agyLiveHomeWrite(p, cwd) {
			return 2, fmt.Sprintf("BLOCKED: apply_patch target %q is inside the live checkout; edit inside your task worktree instead.", p)
		}
	}
	return 0, ""
}
