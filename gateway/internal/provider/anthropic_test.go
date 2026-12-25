package provider

import (
	"encoding/json/v2"
	"errors"
	"os"
	"reflect"
	"strings"
	"testing"

	"github.com/ductai202/tollgate-ai/gateway/internal/api"
	"github.com/ductai202/tollgate-ai/gateway/internal/sse"
)

const (
	hi   = `"messages":[{"role":"user","content":"hi"}]`
	tool = `"tools":[{"type":"function","function":{"name":"f","description":"d","parameters":{"type":"object"},"strict":true}}]`
)

func encode(t *testing.T, fields string) (map[string]any, *api.Error) {
	t.Helper()
	if !strings.Contains(fields, `"messages"`) {
		fields += "," + hi
	}
	request, apiErr := api.ParseRequest([]byte(`{"model":"chat-default",` + strings.TrimPrefix(fields, ",") + `}`))
	if apiErr != nil {
		t.Fatalf("not a valid request: %+v", apiErr)
	}
	call, apiErr := anthropic{}.Encode(request, "upstream-model", 1024)
	if apiErr != nil {
		return nil, apiErr
	}
	var body map[string]any
	if err := json.Unmarshal(call.Body, &body); err != nil {
		t.Fatal(err)
	}
	return body, nil
}

// Covers INV-11 for a provider whose format differs: every field that passes the
// first check reaches Anthropic in some form, or is refused by name.
func TestAnthropicHonorsOrRefusesEveryField(t *testing.T) {
	const refused = "refused"
	fields := map[string]struct{ request, member, want string }{
		"model":                 {``, "model", `"upstream-model"`},
		"messages":              {hi, "messages", `[{"role":"user","content":[{"type":"text","text":"hi"}]}]`},
		"stream":                {`"stream":true`, "stream", `true`},
		"stream_options":        {`"stream":true,"stream_options":{"include_usage":true}`, "stream", `true`}, // always reported
		"max_completion_tokens": {`"max_completion_tokens":10`, "max_tokens", `10`},
		"max_tokens":            {`"max_tokens":10`, "max_tokens", `10`},
		"stop":                  {`"stop":["END","\n\nHuman"]`, "stop_sequences", `["END","\n\nHuman"]`},
		"temperature":           {`"temperature":0.5`, refused, ""},
		"top_p":                 {`"top_p":0.5`, refused, ""},
		"seed":                  {`"seed":7`, refused, ""},
		"frequency_penalty":     {`"frequency_penalty":0.5`, refused, ""},
		"presence_penalty":      {`"presence_penalty":0.5`, refused, ""},
		"tools":                 {tool, "tools", `[{"name":"f","description":"d","input_schema":{"type":"object"},"strict":true}]`},
		"tool_choice":           {tool + `,"tool_choice":{"type":"function","function":{"name":"f"}}`, "tool_choice", `{"type":"tool","name":"f"}`},
		"parallel_tool_calls":   {tool + `,"parallel_tool_calls":false`, "tool_choice", `{"type":"auto","disable_parallel_tool_use":true}`},
		"response_format":       {`"response_format":{"type":"json_schema","json_schema":{"name":"n","strict":true,"schema":{"type":"object"}}}`, "output_config", `{"format":{"type":"json_schema","schema":{"type":"object"}}}`},
		"reasoning_effort":      {`"reasoning_effort":"low"`, "output_config", `{"effort":"low"}`},
		"n":                     {`"n":1`, "model", `"upstream-model"`},         // changes nothing
		"store":                 {`"store":false`, "model", `"upstream-model"`}, // changes nothing
	}
	raw, err := os.ReadFile("../api/testdata/openai_chat_fields.txt")
	if err != nil {
		t.Fatal(err)
	}
	for field := range strings.Lines(string(raw)) {
		field = strings.TrimSpace(field)
		if field == "" || field[0] == '#' {
			continue
		}
		test, ok := fields[field]
		if !ok {
			for _, value := range []string{`2`, `true`, `"x"`, `{}`, `[]`} {
				if _, apiErr := api.ParseRequest([]byte(`{"model":"m",` + hi + `,"` + field + `":` + value + `}`)); apiErr == nil {
					t.Errorf("%s is accepted, but this test does not know what Anthropic receives", field)
				}
			}
			continue
		}
		t.Run(field, func(t *testing.T) {
			body, apiErr := encode(t, test.request)
			if test.member == refused {
				if apiErr == nil || apiErr.Param != field || apiErr.Code != "no_capable_deployment" {
					t.Errorf("error = %+v", apiErr)
				}
				return
			}
			if apiErr != nil {
				t.Fatalf("refused: %+v", apiErr)
			}
			var want any
			if err := json.Unmarshal([]byte(test.want), &want); err != nil {
				t.Fatal(err)
			}
			if !reflect.DeepEqual(body[test.member], want) {
				t.Errorf("%s = %v, want %v", test.member, body[test.member], want)
			}
		})
	}
}

