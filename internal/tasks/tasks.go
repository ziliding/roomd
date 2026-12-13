// Package tasks runs the work one agent hands to another: each task is one
// run on the working agent (a headless agent: a Hermes profile, or a native
// agent with workspace tools; or a seated native agent, through a runner of
// its own apart from its room runner), recorded in the tasks table and
// polled until it ends. Every agent is driven through the same Runner
// interface.
//
//   - A session is one conversation between a caller and the agent working
//     in it (the sessions table). Every task runs in a session, on the
//     session's backend id (native_messages for a native agent, the Hermes
//     session id for a Hermes one), so the agent keeps the context of the
//     session's earlier tasks. A call without a session opens a new one. A
//     session belongs to its caller: another agent naming it is refused, as
//     is a session whose task is still running and an agent that differs
//     from the session's.
//   - Delegate starts the run and returns at once; the outcome arrives as a
//     notice. Ask starts the run and waits for it: the outcome is the tool
//     result and no notice follows. Ask's wait ends at the agent's timeout
//     or when the asking run's context ends, whichever is first; the run is
//     then stopped and the task fails as timed out.
//   - The working agent's input is the task text and one line naming who
//     asked; nothing else from the chat reaches it. A seated agent working
//     on a task is no different: its task sessions are not its room
//     sessions, and its task runs post nothing to any room.
//   - Each run carries its chain depth on its context (WithDepth; the first
//     agent of a chain is 1) and a RunMeta naming the agent that runs, so
//     its own delegate or ask calls are filed under it. A call whose agent
//     would be deeper than MaxDepth is refused.
//   - A task ends completed, needs_input (the report ends with a
//     "NEEDS_INPUT: <question>" line), failed (including timed out),
//     cancelled or lost (the agent no longer knows the run, or the agent was
//     removed from the config). A native agent's run lives in roomd's
//     process, so after a restart its task becomes lost. Every ending of a
//     delegate task but cancelled leaves a notice for its caller; OnEnd is
//     told so the room can deliver it.
//   - A notice is marked delivered only after a run that carried it
//     completed (Delivered), so a failed run offers it again.
//   - On Start, delegate tasks still running from before a restart are
//     polled again, ask tasks still running are stopped and become lost
//     without a notice (their callers' runs ended with roomd), and notices
//     that never reached their caller are announced again.
//   - A caller sees and cancels only its own tasks.
//   - A delegate task is a root task span, linked to the span on Delegate's
//     context (the delegate tool call) and carrying that span's ids as
//     roomd.delegate.trace_id and roomd.delegate.span_id. An ask task's span
//     is a child of the ask tool call's span. Every task span records
//     roomd.session_id and roomd.depth. The agent's run span (hermes.run, or
//     native.run with its llm and tool spans) is its child, with a
//     worker.poll event per run status seen. It ends with the task. A task
//     followed again after a restart gets a new root span marked
//     roomd.resumed.
package tasks

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"slices"
	"strings"
	"sync"
	"time"

	"go.opentelemetry.io/otel/trace"

	"github.com/ziliding/hermes-roomd/internal/agent"
	"github.com/ziliding/hermes-roomd/internal/contextbuild"
	"github.com/ziliding/hermes-roomd/internal/transcript"
)

// RunMeta is what a run knows about the chat that started its chain. The
// orchestrator puts it on a seated agent's run context (WithRunMeta); the
// Manager puts one on every run it starts, with BotKey set to the agent
// that runs, so a tool call of that run files its tasks under that agent.
type RunMeta struct {
	RoomID      string
	BotKey      string // the agent whose run this is
	BotName     string // its display name (a headless agent's name)
	UserName    string // the user's display name
	ReplyTo     string // event id of the message that started the chain ("" for none)
	Request     string // that message's text, as the first agent saw it
	RequestFrom string // its sender's display name
	// Origin is the display name of the seated agent that started the
	// chain; "" on that agent's own run.
	Origin string
}

type metaKey struct{}

// WithRunMeta returns ctx carrying m.
func WithRunMeta(ctx context.Context, m RunMeta) context.Context {
	return context.WithValue(ctx, metaKey{}, m)
}

