package provider

import (
	"encoding/json/jsontext"
	"encoding/json/v2"
	"fmt"
	"net/http"
	"slices"
	"strings"
	"time"

	"github.com/ductai202/tollgate-ai/gateway/internal/api"
	"github.com/ductai202/tollgate-ai/gateway/internal/sse"
)

// anthropicVersion selects the API version. This one has no sampling parameters.
const anthropicVersion = "2026-10-21"

type anthropic struct{}

type messagesRequest struct {
	Model         string          `json:"model"`
	MaxTokens     int64           `json:"max_tokens"`
	Stream        bool            `json:"stream,omitzero"`
	System        []contentBlock  `json:"system,omitzero"`
	Messages      []turn          `json:"messages"`
	StopSequences []string        `json:"stop_sequences,omitzero"`
	Tools         []anthropicTool `json:"tools,omitzero"`
	ToolChoice    *toolChoice     `json:"tool_choice,omitzero"`
	OutputConfig  *outputConfig   `json:"output_config,omitzero"`
}

type turn struct {
	Role    string         `json:"role"`
	Content []contentBlock `json:"content"`
}

// contentBlock covers the block types the gateway sends and reads.
type contentBlock struct {
	Type      string         `json:"type"`
	Text      string         `json:"text,omitzero"`
	ID        string         `json:"id,omitzero"`          // tool_use
	Name      string         `json:"name,omitzero"`        // tool_use
	Input     jsontext.Value `json:"input,omitzero"`       // tool_use
	ToolUseID string         `json:"tool_use_id,omitzero"` // tool_result
	Content   []contentBlock `json:"content,omitzero"`     // tool_result
}

type anthropicTool struct {
	Name        string         `json:"name"`
	Description string         `json:"description,omitzero"`
	InputSchema jsontext.Value `json:"input_schema"`
	Strict      *bool          `json:"strict,omitzero"`
}

type toolChoice struct {
	Type            string `json:"type"`
	Name            string `json:"name,omitzero"`
	DisableParallel bool   `json:"disable_parallel_tool_use,omitzero"`
}

type outputConfig struct {
	Effort string        `json:"effort,omitzero"`
	Format *outputFormat `json:"format,omitzero"`
}

type outputFormat struct {
	Type   string         `json:"type"`
	Schema jsontext.Value `json:"schema"`
}

func (anthropic) Encode(request *api.ChatRequest, model string, defaultMaxOutput int64) (*Call, *api.Error) {
	if param := unavailable(request); param != "" {
		return nil, api.Incapable(param)
	}
	out := messagesRequest{Model: model, MaxTokens: request.MaxOutput(defaultMaxOutput), Stream: request.Stream}
	if apiErr := out.setMessages(request.Messages); apiErr != nil {
		return nil, apiErr
	}
	if request.Stop != nil {
		var one string
		if json.Unmarshal(request.Stop, &one) == nil {
			out.StopSequences = []string{one}
		} else if err := json.Unmarshal(request.Stop, &out.StopSequences); err != nil {
			return nil, api.Invalid("stop", "The value must be a string or a list of strings.")
		}
		if slices.ContainsFunc(out.StopSequences, func(s string) bool { return strings.TrimSpace(s) == "" }) {
			return nil, api.Incapable("stop") // this API refuses blank sequences
		}
	}
	for _, tool := range request.Tools {
		schema := tool.Function.Parameters
		if schema == nil || schema.Kind() == 'n' {
			schema = jsontext.Value(`{"type":"object","properties":{}}`) // the function takes no arguments
		}
		out.Tools = append(out.Tools, anthropicTool{tool.Function.Name, tool.Function.Description, schema, tool.Function.Strict})
	}
	out.ToolChoice = chooseTool(request)
	if apiErr := out.setOutputConfig(request); apiErr != nil {
		return nil, apiErr
	}
	body, err := json.Marshal(out)
	if err != nil {
		return nil, api.Invalid("", "The request cannot be encoded.")
	}
	call := &Call{Path: "/v1/messages", Header: http.Header{"Anthropic-Version": {anthropicVersion}}, Body: body}
	if slices.ContainsFunc(request.Messages, func(m api.Message) bool { return len(m.ToolCalls) > 0 }) {
		call.Warning = ReasoningNotPreserved
	}
	return call, nil
}

// unavailable names the first parameter this API has no equivalent for. Policy
// already refuses to declare these capabilities, so this is a second check.
func unavailable(r *api.ChatRequest) string {
	switch {
	case r.Temperature != nil:
		return "temperature"
	case r.TopP != nil:
		return "top_p"
	case r.Seed != nil:
		return "seed"
	case r.FrequencyPenalty != nil:
		return "frequency_penalty"
	case r.PresencePenalty != nil:
		return "presence_penalty"
	}
	return ""
}

