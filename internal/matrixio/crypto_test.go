package matrixio

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/base64"
	"encoding/json"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"net/url"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/ziliding/hermes-roomd/internal/media"
	"maunium.net/go/mautrix"
	"maunium.net/go/mautrix/crypto/attachment"
	"maunium.net/go/mautrix/crypto/cryptohelper"
	"maunium.net/go/mautrix/crypto/olm"
	"maunium.net/go/mautrix/crypto/ssss"
	"maunium.net/go/mautrix/event"
	"maunium.net/go/mautrix/id"
)

// keyServer fakes the homeserver's key endpoints for one device: it keeps
// the device keys uploaded to it and serves them back on /keys/query.
type keyServer struct {
	mu         sync.Mutex
	deviceKeys json.RawMessage // nil until a client uploads them
	uploads    int             // uploads that carried device keys
}

func (k *keyServer) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	k.mu.Lock()
	defer k.mu.Unlock()
	w.Header().Set("Content-Type", "application/json")
	switch {
	case strings.HasSuffix(r.URL.Path, "/keys/upload"):
		var req struct {
			DeviceKeys json.RawMessage `json:"device_keys"`
		}
		_ = json.NewDecoder(r.Body).Decode(&req)
		if len(req.DeviceKeys) > 0 && string(req.DeviceKeys) != "null" {
			k.deviceKeys = req.DeviceKeys
			k.uploads++
		}
		io.WriteString(w, `{"one_time_key_counts":{"signed_curve25519":50}}`)
	case strings.HasSuffix(r.URL.Path, "/keys/query"):
		devices := `{}`
		if k.deviceKeys != nil {
			devices = `{"DEV1":` + string(k.deviceKeys) + `}`
		}
		io.WriteString(w, `{"device_keys":{"@ada:z":`+devices+`}}`)
	default:
		io.WriteString(w, `{}`)
	}
}

func newBot(t *testing.T, url string) *Sender {
	t.Helper()
	cli, err := mautrix.NewClient(url, "@ada:z", "tok")
	if err != nil {
		t.Fatal(err)
	}
	cli.DeviceID = "DEV1"
	return &Sender{cli: cli}
}

func TestEnableEncryptionKeepsTheDevicesKeys(t *testing.T) {
	keys := &keyServer{}
	srv := httptest.NewServer(keys)
	defer srv.Close()
	ctx := context.Background()
	log := slog.New(slog.NewTextHandler(io.Discard, nil))
	store := filepath.Join(t.TempDir(), "crypto", "ada.db")

	// First start: the device has no keys; roomd creates and uploads them.
	s := newBot(t, srv.URL)
	if err := s.EnableEncryption(ctx, store, []byte("pickle"), log); err != nil {
		t.Fatal(err)
	}
	if keys.uploads != 1 || s.cli.Crypto == nil {
		t.Fatalf("first start: %d device-key uploads, crypto %v", keys.uploads, s.cli.Crypto)
	}
	if _, ok := s.cli.Store.(*freshFilterStore); !ok {
		t.Fatalf("sync store %T, want the since-token kept in the crypto store", s.cli.Store)
	}
	s.Close()

	// Restart with the same store: the keys load and match the server's.
	s = newBot(t, srv.URL)
	if err := s.EnableEncryption(ctx, store, []byte("pickle"), log); err != nil {
		t.Fatalf("restart: %v", err)
	}
	s.Close()
	if keys.uploads != 1 {
		t.Fatalf("restart uploaded device keys again (%d uploads)", keys.uploads)
	}

	// An empty store for a device that has keys on the server: refused.
	s = newBot(t, srv.URL)
	err := s.EnableEncryption(ctx, filepath.Join(t.TempDir(), "ada.db"), []byte("pickle"), log)
	if err == nil || !strings.Contains(err.Error(), "fresh access token") {
		t.Fatalf("foreign keys: err = %v, want the fresh-token advice", err)
	}
}

