package probe

import (
	"math/rand/v2"
	"testing"
	"time"
)

var t0 = time.Date(2026, 12, 16, 3, 0, 0, 0, time.UTC) // nightly backup time

func at(offset time.Duration) time.Time { return t0.Add(offset) }

func dep(id int64, sha string, offset time.Duration) Deployment {
	return Deployment{ID: id, SHA: sha, Ref: "main", LiveAt: at(offset)}
}

func TestLiveAt(t *testing.T) {
	h := time.Hour
	w := DefaultWindow
	cases := []struct {
		name     string
		history  []Deployment
		t        time.Time
		wantSHA  string
		wantConf Confidence
		wantAlt  string
	}{
		{"empty history", nil, t0, "", ConfidenceUnknown, ""},
		{"only later deploys", []Deployment{dep(1, "aaaaaa", 2*h)}, t0, "", ConfidenceUnknown, ""},
		{"only deploy just after", []Deployment{dep(1, "aaaaaa", 10*time.Minute)}, t0, "", ConfidenceUnknown, "aaaaaa"},
		{"single deploy well before", []Deployment{dep(1, "aaaaaa", -24*h)}, t0, "aaaaaa", ConfidenceConfirmed, ""},
		{"picks last before t", []Deployment{
			dep(1, "aaaaaa", -48*h), dep(2, "bbbbbb", -24*h), dep(3, "cccccc", 24*h),
		}, t0, "bbbbbb", ConfidenceConfirmed, ""},
		{"deploy exactly at t counts as live", []Deployment{
			dep(1, "aaaaaa", -48*h), dep(2, "bbbbbb", 0),
		}, t0, "bbbbbb", ConfidenceAmbiguous, "aaaaaa"},
		{"deploy just before t is ambiguous", []Deployment{
			dep(1, "aaaaaa", -48*h), dep(2, "bbbbbb", -10*time.Minute),
		}, t0, "bbbbbb", ConfidenceAmbiguous, "aaaaaa"},
		{"deploy just after t is ambiguous", []Deployment{
			dep(1, "aaaaaa", -48*h), dep(2, "bbbbbb", 10*time.Minute),
		}, t0, "aaaaaa", ConfidenceAmbiguous, "bbbbbb"},
		{"deploy at window edge is ambiguous", []Deployment{
			dep(1, "aaaaaa", -48*h), dep(2, "bbbbbb", w),
		}, t0, "aaaaaa", ConfidenceAmbiguous, "bbbbbb"},
		{"deploy just outside window is not", []Deployment{
			dep(1, "aaaaaa", -48*h), dep(2, "bbbbbb", w+time.Second),
		}, t0, "aaaaaa", ConfidenceConfirmed, ""},
		{"redeploy of same commit just before is fine", []Deployment{
			dep(1, "aaaaaa", -48*h), dep(2, "aaaaaa", -5*time.Minute),
		}, t0, "aaaaaa", ConfidenceConfirmed, ""},
		{"redeploy with short vs full sha is fine", []Deployment{
			dep(1, "aaaaaa0123456789", -48*h), dep(2, "aaaaaa", 5*time.Minute),
		}, t0, "aaaaaa0123456789", ConfidenceConfirmed, ""},
		{"first deploy ever just before t has nothing to be ambiguous with", []Deployment{
			dep(1, "aaaaaa", -5*time.Minute),
		}, t0, "aaaaaa", ConfidenceConfirmed, ""},
		{"skips redeploys to find the real predecessor", []Deployment{
			dep(1, "aaaaaa", -48*h), dep(2, "bbbbbb", -20*time.Minute), dep(3, "bbbbbb", -10*time.Minute),
		}, t0, "bbbbbb", ConfidenceAmbiguous, "aaaaaa"},
		{"unsuccessful (zero time) deployments ignored", []Deployment{
			dep(1, "aaaaaa", -48*h), {ID: 2, SHA: "bbbbbb"},
		}, t0, "aaaaaa", ConfidenceConfirmed, ""},
		{"same timestamp tie broken by id", []Deployment{
			dep(2, "bbbbbb", -24*h), dep(1, "aaaaaa", -24*h),
		}, t0, "bbbbbb", ConfidenceConfirmed, ""},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			p := LiveAt(c.history, c.t, w)
			if p.SHA != c.wantSHA || p.Confidence != c.wantConf {
				t.Fatalf("got sha %q %s (%s), want %q %s", p.SHA, p.Confidence, p.Reason, c.wantSHA, c.wantConf)
			}
			gotAlt := ""
			if p.Alternative != nil {
				gotAlt = p.Alternative.SHA
			}
			if gotAlt != c.wantAlt {
				t.Fatalf("alternative = %q, want %q", gotAlt, c.wantAlt)
			}
			if p.Confidence == ConfidenceAmbiguous && p.Reason == "" {
				t.Fatal("ambiguous answer without a reason")
			}
			if !p.At.Equal(c.t) {
				t.Fatalf("At = %v, want %v", p.At, c.t)
			}
		})
	}
}

