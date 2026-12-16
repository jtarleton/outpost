package main

import (
	"bytes"
	"compress/gzip"
	"context"
	"io"
	"strings"
	"sync"
	"time"

	"github.com/jtarleton/outpost/internal/backup"
	"github.com/jtarleton/outpost/internal/target"
)

var dumpGz = func() []byte {
	var b bytes.Buffer
	gz := gzip.NewWriter(&b)
	io.WriteString(gz, "SET @@SESSION.SQL_LOG_BIN= 0;\nCREATE TABLE users (uid int);\nINSERT INTO users VALUES (1);\n")
	gz.Close()
	return b.Bytes()
}()

type fakeStore struct{}

func (fakeStore) List(_ context.Context, _, prefix string) ([]backup.Object, error) {
	return []backup.Object{{Key: prefix + "site.sql.gz", Size: int64(len(dumpGz)),
		LastModified: time.Date(2026, 12, 16, 3, 0, 0, 0, time.UTC)}}, nil
}
func (fakeStore) Check(context.Context, string, string) error { return nil }
func (fakeStore) Open(context.Context, string, string) (io.ReadCloser, int64, error) {
	return io.NopCloser(bytes.NewReader(dumpGz)), int64(len(dumpGz)), nil
}

// memDB is a minimal in-memory target.
type memDB struct {
	mu      sync.Mutex
	content string
}

func (m *memDB) Name() string        { return "mem" }
func (m *memDB) Paths() target.Paths { return target.Paths{} }
func (m *memDB) DBInfo(context.Context) (target.DBInfo, error) {
	return target.DBInfo{Flavor: "mysql", Version: "8.0.40", CollationOK: true}, nil
}
func (m *memDB) DropAll(context.Context) error {
	m.mu.Lock()
	m.content = ""
	m.mu.Unlock()
	return nil
}
func (m *memDB) Import(_ context.Context, r io.Reader) error {
	b, err := io.ReadAll(r)
	m.mu.Lock()
	m.content += string(b)
	m.mu.Unlock()
	return err
}
func (m *memDB) Dump(_ context.Context, w io.Writer) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	_, err := io.WriteString(w, m.content)
	return err
}
func (m *memDB) Drush(_ context.Context, log io.Writer, args ...string) error {
	io.WriteString(log, "drush "+strings.Join(args, " ")+"\n")
	return nil
}
func (m *memDB) Exec(context.Context, io.Writer, []string, string, ...string) error { return nil }
func (m *memDB) SetMaintenance(context.Context, io.Writer, bool) error              { return nil }