func TestFreshFilterStoreUploadsTheFilterEachStart(t *testing.T) {
	ctx := context.Background()
	inner := mautrix.NewMemorySyncStore()
	_ = inner.SaveFilterID(ctx, "@ada:z", "old")
	f := &freshFilterStore{SyncStore: inner}
	if got, _ := f.LoadFilterID(ctx, "@ada:z"); got != "" {
		t.Fatalf("filter %q carried over a start", got)
	}
	_ = f.SaveNextBatch(ctx, "@ada:z", "s9")
	_ = f.SaveFilterID(ctx, "@ada:z", "new")
	if got, _ := f.LoadFilterID(ctx, "@ada:z"); got != "new" {
		t.Fatalf("filter %q, want new", got)
	}
	if got, _ := inner.LoadNextBatch(ctx, "@ada:z"); got != "s9" {
		t.Fatalf("since-token %q not kept in the inner store", got)
	}
}

func TestPrepareRoomNeedsEncryptionForAnEncryptedRoom(t *testing.T) {
	var members int
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch {
		case strings.HasSuffix(r.URL.Path, "/state/m.room.encryption/"):
			io.WriteString(w, `{"algorithm":"m.megolm.v1.aes-sha2"}`)
		case strings.HasSuffix(r.URL.Path, "/members"):
			members++
			io.WriteString(w, `{"chunk":[]}`)
		default:
			t.Errorf("unexpected request %s", r.URL.Path)
		}
	}))
	defer srv.Close()
	s := newBot(t, srv.URL)
	if err := prepareRoom(context.Background(), s, "!r:z"); err == nil || !strings.Contains(err.Error(), "encryption.enabled") {
		t.Fatalf("encryption off: err = %v", err)
	}
	s.crypto = &cryptohelper.CryptoHelper{}
	s.cli.StateStore = mautrix.NewMemoryStateStore()
	if err := prepareRoom(context.Background(), s, "!r:z"); err != nil || members != 1 {
		t.Fatalf("encryption on: err = %v, member loads %d", err, members)
	}
	if enc, _ := s.cli.StateStore.IsEncrypted(context.Background(), "!r:z"); !enc {
		t.Fatal("the state store does not know the room is encrypted")
	}
}

// passCrypto "encrypts" by carrying the content as base64 JSON in the
// ciphertext, so a test can read what would have been encrypted.
type passCrypto struct{}

func (passCrypto) Encrypt(_ context.Context, _ id.RoomID, _ event.Type, content any) (*event.EncryptedEventContent, error) {
	raw, err := json.Marshal(content)
	if err != nil {
		return nil, err
	}
	return &event.EncryptedEventContent{Algorithm: id.AlgorithmMegolmV1,
		MegolmCiphertext: []byte(base64.StdEncoding.EncodeToString(raw))}, nil
}
func (passCrypto) Decrypt(context.Context, *event.Event) (*event.Event, error) { return nil, nil }
func (passCrypto) WaitForSession(context.Context, id.RoomID, id.SenderKey, id.SessionID, time.Duration) bool {
	return false
}
func (passCrypto) RequestSession(context.Context, id.RoomID, id.SenderKey, id.SessionID, id.UserID, id.DeviceID) {
}
func (passCrypto) Init(context.Context) error { return nil }

