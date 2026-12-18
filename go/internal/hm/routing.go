package hm

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"

	"factory/go/internal/shlex"
)

// Supported agent runtimes.
const (
	RuntimeClaude = "claude"
	RuntimePi     = "pi"
	RuntimeOmp    = "omp"
	RuntimeAgy    = "agy"
	RuntimeCodex  = "codex"
)

func validRuntime(rt string) bool {
	return rt == RuntimeClaude || rt == RuntimePi || rt == RuntimeOmp || rt == RuntimeAgy || rt == RuntimeCodex
}

func checkRoutingCfg(key, value string) error {
	switch key {
	case "runtime", "judge_runtime", "boss_runtime":
		if !validRuntime(value) {
			return fmt.Errorf("%s %q refused: use claude, pi, omp, agy or codex", key, value)
		}
	case "simple_runtime":
		if value != "" && !validRuntime(value) {
			return fmt.Errorf("simple_runtime %q refused: use empty, claude, pi, omp, agy or codex", value)
		}
	case "simple_model":
		if value != "" {
			return CheckRuntimeModel(RuntimeAgy, value)
		}
	case "local_base_url", "simple_base_url":
		if value != "" && !strings.HasPrefix(value, "http://") && !strings.HasPrefix(value, "https://") {
			return fmt.Errorf("%s %q refused: must start with http:// or https://", key, value)
		}
	case "simple_effort":
		if value != "" && value != "low" && value != "medium" && value != "high" && value != "xhigh" && value != "max" {
			return fmt.Errorf("simple_effort %q refused: use empty, low, medium, high, xhigh or max", value)
		}
	}
	return nil
}

// CheckRuntimeModel validates a model ID for the given runtime, always refusing Fable.
func CheckRuntimeModel(rt, m string) error {
	m = strings.TrimSpace(m)
	if m == "" || strings.ContainsAny(m, " \t\r\n") || strings.Contains(strings.ToLower(m), "fable") {
		return fmt.Errorf("model %q refused: empty, whitespace, or Fable", m)
	}
	if rt == "" || rt == RuntimeClaude {
		if strings.HasPrefix(m, "claude-") || (strings.HasPrefix(m, "local/") && len(strings.TrimPrefix(m, "local/")) > 0) {
			return nil
		}
		return fmt.Errorf("model %q refused for claude runtime: use claude-* or local/*", m)
	}
	return nil
}

// IsLocalModel reports whether the selected runtime/model routes to a local endpoint.
func IsLocalModel(rt, m, localBaseURL string) bool {
	if strings.HasPrefix(m, "local/") || strings.HasPrefix(m, "ollama/") {
		return true
	}
	return localBaseURL != "" && !strings.HasPrefix(m, "claude-") && !strings.HasPrefix(m, "gemini-")
}

// SimpleTask reports whether t is eligible for Round-1 simple/local model routing:
// non-release, not T3, no sensitive paths in scope, 1-2 criteria, and <= 2 scope paths.
func SimpleTask(home string, t *Task) bool {
	if t == nil || t.Kind == KindRelease || t.Tier == "T3" {
		return false
	}
	if risky, _ := Risk(home, t, nil); risky {
		return false
	}
	crit := len(Criteria(t.Acceptance))
	return crit >= 1 && crit <= 2 && scopePaths(t) <= 2
}

