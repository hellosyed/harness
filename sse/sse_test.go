package sse_test

import (
	"errors"
	"fmt"
	"io"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/syedshariq-a/harness/sse"
)

func readAll(r io.Reader) ([]sse.Event, error) {
	var events []sse.Event
	reader := sse.NewReader(r)
	for {
		ev, err := reader.Next()
		if err != nil {
			return events, err
		}
		events = append(events, ev)
	}
}

func TestReader(t *testing.T) {
	for name, tc := range map[string]struct {
		in   string
		want []sse.Event
	}{
		"empty":               {"", nil},
		"type and data":       {"event: a\ndata: b\n\n", []sse.Event{{"a", "b"}}},
		"no type":             {"data: b\n\n", []sse.Event{{"", "b"}}},
		"crlf":                {"event: a\r\ndata: b\r\n\r\ndata: c\r\n\r\n", []sse.Event{{"a", "b"}, {"", "c"}}},
		"cr":                  {"event: a\rdata: b\r\rdata: c\r\r", []sse.Event{{"a", "b"}, {"", "c"}}},
		"mixed line ends":     {"event: a\rdata: b\r\n\ndata: c\n\r", []sse.Event{{"a", "b"}, {"", "c"}}},
		"many data lines":     {"data: a\ndata:\ndata: b\n\n", []sse.Event{{"", "a\n\nb"}}},
		"one space is cut":    {"data:  a \ndata:b\n\n", []sse.Event{{"", " a \nb"}}},
		"empty data counts":   {"data\n\ndata:\n\n", []sse.Event{{"", ""}, {"", ""}}},
		"no data, no event":   {"event: a\n\ndata: b\n\n", []sse.Event{{"", "b"}}},
		"comments":            {": hi\n\n:\ndata: a\n: x\n\n", []sse.Event{{"", "a"}}},
		"other fields":        {"id: 1\nretry: 5\nDATA: x\n data: y\ndata: a\n\n", []sse.Event{{"", "a"}}},
		"colons in the value": {"data: a:b: c\n\n", []sse.Event{{"", "a:b: c"}}},
		"byte order mark":     {"\uFEFFdata: a\n\n", []sse.Event{{"", "a"}}},
		"only the first mark": {"data: a\n\n\uFEFFdata: b\n\n", []sse.Event{{"", "a"}}},
		"unfinished event":    {"data: a\n\ndata: b\n", []sse.Event{{"", "a"}}},
		"unfinished line":     {"data: a\n\ndata: b", []sse.Event{{"", "a"}}},
	} {
		got, err := readAll(strings.NewReader(tc.in))
		if !errors.Is(err, io.EOF) {
			t.Errorf("%s: got error %v", name, err)
		}
		if !reflect.DeepEqual(got, tc.want) {
			t.Errorf("%s: got %q, want %q", name, got, tc.want)
		}
	}
}

func TestReaderPassesOnErrors(t *testing.T) {
	r, w := io.Pipe()
	boom := errors.New("boom")
	go func() {
		_, _ = io.WriteString(w, "data: a\n\ndata: b\n")
		w.CloseWithError(boom)
	}()
	got, err := readAll(r)
	if !errors.Is(err, boom) || len(got) != 1 {
		t.Errorf("got %q and error %v", got, err)
	}
}

// Every kind of line ending must complete an event without a further byte.
func TestReaderDoesNotHoldEventsBack(t *testing.T) {
	for _, end := range []string{"\n", "\r", "\r\n"} {
		r, w := io.Pipe()
		go func() { _, _ = io.WriteString(w, "data: a"+end+end) }()
		done := make(chan sse.Event, 1)
		go func() {
			ev, _ := sse.NewReader(r).Next()
			done <- ev
		}()
		select {
		case ev := <-done:
			if ev.Data != "a" {
				t.Errorf("%q: got %q", end, ev)
			}
		case <-time.After(5 * time.Second):
			t.Errorf("%q: the event was held back", end)
		}
		_ = w.Close()
	}
}

func TestReaderSizeLimit(t *testing.T) {
	big := strings.Repeat("x", sse.MaxEventSize-len("data:"))
	for in, want := range map[string]error{
		"data:" + big + "\n\ndata:" + big + "\n\n":              io.EOF,
		"data:" + big + "x\n\n":                                 sse.ErrTooLarge,
		"data:" + big[:len(big)/2] + "\ndata:" + big:            sse.ErrTooLarge,
		strings.Repeat(": keep-alive\n\n", sse.MaxEventSize/10): io.EOF,
	} {
		t.Run(fmt.Sprintf("%d bytes", len(in)), func(t *testing.T) {
			t.Parallel()
			if _, err := readAll(strings.NewReader(in)); !errors.Is(err, want) {
				t.Errorf("got error %v, want %v", err, want)
			}
		})
	}
}

// chunks hands out s in pieces whose sizes come from cuts, over and over.
type chunks struct {
	s    string
	cuts []byte
	next int
}

func (c *chunks) Read(p []byte) (int, error) {
	if c.s == "" {
		return 0, io.EOF
	}
	n := len(c.s)
	if len(c.cuts) > 0 {
		n = min(n, int(c.cuts[c.next%len(c.cuts)])%16+1)
		c.next++
	}
	n = copy(p, c.s[:n])
	c.s = c.s[n:]
	return n, nil
}

// parseWhole is a second parser, written for clarity over a complete string.
func parseWhole(s string) []sse.Event {
	s = strings.ReplaceAll(s, "\r\n", "\n")
	s = strings.ReplaceAll(s, "\r", "\n")
	lines := strings.Split(strings.TrimPrefix(s, "\uFEFF"), "\n")
	var (
		events []sse.Event
		typ    string
		data   []string
	)
	for _, line := range lines[:len(lines)-1] { // the last one has no ending
		if line == "" {
			if data != nil {
				events = append(events, sse.Event{Type: typ, Data: strings.Join(data, "\n")})
			}
			typ, data = "", nil
			continue
		}
		field, value, _ := strings.Cut(line, ":")
		value = strings.TrimPrefix(value, " ")
		switch field {
		case "event":
			typ = value
		case "data":
			data = append(data, value)
		}
	}
	return events
}

func FuzzSSEChunking(f *testing.F) {
	for _, s := range []string{
		"event: a\ndata: b\n\ndata: c\n\n",
		"event: a\r\ndata: b\r\n\r\ndata: c\r\r",
		"\uFEFFdata: é\ndata\n\n: x\n\ndata: cut",
	} {
		f.Add(s, []byte{0})
		f.Add(s, []byte{2, 0, 6})
	}
	f.Fuzz(func(t *testing.T, s string, cuts []byte) {
		want := parseWhole(s)
		for name, r := range map[string]io.Reader{
			"whole":   strings.NewReader(s),
			"chunked": &chunks{s: s, cuts: cuts},
		} {
			got, err := readAll(r)
			if !errors.Is(err, io.EOF) {
				t.Fatalf("%s: %v", name, err)
			}
			if !reflect.DeepEqual(got, want) {
				t.Fatalf("%s: got %q, want %q", name, got, want)
			}
		}
	})
}
