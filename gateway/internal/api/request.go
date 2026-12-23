package api

import (
	"encoding/json/jsontext"
	"encoding/json/v2"
	"errors"
	"fmt"
	"maps"
	"net/http"
	"slices"
	"strconv"
	"strings"
)

// ChatRequest holds exactly the fields the gateway honors. A field that is not
// here is rejected during parsing.
type ChatRequest struct {
	Model               string          `json:"model"`
	Messages            []Message       `json:"messages"`
	Stream              bool            `json:"stream,omitzero"`
	StreamOptions       *StreamOptions  `json:"stream_options,omitzero"`
	MaxCompletionTokens *int64          `json:"max_completion_tokens,omitzero"`
	MaxTokens           *int64          `json:"max_tokens,omitzero"`
	Stop                jsontext.Value  `json:"stop,omitzero"`
	Temperature         *float64        `json:"temperature,omitzero"`
	TopP                *float64        `json:"top_p,omitzero"`
	Seed                *int64          `json:"seed,omitzero"`
	FrequencyPenalty    *float64        `json:"frequency_penalty,omitzero"`
	PresencePenalty     *float64        `json:"presence_penalty,omitzero"`
	Tools               []Tool          `json:"tools,omitzero"`
	ToolChoice          jsontext.Value  `json:"tool_choice,omitzero"`
	ParallelToolCalls   *bool           `json:"parallel_tool_calls,omitzero"`
	ResponseFormat      *ResponseFormat `json:"response_format,omitzero"`
	ReasoningEffort     string          `json:"reasoning_effort,omitzero"`
	N                   *int64          `json:"n,omitzero"`
	Store               *bool           `json:"store,omitzero"`
}

// StreamOptions configures streaming.
type StreamOptions struct {
	IncludeUsage bool `json:"include_usage"`
}

// Message is one conversation turn.
type Message struct {
	Role       string     `json:"role"`
	Content    *Content   `json:"content,omitzero"`
	ToolCalls  []ToolCall `json:"tool_calls,omitzero"`
	ToolCallID string     `json:"tool_call_id,omitzero"`
}

// ToolCall is a call the model asked for. The gateway never executes it.
type ToolCall struct {
	ID       string           `json:"id"`
	Type     string           `json:"type"`
	Function ToolCallFunction `json:"function"`
}

// ToolCallFunction names the function and carries its arguments as opaque text.
type ToolCallFunction struct {
	Name      string `json:"name"`
	Arguments string `json:"arguments"`
}

// Tool describes a function the model may call.
type Tool struct {
	Type     string       `json:"type"`
	Function ToolFunction `json:"function"`
}

// ToolFunction is a function definition. Parameters is a JSON Schema.
type ToolFunction struct {
	Name        string         `json:"name"`
	Description string         `json:"description,omitzero"`
	Parameters  jsontext.Value `json:"parameters,omitzero"`
	Strict      *bool          `json:"strict,omitzero"`
}

// ResponseFormat constrains the output format.
type ResponseFormat struct {
	Type       string         `json:"type"`
	JSONSchema jsontext.Value `json:"json_schema,omitzero"`
}

// Content is a string, or a list of text parts.
type Content struct {
	Text  string
	Parts []Part // nil when the content is a plain string
}

// Part is one text segment.
type Part struct {
	Type string `json:"type"`
	Text string `json:"text"`
}

var errUnsupportedPart = errors.New("only text content is supported")

// UnmarshalJSONFrom implements json.UnmarshalerFrom.
func (c *Content) UnmarshalJSONFrom(d *jsontext.Decoder) error {
	switch d.PeekKind() {
	case '"':
		return json.UnmarshalDecode(d, &c.Text)
	case '[':
		c.Parts = []Part{}
		return json.UnmarshalDecode(d, &c.Parts)
	default:
		return errors.New("content must be a string or an array")
	}
}

