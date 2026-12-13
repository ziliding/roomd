package native

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"regexp"
	"slices"
	"strings"
	"time"

	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/trace"

	"github.com/ziliding/hermes-roomd/internal/agent"
	"github.com/ziliding/hermes-roomd/internal/tracing"
)

// Client calls one model on an OpenAI-compatible /chat/completions endpoint
// (a provider with api: chat).
type Client struct {
	BaseURL     string // including /v1; /chat/completions is appended
	APIKey      string
	Model       string
	Temperature *float64 // omitted from the request when nil
	MaxTokens   int      // omitted from the request when 0
	HTTP        *http.Client
}

// RequestTimeout bounds one model call. The orchestrator's run timeout
// (hermes_timeout) stops the run as a whole.
const RequestTimeout = 5 * time.Minute

// NewClient returns a client with the default request timeout.
func NewClient(baseURL, apiKey, model string) *Client {
	return &Client{BaseURL: baseURL, APIKey: apiKey, Model: model, HTTP: &http.Client{Timeout: RequestTimeout}}
}

// Message is one chat message. Images are sent as image_url parts after
// the text; they are never stored in the session history.
type Message struct {
	Role       string        `json:"role"` // system | user | assistant | tool
	Content    string        `json:"content"`
	ToolCalls  []ToolCall    `json:"tool_calls,omitempty"`   // assistant
	ToolCallID string        `json:"tool_call_id,omitempty"` // tool
	Images     []agent.Image `json:"-"`
}

// ToolCall is one function call the model asked for.
type ToolCall struct {
	ID       string       `json:"id"`
	Type     string       `json:"type"` // function
	Function FunctionCall `json:"function"`
}

// FunctionCall names the function and carries its arguments as JSON text.
type FunctionCall struct {
	Name      string `json:"name"`
	Arguments string `json:"arguments"`
}

// Tool is one function offered to the model.
type Tool struct {
	Type     string       `json:"type"` // function
	Function ToolFunction `json:"function"`
}

// ToolFunction describes a function: its parameters are a JSON schema.
type ToolFunction struct {
	Name        string         `json:"name"`
	Description string         `json:"description,omitempty"`
	Parameters  map[string]any `json:"parameters"`
}

type contentPart struct {
	Type     string    `json:"type"`
	Text     string    `json:"text,omitempty"`
	ImageURL *imageURL `json:"image_url,omitempty"`
}

type imageURL struct {
	URL string `json:"url"`
}

// MarshalJSON sends plain text content, or text and image parts when the
// message carries images (each image preceded by its label).
func (m Message) MarshalJSON() ([]byte, error) {
	if len(m.Images) == 0 {
		type plain Message
		return json.Marshal(plain(m))
	}
	parts := []contentPart{{Type: "text", Text: m.Content}}
	for _, img := range m.Images {
		if img.Label != "" {
			parts = append(parts, contentPart{Type: "text", Text: img.Label})
		}
		url := "data:" + img.MIME + ";base64," + base64.StdEncoding.EncodeToString(img.Data)
		parts = append(parts, contentPart{Type: "image_url", ImageURL: &imageURL{URL: url}})
	}
	return json.Marshal(struct {
		Role    string        `json:"role"`
		Content []contentPart `json:"content"`
	}{m.Role, parts})
}

type chatRequest struct {
	Model       string    `json:"model"`
	Messages    []Message `json:"messages"`
	Tools       []Tool    `json:"tools,omitempty"`
	Temperature *float64  `json:"temperature,omitempty"`
	MaxTokens   int       `json:"max_tokens,omitempty"`
	Stream      bool      `json:"stream"`
}

type chatResponse struct {
	Choices []struct {
		Message struct {
			Content   string     `json:"content"`
			ToolCalls []ToolCall `json:"tool_calls"`
		} `json:"message"`
		FinishReason string `json:"finish_reason"`
	} `json:"choices"`
	Usage Usage `json:"usage"`
}

// Usage is the token count an endpoint reports for one call (zero when it
// reports none).
type Usage struct {
	PromptTokens     int `json:"prompt_tokens"`
	CompletionTokens int `json:"completion_tokens"`
	TotalTokens      int `json:"total_tokens"`
}

// Answer is the model's reply to one call.
type Answer struct {
	Content      string // with any <think>…</think> block removed
	ToolCalls    []ToolCall
	FinishReason string // "length" means max_tokens cut it short
	Usage        Usage
}

var thinkRe = regexp.MustCompile(`(?is)<think>.*?</think>`)

// Model is one model endpoint as a run calls it: Client (api: chat),
// ResponsesClient (api: responses), or a Fallback over two of them.
type Model interface {
	Chat(ctx context.Context, msgs []Message, tools []Tool) (Answer, error)
}

// APIError is a model endpoint's refusal: an HTTP status other than 200, or
// a failure the Responses API reports inside its event stream (Status 0).
type APIError struct {
	Status int
	Code   string // the error code the body names, when it names one
	Msg    string // the body or message, cut to 300 bytes
}

func (e *APIError) Error() string {
	if e.Status == 0 {
		return "model error " + e.Code + ": " + e.Msg
	}
	return fmt.Sprintf("HTTP %d: %s", e.Status, e.Msg)
}

// ErrAuth marks a call that failed before it was sent because the
// provider's credentials could not be had (a ChatGPT token that could not
// be refreshed).
var ErrAuth = errors.New("authentication failed")

// rateLimitCodes are the error codes that mean the account has no quota
// left, whatever the HTTP status.
var rateLimitCodes = []string{"rate_limit_exceeded", "usage_limit_reached", "usage_not_included", "insufficient_quota"}

