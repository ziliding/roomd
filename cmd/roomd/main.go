// Command roomd orchestrates multi-bot Matrix group rooms backed by Hermes
// Agent profiles. See README.md.
package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"log/slog"
	"math/rand/v2"
	"net"
	"os"
	"os/signal"
	"slices"
	"strings"
	"sync"
	"syscall"
	"time"
	_ "time/tzdata" // check_in.timezone works even where the host has no zoneinfo

	"github.com/ziliding/hermes-roomd/internal/agent"
	"github.com/ziliding/hermes-roomd/internal/config"
	"github.com/ziliding/hermes-roomd/internal/hermes"
	"github.com/ziliding/hermes-roomd/internal/hindsight"
	"github.com/ziliding/hermes-roomd/internal/matrixio"
	"github.com/ziliding/hermes-roomd/internal/media"
	"github.com/ziliding/hermes-roomd/internal/memory"
	"github.com/ziliding/hermes-roomd/internal/native"
	"github.com/ziliding/hermes-roomd/internal/room"
	"github.com/ziliding/hermes-roomd/internal/roster"
	"github.com/ziliding/hermes-roomd/internal/router"
	"github.com/ziliding/hermes-roomd/internal/stage"
	"github.com/ziliding/hermes-roomd/internal/stage/chat"
	"github.com/ziliding/hermes-roomd/internal/tasks"
	"github.com/ziliding/hermes-roomd/internal/tools"
	"github.com/ziliding/hermes-roomd/internal/tracing"
	"github.com/ziliding/hermes-roomd/internal/transcript"
	"github.com/ziliding/hermes-roomd/internal/turns"
)

func main() {
	if len(os.Args) > 1 && os.Args[1] == "chat" {
		ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
		code := chat.Main(ctx, os.Args[2:], os.Getenv, os.Stdin, os.Stdout, os.Stderr)
		stop()
		os.Exit(code)
	}
	cfgPath := flag.String("config", "roomd.yaml", "path to the YAML config")
	debug := flag.Bool("debug", false, "debug logging")
	check := flag.Bool("check", false, "only load and validate the config (and its rules files and env vars), then exit")
	flag.Parse()
	if *check {
		cfg, err := config.Load(*cfgPath)
		if err != nil {
			fmt.Fprintln(os.Stderr, err)
			os.Exit(1)
		}
		if len(cfg.LegacyKeys) > 0 {
			fmt.Fprintln(os.Stderr, legacyWarning+": "+strings.Join(cfg.LegacyKeys, "; "))
		}
		// media_dirs are checked when roomd starts, on the host that has them.
		fmt.Printf("config ok: %d room(s), %d seated agent(s), %d headless agent(s), router=%v, memory=%v\n",
			len(cfg.Rooms), len(cfg.SeatedNames()), len(cfg.HeadlessNames()), cfg.Router.Enabled, cfg.Memory.Enabled)
		return
	}

	level := slog.LevelInfo
	if *debug {
		level = slog.LevelDebug
	}
	log := slog.New(slog.NewTextHandler(os.Stderr, &slog.HandlerOptions{Level: level}))

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	if err := run(ctx, *cfgPath, log); err != nil {
		log.Error("roomd stopped", "err", err)
		os.Exit(1)
	}
}

// legacyWarning starts the startup warning for a config with old keys.
const legacyWarning = "the config uses old keys, converted at startup and accepted for one release; rewrite them with providers, agents and delegation as README.md shows"

