package stage

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"math/rand/v2"
	"net"
	"net/http"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/ziliding/hermes-roomd/internal/commands"
	"github.com/ziliding/hermes-roomd/internal/hermes"
	"github.com/ziliding/hermes-roomd/internal/hermes/hermestest"
	"github.com/ziliding/hermes-roomd/internal/media"
	"github.com/ziliding/hermes-roomd/internal/room"
	"github.com/ziliding/hermes-roomd/internal/roster"
	"github.com/ziliding/hermes-roomd/internal/tasks"
	"github.com/ziliding/hermes-roomd/internal/transcript"
	"github.com/ziliding/hermes-roomd/internal/turns"
)

// The parity tests: a desk room behaves like a Matrix room with the same
// settings, as a client sees it on the event stream (user story 3 of
// docs/design/stage-api.md).

// deskOpts are a parity desk room's settings.
type deskOpts struct {
	bots            []string // the cast, in order; the first is the notifier (default: ada)
	maxBotTurns     int
	backgroundAfter time.Duration
	tasks           room.Tasks
	// reply decides run n's output (1-based, over every bot). It runs in
	// the run's own goroutine and may block to make the run slow. Default:
	// "hi from <bot>".
	reply func(bot string, n int) string
}

// desk is a running stage API on a real orchestrator with one desk room,
// "desk", whose bots run on the fake Hermes server. Its stream is open
// before the first message is posted.
type desk struct {
	*stageEnv
	orch   *room.Orchestrator
	runs   *hermestest.Server
	events <-chan sse
}

var people = map[string]roster.Person{
	"ada":  {Key: "ada", Display: "Ada", MXID: "@ada:z"},
	"cleo": {Key: "cleo", Display: "Cleo", MXID: "@cleo:z"},
}

func newDesk(t *testing.T, o deskOpts) *desk {
	t.Helper()
	if len(o.bots) == 0 {
		o.bots = []string{"ada"}
	}
	if o.reply == nil {
		o.reply = func(bot string, _ int) string { return "hi from " + bot }
	}
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	log := slog.New(slog.NewTextHandler(io.Discard, nil))

	store, err := transcript.Open(ctx, ":memory:")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { store.Close() })
	runs := hermestest.New(t)
	var mu sync.Mutex
	n := 0
	runs.Handle = func(s *hermestest.Server, r hermestest.Run) {
		mu.Lock()
		n++
		k := n
		mu.Unlock()
		s.Finish(r.ID, "completed", o.reply(r.Profile, k), true)
	}

	hub := NewHub(0)
	var cast []roster.Person
	var bots []*room.Bot
	for _, k := range o.bots {
		cast = append(cast, people[k])
		bots = append(bots, &room.Bot{Key: k, Poster: &Poster{Hub: hub, Agent: k},
			Backend: hermes.New(runs.BaseURL(k), "k", ""), System: "SYS"})
	}
	orch := room.New(room.Options{
		Store: store, MaxDeltaLines: 40, Log: log, PollInterval: 2 * time.Millisecond, TypingEvery: time.Hour,
		Tasks: o.tasks,
		RoomSpecs: []room.RoomSpec{{
			ID: "desk", Roster: roster.New("@alex:z", "Alex", cast), MaxBotTurns: o.maxBotTurns,
			Decider:         turns.NewRules(o.bots, o.maxBotTurns, rand.New(rand.NewPCG(1, 1))),
			Group:           roster.NewGroupMatcher(roster.DefaultGroupWords),
			BackgroundAfter: o.backgroundAfter, Bots: bots,
		}},
	})
	orchDone := make(chan struct{})
	go func() { orch.Run(ctx); close(orchDone) }()
	t.Cleanup(func() { cancel(); <-orchDone })

	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	agents := map[string]string{}
	for _, p := range cast {
		agents[p.MXID] = p.Key
	}
	srv := New(Options{Token: token, User: "@alex:z", Rooms: []string{"desk"}, Handle: orch.Handle, Hub: hub,
		Store: store, Agents: agents, Log: log})
	e := &stageEnv{t: t, url: "http://" + ln.Addr().String(), cancel: cancel, served: make(chan error, 1)}
	go func() { e.served <- Serve(ctx, ln, srv) }()
	return &desk{stageEnv: e, orch: orch, runs: runs, events: e.stream("desk")}
}

// post posts text as Alex and returns the event id; the next event on the
// stream is its user event, which post consumes.
func (d *desk) post(text string) string {
	d.t.Helper()
	body, _ := json.Marshal(map[string]string{"text": text})
	resp := d.do("POST", "/stage/rooms/desk/messages", token, string(body))
	defer resp.Body.Close()
	var posted struct{ ID string }
	if err := json.NewDecoder(resp.Body).Decode(&posted); err != nil || resp.StatusCode != http.StatusAccepted {
		d.t.Fatalf("post %q: %d %v", text, resp.StatusCode, err)
	}
	if u := d.next(); u.typ != "user" || u.data["id"] != posted.ID {
		d.t.Fatalf("after posting %q: %+v, want its user event", text, u)
	}
	return posted.ID
}

