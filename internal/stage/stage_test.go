package stage

import (
	"bufio"
	"context"
	"encoding/json"
	"io"
	"log/slog"
	"math/rand/v2"
	"net"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/ziliding/hermes-roomd/internal/hermes"
	"github.com/ziliding/hermes-roomd/internal/hermes/hermestest"
	"github.com/ziliding/hermes-roomd/internal/media"
	"github.com/ziliding/hermes-roomd/internal/room"
	"github.com/ziliding/hermes-roomd/internal/roster"
	"github.com/ziliding/hermes-roomd/internal/transcript"
	"github.com/ziliding/hermes-roomd/internal/turns"
)

const token = "secret-token"

// stageEnv is a running stage API on a real orchestrator with one desk
// room, "desk", whose one bot, ada, runs on the fake Hermes server.
type stageEnv struct {
	t      *testing.T
	url    string
	cancel context.CancelFunc
	served chan error
}

func newStage(t *testing.T) *stageEnv {
	t.Helper()
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	log := slog.New(slog.NewTextHandler(io.Discard, nil))

	store, err := transcript.Open(ctx, ":memory:")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { store.Close() })
	runs := hermestest.New(t)
	runs.Handle = func(s *hermestest.Server, r hermestest.Run) { s.Finish(r.ID, "completed", "hi from "+r.Profile, true) }

	hub := NewHub(0)
	r := roster.New("@alex:z", "Alex", []roster.Person{{Key: "ada", Display: "Ada", MXID: "@ada:z"}})
	orch := room.New(room.Options{
		Store: store, MaxDeltaLines: 40, Log: log, PollInterval: 2 * time.Millisecond, TypingEvery: time.Hour,
		RoomSpecs: []room.RoomSpec{{
			ID: "desk", Roster: r, MaxBotTurns: 1,
			Decider: turns.NewRules([]string{"ada"}, 1, rand.New(rand.NewPCG(1, 1))),
			Bots: []*room.Bot{{Key: "ada", Poster: &Poster{Hub: hub, Agent: "ada"},
				Backend: hermes.New(runs.BaseURL("ada"), "k", ""), System: "SYS"}},
		}},
	})
	orchDone := make(chan struct{})
	go func() { orch.Run(ctx); close(orchDone) }()
	t.Cleanup(func() { cancel(); <-orchDone })

	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	srv := New(Options{Token: token, User: "@alex:z", Rooms: []string{"desk"}, Handle: orch.Handle, Hub: hub, Log: log})
	e := &stageEnv{t: t, url: "http://" + ln.Addr().String(), cancel: cancel, served: make(chan error, 1)}
	go func() { e.served <- Serve(ctx, ln, srv) }()
	return e
}

func (e *stageEnv) do(method, path, tok, body string) *http.Response {
	e.t.Helper()
	req, err := http.NewRequest(method, e.url+path, strings.NewReader(body))
	if err != nil {
		e.t.Fatal(err)
	}
	if tok != "" {
		req.Header.Set("Authorization", "Bearer "+tok)
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		e.t.Fatal(err)
	}
	return resp
}

type sse struct {
	typ  string
	data map[string]any
}

// stream opens the room's event stream; its events arrive on the channel,
// which closes when the stream ends.
func (e *stageEnv) stream(room string) <-chan sse {
	e.t.Helper()
	resp := e.do("GET", "/stage/rooms/"+room+"/events", token, "")
	if resp.StatusCode != http.StatusOK || resp.Header.Get("Content-Type") != "text/event-stream" {
		e.t.Fatalf("stream: %d %q", resp.StatusCode, resp.Header.Get("Content-Type"))
	}
	e.t.Cleanup(func() { resp.Body.Close() })
	out := make(chan sse, 64)
	go func() {
		defer close(out)
		sc := bufio.NewScanner(resp.Body)
		var typ string
		for sc.Scan() {
			line := sc.Text()
			if t, ok := strings.CutPrefix(line, "event: "); ok {
				typ = t
			} else if d, ok := strings.CutPrefix(line, "data: "); ok {
				var m map[string]any
				if err := json.Unmarshal([]byte(d), &m); err != nil {
					e.t.Errorf("event data %q: %v", d, err)
				}
				out <- sse{typ, m}
			}
		}
	}()
	return out
}

func next(t *testing.T, events <-chan sse) sse {
	t.Helper()
	select {
	case ev, ok := <-events:
		if !ok {
			t.Fatal("stream ended")
		}
		return ev
	case <-time.After(5 * time.Second):
		t.Fatal("no event within 5s")
		return sse{}
	}
}

