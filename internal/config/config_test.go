package config

import (
	"errors"
	"os"
	"reflect"
	"strings"
	"testing"

	"gopkg.in/yaml.v3"
)

// base is the smallest interesting valid config. Tests mutate a fresh copy.
func base() map[string]any {
	return map[string]any{
		"version": 1,
		"project": "example",
		"local":   map[string]any{"docroot": "docroot"},
		"defaults": map[string]any{
			"db": map[string]any{"bucket": "outpost-dummy-bucket"},
		},
		"sources": map[string]any{
			"prod": map[string]any{
				"production": true,
				"db": map[string]any{
					"prefix":          "dummy/prod/db/",
					"sanitize_script": "scripts/sanitize.sh",
				},
				"files": map[string]any{"strategy": "proxy", "origin": "https://www.example.com"},
				"version": []any{
					map[string]any{"driver": "github_deployments", "repo": "acme/site", "environment": "production"},
				},
			},
		},
	}
}

// set assigns v at a dotted path, creating maps on the way. A deleteKey value
// removes the key instead.
type deleteKey struct{}

func set(m map[string]any, path string, v any) {
	parts := strings.Split(path, ".")
	for _, p := range parts[:len(parts)-1] {
		next, ok := m[p].(map[string]any)
		if !ok {
			next = map[string]any{}
			m[p] = next
		}
		m = next
	}
	last := parts[len(parts)-1]
	if _, del := v.(deleteKey); del {
		delete(m, last)
		return
	}
	m[last] = v
}

func parseMap(t *testing.T, m map[string]any) (*Config, []Warning, error) {
	t.Helper()
	b, err := yaml.Marshal(m)
	if err != nil {
		t.Fatal(err)
	}
	return Parse(b)
}

func problems(err error) []Problem {
	var ve *ValidationError
	if errors.As(err, &ve) {
		return ve.Problems
	}
	return nil
}

func hasProblem(ps []Problem, path, substr string) bool {
	for _, p := range ps {
		if p.Path == path && strings.Contains(p.Msg, substr) {
			return true
		}
	}
	return false
}

func TestBaseIsValid(t *testing.T) {
	cfg, warns, err := parseMap(t, base())
	if err != nil {
		t.Fatalf("base config rejected: %v", err)
	}
	if len(warns) != 0 {
		t.Errorf("base config warned: %v", warns)
	}
	if cfg.Sources["prod"].DB.Sanitize != SanitizeRequired {
		t.Errorf("production sanitize defaulted to %q, want required", cfg.Sources["prod"].DB.Sanitize)
	}
}

func TestWidgetCoPreset(t *testing.T) {
	cfg, warns, err := Load("testdata/widgetco.outpost.yml")
	if err != nil {
		t.Fatalf("preset rejected: %v", err)
	}
	if len(warns) != 0 {
		t.Errorf("preset warned: %v", warns)
	}
	if !reflect.DeepEqual(cfg.Order, []string{"prod", "stage"}) {
		t.Errorf("order = %v, want file order [prod stage]", cfg.Order)
	}

	prod, stage := cfg.Sources["prod"], cfg.Sources["stage"]
	checks := []struct{ name, got, want string }{
		{"prod bucket (from defaults)", prod.DB.Bucket, "outpost-dummy-bucket"},
		{"prod prefix (own)", prod.DB.Prefix, "dummy/prod/db/"},
		{"prod sanitize (defaulted from production)", prod.DB.Sanitize, SanitizeRequired},
		{"prod match (from defaults)", prod.DB.Match, `\.sql\.gz$`},
		{"prod aws profile", prod.AWS.Profile, "outpost"},
		{"prod files strategy (defaults merged with own origin)", prod.Files.Strategy, FilesProxy},
		{"prod probe token env (defaulted)", prod.Version[0].TokenEnv, "GITHUB_TOKEN"},
		{"stage bucket", stage.DB.Bucket, "outpost-dummy-bucket"},
		{"stage sanitize", stage.DB.Sanitize, SanitizeOptional},
		{"stage code.at", stage.Code.At, CodeAtBackup},
		{"local checkout", cfg.Local.Code.Checkout, CheckoutBranch},
		{"local docroot", cfg.Local.Docroot, "docroot"},
	}
	for _, c := range checks {
		if c.got != c.want {
			t.Errorf("%s = %q, want %q", c.name, c.got, c.want)
		}
	}
	if !cfg.Local.Snapshots.Enabled() || cfg.Local.Snapshots.Keep != 5 {
		t.Errorf("snapshots = %+v", cfg.Local.Snapshots)
	}
}

