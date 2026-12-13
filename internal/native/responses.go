package native

// The request shape and headers follow what the open-source Codex CLI
// (github.com/openai/codex, codex-rs/codex-api) sends to the ChatGPT
// backend; pi (github.com/badlogic/pi-mono) was read as a second reference.
// No code was copied from either.

import (
	"bufio"
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"
)

// ResponsesClient calls one model on the Responses API (a provider with
// api: responses): POST {BaseURL}/responses, streamed, with store false.
// It takes the same messages and tools as Client and stores nothing of its
// own, so a session's history works with either client.
//
//   - The system message is a developer message at the start of the input,
//     so the prefix stays the same from call to call; user messages carry
//     images as input_image parts; an assistant message's tool calls are
//     function_call items and tool results function_call_output items.
//   - The answer is the response's output: the text of its message items
//     and its function calls. Reasoning items are not kept: each call starts
//     from the visible history only.
//   - With Auth, each request carries the ChatGPT access token and account
//     id. A 401 refreshes the token (unless another call has) and the call
//     is sent once more.
//   - The session id a run puts on the context is sent as prompt_cache_key.
type ResponsesClient struct {
	BaseURL     string       // /responses is appended
	APIKey      string       // the bearer token without Auth
	Auth        *ChatGPTAuth // ChatGPT sign-in (auth: chatgpt), or nil
	Model       string
	Temperature *float64 // omitted from the request when nil
	MaxTokens   int      // max_output_tokens; omitted when 0
	HTTP        *http.Client
}

// Originator is the originator header sent with ChatGPT sign-in requests.
const Originator = "roomd"

// NewResponsesClient returns a client with the default request timeout.
func NewResponsesClient(baseURL, apiKey string, auth *ChatGPTAuth, model string) *ResponsesClient {
	return &ResponsesClient{BaseURL: baseURL, APIKey: apiKey, Auth: auth, Model: model, HTTP: &http.Client{Timeout: RequestTimeout}}
}

type sessionKey struct{}

// withSession puts a run's session id on ctx, for prompt_cache_key.
func withSession(ctx context.Context, id string) context.Context {
	return context.WithValue(ctx, sessionKey{}, id)
}

// Chat sends msgs, offering tools, as one llm span (see Client.Chat).
func (c *ResponsesClient) Chat(ctx context.Context, msgs []Message, tools []Tool) (Answer, error) {
	return traceCall(ctx, c.Model, msgs, tools, c.call)
}

type respContent struct {
	Type     string `json:"type"` // input_text | input_image | output_text
	Text     string `json:"text,omitempty"`
	ImageURL string `json:"image_url,omitempty"`
}

type respItem struct {
	Type      string        `json:"type"` // message | function_call | function_call_output
	Role      string        `json:"role,omitempty"`
	Content   []respContent `json:"content,omitempty"`
	CallID    string        `json:"call_id,omitempty"`
	Name      string        `json:"name,omitempty"`
	Arguments string        `json:"arguments,omitempty"`
	Output    *string       `json:"output,omitempty"`
}

type respTool struct {
	Type        string         `json:"type"` // function
	Name        string         `json:"name"`
	Description string         `json:"description,omitempty"`
	Parameters  map[string]any `json:"parameters"`
	Strict      bool           `json:"strict"`
}

type respRequest struct {
	Model             string     `json:"model"`
	Stream            bool       `json:"stream"`
	Input             []respItem `json:"input"`
	Tools             []any      `json:"tools,omitempty"` // respTool, or a hosted tool such as {"type": "web_search"}
	ToolChoice        string     `json:"tool_choice"`
	Include           []string   `json:"include,omitempty"`
	ParallelToolCalls bool       `json:"parallel_tool_calls"`
	Store             bool       `json:"store"`
	Temperature       *float64   `json:"temperature,omitempty"`
	MaxOutputTokens   int        `json:"max_output_tokens,omitempty"`
	PromptCacheKey    string     `json:"prompt_cache_key,omitempty"`
}

