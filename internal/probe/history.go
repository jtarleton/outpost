package probe

import (
	"sort"
	"time"
)

// Deployment is one successful rollout of a commit to an environment.
type Deployment struct {
	ID      int64
	SHA     string
	Ref     string
	Release string
	// LiveAt is when the deployment reported success. For GitHub this is when
	// the Actions workflow finished, which can lead or lag the actual ArgoCD
	// rollout by minutes — hence the ambiguity window.
	LiveAt time.Time
}

// Confidence grades a SHA-at-time answer.
type Confidence string

const (
	// ConfidenceConfirmed: one commit was live throughout the window around t.
	ConfidenceConfirmed Confidence = "confirmed"
	// ConfidenceAmbiguous: a different commit went live within the window, so
	// the backup may hold either one's schema.
	ConfidenceAmbiguous Confidence = "ambiguous"
	// ConfidenceUnknown: no history covers t.
	ConfidenceUnknown Confidence = "unknown"
)

// Pairing is the answer to "which commit was live at t".
type Pairing struct {
	Probe      string     `json:"probe"`
	At         time.Time  `json:"at"`
	SHA        string     `json:"sha,omitempty"`
	Release    string     `json:"release,omitempty"`
	Ref        string     `json:"ref,omitempty"`
	Since      time.Time  `json:"since,omitzero"`
	Confidence Confidence `json:"confidence"`
	Reason     string     `json:"reason,omitempty"`
	// Alternative is the other commit a backup near a deploy might reflect.
	Alternative *Deployment `json:"alternative,omitempty"`
}

// DefaultWindow is the ±slack around a backup time inside which a deploy makes
// the pairing ambiguous. It covers dump duration and workflow/Argo skew.
const DefaultWindow = 30 * time.Minute

// LiveAt picks the deployment live at t from a history in any order. It is
// pure: same inputs, same answer, no clock.
//
// The live deployment is the last one with LiveAt <= t. The answer is
// ambiguous when a deploy of a *different* commit lands within ±window of t:
// either the live one itself went out just before t (the dump may have started
// on the previous commit), or the next one went out just after (skew between
// the recorded time and the real rollout). Redeploys of the same commit never
// cause ambiguity.
func LiveAt(history []Deployment, t time.Time, window time.Duration) Pairing {
	ds := make([]Deployment, 0, len(history))
	for _, d := range history {
		if !d.LiveAt.IsZero() && d.SHA != "" {
			ds = append(ds, d)
		}
	}
	sort.SliceStable(ds, func(i, j int) bool {
		if ds[i].LiveAt.Equal(ds[j].LiveAt) {
			return ds[i].ID < ds[j].ID
		}
		return ds[i].LiveAt.Before(ds[j].LiveAt)
	})

	cur := -1
	for i, d := range ds {
		if d.LiveAt.After(t) {
			break
		}
		cur = i
	}

	if cur < 0 {
		p := Pairing{At: t, Confidence: ConfidenceUnknown, Reason: "no successful deployment before this time"}
		if len(ds) > 0 && ds[0].LiveAt.Sub(t) <= window {
			alt := ds[0]
			p.Alternative = &alt
		}
		return p
	}

	live := ds[cur]
	p := Pairing{
		At:         t,
		SHA:        live.SHA,
		Release:    live.Release,
		Ref:        live.Ref,
		Since:      live.LiveAt,
		Confidence: ConfidenceConfirmed,
	}

	// The live commit went out just before t: what was there before it?
	if t.Sub(live.LiveAt) <= window {
		for i := cur - 1; i >= 0; i-- {
			if !SameCommit(ds[i].SHA, live.SHA) {
				alt := ds[i]
				p.Confidence = ConfidenceAmbiguous
				p.Alternative = &alt
				p.Reason = "deployed " + live.LiveAt.Sub(t).Abs().Round(time.Minute).String() + " before this time"
				break
			}
		}
		if p.Confidence == ConfidenceAmbiguous {
			return p
		}
	}

	// A different commit went out just after t.
	for i := cur + 1; i < len(ds) && ds[i].LiveAt.Sub(t) <= window; i++ {
		if !SameCommit(ds[i].SHA, live.SHA) {
			alt := ds[i]
			p.Confidence = ConfidenceAmbiguous
			p.Alternative = &alt
			p.Reason = "another commit deployed " + ds[i].LiveAt.Sub(t).Round(time.Minute).String() + " after this time"
			return p
		}
	}
	return p
}
