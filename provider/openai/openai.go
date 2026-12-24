// Package openai speaks the streaming OpenAI Chat Completions API over plain
// HTTP, without an SDK. Ollama, vLLM and many other servers offer the same API.
package openai

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"strings"

	"github.com/hellosyed/harness/internal/wire"
	"github.com/hellosyed/harness/provider"
)

// DefaultBaseURL is where requests go unless WithBaseURL says otherwise.
const DefaultBaseURL = "https://api.openai.com/v1"

const maxErrorBytes = 64 << 10

// Client is a provider.Provider for the Chat Completions API.
type Client struct {
	apiKey  string
	baseURL string
	http    *http.Client
}

// Option changes a Client.
type Option func(*Client)

// WithBaseURL sends requests to another server that speaks the same API. The
// URL includes the version, as in http://localhost:11434/v1 for Ollama.
func WithBaseURL(url string) Option {
	return func(c *Client) { c.baseURL = strings.TrimSuffix(url, "/") }
}

// WithHTTPClient replaces the HTTP client. A client with a Timeout cuts off
// long replies; use the context to limit a call instead.
func WithHTTPClient(h *http.Client) Option {
	return func(c *Client) { c.http = h }
}

// New returns a client that authenticates with apiKey. The key can be empty for
// a server that does not need one.
func New(apiKey string, opts ...Option) *Client {
	c := &Client{apiKey: apiKey, baseURL: DefaultBaseURL, http: wire.NewHTTPClient()}
	for _, opt := range opts {
		opt(c)
	}
	return c
}

// Name returns what OpenTelemetry calls this API.
func (c *Client) Name() string { return "openai" }

// Stream implements provider.Provider.
func (c *Client) Stream(ctx context.Context, req provider.Request) (provider.Stream, error) {
	r, err := newRequest(req)
	if err != nil {
		return nil, err
	}
	body, err := json.Marshal(r)
	if err != nil {
		return nil, fmt.Errorf("openai: %w", err)
	}
	httpReq, err := http.NewRequestWithContext(ctx, http.MethodPost, c.baseURL+"/chat/completions", bytes.NewReader(body))
	if err != nil {
		return nil, fmt.Errorf("openai: %w", err)
	}
	httpReq.Header.Set("Content-Type", "application/json")
	httpReq.Header.Set("Accept", "text/event-stream")
	if c.apiKey != "" {
		httpReq.Header.Set("Authorization", "Bearer "+c.apiKey)
	}

	resp, err := c.http.Do(httpReq)
	if err != nil {
		return nil, connectionError(ctx, err)
	}
	if resp.StatusCode != http.StatusOK {
		defer func() { _ = resp.Body.Close() }()
		return nil, readError(resp)
	}
	return newStream(ctx, resp.Body), nil
}

func connectionError(ctx context.Context, err error) error {
	return fmt.Errorf("openai: %w", wire.ConnectionError(ctx, err))
}

func readError(resp *http.Response) error {
	var body struct {
		Error json.RawMessage `json:"error"`
	}
	// The status says enough if the body is cut short or came from a proxy.
	data, _ := io.ReadAll(io.LimitReader(resp.Body, maxErrorBytes))
	_ = json.Unmarshal(data, &body)
	e := newError(resp.StatusCode, body.Error)
	if e.Message == "" {
		e.Message = http.StatusText(resp.StatusCode)
	}
	e.final = e.final || wire.AskedNotToRetry(resp.Header)
	e.wait = wire.RetryAfter(resp.Header)
	return e
}
