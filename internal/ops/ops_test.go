package ops

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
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
	"github.com/jtarleton/outpost/internal/gitx"
	"github.com/jtarleton/outpost/internal/probe"
	"github.com/jtarleton/outpost/internal/store"
)

var backupTime = time.Date(2026, 12, 16, 3, 0, 0, 0, time.UTC)

func TestMismatch(t *testing.T) {
	db := func(mut func(*store.LocalDB)) *store.LocalDB {
		l := &store.LocalDB{Source: "prod", BackupKey: "k", BackupTime: backupTime,
			BackupSHA: "fd9f43a", SHAConfidence: "confirmed", Sanitized: true}
		if mut != nil {
			mut(l)
		}
		return l
	}
	const full = "fd9f43a000000000000000000000000000000000"
	const head = "a1b2c3d000000000000000000000000000000000"

	cases := []struct {
		name  string
		in    MismatchInput
		codes []string
		msg   string // substring of the last warning
	}{
		{"no db pulled", MismatchInput{}, nil, ""},
		{"in sync", MismatchInput{DB: db(nil), SourceKnown: true, Head: full, DBCommit: full}, nil, ""},
		{"code ahead", MismatchInput{DB: db(nil), SourceKnown: true, Head: head, DBCommit: full,
			Distance: &gitx.Distance{Ahead: 3}}, []string{WarnCodeDBMismatch}, "code is 3 commits ahead"},
		{"code behind", MismatchInput{DB: db(nil), SourceKnown: true, Head: head, DBCommit: full,
			Distance: &gitx.Distance{Behind: 1}}, []string{WarnCodeDBMismatch}, "1 commit behind"},
		{"diverged", MismatchInput{DB: db(nil), SourceKnown: true, Head: head, DBCommit: full,
			Distance: &gitx.Distance{Ahead: 2, Behind: 5}}, []string{WarnCodeDBMismatch}, "diverged"},
		{"mismatch names both commits", MismatchInput{DB: db(nil), SourceKnown: true, Head: head, DBCommit: full},
			[]string{WarnCodeDBMismatch}, "from fd9f43a (prod backup 2026-12-16 03:00 UTC) but code is at a1b2c3d"},
		{"sha unknown", MismatchInput{DB: db(func(l *store.LocalDB) { l.BackupSHA, l.SHAReason = "", "no probes" }),
			SourceKnown: true, Head: head}, []string{WarnDBSHAUnknown}, "(no probes)"},
		{"sha not fetched", MismatchInput{DB: db(nil), SourceKnown: true, Head: head,
			ResolveErr: gitx.ErrUnknownCommit}, []string{WarnDBSHANotLocal}, "git fetch"},
		{"sha ambiguous locally", MismatchInput{DB: db(nil), SourceKnown: true, Head: head,
			ResolveErr: &gitx.AmbiguousError{Short: "fd9f43a", Candidates: []string{"x", "y"}}},
			[]string{WarnDBSHANotLocal}, "matches commits x, y"},
		{"pairing ambiguous", MismatchInput{DB: db(func(l *store.LocalDB) {
			l.SHAConfidence, l.SHAReason = "ambiguous", "another commit deployed 10m0s after this time"
		}), SourceKnown: true, Head: full, DBCommit: full}, []string{WarnDBSHAAmbiguous}, "10m0s after"},
		{"unsanitized production", MismatchInput{DB: db(func(l *store.LocalDB) { l.Sanitized = false }),
			SourceKnown: true, Production: true, Head: full, DBCommit: full}, []string{WarnUnsanitizedProd}, "unsanitized"},
		{"unsanitized stage is fine", MismatchInput{DB: db(func(l *store.LocalDB) { l.Sanitized = false }),
			SourceKnown: true, Head: full, DBCommit: full}, nil, ""},
		{"source removed from config", MismatchInput{DB: db(nil), Head: full, DBCommit: full},
			[]string{WarnSourceNotInConfig}, "no longer"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			ws := Mismatch(c.in)
			var codes []string
			for _, w := range ws {
				codes = append(codes, w.Code)
			}
			if strings.Join(codes, ",") != strings.Join(c.codes, ",") {
				t.Fatalf("codes = %v, want %v (%v)", codes, c.codes, ws)
			}
			if c.msg != "" && !strings.Contains(ws[len(ws)-1].Message, c.msg) {
				t.Fatalf("message %q lacks %q", ws[len(ws)-1].Message, c.msg)
			}
		})
	}
}

// --- end-to-end fixtures ---

var gitEnv = []string{
	"GIT_AUTHOR_NAME=t", "GIT_AUTHOR_EMAIL=t@example.com",
	"GIT_COMMITTER_NAME=t", "GIT_COMMITTER_EMAIL=t@example.com",
	"GIT_CONFIG_GLOBAL=/dev/null", "GIT_CONFIG_NOSYSTEM=1",
}

