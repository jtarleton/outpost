package ops

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/jtarleton/outpost/internal/config"
	"github.com/jtarleton/outpost/internal/plan"
	"github.com/jtarleton/outpost/internal/store"
)

const drupalSettings = "<?php\n$databases = [];\nif (file_exists($app_root . '/' . $site_path . '/settings.local.php')) {\n  include $app_root . '/' . $site_path . '/settings.local.php';\n}\n"

// drupalSite lays out settings.php and, optionally, stage_file_proxy.
func drupalSite(t *testing.T, f *fixture, settings string, withModule bool) {
	t.Helper()
	paths := f.db.Paths()
	os.MkdirAll(paths.SettingsDir, 0o755)
	os.WriteFile(filepath.Join(paths.SettingsDir, "settings.php"), []byte(settings), 0o644)
	if withModule {
		mod := filepath.Join(paths.Docroot, "modules", "contrib", "stage_file_proxy")
		os.MkdirAll(mod, 0o755)
		os.WriteFile(filepath.Join(mod, "stage_file_proxy.info.yml"), []byte("name: SFP\n"), 0o644)
	}
}

func filesPull() plan.Request { return plan.Request{Source: "prod", Files: true, Yes: true} }

func TestFilesProxy(t *testing.T) {
	f := newFixture(t)
	drupalSite(t, f, drupalSettings, true)
	paths := f.db.Paths()
	os.WriteFile(filepath.Join(paths.SettingsDir, "settings.local.php"), []byte("<?php\n$settings['x'] = 1;\n"), 0o644)

	op, err := f.app.Pull(context.Background(), filesPull(), "cli")
	if err != nil {
		t.Fatal(err)
	}
	if op.State != string(plan.StateSucceeded) || stepStates(op) != "files=succeeded record=succeeded" {
		t.Fatalf("op = %s %q %s", op.State, op.Error, stepStates(op))
	}
	gen, _ := os.ReadFile(filepath.Join(paths.SettingsDir, "settings.outpost.php"))
	if !strings.Contains(string(gen), "'https://www.example.com'") {
		t.Fatalf("settings.outpost.php:\n%s", gen)
	}
	local, _ := os.ReadFile(filepath.Join(paths.SettingsDir, "settings.local.php"))
	if !strings.HasPrefix(string(local), "<?php\n$settings['x'] = 1;") || !strings.Contains(string(local), "settings.outpost.php") {
		t.Fatalf("settings.local.php:\n%s", local)
	}
	// No DB provenance yet, so no outpost.last_pull stamp.
	if got := strings.Join(f.db.drushCmds(), ","); got != "pm:install" {
		t.Fatalf("drush = %s", got)
	}
	lf, _ := f.app.Store.GetLocalFiles()
	if lf == nil || lf.Strategy != "proxy" || lf.Location != "https://www.example.com" || lf.OpID != op.ID {
		t.Fatalf("local files = %+v", lf)
	}
	if snaps, _ := f.app.Snapshots(); len(snaps) != 0 {
		t.Fatal("a files-only pull took a DB snapshot")
	}

	// Again: settings.local.php isn't touched a second time.
	before, _ := os.ReadFile(filepath.Join(paths.SettingsDir, "settings.local.php"))
	if _, err := f.app.Pull(context.Background(), filesPull(), "cli"); err != nil {
		t.Fatal(err)
	}
	after, _ := os.ReadFile(filepath.Join(paths.SettingsDir, "settings.local.php"))
	if string(before) != string(after) {
		t.Fatal("include block duplicated or rewritten")
	}
}

func TestFilesProxyPreflight(t *testing.T) {
	cases := []struct {
		name     string
		settings string
		module   bool
		want     string
	}{
		{"no settings.php", "", true, "settings.php"},
		{"settings.local.php not included", "<?php\n# include 'settings.local.php';\n", true, "does not include settings.local.php"},
		{"module missing", drupalSettings, false, "composer require --dev drupal/stage_file_proxy"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			f := newFixture(t)
			if c.settings != "" {
				drupalSite(t, f, c.settings, c.module)
			}
			_, err := f.app.Pull(context.Background(), filesPull(), "cli")
			if err == nil || !strings.Contains(err.Error(), c.want) {
				t.Fatalf("got %v, want %q", err, c.want)
			}
			if ops, _ := f.app.History(5); len(ops) != 0 {
				t.Fatal("op created despite failed preflight")
			}
		})
	}
}

func useSync(f *fixture) {
	f.app.Cfg.Sources["prod"].Files = &config.Files{Strategy: config.FilesSync, Sync: &config.FileSync{
		Bucket: "outpost-dummy-bucket", Prefix: "prod/files/", Exclude: config.DefaultSyncExclude}}
}

