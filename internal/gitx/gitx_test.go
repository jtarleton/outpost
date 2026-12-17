package gitx

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
)

var testEnv = []string{
	"GIT_AUTHOR_NAME=t", "GIT_AUTHOR_EMAIL=t@example.com",
	"GIT_COMMITTER_NAME=t", "GIT_COMMITTER_EMAIL=t@example.com",
	"GIT_CONFIG_GLOBAL=/dev/null", "GIT_CONFIG_NOSYSTEM=1",
}

func newRepo(t *testing.T) (Git, string) {
	t.Helper()
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("git not installed")
	}
	dir := t.TempDir()
	g := Git{Dir: dir, Env: testEnv}
	must(t, g, "init", "-q", "-b", "main")
	return g, dir
}

func must(t *testing.T, g Git, args ...string) string {
	t.Helper()
	out, err := g.run(context.Background(), args...)
	if err != nil {
		t.Fatal(err)
	}
	return out
}

func commit(t *testing.T, g Git, dir, file, content string) string {
	t.Helper()
	if err := os.WriteFile(filepath.Join(dir, file), []byte(content), 0o644); err != nil {
		t.Fatal(err)
	}
	must(t, g, "add", file)
	must(t, g, "commit", "-q", "-m", file+" "+content)
	return must(t, g, "rev-parse", "HEAD")
}