func TestValidationProblems(t *testing.T) {
	cases := []struct {
		name     string
		path     string
		value    any
		wantPath string
		wantMsg  string
	}{
		{"wrong version", "version", 2, "version", "must be 1"},
		{"missing project", "project", "", "project", "required"},
		{"unknown target", "local.target", "k8s", "local.target", "one of ddev"},
		{"docroot escapes", "local.docroot", "../elsewhere", "local.docroot", "inside the project"},
		{"docroot absolute", "local.docroot", "/var/www", "local.docroot", "inside the project"},
		{"too many snapshots", "local.snapshots.keep", 101, "local.snapshots.keep", "between 1 and 100"},
		{"unknown checkout", "local.code.checkout", "worktree", "local.code.checkout", "one of"},
		{"bad branch prefix", "local.code.branch_prefix", "bad..prefix/", "local.code.branch_prefix", "git ref"},
		{"bad db expect", "local.db.expect", "postgres:16", "local.db.expect", "mysql:8.0"},
		{"no sources", "sources", map[string]any{}, "sources", "at least one"},
		{"uppercase source", "sources.Prod", map[string]any{"db": nil}, "sources.Prod", "lowercase"},
		{"reserved source", "sources.local", map[string]any{"db": nil}, "sources.local", "reserved"},
		{"bad region", "sources.prod.aws.region", "useast1", "sources.prod.aws.region", "AWS region"},
		{"profile variable", "sources.prod.aws.profile", "${AWS_PROFILE}", "sources.prod.aws.profile", "literal"},
		{"bad remote", "sources.prod.code.remote", "git@github.com:a/b", "sources.prod.code.remote", "remote name"},
		{"bad code.at", "sources.prod.code.at", "now", "sources.prod.code.at", "one of backup, live"},
		{"invalid bucket", "sources.prod.db.bucket", "Not_A_Bucket", "sources.prod.db.bucket", "not a valid S3 bucket"},
		{"todo bucket", "sources.prod.db.bucket", "todo-bucket", "sources.prod.db.bucket", "TODO"},
		{"missing bucket", "defaults.db.bucket", "", "sources.prod.db.bucket", "required"},
		{"missing prefix", "sources.prod.db.prefix", "", "sources.prod.db.prefix", "IAM"},
		{"absolute prefix", "sources.prod.db.prefix", "/x/", "sources.prod.db.prefix", "must not start with /"},
		{"todo prefix", "sources.prod.db.prefix", "TODO/prod/", "sources.prod.db.prefix", "TODO"},
		{"bad match", "sources.prod.db.match", "(", "sources.prod.db.match", "regular expression"},
		{"key pattern without ts", "sources.prod.db.key_pattern", `(\d+)`, "sources.prod.db.key_pattern", "(?P<ts>"},
		{"time format without pattern", "sources.prod.db.key_time_format", "unix", "sources.prod.db.key_time_format", "needs key_pattern"},
		{"unknown pick", "sources.prod.db.pick", "oldest", "sources.prod.db.pick", "one of latest"},
		{"unknown sanitize", "sources.prod.db.sanitize", "maybe", "sources.prod.db.sanitize", "one of"},
		{"raw production", "sources.prod.db.sanitize", "none", "sources.prod.db.sanitize", "production sources must"},
		{"optional production", "sources.prod.db.sanitize", "optional", "sources.prod.db.sanitize", "production sources must"},
		{"script escapes", "sources.prod.db.sanitize_script", "../evil.sh", "sources.prod.db.sanitize_script", "inside the project"},
		{"proxy without origin", "sources.prod.files.origin", "", "sources.prod.files.origin", "required for strategy proxy"},
		{"proxy ftp origin", "sources.prod.files.origin", "ftp://example.com", "sources.prod.files.origin", "http(s)"},
		{"proxy origin with path", "sources.prod.files.origin", "https://example.com/sites/default/files", "sources.prod.files.origin", "site root"},
		{"sync without block", "sources.prod.files.strategy", "sync", "sources.prod.files.sync", "required for strategy sync"},
		{"unknown strategy", "sources.prod.files.strategy", "rsync", "sources.prod.files.strategy", "one of"},
		{"unknown probe driver", "sources.prod.version", []any{map[string]any{"driver": "ssh"}}, "sources.prod.version[0].driver", "one of"},
		{"github repo shape", "sources.prod.version", []any{map[string]any{"driver": "github_deployments", "repo": "noslash", "environment": "p"}}, "sources.prod.version[0].repo", "owner/name"},
		{"github no environment", "sources.prod.version", []any{map[string]any{"driver": "github_deployments", "repo": "a/b"}}, "sources.prod.version[0].environment", "required"},
		{"github bad token env", "sources.prod.version", []any{map[string]any{"driver": "github_deployments", "repo": "a/b", "environment": "p", "token_env": "my-token"}}, "sources.prod.version[0].token_env", "environment variable"},
		{"http_json no sha group", "sources.prod.version", []any{httpProbe(map[string]any{"pattern": `^(?P<release>.+)$`})}, "sources.prod.version[0].pattern", "(?P<sha>"},
		{"http_json bad url", "sources.prod.version", []any{httpProbe(map[string]any{"url": "status"})}, "sources.prod.version[0].url", "absolute"},
		{"http_json bad json path", "sources.prod.version", []any{httpProbe(map[string]any{"json_path": "checks..x"})}, "sources.prod.version[0].json_path", "dotted"},
		{"http_json foreign field", "sources.prod.version", []any{httpProbe(map[string]any{"repo": "a/b"})}, "sources.prod.version[0].repo", "not used by driver http_json"},
		{"http_json token over http", "sources.prod.version", []any{httpProbe(map[string]any{
			"url": "http://example.com/status", "auth": map[string]any{"header": "Authorization", "value_env": "TOK"}})},
			"sources.prod.version[0].url", "must be https"},
		{"http_json bad value env", "sources.prod.version", []any{httpProbe(map[string]any{
			"auth": map[string]any{"header": "Authorization", "value_env": "not-env"}})},
			"sources.prod.version[0].auth.value_env", "environment variable"},
		{"k8s without sha group", "sources.prod.version", []any{map[string]any{"driver": "k8s_image", "namespace": "web", "deployment": "drupal", "tag_pattern": "v.*"}}, "sources.prod.version[0].tag_pattern", "(?P<sha>"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			m := base()
			set(m, c.path, c.value)
			_, _, err := parseMap(t, m)
			if err == nil {
				t.Fatalf("expected a problem at %s, config was accepted", c.wantPath)
			}
			if ps := problems(err); !hasProblem(ps, c.wantPath, c.wantMsg) {
				t.Fatalf("want problem at %q containing %q, got:\n%v", c.wantPath, c.wantMsg, err)
			}
		})
	}
}

