// Package tracing exports roomd's spans over OTLP/HTTP (to Phoenix, or any
// OTLP collector) and names their attributes the OpenInference way, so
// Phoenix shows inputs, outputs, tool calls and token counts.
//
//   - Every package starts its spans with Tracer(), which uses the global
//     tracer provider. Setup installs an exporting one; without Setup the
//     global provider is OpenTelemetry's no-op, so spans cost nothing.
//   - The span tree of one bot turn is roomd.turn > native.run > llm and
//     tool, or roomd.turn > hermes.run for a Hermes bot. A delegated task
//     is its own root span, task, linked to the tool span of the delegate
//     call that started it; the worker's hermes.run is its child.
//   - Spans carry the whole prompt and reply text: the collector receives
//     the conversations.
//   - Every span carries the resource attribute
//     openinference.project.name, which picks the Phoenix project.
package tracing

import (
	"context"
	"errors"
	"strconv"
	"strings"
	"time"

	"go.opentelemetry.io/otel"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/codes"
	"go.opentelemetry.io/otel/exporters/otlp/otlptrace/otlptracehttp"
	"go.opentelemetry.io/otel/sdk/resource"
	sdktrace "go.opentelemetry.io/otel/sdk/trace"
	"go.opentelemetry.io/otel/trace"
)

// Scope is the instrumentation scope of every roomd span.
const Scope = "github.com/ziliding/hermes-roomd"

// Tracer returns roomd's tracer from the global provider.
func Tracer() trace.Tracer { return otel.Tracer(Scope) }

// Config is where spans go.
type Config struct {
	// Endpoint is the collector's base URL; spans are posted to
	// Endpoint + "/v1/traces" (Phoenix: http://host:6006).
	Endpoint string
	Project  string // openinference.project.name
	APIKey   string // sent as "Authorization: Bearer <key>" when set
	Service  string // service.name (default "roomd")
}

// Setup installs a global tracer provider that batches spans to c.Endpoint.
// shutdown flushes the spans still queued; call it before the process exits.
func Setup(ctx context.Context, c Config) (shutdown func(context.Context) error, err error) {
	if c.Endpoint == "" {
		return nil, errors.New("tracing: no endpoint")
	}
	opts := []otlptracehttp.Option{otlptracehttp.WithEndpointURL(strings.TrimRight(c.Endpoint, "/") + "/v1/traces")}
	if c.APIKey != "" {
		opts = append(opts, otlptracehttp.WithHeaders(map[string]string{"Authorization": "Bearer " + c.APIKey}))
	}
	exp, err := otlptracehttp.New(ctx, opts...)
	if err != nil {
		return nil, err
	}
	service := c.Service
	if service == "" {
		service = "roomd"
	}
	res := resource.NewSchemaless(
		attribute.String("service.name", service),
		attribute.String(ProjectName, c.Project),
	)
	tp := sdktrace.NewTracerProvider(
		sdktrace.WithBatcher(exp, sdktrace.WithBatchTimeout(2*time.Second)),
		sdktrace.WithResource(res),
	)
	otel.SetTracerProvider(tp)
	return tp.Shutdown, nil
}

// OpenInference attribute names and span kinds.
const (
	ProjectName = "openinference.project.name"
	SpanKind    = "openinference.span.kind"

	KindChain = "CHAIN"
	KindAgent = "AGENT"
	KindLLM   = "LLM"
	KindTool  = "TOOL"

	InputValue  = "input.value"
	OutputValue = "output.value"
	SessionID   = "session.id"

	LLMModelName        = "llm.model_name"
	LLMInputMessages    = "llm.input_messages"
	LLMOutputMessages   = "llm.output_messages"
	LLMTools            = "llm.tools"
	LLMPromptTokens     = "llm.token_count.prompt"
	LLMCompletionTokens = "llm.token_count.completion"
	LLMTotalTokens      = "llm.token_count.total"

	ToolName       = "tool.name"
	ToolParameters = "tool.parameters"
	ToolCallID     = "tool_call.id"
)

// Kind is the span kind attribute.
func Kind(k string) attribute.KeyValue { return attribute.String(SpanKind, k) }

// Message is one chat message as an LLM span records it.
type Message struct {
	Role       string
	Content    string
	ToolCallID string // on a tool result
	ToolCalls  []ToolCall
}

// ToolCall is one function call an assistant message asked for.
type ToolCall struct {
	ID        string
	Name      string
	Arguments string // JSON text
}

// Messages flattens msgs under prefix (LLMInputMessages or
// LLMOutputMessages) as OpenInference lays them out:
// <prefix>.<i>.message.role, .content, .tool_call_id and
// .tool_calls.<j>.tool_call.{id,function.name,function.arguments}.
func Messages(prefix string, msgs []Message) []attribute.KeyValue {
	var kv []attribute.KeyValue
	for i, m := range msgs {
		p := prefix + "." + strconv.Itoa(i) + ".message."
		kv = append(kv, attribute.String(p+"role", m.Role), attribute.String(p+"content", m.Content))
		if m.ToolCallID != "" {
			kv = append(kv, attribute.String(p+"tool_call_id", m.ToolCallID))
		}
		for j, c := range m.ToolCalls {
			q := p + "tool_calls." + strconv.Itoa(j) + ".tool_call."
			kv = append(kv,
				attribute.String(q+"id", c.ID),
				attribute.String(q+"function.name", c.Name),
				attribute.String(q+"function.arguments", c.Arguments))
		}
	}
	return kv
}

// Fail marks span as failed with err's text ("" text: msg alone).
func Fail(span trace.Span, msg string, err error) {
	if err != nil {
		span.RecordError(err)
		if msg == "" {
			msg = err.Error()
		}
	}
	span.SetStatus(codes.Error, msg)
}
