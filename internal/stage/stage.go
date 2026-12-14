// Package stage is the stage API: roomd's HTTP transport for desk rooms,
// rooms that a client such as the desktop companion talks to over HTTP
// instead of Matrix (docs/design/stage-api.md).
//
// The orchestrator handles a desk room exactly as it handles a Matrix room,
// through the same two seams: a posted message enters as a
// matrixio.Message through the handler the Server is given, and each bot in
// a desk room posts through a Poster, which publishes events to the Hub.
// Clients read those events from the room's Server-Sent Events stream, and
// a room's recent conversation from its transcript.
//
// The rules:
//
//   - Every request carries "Authorization: Bearer <token>". A missing or
//     wrong token gets 401 with an empty body; the token is compared in
//     constant time. A room that is not a desk room gets 404.
//   - A posted message's sender is the configured user, so it is a trigger
//     and commands parse as in Matrix. Its event id is EventIDPrefix plus
//     128 random bits in base32. Its user event is published before the
//     orchestrator handles it, so it precedes every event it causes.
//   - Publishing never waits for a client. Each subscriber has a bounded
//     buffer; a publish that finds it full disconnects that subscriber.
//     Events published while nobody is subscribed are dropped: the
//     transcript is the record.
//   - A Poster never blocks on a client and refuses images, which desk
//     rooms do not carry in either direction.
//   - History is the transcript: the latest entries of the room, oldest
//     first, DefaultHistory of them unless the request asks for fewer or
//     more, never more than MaxHistory. A sender is "user" or the agent key.
//   - Serve ends every stream when its context ends.
package stage

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/base32"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/ziliding/hermes-roomd/internal/matrixio"
	"github.com/ziliding/hermes-roomd/internal/transcript"
)

// Limits and defaults of the API.
const (
	// MaxTextBytes is the most text one posted message may carry.
	MaxTextBytes = 64 << 10
	// maxBodyBytes bounds a POST body: room for MaxTextBytes of text even
	// when JSON escapes every byte.
	maxBodyBytes = 8 * MaxTextBytes
	// DefaultHeartbeat is how often a stream sends an SSE comment.
	DefaultHeartbeat = 25 * time.Second
	// writeTimeout drops a stream whose client stops reading.
	writeTimeout = 10 * time.Second
	// EventIDPrefix starts every event id the stage transport generates.
	EventIDPrefix = "$stage_"
	// DefaultHistory is how many entries a history request returns when it
	// names no limit; MaxHistory is the most it returns.
	DefaultHistory = 50
	MaxHistory     = 200
)

// Options configure a Server.
type Options struct {
	Token string   // the bearer token every request must carry
	User  string   // the configured user's Matrix id: the sender of posted messages
	Rooms []string // the desk rooms' ids
	// Handle is the orchestrator's inbound handler. It returns once the
	// message is recorded and queued.
	Handle func(ctx context.Context, m matrixio.Message)
	Hub    *Hub
	// Store is the transcript the history is read from.
	Store *transcript.Store
	// Agents maps each seated agent's Matrix id to its agent key, so the
	// history names senders as events do.
	Agents map[string]string
	Log    *slog.Logger
	// Heartbeat is how often a stream sends an SSE comment (0: DefaultHeartbeat).
	Heartbeat time.Duration
	Now       func() time.Time // nil: time.Now
}

// Server is the stage API's HTTP handler.
type Server struct {
	o         Options
	tokenHash [sha256.Size]byte
	mux       *http.ServeMux
}

// New returns the stage API's handler.
func New(o Options) *Server {
	if o.Heartbeat == 0 {
		o.Heartbeat = DefaultHeartbeat
	}
	if o.Now == nil {
		o.Now = time.Now
	}
	if o.Log == nil {
		o.Log = slog.New(slog.DiscardHandler)
	}
	s := &Server{o: o, tokenHash: sha256.Sum256([]byte(o.Token)), mux: http.NewServeMux()}
	s.mux.HandleFunc("POST /stage/rooms/{room}/messages", s.room(s.postMessage))
	s.mux.HandleFunc("GET /stage/rooms/{room}/events", s.room(s.events))
	s.mux.HandleFunc("GET /stage/rooms/{room}/messages", s.room(s.history))
	return s
}