// MetaFrom returns the RunMeta on ctx, if any.
func MetaFrom(ctx context.Context) (RunMeta, bool) {
	m, ok := ctx.Value(metaKey{}).(RunMeta)
	return m, ok
}

type depthKey struct{}

// WithDepth returns ctx carrying the chain depth of the run it belongs to.
func WithDepth(ctx context.Context, depth int) context.Context {
	return context.WithValue(ctx, depthKey{}, depth)
}

// DepthFrom returns the chain depth on ctx: 1, the first agent of a chain,
// when none is set.
func DepthFrom(ctx context.Context) int {
	if d, ok := ctx.Value(depthKey{}).(int); ok && d > 0 {
		return d
	}
	return 1
}

// Runner starts and follows runs on one agent: agent.Backend without
// steering, which tasks never use (hermes.Client and native.Runner
// implement it).
type Runner interface {
	Start(ctx context.Context, sessionID, instructions, input string, images ...agent.Image) (string, error)
	Status(ctx context.Context, runID string) (agent.Run, error)
	Stop(ctx context.Context, runID string) error
	ResolveUnknown(ctx context.Context, run agent.Run) error
}

// Worker is one agent that tasks run on.
type Worker struct {
	Name         string
	Display      string // the name its runs give in their own calls ("": Name)
	Description  string
	Instructions string // sent as each run's instructions
	Timeout      time.Duration
	Runner       Runner
}

// Store keeps the tasks and sessions (transcript.Store implements it).
type Store interface {
	CreateSession(ctx context.Context, caller, agent string) (transcript.Session, error)
	GetSession(ctx context.Context, id string) (transcript.Session, error)
	CreateTask(ctx context.Context, t transcript.Task) (transcript.Task, error)
	SetTaskRun(ctx context.Context, id, runID string) error
	EndTask(ctx context.Context, id, status, result string, noticed bool) (bool, error)
	GetTask(ctx context.Context, id string) (transcript.Task, error)
	RunningTasks(ctx context.Context, roomID string) ([]transcript.Task, error)
	CountRunningTasks(ctx context.Context, bot string) (int, error)
	UnnoticedTasks(ctx context.Context, roomID, bot string) ([]transcript.Task, error)
	MarkNoticed(ctx context.Context, ids []string) error
}

// Options configure a Manager.
type Options struct {
	Store       Store
	Workers     map[string]Worker
	PollEvery   time.Duration
	InlineChars int // the most result text a notice carries
	MaxChars    int // the most result text Result and Ask return
	MaxDepth    int // the most agents in one chain, the first included (0: no limit)
	Log         *slog.Logger
}

// Manager runs every task.
type Manager struct {
	o     Options
	onEnd func(transcript.Task)

	mu      sync.Mutex
	base    context.Context // set by Start; task polling lives as long as it
	follows map[string]context.CancelFunc
	spans   map[string]trace.Span // open task spans, by task id
	wg      sync.WaitGroup
}

// New returns a Manager. Call AddWorker for agents built after it, OnEnd,
// then Start.
func New(o Options) *Manager {
	if o.Log == nil {
		o.Log = slog.New(slog.DiscardHandler)
	}
	if o.Workers == nil {
		o.Workers = map[string]Worker{}
	}
	return &Manager{o: o, follows: map[string]context.CancelFunc{}, spans: map[string]trace.Span{}, onEnd: func(transcript.Task) {}}
}

// AddWorker adds an agent tasks may run on. It is for setup, before Start:
// a headless native agent that asks others needs the Manager to be built.
func (m *Manager) AddWorker(w Worker) { m.o.Workers[w.Name] = w }

// OnEnd sets the function told about every task that ended with a notice
// due. It must not block.
func (m *Manager) OnEnd(f func(transcript.Task)) { m.onEnd = f }

