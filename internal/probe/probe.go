// Package probe answers "which commit is environment X running?" — now, and
// (where history exists) at a past moment such as when a backup was taken.
//
// Each source has an ordered chain of probes; the first that answers wins and
// its name is recorded alongside the answer. The decision logic (parsing a
// version string, walking a JSON path, picking the deployment live at a time)
// is pure and lives in version.go and history.go; drivers only do I/O.
//
// Errors never carry credentials: drivers report status codes and shapes, not
// headers or bodies.
package probe

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"time"

	"github.com/jtarleton/outpost/internal/config"
)

// Result is one probe's answer about what is live now.
type Result struct {
	Probe   string // driver that answered
	Release string // optional human label, e.g. WidgetCo.v2026.12.1
	SHA     string // as reported; may be short, resolve with git later
	// Ref is the branch (or tag) that was deployed, if the probe knows.
	Ref string
	// Since is when this commit went live, if the probe knows (deployments do).
	Since time.Time
}

// Prober reports what is live now.
type Prober interface {
	Driver() string
	Live(ctx context.Context) (Result, error)
}

// Historian can also say what was live at a past time.
type Historian interface {
	Prober
	LiveAt(ctx context.Context, t time.Time, window time.Duration) (Pairing, error)
}

// ErrNotImplemented marks a configured driver this build can't run yet.
var ErrNotImplemented = errors.New("not implemented in this phase")

// ErrNoAnswer means every probe in the chain failed or had nothing to say.
var ErrNoAnswer = errors.New("no probe answered")

// Attempt records one probe that didn't answer, for `outpostd sources -v` and
// the history row. Err is safe to show: drivers never put secrets in errors.
type Attempt struct {
	Probe string `json:"probe"`
	Err   string `json:"error"`
}

// Chain tries probes in configured order.
type Chain struct {
	Probes  []Prober
	Timeout time.Duration // per probe; 0 means 10s
}

func (c Chain) timeout() time.Duration {
	if c.Timeout > 0 {
		return c.Timeout
	}
	return 10 * time.Second
}

// Live returns the first probe's answer, plus why earlier probes didn't answer.
func (c Chain) Live(ctx context.Context) (Result, []Attempt, error) {
	var attempts []Attempt
	for _, p := range c.Probes {
		pctx, cancel := context.WithTimeout(ctx, c.timeout())
		r, err := p.Live(pctx)
		cancel()
		if err == nil {
			r.Probe = p.Driver()
			return r, attempts, nil
		}
		attempts = append(attempts, Attempt{p.Driver(), err.Error()})
		if ctx.Err() != nil {
			return Result{}, attempts, ctx.Err()
		}
	}
	return Result{}, attempts, noAnswer(attempts)
}

// LiveAt asks each Historian in order what was live at t. Probes that only
// know "now" are skipped and listed in attempts, so callers can say why the
// pairing is unknown.
func (c Chain) LiveAt(ctx context.Context, t time.Time, window time.Duration) (Pairing, []Attempt, error) {
	var attempts []Attempt
	for _, p := range c.Probes {
		h, ok := p.(Historian)
		if !ok {
			attempts = append(attempts, Attempt{p.Driver(), "has no deployment history"})
			continue
		}
		pctx, cancel := context.WithTimeout(ctx, c.timeout())
		pair, err := h.LiveAt(pctx, t, window)
		cancel()
		if err == nil {
			pair.Probe = p.Driver()
			return pair, attempts, nil
		}
		attempts = append(attempts, Attempt{p.Driver(), err.Error()})
		if ctx.Err() != nil {
			return Pairing{}, attempts, ctx.Err()
		}
	}
	return Pairing{Confidence: ConfidenceUnknown}, attempts, noAnswer(attempts)
}

func noAnswer(attempts []Attempt) error {
	if len(attempts) == 0 {
		return fmt.Errorf("%w: no probes configured", ErrNoAnswer)
	}
	parts := make([]string, len(attempts))
	for i, a := range attempts {
		parts[i] = a.Probe + ": " + a.Err
	}
	return fmt.Errorf("%w (%s)", ErrNoAnswer, strings.Join(parts, "; "))
}

// GitHubAPIEnv overrides the GitHub API base URL (GitHub Enterprise Server,
// or a fake in tests).
const GitHubAPIEnv = "OUTPOST_GITHUB_API"

// Getenv reads an environment variable; injected so tests never touch the
// real environment.
type Getenv func(string) string

// FromConfig builds a source's chain. Secrets are read from the environment
// here, once, and live only inside the drivers.
func FromConfig(src *config.Source, getenv Getenv, client *http.Client) Chain {
	if client == nil {
		client = &http.Client{}
	}
	var c Chain
	for _, pc := range src.Version {
		switch pc.Driver {
		case config.ProbeGitHubDeployments:
			c.Probes = append(c.Probes, &GitHub{
				Repo:        pc.Repo,
				Environment: pc.Environment,
				Token:       getenv(pc.TokenEnv),
				TokenEnv:    pc.TokenEnv,
				Client:      client,
				BaseURL:     getenv(GitHubAPIEnv),
			})
		case config.ProbeHTTPJSON:
			h := &HTTPJSON{
				URL:      pc.URL,
				JSONPath: pc.JSONPath,
				Pattern:  mustCompile(pc.Pattern), // validated by config
				Client:   client,
			}
			if pc.Auth != nil {
				h.AuthHeader = pc.Auth.Header
				h.AuthValue = getenv(pc.Auth.ValueEnv)
				h.AuthEnv = pc.Auth.ValueEnv
			}
			c.Probes = append(c.Probes, h)
		case config.ProbeK8sImage:
			c.Probes = append(c.Probes, &K8sImage{Namespace: pc.Namespace, Deployment: pc.Deployment})
		}
	}
	return c
}