func TestFilesSync(t *testing.T) {
	f := newFixture(t)
	useSync(f)
	mod := time.Date(2026, 12, 15, 0, 0, 0, 0, time.UTC)
	f.s3.putRaw("prod/files/a.jpg", mod, "AAAA")
	f.s3.putRaw("prod/files/2026-12/b.pdf", mod, "BB")
	f.s3.putRaw("prod/files/styles/thumb/a.jpg", mod, "x")
	f.s3.putRaw("prod/files/../escape.php", mod, "<?php")
	paths := f.db.Paths()
	// A stale proxy origin from an earlier pull must be dropped.
	os.MkdirAll(paths.SettingsDir, 0o755)
	os.WriteFile(filepath.Join(paths.SettingsDir, "settings.outpost.php"), []byte("<?php $config['stage_file_proxy.settings']['origin'] = 'x';"), 0o644)

	op, err := f.app.Pull(context.Background(), filesPull(), "cli")
	if err != nil {
		t.Fatal(err)
	}
	if op.State != string(plan.StateSucceeded) {
		t.Fatalf("op = %s %q", op.State, op.Error)
	}
	if b, _ := os.ReadFile(filepath.Join(paths.FilesDir, "2026-12", "b.pdf")); string(b) != "BB" {
		t.Fatalf("b.pdf = %q", b)
	}
	if _, err := os.Stat(filepath.Join(paths.FilesDir, "styles")); err == nil {
		t.Fatal("styles synced")
	}
	if _, err := os.Stat(filepath.Join(paths.SettingsDir, "escape.php")); err == nil {
		t.Fatal("path traversal from an S3 key")
	}
	if gen, _ := os.ReadFile(filepath.Join(paths.SettingsDir, "settings.outpost.php")); strings.Contains(string(gen), "origin") {
		t.Fatalf("stale origin kept:\n%s", gen)
	}
	lf, _ := f.app.Store.GetLocalFiles()
	if lf == nil || lf.Strategy != "sync" || lf.Objects != 2 || lf.Location != "s3://outpost-dummy-bucket/prod/files/" {
		t.Fatalf("local files = %+v", lf)
	}
	var sawFiles bool
	for _, e := range f.events.named(EventProgress) {
		if e.(ProgressEvent).Step == "files" {
			sawFiles = true
		}
	}
	if !sawFiles {
		t.Fatal("no files progress")
	}

	// Second run downloads nothing.
	op, _ = f.app.Pull(context.Background(), filesPull(), "cli")
	if lf, _ := f.app.Store.GetLocalFiles(); lf.Objects != 0 || op.State != string(plan.StateSucceeded) {
		t.Fatalf("second sync: %+v %s", lf, op.State)
	}
}

func TestFilesSyncNeedsAWS(t *testing.T) {
	f := newFixture(t)
	useSync(f)
	f.s3.checkErr = os.ErrPermission
	if _, err := f.app.Pull(context.Background(), filesPull(), "cli"); refusalCode(err) != plan.RefuseAWS {
		t.Fatalf("got %v", err)
	}
}

func TestDBAndFilesTogether(t *testing.T) {
	f := newFixture(t)
	drupalSite(t, f, drupalSettings, true)
	req := dbPull()
	req.Files = true
	op, err := f.app.Pull(context.Background(), req, "cli")
	if err != nil || op.State != string(plan.StateSucceeded) {
		t.Fatalf("%v %+v", err, op)
	}
	if !strings.HasSuffix(stepStates(op), "db_record=succeeded files=succeeded record=succeeded") || !strings.Contains(op.Name, "-db-files-") {
		t.Fatalf("%s %s", op.Name, stepStates(op))
	}
}

func TestFilesFailureKeepsDB(t *testing.T) {
	f := newFixture(t)
	drupalSite(t, f, drupalSettings, true)
	f.db.failOn["drush:pm:install"] = 1
	req := dbPull()
	req.Files = true
	op, err := f.app.Pull(context.Background(), req, "cli")
	if err != nil {
		t.Fatal(err)
	}
	if op.State != string(plan.StateFailed) || !strings.Contains(op.Error, "files") {
		t.Fatalf("op = %s %q", op.State, op.Error)
	}
	if ldb, _ := f.app.Store.GetLocalDB(); ldb == nil || ldb.Source != "prod" {
		t.Fatal("a files failure discarded the finished DB pull")
	}
}

func TestDBPullWritesMailOverride(t *testing.T) {
	f := newFixture(t)
	drupalSite(t, f, drupalSettings, false)
	f.app.Store.SetLocalFiles(store.LocalFiles{Source: "prod", Strategy: "proxy", Location: "https://www.example.com"})
	if _, err := f.app.Pull(context.Background(), dbPull(), "cli"); err != nil {
		t.Fatal(err)
	}
	gen, err := os.ReadFile(filepath.Join(f.db.Paths().SettingsDir, "settings.outpost.php"))
	if err != nil || !strings.Contains(string(gen), "mailer_dsn") || !strings.Contains(string(gen), "'https://www.example.com'") {
		t.Fatalf("settings.outpost.php (%v):\n%s", err, gen)
	}
	local, _ := os.ReadFile(filepath.Join(f.db.Paths().SettingsDir, "settings.local.php"))
	if !strings.Contains(string(local), "settings.outpost.php") {
		t.Fatal("include missing")
	}
}

func TestDBPullWithoutLocalSettingsStillSucceeds(t *testing.T) {
	f := newFixture(t)
	drupalSite(t, f, "<?php\n", false)
	op, err := f.app.Pull(context.Background(), dbPull(), "cli")
	if err != nil || op.State != string(plan.StateSucceeded) {
		t.Fatalf("%v %+v", err, op)
	}
	if _, err := os.Stat(filepath.Join(f.db.Paths().SettingsDir, "settings.outpost.php")); err == nil {
		t.Fatal("settings written although it can't load")
	}
}

func TestDBPullReenablesDashboardModule(t *testing.T) {
	f := newFixture(t)
	drupalSite(t, f, drupalSettings, false)
	mod := filepath.Join(f.db.Paths().Docroot, "modules", "contrib", "outpost")
	os.MkdirAll(mod, 0o755)
	os.WriteFile(filepath.Join(mod, "outpost.info.yml"), []byte("name: Outpost\n"), 0o644)

	op, err := f.app.Pull(context.Background(), dbPull(), "cli")
	if err != nil || op.State != string(plan.StateSucceeded) {
		t.Fatalf("%v %+v", err, op)
	}
	if got := strings.Join(f.db.drushCmds(), ","); !strings.Contains(got, "deploy,pm:install,state:set") {
		t.Fatalf("drush calls = %s", got)
	}
}
