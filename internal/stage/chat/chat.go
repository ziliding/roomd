// Package chat is roomd's command-line client for desk rooms: `roomd chat
// --room <id>` talks to one desk room over the stage API
// (docs/design/stage-api.md).
//
// The rules:
//
//   - It uses only the standard library, so it stands for any client of the
//     stage API and depends on nothing inside roomd.
//   - The room comes from --room. The stage URL and token come from the
//     environment variables URLEnv and TokenEnv, never from arguments, so
//     the token stays out of shell history and process listings.
//   - It opens the event stream first, then prints the room's history, so
//     nothing posted in between is lost. An event whose id the history
//     already printed is not printed again.
//   - Each non-blank line read from the input is posted as a message.
//   - It prints user, message, notice, reaction and typing events, typing
//     only when an agent starts. It ignores event types and fields it does
//     not know.
//   - Everything the server sends is passed through clean before it is
//     printed: replies are model output, and a control character such as
//     ESC would let them drive the terminal (move the cursor, set the
//     title, write the clipboard).
//   - At the end of the input it stays until every line it posted has come
//     back as a user event, no agent is typing, an agent has answered the
//     last line, and the stream has been quiet for Client.Quiet; then it
//     exits. An agent has answered once any message, notice, reaction or
//     typing event arrives after that line was posted: a run can start
//     long after the user event (a backend retrying a 429, a router call,
//     another bot's run ahead of it), and until it starts nothing is typing.
//     A line may get no answer at all (a silent turn, a router that picks no
//     one), so after Client.Wait it stops waiting for one. It also exits
//     when its context ends (an interrupt) or the stream closes.
package chat

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"
)

// The environment variables roomd chat reads.
const (
	URLEnv   = "ROOMD_STAGE_URL"   // the stage API's base URL, e.g. http://127.0.0.1:8650
	TokenEnv = "ROOMD_STAGE_TOKEN" // the bearer token
)

// DefaultQuiet is how long the stream must be quiet, after the input ends,
// before the client exits.
const DefaultQuiet = 3 * time.Second

// DefaultWait is how long the client waits, after posting its last line,
// for an agent to answer it. It covers a run that Hermes starts only after
// its 429 retries (three, each at most a minute) or that waits behind
// another bot's run.
const DefaultWait = 3 * time.Minute

// HistoryLimit is how many history entries the client prints on start.
const HistoryLimit = 50

// requestTimeout bounds a history request or a post.
const requestTimeout = 30 * time.Second

// Main runs `roomd chat` with args (the arguments after "chat") and the
// environment getenv. It returns the process exit code.
func Main(ctx context.Context, args []string, getenv func(string) string, in io.Reader, out, errOut io.Writer) int {
	fs := flag.NewFlagSet("roomd chat", flag.ContinueOnError)
	fs.SetOutput(errOut)
	room := fs.String("room", "", "the desk room's id")
	fs.Usage = func() {
		fmt.Fprintf(errOut, "usage: roomd chat --room <id>\n\nThe stage URL comes from %s and the token from %s.\n", URLEnv, TokenEnv)
	}
	if err := fs.Parse(args); err != nil {
		return 2
	}
	c := Client{URL: getenv(URLEnv), Token: getenv(TokenEnv), Room: *room, Quiet: DefaultQuiet}
	if c.Room == "" || fs.NArg() > 0 {
		fs.Usage()
		return 2
	}
	var missing []string
	if c.URL == "" {
		missing = append(missing, URLEnv)
	}
	if c.Token == "" {
		missing = append(missing, TokenEnv)
	}
	if len(missing) > 0 {
		fmt.Fprintf(errOut, "roomd chat: set %s\n", strings.Join(missing, " and "))
		return 2
	}
	if err := c.Run(ctx, in, out); err != nil {
		fmt.Fprintf(errOut, "roomd chat: %v\n", err)
		return 1
	}
	return 0
}

// Client talks to one desk room.
type Client struct {
	URL   string // the stage API's base URL
	Token string
	Room  string
	Quiet time.Duration // 0: DefaultQuiet
	Wait  time.Duration // 0: DefaultWait
	HTTP  *http.Client  // nil: http.DefaultClient
}