// Start resumes following the delegate tasks that were running when roomd
// stopped, ends the ask tasks among them (their callers' runs ended with
// roomd), and announces every notice that has not reached its caller.
// Polling stops when ctx ends; Wait waits for it.
func (m *Manager) Start(ctx context.Context) error {
	m.mu.Lock()
	m.base = ctx
	m.mu.Unlock()
	running, err := m.o.Store.RunningTasks(ctx, "")
	if err != nil {
		return fmt.Errorf("reading running tasks: %w", err)
	}
	for _, t := range running {
		w, ok := m.o.Workers[t.Agent]
		switch {
		case !ok:
			m.end(ctx, t, transcript.TaskLost, "the agent "+t.Agent+" is no longer configured")
		case t.RunID == "":
			m.end(ctx, t, transcript.TaskLost, "the task never started: roomd stopped while starting it")
		case t.Mode == transcript.ModeAsk:
			m.stopRun(ctx, w, t.RunID, "stopping the run of an ask task after a restart")
			m.end(ctx, t, transcript.TaskLost, "roomd restarted while the asking agent waited")
		default:
			m.o.Log.Info("task: following again after a restart", "task", t.ID, "agent", t.Agent, "run", t.RunID)
			m.startSpan(ctx, t, m.backendSID(ctx, t), t.Task, true)
			m.follow(t, w)
		}
	}
	pending, err := m.o.Store.UnnoticedTasks(ctx, "", "")
	if err != nil {
		return fmt.Errorf("reading undelivered notices: %w", err)
	}
	for _, t := range pending {
		m.onEnd(t)
	}
	return nil
}

// backendSID returns the backend session id of t's session ("" when the
// session is gone), for its span.
func (m *Manager) backendSID(ctx context.Context, t transcript.Task) string {
	s, err := m.o.Store.GetSession(ctx, t.SessionID)
	if err != nil {
		return ""
	}
	return s.BackendSID
}

// Wait blocks until every polling goroutine has returned (after Start's
// context ended).
func (m *Manager) Wait() { m.wg.Wait() }

// Worker returns the configured agent with this name.
func (m *Manager) Worker(name string) (Worker, bool) {
	w, ok := m.o.Workers[name]
	return w, ok
}

// DelegateRequest is one delegate or ask call.
type DelegateRequest struct {
	Task    string
	Agent   string   // "" with one allowed agent, or with Session
	Session string   // "" opens a new session
	Allowed []string // the caller's delegates_to
	MaxOpen int      // the caller's max_open_tasks
}

// ToolError is a refusal the caller's model should read and act on.
type ToolError struct{ Msg string }

func (e *ToolError) Error() string { return e.Msg }

func refuse(format string, a ...any) error { return &ToolError{Msg: fmt.Sprintf(format, a...)} }

// Delegate records a task and starts its run, and returns at once; the
// outcome arrives as a notice. A *ToolError explains a refusal; other
// errors are roomd's own.
func (m *Manager) Delegate(ctx context.Context, meta RunMeta, req DelegateRequest) (transcript.Task, error) {
	t, w, err := m.begin(ctx, meta, req, transcript.ModeDelegate)
	if err != nil {
		return transcript.Task{}, err
	}
	m.follow(t, w)
	return t, nil
}

// AskResult is what the ask tool returns.
type AskResult struct {
	TaskID    string `json:"task_id"`
	Session   string `json:"session"`
	Status    string `json:"status"`
	Result    string `json:"result"`
	Truncated bool   `json:"truncated"`
}

// Ask records a task, runs it and waits for it to end. The wait ends at
// the agent's timeout, or when ctx ends (the asking run stopped or reached
// its own deadline); the agent's run is then stopped and the task fails
// as timed out. An ask task never leaves a notice.
func (m *Manager) Ask(ctx context.Context, meta RunMeta, req DelegateRequest) (AskResult, error) {
	t, w, err := m.begin(ctx, meta, req, transcript.ModeAsk)
	if err != nil {
		return AskResult{}, err
	}
	waitCtx, cancel := context.WithCancel(ctx)
	defer cancel()
	m.mu.Lock()
	m.follows[t.ID] = cancel
	m.mu.Unlock()
	m.poll(waitCtx, t, w)
	m.mu.Lock()
	delete(m.follows, t.ID)
	m.mu.Unlock()
	if ctx.Err() != nil {
		m.stopRun(ctx, w, t.RunID, "stopping the run of an abandoned ask")
		m.end(ctx, t, transcript.TaskFailed, "timed out: the asking agent stopped waiting before the task ended; the agent was stopped")
	}
	m.endSpan(t.ID, transcript.TaskRunning, "") // open only if the task ended elsewhere (cancelled)
	got, err := m.o.Store.GetTask(context.WithoutCancel(ctx), t.ID)
	if err != nil {
		return AskResult{}, err
	}
	res, cut := clip(got.Result, m.o.MaxChars)
	return AskResult{TaskID: got.ID, Session: got.SessionID, Status: got.Status, Result: res, Truncated: cut}, nil
}

