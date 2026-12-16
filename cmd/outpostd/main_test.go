package main

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/jtarleton/outpost/internal/backup"
	"github.com/jtarleton/outpost/internal/config"
	"github.com/jtarleton/outpost/internal/ops"
	"github.com/jtarleton/outpost/internal/target"
)

type harness struct {
	out, err    bytes.Buffer
	env         map[string]string
	wd          string
	stdin       string
	interactive bool
	db          *memDB
}

func (h *harness) deps() deps {
	return deps{
		stdout: &h.out, stderr: &h.err,
		stdin: strings.NewReader(h.stdin), interactive: h.interactive,
		getenv: func(k string) string { return h.env[k] },
		getwd:  func() (string, error) { return h.wd, nil },
		http:   http.DefaultClient,
		backups: func(context.Context, config.AWS) (backup.Store, error) {
			return fakeStore{}, nil
		},
		target: func(string, string) target.Target { return h.db },
	}
}

func (h *harness) run(args ...string) int {
	h.out.Reset()
	h.err.Reset()
	return run(context.Background(), args, h.deps())
}

func newHarness(t *testing.T) *harness {
	return &harness{env: map[string]string{}, wd: t.TempDir(), db: &memDB{content: "-- local\n"}}
}

func TestConfigValidate(t *testing.T) {
	h := newHarness(t)
	if code := h.run("config", "validate", "-f", "../../internal/config/testdata/widgetco.outpost.yml"); code != 0 {
		t.Fatalf("exit %d: %s", code, h.err.String())
	}
	if !strings.Contains(h.out.String(), "[prod stage]") {
		t.Fatalf("output = %q", h.out.String())
	}
}

func TestConfigValidateReportsProblems(t *testing.T) {
	h := newHarness(t)
	path := filepath.Join(h.wd, ".outpost.yml")
	os.WriteFile(path, []byte("version: 2\nproject: x\nsources: {}\n"), 0o644)
	if code := h.run("config", "validate", "-f", path); code != 1 {
		t.Fatalf("exit %d, want 1", code)
	}
	for _, want := range []string{"version: must be 1", "sources: at least one"} {
		if !strings.Contains(h.err.String(), want) {
			t.Errorf("stderr lacks %q:\n%s", want, h.err.String())
		}
	}
}

func TestConfigValidateFindsFileWalkingUp(t *testing.T) {
	h := newHarness(t)
	src, _ := os.ReadFile("../../internal/config/testdata/widgetco.outpost.yml")
	os.WriteFile(filepath.Join(h.wd, ".outpost.yml"), src, 0o644)
	deep := filepath.Join(h.wd, "docroot", "modules")
	os.MkdirAll(deep, 0o755)
	h.wd = deep
	if code := h.run("config", "validate"); code != 0 {
		t.Fatalf("exit %d: %s", code, h.err.String())
	}
}

func TestConfigValidatePrefersDDEVAppRoot(t *testing.T) {
	h := newHarness(t)
	root := t.TempDir()
	src, _ := os.ReadFile("../../internal/config/testdata/widgetco.outpost.yml")
	os.WriteFile(filepath.Join(root, ".outpost.yml"), src, 0o644)
	h.env["DDEV_APPROOT"] = root
	if code := h.run("config", "validate"); code != 0 || !strings.Contains(h.out.String(), root) {
		t.Fatalf("exit %d: %s %s", code, h.out.String(), h.err.String())
	}
}

func TestConfigSchemaIsJSON(t *testing.T) {
	h := newHarness(t)
	if code := h.run("config", "schema"); code != 0 || !json.Valid(h.out.Bytes()) {
		t.Fatalf("exit %d, valid JSON %v", code, json.Valid(h.out.Bytes()))
	}
}

func TestUnknownCommand(t *testing.T) {
	h := newHarness(t)
	if code := h.run("frobnicate"); code != 2 {
		t.Fatalf("exit %d, want 2", code)
	}
}

func TestRefusesOutsideDDEV(t *testing.T) {
	h := newHarness(t)
	for _, cmd := range []string{"status", "sources"} {
		if code := h.run(cmd); code != 1 || !strings.Contains(h.err.String(), "only inside a DDEV") {
			t.Errorf("%s: exit %d, stderr %q", cmd, code, h.err.String())
		}
	}
}

const projectConfig = `
version: 1
project: example
local: { docroot: web }
sources:
  prod:
    production: true
    db: { bucket: outpost-dummy-bucket, prefix: prod/db/ }
    files: { strategy: proxy, origin: https://www.example.com }
`

// newProject makes a DDEV-like project: a git repo with .outpost.yml.
func newProject(t *testing.T) *harness {
	t.Helper()
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("git not installed")
	}
	h := newHarness(t)
	h.env["IS_DDEV_PROJECT"] = "true"
	h.env["DDEV_APPROOT"] = h.wd
	os.WriteFile(filepath.Join(h.wd, ".outpost.yml"), []byte(projectConfig), 0o644)
	os.WriteFile(filepath.Join(h.wd, ".gitignore"), []byte(".ddev/outpost/\n"), 0o644)
	for _, args := range [][]string{
		{"init", "-q", "-b", "main"},
		{"add", "."},
		{"-c", "user.name=t", "-c", "user.email=t@example.com", "commit", "-q", "-m", "init"},
	} {
		cmd := exec.Command("git", args...)
		cmd.Dir = h.wd
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("git %v: %v %s", args, err, out)
		}
	}
	return h
}

