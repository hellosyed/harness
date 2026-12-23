package conformance_test

import (
	"bytes"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"

	"github.com/syedshariq-a/harness/provider"
	"github.com/syedshariq-a/harness/provider/anthropic"
	"github.com/syedshariq-a/harness/provider/conformance"
	"github.com/syedshariq-a/harness/provider/fake"
	"github.com/syedshariq-a/harness/provider/openai"
)

func TestConformance(t *testing.T) {
	t.Run("anthropic", func(t *testing.T) {
		conformance.Run(t, func(t *testing.T, s conformance.Scenario) provider.Provider {
			return anthropic.New("k", anthropic.WithBaseURL(serve(t, "anthropic", s)))
		})
	})
	t.Run("openai", func(t *testing.T) {
		conformance.Run(t, func(t *testing.T, s conformance.Scenario) provider.Provider {
			return openai.New("k", openai.WithBaseURL(serve(t, "openai", s)))
		})
	})
	t.Run("fake", func(t *testing.T) {
		conformance.Run(t, func(_ *testing.T, s conformance.Scenario) provider.Provider { return fake.Forever(turn(s)) })
	})
}

// serve starts a server that plays the scenario from a file in testdata.
func serve(t *testing.T, name string, s conformance.Scenario) string {
	t.Helper()
	status := http.StatusOK
	file := s
	switch s {
	case conformance.Overloaded:
		status = http.StatusServiceUnavailable
	case conformance.BadRequest:
		status = http.StatusBadRequest
	case conformance.Stalls:
		file = conformance.Text
	default:
	}
	var body []byte
	if status == http.StatusOK {
		var err error
		if body, err = os.ReadFile(filepath.Join("../../testdata", name, "conformance", string(file)+".sse")); err != nil {
			t.Fatal(err)
		}
	}
	if s == conformance.Stalls {
		// Up to and including the first piece of text.
		at := bytes.Index(body, []byte("Hel"))
		body = body[:at+bytes.Index(body[at:], []byte("\n\n"))+2]
	}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		// The server notices that the client is gone only once it has read the
		// whole request.
		_, _ = io.Copy(io.Discard, r.Body)
		w.WriteHeader(status)
		_, _ = w.Write(body)
		if s == conformance.Stalls {
			w.(http.Flusher).Flush()
			<-r.Context().Done()
		}
	}))
	t.Cleanup(srv.Close)
	return srv.URL
}

// turn is the scenario as a script for the fake provider.
func turn(s conformance.Scenario) fake.Turn {
	text := conformance.Replies()[conformance.Text]
	started := fake.Turn{Parts: text.Message.Parts, Usage: text.Usage}
	switch s {
	case conformance.EndsEarly:
		started.EndEarly = true
	case conformance.ErrorMidStream:
		started.Err, started.ErrAt = provider.ErrRetryable, 2
	case conformance.Overloaded:
		started.Err = provider.ErrRetryable
	case conformance.Refused:
		started.Err, started.ErrAt = errors.New("refused"), 2
	case conformance.BadRequest:
		started.Err = errors.New("bad request")
	case conformance.Stalls:
		// The fake looks at its context before every event.
	default:
		r := conformance.Replies()[s]
		return fake.Turn{Parts: r.Message.Parts, Usage: r.Usage, Stop: r.Stop}
	}
	return started
}
