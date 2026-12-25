package server

import (
	"bytes"
	"encoding/json/v2"
	"io"
	"net/http"
	"net/http/httputil"
	"net/url"
	"os"
	"strings"
	"testing"
)

// TestLive sends a few small requests to a real provider. It costs money, or
// free quota, so it is skipped unless all these variables are set:
//
//	TOLLGATE_LIVE_PROVIDER  openai or anthropic, the API format to speak
//	TOLLGATE_LIVE_URL       for example https://api.openai.com
//	TOLLGATE_LIVE_MODEL     the provider's model ID
//	TOLLGATE_LIVE_KEY_FILE  a file that holds only the API key
//
// Traffic passes through a local proxy, because base_url in a snapshot cannot
// have a path, and some compatible services need one.
func TestLive(t *testing.T) {
	name, address := os.Getenv("TOLLGATE_LIVE_PROVIDER"), os.Getenv("TOLLGATE_LIVE_URL")
	model, keyFile := os.Getenv("TOLLGATE_LIVE_MODEL"), os.Getenv("TOLLGATE_LIVE_KEY_FILE")
	if name == "" || address == "" || model == "" || keyFile == "" {
		t.Skip("TOLLGATE_LIVE_* is not set")
	}
	target, err := url.Parse(address)
	if err != nil || target.Scheme != "https" {
		t.Fatal("TOLLGATE_LIVE_URL must be an https URL")
	}
	raw, err := os.ReadFile(keyFile)
	if err != nil {
		t.Fatal(err)
	}
	key := strings.TrimSpace(string(raw))
	proxy := &httputil.ReverseProxy{Rewrite: func(r *httputil.ProxyRequest) {
		r.SetURL(target)
		r.Out.Header.Del("Accept-Encoding") // so that an error can be shown as text
	}}
	proxy.ModifyResponse = func(r *http.Response) error {
		t.Logf("provider answered %d", r.StatusCode)
		if r.StatusCode != http.StatusOK { // the gateway withholds this text, but the tester needs it
			body, _ := io.ReadAll(io.LimitReader(r.Body, 1000))
			t.Logf("provider said: %s", body)
			r.Body = io.NopCloser(io.MultiReader(bytes.NewReader(body), r.Body))
		}
		return nil
	}
	h := start(t, options{provider: proxy, speaks: name, snapshot: func(s string) string {
		return strings.Replace(s, `"fake-1"`, `"`+model+`"`, 1)
	}})
	h.server.credentials = func(string) (string, error) { return key, nil }

	const limit = `"max_completion_tokens":600,`
	reachable := t.Run("complete", func(t *testing.T) {
		got := readCompletion(t, h.post(chatBody(false, "Reply with one short greeting.", limit)))
		if content := got.Choices[0].Message.Content; content == nil || *content == "" || got.Usage == nil {
			t.Errorf("completion = %+v", got)
		}
	})
	if !reachable {
		return // do not spend more quota
	}
	t.Run("stream", func(t *testing.T) {
		got := readStream(t, h.post(chatBody(true, "Count from 1 to 5.", limit+`"stream_options":{"include_usage":true},`)))
		if !got.complete() || got.content == "" || got.usageChunks != 1 {
			t.Errorf("stream = %+v, error = %+v", got, got.err)
		}
	})
	t.Run("tool loop", func(t *testing.T) {
		const question = "What is the weather in Hanoi? Use the tool."
		got := readStream(t, h.post(chatBody(true, question, limit+weatherTool)))
		if !got.complete() || got.finish != "tool_calls" || got.toolName != "get_weather" {
			t.Fatalf("stream = %+v, error = %+v", got, got.err)
		}
		arguments, err := json.Marshal(got.toolArguments)
		if err != nil {
			t.Fatal(err)
		}
		answer := readCompletion(t, h.post(`{"model":"chat-default",`+limit+weatherTool+`"messages":[
			{"role":"user","content":"`+question+`"},
			{"role":"assistant","tool_calls":[{"id":"call_1","type":"function","function":{"name":"get_weather","arguments":`+string(arguments)+`}}]},
			{"role":"tool","tool_call_id":"call_1","content":"31 degrees, sunny"}]}`))
		if content := answer.Choices[0].Message.Content; content == nil || !strings.Contains(*content, "31") {
			t.Errorf("answer = %+v", answer)
		}
	})
	if strings.Contains(h.logs.String(), key) {
		t.Error("the provider key is in the logs")
	}
	t.Logf("gateway log:\n%s", h.logs)
}
