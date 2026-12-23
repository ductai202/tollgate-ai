package policy

import (
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/santhosh-tekuri/jsonschema/v6"
)

const (
	contractDir = "../../../contracts/snapshot/"
	devSecret   = "dededededededededededededededededededededededededededededededede"
)

var devOptions = Options{AllowedHosts: []string{"127.0.0.1:9090"}, AllowInsecureFake: true}

func example(t *testing.T) string {
	t.Helper()
	raw, err := os.ReadFile(contractDir + "examples/development.json")
	if err != nil {
		t.Fatal(err)
	}
	return string(raw)
}

func replace(t *testing.T, s, before, after string) string {
	t.Helper()
	if !strings.Contains(s, before) {
		t.Fatalf("example does not contain %q", before)
	}
	return strings.Replace(s, before, after, 1)
}

func TestExampleSatisfiesPublishedSchema(t *testing.T) {
	schema, err := jsonschema.NewCompiler().Compile(contractDir + "snapshot.schema.json")
	if err != nil {
		t.Fatal(err)
	}
	document, err := jsonschema.UnmarshalJSON(strings.NewReader(example(t)))
	if err != nil {
		t.Fatal(err)
	}
	if err := schema.Validate(document); err != nil {
		t.Error(err)
	}
}

func TestParseAcceptsExample(t *testing.T) {
	snapshot, err := Parse([]byte(example(t)), devOptions)
	if err != nil {
		t.Fatal(err)
	}
	if snapshot.Version != 1 {
		t.Errorf("Version = %d, want 1", snapshot.Version)
	}
}

func TestParseRejectsUnsafeSnapshots(t *testing.T) {
	tests := map[string]struct{ old, new, want string }{
		"unknown field":           {`"schema_version": 1,`, `"schema_version": 1, "extra": true,`, "extra"},
		"newer schema":            {`"schema_version": 1`, `"schema_version": 2`, "schema_version"},
		"missing version":         {`"version": 1,`, ``, "version"},
		"host not allowlisted":    {`127.0.0.1:9090`, `169.254.169.254`, "allowlist"},
		"allowlisted user info":   {`http://127.0.0.1:9090`, `http://127.0.0.1:9090@evil.test`, "base_url"},
		"path in base URL":        {`127.0.0.1:9090`, `127.0.0.1:9090/admin`, "base_url"},
		"unsupported scheme":      {`http://127`, `file://127`, "base_url"},
		"malformed hash":          {`"secret_sha256": "`, `"secret_sha256": "zz`, "secret_sha256"},
		"unknown tenant":          {`"tenant_id": "t_dev"`, `"tenant_id": "t_other"`, "t_other"},
		"unknown alias on key":    {`"aliases": ["chat-default"]`, `"aliases": ["other"]`, "other"},
		"unknown deployment":      {`{ "id": "d_fake", "priority": 1 }`, `{ "id": "d_other", "priority": 1 }`, "d_other"},
		"unknown capability":      {`"tools",`, `"telepathy",`, "telepathy"},
		"no output limit":         {`"default_max_output_tokens": 1024`, `"default_max_output_tokens": 0`, "default_max_output_tokens"},
		"limits not enforced yet": {`"limits": []`, `"limits": [{"scope":"project","id":"p_dev","rpm":1}]`, "limits"},
		"strategy not built yet":  {`"static"`, `"latency"`, "strategy"},
		"fallback not built yet": {
			`[{ "id": "d_fake", "priority": 1 }]`,
			`[{ "id": "d_fake", "priority": 1 }, { "id": "d_fake", "priority": 2 }]`, "exactly one",
		},
		"provider not built yet": {`"provider": "fake"`, `"provider": "openai"`, "provider"},
	}
	for name, test := range tests {
		t.Run(name, func(t *testing.T) {
			_, err := Parse([]byte(replace(t, example(t), test.old, test.new)), devOptions)
			if err == nil {
				t.Fatal("snapshot was accepted")
			}
			if !strings.Contains(err.Error(), test.want) {
				t.Errorf("error %q does not mention %q", err, test.want)
			}
		})
	}
}

