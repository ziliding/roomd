package main

import (
	"context"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/ziliding/hermes-roomd/internal/agent"
	"github.com/ziliding/hermes-roomd/internal/config"
	"github.com/ziliding/hermes-roomd/internal/hermes"
	"github.com/ziliding/hermes-roomd/internal/media"
	"github.com/ziliding/hermes-roomd/internal/memory"
	"github.com/ziliding/hermes-roomd/internal/native"
	"github.com/ziliding/hermes-roomd/internal/room"
	"github.com/ziliding/hermes-roomd/internal/router"
	"github.com/ziliding/hermes-roomd/internal/stage"
	"github.com/ziliding/hermes-roomd/internal/transcript"
	"github.com/ziliding/hermes-roomd/internal/turns"
)

type nopPoster struct{}

func (nopPoster) Send(context.Context, string, string) (string, error)       { return "$x", nil }
func (nopPoster) SendNotice(context.Context, string, string) (string, error) { return "$n", nil }
func (nopPoster) SendReply(context.Context, string, string, string) (string, error) {
	return "$r", nil
}
func (nopPoster) SendImage(context.Context, string, media.Image, string) (string, error) {
	return "$i", nil
}
func (nopPoster) React(context.Context, string, string, string) error       { return nil }
func (nopPoster) Typing(context.Context, string, bool, time.Duration) error { return nil }

const cfgYAML = `
homeserver: http://127.0.0.1:8008
user: "@alex:z"
bots:
  ada:   { display: Ada,   mxid: "@ada:z",   access_token_env: T, hermes: { base_url: "http://h/p/ada",   key_env: T } }
  cleo:    { display: Cleo,    mxid: "@cleo:z",    access_token_env: T, hermes: { base_url: "http://h/p/cleo",    key_env: T } }
  bram: { display: Bram, mxid: "@bram:z", access_token_env: T, hermes: { base_url: "http://h/p/bram", key_env: T } }
rooms:
  - id: "!a:z"
    bots: [ada, cleo]
    notifier: cleo
    max_bot_turns: 3
    memory: { bank_id: roomd-a }
  - id: "!b:z"
    bots: [bram, ada]
    memory: { bank_id: roomd-b }
memory:
  enabled: true
  api_url: http://placeholder
  retain: { mode: transcript, min_messages: 2 }
`

// A room with router: false gets the turn rules; the others get the router.
func TestBuildRoomsRouterPerRoom(t *testing.T) {
	y := `
homeserver: http://127.0.0.1:8008
user: "@alex:z"
bots:
  ada:  { display: Ada,  mxid: "@ada:z",  access_token_env: T, hermes: { base_url: "http://h/p/ada",  key_env: T } }
  cleo: { display: Cleo, mxid: "@cleo:z", access_token_env: T, hermes: { base_url: "http://h/p/cleo", key_env: T } }
rooms:
  - "!group:z"
  - {id: "!dm:z", bots: [ada], router: false}
router: {enabled: true, base_url: "http://r/v1", model: m, key_env: T}
`
	cfg, err := config.Parse([]byte(y), func(string) (string, bool) { return "tok", true })
	if err != nil {
		t.Fatal(err)
	}
	for _, r := range cfg.Rooms {
		r.Rules = "rules for {{name}}"
	}
	store, err := transcript.Open(context.Background(), ":memory:")
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	posters, runners := map[string]room.Poster{}, map[string]agent.Backend{}
	for _, k := range cfg.SeatedNames() {
		posters[k], runners[k] = nopPoster{}, hermes.New("http://h/p/"+k, "k", "")
	}
	specs, _ := buildRooms(cfg, store, posters, nil, runners, nil, 1, slog.New(slog.NewTextHandler(io.Discard, nil)))
	if _, ok := specs[0].Decider.(*router.Router); !ok {
		t.Fatalf("group room decider %T, want the router", specs[0].Decider)
	}
	if _, ok := specs[1].Decider.(*turns.Rules); !ok {
		t.Fatalf("dm room decider %T, want the turn rules", specs[1].Decider)
	}
}