// ServeHTTP checks the token, then routes the request.
func (s *Server) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	if !s.authorized(r) {
		w.WriteHeader(http.StatusUnauthorized)
		return
	}
	s.mux.ServeHTTP(w, r)
}

// authorized reports whether r carries the token. Both sides are hashed
// first, so the comparison takes the same time whatever the length.
func (s *Server) authorized(r *http.Request) bool {
	got, ok := strings.CutPrefix(r.Header.Get("Authorization"), "Bearer ")
	if !ok || s.o.Token == "" {
		return false
	}
	h := sha256.Sum256([]byte(got))
	return subtle.ConstantTimeCompare(h[:], s.tokenHash[:]) == 1
}

// room answers 404 for a path that names no desk room.
func (s *Server) room(next func(w http.ResponseWriter, r *http.Request, room string)) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		room := r.PathValue("room")
		if !slices.Contains(s.o.Rooms, room) {
			http.NotFound(w, r)
			return
		}
		next(w, r, room)
	}
}

// postMessage handles POST /stage/rooms/{room}/messages.
func (s *Server) postMessage(w http.ResponseWriter, r *http.Request, room string) {
	var body struct {
		Text string `json:"text"`
	}
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, maxBodyBytes)).Decode(&body); err != nil {
		http.Error(w, "the body must be JSON: {\"text\": \"...\"}", http.StatusBadRequest)
		return
	}
	if strings.TrimSpace(body.Text) == "" || len(body.Text) > MaxTextBytes {
		http.Error(w, fmt.Sprintf("text must be non-empty and at most %d bytes", MaxTextBytes), http.StatusBadRequest)
		return
	}
	id, err := NewEventID()
	if err != nil {
		s.o.Log.Error("stage: generating an event id", "err", err)
		http.Error(w, "", http.StatusInternalServerError)
		return
	}
	ts := s.o.Now().UnixMilli()
	s.o.Hub.Publish(room, "user", userEvent{ID: id, Text: body.Text, TS: ts, Room: room})
	// The message is roomd's once it is posted: a client that disconnects
	// now does not stop it being recorded.
	s.o.Handle(context.WithoutCancel(r.Context()), matrixio.Message{
		RoomID: room, EventID: id, Sender: s.o.User, Body: body.Text, TS: ts,
	})
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(http.StatusAccepted)
	json.NewEncoder(w).Encode(map[string]string{"id": id})
}

// history handles GET /stage/rooms/{room}/messages?limit=N: the latest N
// transcript entries, oldest first.
func (s *Server) history(w http.ResponseWriter, r *http.Request, room string) {
	limit := DefaultHistory
	if q := r.URL.Query().Get("limit"); q != "" {
		n, err := strconv.Atoi(q)
		if err != nil || n < 1 {
			http.Error(w, "limit must be a positive integer", http.StatusBadRequest)
			return
		}
		limit = min(n, MaxHistory)
	}
	entries, err := s.o.Store.Since(r.Context(), room, 0, limit)
	if err != nil {
		s.o.Log.Error("stage: reading the history", "room", room, "err", err)
		http.Error(w, "", http.StatusInternalServerError)
		return
	}
	out := make([]historyEntry, 0, len(entries))
	for _, e := range entries {
		out = append(out, historyEntry{ID: e.EventID, Sender: s.senderKey(e.Sender), Text: e.Body, TS: e.TS})
	}
	w.Header().Set("Content-Type", "application/json")
	json.NewEncoder(w).Encode(out)
}

