package ops

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/jtarleton/outpost/internal/config"
	"github.com/jtarleton/outpost/internal/gitx"
	"github.com/jtarleton/outpost/internal/plan"
)

// withRemote gives the fixture an "origin" holding all its commits, and
// keeps Outpost's state dir out of git status on every commit.
func withRemote(t *testing.T, f *fixture) string {
	t.Helper()
	bare := filepath.Join(t.TempDir(), "origin.git")
	gitRun(t, f.root, "clone", "-q", "--bare", f.root, bare)
	gitRun(t, f.root, "remote", "add", "origin", bare)
	os.WriteFile(filepath.Join(f.root, ".git", "info", "exclude"), []byte(".ddev/outpost/\n"), 0o644)
	return bare
}

func head(t *testing.T, f *fixture) (string, string) {
	t.Helper()
	st, err := f.app.Git.State(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	return st.Branch, st.Head
}

func TestPullCodeAndDBMatch(t *testing.T) {
	f := newFixture(t)
	withRemote(t, f)
	req := plan.Request{Source: "prod", DB: true, Mode: plan.ModeMatch, Yes: true}

	pv, err := f.app.Preview(context.Background(), req)
	if err != nil {
		t.Fatal(err)
	}
	if pv.Code == nil || pv.Code.SHA != f.commits[1] || pv.Code.From != "backup" || pv.Code.Branch != "outpost/prod-"+gitx.Short(f.commits[1]) {
		t.Fatalf("preview code = %+v (notes %v)", pv.Code, pv.Notes)
	}

	op, err := f.app.Pull(context.Background(), req, "cli")
	if err != nil {
		t.Fatal(err)
	}
	if op.State != string(plan.StateSucceeded) {
		t.Fatalf("op = %s %q %s", op.State, op.Error, stepStates(op))
	}
	if !strings.HasPrefix(stepStates(op), "snapshot=succeeded code_fetch=succeeded code_checkout=succeeded composer=succeeded db_drop=succeeded") {
		t.Fatalf("steps = %s", stepStates(op))
	}
	if !strings.Contains(op.Name, "-code-db-") {
		t.Fatalf("name = %s", op.Name)
	}
	branch, sha := head(t, f)
	if branch != "outpost/prod-"+gitx.Short(f.commits[1]) || sha != f.commits[1] {
		t.Fatalf("checked out %s @ %s", branch, sha)
	}
	// Code and DB now agree: no mismatch warning.
	st, _ := f.app.Status(context.Background())
	for _, w := range st.Warnings {
		if w.Code == WarnCodeDBMismatch {
			t.Fatalf("mismatch after match pull: %+v", w)
		}
	}
	// No composer.json, no composer.
	for _, e := range f.db.execs {
		if strings.HasPrefix(e, "composer") {
			t.Fatal("composer ran without composer.json")
		}
	}

	// undo --code returns to main.
	if _, err := f.app.UndoCode(context.Background(), false, "cli"); refusalCode(err) != plan.RefuseConfirm {
		t.Fatalf("undo --code without --yes: %v", err)
	}
	u, err := f.app.UndoCode(context.Background(), true, "cli")
	if err != nil || u.State != string(plan.StateSucceeded) {
		t.Fatalf("undo code: %v %+v", err, u)
	}
	if branch, sha := head(t, f); branch != "main" || sha != f.commits[3] {
		t.Fatalf("after undo: %s @ %s", branch, sha)
	}
}

func TestPullCodeLive(t *testing.T) {
	f := newFixture(t)
	withRemote(t, f)
	f.app.Cfg.Sources["prod"].Code.At = config.CodeAtLive
	os.WriteFile(filepath.Join(f.root, "composer.json"), []byte("{}"), 0o644)
	gitRun(t, f.root, "add", "composer.json")
	gitCommit(t, f.root, "composer")

	op, err := f.app.Pull(context.Background(), plan.Request{Source: "prod", Code: true, Yes: true}, "cli")
	if err != nil {
		t.Fatal(err)
	}
	if op.State != string(plan.StateSucceeded) {
		t.Fatalf("op = %s %q %s", op.State, op.Error, stepStates(op))
	}
	if _, sha := head(t, f); sha != f.commits[2] {
		t.Fatalf("live commit should be c2, got %s", sha)
	}
	// composer.json existed before checkout (c2 predates it), so the check
	// is on the checked-out tree: no composer.
	for _, e := range f.db.execs {
		if strings.HasPrefix(e, "composer") {
			t.Fatalf("composer ran for a tree without composer.json: %v", f.db.execs)
		}
	}
}

func TestPullCodeRunsComposer(t *testing.T) {
	f := newFixture(t)
	withRemote(t, f)
	os.WriteFile(filepath.Join(f.root, "composer.json"), []byte("{}"), 0o644)
	gitRun(t, f.root, "add", "composer.json")
	c := gitCommit(t, f.root, "composer")
	gitRun(t, f.root, "push", "-q", "origin", "main")

	op, err := f.app.Pull(context.Background(), plan.Request{Source: "prod", Code: true, SHA: gitx.Short(c), Yes: true}, "cli")
	if err != nil || op.State != string(plan.StateSucceeded) {
		t.Fatalf("%v %+v", err, op)
	}
	if len(f.db.execs) != 1 || f.db.execs[0] != "composer install --no-interaction --no-progress" {
		t.Fatalf("execs = %v", f.db.execs)
	}

	f.db.failOn["exec"] = 1
	op, _ = f.app.Pull(context.Background(), plan.Request{Source: "prod", Code: true, SHA: c, Yes: true}, "cli")
	if op.State != string(plan.StateFailed) || !strings.Contains(op.Error, "composer") {
		t.Fatalf("composer failure: %s %q", op.State, op.Error)
	}
}

func TestPullCodeDirtyTree(t *testing.T) {
	f := newFixture(t)
	withRemote(t, f)
	os.WriteFile(filepath.Join(f.root, "wip.txt"), []byte("work in progress"), 0o644)
	req := plan.Request{Source: "prod", Code: true, Yes: true}

	if _, err := f.app.Pull(context.Background(), req, "cli"); refusalCode(err) != plan.RefuseDirtyTree {
		t.Fatalf("got %v", err)
	}
	req.Stash = true
	op, err := f.app.Pull(context.Background(), req, "cli")
	if err != nil || op.State != string(plan.StateSucceeded) {
		t.Fatalf("%v %+v", err, op)
	}
	if !strings.HasPrefix(stepStates(op), "snapshot=succeeded stash=succeeded") {
		t.Fatalf("steps = %s", stepStates(op))
	}
	if _, err := os.Stat(filepath.Join(f.root, "wip.txt")); err == nil {
		t.Fatal("wip.txt still in the tree")
	}
	d, _, _ := f.app.lastCheckout()
	if d == nil || len(d.Stash) != 40 {
		t.Fatalf("checkout detail = %+v", d)
	}

	// Undo, then the stash applies cleanly.
	if _, err := f.app.UndoCode(context.Background(), true, "cli"); err != nil {
		t.Fatal(err)
	}
	gitRun(t, f.root, "stash", "apply", d.Stash)
	if b, _ := os.ReadFile(filepath.Join(f.root, "wip.txt")); string(b) != "work in progress" {
		t.Fatal("stashed work lost")
	}
	// A dirty tree blocks undo --code too.
	if _, err := f.app.UndoCode(context.Background(), true, "cli"); refusalCode(err) != plan.RefuseDirtyTree {
		t.Fatalf("got %v", err)
	}
}

func TestPullCodeRefusals(t *testing.T) {
	t.Run("no remote", func(t *testing.T) {
		f := newFixture(t)
		if _, err := f.app.Pull(context.Background(), plan.Request{Source: "prod", Code: true, Yes: true}, "cli"); refusalCode(err) != plan.RefuseGitRemote {
			t.Fatalf("got %v", err)
		}
	})
	t.Run("unknown sha", func(t *testing.T) {
		f := newFixture(t)
		withRemote(t, f)
		_, err := f.app.Pull(context.Background(), plan.Request{Source: "prod", Code: true, SHA: "deadbeef", Yes: true}, "cli")
		if refusalCode(err) != plan.RefuseShaUnknown {
			t.Fatalf("got %v", err)
		}
	})
	t.Run("no probe", func(t *testing.T) {
		f := newFixture(t)
		withRemote(t, f)
		f.app.Cfg.Sources["prod"].Version = nil
		_, err := f.app.Pull(context.Background(), plan.Request{Source: "prod", Code: true, Yes: true}, "cli")
		if refusalCode(err) != plan.RefuseShaUnknown {
			t.Fatalf("got %v", err)
		}
	})
	t.Run("data-only contradicts code", func(t *testing.T) {
		f := newFixture(t)
		_, err := f.app.Pull(context.Background(), plan.Request{Source: "prod", Code: true, Mode: plan.ModeDataOnly, Yes: true}, "cli")
		if refusalCode(err) != plan.RefuseModeConflict {
			t.Fatalf("got %v", err)
		}
	})
}

func TestPullCodeDetached(t *testing.T) {
	f := newFixture(t)
	withRemote(t, f)
	f.app.Cfg.Local.Code.Checkout = config.CheckoutDetached
	op, err := f.app.Pull(context.Background(), plan.Request{Source: "prod", Code: true, SHA: f.commits[0], Yes: true}, "cli")
	if err != nil || op.State != string(plan.StateSucceeded) {
		t.Fatalf("%v %+v", err, op)
	}
	st, _ := f.app.Git.State(context.Background())
	if !st.Detached || st.Head != f.commits[0] {
		t.Fatalf("state = %+v", st)
	}
	// Undo from detached to a detached start point.
	gitRun(t, f.root, "checkout", "-q", "--detach", f.commits[2])
	f.app.Pull(context.Background(), plan.Request{Source: "prod", Code: true, SHA: f.commits[0], Yes: true}, "cli")
	f.app.UndoCode(context.Background(), true, "cli")
	if st, _ := f.app.Git.State(context.Background()); !st.Detached || st.Head != f.commits[2] {
		t.Fatalf("undo to detached: %+v", st)
	}
}

func TestUndoCodeWithoutCodePull(t *testing.T) {
	f := newFixture(t)
	if _, err := f.app.UndoCode(context.Background(), true, "cli"); !errors.Is(err, ErrNoCheckout) {
		t.Fatalf("got %v", err)
	}
}