// begin checks a delegate or ask call, opens or continues its session,
// records the task and starts its run.
func (m *Manager) begin(ctx context.Context, meta RunMeta, req DelegateRequest, mode string) (transcript.Task, Worker, error) {
	text := strings.TrimSpace(req.Task)
	if text == "" {
		return transcript.Task{}, Worker{}, refuse("task is empty: say what to do and what to report")
	}
	depth := DepthFrom(ctx) + 1
	if m.o.MaxDepth > 0 && depth > m.o.MaxDepth {
		return transcript.Task{}, Worker{}, refuse("this would make a chain of %d agents, and delegation.max_depth allows %d; do the work yourself or report back without it",
			depth, m.o.MaxDepth)
	}
	name := strings.TrimSpace(req.Agent)
	var sess transcript.Session
	if id := strings.TrimSpace(req.Session); id != "" {
		s, err := m.o.Store.GetSession(ctx, id)
		if errors.Is(err, transcript.ErrSessionNotFound) || err == nil && s.Caller != meta.BotKey {
			return transcript.Task{}, Worker{}, refuse("there is no session %q of yours; leave session out to start a new one", id)
		}
		if err != nil {
			return transcript.Task{}, Worker{}, err
		}
		if name != "" && name != s.Agent {
			return transcript.Task{}, Worker{}, refuse("session %s is with %s; leave agent out, or leave session out to start a new session with %s",
				s.ID, s.Agent, name)
		}
		name, sess = s.Agent, s
	}
	if name == "" {
		if len(req.Allowed) != 1 {
			return transcript.Task{}, Worker{}, refuse("say which agent: one of %s", strings.Join(req.Allowed, ", "))
		}
		name = req.Allowed[0]
	}
	w, ok := m.o.Workers[name]
	if !slices.Contains(req.Allowed, name) || !ok {
		return transcript.Task{}, Worker{}, refuse("there is no agent %q; use one of %s", name, strings.Join(req.Allowed, ", "))
	}
	open, err := m.o.Store.CountRunningTasks(ctx, meta.BotKey)
	if err != nil {
		return transcript.Task{}, Worker{}, err
	}
	if req.MaxOpen > 0 && open >= req.MaxOpen {
		return transcript.Task{}, Worker{}, refuse("%d tasks are already running, the most allowed; wait for one to end or cancel one", open)
	}
	if sess.ID == "" {
		if sess, err = m.o.Store.CreateSession(ctx, meta.BotKey, name); err != nil {
			return transcript.Task{}, Worker{}, err
		}
	}

	t, err := m.o.Store.CreateTask(ctx, transcript.Task{
		RoomID: meta.RoomID, Bot: meta.BotKey, Request: meta.Request, RequestFrom: meta.RequestFrom, ReplyTo: meta.ReplyTo,
		Agent: name, Task: text, SessionID: sess.ID, Mode: mode, Depth: depth,
	})
	var busy *transcript.SessionBusyError
	if errors.As(err, &busy) {
		return transcript.Task{}, Worker{}, refuse("session %s has task %s still running; wait for it to end, or cancel it first", busy.Session, busy.Task)
	}
	if err != nil {
		return transcript.Task{}, Worker{}, err
	}
	input := text + "\n\n" + requestedBy(meta)
	runCtx := WithDepth(WithRunMeta(m.startSpan(ctx, t, sess.BackendSID, input, false), targetMeta(meta, w)), depth)
	startCtx, cancel := context.WithTimeout(runCtx, time.Minute)
	defer cancel()
	runID, err := w.Runner.Start(startCtx, sess.BackendSID, w.Instructions, input)
	if err != nil {
		// The caller reads the error in the tool result, so no notice follows.
		if _, e := m.o.Store.EndTask(ctx, t.ID, transcript.TaskFailed, "could not start: "+err.Error(), true); e != nil {
			m.o.Log.Error("task: recording a failed start", "task", t.ID, "err", e)
		}
		m.endSpan(t.ID, transcript.TaskFailed, "could not start: "+err.Error())
		m.o.Log.Warn("task: agent run did not start", "task", t.ID, "agent", name, "err", err)
		return transcript.Task{}, Worker{}, refuse("the agent could not start the task: %v", err)
	}
	if err := m.o.Store.SetTaskRun(ctx, t.ID, runID); err != nil {
		m.o.Log.Error("task: recording its run", "task", t.ID, "err", err)
	}
	t.RunID = runID
	m.setSpanRun(t.ID, runID)
	m.o.Log.Info("task: started", "task", t.ID, "mode", mode, "room", t.RoomID, "caller", t.Bot, "agent", name, "run", runID,
		"session", t.SessionID, "depth", depth)
	return t, w, nil
}