// A bot posts through its Matrix poster in a Matrix room and through its
// stage poster in a desk room.
func TestBuildRoomsDeskRoomPosters(t *testing.T) {
	y := `
homeserver: http://127.0.0.1:8008
user: "@alex:z"
bots:
  ada:  { display: Ada,  mxid: "@ada:z",  access_token_env: T, hermes: { base_url: "http://h/p/ada",  key_env: T } }
rooms:
  - "!group:z"
  - { id: desk, transport: stage }
stage: { listen: "127.0.0.1:8650", token_env: T }
`
	cfg, err := config.Parse([]byte(y), func(string) (string, bool) { return "tok", true })
	if err != nil {
		t.Fatal(err)
	}
	for _, r := range cfg.Rooms {
		r.Rules = "rules for {{name}}"
	}
	store, err := transcript.Open(context.Background(), ":memory:")
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	matrixPoster, deskPoster := nopPoster{}, &stage.Poster{Hub: stage.NewHub(0), Agent: "ada"}
	specs, _ := buildRooms(cfg, store, map[string]room.Poster{"ada": matrixPoster}, map[string]room.Poster{"ada": deskPoster},
		map[string]agent.Backend{"ada": hermes.New("http://h/p/ada", "k", "")}, nil, 1, slog.New(slog.NewTextHandler(io.Discard, nil)))
	if specs[0].Bots[0].Poster != room.Poster(matrixPoster) || specs[1].Bots[0].Poster != room.Poster(deskPoster) {
		t.Fatalf("posters %T / %T", specs[0].Bots[0].Poster, specs[1].Bots[0].Poster)
	}
}

// Each room gets its own cast, rules, notifier and bank: recall in
// room A only queries roomd-a, and room B's conversation is written to roomd-b.
func TestBuildRoomsPerRoomCastAndBank(t *testing.T) {
	var mu sync.Mutex
	var paths []string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		paths = append(paths, r.Method+" "+r.URL.Path)
		mu.Unlock()
		switch {
		case strings.HasSuffix(r.URL.Path, "/recall"):
			io.WriteString(w, `{"results":[{"id":"m1","text":"Alex likes tea.","scores":{"final":0.9,"reranker":0.9}}]}`)
		case r.URL.Path == "/v1/default/banks":
			io.WriteString(w, `{"banks":[]}`)
		case r.Method == "PUT":
			io.WriteString(w, `{}`)
		default:
			io.WriteString(w, `{"success":true,"bank_id":"x","items_count":1,"async":false}`)
		}
	}))
	defer srv.Close()

	cfg, err := config.Parse([]byte(cfgYAML), func(string) (string, bool) { return "tok", true })
	if err != nil {
		t.Fatal(err)
	}
	cfg.Memory.APIURL = srv.URL
	cfg.Rooms[0].Rules, cfg.Rooms[1].Rules = "A rules for {{name}} with {{others}}", "B rules for {{name}} with {{others}}"
	store, err := transcript.Open(context.Background(), ":memory:")
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	posters, runners := map[string]room.Poster{}, map[string]agent.Backend{}
	for _, k := range cfg.SeatedNames() {
		posters[k], runners[k] = nopPoster{}, hermes.New("http://h/p/"+k, "k", "")
	}
	specs, retainers := buildRooms(cfg, store, posters, nil, runners, nil, 1, slog.New(slog.NewTextHandler(io.Discard, nil)))

	if len(specs) != 2 || len(retainers) != 2 {
		t.Fatalf("specs %d retainers %d", len(specs), len(retainers))
	}
	a, b := specs[0], specs[1]
	var aBots, bBots []string
	for _, x := range a.Bots {
		aBots = append(aBots, x.Key)
	}
	for _, x := range b.Bots {
		bBots = append(bBots, x.Key)
	}
	if !reflect.DeepEqual(aBots, []string{"ada", "cleo"}) || !reflect.DeepEqual(bBots, []string{"ada", "bram"}) {
		t.Fatalf("casts %v / %v", aBots, bBots)
	}
	if a.BackgroundAfter != config.DefaultBackgroundAfter || b.BackgroundAfter != config.DefaultBackgroundAfter {
		t.Fatalf("background_after %v / %v", a.BackgroundAfter, b.BackgroundAfter)
	}
	if a.Notifier != "cleo" || b.Notifier != "ada" {
		t.Fatalf("notifiers %q / %q", a.Notifier, b.Notifier)
	}
	if got := a.Bots[0].System; got != "A rules for Ada with - Cleo" {
		t.Fatalf("room A system for ada %q (room rules, room cast only)", got)
	}
	if got := b.Bots[0].System; got != "B rules for Ada with - Bram" {
		t.Fatalf("room B system for ada %q", got)
	}

	ctx := context.Background()
	old := time.Now().Add(-2 * time.Hour).UnixMilli()
	retainersRunOnce(ctx, retainers) // first pass on empty rooms: cursors start at 0
	for i, body := range []string{"I like tea", "noted"} {
		sender := []string{"@alex:z", "@bram:z"}[i]
		if _, err := store.Append(ctx, transcript.Entry{RoomID: "!b:z", EventID: "$b" + body, Sender: sender, Body: body, TS: old}); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := store.Append(ctx, transcript.Entry{RoomID: "!a:z", EventID: "$a1", Sender: "@alex:z", Body: "tea?", TS: time.Now().UnixMilli()}); err != nil {
		t.Fatal(err)
	}
	if block, _ := a.Memory.Block(ctx, "!a:z", "sid"); !strings.Contains(block, "Alex likes tea.") {
		t.Fatalf("room A block %q", block)
	}
	retainersRunOnce(ctx, retainers)

	got := strings.Join(paths, "\n")
	for _, want := range []string{
		"POST /v1/default/banks/roomd-a/memories/recall",
		"PUT /v1/default/banks/roomd-b",
		"POST /v1/default/banks/roomd-b/memories",
	} {
		if !strings.Contains(got, want) {
			t.Errorf("missing request %q in:\n%s", want, got)
		}
	}
	for _, bad := range []string{"roomd-group", "roomd-b/memories/recall", "PUT /v1/default/banks/roomd-a"} {
		if strings.Contains(got, bad) {
			t.Errorf("unexpected request with %q in:\n%s", bad, got)
		}
	}
}

