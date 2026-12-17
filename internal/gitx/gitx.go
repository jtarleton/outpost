// Package gitx is the small slice of git Outpost needs, by shelling out to the
// git binary the DDEV web container already has.
package gitx

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"os/exec"
	"regexp"
	"strconv"
	"strings"
	"time"
)

// Git runs git in one working tree.
type Git struct {
	Dir string
	// Env is appended to the process environment (tests pin identity, CI
	// disables prompts). GIT_TERMINAL_PROMPT=0 is always set: a daemon must
	// never block on a credential prompt.
	Env []string
}

// ErrAmbiguous means a short SHA names more than one commit.
var ErrAmbiguous = errors.New("ambiguous short SHA")

// ErrNotRepository means the directory isn't inside a git work tree.
var ErrNotRepository = errors.New("not a git checkout")

// ErrUnknownCommit means the SHA isn't in the local repository (fetch first).
var ErrUnknownCommit = errors.New("commit not found locally")

// notRepoError names the directory; errors.Is matches ErrNotRepository.
type notRepoError struct{ dir string }

func (e notRepoError) Error() string   { return e.dir + " isn't a git checkout" }
func (e notRepoError) Is(t error) bool { return t == ErrNotRepository }

// AmbiguousError lists the candidates so the message can show them.
type AmbiguousError struct {
	Short      string
	Candidates []string
}

func (e *AmbiguousError) Error() string {
	return fmt.Sprintf("short SHA %s is ambiguous: matches commits %s; use more characters",
		e.Short, strings.Join(e.Candidates, ", "))
}

func (e *AmbiguousError) Unwrap() error { return ErrAmbiguous }

func (g Git) run(ctx context.Context, args ...string) (string, error) {
	cmd := exec.CommandContext(ctx, "git", args...)
	cmd.Dir = g.Dir
	cmd.Env = append(cmd.Environ(), append([]string{"GIT_TERMINAL_PROMPT=0", "LC_ALL=C"}, g.Env...)...)
	var out, errb bytes.Buffer
	cmd.Stdout, cmd.Stderr = &out, &errb
	if err := cmd.Run(); err != nil {
		msg := strings.TrimSpace(errb.String())
		if msg == "" {
			msg = err.Error()
		}
		return "", &CmdError{Args: args, Stderr: msg, Err: err}
	}
	return strings.TrimRight(out.String(), "\n"), nil
}

// CmdError is a failed git invocation.
type CmdError struct {
	Args   []string
	Stderr string
	Err    error
}

func (e *CmdError) Error() string {
	return "git " + strings.Join(e.Args, " ") + ": " + e.Stderr
}

func (e *CmdError) Unwrap() error { return e.Err }

// State is the working tree at a glance.
type State struct {
	Branch   string `json:"branch"` // empty when detached
	Head     string `json:"head"`   // full SHA
	Detached bool   `json:"detached"`
	Dirty    bool   `json:"dirty"`
	// DirtyFiles counts changed or untracked paths (not ignored ones).
	DirtyFiles int `json:"dirty_files"`
}

// State reads branch, HEAD and whether the tree has uncommitted changes.
func (g Git) State(ctx context.Context) (State, error) {
	var s State
	head, err := g.run(ctx, "rev-parse", "--verify", "HEAD")
	if err != nil {
		var ce *CmdError
		if errors.As(err, &ce) && strings.Contains(ce.Stderr, "not a git repository") {
			return s, notRepoError{g.Dir}
		}
		return s, fmt.Errorf("read HEAD: %w", err)
	}
	s.Head = head

	branch, err := g.run(ctx, "symbolic-ref", "--quiet", "--short", "HEAD")
	if err != nil {
		s.Detached = true
	} else {
		s.Branch = branch
	}

	porcelain, err := g.run(ctx, "status", "--porcelain=v1", "--untracked-files=normal")
	if err != nil {
		return s, fmt.Errorf("read status: %w", err)
	}
	if porcelain != "" {
		s.Dirty = true
		s.DirtyFiles = len(strings.Split(porcelain, "\n"))
	}
	return s, nil
}

// Fetch updates remote-tracking refs (and the commits behind them) without
// touching the working tree.
func (g Git) Fetch(ctx context.Context, remote string) error {
	_, err := g.run(ctx, "fetch", "--quiet", "--prune", "--no-recurse-submodules", remote)
	return err
}

