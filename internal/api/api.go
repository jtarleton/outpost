// Package api is outpostd's HTTP interface: JSON endpoints over ops, an SSE
// stream over the event hub, bearer-secret auth, short-lived read-only
// tokens for EventSource (which can't send headers), and a CORS policy that
// admits only the project's own DDEV hostnames.
package api

import (
	"context"
	"crypto/rand"
	"crypto/subtle"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/jtarleton/outpost/internal/events"
	"github.com/jtarleton/outpost/internal/ops"
	"github.com/jtarleton/outpost/internal/plan"
	"github.com/jtarleton/outpost/internal/store"
)

// Defaults.
const (
	TokenTTL       = 5 * time.Minute
	maxBody        = 64 << 10
	heartbeatEvery = 15 * time.Second
	actor          = "api"
	// ActorHeader lets a trusted (bearer-authenticated) caller such as the
	// Drupal dashboard name the person behind a request, e.g. "drupal:admin".
	ActorHeader = "X-Outpost-Actor"
)

var actorRe = regexp.MustCompile(`^[A-Za-z0-9_.@:+-]{1,64}$`)

// actorOf is "api", or "api/<name>" when the caller sent a well-formed
// X-Outpost-Actor. Malformed values are ignored rather than rejected.
func actorOf(r *http.Request) string {
	if v := r.Header.Get(ActorHeader); actorRe.MatchString(v) {
		return actor + "/" + v
	}
	return actor
}

// Server serves the API. Build it with New.
type Server struct {
	app     *ops.App
	hub     *events.Hub
	secret  string
	origins map[string]bool
	now     func() time.Time
	// eventTransport advertises optional Live Relay delivery to dashboards.
	eventTransport string

	// base outlives requests: operations started over HTTP keep running
	// after the 202, and stop (rolling back) only when the daemon shuts down.
	base context.Context
	wg   sync.WaitGroup

	mu     sync.Mutex
	tokens map[string]time.Time

	heartbeat time.Duration
	mux       *http.ServeMux
}

// Options configure a Server.
type Options struct {
	Secret string
	// Hostnames are the project's DDEV hostnames (DDEV_HOSTNAME, comma
	// separated); CORS admits https://<host> and https://<host>:8766.
	Hostnames      []string
	Now            func() time.Time
	EventTransport string
}

// New wires a server. base is the daemon's lifetime context.
func New(base context.Context, app *ops.App, hub *events.Hub, o Options) (*Server, error) {
	if len(o.Secret) < 32 {
		return nil, errors.New("api secret must be at least 32 characters")
	}
	s := &Server{
		app: app, hub: hub, secret: o.Secret, base: base,
		origins: map[string]bool{}, tokens: map[string]time.Time{},
		now: o.Now, heartbeat: heartbeatEvery,
		eventTransport: o.EventTransport,
	}
	if s.now == nil {
		s.now = time.Now
	}
	for _, h := range o.Hostnames {
		if h = strings.TrimSpace(h); h != "" {
			s.origins["https://"+h] = true
			s.origins["https://"+h+":8766"] = true
		}
	}
	m := http.NewServeMux()
	routes := []struct {
		method, path string
		h            http.HandlerFunc
	}{
		{"GET", "/api/status", s.auth(s.status)},
		{"GET", "/api/sources", s.auth(s.sources)},
		{"GET", "/api/history", s.auth(s.history)},
		{"GET", "/api/snapshots", s.auth(s.snapshots)},
		{"POST", "/api/pull", s.auth(s.pull)},
		{"POST", "/api/undo", s.auth(s.undo)},
		{"POST", "/api/token", s.auth(s.token)},
		{"GET", "/events", s.events},
	}
	allow := map[string]string{}
	for _, rt := range routes {
		m.HandleFunc(rt.method+" "+rt.path, rt.h)
		allow[rt.path] = rt.method
	}
	m.HandleFunc("/", func(w http.ResponseWriter, r *http.Request) {
		if method, ok := allow[r.URL.Path]; ok {
			w.Header().Set("Allow", method)
			writeErr(w, http.StatusMethodNotAllowed, "method_not_allowed", "use "+method)
			return
		}
		writeErr(w, http.StatusNotFound, "not_found", "no such endpoint")
	})
	s.mux = m
	return s, nil
}

