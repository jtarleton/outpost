package drupal

import (
	"os"
	"path/filepath"
	"reflect"
	"testing"
)

// coreExtension is core.extension as Drupal 11 stores it.
const coreExtension = `a:4:{s:5:"_core";a:1:{s:19:"default_config_hash";s:3:"abc";}s:6:"module";a:4:{s:5:"block";i:0;s:11:"block_field";i:0;s:4:"node";i:0;s:8:"standard";i:1000;}s:5:"theme";a:2:{s:5:"claro";i:0;s:10:"knowles_jt";i:0;}s:7:"profile";s:8:"standard";}`

func TestParseCoreExtension(t *testing.T) {
	ext, err := ParseCoreExtension([]byte(coreExtension))
	if err != nil {
		t.Fatal(err)
	}
	want := Extensions{
		Modules: []string{"block", "block_field", "node", "standard"},
		Themes:  []string{"claro", "knowles_jt"},
		Profile: "standard",
	}
	if !reflect.DeepEqual(ext, want) {
		t.Fatalf("got %+v", ext)
	}
}

func TestParseCoreExtensionRejectsGarbage(t *testing.T) {
	for _, in := range []string{"", "x", `a:1:{s:6:"module";`, `s:3:"abc";`, `a:1:{s:6:"module";O:8:"stdClass":0:{}}`, `a:1:{s:9:"module";i:0;}`} {
		if _, err := ParseCoreExtension([]byte(in)); err == nil {
			t.Errorf("%q: no error", in)
		}
	}
}

func TestParserScalars(t *testing.T) {
	p := &phpParser{s: `a:5:{i:0;b:1;i:1;d:1.5;i:2;N;i:3;s:4:"a"b;";i:4;a:0:{}}`}
	v, err := p.value()
	if err != nil {
		t.Fatal(err)
	}
	arr := v.(phpArray)
	if !reflect.DeepEqual(arr.keys, []string{"0", "1", "2", "3", "4"}) || arr.vals[0] != true || arr.vals[1] != 1.5 || arr.vals[2] != nil || arr.vals[3] != `a"b;` {
		t.Fatalf("got %+v", arr)
	}
}

func TestAvailableAndMissing(t *testing.T) {
	doc := t.TempDir()
	for _, p := range []string{
		"core/modules/block/block.info.yml",
		"core/modules/node/node.info.yml",
		"core/profiles/standard/standard.info.yml",
		"core/themes/claro/claro.info.yml",
		"modules/contrib/webform/webform.info.yml",
		"modules/contrib/x/node_modules/pkg/block_field.info.yml", // skipped
		"sites/default/files/knowles_jt.info.yml",                 // skipped
	} {
		full := filepath.Join(doc, p)
		os.MkdirAll(filepath.Dir(full), 0o755)
		os.WriteFile(full, []byte("name: x\n"), 0o644)
	}
	avail, err := Available(doc)
	if err != nil {
		t.Fatal(err)
	}
	ext, _ := ParseCoreExtension([]byte(coreExtension))
	got := ext.Missing(avail)
	want := []string{"module block_field", "theme knowles_jt"}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("missing = %v, want %v", got, want)
	}
}

func TestAvailableEmptyDocroot(t *testing.T) {
	if _, err := Available(t.TempDir()); err == nil {
		t.Fatal("no error for a docroot without Drupal")
	}
}
