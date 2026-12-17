// Package target is where a pull lands. Phase 1 has one implementation,
// DDEV (target/ddev); phase 4 adds a k8s/k3s namespace without touching the
// operations, which only ever talk to this interface.
package target

import (
	"context"
	"io"
)

// DBInfo describes the local database server.
type DBInfo struct {
	Version string `json:"version"`
	Flavor  string `json:"flavor"` // mysql | mariadb
	// CollationOK is whether the server accepts utf8mb4_0900_ai_ci, the
	// collation Aurora MySQL 8 dumps use. Probed, not inferred from Flavor:
	// recent MariaDB releases accept it as an alias.
	CollationOK  bool   `json:"collation_ok"`
	CollationErr string `json:"collation_error,omitempty"`
}

// Paths locates the Drupal site.
type Paths struct {
	Root        string `json:"root"`         // project root (git work tree)
	Docroot     string `json:"docroot"`      // absolute
	SettingsDir string `json:"settings_dir"` // sites/default
	FilesDir    string `json:"files_dir"`    // sites/default/files
}

// Target runs things against the local site. log receives human-readable
// command output for the live log; implementations never write dump
// contents to it.
type Target interface {
	Name() string
	Paths() Paths
	DBInfo(ctx context.Context) (DBInfo, error)
	// DropAll removes every table, view and routine in the site database.
	DropAll(ctx context.Context) error
	// Import executes SQL from r.
	Import(ctx context.Context, r io.Reader) error
	// Dump writes a consistent SQL dump (uncompressed) to w.
	Dump(ctx context.Context, w io.Writer) error
	Drush(ctx context.Context, log io.Writer, args ...string) error
	// Exec runs a program in the project root.
	Exec(ctx context.Context, log io.Writer, env []string, name string, args ...string) error
	SetMaintenance(ctx context.Context, log io.Writer, on bool) error
	// ConfigData returns the stored data of one config object from the
	// site database's config table, or found=false if there's no such row
	// (or no config table: the database isn't a Drupal site).
	ConfigData(ctx context.Context, name string) (data []byte, found bool, err error)
}
