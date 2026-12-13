// Package tasks runs the work native bots delegate: each task is one run on
// a worker (a headless agent: a Hermes profile, or a native agent with
// workspace tools), recorded in the tasks table, polled until it ends, and
// reported back to the bot as a notice. Every worker is driven through the
// same Runner interface; the task's worker session id is the session the
// worker keeps its history under (native_messages for a native worker).
//
//   - Delegate starts the worker run and returns at once. The worker's input
//     is the task text and one line naming who asked; nothing else from the
//     chat reaches it. A follow-up (follow_up_of) runs in the session of the
//     task it continues, on that task's worker.
//   - A task ends completed, needs_input (the worker's report ends with a
//     "NEEDS_INPUT: <question>" line), failed (including timed out),
//     cancelled or lost (the worker no longer knows the run, or the task's
//     worker was removed from the config). A native worker's run lives in
//     roomd's process, so after a restart its task becomes lost. Every ending but cancelled leaves
//     a notice for the bot; OnEnd is told so the room can deliver it.
//   - A notice is marked delivered only after a run that carried it
//     completed (Delivered), so a failed run offers it again.
//   - On Start, tasks still running from before a restart are polled again,
//     and notices that never reached their bot are announced again.
//   - A bot sees and cancels only its own tasks.
//   - Each task is a root task span, linked to the span on Delegate's
//     context (the delegate tool call) and carrying that span's ids as
//     roomd.delegate.trace_id and roomd.delegate.span_id. The worker's run
//     span (hermes.run, or native.run with its llm and tool spans) is its
//     child, with a worker.poll event per run status
//     seen. It ends with the task. A task followed again after a restart
//     gets a new span marked roomd.resumed.
package tasks

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"strings"
	"sync"
	"time"

	"go.opentelemetry.io/otel/trace"

	"github.com/ziliding/hermes-roomd/internal/agent"
	"github.com/ziliding/hermes-roomd/internal/contextbuild"
	"github.com/ziliding/hermes-roomd/internal/transcript"
)