// TaskRoute selects the runtime, model, effort, and whether this is a Round-1 simple route.
// Round >= 2 automatically escalates back to the configured cloud runtime/model.
func (r *Runner) TaskRoute(t *Task, round int, changed []string) (rt, model, effort string, simple, risky bool, why string, err error) {
	baseRT := strings.TrimSpace(r.Store.Cfg("runtime"))
	if baseRT == "" {
		baseRT = RuntimeClaude
	}
	eff := strings.TrimSpace(r.Store.Cfg("effort"))
	if eff == "" {
		eff = "medium"
	}
	switch eff {
	case "low", "medium", "high", "xhigh", "max":
	default:
		return "", "", "", false, false, "", fmt.Errorf("effort %q must be low, medium, high, xhigh or max", eff)
	}
	risky, why = r.CoderRisk(t, changed)
	sm := strings.TrimSpace(r.Store.Cfg("simple_model"))
	if !risky && round <= 1 && sm != "" && SimpleTask(r.Env.Home, t) {
		srt := strings.TrimSpace(r.Store.Cfg("simple_runtime"))
		if srt == "" {
			srt = baseRT
		}
		if err := CheckRuntimeModel(srt, sm); err != nil {
			return "", "", "", false, false, "", err
		}
		if err := r.ModelRuntimeAgreement("", sm, srt); err != nil {
			return "", "", "", false, false, "", err
		}
		seff := strings.TrimSpace(r.Store.Cfg("simple_effort"))
		if seff == "" {
			seff = eff
		}
		return srt, sm, seff, true, false, "simple task", nil
	}
	m := strings.TrimSpace(r.Store.Cfg("model"))
	if risky {
		m = strings.TrimSpace(r.Store.Cfg("risk_model"))
	}
	if err := CheckRuntimeModel(baseRT, m); err != nil {
		return "", "", "", false, false, "", err
	}
	if err := r.ModelRuntimeAgreement("", m, baseRT); err != nil {
		return "", "", "", false, false, "", err
	}
	return baseRT, m, eff, false, risky, why, nil
}

// JudgeModelFor selects the model and effort for a judge running on jrt.
func (r *Runner) JudgeModelFor(jrt string, risky bool) (string, string, error) {
	m := strings.TrimSpace(r.Store.Cfg("model"))
	if risky {
		m = strings.TrimSpace(r.Store.Cfg("risk_model"))
	}
	if err := CheckRuntimeModel(jrt, m); err != nil {
		return "", "", err
	}
	if err := r.ModelRuntimeAgreement("", m, jrt); err != nil { // a model registered on another runtime cannot run here
		return "", "", err
	}
	eff := strings.TrimSpace(r.Store.Cfg("effort"))
	if eff == "" {
		eff = "medium"
	}
	return m, eff, nil
}

// AgyModelID maps a Hivemill model + effort into an `agy --model` identifier.
func AgyModelID(model, effort string) string {
	m := strings.TrimPrefix(strings.TrimSpace(model), "local/")
	tier := effort
	switch tier {
	case "":
		tier = "medium"
	case "xhigh", "max":
		if strings.HasPrefix(m, "claude-") || m == "gemini-4-carbon" {
			tier = "high"
		} else if tier == "max" {
			tier = "xhigh"
		}
	}
	switch m {
	case "claude-sonnet-5-5", "claude-opus-5-5", "gemini-4-neon", "gemini-4-carbon", "gemini-4-hydrogen":
		return m + "-" + tier
	default:
		return m
	}
}

// RenderAgyWorkspace writes .agents/rules/hivemill-role.md and .agents/hooks.json in cwd
// and excludes /.agents/ in .git/info/exclude when cwd is a git worktree/clone.
func RenderAgyWorkspace(e Env, role, cwd, promptText string) error {
	gitEx := filepath.Join(cwd, ".git", "info", "exclude")
	if st, err := os.Stat(filepath.Join(cwd, ".git")); err == nil && st.IsDir() {
		_ = os.MkdirAll(filepath.Dir(gitEx), 0o755)
		b, _ := os.ReadFile(gitEx)
		if !strings.Contains(string(b), "/.agents/") {
			_ = os.WriteFile(gitEx, append(b, []byte("\n/.agents/\n")...), 0o644)
		}
	}
	rulesDir := filepath.Join(cwd, ".agents", "rules")
	if err := os.MkdirAll(rulesDir, 0o755); err != nil {
		return err
	}
	if err := os.WriteFile(filepath.Join(rulesDir, "hivemill-role.md"), []byte(promptText), 0o600); err != nil {
		return err
	}
	bin, err := SelfBinary()
	if err != nil || !filepath.IsAbs(bin) {
		bin = "hivemill"
	}
	guardRole := "coder"
	stopSub := "gate agy-hook"
	if role == "task-judge" || role == "judge" {
		guardRole = "judge"
		stopSub = "judge agy-hook"
	}
	guardCmd := fmt.Sprintf("%s guard --home %s --agy-adapter --role %s || printf '{\"decision\":\"deny\",\"reason\":\"hivemill guard failed\"}\\n'",
		shlex.Quote(bin), shlex.Quote(e.Home), guardRole)
	stopCmd := fmt.Sprintf("%s %s || printf '{}\\n'", shlex.Quote(bin), stopSub)

	hooksDoc := map[string]any{
		"hivemill-guard": map[string]any{
			"PreToolUse": []any{
				map[string]any{
					"matcher": "*",
					"hooks": []any{
						map[string]any{"type": "command", "command": guardCmd, "timeout": 120},
					},
				},
			},
			"Stop": []any{
				map[string]any{"type": "command", "command": stopCmd, "timeout": 1800},
			},
		},
	}
	raw, err := json.MarshalIndent(hooksDoc, "", "  ")
	if err != nil {
		return err
	}
	return os.WriteFile(filepath.Join(cwd, ".agents", "hooks.json"), append(raw, '\n'), 0o600)
}

