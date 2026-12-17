package ops

import (
	"context"
	"strings"
	"testing"

	"github.com/jtarleton/outpost/internal/gitx"
)

func TestPickBranch(t *testing.T) {
	cases := []struct {
		name string
		in   []gitx.BranchTip
		want string
	}{
		{"none", nil, ""},
		{"tip beats main", []gitx.BranchTip{{Name: "main"}, {Name: "release/2026-12", AtTip: true}}, "release/2026-12"},
		{"main beats others", []gitx.BranchTip{{Name: "a"}, {Name: "main"}, {Name: "develop"}}, "main"},
		{"outpost branches last", []gitx.BranchTip{{Name: "outpost/prod-abc", AtTip: true}, {Name: "feature"}}, "feature"},
		{"local beats remote", []gitx.BranchTip{{Name: "stage", Remote: true, AtTip: true}, {Name: "dev1", AtTip: true}}, "dev1"},
		{"shorter then alphabetical", []gitx.BranchTip{{Name: "zz"}, {Name: "bb"}, {Name: "ccc"}}, "bb"},
	}
	for _, c := range cases {
		if got := pickBranch(c.in, "outpost/"); got != c.want {
			t.Errorf("%s: got %q, want %q", c.name, got, c.want)
		}
	}
}

func TestDeployID(t *testing.T) {
	if got := DeployID("main", "1a2b3c4d5e6f"); got != "main @ 1a2b3c4" {
		t.Fatal(got)
	}
	if got := DeployID("", "1a2b3c4d5e6f"); got != "1a2b3c4" {
		t.Fatal(got)
	}
}

func TestDescribe(t *testing.T) {
	f := newFixture(t)
	ctx := context.Background()
	c3 := f.commits[2]
	gitRun(t, f.root, "tag", "v9", f.commits[0])

	cases := []struct {
		name, sha, ref, from string
		want                 string
		branchFrom, release  string
	}{
		{"checkout branch", c3, "main", "checkout", "main @ " + c3[:7], "checkout", ""},
		{"deployed branch", c3[:7], "refs/heads/release", "deploy", "release @ " + c3[:7], "deploy", ""},
		{"deployed tag is a release", f.commits[0], "v9", "deploy", "main @ " + f.commits[0][:7], "contains", "v9"},
		{"sha-only deploy", c3, c3[:9], "deploy", "main @ " + c3[:7], "contains", ""},
		{"no ref", c3, "", "deploy", "main @ " + c3[:7], "contains", ""},
	}
	for _, c := range cases {
		got := f.app.describe(ctx, c.sha, c.ref, c.from, "")
		if got.DeployID != c.want || got.BranchFrom != c.branchFrom || got.Release != c.release {
			t.Errorf("%s: got %+v", c.name, got)
		}
		if got.SHA != f.commits[0] && got.SHA != c3 || got.Time.IsZero() || got.Subject == "" {
			t.Errorf("%s: commit details missing: %+v", c.name, got)
		}
	}

	unknown := f.app.describe(ctx, "deadbeefcafe", "main", "deploy", "")
	if unknown.DeployID != "main @ deadbee" || unknown.Unresolved == "" || !unknown.Time.IsZero() {
		t.Fatalf("unknown commit: %+v", unknown)
	}
}

func TestStatusAndSourcesCarryDeployIDs(t *testing.T) {
	f := newFixture(t)
	ctx := context.Background()
	st, err := f.app.Status(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if st.Git == nil || st.Code == nil || st.Code.DeployID != "main @ "+st.Git.Head[:7] || st.Code.BranchFrom != "checkout" || st.Code.Subject == "" {
		t.Fatalf("status code = %+v", st.Code)
	}

	views, err := f.app.Sources(ctx, SourcesOptions{Only: "prod"})
	if err != nil {
		t.Fatal(err)
	}
	v := views[0]
	if v.LiveCode == nil || !strings.HasSuffix(v.LiveCode.DeployID, "@ "+f.commits[2][:7]) {
		t.Fatalf("live code = %+v", v.LiveCode)
	}
	if v.BackupCode == nil || !strings.HasSuffix(v.BackupCode.DeployID, "@ "+f.commits[1][:7]) {
		t.Fatalf("backup code = %+v (pairing %+v)", v.BackupCode, v.BackupCommit)
	}

	if _, err := f.app.Pull(ctx, dbPull(), "cli"); err != nil {
		t.Fatal(err)
	}
	st, _ = f.app.Status(ctx)
	if st.DB == nil || st.DB.BackupRef != "v1" || st.DBCode == nil || st.DBCode.SHA != f.commits[1] {
		t.Fatalf("db = %+v, db code = %+v", st.DB, st.DBCode)
	}
}
