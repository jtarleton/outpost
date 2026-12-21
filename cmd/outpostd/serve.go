package main

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"flag"
	"fmt"
	"io/fs"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/jtarleton/outpost/internal/api"
	"github.com/jtarleton/outpost/internal/events"
	"github.com/jtarleton/outpost/internal/ops"
)

// SecretFile holds the API bearer secret, relative to the project root.
const SecretFile = ops.StateDir + "/secret"

func runServe(ctx context.Context, app *ops.App, args []string, d deps) int {
	fs := flag.NewFlagSet("serve", flag.ContinueOnError)
	fs.SetOutput(d.stderr)
	addr := fs.String("addr", ":8765", "listen address (inside the web container)")
	if err := fs.Parse(args); err != nil {
		return 2
	}

	secret, created, err := loadSecret(filepath.Join(app.Root, SecretFile))
	if err != nil {
		fmt.Fprintln(d.stderr, err)
		return 1
	}
	if created {
		fmt.Fprintf(d.stderr, "generated an API secret in %s\n", SecretFile)
	}
	app.Redact = append(app.Redact, secret)

	if n, err := app.Recover(); err != nil {
		fmt.Fprintln(d.stderr, err)
		return 1
	} else if n > 0 {
		fmt.Fprintf(d.stderr, "marked %d operation(s) from a previous run as interrupted; `outpostd status` shows what to undo\n", n)
	}

	hub := events.New(events.DefaultRing)
	app.Emit = hub.Publish
	srvCtx, cancel := context.WithCancel(ctx)
	defer cancel()
	opts := api.Options{Secret: secret, Hostnames: api.Hostnames(d.getenv("DDEV_HOSTNAME"))}
	forwarder, err := events.NewRelayPublisher(srvCtx, d.getenv("OUTPOST_LIVE_RELAY_URL"), d.getenv("LIVE_RELAY_PUBLISH_KEY"), d.stderr)
	if err != nil {
		fmt.Fprintf(d.stderr, "outpost: Live Relay is disabled: %s\n", err)
	} else if forwarder != nil {
		defer forwarder.Close()
		app.Emit = forwarder.Emit(hub)
		opts.EventTransport = "live_relay"
	}
	h, err := api.New(srvCtx, app, hub, opts)
	if err != nil {
		fmt.Fprintln(d.stderr, err)
		return 1
	}

	ln, err := d.listen(*addr)
	if err != nil {
		fmt.Fprintln(d.stderr, err)
		return 1
	}
	srv := &http.Server{Handler: h, ReadHeaderTimeout: 10 * time.Second, IdleTimeout: 2 * time.Minute}
	errc := make(chan error, 1)
	go func() { errc <- srv.Serve(ln) }()
	fmt.Fprintf(d.stderr, "outpostd %s listening on %s\n", version, ln.Addr())

	select {
	case err := <-errc:
		fmt.Fprintln(d.stderr, err)
		return 1
	case <-ctx.Done():
	}
	// Stop streams and running operations (which roll back), then close.
	cancel()
	shutdownCtx, stop := context.WithTimeout(context.WithoutCancel(ctx), 10*time.Second)
	defer stop()
	srv.Shutdown(shutdownCtx)
	h.Wait()
	fmt.Fprintln(d.stderr, "outpostd stopped")
	return 0
}

// loadSecret reads the API secret, creating it (0600) if absent.
func loadSecret(path string) (string, bool, error) {
	b, err := os.ReadFile(path)
	if err == nil {
		s := strings.TrimSpace(string(b))
		if len(s) < 32 {
			return "", false, fmt.Errorf("%s is shorter than 32 characters; delete it to generate a new one", path)
		}
		if fi, err := os.Stat(path); err == nil && fi.Mode().Perm()&0o077 != 0 {
			os.Chmod(path, 0o600)
		}
		return s, false, nil
	}
	if !errors.Is(err, fs.ErrNotExist) {
		return "", false, err
	}
	raw := make([]byte, 32)
	if _, err := rand.Read(raw); err != nil {
		return "", false, err
	}
	s := hex.EncodeToString(raw)
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return "", false, err
	}
	f, err := os.OpenFile(path, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
	if err != nil {
		return "", false, err
	}
	_, err = f.WriteString(s + "\n")
	if err = errors.Join(err, f.Close()); err != nil {
		return "", false, err
	}
	return s, true, nil
}

func netListen(addr string) (net.Listener, error) { return net.Listen("tcp", addr) }
