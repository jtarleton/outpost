package main

import (
	"bytes"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestConfigValidate(t *testing.T) {
	var out, errb bytes.Buffer
	code := run([]string{"config", "validate", "-f", "../../internal/config/testdata/widgetco.outpost.yml"}, &out, &errb)
	if code != 0 {
		t.Fatalf("exit %d: %s", code, errb.String())
	}
	if !strings.Contains(out.String(), "[prod stage]") {
		t.Fatalf("output = %q", out.String())
	}
}

func TestConfigValidateReportsProblems(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, ".outpost.yml")
	if err := os.WriteFile(path, []byte("version: 2\nproject: x\nsources: {}\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	var out, errb bytes.Buffer
	if code := run([]string{"config", "validate", "-f", path}, &out, &errb); code != 1 {
		t.Fatalf("exit %d, want 1", code)
	}
	for _, want := range []string{"version: must be 1", "sources: at least one"} {
		if !strings.Contains(errb.String(), want) {
			t.Errorf("stderr lacks %q:\n%s", want, errb.String())
		}
	}
}

func TestConfigValidateFindsFileWalkingUp(t *testing.T) {
	root := t.TempDir()
	src, err := os.ReadFile("../../internal/config/testdata/widgetco.outpost.yml")
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(root, ".outpost.yml"), src, 0o644); err != nil {
		t.Fatal(err)
	}
	deep := filepath.Join(root, "docroot", "modules")
	if err := os.MkdirAll(deep, 0o755); err != nil {
		t.Fatal(err)
	}
	t.Chdir(deep)
	t.Setenv("DDEV_APPROOT", "")

	var out, errb bytes.Buffer
	if code := run([]string{"config", "validate"}, &out, &errb); code != 0 {
		t.Fatalf("exit %d: %s", code, errb.String())
	}
}

func TestConfigSchemaIsJSON(t *testing.T) {
	var out, errb bytes.Buffer
	if code := run([]string{"config", "schema"}, &out, &errb); code != 0 {
		t.Fatalf("exit %d", code)
	}
	if !json.Valid(out.Bytes()) {
		t.Fatal("schema output is not valid JSON")
	}
}

func TestUnknownCommand(t *testing.T) {
	var out, errb bytes.Buffer
	if code := run([]string{"frobnicate"}, &out, &errb); code != 2 {
		t.Fatalf("exit %d, want 2", code)
	}
}