func run(ctx context.Context, cfgPath string, log *slog.Logger) error {
	startAt := time.Now()
	cfg, err := config.Load(cfgPath)
	if err != nil {
		return err
	}
	if len(cfg.LegacyKeys) > 0 {
		log.Warn(legacyWarning, "old_keys", strings.Join(cfg.LegacyKeys, "; "))
	}
	files, err := media.NewFiles(cfg.MediaDirs, media.MaxFileBytes)
	if err != nil {
		return fmt.Errorf("media_dirs: %w", err)
	}
	if t := cfg.Tracing; t.Enabled {
		shutdown, err := tracing.Setup(ctx, tracing.Config{Endpoint: t.Endpoint, Project: t.Project, APIKey: t.APIKey})
		if err != nil {
			return fmt.Errorf("tracing: %w", err)
		}
		defer func() {
			// Flush the spans still queued, even though ctx has ended.
			c, cancel := context.WithTimeout(context.WithoutCancel(ctx), 10*time.Second)
			defer cancel()
			if err := shutdown(c); err != nil {
				log.Warn("tracing: flushing spans at exit", "err", err)
			}
		}()
	}
	store, err := transcript.Open(ctx, cfg.StateDB)
	if err != nil {
		return err
	}
	defer store.Close()

	keys := cfg.SeatedNames()
	mods := &models{auths: map[string]*native.ChatGPTAuth{}, log: log}
	mgr, err := newTasks(cfg, mods, store, log)
	if err != nil {
		return err
	}
	runnerFor := map[string]agent.Backend{}
	senders := map[string]*matrixio.Sender{}
	for _, k := range keys {
		b := cfg.Agents[k]
		s, err := matrixio.NewSender(ctx, cfg.Homeserver, b.Seat.MXID, b.Seat.AccessToken, string(cfg.MsgType))
		if err != nil {
			return fmt.Errorf("bot %s: %w", k, err)
		}
		defer s.Close()
		if cfg.Encryption.Enabled {
			if err := s.EnableEncryption(ctx, cfg.Encryption.StoreOf(k), []byte(cfg.Encryption.PickleKey), log.With("bot", k)); err != nil {
				return fmt.Errorf("bot %s: %w", k, err)
			}
			if err := s.CrossSignDevice(ctx, b.Seat.RecoveryKey, log.With("bot", k)); err != nil {
				return fmt.Errorf("bot %s: %w", k, err)
			}
		}
		senders[k] = s
		if runnerFor[k], err = newRunner(cfg, mods, b, store, mgr, log); err != nil {
			return err
		}
	}
	if n, err := store.PruneSessions(ctx, time.Now().Add(-nativeSessionTTL)); err != nil {
		log.Warn("pruning idle task sessions", "err", err)
	} else if n > 0 {
		log.Info("pruned idle task sessions", "sessions", n)
	}
	if n, err := store.PruneNative(ctx, time.Now().Add(-nativeSessionTTL)); err != nil {
		log.Warn("pruning idle native sessions", "err", err)
	} else if n > 0 {
		log.Info("pruned idle native sessions", "messages", n)
	}

	// A joined encrypted room needs encryption on. A room a bot has not
	// joined yet is joined by its sync loop once the user invites it.
	var roomErrs []error
	syncing := 0
	for _, k := range keys {
		rooms := cfg.MatrixRoomsOf(k)
		if len(rooms) == 0 {
			continue
		}
		syncing++
		notJoined, err := matrixio.CheckRooms(ctx, senders[k], rooms)
		for _, r := range notJoined {
			log.Warn("bot has not joined this room: it joins once you invite it from your account (or check the room id)", "bot", k, "room", r)
		}
		roomErrs = append(roomErrs, err)
	}
	if err := errors.Join(roomErrs...); err != nil {
		return err
	}
	if cfg.Router.Enabled {
		if missing := cfg.MissingBlurbs(); len(missing) > 0 {
			log.Warn("router: these bots have no real blurb, so the router cannot tell them apart; write one line about each character in roomd.yaml",
				"bots", strings.Join(missing, ","))
		}
	}

	posters := map[string]room.Poster{}
	runners := map[string]agent.Backend{}
	for _, k := range keys {
		posters[k], runners[k] = senders[k], runnerFor[k]
	}
	// Desk rooms: each bot posts there through a stage poster. The listener
	// opens now, so a bad stage.listen stops roomd before any room runs.
	var hub *stage.Hub
	var stageLn net.Listener
	deskPosters := map[string]room.Poster{}
	if st := cfg.Stage; st != nil {
		hub = stage.NewHub(0)
		for _, k := range keys {
			deskPosters[k] = &stage.Poster{Hub: hub, Agent: k}
		}
		if stageLn, err = net.Listen("tcp", st.Listen); err != nil {
			return fmt.Errorf("stage.listen: %w", err)
		}
		defer func() { _ = stageLn.Close() }() // already closed once stage.Serve has run
	}
	var routerLog io.Writer
	if cfg.Router.Enabled && cfg.Router.LogFile != "" {
		f, err := os.OpenFile(cfg.Router.LogFile, os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0o600)
		if err != nil {
			return fmt.Errorf("router.log_file: %w", err)
		}
		defer f.Close()
		routerLog = f
	}
	specs, retainers := buildRooms(cfg, store, posters, deskPosters, runners, routerLog, uint64(time.Now().UnixNano()), log)
	orch := room.New(room.Options{Store: store, RoomSpecs: specs, MaxDeltaLines: cfg.MaxDeltaLines, Log: log,
		RunTimeout: cfg.HermesTimeout, Files: files, Tasks: mgr})

	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	mgr.OnEnd(orch.TaskEnded)
	if err := mgr.Start(ctx); err != nil {
		return err
	}
	done := make(chan struct{})
	go func() {
		orch.Run(ctx)
		close(done)
	}()
	stageDone := make(chan struct{})
	if stageLn != nil {
		agentOf := map[string]string{} // Matrix id → agent key, for the history
		for _, k := range cfg.SeatedNames() {
			agentOf[cfg.Agents[k].Seat.MXID] = k
		}
		srv := stage.New(stage.Options{Token: cfg.Stage.Token, User: cfg.User, Rooms: cfg.DeskRoomIDs(),
			Handle: orch.Handle, Hub: hub, Store: store, Agents: agentOf, Log: log})
		go func() {
			defer close(stageDone)
			if err := stage.Serve(ctx, stageLn, srv); err != nil {
				log.Error("stage API stopped; stopping roomd", "err", err)
				cancel()
			}
		}()
	} else {
		close(stageDone)
	}
	retainDone := make(chan struct{})
	go func() {
		defer close(retainDone)
		memory.RunRetainers(ctx, time.Minute, retainers...) // first pass now: catches up after a restart
	}()
	log.Info("roomd ready", "rooms", len(cfg.Rooms), "bots", len(keys), "sync_loops", syncing,
		"router", cfg.Router.Enabled, "router_model", cfg.Router.Model, "encryption", cfg.Encryption.Enabled,
		"tracing", cfg.Tracing.Enabled, "memory", cfg.Memory.Enabled, "retainers", len(retainers), "summary_model", cfg.Memory.Retain.Summary.Model, "media_dirs", len(cfg.MediaDirs),
		"desk_rooms", len(cfg.DeskRoomIDs()), "stage", stageLn != nil)

	// One sync loop per bot, over its own rooms: each event arrives once per
	// bot in its room, and the orchestrator handles the first. A loop retries
	// its own failures; the loops end when ctx does (a signal).
	var loops sync.WaitGroup
	for _, k := range keys {
		if rooms := cfg.MatrixRoomsOf(k); len(rooms) > 0 {
			loops.Go(func() {
				matrixio.Listen(ctx, senders[k], rooms, startAt, cfg.User, log.With("bot", k), func(m matrixio.Message) {
					orch.Handle(ctx, m)
				})
			})
		}
	}
	loops.Wait()
	<-ctx.Done() // with only desk rooms there is no sync loop to wait on
	cancel()
	<-done
	<-stageDone
	<-retainDone
	mgr.Wait()
	return nil
}

