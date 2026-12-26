// Package admission decides whether a request may start. The counters are in
// Redis and are changed by scripts, so all gateways share one set of limits.
package admission

import (
	"context"
	_ "embed"
	"encoding/json/v2"
	"errors"
	"fmt"
	"log/slog"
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
	NotRebuilt  Reason = "not_rebuilt" // Redis lost its data, and the control plane has not restored it yet
	Backlog     Reason = "backlog"     // too many usage events wait for the ledger
)

// Reasons has all of them, for counters that begin at zero.
var Reasons = []Reason{Revoked, Concurrency, Rate, Tokens, Budget, NotRebuilt, Backlog}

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
	TraceParent   string `json:"trace_parent,omitzero"` // of the request, in the form of W3C. Only if its trace is kept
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
	client  *redis.Client
	options Options
}

// Options are the settings of the gate.
type Options struct {
	Insecure bool                   // allows a connection without TLS
	Password func() (string, error) // read for each new connection. Nil for none
	Lease    time.Duration          // how long an attempt may stay open. It must outlast the longest request
	Rebuilt  bool                   // admit nobody until a control plane has marked the counters as complete
	// NoLedger writes no usage events, because no control plane reads them. They
	// would fill Redis.
	NoLedger bool
	// MostEvents stops admission when so many usage events wait for the ledger.
	// Zero stands for the default.
	MostEvents int64
}

// defaultMostEvents is about 100 MB in Redis.
const defaultMostEvents = 100_000

const mostSwept = 100

// The keys that all attempts share.
const (
	ends       = "reservations:expiry"
	unreadable = "reservations:unreadable" // for a person to look at
	events     = "usage-events"
)

func init() { logging.Disable() } // it writes plain text to stderr, and every error is returned anyway

// Connect prepares a client. It does not need Redis to be up.
func Connect(address string, settings Options) (*Redis, error) {
	u, err := url.Parse(address)
	if err != nil || u.Host == "" || u.User != nil || u.Path != "" || u.RawQuery != "" || u.Fragment != "" ||
		(u.Scheme != "rediss" && u.Scheme != "redis") {
		return nil, errors.New("the Redis address must be only rediss:// and a host") // the cause could quote a password
	}
	if u.Scheme == "redis" && !settings.Insecure {
		return nil, errors.New("the Redis address must use rediss://")
	}
	options, err := redis.ParseURL(address)
	if err != nil {
		return nil, errors.New("the Redis address is not valid")
	}
	if settings.Password != nil {
		options.CredentialsProviderContext = func(context.Context) (string, string, error) {
			secret, err := settings.Password()
			return "", secret, err
		}
	}
	options.MaxRetries = -1 // a repeated admission would count twice
	options.DialerRetries = 1
	options.ContextTimeoutEnabled = true
	options.DisableIdentity = true
	options.MaintNotificationsConfig = &maintnotifications.Config{Mode: maintnotifications.ModeDisabled}
	switch {
	case settings.NoLedger:
		settings.MostEvents = -1 // nothing waits
	case settings.MostEvents == 0:
		settings.MostEvents = defaultMostEvents
	}
	return &Redis{client: redis.NewClient(options), options: settings}, nil
}

// Admit reserves the request, or says why not. After any error but ErrNotAsked,
// the request may have been reserved, so the caller must still close it.
func (r *Redis) Admit(ctx context.Context, request Request) (Decision, error) {
	attempt, err := json.Marshal(request.Attempt)
	if err != nil {
		return Decision{}, fmt.Errorf("%w: %w", ErrNotAsked, err)
	}
	name := request.Attempt.Name()
	keys := []string{"reservation:" + name, "closed:" + name, ends, "hydrated", events}
	args := []any{
		name, tokens(request.Attempt.InputTokens, request.Attempt.OutputTokens), request.Cost, r.options.Lease.Milliseconds(), attempt,
		r.options.Rebuilt, r.options.MostEvents, request.Attempt.Number == 1,
	}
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
	_, err := r.close(ctx, request, result, false)
	return err
}