// Wait blocks until operations started over HTTP have finished (after the
// base context is cancelled, they roll back first).
func (s *Server) Wait() { s.wg.Wait() }

func (s *Server) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("X-Content-Type-Options", "nosniff")
	w.Header().Set("Cache-Control", "no-store")
	if origin := r.Header.Get("Origin"); origin != "" {
		if !s.origins[origin] {
			writeErr(w, http.StatusForbidden, "origin", "origin not allowed")
			return
		}
		h := w.Header()
		h.Set("Access-Control-Allow-Origin", origin)
		h.Set("Vary", "Origin")
		if r.Method == http.MethodOptions {
			h.Set("Access-Control-Allow-Methods", "GET, POST")
			h.Set("Access-Control-Allow-Headers", "Authorization, Content-Type, Last-Event-ID")
			h.Set("Access-Control-Max-Age", "600")
			w.WriteHeader(http.StatusNoContent)
			return
		}
	}
	s.mux.ServeHTTP(w, r)
}

// --- auth ---

func (s *Server) bearerOK(r *http.Request) bool {
	h := r.Header.Get("Authorization")
	tok, ok := strings.CutPrefix(h, "Bearer ")
	return ok && subtle.ConstantTimeCompare([]byte(tok), []byte(s.secret)) == 1
}

func (s *Server) auth(next http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if !s.bearerOK(r) {
			writeErr(w, http.StatusUnauthorized, "unauthorized", "missing or wrong bearer secret")
			return
		}
		next(w, r)
	}
}

