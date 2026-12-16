package hm

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"time"
)

// haftBin is the haft CLI: HAFT_BIN wins so a test or a pinned install can point elsewhere.
func haftBin() string {
	if v := strings.TrimSpace(os.Getenv("HAFT_BIN")); v != "" {
		return v
	}
	return "haft"
}

// haftJSON runs a read-only haft projection in the live home (the project ledger) and decodes its JSON.
func (r *Runner) haftJSON(args ...string) (map[string]any, error) {
	if r.Tools.Sh == nil {
		return nil, fmt.Errorf("haft unavailable: no shell")
	}
	rc, out := r.Tools.Sh(r.Env.Home, 60*time.Second, nil, append([]string{haftBin()}, args...)...)
	if rc != 0 {
		return nil, fmt.Errorf("haft %s exited %d: %s", strings.Join(args, " "), rc, firstLine(out))
	}
	var doc map[string]any
	if err := json.Unmarshal([]byte(strings.TrimSpace(out)), &doc); err != nil {
		return nil, fmt.Errorf("haft %s: not JSON: %v", strings.Join(args, " "), err)
	}
	return doc, nil
}

// haftTaskMention reports whether a projection entry names the task: a token match, so T-0001 never
// matches T-00010.
func haftTaskMention(v any, task string) bool {
	b, _ := json.Marshal(v)
	re := regexp.MustCompile(`(?i)(^|[^A-Za-z0-9])` + regexp.QuoteMeta(task) + `([^A-Za-z0-9]|$)`)
	return re.Match(b)
}

// haftDecisions is the current governing decisions for the task. governing-set --subject-ref scopes the
// projection on the server; its compact refs are bare ids, so a string ref is already task-scoped and is kept.
func (r *Runner) haftDecisions(task string) ([]string, error) {
	doc, err := r.haftJSON("decision", "governing-set", "--json", "--limit", "20", "--subject-ref", task)
	if err != nil {
		return nil, err
	}
	frontier, _ := doc["authority_frontier"].(map[string]any)
	refs, _ := frontier["current_decision_refs"].([]any)
	var out []string
	for _, ref := range refs {
		if _, bare := ref.(string); !bare && !haftTaskMention(ref, task) {
			continue
		}
		out = append(out, haftDecisionLine(ref))
	}
	return out, nil
}

func haftDecisionLine(ref any) string {
	m, _ := ref.(map[string]any)
	if m == nil {
		return truncate(strings.TrimSpace(fmt.Sprintf("%v", ref)), 200)
	}
	parts := []string{}
	for _, k := range []string{"id", "status", "title", "valid_until", "subject"} {
		if s, ok := m[k].(string); ok && strings.TrimSpace(s) != "" {
			parts = append(parts, k+"="+truncate(strings.TrimSpace(s), 120))
		}
	}
	if len(parts) == 0 {
		b, _ := json.Marshal(m)
		return truncate(string(b), 200)
	}
	return strings.Join(parts, " ")
}

// haftCheckProblems returns haft governance findings that name the task: stale, drifted, unassessed decisions
// and coverage gaps. The ledger-wide spec_health findings are not about one task and stay out of the gate.
func (r *Runner) haftCheckProblems(task string) ([]string, error) {
	if r.Tools.Sh == nil {
		return nil, fmt.Errorf("haft unavailable: no shell")
	}
	rc, raw := r.Tools.Sh(r.Env.Home, 60*time.Second, nil, haftBin(), "check", "--json")
	if rc != 0 && rc != 1 { // haft check exits 1 when it has findings; the JSON is still the projection
		return nil, fmt.Errorf("haft check exited %d: %s", rc, firstLine(raw))
	}
	var doc map[string]any
	if err := json.Unmarshal([]byte(strings.TrimSpace(raw)), &doc); err != nil {
		return nil, fmt.Errorf("haft check: not JSON: %v", err)
	}
	var out []string
	for _, kind := range []string{"stale", "drifted", "unassessed", "coverage_gaps"} {
		items, _ := doc[kind].([]any)
		for _, it := range items {
			if !haftTaskMention(it, task) {
				continue
			}
			out = append(out, kind+": "+haftFindingLine(it))
		}
	}
	return out, nil
}

