package backup

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/jtarleton/outpost/internal/config"
)

// The daemon builds its S3 client once and keeps it. If the profile exists in
// ~/.aws/config but its keys reach ~/.aws/credentials only later (or an SSO
// login happens later), the next call must pick them up instead of failing
// until the daemon restarts.
func TestS3RebuildsClientWhenCredentialsAppear(t *testing.T) {
	dir := t.TempDir()
	cfgFile := filepath.Join(dir, "config")
	credFile := filepath.Join(dir, "credentials")
	t.Setenv("AWS_CONFIG_FILE", cfgFile)
	t.Setenv("AWS_SHARED_CREDENTIALS_FILE", credFile)
	t.Setenv("AWS_EC2_METADATA_DISABLED", "true")
	for _, v := range []string{"AWS_PROFILE", "AWS_ACCESS_KEY_ID", "AWS_SECRET_ACCESS_KEY", "AWS_SESSION_TOKEN", "AWS_WEB_IDENTITY_TOKEN_FILE", "AWS_CONTAINER_CREDENTIALS_FULL_URI", "AWS_CONTAINER_CREDENTIALS_RELATIVE_URI"} {
		t.Setenv(v, "")
		os.Unsetenv(v)
	}

	var signed int
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.Contains(r.Header.Get("Authorization"), "Credential=AKIDEXAMPLE/") {
			signed++
		}
		w.Header().Set("Content-Type", "application/xml")
		_, _ = w.Write([]byte(`<?xml version="1.0" encoding="UTF-8"?><ListBucketResult><Name>b</Name><KeyCount>0</KeyCount><IsTruncated>false</IsTruncated></ListBucketResult>`))
	}))
	defer srv.Close()
	t.Setenv(EndpointEnv, srv.URL)

	if err := os.WriteFile(cfgFile, []byte("[profile outpost]\nregion = us-east-1\n"), 0o600); err != nil {
		t.Fatal(err)
	}

	ctx := context.Background()
	s, err := NewS3(ctx, config.AWS{Profile: "outpost", Region: "us-east-1"})
	if err != nil {
		t.Fatalf("NewS3 before the keys exist: %v", err)
	}
	if err := s.Check(ctx, "b", "p/"); err == nil || !strings.Contains(err.Error(), `profile "outpost"`) {
		t.Fatalf("Check with no keys: err = %v, want one naming the profile", err)
	}

	if err := os.WriteFile(credFile, []byte("[outpost]\naws_access_key_id = AKIDEXAMPLE\naws_secret_access_key = wJalrXUtnFEMI/K7MDENG/bPxRfiCYEXAMPLEKEY\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := s.Check(ctx, "b", "p/"); err != nil {
		t.Fatalf("Check after the credentials appeared: %v", err)
	}
	if signed != 1 {
		t.Fatalf("signed requests with the new credentials = %d, want 1", signed)
	}
}

func TestCredentialError(t *testing.T) {
	for msg, want := range map[string]bool{
		"operation error S3: ListObjectsV2, failed to refresh cached credentials, no EC2 IMDS role found": true,
		"operation error S3: ListObjectsV2, https response error StatusCode: 503":                         false,
	} {
		if got := credentialError(errors.New(msg)); got != want {
			t.Errorf("credentialError(%q) = %v, want %v", msg, got, want)
		}
	}
}