// nativeSessionTTL: a native session or a task session idle this long is
// deleted at startup, with its history.
const nativeSessionTTL = 30 * 24 * time.Hour

// newTasks returns the manager of delegated tasks, with one runner per
// agent tasks run on: for a headless agent a Hermes client, or a native
// runner with the agent's workspace tools (and ask, when it has it); for a
// seated agent that others delegate to, a native runner of its own, apart
// from the one that writes its room replies. It exists even with no such
// agents, so tasks left running by a removed one still end (lost) with a
// notice.
func newTasks(cfg *config.Config, mods *models, store *transcript.Store, log *slog.Logger) (*tasks.Manager, error) {
	d := cfg.Delegation
	mgr := tasks.New(tasks.Options{Store: store, PollEvery: d.PollEvery,
		InlineChars: d.ResultInlineChars, MaxChars: d.ResultMaxChars, MaxDepth: d.MaxDepth, Log: log})
	for _, name := range cfg.TaskAgentNames() {
		a := cfg.Agents[name]
		w := tasks.Worker{Name: name, Description: a.Description, Instructions: a.Instructions, Timeout: a.Timeout}
		if a.Seated() {
			w.Display = a.Display
		}
		if a.Backend == config.BackendNative {
			r, err := newNative(cfg, mods, a, true, store, mgr, log)
			if err != nil {
				return nil, err
			}
			w.Runner = r
		} else {
			w.Runner = hermes.New(a.Hermes.BaseURL, a.Hermes.Key, a.Hermes.Model)
		}
		mgr.AddWorker(w)
	}
	return mgr, nil
}