// targetMeta is the RunMeta of the run that works on a task: the chain's
// room and request, with the working agent as its bot.
func targetMeta(meta RunMeta, w Worker) RunMeta {
	t := meta
	t.Origin = or(meta.Origin, meta.BotName)
	t.BotKey, t.BotName = w.Name, or(w.Display, w.Name)
	return t
}

// requestedBy is the one line of chat context a working agent gets. On a
// task from a headless agent it names that agent and the seated agent the
// chain started from.
func requestedBy(meta RunMeta) string {
	if meta.Origin != "" && meta.Origin != meta.BotName {
		return "Requested by the agent " + meta.BotName + ", working on a task for " + meta.Origin + "."
	}
	who := meta.RequestFrom
	if who == "" {
		who = meta.BotName
	}
	if meta.BotName == "" || who == meta.BotName {
		return "Requested by " + or(who, "a character") + "."
	}
	return "Requested by " + who + " in a chat with " + meta.BotName + "."
}

func or(s, def string) string {
	if s == "" {
		return def
	}
	return s
}

// own returns the caller's task with this id; another agent's task is
// reported as unknown.
func (m *Manager) own(ctx context.Context, bot, id string) (transcript.Task, error) {
	t, err := m.o.Store.GetTask(ctx, strings.TrimSpace(id))
	if errors.Is(err, transcript.ErrTaskNotFound) || err == nil && t.Bot != bot {
		return transcript.Task{}, refuse("there is no task %q", id)
	}
	return t, err
}

// ResultView is what get_delegate_result returns.
type ResultView struct {
	TaskID    string `json:"task_id"`
	Agent     string `json:"agent"`
	Session   string `json:"session"`
	Status    string `json:"status"`
	Request   string `json:"request,omitempty"`
	Task      string `json:"task"`
	Result    string `json:"result"`
	Truncated bool   `json:"truncated"`
}

// Result reports one of the caller's tasks (from delegate or ask), its
// result cut to MaxChars.
func (m *Manager) Result(ctx context.Context, bot, id string) (ResultView, error) {
	t, err := m.own(ctx, bot, id)
	if err != nil {
		return ResultView{}, err
	}
	res, cut := clip(t.Result, m.o.MaxChars)
	return ResultView{TaskID: t.ID, Agent: t.Agent, Session: t.SessionID, Status: t.Status, Request: t.Request, Task: t.Task, Result: res, Truncated: cut}, nil
}

// Cancel stops one of the caller's running tasks. It gets no notice; an
// ask waiting on it returns with status cancelled.
func (m *Manager) Cancel(ctx context.Context, bot, id string) error {
	t, err := m.own(ctx, bot, id)
	if err != nil {
		return err
	}
	ended, err := m.o.Store.EndTask(ctx, t.ID, transcript.TaskCancelled, "cancelled by "+bot, true)
	if err != nil {
		return err
	}
	if !ended {
		return refuse("task %s has already ended (%s)", t.ID, t.Status)
	}
	m.endSpan(t.ID, transcript.TaskCancelled, "cancelled by "+bot) // before stopping the poll, which would end it as running
	m.mu.Lock()
	if stop := m.follows[t.ID]; stop != nil {
		stop()
	}
	m.mu.Unlock()
	if w, ok := m.o.Workers[t.Agent]; ok && t.RunID != "" {
		m.stopRun(ctx, w, t.RunID, "stopping a cancelled task's run")
	}
	m.o.Log.Info("task: cancelled", "task", t.ID, "bot", bot)
	return nil
}

