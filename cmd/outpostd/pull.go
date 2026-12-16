package main

import (
	"bufio"
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"strings"
	"sync"
	"time"

	"github.com/jtarleton/outpost/internal/gitx"
	"github.com/jtarleton/outpost/internal/ops"
	"github.com/jtarleton/outpost/internal/plan"
	"github.com/jtarleton/outpost/internal/store"
)

func runPull(ctx context.Context, app *ops.App, args []string, d deps) int {
	fs := flag.NewFlagSet("pull", flag.ContinueOnError)
	fs.SetOutput(d.stderr)
	from := fs.String("from", "", "source to pull from (required)")
	db := fs.Bool("db", false, "pull the database")
	files := fs.Bool("files", false, "pull files")
	code := fs.Bool("code", false, "check out the source's commit")
	mode := fs.String("mode", "", "match | data-only")
	key := fs.String("backup", "", "backup key or file name (default: latest)")
	sha := fs.String("sha", "", "commit to check out, overriding the version probes")
	noSanitize := fs.Bool("no-sanitize", false, "skip sanitizing (only where the source makes it optional)")
	allowIncompat := fs.Bool("allow-incompatible-db", false, "import even if the local server rejects the source's collations")
	stash := fs.Bool("stash", false, "stash uncommitted changes before a code pull")
	yes := fs.Bool("yes", false, "don't ask for confirmation")
	dry := fs.Bool("dry-run", false, "show the plan and stop")
	if err := fs.Parse(args); err != nil {
		return 2
	}
	if *from == "" {
		fmt.Fprintln(d.stderr, "pull: --from is required")
		return 2
	}
	req := plan.Request{
		Source: *from, DB: *db, Files: *files, Code: *code, Mode: plan.Mode(*mode),
		BackupKey: *key, SHA: *sha, Yes: *yes, Stash: *stash, AllowIncompatibleDB: *allowIncompat,
	}
	if *noSanitize {
		f := false
		req.Sanitize = &f
	}
	switch req.Mode {
	case plan.ModeDefault, plan.ModeMatch, plan.ModeDataOnly:
	default:
		fmt.Fprintf(d.stderr, "pull: --mode must be match or data-only\n")
		return 2
	}

	if *dry || (!req.Yes && d.interactive) {
		pv, err := app.Preview(ctx, req)
		if err != nil {
			fmt.Fprintln(d.stderr, err)
			return 1
		}
		renderPreview(d.stdout, pv)
		if pv.Refusal != nil {
			return 1
		}
		if *dry {
			return 0
		}
		if !confirm(d, "Proceed?") {
			fmt.Fprintln(d.stderr, "aborted")
			return 1
		}
		req.Yes = true
	}

	p := newPrinter(d.stderr)
	app.Emit = p.emit
	op, err := app.Pull(ctx, req, "cli")
	p.done()
	return reportOp(d, op, err)
}

func runUndo(ctx context.Context, app *ops.App, args []string, d deps) int {
	fs := flag.NewFlagSet("undo", flag.ContinueOnError)
	fs.SetOutput(d.stderr)
	id := fs.Int64("snapshot", 0, "snapshot id (default: the one the last pull took)")
	code := fs.Bool("code", false, "check out the branch the last code pull left")
	db := fs.Bool("db", false, "restore the database (the default unless --code)")
	yes := fs.Bool("yes", false, "don't ask for confirmation")
	if err := fs.Parse(args); err != nil {
		return 2
	}
	if *code {
		if rc := runUndoCode(ctx, app, *yes, d); rc != 0 || !*db {
			return rc
		}
	}
	opts := ops.UndoOptions{SnapshotID: *id, Yes: *yes}
	if !opts.Yes && d.interactive {
		// Ask Undo to describe the target via its confirm refusal.
		_, err := app.Undo(ctx, opts, "cli")
		var ref *plan.Refusal
		if !errors.As(err, &ref) || ref.Code != plan.RefuseConfirm {
			return reportOp(d, nil, err)
		}
		fmt.Fprintln(d.stdout, strings.TrimSuffix(ref.Message, "; confirm with --yes"))
		if !confirm(d, "Proceed?") {
			fmt.Fprintln(d.stderr, "aborted")
			return 1
		}
		opts.Yes = true
	}
	p := newPrinter(d.stderr)
	app.Emit = p.emit
	op, err := app.Undo(ctx, opts, "cli")
	p.done()
	return reportOp(d, op, err)
}

