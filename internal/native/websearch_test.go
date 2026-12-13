package native

import (
	"context"
	"slices"
	"strings"
	"testing"

	"github.com/ziliding/hermes-roomd/internal/native/responsestest"
)

// A web search sends the query alone with the hosted web_search tool
// required and its sources included; the results are the cited sources
// first, with snippets from the answer, then the other sources, without
// utm_source=openai, cut at count.
func TestWebSearch(t *testing.T) {
	srv := responsestest.New(t)
	answer := "Ah Ming stays open until 2 am ([ahming.example](https://ahming.example/hours?utm_source=openai)). Reviews praise the soup."
	start := strings.Index(answer, "([")
	end := strings.Index(answer, "openai))") + len("openai))")
	srv.Handle = func(int, responsestest.Request) responsestest.Reply {
		return responsestest.Reply{Content: answer,
			Citations: []responsestest.Citation{{URL: "https://ahming.example/hours?utm_source=openai", Title: "Ah Ming hours", Start: start, End: end}},
			WebSearch: &responsestest.WebSearch{Query: "late wonton", Sources: []responsestest.Source{
				{URL: "https://ahming.example/hours?utm_source=openai", Title: "dup"},
				{URL: "https://reviews.example/ah-ming", Title: "Ah Ming reviews"},
				{URL: "https://third.example/", Title: "Third"},
			}}}
	}
	c := NewResponsesClient(srv.URL, "sk-test", nil, "big")
	r, err := c.WebSearch(context.Background(), "late night wonton soup Journal Square", 2)
	if err != nil {
		t.Fatal(err)
	}
	if len(r.Results) != 2 {
		t.Fatalf("results %+v", r.Results)
	}
	first, second := r.Results[0], r.Results[1]
	if first.URL != "https://ahming.example/hours" || first.Title != "Ah Ming hours" ||
		first.Snippet != "Ah Ming stays open until 2 am ahming.example. Reviews praise the soup." {
		t.Fatalf("first %+v", first)
	}
	if second != (WebSearchResult{Title: "Ah Ming reviews", URL: "https://reviews.example/ah-ming"}) {
		t.Fatalf("second %+v", second)
	}
	if r.Answer != answer {
		t.Fatalf("answer %q", r.Answer)
	}
	req := srv.Requests()[0]
	if !slices.Equal(req.HostedTools, []string{"web_search"}) || len(req.Tools) != 0 || req.ToolChoice != "required" ||
		!slices.Equal(req.Include, []string{"web_search_call.action.sources"}) || req.Store || !req.Stream {
		t.Fatalf("request %+v", req)
	}
	if len(req.Messages) != 2 || req.Messages[0].Role != "developer" || req.Messages[1].Content != "late night wonton soup Journal Square" {
		t.Fatalf("messages %+v", req.Messages)
	}
}

// An answer without a web_search_call, a usage limit and a failed call are
// errors written for the model.
func TestWebSearchFailures(t *testing.T) {
	srv := responsestest.New(t)
	reply := responsestest.Reply{Content: "From memory: it closes at 10."}
	srv.Handle = func(int, responsestest.Request) responsestest.Reply { return reply }
	c := NewResponsesClient(srv.URL, "sk-test", nil, "big")
	for _, tt := range []struct {
		reply responsestest.Reply
		want  string
	}{
		{responsestest.Reply{Content: "From memory: it closes at 10."}, "answered without searching"},
		{responsestest.Reply{Status: 429, Body: `{"error":{"code":"usage_limit_reached","message":"limit"}}`}, "usage limit is reached"},
		{responsestest.Reply{FailCode: "server_error"}, "the search failed"},
	} {
		reply = tt.reply
		_, err := c.WebSearch(context.Background(), "x", 5)
		if err == nil || !strings.Contains(err.Error(), tt.want) {
			t.Errorf("reply %+v: err %v, want %q", tt.reply, err, tt.want)
		}
	}
}
