package plan

import (
	"reflect"
	"testing"
)

func yes() *bool { b := true; return &b }
func no() *bool  { b := false; return &b }

// goodFacts: every check passes; a production source that must sanitize.
func goodFacts() Facts {
	return Facts{
		IsDDEV: true, HasDBLane: true, Production: true, SanitizePolicy: SanitizeRequired,
		FilesStrategy: FilesProxy, SnapshotsEnabled: true,
		AWSOK: true, DBCompatible: true, GitRemoteOK: true,
		BackupResolved: true, ShaResolved: true,
	}
}

func TestBuild(t *testing.T) {
	cases := []struct {
		name   string
		req    Request
		facts  func(*Facts)
		steps  []Step
		refuse string
	}{
		{"db only", Request{DB: true, Yes: true}, nil,
			[]Step{StepSnapshot, StepDBDrop, StepDBImport, StepMaintenanceOn, StepSanitize, StepDrushDeploy, StepMaintenanceOff, StepDBRecord, StepRecord}, ""},
		{"files only takes no snapshot and needs no --yes", Request{Files: true}, nil,
			[]Step{StepFiles, StepRecord}, ""},
		{"everything", Request{DB: true, Files: true, Code: true, Yes: true}, nil,
			[]Step{StepSnapshot, StepCodeFetch, StepCodeCheckout, StepComposer, StepDBDrop, StepDBImport, StepMaintenanceOn, StepSanitize, StepDrushDeploy, StepMaintenanceOff, StepDBRecord, StepFiles, StepRecord}, ""},
		{"dirty tree with --stash stashes", Request{Code: true, Stash: true, Yes: true}, func(f *Facts) { f.TreeDirty = true },
			[]Step{StepSnapshot, StepStash, StepCodeFetch, StepCodeCheckout, StepComposer, StepRecord}, ""},
		{"optional sanitize defaults on", Request{DB: true, Yes: true}, func(f *Facts) { f.Production, f.SanitizePolicy = false, SanitizeOptional },
			[]Step{StepSnapshot, StepDBDrop, StepDBImport, StepMaintenanceOn, StepSanitize, StepDrushDeploy, StepMaintenanceOff, StepDBRecord, StepRecord}, ""},
		{"optional sanitize skipped on request", Request{DB: true, Yes: true, Sanitize: no()}, func(f *Facts) { f.Production, f.SanitizePolicy = false, SanitizeOptional },
			[]Step{StepSnapshot, StepDBDrop, StepDBImport, StepMaintenanceOn, StepDrushDeploy, StepMaintenanceOff, StepDBRecord, StepRecord}, ""},
		{"snapshots disabled", Request{DB: true, Yes: true}, func(f *Facts) { f.SnapshotsEnabled = false },
			[]Step{StepDBDrop, StepDBImport, StepMaintenanceOn, StepSanitize, StepDrushDeploy, StepMaintenanceOff, StepDBRecord, StepRecord}, ""},
		{"raw production with allow_raw", Request{DB: true, Yes: true}, func(f *Facts) { f.SanitizePolicy, f.AllowRaw = SanitizeNone, true },
			[]Step{StepSnapshot, StepDBDrop, StepDBImport, StepMaintenanceOn, StepDrushDeploy, StepMaintenanceOff, StepDBRecord, StepRecord}, ""},
		{"incompatible db overridden", Request{DB: true, Yes: true, AllowIncompatibleDB: true}, func(f *Facts) { f.DBCompatible = false },
			[]Step{StepSnapshot, StepDBDrop, StepDBImport, StepMaintenanceOn, StepSanitize, StepDrushDeploy, StepMaintenanceOff, StepDBRecord, StepRecord}, ""},

		{"busy", Request{DB: true, Yes: true}, func(f *Facts) { f.Busy = true }, nil, RefuseBusy},
		{"not ddev", Request{DB: true, Yes: true}, func(f *Facts) { f.IsDDEV = false }, nil, RefuseNotDDEV},
		{"nothing", Request{Yes: true}, nil, nil, RefuseNothingToDo},
		{"no db lane", Request{DB: true, Yes: true}, func(f *Facts) { f.HasDBLane = false }, nil, RefuseNoDBLane},
		{"files none", Request{Files: true}, func(f *Facts) { f.FilesStrategy = FilesNone }, nil, RefuseFilesNone},
		{"mode conflict", Request{Code: true, Mode: ModeDataOnly, Yes: true}, nil, nil, RefuseModeConflict},
		{"dirty tree", Request{Code: true, Yes: true}, func(f *Facts) { f.TreeDirty = true }, nil, RefuseDirtyTree},
		{"dirty tree is fine for db", Request{DB: true, Yes: true}, func(f *Facts) { f.TreeDirty = true },
			[]Step{StepSnapshot, StepDBDrop, StepDBImport, StepMaintenanceOn, StepSanitize, StepDrushDeploy, StepMaintenanceOff, StepDBRecord, StepRecord}, ""},
		{"aws for db", Request{DB: true, Yes: true}, func(f *Facts) { f.AWSOK = false }, nil, RefuseAWS},
		{"aws for sync", Request{Files: true}, func(f *Facts) { f.AWSOK, f.FilesStrategy = false, FilesSync }, nil, RefuseAWS},
		{"no aws needed for proxy", Request{Files: true}, func(f *Facts) { f.AWSOK = false }, []Step{StepFiles, StepRecord}, ""},
		{"git remote", Request{Code: true, Yes: true}, func(f *Facts) { f.GitRemoteOK = false }, nil, RefuseGitRemote},
		{"db incompatible", Request{DB: true, Yes: true}, func(f *Facts) { f.DBCompatible = false }, nil, RefuseDBIncompatible},
		{"no backup", Request{DB: true, Yes: true}, func(f *Facts) { f.BackupResolved = false }, nil, RefuseNoBackup},
		{"sha ambiguous", Request{Code: true, Yes: true}, func(f *Facts) { f.ShaAmbiguous = true }, nil, RefuseShaAmbiguous},
		{"sha unknown", Request{Code: true, Yes: true}, func(f *Facts) { f.ShaResolved = false }, nil, RefuseShaUnknown},
		{"skip required sanitize", Request{DB: true, Yes: true, Sanitize: no()}, nil, nil, RefuseSanitizeRequired},
		{"raw production", Request{DB: true, Yes: true}, func(f *Facts) { f.SanitizePolicy = SanitizeNone }, nil, RefuseRawForbidden},
		{"confirm", Request{DB: true}, nil, nil, RefuseConfirm},
		{"busy beats everything", Request{}, func(f *Facts) { *f = Facts{Busy: true} }, nil, RefuseBusy},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			f := goodFacts()
			if c.facts != nil {
				c.facts(&f)
			}
			p, ref := Build(c.req, f)
			if c.refuse != "" {
				if ref == nil || ref.Code != c.refuse {
					t.Fatalf("want refusal %s, got %+v / %v", c.refuse, ref, p.Steps)
				}
				return
			}
			if ref != nil {
				t.Fatalf("refused: %+v", ref)
			}
			if !reflect.DeepEqual(p.Steps, c.steps) {
				t.Fatalf("steps =\n%v\nwant\n%v", p.Steps, c.steps)
			}
		})
	}
}

