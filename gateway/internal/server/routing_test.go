package server

import (
	"bytes"
	"context"
	"encoding/json/v2"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"
	"sync"
	"testing"
	"testing/synctest"
	"time"
)

// models returns a change of the example snapshot: the alias gets these deployments,
// each with its own model name, so the provider sees which one was chosen.
func models(strategy string, deployments ...map[string]any) func(string) string {
	return func(document string) string {
		var snapshot map[string]any
		if err := json.Unmarshal([]byte(document), &snapshot); err != nil {
			panic(err)
		}
		base := snapshot["deployments"].([]any)[0].(map[string]any)
		var all, targets []any
		for i, changes := range deployments {
			d := map[string]any{}
			for _, from := range []map[string]any{base, changes} {
				for name, value := range from {
					d[name] = value
				}
			}
			d["upstream_model"] = "model of " + d["id"].(string)
			all = append(all, d)
			targets = append(targets, map[string]any{"id": d["id"], "priority": i + 1})
		}
		snapshot["deployments"] = all
		alias := snapshot["aliases"].([]any)[0].(map[string]any)
		alias["strategy"], alias["deployments"] = strategy, targets
		raw, err := json.Marshal(snapshot)
		if err != nil {
			panic(err)
		}
		return string(raw)
	}
}

type object = map[string]any

func price(output int64) object {
	return object{"version": 1, "input_micro_usd_per_mtok": 0, "output_micro_usd_per_mtok": output}
}

func (h *harness) calledModel() string {
	var request struct{ Model string }
	_ = json.Unmarshal(h.provider.LastRequest(), &request, anyCase)
	return strings.TrimPrefix(request.Model, "model of ")
}

func TestTheAliasChoosesItsDeployment(t *testing.T) {
	for name, test := range map[string]struct {
		strategy    string
		deployments []object
		extra, want string
	}{
		"priority":           {"priority", []object{{"id": "d_a"}, {"id": "d_b"}}, "", "d_a"},
		"cost":               {"cost", []object{{"id": "d_a", "price": price(2_000_000)}, {"id": "d_b", "price": price(1_000_000)}}, "", "d_b"},
		"region before cost": {"cost", []object{{"id": "d_a", "price": price(2_000_000)}, {"id": "d_b", "region": "mars", "price": price(1)}}, "", "d_a"},
		"capability":         {"priority", []object{{"id": "d_a", "capabilities": []string{}}, {"id": "d_b"}}, `"temperature":1,`, "d_b"},
		"window":             {"priority", []object{{"id": "d_a", "context_tokens": 10}, {"id": "d_b"}}, `"max_completion_tokens":11,`, "d_b"},
		"host not allowed":   {"priority", []object{{"id": "d_a", "base_url": "http://other.test"}, {"id": "d_b"}}, "", "d_b"},
		"no credential":      {"priority", []object{{"id": "d_a", "provider": "openai", "base_url": "https://other.test"}, {"id": "d_b"}}, "", "d_b"},
	} {
		t.Run(name, func(t *testing.T) {
			h := start(t, options{snapshot: models(test.strategy, test.deployments...)})
			if c := readCompletion(t, h.post(chatBody(false, "hi", test.extra))); c.Model != "chat-default" {
				t.Errorf("the client sees the model %q", c.Model)
			}
			if got := h.calledModel(); got != test.want {
				t.Errorf("called %q, want %q", got, test.want)
			}
			if started := h.provider.Stats().Started; started != 1 {
				t.Errorf("%d calls", started)
			}
		})
	}
}

// Anthropic cannot continue a conversation that ends with the assistant, and no
// capability says so. Only its adapter knows.
func TestADeploymentThatCannotExpressTheRequestIsSkipped(t *testing.T) {
	anthropic := object{"id": "d_a", "provider": "anthropic", "capabilities": []string{}, "credential_ref": "key"}
	h := start(t, options{speaks: "openai", snapshot: func(document string) string {
		return models("priority", anthropic, object{"id": "d_b", "provider": "openai"})(document)
	}, provider: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != chatPath {
			t.Errorf("called %s", r.URL.Path)
		}
		_, _ = w.Write([]byte(`{"choices":[{"message":{"role":"assistant","content":"ok"},"finish_reason":"stop"}]}`))
	})})
	const body = `{"model":"chat-default","messages":[{"role":"user","content":"a"},{"role":"assistant","content":"b"}]}`
	readCompletion(t, h.post(body))
	eventually(t, "the reason", func() bool { return strings.Contains(h.logs.String(), `"deployment":"d_a","refused":"request"`) })
}

