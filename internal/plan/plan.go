// Package plan decides what a pull does, and what happens when a step fails.
// Both decisions are pure functions with no I/O, which is why they can be
// tested over every input (TestBuildIsTotal, TestNextIsTotal), the same way
// Stagecoach tests jobs.Decide.
package plan

import "fmt"

// Step is one stage of a pull, in canonical order.
type Step string

const (
	StepSnapshot Step = "snapshot"
	// StepRestore loads a snapshot back (undo only; Build never plans it).
	StepRestore        Step = "restore"
	StepStash          Step = "stash"
	StepCodeFetch      Step = "code_fetch"
	StepCodeCheckout   Step = "code_checkout"
	StepComposer       Step = "composer"
	StepDBDrop         Step = "db_drop"
	StepDBImport       Step = "db_import"
	StepMaintenanceOn  Step = "maintenance_on"
	StepSanitize       Step = "sanitize"
	StepDrushDeploy    Step = "drush_deploy"
	StepMaintenanceOff Step = "maintenance_off"
	StepDBRecord       Step = "db_record"
	StepFiles          Step = "files"
	StepRecord         Step = "record"
)

// Order is the canonical step order; every plan is a subsequence of it.
//
// Maintenance mode lives in Drupal's state table, which the import replaces,
// so it is switched on after the import (not before the drop) and stays on
// if drush deploy fails.
var Order = []Step{
	StepSnapshot, StepRestore, StepStash, StepCodeFetch, StepCodeCheckout, StepComposer,
	StepDBDrop, StepDBImport, StepMaintenanceOn, StepSanitize, StepDrushDeploy,
	StepMaintenanceOff, StepDBRecord, StepFiles, StepRecord,
}

func (s Step) index() int {
	for i, o := range Order {
		if o == s {
			return i
		}
	}
	return -1
}

// Valid reports whether s is a known step.
func (s Step) Valid() bool { return s.index() >= 0 }

// Destructive steps change local state in a way only a snapshot undoes.
func (s Step) Destructive() bool {
	switch s {
	case StepRestore, StepStash, StepCodeCheckout, StepComposer, StepDBDrop, StepDBImport, StepSanitize, StepDrushDeploy:
		return true
	}
	return false
}

// Mode is how the code lane relates to the DB.
type Mode string

const (
	ModeDefault  Mode = ""
	ModeMatch    Mode = "match"     // check out the source's commit
	ModeDataOnly Mode = "data-only" // leave my branch alone
)

// Sanitize policies (mirrors config).
const (
	SanitizeRequired = "required"
	SanitizeOptional = "optional"
	SanitizeNone     = "none"
)

// Files strategies (mirrors config).
const (
	FilesProxy = "proxy"
	FilesSync  = "sync"
	FilesNone  = "none"
)

// Request is what the developer asked for.
type Request struct {
	Source string `json:"source"`
	DB     bool   `json:"db"`
	Files  bool   `json:"files"`
	Code   bool   `json:"code"`
	Mode   Mode   `json:"mode,omitempty"`
	// BackupKey picks a specific backup; empty means the latest.
	BackupKey string `json:"backup_key,omitempty"`
	// SHA overrides the probes for the code lane.
	SHA string `json:"sha,omitempty"`
	// Sanitize overrides an optional policy; nil means "the default" (yes).
	Sanitize            *bool `json:"sanitize,omitempty"`
	Yes                 bool  `json:"yes"`
	Stash               bool  `json:"stash"`
	AllowIncompatibleDB bool  `json:"allow_incompatible_db"`
}

// Facts are what preflight found. Gathering them is I/O; deciding with them
// is not.
type Facts struct {
	IsDDEV bool
	Busy   bool // another operation holds the lock

	// Source configuration.
	HasDBLane        bool
	Production       bool
	SanitizePolicy   string
	AllowRaw         bool
	FilesStrategy    string
	SnapshotsEnabled bool

	// Environment checks.
	AWSOK        bool // credentials can list what this pull reads
	DBCompatible bool // local server accepts the source's collations
	GitRemoteOK  bool
	TreeDirty    bool

	// Resolution.
	BackupResolved bool
	ShaResolved    bool
	ShaAmbiguous   bool
}

// Refusal codes, checked in this order; the first that applies wins.
const (
	RefuseBusy             = "busy"
	RefuseNotDDEV          = "not_ddev"
	RefuseNothingToDo      = "nothing_to_do"
	RefuseNoDBLane         = "no_db_lane"
	RefuseFilesNone        = "files_none"
	RefuseModeConflict     = "mode_conflict"
	RefuseDirtyTree        = "dirty_tree"
	RefuseAWS              = "aws"
	RefuseGitRemote        = "git_remote"
	RefuseDBIncompatible   = "db_incompatible"
	RefuseNoBackup         = "no_backup"
	RefuseShaAmbiguous     = "sha_ambiguous"
	RefuseShaUnknown       = "sha_unknown"
	RefuseSanitizeRequired = "sanitize_required"
	RefuseRawForbidden     = "raw_forbidden"
	RefuseConfirm          = "confirm"
)

