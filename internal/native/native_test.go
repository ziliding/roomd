package native

import (
	"context"
	"errors"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/ziliding/hermes-roomd/internal/hermes"
	"github.com/ziliding/hermes-roomd/internal/native/nativetest"
	"github.com/ziliding/hermes-roomd/internal/transcript"
)

const persona = "You are Eve."

func newRunner(t *testing.T, srv *nativetest.Server, mod func(*Options)) (*Runner, *transcript.Store) {
	t.Helper()
	store, err := transcript.Open(context.Background(), ":memory:")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { store.Close() })
	o := Options{Client: NewClient(srv.URL, "k", "flash"), History: store, Persona: persona, MaxMessages: 60, DropTo: 30}
	if mod != nil {
		mod(&o)
	}
	return New(o), store
}

// finish starts a run and waits for it to end.
func finish(t *testing.T, r *Runner, sid, input string, images ...hermes.Image) hermes.Run {
	t.Helper()
	id, err := r.Start(context.Background(), sid, "rules for eve", input, images...)
	if err != nil {
		t.Fatal(err)
	}
	return wait(t, r, id)
}

func wait(t *testing.T, r *Runner, id string) hermes.Run {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		st, err := r.Status(context.Background(), id)
		if err != nil {
			t.Fatal(err)
		}
		if st.Terminal() {
			return st
		}
		time.Sleep(2 * time.Millisecond)
	}
	t.Fatalf("run %s did not end", id)
	return hermes.Run{}
}

func roles(msgs []nativetest.Message) string {
	var b []string
	for _, m := range msgs {
		b = append(b, m.Role+":"+m.Content)
	}
	return strings.Join(b, " | ")
}

func TestRunsCarryTheSessionHistory(t *testing.T) {
	srv := nativetest.New(t)
	srv.Handle = func(n int, _ nativetest.Request) nativetest.Reply {
		return nativetest.Reply{Content: []string{"", "hi Alex", "<think>hmm</think>\nfine"}[n]}
	}
	r, _ := newRunner(t, srv, func(o *Options) { v := 0.8; o.Client.Temperature = &v; o.Client.MaxTokens = 512 })
	if st := finish(t, r, "s1", "hello"); st.Status != hermes.StatusCompleted || st.Output != "hi Alex" {
		t.Fatalf("first run %+v", st)
	}
	if st := finish(t, r, "s1", "how are you"); st.Output != "fine" {
		t.Fatalf("second run %+v (a think block is removed)", st)
	}
	reqs := srv.Requests()
	want := "system:" + persona + "\n\nrules for eve | user:hello | assistant:hi Alex | user:how are you"
	if got := roles(reqs[1].Messages); got != want {
		t.Fatalf("second call\n got %s\nwant %s", got, want)
	}
	if reqs[0].Messages[0].Content != reqs[1].Messages[0].Content {
		t.Fatal("the system message changed between calls")
	}
	if reqs[0].Model != "flash" || reqs[0].Temperature == nil || *reqs[0].Temperature != 0.8 || reqs[0].MaxTokens != 512 {
		t.Fatalf("request %+v", reqs[0])
	}
}

// Temperature and max_tokens stay out of the request when unset, so the
// endpoint's defaults apply.
func TestUnsetSamplingIsOmitted(t *testing.T) {
	srv := nativetest.New(t)
	r, _ := newRunner(t, srv, nil)
	finish(t, r, "s1", "hello")
	raw := string(srv.Requests()[0].Raw)
	if strings.Contains(raw, "temperature") || strings.Contains(raw, "max_tokens") {
		t.Fatalf("request %s", raw)
	}
}

// A new session id (after !reset) starts with no history.
func TestANewSessionStartsEmpty(t *testing.T) {
	srv := nativetest.New(t)
	r, _ := newRunner(t, srv, nil)
	finish(t, r, "g1", "hello")
	finish(t, r, "g2", "again")
	if got := roles(srv.Requests()[1].Messages); got != "system:"+persona+"\n\nrules for eve | user:again" {
		t.Fatalf("new session sent %s", got)
	}
}

// A failed run stores nothing, so the next run sends the same history.
func TestAFailedRunStoresNothing(t *testing.T) {
	srv := nativetest.New(t)
	srv.Handle = func(n int, _ nativetest.Request) nativetest.Reply {
		if n == 2 {
			return nativetest.Reply{Status: http.StatusInternalServerError, Body: "boom"}
		}
		return nativetest.Reply{Content: "ok"}
	}
	r, store := newRunner(t, srv, nil)
	finish(t, r, "s1", "one")
	st := finish(t, r, "s1", "two")
	if st.Status != hermes.StatusFailed || !strings.Contains(st.Error, "HTTP 500") {
		t.Fatalf("failed run %+v", st)
	}
	if _, err := st.Reply(); !errors.Is(err, hermes.ErrNoReply) {
		t.Fatalf("a failed run maps to %v", err)
	}
	if h, _ := store.NativeHistory(context.Background(), "s1"); len(h) != 2 {
		t.Fatalf("history after a failed run: %d messages", len(h))
	}
}

