package policy

import (
	"cmp"
	"errors"
	"fmt"
	"math/rand/v2"
	"slices"
	"strings"
	"testing"
	"time"
)

// world is a valid snapshot with one key, one alias, and the given deployments.
func world(t *testing.T, strategy string, targets []Target, deployments ...Deployment) (*Snapshot, *Key) {
	t.Helper()
	s := &Snapshot{
		SchemaVersion: 1, Version: 1,
		Keys:        []Key{{ID: "k", SecretSHA256: strings.Repeat("ab", 32), TenantID: "t", ProjectID: "p", Aliases: []string{"chat"}}},
		Tenants:     []Tenant{{ID: "t", AllowedRegions: []string{"eu"}, AllowedRetention: []string{"zero"}}},
		Aliases:     []Alias{{Name: "chat", Strategy: strategy, DefaultMaxOutputTokens: 100, Deployments: targets}, {Name: "secret", Strategy: "static", DefaultMaxOutputTokens: 1, Deployments: targets[:1]}},
		Deployments: deployments,
	}
	for i := range s.Deployments {
		d := &s.Deployments[i]
		d.Provider, d.BaseURL, d.UpstreamModel, d.Price.Version = "fake", "http://a.test", "m", 1
		d.Region, d.Retention, d.ContextTokens = cmp.Or(d.Region, "eu"), cmp.Or(d.Retention, "zero"), cmp.Or(d.ContextTokens, 1000)
	}
	if err := s.validate(Options{AllowedHosts: []string{"a.test"}, AllowInsecureFake: true}); err != nil {
		t.Fatal(err)
	}
	return s, s.keys["k"]
}

func ids(d Decision) string {
	var list []string
	for _, c := range d.Candidates {
		if c.Refused == "" {
			list = append(list, c.Deployment.ID)
		}
	}
	return strings.Join(list, " ")
}

func refusals(d Decision) string {
	var list []string
	for _, c := range d.Candidates {
		if c.Refused != "" {
			list = append(list, c.Deployment.ID+"="+c.Refused)
		}
	}
	return strings.Join(list, " ")
}

func TestStrategiesOrderTheAllowedDeployments(t *testing.T) {
	targets := []Target{{"c", 2}, {"b", 1}, {"a", 2}}
	deployments := []Deployment{
		{ID: "a", Price: Price{InputMicroUSDPerMTok: 1_000_000, OutputMicroUSDPerMTok: 9_000_000}},
		{ID: "b", Price: Price{InputMicroUSDPerMTok: 5_000_000, OutputMicroUSDPerMTok: 5_000_000}},
		{ID: "c", Price: Price{InputMicroUSDPerMTok: 1_000_000, OutputMicroUSDPerMTok: 9_000_000}},
	}
	for name, test := range map[string]struct {
		strategy string
		view     View
		need     Features
		want     string
	}{
		"priority, then ID":            {"priority", nil, Features{}, "b a c"},
		"cost of a long input":         {"cost", nil, Features{InputTokens: 900, Output: 100}, "a c b"},
		"cost of a long output":        {"cost", nil, Features{InputTokens: 100, Output: 900}, "b a c"},
		"cost with the default output": {"cost", nil, Features{InputTokens: 10}, "b a c"},
		"fastest band":                 {"latency", View{"a": {Band: 3}, "b": {Band: 2}, "c": {Band: 1}}, Features{}, "c b a"},
		"a tie in the band":            {"latency", View{"a": {Band: 2}, "b": {Band: 2}, "c": {Band: 2}}, Features{}, "b a c"},
		"not measured comes first":     {"latency", View{"a": {Band: 1}, "b": {Band: 1}}, Features{}, "c b a"},
		"priority ignores speed":       {"priority", View{"a": {Band: 1}, "b": {Band: 9}}, Features{}, "b a c"},
	} {
		t.Run(name, func(t *testing.T) {
			s, key := world(t, test.strategy, targets, slices.Clone(deployments)...)
			decision, err := s.Decide(key, "chat", test.view, test.need)
			if err != nil {
				t.Fatal(err)
			}
			if got := ids(decision); got != test.want {
				t.Errorf("order = %q, want %q", got, test.want)
			}
		})
	}
}

