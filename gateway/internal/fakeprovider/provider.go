// Package fakeprovider is a deterministic stand-in for an OpenAI-style provider.
// It misbehaves on request, so failure handling can be tested over a real network.
package fakeprovider

import (
	"encoding/json/v2"
	"fmt"
	"io"
	"iter"
	"net/http"
	"strings"
	"sync"
	"time"
)

// Prefix marks a user message, or a model name, whose remainder is a JSON Script.
const Prefix = "fake:"

// Script controls one response. The After fields count complete SSE events, and
// take effect once that many have been written. In a non-streaming response any
// of them takes effect halfway through the body.
type Script struct {
	Text            string    `json:"text"`
	Repeat          int       `json:"repeat"`      // sends Text this many times, default 1
	ChunkRunes      int       `json:"chunk_runes"` // default: all of Text in one chunk
	ToolCall        *ToolCall `json:"tool_call"`
	FirstDelayMS    int       `json:"first_delay_ms"`
	ChunkDelayMS    int       `json:"chunk_delay_ms"`
	SplitBytes      int       `json:"split_bytes"` // flushes after this many bytes
	Status          int       `json:"status"`
	RetryAfter      string    `json:"retry_after"`
	DisconnectAfter *int      `json:"disconnect_after"` // breaks the connection
	EndAfter        *int      `json:"end_after"`        // ends the body cleanly but early
	HangAfter       *int      `json:"hang_after"`       // stays open and silent
	MalformedAfter  *int      `json:"malformed_after"`  // sends an event that is not JSON
	OmitUsage       bool      `json:"omit_usage"`
	OmitFinish      bool      `json:"omit_finish"` // no finish_reason, but still [DONE]
}

// ToolCall is a scripted function call.
type ToolCall struct {
	Name      string `json:"name"`
	Arguments string `json:"arguments"`
}

// Stats counts what the provider saw.
type Stats struct {
	Started      int   `json:"started"`
	Completed    int   `json:"completed"`
	Cancelled    int   `json:"cancelled"` // the caller went away first
	BytesWritten int64 `json:"bytes_written"`
}

// Provider implements http.Handler.
type Provider struct {
	mu          sync.Mutex
	stats       Stats
	lastRequest []byte
}

type request struct {
	Model    string `json:"model"`
	Stream   bool   `json:"stream"`
	Messages []struct {
		Role    string `json:"role"`
		Content any    `json:"content"`
	} `json:"messages"`
}

// Stats returns a copy of the counters.
func (p *Provider) Stats() Stats {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.stats
}

// LastRequest returns the body of the most recent completion request.
func (p *Provider) LastRequest() []byte {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.lastRequest
}

func (p *Provider) update(change func(*Stats)) {
	p.mu.Lock()
	defer p.mu.Unlock()
	change(&p.stats)
}

// ServeHTTP serves completions and GET /stats.
func (p *Provider) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	switch r.Method + " " + r.URL.Path {
	case "GET /stats":
		_ = json.MarshalWrite(w, p.Stats())
	case "POST /v1/chat/completions":
		p.complete(w, r)
	default:
		http.NotFound(w, r)
	}
}

func (p *Provider) complete(w http.ResponseWriter, r *http.Request) {
	body, err := io.ReadAll(r.Body)
	if err != nil {
		return
	}
	var req request
	if err := json.Unmarshal(body, &req); err != nil {
		http.Error(w, "bad request", http.StatusBadRequest)
		return
	}
	script, err := scriptFrom(req)
	if err != nil {
		http.Error(w, "bad script", http.StatusBadRequest)
		return
	}
	p.mu.Lock()
	p.stats.Started++
	p.lastRequest = body
	p.mu.Unlock()

	s := &session{provider: p, script: script, model: req.Model, w: w, r: r}
	completed := false
	defer func() {
		p.update(func(stats *Stats) {
			if completed {
				stats.Completed++
			} else if r.Context().Err() != nil {
				stats.Cancelled++
			}
		})
	}()
	if !s.sleep(script.FirstDelayMS) {
		return
	}
	if script.Status != 0 {
		if script.RetryAfter != "" {
			w.Header().Set("Retry-After", script.RetryAfter)
		}
		http.Error(w, `{"error":{"message":"scripted provider detail","code":"scripted"}}`, script.Status)
		completed = true
		return
	}
	if req.Stream {
		completed = s.stream()
	} else {
		completed = s.respond()
	}
}

func scriptFrom(req request) (Script, error) {
	script := Script{Text: "This is a fake response."}
	if raw, scripted := strings.CutPrefix(req.Model, Prefix); scripted { // one deployment that always misbehaves
		err := json.Unmarshal([]byte(raw), &script, json.RejectUnknownMembers(true))
		script.Repeat = max(script.Repeat, 1)
		return script, err
	}
	for i := len(req.Messages) - 1; i >= 0; i-- {
		text, ok := req.Messages[i].Content.(string)
		if req.Messages[i].Role != "user" || !ok {
			continue
		}
		raw, scripted := strings.CutPrefix(text, Prefix)
		if scripted {
			if err := json.Unmarshal([]byte(raw), &script, json.RejectUnknownMembers(true)); err != nil {
				return script, err
			}
		}
		break
	}
	script.Repeat = max(script.Repeat, 1)
	return script, nil
}