// close reports if it changed something. Otherwise the attempt was closed before.
func (r *Redis) close(ctx context.Context, request Request, result *Result, abandoned bool) (bool, error) {
	attempt, err := json.Marshal(request.Attempt)
	if err != nil {
		return false, fmt.Errorf("admission: %w", err)
	}
	var used, cost int64
	var document []byte
	if result != nil {
		used, cost = tokens(result.InputTokens, result.OutputTokens), result.Cost
		if document, err = json.Marshal(result); err != nil {
			return false, fmt.Errorf("admission: %w", err)
		}
	}
	name := request.Attempt.Name()
	keys := []string{"reservation:" + name, ends, "closed:" + name, events}
	args := []any{name, used, cost, attempt, document, abandoned, !r.options.NoLedger}
	for _, s := range request.Scopes {
		scope := s.Scope + ":" + s.ID
		keys = append(keys, "inflight:"+scope, "tokens:"+scope, "budget:"+scope)
		args = append(args, orNone(s.TPM))
	}
	changed, err := closeScript.Run(ctx, r.client, keys, args...).Bool()
	if err != nil {
		return false, fmt.Errorf("admission: %w", err)
	}
	return changed, nil
}

// Sweep closes the attempts that are past their end, because their gateway is gone.
// Nobody knows what the provider did, so they are charged in full. Several gateways
// may sweep at the same time. It returns how many it closed, at most mostSwept.
// A reservation that cannot be read is set aside, so that it never hides others.
func (r *Redis) Sweep(ctx context.Context) (int, error) {
	now, err := r.client.Time(ctx).Result()
	if err != nil {
		return 0, fmt.Errorf("admission: %w", err)
	}
	names, err := r.client.ZRangeArgs(ctx, redis.ZRangeArgs{Key: ends, ByScore: true, Start: "-inf", Stop: strconv.FormatInt(now.UnixMilli(), 10), Count: mostSwept}).Result()
	if err != nil {
		return 0, fmt.Errorf("admission: %w", err)
	}
	closed, problem := 0, error(nil)
	for _, name := range names {
		var stored struct {
			Attempt string `redis:"attempt"`
			Cost    int64  `redis:"cost"`
		}
		fields := r.client.HMGet(ctx, "reservation:"+name, "attempt", "cost")
		if err := fields.Err(); err != nil && !redis.HasErrorPrefix(err, "WRONGTYPE") {
			return closed, fmt.Errorf("admission: %w", err)
		}
		var request Request
		err := fields.Scan(&stored)
		if err == nil && stored.Attempt == "" {
			continue // closed a moment ago
		}
		if err == nil {
			err = json.Unmarshal([]byte(stored.Attempt), &request.Attempt)
		}
		if err != nil {
			problem = fmt.Errorf("admission: reservation %s cannot be read, see %s", name, unreadable) // the cause can quote it
			if err := r.setAside(ctx, name); err != nil {
				return closed, err
			}
			continue
		}
		a := request.Attempt
		request.Cost = stored.Cost
		request.Scopes = []policy.Limit{{Scope: "tenant", ID: a.TenantID}, {Scope: "project", ID: a.ProjectID}, {Scope: "key", ID: a.KeyID}}
		result := Result{
			Kind: UncertainHold, Basis: Estimated, Outcome: "gateway_lost",
			InputTokens: a.InputTokens, OutputTokens: a.OutputTokens, Cost: stored.Cost,
		}
		changed, err := r.close(ctx, request, &result, true)
		if err != nil {
			return closed, err
		}
		if changed {
			closed++
		}
	}
	return closed, problem
}

func (r *Redis) setAside(ctx context.Context, name string) error {
	_, err := r.client.TxPipelined(ctx, func(pipe redis.Pipeliner) error {
		pipe.ZAdd(ctx, unreadable, redis.Z{Score: float64(time.Now().UnixMilli()), Member: name})
		pipe.ZRem(ctx, ends, name)
		return nil
	})
	if err != nil {
		return fmt.Errorf("admission: %w", err)
	}
	return nil
}

// KeepSweeping sweeps until ctx ends. Every gateway does it, because any of them
// can be the one that is gone.
func (r *Redis) KeepSweeping(ctx context.Context, logger *slog.Logger) {
	const pause, answer = 15 * time.Second, 10 * time.Second
	failing := false
	for {
		sweep, cancel := context.WithTimeout(ctx, answer)
		closed, err := r.Sweep(sweep)
		cancel()
		if ctx.Err() != nil {
			return
		}
		if closed > 0 {
			logger.Warn("closed the reservations of a lost gateway, with their full estimate", "count", closed)
		}
		if err != nil && !failing {
			logger.Error("some open reservations cannot be closed", "detail", err.Error())
		}
		failing = err != nil
		if closed == mostSwept {
			continue // there may be more
		}
		select {
		case <-ctx.Done():
			return
		case <-time.After(pause):
		}
	}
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
