package ops

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/jtarleton/outpost/internal/lock"
	"github.com/jtarleton/outpost/internal/plan"
	"github.com/jtarleton/outpost/internal/probe"
	"github.com/jtarleton/outpost/internal/store"
)

func dbPull() plan.Request { return plan.Request{Source: "prod", DB: true, Yes: true} }

func refusalCode(err error) string {
	var r *plan.Refusal
	if errors.As(err, &r) {
		return r.Code
	}
	return ""
}

func stepStates(op *store.Op) string {
	var parts []string
	for _, s := range op.Steps {
		parts = append(parts, s.Step+"="+s.State)
	}
	return strings.Join(parts, " ")
}

func TestPullDBHappyPath(t *testing.T) {
	f := newFixture(t)
	ctx := context.Background()

	op, err := f.app.Pull(ctx, dbPull(), "cli")
	if err != nil {
		t.Fatal(err)
	}
	if op.State != string(plan.StateSucceeded) || op.Error != "" {
		t.Fatalf("op = %s %q\n%s", op.State, op.Error, stepStates(op))
	}
	want := "snapshot=succeeded db_drop=succeeded db_import=succeeded maintenance_on=succeeded sanitize=succeeded " +
		"drush_deploy=succeeded maintenance_off=succeeded db_record=succeeded record=succeeded"
	if got := stepStates(op); got != want {
		t.Fatalf("steps:\n%s\nwant\n%s", got, want)
	}
	if !strings.HasPrefix(op.Name, "pull-prod-db-") || op.Actor != "cli" || op.SnapshotID == 0 {
		t.Fatalf("op = %+v", op)
	}

	// The DB now holds the filtered dump: data intact, Aurora-only lines gone.
	db := f.db.db()
	for _, gone := range []string{"GTID_PURGED", "SQL_LOG_BIN", "DEFINER=`aurora`"} {
		if strings.Contains(db, gone) {
			t.Errorf("imported SQL still contains %s", gone)
		}
	}
	if !strings.Contains(db, "INSERT INTO `users` VALUES (1),(2);") {
		t.Errorf("data missing from import:\n%s", db)
	}

	// Drush ran in order: maintenance on, sanitize, deploy, maintenance off, stamp.
	if got := strings.Join(f.db.drushCmds(), ","); got != "state:set,sql:sanitize,deploy,state:set,state:set" {
		t.Errorf("drush calls = %s", got)
	}
	if f.db.maintenance {
		t.Error("left in maintenance mode")
	}
	if len(f.db.execs) != 1 || !strings.HasSuffix(f.db.execs[0], "s.sh") {
		t.Errorf("sanitize script not run: %v", f.db.execs)
	}

	// Provenance recorded, with the commit live at backup time.
	ldb, _ := f.app.Store.GetLocalDB()
	if ldb == nil || ldb.Source != "prod" || ldb.BackupKey != "prod/db/site-20261216T030000.sql.gz" ||
		!ldb.Sanitized || !probe.SameCommit(ldb.BackupSHA, f.commits[1]) || ldb.SHAConfidence != "confirmed" || ldb.OpID != op.ID {
		t.Fatalf("local db = %+v", ldb)
	}

	// Snapshot on disk, holding the pre-pull DB.
	snaps, _ := f.app.Snapshots()
	if len(snaps) != 1 || snaps[0].OpKind != "pull" || snaps[0].GitHead != f.commits[3] {
		t.Fatalf("snapshots = %+v", snaps)
	}
	if fi, err := os.Stat(StatePath(f.root, snaps[0].Path)); err != nil || fi.Mode().Perm() != 0o600 {
		t.Fatalf("snapshot file: %v %v", fi, err)
	}

	// Audit + events.
	h, _ := f.app.Store.History(5)
	if len(h) != 1 || h[0].Action != "pull" || !strings.Contains(string(h[0].Detail), `"state":"succeeded"`) {
		t.Fatalf("audit = %+v", h)
	}
	if len(f.events.named(EventProgress)) == 0 || len(f.events.named(EventFinished)) != 1 {
		t.Fatal("missing progress or finished events")
	}
	last := f.events.named(EventProgress)
	p := last[len(last)-1].(ProgressEvent)
	if p.Bytes != p.Total || p.Total == 0 {
		t.Fatalf("final progress %+v", p)
	}

	// Status agrees: DB from c1, code at c3.
	st, _ := f.app.Status(ctx)
	if len(st.Warnings) != 1 || st.Warnings[0].Code != WarnCodeDBMismatch {
		t.Fatalf("status warnings = %+v", st.Warnings)
	}
}