// newRunner returns the backend that writes a seated agent's replies.
func newRunner(cfg *config.Config, mods *models, a *config.Agent, store *transcript.Store, mgr *tasks.Manager,
	log *slog.Logger) (agent.Backend, error) {
	if a.Backend != config.BackendNative {
		return hermes.New(a.Hermes.BaseURL, a.Hermes.Key, a.Hermes.Model), nil
	}
	return newNative(cfg, mods, a, false, store, mgr, log)
}

// newNative returns a native agent's runner, with the delegation tools its
// config lists (they call mgr). A runner for tasks (forTasks) caps a bash
// call at the agent's timeout, and a seated agent's leaves out delegate,
// and get_delegate_result and cancel_delegate without ask: a task run has
// no later turn to receive a notice. A room runner caps bash at
// hermes_timeout.
func newNative(cfg *config.Config, mods *models, a *config.Agent, forTasks bool, store *transcript.Store,
	mgr *tasks.Manager, log *slog.Logger) (*native.Runner, error) {
	n := a.Native
	c, err := mods.model(n.P, n.Model, n.Temperature, n.MaxTokens)
	if err != nil {
		return nil, fmt.Errorf("agents.%s.native: %w", a.Name, err)
	}
	if fb := n.Fallback; fb != nil {
		second, err := mods.model(fb.P, fb.Model, n.Temperature, n.MaxTokens)
		if err != nil {
			return nil, fmt.Errorf("agents.%s.native.fallback: %w", a.Name, err)
		}
		c = &native.Fallback{Primary: c, Secondary: second, Log: log.With("bot", a.Name)}
	}
	var delegates []native.AgentInfo
	for _, name := range a.DelegatesTo {
		delegates = append(delegates, native.AgentInfo{Name: name, Description: cfg.Agents[name].Description})
	}
	seatedTask := forTasks && a.Seated()
	var delegation []string
	for _, t := range a.Tools {
		switch {
		case !slices.Contains(config.DelegationTools, t):
		case seatedTask && (t == config.ToolDelegate || !a.Has(config.ToolAsk)):
		default:
			delegation = append(delegation, t)
		}
	}
	maxTimeout, lg := cfg.HermesTimeout, log.With("bot", a.Name)
	if forTasks {
		maxTimeout = a.Timeout
	}
	if seatedTask {
		lg = lg.With("runs", "tasks")
	}
	o := native.Options{
		Client: c, History: store, Persona: n.Prompt, Vision: n.Vision,
		MaxMessages: n.History.MaxMessages, DropTo: n.History.DropTo, Log: lg,
		Bot: a.Name, UserName: cfg.UserDisplay, DelegationTools: delegation, Delegates: delegates,
		MaxToolRounds: n.MaxToolRounds, MaxOpenTasks: a.MaxOpenTasks, Headless: !a.Seated(), SeatedTask: seatedTask,
	}
	if len(delegation) > 0 {
		o.Tasks = mgr
	}
	if ws := a.WorkspaceTools(); len(ws) > 0 {
		to := tools.Options{Tools: ws, Exec: a.Exec, Workdir: a.Workdir,
			MaxTimeout: maxTimeout, OutputMaxChars: a.OutputMaxChars}
		if a.Has(config.ToolSearch) {
			if to.Search, err = mods.searcher(cfg.Search); err != nil {
				return nil, fmt.Errorf("search: %w", err)
			}
		}
		set, err := tools.New(to)
		if err != nil {
			return nil, fmt.Errorf("agents.%s: %w", a.Name, err)
		}
		o.Workspace = set
	}
	return native.New(o), nil
}

