package ops

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"sync"
	"time"

	"github.com/jtarleton/outpost/internal/backup"
	"github.com/jtarleton/outpost/internal/config"
	"github.com/jtarleton/outpost/internal/files"
	"github.com/jtarleton/outpost/internal/plan"
	"github.com/jtarleton/outpost/internal/store"
)

// syncWorkers is how many objects a files sync downloads at once.
const syncWorkers = 8

// FilesDetail is the files step's recorded result.
type FilesDetail struct {
	Strategy    string `json:"strategy"`
	Origin      string `json:"origin,omitempty"`
	Location    string `json:"location,omitempty"`
	Transferred int    `json:"transferred"`
	Skipped     int    `json:"skipped,omitempty"`
	Excluded    int    `json:"excluded,omitempty"`
	Unsafe      int    `json:"unsafe,omitempty"`
	Bytes       int64  `json:"bytes,omitempty"`
	Settings    string `json:"settings,omitempty"`
}

// gatherFiles is the files lane's preflight. Problems that make the step
// certain to fail are returned as errors so nothing runs.
func (a *App) gatherFiles(ctx context.Context, src *config.Source, f *plan.Facts, g *gathered) error {
	switch src.Files.Strategy {
	case config.FilesProxy:
		paths := a.Target.Paths()
		settings := filepath.Join(paths.SettingsDir, "settings.php")
		b, err := os.ReadFile(settings)
		if err != nil {
			return fmt.Errorf("files proxy: %w", err)
		}
		if !files.SettingsIncludesLocal(string(b)) {
			return fmt.Errorf("files proxy: %s does not include settings.local.php, so the proxy settings would never load; "+
				"uncomment the settings.local.php block at the end of settings.php", rel(a.Root, settings))
		}
		if !hasModule(paths.Docroot, "stage_file_proxy") {
			return errors.New("files proxy: the stage_file_proxy module is not in the codebase; run `ddev composer require --dev drupal/stage_file_proxy`")
		}
	case config.FilesSync:
		st, err := a.storeFor(ctx, src, g)
		if err != nil {
			g.notes = append(g.notes, "AWS: "+err.Error())
			f.AWSOK = false
			return nil
		}
		s := src.Files.Sync
		if err := st.Check(ctx, s.Bucket, s.Prefix); err != nil {
			g.notes = append(g.notes, fmt.Sprintf("AWS: s3://%s/%s: %v", s.Bucket, s.Prefix, err))
			f.AWSOK = false
		}
	}
	return nil
}

// storeFor returns the source's object store, connecting once per gather.
func (a *App) storeFor(ctx context.Context, src *config.Source, g *gathered) (backup.Store, error) {
	if g.store != nil {
		return g.store, nil
	}
	st, err := a.Backups(ctx, src.AWS)
	if err != nil {
		return nil, err
	}
	g.store = st
	return st, nil
}

// hasModule reports whether a contrib or custom module directory exists.
// DashboardModule is the phase 2 Drupal module. It is enabled only locally, so
// a database pulled from a remote never has it installed.
const DashboardModule = "outpost"

// ensureDashboard re-enables the dashboard module after a DB pull when it is in
// the codebase. Never fatal: the pull itself has succeeded by now.
func (r *run) ensureDashboard(ctx context.Context) {
	if !hasModule(r.a.Target.Paths().Docroot, DashboardModule) {
		return
	}
	if err := r.a.Target.Drush(ctx, r.log, "pm:install", DashboardModule); err != nil {
		r.log.Line("warning: couldn't re-enable the outpost dashboard module: " + err.Error())
	}
}

func hasModule(docroot, name string) bool {
	for _, dir := range []string{"modules/contrib", "modules/custom", "modules"} {
		if fi, err := os.Stat(filepath.Join(docroot, dir, name, name+".info.yml")); err == nil && !fi.IsDir() {
			return true
		}
	}
	return false
}

func rel(root, p string) string {
	if r, err := filepath.Rel(root, p); err == nil {
		return r
	}
	return p
}

// pullFiles runs the files step for the source's strategy.
func (r *run) pullFiles(ctx context.Context) (any, error) {
	src := r.g.src
	var d *FilesDetail
	var err error
	switch src.Files.Strategy {
	case config.FilesProxy:
		d, err = r.filesProxy(ctx)
	case config.FilesSync:
		d, err = r.filesSync(ctx)
	default:
		return nil, fmt.Errorf("files strategy %q", src.Files.Strategy)
	}
	if err != nil {
		return d, err
	}
	loc := d.Origin
	if loc == "" {
		loc = d.Location
	}
	return d, r.a.Store.SetLocalFiles(store.LocalFiles{
		Source: src.Name, Strategy: d.Strategy, Location: loc,
		Objects: int64(d.Transferred), OpID: r.opID, At: r.a.now(),
	})
}

func (r *run) filesProxy(ctx context.Context) (*FilesDetail, error) {
	a, src := r.a, r.g.src
	d := &FilesDetail{Strategy: config.FilesProxy, Origin: src.Files.Origin}
	paths := a.Target.Paths()
	out, err := writeSettings(paths.SettingsDir, files.Settings{Source: src.Name, ProxyOrigin: src.Files.Origin, Generated: a.now()})
	if err != nil {
		return d, err
	}
	d.Settings = rel(a.Root, out)

	local := filepath.Join(paths.SettingsDir, "settings.local.php")
	b, err := os.ReadFile(local)
	if err != nil && !errors.Is(err, fs.ErrNotExist) {
		return d, err
	}
	if updated, changed := files.EnsureInclude(string(b)); changed {
		if err := writeFileAtomic(local, []byte(updated), 0o644); err != nil {
			return d, err
		}
		fmt.Fprintf(r.log, "added the %s include to %s\n", files.SettingsFile, rel(a.Root, local))
	}

	if err := a.Target.Drush(ctx, r.log, "pm:install", "stage_file_proxy"); err != nil {
		return d, err
	}
	return d, nil
}

