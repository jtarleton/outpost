package ops

import (
	"compress/gzip"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"github.com/jtarleton/outpost/internal/backup"
	"github.com/jtarleton/outpost/internal/config"
	"github.com/jtarleton/outpost/internal/drupal"
	"github.com/jtarleton/outpost/internal/lock"
	"github.com/jtarleton/outpost/internal/plan"
	"github.com/jtarleton/outpost/internal/probe"
	"github.com/jtarleton/outpost/internal/sqlfilter"
	"github.com/jtarleton/outpost/internal/store"
	"github.com/jtarleton/outpost/internal/target"
)

// Event names.
const (
	EventStep     = "op.step"
	EventProgress = "op.progress"
	EventLog      = "op.log"
	EventFinished = "op.finished"
	EventNote     = "op.note"
)

// StepEvent reports a step starting or ending.
type StepEvent struct {
	Op     string `json:"op"`
	Seq    int    `json:"seq"`
	Step   string `json:"step"`
	State  string `json:"state"` // running | succeeded | failed
	Error  string `json:"error,omitempty"`
	Millis int64  `json:"ms,omitempty"`
}

// ProgressEvent reports bytes moved in a streaming step.
type ProgressEvent struct {
	Op    string `json:"op"`
	Step  string `json:"step"`
	Bytes int64  `json:"bytes"`
	Total int64  `json:"total"`
}

// LogEvent is one line of command output.
type LogEvent struct {
	Op   string `json:"op"`
	Line string `json:"line"`
}

// Preview is a pull's plan without running it.
type Preview struct {
	Request      plan.Request   `json:"request"`
	Plan         plan.Plan      `json:"plan"`
	Refusal      *plan.Refusal  `json:"refusal,omitempty"`
	Backup       *backup.Backup `json:"backup,omitempty"`
	BackupCommit *probe.Pairing `json:"backup_commit,omitempty"`
	DB           *target.DBInfo `json:"local_db_server,omitempty"`
	Code         *CodeTarget    `json:"code,omitempty"`
	Notes        []string       `json:"notes,omitempty"`
}

// gathered is everything preflight found beyond the boolean facts.
type gathered struct {
	src     *config.Source
	store   backup.Store
	backup  *backup.Backup
	pairing *probe.Pairing
	dbinfo  *target.DBInfo
	code    *CodeTarget
	notes   []string
}

func (a *App) lockPath() string { return StatePath(a.Root, "lock") }

