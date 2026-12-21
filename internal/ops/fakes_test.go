package ops

import (
	"bytes"
	"compress/gzip"
	"context"
	"errors"
	"fmt"
	"io"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"github.com/jtarleton/outpost/internal/backup"
	"github.com/jtarleton/outpost/internal/target"
)

// prodDump is an Aurora-flavoured dump: the filter must strip its GTID,
// SQL_LOG_BIN and DEFINER lines on the way in.
const prodDump = "-- MySQL dump\n" +
	"SET @MYSQLDUMP_TEMP_LOG_BIN = @@SESSION.SQL_LOG_BIN;\n" +
	"SET @@SESSION.SQL_LOG_BIN= 0;\n" +
	"SET @@GLOBAL.GTID_PURGED=/*!80000 '+'*/ 'aaaa:1-9';\n" +
	"CREATE TABLE `users` (`uid` int);\n" +
	"INSERT INTO `users` VALUES (1),(2);\n" +
	"/*!50013 DEFINER=`aurora`@`%` SQL SECURITY DEFINER */\n" +
	"SET @@SESSION.SQL_LOG_BIN = @MYSQLDUMP_TEMP_LOG_BIN;\n"

// fakeTarget is an in-memory "database": the SQL imported since the last
// DropAll. Dump returns it, so snapshot → restore round-trips exactly.
type fakeTarget struct {
	mu          sync.Mutex
	root        string
	content     string
	maintenance bool
	drush       [][]string
	execs       []string
	// failOn makes a call fail: keys "import", "dump", "drop", "dbinfo",
	// "exec", or "drush:<subcommand>". The count says how many times.
	failOn      map[string]int
	collationOK bool
	imports     int
	blockImport chan struct{} // if set, Import waits on it (or ctx)
	// config is what ConfigData returns once something has been imported;
	// nil means the imported database has no such row.
	config map[string]string
}

func newFakeTarget(root string) *fakeTarget {
	return &fakeTarget{root: root, content: "-- local dev db\n", collationOK: true, failOn: map[string]int{}}
}

func (f *fakeTarget) fail(key string) error {
	if f.failOn[key] > 0 {
		f.failOn[key]--
		return fmt.Errorf("simulated %s failure", key)
	}
	return nil
}

func (f *fakeTarget) Name() string { return "fake" }
func (f *fakeTarget) Paths() target.Paths {
	doc := filepath.Join(f.root, "web")
	return target.Paths{Root: f.root, Docroot: doc,
		SettingsDir: filepath.Join(doc, "sites", "default"),
		FilesDir:    filepath.Join(doc, "sites", "default", "files")}
}

func (f *fakeTarget) DBInfo(context.Context) (target.DBInfo, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if err := f.fail("dbinfo"); err != nil {
		return target.DBInfo{}, err
	}
	info := target.DBInfo{Version: "8.0.40", Flavor: "mysql", CollationOK: f.collationOK}
	if !f.collationOK {
		info.Flavor, info.Version, info.CollationErr = "mariadb", "10.6.0", "Unknown collation"
	}
	return info, nil
}

func (f *fakeTarget) DropAll(context.Context) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	if err := f.fail("drop"); err != nil {
		return err
	}
	f.content = ""
	return nil
}

func (f *fakeTarget) Import(ctx context.Context, r io.Reader) error {
	if f.blockImport != nil {
		select {
		case <-f.blockImport:
		case <-ctx.Done():
			io.Copy(io.Discard, r)
			return ctx.Err()
		}
	}
	b, err := io.ReadAll(r)
	f.mu.Lock()
	defer f.mu.Unlock()
	f.imports++
	f.content += string(b) // partial data lands even on failure, like mysql
	if err != nil {
		return nil // mysql sees EOF and exits 0 on a truncated stream
	}
	return f.fail("import")
}