func runUndoCode(ctx context.Context, app *ops.App, yes bool, d deps) int {
	if !yes && d.interactive {
		_, err := app.UndoCode(ctx, false, "cli")
		var ref *plan.Refusal
		if !errors.As(err, &ref) || ref.Code != plan.RefuseConfirm {
			return reportOp(d, nil, err)
		}
		fmt.Fprintln(d.stdout, strings.TrimSuffix(ref.Message, "; confirm with --yes"))
		if !confirm(d, "Proceed?") {
			fmt.Fprintln(d.stderr, "aborted")
			return 1
		}
		yes = true
	}
	p := newPrinter(d.stderr)
	app.Emit = p.emit
	op, err := app.UndoCode(ctx, yes, "cli")
	p.done()
	return reportOp(d, op, err)
}

func runSnapshots(app *ops.App, args []string, d deps) int {
	fs := flag.NewFlagSet("snapshots", flag.ContinueOnError)
	fs.SetOutput(d.stderr)
	asJSON := fs.Bool("json", false, "print JSON")
	if err := fs.Parse(args); err != nil {
		return 2
	}
	snaps, err := app.Snapshots()
	if err != nil {
		fmt.Fprintln(d.stderr, err)
		return 1
	}
	if *asJSON {
		return writeJSON(d.stdout, snaps)
	}
	if len(snaps) == 0 {
		fmt.Fprintln(d.stdout, "no snapshots")
		return 0
	}
	for _, s := range snaps {
		holds := "unknown provenance"
		if s.LocalDB != nil {
			holds = s.LocalDB.Source + " " + ts(s.LocalDB.BackupTime)
		}
		fmt.Fprintf(d.stdout, "%4d  %s  %9s  before %-6s %s  (holds: %s; code %s)\n",
			s.ID, ts(s.CreatedAt), humanBytes(s.Bytes), s.OpKind, s.OpName, holds, gitx.Short(s.GitHead))
	}
	return 0
}

func runHistory(app *ops.App, args []string, d deps) int {
	fs := flag.NewFlagSet("history", flag.ContinueOnError)
	fs.SetOutput(d.stderr)
	asJSON := fs.Bool("json", false, "print JSON")
	limit := fs.Int("limit", 20, "how many")
	if err := fs.Parse(args); err != nil {
		return 2
	}
	h, err := app.History(*limit)
	if err != nil {
		fmt.Fprintln(d.stderr, err)
		return 1
	}
	if *asJSON {
		return writeJSON(d.stdout, h)
	}
	if len(h) == 0 {
		fmt.Fprintln(d.stdout, "no operations yet")
		return 0
	}
	for _, o := range h {
		dur := ""
		if !o.FinishedAt.IsZero() {
			dur = o.FinishedAt.Sub(o.StartedAt).Round(time.Second).String()
		}
		fmt.Fprintf(d.stdout, "%s  %-16s %-40s %-4s %6s\n", ts(o.StartedAt), o.State, o.Name, o.Actor, dur)
		if o.Error != "" {
			fmt.Fprintf(d.stdout, "      %s\n", o.Error)
		}
	}
	return 0
}

