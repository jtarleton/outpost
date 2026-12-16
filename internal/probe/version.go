package probe

import (
	"encoding/json"
	"errors"
	"fmt"
	"regexp"
	"strconv"
	"strings"
)

// Version is a parsed version string.
type Version struct {
	Release string
	SHA     string // lowercase hex, 6–40 chars
}

var hexSHA = regexp.MustCompile(`^[0-9a-f]{6,40}$`)

// ParseVersion applies pattern (which must have a `sha` group and may have a
// `release` group) to s. The whole value must match; a partial match on a
// status page is how wrong SHAs get recorded.
func ParseVersion(pattern *regexp.Regexp, s string) (Version, error) {
	s = strings.TrimSpace(s)
	shaIdx := pattern.SubexpIndex("sha")
	if shaIdx < 0 {
		return Version{}, errors.New("pattern has no (?P<sha>…) group")
	}
	m := pattern.FindStringSubmatchIndex(s)
	if m == nil {
		return Version{}, fmt.Errorf("value %q does not match the version pattern", truncate(s, 80))
	}
	if m[0] != 0 || m[1] != len(s) {
		return Version{}, fmt.Errorf("pattern matched only part of %q; anchor it with ^…$", truncate(s, 80))
	}
	group := func(i int) string {
		if i < 0 || m[2*i] < 0 {
			return ""
		}
		return s[m[2*i]:m[2*i+1]]
	}
	v := Version{
		Release: group(pattern.SubexpIndex("release")),
		SHA:     strings.ToLower(group(shaIdx)),
	}
	if !hexSHA.MatchString(v.SHA) {
		return Version{}, fmt.Errorf("sha group captured %q, which is not 6–40 hex characters", truncate(v.SHA, 50))
	}
	return v, nil
}

// LookupPath walks a dotted path through decoded JSON. Numeric segments index
// arrays. The leaf must be a string or a number.
func LookupPath(doc any, path string) (string, error) {
	cur := doc
	walked := ""
	for _, seg := range strings.Split(path, ".") {
		if walked == "" {
			walked = seg
		} else {
			walked += "." + seg
		}
		switch node := cur.(type) {
		case map[string]any:
			next, ok := node[seg]
			if !ok {
				return "", fmt.Errorf("JSON has no key at %s", walked)
			}
			cur = next
		case []any:
			i, err := strconv.Atoi(seg)
			if err != nil || i < 0 || i >= len(node) {
				return "", fmt.Errorf("JSON array at %s has no index %q", walked, seg)
			}
			cur = node[i]
		default:
			return "", fmt.Errorf("JSON at %s is not an object or array", walked)
		}
	}
	switch leaf := cur.(type) {
	case string:
		return leaf, nil
	case json.Number:
		return leaf.String(), nil
	case float64:
		return strconv.FormatFloat(leaf, 'f', -1, 64), nil
	case nil:
		return "", fmt.Errorf("JSON at %s is null", path)
	default:
		return "", fmt.Errorf("JSON at %s is a %T, not a string", path, cur)
	}
}

// SameCommit compares SHAs of possibly different lengths by prefix. Two short
// SHAs that agree on their common prefix are treated as the same commit; git
// resolution later turns any ambiguity into a hard error.
func SameCommit(a, b string) bool {
	a, b = strings.ToLower(a), strings.ToLower(b)
	if a == "" || b == "" {
		return false
	}
	if len(a) > len(b) {
		a, b = b, a
	}
	return strings.HasPrefix(b, a)
}

func truncate(s string, n int) string {
	if len(s) <= n {
		return s
	}
	return s[:n] + "…"
}

func mustCompile(expr string) *regexp.Regexp {
	return regexp.MustCompile(expr)
}
