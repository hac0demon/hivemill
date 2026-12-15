package main

import (
	"database/sql"
	"path/filepath"
	"strings"
	"testing"
)

func TestWFVersionStatusAndConfig(t *testing.T) {
	c, home := standalone(t)
	if out := c.ok("wf", "version"); !strings.Contains(out, "factory-workflow") {
		t.Fatalf("wf version = %q", out)
	}
	if out := c.ok("wf", "status"); out != "no runs\n" {
		t.Fatalf("wf status = %q", out)
	}
	c.ok("config", "workflow_engine", "on")
	if got := c.ok("config", "workflow_engine"); got != "on\n" {
		t.Fatalf("workflow_engine = %q", got)
	}
	if code, _, _ := c.run("", "config", "workflow_engine", "bogus"); code == 0 {
		t.Fatal("accepted invalid workflow_engine value")
	}

	// Non-owner agent cannot run `hivemill wf tick`.
	db, err := sql.Open("sqlite", filepath.Join(home, "db", "factory.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	if _, err := db.Exec("INSERT INTO agents(name,role,status) VALUES('coder-1','coder','live')"); err != nil {
		t.Fatal(err)
	}
	t.Setenv("FACTORY_AGENT", "coder-1")
	if code, _, _ := c.run("", "wf", "tick"); code != 3 {
		t.Fatalf("coder wf tick exited %d, want 3", code)
	}
}
