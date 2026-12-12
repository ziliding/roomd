package tasks

import (
	"context"

	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/trace"

	"github.com/ziliding/hermes-roomd/internal/tracing"
	"github.com/ziliding/hermes-roomd/internal/transcript"
)

// startSpan opens task t's span: a root span, linked to the span on ctx
// (the delegate tool call) when there is one. That span's ids are also
// recorded as roomd.delegate.trace_id and roomd.delegate.span_id, because
// Phoenix drops span links. A task followed again after a restart gets a
// new span marked roomd.resumed, with neither. The worker's run is started
// under the returned context, so its span is the task's child.
func (m *Manager) startSpan(ctx context.Context, t transcript.Task, input string, resumed bool) context.Context {
	opts := []trace.SpanStartOption{trace.WithNewRoot(), trace.WithAttributes(
		tracing.Kind(tracing.KindAgent),
		attribute.String("roomd.task_id", t.ID), attribute.String("roomd.room", t.RoomID),
		attribute.String("roomd.bot", t.Bot), attribute.String("roomd.worker", t.Worker),
		attribute.String(tracing.SessionID, t.WorkerSID), attribute.String("roomd.follow_up_of", t.FollowUpOf),
		attribute.String(tracing.InputValue, input), attribute.Bool("roomd.resumed", resumed),
	)}
	if l := trace.LinkFromContext(ctx); l.SpanContext.IsValid() && !resumed {
		opts = append(opts, trace.WithLinks(l), trace.WithAttributes(
			attribute.String("roomd.delegate.trace_id", l.SpanContext.TraceID().String()),
			attribute.String("roomd.delegate.span_id", l.SpanContext.SpanID().String())))
	}
	spanCtx, span := tracing.Tracer().Start(context.WithoutCancel(ctx), "task", opts...)
	if t.RunID != "" {
		span.SetAttributes(attribute.String("roomd.run_id", t.RunID))
	}
	m.mu.Lock()
	m.spans[t.ID] = span
	m.mu.Unlock()
	return spanCtx
}

// setSpanRun records the worker's run id on task id's span.
func (m *Manager) setSpanRun(id, runID string) {
	if span := m.span(id); span != nil {
		span.SetAttributes(attribute.String("roomd.run_id", runID))
	}
}

// pollEvent adds a worker.poll event to task id's span.
func (m *Manager) pollEvent(id, status string, err error) {
	span := m.span(id)
	if span == nil {
		return
	}
	attrs := []attribute.KeyValue{attribute.String("roomd.run_status", status)}
	if err != nil {
		attrs = append(attrs, attribute.String("error", err.Error()))
	}
	span.AddEvent("worker.poll", trace.WithAttributes(attrs...))
}

// endSpan ends task id's span with its status and result. failed and lost
// mark the span as an error. A task without an open span is ignored.
func (m *Manager) endSpan(id, status, result string) {
	m.mu.Lock()
	span := m.spans[id]
	delete(m.spans, id)
	m.mu.Unlock()
	if span == nil {
		return
	}
	span.SetAttributes(attribute.String("roomd.task_status", status), attribute.String(tracing.OutputValue, result))
	if status == transcript.TaskFailed || status == transcript.TaskLost {
		tracing.Fail(span, result, nil)
	}
	span.End()
}

func (m *Manager) span(id string) trace.Span {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.spans[id]
}