// follow polls a task's run in its own goroutine until it ends, the task
// is cancelled, or Start's context ends (the task then stays running and
// is followed again after a restart; its span ends with roomd.task_status
// running).
func (m *Manager) follow(t transcript.Task, w Worker) {
	m.mu.Lock()
	base := m.base
	if base == nil {
		base = context.Background()
	}
	ctx, cancel := context.WithCancel(base)
	m.follows[t.ID] = cancel
	m.wg.Add(1)
	m.mu.Unlock()
	go func() {
		defer m.wg.Done()
		defer func() {
			m.mu.Lock()
			delete(m.follows, t.ID)
			m.mu.Unlock()
			cancel()
		}()
		m.poll(ctx, t, w)
		m.endSpan(t.ID, transcript.TaskRunning, "") // still open only when roomd is stopping
	}()
}

func (m *Manager) poll(ctx context.Context, t transcript.Task, w Worker) {
	log := m.o.Log.With("task", t.ID, "agent", t.Agent, "run", t.RunID)
	every := m.o.PollEvery
	if every <= 0 {
		every = 5 * time.Second
	}
	tick := time.NewTicker(every)
	defer tick.Stop()
	seen := "" // the last run status recorded on the task's span
	var deadline <-chan time.Time
	if w.Timeout > 0 {
		d := time.NewTimer(time.Until(t.CreatedAt.Add(w.Timeout)))
		defer d.Stop()
		deadline = d.C
	}
	for {
		select {
		case <-ctx.Done():
			return
		case <-deadline:
			m.stopRun(ctx, w, t.RunID, "stopping a timed-out run")
			m.end(ctx, t, transcript.TaskFailed, fmt.Sprintf("timed out after %v; the agent was stopped", w.Timeout))
			return
		case <-tick.C:
		}
		run, err := w.Runner.Status(ctx, t.RunID)
		if err == nil && run.Status != seen {
			seen = run.Status
			m.pollEvent(t.ID, run.Status, nil)
		} else if err != nil && ctx.Err() == nil {
			m.pollEvent(t.ID, "", err)
		}
		if errors.Is(err, agent.ErrRunNotFound) {
			m.end(ctx, t, transcript.TaskLost, "the agent no longer knows this run (it probably restarted)")
			return
		}
		if err != nil {
			if ctx.Err() == nil {
				log.Debug("task: polling (will retry)", "err", err)
			}
			continue
		}
		if !run.Terminal() {
			continue
		}
		status, result := outcome(run)
		if run.Status == agent.StatusUnknown {
			c, cancel := context.WithTimeout(context.WithoutCancel(ctx), 10*time.Second)
			if err := w.Runner.ResolveUnknown(c, run); err != nil {
				log.Warn("task: resolving a run with an unknown outcome", "err", err)
			}
			cancel()
		}
		m.end(ctx, t, status, result)
		return
	}
}

// needsInputPrefix starts the last line of an agent's report that asks for a
// decision.
const needsInputPrefix = "NEEDS_INPUT:"

// outcome maps an ended agent run to the task's status and result.
func outcome(run agent.Run) (status, result string) {
	switch run.Status {
	case agent.StatusInterrupted, agent.StatusUnknown:
		return transcript.TaskLost, "the agent was interrupted (it restarted) before it finished"
	case agent.StatusCancelled:
		return transcript.TaskFailed, "the agent's run was cancelled"
	}
	reply, err := run.Reply()
	if err != nil {
		msg := strings.TrimSpace(run.Error)
		if msg == "" {
			msg = "the agent failed without a report"
		}
		return transcript.TaskFailed, msg
	}
	text := strings.TrimSpace(run.Output)
	if reply.Silent || text == "" {
		return transcript.TaskCompleted, "(the agent finished without a report)"
	}
	lines := strings.Split(text, "\n")
	last := strings.TrimSpace(lines[len(lines)-1])
	if q, ok := strings.CutPrefix(last, needsInputPrefix); ok {
		report := strings.TrimSpace(strings.Join(lines[:len(lines)-1], "\n"))
		q = strings.TrimSpace(q)
		if report == "" {
			return transcript.TaskNeedsInput, q
		}
		return transcript.TaskNeedsInput, report + "\n\nQuestion: " + q
	}
	if reply.Partial {
		text += "\n\n(The agent stopped before it was done; this is its report so far.)"
	}
	return transcript.TaskCompleted, text
}

