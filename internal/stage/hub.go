package stage

import (
	"encoding/json"
	"sync"
)

// DefaultBuffer is how many events a subscriber may fall behind before it
// is disconnected.
const DefaultBuffer = 64

// Event is one SSE event: its type and its JSON payload.
type Event struct {
	Type string
	Data []byte
}

// Hub fans each desk room's events out to that room's subscribers.
// Publishing never waits: a subscriber whose buffer is full is dropped.
type Hub struct {
	buffer int
	mu     sync.Mutex
	subs   map[string]map[*Subscriber]struct{} // by room
}

// Subscriber is one open stream on one room. ch carries its events; gone
// is closed when the hub drops it for falling behind.
type Subscriber struct {
	room string
	ch   chan Event
	gone chan struct{}
}

// NewHub returns a hub whose subscribers buffer up to buffer events
// (0: DefaultBuffer).
func NewHub(buffer int) *Hub {
	if buffer <= 0 {
		buffer = DefaultBuffer
	}
	return &Hub{buffer: buffer, subs: map[string]map[*Subscriber]struct{}{}}
}

// Subscribe opens a stream on room. The caller must Unsubscribe it.
func (h *Hub) Subscribe(room string) *Subscriber {
	s := &Subscriber{room: room, ch: make(chan Event, h.buffer), gone: make(chan struct{})}
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.subs[room] == nil {
		h.subs[room] = map[*Subscriber]struct{}{}
	}
	h.subs[room][s] = struct{}{}
	return s
}

// Unsubscribe closes s's stream. It is a no-op for a dropped subscriber.
func (h *Hub) Unsubscribe(s *Subscriber) {
	h.mu.Lock()
	defer h.mu.Unlock()
	delete(h.subs[s.room], s)
}

// Publish sends an event of type typ with payload v (marshalled to JSON)
// to every subscriber of room, dropping any whose buffer is full.
func (h *Hub) Publish(room, typ string, v any) {
	data, err := json.Marshal(v)
	if err != nil {
		panic(err) // the payloads are this package's own structs
	}
	e := Event{Type: typ, Data: data}
	h.mu.Lock()
	defer h.mu.Unlock()
	for s := range h.subs[room] {
		select {
		case s.ch <- e:
		default:
			delete(h.subs[room], s)
			close(s.gone)
		}
	}
}
