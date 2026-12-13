// Package agent is the contract between roomd and the backends that run an
// agent's turns (package hermes, package native). It holds only types and
// rules every backend shares, and imports nothing from roomd but silence.
//
//   - A Backend runs one turn per Start: it returns a run id at once and the
//     caller polls Status until the run is terminal. Steer adds input to a
//     running run; Stop cancels it.
//   - A run ends completed, failed, cancelled or interrupted, or becomes
//     unknown when the backend restarted mid-turn and lost its outcome.
//     ResolveUnknown asks the backend to settle an unknown run.
//   - Errors wrap the sentinels below, so callers decide by errors.Is and
//     never by a backend's own error values: ErrNoReply for anything that
//     means "post nothing", ErrRejected and ErrRunNotFound as its special
//     cases, ErrSteerRefused for steer input the run no longer takes.
//   - Reply turns a terminal run into what the room posts: a completed run,
//     or a failed one with text and no error (a partial turn), is a reply;
//     a reply that is only a silence marker is silent.
package agent

import (
	"context"
	"errors"
	"fmt"
	"strings"

	"github.com/ziliding/hermes-roomd/internal/silence"
)

// Backend runs an agent's turns. hermes.Client and native.Runner implement it.
type Backend interface {
	// Start begins a run in the session sessionID with instructions as its
	// ephemeral system prompt and input (plus images) as the new user
	// message, and returns the run's id without waiting for it.
	Start(ctx context.Context, sessionID, instructions, input string, images ...Image) (string, error)
	// Status reports the run's current state.
	Status(ctx context.Context, runID string) (Run, error)
	// Steer adds text to a running run's input.
	Steer(ctx context.Context, runID, text string) error
	// Stop cancels a running run.
	Stop(ctx context.Context, runID string) error
	// ResolveUnknown asks the backend to settle a run reported unknown.
	ResolveUnknown(ctx context.Context, run Run) error
}

// Run statuses. completed, failed, cancelled and interrupted are terminal;
// unknown means the run's owner restarted mid-turn and its outcome is lost.
const (
	StatusCompleted   = "completed"
	StatusFailed      = "failed"
	StatusCancelled   = "cancelled"
	StatusInterrupted = "interrupted"
	StatusUnknown     = "unknown"
)

// Run is the pollable state of one run.
type Run struct {
	ID     string
	Status string
	Output string // the final answer (also on a partial run)
	Error  string // set on a hard failure
	// Partial: the turn ended unfinished (cut short, or out of its iteration
	// budget). Such a run is failed, with output and no error, or completed
	// with Partial set.
	Partial bool
	// TurnExitReason is the backend's own word for why the turn ended ("" if
	// it gives none), for logs.
	TurnExitReason string
	// PendingSteer is steer text the run never consumed ("" when every
	// steer reached the model). Several are joined with newlines.
	PendingSteer string
	// AdmissionID and ExecutionGeneration identify an unknown run for
	// ResolveUnknown (Hermes sets them; other backends leave them empty).
	AdmissionID         string
	ExecutionGeneration int64
}

// Terminal reports whether the run has ended (unknown counts: its outcome
// is lost and it will never complete on its own).
func (r Run) Terminal() bool {
	switch r.Status {
	case StatusCompleted, StatusFailed, StatusCancelled, StatusInterrupted, StatusUnknown:
		return true
	}
	return false
}

// Reply is the outcome of a run that produced something postable or an
// intentional silence.
type Reply struct {
	Text    string // trimmed; "" when Silent
	Silent  bool   // only a silence marker (or empty): post nothing, no turn
	Partial bool   // an unfinished turn's text, still posted
}

// Reply maps a terminal run to its reply. A completed run, or a failed one
// that still produced text and no error (a partial turn), is a reply;
// anything else wraps ErrNoReply.
func (r Run) Reply() (Reply, error) {
	partial := r.Status == StatusFailed && r.Error == "" && strings.TrimSpace(r.Output) != ""
	if r.Status != StatusCompleted && !partial {
		msg := r.Status
		if r.Error != "" {
			msg += ": " + r.Error
		}
		return Reply{}, fmt.Errorf("%w: run %s", ErrNoReply, msg)
	}
	text := strings.TrimSpace(r.Output)
	if silence.Is(text) {
		return Reply{Silent: true}, nil
	}
	return Reply{Text: text, Partial: partial || r.Partial}, nil
}

// ErrNoReply wraps every failure that means "post nothing": a failed,
// cancelled, interrupted or lost run, transport errors, exhausted retries.
var ErrNoReply = errors.New("no reply")

// ErrRejected means the backend refused the request itself, so sending it
// again unchanged won't help (for example, images to a model without vision).
var ErrRejected = fmt.Errorf("%w: request rejected", ErrNoReply)

// ErrRunNotFound means the backend no longer knows the run: its outcome is
// lost. Other polling errors are transient.
var ErrRunNotFound = fmt.Errorf("%w: run not found", ErrNoReply)

// ErrSteerRefused means the run no longer accepts steer input (it finished,
// is stopping, is not running yet, or its backend takes no steering).
var ErrSteerRefused = errors.New("steer refused")

// Image is a picture attached to a run's input. Label is a line of text put
// right before it (who posted it, its name), so the model can refer to it.
type Image struct {
	Label string
	MIME  string
	Data  []byte
}

// ToolSpec describes one tool a native agent offers its model: the name the
// model calls, what it reads about the tool, and the JSON schema of its
// arguments. Packages that implement tools (internal/tools) describe them
// with it, so the native backend needs none of their code.
type ToolSpec struct {
	Name        string
	Description string
	Parameters  map[string]any
}
