package stage

import (
	"bufio"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"reflect"
	"testing"
	"time"
)

// post sends text to the desk room and returns the id POST answered.
func (e *stageEnv) post(text string) string {
	e.t.Helper()
	body, _ := json.Marshal(map[string]string{"text": text})
	resp := e.do("POST", "/stage/rooms/desk/messages", token, string(body))
	defer resp.Body.Close()
	var posted struct{ ID string }
	if err := json.NewDecoder(resp.Body).Decode(&posted); err != nil || resp.StatusCode != http.StatusAccepted {
		e.t.Fatalf("post %q: %d %v", text, resp.StatusCode, err)
	}
	return posted.ID
}

// ends waits for a stream to end.
func ends(t *testing.T, events <-chan sse) {
	t.Helper()
	deadline := time.After(5 * time.Second)
	for {
		select {
		case _, ok := <-events:
			if !ok {
				return
			}
		case <-deadline:
			t.Fatal("stream still open after 5s")
		}
	}
}

// Two clients on one desk room see the same events in the same order,
// Alex's own message first, with the id POST returned.
func TestTwoSubscribersSeeTheSameEvents(t *testing.T) {
	e := newStage(t)
	a, b := e.stream("desk"), e.stream("desk")
	id := e.post("hello Ada")

	var seen []sse
	for ev := next(t, a); ; ev = next(t, a) {
		seen = append(seen, ev)
		if ev.typ == "message" {
			break
		}
	}
	if seen[0].typ != "user" || seen[0].data["id"] != id {
		t.Fatalf("first event %+v, want the user event with id %s", seen[0], id)
	}
	for i, want := range seen {
		if got := next(t, b); !reflect.DeepEqual(got, want) {
			t.Fatalf("second client, event %d: %+v, want %+v", i, got, want)
		}
	}
}

// stuckWriter is a client that reads the stream's opening comment, then
// stops reading: every later write blocks until release is closed.
type stuckWriter struct {
	header  http.Header
	writes  int
	opened  chan struct{}
	release chan struct{}
}

func (w *stuckWriter) Header() http.Header { return w.header }
func (w *stuckWriter) WriteHeader(int)     {}
func (w *stuckWriter) Flush()              {}
func (w *stuckWriter) Write(p []byte) (int, error) {
	if w.writes++; w.writes == 1 {
		close(w.opened)
	} else {
		<-w.release
	}
	return len(p), nil
}

// A client that stops reading is disconnected once it falls a buffer
// behind; the other client keeps receiving every event in order and roomd
// keeps answering posts and posting replies.
func TestStuckSubscriberIsDropped(t *testing.T) {
	e := newStage(t)
	live := e.stream("desk")

	sw := &stuckWriter{header: http.Header{}, opened: make(chan struct{}), release: make(chan struct{})}
	req := httptest.NewRequestWithContext(t.Context(), "GET", "/stage/rooms/desk/events", nil)
	req.Header.Set("Authorization", "Bearer "+token)
	stuckEnded := make(chan struct{})
	go func() { e.h.ServeHTTP(sw, req); close(stuckEnded) }()
	<-sw.opened
	released := false
	defer func() {
		if !released {
			close(sw.release)
		}
	}()

	// More user events than one subscriber's buffer holds, even if the
	// stuck stream took one before it blocked.
	var ids []string
	for i := range DefaultBuffer + 2 {
		ids = append(ids, e.post("message "+string(rune('a'+i%26))))
	}
	var got []string
	for len(got) < len(ids) {
		if ev := next(t, live); ev.typ == "user" {
			got = append(got, ev.data["id"].(string))
		}
	}
	if !reflect.DeepEqual(got, ids) {
		t.Fatalf("live client's user events %v, want %v", got, ids)
	}
	for {
		if ev := next(t, live); ev.typ == "message" && ev.data["agent"] == "ada" {
			break
		}
	}

	// The stuck client never left: only the drop ends its stream.
	close(sw.release)
	released = true
	select {
	case <-stuckEnded:
	case <-time.After(5 * time.Second):
		t.Fatal("the stuck client's stream is still open")
	}
}

// roomd's shutdown ends every open stream, idle ones included, and Serve
// returns cleanly.
func TestShutdownEndsEveryStream(t *testing.T) {
	e := newStage(t)
	a, b := e.stream("desk"), e.stream("desk")
	e.cancel()
	ends(t, a)
	ends(t, b)
	select {
	case err := <-e.served:
		if err != nil {
			t.Fatalf("serve: %v", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("Serve did not return")
	}
}

// An idle stream carries an SSE comment every heartbeat.
func TestHeartbeat(t *testing.T) {
	srv := httptest.NewServer(New(Options{Token: token, Rooms: []string{"desk"}, Hub: NewHub(0), Heartbeat: time.Millisecond}))
	defer srv.Close()
	req, _ := http.NewRequestWithContext(t.Context(), "GET", srv.URL+"/stage/rooms/desk/events", nil)
	req.Header.Set("Authorization", "Bearer "+token)
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	sc := bufio.NewScanner(resp.Body)
	for beats := 0; beats < 2; {
		if !sc.Scan() {
			t.Fatalf("stream ended: %v", sc.Err())
		}
		if sc.Text() == ": heartbeat" {
			beats++
		}
	}
}

// Events published while nobody is subscribed are dropped, not replayed to
// the next subscriber.
func TestHubDropsEventsWithoutSubscribers(t *testing.T) {
	h := NewHub(0)
	h.Publish("desk", "typing", typingEvent{Agent: "ada", On: true, Room: "desk"})
	s := h.Subscribe("desk")
	defer h.Unsubscribe(s)
	if len(s.ch) != 0 {
		t.Fatalf("new subscriber has %d events, want none", len(s.ch))
	}
}
