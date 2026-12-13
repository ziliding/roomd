// Package native is the backend of an agent that roomd runs itself: it
// calls a model directly, builds the system message and keeps the session
// history, in place of a Hermes profile.
//
// Runner implements agent.Backend, so a native agent is driven exactly like
// a Hermes one: Start returns a run id at once, the run goes on in a
// goroutine, and Status reports it until it ends. A seated agent's runs
// come from the room; a headless agent's runs are tasks (internal/tasks).
// A seated agent that other agents delegate to has a second Runner for its
// tasks (SeatedTask), apart from its room Runner.
//
//   - The system message is the prompt (a seated agent's persona), a blank
//     line, the instructions Start receives (the room's rules for a seated
//     agent's room runs, instructions_file for a task run) and then one
//     fixed block: for a task run the task block (headless), followed for a
//     seated agent by the part that keeps the task apart from its rooms
//     (seatedTask); for a seated agent's room runs with delegate or ask the
//     harness block that explains them. All of it is
//     fixed per agent and room, as is the tool list, so every call starts
//     with the same bytes and the endpoint's prefix cache stays warm.
//   - An agent is offered the delegation tools its config lists (delegate,
//     ask, get_delegate_result, cancel_delegate; see internal/tasks), with
//     the agents it may name. An ask call waits for the task inside the
//     tool call. An agent with a Workspace is offered its tools too
//     (internal/tools: read, write, edit, bash, fetch, search). A run calls the model, runs
//     the tool calls it asks for, and calls it again, at most MaxToolRounds
//     times in all. If the
//     last allowed answer still asks for tools, its text is the reply
//     (marked partial), or the run fails when it has none.
//   - A session's history is stored only when its run completes: the user
//     message (images replaced by a one-line note each), every assistant
//     message with its tool calls, every tool result, and the reply. A
//     failed or stopped run stores nothing, so the orchestrator offers the
//     same input again next time. Tasks it delegated keep running.
//   - With Vision off, a run with images is refused with agent.ErrRejected;
//     the orchestrator then retries it with the images as notes.
//   - Steering is always refused. Runs live in this process only: a run id
//     carries the Runner's start time, so after a restart Status reports
//     every earlier run as not found (agent.ErrRunNotFound), and a task that
//     was following one becomes lost.
//   - A run calls its model through Model: Client for a provider with
//     api: chat (/chat/completions), ResponsesClient for api: responses
//     (the Responses API, with an API key or a ChatGPT sign-in kept in a
//     token file, ChatGPTAuth). The session history is stored in one shape,
//     the chat messages, so either client continues any session. With a
//     fallback configured, Model is a Fallback: a call that fails with a
//     rate limit or an authentication error goes once to the fallback
//     provider and model, and the next call tries the primary again.
//   - A run is a native.run span under the span on Start's context, with
//     one llm span per model call and one tool span per tool call (see
//     internal/tracing); a call sent to a fallback records roomd.fallback=true
//     on its llm span. Delegate links its task to the tool span; an ask
//     task's span is the tool span's child.
//   - ResponsesClient.WebSearch is the search tool's chatgpt backend: one
//     Responses call with the hosted web_search tool and the query as the
//     only user message, apart from any session. Its results are the
//     answer's citations, then the other sources the search found.
package native

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"strconv"
	"strings"
	"sync"
	"time"

	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/trace"

	"github.com/ziliding/hermes-roomd/internal/agent"
	"github.com/ziliding/hermes-roomd/internal/tasks"
	"github.com/ziliding/hermes-roomd/internal/tracing"
	"github.com/ziliding/hermes-roomd/internal/transcript"
)

// StatusRunning is the status of a run that has not ended.
const StatusRunning = "running"

// KeepEnded is how long an ended run stays available to Status.
const KeepEnded = 10 * time.Minute

// History stores session messages (transcript.Store implements it).
type History interface {
	NativeHistory(ctx context.Context, sessionID string) ([]transcript.NativeMessage, error)
	AppendNative(ctx context.Context, sessionID string, msgs []transcript.NativeMessage, maxMessages, dropTo int) error
}