// models builds the model clients of native agents. Each provider with
// auth: chatgpt has one ChatGPTAuth, shared by every agent that uses it,
// so its token is refreshed by one caller at a time.
type models struct {
	auths map[string]*native.ChatGPTAuth
	log   *slog.Logger
}

// model returns a client for model on provider p.
func (m *models) model(p *config.Provider, model string, temperature *float64, maxTokens int) (native.Model, error) {
	if p.API == config.APIChat {
		c := native.NewClient(p.BaseURL, p.Key, model)
		c.Temperature, c.MaxTokens = temperature, maxTokens
		return c, nil
	}
	var auth *native.ChatGPTAuth
	if p.Auth == config.AuthChatGPT {
		if auth = m.auths[p.Name]; auth == nil {
			var err error
			if auth, err = native.LoadChatGPTAuth(p.TokenFile); err != nil {
				return nil, fmt.Errorf("providers.%s: %w", p.Name, err)
			}
			auth.Log = m.log.With("provider", p.Name)
			m.auths[p.Name] = auth
		}
	}
	c := native.NewResponsesClient(p.BaseURL, p.Key, auth, model)
	c.Temperature, c.MaxTokens = temperature, maxTokens
	return c, nil
}

// searcher returns the search tool's backend for the search block.
func (m *models) searcher(s config.Search) (tools.Searcher, error) {
	if s.API == config.SearchBrave {
		return tools.Brave{BaseURL: s.BaseURL, Key: s.Key}, nil
	}
	c, err := m.model(s.P, s.Model, nil, 0)
	if err != nil {
		return nil, err
	}
	return webSearcher{c.(*native.ResponsesClient)}, nil
}

// webSearcher is the ChatGPT web search as a tools.Searcher.
type webSearcher struct{ c *native.ResponsesClient }

func (w webSearcher) Search(ctx context.Context, query string, count int) (tools.SearchReply, error) {
	r, err := w.c.WebSearch(ctx, query, count)
	if err != nil {
		return tools.SearchReply{}, err
	}
	reply := tools.SearchReply{Answer: r.Answer}
	for _, x := range r.Results {
		reply.Results = append(reply.Results, tools.SearchResult{Title: x.Title, URL: x.URL, Snippet: x.Snippet})
	}
	return reply, nil
}