func httpProbe(over map[string]any) map[string]any {
	p := map[string]any{
		"driver":    "http_json",
		"url":       "https://example.com/status",
		"json_path": "checks.build.status",
		"pattern":   `^(?P<release>[^@]+)@(?P<sha>[0-9a-f]{6,40})$`,
	}
	for k, v := range over {
		p[k] = v
	}
	return p
}

func TestValidationCollectsEveryProblem(t *testing.T) {
	m := base()
	set(m, "version", 9)
	set(m, "project", "")
	set(m, "sources.prod.db.pick", "oldest")
	_, _, err := parseMap(t, m)
	if got := len(problems(err)); got != 3 {
		t.Fatalf("want 3 problems in one pass, got %d: %v", got, err)
	}
}

func TestUnknownKeysAreErrors(t *testing.T) {
	cases := []struct {
		name, path, wantPath string
	}{
		{"top level", "colour", ""},
		{"local", "local.dockroot", ""},
		{"source", "sources.prod.db.bukket", "sources.prod"},
		{"defaults", "defaults.db.bukket", "defaults"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			m := base()
			set(m, c.path, "x")
			_, _, err := parseMap(t, m)
			key := c.path[strings.LastIndex(c.path, ".")+1:]
			if ps := problems(err); !hasProblem(ps, c.wantPath, key) {
				t.Fatalf("want unknown-key problem naming %q at %q, got %v", key, c.wantPath, err)
			}
		})
	}
}

