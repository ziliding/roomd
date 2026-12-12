// Package native is the backend of a bot that roomd runs itself: it calls
// an OpenAI-compatible model directly, builds the system message and keeps
// the session history, in place of a Hermes profile.
//
// Runner implements the orchestrator's Runner interface, so a native bot is
// driven exactly like a Hermes one: Start returns a run id at once, the run
// goes on in a goroutine, and Status reports it until it ends.
//
//   - The system message is the persona, a blank line, then the
//     instructions the orchestrator passes (the room's rules for this bot).
//     Both are fixed per bot and room, so it is byte-identical on every
//     call and the endpoint's prefix cache stays warm.
//   - A session's history is stored only when its run completes: the user
//     message (images replaced by a one-line note each) and the reply. A
//     failed or stopped run stores nothing, so the orchestrator offers the
//     same input again next time.
//   - With Vision off, a run with images is refused with hermes.ErrRejected;
//     the orchestrator then retries it with the images as notes.
//   - Steering is always refused: a run is one model call. Runs live in this
//     process only, so none is ever unknown after a restart.
package native

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"strings"
	"sync"
	"time"

	"github.com/ziliding/hermes-roomd/internal/hermes"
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
	Client      *Client
	History     History
	Persona     string // the start of the system message
	Vision      bool   // images are attached to the model call
	MaxMessages int    // see transcript.Store.AppendNative
	DropTo      int
	Log         *slog.Logger
}

// Runner runs one native bot's turns.
type Runner struct {
	o Options

	mu   sync.Mutex
	runs map[string]*run
	next int64
}

type run struct {
	state  hermes.Run
	cancel context.CancelFunc
	ended  time.Time
}

// New returns a Runner.
func New(o Options) *Runner {
	if o.Log == nil {
		o.Log = slog.New(slog.DiscardHandler)
	}
	return &Runner{o: o, runs: map[string]*run{}}
}

// System is the system message for a run with these instructions.
func (r *Runner) System(instructions string) string {
	return r.o.Persona + "\n\n" + instructions
}

// Start begins a run on sessionID and returns its id at once.
func (r *Runner) Start(ctx context.Context, sessionID, instructions, input string, images ...hermes.Image) (string, error) {
	if len(images) > 0 && !r.o.Vision {
		return "", fmt.Errorf("%w: this model is configured without vision", hermes.ErrRejected)
	}
	runCtx, cancel := context.WithCancel(context.WithoutCancel(ctx))
	r.mu.Lock()
	r.sweep()
	r.next++
	id := fmt.Sprintf("native-%d", r.next)
	r.runs[id] = &run{state: hermes.Run{ID: id, Status: StatusRunning}, cancel: cancel}
	r.mu.Unlock()
	go r.execute(runCtx, id, sessionID, r.System(instructions), input, images)
	return id, nil
}

func (r *Runner) execute(ctx context.Context, id, sessionID, system, input string, images []hermes.Image) {
	log := r.o.Log.With("run", id, "session", sessionID)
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

	start := time.Now()
	ans, err := r.o.Client.Chat(ctx, msgs)
	if err != nil {
		r.fail(ctx, id, err)
		return
	}
	log.Info("native: model answered", "history", len(stored), "chars", len(ans.Content),
		"finish", ans.FinishReason, "took", time.Since(start).Round(time.Millisecond))

	user, err := json.Marshal(Message{Role: "user", Content: withImageNotes(input, images)})
	if err != nil {
		r.fail(ctx, id, err)
		return
	}
	reply, err := json.Marshal(Message{Role: "assistant", Content: ans.Content})
	if err != nil {
		r.fail(ctx, id, err)
		return
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	if ctx.Err() != nil {
		return // stopped: Stop has set the status, and nothing is stored
	}
	err = r.o.History.AppendNative(ctx, sessionID,
		[]transcript.NativeMessage{{Role: "user", Body: string(user)}, {Role: "assistant", Body: string(reply)}},
		r.o.MaxMessages, r.o.DropTo)
	if err != nil {
		r.endLocked(id, hermes.Run{Status: hermes.StatusFailed, Error: "storing history: " + err.Error()})
		return
	}
	r.endLocked(id, hermes.Run{Status: hermes.StatusCompleted, Output: ans.Content, Partial: ans.FinishReason == "length"})
}

// withImageNotes is the stored form of a user message: its text and one
// line per image it carried.
func withImageNotes(input string, images []hermes.Image) string {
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
	r.endLocked(id, hermes.Run{Status: hermes.StatusFailed, Error: err.Error()})
}

func (r *Runner) endLocked(id string, st hermes.Run) {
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
func (r *Runner) Status(_ context.Context, runID string) (hermes.Run, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	rn, ok := r.runs[runID]
	if !ok {
		return hermes.Run{}, fmt.Errorf("%w: %s", hermes.ErrRunNotFound, runID)
	}
	return rn.state, nil
}

// Steer is always refused.
func (r *Runner) Steer(context.Context, string, string) error {
	return fmt.Errorf("%w: native runs take no steering", hermes.ErrSteerRefused)
}

// Stop cancels a running run; it ends cancelled and stores nothing.
func (r *Runner) Stop(_ context.Context, runID string) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	rn, ok := r.runs[runID]
	if !ok {
		return fmt.Errorf("%w: %s", hermes.ErrRunNotFound, runID)
	}
	if rn.state.Status == StatusRunning {
		rn.cancel() // before endLocked, so the run's goroutine sees it stopped
		r.endLocked(runID, hermes.Run{Status: hermes.StatusCancelled})
	}
	return nil
}

// ResolveUnknown is never needed: no native run is ever unknown.
func (r *Runner) ResolveUnknown(context.Context, hermes.Run) error {
	return errors.New("native runs are never unknown")
}