func TestErrorsWhenNoDeploymentIsLeft(t *testing.T) {
	for name, test := range map[string]struct {
		change       object
		extra        string
		status       int
		code, param  string
		messageHolds string
	}{
		"region":     {object{"region": "mars"}, "", 403, "region_not_allowed", "model", ""},
		"capability": {object{"capabilities": []string{}}, `"top_p":1,`, 400, "no_capable_deployment", "top_p", ""},
		"window":     {object{"context_tokens": 10}, `"max_tokens":11,`, 400, "invalid_request", "max_tokens", "at most 10"},
		"gateway":    {object{"base_url": "http://other.test"}, "", 503, "no_healthy_deployment", "", ""},
	} {
		t.Run(name, func(t *testing.T) {
			first, second := object{"id": "d_a"}, object{"id": "d_b"}
			for key, value := range test.change {
				first[key], second[key] = value, value
			}
			h := start(t, options{snapshot: models("priority", first, second)})
			resp := h.post(chatBody(false, "hi", test.extra))
			e := readError(t, resp.Body)
			param := ""
			if e.Param != nil {
				param = *e.Param
			}
			if resp.StatusCode != test.status || e.Code != test.code || param != test.param || !strings.Contains(e.Message, test.messageHolds) {
				t.Errorf("got %d %+v, param %q", resp.StatusCode, e, param)
			}
			if h.provider.Stats().Started != 0 {
				t.Error("the provider was called")
			}
			eventually(t, "a trace of the refusal", func() bool { return strings.Contains(h.logs.String(), `"refused"`) })
		})
	}
}

func TestTheDecisionCanBeReadInLogAndTrace(t *testing.T) {
	h := start(t, options{snapshot: models("cost", object{"id": "d_a", "price": price(3_000_000)}, object{"id": "d_b", "region": "mars"}, object{"id": "d_c", "price": price(1_000_000)})})
	readCompletion(t, h.post(chatBody(false, "canary content", `"max_completion_tokens":1000,`)))
	const want = `[{"deployment":"d_c","estimated_cost_micro_usd":1000},{"deployment":"d_a","estimated_cost_micro_usd":3000},{"deployment":"d_b","refused":"region"}]`
	eventually(t, "the log line", func() bool { return strings.Contains(h.logs.String(), `"route":`+want) })
	if !strings.Contains(h.logs.String(), `"strategy":"cost"`) || !strings.Contains(h.logs.String(), `"deployment":"d_c"`) {
		t.Errorf("logs = %s", h.logs.String())
	}
	found := false
	for _, span := range h.spans.GetSpans() {
		for _, a := range span.Attributes {
			found = found || (a.Key == "tollgate.route" && a.Value.AsString() == want)
		}
	}
	if !found {
		t.Error("the span has no route")
	}
}

// The first requests measure each deployment. After that the faster one is used.
func TestLatencyRoutingLearnsFromItsOwnRequests(t *testing.T) {
	for _, stream := range []bool{false, true} {
		var h *harness
		h = start(t, options{
			snapshot: models("latency", object{"id": "d_slow"}, object{"id": "d_fast"}),
			provider: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				slow := &delayed{ResponseWriter: w, wait: func() {
					if h.calledModel() == "d_slow" {
						time.Sleep(300 * time.Millisecond)
					}
				}}
				h.provider.ServeHTTP(slow, r)
			}),
		})
		var order []string
		for range 4 {
			resp := h.post(chatBody(stream, "hi", ""))
			if stream {
				readStream(t, resp)
			} else {
				readCompletion(t, resp)
			}
			order = append(order, h.calledModel())
		}
		if got := strings.Join(order, " "); got != "d_slow d_fast d_fast d_fast" {
			t.Errorf("stream %v: called %s", stream, got)
		}
	}
}