func TestWarnings(t *testing.T) {
	cases := []struct {
		name     string
		mutate   func(m map[string]any)
		wantPath string
	}{
		{"raw production opt-out", func(m map[string]any) {
			set(m, "sources.prod.db.sanitize", "none")
			set(m, "sources.prod.db.allow_raw", true)
		}, "sources.prod.db.allow_raw"},
		{"allow_raw on non-production", func(m map[string]any) {
			set(m, "sources.prod.production", false)
			set(m, "sources.prod.db.allow_raw", true)
		}, "sources.prod.db.allow_raw"},
		{"no sanitize script", func(m map[string]any) {
			set(m, "sources.prod.db.sanitize_script", deleteKey{})
		}, "sources.prod.db.sanitize_script"},
		{"no probes", func(m map[string]any) {
			set(m, "sources.prod.version", deleteKey{})
		}, "sources.prod.version"},
		{"code.at backup without deployments", func(m map[string]any) {
			set(m, "sources.prod.version", []any{httpProbe(nil)})
		}, "sources.prod.code.at"},
		{"snapshots off", func(m map[string]any) {
			set(m, "local.snapshots.before_pull", false)
		}, "local.snapshots.before_pull"},
		{"k8s stub", func(m map[string]any) {
			set(m, "sources.prod.version", []any{
				map[string]any{"driver": "github_deployments", "repo": "a/b", "environment": "p"},
				map[string]any{"driver": "k8s_image", "namespace": "web", "deployment": "drupal", "tag_pattern": "(?P<sha>[0-9a-f]+)"},
			})
		}, "sources.prod.version[1]"},
		{"origin without proxy", func(m map[string]any) {
			set(m, "sources.prod.files.strategy", "none")
		}, "sources.prod.files.origin"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			m := base()
			c.mutate(m)
			_, warns, err := parseMap(t, m)
			if err != nil {
				t.Fatalf("warning case rejected: %v", err)
			}
			if !hasProblem(warns, c.wantPath, "") {
				t.Fatalf("want warning at %q, got %v", c.wantPath, warns)
			}
		})
	}
}

func TestSecretsAreRefusedAndNeverEchoed(t *testing.T) {
	// Built by concatenation so this file itself doesn't trip secret scanners.
	fakeAKID := "AKIA" + "ABCDEFGHIJKLMNOP"
	fakeSecret := "wJalrXUtnFEMI/K7MDENG/" + "bPxRfiCYEXAMPLEKEY"
	fakeGH := "ghp_" + strings.Repeat("a1B2", 9)
	fakePAT := "github_pat_" + strings.Repeat("x9", 15)

	cases := []struct {
		name, path, value, kind string
	}{
		{"aws key id in profile", "sources.prod.aws.profile", fakeAKID, "AWS access key"},
		{"aws key id under unknown key", "sources.prod.aws.access_key_id", fakeAKID, "AWS access key"},
		{"aws secret", "sources.prod.aws.secret", fakeSecret, "AWS secret"},
		{"github classic token", "sources.prod.version", fakeGH, "GitHub token"},
		{"github fine-grained token", "project", fakePAT, "GitHub token"},
		{"bearer header value", "sources.prod.files.origin", "Bearer abcdefgh12345678", "bearer token"},
		{"credentials in url", "sources.prod.files.origin", "https://user:hunter22@example.com", "embedded credentials"},
		{"private key", "project", "-----BEGIN RSA PRIVATE KEY-----", "private key"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			m := base()
			set(m, c.path, c.value)
			_, _, err := parseMap(t, m)
			if err == nil {
				t.Fatal("secret was accepted")
			}
			if !hasProblem(problems(err), c.path, c.kind) {
				t.Fatalf("want %q problem at %q, got %v", c.kind, c.path, err)
			}
			if strings.Contains(err.Error(), c.value) {
				t.Fatal("error message echoes the secret value")
			}
		})
	}
}