func retainersRunOnce(ctx context.Context, rs []*memory.Retainer) {
	for _, r := range rs {
		r.RunOnce(ctx)
	}
}

func (nopPoster) Download(context.Context, string, string, int64) ([]byte, error) { return nil, nil }

// newTasks gives a headless native agent a native runner with its
// workspace tools, beside a headless Hermes agent.
func TestNewTasksBuildsHeadlessNativeAgents(t *testing.T) {
	const y = `
homeserver: http://127.0.0.1:8008
user: "@alex:z"
rooms: ["!a:z"]
providers:
  main: {base_url: "http://m/v1", key_env: T}
agents:
  eve:
    display: Eve
    seat: {mxid: "@eve:z", access_token_env: T}
    backend: native
    native: {provider: main, model: m, prompt_file: p.md}
    tools: [delegate, get_delegate_result, cancel_delegate]
    delegates_to: [general, homelab]
  general:
    description: General helper.
    backend: native
    native: {provider: main, model: m, prompt_file: p.md}
    instructions_file: w.md
    tools: [read, bash]
    exec: [env]
    workdir: /tmp
  homelab:
    description: Homelab.
    hermes: {base_url: "http://h/p/worker", key_env: T}
    instructions_file: w.md
`
	cfg, err := config.Parse([]byte(y), func(string) (string, bool) { return "tok", true })
	if err != nil {
		t.Fatal(err)
	}
	mgr, err := newTasks(cfg, testModels(), nil, slog.New(slog.DiscardHandler))
	if err != nil {
		t.Fatal(err)
	}
	gen, _ := mgr.Worker("general")
	r, ok := gen.Runner.(*native.Runner)
	if !ok {
		t.Fatalf("general runs on %T, want *native.Runner", gen.Runner)
	}
	var names []string
	for _, tool := range r.Tools() {
		names = append(names, tool.Function.Name)
	}
	if !reflect.DeepEqual(names, []string{"read", "bash"}) || !strings.Contains(r.System(gen.Instructions), "NEEDS_INPUT: <one concrete question>") {
		t.Fatalf("tools %v, system %q", names, r.System(gen.Instructions))
	}
	if hl, _ := mgr.Worker("homelab"); reflect.TypeOf(hl.Runner) != reflect.TypeOf(&hermes.Client{}) {
		t.Fatalf("homelab runs on %T", hl.Runner)
	}

	cfg.Agents["general"].Exec = []string{"roomd-no-such-program"}
	if _, err := newTasks(cfg, testModels(), nil, slog.New(slog.DiscardHandler)); err == nil || !strings.Contains(err.Error(), "agents.general") {
		t.Fatalf("a missing exec program: %v", err)
	}
}

func testModels() *models {
	return &models{auths: map[string]*native.ChatGPTAuth{}, log: slog.New(slog.DiscardHandler)}
}

