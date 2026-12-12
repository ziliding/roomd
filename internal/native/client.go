package native

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"regexp"
	"strings"
	"time"

	"github.com/ziliding/hermes-roomd/internal/hermes"
)

// Client calls one model on an OpenAI-compatible /chat/completions endpoint.
type Client struct {
	BaseURL     string // including /v1; /chat/completions is appended
	APIKey      string
	Model       string
	Temperature *float64 // omitted from the request when nil
	MaxTokens   int      // omitted from the request when 0
	HTTP        *http.Client
}

// RequestTimeout bounds one model call. The orchestrator's run timeout
// (hermes_timeout) stops the run as a whole.
const RequestTimeout = 5 * time.Minute

// NewClient returns a client with the default request timeout.
func NewClient(baseURL, apiKey, model string) *Client {
	return &Client{BaseURL: baseURL, APIKey: apiKey, Model: model, HTTP: &http.Client{Timeout: RequestTimeout}}
}

// Message is one chat message. Images are sent as image_url parts after
// the text; they are never stored in the session history.
type Message struct {
	Role    string         `json:"role"` // system | user | assistant
	Content string         `json:"content"`
	Images  []hermes.Image `json:"-"`
}

type contentPart struct {
	Type     string    `json:"type"`
	Text     string    `json:"text,omitempty"`
	ImageURL *imageURL `json:"image_url,omitempty"`
}

type imageURL struct {
	URL string `json:"url"`
}

// MarshalJSON sends plain text content, or text and image parts when the
// message carries images (each image preceded by its label).
func (m Message) MarshalJSON() ([]byte, error) {
	if len(m.Images) == 0 {
		type plain Message
		return json.Marshal(plain(m))
	}
	parts := []contentPart{{Type: "text", Text: m.Content}}
	for _, img := range m.Images {
		if img.Label != "" {
			parts = append(parts, contentPart{Type: "text", Text: img.Label})
		}
		url := "data:" + img.MIME + ";base64," + base64.StdEncoding.EncodeToString(img.Data)
		parts = append(parts, contentPart{Type: "image_url", ImageURL: &imageURL{URL: url}})
	}
	return json.Marshal(struct {
		Role    string        `json:"role"`
		Content []contentPart `json:"content"`
	}{m.Role, parts})
}

type chatRequest struct {
	Model       string    `json:"model"`
	Messages    []Message `json:"messages"`
	Temperature *float64  `json:"temperature,omitempty"`
	MaxTokens   int       `json:"max_tokens,omitempty"`
	Stream      bool      `json:"stream"`
}

type chatResponse struct {
	Choices []struct {
		Message struct {
			Content string `json:"content"`
		} `json:"message"`
		FinishReason string `json:"finish_reason"`
	} `json:"choices"`
}

// Answer is the model's reply to one call.
type Answer struct {
	Content      string // with any <think>…</think> block removed
	FinishReason string // "length" means max_tokens cut it short
}

var thinkRe = regexp.MustCompile(`(?is)<think>.*?</think>`)

// Chat sends msgs and returns the first choice. Any error means the call
// produced nothing usable.
func (c *Client) Chat(ctx context.Context, msgs []Message) (Answer, error) {
	body, err := json.Marshal(chatRequest{Model: c.Model, Messages: msgs, Temperature: c.Temperature, MaxTokens: c.MaxTokens})
	if err != nil {
		return Answer{}, err
	}
	url := strings.TrimRight(c.BaseURL, "/") + "/chat/completions"
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, url, bytes.NewReader(body))
	if err != nil {
		return Answer{}, err
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Authorization", "Bearer "+c.APIKey)
	resp, err := c.HTTP.Do(req)
	if err != nil {
		return Answer{}, err
	}
	defer resp.Body.Close()
	raw, err := io.ReadAll(io.LimitReader(resp.Body, 4<<20))
	if err != nil {
		return Answer{}, fmt.Errorf("reading response: %w", err)
	}
	if resp.StatusCode != http.StatusOK {
		return Answer{}, fmt.Errorf("HTTP %d: %s", resp.StatusCode, truncate(strings.TrimSpace(string(raw)), 300))
	}
	var cr chatResponse
	if err := json.Unmarshal(raw, &cr); err != nil {
		return Answer{}, fmt.Errorf("bad response JSON: %w", err)
	}
	if len(cr.Choices) == 0 {
		return Answer{}, errors.New("no choices in the response")
	}
	ch := cr.Choices[0]
	return Answer{Content: strings.TrimSpace(thinkRe.ReplaceAllString(ch.Message.Content, "")), FinishReason: ch.FinishReason}, nil
}

func truncate(s string, n int) string {
	if len(s) <= n {
		return s
	}
	return s[:n] + "…"
}
