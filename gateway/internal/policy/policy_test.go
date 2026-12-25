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
		"unknown field":          {`"schema_version": 1,`, `"schema_version": 1, "extra": true,`, "extra"},
		"newer schema":           {`"schema_version": 1`, `"schema_version": 2`, "schema_version"},
		"missing version":        {`"version": 1,`, ``, "version"},
		"allowlisted user info":  {`http://127.0.0.1:9090`, `http://127.0.0.1:9090@evil.test`, "base_url"},
		"path in base URL":       {`127.0.0.1:9090`, `127.0.0.1:9090/admin`, "base_url"},
		"unsupported scheme":     {`http://127`, `file://127`, "base_url"},
		"malformed hash":         {`"secret_sha256": "`, `"secret_sha256": "zz`, "secret_sha256"},
		"unknown tenant":         {`"tenant_id": "t_dev"`, `"tenant_id": "t_other"`, "t_other"},
		"unknown alias on key":   {`"aliases": ["chat-default"]`, `"aliases": ["other"]`, "other"},
		"unknown deployment":     {`{ "id": "d_fake", "priority": 1 }`, `{ "id": "d_other", "priority": 1 }`, "d_other"},
		"unknown capability":     {`"tools",`, `"telepathy",`, "telepathy"},
		"no output limit":        {`"default_max_output_tokens": 1024`, `"default_max_output_tokens": 0`, "default_max_output_tokens"},
		"limits without Redis":   {`"limits": []`, `"limits": [{"scope":"project","id":"p_dev","rpm":1}]`, "Redis"},
		"strategy not built yet": {`"static"`, `"latency"`, "strategy"},
		"fallback not built yet": {
			`[{ "id": "d_fake", "priority": 1 }]`,
			`[{ "id": "d_fake", "priority": 1 }, { "id": "d_fake", "priority": 2 }]`, "exactly one",
		},
		"negative price":         {`"output_micro_usd_per_mtok": 0`, `"output_micro_usd_per_mtok": -1`, "price"},
		"provider not built yet": {`"provider": "fake"`, `"provider": "acme"`, "provider"},
		"plain HTTP for openai":  {`"provider": "fake"`, `"provider": "openai"`, "https"},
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

func TestLimits(t *testing.T) {
	parse := func(limits string) (*Snapshot, error) {
		options := devOptions
		options.EnforceLimits = true
		return Parse([]byte(replace(t, example(t), `"limits": []`, `"limits": [`+limits+`]`)), options)
	}
	for limit, want := range map[string]string{
		`{"scope":"key","id":"k_dev","rpm":0,"burst":0,"tpm":1000000000,"concurrency":0}`: "",
		`{"scope":"project","id":"p_dev","rpm":0,"burst":5}`:                              "", // paused
		`{"scope":"project","id":"p_other","rpm":60,"burst":1}`:                           "", // a project without keys
		`{"scope":"tenant","id":"t_dev"}`:                                                 "",
		`{"scope":"tenant","id":"t_other","rpm":1}`:                                       "unknown",
		`{"scope":"key","id":"k_other","rpm":1}`:                                          "unknown",
		`{"scope":"project","id":"","rpm":1}`:                                             "unknown",
		`{"scope":"region","id":"t_dev","rpm":1}`:                                         "unknown",
		`{"scope":"tenant","id":"t_dev","rpm":-1}`:                                        "range",
		`{"scope":"tenant","id":"t_dev","tpm":1000000001}`:                                "range",
		`{"scope":"tenant","id":"t_dev","burst":5}`:                                       "burst",
		`{"scope":"tenant","id":"t_dev","rpm":5,"burst":0}`:                               "burst",
		`{"scope":"tenant","id":"t_dev","monthly_budget_micro_usd":-1}`:                   "budget",
		`{"scope":"tenant","id":"t_dev","monthly_budget_micro_usd":1000000000000001}`:     "budget",
		`{"scope":"tenant","id":"t_dev","monthly_budget_micro_usd":1000000000000000}`:     "",
		`{"scope":"tenant","id":"t_dev"},{"scope":"tenant","id":"t_dev"}`:                 "tenant:t_dev",
	} {
		_, err := parse(limit)
		if (want == "") != (err == nil) || (err != nil && !strings.Contains(err.Error(), want)) {
			t.Errorf("%s: error = %v, want one about %q", limit, err, want)
		}
	}

	s, err := parse(`{"scope":"key","id":"k_dev","rpm":7},{"scope":"project","id":"p_other","rpm":1}`)
	if err != nil {
		t.Fatal(err)
	}
	scopes := s.LimitsFor(&s.Keys[0])
	if len(scopes) != 3 || scopes[0].name() != "tenant:t_dev" || scopes[1].name() != "project:p_dev" || scopes[2].name() != "key:k_dev" {
		t.Fatalf("scopes = %+v", scopes)
	}
	if scopes[0].RPM != nil || scopes[1].RPM != nil || scopes[2].RPM == nil || *scopes[2].RPM != 7 {
		t.Errorf("limits = %+v", scopes)
	}
}

