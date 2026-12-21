package events

import (
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

func TestRelayPublisherConfiguration(t *testing.T) {
	for _, tc := range []struct {
		name, destination, key, want string
		invalid                      bool
	}{
		{name: "legacy by default"},
		{name: "explicit disable", destination: "off", key: "key"},
		{name: "DDEV sidecar", key: "key", want: defaultRelayURL},
		{name: "loopback", destination: "http://127.0.0.1:8090", key: "key", want: "http://127.0.0.1:8090/publish"},
		{name: "TLS", destination: "https://relay.example/publish", key: "key", want: "https://relay.example/publish"},
		{name: "missing key", destination: "http://live-relay:8090", invalid: true},
		{name: "cleartext not local", destination: "http://relay.example", key: "key", invalid: true},
		{name: "URL credentials", destination: "https://user:password@relay.example", key: "key", invalid: true},
		{name: "URL parameter", destination: "https://relay.example/publish?token=secret", key: "key", invalid: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			p, err := NewRelayPublisher(t.Context(), tc.destination, tc.key, io.Discard)
			if p != nil {
				defer p.Close()
			}
			if (err != nil) != tc.invalid || (p == nil) != (tc.want == "") {
				t.Fatalf("unexpected publisher availability: initialized=%v, error=%v", p != nil, err)
			}
			if p != nil && p.url != tc.want {
				t.Errorf("destination is %q, want %q", p.url, tc.want)
			}
		})
	}
}

func TestRelayPublisherForwardsLegacyEventsInOrder(t *testing.T) {
	received := make(chan relayMessage, 3)
	firstRequest := make(chan struct{})
	acceptFirst := make(chan struct{})
	sizes := make(chan int, 3)
	hub := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost || r.URL.Path != "/publish" || r.Header.Get("Authorization") != "Bearer test-publish-key" {
			t.Error("unexpected publish request")
		}
		var payload struct{ Messages []relayMessage }
		if err := json.NewDecoder(r.Body).Decode(&payload); err != nil || len(payload.Messages) == 0 {
			t.Errorf("bad publish payload: %+v (%v)", payload, err)
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		if payload.Messages[0].Type == "op.started" {
			close(firstRequest)
			select {
			case <-acceptFirst:
			case <-r.Context().Done():
				return
			}
		}
		sizes <- len(payload.Messages)
		for _, message := range payload.Messages {
			received <- message
		}
		w.WriteHeader(http.StatusAccepted)
	}))
	defer hub.Close()
	p, err := NewRelayPublisher(t.Context(), hub.URL, "test-publish-key", io.Discard)
	if err != nil {
		t.Fatal(err)
	}
	defer p.Close()
	legacy := New(0)
	subscription := legacy.Subscribe(0)
	defer subscription.Close()
	emit := p.Emit(legacy)
	names := []string{"op.started", "op.log", "op.finished"}
	for i, name := range names {
		emit(name, map[string]int{"id": i + 1})
		if i == 0 {
			select {
			case <-firstRequest:
			case <-time.After(3 * time.Second):
				t.Fatal("the first event did not publish immediately")
			}
		}
	}
	close(acceptFirst)
	for i, name := range names {
		select {
		case got := <-received:
			old := <-subscription.C()
			if len(got.Channels) != 1 || got.Channels[0] != "outpost:events" || got.Type != name || got.Type != old.Name || string(got.Data) != string(old.Data) || old.ID != uint64(i+1) {
				t.Errorf("event %d: got %+v, legacy %+v", i, got, old)
			}
		case <-time.After(3 * time.Second):
			t.Fatal("timed out waiting for Live Relay publish")
		}
	}
	if got := []int{<-sizes, <-sizes}; got[0] != 1 || got[1] != 2 || len(sizes) != 0 {
		t.Fatalf("publish sizes = %v, want [1 2]", got)
	}
}

func TestRelayPublisherDoesNotRedirectOrLogResponses(t *testing.T) {
	const key = "test-publish-key"
	hub := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/publish" {
			t.Error("publish followed a redirect")
		}
		http.Redirect(w, r, "/redirect", http.StatusTemporaryRedirect)
		_, _ = io.WriteString(w, key)
	}))
	defer hub.Close()
	p, err := NewRelayPublisher(t.Context(), hub.URL, key, io.Discard)
	if err != nil {
		t.Fatal(err)
	}
	defer p.Close()
	err = p.publish(t.Context(), []Event{{Name: "op.log", Data: json.RawMessage(`"line"`)}})
	if err == nil || !strings.Contains(err.Error(), "HTTP 307") || strings.Contains(err.Error(), key) {
		t.Errorf("unexpected publish error: %v", err)
	}
}

func TestRelayQueueFullStillDeliversLegacyEvents(t *testing.T) {
	p := &RelayPublisher{queue: make(chan Event, 2)}
	legacy := New(0)
	subscription := legacy.Subscribe(0)
	defer subscription.Close()
	emit := p.Emit(legacy)
	emit("op.started", 1)
	emit("op.log", 2)
	emit("op.finished", 3)
	if len(p.queue) != 2 || p.dropped.Load() != 1 || len(subscription.C()) != 3 {
		t.Fatal("a saturated relay queue should reserve room for completion and leave the legacy stream intact")
	}
	if got := []string{(<-p.queue).Name, (<-p.queue).Name}; got[0] != "op.started" || got[1] != "op.finished" {
		t.Errorf("queued events = %v, want [op.started op.finished]", got)
	}
}
