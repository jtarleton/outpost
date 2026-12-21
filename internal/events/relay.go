package events

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"strings"
	"sync/atomic"
	"time"
)

const (
	defaultRelayURL = "http://live-relay:8090/publish"
	relayChannel    = "outpost:events"
	relayQueueSize  = 1024
	relayBatchSize  = 8 // With maxRelayData this fits the hub's 1 MiB body limit.
	maxRelayData    = 64 << 10
)

// RelayPublisher forwards daemon events to a native Live Relay hub in order.
// The legacy ring continues serving independent of the publisher.
type RelayPublisher struct {
	url     string
	key     string
	client  *http.Client
	queue   chan Event
	dropped atomic.Uint64
	cancel  context.CancelFunc
	done    chan struct{}
}

// NewRelayPublisher starts a publisher when a key is present. With no
// destination it uses the Live Relay DDEV sidecar. The value "off" disables it.
func NewRelayPublisher(ctx context.Context, destination, key string, log io.Writer) (*RelayPublisher, error) {
	destination, key = strings.TrimSpace(destination), strings.TrimSpace(key)
	if destination == "off" || (destination == "" && key == "") {
		return nil, nil
	}
	if key == "" {
		return nil, errors.New("set LIVE_RELAY_PUBLISH_KEY to enable Live Relay")
	}
	if destination == "" {
		destination = defaultRelayURL
	}
	endpoint, err := relayEndpoint(destination)
	if err != nil {
		return nil, err
	}
	transport := http.DefaultTransport.(*http.Transport).Clone()
	// The DDEV service is private. Send its bearer key directly to the
	// configured destination and never follow a redirect.
	transport.Proxy = nil
	ctx, cancel := context.WithCancel(ctx)
	p := &RelayPublisher{
		url: endpoint,
		key: key,
		client: &http.Client{
			Transport: transport,
			Timeout:   3 * time.Second,
			CheckRedirect: func(*http.Request, []*http.Request) error {
				return http.ErrUseLastResponse
			},
		},
		queue:  make(chan Event, relayQueueSize),
		cancel: cancel,
		done:   make(chan struct{}),
	}
	go p.run(ctx, log)
	return p, nil
}

func relayEndpoint(destination string) (string, error) {
	u, err := url.Parse(destination)
	if err != nil || u.Hostname() == "" || u.User != nil || u.ForceQuery || u.RawQuery != "" || u.Fragment != "" {
		return "", errors.New("OUTPOST_LIVE_RELAY_URL must be a hub URL without credentials, a query or a fragment")
	}
	host := strings.ToLower(u.Hostname())
	loopback := net.ParseIP(host).IsLoopback() || host == "localhost"
	if u.Scheme != "https" && !(u.Scheme == "http" && (loopback || host == "live-relay")) {
		return "", errors.New("OUTPOST_LIVE_RELAY_URL requires HTTPS except for loopback and the DDEV live-relay service")
	}
	switch u.EscapedPath() {
	case "", "/":
		u.Path = "/publish"
	case "/publish":
	default:
		return "", errors.New("OUTPOST_LIVE_RELAY_URL must end at the hub root or /publish")
	}
	return u.String(), nil
}

// Emit queues the same serialized event, in the same order, as the legacy hub.
// A full queue never blocks a pull or interferes with the legacy stream.
func (p *RelayPublisher) Emit(hub *Hub) func(string, any) {
	return func(name string, data any) {
		hub.publish(name, data, p.enqueue)
	}
}

func (p *RelayPublisher) enqueue(event Event) {
	// Keep the final slot open for completion when a burst fills the queue.
	if len(event.Data) <= maxRelayData && (event.Name == "op.finished" || len(p.queue) < cap(p.queue)-1) {
		select {
		case p.queue <- event:
			return
		default:
		}
	}
	p.dropped.Add(1)
}

// Close cancels in-flight publishing and shuts down the worker.
func (p *RelayPublisher) Close() {
	p.cancel()
	<-p.done
}

func (p *RelayPublisher) run(ctx context.Context, log io.Writer) {
	defer close(p.done)
	defer p.client.CloseIdleConnections()
	var lastWarning time.Time
	for ctx.Err() == nil {
		select {
		case <-ctx.Done():
			return
		case event := <-p.queue:
			batch := make([]Event, 1, relayBatchSize)
			batch[0] = event
			// This worker is the only receiver, so these queued events are
			// ready now. A single event still publishes without waiting.
			for len(batch) < relayBatchSize && len(p.queue) > 0 {
				batch = append(batch, <-p.queue)
			}
			err := p.publish(ctx, batch)
			if err != nil {
				p.dropped.Add(uint64(len(batch)))
			}
			if p.dropped.Load() > 0 && time.Since(lastWarning) >= 30*time.Second && ctx.Err() == nil {
				fmt.Fprintf(log, "outpost: Live Relay skipped %d event(s); the legacy stream is still available\n", p.dropped.Swap(0))
				if err != nil {
					fmt.Fprintf(log, "outpost: %s\n", err)
				}
				lastWarning = time.Now()
			}
		}
	}
}

type relayMessage struct {
	Channels []string        `json:"channels"`
	Type     string          `json:"type"`
	Data     json.RawMessage `json:"data"`
}

func (p *RelayPublisher) publish(ctx context.Context, batch []Event) error {
	messages := make([]relayMessage, len(batch))
	for i, event := range batch {
		messages[i] = relayMessage{Channels: []string{relayChannel}, Type: event.Name, Data: event.Data}
	}
	body, err := json.Marshal(struct {
		Messages []relayMessage `json:"messages"`
	}{Messages: messages})
	if err != nil {
		return errors.New("could not encode a Live Relay event")
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, p.url, bytes.NewReader(body))
	if err != nil {
		return errors.New("could not build a Live Relay request")
	}
	req.Header.Set("Authorization", "Bearer "+p.key)
	req.Header.Set("Content-Type", "application/json")
	resp, err := p.client.Do(req)
	if err != nil {
		return errors.New("could not reach the Live Relay hub")
	}
	defer resp.Body.Close()
	// Drain small acknowledgements so the next event can reuse the socket.
	_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 4096))
	if resp.StatusCode != http.StatusAccepted {
		return fmt.Errorf("Live Relay returned HTTP %d", resp.StatusCode)
	}
	return nil
}
