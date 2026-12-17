package hm

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"factory/go/internal/shlex"
)

// SessionUsage is one headless session's reported token usage and its USD (hm_session_usage). USD is nil when nothing
// priced the session (unpriced): budgets then report "unpriced", never a silent $0.
type SessionUsage struct {
	SID        string
	Task       string
	Role       string
	Model      string
	Runtime    string
	Source     string
	In, Out    int64
	CacheRead  int64
	CacheWrite int64
	USD        *float64
}

// tokenKeys are the names runtimes use for the same counter: an endpoint says prompt_tokens, a CLI says input_tokens.
var tokenKeys = map[string][]string{
	"in":          {"input_tokens", "prompt_tokens"},
	"out":         {"output_tokens", "completion_tokens"},
	"cache_read":  {"cache_read_input_tokens", "cache_read_tokens", "cached_input_tokens", "cached_tokens", "prompt_cache_hit_tokens"},
	"cache_write": {"cache_creation_input_tokens", "cache_write_tokens", "cache_creation_tokens"},
}

// usdKeys are the USD fields a runtime reports itself: claude total_cost_usd, agy cost.total_usd, codex cost_usd.
var usdKeys = []string{"total_cost_usd", "cost_usd", "costUSD", "total_usd"}

// thinkingKey is agy's separate reasoning counter: it is output work, so it adds to the output total.
var thinkingKey = []string{"thinking_tokens"}

// ParseCliUsage reads a headless runtime's stdout: a JSON envelope (agy, claude) or JSONL events (codex).
// A text-only runtime (omp, pi) reports no usage, so it returns nil, not zero usage.
func ParseCliUsage(runtime, out string) *SessionUsage {
	out = strings.TrimSpace(out)
	if out == "" {
		return nil
	}
	switch runtime {
	case RuntimeAgy, RuntimeClaude:
		var m map[string]any
		if json.Unmarshal([]byte(out), &m) != nil {
			return nil
		}
		return usageFromDoc(m)
	case RuntimeCodex:
		// codex exec --json prints one event per line; the last event that carries usage is the turn total.
		var found *SessionUsage
		for _, line := range strings.Split(out, "\n") {
			line = strings.TrimSpace(line)
			if !strings.HasPrefix(line, "{") {
				continue
			}
			var m map[string]any
			if json.Unmarshal([]byte(line), &m) != nil {
				continue
			}
			if u := usageFromDoc(m); u != nil {
				found = u
			}
		}
		return found
	}
	return nil
}

// usageFromDoc reads one decoded runtime document: its usage object (tokens) and any USD it reports.
func usageFromDoc(m map[string]any) *SessionUsage {
	u, _ := m["usage"].(map[string]any)
	x := &SessionUsage{}
	if u != nil {
		x.In = intOf(u, tokenKeys["in"])
		x.Out = intOf(u, tokenKeys["out"]) + intOf(u, thinkingKey)
		x.CacheRead = intOf(u, tokenKeys["cache_read"])
		x.CacheWrite = intOf(u, tokenKeys["cache_write"])
	}
	x.USD = usdOf(m)
	if u == nil && x.USD == nil {
		return nil
	}
	if x.In == 0 && x.Out == 0 && x.CacheRead == 0 && x.CacheWrite == 0 && x.USD == nil {
		return nil
	}
	return x
}

// usdOf is the USD a runtime reports: a top-level cost field, or agy's cost.total_usd.
func usdOf(m map[string]any) *float64 {
	for _, k := range usdKeys {
		if v, ok := numOf(m[k]); ok {
			return &v
		}
	}
	if c, ok := m["cost"].(map[string]any); ok {
		for _, k := range usdKeys {
			if v, ok := numOf(c[k]); ok {
				return &v
			}
		}
	}
	return nil
}

// intOf is the first key's integer value: a JSON number, or a numeric string.
func intOf(m map[string]any, keys []string) int64 {
	for _, k := range keys {
		if v, ok := numOf(m[k]); ok {
			return int64(v)
		}
	}
	return 0
}

func numOf(v any) (float64, bool) {
	switch t := v.(type) {
	case float64:
		return t, true
	case string:
		if f, err := strconv.ParseFloat(strings.TrimSpace(t), 64); err == nil {
			return f, true
		}
	}
	return 0, false
}

// AgyCostCapture writes a one-shot statusLine hook that stores agy's cost payload and returns the agy arguments that
// install it plus the cost file to read after the run. The doc's recipe: agy pipes the final cost/quota payload to a
// statusLine command, so the USD is read from that file instead of parsed from the printed envelope. path is "" when
// the capture directory cannot be written (agy then runs without it, and usage USD stays unpriced).
func AgyCostCapture(home, name string) (args []string, path string) {
	dir := filepath.Join(home, "tmp", "agy-cost")
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return nil, ""
	}
	base := filepath.Join(dir, safeName(name)+"-"+strconv.FormatInt(time.Now().UnixNano(), 10))
	hook := base + ".hook.sh"
	path = base + ".cost.json"
	if err := os.WriteFile(hook, []byte("#!/bin/sh\ncat > "+shlex.Quote(path)+"\n"), 0o700); err != nil {
		return nil, ""
	}
	if err := os.Chmod(hook, 0o700); err != nil {
		return nil, ""
	}
	settings := fmt.Sprintf(`{"statusLine":{"type":"command","command":%q}}`, shlex.Quote(hook))
	return []string{"--settings", settings}, path
}

// AgyCostUSD reads the cost the statusLine hook stored (agy's cost.total_usd): nil when the hook never fired.
func AgyCostUSD(path string) *float64 {
	if strings.TrimSpace(path) == "" {
		return nil
	}
	b, err := os.ReadFile(path)
	if err != nil {
		return nil
	}
	var m map[string]any
	if json.Unmarshal(b, &m) != nil {
		return nil
	}
	return usdOf(m)
}

// safeName keeps a session name in a file name.
func safeName(s string) string {
	out := make([]rune, 0, len(s))
	for _, c := range s {
		if c == '/' || c == ' ' || c == ':' {
			out = append(out, '-')
			continue
		}
		out = append(out, c)
	}
	if len(out) == 0 {
		return "agy"
	}
	return string(out)
}

// cliUsageFor is a headless run's usage row: the parsed envelope plus any USD the runtime's cost hook stored.
func cliUsageFor(runtime, out, costPath, task, role, model string) *SessionUsage {
	u := ParseCliUsage(runtime, out)
	if u == nil {
		return nil
	}
	if u.USD == nil && runtime == RuntimeAgy {
		u.USD = AgyCostUSD(costPath)
	}
	u.Task, u.Role, u.Model, u.Runtime = task, role, model, runtime
	switch {
	case u.USD != nil:
		u.Source = "cli-json"
	case runtime == RuntimeAgy:
		u.Source = "cli-json-unpriced"
	default:
		u.Source = "cli-json-unpriced"
	}
	return u
}
