// Package admission decides whether a request may start. The counters are in
// Redis and are changed by scripts, so all gateways share one set of limits.
package admission

import (
	"context"
	_ "embed"
	"encoding/json/v2"
	"errors"
	"fmt"
	"net"
	"net/url"
	"strconv"
	"time"

	"github.com/redis/go-redis/v9"
	"github.com/redis/go-redis/v9/logging"
	"github.com/redis/go-redis/v9/maintnotifications"

	"github.com/ductai202/tollgate-ai/gateway/internal/policy"
)

// Reason says which limit refused a request.
type Reason string

// The reasons match the ones in admit.lua.
const (
	Revoked     Reason = "revoked"
	Concurrency Reason = "concurrency"
	Rate        Reason = "rate"
	Tokens      Reason = "tokens"
	Budget      Reason = "budget"
)

// mostTokens keeps the scripts inside the whole numbers that Lua can hold.
const mostTokens = 1e10

var (
	//go:embed month.lua
	monthSource string
	//go:embed admit.lua
	admitSource string
	//go:embed close.lua
	closeSource string

	admitScript = redis.NewScript(monthSource + admitSource)
	closeScript = redis.NewScript(monthSource + closeSource)
)

// ErrNotAsked means that Redis never received the question, so nothing was reserved.
var ErrNotAsked = errors.New("admission: Redis cannot be reached")

// Request is one attempt to call a provider.
type Request struct {
	Attempt Attempt
	Scopes  []policy.Limit // every scope the request counts against, with or without limits
	Cost    int64          // in micro-USD, for the estimated tokens
}

// MostTokens is the largest count in a usage event. A client may ask for any
// output, and a sum of a month must stay below 2^63.
const MostTokens = 1_000_000_000_000

// Attempt is what the ledger must know about an attempt. Redis keeps it, because
// the gateway may be gone when the attempt is closed. See contracts/usage.
type Attempt struct {
	RequestID     string `json:"request_id"`
	Number        int    `json:"attempt_no"`
	TenantID      string `json:"tenant_id"`
	ProjectID     string `json:"project_id"`
	KeyID         string `json:"api_key_id"`
	Alias         string `json:"alias"`
	DeploymentID  string `json:"deployment_id"`
	PriceVersion  int64  `json:"price_version"`
	PolicyVersion int64  `json:"policy_version"`
	InputTokens   int64  `json:"estimated_input_tokens"`
	OutputTokens  int64  `json:"estimated_output_tokens"`
}

// Name identifies the attempt in Redis.
func (a Attempt) Name() string { return a.RequestID + ":" + strconv.Itoa(a.Number) }

// Result is how a charged attempt ended.
type Result struct {
	Kind         string `json:"kind"`
	Basis        string `json:"basis"`
	Outcome      string `json:"outcome"`
	InputTokens  int64  `json:"input_tokens"`
	OutputTokens int64  `json:"output_tokens"`
	Cost         int64  `json:"-"` // in micro-USD. The script adds it to the event
}

// The kinds and bases of the ledger. See docs/architecture/data-model.md.
const (
	Settlement       = "settlement"
	UncertainHold    = "uncertain_hold"
	ProviderReported = "provider_reported"
	Estimated        = "estimated"
)

// Decision is the answer to a request. An empty reason means admitted.
type Decision struct {
	Refused Reason
	// RetryAfter is when a retry can succeed. Zero means that waiting cannot help.
	RetryAfter time.Duration
}

// EstimateInput gives the input tokens to reserve before the real number is known.
// Digits and ASCII symbols are often a token each. Other text has at least 3 bytes
// per token, in what was measured. See ADR-0012.
func EstimateInput(request []byte) int64 {
	const bytesPerToken = 3
	var single, other int64
	for _, b := range request {
		if b > ' ' && b < 0x7f && (b|0x20 < 'a' || b|0x20 > 'z') {
			single++
		} else {
			other++
		}
	}
	return single + (other+bytesPerToken-1)/bytesPerToken
}

// Redis keeps the counters.
type Redis struct {
	client *redis.Client
	lease  time.Duration
}

func init() { logging.Disable() } // it writes plain text to stderr, and every error is returned anyway

