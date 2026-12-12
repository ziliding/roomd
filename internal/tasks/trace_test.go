package tasks

import (
	"context"
	"testing"

	"go.opentelemetry.io/otel/codes"

	"github.com/ziliding/hermes-roomd/internal/tracing"
	"github.com/ziliding/hermes-roomd/internal/tracing/tracingtest"
	"github.com/ziliding/hermes-roomd/internal/transcript"
)

// A task is a root span linked to the delegate tool span; the worker's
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
	if tracingtest.Attr(span, "roomd.task_id") != task.ID || tracingtest.Attr(span, "roomd.worker") != "general" ||
		tracingtest.Attr(span, tracing.SessionID) != task.WorkerSID || tracingtest.Attr(span, "roomd.task_status") != transcript.TaskCompleted ||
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