func TestPullLogsAreRedacted(t *testing.T) {
	f := newFixture(t)
	getenv := f.app.Getenv
	keys := map[string]string{"LIVE_RELAY_PUBLISH_KEY": "relay-test-publish-key", "LIVE_RELAY_TOKEN_KEY": "relay-test-token-key"}
	f.app.Getenv = func(name string) string {
		if key, ok := keys[name]; ok {
			return key
		}
		return getenv(name)
	}
	if _, err := f.app.Pull(context.Background(), dbPull(), "cli"); err != nil {
		t.Fatal(err)
	}
	logs := f.events.named(EventLog)
	if len(logs) == 0 {
		t.Fatal("no log events")
	}
	sawRelayLog := false
	for _, l := range logs {
		line := l.(LogEvent).Line
		if strings.Contains(line, "ghtoken-secret") || strings.Contains(line, "relay-test-") {
			t.Fatalf("credential exposed in log: %q", line)
		}
		sawRelayLog = sawRelayLog || line == "relay credentials: [redacted] [redacted]"
	}
	if !sawRelayLog {
		t.Fatal("expected redacted Live Relay credentials in the test subprocess output")
	}
}

func TestPullRefusals(t *testing.T) {
	cases := []struct {
		name  string
		setup func(f *fixture, r *plan.Request)
		code  string
	}{
		{"needs --yes", func(f *fixture, r *plan.Request) { r.Yes = false }, plan.RefuseConfirm},
		{"outside ddev", func(f *fixture, r *plan.Request) {
			env := f.app.Getenv
			f.app.Getenv = func(k string) string {
				if k == "IS_DDEV_PROJECT" {
					return ""
				}
				return env(k)
			}
		}, plan.RefuseNotDDEV},
		{"aws denied", func(f *fixture, r *plan.Request) { f.s3.checkErr = errors.New("access denied") }, plan.RefuseAWS},
		{"incompatible server", func(f *fixture, r *plan.Request) { f.db.collationOK = false }, plan.RefuseDBIncompatible},
		{"unknown backup", func(f *fixture, r *plan.Request) { r.BackupKey = "nope.sql.gz" }, plan.RefuseNoBackup},
		{"skip required sanitize", func(f *fixture, r *plan.Request) { no := false; r.Sanitize = &no }, plan.RefuseSanitizeRequired},
		{"no db lane", func(f *fixture, r *plan.Request) { r.Source = "stage" }, plan.RefuseNoDBLane},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			f := newFixture(t)
			req := dbPull()
			c.setup(f, &req)
			before := f.db.db()
			_, err := f.app.Pull(context.Background(), req, "cli")
			if got := refusalCode(err); got != c.code {
				t.Fatalf("want refusal %s, got %v", c.code, err)
			}
			if f.db.db() != before || len(f.db.drush) != 0 {
				t.Fatal("a refused pull changed something")
			}
			ops, _ := f.app.History(10)
			if len(ops) != 0 {
				t.Fatal("a refused pull created an op")
			}
			if h, _ := f.app.Store.History(5); len(h) != 1 || !strings.Contains(string(h[0].Detail), c.code) {
				t.Fatalf("refusal not audited: %+v", h)
			}
		})
	}
}

func TestPullAllowIncompatibleDB(t *testing.T) {
	f := newFixture(t)
	f.db.collationOK = false
	req := dbPull()
	req.AllowIncompatibleDB = true
	op, err := f.app.Pull(context.Background(), req, "cli")
	if err != nil || op.State != string(plan.StateSucceeded) {
		t.Fatalf("%v %+v", err, op)
	}
}

func TestPullBusy(t *testing.T) {
	f := newFixture(t)
	l, err := lock.TryAcquire(StatePath(f.root, "lock"))
	if err != nil {
		t.Fatal(err)
	}
	defer l.Release()
	if _, err := f.app.Pull(context.Background(), dbPull(), "cli"); refusalCode(err) != plan.RefuseBusy {
		t.Fatalf("got %v", err)
	}
}

