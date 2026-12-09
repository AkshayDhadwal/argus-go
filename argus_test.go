package argus

import (
	"errors"
	"fmt"
	"io/fs"
	"testing"
)

func TestParseDSN(t *testing.T) {
	for dsn, want := range map[string][3]string{
		"postgres://u:p@db.internal:5432/shop?sslmode=disable": {"shop", "db.internal", "5432"},
		"u:p@tcp(mysql:3306)/orders?parseTime=true":            {"orders", "mysql", "3306"},
		"host=pg port=5433 dbname=billing user=x":              {"billing", "pg", "5433"},
		"sqlserver://sa:x@mssql:1433?database=crm":             {"crm", "mssql", "1433"},
		"file:app.db?cache=shared":                             {"app.db", "", ""},
	} {
		db, host, port := parseDSN(dsn)
		if [3]string{db, host, port} != want {
			t.Errorf("%s: %q %q %q, want %v", dsn, db, host, port, want)
		}
	}
}

func TestSanitize(t *testing.T) {
	got := sanitize(`SELECT * FROM users WHERE email = 'ada@x.io' AND id = 42 AND name = 'O''Brien' AND t = $1`)
	if want := `SELECT * FROM users WHERE email = ? AND id = ? AND name = ? AND t = $?`; got != want {
		t.Errorf("sanitize: %s", got)
	}
}

func TestTypeName(t *testing.T) {
	for e, want := range map[error]string{
		errors.New("x"):                                                              "error",
		fmt.Errorf("wrap: %w", errors.New("x")):                                      "error",
		&fs.PathError{Op: "open", Err: fs.ErrNotExist}:                               "fs.PathError",
		fmt.Errorf("load: %w", &fs.PathError{Op: "open", Err: fs.ErrNotExist}):       "fs.PathError",
		errors.Join(&fs.PathError{Op: "open", Err: fs.ErrNotExist}, errors.New("y")): "fs.PathError",
	} {
		if got := typeName(e); got != want {
			t.Errorf("%v: %s, want %s", e, got, want)
		}
	}
}

func TestSystemOf(t *testing.T) {
	for d, want := range map[string]string{"pgx": "postgresql", "postgres": "postgresql", "mysql": "mysql", "sqlite3": "sqlite", "sqlserver": "microsoft.sql_server", "x": "other_sql"} {
		if got := systemOf(d); got != want {
			t.Errorf("%s: %s", d, got)
		}
	}
}

func TestConfigVersionAndProblem(t *testing.T) {
	t.Setenv("ARGUS_API_KEY", "obs_key_"+"a"+"bcdefghijklmnopqrstuvwxyz")
	t.Setenv("GITHUB_SHA", "0123456789abcdef0123456789abcdef01234567")
	t.Setenv("APP_ENV", "Staging")
	c := loadConfig(Options{})
	if c.serviceVersion != "0123456789ab" || c.environment != "staging" || c.problem() != "" {
		t.Errorf("%+v %q", c, c.problem())
	}
	t.Setenv("ARGUS_API_KEY", "sk_live")
	if loadConfig(Options{}).problem() == "" {
		t.Error("bad key accepted")
	}
}
