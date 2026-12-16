package probe

import (
	"encoding/json"
	"regexp"
	"strings"
	"testing"
)

var widgetPattern = regexp.MustCompile(`^(?P<release>[^@]+)@(?P<sha>[0-9a-f]{6,40})$`)

func TestParseVersion(t *testing.T) {
	cases := []struct {
		name        string
		pattern     *regexp.Regexp
		in          string
		wantRelease string
		wantSHA     string
		wantErr     string
	}{
		{"widgetco example", widgetPattern, "WidgetCo.v2026.12.1@fd9f43", "WidgetCo.v2026.12.1", "fd9f43", ""},
		{"full sha", widgetPattern, "r1@fd9f43a1b2c3d4e5f60718293a4b5c6d7e8f9012", "r1", "fd9f43a1b2c3d4e5f60718293a4b5c6d7e8f9012", ""},
		{"surrounding whitespace", widgetPattern, "  r1@abcdef\n", "r1", "abcdef", ""},
		{"uppercase sha lowercased", regexp.MustCompile(`^(?P<sha>[0-9A-Fa-f]+)$`), "ABCDEF1", "", "abcdef1", ""},
		{"no release group", regexp.MustCompile(`^build-(?P<sha>[0-9a-f]{7})$`), "build-1234567", "", "1234567", ""},
		{"go-style group syntax", regexp.MustCompile(`^(?<release>v[\d.]+)\+(?<sha>[0-9a-f]+)$`), "v1.2.3+abc1234", "v1.2.3", "abc1234", ""},
		{"no match", widgetPattern, "maintenance", "", "", "does not match"},
		{"unanchored partial match", regexp.MustCompile(`(?P<sha>[0-9a-f]{6,40})`), "deployed abcdef0 yesterday", "", "", "only part"},
		{"captured non-hex", regexp.MustCompile(`^(?P<sha>\w+)$`), "zzzzzzz", "", "", "not 6–40 hex"},
		{"too short", regexp.MustCompile(`^(?P<sha>\w+)$`), "abc", "", "", "not 6–40 hex"},
		{"no sha group", regexp.MustCompile(`^(?P<release>.+)$`), "r1", "", "", "no (?P<sha>"},
		{"long value truncated in error", widgetPattern, strings.Repeat("x", 500), "", "", "…"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			v, err := ParseVersion(c.pattern, c.in)
			if c.wantErr != "" {
				if err == nil || !strings.Contains(err.Error(), c.wantErr) {
					t.Fatalf("want error containing %q, got %v (%+v)", c.wantErr, err, v)
				}
				if len(err.Error()) > 200 {
					t.Fatalf("error not truncated: %d bytes", len(err.Error()))
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			if v.Release != c.wantRelease || v.SHA != c.wantSHA {
				t.Fatalf("got %+v, want release %q sha %q", v, c.wantRelease, c.wantSHA)
			}
		})
	}
}

func decode(t *testing.T, s string) any {
	t.Helper()
	dec := json.NewDecoder(strings.NewReader(s))
	dec.UseNumber()
	var v any
	if err := dec.Decode(&v); err != nil {
		t.Fatal(err)
	}
	return v
}

func TestLookupPath(t *testing.T) {
	doc := `{
	  "checks": {
	    "WidgetCo_build": {"status": "WidgetCo.v2026.12.1@fd9f43"},
	    "count": 42,
	    "nothing": null,
	    "flag": true,
	    "list": [{"v": "first"}, {"v": "second"}]
	  }
	}`
	cases := []struct {
		path, want, wantErr string
	}{
		{"checks.WidgetCo_build.status", "WidgetCo.v2026.12.1@fd9f43", ""},
		{"checks.count", "42", ""},
		{"checks.list.1.v", "second", ""},
		{"checks.missing", "", "no key at checks.missing"},
		{"checks.list.9.v", "", "no index"},
		{"checks.list.x", "", "no index"},
		{"checks.count.deeper", "", "not an object or array"},
		{"checks.nothing", "", "is null"},
		{"checks.flag", "", "not a string"},
		{"checks.WidgetCo_build", "", "not a string"},
	}
	v := decode(t, doc)
	for _, c := range cases {
		t.Run(c.path, func(t *testing.T) {
			got, err := LookupPath(v, c.path)
			if c.wantErr != "" {
				if err == nil || !strings.Contains(err.Error(), c.wantErr) {
					t.Fatalf("want error containing %q, got %q, %v", c.wantErr, got, err)
				}
				return
			}
			if err != nil || got != c.want {
				t.Fatalf("got %q, %v; want %q", got, err, c.want)
			}
		})
	}
}

func TestLookupPathFloat(t *testing.T) {
	var v any
	if err := json.Unmarshal([]byte(`{"n": 1.5}`), &v); err != nil {
		t.Fatal(err)
	}
	if got, err := LookupPath(v, "n"); err != nil || got != "1.5" {
		t.Fatalf("got %q, %v", got, err)
	}
}

func TestSameCommit(t *testing.T) {
	cases := []struct {
		a, b string
		want bool
	}{
		{"fd9f43", "fd9f43a1b2c3", true},
		{"FD9F43A1", "fd9f43", true},
		{"fd9f43a1b2c3", "fd9f43", true},
		{"fd9f43", "fd9f44", false},
		{"", "fd9f43", false},
		{"", "", false},
	}
	for _, c := range cases {
		if got := SameCommit(c.a, c.b); got != c.want {
			t.Errorf("SameCommit(%q, %q) = %v, want %v", c.a, c.b, got, c.want)
		}
	}
}
