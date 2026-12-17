// Package testkit holds in-memory fakes shared by tests of the packages
// above ops (cmd/outpostd, api). It is imported only from _test files.
package testkit

import (
	"bytes"
	"compress/gzip"
	"context"
	"errors"
	"io"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"github.com/jtarleton/outpost/internal/backup"
	"github.com/jtarleton/outpost/internal/target"
)

// Gzip compresses s.
func Gzip(s string) []byte {
	var b bytes.Buffer
	gz := gzip.NewWriter(&b)
	io.WriteString(gz, s)
	gz.Close()
	return b.Bytes()
}

// Store is an in-memory backup.Store.
type Store struct {
	mu   sync.Mutex
	objs map[string][]byte
	mod  map[string]time.Time
}

// NewStore returns an empty store.
func NewStore() *Store { return &Store{objs: map[string][]byte{}, mod: map[string]time.Time{}} }

// Put stores an object.
func (s *Store) Put(key string, mod time.Time, body []byte) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.objs[key], s.mod[key] = body, mod
}

func (s *Store) List(_ context.Context, _, prefix string) ([]backup.Object, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	var out []backup.Object
	for k, b := range s.objs {
		if strings.HasPrefix(k, prefix) {
			out = append(out, backup.Object{Key: k, Size: int64(len(b)), LastModified: s.mod[k]})
		}
	}
	return out, nil
}

func (s *Store) Check(context.Context, string, string) error { return nil }

func (s *Store) Open(_ context.Context, _, key string) (io.ReadCloser, int64, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	b, ok := s.objs[key]
	if !ok {
		return nil, 0, errors.New("NoSuchKey")
	}
	return io.NopCloser(bytes.NewReader(b)), int64(len(b)), nil
}

// Target is an in-memory target.Target: the "database" is a string.
type Target struct {
	Root string

	mu      sync.Mutex
	content string
	drush   []string
	// Gate, when set, makes the next Import wait until it is closed (or ctx
	// ends). It applies once: a rollback's restore import isn't gated.
	Gate chan struct{}
}

// NewTarget returns a target whose DB holds initial.
func NewTarget(root, initial string) *Target { return &Target{Root: root, content: initial} }

// DB returns the current database content.
func (t *Target) DB() string {
	t.mu.Lock()
	defer t.mu.Unlock()
	return t.content
}

// Drushed returns the drush subcommands run so far.
func (t *Target) Drushed() []string {
	t.mu.Lock()
	defer t.mu.Unlock()
	return append([]string(nil), t.drush...)
}

func (t *Target) Name() string { return "mem" }
func (t *Target) Paths() target.Paths {
	doc := filepath.Join(t.Root, "web")
	return target.Paths{Root: t.Root, Docroot: doc,
		SettingsDir: filepath.Join(doc, "sites", "default"), FilesDir: filepath.Join(doc, "sites", "default", "files")}
}
func (t *Target) DBInfo(context.Context) (target.DBInfo, error) {
	return target.DBInfo{Flavor: "mysql", Version: "8.0.40", CollationOK: true}, nil
}
func (t *Target) DropAll(context.Context) error {
	t.mu.Lock()
	defer t.mu.Unlock()
	t.content = ""
	return nil
}
func (t *Target) Import(ctx context.Context, r io.Reader) error {
	t.mu.Lock()
	gate := t.Gate
	t.Gate = nil
	t.mu.Unlock()
	if gate != nil {
		select {
		case <-gate:
		case <-ctx.Done():
			return ctx.Err()
		}
	}
	b, err := io.ReadAll(r)
	t.mu.Lock()
	defer t.mu.Unlock()
	t.content += string(b)
	return err
}
func (t *Target) Dump(_ context.Context, w io.Writer) error {
	t.mu.Lock()
	defer t.mu.Unlock()
	_, err := io.WriteString(w, t.content)
	return err
}
func (t *Target) Drush(_ context.Context, log io.Writer, args ...string) error {
	t.mu.Lock()
	t.drush = append(t.drush, args[0])
	t.mu.Unlock()
	io.WriteString(log, "drush "+strings.Join(args, " ")+"\n")
	return nil
}
func (t *Target) Exec(context.Context, io.Writer, []string, string, ...string) error { return nil }
func (t *Target) SetMaintenance(context.Context, io.Writer, bool) error              { return nil }
func (t *Target) ConfigData(context.Context, string) ([]byte, bool, error)           { return nil, false, nil }
