package room

import (
	"context"
	"sync"

	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/trace"

	"github.com/ziliding/hermes-roomd/internal/tracing"
)

// What started a bot turn, as the roomd.turn span's roomd.trigger records it.
const (
	triggerUser    = "user"     // the bot owes the user a reply
	triggerBot     = "bot"      // bot-to-bot continuation
	triggerCheckIn = "check-in" // a quiet room's check-in
	triggerNotice  = "notice"   // a notice turn reporting ended tasks
	triggerExplain = "explain"  // !explain
)

// turnSpan is one bot turn's roomd.turn span. It opens just before the run
// starts and ends once, when the turn's result is posted or dropped, or
// when roomd stops with the run in flight.
type turnSpan struct {
	span trace.Span
	once sync.Once
}

func startTurn(ctx context.Context, roomID, botKey, trigger, sid, input string) (context.Context, *turnSpan) {
	ctx, span := tracing.Tracer().Start(ctx, "roomd.turn", trace.WithAttributes(
		tracing.Kind(tracing.KindChain), attribute.String("roomd.room", roomID), attribute.String("roomd.bot", botKey),
		attribute.String("roomd.trigger", trigger), attribute.String(tracing.SessionID, sid),
		attribute.String(tracing.InputValue, input)))
	return ctx, &turnSpan{span: span}
}

// event adds a named event to the turn (backgrounded, …).
func (t *turnSpan) event(name string) {
	if t != nil {
		t.span.AddEvent(name)
	}
}

// end closes the turn with what it posted ("" for nothing) and its outcome;
// a non-empty failure marks it as an error. Later calls do nothing.
func (t *turnSpan) end(posted string, out outcome, failure string) {
	if t == nil {
		return
	}
	t.once.Do(func() {
		t.span.SetAttributes(attribute.String("roomd.outcome", out.String()))
		if posted != "" {
			t.span.SetAttributes(attribute.String(tracing.OutputValue, posted))
		}
		if failure != "" {
			tracing.Fail(t.span, failure, nil)
		}
		t.span.End()
	})
}

func (o outcome) String() string {
	switch o {
	case spoke:
		return "spoke"
	case backgrounded:
		return "backgrounded"
	}
	return "silent"
}
