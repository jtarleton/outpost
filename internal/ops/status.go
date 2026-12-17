package ops

import (
	"context"
	"errors"
	"fmt"

	"github.com/jtarleton/outpost/internal/gitx"
	"github.com/jtarleton/outpost/internal/probe"
	"github.com/jtarleton/outpost/internal/store"
)

// Warning is a condition worth showing the developer, with a stable code the
// phase 2 UI can key its banner on.
type Warning struct {
	Code    string `json:"code"`
	Message string `json:"message"`
}

// Warning codes.
const (
	WarnCodeDBMismatch    = "code_db_mismatch"
	WarnDBSHAUnknown      = "db_sha_unknown"
	WarnDBSHAAmbiguous    = "db_sha_ambiguous"
	WarnDBSHANotLocal     = "db_sha_not_local"
	WarnUnsanitizedProd   = "db_unsanitized_production"
	WarnInterruptedOp     = "op_interrupted"
	WarnSourceNotInConfig = "db_source_not_configured"
)

// Status is what's local right now.
type Status struct {
	Project string      `json:"project"`
	Git     *gitx.State `json:"git,omitempty"`
	GitErr  string      `json:"git_error,omitempty"`
	// Code is the checked-out commit as a deploy ID, with its date.
	Code *CodeRef       `json:"code,omitempty"`
	DB   *store.LocalDB `json:"db"`
	// DBCode is the commit that was live when the local DB's backup was
	// taken, if a probe said.
	DBCode   *CodeRef          `json:"db_code,omitempty"`
	Files    *store.LocalFiles `json:"files"`
	Running  *store.RunningOp  `json:"running"`
	Warnings []Warning         `json:"warnings"`
}

// MismatchInput is everything Mismatch needs, gathered by Status.
type MismatchInput struct {
	DB *store.LocalDB
	// SourceKnown is false when the DB's source has left the config.
	SourceKnown bool
	Production  bool
	Head        string
	// DBCommit is the DB's SHA resolved to a full SHA; empty if resolution
	// failed with ResolveErr.
	DBCommit   string
	ResolveErr error
	// Distance is HEAD relative to DBCommit: Ahead = commits in HEAD the DB's
	// commit lacks; Behind = the reverse.
	Distance *gitx.Distance
}

// Mismatch derives the code/DB warnings. Pure.
func Mismatch(in MismatchInput) []Warning {
	db := in.DB
	if db == nil {
		return nil
	}
	var out []Warning
	add := func(code, format string, args ...any) {
		out = append(out, Warning{code, fmt.Sprintf(format, args...)})
	}
	when := db.BackupTime.UTC().Format("2006-01-02 15:04 UTC")

	if !in.SourceKnown {
		add(WarnSourceNotInConfig, "local DB came from source %q, which is no longer in .outpost.yml", db.Source)
	}
	if in.Production && !db.Sanitized {
		add(WarnUnsanitizedProd, "local DB holds unsanitized production data from %s (backup %s)", db.Source, when)
	}

	if db.BackupSHA == "" {
		reason := db.SHAReason
		if reason == "" {
			reason = "no probe could say"
		}
		add(WarnDBSHAUnknown, "local DB is from %s backup %s; the commit live then is unknown (%s)", db.Source, when, reason)
		return out
	}
	if db.SHAConfidence == string(probe.ConfidenceAmbiguous) {
		add(WarnDBSHAAmbiguous, "local DB's commit %s is uncertain: %s", gitx.Short(db.BackupSHA), db.SHAReason)
	}

	switch {
	case in.ResolveErr != nil:
		hint := "run `git fetch`"
		if errors.Is(in.ResolveErr, gitx.ErrAmbiguous) {
			hint = in.ResolveErr.Error()
		}
		add(WarnDBSHANotLocal, "local DB is from commit %s, which can't be compared with your code: %s",
			gitx.Short(db.BackupSHA), hint)
	case in.DBCommit != "" && in.Head != "" && in.DBCommit != in.Head:
		msg := fmt.Sprintf("local DB is from %s (%s backup %s) but code is at %s",
			gitx.Short(in.DBCommit), db.Source, when, gitx.Short(in.Head))
		if d := in.Distance; d != nil {
			msg += fmt.Sprintf(": %s", describeDistance(*d))
		}
		out = append(out, Warning{WarnCodeDBMismatch, msg})
	}
	return out
}

func describeDistance(d gitx.Distance) string {
	switch {
	case d.Ahead > 0 && d.Behind > 0:
		return fmt.Sprintf("code is %s ahead and %s behind (diverged)", plural(d.Ahead, "commit"), plural(d.Behind, "commit"))
	case d.Ahead > 0:
		return fmt.Sprintf("code is %s ahead; drush deploy will run any new updates", plural(d.Ahead, "commit"))
	case d.Behind > 0:
		return fmt.Sprintf("code is %s behind; the DB may have schema your code doesn't know", plural(d.Behind, "commit"))
	default:
		return "same history, different commit objects"
	}
}

func plural(n int, word string) string {
	if n == 1 {
		return "1 " + word
	}
	return fmt.Sprintf("%d %ss", n, word)
}

// Status gathers local state. It never touches the network.
func (a *App) Status(ctx context.Context) (Status, error) {
	st := Status{Project: a.Cfg.Project, Warnings: []Warning{}}

	gs, err := a.Git.State(ctx)
	if err != nil {
		st.GitErr = err.Error()
	} else {
		st.Git = &gs
		st.Code = a.describe(ctx, gs.Head, gs.Branch, "checkout", "")
	}

	if st.DB, err = a.Store.GetLocalDB(); err != nil {
		return st, err
	}
	if st.Files, err = a.Store.GetLocalFiles(); err != nil {
		return st, err
	}
	if st.Running, err = a.Store.Running(); err != nil {
		return st, err
	}

	if st.DB != nil {
		if st.DB.BackupSHA != "" {
			st.DBCode = a.describe(ctx, st.DB.BackupSHA, st.DB.BackupRef, "deploy", st.DB.BackupRelease)
		}
		in := MismatchInput{DB: st.DB}
		if src, ok := a.Cfg.Sources[st.DB.Source]; ok {
			in.SourceKnown, in.Production = true, src.Production
		}
		if st.Git != nil {
			in.Head = st.Git.Head
			if st.DB.BackupSHA != "" {
				full, err := a.Git.Resolve(ctx, st.DB.BackupSHA)
				if err != nil {
					in.ResolveErr = err
				} else {
					in.DBCommit = full
					if full != in.Head {
						if d, err := a.Git.Distance(ctx, in.Head, full); err == nil {
							in.Distance = &d
						}
					}
				}
			}
		}
		st.Warnings = append(st.Warnings, Mismatch(in)...)
	}
	return st, nil
}
