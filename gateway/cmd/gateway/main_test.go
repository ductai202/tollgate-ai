package main

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json/v2"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/ductai202/tollgate-ai/gateway/internal/policy"
	"github.com/ductai202/tollgate-ai/gateway/internal/server"
)

func environment(overrides map[string]string) func(string) string {
	values := map[string]string{
		"TOLLGATE_SNAPSHOT_FILE":       "../../../contracts/snapshot/examples/development.json",
		"TOLLGATE_PROVIDER_HOSTS":      "127.0.0.1:9090",
		"TOLLGATE_ALLOW_INSECURE_FAKE": "true",
		"TOLLGATE_LISTEN":              "127.0.0.1:0",
		"TOLLGATE_OPS_LISTEN":          "127.0.0.1:0",
	}
	for name, value := range overrides {
		values[name] = value
	}
	return func(name string) string { return values[name] }
}

// Acceptance test 10 in docs/ROADMAP.md, and threat T-05.
func TestRefusesToStartWithUnsafeConfiguration(t *testing.T) {
	tests := map[string]struct {
		overrides map[string]string
		want      string
	}{
		"unlisted provider host": {map[string]string{"TOLLGATE_PROVIDER_HOSTS": "api.example.com"}, "allowlist"},
		"no provider hosts":      {map[string]string{"TOLLGATE_PROVIDER_HOSTS": ""}, "allowlist"},
		"http by default":        {map[string]string{"TOLLGATE_ALLOW_INSECURE_FAKE": ""}, "https"},
		"unclear flag":           {map[string]string{"TOLLGATE_ALLOW_INSECURE_FAKE": "maybe"}, "TOLLGATE_ALLOW_INSECURE_FAKE"},
		"no source of policy":    {map[string]string{"TOLLGATE_SNAPSHOT_FILE": ""}, "TOLLGATE_SNAPSHOT_FILE"},
		"two sources of policy":  {map[string]string{"TOLLGATE_CONTROL_PLANE_URL": "https://control.example.com"}, "TOLLGATE_SNAPSHOT_FILE"},
		"no service token":       {map[string]string{"TOLLGATE_REDIS_URL": "rediss://redis.example.com", "TOLLGATE_SNAPSHOT_FILE": "", "TOLLGATE_CONTROL_PLANE_URL": "https://control.example.com"}, "TOKEN_FILE"},
		"no Redis":               {map[string]string{"TOLLGATE_SNAPSHOT_FILE": "", "TOLLGATE_CONTROL_PLANE_URL": "https://control.example.com"}, "TOLLGATE_REDIS_URL"},
		"unencrypted Redis":      {map[string]string{"TOLLGATE_REDIS_URL": "redis://redis.example.com"}, "rediss"},
		"no Redis password":      {map[string]string{"TOLLGATE_REDIS_URL": "rediss://redis.example.com", "TOLLGATE_REDIS_PASSWORD_FILE": "nowhere"}, "TOLLGATE_REDIS_PASSWORD_FILE"},
		"missing snapshot":       {map[string]string{"TOLLGATE_SNAPSHOT_FILE": "nowhere.json"}, "nowhere.json"},
	}
	for name, test := range tests {
		t.Run(name, func(t *testing.T) {
			ctx, cancel := context.WithTimeout(t.Context(), 2*time.Second)
			defer cancel()
			err := run(ctx, environment(test.overrides), io.Discard)
			if err == nil || !strings.Contains(err.Error(), test.want) {
				t.Errorf("run = %v, want an error about %q", err, test.want)
			}
		})
	}
}

func TestOnlyAControlPlaneMakesTheGatewayWaitForIt(t *testing.T) {
	alone, err := counterOptions(environment(nil))
	if err != nil || alone.Rebuilt || !alone.NoLedger {
		t.Errorf("with a file: %+v, %v", alone, err)
	}
	managed, err := counterOptions(environment(map[string]string{"TOLLGATE_SNAPSHOT_FILE": "", "TOLLGATE_CONTROL_PLANE_URL": "https://control.example.com"}))
	if err != nil || !managed.Rebuilt || managed.NoLedger {
		t.Errorf("with a control plane: %+v, %v", managed, err)
	}
	if longest := server.DefaultConfig().RequestTimeout; managed.Lease <= longest {
		t.Errorf("a lease of %v ends before a request of %v", managed.Lease, longest)
	}
}

