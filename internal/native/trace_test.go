package native

import (
	"context"
	"testing"

	"github.com/ziliding/hermes-roomd/internal/agent"
	"github.com/ziliding/hermes-roomd/internal/native/nativetest"
	"github.com/ziliding/hermes-roomd/internal/tasks"
	"github.com/ziliding/hermes-roomd/internal/tracing"
	"github.com/ziliding/hermes-roomd/internal/tracing/tracingtest"
)

// A run with one delegate call is native.run > llm, tool, llm, under the
// span on the Start context; the llm spans carry the model, the messages
// and the token counts, and the tool span the call and its result.
func TestRunSpans(t *testing.T) {
	rec := tracingtest.Record(t)
	srv := nativetest.New(t)
	srv.Handle = func(n int, r nativetest.Request) nativetest.Reply {
		if n == 1 {
			return nativetest.Reply{ToolCalls: []nativetest.ToolCall{{ID: "c1", Name: "delegate", Arguments: `{"task":"check it"}`}},
				PromptTokens: 100, CompletionTokens: 7}
		}
		return nativetest.Reply{Content: "On it.", PromptTokens: 130, CompletionTokens: 3}
	}
	r, _ := newRunner(t, srv, withTools(&fakeTasks{}, AgentInfo{Name: "general"}))
	ctx, turn := tracing.Tracer().Start(context.Background(), "roomd.turn")
	ctx = tasks.WithRunMeta(ctx, tasks.RunMeta{RoomID: "!r", BotKey: "eve"})
	id, err := r.Start(ctx, "s1", "rules", "check it please")
	if err != nil {
		t.Fatal(err)
	}
	if st := wait(t, r, id); st.Status != agent.StatusCompleted {
		t.Fatalf("run %+v", st)
	}
	turn.End()

	run := tracingtest.WaitNamed(t, rec, "native.run", 1)[0]
	if run.Parent().SpanID() != turn.SpanContext().SpanID() {
		t.Fatal("native.run is not a child of the turn")
	}
	if tracingtest.Attr(run, tracing.SessionID) != "s1" || tracingtest.Attr(run, tracing.OutputValue) != "On it." ||
		tracingtest.Attr(run, "native.rounds") != "2" || tracingtest.Attr(run, tracing.SpanKind) != tracing.KindAgent {
		t.Fatalf("native.run attributes %v", run.Attributes())
	}
	llms, tools := tracingtest.Named(rec, "llm"), tracingtest.Named(rec, "tool")
	if len(llms) != 2 || len(tools) != 1 {
		t.Fatalf("%d llm and %d tool spans", len(llms), len(tools))
	}
	for _, s := range append(llms, tools...) {
		if s.Parent().SpanID() != run.SpanContext().SpanID() {
			t.Fatalf("%s is not a child of native.run", s.Name())
		}
	}
	first, second := llms[0], llms[1]
	if tracingtest.Attr(first, tracing.LLMModelName) != "flash" || tracingtest.Attr(first, tracing.LLMPromptTokens) != "100" ||
		tracingtest.Attr(first, tracing.LLMTotalTokens) != "107" ||
		tracingtest.Attr(first, "llm.input_messages.1.message.content") != "check it please" ||
		tracingtest.Attr(first, "llm.output_messages.0.message.tool_calls.0.tool_call.function.name") != "delegate" {
		t.Fatalf("first llm span %v", first.Attributes())
	}
	if tracingtest.Attr(second, "llm.input_messages.3.message.role") != "tool" ||
		tracingtest.Attr(second, "llm.output_messages.0.message.content") != "On it." {
		t.Fatalf("second llm span %v", second.Attributes())
	}
	tool := tools[0]
	if tracingtest.Attr(tool, tracing.ToolName) != "delegate" || tracingtest.Attr(tool, tracing.InputValue) != `{"task":"check it"}` ||
		tracingtest.Attr(tool, tracing.OutputValue) != `{"session":"s_1","status":"running","task_id":"t_1"}` {
		t.Fatalf("tool span %v", tool.Attributes())
	}
}