func TestPullMarksCrashedOpsInterrupted(t *testing.T) {
	f := newFixture(t)
	if _, err := f.app.Store.CreateOp(store.Op{Name: "pull-prod-db-dead", Kind: "pull", Actor: "web", State: "running"}); err != nil {
		t.Fatal(err)
	}
	if _, err := f.app.Pull(context.Background(), dbPull(), "cli"); err != nil {
		t.Fatal(err)
	}
	ops, _ := f.app.History(10)
	if ops[1].Name != "pull-prod-db-dead" || ops[1].State != string(plan.StateInterrupted) {
		t.Fatalf("crashed op = %+v", ops[1])
	}
}

func TestPullRollsBackFailures(t *testing.T) {
	cases := []struct {
		name     string
		inject   func(f *fixture)
		failStep string
	}{
		{"import fails", func(f *fixture) { f.db.failOn["import"] = 1 }, "db_import"},
		{"download truncated", func(f *fixture) { f.s3.truncate = true }, "db_import"},
		{"drop fails", func(f *fixture) { f.db.failOn["drop"] = 1 }, "db_drop"},
		{"sanitize fails", func(f *fixture) { f.db.failOn["drush:sql:sanitize"] = 1 }, "sanitize"},
		{"sanitize script fails", func(f *fixture) { f.db.failOn["exec"] = 1 }, "sanitize"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			f := newFixture(t)
			prev := store.LocalDB{Source: "stage", BackupKey: "earlier.sql.gz", BackupTime: backupTime.Add(-72 * time.Hour), Sanitized: true}
			f.app.Store.SetLocalDB(prev)
			before := f.db.db()

			c.inject(f)
			op, err := f.app.Pull(context.Background(), dbPull(), "cli")
			if err != nil {
				t.Fatal(err)
			}
			if op.State != string(plan.StateRolledBack) || !strings.Contains(op.Error, "restored snapshot") {
				t.Fatalf("op = %s %q\n%s", op.State, op.Error, stepStates(op))
			}
			if !strings.Contains(stepStates(op), c.failStep+"=failed") {
				t.Fatalf("expected %s to fail: %s", c.failStep, stepStates(op))
			}
			if got := f.db.db(); got != before {
				t.Fatalf("DB not restored:\n%q\nwant\n%q", got, before)
			}
			if ldb, _ := f.app.Store.GetLocalDB(); ldb == nil || ldb.Source != "stage" || ldb.BackupKey != prev.BackupKey {
				t.Fatalf("provenance not restored: %+v", ldb)
			}
		})
	}
}

func TestPullRollbackWithoutSnapshotDropsEverything(t *testing.T) {
	f := newFixture(t)
	off := false
	f.app.Cfg.Local.Snapshots.BeforePull = &off
	f.db.failOn["drush:sql:sanitize"] = 1
	op, err := f.app.Pull(context.Background(), dbPull(), "cli")
	if err != nil {
		t.Fatal(err)
	}
	if op.State != string(plan.StateRolledBack) || !strings.Contains(op.Error, "all tables dropped") {
		t.Fatalf("op = %s %q", op.State, op.Error)
	}
	if f.db.db() != "" {
		t.Fatal("unsanitized rows left behind")
	}
	if ldb, _ := f.app.Store.GetLocalDB(); ldb != nil {
		t.Fatal("provenance kept for an emptied DB")
	}
}

func TestPullDeployFailureHoldsMaintenance(t *testing.T) {
	f := newFixture(t)
	f.db.failOn["drush:deploy"] = 1
	op, err := f.app.Pull(context.Background(), dbPull(), "cli")
	if err != nil {
		t.Fatal(err)
	}
	if op.State != string(plan.StateNeedsAttention) || !strings.Contains(op.Error, "maintenance mode") {
		t.Fatalf("op = %s %q", op.State, op.Error)
	}
	if !f.db.maintenance {
		t.Fatal("maintenance mode should stay on")
	}
	if ldb, _ := f.app.Store.GetLocalDB(); ldb == nil || ldb.Source != "prod" || !ldb.Sanitized {
		t.Fatalf("the imported, sanitized DB should be recorded: %+v", ldb)
	}
}

