package native

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/ziliding/hermes-roomd/internal/agent"
	"github.com/ziliding/hermes-roomd/internal/native/nativetest"
	"github.com/ziliding/hermes-roomd/internal/native/responsestest"
	"github.com/ziliding/hermes-roomd/internal/tasks"
	"github.com/ziliding/hermes-roomd/internal/tracing"
	"github.com/ziliding/hermes-roomd/internal/tracing/tracingtest"
	"github.com/ziliding/hermes-roomd/internal/transcript"
)

// newModelRunner is newRunner with any Model.
func newModelRunner(t *testing.T, m Model, mod func(*Options)) (*Runner, *transcript.Store) {
	t.Helper()
	store, err := transcript.Open(context.Background(), ":memory:")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { store.Close() })
	o := Options{Client: m, History: store, Persona: persona, MaxMessages: 60, DropTo: 30}
	if mod != nil {
		mod(&o)
	}
	return New(o), store
}

// A run on the Responses API sends the system message as a developer
// item, streams with store false, keys the prompt cache by session, runs
// the tool calls the model asks for and sends them back as function_call
// and function_call_output items; the history it stores continues on the
// chat API.
func TestResponsesRunWithTools(t *testing.T) {
	srv := responsestest.New(t)
	srv.Handle = func(n int, _ responsestest.Request) responsestest.Reply {
		if n == 1 {
			return responsestest.Reply{ToolCalls: []nativetest.ToolCall{{ID: "call_1", Name: "delegate", Arguments: `{"task":"check the disk"}`}}}
		}
		return responsestest.Reply{Content: "I asked a helper.", InputTokens: 50, OutputTokens: 5}
	}
	ft := &fakeTasks{}
	c := NewResponsesClient(srv.URL, "sk-test", nil, "big")
	r, store := newModelRunner(t, c, withTools(ft, AgentInfo{Name: "general"}))
	ctx := tasks.WithRunMeta(context.Background(), tasks.RunMeta{RoomID: "!r", BotKey: "eve"})
	id, err := r.Start(ctx, "s1", "rules for eve", "check the disk please")
	if err != nil {
		t.Fatal(err)
	}
	if st := wait(t, r, id); st.Status != agent.StatusCompleted || st.Output != "I asked a helper." {
		t.Fatalf("run %+v", st)
	}
	if len(ft.delegated) != 1 || ft.delegated[0].Task != "check the disk" {
		t.Fatalf("delegated %+v", ft.delegated)
	}
	reqs := srv.Requests()
	if len(reqs) != 2 {
		t.Fatalf("%d requests", len(reqs))
	}
	first, second := reqs[0], reqs[1]
	if !first.Stream || first.Store || first.Model != "big" || first.PromptCacheKey != "s1" ||
		first.Header.Get("Authorization") != "Bearer sk-test" || first.Header.Get("ChatGPT-Account-ID") != "" {
		t.Fatalf("first request %+v", first)
	}
	if strings.Join(first.Tools, ",") != "delegate,get_delegate_result,cancel_delegate" {
		t.Fatalf("tools %v", first.Tools)
	}
	if got := roleList(first.Messages); got != "developer,user" || !strings.HasPrefix(first.Messages[0].Content, persona+"\n\nrules for eve") {
		t.Fatalf("first input %s %q", got, first.Messages[0].Content)
	}
	if got := roleList(second.Messages); got != "developer,user,assistant,tool" {
		t.Fatalf("second input %s", got)
	}
	call, out := second.Messages[2], second.Messages[3]
	if len(call.ToolCalls) != 1 || call.ToolCalls[0].ID != "call_1" || call.ToolCalls[0].Name != "delegate" ||
		out.ToolCallID != "call_1" || !strings.Contains(out.Content, `"task_id":"t_1"`) {
		t.Fatalf("tool items %+v %+v", call, out)
	}
	if string(first.Raw) == "" || !strings.Contains(string(first.Raw), `"strict":false`) {
		t.Fatalf("tools sent without strict false: %s", first.Raw)
	}

	// The same session continues on the chat API from the stored history.
	chat := nativetest.New(t)
	r2, _ := newModelRunner(t, NewClient(chat.URL, "k", "flash"), withTools(ft, AgentInfo{Name: "general"}))
	r2.o.History = store
	if st := finish(t, r2, "s1", "and now?"); st.Status != agent.StatusCompleted {
		t.Fatalf("chat run %+v", st)
	}
	if got := roleList(chat.Requests()[0].Messages); got != "system,user,assistant,tool,assistant,user" {
		t.Fatalf("chat history %s", got)
	}
}

