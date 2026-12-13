package tools

import (
	"context"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"strings"
	"testing"

	"github.com/ziliding/hermes-roomd/internal/tools/bravetest"
)

// webSet returns fetch and search, with fetch allowed to reach the local
// test servers and search pointed at a fake Brave API.
func webSet(t *testing.T, mod func(*Options)) (*Set, *bravetest.Server) {
	t.Helper()
	brave := bravetest.New(t)
	o := Options{Tools: []string{Fetch, Search}, Search: Brave{BaseURL: brave.URL, Key: "test-key"}}
	if mod != nil {
		mod(&o)
	}
	s, err := New(o)
	if err != nil {
		t.Fatal(err)
	}
	s.allowPrivate = true
	return s, brave
}

func serve(t *testing.T, h http.HandlerFunc) string {
	t.Helper()
	srv := httptest.NewServer(h)
	t.Cleanup(srv.Close)
	return srv.URL
}

const page = `<!doctype html><html><head><title> Late  noodles </title>
<style>body{color:red}</style><script>alert("x")</script></head>
<body><nav><a href="#top">skip</a></nav>
<h1>Open late</h1>
<p>Wonton soup is served <b>until 2 am</b>, see <a href="/menu">the menu</a>.</p>
<ul><li>Pork wontons</li><li>Shrimp wontons</li><li><p>Chili oil</p></li></ul>
<table><tr><th>Day</th><th>Hours</th></tr><tr><td>Fri</td><td>11-2</td></tr></table>
<img src="x.png" alt="the storefront"><noscript>enable js</noscript>
</body></html>`

func TestFetchTurnsHTMLIntoText(t *testing.T) {
	s, _ := webSet(t, nil)
	base := serve(t, func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		w.Write([]byte(page))
	})
	out := must(t, s, Fetch, map[string]any{"url": base + "/late"})
	for _, want := range []string{
		"url: " + base + "/late\nstatus: 200\ncontent type: text/html\ntitle: Late noodles\n\n",
		"# Open late",
		"Wonton soup is served until 2 am, see the menu (" + base + "/menu).",
		"- Pork wontons\n- Shrimp wontons\n- Chili oil",
		"Day | Hours\nFri | 11-2",
		"[image: the storefront]",
	} {
		if !strings.Contains(out, want) {
			t.Errorf("missing %q in:\n%s", want, out)
		}
	}
	for _, unwanted := range []string{"alert", "color:red", "enable js", "#top"} {
		if strings.Contains(out, unwanted) {
			t.Errorf("%q should be dropped:\n%s", unwanted, out)
		}
	}
}

func TestFetchPagesLongText(t *testing.T) {
	s, _ := webSet(t, func(o *Options) { o.OutputMaxChars = 1000 })
	text := strings.Repeat("0123456789", 250) // 2500 characters
	base := serve(t, func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/plain")
		w.Write([]byte(text))
	})
	first := must(t, s, Fetch, map[string]any{"url": base})
	if !strings.HasSuffix(first, "[characters 0-1000 of 2500; continue with offset=1000]") {
		t.Fatalf("first page:\n%s", first)
	}
	last := must(t, s, Fetch, map[string]any{"url": base, "offset": 2000})
	if !strings.HasSuffix(last, "[characters 2000-2500 of 2500; end of the text]") {
		t.Fatalf("last page:\n%s", last)
	}
	if _, err := call(t, s, Fetch, map[string]any{"url": base, "offset": 2500}); err == nil {
		t.Fatal("offset past the end: want an error")
	}
}

func TestFetchDecodesTheDeclaredCharset(t *testing.T) {
	s, _ := webSet(t, nil)
	base := serve(t, func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/html")
		w.Write([]byte("<html><head><meta charset=\"windows-1252\"></head><body><p>caf\xe9</p></body></html>"))
	})
	if out := must(t, s, Fetch, map[string]any{"url": base}); !strings.Contains(out, "café") {
		t.Fatalf("want café in:\n%s", out)
	}
}

func TestFetchRefusesWhatIsNotText(t *testing.T) {
	s, _ := webSet(t, nil)
	base := serve(t, func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/pdf")
		w.Write([]byte("%PDF-1.7"))
	})
	_, err := call(t, s, Fetch, map[string]any{"url": base})
	if err == nil || !strings.Contains(err.Error(), "application/pdf") {
		t.Fatalf("err %v", err)
	}
	for _, bad := range []string{"file:///etc/passwd", "ftp://example.com/x", "/relative"} {
		if _, err := call(t, s, Fetch, map[string]any{"url": bad}); err == nil {
			t.Errorf("%s: want an error", bad)
		}
	}
}