// Retryable reports whether err is a rate limit (HTTP 429 or a quota error
// code) or an authentication error (HTTP 401 or 403, or ErrAuth): the
// errors on which a Fallback sends the call to its second model.
func Retryable(err error) bool {
	if errors.Is(err, ErrAuth) {
		return true
	}
	var ae *APIError
	if !errors.As(err, &ae) {
		return false
	}
	switch ae.Status {
	case http.StatusTooManyRequests, http.StatusUnauthorized, http.StatusForbidden:
		return true
	}
	return slices.Contains(rateLimitCodes, ae.Code)
}

// apiError reads an error body: an OpenAI-style {"error": {"code", "type",
// "message"}} names its code, anything else is kept as text.
func apiError(status int, raw []byte) *APIError {
	e := &APIError{Status: status, Msg: truncate(strings.TrimSpace(string(raw)), 300)}
	var body struct {
		Error *struct {
			Code    any    `json:"code"`
			Type    string `json:"type"`
			Message string `json:"message"`
		} `json:"error"`
	}
	if json.Unmarshal(raw, &body) == nil && body.Error != nil {
		if c, ok := body.Error.Code.(string); ok && c != "" {
			e.Code = c
		} else {
			e.Code = body.Error.Type
		}
	}
	return e
}

type fallbackKey struct{}

// Chat sends msgs, offering tools (none: a plain chat call), and returns the
// first choice. Any error means the call produced nothing usable. Each call
// is an llm span: the messages sent (images as one-line notes), the answer,
// the model and the token counts.
func (c *Client) Chat(ctx context.Context, msgs []Message, tools []Tool) (Answer, error) {
	return traceCall(ctx, c.Model, msgs, tools, c.chat)
}

// traceCall runs call inside an llm span. A call a Fallback makes to its
// second model records roomd.fallback=true.
func traceCall(ctx context.Context, model string, msgs []Message, tools []Tool,
	call func(context.Context, []Message, []Tool) (Answer, error)) (Answer, error) {
	ctx, span := tracing.Tracer().Start(ctx, "llm", trace.WithAttributes(
		tracing.Kind(tracing.KindLLM), attribute.String(tracing.LLMModelName, model)))
	defer span.End()
	if fb, _ := ctx.Value(fallbackKey{}).(bool); fb {
		span.SetAttributes(attribute.Bool("roomd.fallback", true))
	}
	in := make([]tracing.Message, len(msgs))
	for i, m := range msgs {
		in[i] = traceMessage(m)
	}
	span.SetAttributes(tracing.Messages(tracing.LLMInputMessages, in)...)
	for i, t := range tools {
		span.SetAttributes(attribute.String(fmt.Sprintf("%s.%d.tool.name", tracing.LLMTools, i), t.Function.Name))
	}
	ans, err := call(ctx, msgs, tools)
	if err != nil {
		tracing.Fail(span, "", err)
		return ans, err
	}
	span.SetAttributes(tracing.Messages(tracing.LLMOutputMessages, []tracing.Message{
		traceMessage(Message{Role: "assistant", Content: ans.Content, ToolCalls: ans.ToolCalls})})...)
	span.SetAttributes(attribute.String("llm.finish_reason", ans.FinishReason))
	if u := ans.Usage; u != (Usage{}) {
		span.SetAttributes(
			attribute.Int(tracing.LLMPromptTokens, u.PromptTokens),
			attribute.Int(tracing.LLMCompletionTokens, u.CompletionTokens),
			attribute.Int(tracing.LLMTotalTokens, u.TotalTokens))
	}
	return ans, nil
}

// traceMessage is m as a span records it.
func traceMessage(m Message) tracing.Message {
	t := tracing.Message{Role: m.Role, Content: withImageNotes(m.Content, m.Images), ToolCallID: m.ToolCallID}
	for _, c := range m.ToolCalls {
		t.ToolCalls = append(t.ToolCalls, tracing.ToolCall{ID: c.ID, Name: c.Function.Name, Arguments: c.Function.Arguments})
	}
	return t
}

func (c *Client) chat(ctx context.Context, msgs []Message, tools []Tool) (Answer, error) {
	body, err := json.Marshal(chatRequest{Model: c.Model, Messages: msgs, Tools: tools, Temperature: c.Temperature, MaxTokens: c.MaxTokens})
	if err != nil {
		return Answer{}, err
	}
	url := strings.TrimRight(c.BaseURL, "/") + "/chat/completions"
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, url, bytes.NewReader(body))
	if err != nil {
		return Answer{}, err
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Authorization", "Bearer "+c.APIKey)
	resp, err := c.HTTP.Do(req)
	if err != nil {
		return Answer{}, err
	}
	defer resp.Body.Close()
	raw, err := io.ReadAll(io.LimitReader(resp.Body, 4<<20))
	if err != nil {
		return Answer{}, fmt.Errorf("reading response: %w", err)
	}
	if resp.StatusCode != http.StatusOK {
		return Answer{}, apiError(resp.StatusCode, raw)
	}
	var cr chatResponse
	if err := json.Unmarshal(raw, &cr); err != nil {
		return Answer{}, fmt.Errorf("bad response JSON: %w", err)
	}
	if len(cr.Choices) == 0 {
		return Answer{}, errors.New("no choices in the response")
	}
	ch := cr.Choices[0]
	return Answer{
		Content:   strings.TrimSpace(thinkRe.ReplaceAllString(ch.Message.Content, "")),
		ToolCalls: ch.Message.ToolCalls, FinishReason: ch.FinishReason, Usage: cr.Usage,
	}, nil
}

func truncate(s string, n int) string {
	if len(s) <= n {
		return s
	}
	return s[:n] + "…"
}
