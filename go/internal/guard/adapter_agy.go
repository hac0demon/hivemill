package guard

import (
	"encoding/json"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"unicode/utf8"
)

// AgyAdapter translates Antigravity's PreToolUse JSON payload on stdin into worker-guard's
// Claude PreToolUse shape, runs the Go guard, and emits Antigravity's strict protojson decision
// on stdout with exit code 0 (Antigravity workspace hooks fail open on non-zero exit codes).
func AgyAdapter(args []string, stdin io.Reader, stdout, stderr io.Writer, run GuardRunner) (code int) {
	role, pyHook, hq := "", "", false
	for i := 0; i < len(args); i++ {
		name, val, hasVal := args[i], "", false
		if k := strings.IndexByte(name, '='); strings.HasPrefix(name, "--") && k > 0 {
			name, val, hasVal = name[:k], name[k+1:], true
		}
		need := func() bool {
			if hasVal {
				return true
			}
			if i+1 >= len(args) || looksLikeFlag(args[i+1]) {
				return false
			}
			i++
			val = args[i]
			return true
		}
		switch name {
		case "--hq":
			hq = true
		case "--role", "--py-hook":
			if !need() {
				return agyDeny(stdout, "agy-guard-adapter: argument "+name+": expected one argument")
			}
			if name == "--role" {
				role = val
			} else {
				pyHook = val
			}
		case "-h", "--help":
			fmt.Fprintln(stdout, "usage: worker-guard --agy-adapter [-h] [--role ROLE] [--hq] [--py-hook PATH]")
			return 0
		default:
			return agyDeny(stdout, "agy-guard-adapter: unrecognized argument "+args[i])
		}
	}
	defer func() {
		if r := recover(); r != nil {
			code = agyDeny(stdout, fmt.Sprintf("agy-guard-adapter: guard failed (%v)", r))
		}
	}()

	raw, err := io.ReadAll(io.LimitReader(stdin, MaxHookInput+1))
	if err != nil {
		return agyDeny(stdout, "agy-guard-adapter: reading stdin: "+err.Error())
	}
	if len(raw) > MaxHookInput {
		return agyDeny(stdout, "agy-guard-adapter: input larger than 1 MiB")
	}
	if !utf8.Valid(raw) {
		return agyDeny(stdout, "agy-guard-adapter: stdin is not valid UTF-8")
	}
	var data map[string]any
	if err := json.Unmarshal(raw, &data); err != nil || data == nil {
		return agyDeny(stdout, "agy-guard-adapter: invalid JSON on stdin")
	}

	tc, ok := data["toolCall"].(map[string]any)
	if !ok {
		return agyDeny(stdout, "agy-guard-adapter: missing toolCall object")
	}
	toolName, _ := tc["name"].(string)
	if toolName == "" {
		return agyDeny(stdout, "agy-guard-adapter: missing toolCall.name")
	}
	toolArgs, _ := tc["args"].(map[string]any)
	if toolArgs == nil {
		toolArgs = map[string]any{}
	}
	cwd, _ := data["cwd"].(string)
	convID, _ := data["conversationId"].(string)

	claudeTool, claudeInput, denyMsg := translateAgyTool(toolName, toolArgs)
	if denyMsg != "" {
		return agyDeny(stdout, denyMsg)
	}

	if !hq && role != "" && (claudeTool == "Edit" || claudeTool == "Write") {
		if p, _ := claudeInput["file_path"].(string); p != "" && agyLiveHomeWrite(p, cwd) {
			return agyDeny(stdout, "agy-guard-adapter: workers may not edit files in the live factory home outside worktrees/")
		}
	}

	guardArgs := []string{}
	if pyHook != "" {
		guardArgs = append(guardArgs, "--py-hook", pyHook)
	}
	if hq {
		guardArgs = append(guardArgs, "--hq")
	}
	if role != "" {
		guardArgs = append(guardArgs, "--role", role)
	}

	payload, err := json.Marshal(map[string]any{
		"tool_name":  claudeTool,
		"tool_input": claudeInput,
		"cwd":        cwd,
		"session_id": convID,
	})
	if err != nil {
		return agyDeny(stdout, "agy-guard-adapter: failed to encode guard payload")
	}

	rc, _, errText := run(guardArgs, payload)
	if rc == 0 {
		_, _ = io.WriteString(stdout, `{"decision":"allow"}`+"\n")
		return 0
	}
	reason := strings.TrimSpace(errText)
	if reason == "" {
		reason = fmt.Sprintf("worker-guard blocked %s (exit %d)", claudeTool, rc)
	}
	return agyDeny(stdout, reason)
}

func agyDeny(stdout io.Writer, reason string) int {
	b, _ := json.Marshal(map[string]string{
		"decision": "deny",
		"reason":   reason,
	})
	_, _ = stdout.Write(append(b, '\n'))
	return 0
}

func translateAgyTool(name string, args map[string]any) (tool string, input map[string]any, deny string) {
	str := func(keys ...string) string {
		for _, k := range keys {
			if v, ok := args[k].(string); ok && v != "" {
				return v
			}
		}
		return ""
	}
	switch name {
	case "run_command":
		cmd := str("CommandLine", "command")
		if cmd == "" {
			return "", nil, "agy-guard-adapter: run_command missing CommandLine"
		}
		return "Bash", map[string]any{"command": cmd}, ""
	case "read_file", "view_file", "view_file_outline", "view_code_item":
		return "Read", map[string]any{"file_path": str("Path", "AbsolutePath", "File", "file_path")}, ""
	case "grep_search", "find_by_name":
		return "Grep", map[string]any{"path": str("SearchPath", "SearchDirectory", "Path", "path")}, ""
	case "edit_file", "replace_file_content", "multi_replace_file_content":
		return "Edit", map[string]any{"file_path": str("Path", "TargetFile", "file_path")}, ""
	case "write_file", "write_to_file":
		return "Write", map[string]any{"file_path": str("Path", "TargetFile", "file_path")}, ""
	default:
		return name, args, ""
	}
}

func agyLiveHomeWrite(path, cwd string) bool {
	p := expandUser(path)
	if !strings.HasPrefix(p, "/") {
		if cwd == "" {
			cwd = "."
		}
		p = pyJoin(cwd, p)
	}
	p = pyRealpath(p)
	h := mustHost()
	homes := append([]string{}, analyzerLiveHomes()...)
	homes = append(homes, h.liveHomes...)
	if h.liveHome != "" {
		homes = append(homes, h.liveHome)
	}
	if o := os.Getenv("WORKER_GUARD_LIVE_HOME"); o != "" {
		homes = append(homes, pyRealpath(o))
	}
	for _, home := range homes {
		if home == "" {
			continue
		}
		if Under(p, home) && !Under(p, filepath.Join(home, "worktrees")) {
			return true
		}
	}
	return false
}
