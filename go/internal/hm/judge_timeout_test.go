package hm

import (
	"testing"
	"time"
)

// judge_timeout_s bounds a headless judge call; the default is 720 s and a zero value falls back to it.
func TestJudgeTimeoutConfig(t *testing.T) {
	r, s := testRunner(t, "")
	if got := judgeTimeout(r); got != 720*time.Second {
		t.Fatalf("default timeout %v, want 720s", got)
	}
	if err := s.SetCfg("judge_timeout_s", "1200"); err != nil {
		t.Fatal(err)
	}
	if got := judgeTimeout(r); got != 1200*time.Second {
		t.Fatalf("override timeout %v, want 1200s", got)
	}
	if err := s.SetCfg("judge_timeout_s", "0"); err != nil {
		t.Fatal(err)
	}
	if got := judgeTimeout(r); got != 720*time.Second {
		t.Fatalf("zero timeout %v, want the 720s fallback", got)
	}
}