func TestAnthropicRequests(t *testing.T) {
	message := func(list string) string { return `"messages":[` + list + `]` }
	const (
		user   = `{"role":"user","content":"a"}`
		answer = `{"role":"assistant","content":"b"}`
		late   = `{"role":"developer","content":"c"}`
	)
	tests := map[string]struct{ request, member, want, param string }{
		"default limit":             {``, "max_tokens", `1024`, ""},
		"leading instructions":      {message(`{"role":"system","content":"s"},{"role":"developer","content":[{"type":"text","text":"d"}]},` + user), "system", `[{"type":"text","text":"s"},{"type":"text","text":"d"}]`, ""},
		"late instruction":          {message(user + `,` + late), "messages", `[{"role":"user","content":[{"type":"text","text":"a"}]},{"role":"system","content":[{"type":"text","text":"c"}]}]`, ""},
		"misplaced instruction":     {message(user + `,` + answer + `,` + late + `,` + user), "", "", "messages"},
		"instruction before a user": {message(user + `,` + late + `,` + user), "", "", "messages"},
		"unfinished answer":         {message(user + `,` + answer), "", "", "messages"},
		"only instructions":         {message(`{"role":"system","content":"s"}`), "", "", "messages"},
		"empty content":             {message(`{"role":"user","content":""}`), "", "", "messages.0.content"},
		"arguments not JSON":        {message(user + `,{"role":"assistant","tool_calls":[{"id":"i","type":"function","function":{"name":"f","arguments":"{x"}}]}`), "", "", "messages.1.tool_calls.0.function.arguments"},
		"arguments not an object":   {message(user + `,{"role":"assistant","tool_calls":[{"id":"i","type":"function","function":{"name":"f","arguments":"[]"}}]}`), "", "", "messages.1.tool_calls.0.function.arguments"},
		"one stop":                  {`"stop":"END"`, "stop_sequences", `["END"]`, ""},
		"blank stop":                {`"stop":["END","\n"]`, "", "", "stop"},
		"no parameters":             {`"tools":[{"type":"function","function":{"name":"f"}}]`, "tools", `[{"name":"f","input_schema":{"type":"object","properties":{}}}]`, ""},
		"no tool":                   {tool + `,"tool_choice":"none"`, "tool_choice", `{"type":"none"}`, ""},
		"any tool":                  {tool + `,"tool_choice":"required"`, "tool_choice", `{"type":"any"}`, ""},
		"no JSON mode":              {`"response_format":{"type":"json_object"}`, "", "", "response_format"},
		"text format":               {`"response_format":{"type":"text"}`, "output_config", `null`, ""},
		"schema description":        {`"response_format":{"type":"json_schema","json_schema":{"name":"n","description":"d","schema":{}}}`, "", "", "response_format.json_schema.description"},
		"schema extra":              {`"response_format":{"type":"json_schema","json_schema":{"name":"n","extra":1,"schema":{}}}`, "", "", "response_format.json_schema"},
		"schema missing":            {`"response_format":{"type":"json_schema","json_schema":{"name":"n"}}`, "", "", "response_format.json_schema"},
		"schema not strict":         {`"response_format":{"type":"json_schema","json_schema":{"name":"n","strict":false,"schema":{}}}`, "", "", "response_format.json_schema.strict"},
		"schema without name":       {`"response_format":{"type":"json_schema","json_schema":{"schema":{}}}`, "", "", "response_format.json_schema"},
		"null parameters":           {`"tools":[{"type":"function","function":{"name":"f","parameters":null}}]`, "tools", `[{"name":"f","input_schema":{"type":"object","properties":{}}}]`, ""},
		"effort without equivalent": {`"reasoning_effort":"minimal"`, "", "", "reasoning_effort"},
	}
	for name, test := range tests {
		t.Run(name, func(t *testing.T) {
			body, apiErr := encode(t, test.request)
			if test.param != "" {
				if apiErr == nil || apiErr.Param != test.param || apiErr.Status != 400 {
					t.Errorf("error = %+v, want one about %s", apiErr, test.param)
				}
				return
			}
			if apiErr != nil {
				t.Fatalf("refused: %+v", apiErr)
			}
			var want any
			if err := json.Unmarshal([]byte(test.want), &want); err != nil {
				t.Fatal(err)
			}
			if !reflect.DeepEqual(body[test.member], want) {
				t.Errorf("%s = %v, want %v", test.member, body[test.member], want)
			}
		})
	}
}

