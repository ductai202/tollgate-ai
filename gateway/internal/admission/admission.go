// Package admission decides whether a request may start. The counters are in
// Redis and are changed by scripts, so all gateways share one set of limits.
package admission

import (
	"context"
	_ "embed"
	"errors"
	"fmt"
	"net"
	"net/url"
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
)

// mostTokens keeps the scripts inside the whole numbers that Lua can hold.
const mostTokens = 1e10

var (
	//go:embed admit.lua
	admitSource string
	//go:embed close.lua
	closeSource string

	admitScript = redis.NewScript(admitSource)
	closeScript = redis.NewScript(closeSource)
)

// ErrNotAsked means that Redis never received the question, so nothing was reserved.
var ErrNotAsked = errors.New("admission: Redis cannot be reached")

// Request is one attempt to call a provider.
type Request struct {
	ID     string
	Scopes []policy.Limit // every scope the request counts against, with or without limits
	Tokens int64          // estimated
}

// Decision is the answer to a request. An empty reason means admitted.
type Decision struct {
	Refused Reason
	// RetryAfter is when a retry can succeed. Zero means that waiting cannot help.
	RetryAfter time.Duration
}

// Estimate gives the tokens to reserve before the real number is known.
func Estimate(requestBytes int, maxOutput int64) int64 {
	const bytesPerToken = 3
	return int64(requestBytes+bytesPerToken-1)/bytesPerToken + min(maxOutput, mostTokens)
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
	keys, args := arguments(request, min(request.Tokens, mostTokens), r.lease)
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

// Close ends a reservation with the tokens that were really used. A negative
// number keeps the estimate. Closing twice, or without a reservation, does nothing.
func (r *Redis) Close(ctx context.Context, request Request, used int64) error {
	keys, args := arguments(request, min(used, mostTokens), r.lease)
	if err := closeScript.Run(ctx, r.client, keys, args...).Err(); err != nil {
		return fmt.Errorf("admission: %w", err)
	}
	return nil
}

// Disconnect closes all connections.
func (r *Redis) Disconnect() error { return r.client.Close() }

func arguments(request Request, tokens int64, lease time.Duration) ([]string, []any) {
	keys := []string{"reservation:" + request.ID, "closed:" + request.ID}
	args := []any{request.ID, tokens, lease.Milliseconds()}
	for _, s := range request.Scopes {
		name := s.Scope + ":" + s.ID
		keys = append(keys, "revoked:"+name, "inflight:"+name, "rate:"+name, "tokens:"+name)
		burst := s.Burst
		if burst == nil {
			burst = s.RPM
		}
		args = append(args, orNone(s.Concurrency), orNone(s.RPM), orNone(burst), orNone(s.TPM))
	}
	return keys, args
}

func orNone(limit *int64) int64 {
	if limit == nil {
		return -1
	}
	return *limit
}