// responseInput converts chat messages to Responses input items.
func responseInput(msgs []Message) []respItem {
	items := make([]respItem, 0, len(msgs))
	for _, m := range msgs {
		switch m.Role {
		case "system":
			items = append(items, respItem{Type: "message", Role: "developer", Content: []respContent{{Type: "input_text", Text: m.Content}}})
		case "user":
			parts := []respContent{{Type: "input_text", Text: m.Content}}
			for _, img := range m.Images {
				if img.Label != "" {
					parts = append(parts, respContent{Type: "input_text", Text: img.Label})
				}
				parts = append(parts, respContent{Type: "input_image",
					ImageURL: "data:" + img.MIME + ";base64," + base64.StdEncoding.EncodeToString(img.Data)})
			}
			items = append(items, respItem{Type: "message", Role: "user", Content: parts})
		case "assistant":
			if m.Content != "" {
				items = append(items, respItem{Type: "message", Role: "assistant", Content: []respContent{{Type: "output_text", Text: m.Content}}})
			}
			for _, tc := range m.ToolCalls {
				items = append(items, respItem{Type: "function_call", CallID: tc.ID, Name: tc.Function.Name, Arguments: tc.Function.Arguments})
			}
		case "tool":
			out := m.Content
			items = append(items, respItem{Type: "function_call_output", CallID: m.ToolCallID, Output: &out})
		}
	}
	return items
}

func (c *ResponsesClient) call(ctx context.Context, msgs []Message, tools []Tool) (Answer, error) {
	req := respRequest{Model: c.Model, Stream: true, Input: responseInput(msgs), ToolChoice: "auto",
		ParallelToolCalls: true, Temperature: c.Temperature, MaxOutputTokens: c.MaxTokens}
	req.PromptCacheKey, _ = ctx.Value(sessionKey{}).(string)
	for _, t := range tools {
		req.Tools = append(req.Tools, respTool{Type: "function", Name: t.Function.Name,
			Description: t.Function.Description, Parameters: t.Function.Parameters})
	}
	out, err := c.post(ctx, req)
	if err != nil {
		return Answer{}, err
	}
	return out.answer(), nil
}

// post sends req, refreshing a rejected ChatGPT token once, and returns the
// response object.
func (c *ResponsesClient) post(ctx context.Context, req respRequest) (respOutput, error) {
	body, err := json.Marshal(req)
	if err != nil {
		return respOutput{}, err
	}
	out, token, err := c.send(ctx, body)
	var ae *APIError
	if c.Auth != nil && errors.As(err, &ae) && ae.Status == http.StatusUnauthorized {
		if rerr := c.Auth.Rejected(ctx, token); rerr != nil {
			return respOutput{}, rerr
		}
		out, _, err = c.send(ctx, body)
	}
	return out, err
}

// send posts body once; token is the access token it used ("" without Auth).
func (c *ResponsesClient) send(ctx context.Context, body []byte) (out respOutput, token string, err error) {
	url := strings.TrimRight(c.BaseURL, "/") + "/responses"
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, url, bytes.NewReader(body))
	if err != nil {
		return respOutput{}, "", err
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Accept", "text/event-stream")
	token = c.APIKey
	if c.Auth != nil {
		var account string
		if token, account, err = c.Auth.Token(ctx); err != nil {
			return respOutput{}, "", err
		}
		if account != "" {
			req.Header.Set("ChatGPT-Account-ID", account)
		}
		req.Header.Set("OpenAI-Beta", "responses=experimental")
		req.Header.Set("originator", Originator)
	}
	req.Header.Set("Authorization", "Bearer "+token)
	resp, err := c.HTTP.Do(req)
	if err != nil {
		return respOutput{}, token, err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		raw, _ := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
		return respOutput{}, token, apiError(resp.StatusCode, raw)
	}
	r, err := readResponse(resp)
	return r, token, err
}

// respOutput is a Responses API response object, as far as roomd reads it.
type respOutput struct {
	Status            string    `json:"status"`
	Output            []outItem `json:"output"`
	IncompleteDetails *struct {
		Reason string `json:"reason"`
	} `json:"incomplete_details"`
	Error *respErr `json:"error"`
	Usage *struct {
		InputTokens  int `json:"input_tokens"`
		OutputTokens int `json:"output_tokens"`
		TotalTokens  int `json:"total_tokens"`
	} `json:"usage"`
}

type outItem struct {
	Type    string `json:"type"` // message | function_call | web_search_call | reasoning
	Content []struct {
		Type        string       `json:"type"` // output_text | refusal
		Text        string       `json:"text"`
		Refusal     string       `json:"refusal"`
		Annotations []annotation `json:"annotations"`
	} `json:"content"`
	CallID    string `json:"call_id"`
	Name      string `json:"name"`
	Arguments string `json:"arguments"`
	// Action is a web_search_call's search, with its sources when the
	// request included web_search_call.action.sources.
	Action *struct {
		Query   string `json:"query"`
		Sources []struct {
			URL   string `json:"url"`
			Title string `json:"title"`
		} `json:"sources"`
	} `json:"action"`
}

// annotation marks a span of output text; a url_citation names its source.
type annotation struct {
	Type       string `json:"type"`
	URL        string `json:"url"`
	Title      string `json:"title"`
	StartIndex int    `json:"start_index"`
	EndIndex   int    `json:"end_index"`
}

