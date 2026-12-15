package workflow

import (
	"database/sql"
	"errors"
	"fmt"
	"io"
	"net/url"
	"os"
	"os/user"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	_ "modernc.org/sqlite"
)

// Version is the workflow engine version.
const Version = "0.1.0"

// Unknown is the identity of an agent pane whose FACTORY_AGENT is lost and matches no single live agent.
const Unknown = "unknown"

// ExitError ends the command with Code after printing Msg to stderr.
type ExitError struct {
	Code int
	Msg  string
}

func (e *ExitError) Error() string { return e.Msg }

// Env is everything the identity layer reads from the process; tests inject it.
type Env struct {
	Getenv    func(string) string
	LookupEnv func(string) (string, bool)
	Uid       int
	PwDir     func(uid int) (string, error)
	Now       func() time.Time
	Stderr    io.Writer
}

// DefaultEnv returns the process environment.
func DefaultEnv() Env {
	return Env{
		Getenv:    os.Getenv,
		LookupEnv: os.LookupEnv,
		Uid:       os.Getuid(),
		Now:       time.Now,
		Stderr:    os.Stderr,
	}
}

func (e Env) pwdir(uid int) (string, error) {
	if e.PwDir != nil {
		return e.PwDir(uid)
	}
	u, err := user.LookupId(strconv.Itoa(uid))
	if err != nil {
		return "", err
	}
	return u.HomeDir, nil
}

func (e Env) userHome() string {
	if h := e.Getenv("HOME"); h != "" {
		return h
	}
	h, _ := e.pwdir(e.Uid)
	return h
}

// UserHome exposes the user's home directory.
func (e Env) UserHome() string { return e.userHome() }

func lookupEnv(e Env, k string) (string, bool) {
	if e.LookupEnv != nil {
		return e.LookupEnv(k)
	}
	v := e.Getenv(k)
	return v, v != ""
}

// Home is $FACTORY_HOME, else <userHome>/factory.
func (e Env) Home() string {
	if v, ok := lookupEnv(e, "FACTORY_HOME"); ok {
		if v == "" {
			return "."
		}
		return v
	}
	return filepath.Join(e.userHome(), "factory")
}

// Resolve returns an agent name, "owner", or Unknown.
func (e Env) Resolve(db func() (*sql.DB, error)) (string, error) {
	fa := e.Getenv("FACTORY_AGENT")
	pane := e.Getenv("HERDR_PANE_ID")
	if fa != "" && fa != "owner" {
		return fa, nil
	}
	if fa == "" && e.Getenv("CLAUDECODE") == "" && pane == "" {
		return "owner", nil
	}
	type row struct{ name, status string }
	var rows []row
	if pane != "" && dbExists(e) {
		d, err := db()
		if err != nil {
			return "", errors.New("identity: cannot open factory db")
		}
		rs, err := d.Query("SELECT name,status FROM agents WHERE pane_id=? AND status IN ('live','done')", pane)
		if err != nil {
			return "", err
		}
		for rs.Next() {
			var r row
			if err := rs.Scan(&r.name, &r.status); err != nil {
				rs.Close()
				return "", err
			}
			rows = append(rows, r)
		}
		rs.Close()
		if rs.Err() != nil {
			return "", rs.Err()
		}
		if fa == "owner" {
			if len(rows) == 0 {
				return "owner", nil
			}
			var names []string
			for _, r := range rows {
				names = append(names, r.name)
			}
			joined := strings.Join(names, ",")
			if err := e.EventAs(d, "pane:"+pane, "agent", joined, "identity-spoof",
				fmt.Sprintf("pane %s claims FACTORY_AGENT=owner", pane)); err != nil {
				return "", err
			}
			return "", &ExitError{3, fmt.Sprintf("pane %s belongs to agent %s; it may not claim FACTORY_AGENT=owner", pane, joined)}
		}
	} else if fa == "owner" {
		return "owner", nil
	}
	var live []string
	for _, r := range rows {
		if r.status == "live" {
			live = append(live, r.name)
		}
	}
	if len(live) == 1 {
		if e.Stderr != nil {
			fmt.Fprintf(e.Stderr, "hivemill: FACTORY_AGENT unset; recovered identity %s from pane %s. export FACTORY_AGENT=%s\n",
				live[0], pane, live[0])
		}
		return live[0], nil
	}
	return Unknown, nil
}

func dbExists(e Env) bool {
	_, err := os.Stat(ResolveDBPath(e.Home()))
	return err == nil
}

// EventAs inserts one events row.
func (e Env) EventAs(db *sql.DB, who, entity, entityID, action, detail string) error {
	now := time.Now()
	if e.Now != nil {
		now = e.Now()
	}
	_, err := db.Exec("INSERT INTO events(ts,actor,entity,entity_id,action,detail) VALUES(?,?,?,?,?,?)",
		now.Format("2006-01-02T15:04:05-07:00"), who, entity, entityID, action, detail)
	return err
}

// ResolveDBPath returns <home>/db/factory.db, else legacy <home>/factory.db when only that exists.
func ResolveDBPath(home string) string {
	newp := filepath.Join(home, "db", "factory.db")
	legacy := filepath.Join(home, "factory.db")
	if _, err := os.Stat(newp); err == nil {
		return newp
	}
	if _, err := os.Stat(legacy); err == nil {
		return legacy
	}
	return newp
}

// OpenFactoryDB opens an existing factory DB read-write without checking user_version
// (mainline hm.CreateSQLite leaves user_version = 0).
func OpenFactoryDB(path string) (*sql.DB, error) {
	if _, err := os.Stat(path); err != nil {
		return nil, fmt.Errorf("cannot open database %s: %w", path, err)
	}
	q := url.Values{}
	q.Set("mode", "rw")
	q.Add("_pragma", "busy_timeout(30000)")
	q.Add("_pragma", "journal_mode(WAL)")
	q.Add("_pragma", "foreign_keys(1)")
	dsn := (&url.URL{Scheme: "file", Path: path, RawQuery: q.Encode()}).String()
	sdb, err := sql.Open("sqlite", dsn)
	if err != nil {
		return nil, fmt.Errorf("cannot open database %s: %w", path, err)
	}
	sdb.SetMaxOpenConns(1)
	var n int
	if err := sdb.QueryRow("SELECT count(*) FROM sqlite_master WHERE type='table' AND name IN ('goals','tasks')").Scan(&n); err != nil || n < 2 {
		sdb.Close()
		if err != nil {
			return nil, fmt.Errorf("cannot verify schema of %s: %w", path, err)
		}
		return nil, fmt.Errorf("database %s is missing goals/tasks tables", path)
	}
	return sdb, nil
}