func TestState(t *testing.T) {
	ctx := context.Background()
	g, dir := newRepo(t)
	c1 := commit(t, g, dir, "a.txt", "1")

	s, err := g.State(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if s.Branch != "main" || s.Head != c1 || s.Detached || s.Dirty {
		t.Fatalf("clean state = %+v", s)
	}

	os.WriteFile(filepath.Join(dir, "a.txt"), []byte("changed"), 0o644)
	os.WriteFile(filepath.Join(dir, "new.txt"), []byte("x"), 0o644)
	s, _ = g.State(ctx)
	if !s.Dirty || s.DirtyFiles != 2 {
		t.Fatalf("dirty state = %+v", s)
	}

	must(t, g, "checkout", "-q", "--", "a.txt")
	os.Remove(filepath.Join(dir, "new.txt"))
	must(t, g, "checkout", "-q", "--detach", c1)
	s, _ = g.State(ctx)
	if !s.Detached || s.Branch != "" || s.Head != c1 {
		t.Fatalf("detached state = %+v", s)
	}
}

func TestIgnoredFilesAreNotDirty(t *testing.T) {
	g, dir := newRepo(t)
	os.WriteFile(filepath.Join(dir, ".gitignore"), []byte(".ddev/outpost/\n"), 0o644)
	must(t, g, "add", ".gitignore")
	must(t, g, "commit", "-q", "-m", "ignore")
	os.MkdirAll(filepath.Join(dir, ".ddev/outpost"), 0o755)
	os.WriteFile(filepath.Join(dir, ".ddev/outpost/state.db"), []byte("x"), 0o644)
	if s, _ := g.State(context.Background()); s.Dirty {
		t.Fatal("ignored state.db made the tree dirty")
	}
}

func TestStateOutsideRepo(t *testing.T) {
	g := Git{Dir: t.TempDir(), Env: testEnv}
	if _, err := g.State(context.Background()); err == nil {
		t.Fatal("want error outside a repository")
	}
}

func TestResolve(t *testing.T) {
	ctx := context.Background()
	g, dir := newRepo(t)
	c1 := commit(t, g, dir, "a.txt", "1")

	for _, in := range []string{c1, c1[:7], strings.ToUpper(c1[:10])} {
		got, err := g.Resolve(ctx, in)
		if err != nil || got != c1 {
			t.Errorf("Resolve(%q) = %q, %v; want %s", in, got, err, c1)
		}
	}

	_, err := g.Resolve(ctx, "0000000")
	if !errors.Is(err, ErrUnknownCommit) {
		t.Errorf("unknown sha: got %v", err)
	}
	if _, err := g.Resolve(ctx, "HEAD"); err == nil {
		t.Error("non-hex input accepted")
	}
	if _, err := g.Resolve(ctx, "--output=x"); err == nil {
		t.Error("option-looking input accepted")
	}

	// A blob that isn't a commit must not resolve as one.
	blob := must(t, g, "rev-parse", "HEAD:a.txt")
	if _, err := g.Resolve(ctx, blob); !errors.Is(err, ErrUnknownCommit) {
		t.Errorf("blob sha resolved as a commit: %v", err)
	}
}

// TestResolveAmbiguous builds commits with commit-tree until two share a
// 4-hex prefix (birthday bound: a few hundred), then checks the error names
// both.
func TestResolveAmbiguous(t *testing.T) {
	if testing.Short() {
		t.Skip("creates hundreds of commits")
	}
	ctx := context.Background()
	g, dir := newRepo(t)
	commit(t, g, dir, "a.txt", "1")
	tree := must(t, g, "rev-parse", "HEAD^{tree}")

	seen := map[string]string{}
	var a, b string
	for i := 0; i < 5000 && a == ""; i++ {
		c := must(t, g, "commit-tree", tree, "-m", fmt.Sprint(i))
		must(t, g, "update-ref", "refs/test/"+fmt.Sprint(i), c) // keep it reachable
		p := c[:4]
		if prev, ok := seen[p]; ok {
			a, b = prev, c
		}
		seen[p] = c
	}
	if a == "" {
		t.Fatal("no prefix collision found")
	}

	_, err := g.Resolve(ctx, a[:4])
	var ae *AmbiguousError
	if !errors.As(err, &ae) || !errors.Is(err, ErrAmbiguous) {
		t.Fatalf("want AmbiguousError, got %v", err)
	}
	msg := err.Error()
	if !strings.Contains(msg, a) || !strings.Contains(msg, b) {
		t.Fatalf("error should list both candidates: %s", msg)
	}

	// Enough characters disambiguates.
	if got, err := g.Resolve(ctx, a[:12]); err != nil || got != a {
		t.Fatalf("Resolve long prefix = %q, %v", got, err)
	}
}

func TestDistance(t *testing.T) {
	ctx := context.Background()
	g, dir := newRepo(t)
	base := commit(t, g, dir, "a.txt", "1")
	must(t, g, "checkout", "-q", "-b", "feature")
	commit(t, g, dir, "b.txt", "1")
	commit(t, g, dir, "b.txt", "2")
	feature := must(t, g, "rev-parse", "HEAD")
	must(t, g, "checkout", "-q", "main")
	main := commit(t, g, dir, "c.txt", "1")

	d, err := g.Distance(ctx, feature, main)
	if err != nil {
		t.Fatal(err)
	}
	if d != (Distance{Ahead: 2, Behind: 1}) {
		t.Fatalf("distance = %+v", d)
	}
	if d, _ := g.Distance(ctx, base, base); d != (Distance{}) {
		t.Fatalf("self distance = %+v", d)
	}
}

func TestFetchAndRemote(t *testing.T) {
	ctx := context.Background()
	up, upDir := newRepo(t)
	c1 := commit(t, up, upDir, "a.txt", "1")

	g, _ := newRepo(t)
	must(t, g, "remote", "add", "origin", upDir)
	if err := g.RemoteReachable(ctx, "origin"); err != nil {
		t.Fatal(err)
	}
	if _, err := g.Resolve(ctx, c1[:7]); !errors.Is(err, ErrUnknownCommit) {
		t.Fatalf("before fetch: %v", err)
	}
	if err := g.Fetch(ctx, "origin"); err != nil {
		t.Fatal(err)
	}
	if got, err := g.Resolve(ctx, c1[:7]); err != nil || got != c1 {
		t.Fatalf("after fetch: %q, %v", got, err)
	}

	must(t, g, "remote", "add", "gone", filepath.Join(t.TempDir(), "nope"))
	if err := g.RemoteReachable(ctx, "gone"); err == nil {
		t.Fatal("unreachable remote reported reachable")
	}
}

func TestShort(t *testing.T) {
	if Short("fd9f43a1b2c3") != "fd9f43a" || Short("abc") != "abc" {
		t.Fatal("Short")
	}
}

func TestStashAndCheckout(t *testing.T) {
	ctx := context.Background()
	g, dir := newRepo(t)
	shas := []string{commit(t, g, dir, "f.txt", "1"), commit(t, g, dir, "f.txt", "2"), commit(t, g, dir, "f.txt", "3")}
	writeFile := func(t *testing.T, dir, name, content string) {
		if err := os.WriteFile(filepath.Join(dir, name), []byte(content), 0o644); err != nil {
			t.Fatal(err)
		}
	}

	if ref, err := g.Stash(ctx, "nothing"); err != nil || ref != "" {
		t.Fatalf("clean stash: %q %v", ref, err)
	}
	writeFile(t, g.Dir, "f.txt", "edited")
	writeFile(t, g.Dir, "untracked.txt", "new")
	ref, err := g.Stash(ctx, "outpost: before pull")
	if err != nil || len(ref) != 40 {
		t.Fatalf("stash: %q %v", ref, err)
	}
	if st, _ := g.State(ctx); st.Dirty {
		t.Fatal("tree still dirty after stash")
	}

	if err := g.CheckoutBranch(ctx, "outpost/prod-"+Short(shas[0]), shas[0]); err != nil {
		t.Fatal(err)
	}
	st, _ := g.State(ctx)
	if st.Branch != "outpost/prod-"+Short(shas[0]) || st.Head != shas[0] {
		t.Fatalf("state = %+v", st)
	}
	// -B resets an existing branch.
	if err := g.CheckoutBranch(ctx, "outpost/prod-"+Short(shas[0]), shas[1]); err != nil {
		t.Fatal(err)
	}
	if g.BranchHead(ctx, "outpost/prod-"+Short(shas[0])) != shas[1] {
		t.Fatal("branch not reset")
	}
	if err := g.CheckoutBranch(ctx, "bad..name", shas[0]); err == nil {
		t.Fatal("invalid branch accepted")
	}

	if err := g.CheckoutDetached(ctx, shas[0]); err != nil {
		t.Fatal(err)
	}
	if st, _ := g.State(ctx); !st.Detached || st.Head != shas[0] {
		t.Fatalf("detached state = %+v", st)
	}
	if err := g.CheckoutExisting(ctx, "main"); err != nil {
		t.Fatal(err)
	}
	if st, _ := g.State(ctx); st.Branch != "main" || st.Head != shas[2] {
		t.Fatalf("back on main: %+v", st)
	}
	if g.BranchHead(ctx, "nope") != "" {
		t.Fatal("missing branch has a head")
	}
}

func TestCommit(t *testing.T) {
	g, dir := newRepo(t)
	sha := commit(t, g, dir, "a.txt", "one")
	c, err := g.Commit(context.Background(), sha[:7])
	if err != nil {
		t.Fatal(err)
	}
	if c.SHA != sha || c.Subject != "a.txt one" || c.Time.IsZero() {
		t.Fatalf("got %+v", c)
	}
	if _, err := g.Commit(context.Background(), "0000000"); err == nil {
		t.Fatal("no error for an unknown commit")
	}
}

func TestBranchesContaining(t *testing.T) {
	g, dir := newRepo(t)
	c1 := commit(t, g, dir, "a.txt", "one")
	c2 := commit(t, g, dir, "a.txt", "two")
	must(t, g, "branch", "feature", c1)
	// A fake remote-tracking branch, its HEAD alias, and a remote copy of a
	// local branch (listed once, as local).
	must(t, g, "update-ref", "refs/remotes/origin/release", c2)
	must(t, g, "update-ref", "refs/remotes/origin/main", c2)
	must(t, g, "symbolic-ref", "refs/remotes/origin/HEAD", "refs/remotes/origin/main")

	got, err := g.BranchesContaining(context.Background(), c1)
	if err != nil {
		t.Fatal(err)
	}
	want := []BranchTip{
		{Name: "feature", AtTip: true},
		{Name: "main"},
		{Name: "release", Remote: true},
	}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("got %+v\nwant %+v", got, want)
	}
	if !g.IsTag(context.Background(), "nope") {
		must(t, g, "tag", "v1", c1)
		if !g.IsTag(context.Background(), "v1") {
			t.Fatal("v1 is a tag")
		}
	}
}

func TestStateNotARepository(t *testing.T) {
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("git not installed")
	}
	dir := t.TempDir()
	_, err := Git{Dir: dir, Env: append(testEnv, "GIT_CEILING_DIRECTORIES="+filepath.Dir(dir))}.State(context.Background())
	if !errors.Is(err, ErrNotRepository) || strings.Contains(err.Error(), "fatal") || strings.Count(err.Error(), "git checkout") != 1 {
		t.Fatalf("err = %v", err)
	}
}