func TestDecisionSaysWhyADeploymentIsLeftOut(t *testing.T) {
	s, key := world(t, "cost", []Target{{"ok", 9}, {"far", 1}, {"kept", 1}, {"plain", 1}, {"small", 1}, {"off", 1}},
		Deployment{ID: "ok", Capabilities: []string{"tools", "seed"}, Price: Price{InputMicroUSDPerMTok: 1e9}},
		Deployment{ID: "far", Region: "us", Capabilities: []string{"tools", "seed"}},
		Deployment{ID: "kept", Retention: "30d", Capabilities: []string{"tools", "seed"}},
		Deployment{ID: "plain", Capabilities: []string{"tools"}},
		Deployment{ID: "small", Capabilities: []string{"tools", "seed"}, ContextTokens: 99},
		Deployment{ID: "off", Capabilities: []string{"tools", "seed"}},
	)
	decision, err := s.Decide(key, "chat", View{"off": {Off: "no credential"}}, Features{Needs: []string{"seed", "tools"}, Output: 100, InputTokens: 10})
	if err != nil {
		t.Fatal(err)
	}
	if ids(decision) != "ok" || refusals(decision) != "far=region kept=retention off=gateway plain=seed small=context" {
		t.Errorf("chosen %q, left out %q", ids(decision), refusals(decision))
	}
	if cost := decision.Candidates[0].Cost; cost != 10_000 {
		t.Errorf("estimated cost = %d", cost)
	}
}

// The error is about the last rule that some deployment could still pass. So the
// client hears about the field that it can change, and nothing about other tenants' models.
func TestTheErrorNamesTheRuleThatLeftNothing(t *testing.T) {
	all := []Target{{"a", 1}, {"b", 1}}
	for name, test := range map[string]struct {
		a, b  Deployment
		view  View
		need  Features
		model string
		want  Refusal
	}{
		"unknown alias":    {model: "gpt-x", want: Refusal{Rule: RuleModel}},
		"alias not on key": {model: "secret", want: Refusal{Rule: RuleModel}},
		"region":           {a: Deployment{Region: "us"}, b: Deployment{Retention: "30d"}, want: Refusal{Rule: RuleRegion}},
		"no single deployment can do both": {
			a: Deployment{Capabilities: []string{"seed"}}, b: Deployment{Capabilities: []string{"tools"}},
			need: Features{Needs: []string{"seed", "tools"}}, want: Refusal{Rule: RuleCapability, Capability: "tools"},
		},
		"the capable one is in another region": {
			a:    Deployment{Region: "us", Capabilities: []string{"seed"}},
			need: Features{Needs: []string{"seed"}}, want: Refusal{Rule: RuleCapability, Capability: "seed"},
		},
		"output": {a: Deployment{ContextTokens: 70}, b: Deployment{ContextTokens: 50}, need: Features{Output: 71}, want: Refusal{Rule: RuleContext, Most: 70}},
		"the gateway": {
			view: View{"a": {Off: "first reason"}, "b": {Off: "second reason"}}, want: Refusal{Rule: RuleGateway},
		},
		"the circuits": {
			view: View{"a": {Off: "no credential"}, "b": {Wait: 1}}, want: Refusal{Rule: RuleCircuit},
		},
	} {
		t.Run(name, func(t *testing.T) {
			test.a.ID, test.b.ID = "a", "b"
			s, key := world(t, "priority", all, test.a, test.b)
			decision, err := s.Decide(key, cmp.Or(test.model, "chat"), test.view, test.need)
			refusal, ok := errors.AsType[*Refusal](err)
			if !ok || *refusal != test.want {
				t.Fatalf("error = %+v, want %+v", err, test.want)
			}
			if ids(decision) != "" {
				t.Errorf("chosen: %q", ids(decision))
			}
			if known := test.model == ""; (len(decision.Candidates) == 2) != known {
				t.Errorf("%d candidates in the trace", len(decision.Candidates))
			}
		})
	}
}

func TestAliasRules(t *testing.T) {
	many := func(n int) []Target {
		var list []Target
		for i := range n {
			list = append(list, Target{fmt.Sprintf("d%d", i), 1})
		}
		return list
	}
	for name, test := range map[string]struct {
		strategy string
		targets  []Target
		ok       bool
	}{
		"static with one":     {"static", many(1), true},
		"static with two":     {"static", many(2), false},
		"priority with one":   {"priority", many(1), true},
		"cost with ten":       {"cost", many(10), true},
		"latency with eleven": {"latency", many(11), false},
		"nothing":             {"priority", nil, false},
		"twice the same":      {"priority", []Target{{"d1", 1}, {"d1", 2}}, false},
		"unknown second":      {"priority", []Target{{"d1", 1}, {"other", 2}}, false},
		"priority zero":       {"priority", []Target{{"d1", 0}}, false},
		"unknown strategy":    {"random", many(1), false},
	} {
		t.Run(name, func(t *testing.T) {
			s := &Snapshot{deployments: map[string]*Deployment{}}
			for _, target := range many(11) {
				s.deployments[target.ID] = &Deployment{ID: target.ID}
			}
			err := s.validateAlias(&Alias{Name: "x", Strategy: test.strategy, DefaultMaxOutputTokens: 1, Deployments: test.targets})
			if (err == nil) != test.ok {
				t.Errorf("error = %v", err)
			}
		})
	}
}

