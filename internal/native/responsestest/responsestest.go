// Package responsestest fakes the two endpoints a provider with
// api: responses and auth: chatgpt reaches: the Responses API
// (POST /responses, answered as a server-sent event stream) and the OAuth
// token endpoint that refreshes a ChatGPT sign-in. Both record every request
// and answer with what the test's Handle returns. A reply may carry a
// web_search_call item and url_citation annotations, as the hosted
// web_search tool produces.
package responsestest

import (
	"encoding/base64"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/ziliding/hermes-roomd/internal/native/nativetest"
)

// Request is one /responses call. Messages are its input items in the
// shape of nativetest: a message item is a Message with its role
// (developer, user or assistant), a function_call item an assistant Message
// with one ToolCall, a function_call_output item a Message with role tool.
type Request struct {
	Model           string
	Messages        []nativetest.Message
	Tools           []string // the offered function names, in order
	HostedTools     []string // the types of the offered hosted tools (web_search), in order
	ToolChoice      string
	Include         []string
	Stream, Store   bool
	PromptCacheKey  string
	Temperature     *float64
	MaxOutputTokens int
	Header          http.Header
	Raw             []byte
}

// Reply is what the fake answers. Status other than 0 or 200 answers with
// that HTTP status and Body. FailCode ends the stream with a
// response.failed event carrying that code. Incomplete ends it with
// response.incomplete and that reason.
type Reply struct {
	Content                   string
	ToolCalls                 []nativetest.ToolCall
	InputTokens, OutputTokens int
	Incomplete                string
	FailCode                  string
	Status                    int
	Body                      string
	// WebSearch, when set, comes first in the output as a web_search_call
	// item. Citations become url_citation annotations on Content.
	WebSearch *WebSearch
	Citations []Citation
}

// WebSearch is a web_search_call item: the query searched and the sources
// it found (sent when the request includes web_search_call.action.sources).
type WebSearch struct {
	Query   string
	Sources []Source
}

// Source is one web_search_call source.
type Source struct{ URL, Title string }

// Citation is a url_citation annotation over Content[Start:End]
// (character indices).
type Citation struct {
	URL, Title string
	Start, End int
}

// Server is the fake Responses API. Set Handle before the first request.
type Server struct {
	URL string // the base URL; requests go to URL + "/responses"

	// Handle decides each answer. Default: content "ok".
	Handle func(n int, r Request) Reply

	mu       sync.Mutex
	requests []Request
}

// New starts a fake Responses server, closed when the test ends.
func New(t *testing.T) *Server {
	s := &Server{}
	srv := httptest.NewServer(http.HandlerFunc(s.serve))
	t.Cleanup(srv.Close)
	s.URL = srv.URL + "/backend-api/codex"
	return s
}

// Requests returns the requests seen so far, oldest first.
func (s *Server) Requests() []Request {
	s.mu.Lock()
	defer s.mu.Unlock()
	return append([]Request(nil), s.requests...)
}

type wireContent struct {
	Type     string `json:"type"`
	Text     string `json:"text"`
	ImageURL string `json:"image_url"`
}

type wireItem struct {
	Type      string          `json:"type"`
	Role      string          `json:"role"`
	Content   []wireContent   `json:"content"`
	CallID    string          `json:"call_id"`
	Name      string          `json:"name"`
	Arguments string          `json:"arguments"`
	Output    json.RawMessage `json:"output"`
}

