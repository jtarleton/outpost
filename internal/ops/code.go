package ops

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"

	"github.com/jtarleton/outpost/internal/backup"
	"github.com/jtarleton/outpost/internal/config"
	"github.com/jtarleton/outpost/internal/gitx"
	"github.com/jtarleton/outpost/internal/plan"
	"github.com/jtarleton/outpost/internal/probe"
)

// CodeTarget is the commit a code pull checks out, and why.
type CodeTarget struct {
	SHA        string           `json:"sha"`
	Reported   string           `json:"reported"` // as the probe (or --sha) gave it
	From       string           `json:"from"`     // "backup", "live" or "--sha"
	Release    string           `json:"release,omitempty"`
	Confidence probe.Confidence `json:"confidence,omitempty"`
	Branch     string           `json:"branch,omitempty"` // empty for a detached checkout
}

// CheckoutDetail is recorded on the code_checkout step; undo --code reads it.
type CheckoutDetail struct {
	PreviousBranch string `json:"previous_branch,omitempty"`
	PreviousHead   string `json:"previous_head"`
	Branch         string `json:"branch,omitempty"`
	SHA            string `json:"sha"`
	From           string `json:"from"`
	Stash          string `json:"stash,omitempty"`
}

// gatherCode is the code lane's preflight: tree state, remote reachability,
// fetch (which touches only remote-tracking refs), and resolving the commit.
func (a *App) gatherCode(ctx context.Context, req plan.Request, src *config.Source, f *plan.Facts, g *gathered) {
	if st, err := a.Git.State(ctx); err != nil {
		g.notes = append(g.notes, "git: "+err.Error())
	} else {
		f.TreeDirty = st.Dirty
	}
	remote := src.Code.Remote
	if err := a.Git.RemoteReachable(ctx, remote); err != nil {
		g.notes = append(g.notes, fmt.Sprintf("git remote %s: %v", remote, err))
		return
	}
	if err := a.Git.Fetch(ctx, remote); err != nil {
		g.notes = append(g.notes, fmt.Sprintf("git fetch %s: %v", remote, err))
		return
	}
	f.GitRemoteOK = true

	t, err := a.codeTarget(ctx, req, src, g)
	if err != nil {
		g.notes = append(g.notes, "code: "+err.Error())
		return
	}
	if t.Confidence == probe.ConfidenceAmbiguous {
		f.ShaAmbiguous = true
		g.notes = append(g.notes, fmt.Sprintf("code: the backup was taken within %s of a deploy, so it may reflect either commit; "+
			"pass --sha to choose", probe.DefaultWindow))
		return
	}
	full, err := a.Git.Resolve(ctx, t.Reported)
	var amb *gitx.AmbiguousError
	switch {
	case errors.As(err, &amb):
		f.ShaAmbiguous = true
		g.notes = append(g.notes, "code: "+err.Error())
		return
	case err != nil:
		g.notes = append(g.notes, "code: "+err.Error())
		return
	}
	t.SHA = full
	if a.Cfg.Local.Code.Checkout != config.CheckoutDetached {
		t.Branch = fmt.Sprintf("%s%s-%s", a.Cfg.Local.Code.BranchPrefix, src.Name, gitx.Short(full))
	}
	f.ShaResolved = true
	g.code = t
}

// codeTarget decides which commit: --sha, the one live at backup time, or
// the one live now.
func (a *App) codeTarget(ctx context.Context, req plan.Request, src *config.Source, g *gathered) (*CodeTarget, error) {
	if req.SHA != "" {
		return &CodeTarget{Reported: req.SHA, From: "--sha"}, nil
	}
	if src.Code.At == config.CodeAtLive {
		res, _, err := a.chain(src).Live(ctx)
		if err != nil {
			return nil, err
		}
		return &CodeTarget{Reported: res.SHA, From: config.CodeAtLive, Release: res.Release, Confidence: probe.ConfidenceConfirmed}, nil
	}

	// At backup time. A DB pull already paired its backup; otherwise use
	// the latest backup's time.
	pair := g.pairing
	if pair == nil {
		if src.DB == nil {
			return nil, errors.New("code.at is backup but the source has no db lane; set code.at: live or pass --sha")
		}
		st, err := a.storeFor(ctx, src, g)
		if err != nil {
			return nil, err
		}
		b, _, err := backup.Find(ctx, st, src.DB, req.BackupKey)
		if err != nil {
			return nil, err
		}
		p, _, err := a.chain(src).LiveAt(ctx, b.Time, probe.DefaultWindow)
		if err != nil {
			return nil, err
		}
		pair = &p
	}
	if pair.SHA == "" {
		reason := pair.Reason
		if reason == "" {
			reason = "no deployment found before the backup"
		}
		return nil, fmt.Errorf("can't tell which commit was live at %s: %s", pair.At.UTC().Format("2006-01-02 15:04 UTC"), reason)
	}
	return &CodeTarget{Reported: pair.SHA, From: config.CodeAtBackup, Release: pair.Release, Confidence: pair.Confidence}, nil
}

func (r *run) stash(ctx context.Context) (any, error) {
	ref, err := r.a.Git.Stash(ctx, "outpost: before "+r.opName)
	if err != nil {
		return nil, err
	}
	r.stashRef = ref
	if ref != "" {
		r.a.emit(EventNote, fmt.Sprintf("your uncommitted changes are stashed; `git stash apply %s` brings them back", gitx.Short(ref)))
	}
	return map[string]any{"stash": ref}, nil
}

func (r *run) codeFetch(ctx context.Context) (any, error) {
	remote := r.g.src.Code.Remote
	return map[string]any{"remote": remote}, r.a.Git.Fetch(ctx, remote)
}

func (r *run) checkout(ctx context.Context) (any, error) {
	a, t := r.a, r.g.code
	st, err := a.Git.State(ctx)
	if err != nil {
		return nil, err
	}
	d := CheckoutDetail{PreviousHead: st.Head, Branch: t.Branch, SHA: t.SHA, From: t.From, Stash: r.stashRef}
	if !st.Detached {
		d.PreviousBranch = st.Branch
	}
	if t.Branch != "" {
		err = a.Git.CheckoutBranch(ctx, t.Branch, t.SHA)
	} else {
		err = a.Git.CheckoutDetached(ctx, t.SHA)
	}
	return d, err
}

// composer runs composer install when the project has a composer.json.
func (r *run) composer(ctx context.Context) (any, error) {
	if _, err := os.Stat(filepath.Join(r.a.Root, "composer.json")); err != nil {
		return map[string]any{"skipped": "no composer.json"}, nil
	}
	return nil, r.a.Target.Exec(ctx, r.log, nil, "composer", "install", "--no-interaction", "--no-progress")
}

// lastCheckout finds the most recent successful code checkout.
func (a *App) lastCheckout() (*CheckoutDetail, int64, error) {
	ops, err := a.Store.Ops(200)
	if err != nil {
		return nil, 0, err
	}
	for _, op := range ops {
		if op.Kind != "pull" {
			continue
		}
		for _, s := range op.Steps {
			if s.Step == string(plan.StepCodeCheckout) && s.State == "succeeded" && len(s.Detail) > 0 {
				var d CheckoutDetail
				if err := json.Unmarshal(s.Detail, &d); err != nil {
					return nil, 0, err
				}
				return &d, op.ID, nil
			}
		}
	}
	return nil, 0, nil
}