// Covers INV-06: only reasons that end an answer count as an ending.
func TestAnthropicStopReasons(t *testing.T) {
	tests := map[string]string{
		"end_turn": "stop", "stop_sequence": "stop", "max_tokens": "length", "model_context_window_exceeded": "length",
		"tool_use": "tool_calls", "refusal": "content_filter",
		"pause_turn": "", "schema_enforcement_failed": "", "added_later": "", "": "",
	}
	for stop, want := range tests {
		t.Run(stop, func(t *testing.T) {
			answer, err := anthropic{}.Decode([]byte(`{"content":[{"type":"text","text":"a"}],"stop_reason":"` + stop + `"}`))
			switch {
			case want == "" && !errors.Is(err, errUnfinished):
				t.Errorf("Decode = %+v, %v", answer, err)
			case want != "" && (err != nil || *answer.Choices[0].FinishReason != want):
				t.Errorf("Decode = %+v, %v, want %s", answer, err, want)
			}
			chunks, done, err := translate(
				`{"type":"message_start","message":{}}`,
				`{"type":"message_delta","delta":{"stop_reason":"`+stop+`"}}`,
				`{"type":"message_stop"}`)
			if done != (want != "") || done != (err == nil) {
				t.Fatalf("done = %v, error = %v", done, err)
			}
			if done && *chunks[len(chunks)-1].Choices[0].FinishReason != want {
				t.Errorf("chunks = %+v", chunks)
			}
		})
	}
}

func translate(events ...string) (all []api.Chunk, done bool, err error) {
	stream := anthropic{}.NewStream()
	for _, event := range events {
		var chunks []api.Chunk
		chunks, done, err = stream.Translate(sse.Event{Data: []byte(event)})
		all = append(all, chunks...)
		if err != nil || done {
			return all, done, err
		}
	}
	return all, false, nil
}

