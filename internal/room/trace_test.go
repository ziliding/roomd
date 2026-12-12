package room

import (
	"testing"

	"go.opentelemetry.io/otel/codes"

	"github.com/ziliding/hermes-roomd/internal/tracing"
	"github.com/ziliding/hermes-roomd/internal/tracing/tracingtest"
)

// Each bot turn is a roomd.turn span with its trigger, input and posted
// reply; the Hermes run is its child.
func TestTurnSpans(t *testing.T) {
	rec := tracingtest.Record(t)
	h := newHarness(t, 1, func(bot string, n int) string { return "reply from " + bot })
	h.runOne("@Cleo what's up?")

	turns := tracingtest.WaitNamed(t, rec, "roomd.turn", 2)
	cleo, ada := turns[0], turns[1]
	if tracingtest.Attr(cleo, "roomd.bot") != "cleo" || tracingtest.Attr(cleo, "roomd.trigger") != triggerUser ||
		tracingtest.Attr(cleo, "roomd.outcome") != "spoke" || tracingtest.Attr(cleo, tracing.OutputValue) != "reply from cleo" ||
		tracingtest.Attr(cleo, tracing.SessionID) != SessionID(roomID, "cleo", 1) || tracingtest.Attr(cleo, tracing.InputValue) != h.calls[0].raw {
		t.Fatalf("cleo's turn %v", cleo.Attributes())
	}
	if tracingtest.Attr(ada, "roomd.bot") != "ada" || tracingtest.Attr(ada, "roomd.trigger") != triggerBot {
		t.Fatalf("ada's turn %v", ada.Attributes())
	}
	runs := tracingtest.WaitNamed(t, rec, "hermes.run", 2)
	for i, run := range runs {
		if run.Parent().SpanID() != turns[i].SpanContext().SpanID() || tracingtest.Attr(run, "roomd.run_id") != h.calls[i].run {
			t.Fatalf("hermes.run %d: parent or run id wrong: %v", i, run.Attributes())
		}
	}
}

func TestFailedTurnSpan(t *testing.T) {
	rec := tracingtest.Record(t)
	h := newHarness(t, 0, func(bot string, n int) string { return "ERR" })
	h.runOne("Ada?")
	turn := tracingtest.WaitNamed(t, rec, "roomd.turn", 1)[0]
	if tracingtest.Attr(turn, "roomd.outcome") != "silent" || turn.Status().Code != codes.Error {
		t.Fatalf("failed turn %v %v", turn.Attributes(), turn.Status())
	}
	if run := tracingtest.WaitNamed(t, rec, "hermes.run", 1)[0]; run.Status().Code != codes.Error {
		t.Fatalf("failed hermes.run %v", run.Status())
	}
}
