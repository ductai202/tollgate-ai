package main

import (
	"bufio"
	"context"
	"encoding/json/v2"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/ductai202/tollgate-ai/gateway/internal/policy"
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
		"no snapshot":            {map[string]string{"TOLLGATE_SNAPSHOT_FILE": ""}, "TOLLGATE_SNAPSHOT_FILE"},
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

func TestLoadCredentials(t *testing.T) {
	raw, err := os.ReadFile("../../../contracts/snapshot/examples/development.json")
	if err != nil {
		t.Fatal(err)
	}
	document := strings.NewReplacer(`"provider": "fake"`, `"provider": "openai"`, `"http://`, `"https://`, `"credential_ref": "none"`, `"credential_ref": "openai-eu"`).Replace(string(raw))
	snapshot, err := policy.Parse([]byte(document), policy.Options{AllowedHosts: []string{"127.0.0.1:9090"}})
	if err != nil {
		t.Fatal(err)
	}
	tests := map[string]struct {
		file, content string
		ok            bool
	}{
		"present":          {"openai-eu", "canary-secret", true},
		"trailing newline": {"openai-eu", "canary-secret\r\n", true},
		"missing":          {"other", "canary-secret", false},
		"empty":            {"openai-eu", " \n", false},
		"two lines":        {"openai-eu", "canary-secret\ncanary-secret", false},
		"not printable":    {"openai-eu", "canary-secret\x00", false},
	}
	for name, test := range tests {
		t.Run(name, func(t *testing.T) {
			dir := t.TempDir()
			if err := os.WriteFile(filepath.Join(dir, test.file), []byte(test.content), 0o600); err != nil {
				t.Fatal(err)
			}
			credentials, err := loadCredentials(dir, snapshot)
			if (err == nil) != test.ok {
				t.Fatalf("error = %v, want success %v", err, test.ok)
			}
			if test.ok && credentials["openai-eu"] != "canary-secret" {
				t.Error("the credential was not read exactly")
			}
			if err != nil && strings.Contains(err.Error(), "canary") {
				t.Errorf("the error quotes the secret: %v", err)
			}
		})
	}
	if _, err := loadCredentials("", snapshot); err == nil || !strings.Contains(err.Error(), "TOLLGATE_CREDENTIALS_DIR") {
		t.Errorf("without a directory: %v", err)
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
