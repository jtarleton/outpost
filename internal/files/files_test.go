package files

import (
	"bytes"
	"context"
	"errors"
	"io"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"
)

var gen = time.Date(2026, 12, 16, 4, 0, 0, 0, time.UTC)

func TestRenderSettings(t *testing.T) {
	got := RenderSettings(Settings{Source: "prod", ProxyOrigin: "https://www.example.com/", Generated: gen})
	for _, want := range []string{
		"<?php",
		"$settings['config_exclude_modules'][] = 'stage_file_proxy';",
		"$settings['config_exclude_modules'][] = 'outpost';",
		"$config['stage_file_proxy.settings']['origin'] = 'https://www.example.com';",
		"Source: prod. Generated: 2026-12-16T04:00:00Z.",
		"$config['system.mail']['mailer_dsn'] = ['scheme' => 'smtp', 'host' => 'localhost', 'port' => 1025",
	} {
		if !strings.Contains(got, want) {
			t.Errorf("missing %q in:\n%s", want, got)
		}
	}

	noProxy := RenderSettings(Settings{Source: "prod", Generated: gen})
	if strings.Contains(noProxy, "origin") {
		t.Error("origin written without a proxy")
	}
}

func TestRenderSettingsEscapes(t *testing.T) {
	got := RenderSettings(Settings{Source: "x */ evil", ProxyOrigin: `https://ex.com/a'b\c`, Generated: gen})
	if !strings.Contains(got, `'https://ex.com/a\'b\\c'`) {
		t.Errorf("origin not escaped:\n%s", got)
	}
	if strings.Count(got, "*/") != 1 {
		t.Errorf("comment can be closed by the source name:\n%s", got)
	}
}

func TestEnsureInclude(t *testing.T) {
	cases := []struct {
		name, in string
		changed  bool
	}{
		{"empty file", "", true},
		{"existing settings", "<?php\n\n$config['system.logging']['error_level'] = 'verbose';\n", true},
		{"no trailing newline", "<?php\n$x = 1;", true},
		{"stale block", "<?php\n" + beginMarker + "\ninclude 'old.php';\n" + endMarker + "\n$y = 2;\n", true},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			out, changed := EnsureInclude(c.in)
			if changed != c.changed {
				t.Fatalf("changed = %v", changed)
			}
			if strings.Count(out, beginMarker) != 1 || !strings.Contains(out, "include __DIR__ . '/settings.outpost.php';") {
				t.Fatalf("bad output:\n%s", out)
			}
			if !strings.HasPrefix(out, "<?php") {
				t.Fatalf("lost the php tag:\n%s", out)
			}
			again, changed2 := EnsureInclude(out)
			if changed2 || again != out {
				t.Fatalf("not idempotent:\n%s\n---\n%s", out, again)
			}
		})
	}
	// Content around a refreshed block is preserved.
	out, _ := EnsureInclude("<?php\n" + beginMarker + "\nold\n" + endMarker + "\n$y = 2;\n")
	if !strings.HasSuffix(out, "$y = 2;\n") || strings.Contains(out, "old") {
		t.Fatalf("surroundings not preserved:\n%s", out)
	}
}

func TestSettingsIncludesLocal(t *testing.T) {
	active := "<?php\nif (file_exists($app_root . '/' . $site_path . '/settings.local.php')) {\n  include $app_root . '/' . $site_path . '/settings.local.php';\n}\n"
	commented := "<?php\n# if (file_exists($app_root . '/' . $site_path . '/settings.local.php')) {\n#   include $app_root . '/' . $site_path . '/settings.local.php';\n# }\n"
	if !SettingsIncludesLocal(active) {
		t.Error("active include not detected")
	}
	if SettingsIncludesLocal(commented) {
		t.Error("commented include detected")
	}
}

func TestSafeRel(t *testing.T) {
	good := map[string]string{
		"a.jpg":                 "a.jpg",
		"2026-12/photo one.png": "2026-12/photo one.png",
		"inline-images/./x.gif": "inline-images/x.gif",
	}
	for in, want := range good {
		if got, ok := SafeRel(in); !ok || got != want {
			t.Errorf("SafeRel(%q) = %q, %v", in, got, ok)
		}
	}
	for _, bad := range []string{"", ".", "..", "../settings.php", "a/../../x", "/etc/passwd", `a\..\b`, "a\x00b", "x/.."} {
		if got, ok := SafeRel(bad); ok {
			t.Errorf("SafeRel(%q) accepted as %q", bad, got)
		}
	}
}

func TestPlanSync(t *testing.T) {
	mod := time.Date(2026, 12, 15, 10, 0, 0, 0, time.UTC)
	remote := []Remote{
		{Key: "files/", Size: 0},
		{Key: "files/new.jpg", Size: 10, LastModified: mod},
		{Key: "files/same.jpg", Size: 20, LastModified: mod},
		{Key: "files/changed-size.jpg", Size: 31, LastModified: mod},
		{Key: "files/newer-remote.jpg", Size: 40, LastModified: mod.Add(time.Hour)},
		{Key: "files/styles/thumb/a.jpg", Size: 5, LastModified: mod},
		{Key: "files/css/css_x.css", Size: 5, LastModified: mod},
		{Key: "files/stylesheet.css", Size: 6, LastModified: mod}, // not under styles/
		{Key: "files/../../settings.php", Size: 1, LastModified: mod},
		{Key: "other/x.jpg", Size: 1, LastModified: mod},
	}
	local := map[string]Local{
		"same.jpg":         {Size: 20, ModTime: mod.Add(500 * time.Millisecond)},
		"changed-size.jpg": {Size: 30, ModTime: mod},
		"newer-remote.jpg": {Size: 40, ModTime: mod},
	}
	p := PlanSync("files/", remote, local, []string{"styles/", "css/", "js/", "php/"})
	var rels []string
	for _, tr := range p.Transfers {
		rels = append(rels, tr.Rel)
	}
	if got := strings.Join(rels, ","); got != "new.jpg,changed-size.jpg,newer-remote.jpg,stylesheet.css" {
		t.Fatalf("transfers = %s", got)
	}
	if p.Skipped != 1 || p.Excluded != 2 || len(p.Unsafe) != 2 || p.Bytes != 10+31+40+6 {
		t.Fatalf("plan = %+v", p)
	}
}

