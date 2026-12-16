// Package ddev is the DDEV target: it runs inside the web container, where
// mysql, mysqldump, drush and composer are already installed and the
// database is reachable as host "db" with DDEV's fixed, non-secret
// credentials (db/db/db).
package ddev

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"

	"github.com/jtarleton/outpost/internal/target"
)

// Conn is how to reach the database.
type Conn struct {
	Host, Port, User, Password, Database string
}

// DefaultConn is DDEV's standard database connection.
var DefaultConn = Conn{Host: "db", Port: "3306", User: "db", Password: "db", Database: "db"}

// Cmd is one process to run.
type Cmd struct {
	Name   string
	Args   []string
	Dir    string
	Env    []string
	Stdin  io.Reader
	Stdout io.Writer
	Stderr io.Writer
}

// Runner executes a Cmd; swapped in tests.
type Runner func(ctx context.Context, c Cmd) error

// ExecRunner runs commands with os/exec.
func ExecRunner(ctx context.Context, c Cmd) error {
	cmd := exec.CommandContext(ctx, c.Name, c.Args...)
	cmd.Dir = c.Dir
	cmd.Env = append(os.Environ(), c.Env...)
	cmd.Stdin, cmd.Stdout, cmd.Stderr = c.Stdin, c.Stdout, c.Stderr
	return cmd.Run()
}

// DDEV implements target.Target.
type DDEV struct {
	Root    string
	Docroot string // relative to Root
	Conn    Conn
	Run     Runner
}

// New returns a DDEV target for a project root.
func New(root, docroot string) *DDEV {
	return &DDEV{Root: root, Docroot: docroot, Conn: DefaultConn, Run: ExecRunner}
}

var _ target.Target = (*DDEV)(nil)

func (d *DDEV) Name() string { return "ddev" }

func (d *DDEV) Paths() target.Paths {
	doc := filepath.Join(d.Root, d.Docroot)
	return target.Paths{
		Root:        d.Root,
		Docroot:     doc,
		SettingsDir: filepath.Join(doc, "sites", "default"),
		FilesDir:    filepath.Join(doc, "sites", "default", "files"),
	}
}

// connArgs are the client flags; the password travels in MYSQL_PWD rather
// than argv so it never shows in a process list (it's DDEV's public default,
// but the habit matters for other connections).
func (d *DDEV) connArgs() []string {
	return []string{"--host=" + d.Conn.Host, "--port=" + d.Conn.Port, "--user=" + d.Conn.User}
}

func (d *DDEV) env() []string { return []string{"MYSQL_PWD=" + d.Conn.Password} }

// query runs SQL and returns tab-separated rows.
func (d *DDEV) query(ctx context.Context, sql string) ([][]string, error) {
	var out, errb bytes.Buffer
	args := append(d.connArgs(), "--batch", "--skip-column-names", "--raw", "--execute="+sql, d.Conn.Database)
	if err := d.Run(ctx, Cmd{Name: "mysql", Args: args, Dir: d.Root, Env: d.env(), Stdout: &out, Stderr: &errb}); err != nil {
		return nil, fmt.Errorf("mysql: %s", mysqlError(errb.String(), err))
	}
	var rows [][]string
	for _, l := range strings.Split(strings.TrimRight(out.String(), "\n"), "\n") {
		if l != "" {
			rows = append(rows, strings.Split(l, "\t"))
		}
	}
	return rows, nil
}

func (d *DDEV) DBInfo(ctx context.Context) (target.DBInfo, error) {
	rows, err := d.query(ctx, "SELECT VERSION(), @@version_comment")
	if err != nil {
		return target.DBInfo{}, err
	}
	if len(rows) != 1 || len(rows[0]) < 1 {
		return target.DBInfo{}, errors.New("mysql: unexpected VERSION() output")
	}
	info := target.DBInfo{Version: rows[0][0], Flavor: "mysql"}
	if strings.Contains(strings.ToLower(strings.Join(rows[0], " ")), "mariadb") {
		info.Flavor = "mariadb"
	}
	if _, err := d.query(ctx, "SET NAMES utf8mb4; SELECT 'a' COLLATE utf8mb4_0900_ai_ci"); err != nil {
		info.CollationErr = err.Error()
	} else {
		info.CollationOK = true
	}
	return info, nil
}

// QuoteIdent backtick-quotes a MySQL identifier.
func QuoteIdent(s string) string { return "`" + strings.ReplaceAll(s, "`", "``") + "`" }

// DropSQL builds the statement that empties a schema. Views go first (they
// reference tables), foreign key checks are off for the duration.
func DropSQL(objects [][]string) string {
	var views, tables, routines []string
	for _, o := range objects {
		if len(o) < 2 {
			continue
		}
		name, kind := o[0], strings.ToUpper(o[1])
		switch kind {
		case "VIEW":
			views = append(views, QuoteIdent(name))
		case "BASE TABLE", "SYSTEM VERSIONED", "SEQUENCE":
			tables = append(tables, QuoteIdent(name))
		case "PROCEDURE", "FUNCTION":
			routines = append(routines, "DROP "+kind+" IF EXISTS "+QuoteIdent(name)+";")
		}
	}
	var b strings.Builder
	b.WriteString("SET FOREIGN_KEY_CHECKS=0;")
	if len(views) > 0 {
		b.WriteString(" DROP VIEW IF EXISTS " + strings.Join(views, ", ") + ";")
	}
	if len(tables) > 0 {
		b.WriteString(" DROP TABLE IF EXISTS " + strings.Join(tables, ", ") + ";")
	}
	for _, r := range routines {
		b.WriteString(" " + r)
	}
	b.WriteString(" SET FOREIGN_KEY_CHECKS=1;")
	return b.String()
}

