// Package provider defines the normalized vocabulary that every model adapter
// speaks: a Request goes in, a stream of Events comes out.
//
// The data types round-trip through encoding/json without loss, because
// callers persist them. That holds for strings that are valid UTF-8, which is
// all that JSON can carry.
package provider

import "context"

// Provider sends a request to a model and streams back its reply.
type Provider interface {
	Stream(ctx context.Context, req Request) (Stream, error)
}

// Stream is one model reply in progress.
type Stream interface {
	// Next returns the next event, or io.EOF once the stream has ended cleanly.
	Next() (Event, error)
	Close() error
}

// Request is one model call.
type Request struct {
	Model     string     `json:"model"`
	System    string     `json:"system"`
	Messages  []Message  `json:"messages"`
	Tools     []ToolSpec `json:"tools"`
	MaxTokens int        `json:"max_tokens"`
}

// Usage counts the tokens of one or more model calls. Input excludes the
// tokens that were read from or written to the prompt cache.
type Usage struct {
	Input      int64 `json:"input"`
	Output     int64 `json:"output"`
	CacheRead  int64 `json:"cache_read"`
	CacheWrite int64 `json:"cache_write"`
}

// Add returns the sum of u and v.
func (u Usage) Add(v Usage) Usage {
	return Usage{
		Input:      u.Input + v.Input,
		Output:     u.Output + v.Output,
		CacheRead:  u.CacheRead + v.CacheRead,
		CacheWrite: u.CacheWrite + v.CacheWrite,
	}
}

// ContextTokens is the size of the prompt the model saw, cached or not.
func (u Usage) ContextTokens() int64 {
	return u.Input + u.CacheRead + u.CacheWrite
}

// StopReason says why the model stopped generating.
type StopReason string

// The reasons a model can stop for.
const (
	StopEndTurn   StopReason = "end_turn"
	StopToolUse   StopReason = "tool_use"
	StopMaxTokens StopReason = "max_tokens"
	StopSequence  StopReason = "stop_sequence"
)