// requests enumerates every combination of Request fields that affect Build.
func requests() []Request {
	var out []Request
	for i := 0; i < 1<<6; i++ {
		bit := func(n int) bool { return i&(1<<n) != 0 }
		for _, mode := range []Mode{ModeDefault, ModeMatch, ModeDataOnly} {
			for _, san := range []*bool{nil, yes(), no()} {
				out = append(out, Request{
					Source: "prod", DB: bit(0), Files: bit(1), Code: bit(2), Yes: bit(3), Stash: bit(4),
					AllowIncompatibleDB: bit(5), Mode: mode, Sanitize: san,
				})
			}
		}
	}
	return out
}

// facts enumerates every combination of Facts.
func facts() []Facts {
	var out []Facts
	for i := 0; i < 1<<13; i++ {
		bit := func(n int) bool { return i&(1<<n) != 0 }
		for _, pol := range []string{SanitizeRequired, SanitizeOptional, SanitizeNone} {
			for _, fs := range []string{FilesProxy, FilesSync, FilesNone} {
				out = append(out, Facts{
					IsDDEV: bit(0), Busy: bit(1), HasDBLane: bit(2), Production: bit(3), AllowRaw: bit(4),
					SnapshotsEnabled: bit(5), AWSOK: bit(6), DBCompatible: bit(7), GitRemoteOK: bit(8),
					TreeDirty: bit(9), BackupResolved: bit(10), ShaResolved: bit(11), ShaAmbiguous: bit(12),
					SanitizePolicy: pol, FilesStrategy: fs,
				})
			}
		}
	}
	return out
}

// TestBuildIsTotal walks every request against every set of facts (~42M
// pairs would be too many, so requests are crossed with a stride through
// facts that still visits every fact value and every request) and asserts the
// properties the executor relies on.
func TestBuildIsTotal(t *testing.T) {
	reqs, fs := requests(), facts()
	if testing.Short() {
		fs = fs[:len(fs)/16]
	}
	pairs := 0
	for fi, f := range fs {
		// Every fact set meets a rotating slice of requests; across the loop
		// every request meets thousands of fact sets.
		for k := 0; k < 24; k++ {
			r := reqs[(fi*24+k)%len(reqs)]
			pairs++
			checkBuild(t, r, f)
		}
	}
	// And the full product for the fact sets that pass every gate, where the
	// step logic actually varies.
	for _, f := range fs {
		if f.Busy || !f.IsDDEV {
			continue
		}
		if !(f.AWSOK && f.DBCompatible && f.GitRemoteOK && f.BackupResolved && f.ShaResolved && !f.ShaAmbiguous && f.HasDBLane) {
			continue
		}
		for _, r := range reqs {
			pairs++
			checkBuild(t, r, f)
		}
	}
	t.Logf("checked %d request×facts pairs", pairs)
}