// CodexEffort maps Hivemill effort strings to Codex model_reasoning_effort values.
func CodexEffort(effort string) string {
	switch strings.ToLower(strings.TrimSpace(effort)) {
	case "low", "medium", "high":
		return strings.ToLower(strings.TrimSpace(effort))
	case "max", "xhigh":
		return "high"
	default:
		return ""
	}
}

// CodexModelArg strips any "local/" prefix and returns the model slug for codex -m.
func CodexModelArg(model string) string {
	return strings.TrimSpace(strings.TrimPrefix(model, "local/"))
}

// RenderOmpWorkspace writes the hook module omp loads with --hook (.omp/hooks/hivemill-stop.ts, or the boss's
// hivemill-boss.ts), excludes /.omp/ when cwd is a git worktree, and returns the hook file's absolute path. sid is the
// session id StartSession gives omp with --session-id: omp's hook payloads carry no session id, so the boss hook
// carries this one.
func RenderOmpWorkspace(e Env, role, cwd, sid string) (string, error) {
	if cwd == "" {
		return "", nil
	}
	gitEx := filepath.Join(cwd, ".git", "info", "exclude")
	if st, err := os.Stat(filepath.Join(cwd, ".git")); err == nil && st.IsDir() {
		_ = os.MkdirAll(filepath.Dir(gitEx), 0o755)
		b, _ := os.ReadFile(gitEx)
		if !strings.Contains(string(b), "/.omp/") {
			_ = os.WriteFile(gitEx, append(b, []byte("\n/.omp/\n")...), 0o644)
		}
	}
	dir := filepath.Join(cwd, ".omp", "hooks")
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return "", fmt.Errorf("mkdir .omp/hooks: %w", err)
	}
	bin, err := SelfBinary()
	if err != nil || !filepath.IsAbs(bin) {
		bin = "hivemill"
	}
	sub := "gate hook"
	if role == "task-judge" || role == "judge" {
		sub = "judge hook"
	}
	hook, text := filepath.Join(dir, "hivemill-stop.ts"), ompStopHook(bin, sub)
	if role == BossName { // the boss runs no run: its hook records the owner's prompts, as claude's UserPromptSubmit hook does
		hook, text = filepath.Join(dir, "hivemill-boss.ts"), ompBossHook(bin, sid)
	}
	if err := os.WriteFile(hook, []byte(text), 0o644); err != nil {
		return "", fmt.Errorf("write %s: %w", hook, err)
	}
	return hook, nil
}

// ompStopHook is the hook module. omp's session_stop event carries Claude's Stop shape (session_id, last_assistant_message,
// stop_hook_active), so the hook forwards it to the runner's hook command and returns its decision: a block continues the
// session with the gate's problems, as agy's .agents/hooks.json adapter does.
func ompStopHook(bin, sub string) string {
	return fmt.Sprintf(`import { spawn } from "node:child_process";

const BIN = %q;
const SUB = %q;

function runHook(payload: unknown): Promise<string> {
  return new Promise((resolve) => {
    const p = spawn(BIN, SUB.split(" "), { stdio: ["pipe", "pipe", "ignore"] });
    let out = "";
    p.stdout?.on("data", (b: Buffer) => {
      out += String(b);
    });
    p.on("close", () => resolve(out.trim()));
    p.on("error", () => resolve(""));
    p.stdin?.end(JSON.stringify(payload));
  });
}

export default function hivemillStop(pi: any) {
  pi.on("session_stop", async (e: any) => {
    const out = await runHook({
      session_id: e?.session_id ?? "",
      last_assistant_message: e?.last_assistant_message ?? "",
      stop_hook_active: !!e?.stop_hook_active,
    });
    if (!out || out === "{}") return undefined;
    try {
      const d = JSON.parse(out);
      return d && d.decision === "block" ? d : undefined;
    } catch {
      return undefined;
    }
  });
}
`, bin, sub)
}