func TestCostIsRoundedUpOnce(t *testing.T) {
	price := Price{InputMicroUSDPerMTok: 150_000, OutputMicroUSDPerMTok: 600_000}
	for _, test := range []struct{ input, output, want int64 }{
		{0, 0, 0}, {1, 0, 1}, {1, 1, 1}, {1_000_000, 1_000_000, 750_000}, {1_000_001, 0, 150_001}, {10, 10, 8}, {-5, 10, 6},
	} {
		if got := price.Cost(test.input, test.output); got != test.want {
			t.Errorf("Cost(%d, %d) = %d, want %d", test.input, test.output, got, test.want)
		}
	}
	if got := (Price{InputMicroUSDPerMTok: 10_000_000_000}).Cost(1<<62, 1<<62); got != MostMicroUSD {
		t.Errorf("a huge cost = %d", got)
	}
	if got := (Price{}).Cost(1<<62, 1<<62); got != 0 {
		t.Errorf("a free model costs %d", got)
	}
}

func TestParseChecksRealProviders(t *testing.T) {
	document := func(provider, reference, capabilities string) string {
		s := replace(t, example(t), `"provider": "fake"`, `"provider": "`+provider+`"`)
		s = replace(t, s, `"http://`, `"https://`)
		s = replace(t, s, `"credential_ref": "none"`, `"credential_ref": "`+reference+`"`)
		return replace(t, s, `"tools", "tool_choice_forced", "parallel_tool_calls", "temperature", "top_p", "json_object", "json_schema"`, capabilities)
	}
	tests := map[string]struct{ provider, reference, capabilities, want string }{
		"openai":                   {"openai", "openai-eu", `"tools", "temperature", "json_object"`, ""},
		"anthropic":                {"anthropic", "anthropic.eu_1", `"tools", "json_schema"`, ""},
		"anthropic temperature":    {"anthropic", "a", `"temperature"`, "temperature"},
		"anthropic top_p":          {"anthropic", "a", `"top_p"`, "top_p"},
		"anthropic seed":           {"anthropic", "a", `"seed"`, "seed"},
		"anthropic json_object":    {"anthropic", "a", `"json_object"`, "json_object"},
		"no reference":             {"openai", "", ``, "credential_ref"},
		"reference leaves the dir": {"openai", "../secret", ``, "credential_ref"},
		"reference is a path":      {"openai", "a/b", ``, "credential_ref"},
		"reference is a drive":     {"openai", "c:x", ``, "credential_ref"},
		"reference is hidden":      {"openai", ".ssh", ``, "credential_ref"},
	}
	for name, test := range tests {
		t.Run(name, func(t *testing.T) {
			_, err := Parse([]byte(document(test.provider, test.reference, test.capabilities)), devOptions)
			if test.want == "" && err != nil {
				t.Errorf("rejected: %v", err)
			}
			if test.want != "" && (err == nil || !strings.Contains(err.Error(), test.want)) {
				t.Errorf("error = %v, want one about %q", err, test.want)
			}
		})
	}
}

// One model that this gateway may not call must not hold back the rest of the policy.
func TestParseBlocksOnlyTheDeploymentThatThisGatewayMayNotCall(t *testing.T) {
	tests := map[string]struct {
		options Options
		want    string
	}{
		"plain http not allowed": {Options{AllowedHosts: devOptions.AllowedHosts}, "https"},
		"no hosts":               {Options{AllowInsecureFake: true}, "allowlist"},
		"other host":             {Options{AllowedHosts: []string{"169.254.169.254"}, AllowInsecureFake: true}, "allowlist"},
		"allowed":                {devOptions, ""},
	}
	for name, test := range tests {
		t.Run(name, func(t *testing.T) {
			s, err := Parse([]byte(example(t)), test.options)
			if err != nil {
				t.Fatal(err)
			}
			blocked := s.Deployments[0].Blocked
			if (blocked == "") != (test.want == "") || !strings.Contains(blocked, test.want) {
				t.Errorf("blocked = %q, want one about %q", blocked, test.want)
			}
		})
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
