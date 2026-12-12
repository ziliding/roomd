// Package nativetest is a fake OpenAI-compatible /chat/completions endpoint
// for tests: it records every request and answers with what the test's
// Handle returns.
package nativetest

import (
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"sync"
	"testing"
)

// Message is one request message as the fake server saw it.
type Message struct {
	Role       string
	Content    string   // the text, or the text parts joined by "\n"
	Images     []string // image_url parts (data URLs), in order
	ToolCalls  []ToolCall
	ToolCallID string
}

// ToolCall is one function call, in a reply or in a request's history.
type ToolCall struct {
	ID        string
	Name      string
	Arguments string // JSON text
}

// Request is one /chat/completions call.
type Request struct {
	Model       string
	Messages    []Message
	Temperature *float64
	MaxTokens   int
	Tools       []string        // the offered function names, in order
	ToolsRaw    json.RawMessage // the tools array as sent
	Raw         []byte          // the request body as sent
}

// Reply is what the fake answers. Status other than 0 or 200 answers with
// that HTTP status and Body.
type Reply struct {
	Content      string
	ToolCalls    []ToolCall
	FinishReason string // default "stop"
	// PromptTokens and CompletionTokens, when either is set, are sent as
	// the response's usage (total: their sum).
	PromptTokens, CompletionTokens int
	Status                         int
	Body                           string
}

// Server is the fake. Set Handle before the first request.
type Server struct {
	URL string // base URL including /v1

	// Handle decides each answer; it may block (until the request's
	// context ends, the client sees no answer). Default: content "ok".
	Handle func(n int, r Request) Reply

	mu       sync.Mutex
	requests []Request
}

// New starts a fake server, closed when the test ends.
func New(t *testing.T) *Server {
	s := &Server{}
	srv := httptest.NewServer(http.HandlerFunc(s.serve))
	t.Cleanup(srv.Close)
	s.URL = srv.URL + "/v1"
	return s
}

// Requests returns the requests seen so far, oldest first.
func (s *Server) Requests() []Request {
	s.mu.Lock()
	defer s.mu.Unlock()
	return append([]Request(nil), s.requests...)
}

type wireMessage struct {
	Role       string          `json:"role"`
	Content    json.RawMessage `json:"content"`
	ToolCalls  []wireToolCall  `json:"tool_calls"`
	ToolCallID string          `json:"tool_call_id"`
}

type wireToolCall struct {
	ID       string `json:"id"`
	Type     string `json:"type"`
	Function struct {
		Name      string `json:"name"`
		Arguments string `json:"arguments"`
	} `json:"function"`
}

type wirePart struct {
	Type     string `json:"type"`
	Text     string `json:"text"`
	ImageURL *struct {
		URL string `json:"url"`
	} `json:"image_url"`
}

func (s *Server) serve(w http.ResponseWriter, hr *http.Request) {
	if hr.Method != http.MethodPost || hr.URL.Path != "/v1/chat/completions" {
		http.NotFound(w, hr)
		return
	}
	raw, _ := io.ReadAll(hr.Body)
	var body struct {
		Model       string          `json:"model"`
		Messages    []wireMessage   `json:"messages"`
		Temperature *float64        `json:"temperature"`
		MaxTokens   int             `json:"max_tokens"`
		Tools       json.RawMessage `json:"tools"`
	}
	if err := json.Unmarshal(raw, &body); err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}
	req := Request{Model: body.Model, Temperature: body.Temperature, MaxTokens: body.MaxTokens, ToolsRaw: body.Tools, Raw: raw}
	var tools []struct {
		Function struct {
			Name string `json:"name"`
		} `json:"function"`
	}
	if len(body.Tools) > 0 {
		_ = json.Unmarshal(body.Tools, &tools)
	}
	for _, t := range tools {
		req.Tools = append(req.Tools, t.Function.Name)
	}
	for _, m := range body.Messages {
		msg := Message{Role: m.Role, ToolCallID: m.ToolCallID}
		for _, c := range m.ToolCalls {
			msg.ToolCalls = append(msg.ToolCalls, ToolCall{ID: c.ID, Name: c.Function.Name, Arguments: c.Function.Arguments})
		}
		if err := parseContent(m.Content, &msg); err != nil {
			http.Error(w, "content: "+err.Error(), http.StatusBadRequest)
			return
		}
		req.Messages = append(req.Messages, msg)
	}
	s.mu.Lock()
	s.requests = append(s.requests, req)
	n := len(s.requests)
	handle := s.Handle
	s.mu.Unlock()

	reply := Reply{Content: "ok"}
	if handle != nil {
		reply = handle(n, req)
	}
	if reply.Status != 0 && reply.Status != http.StatusOK {
		http.Error(w, reply.Body, reply.Status)
		return
	}
	if reply.FinishReason == "" {
		reply.FinishReason = "stop"
	}
	message := map[string]any{"role": "assistant", "content": reply.Content}
	if len(reply.ToolCalls) > 0 {
		var calls []map[string]any
		for _, c := range reply.ToolCalls {
			calls = append(calls, map[string]any{"id": c.ID, "type": "function",
				"function": map[string]any{"name": c.Name, "arguments": c.Arguments}})
		}
		message["tool_calls"] = calls
		if reply.FinishReason == "stop" {
			reply.FinishReason = "tool_calls"
		}
	}
	resp := map[string]any{
		"choices": []map[string]any{{"index": 0, "message": message, "finish_reason": reply.FinishReason}},
	}
	if reply.PromptTokens+reply.CompletionTokens > 0 {
		resp["usage"] = map[string]int{"prompt_tokens": reply.PromptTokens, "completion_tokens": reply.CompletionTokens,
			"total_tokens": reply.PromptTokens + reply.CompletionTokens}
	}
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(resp)
}

// parseContent reads a message's content: absent or null (an assistant
// message with tool calls only), a string, or text and image_url parts.
func parseContent(raw json.RawMessage, msg *Message) error {
	if len(raw) == 0 || string(raw) == "null" {
		return nil
	}
	if json.Unmarshal(raw, &msg.Content) == nil {
		return nil
	}
	var parts []wirePart
	if err := json.Unmarshal(raw, &parts); err != nil {
		return err
	}
	for _, p := range parts {
		switch {
		case p.Type == "text" && msg.Content == "":
			msg.Content = p.Text
		case p.Type == "text":
			msg.Content += "\n" + p.Text
		case p.Type == "image_url" && p.ImageURL != nil:
			msg.Images = append(msg.Images, p.ImageURL.URL)
		}
	}
	return nil
}