type respErr struct {
	Code    string `json:"code"`
	Message string `json:"message"`
}

func (e *respErr) apiError() *APIError {
	return &APIError{Code: e.Code, Msg: truncate(e.Message, 300)}
}

// maxStream bounds the bytes read from one streamed response.
const maxStream = 32 << 20

// readResponse reads the response object from a server-sent event stream:
// the output items of response.output_item.done events, and the status
// and usage of the final response.completed or response.incomplete event
// (whose own output is used when no item events came). response.failed and
// error events end it with an APIError. A JSON body is read as the
// response object itself.
func readResponse(resp *http.Response) (respOutput, error) {
	body := io.LimitReader(resp.Body, maxStream)
	if strings.HasPrefix(resp.Header.Get("Content-Type"), "application/json") {
		var out respOutput
		if err := json.NewDecoder(body).Decode(&out); err != nil {
			return out, fmt.Errorf("bad response JSON: %w", err)
		}
		if out.Error != nil && out.Status == "failed" {
			return out, out.Error.apiError()
		}
		return out, nil
	}
	var (
		items []outItem
		data  bytes.Buffer
	)
	br := bufio.NewReader(body)
	for {
		line, err := br.ReadString('\n')
		line = strings.TrimRight(line, "\r\n")
		if after, ok := strings.CutPrefix(line, "data:"); ok {
			data.WriteString(strings.TrimPrefix(after, " "))
		} else if line == "" && data.Len() > 0 {
			var ev struct {
				Type     string      `json:"type"`
				Item     *outItem    `json:"item"`
				Response *respOutput `json:"response"`
				Code     string      `json:"code"`
				Message  string      `json:"message"`
				Error    *respErr    `json:"error"`
			}
			if jerr := json.Unmarshal(data.Bytes(), &ev); jerr != nil {
				return respOutput{}, fmt.Errorf("bad event JSON: %w", jerr)
			}
			data.Reset()
			switch ev.Type {
			case "response.output_item.done":
				if ev.Item != nil {
					items = append(items, *ev.Item)
				}
			case "response.completed", "response.incomplete":
				if ev.Response == nil {
					return respOutput{}, fmt.Errorf("%s event without a response", ev.Type)
				}
				out := *ev.Response
				if len(items) > 0 {
					out.Output = items
				}
				return out, nil
			case "response.failed":
				if ev.Response != nil && ev.Response.Error != nil {
					return respOutput{}, ev.Response.Error.apiError()
				}
				return respOutput{}, &APIError{Msg: "the response failed"}
			case "error":
				if ev.Error != nil {
					return respOutput{}, ev.Error.apiError()
				}
				return respOutput{}, (&respErr{Code: ev.Code, Message: ev.Message}).apiError()
			}
		}
		if err == io.EOF {
			return respOutput{}, errors.New("the response stream ended before the response completed")
		}
		if err != nil {
			return respOutput{}, fmt.Errorf("reading response: %w", err)
		}
	}
}

// answer is r as an Answer: the text of its messages, its function calls,
// a finish reason (tool_calls, length when max_output_tokens cut it, the
// incomplete reason otherwise, or stop) and its usage.
func (r respOutput) answer() Answer {
	var ans Answer
	var text strings.Builder
	for _, it := range r.Output {
		switch it.Type {
		case "message":
			for _, p := range it.Content {
				switch p.Type {
				case "output_text":
					text.WriteString(p.Text)
				case "refusal":
					text.WriteString(p.Refusal)
				}
			}
		case "function_call":
			ans.ToolCalls = append(ans.ToolCalls, ToolCall{ID: it.CallID, Type: "function",
				Function: FunctionCall{Name: it.Name, Arguments: it.Arguments}})
		}
	}
	ans.Content = strings.TrimSpace(thinkRe.ReplaceAllString(text.String(), ""))
	switch {
	case len(ans.ToolCalls) > 0:
		ans.FinishReason = "tool_calls"
	case r.Status == "incomplete" && r.IncompleteDetails != nil && r.IncompleteDetails.Reason == "max_output_tokens":
		ans.FinishReason = "length"
	case r.Status == "incomplete" && r.IncompleteDetails != nil:
		ans.FinishReason = r.IncompleteDetails.Reason
	default:
		ans.FinishReason = "stop"
	}
	if u := r.Usage; u != nil {
		ans.Usage = Usage{PromptTokens: u.InputTokens, CompletionTokens: u.OutputTokens, TotalTokens: u.TotalTokens}
	}
	return ans
}