// Images go as input_image parts after their labels; a response cut by
// max_output_tokens is a partial reply; usage becomes the llm span's token
// counts.
func TestResponsesImagesAndLength(t *testing.T) {
	rec := tracingtest.Record(t)
	srv := responsestest.New(t)
	srv.Handle = func(int, responsestest.Request) responsestest.Reply {
		return responsestest.Reply{Content: "A cat, and", Incomplete: "max_output_tokens", InputTokens: 70, OutputTokens: 30}
	}
	c := NewResponsesClient(srv.URL, "sk", nil, "big")
	c.MaxTokens = 30
	r, _ := newModelRunner(t, c, func(o *Options) { o.Vision = true })
	img := agent.Image{Label: "Alex's image (cat.png):", MIME: "image/png", Data: []byte("png")}
	st := finish(t, r, "s1", "what is this?", img)
	if st.Status != agent.StatusCompleted || !st.Partial || st.Output != "A cat, and" {
		t.Fatalf("run %+v", st)
	}
	req := srv.Requests()[0]
	user := req.Messages[1]
	if req.MaxOutputTokens != 30 || user.Content != "what is this?\nAlex's image (cat.png):" ||
		len(user.Images) != 1 || user.Images[0] != "data:image/png;base64,cG5n" {
		t.Fatalf("request %+v user %+v", req, user)
	}
	llm := tracingtest.WaitNamed(t, rec, "llm", 1)[0]
	if tracingtest.Attr(llm, tracing.LLMTotalTokens) != "100" || tracingtest.Attr(llm, "llm.finish_reason") != "length" {
		t.Fatalf("llm span %v", llm.Attributes())
	}
}

// writeTokenFile writes an auth.json as codex login does, with an extra
// key roomd must keep.
func writeTokenFile(t *testing.T, access, refresh string) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "chatgpt-auth.json")
	body := map[string]any{"OPENAI_API_KEY": nil, "auth_mode": "chatgpt", "last_refresh": "2026-01-01T00:00:00Z",
		"tokens": map[string]any{"id_token": "id-0", "access_token": access, "refresh_token": refresh}}
	b, _ := json.Marshal(body)
	if err := os.WriteFile(path, b, 0o644); err != nil {
		t.Fatal(err)
	}
	return path
}

func readTokenFile(t *testing.T, path string) (map[string]any, map[string]any) {
	t.Helper()
	b, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	var f map[string]any
	if err := json.Unmarshal(b, &f); err != nil {
		t.Fatal(err)
	}
	tok, _ := f["tokens"].(map[string]any)
	return f, tok
}

func chatgptAuth(t *testing.T, path string, ts *responsestest.TokenServer) *ChatGPTAuth {
	t.Helper()
	a, err := LoadChatGPTAuth(path)
	if err != nil {
		t.Fatal(err)
	}
	a.TokenURL = ts.URL
	return a
}

// An access token that expires within RefreshBefore is refreshed before
// the call: the token endpoint gets the refresh token and Codex's client
// id, the file is rewritten with the new tokens (mode 0600, other keys
// kept), and the call carries the new token, the account id and the
// originator. A later call reuses the token.
func TestChatGPTRefreshBeforeExpiry(t *testing.T) {
	ts := responsestest.NewTokenServer(t)
	srv := responsestest.New(t)
	path := writeTokenFile(t, responsestest.JWT(time.Now().Add(2*time.Minute), "acct-1"), "refresh-0")
	c := NewResponsesClient(srv.URL, "", chatgptAuth(t, path, ts), "big")
	r, _ := newModelRunner(t, c, nil)
	for i := range 2 {
		if st := finish(t, r, "s1", "hello"); st.Status != agent.StatusCompleted {
			t.Fatalf("run %d %+v", i, st)
		}
	}
	treqs := ts.Requests()
	if len(treqs) != 1 || treqs[0].RefreshToken != "refresh-0" || treqs[0].ClientID != ChatGPTClientID || treqs[0].GrantType != "refresh_token" {
		t.Fatalf("token requests %+v", treqs)
	}
	f, tok := readTokenFile(t, path)
	newAccess, _ := tok["access_token"].(string)
	if tok["refresh_token"] != "refresh-1" || tok["id_token"] != "id-0" || tok["account_id"] != "acct-1" ||
		f["auth_mode"] != "chatgpt" || f["last_refresh"] == "2026-01-01T00:00:00Z" {
		t.Fatalf("file %v", f)
	}
	if v, ok := f["OPENAI_API_KEY"]; !ok || v != nil {
		t.Fatalf("OPENAI_API_KEY not kept: %v", f)
	}
	if st, err := os.Stat(path); err != nil || st.Mode().Perm() != 0o600 {
		t.Fatalf("file mode %v %v", st.Mode(), err)
	}
	for _, req := range srv.Requests() {
		if req.Header.Get("Authorization") != "Bearer "+newAccess || req.Header.Get("ChatGPT-Account-ID") != "acct-1" ||
			req.Header.Get("originator") != Originator || req.Header.Get("OpenAI-Beta") != "responses=experimental" {
			t.Fatalf("headers %v", req.Header)
		}
	}
	if entries, _ := os.ReadDir(filepath.Dir(path)); len(entries) != 1 {
		t.Fatalf("temporary files left: %v", entries)
	}
}

