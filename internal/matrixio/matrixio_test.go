package matrixio

import (
	"context"
	"encoding/json"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/ziliding/hermes-roomd/internal/media"
	"maunium.net/go/mautrix"
	"maunium.net/go/mautrix/event"
)

func TestCheckRooms(t *testing.T) {
	const room = "!K2xh2cckIpNY0GU1mLjjGKFzK9MS1veWcGbeKysPcoU"
	tests := []struct {
		name          string
		joined        string // the joined_rooms list
		status        int
		body          string
		wantErr       string // "" = ok
		wantNotJoined bool
	}{
		{"unencrypted (no state event)", `["` + room + `"]`, 404, `{"errcode":"M_NOT_FOUND","error":"not found"}`, "", false},
		{"encrypted", `["` + room + `"]`, 200, `{"algorithm":"m.megolm.v1.aes-sha2"}`, "end-to-end encrypted", false},
		{"state read refused", `["` + room + `"]`, 403, `{"errcode":"M_FORBIDDEN","error":"not in room"}`, "checking encryption", false},
		// An invited bot: the server answers the state read with 404, which
		// alone would pass for an unencrypted room.
		{"invited only", `["!other"]`, 404, `{"errcode":"M_NOT_FOUND","error":"not found"}`, "", true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			var path string
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("Content-Type", "application/json")
				if strings.HasSuffix(r.URL.Path, "/joined_rooms") {
					io.WriteString(w, `{"joined_rooms":`+tt.joined+`}`)
					return
				}
				path = r.URL.EscapedPath()
				w.WriteHeader(tt.status)
				io.WriteString(w, tt.body)
			}))
			defer srv.Close()
			cli, err := mautrix.NewClient(srv.URL, "@ada:z", "tok")
			if err != nil {
				t.Fatal(err)
			}
			notJoined, err := CheckRooms(context.Background(), &Sender{cli: cli}, []string{room})
			if got := len(notJoined) == 1 && notJoined[0] == room; got != tt.wantNotJoined {
				t.Errorf("not joined %v, want the room listed: %v", notJoined, tt.wantNotJoined)
			}
			if !tt.wantNotJoined && !strings.Contains(path, "/state/m.room.encryption") {
				t.Errorf("unexpected request path %q", path)
			}
			if tt.wantErr == "" {
				if err != nil {
					t.Fatalf("want ok, got %v", err)
				}
				return
			}
			if err == nil || !strings.Contains(err.Error(), tt.wantErr) {
				t.Fatalf("err = %v, want containing %q", err, tt.wantErr)
			}
		})
	}
}

func TestSendNoticeIsTaggedAndEchoIsMarkedControl(t *testing.T) {
	var sent []byte
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		sent, _ = io.ReadAll(r.Body)
		w.Header().Set("Content-Type", "application/json")
		io.WriteString(w, `{"event_id":"$n1"}`)
	}))
	defer srv.Close()
	cli, err := mautrix.NewClient(srv.URL, "@ada:z", "tok")
	if err != nil {
		t.Fatal(err)
	}
	s := &Sender{cli: cli, msgType: event.MsgText}
	if id, err := s.SendNotice(context.Background(), "!r:z", "Reset done"); err != nil || id != "$n1" {
		t.Fatalf("SendNotice = %q, %v", id, err)
	}
	// Feed the sent content back as a synced event, as the listener would see it.
	evt := &event.Event{Type: event.EventMessage, RoomID: "!r:z", ID: "$n1", Sender: "@ada:z"}
	if err := json.Unmarshal(sent, &evt.Content); err != nil {
		t.Fatal(err)
	}
	if err := evt.Content.ParseRaw(evt.Type); err != nil {
		t.Fatal(err)
	}
	m, ok := toMessage(evt)
	if !ok || !m.Control || m.Body != "Reset done" {
		t.Fatalf("echo = %+v ok=%v (sent %s)", m, ok, sent)
	}
	if !strings.Contains(string(sent), `"msgtype":"m.notice"`) {
		t.Errorf("notice msgtype missing: %s", sent)
	}

	// An ordinary bot message is not control.
	plain := &event.Event{Type: event.EventMessage, RoomID: "!r:z", ID: "$m", Sender: "@ada:z"}
	if err := json.Unmarshal([]byte(`{"msgtype":"m.notice","body":"hi"}`), &plain.Content); err != nil {
		t.Fatal(err)
	}
	if err := plain.Content.ParseRaw(plain.Type); err != nil {
		t.Fatal(err)
	}
	if m, ok := toMessage(plain); !ok || m.Control {
		t.Fatalf("plain notice = %+v ok=%v", m, ok)
	}
}