func (s *Server) serve(w http.ResponseWriter, hr *http.Request) {
	if hr.Method != http.MethodPost || !strings.HasSuffix(hr.URL.Path, "/responses") {
		http.NotFound(w, hr)
		return
	}
	raw, _ := io.ReadAll(hr.Body)
	var body struct {
		Model           string     `json:"model"`
		Input           []wireItem `json:"input"`
		Stream          bool       `json:"stream"`
		Store           bool       `json:"store"`
		PromptCacheKey  string     `json:"prompt_cache_key"`
		Temperature     *float64   `json:"temperature"`
		MaxOutputTokens int        `json:"max_output_tokens"`
		Tools           []struct {
			Type string `json:"type"`
			Name string `json:"name"`
		} `json:"tools"`
		ToolChoice string   `json:"tool_choice"`
		Include    []string `json:"include"`
	}
	if err := json.Unmarshal(raw, &body); err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}
	req := Request{Model: body.Model, Stream: body.Stream, Store: body.Store, PromptCacheKey: body.PromptCacheKey,
		Temperature: body.Temperature, MaxOutputTokens: body.MaxOutputTokens, Header: hr.Header.Clone(), Raw: raw,
		ToolChoice: body.ToolChoice, Include: body.Include}
	for _, t := range body.Tools {
		if t.Type == "function" {
			req.Tools = append(req.Tools, t.Name)
		} else {
			req.HostedTools = append(req.HostedTools, t.Type)
		}
	}
	for _, it := range body.Input {
		switch it.Type {
		case "message":
			m := nativetest.Message{Role: it.Role}
			for _, c := range it.Content {
				switch c.Type {
				case "input_text", "output_text":
					if m.Content == "" {
						m.Content = c.Text
					} else {
						m.Content += "\n" + c.Text
					}
				case "input_image":
					m.Images = append(m.Images, c.ImageURL)
				}
			}
			req.Messages = append(req.Messages, m)
		case "function_call":
			req.Messages = append(req.Messages, nativetest.Message{Role: "assistant",
				ToolCalls: []nativetest.ToolCall{{ID: it.CallID, Name: it.Name, Arguments: it.Arguments}}})
		case "function_call_output":
			var out string
			_ = json.Unmarshal(it.Output, &out)
			req.Messages = append(req.Messages, nativetest.Message{Role: "tool", Content: out, ToolCallID: it.CallID})
		default:
			http.Error(w, "unknown input item type "+it.Type, http.StatusBadRequest)
			return
		}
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
	w.Header().Set("Content-Type", "text/event-stream")
	event := func(v map[string]any) {
		b, _ := json.Marshal(v)
		fmt.Fprintf(w, "event: %s\ndata: %s\n\n", v["type"], b)
	}
	id := fmt.Sprintf("resp_%d", n)
	event(map[string]any{"type": "response.created", "response": map[string]any{"id": id, "status": "in_progress"}})
	if reply.FailCode != "" {
		event(map[string]any{"type": "response.failed", "response": map[string]any{"id": id, "status": "failed",
			"error": map[string]any{"code": reply.FailCode, "message": "the fake failed it"}}})
		return
	}
	var output []map[string]any
	if ws := reply.WebSearch; ws != nil {
		action := map[string]any{"type": "search", "query": ws.Query}
		if slices.Contains(req.Include, "web_search_call.action.sources") {
			var sources []map[string]any
			for _, src := range ws.Sources {
				sources = append(sources, map[string]any{"type": "url", "url": src.URL, "title": src.Title})
			}
			action["sources"] = sources
		}
		output = append(output, map[string]any{"type": "web_search_call", "id": "ws_1", "status": "completed", "action": action})
	}
	if reply.Content != "" {
		event(map[string]any{"type": "response.output_text.delta", "delta": reply.Content})
		annotations := []map[string]any{}
		for _, c := range reply.Citations {
			annotations = append(annotations, map[string]any{"type": "url_citation", "url": c.URL, "title": c.Title,
				"start_index": c.Start, "end_index": c.End})
		}
		output = append(output, map[string]any{"type": "message", "role": "assistant", "status": "completed",
			"content": []map[string]any{{"type": "output_text", "text": reply.Content, "annotations": annotations}}})
	}
	for _, c := range reply.ToolCalls {
		output = append(output, map[string]any{"type": "function_call", "id": "fc_" + c.ID, "call_id": c.ID,
			"name": c.Name, "arguments": c.Arguments, "status": "completed"})
	}
	for i, it := range output {
		event(map[string]any{"type": "response.output_item.done", "output_index": i, "item": it})
	}
	final := map[string]any{"id": id, "status": "completed", "output": output}
	kind := "response.completed"
	if reply.Incomplete != "" {
		kind, final["status"] = "response.incomplete", "incomplete"
		final["incomplete_details"] = map[string]any{"reason": reply.Incomplete}
	}
	if reply.InputTokens+reply.OutputTokens > 0 {
		final["usage"] = map[string]int{"input_tokens": reply.InputTokens, "output_tokens": reply.OutputTokens,
			"total_tokens": reply.InputTokens + reply.OutputTokens}
	}
	event(map[string]any{"type": kind, "response": final})
}