func gitRun(t *testing.T, dir string, args ...string) string {
	t.Helper()
	cmd := exec.Command("git", args...)
	cmd.Dir = dir
	cmd.Env = append(os.Environ(), gitEnv...)
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("git %v: %v\n%s", args, err, out)
	}
	return strings.TrimSpace(string(out))
}

func gitCommit(t *testing.T, dir, msg string) string {
	t.Helper()
	gitRun(t, dir, "commit", "-q", "--allow-empty", "-m", msg)
	return gitRun(t, dir, "rev-parse", "HEAD")
}

type fixture struct {
	app     *App
	root    string
	commits []string // c0 (oldest) .. c3 (HEAD)
}

const fixtureConfig = `
version: 1
project: example
local: { docroot: web }
defaults:
  db: { bucket: outpost-dummy-bucket }
sources:
  prod:
    production: true
    db: { prefix: prod/db/, sanitize_script: s.sh, key_pattern: '(?P<ts>\d{8}T\d{6})' }
    files: { strategy: proxy, origin: https://www.example.com }
    version:
      - { driver: github_deployments, repo: acme/site, environment: production }
  stage:
    db: null
    version: []
`

type listerFunc func(ctx context.Context, bucket, prefix string) ([]backup.Object, error)

func (f listerFunc) List(ctx context.Context, b, p string) ([]backup.Object, error) {
	return f(ctx, b, p)
}

