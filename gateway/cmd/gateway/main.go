// Command gateway runs the Tollgate AI data plane.
package main

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/http/pprof"
	"os"
	"os/signal"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"time"

	"github.com/ductai202/tollgate-ai/gateway/internal/admission"
	"github.com/ductai202/tollgate-ai/gateway/internal/distribution"
	"github.com/ductai202/tollgate-ai/gateway/internal/policy"
	"github.com/ductai202/tollgate-ai/gateway/internal/server"
)

func main() {
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	if err := run(ctx, os.Getenv, os.Stdout); err != nil {
		fmt.Fprintln(os.Stderr, "gateway:", err)
		os.Exit(1)
	}
}

func run(ctx context.Context, getenv func(string) string, output io.Writer) error {
	logger := slog.New(slog.NewJSONHandler(output, nil))
	credentials := credentialsIn(getenv("TOLLGATE_CREDENTIALS_DIR"))
	limits, err := counters(getenv)
	if err != nil {
		return err
	}
	var gate server.Gate // stays nil without Redis. A nil *admission.Redis in it would not be nil
	if limits != nil {
		gate = limits
		sweeping, stopSweeping := context.WithCancel(context.Background())
		swept := make(chan struct{})
		go func() { defer close(swept); limits.KeepSweeping(sweeping, logger) }()
		defer func() {
			stopSweeping()
			<-swept
			_ = limits.Disconnect()
		}()
	}
	store, poller, err := policySource(getenv, credentials, gate != nil, logger)
	if err != nil {
		return err
	}
	sending, err := newTelemetry(ctx, getenv, logger)
	if err != nil {
		return err
	}
	defer func() {
		flush, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		if err := sending.shutdown(flush); err != nil {
			logger.Warn("telemetry may be lost", "detail", err.Error())
		}
	}()

	closeProfiles, err := serveProfiles(ctx, getenv("TOLLGATE_PPROF_LISTEN"), logger)
	if err != nil {
		return err
	}
	defer closeProfiles()

	gateway := server.New(server.DefaultConfig(), store, credentials, gate, logger, sending.traces, sending.metrics)
	var listen net.ListenConfig
	public, err := listen.Listen(ctx, "tcp", valueOr(getenv("TOLLGATE_LISTEN"), ":8080"))
	if err != nil {
		return err
	}
	internal, err := listen.Listen(ctx, "tcp", valueOr(getenv("TOLLGATE_OPS_LISTEN"), ":8081"))
	if err != nil {
		_ = public.Close()
		return err
	}
	if poller != nil {
		polling, stopPolling := context.WithCancel(context.Background()) // requests that drain do not need it
		defer stopPolling()
		go poller.Run(polling)
	}
	ops := &http.Server{Handler: gateway.OpsHandler(poller.Problem), ReadHeaderTimeout: 5 * time.Second}
	failed := make(chan error, 2)
	go func() { failed <- gateway.Serve(public) }()
	go func() { failed <- ops.Serve(internal) }()
	logger.Info("started", "listen", public.Addr().String(), "ops", internal.Addr().String())

	select {
	case err = <-failed:
	case <-ctx.Done():
		logger.Info("stopping")
	}
	gateway.Shutdown()
	_ = ops.Close() // last, so probes keep answering while requests drain
	if errors.Is(err, http.ErrServerClosed) {
		return nil
	}
	return err
}

// serveProfiles shows memory and CPU profiles, for load tests. They can hold prompts
// and keys, so without an address nothing is served.
func serveProfiles(ctx context.Context, address string, logger *slog.Logger) (stop func(), err error) {
	if address == "" {
		return func() {}, nil
	}
	var listen net.ListenConfig
	listener, err := listen.Listen(ctx, "tcp", address)
	if err != nil {
		return nil, fmt.Errorf("TOLLGATE_PPROF_LISTEN: %w", err)
	}
	mux := http.NewServeMux()
	mux.HandleFunc("GET /debug/pprof/", pprof.Index)
	mux.HandleFunc("GET /debug/pprof/profile", pprof.Profile)
	profiles := &http.Server{Handler: mux, ReadHeaderTimeout: 5 * time.Second}
	go func() { _ = profiles.Serve(listener) }()
	logger.Warn("profiles are served, and can hold prompts and keys", "address", listener.Addr().String())
	return func() { _ = profiles.Close() }, nil
}

// counters connects to the limits that all gateways share. The result is nil
// without Redis, which only works with a snapshot file that has no limits.
func counters(getenv func(string) string) (*admission.Redis, error) {
	address := getenv("TOLLGATE_REDIS_URL")
	if address == "" {
		return nil, nil
	}
	options, err := counterOptions(getenv)
	if err != nil {
		return nil, err
	}
	limits, err := admission.Connect(address, options)
	if err != nil {
		return nil, fmt.Errorf("TOLLGATE_REDIS_URL: %w", err)
	}
	return limits, nil
}

