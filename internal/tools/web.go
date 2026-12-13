package tools

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"mime"
	"net"
	"net/http"
	"net/netip"
	"net/url"
	"strconv"
	"strings"
	"syscall"
	"time"
	"unicode/utf8"

	"golang.org/x/net/html"
	"golang.org/x/net/html/charset"
)

// Web tool limits.
const (
	// FetchMaxBytes is the most of a response body fetch reads.
	FetchMaxBytes = 5 << 20
	// FetchMaxRedirects is the most redirects fetch follows.
	FetchMaxRedirects = 5
	// fetchTimeout bounds one fetch, redirects included.
	fetchTimeout = 30 * time.Second
	// DefaultSearchCount and MaxSearchCount are search's default and
	// largest number of results.
	DefaultSearchCount = 5
	MaxSearchCount     = 10
	// searchTimeout bounds one search, a model's web search included.
	searchTimeout = 90 * time.Second
	// DefaultBraveBaseURL is the Brave Search API's base URL.
	DefaultBraveBaseURL = "https://api.search.brave.com/res/v1"
)

// userAgent is what fetch sends; it names no deployment.
const userAgent = "Mozilla/5.0 (compatible; roomd-fetch/1)"

// SearchResult is one web search result.
type SearchResult struct {
	Title, URL, Snippet string
}

// SearchReply is what a Searcher found: its results, best first, and, for
// a backend whose model writes one, a short answer citing them.
type SearchReply struct {
	Results []SearchResult
	Answer  string
}

// Searcher runs a web search for the search tool. An error's message is
// for the model.
type Searcher interface {
	Search(ctx context.Context, query string, count int) (SearchReply, error)
}

// Brave is a Searcher on the Brave Search API at BaseURL with Key.
type Brave struct {
	BaseURL string // "" : DefaultBraveBaseURL
	Key     string
	HTTP    *http.Client // nil: a client without a timeout of its own
}

// cgnat is the shared address space of RFC 6598, used inside carrier and
// overlay networks (Tailscale among them).
var (
	cgnat     = netip.MustParsePrefix("100.64.0.0/10")
	thisNet   = netip.MustParsePrefix("0.0.0.0/8")
	errScheme = errors.New("only http and https URLs can be fetched")
)

// public reports whether fetch may connect to ip.
func public(ip netip.Addr) bool {
	ip = ip.Unmap()
	return ip.IsValid() && !ip.IsLoopback() && !ip.IsPrivate() && !ip.IsLinkLocalUnicast() &&
		!ip.IsLinkLocalMulticast() && !ip.IsInterfaceLocalMulticast() && !ip.IsMulticast() &&
		!ip.IsUnspecified() && !cgnat.Contains(ip) && !thisNet.Contains(ip)
}

// fetchClient returns the client fetch uses: no proxy, a dialer that
// refuses non-public addresses after DNS resolution (so redirects and
// rebinding are covered too), and at most FetchMaxRedirects redirects.
func (s *Set) fetchClient() *http.Client {
	dialer := &net.Dialer{Timeout: 10 * time.Second, Control: func(_, address string, _ syscall.RawConn) error {
		if s.allowPrivate {
			return nil
		}
		host, _, err := net.SplitHostPort(address)
		if err != nil {
			return err
		}
		ip, err := netip.ParseAddr(host)
		if err != nil || !public(ip) {
			return fmt.Errorf("%s is not a public internet address; fetch reaches only the public internet", host)
		}
		return nil
	}}
	return &http.Client{
		Transport: &http.Transport{
			Proxy:                 nil,
			DialContext:           dialer.DialContext,
			TLSHandshakeTimeout:   10 * time.Second,
			ResponseHeaderTimeout: 20 * time.Second,
			MaxIdleConns:          4,
			IdleConnTimeout:       30 * time.Second,
		},
		CheckRedirect: func(req *http.Request, via []*http.Request) error {
			if len(via) >= FetchMaxRedirects {
				return fmt.Errorf("stopped after %d redirects", FetchMaxRedirects)
			}
			if req.URL.Scheme != "http" && req.URL.Scheme != "https" {
				return errScheme
			}
			return nil
		},
	}
}