// gather runs preflight: every check that can refuse a pull before anything
// changes. It does I/O; the decision it feeds (plan.Build) does not.
func (a *App) gather(ctx context.Context, req plan.Request, busy bool) (plan.Facts, *gathered, error) {
	src, err := a.Cfg.Source(req.Source)
	if err != nil {
		return plan.Facts{}, nil, err
	}
	g := &gathered{src: src}
	f := plan.Facts{
		Busy:             busy,
		IsDDEV:           a.Getenv("IS_DDEV_PROJECT") == "true",
		HasDBLane:        src.DB != nil,
		Production:       src.Production,
		FilesStrategy:    src.Files.Strategy,
		SnapshotsEnabled: a.Cfg.Local.Snapshots.Enabled(),
	}
	if src.DB != nil {
		f.SanitizePolicy, f.AllowRaw = src.DB.Sanitize, src.DB.AllowRaw
	}
	if busy || !f.IsDDEV {
		return f, g, nil // refused regardless; don't touch the network
	}

	if req.DB && src.DB != nil {
		if s := src.DB.SanitizeScript; s != "" && (src.DB.Sanitize != config.SanitizeNone) {
			if _, err := os.Stat(filepath.Join(a.Root, s)); err != nil {
				return f, g, fmt.Errorf("sanitize_script %s: %w", s, err)
			}
		}

		st, err := a.storeFor(ctx, src, g)
		if err != nil {
			g.notes = append(g.notes, "AWS: "+err.Error())
		} else {
			if err := st.Check(ctx, src.DB.Bucket, src.DB.Prefix); err != nil {
				g.notes = append(g.notes, fmt.Sprintf("AWS: s3://%s/%s: %v", src.DB.Bucket, src.DB.Prefix, err))
			} else {
				f.AWSOK = true
			}
		}
		if f.AWSOK {
			b, notes, err := backup.Find(ctx, st, src.DB, req.BackupKey)
			g.notes = append(g.notes, notes...)
			if err != nil {
				g.notes = append(g.notes, err.Error())
			} else {
				f.BackupResolved, g.backup = true, &b
				pair, _, err := a.chain(src).LiveAt(ctx, b.Time, probe.DefaultWindow)
				if err != nil {
					pair = probe.Pairing{At: b.Time, Confidence: probe.ConfidenceUnknown, Reason: err.Error()}
				}
				g.pairing = &pair
			}
		}

		info, err := a.Target.DBInfo(ctx)
		if err != nil {
			g.notes = append(g.notes, "local database: "+err.Error())
		} else {
			g.dbinfo = &info
			f.DBCompatible = info.CollationOK
			if !info.CollationOK {
				g.notes = append(g.notes, fmt.Sprintf("local %s %s rejects utf8mb4_0900_ai_ci: %s", info.Flavor, info.Version, info.CollationErr))
			}
			if exp := a.Cfg.Local.DB.Expect; exp != "" && !strings.HasPrefix(info.Flavor+":"+info.Version, exp) {
				g.notes = append(g.notes, fmt.Sprintf("local.db.expect is %s but the server is %s %s", exp, info.Flavor, info.Version))
			}
		}
	}

	if req.Code {
		a.gatherCode(ctx, req, src, &f, g)
	}

	if req.Files {
		// A files sync needs AWS too; it starts true here only when the DB
		// lane didn't already decide it.
		if !req.DB || src.DB == nil {
			f.AWSOK = true
		}
		if err := a.gatherFiles(ctx, src, &f, g); err != nil {
			return f, g, err
		}
	}
	return f, g, nil
}

// Preview gathers facts and plans a pull without running it. Confirmation is
// assumed, so the plan shows what --yes would do.
func (a *App) Preview(ctx context.Context, req plan.Request) (*Preview, error) {
	req = normalize(req)
	busy := false
	if l, err := lock.TryAcquire(a.lockPath()); errors.Is(err, lock.ErrBusy) {
		busy = true
	} else if err != nil {
		return nil, err
	} else {
		l.Release()
	}
	f, g, err := a.gather(ctx, req, busy)
	if err != nil {
		return nil, err
	}
	confirmed := req
	confirmed.Yes = true
	p, ref := plan.Build(confirmed, f)
	return &Preview{Request: req, Plan: p, Refusal: ref, Backup: g.backup, BackupCommit: g.pairing, DB: g.dbinfo, Code: g.code, Notes: g.notes}, nil
}

// normalize folds flag combinations: --mode match means "and the code".
func normalize(req plan.Request) plan.Request {
	if req.Mode == plan.ModeMatch {
		req.Code = true
	}
	return req
}

// opName is deterministic: the same pull of the same backup is named the
// same, with -2, -3 … for repeats.
func opName(kind, source string, lanes []string, key string) string {
	sum := sha256.Sum256([]byte(source + "|" + strings.Join(lanes, ",") + "|" + key))
	return fmt.Sprintf("%s-%s-%s-%s", kind, source, strings.Join(lanes, "-"), hex.EncodeToString(sum[:])[:8])
}

func lanes(r plan.Request) []string {
	var l []string
	if r.Code {
		l = append(l, "code")
	}
	if r.DB {
		l = append(l, "db")
	}
	if r.Files {
		l = append(l, "files")
	}
	return l
}