// event is one SSE event as the client reads it. Its payload's fields are
// the union of the event types the client prints.
type event struct {
	typ  string
	ID   string `json:"id"`
	Text string `json:"text"`
	// message, notice, reaction, typing
	Agent string `json:"agent"`
	// reaction
	Key string `json:"key"`
	// typing
	On bool `json:"on"`
}

// historyEntry is one entry of the history.
type historyEntry struct {
	ID     string `json:"id"`
	Sender string `json:"sender"`
	Text   string `json:"text"`
}

// Run prints the history, then posts each line of in and prints the
// room's events to out until the input has ended and the room is quiet,
// ctx ends, or the stream closes.
func (c *Client) Run(ctx context.Context, in io.Reader, out io.Writer) error {
	quiet := c.Quiet
	if quiet == 0 {
		quiet = DefaultQuiet
	}
	wait := c.Wait
	if wait == 0 {
		wait = DefaultWait
	}
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()

	body, err := c.open(ctx)
	if err != nil {
		return err
	}
	defer body.Close()
	events := make(chan event, 64)
	go readEvents(ctx, body, events)

	history, err := c.history(ctx)
	if err != nil {
		return err
	}
	seen := map[string]bool{}
	for _, h := range history {
		seen[h.ID] = true
		fmt.Fprintf(out, "[%s] %s\n", speaker(h.Sender), clean(h.Text))
	}

	lines := make(chan string)
	go func() {
		defer close(lines)
		sc := bufio.NewScanner(in)
		sc.Buffer(nil, 1<<20)
		for sc.Scan() {
			select {
			case lines <- sc.Text():
			case <-ctx.Done():
				return
			}
		}
	}()

	pending := map[string]bool{} // ids of posted lines whose user event has not arrived
	typing := map[string]bool{}  // agents typing now
	inputDone := false
	answered := true    // an agent event arrived after the last line was posted
	var asked time.Time // when the last line was posted
	idle := time.NewTimer(quiet)
	defer idle.Stop()
	settled := func() bool {
		if !inputDone || len(pending) > 0 {
			return false
		}
		if !answered && time.Since(asked) < wait {
			return false
		}
		for _, on := range typing {
			if on {
				return false
			}
		}
		return true
	}
	for {
		select {
		case <-ctx.Done():
			return nil
		case line, ok := <-lines:
			if !ok {
				inputDone, lines = true, nil
				idle.Reset(quiet)
				continue
			}
			if strings.TrimSpace(line) == "" {
				continue
			}
			// Reset before posting: the reply may arrive before the post returns.
			wasAnswered, wasAsked := answered, asked
			answered, asked = false, time.Now()
			id, err := c.post(ctx, line)
			if err != nil {
				answered, asked = wasAnswered, wasAsked // nothing was sent to answer
				fmt.Fprintf(out, "! not sent: %s\n", clean(err.Error()))
				continue
			}
			if !seen[id] { // its user event may already have arrived
				pending[id] = true
			}
		case e, ok := <-events:
			if !ok {
				if ctx.Err() != nil {
					return nil
				}
				return errors.New("the event stream closed")
			}
			idle.Reset(quiet)
			if e.ID != "" {
				if seen[e.ID] {
					continue
				}
				seen[e.ID] = true
			}
			switch e.typ {
			case "message", "notice", "reaction", "typing":
				answered = true
			}
			switch e.typ {
			case "user":
				delete(pending, e.ID)
				fmt.Fprintf(out, "[you] %s\n", clean(e.Text))
			case "message":
				typing[e.Agent] = false
				fmt.Fprintf(out, "[%s] %s\n", speaker(e.Agent), clean(e.Text))
			case "notice":
				fmt.Fprintf(out, "-- %s: %s\n", speaker(e.Agent), clean(e.Text))
			case "reaction":
				fmt.Fprintf(out, "-- %s reacted %s\n", speaker(e.Agent), clean(e.Key))
			case "typing":
				if e.On && !typing[e.Agent] {
					fmt.Fprintf(out, "-- %s is typing…\n", speaker(e.Agent))
				}
				typing[e.Agent] = e.On
			}
		case <-idle.C:
			if settled() {
				return nil
			}
			idle.Reset(quiet)
		}
	}
}

// speaker names a sender or agent key for display: "you" for the user,
// otherwise the key with its first letter in upper case.
func speaker(key string) string {
	if key == "user" {
		return "you"
	}
	key = clean(key)
	r, n := utf8.DecodeRuneInString(key)
	return string(unicode.ToUpper(r)) + key[n:]
}