func TestReplyReactionTypingWireShapes(t *testing.T) {
	type req struct {
		method, path string
		body         map[string]any
	}
	var got []req
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		raw, _ := io.ReadAll(r.Body)
		var body map[string]any
		_ = json.Unmarshal(raw, &body)
		got = append(got, req{r.Method, r.URL.EscapedPath(), body})
		w.Header().Set("Content-Type", "application/json")
		io.WriteString(w, `{"event_id":"$e"}`)
	}))
	defer srv.Close()
	cli, err := mautrix.NewClient(srv.URL, "@ada:z", "tok")
	if err != nil {
		t.Fatal(err)
	}
	s := &Sender{cli: cli, msgType: event.MsgText}
	ctx := context.Background()
	if _, err := s.SendReply(ctx, "!r:z", "here it is", "$req"); err != nil {
		t.Fatal(err)
	}
	if err := s.React(ctx, "!r:z", "$req", "✓"); err != nil {
		t.Fatal(err)
	}
	if err := s.Typing(ctx, "!r:z", true, 30*time.Second); err != nil {
		t.Fatal(err)
	}
	if len(got) != 3 {
		t.Fatalf("requests %+v", got)
	}
	rel, _ := got[0].body["m.relates_to"].(map[string]any)
	irt, _ := rel["m.in_reply_to"].(map[string]any)
	if !strings.Contains(got[0].path, "/send/m.room.message/") || irt["event_id"] != "$req" || got[0].body["body"] != "here it is" {
		t.Errorf("reply %+v", got[0])
	}
	if m, ok := got[0].body["m.mentions"].(map[string]any); !ok || len(m) != 0 {
		t.Errorf("reply must ping nobody: %v", got[0].body["m.mentions"])
	}
	ann, _ := got[1].body["m.relates_to"].(map[string]any)
	if !strings.Contains(got[1].path, "/send/m.reaction/") || ann["rel_type"] != "m.annotation" || ann["event_id"] != "$req" || ann["key"] != "✓" {
		t.Errorf("reaction %+v", got[1])
	}
	if got[2].method != http.MethodPut || !strings.Contains(got[2].path, "/typing/") || got[2].body["typing"] != true || got[2].body["timeout"] != float64(30000) {
		t.Errorf("typing %+v", got[2])
	}
}

func TestSendImageUploadsThenPostsMImage(t *testing.T) {
	var uploadPath, uploadType, uploadQuery string
	var uploaded []byte
	var sent map[string]any
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		raw, _ := io.ReadAll(r.Body)
		w.Header().Set("Content-Type", "application/json")
		if strings.Contains(r.URL.Path, "/media/") {
			uploadPath, uploadType, uploadQuery, uploaded = r.URL.Path, r.Header.Get("Content-Type"), r.URL.RawQuery, raw
			io.WriteString(w, `{"content_uri":"mxc://example.com/abc"}`)
			return
		}
		_ = json.Unmarshal(raw, &sent)
		io.WriteString(w, `{"event_id":"$img"}`)
	}))
	defer srv.Close()
	cli, err := mautrix.NewClient(srv.URL, "@ada:z", "tok")
	if err != nil {
		t.Fatal(err)
	}
	s := &Sender{cli: cli, msgType: event.MsgText}
	img := media.Image{Alt: "a cat", MIME: "image/png", Data: []byte("PNGDATA"), Width: 3, Height: 2}
	evID, err := s.SendImage(context.Background(), "!r:z", img, "$req")
	if err != nil || evID != "$img" {
		t.Fatalf("event %q err %v", evID, err)
	}
	if !strings.HasSuffix(uploadPath, "/_matrix/media/v3/upload") || uploadType != "image/png" || string(uploaded) != "PNGDATA" || !strings.Contains(uploadQuery, "filename=image.png") {
		t.Errorf("upload %q %q %q %q", uploadPath, uploadType, uploadQuery, uploaded)
	}
	info, _ := sent["info"].(map[string]any)
	rel, _ := sent["m.relates_to"].(map[string]any)
	irt, _ := rel["m.in_reply_to"].(map[string]any)
	if sent["msgtype"] != "m.image" || sent["url"] != "mxc://example.com/abc" || sent["body"] != "a cat" ||
		info["mimetype"] != "image/png" || info["size"] != float64(7) || info["w"] != float64(3) || info["h"] != float64(2) || irt["event_id"] != "$req" {
		t.Errorf("m.image content %v", sent)
	}

	// Without a reply target there is no relation.
	sent = nil
	if _, err := s.SendImage(context.Background(), "!r:z", img, ""); err != nil {
		t.Fatal(err)
	}
	if _, has := sent["m.relates_to"]; has {
		t.Errorf("unexpected relation %v", sent["m.relates_to"])
	}
}