// Pull runs a pull end to end. A *plan.Refusal error means nothing changed.
func (a *App) Pull(ctx context.Context, req plan.Request, actor string) (*store.Op, error) {
	req = normalize(req)
	l, err := lock.TryAcquire(a.lockPath())
	busy := errors.Is(err, lock.ErrBusy)
	if err != nil && !busy {
		return nil, err
	}
	defer l.Release()
	if !busy {
		// Holding the lock means nothing else is running: any "running" row
		// is a corpse from a crash.
		if _, err := a.Store.MarkInterrupted(); err != nil {
			return nil, err
		}
	}

	f, g, err := a.gather(ctx, req, busy)
	if err != nil {
		return nil, err
	}
	p, ref := plan.Build(req, f)
	if ref != nil {
		detail, _ := json.Marshal(map[string]any{"request": req, "refusal": ref, "notes": g.notes})
		a.Store.Record(actor, "pull", req.Source, detail)
		return nil, ref
	}
	for _, n := range g.notes {
		a.emit(EventNote, n)
	}

	key := ""
	if g.backup != nil {
		key = g.backup.Key
	}
	name, err := a.Store.UniqueOpName(opName("pull", req.Source, lanes(req), key))
	if err != nil {
		return nil, err
	}
	reqJSON, _ := json.Marshal(req)
	planJSON, _ := json.Marshal(p)
	opID, err := a.createOp(ctx, store.Op{Name: name, Kind: "pull", Source: req.Source, Actor: actor,
		Request: reqJSON, Plan: planJSON, State: string(plan.StateRunning)})
	if err != nil {
		return nil, err
	}

	r := &run{a: a, opID: opID, opName: name, req: req, plan: p, g: g}
	r.log = newLineWriter(func(line string) { a.emit(EventLog, LogEvent{Op: name, Line: line}) }, a.secrets())
	state, errMsg := r.execute(ctx, p.Steps, r.pullStep)

	return a.finishOp(ctx, opID, name, actor, "pull", req.Source, state, errMsg, g)
}

func (a *App) finishOp(ctx context.Context, opID int64, name, actor, kind, target string, state plan.State, errMsg string, g *gathered) (*store.Op, error) {
	if err := a.Store.FinishOp(opID, string(state), errMsg); err != nil {
		return nil, err
	}
	op, err := a.Store.GetOp(opID)
	if err != nil {
		return nil, err
	}
	detail := map[string]any{"op": name, "state": state}
	if errMsg != "" {
		detail["error"] = errMsg
	}
	if g != nil && g.backup != nil {
		detail["backup_key"] = g.backup.Key
	}
	b, _ := json.Marshal(detail)
	a.Store.Record(actor, kind, target, b)
	a.emit(EventFinished, op)
	_ = ctx
	return op, nil
}

// run executes one operation's steps.
type run struct {
	a        *App
	opID     int64
	opName   string
	req      plan.Request
	plan     plan.Plan
	g        *gathered
	log      *lineWriter
	snapshot *store.Snapshot
	stashRef string
}

type stepFunc func(ctx context.Context, step plan.Step) (detail any, err error)

