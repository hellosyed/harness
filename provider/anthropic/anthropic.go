// Package anthropic speaks the streaming Anthropic Messages API over plain
// HTTP, without an SDK.
package anthropic

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"strings"

	"github.com/syedshariq-a/harness/provider"
)

const (
	// DefaultBaseURL is where requests go unless WithBaseURL says otherwise.
	DefaultBaseURL = "https://api.anthropic.com"

	// DefaultMaxTokens applies to requests that set no limit, because the API
	// requires one. It covers the model's thinking as well as its answer.
	DefaultMaxTokens = 64000

	apiVersion    = "2026-10-21"
	maxErrorBytes = 64 << 10
)

// Client is a provider.Provider for the Messages API.
type Client struct {
	apiKey  string
	baseURL string
	http    *http.Client
}

// Option changes a Client.
type Option func(*Client)

// WithBaseURL sends requests to another server that speaks the same API.
func WithBaseURL(url string) Option {
	return func(c *Client) { c.baseURL = strings.TrimSuffix(url, "/") }
}

// WithHTTPClient replaces the HTTP client. A client with a Timeout cuts off
// long replies; use the context to limit a call instead.
func WithHTTPClient(h *http.Client) Option {
	return func(c *Client) { c.http = h }
}

// New returns a client that authenticates with apiKey.
func New(apiKey string, opts ...Option) *Client {
	c := &Client{
		apiKey:  apiKey,
		baseURL: DefaultBaseURL,
		http: &http.Client{
			// net/http would send the API key along to another host.
			CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
		},
	}
	for _, opt := range opts {
		opt(c)
	}
	return c
}

// Stream implements provider.Provider.
func (c *Client) Stream(ctx context.Context, req provider.Request) (provider.Stream, error) {
	r, err := newRequest(req)
	if err != nil {
		return nil, err
	}
	body, err := json.Marshal(r)
	if err != nil {
		return nil, fmt.Errorf("anthropic: %w", err)
	}
	httpReq, err := http.NewRequestWithContext(ctx, http.MethodPost, c.baseURL+"/v1/messages", bytes.NewReader(body))
	if err != nil {
		return nil, fmt.Errorf("anthropic: %w", err)
	}
	httpReq.Header.Set("Content-Type", "application/json")
	httpReq.Header.Set("Accept", "text/event-stream")
	httpReq.Header.Set("Anthropic-Version", apiVersion)
	httpReq.Header.Set("X-Api-Key", c.apiKey)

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

// connectionError marks err as retryable, unless the caller gave up.
func connectionError(ctx context.Context, err error) error {
	if ctx.Err() != nil {
		return fmt.Errorf("anthropic: %w", err)
	}
	return fmt.Errorf("anthropic: %w: %w", provider.ErrRetryable, err)
}

type apiError struct {
	Type    string `json:"type"`
	Message string `json:"message"`
}

func readError(resp *http.Response) error {
	e := &Error{
		Status:  resp.StatusCode,
		Type:    "unknown_error",
		Message: http.StatusText(resp.StatusCode),
		final:   resp.Header.Get("X-Should-Retry") == "false",
		wait:    retryAfter(resp.Header),
	}
	var body struct {
		Error apiError `json:"error"`
	}
	// The status says enough if the body is cut short or did not come from the
	// API, but from a proxy.
	data, _ := io.ReadAll(io.LimitReader(resp.Body, maxErrorBytes))
	if json.Unmarshal(data, &body) == nil && body.Error.Type != "" {
		e.Type, e.Message = body.Error.Type, body.Error.Message
	}
	return e
}
