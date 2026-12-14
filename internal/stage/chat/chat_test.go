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