type memGetter struct {
	mu    sync.Mutex
	objs  map[string]string
	fail  string
	calls int
}

func (m *memGetter) Open(_ context.Context, _, key string) (io.ReadCloser, int64, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.calls++
	if key == m.fail {
		return nil, 0, errors.New("AccessDenied")
	}
	b := m.objs[key]
	return io.NopCloser(bytes.NewReader([]byte(b))), int64(len(b)), nil
}

func TestSyncEndToEnd(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "files")
	mod := time.Date(2026, 12, 15, 10, 0, 0, 0, time.UTC)
	g := &memGetter{objs: map[string]string{
		"p/a.jpg":          "aaaa",
		"p/sub/deep/b.png": "bbbbbbbb",
		"p/styles/x.jpg":   "skip",
	}}
	remote := []Remote{
		{Key: "p/a.jpg", Size: 4, LastModified: mod},
		{Key: "p/sub/deep/b.png", Size: 8, LastModified: mod},
		{Key: "p/styles/x.jpg", Size: 4, LastModified: mod},
	}
	os.MkdirAll(dir, 0o755)
	os.WriteFile(filepath.Join(dir, "local-upload.pdf"), []byte("mine"), 0o644)

	local, err := ScanLocal(dir)
	if err != nil {
		t.Fatal(err)
	}
	p := PlanSync("p/", remote, local, []string{"styles/"})
	var last [4]int64
	err = Execute(context.Background(), g, "b", dir, p, 2, func(d, total int, b, tb int64) {
		last = [4]int64{int64(d), int64(total), b, tb}
	})
	if err != nil {
		t.Fatal(err)
	}
	if last != [4]int64{2, 2, 12, 12} {
		t.Fatalf("final progress = %v", last)
	}
	if b, _ := os.ReadFile(filepath.Join(dir, "sub", "deep", "b.png")); string(b) != "bbbbbbbb" {
		t.Fatalf("b.png = %q", b)
	}
	if fi, _ := os.Stat(filepath.Join(dir, "a.jpg")); !fi.ModTime().Equal(mod) {
		t.Fatalf("mtime not set to LastModified: %v", fi.ModTime())
	}
	if _, err := os.Stat(filepath.Join(dir, "styles")); err == nil {
		t.Fatal("excluded directory was synced")
	}
	if b, _ := os.ReadFile(filepath.Join(dir, "local-upload.pdf")); string(b) != "mine" {
		t.Fatal("local-only file was touched")
	}

	// Second run: nothing to do.
	local, _ = ScanLocal(dir)
	p2 := PlanSync("p/", remote, local, []string{"styles/"})
	if len(p2.Transfers) != 0 || p2.Skipped != 2 {
		t.Fatalf("second plan = %+v", p2)
	}
	entries, _ := filepath.Glob(filepath.Join(dir, ".outpost-*"))
	if len(entries) != 0 {
		t.Fatalf("temp files left: %v", entries)
	}
}

func TestSyncFailureStopsAndLeavesNoPartials(t *testing.T) {
	dir := t.TempDir()
	g := &memGetter{objs: map[string]string{"a": "1", "b": "2"}, fail: "b"}
	p := SyncPlan{Transfers: []Transfer{{Key: "a", Rel: "a", Size: 1}, {Key: "b", Rel: "b", Size: 1}}}
	err := Execute(context.Background(), g, "x", dir, p, 1, nil)
	if err == nil || !strings.Contains(err.Error(), "b: AccessDenied") {
		t.Fatalf("got %v", err)
	}
	if _, err := os.Stat(filepath.Join(dir, "b")); err == nil {
		t.Fatal("failed object written")
	}
}

func TestFetchRefusesEscapes(t *testing.T) {
	dir := t.TempDir()
	g := &memGetter{objs: map[string]string{"k": "x"}}
	for _, rel := range []string{"../evil", "/abs", "a/../../evil"} {
		if _, err := fetch(context.Background(), g, "b", dir, Transfer{Key: "k", Rel: rel}); err == nil {
			t.Errorf("fetch accepted %q", rel)
		}
	}
	if g.calls != 0 {
		t.Fatal("unsafe paths reached the network")
	}
}

func TestShortReadFails(t *testing.T) {
	dir := t.TempDir()
	g := &memGetter{objs: map[string]string{"k": "abc"}}
	if _, err := fetch(context.Background(), g, "b", dir, Transfer{Key: "k", Rel: "k", Size: 10}); err == nil {
		t.Fatal("short read accepted")
	}
	if _, err := os.Stat(filepath.Join(dir, "k")); err == nil {
		t.Fatal("short file left in place")
	}
}

func TestScanLocalMissingDir(t *testing.T) {
	m, err := ScanLocal(filepath.Join(t.TempDir(), "nope"))
	if err != nil || len(m) != 0 {
		t.Fatalf("%v %v", m, err)
	}
}
