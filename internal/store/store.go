// Package store is Outpost's local state: one SQLite file at
// .ddev/outpost/state.db, with tiny forward migrations (adapted from
// Stagecoach's store).
package store

import (
	"database/sql"
	_ "embed"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"

	_ "modernc.org/sqlite"
)

//go:embed schema.sql
var schema string

// DB wraps the state database.
type DB struct {
	*sql.DB
}

// Open opens (or creates) the store at path. The pool is capped at one
// connection: SQLite has one writer, and the CLI and daemon never contend
// inside one process.
func Open(path string) (*DB, error) {
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		return nil, fmt.Errorf("create state dir: %w", err)
	}
	db, err := sql.Open("sqlite", path+"?_pragma=busy_timeout(5000)&_pragma=foreign_keys(1)")
	if err != nil {
		return nil, fmt.Errorf("open %s: %w", path, err)
	}
	db.SetMaxOpenConns(1)
	if err := db.Ping(); err != nil {
		db.Close()
		return nil, fmt.Errorf("open %s: %w", path, err)
	}
	if _, err := db.Exec(schema); err != nil {
		db.Close()
		return nil, fmt.Errorf("apply schema: %w", err)
	}
	if err := migrate(db); err != nil {
		db.Close()
		return nil, err
	}
	return &DB{db}, nil
}

// migrations evolve existing tables; each must be safe to re-run.
var migrations = []string{
	`ALTER TABLE local_db ADD COLUMN backup_ref TEXT NOT NULL DEFAULT ''`,
}

func migrate(db *sql.DB) error {
	for _, stmt := range migrations {
		if _, err := db.Exec(stmt); err != nil {
			if strings.Contains(err.Error(), "duplicate column name") {
				continue
			}
			return fmt.Errorf("migrate: %q: %w", stmt, err)
		}
	}
	return nil
}

// timeLayout is how timestamps are stored: RFC 3339 UTC with milliseconds,
// which sorts lexically.
const timeLayout = "2006-01-02T15:04:05.000Z"

func fmtTime(t time.Time) string {
	if t.IsZero() {
		return ""
	}
	return t.UTC().Format(timeLayout)
}

func parseTime(s string) time.Time {
	if s == "" {
		return time.Time{}
	}
	for _, l := range []string{timeLayout, time.RFC3339Nano, "2006-01-02 15:04:05"} {
		if t, err := time.Parse(l, s); err == nil {
			return t.UTC()
		}
	}
	return time.Time{}
}

// AuditEntry is one line of the operation history.
type AuditEntry struct {
	ID     int64           `json:"id"`
	Actor  string          `json:"actor"`
	Action string          `json:"action"`
	Target string          `json:"target"`
	Detail json.RawMessage `json:"detail"`
	At     time.Time       `json:"at"`
}

// Record appends an audit entry. detail is caller-shaped JSON.
func (d *DB) Record(actor, action, target string, detail []byte) error {
	if action == "" {
		return errors.New("audit record: no action")
	}
	if actor == "" {
		actor = "unknown"
	}
	if len(detail) == 0 {
		detail = []byte("{}")
	}
	if !json.Valid(detail) {
		return errors.New("audit record: detail is not JSON")
	}
	_, err := d.Exec(`INSERT INTO audit (actor, action, target, detail) VALUES (?, ?, ?, ?)`,
		actor, action, target, string(detail))
	if err != nil {
		return fmt.Errorf("audit record %s: %w", action, err)
	}
	return nil
}

// History returns recent audit entries, newest first.
func (d *DB) History(limit int) ([]AuditEntry, error) {
	if limit <= 0 {
		limit = 100
	}
	rows, err := d.Query(`SELECT id, actor, action, target, detail, at FROM audit ORDER BY at DESC, id DESC LIMIT ?`, limit)
	if err != nil {
		return nil, fmt.Errorf("read audit log: %w", err)
	}
	defer rows.Close()
	out := []AuditEntry{}
	for rows.Next() {
		var e AuditEntry
		var detail, at string
		if err := rows.Scan(&e.ID, &e.Actor, &e.Action, &e.Target, &detail, &at); err != nil {
			return nil, err
		}
		e.Detail, e.At = json.RawMessage(detail), parseTime(at)
		out = append(out, e)
	}
	return out, rows.Err()
}

// LocalDB is what the local database holds.
type LocalDB struct {
	Source        string    `json:"source"`
	Bucket        string    `json:"bucket,omitempty"`
	BackupKey     string    `json:"backup_key"`
	BackupTime    time.Time `json:"backup_time"`
	BackupTimeSrc string    `json:"backup_time_source,omitempty"`
	BackupSHA     string    `json:"backup_sha,omitempty"`
	BackupRelease string    `json:"backup_release,omitempty"`
	// BackupRef is the branch (or tag) deployed when the backup was taken.
	BackupRef     string    `json:"backup_ref,omitempty"`
	SHAProbe      string    `json:"sha_probe,omitempty"`
	SHAConfidence string    `json:"sha_confidence"`
	SHAReason     string    `json:"sha_reason,omitempty"`
	Sanitized     bool      `json:"sanitized"`
	OpID          int64     `json:"op_id,omitempty"`
	At            time.Time `json:"at"`
}

