package main

import (
	"bytes"
	"database/sql"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"syscall"
	"time"

	"factory/go/internal/hm"
	"factory/go/internal/tsr"
	"factory/go/internal/workflow"
)

// cmdWF runs `hivemill wf ...` using hm.Runner-backed workflow.Deps.
func cmdWF(r *hm.Runner, args []string, _ io.Reader, stdout, stderr io.Writer) int {
	env := workflowEnv(r)
	depsFn := func(wenv workflow.Env) (*workflow.Deps, error) {
		return runnerWorkflowDeps(r, wenv), nil
	}
	return workflow.MainWithDeps(args, env, depsFn, stdout, stderr)
}

// wfTickIfEnabled runs `hivemill wf tick` when workflow_engine is "on".
func wfTickIfEnabled(r *hm.Runner, stderr io.Writer) {
	if r == nil || r.Store == nil || r.Store.Cfg("workflow_engine") != "on" {
		return
	}
	var out, errb bytes.Buffer
	if code := cmdWF(r, []string{"tick"}, strings.NewReader(""), &out, &errb); code != 0 && stderr != nil {
		msg := strings.TrimSpace(errb.String())
		if msg != "" {
			fmt.Fprintf(stderr, "hivemill wf tick: %s\n", msg)
		}
	}
}

func workflowEnv(r *hm.Runner) workflow.Env {
	return workflow.Env{
		Getenv: func(k string) string {
			if k == "FACTORY_HOME" && r != nil && r.Env.Home != "" {
				return r.Env.Home
			}
			if k == "FACTORY_AGENT" && r != nil && r.Env.Actor != "" {
				return r.Env.Actor
			}
			return os.Getenv(k)
		},
		LookupEnv: func(k string) (string, bool) {
			if k == "FACTORY_HOME" && r != nil && r.Env.Home != "" {
				return r.Env.Home, true
			}
			if k == "FACTORY_AGENT" && r != nil && r.Env.Actor != "" {
				return r.Env.Actor, true
			}
			return os.LookupEnv(k)
		},
		Uid:    os.Getuid(),
		Now:    time.Now,
		Stderr: os.Stderr,
	}
}

func runnerWorkflowDeps(r *hm.Runner, env workflow.Env) *workflow.Deps {
	var cached workflow.Tracker
	srcDir := workflowSrcDir(r.Env.Home)
	return &workflow.Deps{
		Tracker: func() (workflow.Tracker, error) {
			if cached == nil {
				c, err := tsr.Load(filepath.Join(env.UserHome(), ".config", "factory"))
				if err != nil {
					return nil, err
				}
				cached = c
			}
			return cached, nil
		},
		Factory: &runnerFactory{r: r, srcDir: srcDir},
		Git:     runnerGit{r: r},
		Tests:   runnerTests{home: r.Env.Home},
		SrcDir:  srcDir,
	}
}

func workflowSrcDir(home string) string {
	if st, err := os.Stat(filepath.Join(home, "workflows")); err == nil && st.IsDir() {
		return home
	}
	if exe, err := os.Executable(); err == nil {
		dir := filepath.Dir(exe)
		for _, cand := range []string{dir, filepath.Dir(dir), filepath.Join(dir, "..", "..")} {
			if st, err := os.Stat(filepath.Join(cand, "workflows")); err == nil && st.IsDir() {
				return cand
			}
		}
	}
	if wd, err := os.Getwd(); err == nil {
		for d := wd; d != "/" && d != "."; d = filepath.Dir(d) {
			if st, err := os.Stat(filepath.Join(d, "workflows")); err == nil && st.IsDir() {
				return d
			}
		}
	}
	return home
}

type runnerGit struct{ r *hm.Runner }

func (g runnerGit) Run(dir string, args ...string) (string, error) {
	rc, out, errs := g.r.Tools.Git(dir, args...)
	if rc != 0 {
		return out, &workflow.CmdError{Cmd: "git " + args[0], Err: fmt.Errorf("exit status %d", rc), Stderr: errs}
	}
	return strings.TrimSpace(out), nil
}

type runnerTests struct{ home string }

func (t runnerTests) Start(dir, logPath, rcPath string, argv []string) error {
	const detachedScript = `"$@" > "$LOG" 2>&1; echo $? > "$RC.tmp" && mv "$RC.tmp" "$RC"`
	env := append(os.Environ(), "FACTORY_HOME="+t.home, "LOG="+logPath, "RC="+rcPath)
	args := append([]string{"-c", detachedScript, "affected"}, argv...)
	if os.Getenv("INVOCATION_ID") != "" {
		unit := []string{"--user", "--collect", "--quiet", "--working-directory=" + dir}
		for _, kv := range env {
			k := kv[:strings.IndexByte(kv+"=", '=')]
			if k == "PATH" || k == "HOME" || k == "FACTORY_HOME" || k == "LOG" || k == "RC" {
				unit = append(unit, "--setenv="+kv)
			}
		}
		return exec.Command("systemd-run", append(append(unit, "--", "bash"), args...)...).Run()
	}
	cmd := exec.Command("bash", args...)
	cmd.Dir, cmd.Env = dir, env
	cmd.SysProcAttr = &syscall.SysProcAttr{Setsid: true}
	if err := cmd.Start(); err != nil {
		return err
	}
	return cmd.Process.Release()
}