func TestPullSnapshotFailureAbortsBeforeTouchingTheDB(t *testing.T) {
	f := newFixture(t)
	f.db.failOn["dump"] = 1
	before := f.db.db()
	op, err := f.app.Pull(context.Background(), dbPull(), "cli")
	if err != nil {
		t.Fatal(err)
	}
	if op.State != string(plan.StateFailed) || len(op.Steps) != 1 || f.db.db() != before {
		t.Fatalf("op = %s %s", op.State, stepStates(op))
	}
	entries, _ := os.ReadDir(StatePath(f.root, "snapshots"))
	if len(entries) != 0 {
		t.Fatalf("partial snapshot left behind: %v", entries)
	}
}

// TestPullCancelledMidImportStillRollsBack: Ctrl-C during the import must
// not leave a half-imported database.
func TestPullCancelledMidImportStillRollsBack(t *testing.T) {
	f := newFixture(t)
	before := f.db.db()
	ctx, cancel := context.WithCancel(context.Background())
	f.db.blockImport = make(chan struct{})
	f.app.Emit = func(name string, data any) {
		if ev, ok := data.(StepEvent); ok && ev.Step == "db_import" && ev.State == "running" {
			cancel()
		}
	}
	// Restoring the snapshot must not block.
	go func() {
		<-ctx.Done()
		time.Sleep(10 * time.Millisecond)
		close(f.db.blockImport)
	}()
	op, err := f.app.Pull(ctx, dbPull(), "cli")
	if err != nil {
		t.Fatal(err)
	}
	if op.State != string(plan.StateRolledBack) || f.db.db() != before {
		t.Fatalf("op = %s %q, db %q", op.State, op.Error, f.db.db())
	}
}

func TestPullExplicitBackupAndOptionalSanitize(t *testing.T) {
	f := newFixture(t)
	f.app.Cfg.Sources["prod"].Production = false
	f.app.Cfg.Sources["prod"].DB.Sanitize = "optional"
	req := dbPull()
	req.BackupKey = "site-20261215T030000.sql.gz"
	no := false
	req.Sanitize = &no
	op, err := f.app.Pull(context.Background(), req, "web")
	if err != nil || op.State != string(plan.StateSucceeded) {
		t.Fatalf("%v %+v", err, op)
	}
	if strings.Contains(stepStates(op), "sanitize") {
		t.Fatal("sanitize ran although skipped")
	}
	ldb, _ := f.app.Store.GetLocalDB()
	if ldb.BackupKey != "prod/db/site-20261215T030000.sql.gz" || ldb.Sanitized {
		t.Fatalf("local db = %+v", ldb)
	}
}

func TestPullRepeatNamesAreDeterministic(t *testing.T) {
	f := newFixture(t)
	a, _ := f.app.Pull(context.Background(), dbPull(), "cli")
	b, _ := f.app.Pull(context.Background(), dbPull(), "cli")
	if b.Name != a.Name+"-2" {
		t.Fatalf("names %s, %s", a.Name, b.Name)
	}
}

func TestSnapshotsArePruned(t *testing.T) {
	f := newFixture(t)
	f.app.Cfg.Local.Snapshots.Keep = 2
	for i := 0; i < 3; i++ {
		if _, err := f.app.Pull(context.Background(), dbPull(), "cli"); err != nil {
			t.Fatal(err)
		}
	}
	snaps, _ := f.app.Snapshots()
	if len(snaps) != 2 {
		t.Fatalf("kept %d snapshots", len(snaps))
	}
	entries, _ := os.ReadDir(StatePath(f.root, "snapshots"))
	if len(entries) != 2 {
		t.Fatalf("%d snapshot files on disk", len(entries))
	}
}

func TestPreview(t *testing.T) {
	f := newFixture(t)
	req := dbPull()
	req.Yes = false
	p, err := f.app.Preview(context.Background(), req)
	if err != nil {
		t.Fatal(err)
	}
	if p.Refusal != nil || !p.Plan.Has(plan.StepSanitize) || p.Backup == nil || p.BackupCommit == nil || p.DB == nil {
		t.Fatalf("preview = %+v", p)
	}
	if len(f.db.drush) != 0 || f.db.imports != 0 {
		t.Fatal("preview changed something")
	}
}

