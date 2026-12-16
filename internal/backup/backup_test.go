package backup

import (
	"context"
	"errors"
	"regexp"
	"strings"
	"testing"
	"time"

	"github.com/jtarleton/outpost/internal/config"
)

var lm = time.Date(2026, 12, 16, 3, 40, 0, 0, time.UTC)

func obj(key string, mod time.Time) Object { return Object{Key: key, Size: 100, LastModified: mod} }

func TestParseKeyTime(t *testing.T) {
	want := time.Date(2026, 12, 16, 3, 15, 0, 0, time.UTC)
	cases := []struct {
		ts, format string
		want       time.Time
		wantErr    bool
	}{
		{"1797391700", "unix", time.Unix(1797391700, 0).UTC(), false},
		{"1797391700123", "unix", time.UnixMilli(1797391700123).UTC(), false},
		{"nope", "unix", time.Time{}, true},
		{"20261216T031500Z", "", want, false},
		{"20261216T031500", "", want, false},
		{"20261216-031500", "", want, false},
		{"20261216031500", "", want, false},
		{"2026-12-16T03-15-00", "", want, false},
		{"2026-12-16-03-15-00", "", want, false},
		{"2026-12-16_03-15-00", "", want, false},
		{"2026-12-16T03:15:00Z", "", want, false},
		{"2026-12-16T05:15:00+02:00", "", want, false},
		{"2026-12-16", "", time.Date(2026, 12, 16, 0, 0, 0, 0, time.UTC), false},
		{"1797391700", "", time.Unix(1797391700, 0).UTC(), false},
		{"16/12/2026", "", time.Time{}, true},
		{"16.12.2026 03:15", "02.01.2006 15:04", want, false},
		{"2026-12-16", "02.01.2006 15:04", time.Time{}, true},
	}
	for _, c := range cases {
		got, err := ParseKeyTime(c.ts, c.format)
		if (err != nil) != c.wantErr {
			t.Errorf("ParseKeyTime(%q, %q) err = %v", c.ts, c.format, err)
			continue
		}
		if !c.wantErr && !got.Equal(c.want) {
			t.Errorf("ParseKeyTime(%q, %q) = %v, want %v", c.ts, c.format, got, c.want)
		}
		if !c.wantErr && got.Location() != time.UTC {
			t.Errorf("ParseKeyTime(%q) not UTC", c.ts)
		}
	}
}

func TestCandidates(t *testing.T) {
	r := Rule{Match: regexp.MustCompile(`\.sql\.gz$`), KeyPattern: regexp.MustCompile(`(?P<ts>\d{8}T\d{6})`)}
	objs := []Object{
		obj("prod/db/", lm),                            // directory marker
		obj("prod/db/site-20261214T030000.sql.gz", lm), // dated by key
		obj("prod/db/site-20261216T030000.sql.gz", lm.Add(-time.Hour)),
		obj("prod/db/site-20261215T030000.sql.gz", lm),
		obj("prod/db/site-20261216T030000.sql.gz.md5", lm),     // not a dump
		obj("prod/db/manual-export.sql.gz", lm.Add(time.Hour)), // no ts: LastModified
		obj("prod/db/files.tar.gz", lm),
	}
	got, skipped := Candidates(objs, r)
	var keys []string
	for _, b := range got {
		keys = append(keys, b.Key)
	}
	want := []string{
		"prod/db/manual-export.sql.gz",
		"prod/db/site-20261216T030000.sql.gz",
		"prod/db/site-20261215T030000.sql.gz",
		"prod/db/site-20261214T030000.sql.gz",
	}
	if strings.Join(keys, ",") != strings.Join(want, ",") {
		t.Fatalf("order =\n%v\nwant\n%v", keys, want)
	}
	if got[0].TimeSource != TimeFromLastModified || got[1].TimeSource != TimeFromKey {
		t.Fatalf("time sources: %s, %s", got[0].TimeSource, got[1].TimeSource)
	}
	if !got[1].Time.Equal(time.Date(2026, 12, 16, 3, 0, 0, 0, time.UTC)) {
		t.Fatalf("key time not used: %v", got[1].Time)
	}
	if len(skipped) != 0 {
		t.Fatalf("skipped = %v", skipped)
	}
}

func TestCandidatesUnparseableKeyTimeFallsBack(t *testing.T) {
	r := Rule{Match: regexp.MustCompile(`\.sql\.gz$`), KeyPattern: regexp.MustCompile(`-(?P<ts>[^.]+)\.sql`), KeyTimeFormat: "unix"}
	got, skipped := Candidates([]Object{obj("db/site-latest.sql.gz", lm)}, r)
	if len(got) != 1 || got[0].TimeSource != TimeFromLastModified || len(skipped) != 1 {
		t.Fatalf("got %+v skipped %v", got, skipped)
	}
}

