package config

import (
	"fmt"
	"net/url"
	"path"
	"regexp"
	"strings"
)

var (
	sourceNameRe = regexp.MustCompile(`^[a-z][a-z0-9_-]{0,31}$`)
	bucketRe     = regexp.MustCompile(`^[a-z0-9][a-z0-9.-]{1,61}[a-z0-9]$`)
	envNameRe    = regexp.MustCompile(`^[A-Za-z_][A-Za-z0-9_]*$`)
	repoRe       = regexp.MustCompile(`^[A-Za-z0-9_.-]+/[A-Za-z0-9_.-]+$`)
	jsonPathRe   = regexp.MustCompile(`^[A-Za-z0-9_-]+(\.[A-Za-z0-9_-]+)*$`)
	headerRe     = regexp.MustCompile(`^[A-Za-z0-9-]+$`)
	dbExpectRe   = regexp.MustCompile(`^(mysql|mariadb):[0-9]+(\.[0-9]+)?$`)
	regionRe     = regexp.MustCompile(`^[a-z]{2}(-[a-z]+)+-[0-9]$`)
	k8sNameRe    = regexp.MustCompile(`^[a-z0-9]([a-z0-9-]{0,61}[a-z0-9])?$`)
	// branchPrefixRe is a conservative subset of git-check-ref-format.
	branchPrefixRe = regexp.MustCompile(`^[A-Za-z0-9._-]+(/[A-Za-z0-9._-]+)*/?$`)
)

// reservedSourceNames can't be sources: "local" is the grid's destination
// column, and the others collide with CLI verbs.
var reservedSourceNames = map[string]bool{"local": true, "all": true, "none": true}

// Validate checks a defaulted config. It is pure: no file system, no network,
// no environment. Every problem is collected; warnings never fail it.
func (c *Config) Validate() ([]Warning, error) {
	v := &validator{}

	if c.Version != SchemaVersion {
		v.err("version", fmt.Sprintf("must be %d (got %d)", SchemaVersion, c.Version))
	}
	if strings.TrimSpace(c.Project) == "" {
		v.err("project", "is required")
	}
	v.local(c.Local)

	if len(c.Order) == 0 {
		v.err("sources", "at least one source is required")
	}
	for _, name := range c.Order {
		v.source(name, c.Sources[name])
	}

	if len(v.problems) > 0 {
		return v.warnings, &ValidationError{v.problems}
	}
	return v.warnings, nil
}

type validator struct {
	problems []Problem
	warnings []Warning
}

func (v *validator) err(p, msg string)  { v.problems = append(v.problems, Problem{p, msg}) }
func (v *validator) warn(p, msg string) { v.warnings = append(v.warnings, Warning{p, msg}) }

func (v *validator) oneOf(p, got string, allowed ...string) {
	for _, a := range allowed {
		if got == a {
			return
		}
	}
	v.err(p, fmt.Sprintf("must be one of %s (got %q)", strings.Join(allowed, ", "), got))
}

func (v *validator) local(l Local) {
	v.oneOf("local.target", l.Target, TargetDDEV)
	v.relPath("local.docroot", l.Docroot, true)
	if l.DB.Expect != "" && !dbExpectRe.MatchString(l.DB.Expect) {
		v.err("local.db.expect", `must look like "mysql:8.0" or "mariadb:11.8"`)
	}
	if l.Snapshots.Keep < 1 || l.Snapshots.Keep > 100 {
		v.err("local.snapshots.keep", "must be between 1 and 100")
	}
	if !l.Snapshots.Enabled() {
		v.warn("local.snapshots.before_pull", "disabled: a failed pull or a bad sanitize can't be undone")
	}
	v.oneOf("local.code.checkout", l.Code.Checkout, CheckoutBranch, CheckoutDetached)
	if bp := l.Code.BranchPrefix; !branchPrefixRe.MatchString(bp) || strings.Contains(bp, "..") ||
		strings.HasSuffix(bp, ".lock") || strings.HasPrefix(bp, "-") {
		v.err("local.code.branch_prefix", "is not a valid git ref prefix")
	}
}

func (v *validator) source(name string, s *Source) {
	p := "sources." + name
	if !sourceNameRe.MatchString(name) {
		v.err(p, "name must be lowercase letters, digits, - or _, starting with a letter, at most 32 characters")
	}
	if reservedSourceNames[name] {
		v.err(p, fmt.Sprintf("%q is reserved", name))
	}

	if s.AWS.Region != "" && !regionRe.MatchString(s.AWS.Region) {
		v.err(p+".aws.region", "is not an AWS region name")
	}
	if strings.ContainsAny(s.AWS.Profile, " \t${}") {
		v.err(p+".aws.profile", "must be a literal profile name (no variables); leave it empty to use AWS_PROFILE")
	}

	if s.Code.Remote == "" || strings.ContainsAny(s.Code.Remote, " \t/") {
		v.err(p+".code.remote", "must be a git remote name, e.g. origin")
	}
	v.oneOf(p+".code.at", s.Code.At, CodeAtBackup, CodeAtLive)

	if s.DB != nil {
		v.db(p+".db", s)
	}
	v.files(p+".files", s.Files)

	if len(s.Version) == 0 {
		v.warn(p+".version", "no version probes: code pulls and code/DB mismatch warnings are unavailable for this source")
	}
	hasHistory := false
	for i := range s.Version {
		v.probe(fmt.Sprintf("%s.version[%d]", p, i), s.Version[i])
		if s.Version[i].Driver == ProbeGitHubDeployments {
			hasHistory = true
		}
	}
	if len(s.Version) > 0 && !hasHistory && s.Code.At == CodeAtBackup {
		v.warn(p+".code.at", "is backup, but only github_deployments can say what was live at a past time; match will fall back to the commit live now")
	}
}