func (d *DDEV) DropAll(ctx context.Context) error {
	tables, err := d.query(ctx, "SELECT table_name, table_type FROM information_schema.tables WHERE table_schema = DATABASE()")
	if err != nil {
		return err
	}
	routines, err := d.query(ctx, "SELECT routine_name, routine_type FROM information_schema.routines WHERE routine_schema = DATABASE()")
	if err != nil {
		return err
	}
	all := append(tables, routines...)
	if len(all) == 0 {
		return nil
	}
	_, err = d.query(ctx, DropSQL(all))
	return err
}

func (d *DDEV) Import(ctx context.Context, r io.Reader) error {
	var errb limitedBuffer
	args := append(d.connArgs(), "--binary-mode", "--max-allowed-packet=1G", d.Conn.Database)
	if err := d.Run(ctx, Cmd{Name: "mysql", Args: args, Dir: d.Root, Env: d.env(), Stdin: r, Stdout: io.Discard, Stderr: &errb}); err != nil {
		return fmt.Errorf("mysql import: %s", mysqlError(errb.String(), err))
	}
	return nil
}

func (d *DDEV) Dump(ctx context.Context, w io.Writer) error {
	var errb limitedBuffer
	// No --set-gtid-purged: MariaDB's client rejects it. Restores go through
	// the same SQL filter as imports, which strips GTID lines anyway.
	args := append(d.connArgs(), "--single-transaction", "--quick", "--routines", "--triggers",
		"--no-tablespaces", "--hex-blob", d.Conn.Database)
	if err := d.Run(ctx, Cmd{Name: "mysqldump", Args: args, Dir: d.Root, Env: d.env(), Stdout: w, Stderr: &errb}); err != nil {
		return fmt.Errorf("mysqldump: %s", mysqlError(errb.String(), err))
	}
	return nil
}

func (d *DDEV) drushBin() string {
	if p := filepath.Join(d.Root, "vendor", "bin", "drush"); fileExists(p) {
		return p
	}
	return "drush"
}

func (d *DDEV) Drush(ctx context.Context, log io.Writer, args ...string) error {
	full := append([]string{"--root=" + d.Paths().Docroot, "--yes"}, args...)
	var tail limitedBuffer
	out := io.MultiWriter(log, &tail)
	if err := d.Run(ctx, Cmd{Name: d.drushBin(), Args: full, Dir: d.Root, Stdout: out, Stderr: out}); err != nil {
		return fmt.Errorf("drush %s failed: %w%s", args[0], err, lastLine(tail.String()))
	}
	return nil
}

func (d *DDEV) Exec(ctx context.Context, log io.Writer, env []string, name string, args ...string) error {
	var tail limitedBuffer
	out := io.MultiWriter(log, &tail)
	if err := d.Run(ctx, Cmd{Name: name, Args: args, Dir: d.Root, Env: env, Stdout: out, Stderr: out}); err != nil {
		return fmt.Errorf("%s failed: %w%s", filepath.Base(name), err, lastLine(tail.String()))
	}
	return nil
}

func (d *DDEV) SetMaintenance(ctx context.Context, log io.Writer, on bool) error {
	v := "0"
	if on {
		v = "1"
	}
	return d.Drush(ctx, log, "state:set", "system.maintenance_mode", v, "--input-format=integer")
}

// mysqlNear cuts "… near '<SQL text>' at line N": the quoted text comes
// from the dump and may be production data, which must never reach a log.
var mysqlNear = regexp.MustCompile(`(?s)\s+near\s+'.*`)

// mysqlError reduces client stderr to its first ERROR line, minus any echoed
// SQL.
func mysqlError(stderr string, err error) string {
	for _, l := range strings.Split(stderr, "\n") {
		l = strings.TrimSpace(l)
		if strings.HasPrefix(l, "ERROR") {
			l = mysqlNear.ReplaceAllString(l, "")
			if len(l) > 300 {
				l = l[:300] + "…"
			}
			return l
		}
	}
	return err.Error()
}

func lastLine(s string) string {
	lines := strings.Split(strings.TrimSpace(s), "\n")
	l := strings.TrimSpace(lines[len(lines)-1])
	if l == "" {
		return ""
	}
	if len(l) > 300 {
		l = l[:300] + "…"
	}
	return ": " + l
}

// limitedBuffer keeps the last 64 KiB written, so a chatty process can't
// grow memory without bound.
type limitedBuffer struct{ b []byte }

const limit = 64 << 10

func (l *limitedBuffer) Write(p []byte) (int, error) {
	l.b = append(l.b, p...)
	if len(l.b) > limit {
		l.b = append([]byte(nil), l.b[len(l.b)-limit:]...)
	}
	return len(p), nil
}

func (l *limitedBuffer) String() string { return string(l.b) }

func fileExists(p string) bool {
	_, err := os.Stat(p)
	return err == nil
}
