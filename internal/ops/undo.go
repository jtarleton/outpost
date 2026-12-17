package ops

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"

	"github.com/jtarleton/outpost/internal/gitx"
	"github.com/jtarleton/outpost/internal/lock"
	"github.com/jtarleton/outpost/internal/plan"
	"github.com/jtarleton/outpost/internal/store"
)

// Undo step names (an undo isn't planned by plan.Build: its sequence is fixed).
const (
	undoSafety  plan.Step = plan.StepSnapshot
	undoRestore plan.Step = plan.StepRestore
	undoRecord  plan.Step = plan.StepDBRecord
)

// UndoOptions selects what to restore.
type UndoOptions struct {
	SnapshotID int64 // 0: the snapshot taken by the most recent pull
	Yes        bool
}

// ErrNoSnapshot means there's nothing to undo to.
var ErrNoSnapshot = errors.New("no snapshot to restore")

// Undo restores a snapshot. It first snapshots the current DB (when
// snapshots are enabled), so an undo can itself be undone with
// `undo --snapshot <id>` — and so a restore that fails halfway is rolled
// back to that safety snapshot automatically.
func (a *App) Undo(ctx context.Context, opts UndoOptions, actor string) (*store.Op, error) {
	l, err := a.exclusive()
	if err != nil {
		return nil, err
	}
	defer l.Release()

	snap, err := a.undoTarget(opts.SnapshotID)
	if err != nil {
		return nil, err
	}
	if !opts.Yes {
		return nil, &plan.Refusal{Code: plan.RefuseConfirm,
			Message: fmt.Sprintf("this replaces the local database with snapshot %d (%s); confirm with --yes", snap.ID, snap.CreatedAt.Format("2006-01-02 15:04 UTC"))}
	}

	steps := []plan.Step{undoRestore, undoRecord}
	if a.Cfg.Local.Snapshots.Enabled() {
		steps = append([]plan.Step{undoSafety}, steps...)
	}
	name, err := a.Store.UniqueOpName(fmt.Sprintf("undo-snapshot-%d", snap.ID))
	if err != nil {
		return nil, err
	}
	reqJSON, _ := json.Marshal(map[string]any{"snapshot_id": snap.ID})
	planJSON, _ := json.Marshal(map[string]any{"steps": steps})
	opID, err := a.createOp(ctx, store.Op{Name: name, Kind: "undo", Actor: actor,
		Request: reqJSON, Plan: planJSON, State: string(plan.StateRunning)})
	if err != nil {
		return nil, err
	}

	r := &run{a: a, opID: opID, opName: name}
	r.log = newLineWriter(func(line string) { a.emit(EventLog, LogEvent{Op: name, Line: line}) }, a.secrets())
	state, errMsg := r.execute(ctx, steps, func(ctx context.Context, step plan.Step) (any, error) {
		switch step {
		case undoSafety:
			s, err := a.snapshot(ctx, opID, name)
			if err != nil {
				return nil, err
			}
			r.snapshot = s // rollback target if the restore fails
			a.Store.SetOpSnapshot(opID, s.ID)
			return map[string]any{"snapshot": s.ID, "pruned": a.prune(snap.ID)}, nil
		case undoRestore:
			if err := a.restore(ctx, snap); err != nil {
				return nil, err
			}
			return map[string]any{"restored": snap.ID}, nil
		case undoRecord:
			a.restoreProvenance(snap)
			return nil, nil
		}
		return nil, fmt.Errorf("unknown undo step %s", step)
	})
	return a.finishOp(ctx, opID, name, actor, "undo", fmt.Sprint(snap.ID), state, errMsg, nil)
}

// undoTarget picks the snapshot: by id, or the one the latest pull took.
func (a *App) undoTarget(id int64) (*store.Snapshot, error) {
	if id != 0 {
		s, err := a.Store.GetSnapshot(id)
		if err != nil {
			return nil, err
		}
		if s == nil {
			return nil, fmt.Errorf("%w: snapshot %d doesn't exist or was pruned", ErrNoSnapshot, id)
		}
		return s, nil
	}
	snaps, err := a.Store.Snapshots()
	if err != nil {
		return nil, err
	}
	for i := range snaps {
		if snaps[i].OpKind == "pull" {
			return &snaps[i], nil
		}
	}
	return nil, ErrNoSnapshot
}

// History is the operation log.
func (a *App) History(limit int) ([]store.Op, error) { return a.Store.Ops(limit) }

