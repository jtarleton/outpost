package store

import (
	"encoding/json"
	"testing"
	"time"
)

func TestUniqueOpName(t *testing.T) {
	db := open(t)
	base := "pull-prod-db-abc_1%"
	for i, want := range []string{base, base + "-2", base + "-3"} {
		got, err := db.UniqueOpName(base)
		if err != nil || got != want {
			t.Fatalf("#%d: got %q, %v; want %q", i, got, err, want)
		}
		if _, err := db.CreateOp(Op{Name: got, Kind: "pull", Actor: "cli", State: "succeeded"}); err != nil {
			t.Fatal(err)
		}
	}
	// LIKE wildcards in the base must not match unrelated names.
	db.CreateOp(Op{Name: "pull-prod-db-abcX1Y-7", Kind: "pull", Actor: "cli", State: "succeeded"})
	if got, _ := db.UniqueOpName("pull-prod-db-abc_1%"); got != base+"-4" {
		t.Fatalf("got %q", got)
	}
}

func TestOpLifecycle(t *testing.T) {
	db := open(t)
	id, err := db.CreateOp(Op{Name: "pull-prod-db-1", Kind: "pull", Source: "prod", Actor: "web",
		Request: json.RawMessage(`{"db":true}`), State: "running"})
	if err != nil {
		t.Fatal(err)
	}
	if err := db.StartStep(id, 1, "snapshot"); err != nil {
		t.Fatal(err)
	}
	if r, _ := db.Running(); r == nil || r.Step != "snapshot" {
		t.Fatalf("running = %+v", r)
	}
	db.FinishStep(id, 1, "succeeded", []byte(`{"snapshot":1}`))
	db.StartStep(id, 2, "db_import")
	db.FinishStep(id, 2, "failed", nil)
	if err := db.FinishOp(id, "rolled_back", "db_import: boom"); err != nil {
		t.Fatal(err)
	}

	op, err := db.GetOp(id)
	if err != nil || op == nil {
		t.Fatal(err)
	}
	if op.State != "rolled_back" || op.Error != "db_import: boom" || op.FinishedAt.IsZero() ||
		len(op.Steps) != 2 || op.Steps[1].State != "failed" || string(op.Steps[0].Detail) != `{"snapshot":1}` {
		t.Fatalf("op = %+v", op)
	}
	if string(op.Plan) != "[]" || string(op.Request) != `{"db":true}` {
		t.Fatalf("json fields: %s %s", op.Plan, op.Request)
	}
	if missing, _ := db.GetOp(999); missing != nil {
		t.Fatal("missing op found")
	}

	ops, err := db.Ops(10)
	if err != nil || len(ops) != 1 || len(ops[0].Steps) != 2 {
		t.Fatalf("ops = %+v %v", ops, err)
	}
	if empty, _ := open(t).Ops(0); empty == nil || len(empty) != 0 {
		t.Fatal("empty history should be an empty slice")
	}
}

func TestMarkInterrupted(t *testing.T) {
	db := open(t)
	id, _ := db.CreateOp(Op{Name: "a", Kind: "pull", Actor: "cli", State: "running"})
	db.StartStep(id, 1, "db_import")
	db.CreateOp(Op{Name: "b", Kind: "pull", Actor: "cli", State: "succeeded"})
	n, err := db.MarkInterrupted()
	if err != nil || n != 1 {
		t.Fatalf("n=%d err=%v", n, err)
	}
	op, _ := db.GetOp(id)
	if op.State != "interrupted" || op.Steps[0].State != "interrupted" || op.FinishedAt.IsZero() {
		t.Fatalf("op = %+v", op)
	}
}

func TestSnapshots(t *testing.T) {
	db := open(t)
	opID, _ := db.CreateOp(Op{Name: "pull-x", Kind: "pull", Actor: "cli", State: "running"})
	ldb := &LocalDB{Source: "stage", BackupKey: "k", BackupTime: time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC), SHAConfidence: "unknown"}
	id1, err := db.AddSnapshot(Snapshot{Path: "snapshots/1.sql.gz", Bytes: 10, OpID: opID, GitHead: "abc", GitBranch: "main", LocalDB: ldb})
	if err != nil {
		t.Fatal(err)
	}
	id2, _ := db.AddSnapshot(Snapshot{Path: "snapshots/2.sql.gz"})
	db.SetOpSnapshot(opID, id1)

	snaps, err := db.Snapshots()
	if err != nil || len(snaps) != 2 || snaps[0].ID != id2 {
		t.Fatalf("snapshots = %+v %v", snaps, err)
	}
	s1 := snaps[1]
	if s1.OpKind != "pull" || s1.OpName != "pull-x" || s1.GitHead != "abc" || s1.LocalDB == nil || s1.LocalDB.Source != "stage" {
		t.Fatalf("snapshot 1 = %+v", s1)
	}
	if snaps[0].LocalDB != nil || snaps[0].OpKind != "" {
		t.Fatalf("snapshot 2 = %+v", snaps[0])
	}

	if err := db.MarkSnapshotDeleted(id1); err != nil {
		t.Fatal(err)
	}
	if s, _ := db.GetSnapshot(id1); s != nil {
		t.Fatal("deleted snapshot still returned")
	}
	if s, _ := db.GetSnapshot(id2); s == nil {
		t.Fatal("live snapshot missing")
	}
	if snaps, _ := db.Snapshots(); len(snaps) != 1 {
		t.Fatalf("after delete: %d", len(snaps))
	}
	if op, _ := db.GetOp(opID); op.SnapshotID != id1 {
		t.Fatalf("op snapshot = %d", op.SnapshotID)
	}
}