// tokenOK accepts a minted read-only token (single purpose: /events).
func (s *Server) tokenOK(tok string) bool {
	if tok == "" {
		return false
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	now := s.now()
	for t, exp := range s.tokens {
		if now.After(exp) {
			delete(s.tokens, t)
		}
	}
	for t := range s.tokens {
		if subtle.ConstantTimeCompare([]byte(t), []byte(tok)) == 1 {
			return true
		}
	}
	return false
}

func (s *Server) token(w http.ResponseWriter, r *http.Request) {
	b := make([]byte, 24)
	if _, err := rand.Read(b); err != nil {
		writeErr(w, http.StatusInternalServerError, "internal", "can't mint a token")
		return
	}
	tok := hex.EncodeToString(b)
	exp := s.now().Add(TokenTTL)
	s.mu.Lock()
	s.tokens[tok] = exp
	s.mu.Unlock()
	writeJSON(w, http.StatusOK, map[string]any{"token": tok, "expires_at": exp.UTC(), "scope": "events:read"})
}

// --- read endpoints ---

type statusResponse struct {
	ops.Status
	EventTransport string `json:"event_transport,omitempty"`
}

func (s *Server) currentStatus(ctx context.Context) (statusResponse, error) {
	status, err := s.app.Status(ctx)
	return statusResponse{Status: status, EventTransport: s.eventTransport}, err
}

func (s *Server) status(w http.ResponseWriter, r *http.Request) {
	st, err := s.currentStatus(r.Context())
	if err != nil {
		writeErr(w, http.StatusInternalServerError, "internal", err.Error())
		return
	}
	writeJSON(w, http.StatusOK, st)
}

func (s *Server) sources(w http.ResponseWriter, r *http.Request) {
	q := r.URL.Query()
	v, err := s.app.Sources(r.Context(), ops.SourcesOptions{Only: q.Get("name"), Fetch: q.Get("fetch") == "1"})
	if err != nil {
		writeErr(w, http.StatusBadRequest, "bad_request", err.Error())
		return
	}
	writeJSON(w, http.StatusOK, v)
}

func (s *Server) history(w http.ResponseWriter, r *http.Request) {
	limit := 20
	if l := r.URL.Query().Get("limit"); l != "" {
		n, err := strconv.Atoi(l)
		if err != nil || n < 1 || n > 500 {
			writeErr(w, http.StatusBadRequest, "bad_request", "limit must be 1..500")
			return
		}
		limit = n
	}
	h, err := s.app.History(limit)
	if err != nil {
		writeErr(w, http.StatusInternalServerError, "internal", err.Error())
		return
	}
	writeJSON(w, http.StatusOK, h)
}

func (s *Server) snapshots(w http.ResponseWriter, r *http.Request) {
	v, err := s.app.Snapshots()
	if err != nil {
		writeErr(w, http.StatusInternalServerError, "internal", err.Error())
		return
	}
	writeJSON(w, http.StatusOK, v)
}

// --- operations ---

func decode(w http.ResponseWriter, r *http.Request, v any) bool {
	if ct := r.Header.Get("Content-Type"); ct != "" && !strings.HasPrefix(ct, "application/json") {
		writeErr(w, http.StatusUnsupportedMediaType, "bad_request", "send application/json")
		return false
	}
	dec := json.NewDecoder(http.MaxBytesReader(w, r.Body, maxBody))
	dec.DisallowUnknownFields()
	if err := dec.Decode(v); err != nil && !errors.Is(err, io.EOF) {
		writeErr(w, http.StatusBadRequest, "bad_request", "invalid JSON body: "+err.Error())
		return false
	}
	return true
}

func (s *Server) pull(w http.ResponseWriter, r *http.Request) {
	var req plan.Request
	if !decode(w, r, &req) {
		return
	}
	if r.URL.Query().Get("dry_run") == "1" {
		pv, err := s.app.Preview(r.Context(), req)
		if err != nil {
			writeOpErr(w, err)
			return
		}
		writeJSON(w, http.StatusOK, pv)
		return
	}
	who := actorOf(r)
	s.start(w, func(ctx context.Context) (*store.Op, error) { return s.app.Pull(ctx, req, who) })
}

// UndoRequest is POST /api/undo's body.
type UndoRequest struct {
	SnapshotID int64 `json:"snapshot_id,omitempty"`
	Code       bool  `json:"code,omitempty"`
	Yes        bool  `json:"yes"`
}

func (s *Server) undo(w http.ResponseWriter, r *http.Request) {
	var req UndoRequest
	if !decode(w, r, &req) {
		return
	}
	who := actorOf(r)
	if req.Code {
		s.start(w, func(ctx context.Context) (*store.Op, error) { return s.app.UndoCode(ctx, req.Yes, who) })
		return
	}
	s.start(w, func(ctx context.Context) (*store.Op, error) {
		return s.app.Undo(ctx, ops.UndoOptions{SnapshotID: req.SnapshotID, Yes: req.Yes}, who)
	})
}

// start runs an operation in the background and answers as soon as either
// its row exists (202 with the op) or it was refused (409) or failed to
// start. Progress then flows over /events.
func (s *Server) start(w http.ResponseWriter, run func(ctx context.Context) (*store.Op, error)) {
	started := make(chan ops.StartedEvent, 1)
	done := make(chan error, 1)
	ctx := ops.WithOnStart(s.base, func(ev ops.StartedEvent) { started <- ev })
	s.wg.Add(1)
	go func() {
		defer s.wg.Done()
		_, err := run(ctx)
		done <- err
	}()
	select {
	case ev := <-started:
		writeJSON(w, http.StatusAccepted, map[string]any{"op": ev})
	case err := <-done:
		if err == nil {
			err = errors.New("operation ended without starting")
		}
		writeOpErr(w, err)
	}
}

func writeOpErr(w http.ResponseWriter, err error) {
	var ref *plan.Refusal
	switch {
	case errors.As(err, &ref):
		writeJSON(w, http.StatusConflict, map[string]any{"error": map[string]string{"code": ref.Code, "message": ref.Message}, "refusal": ref})
	case errors.Is(err, ops.ErrNoSnapshot), errors.Is(err, ops.ErrNoCheckout):
		writeErr(w, http.StatusNotFound, "nothing_to_undo", err.Error())
	default:
		writeErr(w, http.StatusBadRequest, "failed", err.Error())
	}
}

// --- SSE ---

func (s *Server) events(w http.ResponseWriter, r *http.Request) {
	if !s.bearerOK(r) && !s.tokenOK(r.URL.Query().Get("token")) {
		writeErr(w, http.StatusUnauthorized, "unauthorized", "send the bearer secret or a token from POST /api/token")
		return
	}
	fl, ok := w.(http.Flusher)
	if !ok {
		writeErr(w, http.StatusInternalServerError, "internal", "streaming unsupported")
		return
	}
	var after uint64
	last := r.Header.Get("Last-Event-ID")
	if last == "" {
		last = r.URL.Query().Get("last_event_id")
	}
	if last != "" {
		n, err := strconv.ParseUint(last, 10, 64)
		if err != nil {
			writeErr(w, http.StatusBadRequest, "bad_request", "Last-Event-ID must be a number")
			return
		}
		after = n
	}
	sub := s.hub.Subscribe(after)
	defer sub.Close()

	h := w.Header()
	h.Set("Content-Type", "text/event-stream")
	h.Set("Connection", "keep-alive")
	h.Set("X-Accel-Buffering", "no")
	w.WriteHeader(http.StatusOK)
	fmt.Fprint(w, "retry: 3000\n\n")

	// hello carries full state when the client is new or lost events; it
	// has no id, so it doesn't move the client's Last-Event-ID.
	if after == 0 || sub.Gap {
		st, err := s.currentStatus(r.Context())
		hello := map[string]any{"last_id": s.hub.LastID(), "gap": sub.Gap}
		if err == nil {
			hello["status"] = st
		}
		b, _ := json.Marshal(hello)
		writeEvent(w, 0, "hello", b)
	}
	for _, ev := range sub.Replay {
		writeEvent(w, ev.ID, ev.Name, ev.Data)
	}
	fl.Flush()

	tick := time.NewTicker(s.heartbeat)
	defer tick.Stop()
	for {
		select {
		case <-r.Context().Done():
			return
		case <-s.base.Done():
			return
		case ev, ok := <-sub.C():
			if !ok {
				return // cut off for being slow; the client reconnects and replays
			}
			writeEvent(w, ev.ID, ev.Name, ev.Data)
			fl.Flush()
		case <-tick.C:
			fmt.Fprint(w, ": ping\n\n")
			fl.Flush()
		}
	}
}

func writeEvent(w io.Writer, id uint64, name string, data []byte) {
	if id > 0 {
		fmt.Fprintf(w, "id: %d\n", id)
	}
	// JSON has no raw newlines, so one data line suffices.
	fmt.Fprintf(w, "event: %s\ndata: %s\n\n", name, data)
}

// --- responses ---

func writeJSON(w http.ResponseWriter, code int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(code)
	enc := json.NewEncoder(w)
	enc.SetEscapeHTML(false)
	enc.Encode(v)
}

func writeErr(w http.ResponseWriter, code int, errCode, msg string) {
	writeJSON(w, code, map[string]any{"error": map[string]string{"code": errCode, "message": msg}})
}

// Hostnames splits DDEV_HOSTNAME.
func Hostnames(v string) []string {
	var out []string
	for _, h := range strings.Split(v, ",") {
		h = strings.TrimSpace(h)
		if h == "" {
			continue
		}
		if u, err := url.Parse("https://" + h); err == nil && u.Host == h {
			out = append(out, h)
		}
	}
	return out
}