// delayed waits before the first byte.
type delayed struct {
	http.ResponseWriter
	wait func()
}

func (d *delayed) Write(p []byte) (int, error) {
	if d.wait != nil {
		d.wait()
		d.wait = nil
	}
	return d.ResponseWriter.Write(p)
}

func (d *delayed) Unwrap() http.ResponseWriter { return d.ResponseWriter }

func TestBandsAreCoarse(t *testing.T) {
	for d, want := range map[time.Duration]int{
		0: 1, 249 * time.Millisecond: 1, 250 * time.Millisecond: 2, 499 * time.Millisecond: 2, 500 * time.Millisecond: 3,
		time.Second: 4, 2 * time.Second: 5, 10 * time.Minute: 13,
	} {
		if got := band(d); got != want {
			t.Errorf("band(%v) = %d, want %d", d, got, want)
		}
	}
}

func TestLatencyIsAMovingAverageThatExpires(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		speed := newSpeeds()
		if got := speed.band("d", true); got != 0 {
			t.Errorf("not measured: band %d", got)
		}
		speed.observe("d", true, 100*time.Millisecond)
		if got := speed.band("d", true); got != 1 {
			t.Errorf("first measurement: band %d", got)
		}
		if speed.band("d", false) != 0 || speed.band("other", true) != 0 {
			t.Error("streams and other requests, or two deployments, share a number")
		}
		speed.observe("d", true, 800*time.Millisecond) // the average is now 240 ms
		if got := speed.band("d", true); got != 1 {
			t.Errorf("one slow answer moved the traffic: band %d", got)
		}
		speed.observe("d", true, 800*time.Millisecond) // 352 ms
		if got := speed.band("d", true); got != 2 {
			t.Errorf("band %d after two slow answers", got)
		}
		time.Sleep(speedLife - time.Second)
		if speed.band("d", true) != 2 {
			t.Error("forgotten too early")
		}
		time.Sleep(2 * time.Second)
		if speed.band("d", true) != 0 {
			t.Error("an old number still counts")
		}
		speed.observe("other", true, time.Second)
		if len(speed.averages) != 1 {
			t.Errorf("%d numbers are kept, old ones too", len(speed.averages))
		}
	})
}

func TestAFailureIsNotAFastAnswer(t *testing.T) {
	h := start(t, options{snapshot: models("latency", object{"id": "d_a"})})
	for _, stream := range []bool{false, true} {
		h.post(chatBody(stream, `fake:{"status":500}`, ""))
		h.post(chatBody(stream, `fake:{"disconnect_after":0}`, ""))
	}
	h.post(chatBody(true, `fake:{"disconnect_after":1}`, "")) // after the role, before any text
	eventually(t, "both to be remembered as failures", func() bool {
		return h.server.speeds.band("d_a", false) == noAnswer && h.server.speeds.band("d_a", true) == noAnswer
	})
}

// Without a mark for failures, a deployment that never gives a number would
// always be the next one to be measured, and get every request.
func TestADeploymentThatNeverAnswersLosesItsPlace(t *testing.T) {
	for name, fail := range map[string]func(http.ResponseWriter, *http.Request){
		"lost connection":         func(http.ResponseWriter, *http.Request) { panic(http.ErrAbortHandler) },
		"overloaded":              func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(http.StatusServiceUnavailable) },
		"slower than its clients": func(_ http.ResponseWriter, r *http.Request) { <-r.Context().Done() },
	} {
		for _, stream := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s, stream %v", name, stream), func(t *testing.T) {
				var h *harness
				h = start(t, options{
					snapshot: models("latency", object{"id": "d_bad"}, object{"id": "d_good"}),
					provider: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
						body, _ := io.ReadAll(r.Body)
						r.Body = io.NopCloser(bytes.NewReader(body))
						if strings.Contains(string(body), "d_bad") {
							fail(w, r)
							return
						}
						h.provider.ServeHTTP(w, r)
					}),
				})
				ctx, leave := context.WithTimeout(t.Context(), 400*time.Millisecond)
				defer leave()
				if resp, err := h.client.Do(h.request(ctx, chatBody(stream, "hi", ""))); err == nil {
					_, _ = io.Copy(io.Discard, resp.Body)
					_ = resp.Body.Close()
				}
				eventually(t, "the mark", func() bool { return h.server.speeds.band("d_bad", stream) == noAnswer })
				if resp := h.post(chatBody(stream, "hi", "")); resp.StatusCode != http.StatusOK || h.calledModel() != "d_good" {
					t.Errorf("status %d from %s", resp.StatusCode, h.calledModel())
				}
			})
		}
	}
}