func TestImageMessages(t *testing.T) {
	tests := []struct {
		name, content string
		ok            bool
		want          Message
	}{
		{"image without caption", `{"msgtype":"m.image","body":"cat.jpg","url":"mxc://example.com/a","info":{"mimetype":"image/jpeg","size":1234}}`,
			true, Message{Image: &ImageRef{URL: "mxc://example.com/a", MIME: "image/jpeg", Name: "cat.jpg", Size: 1234}}},
		{"image with caption", `{"msgtype":"m.image","body":"Ada, look at this","filename":"cat.jpg","url":"mxc://example.com/a","m.mentions":{"user_ids":["@ada:z"]}}`,
			true, Message{Body: "Ada, look at this", Mentions: []string{"@ada:z"}, Image: &ImageRef{URL: "mxc://example.com/a", Name: "cat.jpg"}}},
		{"encrypted image", `{"msgtype":"m.image","body":"cat.jpg","file":{"url":"mxc://example.com/a","iv":"x","v":"v2"}}`,
			true, Message{Image: &ImageRef{URL: "mxc://example.com/a", Name: "cat.jpg", Key: `{"iv":"x","v":"v2"}`}}},
		{"image without media is dropped", `{"msgtype":"m.image","body":"cat.jpg"}`, false, Message{}},
		{"video is dropped", `{"msgtype":"m.video","body":"v.mp4","url":"mxc://example.com/v"}`, false, Message{}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			evt := &event.Event{Type: event.EventMessage, RoomID: "!r:z", ID: "$i", Sender: "@alex:z"}
			if err := json.Unmarshal([]byte(tt.content), &evt.Content); err != nil {
				t.Fatal(err)
			}
			if err := evt.Content.ParseRaw(evt.Type); err != nil {
				t.Fatal(err)
			}
			m, ok := toMessage(evt)
			if ok != tt.ok {
				t.Fatalf("ok = %v (%+v)", ok, m)
			}
			if !ok {
				return
			}
			if m.Body != tt.want.Body || strings.Join(m.Mentions, ",") != strings.Join(tt.want.Mentions, ",") || m.Image == nil || *m.Image != *tt.want.Image {
				t.Fatalf("got %+v image %+v", m, m.Image)
			}
		})
	}
}

func TestDownloadLimit(t *testing.T) {
	var path string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		path = r.URL.Path
		io.WriteString(w, "0123456789")
	}))
	defer srv.Close()
	cli, err := mautrix.NewClient(srv.URL, "@ada:z", "tok")
	if err != nil {
		t.Fatal(err)
	}
	s := &Sender{cli: cli}
	data, err := s.Download(context.Background(), "mxc://example.com/abc", "", 10)
	if err != nil || string(data) != "0123456789" || path != "/_matrix/client/v1/media/download/example.com/abc" {
		t.Fatalf("data %q err %v path %q", data, err, path)
	}
	if _, err := s.Download(context.Background(), "mxc://example.com/abc", "", 9); err == nil {
		t.Fatal("over the limit must fail")
	}
	if _, err := s.Download(context.Background(), "https://example.com/x", "", 9); err == nil {
		t.Fatal("not an mxc URI must fail")
	}
}

