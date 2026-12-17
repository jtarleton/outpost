package ddev

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestQuoteIdent(t *testing.T) {
	if got := QuoteIdent("weird`name"); got != "`weird``name`" {
		t.Fatalf("got %s", got)
	}
}

func TestDropSQL(t *testing.T) {
	got := DropSQL([][]string{
		{"node", "BASE TABLE"},
		{"node_view", "VIEW"},
		{"users", "BASE TABLE"},
		{"p", "PROCEDURE"},
		{"f", "FUNCTION"},
		{"bad"},
	})
	want := "SET FOREIGN_KEY_CHECKS=0; DROP VIEW IF EXISTS `node_view`; DROP TABLE IF EXISTS `node`, `users`;" +
		" DROP PROCEDURE IF EXISTS `p`; DROP FUNCTION IF EXISTS `f`; SET FOREIGN_KEY_CHECKS=1;"
	if got != want {
		t.Fatalf("got\n%s\nwant\n%s", got, want)
	}
}

func TestMySQLErrorNeverEchoesSQL(t *testing.T) {
	stderr := "mysql: [Warning] Using a password...\nERROR 1064 (42000) at line 52: You have an error in your SQL syntax; check the manual near 'INSERT INTO users VALUES (1,''alice@example.com'',''hash'')' at line 1\n"
	got := mysqlError(stderr, errors.New("exit status 1"))
	if strings.Contains(got, "alice") || strings.Contains(got, "INSERT") {
		t.Fatalf("data leaked: %s", got)
	}
	if !strings.HasPrefix(got, "ERROR 1064 (42000) at line 52") {
		t.Fatalf("got %s", got)
	}
	if got := mysqlError("", errors.New("exit status 2")); got != "exit status 2" {
		t.Fatalf("fallback: %s", got)
	}
}

func TestLimitedBuffer(t *testing.T) {
	var b limitedBuffer
	b.Write(bytes.Repeat([]byte("a"), limit))
	b.Write([]byte("tail"))
	if len(b.b) != limit || !strings.HasSuffix(b.String(), "tail") {
		t.Fatalf("len %d", len(b.b))
	}
}

// recorder is a Runner that records commands and replies from a script.
type recorder struct {
	cmds  []Cmd
	stdin []string
	reply func(c Cmd) (stdout, stderr string, err error)
}

func (r *recorder) run(_ context.Context, c Cmd) error {
	if c.Stdin != nil {
		b, _ := io.ReadAll(c.Stdin)
		r.stdin = append(r.stdin, string(b))
	}
	r.cmds = append(r.cmds, c)
	out, errOut, err := "", "", error(nil)
	if r.reply != nil {
		out, errOut, err = r.reply(c)
	}
	if c.Stdout != nil {
		io.WriteString(c.Stdout, out)
	}
	if c.Stderr != nil {
		io.WriteString(c.Stderr, errOut)
	}
	return err
}

func newTarget(r *recorder) *DDEV {
	d := New(os.TempDir(), "web")
	d.Run = r.run
	return d
}

func sqlOf(c Cmd) string {
	for _, a := range c.Args {
		if strings.HasPrefix(a, "--execute=") {
			return strings.TrimPrefix(a, "--execute=")
		}
	}
	return ""
}

func TestDBInfo(t *testing.T) {
	cases := []struct {
		version, comment string
		collationErr     bool
		flavor           string
	}{
		{"8.0.40", "MySQL Community Server - GPL", false, "mysql"},
		{"10.11.6-MariaDB-1:10.11.6+maria~ubu2204", "mariadb.org binary distribution", true, "mariadb"},
		{"11.8.2-MariaDB", "MariaDB Server", false, "mariadb"},
	}
	for _, c := range cases {
		r := &recorder{reply: func(cmd Cmd) (string, string, error) {
			switch {
			case strings.Contains(sqlOf(cmd), "VERSION()"):
				return c.version + "\t" + c.comment + "\n", "", nil
			case strings.Contains(sqlOf(cmd), "utf8mb4_0900_ai_ci") && c.collationErr:
				return "", "ERROR 1273 (HY000) at line 1: Unknown collation: 'utf8mb4_0900_ai_ci'\n", errors.New("exit status 1")
			}
			return "a\n", "", nil
		}}
		info, err := newTarget(r).DBInfo(context.Background())
		if err != nil {
			t.Fatal(err)
		}
		if info.Flavor != c.flavor || info.CollationOK == c.collationErr || info.Version != c.version {
			t.Errorf("%s: %+v", c.version, info)
		}
		if c.collationErr && !strings.Contains(info.CollationErr, "Unknown collation") {
			t.Errorf("collation error = %q", info.CollationErr)
		}
		for _, cmd := range r.cmds {
			for _, a := range cmd.Args {
				if strings.HasPrefix(a, "--password") || strings.HasPrefix(a, "-p") {
					t.Errorf("password in argv: %v", cmd.Args)
				}
			}
			if !contains(cmd.Env, "MYSQL_PWD=db") {
				t.Errorf("password not passed via env: %v", cmd.Env)
			}
			// ~/.my.cnf in DDEV names root and root's password, which would
			// beat MYSQL_PWD; --defaults-file (first) keeps it out.
			if len(cmd.Args) == 0 || !strings.HasPrefix(cmd.Args[0], "--defaults-file=") {
				t.Errorf("--defaults-file is not the first argument: %v", cmd.Args)
			} else if b, err := os.ReadFile(strings.TrimPrefix(cmd.Args[0], "--defaults-file=")); err != nil || strings.Contains(string(b), "password") || strings.Contains(string(b), "user") {
				t.Errorf("options file unreadable or holds credentials: %q %v", b, err)
			}
		}
	}
}