// setMessages splits the conversation the way this API expects: leading
// instructions apart, and all results of one round of tool calls in one user turn.
func (m *messagesRequest) setMessages(messages []api.Message) *api.Error {
	for i, message := range messages {
		path := fmt.Sprintf("messages.%d", i)
		blocks := textBlocks(message.Content)
		role := message.Role
		switch role {
		case "system", "developer":
			if len(m.Messages) == 0 {
				m.System = append(m.System, blocks...)
				continue
			}
			role = "system"
		case "assistant":
			for j, call := range message.ToolCalls {
				input := jsontext.Value(call.Function.Arguments)
				if len(input) == 0 {
					input = jsontext.Value("{}")
				}
				if !input.IsValid() || input.Kind() != '{' {
					return api.Invalid(fmt.Sprintf("%s.tool_calls.%d.function.arguments", path, j), "The arguments must be a JSON object.")
				}
				blocks = append(blocks, contentBlock{Type: "tool_use", ID: call.ID, Name: call.Function.Name, Input: input})
			}
		case "tool":
			role = "user"
			blocks = []contentBlock{{Type: "tool_result", ToolUseID: message.ToolCallID, Content: blocks}}
		}
		if len(blocks) == 0 {
			return api.Invalid(path+".content", "The content must not be empty.")
		}
		if last := len(m.Messages) - 1; last >= 0 && m.Messages[last].Role == role && joins(m.Messages[last]) {
			m.Messages[last].Content = append(m.Messages[last].Content, blocks...)
			continue
		}
		m.Messages = append(m.Messages, turn{role, blocks})
	}
	if len(m.Messages) == 0 {
		return api.Invalid("messages", "At least one user message is required.")
	}
	if m.Messages[len(m.Messages)-1].Role == "assistant" {
		return api.Incapable("messages") // this API would continue that text, or refuse
	}
	for i, t := range m.Messages {
		if t.Role == "system" && (m.Messages[i-1].Role != "user" || i+1 < len(m.Messages) && m.Messages[i+1].Role != "assistant") {
			return api.Incapable("messages") // instructions are allowed only between a user turn and the answer
		}
	}
	return nil
}

// joins reports whether later content of the same role belongs in this turn.
func joins(t turn) bool { return t.Role == "system" || t.Content[0].Type == "tool_result" }

// textBlocks leaves out empty text, which this API refuses.
func textBlocks(content *api.Content) []contentBlock {
	if content == nil {
		return nil
	}
	parts := content.Parts
	if parts == nil {
		parts = []api.Part{{Text: content.Text}}
	}
	var blocks []contentBlock
	for _, part := range parts {
		if part.Text != "" {
			blocks = append(blocks, contentBlock{Type: "text", Text: part.Text})
		}
	}
	return blocks
}

func chooseTool(request *api.ChatRequest) *toolChoice {
	oneAtATime := request.ParallelToolCalls != nil && !*request.ParallelToolCalls
	if request.ToolChoice == nil && !oneAtATime {
		return nil
	}
	switch string(request.ToolChoice) {
	case `"none"`:
		return &toolChoice{Type: "none"}
	case `"required"`:
		return &toolChoice{Type: "any", DisableParallel: oneAtATime}
	case "", `"auto"`:
		return &toolChoice{Type: "auto", DisableParallel: oneAtATime}
	}
	var named struct {
		Function struct {
			Name string `json:"name"`
		} `json:"function"`
	}
	_ = json.Unmarshal(request.ToolChoice, &named) // validated by api.ParseRequest
	return &toolChoice{Type: "tool", Name: named.Function.Name, DisableParallel: oneAtATime}
}

func (m *messagesRequest) setOutputConfig(request *api.ChatRequest) *api.Error {
	config := outputConfig{}
	if effort := request.ReasoningEffort; effort != "" {
		if !slices.Contains([]string{"low", "medium", "high", "xhigh", "max"}, effort) {
			return api.Incapable("reasoning_effort")
		}
		config.Effort = effort
	}
	if format := request.ResponseFormat; format != nil && format.Type != "text" {
		if format.Type != "json_schema" {
			return api.Incapable("response_format")
		}
		// This API has no place for the name, and always enforces the schema.
		var wrapper struct {
			Name        string         `json:"name"`
			Description string         `json:"description"`
			Strict      *bool          `json:"strict"`
			Schema      jsontext.Value `json:"schema"`
		}
		if err := json.Unmarshal(format.JSONSchema, &wrapper, json.RejectUnknownMembers(true)); err != nil || wrapper.Name == "" || wrapper.Schema.Kind() != '{' {
			return api.Invalid("response_format.json_schema", "A name and a schema object are required.")
		}
		if wrapper.Strict != nil && !*wrapper.Strict {
			return api.Incapable("response_format.json_schema.strict")
		}
		if wrapper.Description != "" {
			return api.Incapable("response_format.json_schema.description")
		}
		config.Format = &outputFormat{"json_schema", wrapper.Schema}
	}
	if config != (outputConfig{}) {
		m.OutputConfig = &config
	}
	return nil
}

