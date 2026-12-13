package native

import (
	"context"
	"errors"
	"fmt"
	"net/url"
	"strings"
)

// WebSearchResult is one source a web search found.
type WebSearchResult struct {
	Title, URL, Snippet string
}

// WebSearchReply is a web search's sources, cited ones first, and the
// model's short answer citing them.
type WebSearchReply struct {
	Results []WebSearchResult
	Answer  string
}

// webSearchPrompt is the developer message of a web search call.
const webSearchPrompt = `Search the web for the user's query. Then answer it in at most five sentences, citing a source for every fact. Prefer primary and recent sources. Say plainly when the sources disagree or do not answer the query.`

// webSearchSnippet is how many characters of answer text around a citation
// make its snippet, on each side.
const webSearchSnippet = 120

// WebSearch runs one search with the Responses API's hosted web_search
// tool, apart from any agent's conversation: the query is the only user
// message. The results are the answer's url_citation annotations (snippet:
// the answer text around the citation), then the web_search_call sources
// not already cited, without OpenAI's utm_source=openai; at most count.
// A response without a web_search_call is an error. Error messages are
// written for the model that called the search tool.
func (c *ResponsesClient) WebSearch(ctx context.Context, query string, count int) (WebSearchReply, error) {
	req := respRequest{Model: c.Model, Stream: true, Store: false,
		Input: responseInput([]Message{{Role: "system", Content: webSearchPrompt}, {Role: "user", Content: query}}),
		Tools: []any{map[string]string{"type": "web_search"}}, ToolChoice: "required", ParallelToolCalls: true,
		Include: []string{"web_search_call.action.sources"}}
	out, err := c.post(ctx, req)
	if err != nil {
		var ae *APIError
		switch {
		case ctx.Err() != nil:
			return WebSearchReply{}, ctx.Err()
		case errors.As(err, &ae) && (ae.Status == 429 || ae.Code == "rate_limit_exceeded" || ae.Code == "usage_limit_reached" || ae.Code == "insufficient_quota"):
			return WebSearchReply{}, errors.New("the search backend's usage limit is reached for now; fetch a known URL instead, or try again later")
		}
		return WebSearchReply{}, fmt.Errorf("the search failed: %v", err)
	}
	return webSearchReply(out, count)
}

func webSearchReply(out respOutput, count int) (WebSearchReply, error) {
	var reply WebSearchReply
	seen := map[string]bool{}
	add := func(rawURL, title, snippet string) {
		u := cleanSourceURL(rawURL)
		if u == "" || seen[u] || len(reply.Results) >= count {
			return
		}
		seen[u] = true
		reply.Results = append(reply.Results, WebSearchResult{Title: strings.TrimSpace(title), URL: u, Snippet: snippet})
	}
	searched := false
	var answer strings.Builder
	for _, it := range out.Output {
		switch it.Type {
		case "web_search_call":
			searched = true
		case "message":
			for _, p := range it.Content {
				if p.Type != "output_text" {
					continue
				}
				answer.WriteString(p.Text)
				for _, a := range p.Annotations {
					if a.Type == "url_citation" {
						add(a.URL, a.Title, around(p.Text, a.StartIndex, a.EndIndex))
					}
				}
			}
		}
	}
	if !searched {
		return WebSearchReply{}, errors.New("the search model answered without searching the web; rephrase the query or fetch a known URL")
	}
	for _, it := range out.Output {
		if it.Type == "web_search_call" && it.Action != nil {
			for _, src := range it.Action.Sources {
				add(src.URL, src.Title, "")
			}
		}
	}
	reply.Answer = strings.TrimSpace(thinkRe.ReplaceAllString(answer.String(), ""))
	return reply, nil
}

// cleanSourceURL drops the utm_source=openai OpenAI adds to cited links,
// and returns "" for anything but an http(s) URL.
func cleanSourceURL(raw string) string {
	u, err := url.Parse(strings.TrimSpace(raw))
	if err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" {
		return ""
	}
	q := u.Query()
	if q.Get("utm_source") == "openai" {
		q.Del("utm_source")
		u.RawQuery = q.Encode()
	}
	return u.String()
}

// around is the text near the citation at [start, end) (character
// indices), with the markdown link of the citation itself reduced to its
// text, on one line.
func around(text string, start, end int) string {
	r := []rune(text)
	if start < 0 || end < start || start > len(r) {
		return ""
	}
	end = min(end, len(r))
	from, to := max(0, start-webSearchSnippet), min(len(r), end+webSearchSnippet)
	s := string(r[from:start]) + linkText(string(r[start:end])) + string(r[end:to])
	s = strings.Join(strings.Fields(s), " ")
	if from > 0 {
		s = "…" + s
	}
	if to < len(r) {
		s += "…"
	}
	return s
}

// linkText turns a markdown link "[text](url)" into its text.
func linkText(s string) string {
	t := strings.TrimSpace(s)
	if strings.HasPrefix(t, "(") && strings.HasSuffix(t, ")") {
		t = strings.TrimSpace(t[1 : len(t)-1])
	}
	if strings.HasPrefix(t, "[") {
		if i := strings.Index(t, "]("); i > 0 && strings.HasSuffix(t, ")") {
			return t[1:i]
		}
	}
	return s
}
