package events

import (
	"encoding/json"
	"sync"
	"testing"
)

func ids(evs []Event) []uint64 {
	out := make([]uint64, len(evs))
	for i, e := range evs {
		out[i] = e.ID
	}
	return out
}

func TestPublishAndSubscribe(t *testing.T) {
	h := New(10)
	s := h.Subscribe(0)
	defer s.Close()
	h.Publish("op.step", map[string]string{"step": "db_import"})
	ev := <-s.C()
	if ev.ID != 1 || ev.Name != "op.step" || string(ev.Data) != `{"step":"db_import"}` {
		t.Fatalf("ev = %+v", ev)
	}
	if len(s.Replay) != 0 || s.Gap {
		t.Fatal("fresh subscriber got a replay")
	}
	h.Publish("bad", func() {}) // unmarshalable
	if ev := <-s.C(); ev.ID != 2 || string(ev.Data) != "null" {
		t.Fatalf("ev = %+v", ev)
	}
}

func TestReplayAfterID(t *testing.T) {
	h := New(5)
	for i := 0; i < 8; i++ {
		h.Publish("e", i)
	}
	// Ring holds 4..8.
	s := h.Subscribe(5)
	if got := ids(s.Replay); len(got) != 3 || got[0] != 6 || got[2] != 8 || s.Gap {
		t.Fatalf("replay = %v gap=%v", got, s.Gap)
	}
	s.Close()

	s = h.Subscribe(3) // 4 is the oldest kept: nothing lost
	if s.Gap || len(s.Replay) != 5 {
		t.Fatalf("after 3: %v gap=%v", ids(s.Replay), s.Gap)
	}
	s.Close()

	s = h.Subscribe(2) // 3 was evicted
	if !s.Gap || len(s.Replay) != 5 {
		t.Fatalf("after 2: %v gap=%v", ids(s.Replay), s.Gap)
	}
	s.Close()

	s = h.Subscribe(99) // from a previous daemon
	if !s.Gap || len(s.Replay) != 0 {
		t.Fatal("future id not treated as a gap")
	}
	s.Close()

	s = h.Subscribe(8) // up to date
	if s.Gap || len(s.Replay) != 0 {
		t.Fatal("up-to-date subscriber got a replay")
	}
	s.Close()
}

func TestSlowSubscriberIsCutOffNotSkipped(t *testing.T) {
	h := New(DefaultRing)
	slow := h.Subscribe(0)
	for i := 0; i < subBuffer+10; i++ {
		h.Publish("e", i)
	}
	var got []Event
	for ev := range slow.C() { // closed after the buffer drains
		got = append(got, ev)
	}
	if len(got) != subBuffer {
		t.Fatalf("got %d before cut-off", len(got))
	}
	// Reconnecting with the last id replays the rest, contiguously.
	again := h.Subscribe(got[len(got)-1].ID)
	defer again.Close()
	if again.Gap || len(again.Replay) != 10 || again.Replay[0].ID != got[len(got)-1].ID+1 {
		t.Fatalf("replay = %v gap=%v", ids(again.Replay), again.Gap)
	}
	slow.Close() // closing a cut-off sub is safe
}

func TestConcurrentPublishIDsAreUniqueAndOrdered(t *testing.T) {
	h := New(DefaultRing)
	s := h.Subscribe(0)
	defer s.Close()
	var wg sync.WaitGroup
	for w := 0; w < 4; w++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for i := 0; i < 50; i++ {
				h.Publish("e", i)
			}
		}()
	}
	wg.Wait()
	var last uint64
	for i := 0; i < 200; i++ {
		ev := <-s.C()
		if ev.ID != last+1 {
			t.Fatalf("id %d after %d", ev.ID, last)
		}
		last = ev.ID
	}
	if h.LastID() != 200 {
		t.Fatalf("LastID = %d", h.LastID())
	}
	var v int
	if err := json.Unmarshal(s.h.ring[0].Data, &v); err != nil {
		t.Fatal(err)
	}
}
