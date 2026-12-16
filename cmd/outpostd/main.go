// Command outpostd is both Outpost's daemon and its CLI.
//
// Phase 1, step 1 wires only the config commands; status, sources, pull, serve
// and friends land in later steps.
package main

import (
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"path/filepath"

	"github.com/jtarleton/outpost/internal/config"
	"github.com/jtarleton/outpost/schema"
)

// version is set by goreleaser via -ldflags.
var version = "dev"

const usage = `outpostd — pull remote Drupal environments into local DDEV

Usage:
  outpostd config validate [-f FILE]   check .outpost.yml (exit 1 on problems)
  outpostd config schema               print the JSON Schema for .outpost.yml
  outpostd version
`

func main() {
	os.Exit(run(os.Args[1:], os.Stdout, os.Stderr))
}

func run(args []string, stdout, stderr io.Writer) int {
	if len(args) == 0 {
		fmt.Fprint(stderr, usage)
		return 2
	}
	switch args[0] {
	case "version", "--version":
		fmt.Fprintln(stdout, "outpostd", version)
		return 0
	case "config":
		return runConfig(args[1:], stdout, stderr)
	case "help", "-h", "--help":
		fmt.Fprint(stdout, usage)
		return 0
	default:
		fmt.Fprintf(stderr, "unknown command %q\n\n%s", args[0], usage)
		return 2
	}
}

func runConfig(args []string, stdout, stderr io.Writer) int {
	if len(args) == 0 {
		fmt.Fprint(stderr, usage)
		return 2
	}
	switch args[0] {
	case "schema":
		stdout.Write(schema.JSON)
		return 0
	case "validate":
		fs := flag.NewFlagSet("config validate", flag.ContinueOnError)
		fs.SetOutput(stderr)
		file := fs.String("f", "", "config file (default: nearest "+config.FileName+" walking up from the current directory)")
		if err := fs.Parse(args[1:]); err != nil {
			return 2
		}
		path := *file
		if path == "" {
			found, err := findConfig()
			if err != nil {
				fmt.Fprintln(stderr, err)
				return 1
			}
			path = found
		}
		cfg, warns, err := config.Load(path)
		for _, w := range warns {
			fmt.Fprintf(stderr, "warning: %s\n", w)
		}
		if err != nil {
			fmt.Fprintln(stderr, err)
			return 1
		}
		fmt.Fprintf(stdout, "%s: ok — project %s, sources %v\n", path, cfg.Project, cfg.Order)
		return 0
	default:
		fmt.Fprintf(stderr, "unknown config command %q\n\n%s", args[0], usage)
		return 2
	}
}

// findConfig looks in DDEV_APPROOT first (set inside the web container), then
// walks up from the working directory.
func findConfig() (string, error) {
	if root := os.Getenv("DDEV_APPROOT"); root != "" {
		p := filepath.Join(root, config.FileName)
		if _, err := os.Stat(p); err == nil {
			return p, nil
		}
	}
	dir, err := os.Getwd()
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