func (s *Set) fetch(ctx context.Context, raw string, offset int) (string, error) {
	if offset < 0 {
		return "", errors.New("offset must be positive")
	}
	u, err := url.Parse(strings.TrimSpace(raw))
	if err != nil || u.Host == "" {
		return "", fmt.Errorf("%q is not an absolute URL", raw)
	}
	if u.Scheme != "http" && u.Scheme != "https" {
		return "", errScheme
	}
	cctx, cancel := context.WithTimeout(ctx, fetchTimeout)
	defer cancel()
	req, err := http.NewRequestWithContext(cctx, http.MethodGet, u.String(), nil)
	if err != nil {
		return "", fmt.Errorf("%q is not a URL fetch can request: %v", raw, err)
	}
	req.Header.Set("User-Agent", userAgent)
	req.Header.Set("Accept", "text/html,application/xhtml+xml,text/plain;q=0.9,application/json;q=0.9,*/*;q=0.5")
	resp, err := s.web.Do(req)
	if err != nil {
		if ctx.Err() != nil {
			return "", errors.New("the run was stopped")
		}
		return "", fmt.Errorf("fetching %s failed: %v", u, unwrapURLError(err))
	}
	defer resp.Body.Close()
	body, err := io.ReadAll(io.LimitReader(resp.Body, FetchMaxBytes+1))
	if err != nil {
		return "", fmt.Errorf("reading %s failed: %v", u, err)
	}
	cut := len(body) > FetchMaxBytes
	if cut {
		body = body[:FetchMaxBytes]
	}
	ctype := resp.Header.Get("Content-Type")
	if ctype == "" {
		ctype = http.DetectContentType(body)
	}
	media, _, _ := mime.ParseMediaType(ctype)
	final := resp.Request.URL
	var title, text string
	switch {
	case media == "text/html" || media == "application/xhtml+xml":
		r, err := charset.NewReader(bytes.NewReader(body), ctype)
		if err != nil {
			r = bytes.NewReader(body)
		}
		title, text, err = htmlText(r, final)
		if err != nil {
			return "", fmt.Errorf("reading the HTML of %s failed: %v", final, err)
		}
	case strings.HasPrefix(media, "text/") || media == "application/json" || media == "application/xml" ||
		strings.HasSuffix(media, "+json") || strings.HasSuffix(media, "+xml"):
		r, err := charset.NewReader(bytes.NewReader(body), ctype)
		if err != nil {
			r = bytes.NewReader(body)
		}
		b, _ := io.ReadAll(r)
		text = strings.ToValidUTF8(string(b), "�")
	default:
		return "", fmt.Errorf("%s is %s, not text; fetch returns only HTML and text", final, media)
	}

	var b strings.Builder
	fmt.Fprintf(&b, "url: %s\nstatus: %d\ncontent type: %s\n", final, resp.StatusCode, media)
	if title != "" {
		fmt.Fprintf(&b, "title: %s\n", title)
	}
	b.WriteString("\n")
	runes := []rune(text)
	total := len(runes)
	if offset > 0 && offset >= total {
		return "", fmt.Errorf("offset %d is past the end of the text, which has %d characters", offset, total)
	}
	end := min(total, offset+s.o.OutputMaxChars)
	b.WriteString(strings.TrimRight(string(runes[offset:end]), "\n"))
	switch {
	case end < total:
		fmt.Fprintf(&b, "\n[characters %d-%d of %d; continue with offset=%d]", offset, end, total, end)
	case offset > 0:
		fmt.Fprintf(&b, "\n[characters %d-%d of %d; end of the text]", offset, end, total)
	case total == 0:
		b.WriteString("(no text)")
	}
	if cut {
		fmt.Fprintf(&b, "\n[the body is larger than %d bytes; only its start was read]", FetchMaxBytes)
	}
	return b.String(), nil
}

// unwrapURLError drops net/http's "Get <url>:" prefix, which repeats the
// URL the message already names.
func unwrapURLError(err error) error {
	var ue *url.Error
	if errors.As(err, &ue) {
		return ue.Err
	}
	return err
}

// skipped are elements whose content is not page text.
var skipped = map[string]bool{
	"head": true, "script": true, "style": true, "noscript": true, "template": true,
	"svg": true, "iframe": true, "object": true, "canvas": true, "select": true,
}

// blocks are elements that start and end a line.
var blocks = map[string]bool{
	"p": true, "div": true, "section": true, "article": true, "header": true, "footer": true,
	"main": true, "aside": true, "nav": true, "ul": true, "ol": true, "li": true, "dl": true,
	"dt": true, "dd": true, "table": true, "tr": true, "h1": true, "h2": true, "h3": true,
	"h4": true, "h5": true, "h6": true, "pre": true, "blockquote": true, "br": true, "hr": true,
	"form": true, "figure": true, "figcaption": true, "address": true, "details": true,
	"summary": true, "fieldset": true, "tbody": true, "thead": true, "tfoot": true,
}

// paragraphs are blocks set apart by a blank line.
var paragraphs = map[string]bool{
	"p": true, "h1": true, "h2": true, "h3": true, "h4": true, "h5": true, "h6": true,
	"ul": true, "ol": true, "dl": true, "table": true, "blockquote": true, "pre": true,
	"hr": true, "figure": true, "details": true,
}

