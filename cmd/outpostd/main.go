// Command outpostd is both Outpost's daemon and its CLI.
package main

import (
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"os/signal"
	"path/filepath"
	"syscall"
	"time"

	"github.com/jtarleton/outpost/internal/backup"
	"github.com/jtarleton/outpost/internal/config"
	"github.com/jtarleton/outpost/internal/gitx"
	"github.com/jtarleton/outpost/internal/ops"
	"github.com/jtarleton/outpost/internal/store"
	"github.com/jtarleton/outpost/internal/target"
	"github.com/jtarleton/outpost/internal/target/ddev"
	"github.com/jtarleton/outpost/schema"
)

// version is set by goreleaser via -ldflags.
var version = "dev"

const usage = `outpostd — pull remote Drupal environments into local DDEV

Usage:
  outpostd status [--json]                    what's local: code, DB, files, warnings
  outpostd sources [--json] [--no-fetch] [NAME]
                                              each remote: latest backup, live commit, distance
  outpostd pull --from NAME [--db] [--files] [--code] [--mode match|data-only]
                [--backup KEY] [--sha SHA] [--no-sanitize] [--allow-incompatible-db] [--stash]
                [--dry-run] [--yes]          bring a remote into local (snapshot first)
  outpostd snapshots [--json]                 restorable local DB snapshots
  outpostd undo [--snapshot ID] [--code [--db]] [--yes]
                                              restore the snapshot the last pull took;
                                              --code returns to the branch before the last code pull
  outpostd history [--json] [--limit N]       what ran, and how it ended
  outpostd serve [--addr :8765]               HTTP API + SSE for the dashboard (DDEV daemon)
  outpostd config validate [-f FILE]          check .outpost.yml (exit 1 on problems)
  outpostd config schema                      print the JSON Schema for .outpost.yml
  outpostd version

Commands other than config and version run only inside DDEV (IS_DDEV_PROJECT=true).
`

// deps are the process's connections to the outside world, swapped in tests.
type deps struct {
	stdout, stderr io.Writer
	stdin          io.Reader
	interactive    bool // stdin is a terminal: may prompt
	getenv         func(string) string
	getwd          func() (string, error)
	http           *http.Client
	backups        func(context.Context, config.AWS) (backup.Store, error)
	target         func(root, docroot string) target.Target
	listen         func(addr string) (net.Listener, error)
}

func main() {
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	clients := &backup.Clients{}
	d := deps{
		stdout: os.Stdout, stderr: os.Stderr, stdin: os.Stdin,
		interactive: isTerminal(os.Stdin),
		getenv:      os.Getenv, getwd: os.Getwd,
		http: &http.Client{Timeout: 20 * time.Second},
		backups: func(ctx context.Context, a config.AWS) (backup.Store, error) {
			return clients.For(ctx, a)
		},
		target: func(root, docroot string) target.Target { return ddev.New(root, docroot) },
		listen: netListen,
	}
	os.Exit(run(ctx, os.Args[1:], d))
}

func run(ctx context.Context, args []string, d deps) int {
	if len(args) == 0 {
		fmt.Fprint(d.stderr, usage)
		return 2
	}
	switch args[0] {
	case "version", "--version":
		fmt.Fprintln(d.stdout, "outpostd", version)
		return 0
	case "help", "-h", "--help":
		fmt.Fprint(d.stdout, usage)
		return 0
	case "config":
		return runConfig(args[1:], d)
	case "status", "sources", "pull", "undo", "snapshots", "history", "serve":
		if d.getenv("IS_DDEV_PROJECT") != "true" {
			fmt.Fprintln(d.stderr, "outpostd runs only inside a DDEV web container (IS_DDEV_PROJECT is not true); use `ddev outpost "+args[0]+"`")
			return 1
		}
		app, closeApp, err := openApp(d)
		if err != nil {
			fmt.Fprintln(d.stderr, err)
			return 1
		}
		defer closeApp()
		switch args[0] {
		case "status":
			return runStatus(ctx, app, args[1:], d)
		case "sources":
			return runSources(ctx, app, args[1:], d)
		case "pull":
			return runPull(ctx, app, args[1:], d)
		case "undo":
			return runUndo(ctx, app, args[1:], d)
		case "snapshots":
			return runSnapshots(app, args[1:], d)
		case "serve":
			return runServe(ctx, app, args[1:], d)
		default:
			return runHistory(app, args[1:], d)
		}
	default:
		fmt.Fprintf(d.stderr, "unknown command %q\n\n%s", args[0], usage)
		return 2
	}
}