func contains(xs []string, s string) bool {
	for _, x := range xs {
		if x == s {
			return true
		}
	}
	return false
}

func TestDropAll(t *testing.T) {
	r := &recorder{reply: func(c Cmd) (string, string, error) {
		switch {
		case strings.Contains(sqlOf(c), "information_schema.tables"):
			return "node\tBASE TABLE\nv\tVIEW\n", "", nil
		case strings.Contains(sqlOf(c), "information_schema.routines"):
			return "", "", nil
		}
		return "", "", nil
	}}
	if err := newTarget(r).DropAll(context.Background()); err != nil {
		t.Fatal(err)
	}
	if len(r.cmds) != 3 || !strings.Contains(sqlOf(r.cmds[2]), "DROP TABLE IF EXISTS `node`") {
		t.Fatalf("cmds: %+v", r.cmds)
	}

	// Empty schema: no DROP statement at all.
	r2 := &recorder{}
	newTarget(r2).DropAll(context.Background())
	if len(r2.cmds) != 2 {
		t.Fatalf("empty schema ran %d commands", len(r2.cmds))
	}
}

func TestImportAndDump(t *testing.T) {
	r := &recorder{reply: func(c Cmd) (string, string, error) {
		if c.Name == "mysqldump" {
			return "-- dump\nCREATE TABLE x (a int);\n", "", nil
		}
		return "", "", nil
	}}
	d := newTarget(r)
	if err := d.Import(context.Background(), strings.NewReader("SELECT 1;")); err != nil {
		t.Fatal(err)
	}
	if r.stdin[0] != "SELECT 1;" || !contains(r.cmds[0].Args, "--binary-mode") {
		t.Fatalf("import cmd %+v stdin %q", r.cmds[0], r.stdin)
	}
	var out bytes.Buffer
	if err := d.Dump(context.Background(), &out); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(out.String(), "CREATE TABLE x") || !contains(r.cmds[1].Args, "--single-transaction") {
		t.Fatalf("dump cmd %+v", r.cmds[1])
	}
	for _, a := range r.cmds[1].Args {
		if strings.HasPrefix(a, "--set-gtid-purged") {
			t.Fatal("dump uses a MySQL-only flag")
		}
	}
}

func TestImportErrorIsRedacted(t *testing.T) {
	r := &recorder{reply: func(Cmd) (string, string, error) {
		return "", "ERROR 1062 (23000) at line 9: Duplicate entry near 'bob@example.com' for key\n", errors.New("exit status 1")
	}}
	err := newTarget(r).Import(context.Background(), strings.NewReader(""))
	if err == nil || strings.Contains(err.Error(), "bob@") {
		t.Fatalf("got %v", err)
	}
}

func TestDrushUsesProjectBinaryAndRoot(t *testing.T) {
	root := t.TempDir()
	os.MkdirAll(filepath.Join(root, "vendor", "bin"), 0o755)
	os.WriteFile(filepath.Join(root, "vendor", "bin", "drush"), []byte("#!/bin/sh\n"), 0o755)
	r := &recorder{}
	d := New(root, "docroot")
	d.Run = r.run
	var log bytes.Buffer
	if err := d.SetMaintenance(context.Background(), &log, true); err != nil {
		t.Fatal(err)
	}
	c := r.cmds[0]
	if c.Name != filepath.Join(root, "vendor", "bin", "drush") {
		t.Fatalf("drush binary = %s", c.Name)
	}
	want := []string{"--root=" + filepath.Join(root, "docroot"), "--yes", "state:set", "system.maintenance_mode", "1", "--input-format=integer"}
	if fmt.Sprint(c.Args) != fmt.Sprint(want) {
		t.Fatalf("args = %v", c.Args)
	}
}

func TestDrushFailureIncludesLastLine(t *testing.T) {
	r := &recorder{reply: func(Cmd) (string, string, error) {
		return " [notice] Update started\n [error]  Update failed: node_update_10001\n", "", errors.New("exit status 1")
	}}
	var log bytes.Buffer
	err := newTarget(r).Drush(context.Background(), &log, "deploy")
	if err == nil || !strings.Contains(err.Error(), "node_update_10001") || !strings.Contains(log.String(), "Update started") {
		t.Fatalf("err %v log %q", err, log.String())
	}
}

func TestPaths(t *testing.T) {
	p := New("/var/www/html", "docroot").Paths()
	if p.FilesDir != "/var/www/html/docroot/sites/default/files" || p.SettingsDir != "/var/www/html/docroot/sites/default" {
		t.Fatalf("%+v", p)
	}
}
