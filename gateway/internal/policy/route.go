package policy

import (
	"cmp"
	"fmt"
	"slices"
	"time"
)

// The strategies of an alias.
const (
	Static   = "static"
	Priority = "priority"
	Cost     = "cost"
	Latency  = "latency"
)

// mostTargets keeps a decision, and its trace, small.
const mostTargets = 10

// Features are what routing must know about a request. They hold no content.
type Features struct {
	Needs       []string // capabilities, in a stable order
	Output      int64    // the output limit that the client asked for, or 0
	InputTokens int64    // estimated
}

// Health is what one gateway knows about one deployment.
type Health struct {
	Off  string        // why this gateway cannot call it, or empty
	Wait time.Duration // how long to leave it alone, because it failed
	Band int           // how slow it was. 0 is not known
}

// View is the health of deployments by ID, at one moment.
type View map[string]Health

// Candidate is one deployment of the alias, and what the decision made of it.
type Candidate struct {
	Deployment *Deployment
	Refused    string // the rule or the capability that excluded it, or empty
	Cost       int64  // estimated, in micro-USD
	Band       int
	priority   int
}

// Decision is the outcome for one request. The usable candidates come first, the
// best one at the front, and then the excluded ones.
type Decision struct {
	Alias      *Alias
	Candidates []Candidate
}

// Rule names a hard rule.
type Rule string

// The hard rules, in the order in which they are applied.
const (
	RuleModel      Rule = "model" // also for unknown aliases, so callers cannot probe for names
	RuleRegion     Rule = "region"
	RuleRetention  Rule = "retention"
	RuleCapability Rule = "capability"
	RuleContext    Rule = "context"
	RuleGateway    Rule = "gateway"
	RuleCircuit    Rule = "circuit"
)

// Refusal is the rule that left no deployment. It is RuleRegion for retention too.
type Refusal struct {
	Rule       Rule
	Capability string // the missing one
	Most       int64  // the largest output that some deployment allows
}

func (r *Refusal) Error() string {
	return fmt.Sprintf("policy: no deployment passes the rule %q", r.Rule)
}

// Decide chooses the deployments for a request, in the order in which they may be
// tried. Hard rules exclude first. The strategy only orders what is left, so no
// price or speed can bring an excluded deployment back. The result depends on
// nothing but the arguments and the snapshot. See ADR-0014.
func (s *Snapshot) Decide(key *Key, model string, view View, need Features) (Decision, error) {
	alias := s.aliases[model]
	if alias == nil || !slices.Contains(key.Aliases, model) {
		return Decision{}, &Refusal{Rule: RuleModel}
	}
	output := cmp.Or(need.Output, alias.DefaultMaxOutputTokens)
	decision := Decision{Alias: alias, Candidates: make([]Candidate, len(alias.Deployments))}
	for i, target := range alias.Deployments {
		d := s.deployments[target.ID]
		decision.Candidates[i] = Candidate{Deployment: d, Cost: d.Price.Cost(need.InputTokens, output), Band: view[d.ID].Band, priority: target.Priority}
	}
	slices.SortFunc(decision.Candidates, func(a, b Candidate) int { return compare(alias.Strategy, a, b) })
	err := s.exclude(decision.Candidates, s.tenants[key.TenantID], view, need)
	decision.UsableFirst()
	return decision, err
}

// UsableFirst moves the excluded candidates to the end, sorted by ID, and keeps
// the order of the others.
func (d *Decision) UsableFirst() {
	slices.SortStableFunc(d.Candidates, func(a, b Candidate) int {
		switch {
		case (a.Refused == "") != (b.Refused == ""):
			return cmp.Compare(len(a.Refused), len(b.Refused)) // the usable one has an empty reason
		case a.Refused != "":
			return cmp.Compare(a.Deployment.ID, b.Deployment.ID)
		}
		return 0
	})
}

// Behind returns the deployments of an alias, or none if the key may not use it.
func (s *Snapshot) Behind(key *Key, model string) []*Deployment {
	alias := s.aliases[model]
	if alias == nil || !slices.Contains(key.Aliases, model) {
		return nil
	}
	list := make([]*Deployment, len(alias.Deployments))
	for i, target := range alias.Deployments {
		list[i] = s.deployments[target.ID]
	}
	return list
}

func compare(strategy string, a, b Candidate) int {
	first := 0
	switch strategy {
	case Cost:
		first = cmp.Compare(a.Cost, b.Cost)
	case Latency:
		first = cmp.Compare(a.Band, b.Band)
	}
	return cmp.Or(first, cmp.Compare(a.priority, b.priority), cmp.Compare(a.Deployment.ID, b.Deployment.ID))
}

// exclude applies one rule after the other. It returns the rule that left nothing.
func (s *Snapshot) exclude(candidates []Candidate, tenant *Tenant, view View, need Features) error {
	// remaining applies a rule, and reports whether a candidate is left.
	remaining := func(reason string, passes func(*Deployment) bool) bool {
		left := false
		for i := range candidates {
			c := &candidates[i]
			if c.Refused == "" && !passes(c.Deployment) {
				c.Refused = reason
			}
			left = left || c.Refused == ""
		}
		return left
	}
	if !remaining(string(RuleRegion), func(d *Deployment) bool { return slices.Contains(tenant.AllowedRegions, d.Region) }) ||
		!remaining(string(RuleRetention), func(d *Deployment) bool { return slices.Contains(tenant.AllowedRetention, d.Retention) }) {
		return &Refusal{Rule: RuleRegion}
	}
	for _, capability := range need.Needs {
		if !remaining(capability, func(d *Deployment) bool { return d.Supports(capability) }) {
			return &Refusal{Rule: RuleCapability, Capability: capability}
		}
	}
	// The client chooses how much is reserved, and pays all of it if the outcome stays unknown.
	var most int64
	if !remaining(string(RuleContext), func(d *Deployment) bool {
		most = max(most, d.ContextTokens)
		return need.Output <= d.ContextTokens
	}) {
		return &Refusal{Rule: RuleContext, Most: most}
	}
	if !remaining(string(RuleGateway), func(d *Deployment) bool { return view[d.ID].Off == "" }) {
		return &Refusal{Rule: RuleGateway}
	}
	if !remaining(string(RuleCircuit), func(d *Deployment) bool { return view[d.ID].Wait == 0 }) {
		return &Refusal{Rule: RuleCircuit}
	}
	return nil
}
