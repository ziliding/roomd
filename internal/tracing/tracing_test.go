package tracing_test

import (
	"context"
	"testing"

	"go.opentelemetry.io/otel"

	"github.com/ziliding/hermes-roomd/internal/tracing"
	"github.com/ziliding/hermes-roomd/internal/tracing/tracingtest"
)

// Setup exports to <endpoint>/v1/traces with the key and the Phoenix
// project, and shutdown flushes what is queued.
func TestSetupExportsToCollector(t *testing.T) {
	col := tracingtest.NewCollector(t)
	prev := otel.GetTracerProvider()
	t.Cleanup(func() { otel.SetTracerProvider(prev) })

	shutdown, err := tracing.Setup(context.Background(), tracing.Config{Endpoint: col.URL + "/", Project: "roomd-test", APIKey: "secret"})
	if err != nil {
		t.Fatal(err)
	}
	_, span := tracing.Tracer().Start(context.Background(), "roomd.turn")
	span.SetAttributes(tracing.Kind(tracing.KindChain))
	span.End()
	if err := shutdown(context.Background()); err != nil {
		t.Fatal(err)
	}

	reqs, headers := col.Requests()
	if len(reqs) != 1 {
		t.Fatalf("%d export requests, want 1", len(reqs))
	}
	if got := headers[0].Get("Authorization"); got != "Bearer secret" {
		t.Fatalf("Authorization %q", got)
	}
	rs := reqs[0].ResourceSpans[0]
	project := ""
	for _, kv := range rs.Resource.Attributes {
		if kv.Key == tracing.ProjectName {
			project = kv.Value.GetStringValue()
		}
	}
	if project != "roomd-test" {
		t.Fatalf("project %q", project)
	}
	if got := rs.ScopeSpans[0].Spans[0].Name; got != "roomd.turn" {
		t.Fatalf("span %q", got)
	}
}

func TestMessagesLayout(t *testing.T) {
	kv := tracing.Messages(tracing.LLMOutputMessages, []tracing.Message{{
		Role: "assistant", Content: "on it",
		ToolCalls: []tracing.ToolCall{{ID: "c1", Name: "delegate", Arguments: `{"task":"x"}`}},
	}})
	got := map[string]string{}
	for _, a := range kv {
		got[string(a.Key)] = a.Value.AsString()
	}
	want := map[string]string{
		"llm.output_messages.0.message.role":                                      "assistant",
		"llm.output_messages.0.message.content":                                   "on it",
		"llm.output_messages.0.message.tool_calls.0.tool_call.id":                 "c1",
		"llm.output_messages.0.message.tool_calls.0.tool_call.function.name":      "delegate",
		"llm.output_messages.0.message.tool_calls.0.tool_call.function.arguments": `{"task":"x"}`,
	}
	for k, v := range want {
		if got[k] != v {
			t.Fatalf("%s = %q, want %q (all: %v)", k, got[k], v, got)
		}
	}
}
