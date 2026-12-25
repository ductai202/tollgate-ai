package policy

import (
	"encoding/json"
	"os"
	"strings"
	"testing"
	"time"
)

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