func TestCandidatesOrderIsTotal(t *testing.T) {
	r := Rule{Match: regexp.MustCompile(`.`)}
	a, b := obj("db/a.sql.gz", lm), obj("db/b.sql.gz", lm)
	x, _ := Candidates([]Object{a, b}, r)
	y, _ := Candidates([]Object{b, a}, r)
	if x[0].Key != y[0].Key || x[0].Key != "db/b.sql.gz" {
		t.Fatalf("tie order depends on input: %s vs %s", x[0].Key, y[0].Key)
	}
}

func TestSelect(t *testing.T) {
	cands := []Backup{
		{Object: obj("prod/db/c.sql.gz", lm)},
		{Object: obj("prod/db/b.sql.gz", lm)},
		{Object: obj("other/b.sql.gz", lm)},
	}
	cases := []struct {
		key, want, wantErr string
	}{
		{"", "prod/db/c.sql.gz", ""},
		{"prod/db/b.sql.gz", "prod/db/b.sql.gz", ""},
		{"c.sql.gz", "prod/db/c.sql.gz", ""},
		{"b.sql.gz", "", "matches 2 keys"},
		{"z.sql.gz", "", "not found"},
	}
	for _, c := range cases {
		got, err := Select(cands, c.key)
		if c.wantErr != "" {
			if err == nil || !strings.Contains(err.Error(), c.wantErr) {
				t.Errorf("Select(%q): want error %q, got %v", c.key, c.wantErr, err)
			}
			continue
		}
		if err != nil || got.Key != c.want {
			t.Errorf("Select(%q) = %q, %v; want %q", c.key, got.Key, err, c.want)
		}
	}
	if _, err := Select(nil, ""); !errors.Is(err, ErrNoBackups) {
		t.Errorf("empty: %v", err)
	}
}

type fakeLister map[string][]Object // prefix -> objects

func (f fakeLister) List(_ context.Context, bucket, prefix string) ([]Object, error) {
	if bucket != "outpost-dummy-bucket" {
		return nil, errors.New("bucket does not exist")
	}
	return f[prefix], nil
}

func TestFindPrefersSanitizedPrefix(t *testing.T) {
	db := &config.DB{Bucket: "outpost-dummy-bucket", Prefix: "raw/", SanitizedPrefix: "clean/", Match: `\.sql\.gz$`}
	l := fakeLister{
		"raw/":   {obj("raw/new.sql.gz", lm.Add(time.Hour))},
		"clean/": {obj("clean/old.sql.gz", lm)},
	}
	b, _, err := Find(context.Background(), l, db, "")
	if err != nil {
		t.Fatal(err)
	}
	if b.Key != "clean/old.sql.gz" || !b.Sanitized || b.Bucket != "outpost-dummy-bucket" {
		t.Fatalf("got %+v; sanitized backups win even when older", b)
	}

	// Empty sanitized prefix falls back, with a note.
	l["clean/"] = nil
	b, notes, err := Find(context.Background(), l, db, "")
	if err != nil || b.Key != "raw/new.sql.gz" || b.Sanitized {
		t.Fatalf("fallback: %+v %v", b, err)
	}
	if len(notes) != 1 || !strings.Contains(notes[0], "sanitized_prefix") {
		t.Fatalf("notes = %v", notes)
	}

	// An explicit raw key is found in prefix.
	l["clean/"] = []Object{obj("clean/old.sql.gz", lm)}
	if b, _, err := Find(context.Background(), l, db, "raw/new.sql.gz"); err != nil || b.Sanitized {
		t.Fatalf("explicit raw key: %+v %v", b, err)
	}
}

func TestFindErrors(t *testing.T) {
	db := &config.DB{Bucket: "outpost-dummy-bucket", Prefix: "raw/", Match: `\.sql\.gz$`}
	_, _, err := Find(context.Background(), fakeLister{}, db, "")
	if !errors.Is(err, ErrNoBackups) || !strings.Contains(err.Error(), "s3://outpost-dummy-bucket/raw/") {
		t.Fatalf("got %v", err)
	}
	db.Bucket = "missing"
	if _, _, err := Find(context.Background(), fakeLister{}, db, ""); err == nil || !strings.Contains(err.Error(), "bucket does not exist") {
		t.Fatalf("got %v", err)
	}
}