// ompBossHook is the boss's hook module: omp's `input` event (a prompt the owner typed) forwards the prompt to
// `hivemill boss hook`, which records owner words and the factory's delta since the last prompt. omp's payload carries
// no session id, so the one StartSession gave omp is written here; the hook's answer is additionalContext omp does not
// consume, and the boss runs no run, so no stop hook is registered.
func ompBossHook(bin, sid string) string {
	return fmt.Sprintf(`import { spawn } from "node:child_process";

const BIN = %q;
const SID = %q;

function bossHook(prompt: string): Promise<string> {
  return new Promise((resolve) => {
    const p = spawn(BIN, ["boss", "hook"], { stdio: ["pipe", "pipe", "ignore"] });
    let out = "";
    p.stdout?.on("data", (b: Buffer) => {
      out += String(b);
    });
    p.on("close", () => resolve(out.trim()));
    p.on("error", () => resolve(""));
    p.stdin?.end(JSON.stringify({ session_id: SID, hook_event_name: "UserPromptSubmit", prompt }));
  });
}

export default function hivemillBoss(pi: any) {
  pi.on("input", async (e: any) => {
    if (!e || (e.source && e.source !== "interactive")) return undefined;
    await bossHook(String(e.text ?? ""));
    return undefined;
  });
}
`, bin, sid)
}

// RenderCodexWorkspace writes AGENTS.md and .codex/hooks.json into a Codex worktree.
func RenderCodexWorkspace(e Env, role, cwd, promptText string) error {
	if cwd == "" {
		return nil
	}
	gitEx := filepath.Join(cwd, ".git", "info", "exclude")
	if st, err := os.Stat(filepath.Join(cwd, ".git")); err == nil && st.IsDir() {
		_ = os.MkdirAll(filepath.Dir(gitEx), 0o755)
		b, _ := os.ReadFile(gitEx)
		if !strings.Contains(string(b), "/.codex/") {
			_ = os.WriteFile(gitEx, append(b, []byte("\n/.codex/\n")...), 0o644)
		}
	}
	if err := os.WriteFile(filepath.Join(cwd, "AGENTS.md"), []byte(promptText), 0o644); err != nil {
		return fmt.Errorf("write AGENTS.md for codex: %w", err)
	}
	codexDir := filepath.Join(cwd, ".codex")
	if err := os.MkdirAll(codexDir, 0o755); err != nil {
		return fmt.Errorf("mkdir .codex: %w", err)
	}
	bin, err := SelfBinary()
	if err != nil || !filepath.IsAbs(bin) {
		bin = "hivemill"
	}
	guardRole := "coder"
	stopSub := "gate hook"
	if role == "task-judge" || role == "judge" {
		guardRole = "judge"
		stopSub = "judge hook"
	}
	guardCmd := fmt.Sprintf("%s guard --home %s --role %s", shlex.Quote(bin), shlex.Quote(e.Home), guardRole)
	stopCmd := fmt.Sprintf("%s %s", shlex.Quote(bin), stopSub)

	hooksDoc := map[string]any{
		"hooks": map[string]any{
			"PreToolUse": []any{
				map[string]any{
					"matcher": "Bash|apply_patch",
					"hooks": []any{
						map[string]any{"type": "command", "command": guardCmd, "timeout": 120},
					},
				},
			},
			"Stop": []any{
				map[string]any{
					"hooks": []any{
						map[string]any{"type": "command", "command": stopCmd, "timeout": 1800},
					},
				},
			},
		},
	}
	raw, err := json.MarshalIndent(hooksDoc, "", "  ")
	if err != nil {
		return err
	}
	if err := os.WriteFile(filepath.Join(codexDir, "hooks.json"), append(raw, '\n'), 0o644); err != nil {
		return fmt.Errorf("write .codex/hooks.json: %w", err)
	}
	return nil
}
