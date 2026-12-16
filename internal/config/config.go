// Package config loads and validates .outpost.yml, the committed, secret-free
// description of a project's remote environments.
//
// Everything project-specific lives here and nowhere in code: a site is a
// preset, not a branch in the Go source. The file is parsed in three passes:
//
//  1. scan every scalar for things that look like credentials (refuse early,
//     and never echo the value back);
//  2. deep-merge the `defaults:` block into each source, then decode strictly
//     so an unknown key is an error rather than a silently ignored typo;
//  3. fill defaults and run Validate, which is pure and collects every problem
//     rather than stopping at the first.
package config

import (
	"bytes"
	"errors"
	"fmt"
	"io"
	"os"
	"regexp"
	"strings"

	"gopkg.in/yaml.v3"
)

// FileName is the config file's conventional name at the project root.
const FileName = ".outpost.yml"

// SchemaVersion is the only `version:` this build understands.
const SchemaVersion = 1

// Config is a parsed, defaulted .outpost.yml.
type Config struct {
	Version int
	Project string
	Local   Local
	Sources map[string]*Source
	// Order lists source names as they appear in the file, which is the order
	// the CLI and the phase 2 grid show them in.
	Order []string
}

// Local describes the developer machine end: which target, where Drupal lives.
type Local struct {
	Target    string    `yaml:"target"`
	Docroot   string    `yaml:"docroot"`
	DB        LocalDB   `yaml:"db"`
	Snapshots Snapshots `yaml:"snapshots"`
	Code      LocalCode `yaml:"code"`
}

// LocalDB states what the local database server is expected to be, e.g.
// "mysql:8.0". Preflight compares; empty means "don't check the declaration,
// only probe the collation".
type LocalDB struct {
	Expect string `yaml:"expect"`
}

// Snapshots controls the pre-pull safety dump.
type Snapshots struct {
	BeforePull *bool `yaml:"before_pull"`
	Keep       int   `yaml:"keep"`
}

// Enabled reports whether destructive pulls take a snapshot first.
func (s Snapshots) Enabled() bool { return s.BeforePull == nil || *s.BeforePull }

// LocalCode controls how `--mode match` lands a remote commit locally.
type LocalCode struct {
	Checkout     string `yaml:"checkout"`      // branch | detached
	BranchPrefix string `yaml:"branch_prefix"` // e.g. outpost/ -> outpost/prod-fd9f43a
}

// Source is one remote environment Outpost can pull from.
type Source struct {
	Name       string  `yaml:"-"`
	Label      string  `yaml:"label"`
	Production bool    `yaml:"production"`
	AWS        AWS     `yaml:"aws"`
	Code       Code    `yaml:"code"`
	DB         *DB     `yaml:"db"`    // nil: no DB lane for this source
	Files      *Files  `yaml:"files"` // never nil after defaults
	Version    []Probe `yaml:"version"`
}

// AWS selects credentials by profile name only. Keys never appear in config;
// an empty profile means the SDK's default chain (AWS_PROFILE, SSO, env, …).
type AWS struct {
	Profile string `yaml:"profile"`
	Region  string `yaml:"region"`
}

// Code says where the source's commits come from.
type Code struct {
	Remote string `yaml:"remote"`
	// At picks which commit `--mode match` checks out: the one live when the
	// chosen backup was taken (backup), or the one live now (live).
	At string `yaml:"at"`
}

// DB is a source's database backup location and safety policy.
type DB struct {
	Driver          string `yaml:"driver"`
	Bucket          string `yaml:"bucket"`
	Prefix          string `yaml:"prefix"`
	SanitizedPrefix string `yaml:"sanitized_prefix"`
	Match           string `yaml:"match"`
	// KeyPattern optionally extracts the backup time from the object key via a
	// named group `ts`; KeyTimeFormat is "unix" or a Go time layout.
	KeyPattern     string `yaml:"key_pattern"`
	KeyTimeFormat  string `yaml:"key_time_format"`
	Pick           string `yaml:"pick"`
	Sanitize       string `yaml:"sanitize"`
	SanitizeScript string `yaml:"sanitize_script"`
	AllowRaw       bool   `yaml:"allow_raw"`
}

// Files is how a source's public files reach local.
type Files struct {
	Strategy string    `yaml:"strategy"` // proxy | sync | none
	Origin   string    `yaml:"origin"`
	Sync     *FileSync `yaml:"sync"`
}

// FileSync is the S3 location mirrored into sites/default/files.
type FileSync struct {
	Bucket  string   `yaml:"bucket"`
	Prefix  string   `yaml:"prefix"`
	Exclude []string `yaml:"exclude"`
}