// clean drops the control characters (C0, DEL and C1) from text the server
// sent, keeping newlines and tabs, so that printing it cannot send the
// terminal an escape sequence. Invalid UTF-8 becomes U+FFFD, which also
// removes a lone C1 byte such as 0x9b.
func clean(s string) string {
	return strings.Map(func(r rune) rune {
		if r != '\n' && r != '\t' && unicode.IsControl(r) {
			return -1
		}
		return r
	}, s)
}

func (c *Client) endpoint(path string) string {
	return strings.TrimRight(c.URL, "/") + "/stage/rooms/" + url.PathEscape(c.Room) + path
}

func (c *Client) do(req *http.Request) (*http.Response, error) {
	req.Header.Set("Authorization", "Bearer "+c.Token)
	h := c.HTTP
	if h == nil {
		h = http.DefaultClient
	}
	resp, err := h.Do(req)
	if err != nil {
		return nil, err
	}
	if resp.StatusCode/100 != 2 {
		defer resp.Body.Close()
		switch resp.StatusCode {
		case http.StatusUnauthorized:
			return nil, fmt.Errorf("the stage API refused the token (check %s)", TokenEnv)
		case http.StatusNotFound:
			return nil, fmt.Errorf("%q is not a desk room", c.Room)
		}
		msg, _ := io.ReadAll(io.LimitReader(resp.Body, 512))
		return nil, fmt.Errorf("%s %s: %s %s", req.Method, req.URL.Path, resp.Status, bytes.TrimSpace(msg))
	}
	return resp, nil
}

// open opens the room's event stream and returns its body.
func (c *Client) open(ctx context.Context) (io.ReadCloser, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, c.endpoint("/events"), nil)
	if err != nil {
		return nil, err
	}
	req.Header.Set("Accept", "text/event-stream")
	resp, err := c.do(req)
	if err != nil {
		return nil, err
	}
	return resp.Body, nil
}

func (c *Client) history(ctx context.Context) ([]historyEntry, error) {
	ctx, cancel := context.WithTimeout(ctx, requestTimeout)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, c.endpoint(fmt.Sprintf("/messages?limit=%d", HistoryLimit)), nil)
	if err != nil {
		return nil, err
	}
	resp, err := c.do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	var out []historyEntry
	if err := json.NewDecoder(resp.Body).Decode(&out); err != nil {
		return nil, fmt.Errorf("reading the history: %w", err)
	}
	return out, nil
}

// post posts text and returns its event id.
func (c *Client) post(ctx context.Context, text string) (string, error) {
	ctx, cancel := context.WithTimeout(ctx, requestTimeout)
	defer cancel()
	b, _ := json.Marshal(map[string]string{"text": text})
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, c.endpoint("/messages"), bytes.NewReader(b))
	if err != nil {
		return "", err
	}
	req.Header.Set("Content-Type", "application/json")
	resp, err := c.do(req)
	if err != nil {
		return "", err
	}
	defer resp.Body.Close()
	var posted struct {
		ID string `json:"id"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&posted); err != nil {
		return "", fmt.Errorf("reading the reply to a post: %w", err)
	}
	return posted.ID, nil
}

// readEvents parses the SSE stream r into events until it ends, then
// closes events. Comments (heartbeats) and events whose data is not a JSON
// object are skipped.
func readEvents(ctx context.Context, r io.Reader, events chan<- event) {
	defer close(events)
	sc := bufio.NewScanner(r)
	sc.Buffer(nil, 4<<20)
	var typ string
	var data []string
	for sc.Scan() {
		line := sc.Text()
		switch {
		case line == "":
			if typ != "" && len(data) > 0 {
				e := event{typ: typ}
				if json.Unmarshal([]byte(strings.Join(data, "\n")), &e) == nil {
					select {
					case events <- e:
					case <-ctx.Done():
						return
					}
				}
			}
			typ, data = "", nil
		case strings.HasPrefix(line, ":"):
		case strings.HasPrefix(line, "event:"):
			typ = strings.TrimSpace(strings.TrimPrefix(line, "event:"))
		case strings.HasPrefix(line, "data:"):
			data = append(data, strings.TrimPrefix(strings.TrimPrefix(line, "data:"), " "))
		}
	}
}