// buildRooms builds each room's cast, rules, turn engine and memory from the
// config: one roster per room (the user plus that room's bots), the room's
// rules rendered per bot, a decider over that cast with the room's
// max_bot_turns (the LLM router where cfg.RouterOn, else the turn rules),
// and recall/retain against the room's own bank. A bot posts through
// posters in a Matrix room and through deskPosters in a desk room.
func buildRooms(cfg *config.Config, store *transcript.Store, posters, deskPosters map[string]room.Poster, runners map[string]agent.Backend,
	routerLog io.Writer, seed uint64, log *slog.Logger) ([]room.RoomSpec, []*memory.Retainer) {
	blurbs := map[string]string{}
	for _, k := range cfg.SeatedNames() {
		blurbs[k] = cfg.Agents[k].Blurb
	}
	banks := map[string]*hindsight.Client{} // one client per bank id
	var specs []room.RoomSpec
	var retainers []*memory.Retainer
	for i, rc := range cfg.Rooms {
		var people []roster.Person
		for _, k := range rc.Bots {
			b := cfg.Agents[k]
			people = append(people, roster.Person{Key: k, Display: b.Display, MXID: b.Seat.MXID})
		}
		r := roster.New(cfg.User, cfg.UserDisplay, people)
		var bots []*room.Bot
		for _, k := range rc.Bots {
			p := posters[k]
			if rc.Desk() {
				p = deskPosters[k]
			}
			bots = append(bots, &room.Bot{
				Key: k, Poster: p, Backend: runners[k],
				System: room.SystemPrompt(rc.Rules, r, k, blurbs), // per room: the room's rules and cast
			})
		}
		s := seed + uint64(i)
		var decider turns.Decider = turns.NewRules(rc.Bots, rc.MaxBotTurns, rand.New(rand.NewPCG(s, s^0x9e3779b97f4a7c15)))
		if c := cfg.Router; cfg.RouterOn(rc) {
			decider = router.New(router.Options{
				BaseURL: c.BaseURL, APIKey: c.Key, Model: c.Model, Timeout: c.Timeout, Window: c.Window, JSONMode: *c.JSONMode,
				Transcript: store, Roster: r, Blurbs: blurbs, MaxBotTurns: rc.MaxBotTurns,
				Fallback: decider, // the turn rules decide whenever the router call fails
				Log:      log, CallLog: routerLog,
			})
		}
		spec := room.RoomSpec{ID: rc.ID, Roster: r, Decider: decider, Group: roster.NewGroupMatcher(cfg.GroupWords),
			Bots: bots, Notifier: rc.Notifier,
			BackgroundAfter: time.Duration(*rc.BackgroundAfter), MaxBotTurns: rc.MaxBotTurns}
		if ci := rc.CheckInConfig; ci.Enabled {
			spec.CheckIn = &room.CheckIn{Schedule: ci.Schedule, MaxUnanswered: ci.MaxUnanswered,
				Rand: rand.New(rand.NewPCG(s^0x5bd1e995, s))}
			log.Info("room check-ins", "room", rc.Label(), "after", ci.Schedule.After, "jitter", ci.Schedule.Jitter,
				"quiet_hours", ci.Schedule.Quiet.String(), "timezone", ci.Schedule.Loc.String(), "max_unanswered", ci.MaxUnanswered)
		}

		if mc := cfg.Memory; mc.Enabled {
			eff := cfg.MemoryFor(rc)
			hs := banks[eff.BankID]
			if hs == nil {
				hs = hindsight.New(mc.APIURL, eff.BankID, mc.APIKey)
				banks[eff.BankID] = hs
			}
			if eff.Recall {
				spec.Memory = memory.NewRecall(memory.RecallOptions{
					Client: hs, Transcript: store, Roster: r,
					MaxTokens: mc.Recall.MaxTokens, Budget: hindsight.Budget(mc.Recall.Budget),
					Timeout: mc.Recall.Timeout, MinScore: *mc.Recall.MinScore, Log: log,
				})
			}
			if eff.Retain {
				var sum memory.Summarizer
				if mc.Retain.Mode == config.RetainSummary {
					sum = &memory.ChatSummarizer{
						BaseURL: mc.Retain.Summary.BaseURL, APIKey: mc.Retain.Summary.Key, Model: mc.Retain.Summary.Model,
						System: memory.SummaryPrompt(r),
					}
				}
				retainers = append(retainers, memory.NewRetainer(memory.RetainOptions{
					Store: store, Writer: hs, Summarizer: sum, Roster: r, Rooms: []string{rc.ID},
					Mode: memory.Mode(mc.Retain.Mode), Idle: time.Duration(eff.IdleMinutes) * time.Minute,
					MinMessages: eff.MinMessages, Timeout: mc.Retain.Timeout, Log: log,
				}))
			}
			log.Info("room memory", "room", rc.Label(), "bank", eff.BankID, "recall", eff.Recall, "retain", eff.Retain)
		}
		specs = append(specs, spec)
		log.Info("room", "room", rc.Label(), "id", rc.ID, "transport", rc.Transport, "bots", strings.Join(rc.Bots, ","), "notifier", rc.Notifier,
			"max_bot_turns", rc.MaxBotTurns, "background_after", time.Duration(*rc.BackgroundAfter), "rules_file", rc.RulesFile)
	}
	return specs, retainers
}
