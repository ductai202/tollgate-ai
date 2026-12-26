package api

import (
	"encoding/json/jsontext"
	"slices"
)

// Provider responses are decoded leniently, because providers add fields over
// time. Only the fields below reach the client.

// Completion is a non-streaming response.
type Completion struct {
	ID      string             `json:"id"`
	Object  string             `json:"object"`
	Created int64              `json:"created"`
	Model   string             `json:"model"`
	Choices []CompletionChoice `json:"choices"`
	Usage   *Usage             `json:"usage,omitzero"`
}

// CompletionChoice is one answer.
type CompletionChoice struct {
	Index        int             `json:"index"`
	Message      ResponseMessage `json:"message"`
	FinishReason *string         `json:"finish_reason"`
}

// ResponseMessage is the assistant's message.
type ResponseMessage struct {
	Role      string     `json:"role"`
	Content   *string    `json:"content"`
	Refusal   *string    `json:"refusal,omitzero"`
	ToolCalls []ToolCall `json:"tool_calls,omitzero"`
}

// Chunk is one streaming event. Error is set only when a provider reports a
// failure inside the stream, and is never forwarded.
type Chunk struct {
	ID      string         `json:"id"`
	Object  string         `json:"object"`
	Created int64          `json:"created"`
	Model   string         `json:"model"`
	Choices []ChunkChoice  `json:"choices"`
	Usage   *Usage         `json:"usage,omitzero"`
	Error   jsontext.Value `json:"error,omitzero"`
}

// ChunkChoice is one partial answer.
type ChunkChoice struct {
	Index        int     `json:"index"`
	Delta        Delta   `json:"delta"`
	FinishReason *string `json:"finish_reason"`
}

// Delta is the new content in a chunk.
type Delta struct {
	Role      string          `json:"role,omitzero"`
	Content   *string         `json:"content,omitzero"`
	Refusal   *string         `json:"refusal,omitzero"`
	ToolCalls []ToolCallDelta `json:"tool_calls,omitzero"`
}

// ToolCallDelta is a fragment of a tool call. Arguments may be incomplete JSON.
type ToolCallDelta struct {
	Index    int    `json:"index"`
	ID       string `json:"id,omitzero"`
	Type     string `json:"type,omitzero"`
	Function struct {
		Name      string `json:"name,omitzero"`
		Arguments string `json:"arguments"`
	} `json:"function"`
}

// HasOutput reports whether the chunk has a part of the answer, or its end. A role
// alone is none.
func (c *Chunk) HasOutput() bool {
	return slices.ContainsFunc(c.Choices, func(choice ChunkChoice) bool {
		d := choice.Delta
		return (d.Content != nil && *d.Content != "") || (d.Refusal != nil && *d.Refusal != "") || len(d.ToolCalls) > 0 || choice.FinishReason != nil
	})
}

// Usage is the token count reported by the provider. A count that it left out is nil.
type Usage struct {
	PromptTokens            *int64         `json:"prompt_tokens,omitzero"`
	CompletionTokens        *int64         `json:"completion_tokens,omitzero"`
	TotalTokens             int64          `json:"total_tokens"`
	PromptTokensDetails     jsontext.Value `json:"prompt_tokens_details,omitzero"`
	CompletionTokensDetails jsontext.Value `json:"completion_tokens_details,omitzero"`
}

// Counts returns the numbers to charge for, and false if one is missing or impossible.
func (u *Usage) Counts() (input, output int64, ok bool) {
	if u == nil || u.PromptTokens == nil || u.CompletionTokens == nil || *u.PromptTokens < 0 || *u.CompletionTokens < 0 {
		return 0, 0, false
	}
	return *u.PromptTokens, *u.CompletionTokens, true
}
