package native

// The token refresh below follows what the open-source Codex CLI
// (github.com/openai/codex, codex-rs/login) does: the endpoint, the client
// id, the JSON body and the auth.json layout are taken from it. No code was
// copied from Codex or from pi.

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"time"
)

// The ChatGPT sign-in's OAuth details, as Codex CLI uses them.
const (
	ChatGPTTokenURL = "https://auth.openai.com/oauth/token"
	ChatGPTClientID = "app_EMoamEEZ73f0CkXaXp7hrann"
	// ChatGPTBaseURL is the Codex backend: requests go to {base}/responses.
	ChatGPTBaseURL = "https://chatgpt.com/backend-api/codex"
)

// spentRefreshCodes are the token endpoint's error codes for a refresh
// token that can no longer be used.
var spentRefreshCodes = []string{"refresh_token_reused", "refresh_token_expired", "refresh_token_invalidated", "invalid_grant"}

// RefreshBefore is how long before its expiry an access token is refreshed.
const RefreshBefore = 5 * time.Minute

// ChatGPTAuth is a ChatGPT sign-in kept in a token file: the auth.json that
// `codex login` writes, with tokens.access_token, tokens.refresh_token,
// tokens.id_token and tokens.account_id. Token refreshes the access token
// when it expires within RefreshBefore and writes the file back atomically
// (a temporary file in the same directory, mode 0600, then a rename),
// keeping every other key as it was. One ChatGPTAuth owns one file: every
// agent of a provider shares it, and its mutex keeps two refreshes from
// spending the same refresh token. When the file changes on disk (the user
// replaced it), the next Token call reads it again. Tokens are never logged
// and never appear in errors.
type ChatGPTAuth struct {
	Path     string
	TokenURL string // default ChatGPTTokenURL
	ClientID string // default ChatGPTClientID
	HTTP     *http.Client
	Log      *slog.Logger
	Now      func() time.Time // default time.Now

	mu      sync.Mutex
	file    map[string]json.RawMessage // the file's top level, as read
	tokens  map[string]any             // its tokens object
	access  string
	account string
	expires time.Time // zero when the access token names no expiry
	modTime time.Time
}

// LoadChatGPTAuth reads the token file at path. It fails when the file is
// missing, is not JSON, or holds no refresh token.
func LoadChatGPTAuth(path string) (*ChatGPTAuth, error) {
	a := &ChatGPTAuth{Path: path, HTTP: &http.Client{Timeout: 45 * time.Second}}
	if err := a.load(); err != nil {
		return nil, err
	}
	return a, nil
}

func (a *ChatGPTAuth) now() time.Time {
	if a.Now != nil {
		return a.Now()
	}
	return time.Now()
}

func (a *ChatGPTAuth) log() *slog.Logger {
	if a.Log != nil {
		return a.Log
	}
	return slog.New(slog.DiscardHandler)
}

// load reads the file into a.
func (a *ChatGPTAuth) load() error {
	st, err := os.Stat(a.Path)
	if err != nil {
		return fmt.Errorf("token file: %w", err)
	}
	raw, err := os.ReadFile(a.Path)
	if err != nil {
		return fmt.Errorf("token file: %w", err)
	}
	var file map[string]json.RawMessage
	if err := json.Unmarshal(raw, &file); err != nil {
		return fmt.Errorf("token file %s is not a JSON object: %w", a.Path, err)
	}
	var tokens map[string]any
	if t, ok := file["tokens"]; !ok || json.Unmarshal(t, &tokens) != nil || tokens == nil {
		return fmt.Errorf("token file %s has no tokens object (create it with codex login)", a.Path)
	}
	if s, _ := tokens["refresh_token"].(string); s == "" {
		return fmt.Errorf("token file %s has no tokens.refresh_token", a.Path)
	}
	a.file, a.tokens, a.modTime = file, tokens, st.ModTime()
	a.fromTokens()
	return nil
}

// fromTokens sets access, account and expires from a.tokens.
func (a *ChatGPTAuth) fromTokens() {
	a.access, _ = a.tokens["access_token"].(string)
	claims := jwtClaims(a.access)
	a.expires = time.Time{}
	if exp, ok := claims["exp"].(float64); ok && exp > 0 {
		a.expires = time.Unix(int64(exp), 0)
	}
	a.account, _ = a.tokens["account_id"].(string)
	if a.account == "" {
		if auth, ok := claims["https://api.openai.com/auth"].(map[string]any); ok {
			a.account, _ = auth["chatgpt_account_id"].(string)
		}
	}
}

// jwtClaims returns the payload of a JWT, unverified (nil when tok is not a
// JWT): roomd reads the expiry and the account id from it.
func jwtClaims(tok string) map[string]any {
	parts := strings.Split(tok, ".")
	if len(parts) != 3 {
		return nil
	}
	raw, err := base64.RawURLEncoding.DecodeString(strings.TrimRight(parts[1], "="))
	if err != nil {
		return nil
	}
	var claims map[string]any
	if json.Unmarshal(raw, &claims) != nil {
		return nil
	}
	return claims
}

// Token returns a current access token and the ChatGPT account id (""
// when neither the file nor the token names one), refreshing the token
// first when it expires within RefreshBefore. When the refresh fails while
// the old token is still valid, the old token is returned. An error wraps
// ErrAuth.
func (a *ChatGPTAuth) Token(ctx context.Context) (token, account string, err error) {
	a.mu.Lock()
	defer a.mu.Unlock()
	a.reloadIfChanged()
	if a.access != "" && (a.expires.IsZero() || a.now().Add(RefreshBefore).Before(a.expires)) {
		return a.access, a.account, nil
	}
	if err := a.refresh(ctx); err != nil {
		if a.access != "" && a.now().Before(a.expires) {
			a.log().Warn("native: ChatGPT token refresh failed; the current token is still valid", "err", err)
			return a.access, a.account, nil
		}
		return "", "", err
	}
	return a.access, a.account, nil
}