// Probe is one link in a source's "which commit is live" chain. It is a flat
// union; Validate rejects fields that don't belong to the chosen driver.
type Probe struct {
	Driver string `yaml:"driver"`

	// http_json
	URL      string     `yaml:"url"`
	JSONPath string     `yaml:"json_path"`
	Pattern  string     `yaml:"pattern"`
	Auth     *ProbeAuth `yaml:"auth"`

	// github_deployments
	Repo        string `yaml:"repo"`
	Environment string `yaml:"environment"`
	TokenEnv    string `yaml:"token_env"`

	// k8s_image (interface only in phase 1)
	Namespace  string `yaml:"namespace"`
	Deployment string `yaml:"deployment"`
	Container  string `yaml:"container"`
	TagPattern string `yaml:"tag_pattern"`
}

// ProbeAuth sends one header whose value is read from an environment variable
// at probe time. The value itself is never in the file.
type ProbeAuth struct {
	Header   string `yaml:"header"`
	ValueEnv string `yaml:"value_env"`
}

// Enumerations.
const (
	TargetDDEV = "ddev"

	CheckoutBranch   = "branch"
	CheckoutDetached = "detached"

	CodeAtBackup = "backup"
	CodeAtLive   = "live"

	DriverS3 = "s3"

	PickLatest = "latest"

	SanitizeRequired = "required"
	SanitizeOptional = "optional"
	SanitizeNone     = "none"

	FilesProxy = "proxy"
	FilesSync  = "sync"
	FilesNone  = "none"

	ProbeHTTPJSON          = "http_json"
	ProbeGitHubDeployments = "github_deployments"
	ProbeK8sImage          = "k8s_image"

	KeyTimeUnix = "unix"
)

// DefaultSyncExclude are the generated-file directories a files sync skips.
var DefaultSyncExclude = []string{"styles/", "css/", "js/", "php/"}

// Problem is one validation finding, addressed by a dotted path into the file.
type Problem struct {
	Path string
	Msg  string
}

func (p Problem) String() string {
	if p.Path == "" {
		return p.Msg
	}
	return p.Path + ": " + p.Msg
}

// Warning is a finding that doesn't stop Outpost from running.
type Warning = Problem

// ValidationError carries every problem found, so one run fixes them all.
type ValidationError struct {
	Problems []Problem
}

func (e *ValidationError) Error() string {
	lines := make([]string, len(e.Problems))
	for i, p := range e.Problems {
		lines[i] = p.String()
	}
	return "invalid " + FileName + ":\n  " + strings.Join(lines, "\n  ")
}

// Load reads and parses the config file at path.
func Load(path string) (*Config, []Warning, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return nil, nil, err
	}
	return Parse(data)
}

// Parse parses, defaults and validates a config document.
func Parse(data []byte) (*Config, []Warning, error) {
	var root yaml.Node
	if err := yaml.Unmarshal(data, &root); err != nil {
		return nil, nil, fmt.Errorf("parse %s: %w", FileName, err)
	}
	if root.Kind == 0 || (root.Kind == yaml.DocumentNode && len(root.Content) == 0) {
		return nil, nil, &ValidationError{[]Problem{{Msg: "file is empty"}}}
	}
	if probs := scanSecrets(&root); len(probs) > 0 {
		return nil, nil, &ValidationError{probs}
	}

	var raw struct {
		Version  int       `yaml:"version"`
		Project  string    `yaml:"project"`
		Local    Local     `yaml:"local"`
		Defaults yaml.Node `yaml:"defaults"`
		Sources  yaml.Node `yaml:"sources"`
	}
	if err := strictDecode(data, &raw); err != nil {
		// Line numbers here are the user's own, so keep them.
		msg := strings.TrimPrefix(err.Error(), "yaml: unmarshal errors:\n")
		return nil, nil, &ValidationError{[]Problem{{Msg: strings.Join(strings.Fields(msg), " ")}}}
	}

	cfg := &Config{
		Version: raw.Version,
		Project: raw.Project,
		Local:   raw.Local,
		Sources: map[string]*Source{},
	}

	var probs []Problem

	defaults := map[string]any{}
	if raw.Defaults.Kind != 0 {
		if err := raw.Defaults.Decode(&defaults); err != nil {
			probs = append(probs, Problem{"defaults", cleanYAMLError(err)})
		} else if err := strictRemarshal(defaults, &Source{}); err != nil {
			probs = append(probs, Problem{"defaults", cleanYAMLError(err)})
		}
	}

	switch raw.Sources.Kind {
	case 0:
		// Reported by Validate as "no sources".
	case yaml.MappingNode:
		for i := 0; i+1 < len(raw.Sources.Content); i += 2 {
			name := raw.Sources.Content[i].Value
			own := map[string]any{}
			if err := raw.Sources.Content[i+1].Decode(&own); err != nil {
				probs = append(probs, Problem{"sources." + name, cleanYAMLError(err)})
				continue
			}
			var src Source
			if err := strictRemarshal(mergeMaps(defaults, own), &src); err != nil {
				probs = append(probs, Problem{"sources." + name, cleanYAMLError(err)})
				continue
			}
			src.Name = name
			cfg.Sources[name] = &src
			cfg.Order = append(cfg.Order, name)
		}
	default:
		probs = append(probs, Problem{"sources", "must be a mapping of name to source"})
	}

	if len(probs) > 0 {
		return nil, nil, &ValidationError{probs}
	}

	cfg.ApplyDefaults()
	warnings, err := cfg.Validate()
	if err != nil {
		return nil, warnings, err
	}
	return cfg, warnings, nil
}