// execute runs steps in order, asking plan.Next what to do after each.
// Every step is recorded before it runs.
func (r *run) execute(ctx context.Context, steps []plan.Step, do stepFunc) (plan.State, string) {
	for i, step := range steps {
		seq := i + 1
		if err := r.a.Store.StartStep(r.opID, seq, string(step)); err != nil {
			return plan.StateFailed, err.Error()
		}
		r.a.emit(EventStep, StepEvent{Op: r.opName, Seq: seq, Step: string(step), State: "running"})

		start := time.Now()
		detail, err := do(ctx, step)
		r.log.Flush()
		outcome, stepState := plan.OK, "succeeded"
		if err != nil {
			outcome, stepState = plan.Failed, "failed"
		}
		db, _ := json.Marshal(detail)
		r.a.Store.FinishStep(r.opID, seq, stepState, db)
		ev := StepEvent{Op: r.opName, Seq: seq, Step: string(step), State: stepState, Millis: time.Since(start).Milliseconds()}
		if err != nil {
			ev.Error = err.Error()
		}
		r.a.emit(EventStep, ev)

		last := i == len(steps)-1
		d := plan.Next(plan.StateRunning, step, outcome, last)
		switch d.Action {
		case plan.Continue:
			continue
		case plan.Finish:
			if err != nil {
				return d.Next, fmt.Sprintf("%s: %v", step, err)
			}
			return d.Next, ""
		case plan.Rollback:
			note := r.rollback(ctx)
			return d.Next, fmt.Sprintf("%s: %v — %s", step, err, note)
		case plan.HoldMaintenance:
			// The import and sanitize succeeded, so the local DB does hold
			// this backup: record it so status tells the truth.
			if r.g != nil && r.g.backup != nil {
				r.recordDB()
			}
			return d.Next, fmt.Sprintf("%s: %v — site left in maintenance mode; fix the cause, run `drush deploy`, then `drush state:set system.maintenance_mode 0`", step, err)
		default:
			return plan.StateFailed, fmt.Sprintf("%s: unexpected decision %s", step, d.Action)
		}
	}
	return plan.StateSucceeded, ""
}

func (r *run) pullStep(ctx context.Context, step plan.Step) (any, error) {
	a := r.a
	switch step {
	case plan.StepSnapshot:
		return r.takeSnapshot(ctx)
	case plan.StepStash:
		return r.stash(ctx)
	case plan.StepCodeFetch:
		return r.codeFetch(ctx)
	case plan.StepCodeCheckout:
		return r.checkout(ctx)
	case plan.StepComposer:
		return r.composer(ctx)
	case plan.StepDBDrop:
		return nil, a.Target.DropAll(ctx)
	case plan.StepDBImport:
		return r.importBackup(ctx)
	case plan.StepMaintenanceOn:
		return nil, a.Target.SetMaintenance(ctx, r.log, true)
	case plan.StepSanitize:
		if err := a.Target.Drush(ctx, r.log, "sql:sanitize"); err != nil {
			return nil, err
		}
		if s := r.g.src.DB.SanitizeScript; s != "" {
			env := []string{"OUTPOST_SOURCE=" + r.g.src.Name, "OUTPOST_BACKUP_KEY=" + r.g.backup.Key,
				"OUTPOST_DOCROOT=" + a.Target.Paths().Docroot}
			if err := a.Target.Exec(ctx, r.log, env, "bash", filepath.Join(a.Root, s)); err != nil {
				return nil, fmt.Errorf("sanitize_script: %w", err)
			}
		}
		return map[string]any{"script": r.g.src.DB.SanitizeScript}, nil
	case plan.StepDrushDeploy:
		r.ensureSettings()
		if err := a.Target.Drush(ctx, r.log, "deploy"); err != nil {
			return nil, err
		}
		r.ensureDashboard(ctx)
		return nil, nil
	case plan.StepMaintenanceOff:
		return nil, a.Target.SetMaintenance(ctx, r.log, false)
	case plan.StepDBRecord:
		return nil, r.recordDB()
	case plan.StepFiles:
		return r.pullFiles(ctx)
	case plan.StepRecord:
		r.stamp(ctx)
		return nil, nil
	}
	return nil, fmt.Errorf("unknown step %s", step)
}

func (r *run) recordDB() error {
	b := r.g.backup
	l := store.LocalDB{
		Source: r.g.src.Name, Bucket: b.Bucket, BackupKey: b.Key, BackupTime: b.Time,
		BackupTimeSrc: string(b.TimeSource), Sanitized: r.plan.Sanitize || b.Sanitized,
		OpID: r.opID, At: r.a.now(),
	}
	if p := r.g.pairing; p != nil {
		l.BackupSHA, l.BackupRelease, l.BackupRef, l.SHAProbe = p.SHA, p.Release, p.Ref, p.Probe
		l.SHAConfidence, l.SHAReason = string(p.Confidence), p.Reason
	}
	return r.a.Store.SetLocalDB(l)
}