func TestAnthropicStreamToolCalls(t *testing.T) {
	const (
		first  = `{"type":"content_block_start","index":1,"content_block":{"type":"tool_use","id":"a","name":"f","input":{}}}`
		second = `{"type":"content_block_start","index":2,"content_block":{"type":"tool_use","id":"b","name":"g","input":{}}}`
		stop   = `{"type":"message_delta","delta":{"stop_reason":"tool_use"}}`
		end    = `{"type":"message_stop"}`
	)
	chunks, done, err := translate(first, `{"type":"content_block_stop","index":1}`, second,
		`{"type":"content_block_delta","index":2,"delta":{"type":"input_json_delta","partial_json":"{\"x\":1}"}}`,
		`{"type":"content_block_stop","index":2}`, stop, end)
	if !done || err != nil {
		t.Fatalf("done = %v, error = %v", done, err)
	}
	arguments := map[int]string{}
	for _, chunk := range chunks {
		for _, choice := range chunk.Choices {
			for _, call := range choice.Delta.ToolCalls {
				arguments[call.Index] += call.Function.Arguments
			}
		}
	}
	if arguments[0] != `{}` || arguments[1] != `{"x":1}` {
		t.Errorf("arguments = %v", arguments)
	}
	for name, events := range map[string][]string{
		"call never closed":   {first, stop, end},
		"delta without block": {`{"type":"content_block_delta","index":4,"delta":{"type":"text_delta","text":"x"}}`},
		"unknown block":       {`{"type":"content_block_start","index":0,"content_block":{"type":"hologram"}}`},
		"unknown delta":       {first, `{"type":"content_block_delta","index":1,"delta":{"type":"citations_delta"}}`},
	} {
		if _, done, err := translate(events...); done || err == nil {
			t.Errorf("%s: done = %v, error = %v", name, done, err)
		}
	}
	if _, err := (anthropic{}).Decode([]byte(`{"content":[{"type":"hologram"}],"stop_reason":"end_turn"}`)); !errors.Is(err, errUnexpected) {
		t.Errorf("unknown block: %v", err)
	}
}

// Covers INV-14: Anthropic says to run tools only when the stop reason is tool_use.
func TestAnthropicWithholdsCallsThatMustNotRun(t *testing.T) {
	const call = `{"type":"tool_use","id":"a","name":"delete_all","input":{}}`
	for stop, want := range map[string]bool{"tool_use": true, "refusal": false, "max_tokens": false} {
		answer, err := anthropic{}.Decode([]byte(`{"content":[` + call + `],"stop_reason":"` + stop + `"}`))
		if err != nil {
			t.Fatal(err)
		}
		if got := len(answer.Choices[0].Message.ToolCalls) == 1; got != want {
			t.Errorf("%s: whole answer has the call: %v, want %v", stop, got, want)
		}
		chunks, done, err := translate(`{"type":"content_block_start","index":0,"content_block":`+call+`}`, `{"type":"content_block_stop","index":0}`,
			`{"type":"message_delta","delta":{"stop_reason":"`+stop+`"}}`, `{"type":"message_stop"}`)
		if !done || err != nil {
			t.Fatalf("%s: done = %v, error = %v", stop, done, err)
		}
		arguments := ""
		for _, chunk := range chunks {
			for _, part := range chunk.Choices[0].Delta.ToolCalls {
				arguments += part.Function.Arguments
			}
		}
		if (arguments == "{}") != want {
			t.Errorf("%s: streamed arguments = %q", stop, arguments)
		}
	}
}

func TestAnthropicStreamToleratesNewEvents(t *testing.T) {
	for _, event := range []string{`{"type":"notice","message":"hello"}`, `{"type":"notice","delta":"x","index":"a","usage":[]}`} {
		if _, _, err := translate(event); err != nil {
			t.Errorf("%s: %v", event, err)
		}
	}
}

func TestAnthropicKeepsInputFromTheBlockStart(t *testing.T) {
	chunks, _, err := translate(`{"type":"content_block_start","index":0,"content_block":{"type":"tool_use","id":"a","name":"f","input":{"x":1}}}`,
		`{"type":"content_block_stop","index":0}`, `{"type":"message_delta","delta":{"stop_reason":"tool_use"}}`, `{"type":"message_stop"}`)
	if err != nil {
		t.Fatal(err)
	}
	if got := chunks[1].Choices[0].Delta.ToolCalls; len(got) != 1 || got[0].Function.Arguments != `{"x":1}` {
		t.Errorf("chunks = %+v", chunks)
	}
}

func TestOpenAIAcceptsANullError(t *testing.T) {
	_, _, err := openAI{}.NewStream().Translate(sse.Event{Data: []byte(`{"error":null,"choices":[{"index":0,"delta":{"content":"a"}}]}`)})
	if err != nil {
		t.Error(err)
	}
}