func (anthropic) Authorize(header http.Header, credential string) {
	header.Set("X-Api-Key", credential)
}

// OutOfFunds recognizes the documented codes. A limit that the account's owner
// set is a plain 400, which the gateway never marks as worth retrying.
func (anthropic) OutOfFunds(status int, body []byte) bool {
	var failure struct {
		Error struct {
			Details struct {
				Code string `json:"error_code"`
			} `json:"details"`
		} `json:"error"`
	}
	return status == http.StatusPaymentRequired ||
		status == http.StatusTooManyRequests && json.Unmarshal(body, &failure) == nil && failure.Error.Details.Code == "enforced_spend_limit_reached"
}

// anthropicUsage holds running totals. A field that is absent has not changed.
type anthropicUsage struct {
	Input      *int64 `json:"input_tokens"`
	CacheWrite *int64 `json:"cache_creation_input_tokens"`
	CacheRead  *int64 `json:"cache_read_input_tokens"`
	Output     *int64 `json:"output_tokens"`
}

func (u *anthropicUsage) update(latest anthropicUsage) {
	for _, field := range []struct{ to, from **int64 }{
		{&u.Input, &latest.Input}, {&u.CacheWrite, &latest.CacheWrite}, {&u.CacheRead, &latest.CacheRead}, {&u.Output, &latest.Output},
	} {
		if *field.from != nil {
			*field.to = *field.from
		}
	}
}

// tokens returns nil when the provider reported nothing.
func (u *anthropicUsage) tokens() *api.Usage {
	if u.Input == nil && u.Output == nil {
		return nil
	}
	value := func(p *int64) int64 {
		if p == nil {
			return 0
		}
		return *p
	}
	prompt := value(u.Input) + value(u.CacheWrite) + value(u.CacheRead) // Input excludes cached tokens
	return &api.Usage{PromptTokens: &prompt, CompletionTokens: new(value(u.Output)), TotalTokens: prompt + value(u.Output)}
}

// finishReason fails for reasons that do not end an answer, and for new ones.
// schema_enforcement_failed is one of them: that output must be discarded.
func finishReason(stop string) (string, error) {
	switch stop {
	case "end_turn", "stop_sequence":
		return "stop", nil
	case "max_tokens", "model_context_window_exceeded":
		return "length", nil
	case "tool_use":
		return "tool_calls", nil
	case "refusal":
		return "content_filter", nil
	}
	return "", errUnfinished
}

func hidden(blockType string) bool {
	return blockType == "thinking" || blockType == "redacted_thinking"
}

func (anthropic) Decode(raw []byte) (*api.Completion, error) {
	var message struct {
		Content    []contentBlock `json:"content"`
		StopReason string         `json:"stop_reason"`
		Usage      anthropicUsage `json:"usage"`
	}
	if err := json.Unmarshal(raw, &message); err != nil {
		return nil, err
	}
	finish, err := finishReason(message.StopReason)
	if err != nil {
		return nil, err
	}
	answer := api.ResponseMessage{Role: "assistant"}
	var text strings.Builder
	for _, block := range message.Content {
		switch {
		case block.Type == "text":
			text.WriteString(block.Text)
		case block.Type == "tool_use":
			answer.ToolCalls = append(answer.ToolCalls, api.ToolCall{
				ID: block.ID, Type: "function", Function: api.ToolCallFunction{Name: block.Name, Arguments: string(block.Input)},
			})
		case !hidden(block.Type):
			return nil, errUnexpected
		}
	}
	if finish != "tool_calls" {
		answer.ToolCalls = nil // this API says to run tools only after a tool_use stop
	}
	if content := text.String(); content != "" || len(answer.ToolCalls) == 0 {
		answer.Content = &content
	}
	return &api.Completion{
		Object: "chat.completion", Created: time.Now().Unix(), Usage: message.Usage.tokens(),
		Choices: []api.CompletionChoice{{Message: answer, FinishReason: &finish}},
	}, nil
}

func (anthropic) NewStream() Stream {
	return &anthropicStream{created: time.Now().Unix(), open: map[int]*openBlock{}}
}

type anthropicStream struct {
	created   int64
	open      map[int]*openBlock // by the provider's block index
	toolCalls int
	held      []api.Chunk // arguments the gateway fills in, kept until the stop reason is known
	stop      string
	usage     anthropicUsage
}