// stamp writes a display-only summary into Drupal state. Failure is logged,
// not fatal: Outpost's own record is the SQLite store.
func (r *run) stamp(ctx context.Context) {
	ldb, err := r.a.Store.GetLocalDB()
	if err != nil || ldb == nil {
		return
	}
	v, _ := json.Marshal(map[string]any{
		"op": r.opName, "source": ldb.Source, "backup_key": ldb.BackupKey,
		"backup_time": ldb.BackupTime, "backup_sha": ldb.BackupSHA, "sanitized": ldb.Sanitized, "at": ldb.At,
	})
	if err := r.a.Target.Drush(ctx, r.log, "state:set", "outpost.last_pull", string(v), "--input-format=json"); err != nil {
		r.log.Line("warning: couldn't stamp outpost.last_pull into Drupal state: " + err.Error())
	}
}

// importBackup streams S3 → gunzip → filter → mysql. Nothing touches disk.
func (r *run) importBackup(ctx context.Context) (any, error) {
	b := r.g.backup
	rc, size, err := r.g.store.Open(ctx, b.Bucket, b.Key)
	if err != nil {
		return nil, fmt.Errorf("open s3://%s/%s: %w", b.Bucket, b.Key, err)
	}
	defer rc.Close()

	pr := &progressReader{r: rc, total: size, every: 250 * time.Millisecond, report: func(n, total int64) {
		r.a.emit(EventProgress, ProgressEvent{Op: r.opName, Step: string(plan.StepDBImport), Bytes: n, Total: total})
	}}
	var src io.Reader = pr
	if strings.HasSuffix(b.Key, ".gz") {
		gz, err := gzip.NewReader(pr)
		if err != nil {
			return nil, fmt.Errorf("gunzip: %w", err)
		}
		defer gz.Close()
		src = gz
	}
	stats, err := r.a.importStream(ctx, src)
	pr.final()
	if err != nil {
		return stats, err
	}
	if size > 0 && pr.n != size {
		return stats, fmt.Errorf("read %d of %d bytes", pr.n, size)
	}
	detail := map[string]any{"key": b.Key, "bytes": pr.n, "filter": stats}
	if err := r.checkExtensions(ctx); err != nil {
		return detail, err
	}
	return detail, nil
}

// maxMissingShown caps how many missing extensions the error names.
const maxMissingShown = 8

// checkExtensions fails the import when the imported site enables modules or
// themes this codebase doesn't have, as when the backup is another site's.
// Left in place, such a database can't run drush deploy, and Drupal can't
// even draw its maintenance page; failing here rolls back to the snapshot
// before maintenance mode or Drush are touched.
func (r *run) checkExtensions(ctx context.Context) error {
	data, found, err := r.a.Target.ConfigData(ctx, "core.extension")
	if err != nil {
		r.log.Line("warning: couldn't read core.extension to check modules and themes: " + err.Error())
		return nil
	}
	if !found {
		r.log.Line("note: the backup has no core.extension config; skipped the module and theme check")
		return nil
	}
	ext, err := drupal.ParseCoreExtension(data)
	if err != nil {
		r.log.Line("warning: couldn't check modules and themes: " + err.Error())
		return nil
	}
	avail, err := drupal.Available(r.a.Target.Paths().Docroot)
	if err != nil {
		r.log.Line("warning: couldn't list this codebase's modules and themes: " + err.Error())
		return nil
	}
	missing := ext.Missing(avail)
	if len(missing) == 0 {
		r.log.Line(fmt.Sprintf("checked: this codebase has all %d modules and %d themes the backup enables", len(ext.Modules), len(ext.Themes)))
		return nil
	}
	shown := missing
	more := ""
	if len(shown) > maxMissingShown {
		shown, more = shown[:maxMissingShown], fmt.Sprintf(" and %d more", len(missing)-maxMissingShown)
	}
	return fmt.Errorf("the backup's site enables %d modules or themes this codebase doesn't have (%s%s): it's probably another site's backup, or newer code than is checked out here; pull it into a checkout of that site's code, or pull its code too",
		len(missing), strings.Join(shown, ", "), more)
}