func (v *validator) db(p string, s *Source) {
	d := s.DB
	v.oneOf(p+".driver", d.Driver, DriverS3)
	v.bucket(p+".bucket", d.Bucket)
	v.s3Prefix(p+".prefix", d.Prefix, true)
	if d.SanitizedPrefix != "" {
		v.s3Prefix(p+".sanitized_prefix", d.SanitizedPrefix, false)
	}
	v.regex(p+".match", d.Match, "")
	if d.KeyPattern != "" {
		v.regex(p+".key_pattern", d.KeyPattern, "ts")
	}
	if d.KeyTimeFormat != "" {
		if d.KeyPattern == "" {
			v.err(p+".key_time_format", "needs key_pattern with a (?P<ts>…) group")
		} else if d.KeyTimeFormat != KeyTimeUnix && !strings.Contains(d.KeyTimeFormat, "2006") {
			v.err(p+".key_time_format", `must be "unix" or a Go time layout containing the year 2006`)
		}
	}
	v.oneOf(p+".pick", d.Pick, PickLatest)
	v.oneOf(p+".sanitize", d.Sanitize, SanitizeRequired, SanitizeOptional, SanitizeNone)

	if s.Production && d.Sanitize != SanitizeRequired && !d.AllowRaw {
		v.err(p+".sanitize", "production sources must use sanitize: required (set allow_raw: true to opt out explicitly)")
	}
	if s.Production && d.AllowRaw {
		v.warn(p+".allow_raw", "raw production data may be imported locally")
	}
	if !s.Production && d.AllowRaw {
		v.warn(p+".allow_raw", "has no effect on a non-production source")
	}
	if d.SanitizeScript != "" {
		v.relPath(p+".sanitize_script", d.SanitizeScript, false)
	} else if s.Production && d.Sanitize == SanitizeRequired && d.SanitizedPrefix == "" {
		v.warn(p+".sanitize_script", "drush sql:sanitize only covers users and a few contrib modules; add a project script for anything else holding personal data")
	}
}

func (v *validator) files(p string, f *Files) {
	v.oneOf(p+".strategy", f.Strategy, FilesProxy, FilesSync, FilesNone)
	switch f.Strategy {
	case FilesProxy:
		u, err := url.Parse(f.Origin)
		if f.Origin == "" {
			v.err(p+".origin", "is required for strategy proxy")
		} else if err != nil || (u.Scheme != "https" && u.Scheme != "http") || u.Host == "" {
			v.err(p+".origin", "must be an absolute http(s) URL")
		} else if u.Path != "" && u.Path != "/" {
			v.err(p+".origin", "must be the site root (stage_file_proxy appends the files path itself)")
		}
	case FilesSync:
		if f.Sync == nil {
			v.err(p+".sync", "is required for strategy sync")
			return
		}
		v.bucket(p+".sync.bucket", f.Sync.Bucket)
		v.s3Prefix(p+".sync.prefix", f.Sync.Prefix, true)
		for i, e := range f.Sync.Exclude {
			if e == "" || strings.HasPrefix(e, "/") || strings.Contains(e, "..") {
				v.err(fmt.Sprintf("%s.sync.exclude[%d]", p, i), "must be a relative path inside the files directory")
			}
		}
	}
	if f.Strategy != FilesProxy && f.Origin != "" {
		v.warn(p+".origin", "is only used by strategy proxy")
	}
	if f.Strategy != FilesSync && f.Sync != nil {
		v.warn(p+".sync", "is only used by strategy sync")
	}
}

// probeFields lists which Probe fields each driver may set.
var probeFields = map[string]map[string]bool{
	ProbeHTTPJSON:          {"url": true, "json_path": true, "pattern": true, "auth": true},
	ProbeGitHubDeployments: {"repo": true, "environment": true, "token_env": true},
	ProbeK8sImage:          {"namespace": true, "deployment": true, "container": true, "tag_pattern": true},
}

