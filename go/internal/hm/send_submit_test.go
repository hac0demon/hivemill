package hm

import (
	"strings"
	"testing"
)

// pi and omp keep typed text in the composer until Enter, so a prompt to them presses Enter after hc send; claude's
// send already submits, so it must not get a second Enter.
func TestPromptSubmitsForPiAndOmp(t *testing.T) {
	r, s := testRunner(t, "")
	for _, rt := range []string{"pi", "omp"} {
		if err := s.SetCfg("runtime", rt); err != nil {
			t.Fatal(err)
		}
		var calls []string
		r.Tools.HC = func(args ...string) (int, string, string) {
			calls = append(calls, strings.Join(args, " "))
			return 0, "", ""
		}
		if err := r.Prompt("zz-agent", "hello"); err != nil {
			t.Fatal(err)
		}
		if len(calls) != 2 || calls[0] != "send zz-agent hello" || calls[1] != "keys zz-agent enter" {
			t.Fatalf("%s: calls %v", rt, calls)
		}
	}
	if err := s.SetCfg("runtime", "claude"); err != nil {
		t.Fatal(err)
	}
	var calls []string
	r.Tools.HC = func(args ...string) (int, string, string) {
		calls = append(calls, strings.Join(args, " "))
		return 0, "", ""
	}
	if err := r.Prompt("zz-agent", "hello"); err != nil {
		t.Fatal(err)
	}
	if len(calls) != 1 {
		t.Fatalf("claude got a second enter: %v", calls)
	}
}
