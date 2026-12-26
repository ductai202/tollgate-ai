package policy

import (
	"encoding/json"
	"os"
	"reflect"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/santhosh-tekuri/jsonschema/v6"
)

// readContract decodes one shared file into the given value.
func readContract(t *testing.T, name string, into any) {
	t.Helper()
	raw, err := os.ReadFile(contractDir + name)
	if err != nil {
		t.Fatal(err)
	}
	if err := json.Unmarshal(raw, into); err != nil {
		t.Fatal(err)
	}
}

// The control plane writes compiled.json in its own test, so this shows that
// the gateway accepts what the control plane really produces.
func TestAcceptsWhatTheControlPlaneCompiles(t *testing.T) {
	raw, err := os.ReadFile(contractDir + "examples/compiled.json")
	if err != nil {
		t.Fatal(err)
	}
	schema, err := jsonschema.NewCompiler().Compile(contractDir + "snapshot.schema.json")
	if err != nil {
		t.Fatal(err)
	}
	document, err := jsonschema.UnmarshalJSON(strings.NewReader(string(raw)))
	if err != nil {
		t.Fatal(err)
	}
	if err := schema.Validate(document); err != nil {
		t.Error(err)
	}
	snapshot, err := Parse(raw, Options{
		EnforceLimits:     true,
		AllowInsecureFake: true,
		AllowedHosts:      []string{"api.openai.com", "api.anthropic.com", "127.0.0.1:9090"},
	})
	if err != nil {
		t.Fatal(err)
	}
	var example struct{ Token string }
	readContract(t, "../api-key/example.json", &example)
	key, ok := snapshot.Authenticate(example.Token, time.Date(2027, 1, 1, 0, 0, 0, 0, time.UTC))
	if !ok {
		t.Fatal("the example key was refused")
	}
	if want := []string{"chat-default", "chat-large", "chat-fallback"}; !slices.Equal(key.Aliases, want) {
		t.Errorf("aliases = %v, want %v", key.Aliases, want)
	}
	if _, err := snapshot.Decide(key, "chat-large", nil, Features{}); err != nil {
		t.Error(err)
	}
	if decision, err := snapshot.Decide(key, "chat-fallback", nil, Features{}); err != nil || len(strings.Fields(ids(decision))) != 2 {
		t.Errorf("chat-fallback goes to %q, %v", ids(decision), err)
	}
	if len(snapshot.Keys) != 1 {
		t.Errorf("%d keys, but only one may work", len(snapshot.Keys))
	}
}

func TestRefusesTheSharedInvalidRouting(t *testing.T) {
	type object = map[string]any
	var file struct {
		Base  object
		Cases []struct {
			Name, Path string
			Value      any
		}
	}
	readContract(t, "invalid-routing.json", &file)
	parse := func(routing object) error {
		copied, _ := json.Marshal(routing)
		document := object{}
		_ = json.Unmarshal(copied, &document)
		for _, d := range document["deployments"].([]any) {
			d.(object)["price"].(object)["version"] = 1 // the control plane adds it
		}
		document["schema_version"], document["version"], document["issued_at"] = 1, 1, "2026-12-25T00:00:00Z"
		document["keys"], document["limits"], document["tenants"] = []any{}, []any{}, []any{}
		raw, _ := json.Marshal(document)
		_, err := Parse(raw, Options{AllowedHosts: []string{"api.example.com"}})
		return err
	}
	if err := parse(file.Base); err != nil {
		t.Fatalf("the base must be valid: %v", err)
	}
	for _, test := range file.Cases {
		t.Run(test.Name, func(t *testing.T) {
			copied, _ := json.Marshal(file.Base)
			document := object{}
			_ = json.Unmarshal(copied, &document)
			replaceAt(document, strings.Split(test.Path, "/"), test.Value)
			if parse(document) == nil {
				t.Error("accepted")
			}
		})
	}
}

// replaceAt sets the value at a path such as deployments/0/id.
func replaceAt(node any, path []string, value any) {
	for ; len(path) > 1; path = path[1:] {
		node = child(node, path[0])
	}
	switch parent := node.(type) {
	case map[string]any:
		parent[path[0]] = value
	case []any:
		i, _ := strconv.Atoi(path[0])
		parent[i] = value
	}
}

func child(node any, name string) any {
	if list, ok := node.([]any); ok {
		i, _ := strconv.Atoi(name)
		return list[i]
	}
	return node.(map[string]any)[name]
}

func TestSharedCapabilities(t *testing.T) {
	var shared map[string][]string
	readContract(t, "capabilities.json", &shared)
	own := map[string][]string{}
	for provider, cannot := range impossible {
		own[provider] = slices.DeleteFunc(slices.Clone(capabilities), func(c string) bool { return slices.Contains(cannot, c) })
	}
	if !reflect.DeepEqual(own, shared) {
		t.Errorf("capabilities differ from the shared file:\n%v\n%v", own, shared)
	}
}

// The control plane stores the hash, and the gateway checks it. Both sides test
// the same example, because hashing the secret in two ways would reject every key.
func TestSharedKeyExample(t *testing.T) {
	raw, err := os.ReadFile("../../../contracts/api-key/example.json")
	if err != nil {
		t.Fatal(err)
	}
	var example struct {
		KeyID  string `json:"key_id"`
		Token  string `json:"token"`
		SHA256 string `json:"secret_sha256"`
	}
	if err := json.Unmarshal(raw, &example); err != nil {
		t.Fatal(err)
	}
	development, err := os.ReadFile("../../../contracts/snapshot/examples/development.json")
	if err != nil {
		t.Fatal(err)
	}
	var policy map[string]any
	if err := json.Unmarshal(development, &policy); err != nil {
		t.Fatal(err)
	}
	key := policy["keys"].([]any)[0].(map[string]any)
	key["id"], key["secret_sha256"] = example.KeyID, example.SHA256
	changed, err := json.Marshal(policy)
	if err != nil {
		t.Fatal(err)
	}
	snapshot, err := Parse(changed, Options{AllowInsecureFake: true, AllowedHosts: []string{"127.0.0.1:9090"}})
	if err != nil {
		t.Fatal(err)
	}
	if found, ok := snapshot.Authenticate(example.Token, time.Now()); !ok || found.ID != example.KeyID {
		t.Errorf("the example key was refused: %v, %v", found, ok)
	}
	if _, ok := snapshot.Authenticate(strings.TrimSuffix(example.Token, "f")+"e", time.Now()); ok {
		t.Error("a changed secret was accepted")
	}
}