func TestReadSecret(t *testing.T) {
	tests := map[string]struct {
		content string
		ok      bool
	}{
		"one line":         {"canary-secret", true},
		"trailing newline": {"canary-secret\r\n", true},
		"empty":            {" \n", false},
		"two lines":        {"canary-secret\ncanary-secret", false},
		"not printable":    {"canary-secret\x00", false},
	}
	for name, test := range tests {
		t.Run(name, func(t *testing.T) {
			dir := t.TempDir()
			if err := os.WriteFile(filepath.Join(dir, "openai-eu"), []byte(test.content), 0o600); err != nil {
				t.Fatal(err)
			}
			secret, err := credentialsIn(dir)("openai-eu")
			if (err == nil) != test.ok || (test.ok && secret != "canary-secret") {
				t.Fatalf("ok = %v, error = %v", secret == "canary-secret", err)
			}
			if err != nil && strings.Contains(err.Error(), "canary") {
				t.Errorf("the error quotes the secret: %v", err)
			}
		})
	}
	if _, err := credentialsIn(t.TempDir())("missing"); err == nil {
		t.Error("a missing file was accepted")
	}
	if _, err := credentialsIn("")("openai-eu"); err == nil || !strings.Contains(err.Error(), "TOLLGATE_CREDENTIALS_DIR") {
		t.Errorf("without a directory: %v", err)
	}
}

// A file cannot be corrected while the gateway runs, so a missing secret stops it.
func TestFileModeNeedsEveryCredential(t *testing.T) {
	raw, err := os.ReadFile("../../../contracts/snapshot/examples/development.json")
	if err != nil {
		t.Fatal(err)
	}
	document := strings.NewReplacer(`"provider": "fake"`, `"provider": "openai"`, `"http://`, `"https://`, `"credential_ref": "none"`, `"credential_ref": "openai-eu"`).Replace(string(raw))
	dir := t.TempDir()
	path := filepath.Join(dir, "snapshot.json")
	if err := os.WriteFile(path, []byte(document), 0o600); err != nil {
		t.Fatal(err)
	}
	options := policy.Options{AllowedHosts: []string{"127.0.0.1:9090"}}
	if _, err := loadSnapshot(path, options, credentialsIn(dir)); err == nil || !strings.Contains(err.Error(), "openai-eu") {
		t.Errorf("without the credential: %v", err)
	}
	if err := os.WriteFile(filepath.Join(dir, "openai-eu"), []byte("canary-secret"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := loadSnapshot(path, options, credentialsIn(dir)); err != nil {
		t.Errorf("with the credential: %v", err)
	}
}

// The gateway starts without policy, is not ready, and serves as soon as it gets one.
func TestStartsBeforeTheControlPlane(t *testing.T) {
	document, err := os.ReadFile("../../../contracts/snapshot/examples/development.json")
	if err != nil {
		t.Fatal(err)
	}
	var up atomic.Bool
	control := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if !up.Load() || r.URL.Path != "/internal/v1/snapshot" || r.Header.Get("Authorization") != "Bearer canary-service-token" {
			w.WriteHeader(http.StatusServiceUnavailable)
			return
		}
		_, _ = w.Write(document)
	}))
	t.Cleanup(control.Close)
	tokenFile := filepath.Join(t.TempDir(), "token")
	if err := os.WriteFile(tokenFile, []byte("canary-service-token\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	ops := serve(t, map[string]string{
		"TOLLGATE_REDIS_URL": "redis://127.0.0.1:1", "TOLLGATE_ALLOW_INSECURE_REDIS": "true", // not needed until a request comes
		"TOLLGATE_SNAPSHOT_FILE": "", "TOLLGATE_CONTROL_PLANE_URL": control.URL,
		"TOLLGATE_CONTROL_PLANE_TOKEN_FILE": tokenFile, "TOLLGATE_ALLOW_INSECURE_CONTROL_PLANE": "true",
	})
	if status := get(t, ops+"/livez"); status != http.StatusOK {
		t.Errorf("livez = %d", status)
	}
	if status := get(t, ops+"/readyz"); status != http.StatusServiceUnavailable {
		t.Errorf("readyz without policy = %d", status)
	}
	up.Store(true)
	for deadline := time.Now().Add(15 * time.Second); get(t, ops+"/readyz") != http.StatusOK; time.Sleep(100 * time.Millisecond) {
		if time.Now().After(deadline) {
			t.Fatal("the gateway did not become ready")
		}
	}
}

