package probe

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

const fakeToken = "test-token-do-not-leak-0123456789"

type fakeDeploy struct {
	id       int64
	sha      string
	ref      string
	created  time.Time
	statuses []ghStatus // newest first, as GitHub returns them
}

// fakeGitHub serves /deployments (newest first, paginated) and
// /deployments/{id}/statuses for one repo and environment.
type fakeGitHub struct {
	t            *testing.T
	repo, env    string
	deploys      []fakeDeploy // newest first
	wantToken    string
	statusCalls  atomic.Int32
	forceStatus  int
	forceHeaders map[string]string
}

func (f *fakeGitHub) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	if f.forceStatus != 0 {
		for k, v := range f.forceHeaders {
			w.Header().Set(k, v)
		}
		w.WriteHeader(f.forceStatus)
		fmt.Fprint(w, `{"message":"nope"}`)
		return
	}
	if f.wantToken != "" && r.Header.Get("Authorization") != "Bearer "+f.wantToken {
		w.WriteHeader(http.StatusUnauthorized)
		return
	}
	if r.Header.Get("X-GitHub-Api-Version") == "" || r.Header.Get("User-Agent") == "" {
		f.t.Errorf("missing required GitHub headers")
	}
	prefix := "/repos/" + f.repo + "/deployments"
	switch {
	case r.URL.Path == prefix:
		if got := r.URL.Query().Get("environment"); got != f.env {
			f.t.Errorf("environment = %q, want %q", got, f.env)
		}
		per, _ := strconv.Atoi(r.URL.Query().Get("per_page"))
		page, _ := strconv.Atoi(r.URL.Query().Get("page"))
		start, end := (page-1)*per, page*per
		start, end = min(start, len(f.deploys)), min(end, len(f.deploys))
		out := []ghDeployment{}
		for _, d := range f.deploys[start:end] {
			out = append(out, ghDeployment{ID: d.id, SHA: d.sha, Ref: d.ref, CreatedAt: d.created})
		}
		json.NewEncoder(w).Encode(out)
	case strings.HasPrefix(r.URL.Path, prefix+"/") && strings.HasSuffix(r.URL.Path, "/statuses"):
		f.statusCalls.Add(1)
		idStr := strings.TrimSuffix(strings.TrimPrefix(r.URL.Path, prefix+"/"), "/statuses")
		id, _ := strconv.ParseInt(idStr, 10, 64)
		for _, d := range f.deploys {
			if d.id == id {
				json.NewEncoder(w).Encode(d.statuses)
				return
			}
		}
		w.WriteHeader(http.StatusNotFound)
	default:
		w.WriteHeader(http.StatusNotFound)
	}
}

func succeeded(at time.Time) []ghStatus {
	return []ghStatus{
		{State: "inactive", CreatedAt: at.Add(48 * time.Hour)},
		{State: "success", CreatedAt: at},
		{State: "in_progress", CreatedAt: at.Add(-5 * time.Minute)},
		{State: "queued", CreatedAt: at.Add(-6 * time.Minute)},
	}
}

func newFake(t *testing.T) (*fakeGitHub, *GitHub) {
	f := &fakeGitHub{t: t, repo: "acme/site", env: "production", wantToken: fakeToken}
	// Newest first. 105: still running. 104: failed. 103: live now.
	// 102: live from 2 days ago. 101: older.
	f.deploys = []fakeDeploy{
		{id: 105, sha: "eeeeee5", ref: "main", created: at(3 * time.Hour), statuses: []ghStatus{{State: "in_progress", CreatedAt: at(3 * time.Hour)}}},
		{id: 104, sha: "dddddd4", ref: "main", created: at(2 * time.Hour), statuses: []ghStatus{{State: "failure", CreatedAt: at(2 * time.Hour)}}},
		{id: 103, sha: "cccccc3", ref: "v2026.12.2", created: at(time.Hour), statuses: succeeded(at(time.Hour))},
		{id: 102, sha: "bbbbbb2", ref: "v2026.12.1", created: at(-48 * time.Hour), statuses: succeeded(at(-48 * time.Hour))},
		{id: 101, sha: "aaaaaa1", ref: "aaaaaa1", created: at(-96 * time.Hour), statuses: succeeded(at(-96 * time.Hour))},
	}
	srv := httptest.NewServer(f)
	t.Cleanup(srv.Close)
	return f, &GitHub{
		Repo: "acme/site", Environment: "production",
		Token: fakeToken, TokenEnv: "GITHUB_TOKEN",
		Client: srv.Client(), BaseURL: srv.URL,
	}
}