func renderPreview(w io.Writer, pv *ops.Preview) {
	r := pv.Request
	fmt.Fprintf(w, "Pull from %s\n", r.Source)
	if b := pv.Backup; b != nil {
		fmt.Fprintf(w, "  backup   %s · %s (%s) · %s", b.Key, ts(b.Time), b.TimeSource, humanBytes(b.Size))
		if b.Sanitized {
			fmt.Fprint(w, " · pre-sanitized")
		}
		fmt.Fprintln(w)
	}
	if p := pv.BackupCommit; p != nil {
		if p.SHA != "" {
			fmt.Fprintf(w, "  commit   %s (%s)\n", commitLabel(p.Release, p.SHA), p.Confidence)
		} else {
			fmt.Fprintf(w, "  commit   unknown (%s)\n", p.Reason)
		}
	}
	if db := pv.DB; db != nil {
		fmt.Fprintf(w, "  local    %s %s\n", db.Flavor, db.Version)
	}
	if c := pv.Code; c != nil {
		where := "detached"
		if c.Branch != "" {
			where = "branch " + c.Branch
		}
		fmt.Fprintf(w, "  code     %s (%s) → %s\n", commitLabel(c.Release, c.SHA), c.From, where)
	}
	for _, n := range pv.Notes {
		fmt.Fprintf(w, "  note     %s\n", n)
	}
	if pv.Refusal != nil {
		fmt.Fprintf(w, "\nRefused (%s): %s\n", pv.Refusal.Code, pv.Refusal.Message)
		return
	}
	steps := make([]string, len(pv.Plan.Steps))
	for i, s := range pv.Plan.Steps {
		steps[i] = string(s)
	}
	fmt.Fprintf(w, "  steps    %s\n", strings.Join(steps, " → "))
}

func confirm(d deps, prompt string) bool {
	fmt.Fprintf(d.stderr, "%s [y/N] ", prompt)
	line, _ := bufio.NewReader(d.stdin).ReadString('\n')
	switch strings.ToLower(strings.TrimSpace(line)) {
	case "y", "yes":
		return true
	}
	return false
}

func reportOp(d deps, op *store.Op, err error) int {
	var ref *plan.Refusal
	switch {
	case errors.As(err, &ref):
		fmt.Fprintf(d.stderr, "refused (%s): %s\n", ref.Code, ref.Message)
		return 1
	case err != nil:
		fmt.Fprintln(d.stderr, err)
		return 1
	}
	fmt.Fprintf(d.stdout, "%s: %s\n", op.Name, op.State)
	if op.Error != "" {
		fmt.Fprintf(d.stdout, "  %s\n", op.Error)
	}
	if op.State != string(plan.StateSucceeded) {
		if op.SnapshotID != 0 && op.State != string(plan.StateRolledBack) {
			fmt.Fprintf(d.stdout, "  `outpostd undo` restores snapshot %d\n", op.SnapshotID)
		}
		return 1
	}
	return 0
}

// printer renders op events for a terminal.
type printer struct {
	mu       sync.Mutex
	w        io.Writer
	progress bool // a \r progress line is showing
}

func newPrinter(w io.Writer) *printer { return &printer{w: w} }

func (p *printer) clear() {
	if p.progress {
		fmt.Fprint(p.w, "\r\033[K")
		p.progress = false
	}
}

func (p *printer) emit(name string, data any) {
	p.mu.Lock()
	defer p.mu.Unlock()
	switch ev := data.(type) {
	case ops.StepEvent:
		p.clear()
		switch ev.State {
		case "running":
			fmt.Fprintf(p.w, "→ %s\n", ev.Step)
		case "succeeded":
			fmt.Fprintf(p.w, "✓ %s (%s)\n", ev.Step, (time.Duration(ev.Millis) * time.Millisecond).Round(100*time.Millisecond))
		default:
			fmt.Fprintf(p.w, "✗ %s: %s\n", ev.Step, ev.Error)
		}
	case ops.ProgressEvent:
		pct := 0.0
		if ev.Total > 0 {
			pct = 100 * float64(ev.Bytes) / float64(ev.Total)
		}
		fmt.Fprintf(p.w, "\r\033[K  %5.1f%%  %s / %s", pct, humanBytes(ev.Bytes), humanBytes(ev.Total))
		p.progress = true
	case ops.LogEvent:
		p.clear()
		fmt.Fprintf(p.w, "  │ %s\n", ev.Line)
	case string:
		if name == ops.EventNote {
			p.clear()
			fmt.Fprintf(p.w, "  note: %s\n", ev)
		}
	}
}

func (p *printer) done() {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.clear()
}

func isTerminal(f *os.File) bool {
	fi, err := f.Stat()
	return err == nil && fi.Mode()&os.ModeCharDevice != 0
}
