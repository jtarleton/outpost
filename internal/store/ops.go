package store

import (
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"
)

// Op is one operation's record.
type Op struct {
	ID         int64           `json:"id"`
	Name       string          `json:"name"`
	Kind       string          `json:"kind"`
	Source     string          `json:"source"`
	Actor      string          `json:"actor"`
	Request    json.RawMessage `json:"request"`
	Plan       json.RawMessage `json:"plan"`
	State      string          `json:"state"`
	Step       string          `json:"step"`
	Error      string          `json:"error,omitempty"`
	SnapshotID int64           `json:"snapshot_id,omitempty"`
	StartedAt  time.Time       `json:"started_at"`
	FinishedAt time.Time       `json:"finished_at,omitzero"`
	Steps      []OpStep        `json:"steps,omitempty"`
}

// OpStep is one step's record.
type OpStep struct {
	Seq        int             `json:"seq"`
	Step       string          `json:"step"`
	State      string          `json:"state"`
	Detail     json.RawMessage `json:"detail,omitempty"`
	StartedAt  time.Time       `json:"started_at"`
	FinishedAt time.Time       `json:"finished_at,omitzero"`
}

// UniqueOpName returns base, or base-2, base-3 … if taken. Deterministic for
// a given history.
func (d *DB) UniqueOpName(base string) (string, error) {
	rows, err := d.Query(`SELECT name FROM ops WHERE name = ? OR name LIKE ? ESCAPE '\'`,
		base, strings.NewReplacer(`\`, `\\`, `%`, `\%`, `_`, `\_`).Replace(base)+"-%")
	if err != nil {
		return "", err
	}
	defer rows.Close()
	taken := map[string]bool{}
	for rows.Next() {
		var n string
		if err := rows.Scan(&n); err != nil {
			return "", err
		}
		taken[n] = true
	}
	if !taken[base] {
		return base, nil
	}
	for i := 2; ; i++ {
		if n := fmt.Sprintf("%s-%d", base, i); !taken[n] {
			return n, nil
		}
	}
}

// CreateOp writes the op row before anything runs.
func (d *DB) CreateOp(o Op) (int64, error) {
	if len(o.Request) == 0 {
		o.Request = json.RawMessage("{}")
	}
	if len(o.Plan) == 0 {
		o.Plan = json.RawMessage("[]")
	}
	res, err := d.Exec(`INSERT INTO ops (name, kind, source, actor, request, plan, state) VALUES (?, ?, ?, ?, ?, ?, ?)`,
		o.Name, o.Kind, o.Source, o.Actor, string(o.Request), string(o.Plan), o.State)
	if err != nil {
		return 0, fmt.Errorf("create op %s: %w", o.Name, err)
	}
	return res.LastInsertId()
}

// StartStep records a step as running and points the op at it.
func (d *DB) StartStep(opID int64, seq int, step string) error {
	tx, err := d.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if _, err := tx.Exec(`INSERT INTO op_steps (op_id, seq, step, state) VALUES (?, ?, ?, 'running')`, opID, seq, step); err != nil {
		return fmt.Errorf("start step %s: %w", step, err)
	}
	if _, err := tx.Exec(`UPDATE ops SET step = ? WHERE id = ?`, step, opID); err != nil {
		return err
	}
	return tx.Commit()
}

// FinishStep records a step's outcome.
func (d *DB) FinishStep(opID int64, seq int, state string, detail []byte) error {
	if len(detail) == 0 {
		detail = []byte("{}")
	}
	_, err := d.Exec(`UPDATE op_steps SET state = ?, detail = ?, finished_at = ? WHERE op_id = ? AND seq = ?`,
		state, string(detail), fmtTime(time.Now()), opID, seq)
	return err
}

// SetOpSnapshot links the op to its pre-pull snapshot.
func (d *DB) SetOpSnapshot(opID, snapID int64) error {
	_, err := d.Exec(`UPDATE ops SET snapshot_id = ? WHERE id = ?`, snapID, opID)
	return err
}

// FinishOp records the op's final state.
func (d *DB) FinishOp(opID int64, state, errMsg string) error {
	_, err := d.Exec(`UPDATE ops SET state = ?, error = ?, finished_at = ? WHERE id = ?`,
		state, errMsg, fmtTime(time.Now()), opID)
	return err
}

// MarkInterrupted closes ops left running by a dead process. Only call it
// while holding the operation lock: then nothing else can be running.
func (d *DB) MarkInterrupted() (int64, error) {
	now := fmtTime(time.Now())
	if _, err := d.Exec(`UPDATE op_steps SET state = 'interrupted', finished_at = ? WHERE state = 'running'`, now); err != nil {
		return 0, err
	}
	res, err := d.Exec(`UPDATE ops SET state = 'interrupted', error = 'process exited mid-operation', finished_at = ?
		WHERE state = 'running'`, now)
	if err != nil {
		return 0, err
	}
	return res.RowsAffected()
}

const opColumns = `id, name, kind, source, actor, request, plan, state, step, error, snapshot_id, started_at, finished_at`

func scanOp(sc interface{ Scan(...any) error }) (Op, error) {
	var o Op
	var req, plan, started string
	var finished sql.NullString
	var snap sql.NullInt64
	err := sc.Scan(&o.ID, &o.Name, &o.Kind, &o.Source, &o.Actor, &req, &plan, &o.State, &o.Step, &o.Error, &snap, &started, &finished)
	if err != nil {
		return o, err
	}
	o.Request, o.Plan = json.RawMessage(req), json.RawMessage(plan)
	o.SnapshotID = snap.Int64
	o.StartedAt, o.FinishedAt = parseTime(started), parseTime(finished.String)
	return o, nil
}

// GetOp returns one op with its steps.
func (d *DB) GetOp(id int64) (*Op, error) {
	o, err := scanOp(d.QueryRow(`SELECT `+opColumns+` FROM ops WHERE id = ?`, id))
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	if o.Steps, err = d.steps(o.ID); err != nil {
		return nil, err
	}
	return &o, nil
}

func (d *DB) steps(opID int64) ([]OpStep, error) {
	rows, err := d.Query(`SELECT seq, step, state, detail, started_at, finished_at FROM op_steps WHERE op_id = ? ORDER BY seq`, opID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []OpStep
	for rows.Next() {
		var s OpStep
		var detail, started string
		var finished sql.NullString
		if err := rows.Scan(&s.Seq, &s.Step, &s.State, &detail, &started, &finished); err != nil {
			return nil, err
		}
		s.Detail = json.RawMessage(detail)
		s.StartedAt, s.FinishedAt = parseTime(started), parseTime(finished.String)
		out = append(out, s)
	}
	return out, rows.Err()
}

// Ops returns recent ops, newest first, with steps.
func (d *DB) Ops(limit int) ([]Op, error) {
	if limit <= 0 {
		limit = 50
	}
	rows, err := d.Query(`SELECT `+opColumns+` FROM ops ORDER BY id DESC LIMIT ?`, limit)
	if err != nil {
		return nil, err
	}
	var out []Op
	for rows.Next() {
		o, err := scanOp(rows)
		if err != nil {
			rows.Close()
			return nil, err
		}
		out = append(out, o)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return nil, err
	}
	for i := range out {
		if out[i].Steps, err = d.steps(out[i].ID); err != nil {
			return nil, err
		}
	}
	if out == nil {
		out = []Op{}
	}
	return out, nil
}

// Snapshot is one pre-pull dump on disk.
type Snapshot struct {
	ID        int64     `json:"id"`
	Path      string    `json:"path"` // relative to the state dir
	Bytes     int64     `json:"bytes"`
	OpID      int64     `json:"op_id,omitempty"`
	OpKind    string    `json:"op_kind,omitempty"`
	OpName    string    `json:"op_name,omitempty"`
	GitHead   string    `json:"git_head,omitempty"`
	GitBranch string    `json:"git_branch,omitempty"`
	LocalDB   *LocalDB  `json:"local_db,omitempty"`
	CreatedAt time.Time `json:"created_at"`
}

// AddSnapshot records a snapshot file.
func (d *DB) AddSnapshot(s Snapshot) (int64, error) {
	var ldb any
	if s.LocalDB != nil {
		b, err := json.Marshal(s.LocalDB)
		if err != nil {
			return 0, err
		}
		ldb = string(b)
	}
	res, err := d.Exec(`INSERT INTO snapshots (path, bytes, op_id, git_head, git_branch, local_db) VALUES (?, ?, NULLIF(?, 0), ?, ?, ?)`,
		s.Path, s.Bytes, s.OpID, s.GitHead, s.GitBranch, ldb)
	if err != nil {
		return 0, fmt.Errorf("record snapshot: %w", err)
	}
	return res.LastInsertId()
}

const snapColumns = `s.id, s.path, s.bytes, s.op_id, COALESCE(o.kind, ''), COALESCE(o.name, ''), s.git_head, s.git_branch, s.local_db, s.created_at`

func scanSnapshot(sc interface{ Scan(...any) error }) (Snapshot, error) {
	var s Snapshot
	var op sql.NullInt64
	var ldb sql.NullString
	var created string
	if err := sc.Scan(&s.ID, &s.Path, &s.Bytes, &op, &s.OpKind, &s.OpName, &s.GitHead, &s.GitBranch, &ldb, &created); err != nil {
		return s, err
	}
	s.OpID, s.CreatedAt = op.Int64, parseTime(created)
	if ldb.Valid && ldb.String != "" {
		var l LocalDB
		if err := json.Unmarshal([]byte(ldb.String), &l); err == nil {
			s.LocalDB = &l
		}
	}
	return s, nil
}

// Snapshots lists live (not pruned) snapshots, newest first.
func (d *DB) Snapshots() ([]Snapshot, error) {
	rows, err := d.Query(`SELECT ` + snapColumns + ` FROM snapshots s LEFT JOIN ops o ON o.id = s.op_id
		WHERE s.deleted_at IS NULL ORDER BY s.id DESC`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []Snapshot{}
	for rows.Next() {
		s, err := scanSnapshot(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, s)
	}
	return out, rows.Err()
}

// GetSnapshot returns a live snapshot by id.
func (d *DB) GetSnapshot(id int64) (*Snapshot, error) {
	s, err := scanSnapshot(d.QueryRow(`SELECT `+snapColumns+` FROM snapshots s LEFT JOIN ops o ON o.id = s.op_id
		WHERE s.id = ? AND s.deleted_at IS NULL`, id))
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	return &s, nil
}

// MarkSnapshotDeleted records that a snapshot's file was pruned.
func (d *DB) MarkSnapshotDeleted(id int64) error {
	_, err := d.Exec(`UPDATE snapshots SET deleted_at = ? WHERE id = ?`, fmtTime(time.Now()), id)
	return err
}