func TestGitHubLiveSkipsUnfinishedAndFailed(t *testing.T) {
	_, g := newFake(t)
	r, err := g.Live(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if r.SHA != "cccccc3" || r.Release != "v2026.12.2" || !r.Since.Equal(at(time.Hour)) {
		t.Fatalf("got %+v", r)
	}
}

func TestGitHubLiveAtBackupTime(t *testing.T) {
	f, g := newFake(t)
	p, err := g.LiveAt(context.Background(), t0, DefaultWindow)
	if err != nil {
		t.Fatal(err)
	}
	if p.SHA != "bbbbbb2" || p.Confidence != ConfidenceConfirmed || p.Release != "v2026.12.1" {
		t.Fatalf("got %+v", p)
	}
	// Scan stops once it has a success older than the window: 105..102.
	if got := f.statusCalls.Load(); got != 4 {
		t.Fatalf("statuses fetched %d times, want 4 (scan should stop early)", got)
	}
}

func TestGitHubReleaseOmittedWhenRefIsTheSHA(t *testing.T) {
	_, g := newFake(t)
	p, err := g.LiveAt(context.Background(), at(-72*time.Hour), DefaultWindow)
	if err != nil {
		t.Fatal(err)
	}
	if p.SHA != "aaaaaa1" || p.Release != "" {
		t.Fatalf("got %+v", p)
	}
}

func TestGitHubLiveAtBeforeHistory(t *testing.T) {
	_, g := newFake(t)
	p, err := g.LiveAt(context.Background(), at(-200*time.Hour), DefaultWindow)
	if err != nil {
		t.Fatal(err)
	}
	if p.Confidence != ConfidenceUnknown {
		t.Fatalf("got %+v", p)
	}
}

func TestGitHubScanCapReportsHistoryTooShort(t *testing.T) {
	_, g := newFake(t)
	g.MaxDeployments = 3 // only 105..103 scanned
	p, err := g.LiveAt(context.Background(), t0, DefaultWindow)
	if err != nil {
		t.Fatal(err)
	}
	if p.Confidence != ConfidenceUnknown || !strings.Contains(p.Reason, "doesn't reach back") {
		t.Fatalf("got %+v", p)
	}
}

func TestGitHubPaginates(t *testing.T) {
	f := &fakeGitHub{t: t, repo: "acme/site", env: "production"}
	// 250 deployments an hour apart, newest first; only the oldest succeeded.
	for i := 0; i < 250; i++ {
		created := at(time.Duration(-i) * time.Hour)
		d := fakeDeploy{id: int64(1000 - i), sha: fmt.Sprintf("%06x", i+1), ref: "main", created: created,
			statuses: []ghStatus{{State: "failure", CreatedAt: created}}}
		if i == 249 {
			d.statuses = succeeded(created)
		}
		f.deploys = append(f.deploys, d)
	}
	srv := httptest.NewServer(f)
	defer srv.Close()
	g := &GitHub{Repo: "acme/site", Environment: "production", TokenEnv: "GITHUB_TOKEN",
		Client: srv.Client(), BaseURL: srv.URL, MaxDeployments: 300}
	r, err := g.Live(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if r.SHA != fmt.Sprintf("%06x", 250) {
		t.Fatalf("got %+v", r)
	}
}

func TestGitHubNoSuccessfulDeployments(t *testing.T) {
	f, g := newFake(t)
	f.deploys = f.deploys[:2]
	if _, err := g.Live(context.Background()); err == nil || !strings.Contains(err.Error(), "no successful deployments") {
		t.Fatalf("got %v", err)
	}
}

func TestGitHubErrors(t *testing.T) {
	cases := []struct {
		name    string
		status  int
		headers map[string]string
		token   string
		want    string
	}{
		{"bad token", 401, nil, fakeToken, "rejected the token in $GITHUB_TOKEN"},
		{"no token, private repo", 404, nil, "", "$GITHUB_TOKEN (not set)"},
		{"not found", 404, nil, fakeToken, "acme/site not found"},
		{"forbidden", 403, nil, fakeToken, "deployments read access"},
		{"rate limited", 403, map[string]string{"X-RateLimit-Remaining": "0", "X-RateLimit-Reset": "1797000000"}, "", "rate limit exhausted until 2026-"},
		{"server error", 502, nil, fakeToken, "returned 502"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			f, g := newFake(t)
			f.forceStatus, f.forceHeaders = c.status, c.headers
			g.Token = c.token
			_, err := g.Live(context.Background())
			if err == nil || !strings.Contains(err.Error(), c.want) {
				t.Fatalf("want %q, got %v", c.want, err)
			}
			if strings.Contains(err.Error(), fakeToken) {
				t.Fatal("error leaks the token")
			}
		})
	}
}

func TestGitHubUnreachable(t *testing.T) {
	g := &GitHub{Repo: "acme/site", Environment: "p", Token: fakeToken, TokenEnv: "GITHUB_TOKEN",
		Client: http.DefaultClient, BaseURL: "http://127.0.0.1:1"}
	_, err := g.Live(context.Background())
	if err == nil || strings.Contains(err.Error(), fakeToken) || strings.Contains(err.Error(), "127.0.0.1:1/repos") {
		t.Fatalf("got %v", err)
	}
}
