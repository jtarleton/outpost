package main

import (
	"bytes"
	"context"
	"encoding/json"
	"net"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/jtarleton/outpost/internal/backup"
	"github.com/jtarleton/outpost/internal/config"
	"github.com/jtarleton/outpost/internal/ops"
	"github.com/jtarleton/outpost/internal/target"
	"github.com/jtarleton/outpost/internal/testkit"
)

type harness struct {
	out, err    bytes.Buffer
	env         map[string]string
	wd          string
	stdin       string
	interactive bool
	db          *testkit.Target
	s3          *testkit.Store
	listen      func(string) (net.Listener, error)
}

func (h *harness) deps() deps {
	return deps{
		stdout: &h.out, stderr: &h.err,
		stdin: strings.NewReader(h.stdin), interactive: h.interactive,
		getenv: func(k string) string { return h.env[k] },
		getwd:  func() (string, error) { return h.wd, nil },
		http:   http.DefaultClient,
		backups: func(context.Context, config.AWS) (backup.Store, error) {
			return h.s3, nil
		},
		target: func(string, string) target.Target { return h.db },
		listen: h.listen,
	}
}

func (h *harness) run(args ...string) int {
	h.out.Reset()
	h.err.Reset()
	return run(context.Background(), args, h.deps())
}

func newHarness(t *testing.T) *harness {
	wd := t.TempDir()
	return &harness{env: map[string]string{}, wd: wd, db: testkit.NewTarget(wd, "-- local\n"), s3: fakeStore()}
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
	if !strings.Contains(h.db.DB(), "-- local") {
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
	if !strings.Contains(h.db.DB(), "INSERT INTO users") || strings.Contains(h.db.DB(), "SQL_LOG_BIN") {
		t.Fatalf("db content %q", h.db.DB())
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
	if !strings.Contains(h.db.DB(), "-- local") || strings.Contains(h.db.DB(), "INSERT INTO users") {
		t.Fatalf("undo didn't restore: %q", h.db.DB())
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

func TestServe(t *testing.T) {
	t.Run("legacy", func(t *testing.T) { testServe(t, "") })
	t.Run("Live Relay sidecar", func(t *testing.T) { testServe(t, "live_relay") })
}

func testServe(t *testing.T, eventTransport string) {
	t.Helper()
	h := newProject(t)
	h.env["DDEV_HOSTNAME"] = "example.ddev.site"
	if eventTransport != "" {
		h.env["LIVE_RELAY_PUBLISH_KEY"] = "test-publish-key"
	}
	addrc := make(chan string, 1)
	h.listen = func(string) (net.Listener, error) {
		ln, err := net.Listen("tcp", "127.0.0.1:0")
		if err == nil {
			addrc <- ln.Addr().String()
		}
		return ln, err
	}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	done := make(chan int, 1)
	errBuf := &syncBuffer{}
	go func() {
		d := h.deps()
		d.stderr = errBuf
		done <- run(ctx, []string{"serve"}, d)
	}()
	var addr string
	select {
	case addr = <-addrc:
	case code := <-done:
		t.Fatalf("serve exited %d: %s", code, errBuf.String())
	case <-time.After(10 * time.Second):
		t.Fatal("serve didn't listen")
	}

	secretPath := filepath.Join(h.wd, ".ddev", "outpost", "secret")
	b, err := os.ReadFile(secretPath)
	if err != nil {
		t.Fatal(err)
	}
	if fi, _ := os.Stat(secretPath); fi.Mode().Perm() != 0o600 {
		t.Fatalf("secret mode %v", fi.Mode().Perm())
	}
	secret := strings.TrimSpace(string(b))
	if strings.Contains(errBuf.String(), secret) {
		t.Fatal("secret printed")
	}

	req, _ := http.NewRequest("GET", "http://"+addr+"/api/status", nil)
	req.Header.Set("Authorization", "Bearer "+secret)
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	var status map[string]json.RawMessage
	decodeErr := json.NewDecoder(resp.Body).Decode(&status)
	resp.Body.Close()
	if resp.StatusCode != 200 {
		t.Fatalf("status %d", resp.StatusCode)
	}
	if decodeErr != nil {
		t.Fatal(decodeErr)
	}
	if eventTransport == "" {
		if _, ok := status["event_transport"]; ok {
			t.Fatal("legacy status advertised an event transport")
		}
	} else if string(status["event_transport"]) != `"`+eventTransport+`"` {
		t.Fatalf("status advertised event transport %s, want %s", status["event_transport"], eventTransport)
	}

	cancel()
	select {
	case code := <-done:
		if code != 0 {
			t.Fatalf("exit %d: %s", code, errBuf.String())
		}
	case <-time.After(10 * time.Second):
		t.Fatal("serve didn't stop")
	}
	if !strings.Contains(errBuf.String(), "generated an API secret") || !strings.Contains(errBuf.String(), "outpostd stopped") {
		t.Fatalf("stderr: %s", errBuf.String())
	}
}

func TestLoadSecret(t *testing.T) {
	dir := t.TempDir()
	p := filepath.Join(dir, "secret")
	os.WriteFile(p, []byte("short\n"), 0o600)
	if _, _, err := loadSecret(p); err == nil {
		t.Fatal("short secret accepted")
	}
	os.WriteFile(p, []byte(strings.Repeat("a", 40)+"\n"), 0o644)
	s, created, err := loadSecret(p)
	if err != nil || created || s != strings.Repeat("a", 40) {
		t.Fatalf("%q %v %v", s, created, err)
	}
	if fi, _ := os.Stat(p); fi.Mode().Perm() != 0o600 {
		t.Fatal("loose permissions not tightened")
	}
}

type syncBuffer struct {
	mu sync.Mutex
	b  bytes.Buffer
}

func (s *syncBuffer) Write(p []byte) (int, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.b.Write(p)
}

func (s *syncBuffer) String() string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.b.String()
}