// TestLiveAtInvariants checks properties over many random histories:
// the answer is the last commit live at or before t, input order never
// matters, and "confirmed" really means no different commit inside the window.
func TestLiveAtInvariants(t *testing.T) {
	rng := rand.New(rand.NewPCG(1, 2))
	shas := []string{"aaaaaa", "bbbbbb", "cccccc"}
	w := DefaultWindow

	for iter := 0; iter < 5000; iter++ {
		n := rng.IntN(8)
		hist := make([]Deployment, n)
		for i := range hist {
			off := time.Duration(rng.IntN(240)-120) * time.Minute
			hist[i] = dep(int64(i+1), shas[rng.IntN(len(shas))], off)
		}
		tt := at(time.Duration(rng.IntN(120)-60) * time.Minute)
		p := LiveAt(hist, tt, w)

		// Reference answer by brute force.
		var want *Deployment
		for i := range hist {
			d := hist[i]
			if d.LiveAt.After(tt) {
				continue
			}
			if want == nil || d.LiveAt.After(want.LiveAt) || (d.LiveAt.Equal(want.LiveAt) && d.ID > want.ID) {
				want = &d
			}
		}
		if want == nil {
			if p.Confidence != ConfidenceUnknown || p.SHA != "" {
				t.Fatalf("iter %d: want unknown, got %+v", iter, p)
			}
		} else if p.SHA != want.SHA {
			t.Fatalf("iter %d: sha %q, want %q", iter, p.SHA, want.SHA)
		}

		// Order independence.
		shuffled := append([]Deployment(nil), hist...)
		rng.Shuffle(len(shuffled), func(i, j int) { shuffled[i], shuffled[j] = shuffled[j], shuffled[i] })
		if q := LiveAt(shuffled, tt, w); q.SHA != p.SHA || q.Confidence != p.Confidence {
			t.Fatalf("iter %d: order changed the answer: %+v vs %+v", iter, p, q)
		}

		// Confirmed => no different commit lands after t within the window.
		if p.Confidence == ConfidenceConfirmed {
			for _, d := range hist {
				if d.LiveAt.After(tt) && d.LiveAt.Sub(tt) <= w && !SameCommit(d.SHA, p.SHA) {
					t.Fatalf("iter %d: confirmed %s but %s deploys %v after t", iter, p.SHA, d.SHA, d.LiveAt.Sub(tt))
				}
			}
		}
		// Ambiguous => the alternative is a different commit within the window.
		if p.Confidence == ConfidenceAmbiguous {
			if p.Alternative == nil || SameCommit(p.Alternative.SHA, p.SHA) {
				t.Fatalf("iter %d: ambiguous without a distinct alternative: %+v", iter, p)
			}
		}
	}
}

func TestLiveAtDoesNotMutateInput(t *testing.T) {
	hist := []Deployment{dep(2, "bbbbbb", time.Hour), dep(1, "aaaaaa", -time.Hour)}
	LiveAt(hist, t0, DefaultWindow)
	if hist[0].ID != 2 {
		t.Fatal("LiveAt reordered its input")
	}
}