// next is the next event on the stream, typing included. It checks that
// the event carries the room.
func (d *desk) next() sse {
	d.t.Helper()
	ev := next(d.t, d.events)
	if ev.data["room"] != "desk" {
		d.t.Fatalf("%s event %+v does not carry the room", ev.typ, ev.data)
	}
	return ev
}

// nextOf is the next event that is not a typing event; it must be of type typ.
func (d *desk) nextOf(typ string) map[string]any {
	d.t.Helper()
	for {
		ev := d.next()
		if ev.typ == "typing" {
			continue
		}
		if ev.typ != typ {
			d.t.Fatalf("got %s %+v, want a %s event", ev.typ, ev.data, typ)
		}
		return ev.data
	}
}

// message is the next message event; it must be from agent with text.
func (d *desk) message(agent, text string) map[string]any {
	d.t.Helper()
	m := d.nextOf("message")
	if m["agent"] != agent || m["text"] != text {
		d.t.Fatalf("message %+v, want %s: %q", m, agent, text)
	}
	return m
}

// input is run n's input (1-based).
func (d *desk) input(n int) string {
	d.t.Helper()
	rs := d.runs.Runs()
	if len(rs) < n {
		d.t.Fatalf("%d runs, want at least %d", len(rs), n)
	}
	return rs[n-1].Input
}

func TestDeskTypingAroundRun(t *testing.T) {
	d := newDesk(t, deskOpts{})
	d.post("hello Ada")
	want := []string{"typing ada true", "typing ada false", "message ada hi from ada"}
	var got []string
	for range want {
		ev := d.next()
		switch ev.typ {
		case "typing":
			got = append(got, "typing "+ev.data["agent"].(string)+" "+map[bool]string{true: "true", false: "false"}[ev.data["on"].(bool)])
		default:
			got = append(got, ev.typ+" "+ev.data["agent"].(string)+" "+ev.data["text"].(string))
		}
	}
	if !slices.Equal(got, want) {
		t.Fatalf("events %q, want %q", got, want)
	}
}

func TestDeskLongReplyIsSplit(t *testing.T) {
	long := strings.TrimSpace(strings.Repeat("word ", 2*media.MaxText/5+100)) // over two events' worth
	d := newDesk(t, deskOpts{reply: func(string, int) string { return long }})
	d.post("Ada, tell me everything")
	var parts []string
	for strings.Join(strings.Fields(strings.Join(parts, " ")), " ") != long {
		m := d.nextOf("message")
		text := m["text"].(string)
		if m["agent"] != "ada" || len(text) > media.MaxText || len(parts) == 10 {
			t.Fatalf("part %d: agent %v, %d bytes", len(parts), m["agent"], len(text))
		}
		parts = append(parts, text)
	}
	if len(parts) < 3 {
		t.Fatalf("%d message events, want at least 3", len(parts))
	}
}

// A run past background_after: the notifier's hand-off notice, then the
// result as a reply to the message that asked.
func TestDeskBackgroundHandoff(t *testing.T) {
	release := make(chan struct{})
	d := newDesk(t, deskOpts{backgroundAfter: 30 * time.Millisecond, reply: func(string, int) string {
		<-release
		return "done: the report"
	}})
	ask := d.post("Ada, write the report")
	n := d.nextOf("notice")
	if n["agent"] != "ada" || n["text"] != "Ada is working on it…" ||
		!strings.HasPrefix(n["id"].(string), EventIDPrefix) || n["ts"] == nil {
		t.Fatalf("notice %+v, want the hand-off", n)
	}
	close(release)
	if m := d.message("ada", "done: the report"); m["reply_to"] != ask {
		t.Fatalf("reply_to %v, want %s", m["reply_to"], ask)
	}
}

// A message steered into a busy bot's run gets the bot's ✓.
func TestDeskSteerAck(t *testing.T) {
	release := make(chan struct{})
	d := newDesk(t, deskOpts{backgroundAfter: 30 * time.Millisecond, reply: func(string, int) string {
		<-release
		return "blue it is"
	}})
	ask := d.post("Ada, paint the wall")
	d.nextOf("notice")
	steer := d.post("Ada, make it blue")
	r := d.nextOf("reaction")
	if r["agent"] != "ada" || r["target"] != steer || r["key"] != room.SteerAck {
		t.Fatalf("reaction %+v, want ada's %s on %s", r, room.SteerAck, steer)
	}
	if s := d.runs.Runs()[0].Steers; len(s) != 1 || !strings.Contains(s[0], "make it blue") {
		t.Fatalf("steers %q", s)
	}
	close(release)
	if m := d.message("ada", "blue it is"); m["reply_to"] != ask {
		t.Fatalf("reply_to %v, want %s", m["reply_to"], ask)
	}
}

// deskTasks holds ended tasks in memory, as the tasks manager would.
type deskTasks struct {
	mu        sync.Mutex
	ended     []transcript.Task
	delivered []string
}

