package probe

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"regexp"
	"strings"
)

// HTTPJSON reads a version string out of a JSON endpoint, e.g. Drupal's
// /status with checks.WidgetCo_build.status = "WidgetCo.v2026.12.1@fd9f43".
type HTTPJSON struct {
	URL        string
	JSONPath   string
	Pattern    *regexp.Regexp
	AuthHeader string
	AuthValue  string // read from AuthEnv at construction; never logged
	AuthEnv    string // name only, for error messages
	Client     *http.Client
}

func (h *HTTPJSON) Driver() string { return "http_json" }

// errRedirect stops redirects: a status endpoint that redirects is almost
// always bouncing an unauthenticated request to a login page, and following
// it would forward nothing useful (and, cross-host, Go drops our header).
var errRedirect = errors.New("redirect")

func (h *HTTPJSON) Live(ctx context.Context) (Result, error) {
	if h.AuthHeader != "" && h.AuthValue == "" {
		return Result{}, fmt.Errorf("$%s is not set", h.AuthEnv)
	}

	req, err := http.NewRequestWithContext(ctx, http.MethodGet, h.URL, nil)
	if err != nil {
		return Result{}, err
	}
	req.Header.Set("Accept", "application/json")
	req.Header.Set("User-Agent", "outpost")
	if h.AuthHeader != "" {
		req.Header.Set(h.AuthHeader, h.AuthValue)
	}

	client := *h.Client
	client.CheckRedirect = func(*http.Request, []*http.Request) error { return errRedirect }

	resp, err := client.Do(req)
	if err != nil {
		if errors.Is(err, errRedirect) {
			return Result{}, errors.New("endpoint redirected (to a login page?); check auth")
		}
		return Result{}, scrubURLError(err)
	}
	defer resp.Body.Close()

	switch {
	case resp.StatusCode == http.StatusUnauthorized || resp.StatusCode == http.StatusForbidden:
		if h.AuthHeader == "" {
			return Result{}, fmt.Errorf("endpoint requires login (%d); configure auth", resp.StatusCode)
		}
		return Result{}, fmt.Errorf("endpoint rejected the credential in $%s (%d)", h.AuthEnv, resp.StatusCode)
	case resp.StatusCode != http.StatusOK:
		return Result{}, fmt.Errorf("endpoint returned %d", resp.StatusCode)
	}

	body, err := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	if err != nil {
		return Result{}, scrubURLError(err)
	}
	dec := json.NewDecoder(bytes.NewReader(body))
	dec.UseNumber()
	var doc any
	if err := dec.Decode(&doc); err != nil {
		if ct := resp.Header.Get("Content-Type"); strings.Contains(ct, "html") {
			return Result{}, errors.New("endpoint returned HTML, not JSON (a login page?)")
		}
		return Result{}, errors.New("endpoint did not return JSON")
	}

	raw, err := LookupPath(doc, h.JSONPath)
	if err != nil {
		return Result{}, err
	}
	v, err := ParseVersion(h.Pattern, raw)
	if err != nil {
		return Result{}, err
	}
	return Result{Release: v.Release, SHA: v.SHA}, nil
}

// K8sImage is the phase 1 stub: configured chains may include it, and the
// chain skips it with a clear reason.
type K8sImage struct {
	Namespace  string
	Deployment string
}

func (k *K8sImage) Driver() string { return "k8s_image" }

func (k *K8sImage) Live(context.Context) (Result, error) {
	return Result{}, fmt.Errorf("k8s_image (%s/%s): %w", k.Namespace, k.Deployment, ErrNotImplemented)
}