// stopRun stops an agent's run, logging a failure.
func (m *Manager) stopRun(ctx context.Context, w Worker, runID, what string) {
	if runID == "" {
		return
	}
	c, cancel := context.WithTimeout(context.WithoutCancel(ctx), 10*time.Second)
	defer cancel()
	if err := w.Runner.Stop(c, runID); err != nil {
		m.o.Log.Warn("task: "+what, "run", runID, "err", err)
	}
}

// end records a task's outcome and, when that ended it, announces the
// notice of a delegate task. An ask task needs none.
func (m *Manager) end(ctx context.Context, t transcript.Task, status, result string) {
	ask := t.Mode == transcript.ModeAsk
	ended, err := m.o.Store.EndTask(context.WithoutCancel(ctx), t.ID, status, result, ask)
	if err != nil {
		m.o.Log.Error("task: recording its end", "task", t.ID, "err", err)
		return
	}
	if !ended {
		return // cancelled meanwhile
	}
	m.endSpan(t.ID, status, result)
	t.Status, t.Result, t.EndedAt = status, result, time.Now()
	m.o.Log.Info("task: ended", "task", t.ID, "mode", t.Mode, "caller", t.Bot, "agent", t.Agent, "status", status,
		"took", time.Since(t.CreatedAt).Round(time.Second), "chars", len(result))
	if !ask {
		m.onEnd(t)
	}
}

// Running returns the tasks running in a room.
func (m *Manager) Running(ctx context.Context, roomID string) []transcript.Task {
	ts, err := m.o.Store.RunningTasks(ctx, roomID)
	if err != nil {
		m.o.Log.Error("task: reading running tasks", "room", roomID, "err", err)
	}
	return ts
}

// Notices renders every notice of the bot's tasks in this room that has not
// reached it yet ("" when none), and returns those tasks, oldest first.
func (m *Manager) Notices(ctx context.Context, roomID, bot string) (string, []transcript.Task) {
	ts, err := m.o.Store.UnnoticedTasks(ctx, roomID, bot)
	if err != nil {
		m.o.Log.Error("task: reading undelivered notices", "room", roomID, "bot", bot, "err", err)
		return "", nil
	}
	blocks := make([]string, len(ts))
	for i, t := range ts {
		blocks[i] = Notice(t, m.o.InlineChars)
	}
	return strings.Join(blocks, "\n\n"), ts
}

// Delivered marks notices as received by their bot (after a run that
// carried them completed).
func (m *Manager) Delivered(ctx context.Context, ids []string) {
	if len(ids) == 0 {
		return
	}
	if err := m.o.Store.MarkNoticed(context.WithoutCancel(ctx), ids); err != nil {
		m.o.Log.Error("task: marking notices delivered", "tasks", ids, "err", err)
	}
}

// Notice renders one task's notice, naming its session so a follow-up
// can continue it. The request, task and result are
// escaped like chat messages, so none of them can close the element or
// pass for a message; the result is cut to inline characters.
func Notice(t transcript.Task, inline int) string {
	var b strings.Builder
	b.WriteString(`<task-notice id="` + contextbuild.EscapeAttr(t.ID) + `" session="` + contextbuild.EscapeAttr(t.SessionID) +
		`" status="` + contextbuild.EscapeAttr(t.Status) + `" source="chat system">` + "\n")
	if t.Request != "" {
		b.WriteString(`<request from="` + contextbuild.EscapeAttr(t.RequestFrom) + `">` + contextbuild.Escape(t.Request) + "</request>\n")
	}
	b.WriteString("<task>" + contextbuild.Escape(t.Task) + "</task>\n")
	res, cut := clip(t.Result, inline)
	if cut {
		b.WriteString(`<result truncated="true">`)
	} else {
		b.WriteString("<result>")
	}
	b.WriteString(contextbuild.Escape(res) + "</result>\n</task-notice>")
	return b.String()
}

// clip cuts s to at most n characters (n <= 0: no limit).
func clip(s string, n int) (string, bool) {
	r := []rune(s)
	if n <= 0 || len(r) <= n {
		return s, false
	}
	return strings.TrimSpace(string(r[:n])) + "…", true
}