func counterOptions(getenv func(string) string) (admission.Options, error) {
	var options admission.Options
	var err error
	if options.Insecure, err = flag(getenv, "TOLLGATE_ALLOW_INSECURE_REDIS"); err != nil {
		return options, err
	}
	if path := getenv("TOLLGATE_REDIS_PASSWORD_FILE"); path != "" {
		options.Password = func() (string, error) { return readSecret(path) }
		if _, err := options.Password(); err != nil {
			return options, fmt.Errorf("TOLLGATE_REDIS_PASSWORD_FILE: %w", err)
		}
	}
	// Only a control plane rebuilds the counters, and reads the usage events.
	options.Rebuilt = getenv("TOLLGATE_CONTROL_PLANE_URL") != ""
	options.NoLedger = !options.Rebuilt
	const margin = time.Minute // for closing a reservation after the request
	options.Lease = server.DefaultConfig().RequestTimeout + margin
	return options, nil
}

// policySource gives the gateway its policy: from a control plane, or from one
// file that never changes. The poller is nil for a file.
func policySource(getenv func(string) string, credentials server.Credentials, limits bool, logger *slog.Logger) (*policy.Store, *distribution.Poller, error) {
	options := policy.Options{EnforceLimits: limits, AllowedHosts: strings.FieldsFunc(getenv("TOLLGATE_PROVIDER_HOSTS"), func(r rune) bool { return r == ',' || r == ' ' })}
	var err error
	if options.AllowInsecureFake, err = flag(getenv, "TOLLGATE_ALLOW_INSECURE_FAKE"); err != nil {
		return nil, nil, err
	}
	insecure, err := flag(getenv, "TOLLGATE_ALLOW_INSECURE_CONTROL_PLANE")
	if err != nil {
		return nil, nil, err
	}
	file, address := getenv("TOLLGATE_SNAPSHOT_FILE"), getenv("TOLLGATE_CONTROL_PLANE_URL")
	if (file == "") == (address == "") {
		return nil, nil, errors.New("set either TOLLGATE_CONTROL_PLANE_URL or TOLLGATE_SNAPSHOT_FILE")
	}
	if file != "" {
		snapshot, err := loadSnapshot(file, options, credentials)
		if err != nil {
			return nil, nil, err
		}
		return policy.Fixed(snapshot), nil, nil
	}

	if !limits {
		return nil, nil, errors.New("TOLLGATE_REDIS_URL is required with a control plane")
	}
	path := getenv("TOLLGATE_CONTROL_PLANE_TOKEN_FILE")
	token := func() (string, error) { return readSecret(path) }
	if _, err := token(); err != nil {
		return nil, nil, fmt.Errorf("TOLLGATE_CONTROL_PLANE_TOKEN_FILE: %w", err)
	}
	store := &policy.Store{}
	poller, err := distribution.New(address, insecure, token, options, store, credentials, logger)
	return store, poller, err
}

// loadSnapshot is stricter than polling. A file is a fixed setup, so a model
// that cannot work stops startup instead of failing every request later.
func loadSnapshot(path string, options policy.Options, credentials server.Credentials) (*policy.Snapshot, error) {
	raw, err := os.ReadFile(path) //nolint:gosec // the operator chooses this path
	if err != nil {
		return nil, err
	}
	snapshot, err := policy.Parse(raw, options)
	if err != nil {
		return nil, err
	}
	if off := snapshot.Unusable(credentials); len(off) > 0 {
		return nil, fmt.Errorf("deployment %q: %s", off[0].ID, off[0].Reason)
	}
	return snapshot, nil
}

func flag(getenv func(string) string, name string) (bool, error) {
	value := getenv(name)
	if value == "" {
		return false, nil
	}
	set, err := strconv.ParseBool(value)
	if err != nil {
		return false, fmt.Errorf("%s must be true or false", name)
	}
	return set, nil
}

// credentialsIn reads one file per credential_ref, each time it is needed.
func credentialsIn(dir string) server.Credentials {
	return func(ref string) (string, error) {
		if dir == "" {
			return "", errors.New("a credential is needed, but TOLLGATE_CREDENTIALS_DIR is not set")
		}
		return readSecret(filepath.Join(dir, ref)) // policy allows only plain names
	}
}

// readSecret never quotes the content in an error.
func readSecret(path string) (string, error) {
	raw, err := os.ReadFile(path) //nolint:gosec // the operator chooses the directory
	if err != nil {
		return "", err
	}
	secret := strings.TrimSpace(string(raw))
	if secret == "" || strings.ContainsFunc(secret, func(r rune) bool { return r <= ' ' || r > '~' }) {
		return "", fmt.Errorf("%s must be one line of printable characters", path)
	}
	return secret, nil
}

func valueOr(value, fallback string) string {
	if value == "" {
		return fallback
	}
	return value
}