// openApp finds the project, loads config and opens the state store.
func openApp(d deps) (*ops.App, func(), error) {
	path, err := findConfig(d)
	if err != nil {
		return nil, nil, err
	}
	cfg, warns, err := config.Load(path)
	for _, w := range warns {
		fmt.Fprintf(d.stderr, "config warning: %s\n", w)
	}
	if err != nil {
		return nil, nil, err
	}
	root := filepath.Dir(path)
	st, err := store.Open(ops.StatePath(root, "state.db"))
	if err != nil {
		return nil, nil, err
	}
	app := &ops.App{
		Cfg: cfg, Root: root, Store: st,
		Git:     gitx.Git{Dir: root},
		Getenv:  d.getenv,
		HTTP:    d.http,
		Backups: d.backups,
		Target:  d.target(root, cfg.Local.Docroot),
	}
	return app, func() { st.Close() }, nil
}

func runStatus(ctx context.Context, app *ops.App, args []string, d deps) int {
	fs := flag.NewFlagSet("status", flag.ContinueOnError)
	fs.SetOutput(d.stderr)
	asJSON := fs.Bool("json", false, "print JSON")
	if err := fs.Parse(args); err != nil {
		return 2
	}
	st, err := app.Status(ctx)
	if err != nil {
		fmt.Fprintln(d.stderr, err)
		return 1
	}
	if *asJSON {
		return writeJSON(d.stdout, st)
	}
	renderStatus(d.stdout, st)
	return 0
}

func runSources(ctx context.Context, app *ops.App, args []string, d deps) int {
	fs := flag.NewFlagSet("sources", flag.ContinueOnError)
	fs.SetOutput(d.stderr)
	asJSON := fs.Bool("json", false, "print JSON")
	noFetch := fs.Bool("no-fetch", false, "don't git fetch before comparing commits")
	if err := fs.Parse(args); err != nil {
		return 2
	}
	views, err := app.Sources(ctx, ops.SourcesOptions{Only: fs.Arg(0), Fetch: !*noFetch})
	if err != nil {
		fmt.Fprintln(d.stderr, err)
		return 1
	}
	if *asJSON {
		return writeJSON(d.stdout, views)
	}
	renderSources(d.stdout, views)
	return 0
}

func writeJSON(w io.Writer, v any) int {
	enc := json.NewEncoder(w)
	enc.SetIndent("", "  ")
	if err := enc.Encode(v); err != nil {
		return 1
	}
	return 0
}

func runConfig(args []string, d deps) int {
	if len(args) == 0 {
		fmt.Fprint(d.stderr, usage)
		return 2
	}
	switch args[0] {
	case "schema":
		d.stdout.Write(schema.JSON)
		return 0
	case "validate":
		fs := flag.NewFlagSet("config validate", flag.ContinueOnError)
		fs.SetOutput(d.stderr)
		file := fs.String("f", "", "config file (default: nearest "+config.FileName+" walking up from the current directory)")
		if err := fs.Parse(args[1:]); err != nil {
			return 2
		}
		path := *file
		if path == "" {
			found, err := findConfig(d)
			if err != nil {
				fmt.Fprintln(d.stderr, err)
				return 1
			}
			path = found
		}
		cfg, warns, err := config.Load(path)
		for _, w := range warns {
			fmt.Fprintf(d.stderr, "warning: %s\n", w)
		}
		if err != nil {
			fmt.Fprintln(d.stderr, err)
			return 1
		}
		fmt.Fprintf(d.stdout, "%s: ok — project %s, sources %v\n", path, cfg.Project, cfg.Order)
		return 0
	default:
		fmt.Fprintf(d.stderr, "unknown config command %q\n\n%s", args[0], usage)
		return 2
	}
}

// findConfig looks in DDEV_APPROOT first (set inside the web container), then
// walks up from the working directory.
func findConfig(d deps) (string, error) {
	if root := d.getenv("DDEV_APPROOT"); root != "" {
		p := filepath.Join(root, config.FileName)
		if _, err := os.Stat(p); err == nil {
			return p, nil
		}
	}
	dir, err := d.getwd()
	if err != nil {
		return "", err
	}
	for {
		p := filepath.Join(dir, config.FileName)
		if _, err := os.Stat(p); err == nil {
			return p, nil
		} else if !errors.Is(err, os.ErrNotExist) {
			return "", err
		}
		parent := filepath.Dir(dir)
		if parent == dir {
			return "", fmt.Errorf("no %s found here or in any parent directory (use -f)", config.FileName)
		}
		dir = parent
	}
}