func (f *deskTasks) Notices(_ context.Context, roomID, bot string) (string, []transcript.Task) {
	f.mu.Lock()
	defer f.mu.Unlock()
	var blocks []string
	var out []transcript.Task
	for _, t := range f.ended {
		if t.RoomID == roomID && t.Bot == bot && !slices.Contains(f.delivered, t.ID) {
			blocks, out = append(blocks, tasks.Notice(t, 100)), append(out, t)
		}
	}
	return strings.Join(blocks, "\n\n"), out
}

func (f *deskTasks) Delivered(_ context.Context, ids []string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.delivered = append(f.delivered, ids...)
}

func (f *deskTasks) Running(context.Context, string) []transcript.Task { return nil }

// An ended delegated task reaches the room: the bot reports it, as a reply
// to the message that asked for it.
func TestDeskTaskNotice(t *testing.T) {
	ft := &deskTasks{}
	d := newDesk(t, deskOpts{tasks: ft, reply: func(_ string, n int) string {
		if n == 1 {
			return "on it"
		}
		return "the server is back up"
	}})
	ask := d.post("Ada, check the server")
	d.message("ada", "on it")

	task := transcript.Task{ID: "t_1", RoomID: "desk", Bot: "ada", Status: transcript.TaskCompleted, ReplyTo: ask,
		Request: "check the server", RequestFrom: "Alex", Agent: "general", SessionID: "s_1",
		Task: "check the server", Result: "it is up"}
	ft.mu.Lock()
	ft.ended = append(ft.ended, task)
	ft.mu.Unlock()
	d.orch.TaskEnded(task)

	if m := d.message("ada", "the server is back up"); m["reply_to"] != ask {
		t.Fatalf("reply_to %v, want %s", m["reply_to"], ask)
	}
	if in := d.input(2); !strings.Contains(in, `<task-notice id="t_1"`) || !strings.Contains(in, "<result>it is up</result>") {
		t.Fatalf("the report's run lacks the task notice:\n%s", in)
	}
}

// !explain, !continue and !reset work when posted as text.
func TestDeskCommands(t *testing.T) {
	d := newDesk(t, deskOpts{bots: []string{"ada", "cleo"}, reply: func(bot string, n int) string {
		return fmt.Sprintf("%s %d", bot, n)
	}})
	d.post("Ada, hi")
	d.message("ada", "ada 1")

	d.post("!explain")
	d.message("ada", "ada 2")
	if in := d.input(2); !strings.Contains(in, commands.ExplainInstruction("Alex")) {
		t.Fatalf("!explain run lacks the instruction:\n%s", in)
	}

	d.post("!continue 1")
	d.message("cleo", "cleo 3")

	d.post("!reset")
	if n := d.nextOf("notice"); n["agent"] != "ada" || n["text"] != commands.ResetNotice {
		t.Fatalf("notice %+v, want the reset notice", n)
	}
	d.post("Ada, are you new?")
	d.message("ada", "ada 4")
	if rs := d.runs.Runs(); rs[3].SessionID == rs[0].SessionID {
		t.Fatalf("after !reset ada kept session %s", rs[0].SessionID)
	}
}

// The bots stop at max_bot_turns: the notifier offers ⏩ on the last bot
// message.
func TestDeskContinueOffer(t *testing.T) {
	d := newDesk(t, deskOpts{bots: []string{"ada", "cleo"}, maxBotTurns: 1, reply: func(bot string, _ int) string {
		return "reply " + bot
	}})
	d.post("Cleo, hi") // cleo owes the reply; ada continues once and hits the cap
	d.message("cleo", "reply cleo")
	last := d.message("ada", "reply ada")
	r := d.nextOf("reaction")
	if r["agent"] != "ada" || r["target"] != last["id"] || r["key"] != room.ContinueButton {
		t.Fatalf("reaction %+v, want ada's %s on %v", r, room.ContinueButton, last["id"])
	}
}

// A two-bot desk room takes turns as the rules decide: named bots answer in
// the order named; a message to everyone is answered by both.
func TestDeskTurnTaking(t *testing.T) {
	d := newDesk(t, deskOpts{bots: []string{"ada", "cleo"}})
	d.post("Cleo and Ada, what do you think?")
	d.message("cleo", "hi from cleo")
	d.message("ada", "hi from ada")

	d.post("hi everyone")
	var got []string
	for range 2 {
		got = append(got, d.nextOf("message")["agent"].(string))
	}
	slices.Sort(got)
	if !slices.Equal(got, []string{"ada", "cleo"}) {
		t.Fatalf("speakers %v, want both", got)
	}
}

// A reply with an image: the poster refuses it, and the orchestrator posts
// its usual note in its place.
func TestDeskImageReplyBecomesNote(t *testing.T) {
	img := "![image](data:image/png;base64," + base64.StdEncoding.EncodeToString([]byte(strings.Repeat("x", 1024))) + ")"
	d := newDesk(t, deskOpts{reply: func(string, int) string { return "Here it is:\n\n" + img + "\n\nLike it?" }})
	d.post("Ada, draw a cat")
	d.message("ada", "Here it is:")
	d.message("ada", media.Unsent)
	d.message("ada", "Like it?")
}
