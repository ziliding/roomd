package room

import "sync"

// seenEvents remembers the most recent event ids of one room, so that an
// event delivered by several bots' sync loops is handled once.
type seenEvents struct {
	mu    sync.Mutex
	ids   map[string]struct{}
	order []string // ring of the ids in ids, oldest at next
	next  int
}

// seenCap is how many event ids a room remembers. Every sync loop delivers
// an event within seconds of the others, far fewer events apart than this.
const seenCap = 2048

func newSeenEvents() *seenEvents {
	return &seenEvents{ids: make(map[string]struct{}, seenCap), order: make([]string, 0, seenCap)}
}

// first records id and reports whether this is its first delivery.
func (s *seenEvents) first(id string) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	if _, ok := s.ids[id]; ok {
		return false
	}
	if len(s.order) < seenCap {
		s.order = append(s.order, id)
	} else {
		delete(s.ids, s.order[s.next])
		s.order[s.next] = id
		s.next = (s.next + 1) % seenCap
	}
	s.ids[id] = struct{}{}
	return true
}
