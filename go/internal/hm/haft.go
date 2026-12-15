package hm

import (
	"encoding/json"
	"fmt"
	"os"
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

// haftTaskMention reports whether a projection entry names the task.
func haftTaskMention(v any, task string) bool {
	b, _ := json.Marshal(v)
	return strings.Contains(string(b), task)
}

// haftDecisions is the current governing decisions that name the task, from haft decision governing-set.
func (r *Runner) haftDecisions(task string) ([]string, error) {
	doc, err := r.haftJSON("decision", "governing-set", "--json", "--limit", "20")
	if err != nil {
		return nil, err
	}
	frontier, _ := doc["authority_frontier"].(map[string]any)
	refs, _ := frontier["current_decision_refs"].([]any)
	var out []string
	for _, ref := range refs {
		if !haftTaskMention(ref, task) {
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
	doc, err := r.haftJSON("check", "--json")
	if err != nil {
		return nil, err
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