// newFixture: a repo with commits c0..c3 on main (HEAD = c3). GitHub says c1
// went live two days before the backup and c2 an hour after it.
func newFixture(t *testing.T) *fixture {
	t.Helper()
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("git not installed")
	}
	root := t.TempDir()
	gitRun(t, root, "init", "-q", "-b", "main")
	f := &fixture{root: root}
	for i := 0; i < 3; i++ {
		f.commits = append(f.commits, gitCommit(t, root, fmt.Sprint("c", i)))
	}

	gh := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.URL.Path == "/repos/acme/site/deployments":
			if r.URL.Query().Get("page") != "1" {
				fmt.Fprint(w, "[]")
				return
			}
			json.NewEncoder(w).Encode([]map[string]any{
				{"id": 2, "sha": f.commits[2][:7], "ref": "v2", "created_at": backupTime.Add(time.Hour)},
				{"id": 1, "sha": f.commits[1][:7], "ref": "v1", "created_at": backupTime.Add(-48 * time.Hour)},
			})
		case strings.HasSuffix(r.URL.Path, "/2/statuses"):
			json.NewEncoder(w).Encode([]map[string]any{{"state": "success", "created_at": backupTime.Add(time.Hour)}})
		case strings.HasSuffix(r.URL.Path, "/1/statuses"):
			json.NewEncoder(w).Encode([]map[string]any{{"state": "success", "created_at": backupTime.Add(-48 * time.Hour)}})
		default:
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(gh.Close)

	cfg, _, err := config.Parse([]byte(fixtureConfig))
	if err != nil {
		t.Fatal(err)
	}
	st, err := store.Open(StatePath(root, "state.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { st.Close() })

	env := map[string]string{probe.GitHubAPIEnv: gh.URL, "GITHUB_TOKEN": "t"}
	f.app = &App{
		Cfg: cfg, Root: root, Store: st,
		Git:    gitx.Git{Dir: root, Env: gitEnv},
		Getenv: func(k string) string { return env[k] },
		HTTP:   gh.Client(),
		Lister: func(context.Context, config.AWS) (backup.Lister, error) {
			return listerFunc(func(_ context.Context, bucket, prefix string) ([]backup.Object, error) {
				return []backup.Object{
					{Key: prefix + "site-20261215T030000.sql.gz", Size: 10, LastModified: backupTime.Add(-23 * time.Hour)},
					{Key: prefix + "site-20261216T030000.sql.gz", Size: 20, LastModified: backupTime.Add(40 * time.Minute)},
				}, nil
			}), nil
		},
	}
	// The state dir is gitignored in real projects; mirror that.
	os.WriteFile(filepath.Join(root, ".gitignore"), []byte(".ddev/outpost/\n"), 0o644)
	gitRun(t, root, "add", ".gitignore")
	f.commits = append(f.commits, gitCommit(t, root, "c3 (gitignore)"))
	return f
}

func TestStatusFreshProject(t *testing.T) {
	f := newFixture(t)
	st, err := f.app.Status(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if st.Git == nil || st.Git.Branch != "main" || st.Git.Head != f.commits[3] || st.Git.Dirty {
		t.Fatalf("git = %+v (%s)", st.Git, st.GitErr)
	}
	if st.DB != nil || st.Files != nil || st.Running != nil || len(st.Warnings) != 0 {
		t.Fatalf("fresh status = %+v", st)
	}
}

func TestStatusWarnsOnMismatch(t *testing.T) {
	f := newFixture(t)
	err := f.app.Store.SetLocalDB(store.LocalDB{
		Source: "prod", BackupKey: "prod/db/site-20261216T030000.sql.gz", BackupTime: backupTime,
		BackupSHA: f.commits[1][:7], SHAConfidence: "confirmed", Sanitized: true,
	})
	if err != nil {
		t.Fatal(err)
	}
	st, err := f.app.Status(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if len(st.Warnings) != 1 || st.Warnings[0].Code != WarnCodeDBMismatch ||
		!strings.Contains(st.Warnings[0].Message, "code is 2 commits ahead") {
		t.Fatalf("warnings = %+v", st.Warnings)
	}
}

func TestStatusUnknownSHAInRepo(t *testing.T) {
	f := newFixture(t)
	f.app.Store.SetLocalDB(store.LocalDB{Source: "prod", BackupKey: "k", BackupTime: backupTime,
		BackupSHA: "0123456", Sanitized: true})
	st, _ := f.app.Status(context.Background())
	if len(st.Warnings) != 1 || st.Warnings[0].Code != WarnDBSHANotLocal {
		t.Fatalf("warnings = %+v", st.Warnings)
	}
}

func TestSources(t *testing.T) {
	f := newFixture(t)
	views, err := f.app.Sources(context.Background(), SourcesOptions{})
	if err != nil {
		t.Fatal(err)
	}
	if len(views) != 2 || views[0].Name != "prod" || views[1].Name != "stage" {
		t.Fatalf("views = %+v", views)
	}
	prod := views[0]

	if prod.Backup == nil || prod.Backup.Key != "prod/db/site-20261216T030000.sql.gz" ||
		prod.Backup.TimeSource != backup.TimeFromKey || !prod.Backup.Time.Equal(backupTime) {
		t.Fatalf("backup = %+v (%s)", prod.Backup, prod.BackupErr)
	}
	// c1 was live when the backup was taken; c2 an hour later is outside the window.
	if bc := prod.BackupCommit; bc == nil || !probe.SameCommit(bc.SHA, f.commits[1]) ||
		bc.Confidence != probe.ConfidenceConfirmed || bc.Probe != "github_deployments" {
		t.Fatalf("backup commit = %+v", prod.BackupCommit)
	}
	// Live now is c2; HEAD (c3) is 1 ahead.
	if prod.Live == nil || !probe.SameCommit(prod.Live.SHA, f.commits[2]) || prod.Live.Release != "v2" {
		t.Fatalf("live = %+v (%s)", prod.Live, prod.LiveErr)
	}
	if prod.Distance == nil || *prod.Distance != (gitx.Distance{Ahead: 1}) {
		t.Fatalf("distance = %+v (%s)", prod.Distance, prod.DistanceErr)
	}
	if prod.Files != "proxy https://www.example.com" {
		t.Fatalf("files = %q", prod.Files)
	}

	stage := views[1]
	if stage.Backup != nil || stage.BackupErr != "" || stage.Live != nil ||
		!strings.Contains(stage.LiveErr, "no probes configured") || stage.Files != "none" {
		t.Fatalf("stage = %+v", stage)
	}
}

func TestSourcesOnlyAndUnknown(t *testing.T) {
	f := newFixture(t)
	views, err := f.app.Sources(context.Background(), SourcesOptions{Only: "stage"})
	if err != nil || len(views) != 1 || views[0].Name != "stage" {
		t.Fatalf("%+v %v", views, err)
	}
	if _, err := f.app.Sources(context.Background(), SourcesOptions{Only: "qa"}); err == nil {
		t.Fatal("unknown source accepted")
	}
}

func TestSourcesReportsLaneFailuresInline(t *testing.T) {
	f := newFixture(t)
	f.app.Lister = func(context.Context, config.AWS) (backup.Lister, error) {
		return nil, errors.New("no usable AWS credentials")
	}
	views, err := f.app.Sources(context.Background(), SourcesOptions{Only: "prod"})
	if err != nil {
		t.Fatal(err)
	}
	if v := views[0]; v.BackupErr != "no usable AWS credentials" || v.Live == nil {
		t.Fatalf("a failed backup lane should not hide the live lane: %+v", v)
	}
}

func TestSourcesFetchReportsUnfetchableRemote(t *testing.T) {
	f := newFixture(t)
	gitRun(t, f.root, "remote", "add", "origin", filepath.Join(t.TempDir(), "missing"))
	// Make the live SHA unknown locally so the fetch error matters.
	f.app.Getenv = func(k string) string {
		if k == probe.GitHubAPIEnv {
			return "http://127.0.0.1:1"
		}
		return ""
	}
	views, err := f.app.Sources(context.Background(), SourcesOptions{Only: "prod", Fetch: true})
	if err != nil {
		t.Fatal(err)
	}
	if views[0].LiveErr == "" {
		t.Fatalf("want live error, got %+v", views[0])
	}
}