// Snapshots lists restorable snapshots.
func (a *App) Snapshots() ([]store.Snapshot, error) { return a.Store.Snapshots() }

// UndoCode puts the code back where the most recent code pull found it: the
// previous branch (or detached commit), then composer install. Stashed
// changes are not re-applied automatically, since that can conflict; the
// note says how.
func (a *App) UndoCode(ctx context.Context, yes bool, actor string) (*store.Op, error) {
	l, err := a.exclusive()
	if err != nil {
		return nil, err
	}
	defer l.Release()

	d, pullID, err := a.lastCheckout()
	if err != nil {
		return nil, err
	}
	if d == nil {
		return nil, ErrNoCheckout
	}
	st, err := a.Git.State(ctx)
	if err != nil {
		return nil, err
	}
	if st.Dirty {
		return nil, &plan.Refusal{Code: plan.RefuseDirtyTree, Message: "working tree has uncommitted changes; commit or stash them first"}
	}
	back := d.PreviousBranch
	if back == "" {
		back = gitx.Short(d.PreviousHead) + " (detached)"
	}
	if !yes {
		return nil, &plan.Refusal{Code: plan.RefuseConfirm,
			Message: fmt.Sprintf("this checks out %s again (before pull op %d); confirm with --yes", back, pullID)}
	}

	steps := []plan.Step{plan.StepCodeCheckout, plan.StepComposer}
	name, err := a.Store.UniqueOpName(fmt.Sprintf("undo-code-%d", pullID))
	if err != nil {
		return nil, err
	}
	reqJSON, _ := json.Marshal(map[string]any{"code": true, "pull_op": pullID})
	planJSON, _ := json.Marshal(map[string]any{"steps": steps})
	opID, err := a.createOp(ctx, store.Op{Name: name, Kind: "undo", Actor: actor,
		Request: reqJSON, Plan: planJSON, State: string(plan.StateRunning)})
	if err != nil {
		return nil, err
	}
	r := &run{a: a, opID: opID, opName: name}
	r.log = newLineWriter(func(line string) { a.emit(EventLog, LogEvent{Op: name, Line: line}) }, a.secrets())
	state, errMsg := r.execute(ctx, steps, func(ctx context.Context, step plan.Step) (any, error) {
		switch step {
		case plan.StepCodeCheckout:
			if d.PreviousBranch != "" {
				return map[string]any{"branch": d.PreviousBranch}, a.Git.CheckoutExisting(ctx, d.PreviousBranch)
			}
			return map[string]any{"sha": d.PreviousHead}, a.Git.CheckoutDetached(ctx, d.PreviousHead)
		case plan.StepComposer:
			return r.composer(ctx)
		}
		return nil, fmt.Errorf("unknown undo step %s", step)
	})
	if state == plan.StateSucceeded && d.Stash != "" {
		a.emit(EventNote, fmt.Sprintf("changes stashed before that pull: `git stash apply %s`", gitx.Short(d.Stash)))
	}
	return a.finishOp(ctx, opID, name, actor, "undo", "code", state, errMsg, nil)
}

// exclusive is how an undo starts: refuse outside DDEV, take the operation
// lock (refusing if another operation holds it), and mark any "running"
// rows a crash left behind as interrupted, since holding the lock proves
// they aren't running.
func (a *App) exclusive() (*lock.Lock, error) {
	if a.Getenv("IS_DDEV_PROJECT") != "true" {
		return nil, &plan.Refusal{Code: plan.RefuseNotDDEV, Message: "Outpost only runs inside a DDEV project"}
	}
	l, err := lock.TryAcquire(a.lockPath())
	if errors.Is(err, lock.ErrBusy) {
		return nil, &plan.Refusal{Code: plan.RefuseBusy, Message: "another Outpost operation is running"}
	} else if err != nil {
		return nil, err
	}
	if _, err := a.Store.MarkInterrupted(); err != nil {
		l.Release()
		return nil, err
	}
	return l, nil
}

// ErrNoCheckout means no code pull has run.
var ErrNoCheckout = errors.New("no code pull to undo")

// Recover marks operations a crashed process left "running" as interrupted.
// It does nothing while another process holds the lock (that op is live).
// The daemon calls it at startup; pulls and undos also do it themselves.
func (a *App) Recover() (int64, error) {
	l, err := lock.TryAcquire(a.lockPath())
	if errors.Is(err, lock.ErrBusy) {
		return 0, nil
	} else if err != nil {
		return 0, err
	}
	defer l.Release()
	return a.Store.MarkInterrupted()
}
