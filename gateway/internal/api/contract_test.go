package api

import (
	"maps"
	"os"
	"reflect"
	"regexp"
	"slices"
	"strings"
	"testing"

	"go.yaml.in/yaml/v3"
)

type openAPI struct {
	Components struct {
		Schemas map[string]struct {
			Properties map[string]struct {
				Properties map[string]struct {
					Enum []string
				}
			}
		}
	}
}

func loadContract(t *testing.T) openAPI {
	t.Helper()
	raw, err := os.ReadFile("../../../contracts/openapi/gateway.v1.yaml")
	if err != nil {
		t.Fatal(err)
	}
	var contract openAPI
	if err := yaml.Unmarshal(raw, &contract); err != nil {
		t.Fatal(err)
	}
	return contract
}

func TestContractListsExactlyTheHonoredFields(t *testing.T) {
	documented := slices.Sorted(maps.Keys(loadContract(t).Components.Schemas["ChatCompletionRequest"].Properties))
	var implemented []string
	for field := range reflect.TypeFor[ChatRequest]().Fields() {
		name, _, _ := strings.Cut(field.Tag.Get("json"), ",")
		implemented = append(implemented, name)
	}
	slices.Sort(implemented)
	if !slices.Equal(documented, implemented) {
		t.Errorf("contract %v\ncode     %v", documented, implemented)
	}
}

func TestContractListsExactlyTheErrorCodes(t *testing.T) {
	documented := loadContract(t).Components.Schemas["Error"].Properties["error"].Properties["code"].Enum
	found := map[string]bool{}
	for _, file := range []string{"errors.go", "request.go", "../server/errors.go"} {
		source, err := os.ReadFile(file)
		if err != nil {
			t.Fatal(err)
		}
		for _, match := range regexp.MustCompile(`(?:Code: |limited\()"(\w+)"`).FindAllSubmatch(source, -1) {
			found[string(match[1])] = true
		}
	}
	slices.Sort(documented)
	if implemented := slices.Sorted(maps.Keys(found)); !slices.Equal(documented, implemented) {
		t.Errorf("contract %v\ncode     %v", documented, implemented)
	}
}
