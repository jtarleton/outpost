// Package events is the daemon's event hub. Every event gets a monotonically
// increasing id and goes into a ring buffer, so a client that reconnects with
// Last-Event-ID (a browser across the DB swap, a CLI after a blip) replays
// exactly what it missed.
//
// Unlike a drop-on-full hub, a subscriber that can't keep up is disconnected
// rather than silently skipped: its stream ends, it reconnects with its last
// id, and the ring fills the gap. A gap larger than the ring is reported so
// the client knows to refetch full state.
package events

import (
	"encoding/json"
	"sync"
)

// DefaultRing is how many events are kept for replay.
const DefaultRing = 1000

// subBuffer is how far a subscriber may fall behind before it is cut off.
const subBuffer = 256

// Event is one published event.
type Event struct {
	ID   uint64          `json:"id"`
	Name string          `json:"name"`
	Data json.RawMessage `json:"data"`
}

// Hub fans events out to subscribers.
type Hub struct {
	mu     sync.Mutex
	nextID uint64
	ring   []Event // oldest first, len <= size
	size   int
	subs   map[*Sub]struct{}
}

// New returns a hub keeping size events for replay (DefaultRing if <= 0).
func New(size int) *Hub {
	if size <= 0 {
		size = DefaultRing
	}
	return &Hub{size: size, subs: map[*Sub]struct{}{}}
}

// Publish records and fans out an event. Data that can't be marshalled is
// published as null rather than dropped, so ids stay contiguous.
func (h *Hub) Publish(name string, data any) {
	h.publish(name, data, nil)
}

func (h *Hub) publish(name string, data any, forward func(Event)) {
	b, err := json.Marshal(data)
	if err != nil {
		b = []byte("null")
	}
	h.mu.Lock()
	defer h.mu.Unlock()
	h.nextID++
	ev := Event{ID: h.nextID, Name: name, Data: b}
	if len(h.ring) == h.size {
		copy(h.ring, h.ring[1:])
		h.ring[len(h.ring)-1] = ev
	} else {
		h.ring = append(h.ring, ev)
	}
	for s := range h.subs {
		select {
		case s.ch <- ev:
		default:
			// Too slow: cut it off; it will reconnect and replay.
			delete(h.subs, s)
			close(s.ch)
		}
	}
	if forward != nil {
		forward(ev)
	}
}

// LastID is the id of the most recent event (0 if none).
func (h *Hub) LastID() uint64 {
	h.mu.Lock()
	defer h.mu.Unlock()
	return h.nextID
}

// Sub is one subscription.
type Sub struct {
	h  *Hub
	ch chan Event
	// Replay holds the buffered events after the requested id.
	Replay []Event
	// Gap is true when events after the requested id were already evicted
	// from the ring: the client must refetch full state.
	Gap bool
}

// C delivers live events. It is closed when the subscriber is cut off for
// being slow, or on Close.
func (s *Sub) C() <-chan Event { return s.ch }

// Close ends the subscription.
func (s *Sub) Close() {
	s.h.mu.Lock()
	defer s.h.mu.Unlock()
	if _, ok := s.h.subs[s]; ok {
		delete(s.h.subs, s)
		close(s.ch)
	}
}

// Subscribe starts a subscription. With after > 0 it replays the buffered
// events with larger ids; replay and live delivery are atomic, so nothing
// is missed or repeated between them.
func (h *Hub) Subscribe(after uint64) *Sub {
	h.mu.Lock()
	defer h.mu.Unlock()
	s := &Sub{h: h, ch: make(chan Event, subBuffer)}
	if after > 0 {
		if after > h.nextID {
			// An id from before a daemon restart: everything is new.
			s.Gap = true
		} else {
			oldest := h.nextID + 1
			if len(h.ring) > 0 {
				oldest = h.ring[0].ID
			}
			if after+1 < oldest {
				s.Gap = true
			}
			for _, ev := range h.ring {
				if ev.ID > after {
					s.Replay = append(s.Replay, ev)
				}
			}
		}
	}
	h.subs[s] = struct{}{}
	return s
}
