package store

import (
	"path/filepath"
	"testing"
	"time"
)

func open(t *testing.T) *DB {
	t.Helper()
	db, err := Open(filepath.Join(t.TempDir(), "nested", "state.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { db.Close() })
	return db
}

func TestOpenIsIdempotent(t *testing.T) {
	path := filepath.Join(t.TempDir(), "state.db")
	for i := 0; i < 2; i++ {
		db, err := Open(path)
		if err != nil {
			t.Fatalf("open #%d: %v", i+1, err)
		}
		db.Close()
	}
}

func TestAudit(t *testing.T) {
	db := open(t)
	if err := db.Record("cli", "pull", "prod", []byte(`{"lanes":["db"]}`)); err != nil {
		t.Fatal(err)
	}
	if err := db.Record("", "undo", "", nil); err != nil {
		t.Fatal(err)
	}
	if err := db.Record("cli", "", "", nil); err == nil {
		t.Fatal("empty action accepted")
	}
	if err := db.Record("cli", "pull", "", []byte("not json")); err == nil {
		t.Fatal("invalid detail accepted")
	}
	h, err := db.History(10)
	if err != nil {
		t.Fatal(err)
	}
	if len(h) != 2 || h[0].Action != "undo" || h[0].Actor != "unknown" || string(h[0].Detail) != "{}" {
		t.Fatalf("history = %+v", h)
	}
	if h[1].Target != "prod" || h[1].At.IsZero() {
		t.Fatalf("history[1] = %+v", h[1])
	}
}

func TestLocalDBRoundTrip(t *testing.T) {
	db := open(t)
	if got, err := db.GetLocalDB(); err != nil || got != nil {
		t.Fatalf("empty store: %+v, %v", got, err)
	}
	bt := time.Date(2026, 12, 16, 3, 0, 0, 0, time.UTC)
	want := LocalDB{
		Source: "prod", Bucket: "outpost-dummy-bucket", BackupKey: "dummy/prod/db/x.sql.gz",
		BackupTime: bt, BackupTimeSrc: "key", BackupSHA: "fd9f43a", BackupRelease: "v1",
		SHAProbe: "github_deployments", SHAConfidence: "confirmed", Sanitized: true,
		At: bt.Add(time.Hour),
	}
	if err := db.SetLocalDB(want); err != nil {
		t.Fatal(err)
	}
	got, err := db.GetLocalDB()
	if err != nil {
		t.Fatal(err)
	}
	if *got != want {
		t.Fatalf("got  %+v\nwant %+v", *got, want)
	}

	want.Source, want.Sanitized = "stage", false
	if err := db.SetLocalDB(want); err != nil {
		t.Fatal(err)
	}
	if got, _ := db.GetLocalDB(); got.Source != "stage" || got.Sanitized {
		t.Fatalf("upsert didn't replace: %+v", got)
	}

	if err := db.ClearLocalDB(); err != nil {
		t.Fatal(err)
	}
	if got, _ := db.GetLocalDB(); got != nil {
		t.Fatal("clear didn't clear")
	}
}

func TestLocalDBDefaults(t *testing.T) {
	db := open(t)
	if err := db.SetLocalDB(LocalDB{Source: "prod", BackupKey: "k", BackupTime: time.Now()}); err != nil {
		t.Fatal(err)
	}
	got, _ := db.GetLocalDB()
	if got.SHAConfidence != "unknown" || got.At.IsZero() {
		t.Fatalf("defaults not applied: %+v", got)
	}
}

func TestLocalFilesRoundTrip(t *testing.T) {
	db := open(t)
	if got, _ := db.GetLocalFiles(); got != nil {
		t.Fatal("empty store returned files")
	}
	at := time.Date(2026, 12, 16, 4, 0, 0, 0, time.UTC)
	want := LocalFiles{Source: "prod", Strategy: "proxy", Location: "https://www.example.com", At: at}
	if err := db.SetLocalFiles(want); err != nil {
		t.Fatal(err)
	}
	if got, _ := db.GetLocalFiles(); *got != want {
		t.Fatalf("got %+v", got)
	}
}

func TestRunning(t *testing.T) {
	db := open(t)
	if o, err := db.Running(); err != nil || o != nil {
		t.Fatalf("%+v %v", o, err)
	}
	if _, err := db.Exec(`INSERT INTO ops (name, kind, source, actor, state, step) VALUES
		('pull-prod-db-1', 'pull', 'prod', 'cli', 'succeeded', ''),
		('pull-prod-db-2', 'pull', 'prod', 'web', 'running', 'db_import')`); err != nil {
		t.Fatal(err)
	}
	o, err := db.Running()
	if err != nil || o == nil || o.Name != "pull-prod-db-2" || o.Step != "db_import" || o.StartedAt.IsZero() {
		t.Fatalf("%+v %v", o, err)
	}
}