func TestToReaction(t *testing.T) {
	parse := func(content string) *event.Event {
		evt := &event.Event{Type: event.EventReaction, RoomID: "!r:z", ID: "$x", Sender: "@alex:z", Timestamp: 7}
		if err := json.Unmarshal([]byte(content), &evt.Content); err != nil {
			t.Fatal(err)
		}
		if err := evt.Content.ParseRaw(evt.Type); err != nil {
			t.Fatal(err)
		}
		return evt
	}
	m, ok := toReaction(parse(`{"m.relates_to":{"rel_type":"m.annotation","event_id":"$b1","key":"⏩"}}`))
	if !ok || m.Reaction == nil || *m.Reaction != (Reaction{Target: "$b1", Key: "⏩"}) ||
		m.Sender != "@alex:z" || m.RoomID != "!r:z" || m.EventID != "$x" || m.Body != "" {
		t.Fatalf("reaction = %+v ok=%v", m, ok)
	}
	for _, bad := range []string{
		`{}`,
		`{"m.relates_to":{"rel_type":"m.annotation","event_id":"$b1"}}`,
		`{"m.relates_to":{"rel_type":"m.annotation","key":"⏩"}}`,
		`{"m.relates_to":{"rel_type":"m.reference","event_id":"$b1","key":"⏩"}}`,
	} {
		if m, ok := toReaction(parse(bad)); ok {
			t.Errorf("toReaction(%s) = %+v, want dropped", bad, m)
		}
	}
}

// Listen accepts only the configured user's invites, only to its rooms, as
// soon as a sync delivers them.
func TestListenAcceptsTheUsersInvites(t *testing.T) {
	invite := func(from string) string {
		return `{"invite_state":{"events":[{"type":"m.room.member","state_key":"@ada:z","sender":"` + from +
			`","content":{"membership":"invite"}}]}}`
	}
	var mu sync.Mutex
	var joins []string
	syncs := 0
	joined := make(chan struct{}, 4)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		mu.Lock()
		defer mu.Unlock()
		switch {
		case strings.HasSuffix(r.URL.Path, "/filter"):
			io.WriteString(w, `{"filter_id":"f1"}`)
		case strings.HasSuffix(r.URL.Path, "/sync"):
			syncs++
			if syncs == 1 {
				io.WriteString(w, `{"next_batch":"s1","rooms":{"invite":{"!mine":`+invite("@alex:z")+
					`,"!theirs":`+invite("@mallory:z")+`,"!other":`+invite("@alex:z")+`}}}`)
				return
			}
			time.Sleep(5 * time.Millisecond)
			io.WriteString(w, `{"next_batch":"s2"}`)
		case r.Method == http.MethodPost && strings.HasSuffix(r.URL.Path, "/join"):
			joins = append(joins, r.URL.Path)
			io.WriteString(w, `{"room_id":"!mine"}`)
			joined <- struct{}{}
		default: // the encryption read after joining: unencrypted
			w.WriteHeader(http.StatusNotFound)
			io.WriteString(w, `{"errcode":"M_NOT_FOUND"}`)
		}
	}))
	defer srv.Close()
	cli, err := mautrix.NewClient(srv.URL, "@ada:z", "tok")
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() {
		Listen(ctx, &Sender{cli: cli}, []string{"!mine", "!theirs"}, time.Now(), "@alex:z", slog.New(slog.NewTextHandler(io.Discard, nil)), func(Message) {})
		close(done)
	}()
	select {
	case <-joined:
	case <-time.After(5 * time.Second):
		t.Fatal("no join request")
	}
	for { // let a few more syncs pass, so any other join would have been sent
		mu.Lock()
		n := syncs
		mu.Unlock()
		if n >= 3 {
			break
		}
		time.Sleep(time.Millisecond)
	}
	cancel()
	<-done
	mu.Lock()
	defer mu.Unlock()
	if len(joins) != 1 || !strings.Contains(joins[0], "!mine") {
		t.Fatalf("join requests %v; want only !mine", joins)
	}
}