func TestEncryptedImageRoundTrip(t *testing.T) {
	var mu sync.Mutex
	var uploaded, sent []byte
	var uploadType string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		defer mu.Unlock()
		w.Header().Set("Content-Type", "application/json")
		body, _ := io.ReadAll(r.Body)
		switch {
		case strings.Contains(r.URL.Path, "/upload"):
			uploaded, uploadType = body, r.Header.Get("Content-Type")
			io.WriteString(w, `{"content_uri":"mxc://z/enc"}`)
		case strings.Contains(r.URL.Path, "/send/m.room.encrypted/"):
			sent = body
			io.WriteString(w, `{"event_id":"$img"}`)
		case strings.Contains(r.URL.Path, "/download/z/enc"):
			w.Write(uploaded)
		default:
			t.Errorf("unexpected request %s", r.URL.Path)
		}
	}))
	defer srv.Close()
	ctx := context.Background()
	s := newBot(t, srv.URL)
	s.crypto = &cryptohelper.CryptoHelper{}
	s.cli.Crypto = passCrypto{}
	s.cli.StateStore = mautrix.NewMemoryStateStore()
	_ = s.cli.StateStore.SetEncryptionEvent(ctx, "!r:z", &event.EncryptionEventContent{Algorithm: id.AlgorithmMegolmV1})

	png := []byte("\x89PNG not really, but bytes")
	if _, err := s.SendImage(ctx, "!r:z", media.Image{Alt: "cat", MIME: "image/png", Data: png}, ""); err != nil {
		t.Fatal(err)
	}
	if bytes.Contains(uploaded, []byte("PNG")) || uploadType != "application/octet-stream" {
		t.Fatalf("upload is not ciphertext: type %q", uploadType)
	}
	var enc struct {
		Ciphertext string `json:"ciphertext"`
	}
	if err := json.Unmarshal(sent, &enc); err != nil {
		t.Fatal(err)
	}
	inner, err := base64.StdEncoding.DecodeString(enc.Ciphertext)
	if err != nil {
		t.Fatal(err)
	}
	evt := &event.Event{Type: event.EventMessage, RoomID: "!r:z", ID: "$img", Sender: "@ada:z"}
	if err := json.Unmarshal(inner, &evt.Content); err != nil {
		t.Fatal(err)
	}
	if err := evt.Content.ParseRaw(evt.Type); err != nil {
		t.Fatal(err)
	}
	if c := evt.Content.AsMessage(); c.URL != "" || c.File == nil || c.Info.MimeType != "image/png" {
		t.Fatalf("content %+v: want file, no url", c)
	}

	// The receiving side: the message names the file and its key, and
	// Download decrypts it back to the original bytes.
	m, ok := toMessage(evt)
	if !ok || m.Image == nil || m.Image.URL != "mxc://z/enc" || m.Image.Key == "" {
		t.Fatalf("message %+v image %+v", m, m.Image)
	}
	got, err := s.Download(ctx, m.Image.URL, m.Image.Key, 1<<20)
	if err != nil || !bytes.Equal(got, png) {
		t.Fatalf("download = %q, %v", got, err)
	}

	// A file whose hash does not match its info is refused.
	other := attachment.NewEncryptedFile()
	otherKey, _ := json.Marshal(other)
	if _, err := s.Download(ctx, m.Image.URL, string(otherKey), 1<<20); err == nil {
		t.Fatal("a wrong key must fail")
	}
}

