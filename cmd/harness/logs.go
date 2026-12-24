package main

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"slices"

	"go.opentelemetry.io/otel/exporters/stdout/stdouttrace"
	sdktrace "go.opentelemetry.io/otel/sdk/trace"

	"github.com/hellosyed/harness/agent"
	"github.com/hellosyed/harness/transcript"
)

// logs are the files that a run is recorded in.
type logs struct {
	options []agent.Option
	closers []func() error
}

// openLogs creates the files, each unless its name is empty.
func openLogs(transcriptFile, traceFile string) (_ *logs, err error) {
	l := &logs{}
	var created []string
	defer func() {
		if err != nil {
			_ = l.close()
			// Left behind, they would be in the way of the next try.
			for _, name := range created {
				_ = os.Remove(name)
			}
		}
	}()
	if transcriptFile != "" {
		f, err := create(transcriptFile)
		if err != nil {
			return nil, err
		}
		created = append(created, transcriptFile)
		w := transcript.NewWriter(f)
		l.options = append(l.options, agent.WithObserver(w))
		l.closers = append(l.closers, func() error { return errors.Join(w.Err(), f.Close()) })
	}
	if traceFile != "" {
		f, err := create(traceFile)
		if err != nil {
			return nil, err
		}
		created = append(created, traceFile)
		w := &firstError{w: f}
		l.closers = append(l.closers, func() error { return errors.Join(w.err, f.Close()) })
		exporter, err := stdouttrace.New(stdouttrace.WithWriter(w))
		if err != nil {
			return nil, fmt.Errorf("trace: %w", err)
		}
		// Each span is written as it ends, so a run that is killed leaves the
		// others behind.
		tp := sdktrace.NewTracerProvider(sdktrace.WithSyncer(exporter))
		l.options = append(l.options, agent.WithTracerProvider(tp))
		l.closers = append(l.closers, func() error { return tp.Shutdown(context.Background()) })
	}
	return l, nil
}

// close closes everything, the last one opened first.
func (l *logs) close() error {
	var errs []error
	for _, closer := range slices.Backward(l.closers) {
		errs = append(errs, closer())
	}
	return errors.Join(errs...)
}

// create makes a new file. It does not replace one, since that could be the
// only record of an earlier run, and only the user can read it, because it can
// hold whatever the tools have read.
func create(name string) (*os.File, error) {
	return os.OpenFile(name, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o600) //nolint:gosec // the user names the file
}

// firstError remembers the first error of w. The tracing SDK does not pass
// errors on to the program.
type firstError struct {
	w   io.Writer
	err error
}

func (f *firstError) Write(p []byte) (int, error) {
	n, err := f.w.Write(p)
	if f.err == nil && err != nil {
		f.err = fmt.Errorf("trace: %w", err)
	}
	return n, err
}
