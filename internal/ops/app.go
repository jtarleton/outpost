// Package ops holds Outpost's operations and read models, with nothing about
// how they are invoked: the CLI (in-process) and the daemon's HTTP API call
// the same methods. Mirrors Stagecoach's internal/ops.
package ops

import (
	"context"
	"net/http"
	"path/filepath"
	"time"

	"github.com/jtarleton/outpost/internal/backup"
	"github.com/jtarleton/outpost/internal/config"
	"github.com/jtarleton/outpost/internal/gitx"
	"github.com/jtarleton/outpost/internal/probe"
	"github.com/jtarleton/outpost/internal/store"
	"github.com/jtarleton/outpost/internal/target"
)

// StateDir is where Outpost keeps its files, relative to the project root.
const StateDir = ".ddev/outpost"

// App is one project's wiring.
type App struct {
	Cfg    *config.Config
	Root   string // project root: the directory holding .outpost.yml
	Store  *store.DB
	Git    gitx.Git
	Getenv probe.Getenv
	HTTP   *http.Client
	// Backups returns the object store for a source's aws block.
	Backups func(ctx context.Context, a config.AWS) (backup.Store, error)
	Target  target.Target
	// Emit receives progress events (op.step, op.progress, op.log,
	// op.finished). The daemon fans them out over SSE; the CLI prints them.
	Emit Emitter
	Now  func() time.Time
}

// Emitter receives one event.
type Emitter func(name string, data any)

func (a *App) emit(name string, data any) {
	if a.Emit != nil {
		a.Emit(name, data)
	}
}

func (a *App) now() time.Time {
	if a.Now != nil {
		return a.Now()
	}
	return time.Now()
}

// StatePath joins a path under the state directory.
func StatePath(root string, elem ...string) string {
	return filepath.Join(append([]string{root, StateDir}, elem...)...)
}

func (a *App) chain(src *config.Source) probe.Chain {
	return probe.FromConfig(src, a.Getenv, a.HTTP)
}
