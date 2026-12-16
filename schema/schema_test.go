package schema_test

import (
	"bytes"
	"encoding/json"
	"os"
	"strings"
	"testing"

	"github.com/santhosh-tekuri/jsonschema/v6"
	"gopkg.in/yaml.v3"

	"github.com/jtarleton/outpost/internal/config"
	"github.com/jtarleton/outpost/schema"
)

func compile(t *testing.T) *jsonschema.Schema {
	t.Helper()
	doc, err := jsonschema.UnmarshalJSON(bytes.NewReader(schema.JSON))
	if err != nil {
		t.Fatalf("schema is not JSON: %v", err)
	}
	c := jsonschema.NewCompiler()
	c.AssertFormat()
	if err := c.AddResource("outpost.schema.json", doc); err != nil {
		t.Fatal(err)
	}
	s, err := c.Compile("outpost.schema.json")
	if err != nil {
		t.Fatalf("schema does not compile: %v", err)
	}
	return s
}

// instance converts a YAML document into the generic JSON value the schema
// validator expects (via encoding/json, so numbers are json.Number).
func instance(t *testing.T, yamlDoc []byte) any {
	t.Helper()
	var v any
	if err := yaml.Unmarshal(yamlDoc, &v); err != nil {
		t.Fatal(err)
	}
	j, err := json.Marshal(v)
	if err != nil {
		t.Fatal(err)
	}
	inst, err := jsonschema.UnmarshalJSON(bytes.NewReader(j))
	if err != nil {
		t.Fatal(err)
	}
	return inst
}

const valid = `
version: 1
project: example
local: { docroot: docroot }
defaults:
  db: { bucket: outpost-dummy-bucket }
sources:
  prod:
    production: true
    db: { prefix: dummy/prod/db/, sanitize_script: scripts/sanitize.sh }
    files: { strategy: proxy, origin: https://www.example.com }
    version:
      - { driver: github_deployments, repo: acme/site, environment: production }
      - driver: http_json
        url: https://www.example.com/status
        json_path: checks.build.status
        pattern: '^(?P<release>[^@]+)@(?P<sha>[0-9a-f]{6,40})$'
`

func TestPresetValidatesAgainstSchema(t *testing.T) {
	s := compile(t)
	for _, path := range []string{"../internal/config/testdata/widgetco.outpost.yml"} {
		doc, err := os.ReadFile(path)
		if err != nil {
			t.Fatal(err)
		}
		if err := s.Validate(instance(t, doc)); err != nil {
			t.Errorf("%s fails the schema: %v", path, err)
		}
	}
	if err := s.Validate(instance(t, []byte(valid))); err != nil {
		t.Errorf("valid doc fails the schema: %v", err)
	}
}

// TestSchemaAgreesWithValidator keeps the two definitions from drifting: every
// shape error the schema can express must be rejected by both. (The reverse
// isn't true — Go also enforces cross-field rules the schema can't.)
func TestSchemaAgreesWithValidator(t *testing.T) {
	s := compile(t)
	if _, _, err := config.Parse([]byte(valid)); err != nil {
		t.Fatalf("validator rejects the valid doc: %v", err)
	}

	cases := map[string][2]string{ // name: {old, new}
		"version":         {"version: 1", "version: 2"},
		"unknown top key": {"project: example", "project: example\ncolour: blue"},
		"unknown db key":  {"sanitize_script:", "bukket: x, sanitize_script:"},
		"bad strategy":    {"strategy: proxy", "strategy: rsync"},
		"bad bucket":      {"outpost-dummy-bucket", "Not_A_Bucket"},
		"absolute prefix": {"prefix: dummy/prod/db/", "prefix: /dummy/"},
		"bad driver":      {"driver: github_deployments", "driver: ssh"},
		"repo shape":      {"repo: acme/site", "repo: noslash"},
		"pattern no sha":  {"@(?P<sha>[0-9a-f]{6,40})$", "$"},
		"reserved source": {"  prod:", "  local:"},
		"bad source name": {"  prod:", "  Prod:"},
		"escaping script": {"scripts/sanitize.sh", "../evil.sh"},
		"bad json path":   {"checks.build.status", "checks..status"},
		"foreign field":   {"environment: production }", "environment: production, url: https://x.example }"},
		"bad docroot":     {"docroot: docroot", "docroot: /var/www"},
		"bad sanitize":    {"sanitize_script:", "sanitize: maybe, sanitize_script:"},
	}
	for name, c := range cases {
		t.Run(name, func(t *testing.T) {
			if !strings.Contains(valid, c[0]) {
				t.Fatalf("fixture lacks %q", c[0])
			}
			doc := []byte(strings.Replace(valid, c[0], c[1], 1))
			if err := s.Validate(instance(t, doc)); err == nil {
				t.Error("schema accepted it")
			}
			if _, _, err := config.Parse(doc); err == nil {
				t.Error("validator accepted it")
			}
		})
	}
}