// With encryption the since-token persists, so an invite that arrived before
// this start never comes in the loop's syncs: Listen lists it with one sync
// without a token and accepts it.
func TestListenAcceptsInvitesPendingFromBeforeTheStart(t *testing.T) {
	var mu sync.Mutex
	var joins []string
	joined := make(chan struct{}, 4)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		mu.Lock()
		defer mu.Unlock()
		q := r.URL.Query()
		switch {
		case strings.HasSuffix(r.URL.Path, "/filter"):
			io.WriteString(w, `{"filter_id":"f1"}`)
		case strings.HasSuffix(r.URL.Path, "/sync") && q.Get("since") == "":
			if !strings.HasPrefix(q.Get("filter"), "{") {
				t.Errorf("pending-invite sync without an inline filter: %q", q.Get("filter"))
			}
			io.WriteString(w, `{"next_batch":"x","rooms":{"invite":{"!mine":{"invite_state":{"events":[`+
				`{"type":"m.room.member","state_key":"@ada:z","sender":"@alex:z","content":{"membership":"invite"}}]}}}}}`)
		case strings.HasSuffix(r.URL.Path, "/sync"):
			time.Sleep(5 * time.Millisecond)
			io.WriteString(w, `{"next_batch":"s6"}`)
		case r.Method == http.MethodPost && strings.HasSuffix(r.URL.Path, "/join"):
			joins = append(joins, r.URL.Path)
			io.WriteString(w, `{"room_id":"!mine"}`)
			joined <- struct{}{}
		case strings.HasSuffix(r.URL.Path, "/members"):
			io.WriteString(w, `{"chunk":[]}`)
		default: // the encryption read after joining: unencrypted
			w.WriteHeader(http.StatusNotFound)
			io.WriteString(w, `{"errcode":"M_NOT_FOUND"}`)
		}
	}))
	defer srv.Close()
	s := newBot(t, srv.URL)
	s.crypto = &cryptohelper.CryptoHelper{}
	s.cli.StateStore = mautrix.NewMemoryStateStore()
	store := mautrix.NewMemorySyncStore()
	_ = store.SaveNextBatch(context.Background(), "@ada:z", "s5") // from the last run
	s.cli.Store = store

	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() {
		Listen(ctx, s, []string{"!mine"}, time.Now(), "@alex:z", slog.New(slog.NewTextHandler(io.Discard, nil)), func(Message) {})
		close(done)
	}()
	select {
	case <-joined:
	case <-time.After(5 * time.Second):
		t.Fatal("the pending invite was not accepted")
	}
	cancel()
	<-done
	mu.Lock()
	defer mu.Unlock()
	if len(joins) != 1 || !strings.Contains(joins[0], "!mine") {
		t.Fatalf("join requests %v; want one, for !mine", joins)
	}
}

// xsignServer is keyServer plus the account's cross-signing: published
// public keys, secret storage holding the private ones, and the signatures
// uploaded for the device.
type xsignServer struct {
	keyServer
	ssk         id.Ed25519                 // the published self-signing key ("" = no cross-signing)
	accountData map[string]json.RawMessage // by type
	sigUploads  int
	signedBy    string // key id of the uploaded device signature
}

func (x *xsignServer) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	path := r.URL.Path
	switch {
	case strings.Contains(path, "/account_data/"):
		escaped := r.URL.EscapedPath() // a key id may hold a "/"
		typ, _ := url.PathUnescape(escaped[strings.LastIndex(escaped, "/")+1:])
		w.Header().Set("Content-Type", "application/json")
		if data, ok := x.accountData[typ]; ok {
			w.Write(data)
			return
		}
		w.WriteHeader(http.StatusNotFound)
		io.WriteString(w, `{"errcode":"M_NOT_FOUND"}`)
	case strings.HasSuffix(path, "/keys/signatures/upload"):
		var req map[string]map[string]struct {
			Signatures map[string]map[string]string `json:"signatures"`
		}
		_ = json.NewDecoder(r.Body).Decode(&req)
		x.mu.Lock()
		x.sigUploads++
		for keyID := range req["@ada:z"]["DEV1"].Signatures["@ada:z"] {
			x.signedBy = keyID
		}
		x.mu.Unlock()
		io.WriteString(w, `{"failures":{}}`)
	case strings.HasSuffix(path, "/keys/query"):
		x.mu.Lock()
		defer x.mu.Unlock()
		var dev map[string]any
		_ = json.Unmarshal(x.deviceKeys, &dev)
		if x.signedBy != "" {
			dev["signatures"].(map[string]any)["@ada:z"].(map[string]any)[x.signedBy] = "sig"
		}
		resp := map[string]any{"device_keys": map[string]any{"@ada:z": map[string]any{"DEV1": dev}}}
		if x.ssk != "" {
			resp["self_signing_keys"] = map[string]any{"@ada:z": map[string]any{
				"user_id": "@ada:z", "usage": []string{"self_signing"}, "keys": map[string]string{"ed25519:" + x.ssk.String(): x.ssk.String()}}}
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(resp)
	default:
		x.keyServer.ServeHTTP(w, r)
	}
}