// MarshalJSONTo implements json.MarshalerTo.
func (c Content) MarshalJSONTo(e *jsontext.Encoder) error {
	if c.Parts != nil {
		return json.MarshalEncode(e, c.Parts)
	}
	return json.MarshalEncode(e, c.Text)
}

// UnmarshalJSONFrom implements json.UnmarshalerFrom. It checks the type first,
// so an image is reported as unsupported rather than as an unknown field.
func (p *Part) UnmarshalJSONFrom(d *jsontext.Decoder) error {
	raw, err := d.ReadValue()
	if err != nil {
		return err
	}
	var kind struct {
		Type string `json:"type"`
	}
	if err := json.Unmarshal(raw, &kind); err != nil {
		return err
	}
	if kind.Type != "text" {
		return errUnsupportedPart
	}
	type plain Part
	err = json.Unmarshal(raw, (*plain)(p), json.RejectUnknownMembers(true))
	if inner, ok := errors.AsType[*json.SemanticError](err); ok {
		inner.JSONPointer = d.StackPointer() + inner.JSONPointer
	}
	return err
}

// unsupportedFields are documented by OpenAI but not offered here. They get a
// clearer error than fields nobody has heard of.
var unsupportedFields = []string{
	"audio", "function_call", "functions", "logit_bias", "logprobs", "metadata",
	"modalities", "moderation", "prediction", "prompt_cache_key",
	"prompt_cache_options", "prompt_cache_retention", "safety_identifier",
	"service_tier", "top_logprobs", "user", "verbosity", "web_search_options",
}

// ParseRequest decodes and validates a request body.
func ParseRequest(body []byte) (*ChatRequest, *Error) {
	var fields map[string]jsontext.Value
	if err := json.Unmarshal(body, &fields); err != nil {
		return nil, decodeError(err)
	}
	for _, name := range slices.Sorted(maps.Keys(fields)) {
		if slices.Contains(unsupportedFields, name) {
			return nil, unsupported(name, fmt.Sprintf("The %q parameter is not supported.", name))
		}
	}
	request := &ChatRequest{}
	if err := json.Unmarshal(body, request, json.RejectUnknownMembers(true)); err != nil {
		return nil, decodeError(err)
	}
	if apiErr := request.validate(); apiErr != nil {
		return nil, apiErr
	}
	return request, nil
}

func decodeError(err error) *Error {
	if syntactic, ok := errors.AsType[*jsontext.SyntacticError](err); ok {
		if errors.Is(err, jsontext.ErrDuplicateName) {
			return invalid(paramName(syntactic.JSONPointer), "A parameter is given more than once.")
		}
		return invalid("", "The request body is not valid JSON.")
	}
	semantic, ok := errors.AsType[*json.SemanticError](err)
	if !ok {
		return invalid("", "The request body is not valid JSON.")
	}
	param := paramName(semantic.JSONPointer)
	switch {
	case errors.Is(err, json.ErrUnknownName):
		return &Error{
			Status: http.StatusBadRequest, Type: "invalid_request_error", Code: "unknown_parameter",
			Param: param, Message: fmt.Sprintf("Unknown parameter: %q.", param),
		}
	case errors.Is(err, errUnsupportedPart):
		return unsupported(param+".type", "Only text content is supported.")
	default:
		return invalid(param, "The value has the wrong type.")
	}
}

// paramName turns a JSON Pointer into a dotted path. It is bounded because the
// name comes from the client and is echoed back.
func paramName(pointer jsontext.Pointer) string {
	const maxLength = 128
	name := strings.Join(slices.Collect(pointer.Tokens()), ".")
	if len(name) > maxLength {
		name = strings.ToValidUTF8(name[:maxLength], "") + "..."
	}
	return name
}

