// Package drupal answers questions about a Drupal codebase and database that
// outpostd needs without bootstrapping Drupal.
package drupal

import (
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
)

// Extensions is what a site's core.extension config enables.
type Extensions struct {
	Modules []string
	Themes  []string
	Profile string
}

// ParseCoreExtension reads core.extension as stored in the config table: a
// PHP-serialized array with "module" and "theme" maps of name => weight.
func ParseCoreExtension(data []byte) (Extensions, error) {
	p := &phpParser{s: string(data)}
	v, err := p.value()
	if err != nil {
		return Extensions{}, fmt.Errorf("core.extension: %w", err)
	}
	top, ok := v.(phpArray)
	if !ok {
		return Extensions{}, errors.New("core.extension: not an array")
	}
	var ext Extensions
	for i, k := range top.keys {
		switch k {
		case "module", "theme":
			m, ok := top.vals[i].(phpArray)
			if !ok {
				return Extensions{}, fmt.Errorf("core.extension: %s is not an array", k)
			}
			names := append([]string(nil), m.keys...)
			sort.Strings(names)
			if k == "module" {
				ext.Modules = names
			} else {
				ext.Themes = names
			}
		case "profile":
			if s, ok := top.vals[i].(string); ok {
				ext.Profile = s
			}
		}
	}
	if ext.Modules == nil {
		return Extensions{}, errors.New("core.extension: no module list")
	}
	return ext, nil
}

// Available returns the machine names of every module, theme and profile
// with an .info.yml file under the docroot. Uploaded files, node_modules and
// VCS directories are skipped.
func Available(docroot string) (map[string]bool, error) {
	found := map[string]bool{}
	for _, dir := range []string{"core", "modules", "themes", "profiles", "sites"} {
		base := filepath.Join(docroot, dir)
		if _, err := os.Stat(base); err != nil {
			continue
		}
		err := filepath.WalkDir(base, func(p string, d fs.DirEntry, err error) error {
			if err != nil {
				if p == base {
					return err
				}
				return nil // unreadable subdirectory: skip it
			}
			if d.IsDir() {
				switch d.Name() {
				case "node_modules", ".git", "files", "private":
					return filepath.SkipDir
				}
				return nil
			}
			if name, ok := strings.CutSuffix(d.Name(), ".info.yml"); ok && name != "" {
				found[name] = true
			}
			return nil
		})
		if err != nil {
			return nil, err
		}
	}
	if len(found) == 0 {
		return nil, fmt.Errorf("no Drupal extensions found under %s", docroot)
	}
	return found, nil
}

// Missing lists the enabled extensions that aren't available, as
// "module name" / "theme name", modules first.
func (e Extensions) Missing(available map[string]bool) []string {
	var out []string
	for _, m := range e.Modules {
		if !available[m] {
			out = append(out, "module "+m)
		}
	}
	for _, t := range e.Themes {
		if !available[t] {
			out = append(out, "theme "+t)
		}
	}
	return out
}

// phpArray keeps keys in order; integer keys are stored as their decimal
// text.
type phpArray struct {
	keys []string
	vals []any
}

// phpParser is a minimal unserialize(): arrays, strings, ints, floats,
// booleans and null — everything config data holds. Objects are refused.
type phpParser struct {
	s   string
	pos int
}

func (p *phpParser) fail(msg string) error {
	return fmt.Errorf("bad serialized data at byte %d: %s", p.pos, msg)
}

func (p *phpParser) expect(c byte) error {
	if p.pos >= len(p.s) || p.s[p.pos] != c {
		return p.fail(fmt.Sprintf("want %q", c))
	}
	p.pos++
	return nil
}

// until returns the text up to (not including) c and moves past c.
func (p *phpParser) until(c byte) (string, error) {
	i := strings.IndexByte(p.s[p.pos:], c)
	if i < 0 {
		return "", p.fail(fmt.Sprintf("no %q", c))
	}
	t := p.s[p.pos : p.pos+i]
	p.pos += i + 1
	return t, nil
}

func (p *phpParser) value() (any, error) {
	if p.pos+1 >= len(p.s) {
		return nil, p.fail("truncated")
	}
	kind := p.s[p.pos]
	if kind == 'N' {
		p.pos++
		return nil, p.expect(';')
	}
	p.pos++
	if err := p.expect(':'); err != nil {
		return nil, err
	}
	switch kind {
	case 'i', 'd', 'b':
		t, err := p.until(';')
		if err != nil {
			return nil, err
		}
		if kind == 'd' {
			return strconv.ParseFloat(t, 64)
		}
		n, err := strconv.ParseInt(t, 10, 64)
		if err != nil {
			return nil, p.fail(err.Error())
		}
		if kind == 'b' {
			return n != 0, nil
		}
		return n, nil
	case 's':
		t, err := p.until(':')
		if err != nil {
			return nil, err
		}
		n, err := strconv.Atoi(t)
		if err != nil || n < 0 {
			return nil, p.fail("bad string length")
		}
		if err := p.expect('"'); err != nil {
			return nil, err
		}
		if p.pos+n > len(p.s) {
			return nil, p.fail("string runs past the end")
		}
		str := p.s[p.pos : p.pos+n]
		p.pos += n
		if err := p.expect('"'); err != nil {
			return nil, err
		}
		return str, p.expect(';')
	case 'a':
		t, err := p.until(':')
		if err != nil {
			return nil, err
		}
		n, err := strconv.Atoi(t)
		if err != nil || n < 0 {
			return nil, p.fail("bad array length")
		}
		if err := p.expect('{'); err != nil {
			return nil, err
		}
		arr := phpArray{}
		for i := 0; i < n; i++ {
			k, err := p.value()
			if err != nil {
				return nil, err
			}
			var key string
			switch k := k.(type) {
			case string:
				key = k
			case int64:
				key = strconv.FormatInt(k, 10)
			default:
				return nil, p.fail("array key is not a string or int")
			}
			v, err := p.value()
			if err != nil {
				return nil, err
			}
			arr.keys = append(arr.keys, key)
			arr.vals = append(arr.vals, v)
		}
		return arr, p.expect('}')
	}
	return nil, p.fail(fmt.Sprintf("unsupported type %q", kind))
}
