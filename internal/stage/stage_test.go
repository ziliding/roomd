package stage

import (
	"bufio"
	"bytes"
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
	"github.com/ziliding/hermes-roomd/internal/stage/chat"
	"github.com/ziliding/hermes-roomd/internal/transcript"
	"github.com/ziliding/hermes-roomd/internal/turns"
)

const token = "secret-token"

// stageEnv is a running stage API on a real orchestrator with one desk
// room, "desk", whose one bot, ada, runs on the fake Hermes server.
type stageEnv struct {
	t      *testing.T
	url    string
	h      http.Handler // the stage API itself, for a client the test drives in process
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
	srv := New(Options{Token: token, User: "@alex:z", Rooms: []string{"desk"}, Handle: orch.Handle, Hub: hub,
		Store: store, Agents: map[string]string{"@ada:z": "ada"}, Log: log})
	e := &stageEnv{t: t, url: "http://" + ln.Addr().String(), h: srv, cancel: cancel, served: make(chan error, 1)}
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
		{"no token, history", "GET", "/stage/rooms/desk/messages", "", "", 401},
		{"not a desk room, history", "GET", "/stage/rooms/lounge/messages", token, "", 404},
		{"limit not a number", "GET", "/stage/rooms/desk/messages?limit=ten", token, "", 400},
		{"limit zero", "GET", "/stage/rooms/desk/messages?limit=0", token, "", 400},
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

func (e *stageEnv) history(query string) []historyEntry {
	e.t.Helper()
	resp := e.do("GET", "/stage/rooms/desk/messages"+query, token, "")
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		e.t.Fatalf("history: %d", resp.StatusCode)
	}
	var out []historyEntry
	if err := json.NewDecoder(resp.Body).Decode(&out); err != nil {
		e.t.Fatal(err)
	}
	return out
}

// postAndAwaitReply posts text with no stream open and waits until the
// history holds it and ada's reply, the latest two entries.
func (e *stageEnv) postAndAwaitReply(text string) (asked, reply historyEntry) {
	e.t.Helper()
	id := e.post(text)
	for deadline := time.Now().Add(5 * time.Second); time.Now().Before(deadline); time.Sleep(5 * time.Millisecond) {
		if h := e.history("?limit=2"); len(h) == 2 && h[0].ID == id {
			return h[0], h[1]
		}
	}
	e.t.Fatalf("no reply to %q in the history within 5s", text)
	return
}

// A message posted and answered while no client was subscribed is in the
// history, oldest first, its senders named as events name them; limit
// keeps the latest entries.
func TestHistory(t *testing.T) {
	e := newStage(t)
	if h := e.history(""); len(h) != 0 {
		t.Fatalf("history of an empty room: %+v", h)
	}
	asked, reply := e.postAndAwaitReply("first")
	if !strings.HasPrefix(asked.ID, EventIDPrefix) || asked.Sender != "user" || asked.Text != "first" || asked.TS == 0 {
		t.Fatalf("user entry %+v", asked)
	}
	if !strings.HasPrefix(reply.ID, EventIDPrefix) || reply.Sender != "ada" || reply.Text != "hi from ada" || reply.TS < asked.TS {
		t.Fatalf("reply entry %+v", reply)
	}
	e.postAndAwaitReply("second")
	all := e.history("")
	var texts []string
	for _, h := range all {
		texts = append(texts, h.Sender+": "+h.Text)
	}
	if got := strings.Join(texts, " | "); got != "user: first | ada: hi from ada | user: second | ada: hi from ada" {
		t.Fatalf("history %q", got)
	}
	if h := e.history("?limit=1"); len(h) != 1 || h[0] != all[3] {
		t.Fatalf("limit=1: %+v, want the latest entry %+v", h, all[3])
	}
	if h := e.history("?limit=1000"); len(h) != 4 {
		t.Fatalf("limit=1000: %d entries, want all 4", len(h))
	}
}

