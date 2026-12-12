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
	"strings"
	"time"

	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/trace"

	"github.com/ziliding/hermes-roomd/internal/hermes"
	"github.com/ziliding/hermes-roomd/internal/tracing"
)

// Client calls one model on an OpenAI-compatible /chat/completions endpoint.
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
	Role       string         `json:"role"` // system | user | assistant | tool
	Content    string         `json:"content"`
	ToolCalls  []ToolCall     `json:"tool_calls,omitempty"`   // assistant
	ToolCallID string         `json:"tool_call_id,omitempty"` // tool
	Images     []hermes.Image `json:"-"`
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

// Chat sends msgs, offering tools (none: a plain chat call), and returns the
// first choice. Any error means the call produced nothing usable. Each call
// is an llm span: the messages sent (images as one-line notes), the answer,
// the model and the token counts.
func (c *Client) Chat(ctx context.Context, msgs []Message, tools []Tool) (Answer, error) {
	ctx, span := tracing.Tracer().Start(ctx, "llm", trace.WithAttributes(
		tracing.Kind(tracing.KindLLM), attribute.String(tracing.LLMModelName, c.Model)))
	defer span.End()
	in := make([]tracing.Message, len(msgs))
	for i, m := range msgs {
		in[i] = traceMessage(m)
	}
	span.SetAttributes(tracing.Messages(tracing.LLMInputMessages, in)...)
	for i, t := range tools {
		span.SetAttributes(attribute.String(fmt.Sprintf("%s.%d.tool.name", tracing.LLMTools, i), t.Function.Name))
	}
	ans, err := c.chat(ctx, msgs, tools)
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
		return Answer{}, fmt.Errorf("HTTP %d: %s", resp.StatusCode, truncate(strings.TrimSpace(string(raw)), 300))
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