// TokenRequest is one call to the token endpoint.
type TokenRequest struct {
	ClientID, GrantType, RefreshToken string
}

// TokenReply is what the token endpoint answers. Status other than 0 or
// 200 answers with that status and Body. Otherwise the fields are sent as
// the new tokens; an empty RefreshToken is left out of the response.
type TokenReply struct {
	AccessToken, RefreshToken, IDToken string
	Status                             int
	Body                               string
}

// TokenServer is the fake OAuth token endpoint.
type TokenServer struct {
	URL string // POST here

	// Handle decides each answer. Default: an access token expiring in an
	// hour for account "acct-1", and refresh token "refresh-<n>".
	Handle func(n int, r TokenRequest) TokenReply

	mu       sync.Mutex
	requests []TokenRequest
}

// NewTokenServer starts a fake token endpoint, closed when the test ends.
func NewTokenServer(t *testing.T) *TokenServer {
	s := &TokenServer{}
	srv := httptest.NewServer(http.HandlerFunc(s.serve))
	t.Cleanup(srv.Close)
	s.URL = srv.URL + "/oauth/token"
	return s
}

// Requests returns the requests seen so far, oldest first.
func (s *TokenServer) Requests() []TokenRequest {
	s.mu.Lock()
	defer s.mu.Unlock()
	return append([]TokenRequest(nil), s.requests...)
}

func (s *TokenServer) serve(w http.ResponseWriter, hr *http.Request) {
	if hr.Method != http.MethodPost || hr.URL.Path != "/oauth/token" {
		http.NotFound(w, hr)
		return
	}
	var body struct {
		ClientID     string `json:"client_id"`
		GrantType    string `json:"grant_type"`
		RefreshToken string `json:"refresh_token"`
	}
	if err := json.NewDecoder(hr.Body).Decode(&body); err != nil {
		http.Error(w, `{"error":"invalid_request"}`, http.StatusBadRequest)
		return
	}
	req := TokenRequest(body)
	s.mu.Lock()
	s.requests = append(s.requests, req)
	n := len(s.requests)
	handle := s.Handle
	s.mu.Unlock()
	reply := TokenReply{AccessToken: JWT(time.Now().Add(time.Hour), "acct-1"), RefreshToken: fmt.Sprintf("refresh-%d", n)}
	if handle != nil {
		reply = handle(n, req)
	}
	if reply.Status != 0 && reply.Status != http.StatusOK {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(reply.Status)
		_, _ = io.WriteString(w, reply.Body)
		return
	}
	resp := map[string]any{"access_token": reply.AccessToken, "token_type": "Bearer", "expires_in": 3600}
	if reply.RefreshToken != "" {
		resp["refresh_token"] = reply.RefreshToken
	}
	if reply.IDToken != "" {
		resp["id_token"] = reply.IDToken
	}
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(resp)
}

// JWT returns an unsigned JWT with the claims roomd reads from a ChatGPT
// access token: exp, and the account id under
// "https://api.openai.com/auth" (left out when account is "").
func JWT(exp time.Time, account string) string {
	claims := map[string]any{"exp": exp.Unix()}
	if account != "" {
		claims["https://api.openai.com/auth"] = map[string]any{"chatgpt_account_id": account}
	}
	head, _ := json.Marshal(map[string]string{"alg": "none", "typ": "JWT"})
	payload, _ := json.Marshal(claims)
	enc := base64.RawURLEncoding.EncodeToString
	return enc(head) + "." + enc(payload) + ".sig"
}