// Connect prepares a client. It does not need Redis to be up. The password is
// read for each new connection. A lease must outlast the longest request.
func Connect(address string, insecure bool, password func() (string, error), lease time.Duration) (*Redis, error) {
	u, err := url.Parse(address)
	if err != nil || u.Host == "" || u.User != nil || u.Path != "" || u.RawQuery != "" || u.Fragment != "" ||
		(u.Scheme != "rediss" && u.Scheme != "redis") {
		return nil, errors.New("the Redis address must be only rediss:// and a host") // the cause could quote a password
	}
	if u.Scheme == "redis" && !insecure {
		return nil, errors.New("the Redis address must use rediss://")
	}
	options, err := redis.ParseURL(address)
	if err != nil {
		return nil, errors.New("the Redis address is not valid")
	}
	if password != nil {
		options.CredentialsProviderContext = func(context.Context) (string, string, error) {
			secret, err := password()
			return "", secret, err
		}
	}
	options.MaxRetries = -1 // a repeated admission would count twice
	options.DialerRetries = 1
	options.ContextTimeoutEnabled = true
	options.DisableIdentity = true
	options.MaintNotificationsConfig = &maintnotifications.Config{Mode: maintnotifications.ModeDisabled}
	return &Redis{client: redis.NewClient(options), lease: lease}, nil
}

// Admit reserves the request, or says why not. After any error but ErrNotAsked,
// the request may have been reserved, so the caller must still close it.
func (r *Redis) Admit(ctx context.Context, request Request) (Decision, error) {
	attempt, err := json.Marshal(request.Attempt)
	if err != nil {
		return Decision{}, fmt.Errorf("%w: %w", ErrNotAsked, err)
	}
	name := request.Attempt.Name()
	keys := []string{"reservation:" + name, "closed:" + name, "reservations:expiry"}
	args := []any{name, tokens(request.Attempt.InputTokens, request.Attempt.OutputTokens), request.Cost, r.lease.Milliseconds(), attempt}
	for _, s := range request.Scopes {
		scope := s.Scope + ":" + s.ID
		keys = append(keys, "revoked:"+scope, "inflight:"+scope, "rate:"+scope, "tokens:"+scope, "budget:"+scope)
		burst, budget := s.Burst, orNone(s.MonthlyBudgetMicroUSD)
		if burst == nil {
			burst = s.RPM
		}
		if s.Scope == "tenant" {
			budget = max(budget, 0) // a tenant without a budget may spend nothing
		}
		args = append(args, orNone(s.Concurrency), orNone(s.RPM), orNone(burst), orNone(s.TPM), budget)
	}
	reply, err := admitScript.Run(ctx, r.client, keys, args...).Slice()
	if dial, ok := errors.AsType[*net.OpError](err); (ok && dial.Op == "dial") || errors.Is(err, redis.ErrPoolTimeout) {
		return Decision{}, fmt.Errorf("%w: %w", ErrNotAsked, err)
	}
	if err != nil {
		return Decision{}, fmt.Errorf("admission: %w", err)
	}
	if len(reply) != 2 {
		return Decision{}, errors.New("admission: unexpected answer")
	}
	reason, okReason := reply[0].(string)
	wait, okWait := reply[1].(int64)
	if !okReason || !okWait {
		return Decision{}, errors.New("admission: unexpected answer")
	}
	return Decision{Refused: Reason(reason), RetryAfter: time.Duration(max(wait, 0)) * time.Millisecond}, nil
}

// Close ends a reservation and writes the usage event. A nil result means that the
// provider did nothing, so nothing is charged. Closing twice does nothing.
func (r *Redis) Close(ctx context.Context, request Request, result *Result) error {
	attempt, err := json.Marshal(request.Attempt)
	if err != nil {
		return fmt.Errorf("admission: %w", err)
	}
	var used, cost int64
	var document []byte
	if result != nil {
		used, cost = tokens(result.InputTokens, result.OutputTokens), result.Cost
		if document, err = json.Marshal(result); err != nil {
			return fmt.Errorf("admission: %w", err)
		}
	}
	name := request.Attempt.Name()
	keys := []string{"reservation:" + name, "reservations:expiry", "closed:" + name, "usage-events"}
	args := []any{name, used, cost, attempt, document}
	for _, s := range request.Scopes {
		scope := s.Scope + ":" + s.ID
		keys = append(keys, "inflight:"+scope, "tokens:"+scope, "budget:"+scope)
		args = append(args, orNone(s.TPM))
	}
	if err := closeScript.Run(ctx, r.client, keys, args...).Err(); err != nil {
		return fmt.Errorf("admission: %w", err)
	}
	return nil
}

// Disconnect closes all connections.
func (r *Redis) Disconnect() error { return r.client.Close() }

func tokens(input, output int64) int64 { return min(input, mostTokens) + min(output, mostTokens) }

func orNone(limit *int64) int64 {
	if limit == nil {
		return -1
	}
	return *limit
}