// errImportStopped unblocks the filter if mysql exits before reading all.
var errImportStopped = errors.New("import stopped")

// importStream pipes SQL through the filter into the target. A failure on
// either side fails the import, even if mysql exited 0 on a truncated stream.
func (a *App) importStream(ctx context.Context, src io.Reader) (sqlfilter.Stats, error) {
	pr, pw := io.Pipe()
	var stats sqlfilter.Stats
	var ferr error
	done := make(chan struct{})
	go func() {
		defer close(done)
		stats, ferr = sqlfilter.Copy(pw, src)
		pw.CloseWithError(ferr)
	}()
	ierr := a.Target.Import(ctx, pr)
	pr.CloseWithError(errImportStopped)
	<-done
	switch {
	case errors.Is(ferr, sqlfilter.ErrMultipleDatabases):
		// The filter stopped the stream on purpose; say why rather than
		// whatever mysql made of the cut-off input.
		return stats, ferr
	case ierr != nil:
		return stats, ierr
	case ferr != nil && !errors.Is(ferr, errImportStopped):
		return stats, fmt.Errorf("reading dump: %w", ferr)
	}
	return stats, nil
}

// rollback undoes a failed import: restore the snapshot, or failing that,
// drop everything so no imported (possibly unsanitized) rows remain.
// It ignores cancellation — a Ctrl-C mid-import must still clean up.
func (r *run) rollback(ctx context.Context) string {
	ctx = context.WithoutCancel(ctx)
	note := "no snapshot"
	if s := r.snapshot; s != nil {
		if err := r.a.restore(ctx, s); err == nil {
			r.a.restoreProvenance(s)
			return fmt.Sprintf("restored snapshot %d", s.ID)
		} else {
			note = fmt.Sprintf("restoring snapshot %d failed: %v", s.ID, err)
		}
	}
	if err := r.a.Target.DropAll(ctx); err != nil {
		return note + fmt.Sprintf("; DROPPING TABLES ALSO FAILED: %v — check the local database by hand", err)
	}
	r.a.Store.ClearLocalDB()
	return note + "; all tables dropped"
}

func (a *App) restoreProvenance(s *store.Snapshot) {
	if s.LocalDB != nil {
		a.Store.SetLocalDB(*s.LocalDB)
	} else {
		a.Store.ClearLocalDB()
	}
}

// restore loads a snapshot file into an emptied database.
func (a *App) restore(ctx context.Context, s *store.Snapshot) error {
	f, err := os.Open(StatePath(a.Root, s.Path))
	if err != nil {
		return err
	}
	defer f.Close()
	gz, err := gzip.NewReader(f)
	if err != nil {
		return fmt.Errorf("snapshot %d: %w", s.ID, err)
	}
	defer gz.Close()
	if err := a.Target.DropAll(ctx); err != nil {
		return err
	}
	_, err = a.importStream(ctx, gz)
	return err
}

// takeSnapshot dumps the local DB to .ddev/outpost/snapshots and prunes old
// ones. The file is written under a temporary name and renamed when
// complete, so a half-written snapshot is never offered for undo.
func (r *run) takeSnapshot(ctx context.Context) (any, error) {
	s, err := r.a.snapshot(ctx, r.opID, r.opName)
	if err != nil {
		return nil, err
	}
	r.snapshot = s
	if err := r.a.Store.SetOpSnapshot(r.opID, s.ID); err != nil {
		return nil, err
	}
	pruned := r.a.prune()
	return map[string]any{"snapshot": s.ID, "path": s.Path, "bytes": s.Bytes, "pruned": pruned}, nil
}

