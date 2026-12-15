package main

import (
	"bytes"
	"encoding/json"
	"strings"
	"testing"
)

func TestGuardAgyAdapterCLI(t *testing.T) {
	home := guardExitEnv(t)

	// Allow
	code, out, errs := guardRun(t,
		`{"conversationId":"c1","cwd":"/tmp","toolCall":{"name":"run_command","args":{"CommandLine":"echo ok"}}}`,
		"--home", home, "--agy-adapter", "--role", "coder")
	if code != 0 || strings.TrimSpace(out) != `{"decision":"allow"}` {
		t.Fatalf("allow: code=%d out=%q errs=%q", code, out, errs)
	}

	// Deny (still exit 0 for agy workspace hook contract)
	code, out, errs = guardRun(t,
		`{"conversationId":"c1","cwd":"/tmp","toolCall":{"name":"run_command","args":{"CommandLine":"sudo id"}}}`,
		"--home", home, "--agy-adapter", "--role", "coder")
	var doc map[string]any
	if err := json.Unmarshal(bytes.TrimSpace([]byte(out)), &doc); err != nil {
		t.Fatalf("deny JSON parse: %v (out=%q errs=%q)", err, out, errs)
	}
	if code != 0 || doc["decision"] != "deny" {
		t.Fatalf("deny: code=%d doc=%v errs=%q", code, doc, errs)
	}

	// Misplaced --agy-adapter blocks with exit 2
	code, _, errs = guardRun(t,
		`{"toolCall":{"name":"run_command","args":{"CommandLine":"sudo id"}}}`,
		"--home", home, "--role", "coder", "--agy-adapter")
	if code != 2 || !strings.Contains(errs, "blocked") {
		t.Fatalf("misplaced: code=%d errs=%q", code, errs)
	}

	// Raw toolCall payload without --agy-adapter blocks with exit 2
	code, _, errs = guardRun(t,
		`{"toolCall":{"name":"run_command","args":{"CommandLine":"sudo id"}}}`,
		"--home", home, "--role", "coder")
	if code != 2 || !strings.Contains(errs, "blocked") {
		t.Fatalf("raw toolCall: code=%d errs=%q", code, errs)
	}
}

func TestGateAgyHookEmptyNoRun(t *testing.T) {
	c, _ := standalone(t)
	out := c.ok("gate", "agy-hook")
	if strings.TrimSpace(out) != "{}" {
		t.Fatalf("gate agy-hook = %q, want {}", out)
	}
}