// ApplyDefaults fills every field the file may omit. It is idempotent.
func (c *Config) ApplyDefaults() {
	l := &c.Local
	if l.Target == "" {
		l.Target = TargetDDEV
	}
	if l.Docroot == "" {
		l.Docroot = "web"
	}
	if l.Snapshots.Keep == 0 {
		l.Snapshots.Keep = 5
	}
	if l.Code.Checkout == "" {
		l.Code.Checkout = CheckoutBranch
	}
	if l.Code.BranchPrefix == "" {
		l.Code.BranchPrefix = "outpost/"
	}

	for _, name := range c.Order {
		s := c.Sources[name]
		if s.Label == "" {
			s.Label = name
		}
		if s.Code.Remote == "" {
			s.Code.Remote = "origin"
		}
		if s.Code.At == "" {
			s.Code.At = CodeAtBackup
		}
		if d := s.DB; d != nil {
			if d.Driver == "" {
				d.Driver = DriverS3
			}
			if d.Match == "" {
				d.Match = `\.sql\.gz$`
			}
			if d.Pick == "" {
				d.Pick = PickLatest
			}
			if d.Sanitize == "" {
				// Production data is sanitized unless someone opts out in writing.
				if s.Production {
					d.Sanitize = SanitizeRequired
				} else {
					d.Sanitize = SanitizeOptional
				}
			}
		}
		if s.Files == nil {
			s.Files = &Files{}
		}
		if s.Files.Strategy == "" {
			s.Files.Strategy = FilesNone
		}
		if fs := s.Files.Sync; fs != nil && fs.Exclude == nil {
			fs.Exclude = append([]string(nil), DefaultSyncExclude...)
		}
		for i := range s.Version {
			p := &s.Version[i]
			if p.Driver == ProbeGitHubDeployments && p.TokenEnv == "" {
				p.TokenEnv = "GITHUB_TOKEN"
			}
		}
	}
}

// Source returns the named source or an error listing the valid names.
func (c *Config) Source(name string) (*Source, error) {
	if s, ok := c.Sources[name]; ok {
		return s, nil
	}
	return nil, fmt.Errorf("unknown source %q (configured: %s)", name, strings.Join(c.Order, ", "))
}

// mergeMaps deep-merges own over base. Nested maps merge; lists and scalars in
// own replace base; an explicit null in own deletes the key, which is how a
// source opts out of a defaulted block (`db: null`).
func mergeMaps(base, own map[string]any) map[string]any {
	out := make(map[string]any, len(base)+len(own))
	for k, v := range base {
		out[k] = v
	}
	for k, v := range own {
		if v == nil {
			delete(out, k)
			continue
		}
		bm, bok := out[k].(map[string]any)
		om, ook := v.(map[string]any)
		if bok && ook {
			out[k] = mergeMaps(bm, om)
			continue
		}
		out[k] = v
	}
	return out
}

func strictDecode(data []byte, into any) error {
	dec := yaml.NewDecoder(bytes.NewReader(data))
	dec.KnownFields(true)
	if err := dec.Decode(into); err != nil && !errors.Is(err, io.EOF) {
		return err
	}
	return nil
}

// strictRemarshal decodes a generic value into a struct, rejecting unknown
// keys. yaml.v3's Node.Decode has no KnownFields switch, hence the round trip.
func strictRemarshal(v any, into any) error {
	b, err := yaml.Marshal(v)
	if err != nil {
		return err
	}
	return strictDecode(b, into)
}

var yamlLinePrefix = regexp.MustCompile(`line \d+: `)

// cleanYAMLError strips line numbers that refer to an intermediate document
// rather than the user's file, and yaml.v3's "yaml: unmarshal errors:" header.
func cleanYAMLError(err error) string {
	msg := err.Error()
	msg = strings.TrimPrefix(msg, "yaml: unmarshal errors:\n")
	msg = yamlLinePrefix.ReplaceAllString(msg, "")
	msg = strings.ReplaceAll(msg, "\n", ";")
	return strings.TrimSpace(strings.Join(strings.Fields(msg), " "))
}
