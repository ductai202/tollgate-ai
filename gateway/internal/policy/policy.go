// Package policy loads and evaluates the immutable policy snapshot that governs
// every request. A snapshot that cannot be fully enforced is refused.
package policy

import (
	"crypto/sha256"
	"crypto/subtle"
	"encoding/hex"
	"encoding/json/v2"
	"errors"
	"fmt"
	"math/big"
	"net/url"
	"regexp"
	"slices"
	"strings"
	"time"
)

var (
	// ErrModelNotAllowed covers unknown aliases too, so callers cannot probe for names.
	ErrModelNotAllowed = errors.New("policy: model not allowed")
	// ErrRegionNotAllowed means tenant residency or retention rules exclude the deployment.
	ErrRegionNotAllowed = errors.New("policy: region or retention not allowed")
)

var capabilities = []string{
	"tools", "tool_choice_forced", "parallel_tool_calls", "strict_tools",
	"temperature", "top_p", "seed", "frequency_penalty", "presence_penalty",
	"json_object", "json_schema", "reasoning_effort", "mid_conversation_system",
}

// impossible lists what a provider's API cannot do with any model.
var impossible = map[string][]string{
	"openai":    nil,
	"anthropic": {"temperature", "top_p", "seed", "frequency_penalty", "presence_penalty", "json_object"},
	"fake":      nil,
}