func (r *ChatRequest) validate() *Error {
	if r.Model == "" {
		return invalid("model", "A model is required.")
	}
	if len(r.Messages) == 0 {
		return invalid("messages", "At least one message is required.")
	}
	for i := range r.Messages {
		if apiErr := r.Messages[i].validate("messages." + strconv.Itoa(i)); apiErr != nil {
			return apiErr
		}
	}
	if r.MaxTokens != nil && r.MaxCompletionTokens != nil {
		return invalid("max_tokens", "Send max_completion_tokens or max_tokens, not both.")
	}
	if r.MaxTokens != nil && *r.MaxTokens < 1 {
		return invalid("max_tokens", "The value must be at least 1.")
	}
	if r.MaxCompletionTokens != nil && *r.MaxCompletionTokens < 1 {
		return invalid("max_completion_tokens", "The value must be at least 1.")
	}
	if r.N != nil && *r.N != 1 {
		return unsupported("n", "Only one choice is supported.")
	}
	if r.Store != nil && *r.Store {
		return unsupported("store", "Storing completions is not supported.")
	}
	if r.StreamOptions != nil && !r.Stream {
		return invalid("stream_options", "This is only allowed when stream is true.")
	}
	for _, field := range []struct {
		name     string
		value    *float64
		min, max float64
	}{
		{"temperature", r.Temperature, 0, 2},
		{"top_p", r.TopP, 0, 1},
		{"frequency_penalty", r.FrequencyPenalty, -2, 2},
		{"presence_penalty", r.PresencePenalty, -2, 2},
	} {
		if field.value != nil && (*field.value < field.min || *field.value > field.max) {
			return invalid(field.name, fmt.Sprintf("The value must be between %g and %g.", field.min, field.max))
		}
	}
	if r.Stop != nil && !validStop(r.Stop) {
		return invalid("stop", "The value must be a string or a list of strings.")
	}
	if apiErr := r.validateTools(); apiErr != nil {
		return apiErr
	}
	return r.validateResponseFormat()
}

func (m *Message) validate(path string) *Error {
	switch m.Role {
	case "system", "developer", "user", "assistant", "tool":
	default:
		return invalid(path+".role", "The role must be system, developer, user, assistant, or tool.")
	}
	if m.Role != "assistant" && m.ToolCalls != nil {
		return invalid(path+".tool_calls", "Only assistant messages can have tool calls.")
	}
	if (m.Role == "tool") != (m.ToolCallID != "") {
		return invalid(path+".tool_call_id", "Tool messages, and only those, need a tool_call_id.")
	}
	if m.Content == nil && len(m.ToolCalls) == 0 {
		return invalid(path+".content", "Content is required.")
	}
	for i, call := range m.ToolCalls {
		if call.Type != "function" || call.ID == "" || call.Function.Name == "" {
			return invalid(fmt.Sprintf("%s.tool_calls.%d", path, i), "A tool call needs an id, type function, and a function name.")
		}
	}
	return nil
}

func validStop(raw jsontext.Value) bool {
	var one string
	var many []string
	return raw.Kind() == '"' && json.Unmarshal(raw, &one) == nil ||
		raw.Kind() == '[' && json.Unmarshal(raw, &many) == nil
}

func (r *ChatRequest) validateTools() *Error {
	for i, tool := range r.Tools {
		path := "tools." + strconv.Itoa(i)
		if tool.Type != "function" {
			return invalid(path+".type", "Only function tools are supported.")
		}
		if tool.Function.Name == "" {
			return invalid(path+".function.name", "A function name is required.")
		}
	}
	if len(r.Tools) == 0 {
		if r.ToolChoice != nil {
			return invalid("tool_choice", "This is only allowed with tools.")
		}
		if r.ParallelToolCalls != nil {
			return invalid("parallel_tool_calls", "This is only allowed with tools.")
		}
		return nil
	}
	if r.ToolChoice != nil && !validToolChoice(r.ToolChoice) {
		return invalid("tool_choice", "The value must be none, auto, required, or a named function.")
	}
	return nil
}