// Refusal explains why a pull won't run. Nothing has changed when one is
// returned.
type Refusal struct {
	Code    string `json:"code"`
	Message string `json:"message"`
}

func (r *Refusal) Error() string { return r.Message }

// Plan is an ordered list of steps.
type Plan struct {
	Steps []Step `json:"steps"`
	// Sanitize records whether the plan sanitizes, for the history row.
	Sanitize bool `json:"sanitize"`
}

// Has reports whether the plan includes s.
func (p Plan) Has(s Step) bool {
	for _, x := range p.Steps {
		if x == s {
			return true
		}
	}
	return false
}

// Last reports whether s is the plan's final step.
func (p Plan) Last(s Step) bool { return len(p.Steps) > 0 && p.Steps[len(p.Steps)-1] == s }

// Build decides a pull's steps, or refuses it.
func Build(r Request, f Facts) (Plan, *Refusal) {
	refuse := func(code, format string, args ...any) (Plan, *Refusal) {
		return Plan{}, &Refusal{Code: code, Message: fmt.Sprintf(format, args...)}
	}
	doCode := r.Code
	destructive := r.DB || doCode

	switch {
	case f.Busy:
		return refuse(RefuseBusy, "another Outpost operation is running; wait for it or check `outpostd status`")
	case !f.IsDDEV:
		return refuse(RefuseNotDDEV, "Outpost only runs inside a DDEV project (IS_DDEV_PROJECT is not true)")
	case !r.DB && !r.Files && !r.Code:
		return refuse(RefuseNothingToDo, "nothing to pull: choose --db, --files and/or --code")
	case r.DB && !f.HasDBLane:
		return refuse(RefuseNoDBLane, "source %s has no db configured", r.Source)
	case r.Files && f.FilesStrategy == FilesNone:
		return refuse(RefuseFilesNone, "source %s has files strategy none; nothing to pull", r.Source)
	case doCode && r.Mode == ModeDataOnly:
		return refuse(RefuseModeConflict, "--code and --mode data-only contradict each other")
	case doCode && f.TreeDirty && !r.Stash:
		return refuse(RefuseDirtyTree, "working tree has uncommitted changes; commit them or pass --stash")
	case (r.DB || (r.Files && f.FilesStrategy == FilesSync)) && !f.AWSOK:
		return refuse(RefuseAWS, "AWS credentials can't read source %s; check the source's aws.profile in .outpost.yml, or AWS_PROFILE (and `aws sso login` on the host)", r.Source)
	case doCode && !f.GitRemoteOK:
		return refuse(RefuseGitRemote, "git remote for %s is unreachable; check `ddev auth ssh`", r.Source)
	case r.DB && !f.DBCompatible && !r.AllowIncompatibleDB:
		return refuse(RefuseDBIncompatible, "local database server rejects the source's collations (utf8mb4_0900_ai_ci); switch DDEV to mysql:8.0 or pass --allow-incompatible-db")
	case r.DB && !f.BackupResolved:
		return refuse(RefuseNoBackup, "no backup found for %s", r.Source)
	case doCode && f.ShaAmbiguous:
		return refuse(RefuseShaAmbiguous, "the commit %s is running can't be resolved uniquely; see `outpostd sources %s`", r.Source, r.Source)
	case doCode && !f.ShaResolved:
		return refuse(RefuseShaUnknown, "no probe could say which commit %s is running", r.Source)
	case r.DB && r.Sanitize != nil && !*r.Sanitize && f.SanitizePolicy == SanitizeRequired:
		return refuse(RefuseSanitizeRequired, "source %s requires sanitizing; it can't be skipped", r.Source)
	case r.DB && f.Production && f.SanitizePolicy != SanitizeRequired && !f.AllowRaw:
		return refuse(RefuseRawForbidden, "refusing to import unsanitized production data from %s", r.Source)
	case destructive && !r.Yes:
		return refuse(RefuseConfirm, "this replaces local state; confirm with --yes")
	}

	var p Plan
	add := func(s Step) { p.Steps = append(p.Steps, s) }

	if destructive && f.SnapshotsEnabled {
		add(StepSnapshot)
	}
	if doCode {
		if f.TreeDirty {
			add(StepStash)
		}
		add(StepCodeFetch)
		add(StepCodeCheckout)
		add(StepComposer)
	}
	if r.DB {
		add(StepDBDrop)
		add(StepDBImport)
		add(StepMaintenanceOn)
		switch f.SanitizePolicy {
		case SanitizeRequired:
			p.Sanitize = true
		case SanitizeOptional:
			p.Sanitize = r.Sanitize == nil || *r.Sanitize
		}
		if p.Sanitize {
			add(StepSanitize)
		}
		add(StepDrushDeploy)
		add(StepMaintenanceOff)
		add(StepDBRecord)
	}
	if r.Files {
		add(StepFiles)
	}
	add(StepRecord)
	return p, nil
}