func checkBuild(t *testing.T, r Request, f Facts) {
	t.Helper()
	p, ref := Build(r, f)
	if ref != nil {
		if ref.Code == "" || ref.Message == "" {
			t.Fatalf("refusal without code or message: %+v for %+v / %+v", ref, r, f)
		}
		if len(p.Steps) != 0 {
			t.Fatalf("refusal with steps")
		}
		return
	}

	fail := func(why string) {
		t.Helper()
		t.Fatalf("%s\nreq   %+v\nfacts %+v\nsteps %v", why, r, f, p.Steps)
	}

	// Only legal situations get a plan.
	if f.Busy || !f.IsDDEV {
		fail("ran while busy or outside DDEV")
	}
	if !r.DB && !r.Files && !r.Code {
		fail("planned nothing")
	}

	// Steps are a subsequence of Order, without repeats, ending in record.
	last := -1
	for _, s := range p.Steps {
		i := s.index()
		if i <= last {
			fail("steps out of canonical order or repeated")
		}
		last = i
	}
	if !p.Last(StepRecord) {
		fail("plan doesn't end with record")
	}
	if p.Has(StepRestore) {
		fail("pull planned an undo-only step")
	}

	// Lanes produce exactly their steps.
	if p.Has(StepCodeCheckout) != r.Code {
		fail("code steps don't match --code")
	}
	if r.Code && r.Mode == ModeDataOnly {
		fail("code steps in data-only mode")
	}
	if p.Has(StepDBImport) != r.DB {
		fail("db steps don't match --db")
	}
	if p.Has(StepFiles) != r.Files {
		fail("files step doesn't match --files")
	}

	// A snapshot precedes the first destructive step whenever enabled.
	if f.SnapshotsEnabled {
		for _, s := range p.Steps {
			if s.Destructive() {
				fail("destructive step before snapshot")
			}
			if s == StepSnapshot {
				break
			}
		}
		if (r.DB || r.Code) && !p.Has(StepSnapshot) {
			fail("destructive pull without snapshot")
		}
	}
	if !r.DB && !r.Code && p.Has(StepSnapshot) {
		fail("snapshot for a non-destructive pull")
	}

	// Destructive pulls were confirmed.
	if (r.DB || r.Code) && !r.Yes {
		fail("destructive pull without --yes")
	}

	// Sanitizing is never skipped where it's required, and production data
	// is never imported raw without allow_raw.
	if r.DB {
		if f.SanitizePolicy == SanitizeRequired && !p.Has(StepSanitize) {
			fail("required sanitize missing")
		}
		if f.Production && !p.Has(StepSanitize) && !f.AllowRaw {
			fail("raw production import without allow_raw")
		}
		if f.SanitizePolicy == SanitizeNone && p.Has(StepSanitize) {
			fail("sanitize with policy none")
		}
		if p.Has(StepSanitize) != p.Sanitize {
			fail("Plan.Sanitize disagrees with steps")
		}
		// Maintenance on comes after import, and sanitize precedes deploy.
		if p.Has(StepSanitize) && StepSanitize.index() > StepDrushDeploy.index() {
			fail("deploy before sanitize")
		}
		if !f.AWSOK || !f.BackupResolved || (!f.DBCompatible && !r.AllowIncompatibleDB) {
			fail("db pull without its preconditions")
		}
	}
	if r.Code {
		if f.TreeDirty && !r.Stash {
			fail("code pull on a dirty tree without --stash")
		}
		if p.Has(StepStash) != f.TreeDirty {
			fail("stash step doesn't match tree state")
		}
		if !f.ShaResolved || f.ShaAmbiguous || !f.GitRemoteOK {
			fail("code pull without a resolved commit or reachable remote")
		}
	}
	if r.Files && f.FilesStrategy == FilesSync && !f.AWSOK {
		fail("files sync without AWS")
	}
}

func TestBuildIsPure(t *testing.T) {
	for _, r := range requests()[:200] {
		f := goodFacts()
		p1, r1 := Build(r, f)
		p2, r2 := Build(r, f)
		if !reflect.DeepEqual(p1, p2) || !reflect.DeepEqual(r1, r2) {
			t.Fatalf("Build(%+v) not deterministic", r)
		}
	}
}