func TestParseRejectsPlainHTTPUnlessAllowed(t *testing.T) {
	_, err := Parse([]byte(example(t)), Options{AllowedHosts: devOptions.AllowedHosts})
	if err == nil || !strings.Contains(err.Error(), "https") {
		t.Errorf("error = %v, want an https error", err)
	}
}

// Covers INV-03.
func TestAuthenticate(t *testing.T) {
	now := time.Date(2026, 12, 24, 12, 0, 0, 0, time.UTC)
	withExpiry := func(at string) string {
		return replace(t, example(t), `"expires_at": null`, `"expires_at": "`+at+`"`)
	}
	tests := map[string]struct {
		snapshot, token string
		want            bool
	}{
		"valid":            {example(t), "tgw_k_dev_" + devSecret, true},
		"not yet expired":  {withExpiry("2026-12-24T12:00:01Z"), "tgw_k_dev_" + devSecret, true},
		"expires now":      {withExpiry("2026-12-24T12:00:00Z"), "tgw_k_dev_" + devSecret, false},
		"expired":          {withExpiry("2026-12-24T11:00:00Z"), "tgw_k_dev_" + devSecret, false},
		"empty":            {example(t), "", false},
		"unknown ID":       {example(t), "tgw_k_other_" + devSecret, false},
		"wrong secret":     {example(t), "tgw_k_dev_" + strings.Repeat("ab", 32), false},
		"truncated secret": {example(t), "tgw_k_dev_" + devSecret[:62], false},
		"no prefix":        {example(t), "k_dev_" + devSecret, false},
		"ID only":          {example(t), "tgw_k_dev", false},
		"hash as secret":   {example(t), "tgw_k_dev_" + hash(devSecret), false},
	}
	for name, test := range tests {
		t.Run(name, func(t *testing.T) {
			snapshot, err := Parse([]byte(test.snapshot), devOptions)
			if err != nil {
				t.Fatal(err)
			}
			key, ok := snapshot.Authenticate(test.token, now)
			if ok != test.want {
				t.Fatalf("Authenticate = %v, want %v", ok, test.want)
			}
			if ok && key.ProjectID != "p_dev" {
				t.Errorf("ProjectID = %q, want p_dev", key.ProjectID)
			}
		})
	}
}

func hash(s string) string {
	sum := sha256.Sum256([]byte(s))
	return hex.EncodeToString(sum[:])
}

func TestResolve(t *testing.T) {
	tests := map[string]struct {
		old, new, model string
		want            error
	}{
		"allowed":              {`"id"`, `"id"`, "chat-default", nil},
		"unknown alias":        {`"id"`, `"id"`, "gpt-x", ErrModelNotAllowed},
		"alias not on key":     {`"aliases": ["chat-default"]`, `"aliases": []`, "chat-default", ErrModelNotAllowed},
		"region not allowed":   {`"allowed_regions": ["local"]`, `"allowed_regions": ["eu"]`, "chat-default", ErrRegionNotAllowed},
		"retention disallowed": {`"allowed_retention": ["zero"]`, `"allowed_retention": ["30d"]`, "chat-default", ErrRegionNotAllowed},
	}
	for name, test := range tests {
		t.Run(name, func(t *testing.T) {
			snapshot, err := Parse([]byte(replace(t, example(t), test.old, test.new)), devOptions)
			if err != nil {
				t.Fatal(err)
			}
			key, ok := snapshot.Authenticate("tgw_k_dev_"+devSecret, time.Now())
			if !ok {
				t.Fatal("key was not accepted")
			}
			route, err := snapshot.Resolve(key, test.model)
			if !errors.Is(err, test.want) {
				t.Fatalf("error = %v, want %v", err, test.want)
			}
			if err == nil && route.Deployment.ID != "d_fake" {
				t.Errorf("Deployment = %q, want d_fake", route.Deployment.ID)
			}
		})
	}
}
