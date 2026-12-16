// Package backup finds a source's database backups and picks one.
//
// Listing is I/O behind the Lister interface (S3 in phase 1); everything that
// decides — which keys are backups, when each was taken, which one to use —
// is pure and lives in this file.
package backup

import (
	"context"
	"errors"
	"fmt"
	"io"
	"path"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/jtarleton/outpost/internal/config"
)

// Object is one listed object.
type Object struct {
	Key          string    `json:"key"`
	Size         int64     `json:"size"`
	LastModified time.Time `json:"last_modified"`
}

// TimeSource says where a backup's time came from, which grades how far to
// trust a SHA pairing made from it.
type TimeSource string

const (
	TimeFromKey          TimeSource = "key"           // parsed from the object key
	TimeFromLastModified TimeSource = "last_modified" // upload finish time
)

// Backup is a candidate dump.
type Backup struct {
	Object
	Bucket     string     `json:"bucket"`
	Time       time.Time  `json:"time"`
	TimeSource TimeSource `json:"time_source"`
	// Sanitized is true when the backup came from the source's
	// sanitized_prefix, i.e. it was scrubbed before upload.
	Sanitized bool `json:"sanitized"`
}

// Lister lists objects under a prefix.
type Lister interface {
	List(ctx context.Context, bucket, prefix string) ([]Object, error)
}

// Store is everything a pull needs from object storage: list, prove access,
// and stream one object. Read-only by construction.
type Store interface {
	Lister
	Check(ctx context.Context, bucket, prefix string) error
	Open(ctx context.Context, bucket, key string) (io.ReadCloser, int64, error)
}

// Rule is the compiled selection policy for one prefix.
type Rule struct {
	Match         *regexp.Regexp
	KeyPattern    *regexp.Regexp // optional; must have a ts group
	KeyTimeFormat string         // "unix", a Go layout, or "" for auto
}

// RuleFor compiles a source's DB config (already validated).
func RuleFor(db *config.DB) Rule {
	r := Rule{Match: regexp.MustCompile(db.Match), KeyTimeFormat: db.KeyTimeFormat}
	if db.KeyPattern != "" {
		r.KeyPattern = regexp.MustCompile(db.KeyPattern)
	}
	return r
}

// autoLayouts are tried in order when key_time_format is empty. All are read
// as UTC: backup CronJobs run in UTC and a key carries no zone.
var autoLayouts = []string{
	"20060102T150405Z",
	"20060102T150405",
	"20060102-150405",
	"20060102_150405",
	"20060102150405",
	"2006-01-02T15:04:05Z07:00",
	"2006-01-02T15-04-05",
	"2006-01-02-15-04-05",
	"2006-01-02_15-04-05",
	"2006-01-02-1504",
	"2006-01-02",
	"20060102",
}

// ParseKeyTime parses a ts capture. "unix" accepts seconds or milliseconds.
func ParseKeyTime(ts, format string) (time.Time, error) {
	switch format {
	case config.KeyTimeUnix:
		n, err := strconv.ParseInt(ts, 10, 64)
		if err != nil {
			return time.Time{}, fmt.Errorf("ts %q is not a unix timestamp", ts)
		}
		if len(ts) >= 13 {
			return time.UnixMilli(n).UTC(), nil
		}
		return time.Unix(n, 0).UTC(), nil
	case "":
		for _, l := range autoLayouts {
			if t, err := time.Parse(l, ts); err == nil {
				return t.UTC(), nil
			}
		}
		// Bare 10- or 13-digit numbers are almost certainly epochs.
		if len(ts) == 10 || len(ts) == 13 {
			if _, err := strconv.ParseInt(ts, 10, 64); err == nil {
				return ParseKeyTime(ts, config.KeyTimeUnix)
			}
		}
		return time.Time{}, fmt.Errorf("can't tell the time format of %q; set key_time_format", ts)
	default:
		t, err := time.Parse(format, ts)
		if err != nil {
			return time.Time{}, fmt.Errorf("ts %q doesn't match key_time_format %q", ts, format)
		}
		return t.UTC(), nil
	}
}

