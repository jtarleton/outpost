package main

import (
	"bytes"
	"strings"
	"testing"
	"time"

	"github.com/jtarleton/outpost/internal/gitx"
	"github.com/jtarleton/outpost/internal/ops"
	"github.com/jtarleton/outpost/internal/store"
)

func TestRenderStatusShowsDeployIDs(t *testing.T) {
	committed := time.Date(2026, 12, 14, 9, 30, 0, 0, time.UTC)
	st := ops.Status{
		Project: "site",
		Git:     &gitx.State{Branch: "main", Head: "1a2b3c4d5e6f"},
		Code:    &ops.CodeRef{DeployID: "main @ 1a2b3c4", Branch: "main", Time: committed, Subject: "Add hero"},
		DB: &store.LocalDB{Source: "prod", BackupKey: "k.sql.gz", BackupTime: committed, BackupSHA: "9f8e7d6c",
			BackupRelease: "v2026.12.1", SHAProbe: "github_deployments", SHAConfidence: "confirmed", Sanitized: true},
		DBCode: &ops.CodeRef{DeployID: "release @ 9f8e7d6", Branch: "release", Release: "v2026.12.1"},
	}
	var b bytes.Buffer
	renderStatus(&b, st)
	out := b.String()
	for _, want := range []string{
		"Code     main @ 1a2b3c4 · committed 2026-12-14 09:30 UTC · Add hero\n",
		"code then: release @ 9f8e7d6 (v2026.12.1) (github_deployments, confirmed)",
	} {
		if !strings.Contains(out, want) {
			t.Fatalf("missing %q in:\n%s", want, out)
		}
	}

	// Without a CodeRef (older daemon state), the old format remains.
	st.Code, st.DBCode = nil, nil
	b.Reset()
	renderStatus(&b, st)
	if !strings.Contains(b.String(), "Code     main @ 1a2b3c4\n") || !strings.Contains(b.String(), "code then: v2026.12.1 @ 9f8e7d6") {
		t.Fatalf("fallback:\n%s", b.String())
	}
}