// A posted message yields its user event, with the id POST returned, then
// the character's reply as a message event; shutdown ends the stream.
func TestPostAndReply(t *testing.T) {
	e := newStage(t)
	events := e.stream("desk")

	resp := e.do("POST", "/stage/rooms/desk/messages", token, `{"text": "hello Ada"}`)
	var posted struct{ ID string }
	if err := json.NewDecoder(resp.Body).Decode(&posted); err != nil || resp.StatusCode != http.StatusAccepted {
		t.Fatalf("post: %d %v", resp.StatusCode, err)
	}
	resp.Body.Close()
	if !strings.HasPrefix(posted.ID, EventIDPrefix) || len(posted.ID) != len(EventIDPrefix)+26 {
		t.Fatalf("id %q: want %s plus 26 base32 characters", posted.ID, EventIDPrefix)
	}

	user := next(t, events)
	if user.typ != "user" || user.data["id"] != posted.ID || user.data["text"] != "hello Ada" || user.data["room"] != "desk" {
		t.Fatalf("first event %+v, want the user event", user)
	}
	var msg sse
	for msg = next(t, events); msg.typ != "message"; msg = next(t, events) {
		if msg.typ != "typing" || msg.data["agent"] != "ada" {
			t.Fatalf("event %+v before the reply", msg)
		}
	}
	d := msg.data
	if d["agent"] != "ada" || d["text"] != "hi from ada" || d["room"] != "desk" ||
		!strings.HasPrefix(d["id"].(string), EventIDPrefix) || d["ts"] == nil {
		t.Fatalf("reply %+v", d)
	}
	if r, ok := d["reply_to"]; !ok || (r != nil && r != posted.ID) {
		t.Fatalf("reply_to %v (present %v), want null or %s", r, ok, posted.ID)
	}

	e.cancel()
	for range events { // drains until shutdown closes the stream
	}
	if err := <-e.served; err != nil {
		t.Fatalf("serve: %v", err)
	}
}

func TestRefusals(t *testing.T) {
	e := newStage(t)
	cases := []struct {
		name, method, path, tok, body string
		want                          int
	}{
		{"no token", "POST", "/stage/rooms/desk/messages", "", `{"text":"hi"}`, 401},
		{"wrong token", "POST", "/stage/rooms/desk/messages", "nope", `{"text":"hi"}`, 401},
		{"wrong token, stream", "GET", "/stage/rooms/desk/events", token + "x", "", 401},
		{"wrong token, unknown room", "GET", "/stage/rooms/nope/events", "nope", "", 401},
		{"not a desk room", "POST", "/stage/rooms/lounge/messages", token, `{"text":"hi"}`, 404},
		{"not a desk room, stream", "GET", "/stage/rooms/!abc:z/events", token, "", 404},
		{"empty text", "POST", "/stage/rooms/desk/messages", token, `{"text":"  "}`, 400},
		{"no text", "POST", "/stage/rooms/desk/messages", token, `{}`, 400},
		{"not JSON", "POST", "/stage/rooms/desk/messages", token, `hi`, 400},
		{"text over 64 KiB", "POST", "/stage/rooms/desk/messages", token, `{"text":"` + strings.Repeat("a", MaxTextBytes+1) + `"}`, 400},
	}
	for _, c := range cases {
		resp := e.do(c.method, c.path, c.tok, c.body)
		body, _ := io.ReadAll(resp.Body)
		resp.Body.Close()
		if resp.StatusCode != c.want {
			t.Errorf("%s: %d, want %d", c.name, resp.StatusCode, c.want)
		}
		if c.want == 401 && len(body) != 0 {
			t.Errorf("%s: 401 body %q, want empty", c.name, body)
		}
	}
	resp := e.do("POST", "/stage/rooms/desk/messages", token, `{"text":"`+strings.Repeat("a", MaxTextBytes)+`"}`)
	resp.Body.Close()
	if resp.StatusCode != http.StatusAccepted {
		t.Errorf("text of exactly 64 KiB: %d, want 202", resp.StatusCode)
	}
}

// A subscriber that falls behind is dropped; the others keep receiving.
func TestHubDropsStuckSubscriber(t *testing.T) {
	h := NewHub(1)
	stuck, live := h.Subscribe("desk"), h.Subscribe("desk")
	h.Publish("desk", "typing", typingEvent{Agent: "ada", On: true, Room: "desk"})
	<-live.ch
	h.Publish("desk", "typing", typingEvent{Agent: "ada", Room: "desk"})
	select {
	case <-stuck.gone:
	default:
		t.Fatal("stuck subscriber not dropped")
	}
	if e := <-live.ch; e.Type != "typing" || string(e.Data) != `{"agent":"ada","on":false,"room":"desk"}` {
		t.Fatalf("live subscriber got %s %s", e.Type, e.Data)
	}
	h.Unsubscribe(stuck) // a no-op after the drop
	h.Publish("other", "typing", typingEvent{})
	if len(live.ch) != 0 {
		t.Fatal("event of another room delivered")
	}
}

func TestPosterRefusesImages(t *testing.T) {
	p := &Poster{Hub: NewHub(0), Agent: "ada"}
	if _, err := p.SendImage(context.Background(), "desk", media.Image{}, ""); err != ErrNoImages {
		t.Fatalf("SendImage: %v", err)
	}
	if _, err := p.Download(context.Background(), "mxc://x/y", "", 1); err != ErrNoImages {
		t.Fatalf("Download: %v", err)
	}
}