// RemoteReachable checks a remote answers, without fetching anything; used by
// preflight so a code pull can't fail after the snapshot.
func (g Git) RemoteReachable(ctx context.Context, remote string) error {
	_, err := g.run(ctx, "ls-remote", "--heads", "--exit-code", remote, "HEAD")
	var ce *CmdError
	// Exit 2 means "reachable, no matching ref" — still reachable.
	if errors.As(err, &ce) {
		var ee *exec.ExitError
		if errors.As(ce.Err, &ee) && ee.ExitCode() == 2 {
			return nil
		}
	}
	return err
}

var hexRe = regexp.MustCompile(`^[0-9a-fA-F]{4,40}$`)

// Resolve turns a (possibly short) SHA into the full SHA of a commit.
// Ambiguity is a hard error listing the candidates: guessing would check out
// the wrong code.
func (g Git) Resolve(ctx context.Context, sha string) (string, error) {
	if !hexRe.MatchString(sha) {
		return "", fmt.Errorf("%q is not a commit SHA", sha)
	}
	full, err := g.run(ctx, "rev-parse", "--verify", "--quiet", "--end-of-options", sha+"^{commit}")
	if err == nil {
		return full, nil
	}

	cands, cerr := g.commitCandidates(ctx, sha)
	if cerr != nil {
		return "", cerr
	}
	switch len(cands) {
	case 0:
		return "", fmt.Errorf("%s: %w (run git fetch, or the commit was never pushed)", sha, ErrUnknownCommit)
	case 1:
		return cands[0], nil
	default:
		return "", &AmbiguousError{Short: sha, Candidates: cands}
	}
}

// commitCandidates lists commits whose SHA starts with prefix.
func (g Git) commitCandidates(ctx context.Context, prefix string) ([]string, error) {
	out, err := g.run(ctx, "rev-parse", "--disambiguate="+strings.ToLower(prefix))
	if err != nil {
		// No object at all with that prefix.
		return nil, nil
	}
	var objs []string
	for _, l := range strings.Split(out, "\n") {
		if l = strings.TrimSpace(l); l != "" {
			objs = append(objs, l)
		}
	}
	// --disambiguate lists every object type; keep commits only (a blob or
	// tree sharing the prefix doesn't make a commit SHA ambiguous).
	var commits []string
	for _, o := range objs {
		t, err := g.run(ctx, "cat-file", "-t", o)
		if err == nil && t == "commit" {
			commits = append(commits, o)
		}
	}
	return commits, nil
}

// Distance is how far `from` is from `to`: commits only in from (ahead) and
// only in to (behind).
type Distance struct {
	Ahead  int `json:"ahead"`
	Behind int `json:"behind"`
}

// Distance counts with rev-list --left-right --count from...to.
func (g Git) Distance(ctx context.Context, from, to string) (Distance, error) {
	out, err := g.run(ctx, "rev-list", "--left-right", "--count", from+"..."+to)
	if err != nil {
		return Distance{}, err
	}
	f := strings.Fields(out)
	if len(f) != 2 {
		return Distance{}, fmt.Errorf("unexpected rev-list output %q", out)
	}
	a, err1 := strconv.Atoi(f[0])
	b, err2 := strconv.Atoi(f[1])
	if err1 != nil || err2 != nil {
		return Distance{}, fmt.Errorf("unexpected rev-list output %q", out)
	}
	return Distance{Ahead: a, Behind: b}, nil
}

// Short abbreviates a SHA for display.
func Short(sha string) string {
	if len(sha) > 7 {
		return sha[:7]
	}
	return sha
}

// Stash saves uncommitted changes, untracked files included, and returns the
// stash commit's SHA so it can be named exactly later (stash@{0} shifts).
// It returns "" when there was nothing to stash.
func (g Git) Stash(ctx context.Context, message string) (string, error) {
	before, _ := g.run(ctx, "rev-parse", "--verify", "--quiet", "refs/stash")
	if _, err := g.run(ctx, "stash", "push", "--include-untracked", "--message", message); err != nil {
		return "", err
	}
	after, _ := g.run(ctx, "rev-parse", "--verify", "--quiet", "refs/stash")
	if after == before {
		return "", nil
	}
	return after, nil
}