// Agents on one auth: chatgpt provider share one ChatGPTAuth; a missing
// token file fails startup with the provider named; api: chat gives the
// chat client.
func TestModelsShareChatGPTAuth(t *testing.T) {
	path := filepath.Join(t.TempDir(), "auth.json")
	if err := os.WriteFile(path, []byte(`{"tokens":{"access_token":"a","refresh_token":"r"}}`), 0o600); err != nil {
		t.Fatal(err)
	}
	p := &config.Provider{Name: "chatgpt", API: config.APIResponses, Auth: config.AuthChatGPT, TokenFile: path, BaseURL: config.DefaultChatGPTBaseURL}
	mods := testModels()
	a, err := mods.model(p, "big", nil, 0)
	if err != nil {
		t.Fatal(err)
	}
	b, err := mods.model(p, "small", nil, 0)
	if err != nil {
		t.Fatal(err)
	}
	ra, rb := a.(*native.ResponsesClient), b.(*native.ResponsesClient)
	if ra.Auth == nil || ra.Auth != rb.Auth || ra.BaseURL != config.DefaultChatGPTBaseURL || rb.Model != "small" {
		t.Fatalf("clients %+v %+v", ra, rb)
	}
	missing := &config.Provider{Name: "other", API: config.APIResponses, Auth: config.AuthChatGPT, TokenFile: path + ".missing"}
	if _, err := mods.model(missing, "big", nil, 0); err == nil || !strings.Contains(err.Error(), "providers.other") {
		t.Fatalf("missing token file: err = %v", err)
	}
	if c, err := mods.model(&config.Provider{Name: "main", API: config.APIChat, BaseURL: "http://x/v1"}, "m", nil, 0); err != nil {
		t.Fatal(err)
	} else if _, ok := c.(*native.Client); !ok {
		t.Fatalf("chat provider gave %T", c)
	}
}

// A seated native agent that others delegate to gets a task runner apart
// from its room runner: the task runner has the seated task block, no
// delegate, and get_delegate_result and cancel_delegate only beside ask.
func TestNewTasksBuildsSeatedTaskRunner(t *testing.T) {
	const y = `
homeserver: http://127.0.0.1:8008
user: "@alex:z"
rooms: ["!a:z"]
providers:
  main: {base_url: "http://m/v1", key_env: T}
agents:
  eve:
    display: Eve
    seat: {mxid: "@eve:z", access_token_env: T}
    backend: native
    native: {provider: main, model: m, prompt_file: p.md}
    tools: [delegate, get_delegate_result, cancel_delegate]
    delegates_to: [ada]
  ada:
    display: Ada
    description: Ada knows the garden.
    seat: {mxid: "@ada:z", access_token_env: T}
    backend: native
    native: {provider: main, model: m, prompt_file: p.md}
    instructions_file: task.md
    tools: [delegate, get_delegate_result, cancel_delegate, ask, read]
    exec: [env]
    delegates_to: [general]
  general:
    description: General helper.
    hermes: {base_url: "http://h/p/worker", key_env: T}
    instructions_file: w.md
`
	cfg, err := config.Parse([]byte(y), func(string) (string, bool) { return "tok", true })
	if err != nil {
		t.Fatal(err)
	}
	cfg.Agents["ada"].Instructions = "Garden tasks."
	toolNames := func(r *native.Runner) []string {
		var names []string
		for _, tool := range r.Tools() {
			names = append(names, tool.Function.Name)
		}
		return names
	}
	mgr, err := newTasks(cfg, testModels(), nil, slog.New(slog.DiscardHandler))
	if err != nil {
		t.Fatal(err)
	}
	if _, ok := mgr.Worker("eve"); ok {
		t.Fatal("eve, whom nobody delegates to, runs tasks")
	}
	w, ok := mgr.Worker("ada")
	if !ok || w.Display != "Ada" || w.Timeout != config.DefaultAgentTimeout {
		t.Fatalf("ada worker %+v, %v", w, ok)
	}
	task := w.Runner.(*native.Runner)
	if got := toolNames(task); !reflect.DeepEqual(got, []string{"ask", "get_delegate_result", "cancel_delegate", "read"}) {
		t.Fatalf("task runner tools %v", got)
	}
	sys := task.System(w.Instructions)
	if !strings.Contains(sys, "Garden tasks.") || !strings.Contains(sys, "NEEDS_INPUT:") || !strings.Contains(sys, "apart from your chat rooms") ||
		strings.Contains(sys, "<task-notice>") {
		t.Fatalf("task system %q", sys)
	}
	room, err := newRunner(cfg, testModels(), cfg.Agents["ada"], nil, mgr, slog.New(slog.DiscardHandler))
	if err != nil {
		t.Fatal(err)
	}
	if got := toolNames(room.(*native.Runner)); !reflect.DeepEqual(got, []string{"delegate", "ask", "get_delegate_result", "cancel_delegate", "read"}) {
		t.Fatalf("room runner tools %v", got)
	}

	// Without ask, the task runner keeps only the workspace tools.
	cfg.Agents["ada"].Tools = []string{"delegate", "get_delegate_result", "cancel_delegate", "read"}
	if mgr, err = newTasks(cfg, testModels(), nil, slog.New(slog.DiscardHandler)); err != nil {
		t.Fatal(err)
	}
	w, _ = mgr.Worker("ada")
	if got := toolNames(w.Runner.(*native.Runner)); !reflect.DeepEqual(got, []string{"read"}) {
		t.Fatalf("task runner tools without ask %v", got)
	}
}