// A tenant can send a bad request, or leave at once. Neither says anything about the deployment.
func TestSomeFailuresSayNothingAboutTheDeployment(t *testing.T) {
	h := start(t, options{snapshot: models("latency", object{"id": "d_a"})})
	h.post(chatBody(false, `fake:{"status":400}`, ""))
	ctx, leave := context.WithTimeout(t.Context(), 30*time.Millisecond)
	defer leave()
	if resp, err := h.client.Do(h.request(ctx, chatBody(false, `fake:{"hang_after":0}`, ""))); err == nil {
		_ = resp.Body.Close()
	}
	eventually(t, "the end of both", func() bool { return strings.Count(h.logs.String(), `"msg":"request"`) == 2 })
	if got := h.server.speeds.band("d_a", false); got != 0 {
		t.Errorf("band %d", got)
	}
}

func TestAFailureCorrectsTheAverageButDoesNotRenewIt(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		speed := newSpeeds()
		speed.observe("d", true, 100*time.Millisecond)
		time.Sleep(speedLife - time.Second)
		speed.missed("d", true, 10*time.Millisecond)
		if got := speed.band("d", true); got != 1 {
			t.Errorf("a quick failure changed the band to %d", got)
		}
		speed.missed("d", true, 10*time.Second) // it had not answered after 10 s
		if got := speed.band("d", true); got < 4 {
			t.Errorf("band %d after a long silence", got)
		}
		time.Sleep(2 * time.Second)
		if got := speed.band("d", true); got != 0 {
			t.Errorf("failures kept the old average alive: band %d", got)
		}
		speed.missed("d", true, time.Millisecond)
		if got := speed.band("d", true); got != noAnswer {
			t.Errorf("band %d without any answer", got)
		}
		speed.observe("d", true, 100*time.Millisecond)
		if got := speed.band("d", true); got != 1 {
			t.Errorf("band %d after the first answer", got)
		}
		speed.missed("e", true, 0)
		time.Sleep(speedLife + time.Second)
		if got := speed.band("e", true); got != 0 {
			t.Errorf("never tried again: band %d", got)
		}
	})
}

// Only the deployment without a credential could serve the request. The client must
// hear that this will pass, and not that its request is wrong.
func TestATemporaryProblemIsNotBlamedOnTheRequest(t *testing.T) {
	const endsWithAssistant = `{"model":"chat-default","messages":[{"role":"user","content":"a"},{"role":"assistant","content":"b"}]}`
	anthropic := func(id, credential string) object {
		return object{"id": id, "provider": "anthropic", "capabilities": []string{}, "credential_ref": credential}
	}
	for name, test := range map[string]struct {
		deployments []object
		status      int
		code        string
	}{
		"another could":     {[]object{anthropic("d_a", "key"), {"id": "d_b", "credential_ref": "missing"}}, 503, "no_healthy_deployment"},
		"no other could":    {[]object{anthropic("d_a", "key"), anthropic("d_b", "missing")}, 400, "no_capable_deployment"},
		"none is available": {[]object{anthropic("d_a", "missing"), {"id": "d_b", "credential_ref": "missing"}}, 503, "no_healthy_deployment"},
		"static":            {[]object{anthropic("d_a", "missing")}, 400, "no_capable_deployment"},
	} {
		t.Run(name, func(t *testing.T) {
			h := start(t, options{speaks: "openai", snapshot: models("priority", test.deployments...)})
			h.server.credentials = func(ref string) (string, error) {
				if ref == "missing" {
					return "", errors.New("the file is missing")
				}
				return providerKey, nil
			}
			resp := h.post(endsWithAssistant)
			if e := readError(t, resp.Body); resp.StatusCode != test.status || e.Code != test.code {
				t.Errorf("got %d %s", resp.StatusCode, e.Code)
			}
			eventually(t, "the reason", func() bool {
				return strings.Contains(h.logs.String(), `"detail":"the file is missing"`) == (test.status == 503) && strings.Contains(h.logs.String(), `"outcome":`)
			})
		})
	}
}