// newXsignServer returns a server whose account has cross-signing keys kept
// in secret storage, and that storage's recovery key.
func newXsignServer(t *testing.T) (*xsignServer, string) {
	t.Helper()
	key, err := ssss.NewKey("")
	if err != nil {
		t.Fatal(err)
	}
	x := &xsignServer{accountData: map[string]json.RawMessage{}}
	put := func(typ string, v any) {
		raw, err := json.Marshal(v)
		if err != nil {
			t.Fatal(err)
		}
		x.accountData[typ] = raw
	}
	put("m.secret_storage.default_key", map[string]string{"key": key.ID})
	put("m.secret_storage.key."+key.ID, key.Metadata)
	for _, typ := range []string{"m.cross_signing.master", "m.cross_signing.self_signing", "m.cross_signing.user_signing"} {
		seed := make([]byte, 32)
		_, _ = rand.Read(seed)
		if typ == "m.cross_signing.self_signing" {
			pk, err := olm.NewPKSigningFromSeed(seed)
			if err != nil {
				t.Fatal(err)
			}
			x.ssk = pk.PublicKey()
		}
		put(typ, map[string]any{"encrypted": map[string]any{key.ID: key.Encrypt(typ, seed)}})
	}
	return x, key.RecoveryKey()
}

func TestCrossSignDevice(t *testing.T) {
	ctx := context.Background()
	log := slog.New(slog.NewTextHandler(io.Discard, nil))
	start := func(t *testing.T, x *xsignServer) *Sender {
		t.Helper()
		srv := httptest.NewServer(x)
		t.Cleanup(srv.Close)
		s := newBot(t, srv.URL)
		if err := s.EnableEncryption(ctx, filepath.Join(t.TempDir(), "ada.db"), []byte("pickle"), log); err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { s.Close() })
		return s
	}

	t.Run("signs an unsigned device once", func(t *testing.T) {
		x, recovery := newXsignServer(t)
		s := start(t, x)
		if err := s.CrossSignDevice(ctx, recovery, log); err != nil {
			t.Fatal(err)
		}
		if x.sigUploads != 1 || x.signedBy != "ed25519:"+x.ssk.String() {
			t.Fatalf("%d signature uploads, signed by %q; want one by the self-signing key", x.sigUploads, x.signedBy)
		}
		if s.crypto.Machine().CrossSigningKeys != nil {
			t.Fatal("the private cross-signing keys stay in memory")
		}
		if err := s.CrossSignDevice(ctx, recovery, log); err != nil || x.sigUploads != 1 {
			t.Fatalf("signed device signed again: %v, %d uploads", err, x.sigUploads)
		}
	})
	t.Run("without a recovery key only warns", func(t *testing.T) {
		x, _ := newXsignServer(t)
		s := start(t, x)
		if err := s.CrossSignDevice(ctx, "", log); err != nil || x.sigUploads != 0 {
			t.Fatalf("err %v, %d uploads", err, x.sigUploads)
		}
	})
	t.Run("a wrong recovery key fails", func(t *testing.T) {
		x, _ := newXsignServer(t)
		_, other := newXsignServer(t)
		s := start(t, x)
		if err := s.CrossSignDevice(ctx, other, log); err == nil || !strings.Contains(err.Error(), "does not open") {
			t.Fatalf("err = %v", err)
		}
	})
	t.Run("secret storage out of step with the published keys fails", func(t *testing.T) {
		x, recovery := newXsignServer(t)
		other, _ := newXsignServer(t)
		x.ssk = other.ssk
		s := start(t, x)
		if err := s.CrossSignDevice(ctx, recovery, log); err == nil || !strings.Contains(err.Error(), "were the keys reset") || x.sigUploads != 0 {
			t.Fatalf("err = %v, %d uploads", err, x.sigUploads)
		}
	})
	t.Run("an account without cross-signing fails", func(t *testing.T) {
		x, recovery := newXsignServer(t)
		x.ssk = ""
		s := start(t, x)
		if err := s.CrossSignDevice(ctx, recovery, log); err == nil || !strings.Contains(err.Error(), "no cross-signing keys") {
			t.Fatalf("err = %v", err)
		}
	})
}