// CheckoutBranch points branch at sha (creating or resetting it) and checks
// it out. Git refuses if uncommitted changes would be overwritten.
func (g Git) CheckoutBranch(ctx context.Context, branch, sha string) error {
	if _, err := g.run(ctx, "check-ref-format", "--branch", branch); err != nil {
		return fmt.Errorf("%q is not a valid branch name", branch)
	}
	_, err := g.run(ctx, "checkout", "--quiet", "-B", branch, sha, "--")
	return err
}

// CheckoutDetached checks out sha with a detached HEAD.
func (g Git) CheckoutDetached(ctx context.Context, sha string) error {
	_, err := g.run(ctx, "checkout", "--quiet", "--detach", sha, "--")
	return err
}

// CheckoutExisting switches to an existing local branch.
func (g Git) CheckoutExisting(ctx context.Context, branch string) error {
	_, err := g.run(ctx, "checkout", "--quiet", branch, "--")
	return err
}

// BranchHead returns the commit a local branch points at, or "" if the
// branch doesn't exist.
func (g Git) BranchHead(ctx context.Context, branch string) string {
	sha, err := g.run(ctx, "rev-parse", "--verify", "--quiet", "refs/heads/"+branch)
	if err != nil {
		return ""
	}
	return sha
}

// Commit is a commit's identity for display.
type Commit struct {
	SHA     string    `json:"sha"`
	Time    time.Time `json:"time"` // committer date
	Subject string    `json:"subject"`
}

// Commit reads one commit's full SHA, committer date and subject.
func (g Git) Commit(ctx context.Context, rev string) (Commit, error) {
	out, err := g.run(ctx, "log", "-1", "--no-show-signature", "--format=%H%x00%cI%x00%s", rev, "--")
	if err != nil {
		return Commit{}, err
	}
	f := strings.SplitN(out, "\x00", 3)
	if len(f) != 3 {
		return Commit{}, fmt.Errorf("unexpected git log output %q", out)
	}
	t, err := time.Parse(time.RFC3339, f[1])
	if err != nil {
		return Commit{}, fmt.Errorf("commit date %q: %w", f[1], err)
	}
	return Commit{SHA: f[0], Time: t, Subject: f[2]}, nil
}

// BranchTip is a branch that contains a commit.
type BranchTip struct {
	Name   string // without refs/heads/ or refs/remotes/<remote>/
	Remote bool
	AtTip  bool // the commit is the branch's tip
}

// BranchesContaining lists local and remote-tracking branches whose history
// includes sha. A branch present both locally and on a remote is listed
// once, as local. Remote HEAD aliases are skipped.
func (g Git) BranchesContaining(ctx context.Context, sha string) ([]BranchTip, error) {
	out, err := g.run(ctx, "for-each-ref", "--contains", sha, "--format=%(refname)%00%(objectname)", "refs/heads", "refs/remotes")
	if err != nil {
		return nil, err
	}
	var local, remote []BranchTip
	seen := map[string]bool{}
	for _, line := range strings.Split(out, "\n") {
		ref, tip, ok := strings.Cut(line, "\x00")
		if !ok {
			continue
		}
		b := BranchTip{AtTip: tip == sha}
		switch {
		case strings.HasPrefix(ref, "refs/heads/"):
			b.Name = strings.TrimPrefix(ref, "refs/heads/")
			local = append(local, b)
			seen[b.Name] = true
		case strings.HasPrefix(ref, "refs/remotes/"):
			_, name, ok := strings.Cut(strings.TrimPrefix(ref, "refs/remotes/"), "/")
			if !ok || name == "HEAD" {
				continue
			}
			b.Name, b.Remote = name, true
			remote = append(remote, b)
		}
	}
	for _, b := range remote {
		if !seen[b.Name] {
			seen[b.Name] = true
			local = append(local, b)
		}
	}
	return local, nil
}

// IsTag reports whether name is a tag in the local repository.
func (g Git) IsTag(ctx context.Context, name string) bool {
	_, err := g.run(ctx, "rev-parse", "--verify", "--quiet", "refs/tags/"+name)
	return err == nil
}
