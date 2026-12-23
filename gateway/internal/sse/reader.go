// Package sse reads server-sent events with a bound on memory per event.
package sse

import (
	"bufio"
	"bytes"
	"errors"
	"io"
)

// ErrEventTooLarge is returned when one event exceeds the reader's limit.
var ErrEventTooLarge = errors.New("sse: event too large")

// Event is one dispatched event. Name is empty when the stream did not set it.
type Event struct {
	Name string
	Data []byte
}

// Reader splits a byte stream into events. Lines may end in LF or CRLF. A lone
// CR, which the specification also allows, is not treated as a line end.
type Reader struct {
	source   *bufio.Reader
	maxEvent int
}

// NewReader returns a Reader that refuses events larger than maxEvent bytes.
func NewReader(r io.Reader, maxEvent int) *Reader {
	return &Reader{source: bufio.NewReader(r), maxEvent: maxEvent}
}

// Next returns the next event that carries data. It returns io.EOF only when
// the stream ends between events, and io.ErrUnexpectedEOF when it ends inside one.
func (r *Reader) Next() (Event, error) {
	var event Event
	hasData := false
	size := 0
	for {
		line, err := r.readLine(r.maxEvent - size)
		size += len(line)
		if err != nil {
			if errors.Is(err, io.EOF) && size > 0 {
				err = io.ErrUnexpectedEOF
			}
			return Event{}, err
		}
		line = bytes.TrimSuffix(bytes.TrimSuffix(line, []byte("\n")), []byte("\r"))
		if len(line) == 0 {
			if hasData {
				return event, nil
			}
			event, size = Event{}, 0
			continue
		}
		field, value, _ := bytes.Cut(line, []byte(":"))
		value = bytes.TrimPrefix(value, []byte(" "))
		switch string(field) {
		case "event":
			event.Name = string(value)
		case "data":
			if hasData {
				event.Data = append(event.Data, '\n')
			}
			event.Data = append(event.Data, value...)
			hasData = true
		}
	}
}

// readLine returns the next line including its terminator. On error it returns
// whatever was read before the error.
func (r *Reader) readLine(limit int) ([]byte, error) {
	var line []byte
	for {
		part, err := r.source.ReadSlice('\n')
		if len(line)+len(part) > limit {
			return nil, ErrEventTooLarge
		}
		line = append(line, part...)
		if !errors.Is(err, bufio.ErrBufferFull) {
			return line, err
		}
	}
}
