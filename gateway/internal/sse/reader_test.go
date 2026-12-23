package sse

import (
	"errors"
	"io"
	"strings"
	"testing"
	"testing/iotest"
)

const sample = ": ping\n\nevent: message\ndata: {\"text\":\"xin chào 👋\"}\n\ndata: line one\r\ndata: line two\r\n\r\ndata: [DONE]\n\n"

func readAll(t *testing.T, r io.Reader) []Event {
	t.Helper()
	var events []Event
	reader := NewReader(r, 1024)
	for {
		event, err := reader.Next()
		if errors.Is(err, io.EOF) {
			return events
		}
		if err != nil {
			t.Fatalf("Next: %v", err)
		}
		events = append(events, event)
	}
}

func assertSample(t *testing.T, events []Event) {
	t.Helper()
	want := []Event{
		{Name: "message", Data: []byte(`{"text":"xin chào 👋"}`)},
		{Data: []byte("line one\nline two")},
		{Data: []byte("[DONE]")},
	}
	if len(events) != len(want) {
		t.Fatalf("got %d events, want %d", len(events), len(want))
	}
	for i := range want {
		if events[i].Name != want[i].Name || string(events[i].Data) != string(want[i].Data) {
			t.Errorf("event %d = %q %q, want %q %q", i, events[i].Name, events[i].Data, want[i].Name, want[i].Data)
		}
	}
}

// Covers FS-01.
func TestReaderIsIndependentOfReadBoundaries(t *testing.T) {
	for i := range len(sample) + 1 {
		assertSample(t, readAll(t, io.MultiReader(strings.NewReader(sample[:i]), strings.NewReader(sample[i:]))))
	}
	assertSample(t, readAll(t, iotest.OneByteReader(strings.NewReader(sample))))
}

func TestReaderReportsTruncatedEvent(t *testing.T) {
	for _, input := range []string{"data: unfinished", "data: unfinished\n"} {
		_, err := NewReader(strings.NewReader(input), 1024).Next()
		if !errors.Is(err, io.ErrUnexpectedEOF) {
			t.Errorf("Next(%q) error = %v, want %v", input, err, io.ErrUnexpectedEOF)
		}
	}
}

func TestReaderRejectsOversizedEvents(t *testing.T) {
	inputs := map[string]string{
		"one long line":   "data: " + strings.Repeat("x", 5000) + "\n\n",
		"many data lines": strings.Repeat("data: 0123456789\n", 500) + "\n",
		"no line end":     strings.Repeat("x", 5000),
	}
	for name, input := range inputs {
		t.Run(name, func(t *testing.T) {
			_, err := NewReader(strings.NewReader(input), 1024).Next()
			if !errors.Is(err, ErrEventTooLarge) {
				t.Errorf("error = %v, want %v", err, ErrEventTooLarge)
			}
		})
	}
}

func TestReaderPassesThroughReadErrors(t *testing.T) {
	broken := errors.New("connection reset")
	_, err := NewReader(io.MultiReader(strings.NewReader("data: a\n"), iotest.ErrReader(broken)), 1024).Next()
	if !errors.Is(err, broken) {
		t.Errorf("error = %v, want %v", err, broken)
	}
}