func (r *run) filesSync(ctx context.Context) (*FilesDetail, error) {
	a, src := r.a, r.g.src
	s := src.Files.Sync
	d := &FilesDetail{Strategy: config.FilesSync, Location: fmt.Sprintf("s3://%s/%s", s.Bucket, s.Prefix)}
	paths := a.Target.Paths()

	// A previous proxy pull's origin would make Drupal fetch from the
	// remote instead of using the synced files.
	settings := filepath.Join(paths.SettingsDir, files.SettingsFile)
	if _, err := os.Stat(settings); err == nil {
		if _, err := writeSettings(paths.SettingsDir, files.Settings{Source: src.Name, Generated: a.now()}); err != nil {
			return d, err
		}
		d.Settings = rel(a.Root, settings)
	}

	objs, err := r.g.store.List(ctx, s.Bucket, s.Prefix)
	if err != nil {
		return d, err
	}
	remote := make([]files.Remote, len(objs))
	for i, o := range objs {
		remote[i] = files.Remote{Key: o.Key, Size: o.Size, LastModified: o.LastModified}
	}
	local, err := files.ScanLocal(paths.FilesDir)
	if err != nil {
		return d, err
	}
	p := files.PlanSync(s.Prefix, remote, local, s.Exclude)
	d.Skipped, d.Excluded, d.Unsafe = p.Skipped, p.Excluded, len(p.Unsafe)
	for _, k := range p.Unsafe {
		fmt.Fprintf(r.log, "skipped unsafe object key %q\n", k)
	}
	fmt.Fprintf(r.log, "%d to download (%s), %d up to date, %d excluded\n", len(p.Transfers), humanSize(p.Bytes), p.Skipped, p.Excluded)

	var mu sync.Mutex
	last := time.Time{}
	err = files.Execute(ctx, r.g.store, s.Bucket, paths.FilesDir, p, syncWorkers, func(done, total int, n, totalBytes int64) {
		mu.Lock()
		defer mu.Unlock()
		d.Transferred, d.Bytes = done, n
		if now := time.Now(); done == total || now.Sub(last) >= 250*time.Millisecond {
			last = now
			a.emit(EventProgress, ProgressEvent{Op: r.opName, Step: string(plan.StepFiles), Bytes: n, Total: totalBytes})
		}
	})
	return d, err
}

// ensureSettings writes settings.outpost.php before drush deploy on a DB
// pull, so the mail override is in place whatever the imported config says.
// A proxy origin from an earlier files pull is kept. It never fails the
// pull: DDEV already routes mail to Mailpit; this is the second guard.
func (r *run) ensureSettings() {
	a := r.a
	paths := a.Target.Paths()
	s := files.Settings{Source: r.g.src.Name, Generated: a.now()}
	if lf, _ := a.Store.GetLocalFiles(); lf != nil && lf.Strategy == config.FilesProxy {
		s.Source, s.ProxyOrigin = lf.Source, lf.Location
	}
	settingsPHP, err := os.ReadFile(filepath.Join(paths.SettingsDir, "settings.php"))
	if err != nil || !files.SettingsIncludesLocal(string(settingsPHP)) {
		r.log.Line("note: settings.php doesn't include settings.local.php, so Outpost's mail override can't load (DDEV's Mailpit routing still applies)")
		return
	}
	if _, err := writeSettings(paths.SettingsDir, s); err != nil {
		r.log.Line("warning: couldn't write " + files.SettingsFile + ": " + err.Error())
		return
	}
	local := filepath.Join(paths.SettingsDir, "settings.local.php")
	b, err := os.ReadFile(local)
	if err != nil && !errors.Is(err, fs.ErrNotExist) {
		r.log.Line("warning: " + err.Error())
		return
	}
	if updated, changed := files.EnsureInclude(string(b)); changed {
		if err := writeFileAtomic(local, []byte(updated), 0o644); err != nil {
			r.log.Line("warning: " + err.Error())
		}
	}
}

func writeSettings(dir string, s files.Settings) (string, error) {
	out := filepath.Join(dir, files.SettingsFile)
	return out, writeFileAtomic(out, []byte(files.RenderSettings(s)), 0o644)
}

func writeFileAtomic(path string, b []byte, mode os.FileMode) error {
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		return err
	}
	tmp, err := os.CreateTemp(filepath.Dir(path), ".outpost-*")
	if err != nil {
		return err
	}
	_, err = tmp.Write(b)
	err = errors.Join(err, tmp.Close(), os.Chmod(tmp.Name(), mode))
	if err == nil {
		err = os.Rename(tmp.Name(), path)
	}
	if err != nil {
		os.Remove(tmp.Name())
	}
	return err
}

func humanSize(n int64) string {
	const unit = 1024
	if n < unit {
		return fmt.Sprintf("%d B", n)
	}
	div, exp := int64(unit), 0
	for m := n / unit; m >= unit; m /= unit {
		div *= unit
		exp++
	}
	return fmt.Sprintf("%.1f %ciB", float64(n)/float64(div), "KMGTPE"[exp])
}
