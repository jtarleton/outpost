package ops

import (
	"context"
	"fmt"
	"sync"

	"github.com/jtarleton/outpost/internal/backup"
	"github.com/jtarleton/outpost/internal/config"
	"github.com/jtarleton/outpost/internal/gitx"
	"github.com/jtarleton/outpost/internal/probe"
)

// SourceView is one remote at a glance.
type SourceView struct {
	Name       string `json:"name"`
	Label      string `json:"label"`
	Production bool   `json:"production"`

	Backup      *backup.Backup `json:"latest_backup,omitempty"`
	BackupErr   string         `json:"backup_error,omitempty"`
	BackupNotes []string       `json:"backup_notes,omitempty"`
	// BackupCommit is which commit was live when the latest backup was taken.
	BackupCommit *probe.Pairing `json:"backup_commit,omitempty"`
	// BackupCode is BackupCommit as a deploy ID, with the commit's date.
	BackupCode *CodeRef `json:"backup_code,omitempty"`

	Live *probe.Result `json:"live,omitempty"`
	// LiveCode is Live as a deploy ID, with the commit's date.
	LiveCode *CodeRef        `json:"live_code,omitempty"`
	LiveErr  string          `json:"live_error,omitempty"`
	Attempts []probe.Attempt `json:"probe_attempts,omitempty"`

	// Distance is local HEAD relative to the live commit.
	Distance    *gitx.Distance `json:"distance,omitempty"`
	DistanceErr string         `json:"distance_error,omitempty"`

	Files string `json:"files"`
}

// SourcesOptions narrows the read.
type SourcesOptions struct {
	Only  string // one source name; empty for all
	Fetch bool   // git fetch each remote first so live SHAs resolve
}

// Sources reports each configured remote: latest backup, live commit, and
// how far local HEAD is from it. Sources are read concurrently; a failure in
// one lane is reported in its field rather than failing the whole call.
func (a *App) Sources(ctx context.Context, opts SourcesOptions) ([]SourceView, error) {
	names := a.Cfg.Order
	if opts.Only != "" {
		if _, err := a.Cfg.Source(opts.Only); err != nil {
			return nil, err
		}
		names = []string{opts.Only}
	}

	var fetchErrs map[string]error
	if opts.Fetch {
		fetchErrs = map[string]error{}
		for _, n := range names {
			r := a.Cfg.Sources[n].Code.Remote
			if _, done := fetchErrs[r]; !done {
				fetchErrs[r] = a.Git.Fetch(ctx, r)
			}
		}
	}

	var head string
	if gs, err := a.Git.State(ctx); err == nil {
		head = gs.Head
	}

	out := make([]SourceView, len(names))
	var wg sync.WaitGroup
	for i, n := range names {
		wg.Add(1)
		go func() {
			defer wg.Done()
			src := a.Cfg.Sources[n]
			out[i] = a.sourceView(ctx, src, head, fetchErrs[src.Code.Remote])
		}()
	}
	wg.Wait()
	return out, nil
}

func (a *App) sourceView(ctx context.Context, src *config.Source, head string, fetchErr error) SourceView {
	v := SourceView{Name: src.Name, Label: src.Label, Production: src.Production, Files: filesSummary(src.Files)}
	chain := a.chain(src)

	var wg sync.WaitGroup
	wg.Add(2)
	go func() {
		defer wg.Done()
		if src.DB == nil {
			return
		}
		l, err := a.Backups(ctx, src.AWS)
		if err != nil {
			v.BackupErr = err.Error()
			return
		}
		b, notes, err := backup.Find(ctx, l, src.DB, "")
		v.BackupNotes = notes
		if err != nil {
			v.BackupErr = err.Error()
			return
		}
		v.Backup = &b
		if p, _, err := chain.LiveAt(ctx, b.Time, probe.DefaultWindow); err == nil {
			v.BackupCommit = &p
			if p.SHA != "" {
				v.BackupCode = a.describe(ctx, p.SHA, p.Ref, "deploy", p.Release)
			}
		} else {
			v.BackupCommit = &probe.Pairing{At: b.Time, Confidence: probe.ConfidenceUnknown, Reason: err.Error()}
		}
	}()
	go func() {
		defer wg.Done()
		r, attempts, err := chain.Live(ctx)
		v.Attempts = attempts
		if err != nil {
			v.LiveErr = err.Error()
			return
		}
		v.Live = &r
		if r.SHA != "" {
			v.LiveCode = a.describe(ctx, r.SHA, r.Ref, "deploy", r.Release)
		}
		if head == "" {
			v.DistanceErr = "local HEAD unknown"
			return
		}
		full, err := a.Git.Resolve(ctx, r.SHA)
		if err != nil {
			v.DistanceErr = err.Error()
			if fetchErr != nil {
				v.DistanceErr += fmt.Sprintf(" (git fetch %s failed: %v)", src.Code.Remote, fetchErr)
			}
			return
		}
		d, err := a.Git.Distance(ctx, head, full)
		if err != nil {
			v.DistanceErr = err.Error()
			return
		}
		v.Distance = &d
	}()
	wg.Wait()
	return v
}

func filesSummary(f *config.Files) string {
	switch f.Strategy {
	case config.FilesProxy:
		return "proxy " + f.Origin
	case config.FilesSync:
		return fmt.Sprintf("sync s3://%s/%s", f.Sync.Bucket, f.Sync.Prefix)
	default:
		return "none"
	}
}
