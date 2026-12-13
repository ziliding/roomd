package tasks

import (
	"context"
	"testing"

	"go.opentelemetry.io/otel/codes"

	"github.com/ziliding/hermes-roomd/internal/tracing"
	"github.com/ziliding/hermes-roomd/internal/tracing/tracingtest"
	"github.com/ziliding/hermes-roomd/internal/transcript"
)

// A delegate task is a root span linked to the delegate tool span; the agent's
// hermes.run is its child, and the span ends with the task's status and
// result, with a worker.poll event per run status seen.
func TestTaskSpanIsLinkedToTheToolCall(t *testing.T) {
	rec := tracingtest.Record(t)
	f := newFixture(t, nil, completeWith("Restarted it."))
	ctx, tool := tracing.Tracer().Start(context.Background(), "tool")
	task, err := f.m.Delegate(ctx, meta, DelegateRequest{Task: "restart it", Allowed: []string{"general"}})
	if err != nil {
		t.Fatal(err)
	}
	tool.End()
	f.waitEnd(t, task.ID)

	span := tracingtest.WaitNamed(t, rec, "task", 1)[0]
	if span.Parent().IsValid() {
		t.Fatal("the task span has a parent; it must be a root")
	}
	if links := span.Links(); len(links) != 1 || links[0].SpanContext.SpanID() != tool.SpanContext().SpanID() {
		t.Fatalf("links %+v, want one to the tool span", links)
	}
	// The same ids as attributes, for collectors that drop links (Phoenix).
	if tracingtest.Attr(span, "roomd.delegate.trace_id") != tool.SpanContext().TraceID().String() ||
		tracingtest.Attr(span, "roomd.delegate.span_id") != tool.SpanContext().SpanID().String() {
		t.Fatalf("delegate ids %v", span.Attributes())
	}
	sess, _ := f.store.GetSession(context.Background(), task.SessionID)
	if tracingtest.Attr(span, "roomd.task_id") != task.ID || tracingtest.Attr(span, "roomd.agent") != "general" ||
		tracingtest.Attr(span, "roomd.session_id") != task.SessionID || tracingtest.Attr(span, "roomd.depth") != "2" ||
		tracingtest.Attr(span, "roomd.mode") != transcript.ModeDelegate ||
		tracingtest.Attr(span, tracing.SessionID) != sess.BackendSID || tracingtest.Attr(span, "roomd.task_status") != transcript.TaskCompleted ||
		tracingtest.Attr(span, tracing.OutputValue) != "Restarted it." || tracingtest.Attr(span, "roomd.run_id") != task.RunID {
		t.Fatalf("task span attributes %v", span.Attributes())
	}
	if ev := span.Events(); len(ev) == 0 || ev[len(ev)-1].Name != "worker.poll" {
		t.Fatalf("events %+v", ev)
	}
	run := tracingtest.WaitNamed(t, rec, "hermes.run", 1)[0]
	if run.Parent().SpanID() != span.SpanContext().SpanID() {
		t.Fatal("the worker's hermes.run is not a child of the task span")
	}
}

func TestTaskSpanEndsOnCancelAndFailure(t *testing.T) {
	rec := tracingtest.Record(t)
	f := newFixture(t, nil, nil)
	task := f.delegate(t, DelegateRequest{Task: "slow"})
	if err := f.m.Cancel(context.Background(), "eve", task.ID); err != nil {
		t.Fatal(err)
	}
	span := tracingtest.WaitNamed(t, rec, "task", 1)[0]
	if tracingtest.Attr(span, "roomd.task_status") != transcript.TaskCancelled || span.Status().Code == codes.Error {
		t.Fatalf("cancelled task span %v %v", span.Attributes(), span.Status())
	}

	failed := f.delegate(t, DelegateRequest{Task: "break"})
	f.srv.Finish(failed.RunID, "failed", "disk full", true)
	f.waitEnd(t, failed.ID)
	spans := tracingtest.WaitNamed(t, rec, "task", 2)
	if s := spans[1]; tracingtest.Attr(s, "roomd.task_status") != transcript.TaskFailed || s.Status().Code != codes.Error ||
		s.Status().Description != "disk full" {
		t.Fatalf("failed task span %v %v", s.Attributes(), s.Status())
	}
}

// An ask task's span is a child of the ask tool span, in the caller's
// trace, with no link.
func TestAskTaskSpanIsAChildOfTheToolCall(t *testing.T) {
	rec := tracingtest.Record(t)
	f := newFixture(t, nil, completeWith("Done."))
	ctx, tool := tracing.Tracer().Start(context.Background(), "tool")
	res, err := f.m.Ask(WithDepth(ctx, 2), meta, DelegateRequest{Task: "do it", Allowed: []string{"general"}})
	tool.End()
	if err != nil || res.Status != transcript.TaskCompleted {
		t.Fatalf("ask %+v, %v", res, err)
	}
	span := tracingtest.WaitNamed(t, rec, "task", 1)[0]
	if span.Parent().SpanID() != tool.SpanContext().SpanID() || len(span.Links()) != 0 {
		t.Fatalf("parent %v, links %v: want a child of the tool span", span.Parent(), span.Links())
	}
	if tracingtest.Attr(span, "roomd.mode") != transcript.ModeAsk || tracingtest.Attr(span, "roomd.depth") != "3" ||
		tracingtest.Attr(span, "roomd.session_id") != res.Session || tracingtest.Attr(span, "roomd.delegate.span_id") != "" {
		t.Fatalf("ask task span attributes %v", span.Attributes())
	}
}