// Covers INV-02 with random policies, health, and requests. The expectation is
// written a second time here, as simply as possible.
func TestNoDecisionBreaksAHardRule(t *testing.T) {
	random := rand.New(rand.NewPCG(6, 2026)) //nolint:gosec // repeatable on purpose
	some := func(items ...string) []string {
		return slices.DeleteFunc(slices.Clone(items), func(string) bool { return random.IntN(3) == 0 })
	}
	pick := func(items ...string) string { return items[random.IntN(len(items))] }
	chosen, refused := 0, 0
	for round := range 20_000 {
		var deployments []Deployment
		var targets []Target
		view := View{}
		for i := range 1 + random.IntN(6) {
			id := string(rune('a' + i))
			deployments = append(deployments, Deployment{
				ID: id, Region: pick("eu", "us", "asia"), Retention: pick("zero", "30d"), ContextTokens: 1 + random.Int64N(4),
				Capabilities: some("tools", "seed", "top_p"),
				Price:        Price{InputMicroUSDPerMTok: random.Int64N(3) * 1e6, OutputMicroUSDPerMTok: random.Int64N(3) * 1e6},
			})
			targets = append(targets, Target{id, 1 + random.IntN(3)})
			if random.IntN(4) > 0 {
				view[id] = Health{Band: random.IntN(4), Off: pick("", "", "", "off"), Wait: time.Duration(random.IntN(4) / 3)}
			}
		}
		strategy := pick("priority", "cost", "latency")
		s, key := world(t, strategy, targets, deployments...)
		s.Tenants[0].AllowedRegions, s.Tenants[0].AllowedRetention = some("eu", "us", "asia"), some("zero", "30d")
		need := Features{Needs: some("tools", "seed"), Output: random.Int64N(4), InputTokens: random.Int64N(4)}

		var want []Target
		for _, target := range targets {
			d := s.deployments[target.ID]
			capable := true
			for _, c := range need.Needs {
				capable = capable && slices.Contains(d.Capabilities, c)
			}
			if slices.Contains(s.Tenants[0].AllowedRegions, d.Region) && slices.Contains(s.Tenants[0].AllowedRetention, d.Retention) &&
				capable && need.Output <= d.ContextTokens && view[d.ID].Off == "" && view[d.ID].Wait == 0 {
				want = append(want, target)
			}
		}
		slices.SortFunc(want, func(x, y Target) int {
			first := 0
			switch strategy {
			case "cost":
				output := cmp.Or(need.Output, 100)
				first = cmp.Compare(s.deployments[x.ID].Price.Cost(need.InputTokens, output), s.deployments[y.ID].Price.Cost(need.InputTokens, output))
			case "latency":
				first = cmp.Compare(view[x.ID].Band, view[y.ID].Band)
			}
			return cmp.Or(first, cmp.Compare(x.Priority, y.Priority), cmp.Compare(x.ID, y.ID))
		})
		expected := make([]string, len(want))
		for i, target := range want {
			expected[i] = target.ID
		}

		decision, err := s.Decide(key, "chat", view, need)
		if got := ids(decision); got != strings.Join(expected, " ") {
			t.Fatalf("round %d, %s: order = %q, want %q", round, strategy, got, expected)
		}
		if (err == nil) != (len(want) > 0) || len(decision.Candidates) != len(targets) {
			t.Fatalf("round %d: error = %v with %d allowed, %d candidates of %d", round, err, len(want), len(decision.Candidates), len(targets))
		}
		// The order in the document has no meaning.
		random.Shuffle(len(targets), func(i, j int) { targets[i], targets[j] = targets[j], targets[i] })
		again, _ := s.Decide(key, "chat", view, need)
		if !slices.Equal(decision.Candidates, again.Candidates) {
			t.Fatalf("round %d: another order in the document gives another decision", round)
		}
		if err == nil {
			chosen++
		} else {
			refused++
		}
	}
	if chosen < 2000 || refused < 2000 {
		t.Errorf("%d decisions and %d refusals are too few to show anything", chosen, refused)
	}
}