func TestUndo(t *testing.T) {
	f := newFixture(t)
	ctx := context.Background()
	if _, err := f.app.Undo(ctx, UndoOptions{Yes: true}, "cli"); !errors.Is(err, ErrNoSnapshot) {
		t.Fatalf("undo with nothing to undo: %v", err)
	}

	before := f.db.db()
	prev := store.LocalDB{Source: "stage", BackupKey: "earlier.sql.gz", BackupTime: backupTime, Sanitized: true}
	f.app.Store.SetLocalDB(prev)
	if _, err := f.app.Pull(ctx, dbPull(), "cli"); err != nil {
		t.Fatal(err)
	}
	pulled := f.db.db()

	if _, err := f.app.Undo(ctx, UndoOptions{}, "cli"); refusalCode(err) != plan.RefuseConfirm {
		t.Fatalf("undo without --yes: %v", err)
	}

	op, err := f.app.Undo(ctx, UndoOptions{Yes: true}, "cli")
	if err != nil {
		t.Fatal(err)
	}
	if op.State != string(plan.StateSucceeded) || stepStates(op) != "snapshot=succeeded restore=succeeded db_record=succeeded" {
		t.Fatalf("undo op = %s %q %s", op.State, op.Error, stepStates(op))
	}
	if f.db.db() != before {
		t.Fatalf("undo didn't restore the pre-pull DB")
	}
	if ldb, _ := f.app.Store.GetLocalDB(); ldb == nil || ldb.Source != "stage" {
		t.Fatalf("provenance after undo = %+v", ldb)
	}

	// The undo took its own safety snapshot, so it can be undone.
	snaps, _ := f.app.Snapshots()
	if snaps[0].OpKind != "undo" {
		t.Fatalf("newest snapshot should be the undo's safety snapshot: %+v", snaps[0])
	}
	if _, err := f.app.Undo(ctx, UndoOptions{SnapshotID: snaps[0].ID, Yes: true}, "cli"); err != nil {
		t.Fatal(err)
	}
	if f.db.db() != pulled {
		t.Fatal("undoing the undo didn't bring the pulled DB back")
	}
	if ldb, _ := f.app.Store.GetLocalDB(); ldb == nil || ldb.Source != "prod" {
		t.Fatalf("provenance after redo = %+v", ldb)
	}

	if _, err := f.app.Undo(ctx, UndoOptions{SnapshotID: 999, Yes: true}, "cli"); !errors.Is(err, ErrNoSnapshot) {
		t.Fatalf("missing snapshot: %v", err)
	}
}

func TestUndoRestoreFailureRollsBackToSafetySnapshot(t *testing.T) {
	f := newFixture(t)
	ctx := context.Background()
	f.app.Pull(ctx, dbPull(), "cli")
	pulled := f.db.db()
	f.db.failOn["import"] = 1 // the undo's restore fails; the rollback's succeeds
	op, err := f.app.Undo(ctx, UndoOptions{Yes: true}, "cli")
	if err != nil {
		t.Fatal(err)
	}
	if op.State != string(plan.StateRolledBack) || !strings.Contains(op.Error, "restored snapshot") {
		t.Fatalf("op = %s %q", op.State, op.Error)
	}
	if f.db.db() != pulled {
		t.Fatal("failed undo didn't return to the state before the undo")
	}
}

func TestLineWriter(t *testing.T) {
	var lines []string
	w := newLineWriter(func(s string) { lines = append(lines, s) }, []string{"s3cr3t-value"})
	w.Write([]byte("one\ntwo with s3cr3t-value\r\n\npart"))
	w.Write([]byte("ial\n"))
	w.Write([]byte(strings.Repeat("x", maxLogLine+10)))
	w.Flush()
	if len(lines) != 4 || lines[1] != "two with [redacted]" || lines[2] != "partial" || len(lines[3]) > maxLogLine+len("…") {
		t.Fatalf("lines = %q", lines)
	}
}

// writeExtensions puts .info.yml files for the given machine names under the
// fixture's docroot.
func writeExtensions(t *testing.T, f *fixture, names ...string) {
	t.Helper()
	for _, n := range names {
		p := filepath.Join(f.db.Paths().Docroot, "modules", n, n+".info.yml")
		if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
			t.Fatal(err)
		}
		os.WriteFile(p, []byte("name: "+n+"\n"), 0o644)
	}
}

const otherSiteExtensions = `a:3:{s:6:"module";a:3:{s:5:"block";i:0;s:11:"block_field";i:0;s:7:"slipway";i:0;}s:5:"theme";a:1:{s:10:"knowles_jt";i:0;}s:7:"profile";s:8:"standard";}`