func TestStatusCommand(t *testing.T) {
	h := newProject(t)
	if code := h.run("status"); code != 0 {
		t.Fatalf("exit %d: %s", code, h.err.String())
	}
	out := h.out.String()
	for _, want := range []string{"Project  example", "Code     main @ ", "DB       not pulled by Outpost"} {
		if !strings.Contains(out, want) {
			t.Errorf("status lacks %q:\n%s", want, out)
		}
	}
	if _, err := os.Stat(ops.StatePath(h.wd, "state.db")); err != nil {
		t.Errorf("state db not created under .ddev/outpost: %v", err)
	}

	if code := h.run("status", "--json"); code != 0 {
		t.Fatalf("exit %d", code)
	}
	var st ops.Status
	if err := json.Unmarshal(h.out.Bytes(), &st); err != nil || st.Git == nil || st.Git.Branch != "main" {
		t.Fatalf("json status: %v %+v", err, st)
	}
}

func TestSourcesCommand(t *testing.T) {
	h := newProject(t)
	if code := h.run("sources", "--no-fetch"); code != 0 {
		t.Fatalf("exit %d: %s", code, h.err.String())
	}
	out := h.out.String()
	for _, want := range []string{
		"prod  prod  [production]",
		"backup  prod/db/site.sql.gz · 2026-12-16 03:00 UTC (last_modified) · ",
		"live    unknown: no probe answered: no probes configured",
		"files   proxy https://www.example.com",
	} {
		if !strings.Contains(out, want) {
			t.Errorf("sources lacks %q:\n%s", want, out)
		}
	}
	if !strings.Contains(h.err.String(), "config warning") {
		t.Errorf("config warnings should reach stderr: %q", h.err.String())
	}

	if code := h.run("sources", "--json", "--no-fetch", "prod"); code != 0 {
		t.Fatalf("exit %d", code)
	}
	var views []ops.SourceView
	if err := json.Unmarshal(h.out.Bytes(), &views); err != nil || len(views) != 1 || views[0].Backup == nil {
		t.Fatalf("json sources: %v %+v", err, views)
	}

	if code := h.run("sources", "--no-fetch", "qa"); code != 1 || !strings.Contains(h.err.String(), "unknown source") {
		t.Fatalf("unknown source: exit %d %s", code, h.err.String())
	}
}

func TestHumanBytes(t *testing.T) {
	for n, want := range map[int64]string{0: "0 B", 1023: "1023 B", 1024: "1.0 KiB", 5 << 30: "5.0 GiB"} {
		if got := humanBytes(n); got != want {
			t.Errorf("humanBytes(%d) = %q, want %q", n, got, want)
		}
	}
}

func TestPullCommand(t *testing.T) {
	h := newProject(t)

	if code := h.run("pull", "--from", "prod", "--db", "--dry-run"); code != 0 {
		t.Fatalf("dry run exit %d: %s", code, h.err.String())
	}
	if out := h.out.String(); !strings.Contains(out, "steps    snapshot → db_drop → db_import") ||
		!strings.Contains(out, "backup   prod/db/site.sql.gz") {
		t.Fatalf("dry run output:\n%s", out)
	}
	if !strings.Contains(h.db.content, "-- local") {
		t.Fatal("dry run changed the DB")
	}

	// Non-interactive without --yes is refused, not prompted.
	if code := h.run("pull", "--from", "prod", "--db"); code != 1 || !strings.Contains(h.err.String(), "refused (confirm)") {
		t.Fatalf("exit %d: %s", code, h.err.String())
	}

	// Interactive: answer no, then yes.
	h.interactive, h.stdin = true, "n\n"
	if code := h.run("pull", "--from", "prod", "--db"); code != 1 || !strings.Contains(h.err.String(), "aborted") {
		t.Fatalf("exit %d: %s", code, h.err.String())
	}
	h.stdin = "y\n"
	if code := h.run("pull", "--from", "prod", "--db"); code != 0 {
		t.Fatalf("exit %d: %s\n%s", code, h.out.String(), h.err.String())
	}
	if !strings.Contains(h.out.String(), ": succeeded") || !strings.Contains(h.err.String(), "✓ db_import") {
		t.Fatalf("out %q err %q", h.out.String(), h.err.String())
	}
	if !strings.Contains(h.db.content, "INSERT INTO users") || strings.Contains(h.db.content, "SQL_LOG_BIN") {
		t.Fatalf("db content %q", h.db.content)
	}
	h.interactive = false

	if code := h.run("status"); code != 0 || !strings.Contains(h.out.String(), "DB       prod · prod/db/site.sql.gz") {
		t.Fatalf("status after pull:\n%s", h.out.String())
	}
	if code := h.run("history"); code != 0 || !strings.Contains(h.out.String(), "succeeded") {
		t.Fatalf("history:\n%s", h.out.String())
	}
	if code := h.run("snapshots"); code != 0 || !strings.Contains(h.out.String(), "before pull") {
		t.Fatalf("snapshots:\n%s", h.out.String())
	}

	if code := h.run("undo", "--yes"); code != 0 {
		t.Fatalf("undo exit %d: %s %s", code, h.out.String(), h.err.String())
	}
	if !strings.Contains(h.db.content, "-- local") || strings.Contains(h.db.content, "INSERT INTO users") {
		t.Fatalf("undo didn't restore: %q", h.db.content)
	}
}

func TestPullCommandUsage(t *testing.T) {
	h := newProject(t)
	if code := h.run("pull", "--db"); code != 2 {
		t.Fatalf("missing --from: exit %d", code)
	}
	if code := h.run("pull", "--from", "prod", "--db", "--mode", "fast"); code != 2 {
		t.Fatalf("bad mode: exit %d", code)
	}
	if code := h.run("undo", "--code", "--yes"); code != 1 || !strings.Contains(h.err.String(), "no code pull to undo") {
		t.Fatalf("undo --code: exit %d %s", code, h.err.String())
	}
}
