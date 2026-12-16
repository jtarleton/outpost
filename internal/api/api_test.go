package api

import (
	"bufio"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/jtarleton/outpost/internal/backup"
	"github.com/jtarleton/outpost/internal/config"
	"github.com/jtarleton/outpost/internal/events"
	"github.com/jtarleton/outpost/internal/gitx"
	"github.com/jtarleton/outpost/internal/ops"
	"github.com/jtarleton/outpost/internal/store"
	"github.com/jtarleton/outpost/internal/testkit"
)

const secret = "0123456789abcdef0123456789abcdef-test"

const cfgYAML = `
version: 1
project: example
local: { docroot: web }
sources:
  prod:
    production: true
    db: { bucket: outpost-dummy-bucket, prefix: prod/db/ }
`

type env struct {
	srv    *httptest.Server
	api    *Server
	db     *testkit.Target
	hub    *events.Hub
	cancel context.CancelFunc
	now    time.Time
}

func newEnv(t *testing.T) *env {
	t.Helper()
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("git not installed")
	}
	root := t.TempDir()
	os.WriteFile(filepath.Join(root, ".gitignore"), []byte(".ddev/outpost/\n"), 0o644)
	for _, args := range [][]string{
		{"init", "-q", "-b", "main"}, {"add", "."},
		{"-c", "user.name=t", "-c", "user.email=t@example.com", "commit", "-q", "-m", "init"},
	} {
		cmd := exec.Command("git", args...)
		cmd.Dir = root
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("git %v: %v %s", args, err, out)
		}
	}
	cfg, _, err := config.Parse([]byte(cfgYAML))
	if err != nil {
		t.Fatal(err)
	}
	st, err := store.Open(ops.StatePath(root, "state.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { st.Close() })
	s3 := testkit.NewStore()
	s3.Put("prod/db/site.sql.gz", time.Date(2026, 12, 16, 3, 0, 0, 0, time.UTC), testkit.Gzip("INSERT INTO users VALUES (1);\n"))

	e := &env{db: testkit.NewTarget(root, "-- local\n"), hub: events.New(100), now: time.Date(2026, 12, 16, 9, 0, 0, 0, time.UTC)}
	app := &ops.App{
		Cfg: cfg, Root: root, Store: st, Git: gitx.Git{Dir: root},
		Getenv:  func(k string) string { return map[string]string{"IS_DDEV_PROJECT": "true"}[k] },
		HTTP:    http.DefaultClient,
		Backups: func(context.Context, config.AWS) (backup.Store, error) { return s3, nil },
		Target:  e.db,
		Emit:    e.hub.Publish,
	}
	base, cancel := context.WithCancel(context.Background())
	e.cancel = cancel
	e.api, err = New(base, app, e.hub, Options{Secret: secret, Hostnames: Hostnames("example.ddev.site, other.ddev.site"),
		Now: func() time.Time { return e.now }})
	if err != nil {
		t.Fatal(err)
	}
	e.api.heartbeat = 50 * time.Millisecond
	e.srv = httptest.NewServer(e.api)
	t.Cleanup(func() {
		cancel()
		e.srv.Close()
		e.api.Wait()
	})
	return e
}

func (e *env) do(t *testing.T, method, path, body string, hdr ...string) (*http.Response, map[string]any) {
	t.Helper()
	var r io.Reader
	if body != "" {
		r = strings.NewReader(body)
	}
	req, _ := http.NewRequest(method, e.srv.URL+path, r)
	req.Header.Set("Authorization", "Bearer "+secret)
	for i := 0; i+1 < len(hdr); i += 2 {
		if hdr[i+1] == "" {
			req.Header.Del(hdr[i])
		} else {
			req.Header.Set(hdr[i], hdr[i+1])
		}
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	var out map[string]any
	b, _ := io.ReadAll(resp.Body)
	json.Unmarshal(b, &out)
	if out == nil && len(b) > 0 && b[0] == '[' {
		var arr []any
		json.Unmarshal(b, &arr)
		out = map[string]any{"items": arr}
	}
	return resp, out
}

func errCode(m map[string]any) string {
	e, _ := m["error"].(map[string]any)
	c, _ := e["code"].(string)
	return c
}

func TestNewRejectsShortSecret(t *testing.T) {
	if _, err := New(context.Background(), &ops.App{}, events.New(0), Options{Secret: "short"}); err == nil {
		t.Fatal("short secret accepted")
	}
}

func TestAuth(t *testing.T) {
	e := newEnv(t)
	for _, hdr := range []string{"", "Bearer wrong", "Basic " + secret, secret} {
		resp, body := e.do(t, "GET", "/api/status", "", "Authorization", hdr)
		if resp.StatusCode != 401 || errCode(body) != "unauthorized" {
			t.Errorf("auth %q: %d %v", hdr, resp.StatusCode, body)
		}
	}
	resp, body := e.do(t, "GET", "/api/status", "")
	if resp.StatusCode != 200 || body["project"] != "example" {
		t.Fatalf("status: %d %v", resp.StatusCode, body)
	}
	if resp.Header.Get("Cache-Control") != "no-store" {
		t.Error("missing no-store")
	}
	resp, body = e.do(t, "GET", "/nope", "")
	if resp.StatusCode != 404 || errCode(body) != "not_found" {
		t.Errorf("404: %d %v", resp.StatusCode, body)
	}
}

func TestCORS(t *testing.T) {
	e := newEnv(t)
	resp, _ := e.do(t, "OPTIONS", "/api/pull", "", "Origin", "https://example.ddev.site:8766", "Authorization", "")
	if resp.StatusCode != 204 || resp.Header.Get("Access-Control-Allow-Origin") != "https://example.ddev.site:8766" ||
		!strings.Contains(resp.Header.Get("Access-Control-Allow-Headers"), "Last-Event-ID") {
		t.Fatalf("preflight: %d %v", resp.StatusCode, resp.Header)
	}
	resp, _ = e.do(t, "GET", "/api/status", "", "Origin", "https://other.ddev.site")
	if resp.StatusCode != 200 || resp.Header.Get("Access-Control-Allow-Origin") != "https://other.ddev.site" {
		t.Fatalf("allowed origin: %d", resp.StatusCode)
	}
	for _, o := range []string{"https://evil.example", "http://example.ddev.site", "https://example.ddev.site.evil.example"} {
		resp, body := e.do(t, "GET", "/api/status", "", "Origin", o)
		if resp.StatusCode != 403 || errCode(body) != "origin" || resp.Header.Get("Access-Control-Allow-Origin") != "" {
			t.Errorf("origin %s: %d", o, resp.StatusCode)
		}
	}
}

func TestReadEndpoints(t *testing.T) {
	e := newEnv(t)
	resp, body := e.do(t, "GET", "/api/sources", "")
	items, _ := body["items"].([]any)
	if resp.StatusCode != 200 || len(items) != 1 {
		t.Fatalf("sources: %d %v", resp.StatusCode, body)
	}
	resp, body = e.do(t, "GET", "/api/history?limit=5", "")
	if resp.StatusCode != 200 || len(body["items"].([]any)) != 0 {
		t.Fatalf("history: %d %v", resp.StatusCode, body)
	}
	for _, l := range []string{"0", "x", "501"} {
		if resp, _ := e.do(t, "GET", "/api/history?limit="+l, ""); resp.StatusCode != 400 {
			t.Errorf("limit=%s: %d", l, resp.StatusCode)
		}
	}
	resp, body = e.do(t, "GET", "/api/snapshots", "")
	if resp.StatusCode != 200 || len(body["items"].([]any)) != 0 {
		t.Fatalf("snapshots: %d %v", resp.StatusCode, body)
	}
	if resp, _ := e.do(t, "POST", "/api/status", ""); resp.StatusCode != 405 {
		t.Errorf("POST status: %d", resp.StatusCode)
	}
}

func TestPullDryRunAndRefusals(t *testing.T) {
	e := newEnv(t)
	resp, body := e.do(t, "POST", "/api/pull?dry_run=1", `{"source":"prod","db":true}`)
	plan, _ := body["plan"].(map[string]any)
	if resp.StatusCode != 200 || plan == nil || body["refusal"] != nil {
		t.Fatalf("dry run: %d %v", resp.StatusCode, body)
	}
	resp, body = e.do(t, "POST", "/api/pull", `{"source":"prod","db":true}`)
	if resp.StatusCode != 409 || errCode(body) != "confirm" {
		t.Fatalf("no yes: %d %v", resp.StatusCode, body)
	}
	resp, body = e.do(t, "POST", "/api/pull", `{"source":"prod","db":true,"yes":true,"actor":"me"}`)
	if resp.StatusCode != 400 || !strings.Contains(fmt.Sprint(body), "unknown field") {
		t.Fatalf("unknown field: %d %v", resp.StatusCode, body)
	}
	resp, _ = e.do(t, "POST", "/api/pull", `{"source":"prod"}`, "Content-Type", "text/plain")
	if resp.StatusCode != 415 {
		t.Fatalf("content type: %d", resp.StatusCode)
	}
	resp, body = e.do(t, "POST", "/api/pull", `{"source":"nope","db":true,"yes":true}`)
	if resp.StatusCode != 400 || errCode(body) != "failed" {
		t.Fatalf("unknown source: %d %v", resp.StatusCode, body)
	}
	resp, body = e.do(t, "POST", "/api/pull", strings.Repeat(" ", maxBody+1)+"{}")
	if resp.StatusCode != 400 {
		t.Fatalf("oversized body: %d %v", resp.StatusCode, body)
	}
}

// sse reads events from a stream.
type sse struct {
	resp *http.Response
	r    *bufio.Reader
}

type sseEvent struct {
	id, name, data string
}

func (e *env) stream(t *testing.T, path string, hdr ...string) *sse {
	t.Helper()
	req, _ := http.NewRequest("GET", e.srv.URL+path, nil)
	for i := 0; i+1 < len(hdr); i += 2 {
		req.Header.Set(hdr[i], hdr[i+1])
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { resp.Body.Close() })
	return &sse{resp: resp, r: bufio.NewReader(resp.Body)}
}

// next returns the next event, skipping comments and retry lines.
func (s *sse) next(t *testing.T) sseEvent {
	t.Helper()
	var ev sseEvent
	done := make(chan struct{})
	go func() {
		defer close(done)
		for {
			line, err := s.r.ReadString('\n')
			if err != nil {
				return
			}
			line = strings.TrimRight(line, "\n")
			switch {
			case line == "":
				if ev.name != "" {
					return
				}
			case strings.HasPrefix(line, "id: "):
				ev.id = line[4:]
			case strings.HasPrefix(line, "event: "):
				ev.name = line[7:]
			case strings.HasPrefix(line, "data: "):
				ev.data = line[6:]
			}
		}
	}()
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("timed out waiting for an event")
	}
	return ev
}

func (s *sse) until(t *testing.T, name string) sseEvent {
	t.Helper()
	for i := 0; i < 200; i++ {
		if ev := s.next(t); ev.name == name {
			return ev
		}
	}
	t.Fatalf("no %s event", name)
	return sseEvent{}
}

func TestPullOverHTTPStreamsEvents(t *testing.T) {
	e := newEnv(t)
	gate := make(chan struct{})
	e.db.Gate = gate

	s := e.stream(t, "/events", "Authorization", "Bearer "+secret)
	if s.resp.StatusCode != 200 || s.resp.Header.Get("Content-Type") != "text/event-stream" {
		t.Fatalf("events: %d", s.resp.StatusCode)
	}
	hello := s.next(t)
	if hello.name != "hello" || hello.id != "" || !strings.Contains(hello.data, `"project":"example"`) {
		t.Fatalf("hello = %+v", hello)
	}

	resp, body := e.do(t, "POST", "/api/pull", `{"source":"prod","db":true,"yes":true}`)
	if resp.StatusCode != 202 {
		t.Fatalf("pull: %d %v", resp.StatusCode, body)
	}
	op := body["op"].(map[string]any)
	if op["actor"] != "api" || !strings.HasPrefix(op["name"].(string), "pull-prod-db-") {
		t.Fatalf("op = %v", op)
	}

	// The import is gated: the op is running and a second pull is busy.
	started := s.until(t, "op.started")
	if !strings.Contains(started.data, op["name"].(string)) {
		t.Fatalf("started = %+v", started)
	}
	s.until(t, "op.step") // snapshot running
	resp, body = e.do(t, "POST", "/api/pull", `{"source":"prod","db":true,"yes":true}`)
	if resp.StatusCode != 409 || errCode(body) != "busy" {
		t.Fatalf("concurrent pull: %d %v", resp.StatusCode, body)
	}
	_, st := e.do(t, "GET", "/api/status", "")
	if st["running"] == nil {
		t.Fatalf("status.running empty during pull: %v", st)
	}

	close(gate)
	fin := s.until(t, "op.finished")
	if !strings.Contains(fin.data, `"state":"succeeded"`) {
		t.Fatalf("finished = %+v", fin)
	}
	if !strings.Contains(e.db.DB(), "INSERT INTO users") {
		t.Fatal("pull didn't import")
	}

	// Reconnect from mid-stream: replay, no hello.
	lastID := started.id
	s2 := e.stream(t, "/events", "Authorization", "Bearer "+secret, "Last-Event-ID", lastID)
	first := s2.next(t)
	if first.name == "hello" || first.id == "" || first.id <= lastID && len(first.id) <= len(lastID) {
		t.Fatalf("replay started with %+v (after %s)", first, lastID)
	}
	if fin2 := s2.until(t, "op.finished"); fin2.id != fin.id {
		t.Fatalf("replayed finished id %s, want %s", fin2.id, fin.id)
	}

	// Heartbeats keep idle streams alive.
	line := ""
	for !strings.HasPrefix(line, ": ping") {
		var err error
		if line, err = s2.r.ReadString('\n'); err != nil {
			t.Fatal(err)
		}
	}
}

func TestEventsAuthAndTokens(t *testing.T) {
	e := newEnv(t)
	if s := e.stream(t, "/events"); s.resp.StatusCode != 401 {
		t.Fatalf("anonymous events: %d", s.resp.StatusCode)
	}
	if s := e.stream(t, "/events?token=forged"); s.resp.StatusCode != 401 {
		t.Fatalf("forged token: %d", s.resp.StatusCode)
	}
	resp, body := e.do(t, "POST", "/api/token", "")
	tok, _ := body["token"].(string)
	if resp.StatusCode != 200 || len(tok) != 48 || body["scope"] != "events:read" {
		t.Fatalf("token: %d %v", resp.StatusCode, body)
	}
	s := e.stream(t, "/events?token="+tok)
	if s.resp.StatusCode != 200 || s.next(t).name != "hello" {
		t.Fatalf("token stream: %d", s.resp.StatusCode)
	}
	// Tokens are read-only: they don't authorize the API.
	resp, _ = e.do(t, "GET", "/api/status?token="+tok, "", "Authorization", "")
	if resp.StatusCode != 401 {
		t.Fatalf("token used for API: %d", resp.StatusCode)
	}
	resp, _ = e.do(t, "GET", "/api/status", "", "Authorization", "Bearer "+tok)
	if resp.StatusCode != 401 {
		t.Fatalf("token as bearer: %d", resp.StatusCode)
	}
	// Expiry.
	e.now = e.now.Add(TokenTTL + time.Second)
	if s := e.stream(t, "/events?token="+tok); s.resp.StatusCode != 401 {
		t.Fatalf("expired token: %d", s.resp.StatusCode)
	}
	if s := e.stream(t, "/events", "Authorization", "Bearer "+secret, "Last-Event-ID", "x"); s.resp.StatusCode != 400 {
		t.Fatalf("bad Last-Event-ID: %d", s.resp.StatusCode)
	}
}

func TestGapSendsHello(t *testing.T) {
	e := newEnv(t)
	for i := 0; i < 150; i++ { // ring is 100
		e.hub.Publish("x", i)
	}
	s := e.stream(t, "/events?last_event_id=10", "Authorization", "Bearer "+secret)
	hello := s.next(t)
	if hello.name != "hello" || !strings.Contains(hello.data, `"gap":true`) {
		t.Fatalf("hello = %+v", hello)
	}
	if ev := s.next(t); ev.id != "51" {
		t.Fatalf("replay starts at %s", ev.id)
	}
}

func TestUndoOverHTTP(t *testing.T) {
	e := newEnv(t)
	resp, body := e.do(t, "POST", "/api/undo", `{"yes":true}`)
	if resp.StatusCode != 404 || errCode(body) != "nothing_to_undo" {
		t.Fatalf("undo nothing: %d %v", resp.StatusCode, body)
	}
	resp, body = e.do(t, "POST", "/api/undo", `{"code":true,"yes":true}`)
	if resp.StatusCode != 404 {
		t.Fatalf("undo code nothing: %d %v", resp.StatusCode, body)
	}

	s := e.stream(t, "/events", "Authorization", "Bearer "+secret)
	s.next(t) // hello
	e.do(t, "POST", "/api/pull", `{"source":"prod","db":true,"yes":true}`)
	s.until(t, "op.finished")

	resp, body = e.do(t, "POST", "/api/undo", `{}`)
	if resp.StatusCode != 409 || errCode(body) != "confirm" {
		t.Fatalf("undo without yes: %d %v", resp.StatusCode, body)
	}
	resp, _ = e.do(t, "POST", "/api/undo", `{"yes":true}`)
	if resp.StatusCode != 202 {
		t.Fatalf("undo: %d", resp.StatusCode)
	}
	if fin := s.until(t, "op.finished"); !strings.Contains(fin.data, `"kind":"undo"`) || !strings.Contains(fin.data, "succeeded") {
		t.Fatalf("undo finished = %+v", fin)
	}
	if e.db.DB() != "-- local\n" {
		t.Fatalf("db after undo = %q", e.db.DB())
	}
}

func TestShutdownRollsBackRunningPull(t *testing.T) {
	e := newEnv(t)
	e.db.Gate = make(chan struct{}) // never opened: the import blocks until cancel
	s := e.stream(t, "/events", "Authorization", "Bearer "+secret)
	s.next(t)
	resp, _ := e.do(t, "POST", "/api/pull", `{"source":"prod","db":true,"yes":true}`)
	if resp.StatusCode != 202 {
		t.Fatalf("pull: %d", resp.StatusCode)
	}
	for {
		ev := s.next(t)
		if ev.name == "op.step" && strings.Contains(ev.data, `"db_import"`) && strings.Contains(ev.data, "running") {
			break
		}
	}
	e.cancel()
	e.api.Wait()
	if e.db.DB() != "-- local\n" {
		t.Fatalf("db after shutdown = %q", e.db.DB())
	}
}

func TestActorOf(t *testing.T) {
	for _, tc := range []struct{ header, want string }{
		{"", "api"},
		{"drupal:admin", "api/drupal:admin"},
		{"drupal:jane.doe@example.com", "api/drupal:jane.doe@example.com"},
		{"has space", "api"},
		{"bad\nline", "api"},
		{strings.Repeat("x", 65), "api"},
	} {
		r := httptest.NewRequest("POST", "/api/pull", nil)
		if tc.header != "" {
			r.Header.Set(ActorHeader, tc.header)
		}
		if got := actorOf(r); got != tc.want {
			t.Errorf("actorOf(%q) = %q, want %q", tc.header, got, tc.want)
		}
	}
}
