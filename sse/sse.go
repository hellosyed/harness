// Package sse reads server-sent events as the WHATWG HTML standard defines
// them, except that it ignores the id and retry fields, which only matter for
// reconnecting.
package sse

import (
	"bufio"
	"bytes"
	"errors"
	"io"
)

// MaxEventSize is the most bytes that one event may take up.
const MaxEventSize = 4 << 20

// ErrTooLarge reports an event of more than MaxEventSize bytes.
var ErrTooLarge = errors.New("sse: event is too large")

// Event is one server-sent event. Type is empty when the stream did not name
// one.
type Event struct {
	Type string
	Data string
}

// Reader reads events from a stream.
type Reader struct {
	r      *bufio.Reader
	line   []byte
	size   int  // bytes in the current event
	begun  bool // past the place where a byte order mark can be
	skipLF bool // the last line ended in CR, so an LF now belongs to it
}

// NewReader returns a Reader that reads from r.
func NewReader(r io.Reader) *Reader {
	return &Reader{r: bufio.NewReader(r)}
}

// Next returns the next event as soon as it is complete. At the end of the
// stream it returns io.EOF, and drops an event that was not finished by a blank
// line, as the standard asks.
func (r *Reader) Next() (Event, error) {
	var (
		ev      Event
		data    []byte
		hasData bool
	)
	r.size = 0
	for {
		line, err := r.readLine()
		if err != nil {
			return Event{}, err
		}
		if len(line) == 0 {
			if hasData {
				ev.Data = string(data)
				return ev, nil
			}
			ev, r.size = Event{}, 0
			continue
		}
		field, value, _ := bytes.Cut(line, []byte(":"))
		value = bytes.TrimPrefix(value, []byte(" "))
		// A comment starts with a colon, so its field name is empty.
		switch string(field) {
		case "event":
			ev.Type = string(value)
		case "data":
			if hasData {
				data = append(data, '\n')
			}
			data = append(data, value...)
			hasData = true
		}
	}
}

// readLine returns the next line without its ending, which is LF, CR or CRLF.
// The line is valid until the next call. After a CR it returns at once: waiting
// to see if an LF follows would hold an event back until the next one arrives.
func (r *Reader) readLine() ([]byte, error) {
	r.line = r.line[:0]
	for {
		b, err := r.r.ReadByte()
		if err != nil {
			return nil, err
		}
		if r.skipLF {
			r.skipLF = false
			if b == '\n' {
				continue
			}
		}
		if b == '\n' || b == '\r' {
			r.skipLF = b == '\r'
			if !r.begun {
				r.begun = true
				r.line = bytes.TrimPrefix(r.line, []byte("\uFEFF"))
			}
			return r.line, nil
		}
		if r.size++; r.size > MaxEventSize {
			return nil, ErrTooLarge
		}
		r.line = append(r.line, b)
	}
}