// Stop ends the run as cancelled and stores nothing, even when the model
// answers later.
func TestStopCancelsAndStoresNothing(t *testing.T) {
	srv := nativetest.New(t)
	release := make(chan struct{})
	srv.Handle = func(int, nativetest.Request) nativetest.Reply { <-release; return nativetest.Reply{Content: "late"} }
	r, store := newRunner(t, srv, nil)
	id, err := r.Start(context.Background(), "s1", "rules", "hello")
	if err != nil {
		t.Fatal(err)
	}
	for len(srv.Requests()) == 0 {
		time.Sleep(time.Millisecond)
	}
	if st, _ := r.Status(context.Background(), id); st.Status != StatusRunning || st.Terminal() {
		t.Fatalf("status while running %+v", st)
	}
	if err := r.Stop(context.Background(), id); err != nil {
		t.Fatal(err)
	}
	close(release)
	if st := wait(t, r, id); st.Status != hermes.StatusCancelled {
		t.Fatalf("stopped run %+v", st)
	}
	time.Sleep(20 * time.Millisecond)
	if h, _ := store.NativeHistory(context.Background(), "s1"); len(h) != 0 {
		t.Fatalf("a stopped run stored %d messages", len(h))
	}
}

func TestImagesNeedVision(t *testing.T) {
	img := hermes.Image{Label: "Alex's image (cat.png):", MIME: "image/png", Data: []byte("png")}
	srv := nativetest.New(t)
	r, _ := newRunner(t, srv, nil)
	if _, err := r.Start(context.Background(), "s1", "rules", "look", img); !errors.Is(err, hermes.ErrRejected) {
		t.Fatalf("images without vision: err = %v", err)
	}

	r, store := newRunner(t, srv, func(o *Options) { o.Vision = true })
	finish(t, r, "s1", "look", img)
	last := srv.Requests()[0].Messages[1]
	if len(last.Images) != 1 || last.Images[0] != "data:image/png;base64,cG5n" || last.Content != "look\nAlex's image (cat.png):" {
		t.Fatalf("user message sent %+v", last)
	}
	h, _ := store.NativeHistory(context.Background(), "s1")
	if len(h) != 2 || !strings.Contains(h[0].Body, "[Alex's image (cat.png) was attached here") || strings.Contains(h[0].Body, "base64") {
		t.Fatalf("stored user message %+v", h)
	}
}

// A reply cut short by max_tokens is still posted, marked partial.
func TestLengthFinishIsPartial(t *testing.T) {
	srv := nativetest.New(t)
	srv.Handle = func(int, nativetest.Request) nativetest.Reply {
		return nativetest.Reply{Content: "a long story that", FinishReason: "length"}
	}
	r, _ := newRunner(t, srv, nil)
	st := finish(t, r, "s1", "tell me")
	if rep, err := st.Reply(); err != nil || !rep.Partial || rep.Text != "a long story that" {
		t.Fatalf("reply %+v %v", rep, err)
	}
}

func TestSteerRefusedAndUnknownRuns(t *testing.T) {
	r, _ := newRunner(t, nativetest.New(t), nil)
	if err := r.Steer(context.Background(), "native-1", "hey"); !errors.Is(err, hermes.ErrSteerRefused) {
		t.Fatalf("steer: %v", err)
	}
	if _, err := r.Status(context.Background(), "native-99"); !errors.Is(err, hermes.ErrRunNotFound) {
		t.Fatalf("status of an unknown run: %v", err)
	}
}

// The history cap applies through the runner: the call after a drop sends
// at most drop_to earlier messages.
func TestHistoryIsCapped(t *testing.T) {
	srv := nativetest.New(t)
	r, _ := newRunner(t, srv, func(o *Options) { o.MaxMessages, o.DropTo = 4, 2 })
	for _, in := range []string{"one", "two", "three"} {
		finish(t, r, "s1", in)
	}
	if got := roles(srv.Requests()[2].Messages); got != "system:"+persona+"\n\nrules for eve | user:two | assistant:ok | user:three" {
		t.Fatalf("third call %s", got)
	}
}
