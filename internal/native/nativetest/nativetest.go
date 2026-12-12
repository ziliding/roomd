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
	Role    string
	Content string   // the text, or the text parts joined by "\n"
	Images  []string // image_url parts (data URLs), in order
}

// Request is one /chat/completions call.
type Request struct {
	Model       string
	Messages    []Message
	Temperature *float64
	MaxTokens   int
	Raw         []byte // the request body as sent
}

// Reply is what the fake answers. Status other than 0 or 200 answers with
// that HTTP status and Body.
type Reply struct {
	Content      string
	FinishReason string // default "stop"
	Status       int
	Body         string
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
	Role    string          `json:"role"`
	Content json.RawMessage `json:"content"`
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
		Model       string        `json:"model"`
		Messages    []wireMessage `json:"messages"`
		Temperature *float64      `json:"temperature"`
		MaxTokens   int           `json:"max_tokens"`
	}
	if err := json.Unmarshal(raw, &body); err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}
	req := Request{Model: body.Model, Temperature: body.Temperature, MaxTokens: body.MaxTokens, Raw: raw}
	for _, m := range body.Messages {
		msg := Message{Role: m.Role}
		var text string
		if json.Unmarshal(m.Content, &text) == nil {
			msg.Content = text
		} else {
			var parts []wirePart
			if err := json.Unmarshal(m.Content, &parts); err != nil {
				http.Error(w, "content: "+err.Error(), http.StatusBadRequest)
				return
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
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(map[string]any{
		"choices": []map[string]any{{
			"index":         0,
			"message":       map[string]any{"role": "assistant", "content": reply.Content},
			"finish_reason": reply.FinishReason,
		}},
	})
}
