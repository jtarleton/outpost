package probe

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

func statusServer(t *testing.T, h http.HandlerFunc) *HTTPJSON {
	t.Helper()
	srv := httptest.NewServer(h)
	t.Cleanup(srv.Close)
	return &HTTPJSON{
		URL:      srv.URL + "/status",
		JSONPath: "checks.WidgetCo_build.status",
		Pattern:  widgetPattern,
		Client:   srv.Client(),
	}
}

const statusBody = `{"checks":{"WidgetCo_build":{"status":"WidgetCo.v2026.12.1@fd9f43"}}}`

func TestHTTPJSONLive(t *testing.T) {
	p := statusServer(t, func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		fmt.Fprint(w, statusBody)
	})
	r, err := p.Live(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if r.Release != "WidgetCo.v2026.12.1" || r.SHA != "fd9f43" {
		t.Fatalf("got %+v", r)
	}
}

func TestHTTPJSONSendsAuthHeader(t *testing.T) {
	p := statusServer(t, func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "Bearer "+fakeToken {
			w.WriteHeader(http.StatusForbidden)
			return
		}
		fmt.Fprint(w, statusBody)
	})
	p.AuthHeader, p.AuthValue, p.AuthEnv = "Authorization", "Bearer "+fakeToken, "OUTPOST_PROD_STATUS_TOKEN"
	if _, err := p.Live(context.Background()); err != nil {
		t.Fatal(err)
	}
}

func TestHTTPJSONFailures(t *testing.T) {
	cases := []struct {
		name    string
		handler http.HandlerFunc
		auth    bool
		authVal string
		want    string
	}{
		{"login redirect", func(w http.ResponseWriter, r *http.Request) {
			http.Redirect(w, r, "/user/login?destination=/status", http.StatusFound)
		}, false, "", "redirected (to a login page?)"},
		{"forbidden without auth", func(w http.ResponseWriter, r *http.Request) {
			w.WriteHeader(http.StatusForbidden)
		}, false, "", "requires login (403)"},
		{"credential rejected", func(w http.ResponseWriter, r *http.Request) {
			w.WriteHeader(http.StatusUnauthorized)
		}, true, fakeToken, "rejected the credential in $OUTPOST_PROD_STATUS_TOKEN (401)"},
		{"auth env unset", func(w http.ResponseWriter, r *http.Request) {
			t.Error("request sent without a credential")
		}, true, "", "$OUTPOST_PROD_STATUS_TOKEN is not set"},
		{"server error", func(w http.ResponseWriter, r *http.Request) {
			w.WriteHeader(http.StatusServiceUnavailable)
		}, false, "", "returned 503"},
		{"html login page", func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "text/html; charset=utf-8")
			fmt.Fprint(w, "<html><form id=user-login>")
		}, false, "", "returned HTML"},
		{"not json", func(w http.ResponseWriter, r *http.Request) {
			fmt.Fprint(w, "ok")
		}, false, "", "did not return JSON"},
		{"path missing", func(w http.ResponseWriter, r *http.Request) {
			fmt.Fprint(w, `{"checks":{}}`)
		}, false, "", "no key at checks.WidgetCo_build"},
		{"version unparseable", func(w http.ResponseWriter, r *http.Request) {
			fmt.Fprint(w, `{"checks":{"WidgetCo_build":{"status":"unknown"}}}`)
		}, false, "", "does not match"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			p := statusServer(t, c.handler)
			if c.auth {
				p.AuthHeader, p.AuthValue, p.AuthEnv = "Authorization", c.authVal, "OUTPOST_PROD_STATUS_TOKEN"
			}
			_, err := p.Live(context.Background())
			if err == nil || !strings.Contains(err.Error(), c.want) {
				t.Fatalf("want %q, got %v", c.want, err)
			}
			if strings.Contains(err.Error(), fakeToken) {
				t.Fatal("error leaks the credential")
			}
		})
	}
}

func TestHTTPJSONBodyIsCapped(t *testing.T) {
	p := statusServer(t, func(w http.ResponseWriter, r *http.Request) {
		fmt.Fprint(w, `{"pad":"`+strings.Repeat("x", 2<<20)+`"}`)
	})
	if _, err := p.Live(context.Background()); err == nil {
		t.Fatal("2 MiB body accepted; want the 1 MiB cap to cut it off")
	}
}

func TestK8sImageIsAStub(t *testing.T) {
	_, err := (&K8sImage{Namespace: "web", Deployment: "drupal"}).Live(context.Background())
	if err == nil || !strings.Contains(err.Error(), "not implemented") {
		t.Fatalf("got %v", err)
	}
}
