package main

import (
	"fmt"
	"io"
	"strings"
	"time"

	"github.com/jtarleton/outpost/internal/gitx"
	"github.com/jtarleton/outpost/internal/ops"
	"github.com/jtarleton/outpost/internal/probe"
)

func ts(t time.Time) string {
	if t.IsZero() {
		return "?"
	}
	return t.UTC().Format("2006-01-02 15:04 UTC")
}

func humanBytes(n int64) string {
	const unit = 1024
	if n < unit {
		return fmt.Sprintf("%d B", n)
	}
	div, exp := int64(unit), 0
	for m := n / unit; m >= unit; m /= unit {
		div *= unit
		exp++
	}
	return fmt.Sprintf("%.1f %ciB", float64(n)/float64(div), "KMGTPE"[exp])
}

func commitLabel(release, sha string) string {
	if release == "" {
		return gitx.Short(sha)
	}
	return release + " @ " + gitx.Short(sha)
}

func renderStatus(w io.Writer, st ops.Status) {
	fmt.Fprintf(w, "Project  %s\n", st.Project)

	switch g := st.Git; {
	case g == nil:
		fmt.Fprintf(w, "Code     ? (%s)\n", st.GitErr)
	default:
		where := g.Branch
		if g.Detached {
			where = "(detached)"
		}
		dirty := ""
		if g.Dirty {
			dirty = fmt.Sprintf("  — dirty, %d changed", g.DirtyFiles)
		}
		fmt.Fprintf(w, "Code     %s @ %s%s\n", where, gitx.Short(g.Head), dirty)
	}

	if db := st.DB; db == nil {
		fmt.Fprintln(w, "DB       not pulled by Outpost")
	} else {
		san := "sanitized"
		if !db.Sanitized {
			san = "NOT sanitized"
		}
		fmt.Fprintf(w, "DB       %s · %s · backup %s (%s) · %s\n", db.Source, db.BackupKey, ts(db.BackupTime), db.BackupTimeSrc, san)
		if db.BackupSHA != "" {
			fmt.Fprintf(w, "         commit then: %s (%s, %s)\n", commitLabel(db.BackupRelease, db.BackupSHA), db.SHAProbe, db.SHAConfidence)
		}
		fmt.Fprintf(w, "         pulled %s\n", ts(db.At))
	}

	if f := st.Files; f == nil {
		fmt.Fprintln(w, "Files    not pulled by Outpost")
	} else {
		fmt.Fprintf(w, "Files    %s · %s %s · %s\n", f.Source, f.Strategy, f.Location, ts(f.At))
	}

	if r := st.Running; r != nil {
		fmt.Fprintf(w, "Running  %s (step %s, by %s, since %s)\n", r.Name, r.Step, r.Actor, ts(r.StartedAt))
	}

	for _, warn := range st.Warnings {
		fmt.Fprintf(w, "\n! %s\n  %s\n", warn.Code, warn.Message)
	}
}

func renderSources(w io.Writer, views []ops.SourceView) {
	for i, v := range views {
		if i > 0 {
			fmt.Fprintln(w)
		}
		tag := ""
		if v.Production {
			tag = "  [production]"
		}
		fmt.Fprintf(w, "%s  %s%s\n", v.Name, v.Label, tag)

		switch {
		case v.Backup != nil:
			b := v.Backup
			san := ""
			if b.Sanitized {
				san = " · sanitized"
			}
			fmt.Fprintf(w, "  backup  %s · %s (%s) · %s%s\n", b.Key, ts(b.Time), b.TimeSource, humanBytes(b.Size), san)
			if p := v.BackupCommit; p != nil {
				if p.SHA != "" {
					line := fmt.Sprintf("          live then: %s (%s)", commitLabel(p.Release, p.SHA), p.Confidence)
					if p.Confidence == probe.ConfidenceAmbiguous {
						line += " — " + p.Reason
					}
					fmt.Fprintln(w, line)
				} else {
					fmt.Fprintf(w, "          live then: unknown (%s)\n", p.Reason)
				}
			}
		case v.BackupErr != "":
			fmt.Fprintf(w, "  backup  error: %s\n", v.BackupErr)
		default:
			fmt.Fprintln(w, "  backup  (no DB lane)")
		}
		for _, n := range v.BackupNotes {
			fmt.Fprintf(w, "          note: %s\n", n)
		}

		if l := v.Live; l != nil {
			since := ""
			if !l.Since.IsZero() {
				since = " since " + ts(l.Since)
			}
			fmt.Fprintf(w, "  live    %s%s (%s)\n", commitLabel(l.Release, l.SHA), since, l.Probe)
		} else {
			fmt.Fprintf(w, "  live    unknown: %s\n", v.LiveErr)
		}

		switch d := v.Distance; {
		case d != nil && d.Ahead == 0 && d.Behind == 0:
			fmt.Fprintln(w, "  local   HEAD matches live")
		case d != nil:
			fmt.Fprintf(w, "  local   HEAD is %d ahead, %d behind live\n", d.Ahead, d.Behind)
		case v.DistanceErr != "" && v.Live != nil:
			fmt.Fprintf(w, "  local   can't compare: %s\n", v.DistanceErr)
		}
		fmt.Fprintf(w, "  files   %s\n", strings.TrimSpace(v.Files))
	}
}