// RunMeta is what a bot run knows about the chat that started it. The
// orchestrator puts it on the run's context (WithRunMeta); a native run
// passes it to Delegate.
type RunMeta struct {
	RoomID      string
	BotKey      string
	BotName     string // the bot's display name
	UserName    string // the user's display name
	ReplyTo     string // event id of the message that started the chain ("" for none)
	Request     string // that message's text, as the bot saw it
	RequestFrom string // its sender's display name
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

// Runner starts and follows runs on one worker: agent.Backend without
// steering, which tasks never use (hermes.Client and native.Runner
// implement it).
type Runner interface {
	Start(ctx context.Context, sessionID, instructions, input string, images ...agent.Image) (string, error)
	Status(ctx context.Context, runID string) (agent.Run, error)
	Stop(ctx context.Context, runID string) error
	ResolveUnknown(ctx context.Context, run agent.Run) error
}

// Worker is one configured worker.
type Worker struct {
	Name         string
	Description  string
	Instructions string // sent as each run's instructions
	Timeout      time.Duration
	Runner       Runner
}

// Store keeps the tasks (transcript.Store implements it).
type Store interface {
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
	MaxChars    int // the most result text Result returns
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

// New returns a Manager. Call OnEnd, then Start.
func New(o Options) *Manager {
	if o.Log == nil {
		o.Log = slog.New(slog.DiscardHandler)
	}
	return &Manager{o: o, follows: map[string]context.CancelFunc{}, spans: map[string]trace.Span{}, onEnd: func(transcript.Task) {}}
}

// OnEnd sets the function told about every task that ended with a notice
// due. It must not block.
func (m *Manager) OnEnd(f func(transcript.Task)) { m.onEnd = f }

// Start resumes following the tasks that were running when roomd stopped
// and announces every notice that has not reached its bot. Polling stops
// when ctx ends; Wait waits for it.
func (m *Manager) Start(ctx context.Context) error {
	m.mu.Lock()
	m.base = ctx
	m.mu.Unlock()
	running, err := m.o.Store.RunningTasks(ctx, "")
	if err != nil {
		return fmt.Errorf("reading running tasks: %w", err)
	}
	for _, t := range running {
		w, ok := m.o.Workers[t.Worker]
		switch {
		case !ok:
			m.end(ctx, t, transcript.TaskLost, "the worker "+t.Worker+" is no longer configured")
		case t.RunID == "":
			m.end(ctx, t, transcript.TaskLost, "the task never started: roomd stopped while starting it")
		default:
			m.o.Log.Info("task: following again after a restart", "task", t.ID, "worker", t.Worker, "run", t.RunID)
			m.startSpan(ctx, t, t.Task, true)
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

// Wait blocks until every polling goroutine has returned (after Start's
// context ended).
func (m *Manager) Wait() { m.wg.Wait() }

// Worker returns the configured worker with this name.
func (m *Manager) Worker(name string) (Worker, bool) {
	w, ok := m.o.Workers[name]
	return w, ok
}

// DelegateRequest is one delegate call.
type DelegateRequest struct {
	Task       string
	Worker     string   // "" with one allowed worker, or on a follow-up
	FollowUpOf string   // "" for new work
	Allowed    []string // the bot's workers
	MaxOpen    int      // the bot's max_open_tasks
}

// ToolError is a refusal the bot's model should read and act on.
type ToolError struct{ Msg string }

func (e *ToolError) Error() string { return e.Msg }

func refuse(format string, a ...any) error { return &ToolError{Msg: fmt.Sprintf(format, a...)} }

// Delegate records a task and starts its worker run. A *ToolError explains
// a refusal; other errors are roomd's own.
func (m *Manager) Delegate(ctx context.Context, meta RunMeta, req DelegateRequest) (transcript.Task, error) {
	text := strings.TrimSpace(req.Task)
	if text == "" {
		return transcript.Task{}, refuse("task is empty: say what to do and what to report")
	}
	worker, sid := req.Worker, "task-{id}-"+fmt.Sprint(time.Now().Unix())
	if req.FollowUpOf != "" {
		parent, err := m.own(ctx, meta.BotKey, req.FollowUpOf)
		if err != nil {
			return transcript.Task{}, err
		}
		if parent.Status == transcript.TaskRunning {
			return transcript.Task{}, refuse("task %s is still running; wait for its notice, or cancel it first", parent.ID)
		}
		if worker != "" && worker != parent.Worker {
			return transcript.Task{}, refuse("task %s ran on %s; a follow-up goes to the same worker", parent.ID, parent.Worker)
		}
		worker, sid = parent.Worker, parent.WorkerSID
	}
	if worker == "" {
		if len(req.Allowed) != 1 {
			return transcript.Task{}, refuse("say which worker: one of %s", strings.Join(req.Allowed, ", "))
		}
		worker = req.Allowed[0]
	}
	allowed := false
	for _, a := range req.Allowed {
		allowed = allowed || a == worker
	}
	w, ok := m.o.Workers[worker]
	if !allowed || !ok {
		return transcript.Task{}, refuse("there is no worker %q; use one of %s", worker, strings.Join(req.Allowed, ", "))
	}
	open, err := m.o.Store.CountRunningTasks(ctx, meta.BotKey)
	if err != nil {
		return transcript.Task{}, err
	}
	if req.MaxOpen > 0 && open >= req.MaxOpen {
		return transcript.Task{}, refuse("%d tasks are already running, the most allowed; wait for one to end or cancel one", open)
	}

	t, err := m.o.Store.CreateTask(ctx, transcript.Task{
		RoomID: meta.RoomID, Bot: meta.BotKey, Request: meta.Request, RequestFrom: meta.RequestFrom, ReplyTo: meta.ReplyTo,
		Worker: worker, Task: text, FollowUpOf: req.FollowUpOf, WorkerSID: sid,
	})
	if err != nil {
		return transcript.Task{}, err
	}
	input := text + "\n\n" + requestedBy(meta)
	startCtx, cancel := context.WithTimeout(m.startSpan(ctx, t, input, false), time.Minute)
	defer cancel()
	runID, err := w.Runner.Start(startCtx, t.WorkerSID, w.Instructions, input)
	if err != nil {
		// The bot reads the error in the tool result, so no notice follows.
		if _, e := m.o.Store.EndTask(ctx, t.ID, transcript.TaskFailed, "could not start: "+err.Error(), true); e != nil {
			m.o.Log.Error("task: recording a failed start", "task", t.ID, "err", e)
		}
		m.endSpan(t.ID, transcript.TaskFailed, "could not start: "+err.Error())
		m.o.Log.Warn("task: worker run did not start", "task", t.ID, "worker", worker, "err", err)
		return transcript.Task{}, refuse("the worker could not start the task: %v", err)
	}
	if err := m.o.Store.SetTaskRun(ctx, t.ID, runID); err != nil {
		m.o.Log.Error("task: recording its run", "task", t.ID, "err", err)
	}
	t.RunID = runID
	m.setSpanRun(t.ID, runID)
	m.o.Log.Info("task: delegated", "task", t.ID, "room", t.RoomID, "bot", t.Bot, "worker", worker, "run", runID,
		"session", t.WorkerSID, "follow_up_of", t.FollowUpOf)
	m.follow(t, w)
	return t, nil
}

// requestedBy is the one line of chat context a worker gets.
func requestedBy(meta RunMeta) string {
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

// own returns the bot's task with this id; another bot's task is reported
// as unknown.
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
	Worker    string `json:"worker"`
	Status    string `json:"status"`
	Request   string `json:"request,omitempty"`
	Task      string `json:"task"`
	Result    string `json:"result"`
	Truncated bool   `json:"truncated"`
}

// Result reports one of the bot's tasks, its result cut to MaxChars.
func (m *Manager) Result(ctx context.Context, bot, id string) (ResultView, error) {
	t, err := m.own(ctx, bot, id)
	if err != nil {
		return ResultView{}, err
	}
	res, cut := clip(t.Result, m.o.MaxChars)
	return ResultView{TaskID: t.ID, Worker: t.Worker, Status: t.Status, Request: t.Request, Task: t.Task, Result: res, Truncated: cut}, nil
}

// Cancel stops one of the bot's running tasks. It gets no notice.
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
	if w, ok := m.o.Workers[t.Worker]; ok && t.RunID != "" {
		c, cancel := context.WithTimeout(context.WithoutCancel(ctx), 10*time.Second)
		defer cancel()
		if err := w.Runner.Stop(c, t.RunID); err != nil {
			m.o.Log.Warn("task: stopping the worker run", "task", t.ID, "run", t.RunID, "err", err)
		}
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
	log := m.o.Log.With("task", t.ID, "worker", t.Worker, "run", t.RunID)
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
			c, cancel := context.WithTimeout(context.WithoutCancel(ctx), 10*time.Second)
			if err := w.Runner.Stop(c, t.RunID); err != nil {
				log.Warn("task: stopping a timed-out run", "err", err)
			}
			cancel()
			m.end(ctx, t, transcript.TaskFailed, fmt.Sprintf("timed out after %v; the worker was stopped", w.Timeout))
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
			m.end(ctx, t, transcript.TaskLost, "the worker no longer knows this run (it probably restarted)")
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

// needsInputPrefix starts the last line of a worker report that asks for a
// decision.
const needsInputPrefix = "NEEDS_INPUT:"

// outcome maps an ended worker run to the task's status and result.
func outcome(run agent.Run) (status, result string) {
	switch run.Status {
	case agent.StatusInterrupted, agent.StatusUnknown:
		return transcript.TaskLost, "the worker was interrupted (it restarted) before it finished"
	case agent.StatusCancelled:
		return transcript.TaskFailed, "the worker run was cancelled"
	}
	reply, err := run.Reply()
	if err != nil {
		msg := strings.TrimSpace(run.Error)
		if msg == "" {
			msg = "the worker failed without a report"
		}
		return transcript.TaskFailed, msg
	}
	text := strings.TrimSpace(run.Output)
	if reply.Silent || text == "" {
		return transcript.TaskCompleted, "(the worker finished without a report)"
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
		text += "\n\n(The worker stopped before it was done; this is its report so far.)"
	}
	return transcript.TaskCompleted, text
}

// end records a task's outcome and, when that ended it, announces the
// notice.
func (m *Manager) end(ctx context.Context, t transcript.Task, status, result string) {
	ended, err := m.o.Store.EndTask(context.WithoutCancel(ctx), t.ID, status, result, false)
	if err != nil {
		m.o.Log.Error("task: recording its end", "task", t.ID, "err", err)
		return
	}
	if !ended {
		return // cancelled meanwhile
	}
	m.endSpan(t.ID, status, result)
	t.Status, t.Result, t.EndedAt = status, result, time.Now()
	m.o.Log.Info("task: ended", "task", t.ID, "bot", t.Bot, "worker", t.Worker, "status", status,
		"took", time.Since(t.CreatedAt).Round(time.Second), "chars", len(result))
	m.onEnd(t)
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

// Notice renders one task's notice. The request, task and result are
// escaped like chat messages, so none of them can close the element or
// pass for a message; the result is cut to inline characters.
func Notice(t transcript.Task, inline int) string {
	var b strings.Builder
	b.WriteString(`<task-notice id="` + contextbuild.EscapeAttr(t.ID) + `" status="` + contextbuild.EscapeAttr(t.Status) + `" source="chat system">` + "\n")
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
