package chat_test

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/ziliding/hermes-roomd/internal/stage/chat"
)

// Text from the server reaches the terminal without its control
// characters: a reply carrying ESC, BEL or a C1 byte cannot clear the
// screen, set the title or write the clipboard. Newlines and tabs stay.
func TestChatDropsControlCharacters(t *testing.T) {
	esc := func(v any) string { b, _ := json.Marshal(v); return string(b) }
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.Method == http.MethodGet && r.URL.Path == "/stage/rooms/desk/messages":
			fmt.Fprint(w, esc([]map[string]any{
				{"id": "$h1", "sender": "ada\x1b[2J", "text": "copy\x1b]52;c;aGk=\x07 me", "ts": 1},
			}))
		case r.Method == http.MethodGet && r.URL.Path == "/stage/rooms/desk/events":
			w.Header().Set("Content-Type", "text/event-stream")
			fmt.Fprintf(w, "event: message\ndata: %s\n\n", esc(map[string]any{
				"id": "$m1", "agent": "ada", "text": "\x1b[31mred\x1b[0m\tand\u009b2Jline\nnext", "ts": 2, "room": "desk",
			}))
			fmt.Fprintf(w, "event: notice\ndata: %s\n\n", esc(map[string]any{
				"id": "$n1", "agent": "ada", "text": "bell\x07\x7f", "ts": 3, "room": "desk",
			}))
			fmt.Fprintf(w, "event: reaction\ndata: %s\n\n", esc(map[string]any{
				"agent": "ada", "target": "$m1", "key": "✓\x1b[8m", "room": "desk",
			}))
			w.(http.Flusher).Flush()
			<-r.Context().Done()
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	var out bytes.Buffer
	c := chat.Client{URL: srv.URL, Token: "t", Room: "desk", Quiet: 200 * time.Millisecond}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if err := c.Run(ctx, strings.NewReader(""), &out); err != nil {
		t.Fatalf("run: %v\n%q", err, out.String())
	}
	want := "[Ada[2J] copy]52;c;aGk= me\n" +
		"[Ada] [31mred[0m\tand2Jline\nnext\n" +
		"-- Ada: bell\n" +
		"-- Ada reacted ✓[8m\n"
	if out.String() != want {
		t.Fatalf("output:\n%q\nwant:\n%q", out.String(), want)
	}
	if strings.ContainsAny(out.String(), "\x1b\x07\x7f\u009b") {
		t.Fatalf("a control character reached the output: %q", out.String())
	}
}

// A message may get no reply at all (a silent turn, a router that picks no
// one). Then roomd chat waits Client.Wait after posting, not forever, and
// not just Client.Quiet.
func TestChatGivesUpOnAReplyAfterWait(t *testing.T) {
	posted := make(chan struct{})
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.Method == http.MethodGet && r.URL.Path == "/stage/rooms/desk/messages":
			fmt.Fprint(w, "[]")
		case r.Method == http.MethodPost && r.URL.Path == "/stage/rooms/desk/messages":
			w.WriteHeader(http.StatusAccepted)
			fmt.Fprint(w, `{"id":"$p1"}`)
			close(posted)
		case r.Method == http.MethodGet && r.URL.Path == "/stage/rooms/desk/events":
			w.Header().Set("Content-Type", "text/event-stream")
			w.(http.Flusher).Flush()
			select {
			case <-posted:
			case <-r.Context().Done():
				return
			}
			fmt.Fprint(w, "event: user\ndata: {\"id\":\"$p1\",\"text\":\"hi\",\"ts\":1,\"room\":\"desk\"}\n\n")
			w.(http.Flusher).Flush()
			<-r.Context().Done()
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	var out bytes.Buffer
	const quiet, wait = 50 * time.Millisecond, 600 * time.Millisecond
	c := chat.Client{URL: srv.URL, Token: "t", Room: "desk", Quiet: quiet, Wait: wait}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	start := time.Now()
	if err := c.Run(ctx, strings.NewReader("hi\n"), &out); err != nil {
		t.Fatalf("run: %v\n%q", err, out.String())
	}
	took := time.Since(start)
	if ctx.Err() != nil {
		t.Fatalf("chat did not exit after Wait:\n%s", out.String())
	}
	if took < wait {
		t.Fatalf("chat exited after %v, before Wait (%v) had passed with no reply", took, wait)
	}
	if out.String() != "[you] hi\n" {
		t.Fatalf("output %q", out.String())
	}
}