// credentialName keeps a reference from reaching outside the secrets directory.
var credentialName = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._-]{0,127}$`)

// Options are gateway-local settings that a snapshot cannot change.
type Options struct {
	AllowedHosts      []string // exact host or host:port
	AllowInsecureFake bool     // permits http for the fake provider only
	EnforceLimits     bool     // the gateway has counters. Without them, limits are refused
}

// Snapshot is one complete policy version. It is read-only after Parse.
type Snapshot struct {
	SchemaVersion int          `json:"schema_version"`
	Version       int64        `json:"version"`
	IssuedAt      time.Time    `json:"issued_at"`
	Keys          []Key        `json:"keys"`
	Limits        []Limit      `json:"limits"`
	Tenants       []Tenant     `json:"tenants"`
	Aliases       []Alias      `json:"aliases"`
	Deployments   []Deployment `json:"deployments"`

	keys        map[string]*Key
	tenants     map[string]*Tenant
	aliases     map[string]*Alias
	deployments map[string]*Deployment
	limits      map[string]*Limit // by scope and ID
}

// Key is an API key record. Only the hash of its secret is known.
type Key struct {
	ID           string     `json:"id"`
	SecretSHA256 string     `json:"secret_sha256"`
	TenantID     string     `json:"tenant_id"`
	ProjectID    string     `json:"project_id"`
	ExpiresAt    *time.Time `json:"expires_at"`
	Aliases      []string   `json:"aliases"`

	hash []byte
}

// Limit holds what one tenant, project, or key may use. Nil means no limit of
// that kind, and zero allows nothing.
type Limit struct {
	Scope                 string `json:"scope"`
	ID                    string `json:"id"`
	RPM                   *int64 `json:"rpm"`
	Burst                 *int64 `json:"burst"`
	TPM                   *int64 `json:"tpm"`
	Concurrency           *int64 `json:"concurrency"`
	MonthlyBudgetMicroUSD *int64 `json:"monthly_budget_micro_usd"`
}

// Tenant holds the hard constraints on where a tenant's data may go.
type Tenant struct {
	ID               string   `json:"id"`
	AllowedRegions   []string `json:"allowed_regions"`
	AllowedRetention []string `json:"allowed_retention"`
}

// Alias is the model name clients use.
type Alias struct {
	Name                   string   `json:"name"`
	Strategy               string   `json:"strategy"`
	DefaultMaxOutputTokens int64    `json:"default_max_output_tokens"`
	RetryUncertain         bool     `json:"retry_uncertain"`
	Deployments            []Target `json:"deployments"`
}

// Target is one deployment an alias may use.
type Target struct {
	ID       string `json:"id"`
	Priority int    `json:"priority"`
}

// Deployment is one upstream model in one region.
type Deployment struct {
	ID            string   `json:"id"`
	Provider      string   `json:"provider"`
	Region        string   `json:"region"`
	BaseURL       string   `json:"base_url"`
	UpstreamModel string   `json:"upstream_model"`
	CredentialRef string   `json:"credential_ref"`
	Retention     string   `json:"retention"`
	ContextTokens int64    `json:"context_tokens"`
	Capabilities  []string `json:"capabilities"`
	Price         Price    `json:"price"`

	// Blocked says why this gateway must not call the deployment, or is empty.
	// It comes from the gateway's own settings, never from the snapshot.
	Blocked string `json:"-"`
}

// Price is in micro-USD per million tokens.
type Price struct {
	Version               int64 `json:"version"`
	InputMicroUSDPerMTok  int64 `json:"input_micro_usd_per_mtok"`
	OutputMicroUSDPerMTok int64 `json:"output_micro_usd_per_mtok"`
}

// MostMicroUSD is the largest budget and the largest cost of one attempt: 10^9 USD.
const MostMicroUSD = 1e15

// Cost returns the price of the tokens in micro-USD, rounded up once.
func (p Price) Cost(input, output int64) int64 {
	const million = 1_000_000
	product := func(tokens, price int64) *big.Int {
		return new(big.Int).Mul(big.NewInt(max(tokens, 0)), big.NewInt(price))
	}
	sum := product(input, p.InputMicroUSDPerMTok)
	sum.Add(sum, product(output, p.OutputMicroUSDPerMTok)).Add(sum, big.NewInt(million-1)).Quo(sum, big.NewInt(million))
	if !sum.IsInt64() {
		return MostMicroUSD
	}
	return min(sum.Int64(), MostMicroUSD)
}

// Supports reports whether the deployment declares a capability.
func (d *Deployment) Supports(capability string) bool {
	return slices.Contains(d.Capabilities, capability)
}

// NeedsCredential reports whether calls must carry a provider secret.
func (d *Deployment) NeedsCredential() bool { return d.Provider != "fake" }

// Unusable is a deployment that this gateway cannot call.
type Unusable struct {
	ID     string `json:"deployment"`
	Reason string `json:"reason"`
}

// Unusable lists the deployments that are blocked, or whose credential cannot be
// read at this moment.
func (s *Snapshot) Unusable(credential func(ref string) (string, error)) []Unusable {
	off := []Unusable{}
	for i := range s.Deployments {
		d := &s.Deployments[i]
		reason := d.Blocked
		if reason == "" && d.NeedsCredential() {
			if _, err := credential(d.CredentialRef); err != nil {
				reason = err.Error()
			}
		}
		if reason != "" {
			off = append(off, Unusable{d.ID, reason})
		}
	}
	return off
}

// Route is the outcome of resolving an alias.
type Route struct {
	Alias      *Alias
	Deployment *Deployment
}

// Parse decodes and validates a snapshot. It refuses policy that this version
// of the gateway cannot enforce, such as limits without Redis, rather than ignoring it. A
// deployment that only this gateway may not call is blocked, not refused.
func Parse(raw []byte, options Options) (*Snapshot, error) {
	s := &Snapshot{}
	if err := json.Unmarshal(raw, s, json.RejectUnknownMembers(true)); err != nil {
		return nil, fmt.Errorf("policy: decode snapshot: %w", err)
	}
	if err := s.validate(options); err != nil {
		return nil, fmt.Errorf("policy: invalid snapshot: %w", err)
	}
	return s, nil
}

func (s *Snapshot) validate(options Options) error {
	if s.SchemaVersion != 1 {
		return fmt.Errorf("schema_version %d is not supported", s.SchemaVersion)
	}
	if s.Version < 1 {
		return errors.New("version must be positive")
	}
	if len(s.Limits) > 0 && !options.EnforceLimits {
		return errors.New("limits need Redis, which this gateway is not connected to")
	}

	var err error
	if s.tenants, err = index("tenant", s.Tenants, func(t *Tenant) string { return t.ID }); err != nil {
		return err
	}
	if s.deployments, err = index("deployment", s.Deployments, func(d *Deployment) string { return d.ID }); err != nil {
		return err
	}
	if s.aliases, err = index("alias", s.Aliases, func(a *Alias) string { return a.Name }); err != nil {
		return err
	}
	if s.keys, err = index("key", s.Keys, func(k *Key) string { return k.ID }); err != nil {
		return err
	}

	for _, d := range s.deployments {
		if err := d.validate(options); err != nil {
			return fmt.Errorf("deployment %q: %w", d.ID, err)
		}
	}
	for _, a := range s.aliases {
		if err := s.validateAlias(a); err != nil {
			return fmt.Errorf("alias %q: %w", a.Name, err)
		}
	}
	for _, k := range s.keys {
		if err := s.validateKey(k); err != nil {
			return fmt.Errorf("key %q: %w", k.ID, err)
		}
	}
	if s.limits, err = index("limit", s.Limits, (*Limit).name); err != nil {
		return err
	}
	for name, l := range s.limits {
		if err := s.validateLimit(l); err != nil {
			return fmt.Errorf("limit %q: %w", name, err)
		}
	}
	return nil
}

func index[T any](kind string, items []T, name func(*T) string) (map[string]*T, error) {
	byName := make(map[string]*T, len(items))
	for i := range items {
		id := name(&items[i])
		if id == "" {
			return nil, fmt.Errorf("%s without a name", kind)
		}
		if byName[id] != nil {
			return nil, fmt.Errorf("duplicate %s %q", kind, id)
		}
		byName[id] = &items[i]
	}
	return byName, nil
}

func (d *Deployment) validate(options Options) error {
	cannot, known := impossible[d.Provider]
	if !known {
		return fmt.Errorf("provider %q has no adapter in this version of the gateway", d.Provider)
	}
	if d.NeedsCredential() && !credentialName.MatchString(d.CredentialRef) {
		return errors.New("credential_ref must be a plain name")
	}
	if d.UpstreamModel == "" || d.Region == "" || d.Retention == "" {
		return errors.New("upstream_model, region, and retention are required")
	}
	for _, c := range d.Capabilities {
		if !slices.Contains(capabilities, c) {
			return fmt.Errorf("unknown capability %q", c)
		}
		if slices.Contains(cannot, c) {
			return fmt.Errorf("provider %q does not offer capability %q", d.Provider, c)
		}
	}
	if p := d.Price; p.Version < 1 || p.InputMicroUSDPerMTok < 0 || p.OutputMicroUSDPerMTok < 0 {
		return errors.New("price has a negative number or no version")
	}
	u, err := url.Parse(d.BaseURL)
	if err != nil || u.Host == "" || u.User != nil || u.Path != "" || u.RawQuery != "" || u.Fragment != "" {
		return errors.New("base_url must be only a scheme and host")
	}
	if u.Scheme != "https" && (u.Scheme != "http" || d.Provider != "fake") {
		return errors.New("base_url must use https")
	}
	// These two depend on this gateway. One model must not hold back the rest of
	// the policy, which may contain a revocation.
	switch {
	case u.Scheme != "https" && !options.AllowInsecureFake:
		d.Blocked = "base_url must use https on this gateway"
	case !slices.Contains(options.AllowedHosts, u.Host):
		d.Blocked = fmt.Sprintf("host %q is not on the gateway allowlist", u.Host)
	}
	return nil
}

func (s *Snapshot) validateAlias(a *Alias) error {
	if a.Strategy != "static" {
		return fmt.Errorf("strategy %q is not implemented by this version of the gateway", a.Strategy)
	}
	if len(a.Deployments) != 1 {
		return errors.New("static aliases need exactly one deployment")
	}
	if a.DefaultMaxOutputTokens < 1 {
		return errors.New("default_max_output_tokens must be positive")
	}
	if s.deployments[a.Deployments[0].ID] == nil {
		return fmt.Errorf("unknown deployment %q", a.Deployments[0].ID)
	}
	return nil
}

func (s *Snapshot) validateKey(k *Key) error {
	hash, err := hex.DecodeString(k.SecretSHA256)
	if err != nil || len(hash) != sha256.Size {
		return errors.New("secret_sha256 must be 64 hexadecimal characters")
	}
	k.hash = hash
	if s.tenants[k.TenantID] == nil {
		return fmt.Errorf("unknown tenant %q", k.TenantID)
	}
	if k.ProjectID == "" {
		return errors.New("project_id is required")
	}
	for _, name := range k.Aliases {
		if s.aliases[name] == nil {
			return fmt.Errorf("unknown alias %q", name)
		}
	}
	return nil
}

func (l *Limit) name() string { return l.Scope + ":" + l.ID }

func (s *Snapshot) validateLimit(l *Limit) error {
	known := false
	switch l.Scope {
	case "tenant":
		known = s.tenants[l.ID] != nil
	case "project":
		known = l.ID != "" // a project is only known through its keys, and may have none
	case "key":
		known = s.keys[l.ID] != nil
	}
	if !known {
		return errors.New("its scope or id is unknown")
	}
	const most = 1e9 // keeps the counters inside the whole numbers of the scripts
	if b := l.MonthlyBudgetMicroUSD; b != nil && (*b < 0 || *b > MostMicroUSD) {
		return errors.New("the budget is out of range")
	}
	for _, value := range []*int64{l.RPM, l.Burst, l.TPM, l.Concurrency} {
		if value != nil && (*value < 0 || *value > most) {
			return errors.New("a value is out of range")
		}
	}
	if l.Burst != nil && (l.RPM == nil || (*l.Burst == 0 && *l.RPM != 0)) {
		return errors.New("burst does not fit rpm")
	}
	return nil
}

// LimitsFor returns the tenant, the project, and the key itself, each with its
// limits. A scope without limits is there too, because it can be revoked.
func (s *Snapshot) LimitsFor(key *Key) []Limit {
	scopes := []Limit{{Scope: "tenant", ID: key.TenantID}, {Scope: "project", ID: key.ProjectID}, {Scope: "key", ID: key.ID}}
	for i := range scopes {
		if set := s.limits[scopes[i].name()]; set != nil {
			scopes[i] = *set
		}
	}
	return scopes
}

// Authenticate checks a token of the form tgw_<key id>_<secret>. It gives no
// reason for a failure, so callers cannot tell an unknown key from an expired one.
func (s *Snapshot) Authenticate(token string, now time.Time) (*Key, bool) {
	rest, ok := strings.CutPrefix(token, "tgw_")
	split := strings.LastIndexByte(rest, '_')
	if !ok || split < 0 {
		return nil, false
	}
	key := s.keys[rest[:split]]
	expected := make([]byte, sha256.Size) // compared even when the key is unknown
	if key != nil {
		expected = key.hash
	}
	actual := sha256.Sum256([]byte(rest[split+1:]))
	if subtle.ConstantTimeCompare(actual[:], expected) != 1 || key == nil {
		return nil, false
	}
	if key.ExpiresAt != nil && !now.Before(*key.ExpiresAt) {
		return nil, false
	}
	return key, true
}

// Resolve maps a model alias to a deployment the key's tenant may use.
func (s *Snapshot) Resolve(key *Key, model string) (Route, error) {
	alias := s.aliases[model]
	if alias == nil || !slices.Contains(key.Aliases, model) {
		return Route{}, ErrModelNotAllowed
	}
	deployment := s.deployments[alias.Deployments[0].ID]
	tenant := s.tenants[key.TenantID]
	if !slices.Contains(tenant.AllowedRegions, deployment.Region) ||
		!slices.Contains(tenant.AllowedRetention, deployment.Retention) {
		return Route{}, ErrRegionNotAllowed
	}
	return Route{Alias: alias, Deployment: deployment}, nil
}