// runnerFactory adapts workflow.Factory calls onto hm.Runner and hm.SQLite.
type runnerFactory struct {
	r      *hm.Runner
	srcDir string
}

func (f *runnerFactory) Run(stdin string, args ...string) (string, error) {
	if len(args) == 0 {
		return "", fmt.Errorf("runnerFactory: empty command")
	}
	s, ok := f.r.Store.(*hm.SQLite)
	if !ok {
		return "", fmt.Errorf("runnerFactory: store is not SQLite")
	}
	switch args[0] {
	case "goal":
		if len(args) >= 2 && args[1] == "new" {
			return f.goalNew(s, stdin, args[2:])
		}
	case "task":
		if len(args) >= 2 && args[1] == "add" {
			return f.taskAdd(s, args[2:])
		}
		if len(args) >= 2 && args[1] == "update" {
			return f.taskUpdate(s, args[2:])
		}
	case "spawn":
		if len(args) >= 2 {
			return f.spawn(s, stdin, args[1], args[2:])
		}
	case "msg":
		return f.msg(s, stdin, args[1:])
	case "stop":
		if len(args) >= 2 {
			f.r.Close(args[1])
			return "", nil
		}
	}
	return "", fmt.Errorf("runnerFactory: unsupported command %v", args)
}

func (f *runnerFactory) goalNew(s *hm.SQLite, stdin string, args []string) (string, error) {
	fs := flag.NewFlagSet("goal new", flag.ContinueOnError)
	fs.SetOutput(io.Discard)
	title := fs.String("title", "", "")
	intent := fs.String("intent", "", "")
	success := fs.String("success", "", "")
	project := fs.String("project", "", "")
	if err := fs.Parse(args); err != nil {
		return "", err
	}
	in := *intent
	if in == "-" {
		in = stdin
	}
	id, err := s.NewGoal(*project, *title, in, *success, 2)
	if err != nil {
		return "", err
	}
	return id + "\n", nil
}

func (f *runnerFactory) taskAdd(s *hm.SQLite, args []string) (string, error) {
	fs := flag.NewFlagSet("task add", flag.ContinueOnError)
	fs.SetOutput(io.Discard)
	goal := fs.String("goal", "", "")
	_ = fs.String("role", "coder", "")
	title := fs.String("title", "", "")
	spec := fs.String("spec", "", "")
	acc := fs.String("acceptance", "", "")
	if err := fs.Parse(args); err != nil {
		return "", err
	}
	// Start as in_progress so Option B ReadyTasks does not double-dispatch this task.
	id, err := s.AddTask(*goal, *title, *spec, *acc, "in_progress", "[]", 1, "")
	if err != nil {
		return "", err
	}
	return id + "\n", nil
}

func (f *runnerFactory) taskUpdate(s *hm.SQLite, args []string) (string, error) {
	if len(args) == 0 {
		return "", errors.New("task update: missing task id")
	}
	id := args[0]
	fs := flag.NewFlagSet("task update", flag.ContinueOnError)
	fs.SetOutput(io.Discard)
	status := fs.String("status", "", "")
	note := fs.String("note", "", "")
	if err := fs.Parse(args[1:]); err != nil {
		return "", err
	}
	if *status != "" {
		if err := s.TaskStatus(id, *status, ""); err != nil {
			return "", err
		}
		_ = s.Event("engine", "task", id, "status", map[string]string{"status": *status, "note": *note})
	}
	return "", nil
}

