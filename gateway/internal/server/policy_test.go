package server

import (
	"encoding/json/v2"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/ductai202/tollgate-ai/gateway/internal/policy"
)

func (h *harness) ops(path string) *httptest.ResponseRecorder {
	h.t.Helper()
	recorder := httptest.NewRecorder()
	h.server.OpsHandler(func() string { return "last problem" }).ServeHTTP(recorder, httptest.NewRequestWithContext(h.t.Context(), http.MethodGet, path, nil))
	return recorder
}

// Covers INV-09.
func TestServesOnlyWithCurrentPolicy(t *testing.T) {
	h := start(t, options{})
	snapshot := h.policies.Current()
	for name, test := range map[string]struct {
		age    time.Duration
		status int
	}{
		"fresh":   {0, http.StatusOK},
		"stale":   {policy.ServeFor - time.Minute, http.StatusOK},
		"expired": {policy.ServeFor + time.Second, http.StatusServiceUnavailable},
	} {
		t.Run(name, func(t *testing.T) {
			h.policies.Confirm(snapshot, time.Now().Add(-test.age))
			resp := h.post(chatBody(false, "hi", ""))
			if resp.StatusCode != test.status {
				t.Fatalf("status = %d, want %d", resp.StatusCode, test.status)
			}
			if ready := h.ops("/readyz").Code; ready != test.status {
				t.Errorf("readyz = %d", ready)
			}
			if test.status != http.StatusOK {
				if e := readError(t, resp.Body); e.Code != "policy_expired" {
					t.Errorf("error = %+v", e)
				}
				if resp.Header.Get("X-Tollgate-Policy-Version") != "" {
					t.Error("a version is reported, but none was used")
				}
			}
		})
	}
}

// Covers INV-13: a new snapshot does not change a request that has started.
func TestOneRequestUsesOneSnapshot(t *testing.T) {
	var h *harness
	h = start(t, options{provider: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		next := *h.policies.Current()
		next.Version = 2
		h.policies.Confirm(&next, time.Now())
		h.provider.ServeHTTP(w, r)
	})})
	resp := h.post(chatBody(false, "hi", ""))
	if resp.StatusCode != http.StatusOK || resp.Header.Get("X-Tollgate-Policy-Version") != "1" {
		t.Errorf("status = %d, version = %q", resp.StatusCode, resp.Header.Get("X-Tollgate-Policy-Version"))
	}
	eventually(t, "the log line", func() bool { return strings.Contains(h.logs.String(), `"policy_version"`) })
	if logs := h.logs.String(); !strings.Contains(logs, `"policy_version":1,`) {
		t.Errorf("logs = %s", logs)
	}
}

func TestOneBrokenModelIsSwitchedOffAlone(t *testing.T) {
	const reason = "canary-reason"
	for name, breakIt := range map[string]func(*harness){
		"host not allowed": func(h *harness) { h.policies.Current().Deployments[0].Blocked = reason },
		"credential missing": func(h *harness) {
			h.server.credentials = func(string) (string, error) { return "", errors.New(reason) }
		},
	} {
		t.Run(name, func(t *testing.T) {
			called := false
			h := start(t, options{speaks: "openai", provider: http.HandlerFunc(func(http.ResponseWriter, *http.Request) { called = true })})
			breakIt(h)
			resp := h.post(chatBody(false, "hi", ""))
			e := readError(t, resp.Body)
			if resp.StatusCode != http.StatusServiceUnavailable || e.Code != "no_healthy_deployment" || resp.Header.Get("X-Should-Retry") != "false" {
				t.Errorf("got %d %+v", resp.StatusCode, e)
			}
			if called {
				t.Error("the provider was called")
			}
			if strings.Contains(e.Message, reason) {
				t.Error("the client sees how the gateway is set up")
			}
			eventually(t, "a log line with the reason", func() bool { return strings.Contains(h.logs.String(), reason) })
			if ready := h.ops("/readyz").Code; ready != http.StatusOK {
				t.Errorf("readyz = %d, but the other models still work", ready)
			}
			var status policyStatus
			if err := json.Unmarshal(h.ops("/policy").Body.Bytes(), &status); err != nil {
				t.Fatal(err)
			}
			if status.Freshness != policy.Fresh || status.Version != 1 || status.Problem != "last problem" || len(status.Unusable) != 1 || status.Unusable[0].Reason != reason {
				t.Errorf("status = %+v", status)
			}
		})
	}
}
