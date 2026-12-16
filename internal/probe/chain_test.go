package probe

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/jtarleton/outpost/internal/config"
)

type stub struct {
	name  string
	res   Result
	err   error
	calls int
}

func (s *stub) Driver() string { return s.name }
func (s *stub) Live(context.Context) (Result, error) {
	s.calls++
	return s.res, s.err
}

type stubHistorian struct {
	stub
	pair Pairing
}

func (s *stubHistorian) LiveAt(context.Context, time.Time, time.Duration) (Pairing, error) {
	s.calls++
	return s.pair, s.err
}

func TestChainFirstAnswerWins(t *testing.T) {
	a := &stub{name: "a", err: errors.New("down")}
	b := &stub{name: "b", res: Result{SHA: "bbbbbb"}}
	c := &stub{name: "c", res: Result{SHA: "cccccc"}}
	r, attempts, err := Chain{Probes: []Prober{a, b, c}}.Live(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if r.SHA != "bbbbbb" || r.Probe != "b" {
		t.Fatalf("got %+v", r)
	}
	if len(attempts) != 1 || attempts[0].Probe != "a" || attempts[0].Err != "down" {
		t.Fatalf("attempts = %+v", attempts)
	}
	if c.calls != 0 {
		t.Fatal("probe after the winner was called")
	}
}

func TestChainNoAnswer(t *testing.T) {
	a := &stub{name: "a", err: errors.New("down")}
	b := &stub{name: "b", err: ErrNotImplemented}
	_, attempts, err := Chain{Probes: []Prober{a, b}}.Live(context.Background())
	if !errors.Is(err, ErrNoAnswer) || len(attempts) != 2 {
		t.Fatalf("err %v attempts %+v", err, attempts)
	}
	if !strings.Contains(err.Error(), "a: down") {
		t.Fatalf("error should summarise attempts: %v", err)
	}

	_, _, err = Chain{}.Live(context.Background())
	if !errors.Is(err, ErrNoAnswer) || !strings.Contains(err.Error(), "no probes configured") {
		t.Fatalf("got %v", err)
	}
}

func TestChainStopsOnCancelledContext(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	a := &stub{name: "a", err: context.Canceled}
	b := &stub{name: "b", res: Result{SHA: "bbbbbb"}}
	_, _, err := Chain{Probes: []Prober{a, b}}.Live(ctx)
	if !errors.Is(err, context.Canceled) || b.calls != 0 {
		t.Fatalf("err %v, b called %d times", err, b.calls)
	}
}

func TestChainLiveAtSkipsProbesWithoutHistory(t *testing.T) {
	now := &stub{name: "http_json", res: Result{SHA: "cccccc"}}
	hist := &stubHistorian{stub: stub{name: "github_deployments"},
		pair: Pairing{SHA: "bbbbbb", Confidence: ConfidenceConfirmed}}
	p, attempts, err := Chain{Probes: []Prober{now, hist}}.LiveAt(context.Background(), t0, DefaultWindow)
	if err != nil {
		t.Fatal(err)
	}
	if p.SHA != "bbbbbb" || p.Probe != "github_deployments" {
		t.Fatalf("got %+v", p)
	}
	if now.calls != 0 || len(attempts) != 1 || !strings.Contains(attempts[0].Err, "no deployment history") {
		t.Fatalf("now.calls=%d attempts=%+v", now.calls, attempts)
	}

	_, _, err = Chain{Probes: []Prober{now}}.LiveAt(context.Background(), t0, DefaultWindow)
	if !errors.Is(err, ErrNoAnswer) {
		t.Fatalf("got %v", err)
	}
}

func TestFromConfig(t *testing.T) {
	cfg, _, err := config.Load("../config/testdata/widgetco.outpost.yml")
	if err != nil {
		t.Fatal(err)
	}
	env := map[string]string{"GITHUB_TOKEN": "gh-secret", "OUTPOST_PROD_STATUS_TOKEN": "Bearer s3cret"}
	c := FromConfig(cfg.Sources["prod"], func(k string) string { return env[k] }, nil)
	if len(c.Probes) != 2 {
		t.Fatalf("got %d probes", len(c.Probes))
	}
	gh, ok := c.Probes[0].(*GitHub)
	if !ok || gh.Repo != "example/WidgetCoglobal-bsd-web" || gh.Environment != "production" ||
		gh.Token != "gh-secret" || gh.TokenEnv != "GITHUB_TOKEN" {
		t.Fatalf("github probe = %+v", c.Probes[0])
	}
	hj, ok := c.Probes[1].(*HTTPJSON)
	if !ok || hj.AuthHeader != "Authorization" || hj.AuthValue != "Bearer s3cret" ||
		hj.Pattern.SubexpIndex("sha") < 0 {
		t.Fatalf("http_json probe = %+v", c.Probes[1])
	}
	if _, isHist := c.Probes[0].(Historian); !isHist {
		t.Fatal("github probe must be a Historian")
	}
	if _, isHist := c.Probes[1].(Historian); isHist {
		t.Fatal("http_json must not claim history")
	}
}

func TestFromConfigK8sStub(t *testing.T) {
	src := &config.Source{Version: []config.Probe{{Driver: config.ProbeK8sImage, Namespace: "web", Deployment: "drupal"}}}
	c := FromConfig(src, func(string) string { return "" }, nil)
	_, attempts, err := c.Live(context.Background())
	if !errors.Is(err, ErrNoAnswer) || len(attempts) != 1 || !strings.Contains(attempts[0].Err, "not implemented") {
		t.Fatalf("err %v attempts %+v", err, attempts)
	}
}