func haftFindingLine(v any) string {
	m, _ := v.(map[string]any)
	if m == nil {
		return truncate(strings.TrimSpace(fmt.Sprintf("%v", v)), 200)
	}
	parts := []string{}
	for _, k := range []string{"message", "code", "path", "ref", "id", "next_action"} {
		if s, ok := m[k].(string); ok && strings.TrimSpace(s) != "" {
			parts = append(parts, truncate(strings.TrimSpace(s), 160))
		}
	}
	if len(parts) == 0 {
		b, _ := json.Marshal(m)
		return truncate(string(b), 200)
	}
	return strings.Join(parts, "; ")
}

// linkHaftLedger points a factory worktree's .haft at the live home ledger, so haft-pi in a pi session
// resolves the same project memory. An existing entry is left alone and the link is excluded from git.
func (r *Runner) linkHaftLedger(run *Run) error {
	if run == nil || run.Worktree == "" {
		return nil
	}
	src := filepath.Join(r.Env.Home, ".haft")
	if fi, err := os.Stat(src); err != nil || !fi.IsDir() {
		return nil
	}
	dst := filepath.Join(run.Worktree, ".haft")
	if _, err := os.Lstat(dst); err == nil {
		return nil
	}
	if err := os.Symlink(src, dst); err != nil {
		return err
	}
	if r.Tools.Git == nil {
		return nil
	}
	rc, dir, _ := r.Tools.Git(run.Worktree, "rev-parse", "--git-dir")
	if rc != 0 {
		return nil
	}
	gd := strings.TrimSpace(dir)
	if gd == "" {
		return nil
	}
	if !filepath.IsAbs(gd) {
		gd = filepath.Join(run.Worktree, gd)
	}
	gitEx := filepath.Join(gd, "info", "exclude")
	_ = os.MkdirAll(filepath.Dir(gitEx), 0o755)
	b, _ := os.ReadFile(gitEx)
	if !strings.Contains(string(b), "/.haft/") {
		_ = os.WriteFile(gitEx, append(b, []byte("\n/.haft/\n")...), 0o644)
	}
	return nil
}

// haftPRBody appends the task's haft decisions as a <details> block so the PR records the FPF decision behind
// the change. The template's required headings and outside-details word budget are unaffected.
func (r *Runner) haftPRBody(body, task string) string {
	if strings.Contains(body, "## Decisions (haft)") {
		return body
	}
	decisions, err := r.haftDecisions(task)
	if err != nil || len(decisions) == 0 {
		return body
	}
	var b strings.Builder
	b.WriteString("<details>\n<summary>Decisions (haft)</summary>\n\n## Decisions (haft)\n")
	for _, d := range decisions {
		fmt.Fprintf(&b, "- %s\n", d)
	}
	b.WriteString("\nBound decisions are the operator's; proposed ones stay for review.\n</details>\n")
	if !strings.HasSuffix(body, "\n") {
		body += "\n"
	}
	return body + "\n" + b.String()
}

// haftGate adds the governance findings that name the task to the gate record: a stale, drifted, unassessed or
// coverage finding about this task blocks the gate, while a missing haft only notes that it was not checked.
func (r *Runner) haftGate(rec *GateRecord, task string) {
	probs, err := r.haftCheckProblems(task)
	if err != nil {
		rec.Checks["haft"] = "not checked: " + err.Error()
		return
	}
	rec.Checks["haft"] = fmt.Sprintf("%d governance finding(s) for %s", len(probs), task)
	for _, p := range probs {
		rec.Problems = append(rec.Problems, "haft: "+p)
	}
}

// haftPacketSection is the judge packet's decision section: the task's governing decisions plus the
// governance findings that name it, so the judge sees which important decisions a human still has to bind.
func (r *Runner) haftPacketSection(task string) string {
	var b strings.Builder
	b.WriteString("\n## Decisions (haft)\n")
	decisions, err := r.haftDecisions(task)
	if err != nil {
		fmt.Fprintf(&b, "- haft unavailable: %s\n", err.Error())
	} else if len(decisions) == 0 {
		b.WriteString("- no governing haft decision names this task; proposed decisions stay for the operator to bind with h-decide\n")
	} else {
		for _, d := range decisions {
			fmt.Fprintf(&b, "- %s\n", d)
		}
	}
	if probs, err := r.haftCheckProblems(task); err != nil {
		fmt.Fprintf(&b, "- governance check unavailable: %s\n", err.Error())
	} else if len(probs) == 0 {
		b.WriteString("- haft check: no stale, drifted, unassessed or coverage finding names this task\n")
	} else {
		for _, p := range probs {
			fmt.Fprintf(&b, "- governance: %s\n", p)
		}
	}
	return b.String()
}