func get(t *testing.T, url string) int {
	t.Helper()
	resp, err := http.Get(url)
	if err != nil {
		t.Fatal(err)
	}
	_ = resp.Body.Close()
	return resp.StatusCode
}

// serve runs the gateway until the test ends, and returns the address of its internal port.
func serve(t *testing.T, overrides map[string]string) string {
	t.Helper()
	ctx, stop := context.WithCancel(t.Context())
	logs, output := io.Pipe()
	finished := make(chan error, 1)
	go func() { finished <- run(ctx, environment(overrides), output); _ = output.Close() }()
	t.Cleanup(func() {
		http.DefaultClient.CloseIdleConnections()
		stop()
		if err := <-finished; err != nil {
			t.Errorf("run = %v", err)
		}
	})
	scanner := bufio.NewScanner(logs)
	address := make(chan string, 1)
	go func() {
		for scanner.Scan() {
			var line struct{ Msg, Ops string }
			if json.Unmarshal(scanner.Bytes(), &line, json.MatchCaseInsensitiveNames(true)) == nil && line.Msg == "started" {
				address <- "http://" + line.Ops
			}
		}
	}()
	select {
	case ops := <-address:
		return ops
	case <-time.After(10 * time.Second):
		t.Fatal("no startup log line")
		return ""
	}
}

// A profile can hold prompts and keys, so it has its own address, and needs a decision.
func TestProfilesOnlyOnTheirOwnAddress(t *testing.T) {
	var listen net.ListenConfig
	free, err := listen.Listen(t.Context(), "tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	address := free.Addr().String()
	_ = free.Close()
	ops := serve(t, map[string]string{"TOLLGATE_PPROF_LISTEN": address})
	for url, want := range map[string]int{
		"http://" + address + "/debug/pprof/heap?debug=1": http.StatusOK,
		"http://" + address + "/readyz":                   http.StatusNotFound,
		ops + "/debug/pprof/heap":                         http.StatusNotFound,
	} {
		if status := get(t, url); status != want {
			t.Errorf("GET %s = %d, want %d", url, status, want)
		}
	}
}

func TestNoProfilesWithoutAnAddress(t *testing.T) {
	var log bytes.Buffer
	stop, err := serveProfiles(t.Context(), "", slog.New(slog.NewTextHandler(&log, nil)))
	if err != nil {
		t.Fatal(err)
	}
	stop()
	if log.Len() > 0 {
		t.Errorf("profiles are served without an address: %s", log.String())
	}
}

func TestServesUntilStopped(t *testing.T) {
	ctx, stop := context.WithCancel(t.Context())
	logs, output := io.Pipe()
	finished := make(chan error, 1)
	go func() { finished <- run(ctx, environment(nil), output); _ = output.Close() }()

	var line struct{ Listen, Ops string }
	scanner := bufio.NewScanner(logs)
	if !scanner.Scan() {
		t.Fatal("no startup log line")
	}
	if err := json.Unmarshal(scanner.Bytes(), &line, json.MatchCaseInsensitiveNames(true)); err != nil {
		t.Fatal(err)
	}
	go func() {
		for scanner.Scan() { //nolint:revive // keep the pipe moving
		}
	}()
	for url, want := range map[string]int{
		"http://" + line.Ops + "/readyz":       http.StatusOK,
		"http://" + line.Listen + "/v1/models": http.StatusUnauthorized,
		"http://" + line.Listen + "/readyz":    http.StatusNotFound,
	} {
		resp, err := http.Get(url)
		if err != nil {
			t.Fatal(err)
		}
		_ = resp.Body.Close()
		if resp.StatusCode != want {
			t.Errorf("GET %s = %d, want %d", url, resp.StatusCode, want)
		}
	}
	http.DefaultClient.CloseIdleConnections()
	stop()
	select {
	case err := <-finished:
		if err != nil {
			t.Errorf("run = %v after a normal stop", err)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("run did not return")
	}
}