var knownEvents = []string{
	"error", "message_start", "content_block_start", "content_block_delta", "content_block_stop", "message_delta", "message_stop",
}

type openBlock struct {
	kind      string
	toolIndex int
	input     string // the arguments, if no fragments arrive
}

func (s *anthropicStream) Translate(event sse.Event) ([]api.Chunk, bool, error) {
	var kind struct {
		Type string `json:"type"`
	}
	if err := json.Unmarshal(event.Data, &kind); err != nil {
		return nil, false, err
	}
	if !slices.Contains(knownEvents, kind.Type) {
		return nil, false, nil // ping, and event types added later in any shape
	}
	var data struct {
		Index   int `json:"index"`
		Message struct {
			Usage anthropicUsage `json:"usage"`
		} `json:"message"`
		Block contentBlock `json:"content_block"`
		Delta struct {
			Type        string `json:"type"`
			Text        string `json:"text"`
			PartialJSON string `json:"partial_json"`
			StopReason  string `json:"stop_reason"`
		} `json:"delta"`
		Usage anthropicUsage `json:"usage"`
	}
	if err := json.Unmarshal(event.Data, &data); err != nil {
		return nil, false, err
	}
	switch kind.Type {
	case "error":
		return nil, false, errReported
	case "message_start":
		s.usage.update(data.Message.Usage)
		empty := ""
		return s.delta(api.Delta{Role: "assistant", Content: &empty}), false, nil
	case "content_block_start":
		return s.startBlock(data.Index, data.Block)
	case "content_block_delta":
		block := s.open[data.Index]
		switch {
		case block == nil:
			return nil, false, errUnexpected
		case hidden(block.kind):
			return nil, false, nil
		case data.Delta.Type == "text_delta" && block.kind == "text":
			return s.delta(api.Delta{Content: &data.Delta.Text}), false, nil
		case data.Delta.Type == "input_json_delta" && block.kind == "tool_use":
			if data.Delta.PartialJSON == "" {
				return nil, false, nil
			}
			block.input = ""
			return s.arguments(block, data.Delta.PartialJSON), false, nil
		}
		return nil, false, errUnexpected
	case "content_block_stop":
		block := s.open[data.Index]
		delete(s.open, data.Index)
		if block != nil && block.kind == "tool_use" && block.input != "" {
			s.held = append(s.held, s.arguments(block, block.input)...) // a call without arguments sends no fragments
		}
	case "message_delta":
		s.usage.update(data.Usage)
		if data.Delta.StopReason != "" {
			s.stop = data.Delta.StopReason
		}
	case "message_stop":
		return s.end()
	}
	return nil, false, nil
}

func (s *anthropicStream) startBlock(index int, block contentBlock) ([]api.Chunk, bool, error) {
	opened := &openBlock{kind: block.Type}
	s.open[index] = opened
	switch {
	case block.Type == "text":
		if block.Text != "" {
			return s.delta(api.Delta{Content: &block.Text}), false, nil
		}
		return nil, false, nil
	case block.Type == "tool_use":
		opened.toolIndex, opened.input = s.toolCalls, string(block.Input)
		s.toolCalls++
		call := api.ToolCallDelta{Index: opened.toolIndex, ID: block.ID, Type: "function"}
		call.Function.Name = block.Name
		return s.delta(api.Delta{ToolCalls: []api.ToolCallDelta{call}}), false, nil
	case hidden(block.Type):
		return nil, false, nil
	}
	return nil, false, errUnexpected
}

// end reports the finish reason only once the provider has closed the message,
// so a client never sees one on an answer that is then cut off.
func (s *anthropicStream) end() ([]api.Chunk, bool, error) {
	finish, err := finishReason(s.stop)
	if err != nil {
		return nil, false, err
	}
	if finish == "tool_calls" && len(s.open) > 0 {
		return nil, false, errUnfinished // the arguments of a call are incomplete
	}
	last := s.delta(api.Delta{})
	last[0].Choices[0].FinishReason = &finish
	if finish == "tool_calls" {
		last = append(s.held, last...)
	}
	if usage := s.usage.tokens(); usage != nil {
		last = append(last, api.Chunk{Object: "chat.completion.chunk", Created: s.created, Choices: []api.ChunkChoice{}, Usage: usage})
	}
	return last, true, nil
}

func (s *anthropicStream) arguments(block *openBlock, fragment string) []api.Chunk {
	call := api.ToolCallDelta{Index: block.toolIndex}
	call.Function.Arguments = fragment
	return s.delta(api.Delta{ToolCalls: []api.ToolCallDelta{call}})
}

func (s *anthropicStream) delta(delta api.Delta) []api.Chunk {
	return []api.Chunk{{Object: "chat.completion.chunk", Created: s.created, Choices: []api.ChunkChoice{{Delta: delta}}}}
}
