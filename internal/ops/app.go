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
	// Lister returns the backup lister for a source's aws block.
	Lister func(ctx context.Context, a config.AWS) (backup.Lister, error)
	Now    func() time.Time
}

// StatePath joins a path under the state directory.
func StatePath(root string, elem ...string) string {
	return filepath.Join(append([]string{root, StateDir}, elem...)...)
}

func (a *App) chain(src *config.Source) probe.Chain {
	return probe.FromConfig(src, a.Getenv, a.HTTP)
}