// roomd chat prints the history, then sends a line from its input and
// prints the user event and the reply, and exits once the room is quiet.
func TestChat(t *testing.T) {
	e := newStage(t)
	e.postAndAwaitReply("earlier")

	var out bytes.Buffer
	c := chat.Client{URL: e.url, Token: token, Room: "desk", Quiet: 300 * time.Millisecond}
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	if err := c.Run(ctx, strings.NewReader("hello Ada\n\n"), &out); err != nil {
		t.Fatalf("run: %v\n%s", err, out.String())
	}
	if ctx.Err() != nil {
		t.Fatalf("chat did not exit once the room was quiet:\n%s", out.String())
	}
	want := "[you] earlier\n[Ada] hi from ada\n[you] hello Ada\n-- Ada is typing…\n[Ada] hi from ada\n"
	if out.String() != want {
		t.Fatalf("output:\n%s\nwant:\n%s", out.String(), want)
	}
}

// runChat runs roomd chat on the desk room with input and returns what it
// printed. It fails the test unless the client exits on its own.
func runChat(t *testing.T, url, input string) string {
	t.Helper()
	var out bytes.Buffer
	c := chat.Client{URL: url, Token: token, Room: "desk", Quiet: 200 * time.Millisecond, Wait: 10 * time.Second}
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	if err := c.Run(ctx, strings.NewReader(input), &out); err != nil {
		t.Fatalf("run: %v\n%s", err, out.String())
	}
	if ctx.Err() != nil {
		t.Fatalf("chat did not exit:\n%s", out.String())
	}
	return out.String()
}

// roomd chat waits for a reply whose run starts later than Client.Quiet
// after the message: here Hermes answers the first start with 429 and
// Retry-After: 1, so for a second the room is quiet and no one is typing.
func TestChatWaitsForALateRun(t *testing.T) {
	d := newDesk(t, deskOpts{})
	d.runs.StartStatus = func(n int) int {
		if n == 1 {
			return http.StatusTooManyRequests
		}
		return 0
	}
	got := runChat(t, d.url, "hello Ada\n")
	if want := "[you] hello Ada\n-- Ada is typing…\n[Ada] hi from ada\n"; got != want {
		t.Fatalf("output:\n%s\nwant:\n%s", got, want)
	}
}

// roomd chat waits through a background hand-off: the run stays typing
// after the notice, so the client stays until the result arrives.
func TestChatWaitsForABackgroundResult(t *testing.T) {
	d := newDesk(t, deskOpts{backgroundAfter: 30 * time.Millisecond, reply: func(string, int) string {
		time.Sleep(time.Second)
		return "done: the report"
	}})
	got := runChat(t, d.url, "Ada, write the report\n")
	want := "[you] Ada, write the report\n-- Ada is typing…\n-- Ada: Ada is working on it…\n[Ada] done: the report\n"
	if got != want {
		t.Fatalf("output:\n%s\nwant:\n%s", got, want)
	}
}

// roomd chat takes the stage URL and token only from the environment, and
// reports a refused token or a room that is not a desk room.
func TestChatMain(t *testing.T) {
	e := newStage(t)
	env := func(vars map[string]string) func(string) string { return func(k string) string { return vars[k] } }
	good := map[string]string{chat.URLEnv: e.url, chat.TokenEnv: token}
	cases := []struct {
		name string
		args []string
		env  map[string]string
		code int
		msg  string
	}{
		{"no room", nil, good, 2, "usage"},
		{"token as an argument", []string{"--room", "desk", "--token", token}, good, 2, "not defined"},
		{"no env", []string{"--room", "desk"}, nil, 2, chat.URLEnv + " and " + chat.TokenEnv},
		{"wrong token", []string{"--room", "desk"}, map[string]string{chat.URLEnv: e.url, chat.TokenEnv: "nope"}, 1, "refused the token"},
		{"not a desk room", []string{"--room", "lounge"}, good, 1, "not a desk room"},
	}
	for _, c := range cases {
		var out, errOut bytes.Buffer
		code := chat.Main(context.Background(), c.args, env(c.env), strings.NewReader(""), &out, &errOut)
		if code != c.code || !strings.Contains(errOut.String(), c.msg) {
			t.Errorf("%s: exit %d, stderr %q; want %d and %q", c.name, code, errOut.String(), c.code, c.msg)
		}
	}
}
