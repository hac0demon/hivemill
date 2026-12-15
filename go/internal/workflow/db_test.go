package workflow

import (
	"database/sql"
	"net/url"
	"os"
	"path/filepath"
	"testing"

	"factory/go/internal/hm"
	_ "modernc.org/sqlite"
)

const testMessagesDDL = `
CREATE TABLE IF NOT EXISTS messages (
  id INTEGER PRIMARY KEY AUTOINCREMENT,
  sender TEXT NOT NULL,
  recipient TEXT NOT NULL,
  kind TEXT NOT NULL DEFAULT 'info',
  subject TEXT NOT NULL,
  body TEXT,
  goal_id TEXT,
  task_id TEXT,
  created TEXT NOT NULL,
  read_at TEXT
);
`

func newTestFactoryDB(t testing.TB, home string) string {
	t.Helper()
	dir := filepath.Join(home, "db")
	if err := os.MkdirAll(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(dir, "factory.db")
	d := rawTestDB(t, path)
	defer d.Close()
	if _, err := d.Exec("PRAGMA journal_mode=WAL"); err != nil {
		t.Fatal(err)
	}
	if _, err := d.Exec(hm.FactorySchema); err != nil {
		t.Fatal(err)
	}
	if _, err := d.Exec(testMessagesDDL); err != nil {
		t.Fatal(err)
	}
	return path
}

func rawTestDB(t testing.TB, path string) *sql.DB {
	t.Helper()
	dsn := (&url.URL{Scheme: "file", Path: path, RawQuery: "_pragma=busy_timeout(30000)"}).String()
	d, err := sql.Open("sqlite", dsn)
	if err != nil {
		t.Fatal(err)
	}
	d.SetMaxOpenConns(1)
	return d
}