func (pr Probe) setFields() []string {
	var out []string
	add := func(name string, set bool) {
		if set {
			out = append(out, name)
		}
	}
	add("url", pr.URL != "")
	add("json_path", pr.JSONPath != "")
	add("pattern", pr.Pattern != "")
	add("auth", pr.Auth != nil)
	add("repo", pr.Repo != "")
	add("environment", pr.Environment != "")
	add("token_env", pr.TokenEnv != "")
	add("namespace", pr.Namespace != "")
	add("deployment", pr.Deployment != "")
	add("container", pr.Container != "")
	add("tag_pattern", pr.TagPattern != "")
	return out
}

func (v *validator) probe(p string, pr Probe) {
	allowed, ok := probeFields[pr.Driver]
	if !ok {
		v.err(p+".driver", fmt.Sprintf("must be one of %s, %s, %s (got %q)",
			ProbeGitHubDeployments, ProbeHTTPJSON, ProbeK8sImage, pr.Driver))
		return
	}
	for _, f := range pr.setFields() {
		if !allowed[f] {
			v.err(p+"."+f, "is not used by driver "+pr.Driver)
		}
	}

	switch pr.Driver {
	case ProbeHTTPJSON:
		u, err := url.Parse(pr.URL)
		if pr.URL == "" {
			v.err(p+".url", "is required")
		} else if err != nil || (u.Scheme != "https" && u.Scheme != "http") || u.Host == "" {
			v.err(p+".url", "must be an absolute http(s) URL")
		} else if pr.Auth != nil && u.Scheme == "http" && !isLoopback(u.Hostname()) {
			v.err(p+".url", "must be https when auth is set (the token would cross the network in clear text)")
		}
		if !jsonPathRe.MatchString(pr.JSONPath) {
			v.err(p+".json_path", "must be a dotted path like checks.build.status")
		}
		if pr.Pattern == "" {
			v.err(p+".pattern", "is required and must have a (?P<sha>…) group")
		} else {
			v.regex(p+".pattern", pr.Pattern, "sha")
		}
		if a := pr.Auth; a != nil {
			if !headerRe.MatchString(a.Header) {
				v.err(p+".auth.header", "must be an HTTP header name")
			}
			if !envNameRe.MatchString(a.ValueEnv) {
				v.err(p+".auth.value_env", "must be an environment variable name")
			}
		}
	case ProbeGitHubDeployments:
		if !repoRe.MatchString(pr.Repo) {
			v.err(p+".repo", "must be owner/name")
		}
		if strings.TrimSpace(pr.Environment) == "" {
			v.err(p+".environment", "is required (the GitHub deployment environment name)")
		}
		if !envNameRe.MatchString(pr.TokenEnv) {
			v.err(p+".token_env", "must be an environment variable name")
		}
	case ProbeK8sImage:
		v.warn(p, "k8s_image is not implemented in phase 1 and will be skipped")
		if !k8sNameRe.MatchString(pr.Namespace) {
			v.err(p+".namespace", "must be a Kubernetes name")
		}
		if !k8sNameRe.MatchString(pr.Deployment) {
			v.err(p+".deployment", "must be a Kubernetes name")
		}
		if pr.Container != "" && !k8sNameRe.MatchString(pr.Container) {
			v.err(p+".container", "must be a Kubernetes name")
		}
		if pr.TagPattern == "" {
			v.err(p+".tag_pattern", "is required and must have a (?P<sha>…) group")
		} else {
			v.regex(p+".tag_pattern", pr.TagPattern, "sha")
		}
	}
}

func (v *validator) regex(p, expr, mustGroup string) {
	re, err := regexp.Compile(expr)
	if err != nil {
		v.err(p, "is not a valid regular expression: "+err.Error())
		return
	}
	if mustGroup != "" && re.SubexpIndex(mustGroup) < 0 {
		v.err(p, fmt.Sprintf("must have a named group (?P<%s>…)", mustGroup))
	}
}

func (v *validator) bucket(p, b string) {
	switch {
	case b == "":
		v.err(p, "is required")
	case !bucketRe.MatchString(b) || strings.Contains(b, ".."):
		v.err(p, "is not a valid S3 bucket name")
	case strings.HasPrefix(strings.ToUpper(b), "TODO"):
		v.err(p, "is still a TODO placeholder")
	}
}

func (v *validator) s3Prefix(p, pre string, required bool) {
	switch {
	case pre == "" && required:
		v.err(p, "is required (an IAM policy can only be scoped to a prefix)")
	case strings.HasPrefix(pre, "/"):
		v.err(p, "must not start with /")
	case strings.HasPrefix(strings.ToUpper(pre), "TODO"):
		v.err(p, "is still a TODO placeholder")
	}
}

// relPath accepts clean, relative paths that stay inside the project.
func (v *validator) relPath(p, s string, required bool) {
	if s == "" {
		if required {
			v.err(p, "is required")
		}
		return
	}
	clean := path.Clean(s)
	if path.IsAbs(s) || clean == ".." || strings.HasPrefix(clean, "../") || strings.Contains(s, `\`) {
		v.err(p, "must be a relative path inside the project")
	}
}

func isLoopback(host string) bool {
	return host == "localhost" || host == "127.0.0.1" || host == "::1"
}