func TestFetchStopsAfterTooManyRedirects(t *testing.T) {
	s, _ := webSet(t, nil)
	base := serve(t, func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, r.URL.Path+"x", http.StatusFound)
	})
	_, err := call(t, s, Fetch, map[string]any{"url": base + "/"})
	if err == nil || !strings.Contains(err.Error(), "redirects") {
		t.Fatalf("err %v", err)
	}
}

func TestFetchReachesOnlyPublicAddresses(t *testing.T) {
	s, _ := webSet(t, nil)
	s.allowPrivate = false
	hit := false
	base := serve(t, func(w http.ResponseWriter, r *http.Request) { hit = true })
	_, err := call(t, s, Fetch, map[string]any{"url": base})
	if err == nil || !strings.Contains(err.Error(), "not a public internet address") {
		t.Fatalf("err %v", err)
	}
	if hit {
		t.Fatal("the local server was reached")
	}
	for addr, want := range map[string]bool{
		"93.184.215.14": true, "2606:4700::1111": true,
		"127.0.0.1": false, "::1": false, "10.1.2.3": false, "172.16.0.1": false, "192.168.1.1": false,
		"169.254.169.254": false, "100.100.1.1": false, "0.0.0.0": false, "0.1.2.3": false,
		"fd00::1": false, "fe80::1": false, "::ffff:127.0.0.1": false, "224.0.0.1": false,
	} {
		if got := public(netip.MustParseAddr(addr)); got != want {
			t.Errorf("public(%s) = %v, want %v", addr, got, want)
		}
	}
}

func TestSearchListsResults(t *testing.T) {
	s, brave := webSet(t, nil)
	brave.Handle = func(r bravetest.Request) bravetest.Reply {
		return bravetest.Reply{Results: []bravetest.Result{
			{Title: "Noodle &amp; Co", URL: "https://example.com/a", Description: "Open <strong>late</strong>, wonton soup", Age: "2 days ago"},
			{Title: "Second", URL: "https://example.com/b"},
		}}
	}
	out := must(t, s, Search, map[string]any{"query": " late wonton soup ", "count": 50})
	want := "1. Noodle & Co\n   https://example.com/a\n   Open late, wonton soup (2 days ago)\n2. Second\n   https://example.com/b"
	if out != want {
		t.Fatalf("got\n%s\nwant\n%s", out, want)
	}
	reqs := brave.Requests()
	if len(reqs) != 1 || reqs[0].Query != "late wonton soup" || reqs[0].Count != MaxSearchCount || reqs[0].Token != "test-key" {
		t.Fatalf("requests %+v", reqs)
	}
	must(t, s, Search, map[string]any{"query": "x"})
	if got := brave.Requests()[1].Count; got != DefaultSearchCount {
		t.Fatalf("default count %d", got)
	}
}

type fakeSearcher struct{ reply SearchReply }

func (f fakeSearcher) Search(context.Context, string, int) (SearchReply, error) { return f.reply, nil }

// A backend's answer follows the results, marked as the search model's.
func TestSearchShowsTheSearchModelsAnswer(t *testing.T) {
	s, _ := webSet(t, func(o *Options) {
		o.Search = fakeSearcher{SearchReply{Results: []SearchResult{{URL: "https://example.com/x"}}, Answer: "It opens at 9."}}
	})
	out := must(t, s, Search, map[string]any{"query": "x"})
	want := "1. https://example.com/x\n   https://example.com/x\n\nAnswer written by the search model from these sources (check it against them before relying on it):\nIt opens at 9."
	if out != want {
		t.Fatalf("got\n%s\nwant\n%s", out, want)
	}
}

func TestSearchReportsEmptyAndFailedSearches(t *testing.T) {
	s, brave := webSet(t, nil)
	if out := must(t, s, Search, map[string]any{"query": "nothing"}); out != `No results for "nothing".` {
		t.Fatalf("empty: %s", out)
	}
	brave.Handle = func(bravetest.Request) bravetest.Reply { return bravetest.Reply{Status: 429} }
	if _, err := call(t, s, Search, map[string]any{"query": "x"}); err == nil || !strings.Contains(err.Error(), "rate-limited") {
		t.Fatalf("429: %v", err)
	}
	brave.Handle = func(bravetest.Request) bravetest.Reply {
		return bravetest.Reply{Status: 401, Body: `{"error":"bad token"}`}
	}
	if _, err := call(t, s, Search, map[string]any{"query": "x"}); err == nil || !strings.Contains(err.Error(), "HTTP 401") {
		t.Fatalf("401: %v", err)
	}
	if _, err := call(t, s, Search, map[string]any{"query": "  "}); err == nil {
		t.Fatal("empty query: want an error")
	}
}