// SetLocalDB replaces the local DB record.
func (d *DB) SetLocalDB(l LocalDB) error {
	if l.SHAConfidence == "" {
		l.SHAConfidence = "unknown"
	}
	if l.At.IsZero() {
		l.At = time.Now()
	}
	_, err := d.Exec(`
		INSERT INTO local_db (id, source, bucket, backup_key, backup_time, backup_time_src, backup_sha,
			backup_release, backup_ref, sha_probe, sha_confidence, sha_reason, sanitized, op_id, at)
		VALUES (1, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, NULLIF(?, 0), ?)
		ON CONFLICT(id) DO UPDATE SET
			source=excluded.source, bucket=excluded.bucket, backup_key=excluded.backup_key,
			backup_time=excluded.backup_time, backup_time_src=excluded.backup_time_src,
			backup_sha=excluded.backup_sha, backup_release=excluded.backup_release,
			backup_ref=excluded.backup_ref,
			sha_probe=excluded.sha_probe, sha_confidence=excluded.sha_confidence,
			sha_reason=excluded.sha_reason, sanitized=excluded.sanitized,
			op_id=excluded.op_id, at=excluded.at`,
		l.Source, l.Bucket, l.BackupKey, fmtTime(l.BackupTime), l.BackupTimeSrc, l.BackupSHA,
		l.BackupRelease, l.BackupRef, l.SHAProbe, l.SHAConfidence, l.SHAReason, l.Sanitized, l.OpID, fmtTime(l.At))
	if err != nil {
		return fmt.Errorf("record local db: %w", err)
	}
	return nil
}

// GetLocalDB returns the local DB record, or nil if Outpost never pulled one.
func (d *DB) GetLocalDB() (*LocalDB, error) {
	var l LocalDB
	var bt, at string
	var op sql.NullInt64
	err := d.QueryRow(`
		SELECT source, bucket, backup_key, backup_time, backup_time_src, backup_sha, backup_release,
			backup_ref, sha_probe, sha_confidence, sha_reason, sanitized, op_id, at
		FROM local_db WHERE id = 1`).Scan(&l.Source, &l.Bucket, &l.BackupKey, &bt, &l.BackupTimeSrc,
		&l.BackupSHA, &l.BackupRelease, &l.BackupRef, &l.SHAProbe, &l.SHAConfidence, &l.SHAReason, &l.Sanitized, &op, &at)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("read local db: %w", err)
	}
	l.BackupTime, l.At, l.OpID = parseTime(bt), parseTime(at), op.Int64
	return &l, nil
}

// ClearLocalDB forgets the local DB record (e.g. after an undo restores a
// snapshot whose provenance Outpost doesn't know).
func (d *DB) ClearLocalDB() error {
	_, err := d.Exec(`DELETE FROM local_db WHERE id = 1`)
	return err
}

// LocalFiles is what the local files setup reflects.
type LocalFiles struct {
	Source   string    `json:"source"`
	Strategy string    `json:"strategy"`
	Location string    `json:"location,omitempty"`
	Objects  int64     `json:"objects,omitempty"`
	OpID     int64     `json:"op_id,omitempty"`
	At       time.Time `json:"at"`
}

// SetLocalFiles replaces the local files record.
func (d *DB) SetLocalFiles(f LocalFiles) error {
	if f.At.IsZero() {
		f.At = time.Now()
	}
	_, err := d.Exec(`
		INSERT INTO local_files (id, source, strategy, location, objects, op_id, at)
		VALUES (1, ?, ?, ?, ?, NULLIF(?, 0), ?)
		ON CONFLICT(id) DO UPDATE SET source=excluded.source, strategy=excluded.strategy,
			location=excluded.location, objects=excluded.objects, op_id=excluded.op_id, at=excluded.at`,
		f.Source, f.Strategy, f.Location, f.Objects, f.OpID, fmtTime(f.At))
	if err != nil {
		return fmt.Errorf("record local files: %w", err)
	}
	return nil
}

// GetLocalFiles returns the local files record, or nil.
func (d *DB) GetLocalFiles() (*LocalFiles, error) {
	var f LocalFiles
	var at string
	var op sql.NullInt64
	err := d.QueryRow(`SELECT source, strategy, location, objects, op_id, at FROM local_files WHERE id = 1`).
		Scan(&f.Source, &f.Strategy, &f.Location, &f.Objects, &op, &at)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("read local files: %w", err)
	}
	f.At, f.OpID = parseTime(at), op.Int64
	return &f, nil
}

// RunningOp is the minimal view of an in-flight operation for status.
type RunningOp struct {
	ID        int64     `json:"id"`
	Name      string    `json:"name"`
	Kind      string    `json:"kind"`
	Source    string    `json:"source"`
	State     string    `json:"state"`
	Step      string    `json:"step"`
	Actor     string    `json:"actor"`
	StartedAt time.Time `json:"started_at"`
}

// Running returns the operation currently running, if any.
func (d *DB) Running() (*RunningOp, error) {
	var o RunningOp
	var at string
	err := d.QueryRow(`SELECT id, name, kind, source, state, step, actor, started_at FROM ops
		WHERE state = 'running' ORDER BY id DESC LIMIT 1`).
		Scan(&o.ID, &o.Name, &o.Kind, &o.Source, &o.State, &o.Step, &o.Actor, &at)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("read running op: %w", err)
	}
	o.StartedAt = parseTime(at)
	return &o, nil
}