// Candidates filters objects to backups, dates each, and sorts newest first
// (ties broken by key, descending, so the order is total). Objects that match
// but whose key time can't be parsed fall back to LastModified rather than
// vanishing; skipped reports them.
func Candidates(objs []Object, r Rule) (out []Backup, skipped []string) {
	for _, o := range objs {
		if strings.HasSuffix(o.Key, "/") || !r.Match.MatchString(o.Key) {
			continue
		}
		b := Backup{Object: o, Time: o.LastModified.UTC(), TimeSource: TimeFromLastModified}
		if r.KeyPattern != nil {
			if m := r.KeyPattern.FindStringSubmatch(o.Key); m != nil {
				ts := m[r.KeyPattern.SubexpIndex("ts")]
				if t, err := ParseKeyTime(ts, r.KeyTimeFormat); err == nil {
					b.Time, b.TimeSource = t, TimeFromKey
				} else {
					skipped = append(skipped, o.Key+": "+err.Error())
				}
			}
		}
		out = append(out, b)
	}
	sort.SliceStable(out, func(i, j int) bool {
		if !out[i].Time.Equal(out[j].Time) {
			return out[i].Time.After(out[j].Time)
		}
		return out[i].Key > out[j].Key
	})
	return out, skipped
}

// ErrNoBackups means nothing under the prefix matched.
var ErrNoBackups = errors.New("no backups found")

// Select picks from newest-first candidates: the newest, or the one named by
// key. A named key may be the full key or its basename, but must be a
// candidate — Outpost never imports an object the source's rules exclude.
func Select(cands []Backup, key string) (Backup, error) {
	if key == "" {
		if len(cands) == 0 {
			return Backup{}, ErrNoBackups
		}
		return cands[0], nil
	}
	var matches []Backup
	for _, c := range cands {
		if c.Key == key {
			return c, nil
		}
		if path.Base(c.Key) == key {
			matches = append(matches, c)
		}
	}
	switch len(matches) {
	case 1:
		return matches[0], nil
	case 0:
		return Backup{}, fmt.Errorf("backup %q not found among %d candidates (does it match the source's match pattern?)", key, len(cands))
	default:
		return Backup{}, fmt.Errorf("backup name %q matches %d keys; give the full key", key, len(matches))
	}
}

// Find lists and selects for a source. It prefers sanitized_prefix whenever
// one is configured and holds a matching backup; an explicit key is looked up
// in sanitized_prefix first, then prefix.
func Find(ctx context.Context, l Lister, db *config.DB, key string) (Backup, []string, error) {
	rule := RuleFor(db)
	var notes []string

	if db.SanitizedPrefix != "" {
		objs, err := l.List(ctx, db.Bucket, db.SanitizedPrefix)
		if err != nil {
			return Backup{}, nil, fmt.Errorf("list s3://%s/%s: %w", db.Bucket, db.SanitizedPrefix, err)
		}
		cands, skipped := Candidates(objs, rule)
		notes = append(notes, skipped...)
		if b, err := Select(cands, key); err == nil {
			b.Bucket, b.Sanitized = db.Bucket, true
			return b, notes, nil
		}
		notes = append(notes, "no matching backup under sanitized_prefix; using prefix")
	}

	objs, err := l.List(ctx, db.Bucket, db.Prefix)
	if err != nil {
		return Backup{}, notes, fmt.Errorf("list s3://%s/%s: %w", db.Bucket, db.Prefix, err)
	}
	cands, skipped := Candidates(objs, rule)
	notes = append(notes, skipped...)
	b, err := Select(cands, key)
	if err != nil {
		if errors.Is(err, ErrNoBackups) {
			return Backup{}, notes, fmt.Errorf("%w under s3://%s/%s matching %s", err, db.Bucket, db.Prefix, db.Match)
		}
		return Backup{}, notes, err
	}
	b.Bucket = db.Bucket
	return b, notes, nil
}
