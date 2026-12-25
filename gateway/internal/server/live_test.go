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

	"github.com/ductai202/tollgate-ai/gateway/internal/admission"
)

// live starts a gateway in front of a real provider. It costs money, or
// free quota, so the test is skipped unless all these variables are set:
//
//	TOLLGATE_LIVE_PROVIDER  openai or anthropic, the API format to speak
//	TOLLGATE_LIVE_URL       for example https://api.openai.com
//	TOLLGATE_LIVE_MODEL     the provider's model ID
//	TOLLGATE_LIVE_KEY_FILE  a file that holds only the API key
//
// Traffic passes through a local proxy, because base_url in a snapshot cannot
// have a path, and some compatible services need one.
func live(t *testing.T, gate Gate) (h *harness, key string) {
	t.Helper()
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
	key = strings.TrimSpace(string(raw))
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
	h = start(t, options{gate: gate, provider: proxy, speaks: name, snapshot: func(s string) string {
		return strings.Replace(s, `"fake-1"`, `"`+model+`"`, 1)
	}})
	h.server.credentials = func(string) (string, error) { return key, nil }
	return h, key
}

func TestLive(t *testing.T) {
	h, key := live(t, nil)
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

// TestLiveEstimate shows how far the estimate is from the provider's own count.
// It fails only if nothing could be measured: a low estimate is a result.
func TestLiveEstimate(t *testing.T) {
	gate := &scriptedGate{}
	h, _ := live(t, gate)
	repeat := func(s string, n int) string { return strings.Repeat(s, n) }
	measured := 0
	for _, test := range []struct{ name, prompt string }{
		{"one word", "Hello"},
		{"English", repeat("The warehouse team checks every delivery before noon and writes the result in a shared list. ", 20)},
		{"Vietnamese", repeat("Nhóm kho kiểm tra mọi lô hàng trước buổi trưa và ghi kết quả vào danh sách chung. ", 20)},
		{"Chinese", repeat("仓库团队在中午之前检查每一批货物，并把结果写进共享列表。", 20)},
		{"code", repeat("func add(a, b int) int {\n\treturn a + b // no overflow check\n}\n", 20)},
		{"JSON", repeat(`{"id": 48213, "ok": true, "items": [1, 2, 3], "name": "box"}, `, 20)},
		{"digits", repeat("7391 5520 8846 1037 ", 60)},
		{"symbols", repeat("@#~ ^|% }{ $;: <>! ", 60)},
	} {
		content, err := json.Marshal("Answer only with OK. Text: " + test.prompt)
		if err != nil {
			t.Fatal(err)
		}
		before := len(gate.settled())
		resp := h.post(`{"model":"chat-default","max_completion_tokens":16,"messages":[{"role":"user","content":` + string(content) + `}]}`)
		_, _ = io.ReadAll(resp.Body)
		eventually(t, "settlement", func() bool { return len(gate.settled()) == before+1 })
		result := gate.settled()[before].result
		if result == nil || result.Basis != admission.ProviderReported || result.InputTokens == 0 {
			t.Logf("%-10s not measured, status %d", test.name, resp.StatusCode)
			continue
		}
		measured++
		estimate := gate.admitted[before].Attempt.InputTokens
		t.Logf("%-10s estimate %5d, real %5d, ratio %.2f", test.name, estimate, result.InputTokens, float64(estimate)/float64(result.InputTokens))
	}
	if measured == 0 {
		t.Error("nothing was measured")
	}
}
