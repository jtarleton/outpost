package config

import (
	"regexp"
	"strconv"

	"gopkg.in/yaml.v3"
)

// secretPatterns match values that are credentials, not references to them.
// .outpost.yml is committed, so any hit is refused outright. Messages name the
// path and the kind only; the matched value is never echoed.
var secretPatterns = []struct {
	kind string
	re   *regexp.Regexp
}{
	{"an AWS access key ID", regexp.MustCompile(`\b(AKIA|ASIA)[0-9A-Z]{16}\b`)},
	{"a GitHub token", regexp.MustCompile(`\bgh[pousr]_[A-Za-z0-9]{30,}`)},
	{"a GitHub token", regexp.MustCompile(`\bgithub_pat_[A-Za-z0-9_]{20,}`)},
	{"a bearer token", regexp.MustCompile(`(?i)^\s*bearer\s+\S{8,}`)},
	{"a private key", regexp.MustCompile(`-----BEGIN [A-Z ]*PRIVATE KEY-----`)},
	{"a URL with embedded credentials", regexp.MustCompile(`^[a-z][a-z0-9+.-]*://[^/@\s:]+:[^/@\s]+@`)},
}

var (
	awsSecretShape = regexp.MustCompile(`^[A-Za-z0-9/+]{40}$`)
	hexOnly        = regexp.MustCompile(`^[0-9a-fA-F]+$`)
	hasUpper       = regexp.MustCompile(`[A-Z]`)
	hasLower       = regexp.MustCompile(`[a-z]`)
	hasDigit       = regexp.MustCompile(`[0-9]`)
)

// looksLikeAWSSecret is deliberately narrow: exactly 40 base64-ish characters,
// mixed case and digits, and not hex (a 40-char git SHA must not trip it).
func looksLikeAWSSecret(v string) bool {
	return awsSecretShape.MatchString(v) && !hexOnly.MatchString(v) &&
		hasUpper.MatchString(v) && hasLower.MatchString(v) && hasDigit.MatchString(v)
}

// scanSecrets walks every scalar in the document, keys included, so a secret
// under an unknown or misspelled key is still caught before strict decoding.
func scanSecrets(root *yaml.Node) []Problem {
	var out []Problem
	var walk func(n *yaml.Node, path string)
	walk = func(n *yaml.Node, path string) {
		switch n.Kind {
		case yaml.DocumentNode:
			for _, c := range n.Content {
				walk(c, path)
			}
		case yaml.MappingNode:
			for i := 0; i+1 < len(n.Content); i += 2 {
				k, v := n.Content[i], n.Content[i+1]
				p := joinPath(path, k.Value)
				walk(k, p)
				walk(v, p)
			}
		case yaml.SequenceNode:
			for i, c := range n.Content {
				walk(c, path+"["+strconv.Itoa(i)+"]")
			}
		case yaml.AliasNode:
			// The anchor is scanned where it is defined.
		case yaml.ScalarNode:
			if kind := secretKind(n.Value); kind != "" {
				out = append(out, Problem{path, "value looks like " + kind +
					"; secrets don't belong in a committed file. Use an *_env field or an AWS profile"})
			}
		}
	}
	walk(root, "")
	return out
}

func secretKind(v string) string {
	for _, p := range secretPatterns {
		if p.re.MatchString(v) {
			return p.kind
		}
	}
	if looksLikeAWSSecret(v) {
		return "an AWS secret access key"
	}
	return ""
}

func joinPath(base, key string) string {
	if base == "" {
		return key
	}
	return base + "." + key
}