func (f *runnerFactory) spawn(s *hm.SQLite, stdin, role string, args []string) (string, error) {
	fs := flag.NewFlagSet("spawn", flag.ContinueOnError)
	fs.SetOutput(io.Discard)
	goal := fs.String("goal", "", "")
	taskID := fs.String("task", "", "")
	name := fs.String("name", "", "")
	prompt := fs.String("prompt", "", "")
	resume := fs.String("resume", "", "")
	if err := fs.Parse(args); err != nil {
		return "", err
	}
	t, err := s.Task(*taskID)
	if err != nil {
		return "", err
	}
	kickoff := ""
	if *prompt == "-" {
		kickoff = stdin
	}
	switch role {
	case "coder":
		wt, err := f.r.Clone(t, "factory/"+strings.ToLower(*taskID))
		if err != nil {
			return "", err
		}
		risky, _ := f.r.CoderRisk(t, nil)
		model, effort, err := f.r.ModelFor(risky)
		if err != nil {
			return "", err
		}
		env := map[string]string{}
		if email := s.FactoryCfg("noreply_email"); email != "" {
			env["GIT_AUTHOR_EMAIL"], env["GIT_COMMITTER_EMAIL"] = email, email
		}
		if terms := s.FactoryCfg("scrub_terms_file"); terms != "" {
			env["SCRUB_TERMS_FILE"] = terms
		}
		promptPath := filepath.Join(f.r.Env.Home, "roles", "hivemill", "task.md")
		if merged, err := f.builderPromptPath(*goal, promptPath); err == nil {
			promptPath = merged
		}
		_, err = f.r.StartSession(nil, hm.Launch{
			Role: "task", Name: *name, Cwd: wt, Model: model, Effort: effort,
			PromptFile: promptPath, Kickoff: kickoff, Resume: *resume,
			SessRole: "coder", Task: *taskID, Env: env,
		})
		if err != nil {
			return "", err
		}
		_ = s.TaskStatus(*taskID, "in_progress", "")
	case "reviewer":
		if t.Worktree == "" {
			return "", fmt.Errorf("task %s has no worktree yet", *taskID)
		}
		model, effort, err := f.r.ModelFor(false)
		if err != nil {
			return "", err
		}
		promptPath := filepath.Join(f.r.Env.Home, "roles", "reviewer.md")
		if _, err := os.Stat(promptPath); err != nil {
			promptPath = filepath.Join(f.r.Env.Home, "roles", "hivemill", "task-judge.md")
		}
		_, err = f.r.StartSession(nil, hm.Launch{
			Role: "task-judge", Name: *name, Cwd: t.Worktree, Model: model, Effort: effort,
			PromptFile: promptPath, Kickoff: kickoff, Resume: *resume,
			SessRole: "reviewer", Task: *taskID,
		})
		if err != nil {
			return "", err
		}
	default:
		return "", fmt.Errorf("runnerFactory: unsupported spawn role %q", role)
	}
	return "", nil
}

func (f *runnerFactory) builderPromptPath(goal, basePrompt string) (string, error) {
	skillPath := filepath.Join(f.srcDir, "workflows", "goal-plugin", "story-run", "skills", "story-builder", "SKILL.md")
	skill, err := os.ReadFile(skillPath)
	if err != nil {
		return basePrompt, err
	}
	base, err := os.ReadFile(basePrompt)
	if err != nil {
		return basePrompt, err
	}
	dir := filepath.Join(f.r.Env.StateDir(), "spawn")
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return basePrompt, err
	}
	dst := filepath.Join(dir, goal+"-builder.prompt.md")
	combined := string(base) + "\n\n---\n\n" + string(skill)
	if err := os.WriteFile(dst, []byte(combined), 0o600); err != nil {
		return basePrompt, err
	}
	return dst, nil
}

func (f *runnerFactory) msg(s *hm.SQLite, stdin string, args []string) (string, error) {
	if len(args) < 2 {
		return "", errors.New("msg: missing recipient or subject")
	}
	to, subject := args[0], args[1]
	rest := args[2:]
	if len(rest) > 0 && rest[0] == "-" {
		rest = rest[1:]
	}
	fs := flag.NewFlagSet("msg", flag.ContinueOnError)
	fs.SetOutput(io.Discard)
	kind := fs.String("kind", "info", "")
	goal := fs.String("goal", "", "")
	task := fs.String("task", "", "")
	if err := fs.Parse(rest); err != nil {
		return "", err
	}
	db, err := workflow.OpenFactoryDB(workflow.ResolveDBPath(f.r.Env.Home))
	if err != nil {
		return "", err
	}
	defer db.Close()
	if _, err := db.Exec(`CREATE TABLE IF NOT EXISTS messages (
		id INTEGER PRIMARY KEY AUTOINCREMENT, sender TEXT NOT NULL, recipient TEXT NOT NULL,
		kind TEXT NOT NULL DEFAULT 'info', subject TEXT NOT NULL, body TEXT,
		goal_id TEXT, task_id TEXT, created TEXT NOT NULL, read_at TEXT)`); err != nil {
		return "", err
	}
	res, err := db.Exec(`INSERT INTO messages(sender, recipient, kind, subject, body, goal_id, task_id, created)
		VALUES('engine', ?, ?, ?, ?, NULLIF(?,''), NULLIF(?,''), ?)`,
		to, *kind, subject, stdin, *goal, *task, time.Now().Format(time.RFC3339))
	if err != nil {
		return "", err
	}
	id, _ := res.LastInsertId()
	if to != "boss" {
		if list, ok := hm.Terminals(f.r.Tools); ok {
			for _, t := range list {
				if t.Name == to && t.State == "live" {
					_ = f.r.Prompt(to, fmt.Sprintf("[%s] %s\n\n%s", *kind, subject, stdin))
					break
				}
			}
		}
	}
	_ = s
	return fmt.Sprintf("M%d -> %s\n", id, to), nil
}

var _ = sql.ErrNoRows