// Options configure a Runner.
type Options struct {
	Client      Model // Client, ResponsesClient or Fallback
	History     History
	Persona     string // the start of the system message
	Vision      bool   // images are attached to the model call
	MaxMessages int    // see transcript.Store.AppendNative
	DropTo      int
	Log         *slog.Logger

	// Bot is the agent's name; its tasks are filed under it.
	Bot string
	// UserName fills {{user}} in the harness block.
	UserName string
	// DelegationTools are the delegation tools the agent is offered
	// (delegate, ask, get_delegate_result, cancel_delegate); Delegates the
	// agents its delegate and ask calls may name. Either empty, or Tasks
	// nil: no delegation tools.
	DelegationTools []string
	Delegates       []AgentInfo
	Tasks           Tasks
	MaxToolRounds   int // model calls per run, tool rounds included (default 4)
	MaxOpenTasks    int // running tasks per caller (0: no limit)

	// Workspace is the agent's workspace tools (nil: none).
	Workspace Workspace
	// Headless: the agent has no seat and runs tasks; its system message
	// ends with the task block instead of the delegation harness.
	Headless bool
	// SeatedTask: this Runner runs the tasks delegated to a seated agent.
	// Its system message ends with the task block and the seated task part
	// instead of the delegation harness. The caller leaves delegate out of
	// DelegationTools: a task run has no later turn to receive a notice.
	SeatedTask bool
}

// Workspace runs tools that act outside roomd (tools.Set implements it).
type Workspace interface {
	Specs() []agent.ToolSpec
	Has(name string) bool
	// Call runs one call; an error's message is for the model.
	Call(ctx context.Context, name, arguments string) (string, error)
}

// DefaultMaxToolRounds is MaxToolRounds when it is left 0.
const DefaultMaxToolRounds = 4

var _ agent.Backend = (*Runner)(nil)

// Runner runs one native bot's turns.
type Runner struct {
	o          Options
	tools      []Tool   // nil: a plain chat bot
	delegation []string // the delegation tools offered
	harness    string   // "" without a fixed block

	mu   sync.Mutex
	runs map[string]*run
	boot string // the Runner's start time, in every run id
	next int64
}

type run struct {
	state  agent.Run
	cancel context.CancelFunc
	ended  time.Time
}

// New returns a Runner.
func New(o Options) *Runner {
	if o.Log == nil {
		o.Log = slog.New(slog.DiscardHandler)
	}
	if o.MaxToolRounds <= 0 {
		o.MaxToolRounds = DefaultMaxToolRounds
	}
	r := &Runner{o: o, runs: map[string]*run{}, boot: strconv.FormatInt(time.Now().UnixNano(), 36)}
	if len(o.Delegates) > 0 && o.Tasks != nil {
		r.tools = toolSchemas(o.Delegates, o.DelegationTools)
		for _, t := range r.tools {
			r.delegation = append(r.delegation, t.Function.Name)
		}
		r.harness = harnessFor(o.DelegationTools, o.UserName)
	}
	if o.Workspace != nil {
		for _, s := range o.Workspace.Specs() {
			r.tools = append(r.tools, Tool{Type: "function",
				Function: ToolFunction{Name: s.Name, Description: s.Description, Parameters: s.Parameters}})
		}
	}
	switch {
	case o.SeatedTask:
		r.harness = headless + "\n\n" + seatedTask
	case o.Headless:
		r.harness = headless
	}
	return r
}

// System is the system message for a run with these instructions.
func (r *Runner) System(instructions string) string {
	s := r.o.Persona + "\n\n" + instructions
	if r.harness != "" {
		s += "\n\n" + r.harness
	}
	return s
}

// Tools is the tool list offered on every call (nil: none).
func (r *Runner) Tools() []Tool { return r.tools }

// Start begins a run on sessionID and returns its id at once.
func (r *Runner) Start(ctx context.Context, sessionID, instructions, input string, images ...agent.Image) (string, error) {
	if len(images) > 0 && !r.o.Vision {
		return "", fmt.Errorf("%w: this model is configured without vision", agent.ErrRejected)
	}
	runCtx, cancel := context.WithCancel(context.WithoutCancel(ctx))
	r.mu.Lock()
	r.sweep()
	r.next++
	id := fmt.Sprintf("native-%s-%d", r.boot, r.next)
	r.runs[id] = &run{state: agent.Run{ID: id, Status: StatusRunning}, cancel: cancel}
	r.mu.Unlock()
	go r.execute(runCtx, id, sessionID, r.System(instructions), input, images)
	return id, nil
}