func validToolChoice(raw jsontext.Value) bool {
	if raw.Kind() == '"' {
		return slices.Contains([]string{`"none"`, `"auto"`, `"required"`}, string(raw))
	}
	var named struct {
		Type     string `json:"type"`
		Function struct {
			Name string `json:"name"`
		} `json:"function"`
	}
	err := json.Unmarshal(raw, &named, json.RejectUnknownMembers(true))
	return err == nil && named.Type == "function" && named.Function.Name != ""
}

func (r *ChatRequest) validateResponseFormat() *Error {
	if r.ResponseFormat == nil {
		return nil
	}
	switch r.ResponseFormat.Type {
	case "text", "json_object":
		if r.ResponseFormat.JSONSchema != nil {
			return invalid("response_format.json_schema", "This is only allowed with type json_schema.")
		}
	case "json_schema":
		if r.ResponseFormat.JSONSchema.Kind() != '{' {
			return invalid("response_format.json_schema", "A schema object is required.")
		}
	default:
		return invalid("response_format.type", "The type must be text, json_object, or json_schema.")
	}
	return nil
}

// Requirement is a capability a deployment must have, and the field that needs it.
type Requirement struct {
	Capability string
	Param      string
}

// Requirements lists what the request needs, in a stable order.
func (r *ChatRequest) Requirements() []Requirement {
	needs := map[string]string{}
	add := func(present bool, capability, param string) {
		if present {
			needs[capability] = param
		}
	}
	add(r.Temperature != nil, "temperature", "temperature")
	add(r.TopP != nil, "top_p", "top_p")
	add(r.Seed != nil, "seed", "seed")
	add(r.FrequencyPenalty != nil, "frequency_penalty", "frequency_penalty")
	add(r.PresencePenalty != nil, "presence_penalty", "presence_penalty")
	add(r.ReasoningEffort != "", "reasoning_effort", "reasoning_effort")
	add(len(r.Tools) > 0, "tools", "tools")
	add(r.ParallelToolCalls != nil, "parallel_tool_calls", "parallel_tool_calls")
	add(r.ToolChoice != nil && string(r.ToolChoice) != `"auto"` && string(r.ToolChoice) != `"none"`, "tool_choice_forced", "tool_choice")
	for _, tool := range r.Tools {
		add(tool.Function.Strict != nil && *tool.Function.Strict, "strict_tools", "tools")
	}
	if r.ResponseFormat != nil && r.ResponseFormat.Type != "text" {
		add(true, r.ResponseFormat.Type, "response_format")
	}
	conversation := false
	for _, message := range r.Messages {
		instruction := message.Role == "system" || message.Role == "developer"
		add(conversation && instruction, "mid_conversation_system", "messages")
		conversation = conversation || !instruction
	}

	list := make([]Requirement, 0, len(needs))
	for _, capability := range slices.Sorted(maps.Keys(needs)) {
		list = append(list, Requirement{capability, needs[capability]})
	}
	return list
}

// IncludeUsage reports whether the client asked for a usage chunk.
func (r *ChatRequest) IncludeUsage() bool {
	return r.StreamOptions != nil && r.StreamOptions.IncludeUsage
}

// MaxOutput returns the client's output limit, or the fallback if there is none.
func (r *ChatRequest) MaxOutput(fallback int64) int64 {
	switch {
	case r.MaxCompletionTokens != nil:
		return *r.MaxCompletionTokens
	case r.MaxTokens != nil:
		return *r.MaxTokens
	default:
		return fallback
	}
}

// Upstream returns the request to send to an OpenAI-style provider. It always
// sets an output limit and always asks for usage, which accounting needs.
func (r *ChatRequest) Upstream(model string, defaultMaxOutput int64) *ChatRequest {
	upstream := *r
	upstream.Model = model
	limit := r.MaxOutput(defaultMaxOutput)
	upstream.MaxCompletionTokens, upstream.MaxTokens = &limit, nil
	upstream.N, upstream.Store = nil, nil
	if r.Stream {
		upstream.StreamOptions = &StreamOptions{IncludeUsage: true}
	}
	return &upstream
}