// A token valid for longer than RefreshBefore is used as it is; a token
// file replaced on disk is read again on the next call.
func TestChatGPTValidTokenAndReplacedFile(t *testing.T) {
	ts := responsestest.NewTokenServer(t)
	srv := responsestest.New(t)
	first := responsestest.JWT(time.Now().Add(time.Hour), "acct-1")
	path := writeTokenFile(t, first, "refresh-0")
	c := NewResponsesClient(srv.URL, "", chatgptAuth(t, path, ts), "big")
	if _, err := c.Chat(context.Background(), []Message{{Role: "user", Content: "hi"}}, nil); err != nil {
		t.Fatal(err)
	}
	second := responsestest.JWT(time.Now().Add(2*time.Hour), "acct-2")
	b, _ := json.Marshal(map[string]any{"tokens": map[string]any{"access_token": second, "refresh_token": "refresh-9"}})
	if err := os.WriteFile(path, b, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Chtimes(path, time.Now().Add(time.Minute), time.Now().Add(time.Minute)); err != nil {
		t.Fatal(err)
	}
	if _, err := c.Chat(context.Background(), []Message{{Role: "user", Content: "hi"}}, nil); err != nil {
		t.Fatal(err)
	}
	reqs := srv.Requests()
	if len(ts.Requests()) != 0 || reqs[0].Header.Get("Authorization") != "Bearer "+first ||
		reqs[1].Header.Get("Authorization") != "Bearer "+second || reqs[1].Header.Get("ChatGPT-Account-ID") != "acct-2" {
		t.Fatalf("token requests %d, headers %v / %v", len(ts.Requests()), reqs[0].Header, reqs[1].Header)
	}
}

// A 401 refreshes the token and sends the call once more.
func TestChatGPTUnauthorizedRefreshesOnce(t *testing.T) {
	ts := responsestest.NewTokenServer(t)
	srv := responsestest.New(t)
	srv.Handle = func(n int, _ responsestest.Request) responsestest.Reply {
		if n == 1 {
			return responsestest.Reply{Status: http.StatusUnauthorized, Body: `{"error":{"code":"token_expired","message":"expired"}}`}
		}
		return responsestest.Reply{Content: "hello"}
	}
	path := writeTokenFile(t, responsestest.JWT(time.Now().Add(time.Hour), "acct-1"), "refresh-0")
	c := NewResponsesClient(srv.URL, "", chatgptAuth(t, path, ts), "big")
	ans, err := c.Chat(context.Background(), []Message{{Role: "user", Content: "hi"}}, nil)
	if err != nil || ans.Content != "hello" {
		t.Fatalf("answer %+v err %v", ans, err)
	}
	if len(ts.Requests()) != 1 || len(srv.Requests()) != 2 {
		t.Fatalf("%d refreshes, %d calls", len(ts.Requests()), len(srv.Requests()))
	}
}

// A refresh the endpoint refuses fails the call with ErrAuth, names the
// error code and how to sign in again, and never shows a token.
func TestChatGPTRefreshRefused(t *testing.T) {
	ts := responsestest.NewTokenServer(t)
	ts.Handle = func(int, responsestest.TokenRequest) responsestest.TokenReply {
		return responsestest.TokenReply{Status: http.StatusBadRequest,
			Body: `{"error":{"code":"refresh_token_reused","message":"refresh-0 was used"}}`}
	}
	srv := responsestest.New(t)
	expired := responsestest.JWT(time.Now().Add(-time.Minute), "acct-1")
	path := writeTokenFile(t, expired, "refresh-0")
	c := NewResponsesClient(srv.URL, "", chatgptAuth(t, path, ts), "big")
	_, err := c.Chat(context.Background(), []Message{{Role: "user", Content: "hi"}}, nil)
	if !errors.Is(err, ErrAuth) || !Retryable(err) || !strings.Contains(err.Error(), "refresh_token_reused") ||
		!strings.Contains(err.Error(), "codex login") || strings.Contains(err.Error(), "refresh-0") || strings.Contains(err.Error(), expired) {
		t.Fatalf("err = %v", err)
	}
	if len(srv.Requests()) != 0 {
		t.Fatal("the call was sent without a token")
	}
	if _, tok := readTokenFile(t, path); tok["refresh_token"] != "refresh-0" {
		t.Fatalf("file changed: %v", tok)
	}
}

// A token file without a refresh token is refused at load.
func TestLoadChatGPTAuthNeedsRefreshToken(t *testing.T) {
	path := writeTokenFile(t, "a", "")
	if _, err := LoadChatGPTAuth(path); err == nil || !strings.Contains(err.Error(), "refresh_token") {
		t.Fatalf("err = %v", err)
	}
	if _, err := LoadChatGPTAuth(filepath.Join(t.TempDir(), "missing.json")); err == nil {
		t.Fatal("a missing file loaded")
	}
}

// A 429 from the primary sends the same call once to the fallback, whose
// llm span records roomd.fallback=true; the next call tries the primary
// again. A server error is not retried on the fallback.
func TestFallbackOnRateLimit(t *testing.T) {
	rec := tracingtest.Record(t)
	primary := responsestest.New(t)
	primary.Handle = func(n int, _ responsestest.Request) responsestest.Reply {
		switch n {
		case 1:
			return responsestest.Reply{Status: http.StatusTooManyRequests, Body: `{"error":{"code":"rate_limit_exceeded"}}`}
		case 2:
			return responsestest.Reply{Content: "primary again"}
		default:
			return responsestest.Reply{Status: http.StatusInternalServerError, Body: "boom"}
		}
	}
	second := nativetest.New(t)
	second.Handle = func(int, nativetest.Request) nativetest.Reply { return nativetest.Reply{Content: "from the fallback"} }
	fb := &Fallback{Primary: NewResponsesClient(primary.URL, "sk", nil, "big"), Secondary: NewClient(second.URL, "k", "small")}
	r, _ := newModelRunner(t, fb, nil)

	if st := finish(t, r, "s1", "hi"); st.Status != agent.StatusCompleted || st.Output != "from the fallback" {
		t.Fatalf("first run %+v", st)
	}
	if st := finish(t, r, "s1", "hi again"); st.Output != "primary again" {
		t.Fatalf("second run %+v", st)
	}
	if st := finish(t, r, "s1", "and again"); st.Status != agent.StatusFailed || !strings.Contains(st.Error, "HTTP 500") {
		t.Fatalf("third run %+v", st)
	}
	if len(primary.Requests()) != 3 || len(second.Requests()) != 1 {
		t.Fatalf("primary %d calls, fallback %d", len(primary.Requests()), len(second.Requests()))
	}
	if got := second.Requests()[0]; got.Model != "small" || roleList(got.Messages) != "system,user" {
		t.Fatalf("fallback request %+v", got)
	}
	llms := tracingtest.WaitNamed(t, rec, "llm", 4)
	var fellBack []string
	for _, s := range llms {
		if tracingtest.Attr(s, "roomd.fallback") == "true" {
			fellBack = append(fellBack, tracingtest.Attr(s, tracing.LLMModelName))
		}
	}
	if strings.Join(fellBack, ",") != "small" {
		t.Fatalf("spans with roomd.fallback: %v", fellBack)
	}
}

// A quota error inside the event stream and a refused token refresh both
// go to the fallback.
func TestFallbackOnQuotaAndAuth(t *testing.T) {
	primary := responsestest.New(t)
	primary.Handle = func(int, responsestest.Request) responsestest.Reply {
		return responsestest.Reply{FailCode: "usage_limit_reached"}
	}
	second := nativetest.New(t)
	fb := &Fallback{Primary: NewResponsesClient(primary.URL, "sk", nil, "big"), Secondary: NewClient(second.URL, "k", "small")}
	if ans, err := fb.Chat(context.Background(), []Message{{Role: "user", Content: "hi"}}, nil); err != nil || ans.Content != "ok" {
		t.Fatalf("quota: %+v %v", ans, err)
	}

	ts := responsestest.NewTokenServer(t)
	ts.Handle = func(int, responsestest.TokenRequest) responsestest.TokenReply {
		return responsestest.TokenReply{Status: http.StatusUnauthorized, Body: `{"error":"invalid_client"}`}
	}
	path := writeTokenFile(t, responsestest.JWT(time.Now().Add(-time.Hour), ""), "refresh-0")
	fb.Primary = NewResponsesClient(primary.URL, "", chatgptAuth(t, path, ts), "big")
	if ans, err := fb.Chat(context.Background(), []Message{{Role: "user", Content: "hi"}}, nil); err != nil || ans.Content != "ok" {
		t.Fatalf("auth: %+v %v", ans, err)
	}
	if len(second.Requests()) != 2 || len(primary.Requests()) != 1 {
		t.Fatalf("primary %d calls, fallback %d", len(primary.Requests()), len(second.Requests()))
	}
}

// roleList is the messages' roles, comma-separated.
func roleList(msgs []nativetest.Message) string {
	rs := make([]string, len(msgs))
	for i, m := range msgs {
		rs[i] = m.Role
	}
	return strings.Join(rs, ",")
}