func (r *Runner) execute(ctx context.Context, id, sessionID, system, input string, images []agent.Image) {
	log := r.o.Log.With("run", id, "session", sessionID)
	ctx, span := tracing.Tracer().Start(ctx, "native.run", trace.WithAttributes(
		tracing.Kind(tracing.KindAgent), attribute.String(tracing.SessionID, sessionID),
		attribute.String("roomd.run_id", id), attribute.String("roomd.bot", r.o.Bot),
		attribute.String(tracing.InputValue, withImageNotes(input, images))))
	rounds := 0
	defer func() { r.endSpan(span, id, rounds) }()
	ctx = withSession(ctx, sessionID)
	meta, haveMeta := tasks.MetaFrom(ctx)
	stored, err := r.o.History.NativeHistory(ctx, sessionID)
	if err != nil {
		r.fail(ctx, id, fmt.Errorf("loading history: %w", err))
		return
	}
	msgs := make([]Message, 0, len(stored)+2)
	msgs = append(msgs, Message{Role: "system", Content: system})
	for _, s := range stored {
		var m Message
		if err := json.Unmarshal([]byte(s.Body), &m); err != nil {
			r.fail(ctx, id, fmt.Errorf("history message of %s: %w", sessionID, err))
			return
		}
		msgs = append(msgs, m)
	}
	msgs = append(msgs, Message{Role: "user", Content: input, Images: images})
	// What this run adds to the session, in the form it is stored.
	added := []Message{{Role: "user", Content: withImageNotes(input, images)}}

	start := time.Now()
	var ans Answer
	for round := 1; ; round++ {
		rounds = round
		ans, err = r.o.Client.Chat(ctx, msgs, r.tools)
		if err != nil {
			r.fail(ctx, id, err)
			return
		}
		log.Info("native: model answered", "round", round, "history", len(stored), "chars", len(ans.Content),
			"tool_calls", len(ans.ToolCalls), "finish", ans.FinishReason, "took", time.Since(start).Round(time.Millisecond))
		if len(ans.ToolCalls) == 0 || r.tools == nil {
			break
		}
		if round >= r.o.MaxToolRounds {
			if ans.Content == "" {
				r.fail(ctx, id, fmt.Errorf("tool rounds exhausted (%d model calls)", round))
				return
			}
			log.Warn("native: tool rounds exhausted; the reply is the last answer's text", "rounds", round)
			ans.FinishReason = "length" // a partial reply
			break
		}
		asked := Message{Role: "assistant", Content: ans.Content, ToolCalls: ans.ToolCalls}
		msgs, added = append(msgs, asked), append(added, asked)
		for _, call := range ans.ToolCalls {
			if ctx.Err() != nil {
				return // stopped: Stop has set the status
			}
			out := r.tracedTool(ctx, meta, haveMeta, call)
			log.Info("native: tool call", "tool", call.Function.Name, "args", call.Function.Arguments, "result", out)
			res := Message{Role: "tool", Content: out, ToolCallID: call.ID}
			msgs, added = append(msgs, res), append(added, res)
		}
	}
	added = append(added, Message{Role: "assistant", Content: ans.Content})

	rows := make([]transcript.NativeMessage, 0, len(added))
	for _, m := range added {
		body, err := json.Marshal(m)
		if err != nil {
			r.fail(ctx, id, err)
			return
		}
		rows = append(rows, transcript.NativeMessage{Role: m.Role, Body: string(body)})
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	if ctx.Err() != nil {
		return // stopped: Stop has set the status, and nothing is stored
	}
	if err := r.o.History.AppendNative(ctx, sessionID, rows, r.o.MaxMessages, r.o.DropTo); err != nil {
		r.endLocked(id, agent.Run{Status: agent.StatusFailed, Error: "storing history: " + err.Error()})
		return
	}
	r.endLocked(id, agent.Run{Status: agent.StatusCompleted, Output: ans.Content, Partial: ans.FinishReason == "length"})
}

// tracedTool runs callTool inside a tool span. Delegate links the task it
// starts to this span.
func (r *Runner) tracedTool(ctx context.Context, meta tasks.RunMeta, haveMeta bool, call ToolCall) string {
	ctx, span := tracing.Tracer().Start(ctx, "tool", trace.WithAttributes(
		tracing.Kind(tracing.KindTool), attribute.String(tracing.ToolName, call.Function.Name),
		attribute.String(tracing.ToolCallID, call.ID), attribute.String(tracing.InputValue, call.Function.Arguments)))
	defer span.End()
	out := r.callTool(ctx, meta, haveMeta, call)
	span.SetAttributes(attribute.String(tracing.OutputValue, out))
	if strings.HasPrefix(out, `{"error"`) {
		tracing.Fail(span, "the tool refused the call", nil)
	}
	return out
}

// endSpan ends a run's native.run span with the run's outcome.
func (r *Runner) endSpan(span trace.Span, id string, rounds int) {
	r.mu.Lock()
	st := r.runs[id].state
	r.mu.Unlock()
	span.SetAttributes(attribute.Int("native.rounds", rounds), attribute.String("roomd.run_status", st.Status))
	switch st.Status {
	case agent.StatusCompleted:
		span.SetAttributes(attribute.String(tracing.OutputValue, st.Output), attribute.Bool("roomd.partial", st.Partial))
	case agent.StatusFailed:
		tracing.Fail(span, st.Error, nil)
	}
	span.End()
}

// withImageNotes is the stored form of a user message: its text and one
// line per image it carried.
func withImageNotes(input string, images []agent.Image) string {
	if len(images) == 0 {
		return input
	}
	var b strings.Builder
	b.WriteString(input)
	for _, img := range images {
		label := strings.TrimSuffix(strings.TrimSpace(img.Label), ":")
		if label == "" {
			label = "an image"
		}
		b.WriteString("\n[" + label + " was attached here; it is not kept in the history]")
	}
	return b.String()
}

func (r *Runner) fail(ctx context.Context, id string, err error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if ctx.Err() != nil {
		return // stopped
	}
	r.o.Log.Warn("native: run failed", "run", id, "err", err)
	r.endLocked(id, agent.Run{Status: agent.StatusFailed, Error: err.Error()})
}

func (r *Runner) endLocked(id string, st agent.Run) {
	rn, ok := r.runs[id]
	if !ok || rn.state.Status != StatusRunning {
		return
	}
	st.ID = id
	rn.state = st
	rn.ended = time.Now()
	rn.cancel()
}

// sweep forgets runs that ended more than KeepEnded ago.
func (r *Runner) sweep() {
	for id, rn := range r.runs {
		if !rn.ended.IsZero() && time.Since(rn.ended) > KeepEnded {
			delete(r.runs, id)
		}
	}
}

// Status reports a run: running, then completed, failed or cancelled.
func (r *Runner) Status(_ context.Context, runID string) (agent.Run, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	rn, ok := r.runs[runID]
	if !ok {
		return agent.Run{}, fmt.Errorf("%w: %s", agent.ErrRunNotFound, runID)
	}
	return rn.state, nil
}

// Steer is always refused.
func (r *Runner) Steer(context.Context, string, string) error {
	return fmt.Errorf("%w: native runs take no steering", agent.ErrSteerRefused)
}

// Stop cancels a running run; it ends cancelled and stores nothing.
func (r *Runner) Stop(_ context.Context, runID string) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	rn, ok := r.runs[runID]
	if !ok {
		return fmt.Errorf("%w: %s", agent.ErrRunNotFound, runID)
	}
	if rn.state.Status == StatusRunning {
		rn.cancel() // before endLocked, so the run's goroutine sees it stopped
		r.endLocked(runID, agent.Run{Status: agent.StatusCancelled})
	}
	return nil
}

// ResolveUnknown is never needed: no native run is ever unknown.
func (r *Runner) ResolveUnknown(context.Context, agent.Run) error {
	return errors.New("native runs are never unknown")
}