// paraMark marks a paragraph boundary in the text htmlText builds; tidy
// turns it into one blank line.
const paraMark = "\x01"

// htmlText returns an HTML document's title and its text: blocks on their
// own lines, list items and headings marked, table cells separated by
// " | ", and links as "text (url)" with url resolved against base.
func htmlText(r io.Reader, base *url.URL) (string, string, error) {
	doc, err := html.Parse(r)
	if err != nil {
		return "", "", err
	}
	var title string
	var b strings.Builder
	var walk func(n *html.Node, pre bool)
	walk = func(n *html.Node, pre bool) {
		switch n.Type {
		case html.TextNode:
			if pre {
				b.WriteString(n.Data)
				return
			}
			words := strings.Join(strings.Fields(n.Data), " ")
			if words == "" {
				if n.Data != "" {
					b.WriteString(" ")
				}
				return
			}
			if strings.TrimLeft(n.Data, " \t\r\n\f") != n.Data {
				b.WriteString(" ")
			}
			b.WriteString(words)
			if strings.TrimRight(n.Data, " \t\r\n\f") != n.Data {
				b.WriteString(" ")
			}
			return
		case html.ElementNode:
			if skipped[n.Data] {
				return
			}
		}
		tag := ""
		if n.Type == html.ElementNode {
			tag = n.Data
		}
		if paragraphs[tag] {
			b.WriteString("\n" + paraMark + "\n")
		} else if blocks[tag] {
			b.WriteString("\n")
		}
		switch tag {
		case "li":
			b.WriteString("- ")
		case "h1", "h2", "h3", "h4", "h5", "h6":
			b.WriteString(strings.Repeat("#", int(tag[1]-'0')) + " ")
		case "td", "th":
			b.WriteString(" | ")
		case "img":
			if alt := attr(n, "alt"); strings.TrimSpace(alt) != "" {
				b.WriteString("[image: " + strings.Join(strings.Fields(alt), " ") + "] ")
			}
		}
		start := b.Len()
		for c := n.FirstChild; c != nil; c = c.NextSibling {
			walk(c, pre || tag == "pre")
		}
		if tag == "a" {
			if link := linkTarget(attr(n, "href"), base); link != "" {
				text := strings.TrimSpace(b.String()[start:])
				if text != link {
					b.WriteString(" (" + link + ")")
				}
			}
		}
		if paragraphs[tag] {
			b.WriteString("\n" + paraMark + "\n")
		} else if blocks[tag] {
			b.WriteString("\n")
		}
	}
	walk(doc, false)
	if t := find(doc, "title"); t != nil && t.FirstChild != nil {
		title = strings.Join(strings.Fields(t.FirstChild.Data), " ")
	}
	return title, tidy(b.String()), nil
}

// find returns the first element named tag under n, depth first.
func find(n *html.Node, tag string) *html.Node {
	if n.Type == html.ElementNode && n.Data == tag {
		return n
	}
	for c := n.FirstChild; c != nil; c = c.NextSibling {
		if f := find(c, tag); f != nil {
			return f
		}
	}
	return nil
}

func attr(n *html.Node, key string) string {
	for _, a := range n.Attr {
		if a.Key == key {
			return a.Val
		}
	}
	return ""
}

// linkTarget is href resolved against base, when it is an http(s) link to
// another page ("" for anchors, javascript: and the like).
func linkTarget(href string, base *url.URL) string {
	href = strings.TrimSpace(href)
	if href == "" || strings.HasPrefix(href, "#") {
		return ""
	}
	u, err := base.Parse(href)
	if err != nil || (u.Scheme != "http" && u.Scheme != "https") {
		return ""
	}
	return u.String()
}

// tidy trims each line's ends, joins runs of spaces, drops empty lines,
// puts one blank line where a paragraph boundary (paraMark) falls between
// two lines of text, and joins a bare list marker to the line after it.
func tidy(s string) string {
	var out []string
	gap, bullet := false, false
	for _, line := range strings.Split(s, "\n") {
		if strings.Contains(line, paraMark) {
			gap = true
			line = strings.ReplaceAll(line, paraMark, "")
		}
		line = strings.TrimSpace(strings.Join(strings.FieldsFunc(line, func(r rune) bool { return r == ' ' || r == '\t' || r == '\u00a0' }), " "))
		line = strings.TrimPrefix(line, "| ")
		if line == "" {
			continue
		}
		if line == "-" { // a list item whose text starts in a block inside it
			bullet = true
			continue
		}
		if gap && len(out) > 0 && !bullet {
			out = append(out, "")
		}
		if bullet && !strings.HasPrefix(line, "- ") {
			line = "- " + line
		}
		gap, bullet = false, false
		out = append(out, line)
	}
	return strings.Join(out, "\n")
}