func TestPullRefusesAnotherSitesBackup(t *testing.T) {
	f := newFixture(t)
	writeExtensions(t, f, "block")
	f.db.config = map[string]string{"core.extension": otherSiteExtensions}
	before := f.db.db()

	op, err := f.app.Pull(context.Background(), dbPull(), "cli")
	if err != nil {
		t.Fatal(err)
	}
	if op.State != string(plan.StateRolledBack) || !strings.Contains(op.Error, "restored snapshot") {
		t.Fatalf("op = %s %q\n%s", op.State, op.Error, stepStates(op))
	}
	for _, want := range []string{"db_import: the backup's site enables 3 modules or themes", "module block_field, module slipway, theme knowles_jt"} {
		if !strings.Contains(op.Error, want) {
			t.Fatalf("error %q lacks %q", op.Error, want)
		}
	}
	if got := f.db.db(); got != before {
		t.Fatalf("DB not restored:\n%q", got)
	}
	if f.db.maintenance {
		t.Fatal("maintenance mode was turned on")
	}
	for _, c := range f.db.drushCmds() {
		if c == "deploy" || c == "sql:sanitize" {
			t.Fatalf("drush %s ran: %v", c, f.db.drushCmds())
		}
	}
}

func TestPullMissingListIsCapped(t *testing.T) {
	f := newFixture(t)
	writeExtensions(t, f, "node")
	mods := ""
	for i := 0; i < 12; i++ {
		n := fmt.Sprintf("m%02d", i)
		mods += fmt.Sprintf(`s:%d:"%s";i:0;`, len(n), n)
	}
	f.db.config = map[string]string{"core.extension": `a:1:{s:6:"module";a:12:{` + mods + `}}`}
	op, _ := f.app.Pull(context.Background(), dbPull(), "cli")
	if !strings.Contains(op.Error, "module m07 and 4 more") || strings.Contains(op.Error, "m08") {
		t.Fatalf("error = %q", op.Error)
	}
}

func TestPullAcceptsMatchingCodebase(t *testing.T) {
	f := newFixture(t)
	writeExtensions(t, f, "block", "block_field", "slipway", "standard", "knowles_jt")
	f.db.config = map[string]string{"core.extension": otherSiteExtensions}
	op, err := f.app.Pull(context.Background(), dbPull(), "cli")
	if err != nil {
		t.Fatal(err)
	}
	if op.State != string(plan.StateSucceeded) {
		t.Fatalf("op = %s %q\n%s", op.State, op.Error, stepStates(op))
	}
}

func TestPullExtensionCheckProblemsDontBlock(t *testing.T) {
	cases := []struct {
		name   string
		inject func(f *fixture)
	}{
		{"config unreadable", func(f *fixture) {
			f.db.config = map[string]string{"core.extension": otherSiteExtensions}
			f.db.failOn["config"] = 1
		}},
		{"config unparseable", func(f *fixture) { f.db.config = map[string]string{"core.extension": "{json}"} }},
		{"no drupal on disk", func(f *fixture) { f.db.config = map[string]string{"core.extension": otherSiteExtensions} }},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			f := newFixture(t)
			c.inject(f)
			op, err := f.app.Pull(context.Background(), dbPull(), "cli")
			if err != nil {
				t.Fatal(err)
			}
			if op.State != string(plan.StateSucceeded) {
				t.Fatalf("op = %s %q", op.State, op.Error)
			}
		})
	}
}

// Undo's safety snapshot must not prune away the snapshot being restored,
// even when it's the oldest one kept.
func TestUndoToOldestKeptSnapshot(t *testing.T) {
	f := newFixture(t)
	ctx := context.Background()
	f.app.Cfg.Local.Snapshots.Keep = 2
	for i := 0; i < 2; i++ {
		if _, err := f.app.Pull(ctx, dbPull(), "cli"); err != nil {
			t.Fatal(err)
		}
	}
	snaps, _ := f.app.Snapshots()
	oldest := snaps[len(snaps)-1]
	op, err := f.app.Undo(ctx, UndoOptions{SnapshotID: oldest.ID, Yes: true}, "cli")
	if err != nil {
		t.Fatal(err)
	}
	if op.State != string(plan.StateSucceeded) {
		t.Fatalf("op = %s %q\n%s", op.State, op.Error, stepStates(op))
	}
	if got := f.db.db(); got != "-- local dev db\n" {
		t.Fatalf("restored %q", got)
	}
}
