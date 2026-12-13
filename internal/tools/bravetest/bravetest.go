// Package bravetest fakes the Brave Search API endpoint the search tool
// reaches (GET /web/search). It records every request and answers with
// what the test's Handle returns, in Brave's JSON shape.
package bravetest

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strconv"
	"sync"
	"testing"
)

// Request is one /web/search call.
type Request struct {
	Query string
	Count int
	Token string // the X-Subscription-Token header
}

// Result is one web result.
type Result struct {
	Title       string `json:"title"`
	URL         string `json:"url"`
	Description string `json:"description"`
	Age         string `json:"age,omitempty"`
}

// Reply is what the fake answers. Status other than 0 or 200 answers with
// that HTTP status and Body.
type Reply struct {
	Results []Result
	Status  int
	Body    string
}

// Server is the fake Brave Search API. Set Handle before the first
// request.
type Server struct {
	URL string // the base URL; requests go to URL + "/web/search"

	// Handle decides each answer. Default: no results.
	Handle func(r Request) Reply

	mu       sync.Mutex
	requests []Request
}

// New starts a fake that stops when the test ends.
func New(t *testing.T) *Server {
	t.Helper()
	s := &Server{}
	srv := httptest.NewServer(http.HandlerFunc(s.serve))
	t.Cleanup(srv.Close)
	s.URL = srv.URL
	return s
}

// Requests returns every request so far.
func (s *Server) Requests() []Request {
	s.mu.Lock()
	defer s.mu.Unlock()
	return append([]Request(nil), s.requests...)
}

func (s *Server) serve(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet || r.URL.Path != "/web/search" {
		http.NotFound(w, r)
		return
	}
	count, _ := strconv.Atoi(r.URL.Query().Get("count"))
	req := Request{Query: r.URL.Query().Get("q"), Count: count, Token: r.Header.Get("X-Subscription-Token")}
	s.mu.Lock()
	s.requests = append(s.requests, req)
	handle := s.Handle
	s.mu.Unlock()
	var reply Reply
	if handle != nil {
		reply = handle(req)
	}
	if reply.Status != 0 && reply.Status != http.StatusOK {
		w.WriteHeader(reply.Status)
		w.Write([]byte(reply.Body))
		return
	}
	var body struct {
		Type string `json:"type"`
		Web  struct {
			Results []Result `json:"results"`
		} `json:"web"`
	}
	body.Type = "search"
	body.Web.Results = reply.Results
	if body.Web.Results == nil {
		body.Web.Results = []Result{}
	}
	w.Header().Set("Content-Type", "application/json")
	json.NewEncoder(w).Encode(body)
}