type session struct {
	provider *Provider
	script   Script
	model    string
	w        http.ResponseWriter
	r        *http.Request
}

func (s *session) sleep(ms int) bool {
	if ms == 0 {
		return true
	}
	select {
	case <-time.After(time.Duration(ms) * time.Millisecond):
		return true
	case <-s.r.Context().Done():
		return false
	}
}

func (s *session) write(data string) bool {
	step := s.script.SplitBytes
	if step <= 0 {
		step = len(data)
	}
	for start := 0; start < len(data); start += step {
		n, err := io.WriteString(s.w, data[start:min(start+step, len(data))])
		s.provider.update(func(stats *Stats) { stats.BytesWritten += int64(n) })
		if err != nil || http.NewResponseController(s.w).Flush() != nil {
			return false
		}
	}
	return true
}

func at(point *int, position int) bool { return point != nil && *point == position }

// interrupt applies a scripted failure at this position. It reports whether the
// response should stop.
func (s *session) interrupt(position int) bool {
	switch {
	case at(s.script.DisconnectAfter, position):
		panic(http.ErrAbortHandler)
	case at(s.script.EndAfter, position):
		return true
	case at(s.script.HangAfter, position):
		<-s.r.Context().Done()
		return true
	case at(s.script.MalformedAfter, position):
		s.write("data: {not json\n\n")
	}
	return false
}

func (s *session) stream() bool {
	s.w.Header().Set("Content-Type", "text/event-stream")
	if http.NewResponseController(s.w).Flush() != nil {
		return false
	}
	position := 0
	for data := range s.events() {
		if s.interrupt(position) || (position > 0 && !s.sleep(s.script.ChunkDelayMS)) || !s.write("data: "+data+"\n\n") {
			return false
		}
		position++
	}
	return true
}

func (s *session) events() iter.Seq[string] {
	return func(yield func(string) bool) {
		chunk := func(delta map[string]any, finish any) string {
			return s.encode(map[string]any{
				"object":  "chat.completion.chunk",
				"choices": []any{map[string]any{"index": 0, "delta": delta, "finish_reason": finish}},
			})
		}
		if !yield(chunk(map[string]any{"role": "assistant", "content": ""}, nil)) {
			return
		}
		tokens := 0
		for range s.script.Repeat {
			for piece := range pieces(s.script.Text, s.script.ChunkRunes) {
				tokens++
				if !yield(chunk(map[string]any{"content": piece}, nil)) {
					return
				}
			}
		}
		finish := "stop"
		if call := s.script.ToolCall; call != nil {
			finish = "tool_calls"
			opening := map[string]any{"index": 0, "id": "call_fake", "type": "function", "function": map[string]any{"name": call.Name, "arguments": ""}}
			if !yield(chunk(map[string]any{"tool_calls": []any{opening}}, nil)) {
				return
			}
			for piece := range pieces(call.Arguments, max(s.script.ChunkRunes, 1)) {
				tokens++
				fragment := map[string]any{"index": 0, "function": map[string]any{"arguments": piece}}
				if !yield(chunk(map[string]any{"tool_calls": []any{fragment}}, nil)) {
					return
				}
			}
		}
		if !s.script.OmitFinish && !yield(chunk(map[string]any{}, finish)) {
			return
		}
		if !s.script.OmitUsage && !yield(s.encode(map[string]any{"object": "chat.completion.chunk", "choices": []any{}, "usage": usage(tokens)})) {
			return
		}
		yield("[DONE]")
	}
}

func (s *session) respond() bool {
	message := map[string]any{"role": "assistant", "content": strings.Repeat(s.script.Text, s.script.Repeat)}
	finish := "stop"
	if call := s.script.ToolCall; call != nil {
		finish = "tool_calls"
		message["tool_calls"] = []any{map[string]any{"id": "call_fake", "type": "function", "function": map[string]any{"name": call.Name, "arguments": call.Arguments}}}
	}
	response := map[string]any{
		"object":  "chat.completion",
		"choices": []any{map[string]any{"index": 0, "message": message, "finish_reason": finish}},
	}
	if !s.script.OmitUsage {
		response["usage"] = usage(1)
	}
	body := s.encode(response)
	s.w.Header().Set("Content-Type", "application/json")
	if !s.write(body[:len(body)/2]) {
		return false
	}
	for _, point := range []*int{s.script.DisconnectAfter, s.script.EndAfter, s.script.HangAfter, s.script.MalformedAfter} {
		if point != nil && s.interrupt(*point) {
			return false
		}
	}
	return s.write(body[len(body)/2:])
}

func (s *session) encode(fields map[string]any) string {
	fields["id"], fields["created"], fields["model"] = "fake-id", 1700000000, s.model
	body, err := json.Marshal(fields, json.Deterministic(true))
	if err != nil {
		panic(fmt.Sprintf("fakeprovider: %v", err))
	}
	return string(body)
}

func usage(completion int) map[string]any {
	return map[string]any{"prompt_tokens": 10, "completion_tokens": completion, "total_tokens": 10 + completion}
}

func pieces(text string, size int) iter.Seq[string] {
	return func(yield func(string) bool) {
		if size <= 0 {
			if text != "" {
				yield(text)
			}
			return
		}
		for runes := []rune(text); len(runes) > 0; {
			n := min(size, len(runes))
			if !yield(string(runes[:n])) {
				return
			}
			runes = runes[n:]
		}
	}
}