func TestSecretScanHasNoFalsePositives(t *testing.T) {
	for _, v := range []string{
		"fd9f43a1b2c3d4e5f60718293a4b5c6d7e8f9012", // 40-hex git SHA
		"outpost-dummy-bucket",
		"https://www.example.com",
		"OUTPOST_PROD_STATUS_TOKEN",
		"GITHUB_TOKEN",
		"Authorization",
		`^(?P<release>[^@]+)@(?P<sha>[0-9a-f]{6,40})$`,
		"WidgetCo.v2026.12.1@fd9f43",
		"git@github.com:acme/site.git",
	} {
		if k := secretKind(v); k != "" {
			t.Errorf("%q flagged as %s", v, k)
		}
	}
}

func TestMergeMaps(t *testing.T) {
	base := map[string]any{
		"aws": map[string]any{"profile": "outpost", "region": "us-east-1"},
		"db":  map[string]any{"bucket": "b", "match": "m"},
		"version": []any{
			map[string]any{"driver": "github_deployments"},
		},
	}
	own := map[string]any{
		"aws":     map[string]any{"region": "eu-west-1"},
		"db":      nil,
		"version": []any{},
	}
	got := mergeMaps(base, own)
	want := map[string]any{
		"aws":     map[string]any{"profile": "outpost", "region": "eu-west-1"},
		"version": []any{},
	}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("merge = %#v\nwant %#v", got, want)
	}
	if base["db"] == nil || base["aws"].(map[string]any)["region"] != "us-east-1" {
		t.Fatal("merge mutated its input")
	}
}

func TestSourceCanOptOutOfDefaultedDB(t *testing.T) {
	m := base()
	set(m, "sources.stage", map[string]any{"db": nil})
	cfg, _, err := parseMap(t, m)
	if err != nil {
		t.Fatal(err)
	}
	if cfg.Sources["stage"].DB != nil {
		t.Fatal("db: null should remove the DB lane")
	}
	if cfg.Sources["stage"].Files.Strategy != FilesNone {
		t.Fatalf("files strategy = %q, want none", cfg.Sources["stage"].Files.Strategy)
	}
}

func TestApplyDefaultsIsIdempotent(t *testing.T) {
	cfg, _, err := Load("testdata/widgetco.outpost.yml")
	if err != nil {
		t.Fatal(err)
	}
	before, _ := yaml.Marshal(cfg)
	cfg.ApplyDefaults()
	after, _ := yaml.Marshal(cfg)
	if string(before) != string(after) {
		t.Fatal("ApplyDefaults changed an already-defaulted config")
	}
}

func TestEmptyAndMalformed(t *testing.T) {
	for name, doc := range map[string]string{
		"empty":           "",
		"comment":         "# nothing\n",
		"not yaml":        "version: [1\n",
		"list root":       "- 1\n",
		"sources as list": "version: 1\nproject: x\nsources: [prod]\n",
	} {
		t.Run(name, func(t *testing.T) {
			if _, _, err := Parse([]byte(doc)); err == nil {
				t.Fatal("accepted")
			}
		})
	}
}

func TestSourceLookup(t *testing.T) {
	cfg, _, err := Load("testdata/widgetco.outpost.yml")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := cfg.Source("prod"); err != nil {
		t.Fatal(err)
	}
	_, err = cfg.Source("qa")
	if err == nil || !strings.Contains(err.Error(), "prod, stage") {
		t.Fatalf("want error listing configured sources, got %v", err)
	}
}

func TestLoadMissingFile(t *testing.T) {
	if _, _, err := Load("testdata/nope.yml"); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("want ErrNotExist, got %v", err)
	}
}
