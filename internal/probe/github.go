package probe

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strconv"
	"time"
)

// GitHub reads an environment's deployment history from the GitHub REST API.
// It is the only driver that can answer "what was live at time t", which is
// what makes a code/DB mismatch warning trustworthy.
type GitHub struct {
	Repo        string // owner/name
	Environment string
	Token       string // may be empty for public repos
	TokenEnv    string // name only, for error messages
	Client      *http.Client
	BaseURL     string // default https://api.github.com
	// MaxDeployments caps how far back a scan goes; each deployment costs one
	// statuses request. Default 100.
	MaxDeployments int
}

func (g *GitHub) Driver() string { return "github_deployments" }

// Live returns the most recent deployment that reached success.
func (g *GitHub) Live(ctx context.Context) (Result, error) {
	ds, err := g.history(ctx, func(found []Deployment) bool { return len(found) > 0 })
	if err != nil {
		return Result{}, err
	}
	if len(ds) == 0 {
		return Result{}, fmt.Errorf("no successful deployments to environment %q", g.Environment)
	}
	d := ds[0]
	return Result{Release: d.Release, SHA: d.SHA, Ref: d.Ref, Since: d.LiveAt}, nil
}

// LiveAt scans back until it has a successful deployment older than the
// window, which is enough history for LiveAt's ambiguity checks.
func (g *GitHub) LiveAt(ctx context.Context, t time.Time, window time.Duration) (Pairing, error) {
	horizon := t.Add(-window)
	ds, err := g.history(ctx, func(found []Deployment) bool {
		return len(found) > 0 && found[len(found)-1].LiveAt.Before(horizon)
	})
	if err != nil {
		return Pairing{}, err
	}
	p := LiveAt(ds, t, window)
	if p.Confidence == ConfidenceUnknown && len(ds) > 0 && !ds[len(ds)-1].LiveAt.Before(t) {
		p.Reason = "deployment history scanned doesn't reach back to this time"
	}
	return p, nil
}

type ghDeployment struct {
	ID          int64     `json:"id"`
	SHA         string    `json:"sha"`
	Ref         string    `json:"ref"`
	Description string    `json:"description"`
	CreatedAt   time.Time `json:"created_at"`
}

type ghStatus struct {
	State     string    `json:"state"`
	CreatedAt time.Time `json:"created_at"`
}

// history pages through deployments newest first, keeping those that reached
// success, until done reports enough or the cap is hit. Result order is
// newest first.
func (g *GitHub) history(ctx context.Context, done func([]Deployment) bool) ([]Deployment, error) {
	limit := g.MaxDeployments
	if limit <= 0 {
		limit = 100
	}
	perPage := min(limit, 100)

	var found []Deployment
	scanned := 0
	for page := 1; scanned < limit; page++ {
		q := url.Values{
			"environment": {g.Environment},
			"per_page":    {strconv.Itoa(perPage)},
			"page":        {strconv.Itoa(page)},
		}
		var batch []ghDeployment
		if err := g.get(ctx, "/repos/"+g.Repo+"/deployments?"+q.Encode(), &batch); err != nil {
			return nil, err
		}
		if len(batch) == 0 {
			break
		}
		for _, d := range batch {
			if scanned >= limit {
				break
			}
			scanned++
			at, err := g.successAt(ctx, d.ID)
			if err != nil {
				return nil, err
			}
			if at.IsZero() {
				continue // pending, failed or errored: never live
			}
			release := d.Ref
			if release == d.SHA {
				release = ""
			}
			found = append(found, Deployment{ID: d.ID, SHA: d.SHA, Ref: d.Ref, Release: release, LiveAt: at})
			if done(found) {
				return found, nil
			}
		}
		if len(batch) < perPage {
			break
		}
	}
	return found, nil
}

// successAt returns when a deployment first reported success, or zero.
func (g *GitHub) successAt(ctx context.Context, id int64) (time.Time, error) {
	var statuses []ghStatus
	if err := g.get(ctx, fmt.Sprintf("/repos/%s/deployments/%d/statuses?per_page=100", g.Repo, id), &statuses); err != nil {
		return time.Time{}, err
	}
	var first time.Time
	for _, s := range statuses {
		if s.State == "success" && (first.IsZero() || s.CreatedAt.Before(first)) {
			first = s.CreatedAt
		}
	}
	return first, nil
}

func (g *GitHub) get(ctx context.Context, path string, into any) error {
	base := g.BaseURL
	if base == "" {
		base = "https://api.github.com"
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, base+path, nil)
	if err != nil {
		return err
	}
	req.Header.Set("Accept", "application/vnd.github+json")
	req.Header.Set("X-GitHub-Api-Version", "2022-11-28")
	req.Header.Set("User-Agent", "outpost")
	if g.Token != "" {
		req.Header.Set("Authorization", "Bearer "+g.Token)
	}

	resp, err := g.Client.Do(req)
	if err != nil {
		return fmt.Errorf("GitHub API: %w", scrubURLError(err))
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusOK {
		io.Copy(io.Discard, io.LimitReader(resp.Body, 64<<10))
		return g.statusError(resp)
	}
	dec := json.NewDecoder(io.LimitReader(resp.Body, 8<<20))
	if err := dec.Decode(into); err != nil {
		return fmt.Errorf("GitHub API: unexpected response shape: %w", err)
	}
	return nil
}

func (g *GitHub) statusError(resp *http.Response) error {
	tokenHint := "the token in $" + g.TokenEnv
	if g.Token == "" {
		tokenHint = "$" + g.TokenEnv + " (not set)"
	}
	switch {
	case resp.StatusCode == http.StatusUnauthorized:
		return fmt.Errorf("GitHub rejected %s (401)", tokenHint)
	case resp.StatusCode == http.StatusNotFound:
		return fmt.Errorf("GitHub repo %s not found, or %s can't read it (404)", g.Repo, tokenHint)
	case (resp.StatusCode == http.StatusForbidden || resp.StatusCode == http.StatusTooManyRequests) &&
		resp.Header.Get("X-RateLimit-Remaining") == "0":
		msg := "GitHub API rate limit exhausted"
		if reset, err := strconv.ParseInt(resp.Header.Get("X-RateLimit-Reset"), 10, 64); err == nil {
			msg += " until " + time.Unix(reset, 0).UTC().Format(time.RFC3339)
		}
		if g.Token == "" {
			msg += "; set $" + g.TokenEnv + " for a higher limit"
		}
		return errors.New(msg)
	case resp.StatusCode == http.StatusForbidden:
		return fmt.Errorf("GitHub refused access with %s (403); it needs repo deployments read access", tokenHint)
	default:
		return fmt.Errorf("GitHub API returned %d", resp.StatusCode)
	}
}

// scrubURLError drops the request URL from transport errors. Ours carry no
// credentials, but http_json URLs are user-configured and could, so both
// drivers report only the underlying cause.
func scrubURLError(err error) error {
	var ue *url.Error
	if errors.As(err, &ue) {
		return ue.Err
	}
	return err
}