// Rejected tells a that the endpoint refused token as unauthorised. Unless
// another call has refreshed it since, the token is refreshed now.
func (a *ChatGPTAuth) Rejected(ctx context.Context, token string) error {
	a.mu.Lock()
	defer a.mu.Unlock()
	a.reloadIfChanged()
	if a.access != token {
		return nil
	}
	return a.refresh(ctx)
}

// reloadIfChanged reads the file again when its modification time is not
// the one a last read or wrote.
func (a *ChatGPTAuth) reloadIfChanged() {
	st, err := os.Stat(a.Path)
	if err != nil || st.ModTime().Equal(a.modTime) {
		return
	}
	if err := a.load(); err != nil {
		a.log().Warn("native: the changed token file could not be read; keeping the tokens in memory", "err", err)
	}
}

// refresh exchanges the refresh token for new tokens and writes the file.
func (a *ChatGPTAuth) refresh(ctx context.Context) error {
	tokenURL, clientID := a.TokenURL, a.ClientID
	if tokenURL == "" {
		tokenURL = ChatGPTTokenURL
	}
	if clientID == "" {
		clientID = ChatGPTClientID
	}
	refresh, _ := a.tokens["refresh_token"].(string)
	body, err := json.Marshal(map[string]string{"client_id": clientID, "grant_type": "refresh_token", "refresh_token": refresh})
	if err != nil {
		return err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, tokenURL, bytes.NewReader(body))
	if err != nil {
		return fmt.Errorf("%w: %v", ErrAuth, err)
	}
	req.Header.Set("Content-Type", "application/json")
	hc := a.HTTP
	if hc == nil {
		hc = http.DefaultClient
	}
	resp, err := hc.Do(req)
	if err != nil {
		return fmt.Errorf("%w: refreshing the ChatGPT token: %v", ErrAuth, err)
	}
	defer resp.Body.Close()
	raw, err := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	if err != nil {
		return fmt.Errorf("%w: refreshing the ChatGPT token: %v", ErrAuth, err)
	}
	if resp.StatusCode != http.StatusOK {
		// The body may echo credentials: only its error code is reported.
		code := apiError(resp.StatusCode, raw).Code
		if code == "" {
			var flat struct {
				Error string `json:"error"`
			}
			_ = json.Unmarshal(raw, &flat)
			code = flat.Error
		}
		detail := fmt.Sprintf("HTTP %d", resp.StatusCode)
		if code != "" {
			detail += " (" + code + ")"
		}
		if resp.StatusCode == http.StatusUnauthorized || slices.Contains(spentRefreshCodes, code) {
			detail += "; sign in again with codex login and replace " + a.Path
		}
		return fmt.Errorf("%w: refreshing the ChatGPT token: %s", ErrAuth, detail)
	}
	var got struct {
		IDToken      string `json:"id_token"`
		AccessToken  string `json:"access_token"`
		RefreshToken string `json:"refresh_token"`
	}
	if err := json.Unmarshal(raw, &got); err != nil || got.AccessToken == "" {
		return fmt.Errorf("%w: refreshing the ChatGPT token: the response has no access_token", ErrAuth)
	}
	a.tokens["access_token"] = got.AccessToken
	if got.IDToken != "" {
		a.tokens["id_token"] = got.IDToken
	}
	if got.RefreshToken != "" {
		a.tokens["refresh_token"] = got.RefreshToken
	}
	a.fromTokens()
	if _, ok := a.tokens["account_id"]; !ok && a.account != "" {
		a.tokens["account_id"] = a.account
	}
	if err := a.write(); err != nil {
		// The new tokens are in memory; the old refresh token on disk is spent.
		a.log().Error("native: the refreshed ChatGPT token could not be written to its file", "file", a.Path, "err", err)
	} else {
		a.log().Info("native: ChatGPT token refreshed", "file", a.Path, "expires", a.expires)
	}
	return nil
}

// write stores a.file with a.tokens and last_refresh: a temporary file
// in the same directory, mode 0600, synced, then renamed over the file.
func (a *ChatGPTAuth) write() error {
	tok, err := json.Marshal(a.tokens)
	if err != nil {
		return err
	}
	a.file["tokens"] = tok
	last, _ := json.Marshal(a.now().UTC().Format(time.RFC3339Nano))
	a.file["last_refresh"] = last
	out, err := json.MarshalIndent(a.file, "", "  ")
	if err != nil {
		return err
	}
	tmp, err := os.CreateTemp(filepath.Dir(a.Path), "."+filepath.Base(a.Path)+".*.tmp")
	if err != nil {
		return err
	}
	defer func() { _ = os.Remove(tmp.Name()) }() // after a successful rename it no longer exists
	if err := tmp.Chmod(0o600); err != nil {
		tmp.Close()
		return err
	}
	if _, err := tmp.Write(append(out, '\n')); err != nil {
		tmp.Close()
		return err
	}
	if err := tmp.Sync(); err != nil {
		tmp.Close()
		return err
	}
	if err := tmp.Close(); err != nil {
		return err
	}
	if err := os.Rename(tmp.Name(), a.Path); err != nil {
		return err
	}
	if st, err := os.Stat(a.Path); err == nil {
		a.modTime = st.ModTime()
	}
	return nil
}