func (a *App) snapshot(ctx context.Context, opID int64, opName string) (*store.Snapshot, error) {
	dir := StatePath(a.Root, "snapshots")
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return nil, err
	}
	name := a.now().UTC().Format("20060102T150405Z") + "-" + opName + ".sql.gz"
	final := filepath.Join(dir, name)
	tmp := final + ".partial"

	f, err := os.OpenFile(tmp, os.O_WRONLY|os.O_CREATE|os.O_TRUNC, 0o600)
	if err != nil {
		return nil, err
	}
	cw := &countWriter{w: f}
	gz, _ := gzip.NewWriterLevel(cw, gzip.BestSpeed)
	derr := a.Target.Dump(ctx, gz)
	cerr := gz.Close()
	serr := f.Sync()
	f.Close()
	if err := errors.Join(derr, cerr, serr); err != nil {
		os.Remove(tmp)
		return nil, fmt.Errorf("snapshot: %w", err)
	}
	if err := os.Rename(tmp, final); err != nil {
		os.Remove(tmp)
		return nil, err
	}

	s := store.Snapshot{Path: filepath.Join("snapshots", name), Bytes: cw.n, OpID: opID}
	if gs, err := a.Git.State(ctx); err == nil {
		s.GitHead, s.GitBranch = gs.Head, gs.Branch
	}
	if ldb, err := a.Store.GetLocalDB(); err == nil {
		s.LocalDB = ldb
	}
	id, err := a.Store.AddSnapshot(s)
	if err != nil {
		return nil, err
	}
	s.ID = id
	return &s, nil
}

// prune deletes all but the newest Keep snapshots. Snapshots in protect are
// never deleted: undo passes the one it's about to restore, which may be the
// oldest kept.
func (a *App) prune(protect ...int64) []int64 {
	snaps, err := a.Store.Snapshots()
	if err != nil {
		return nil
	}
	var pruned []int64
	for i, s := range snaps {
		if i < a.Cfg.Local.Snapshots.Keep || slices.Contains(protect, s.ID) {
			continue
		}
		if err := os.Remove(StatePath(a.Root, s.Path)); err != nil && !errors.Is(err, os.ErrNotExist) {
			continue
		}
		if a.Store.MarkSnapshotDeleted(s.ID) == nil {
			pruned = append(pruned, s.ID)
		}
	}
	return pruned
}

type countWriter struct {
	w io.Writer
	n int64
}

func (c *countWriter) Write(p []byte) (int, error) {
	n, err := c.w.Write(p)
	c.n += int64(n)
	return n, err
}

// progressReader counts compressed bytes read and reports at most every
// `every`. Progress is bytes read / Content-Length.
type progressReader struct {
	r      io.Reader
	n      int64
	total  int64
	every  time.Duration
	last   time.Time
	report func(n, total int64)
}

func (p *progressReader) Read(b []byte) (int, error) {
	n, err := p.r.Read(b)
	p.n += int64(n)
	if now := time.Now(); now.Sub(p.last) >= p.every {
		p.last = now
		p.report(p.n, p.total)
	}
	return n, err
}

func (p *progressReader) final() { p.report(p.n, p.total) }

// secrets lists values that must never appear in logs: the env vars the
// config points at, plus the usual credential variables.
func (a *App) secrets() []string {
	names := []string{
		"AWS_SECRET_ACCESS_KEY", "AWS_SESSION_TOKEN", "AWS_ACCESS_KEY_ID", "GITHUB_TOKEN",
		"LIVE_RELAY_PUBLISH_KEY", "LIVE_RELAY_TOKEN_KEY",
	}
	for _, s := range a.Cfg.Sources {
		for _, p := range s.Version {
			if p.TokenEnv != "" {
				names = append(names, p.TokenEnv)
			}
			if p.Auth != nil {
				names = append(names, p.Auth.ValueEnv)
			}
		}
	}
	out := append([]string(nil), a.Redact...)
	for _, n := range names {
		if v := a.Getenv(n); len(v) >= 6 {
			out = append(out, v)
		}
	}
	return out
}