// braveResponse is the part of a Brave web search response Brave reads.
type braveResponse struct {
	Web struct {
		Results []struct {
			Title       string `json:"title"`
			URL         string `json:"url"`
			Description string `json:"description"`
			Age         string `json:"age"`
		} `json:"results"`
	} `json:"web"`
}

// Search asks Brave for count results.
func (b Brave) Search(ctx context.Context, query string, count int) (SearchReply, error) {
	base := b.BaseURL
	if base == "" {
		base = DefaultBraveBaseURL
	}
	hc := b.HTTP
	if hc == nil {
		hc = &http.Client{}
	}
	q := url.Values{"q": {query}, "count": {strconv.Itoa(count)}}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, strings.TrimRight(base, "/")+"/web/search?"+q.Encode(), nil)
	if err != nil {
		return SearchReply{}, fmt.Errorf("the search request could not be built: %v", err)
	}
	req.Header.Set("Accept", "application/json")
	req.Header.Set("X-Subscription-Token", b.Key)
	resp, err := hc.Do(req)
	if err != nil {
		return SearchReply{}, fmt.Errorf("the search failed: %v", unwrapURLError(err))
	}
	defer resp.Body.Close()
	data, err := io.ReadAll(io.LimitReader(resp.Body, 2<<20))
	if err != nil {
		return SearchReply{}, fmt.Errorf("reading the search results failed: %v", err)
	}
	switch {
	case resp.StatusCode == http.StatusTooManyRequests:
		return SearchReply{}, errors.New("the search API is rate-limited right now (HTTP 429); try again shortly or fetch a known URL")
	case resp.StatusCode != http.StatusOK:
		return SearchReply{}, fmt.Errorf("the search API answered HTTP %d: %s", resp.StatusCode, cutRunes(strings.TrimSpace(string(data)), 300))
	}
	var res braveResponse
	if err := json.Unmarshal(data, &res); err != nil {
		return SearchReply{}, fmt.Errorf("the search API's answer is not the expected JSON: %v", err)
	}
	var reply SearchReply
	for _, r := range res.Web.Results {
		d := plain(r.Description)
		if d != "" && r.Age != "" {
			d += " (" + r.Age + ")"
		}
		reply.Results = append(reply.Results, SearchResult{Title: plain(r.Title), URL: r.URL, Snippet: d})
	}
	return reply, nil
}

func (s *Set) search(ctx context.Context, query string, count int) (string, error) {
	query = strings.TrimSpace(query)
	if query == "" {
		return "", errors.New("query is empty")
	}
	if count < 0 {
		return "", errors.New("count must be positive")
	}
	if count == 0 {
		count = DefaultSearchCount
	}
	count = min(count, MaxSearchCount)
	cctx, cancel := context.WithTimeout(ctx, searchTimeout)
	defer cancel()
	reply, err := s.o.Search.Search(cctx, query, count)
	if err != nil {
		if ctx.Err() != nil {
			return "", errors.New("the run was stopped")
		}
		if cctx.Err() != nil {
			return "", fmt.Errorf("the search took longer than %v and was stopped", searchTimeout)
		}
		return "", err
	}
	var b strings.Builder
	for i, r := range reply.Results {
		if i >= count {
			break
		}
		title := strings.TrimSpace(r.Title)
		if title == "" {
			title = r.URL
		}
		fmt.Fprintf(&b, "%d. %s\n   %s\n", i+1, title, r.URL)
		if sn := strings.Join(strings.Fields(r.Snippet), " "); sn != "" {
			fmt.Fprintf(&b, "   %s\n", sn)
		}
	}
	if len(reply.Results) == 0 {
		fmt.Fprintf(&b, "No results for %q.\n", query)
	}
	if a := strings.TrimSpace(reply.Answer); a != "" {
		fmt.Fprintf(&b, "\nAnswer written by the search model from these sources (check it against them before relying on it):\n%s\n", a)
	}
	out := strings.TrimSuffix(b.String(), "\n")
	if utf8.RuneCountInString(out) > s.o.OutputMaxChars {
		out = cutRunes(out, s.o.OutputMaxChars) + "\n[the rest of the results is cut]"
	}
	return out, nil
}

// plain strips the tags and entities from a search snippet, which marks
// the matched words with <strong>.
func plain(s string) string {
	var b strings.Builder
	in := false
	for _, r := range s {
		switch {
		case r == '<':
			in = true
		case r == '>':
			in = false
		case !in:
			b.WriteRune(r)
		}
	}
	return strings.Join(strings.Fields(html.UnescapeString(b.String())), " ")
}