func (f *fakeTarget) Dump(_ context.Context, w io.Writer) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	if err := f.fail("dump"); err != nil {
		return err
	}
	_, err := io.WriteString(w, f.content)
	return err
}

func (f *fakeTarget) Drush(_ context.Context, log io.Writer, args ...string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.drush = append(f.drush, args)
	fmt.Fprintf(log, "drush %s\nusing token ghtoken-secret\n", strings.Join(args, " "))
	fmt.Fprintln(log, "relay credentials: relay-test-publish-key relay-test-token-key")
	if err := f.fail("drush:" + args[0]); err != nil {
		return err
	}
	if len(args) >= 3 && args[0] == "state:set" && args[1] == "system.maintenance_mode" {
		f.maintenance = args[2] == "1"
	}
	return nil
}

func (f *fakeTarget) Exec(_ context.Context, _ io.Writer, _ []string, name string, args ...string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.execs = append(f.execs, name+" "+strings.Join(args, " "))
	return f.fail("exec")
}

func (f *fakeTarget) SetMaintenance(ctx context.Context, log io.Writer, on bool) error {
	v := "0"
	if on {
		v = "1"
	}
	return f.Drush(ctx, log, "state:set", "system.maintenance_mode", v)
}

func (f *fakeTarget) ConfigData(_ context.Context, name string) ([]byte, bool, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if err := f.fail("config"); err != nil {
		return nil, false, err
	}
	v, ok := f.config[name]
	return []byte(v), ok, nil
}

func (f *fakeTarget) drushCmds() []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	var out []string
	for _, d := range f.drush {
		out = append(out, d[0])
	}
	return out
}

func (f *fakeTarget) db() string {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.content
}

// fakeS3 holds gzipped objects.
type fakeS3 struct {
	mu       sync.Mutex
	objs     map[string][]byte
	mod      map[string]time.Time
	checkErr error
	truncate bool // Open returns a reader that fails halfway
}

func newFakeS3() *fakeS3 { return &fakeS3{objs: map[string][]byte{}, mod: map[string]time.Time{}} }

func (s *fakeS3) put(key string, mod time.Time, sql string) {
	var b bytes.Buffer
	gz := gzip.NewWriter(&b)
	io.WriteString(gz, sql)
	gz.Close()
	s.mu.Lock()
	defer s.mu.Unlock()
	s.objs[key], s.mod[key] = b.Bytes(), mod
}

// putRaw stores an object as-is (files sync objects aren't gzipped).
func (s *fakeS3) putRaw(key string, mod time.Time, body string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.objs[key], s.mod[key] = []byte(body), mod
}

func (s *fakeS3) List(_ context.Context, _, prefix string) ([]backup.Object, error) {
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

func (s *fakeS3) Check(context.Context, string, string) error { return s.checkErr }

func (s *fakeS3) Open(_ context.Context, _, key string) (io.ReadCloser, int64, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	b, ok := s.objs[key]
	if !ok {
		return nil, 0, errors.New("NoSuchKey")
	}
	var r io.Reader = bytes.NewReader(b)
	if s.truncate {
		r = io.MultiReader(bytes.NewReader(b[:len(b)/2]), errReader{errors.New("connection reset by peer")})
	}
	return io.NopCloser(r), int64(len(b)), nil
}

type errReader struct{ err error }

func (e errReader) Read([]byte) (int, error) { return 0, e.err }

// eventLog records emitted events.
type eventLog struct {
	mu     sync.Mutex
	events []recorded
}

type recorded struct {
	name string
	data any
}

func (e *eventLog) add(name string, data any) {
	e.mu.Lock()
	defer e.mu.Unlock()
	e.events = append(e.events, recorded{name, data})
}

func (e *eventLog) named(name string) []any {
	e.mu.Lock()
	defer e.mu.Unlock()
	var out []any
	for _, ev := range e.events {
		if ev.name == name {
			out = append(out, ev.data)
		}
	}
	return out
}