func TestAKeyCannotProbeForNames(t *testing.T) {
	h := start(t, options{speaks: "openai", snapshot: func(document string) string {
		var snapshot object
		if err := json.Unmarshal([]byte(document), &snapshot); err != nil {
			t.Fatal(err)
		}
		hidden := object{}
		for name, value := range snapshot["aliases"].([]any)[0].(object) {
			hidden[name] = value
		}
		hidden["name"] = "hidden"
		snapshot["aliases"] = append(snapshot["aliases"].([]any), hidden)
		raw, err := json.Marshal(snapshot)
		if err != nil {
			t.Fatal(err)
		}
		return string(raw)
	}})
	h.server.credentials = func(string) (string, error) {
		t.Error("a refused model caused a read of its credential")
		return providerKey, nil
	}
	resp := h.post(strings.Replace(chatBody(false, "hi", ""), "chat-default", "hidden", 1))
	if e := readError(t, resp.Body); e.Code != "model_not_allowed" {
		t.Errorf("error = %+v", e)
	}
}

func TestCostRoutingKnowsTheSizeOfTheInput(t *testing.T) {
	cheapInput := object{"id": "d_in", "price": object{"version": 1, "input_micro_usd_per_mtok": 1_000_000, "output_micro_usd_per_mtok": 9_000_000}}
	cheapOutput := object{"id": "d_out", "price": object{"version": 1, "input_micro_usd_per_mtok": 5_000_000, "output_micro_usd_per_mtok": 1_000_000}}
	h := start(t, options{snapshot: models("cost", cheapInput, cheapOutput)})
	for content, want := range map[string]string{"hi": "d_out", strings.Repeat("a long text ", 20_000): "d_in"} {
		readCompletion(t, h.post(chatBody(false, content, `"max_completion_tokens":1000,`)))
		if got := h.calledModel(); got != want {
			t.Errorf("%d bytes went to %s", len(content), got)
		}
	}
}

func TestManyRequestsAtOnceShareTheMeasurements(t *testing.T) {
	h := start(t, options{snapshot: models("latency", object{"id": "d_a"}, object{"id": "d_b"})})
	var clients sync.WaitGroup
	for i := range 40 {
		clients.Go(func() {
			if resp := h.post(chatBody(i%2 == 0, "hi", "")); resp.StatusCode != http.StatusOK {
				t.Errorf("status %d", resp.StatusCode)
			}
		})
	}
	clients.Wait()
	_ = h.post(chatBody(true, "hi", "")) // the others may all have been decided before the first measurement
	eventually(t, "a band in the trace", func() bool { return strings.Contains(h.logs.String(), `"latency_band":`) })
}

func TestCredentialErrorsStayPrivate(t *testing.T) {
	h := start(t, options{speaks: "openai", snapshot: models("priority", object{"id": "d_a"}, object{"id": "d_b"})})
	h.server.credentials = func(string) (string, error) { return "", errors.New("canary-reason") }
	resp := h.post(chatBody(false, "hi", ""))
	if e := readError(t, resp.Body); e.Code != "no_healthy_deployment" || strings.Contains(e.Message, "canary") {
		t.Errorf("error = %+v", e)
	}
	eventually(t, "the reason in the log", func() bool { return strings.Contains(h.logs.String(), `"detail":"canary-reason"`) })
}

func TestACredentialThatDisappearsStopsTheCall(t *testing.T) {
	h := start(t, options{speaks: "openai"})
	asked := 0
	h.server.credentials = func(string) (string, error) {
		if asked++; asked > 1 {
			return "", errors.New("gone")
		}
		return providerKey, nil
	}
	resp := h.post(chatBody(false, "hi", ""))
	if e := readError(t, resp.Body); e.Code != "no_healthy_deployment" || h.provider.Stats().Started != 0 {
		t.Errorf("error = %+v, calls = %d", e, h.provider.Stats().Started)
	}
}