// senderKey names a transcript sender as events do: "user" or the agent
// key. A sender that is neither keeps its Matrix id.
func (s *Server) senderKey(mxid string) string {
	if mxid == s.o.User {
		return "user"
	}
	if k, ok := s.o.Agents[mxid]; ok {
		return k
	}
	return mxid
}

// events handles GET /stage/rooms/{room}/events: the room's event stream.
func (s *Server) events(w http.ResponseWriter, r *http.Request, room string) {
	sub := s.o.Hub.Subscribe(room)
	defer s.o.Hub.Unsubscribe(sub)
	rc := http.NewResponseController(w)
	w.Header().Set("Content-Type", "text/event-stream")
	w.Header().Set("Cache-Control", "no-cache")
	w.WriteHeader(http.StatusOK)
	write := func(text string) error {
		_ = rc.SetWriteDeadline(time.Now().Add(writeTimeout)) // unsupported by some test writers
		if _, err := io.WriteString(w, text); err != nil {
			return err
		}
		return rc.Flush()
	}
	if write(": stream open\n\n") != nil {
		return
	}
	beat := time.NewTicker(s.o.Heartbeat)
	defer beat.Stop()
	for {
		select {
		case <-r.Context().Done():
			return
		case <-sub.gone:
			s.o.Log.Warn("stage: a client fell behind; its stream is closed", "room", room)
			return
		case e := <-sub.ch:
			if write("event: "+e.Type+"\ndata: "+string(e.Data)+"\n\n") != nil {
				return
			}
		case <-beat.C:
			if write(": heartbeat\n\n") != nil {
				return
			}
		}
	}
}

// Serve serves h on ln until ctx ends, then shuts down. Request contexts
// derive from ctx, so its end closes every stream.
func Serve(ctx context.Context, ln net.Listener, h http.Handler) error {
	srv := &http.Server{Handler: h, ReadHeaderTimeout: 10 * time.Second,
		BaseContext: func(net.Listener) context.Context { return ctx }}
	done := make(chan error, 1)
	go func() { done <- srv.Serve(ln) }()
	select {
	case err := <-done:
		return err
	case <-ctx.Done():
	}
	c, cancel := context.WithTimeout(context.WithoutCancel(ctx), 10*time.Second)
	defer cancel()
	err := srv.Shutdown(c)
	if serr := <-done; !errors.Is(serr, http.ErrServerClosed) {
		err = errors.Join(err, serr)
	}
	return err
}

var idEncoding = base32.StdEncoding.WithPadding(base32.NoPadding)

// NewEventID returns EventIDPrefix plus 128 random bits in base32.
func NewEventID() (string, error) {
	var b [16]byte
	if _, err := rand.Read(b[:]); err != nil {
		return "", err
	}
	return EventIDPrefix + strings.ToLower(idEncoding.EncodeToString(b[:])), nil
}

// historyEntry is one entry of a history response.
type historyEntry struct {
	ID     string `json:"id"`
	Sender string `json:"sender"`
	Text   string `json:"text"`
	TS     int64  `json:"ts"`
}

// Event payloads. Each carries its room; clients ignore fields they do not
// know.
type (
	userEvent struct {
		ID   string `json:"id"`
		Text string `json:"text"`
		TS   int64  `json:"ts"`
		Room string `json:"room"`
	}
	messageEvent struct {
		ID      string  `json:"id"`
		Agent   string  `json:"agent"`
		Text    string  `json:"text"`
		ReplyTo *string `json:"reply_to"`
		TS      int64   `json:"ts"`
		Room    string  `json:"room"`
	}
	noticeEvent struct {
		ID    string `json:"id"`
		Agent string `json:"agent"`
		Text  string `json:"text"`
		TS    int64  `json:"ts"`
		Room  string `json:"room"`
	}
	reactionEvent struct {
		Agent  string `json:"agent"`
		Target string `json:"target"`
		Key    string `json:"key"`
		Room   string `json:"room"`
	}
	typingEvent struct {
		Agent string `json:"agent"`
		On    bool   `json:"on"`
		Room  string `json:"room"`
	}
)
