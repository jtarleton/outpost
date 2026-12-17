package ops

import (
	"context"
	"regexp"
	"sort"
	"strings"
	"time"

	"github.com/jtarleton/outpost/internal/gitx"
)

// CodeRef names a commit the way people talk about deploys:
// "main @ 1a2b3c4", with the commit's date and subject when git has it.
type CodeRef struct {
	// DeployID is "branch @ short-sha", or the short SHA alone when no
	// branch is known.
	DeployID string `json:"deploy_id"`
	SHA      string `json:"sha"` // full if git resolved it, else as reported
	Branch   string `json:"branch,omitempty"`
	// BranchFrom says where Branch came from: "checkout" (the local
	// working tree), "deploy" (the probe's deployed ref) or "contains" (a
	// branch whose history includes the commit).
	BranchFrom string    `json:"branch_from,omitempty"`
	Release    string    `json:"release,omitempty"`
	Time       time.Time `json:"time,omitzero"` // committer date
	Subject    string    `json:"subject,omitempty"`
	// Unresolved says why git couldn't read the commit (not fetched yet).
	Unresolved string `json:"unresolved,omitempty"`
}

var hexRef = regexp.MustCompile(`^[0-9a-f]{7,40}$`)

// describe resolves sha into a CodeRef. ref is a branch the caller already
// knows, and from says how ("checkout" or "deploy"); without one, a branch
// containing the commit is chosen. It never fails: what git can't say is
// left out.
func (a *App) describe(ctx context.Context, sha, ref, from, release string) *CodeRef {
	c := &CodeRef{SHA: sha, Release: release}
	switch {
	case ref == "" || hexRef.MatchString(ref):
		// A SHA-only deploy names no branch.
	case strings.HasPrefix(ref, "refs/tags/") || a.Git.IsTag(ctx, ref):
		// A tag is a release, not a branch.
		if c.Release == "" {
			c.Release = strings.TrimPrefix(ref, "refs/tags/")
		}
	default:
		c.Branch = strings.TrimPrefix(ref, "refs/heads/")
		c.BranchFrom = from
	}
	if commit, err := a.Git.Commit(ctx, sha); err != nil {
		c.Unresolved = err.Error()
	} else {
		c.SHA, c.Time, c.Subject = commit.SHA, commit.Time, commit.Subject
		if c.Branch == "" {
			if bs, err := a.Git.BranchesContaining(ctx, commit.SHA); err == nil {
				c.Branch = pickBranch(bs, a.branchPrefix())
				if c.Branch != "" {
					c.BranchFrom = "contains"
				}
			}
		}
	}
	c.DeployID = DeployID(c.Branch, c.SHA)
	return c
}

func (a *App) branchPrefix() string {
	if a.Cfg == nil || a.Cfg.Local.Code.BranchPrefix == "" {
		return "outpost/"
	}
	return a.Cfg.Local.Code.BranchPrefix
}

// DeployID formats "branch @ short-sha".
func DeployID(branch, sha string) string {
	if branch == "" {
		return gitx.Short(sha)
	}
	return branch + " @ " + gitx.Short(sha)
}

// pickBranch chooses the most telling branch containing a commit: one it's
// the tip of, then main/master, then any other; branches Outpost itself
// made (prefix) and remote-only ones rank last within each group. Ties go
// to the shorter, then alphabetically first, name.
func pickBranch(bs []gitx.BranchTip, prefix string) string {
	if len(bs) == 0 {
		return ""
	}
	score := func(b gitx.BranchTip) int {
		s := 0
		switch {
		case b.AtTip:
		case b.Name == "main" || b.Name == "master":
			s += 10
		default:
			s += 20
		}
		if prefix != "" && strings.HasPrefix(b.Name, prefix) {
			s += 100
		}
		if b.Remote {
			s++
		}
		return s
	}
	sorted := append([]gitx.BranchTip(nil), bs...)
	sort.SliceStable(sorted, func(i, j int) bool {
		si, sj := score(sorted[i]), score(sorted[j])
		if si != sj {
			return si < sj
		}
		if len(sorted[i].Name) != len(sorted[j].Name) {
			return len(sorted[i].Name) < len(sorted[j].Name)
		}
		return sorted[i].Name < sorted[j].Name
	})
	return sorted[0].Name
}
