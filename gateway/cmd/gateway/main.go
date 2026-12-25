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
	"os"
	"os/signal"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"time"

	"go.opentelemetry.io/otel/exporters/otlp/otlptrace/otlptracehttp"
	"go.opentelemetry.io/otel/sdk/resource"
	sdktrace "go.opentelemetry.io/otel/sdk/trace"
	semconv "go.opentelemetry.io/otel/semconv/v1.37.0"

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
	snapshot, err := loadSnapshot(getenv)
	if err != nil {
		return err
	}
	credentials, err := loadCredentials(getenv("TOLLGATE_CREDENTIALS_DIR"), snapshot)
	if err != nil {
		return err
	}
	tracers, err := newTracerProvider(ctx, getenv)
	if err != nil {
		return err
	}
	defer func() {
		flush, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		if err := tracers.Shutdown(flush); err != nil {
			logger.Warn("traces may be lost", "detail", err.Error())
		}
	}()

	gateway := server.New(server.DefaultConfig(), snapshot, credentials, logger, tracers)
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
	ops := &http.Server{Handler: gateway.OpsHandler(), ReadHeaderTimeout: 5 * time.Second}
	failed := make(chan error, 2)
	go func() { failed <- gateway.Serve(public) }()
	go func() { failed <- ops.Serve(internal) }()
	logger.Info("started", "listen", public.Addr().String(), "ops", internal.Addr().String(), "policy_version", snapshot.Version)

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

func loadSnapshot(getenv func(string) string) (*policy.Snapshot, error) {
	path := getenv("TOLLGATE_SNAPSHOT_FILE")
	if path == "" {
		return nil, errors.New("TOLLGATE_SNAPSHOT_FILE is required")
	}
	options := policy.Options{AllowedHosts: strings.FieldsFunc(getenv("TOLLGATE_PROVIDER_HOSTS"), func(r rune) bool { return r == ',' || r == ' ' })}
	if flag := getenv("TOLLGATE_ALLOW_INSECURE_FAKE"); flag != "" {
		allow, err := strconv.ParseBool(flag)
		if err != nil {
			return nil, errors.New("TOLLGATE_ALLOW_INSECURE_FAKE must be true or false")
		}
		options.AllowInsecureFake = allow
	}
	raw, err := os.ReadFile(path) //nolint:gosec // the operator chooses this path
	if err != nil {
		return nil, err
	}
	return policy.Parse(raw, options)
}

// loadCredentials reads one file per credential_ref. A missing secret stops
// startup, instead of failing every request later. Errors never quote a secret.
func loadCredentials(dir string, snapshot *policy.Snapshot) (map[string]string, error) {
	credentials := map[string]string{}
	for _, deployment := range snapshot.Deployments {
		if !deployment.NeedsCredential() {
			continue
		}
		if dir == "" {
			return nil, fmt.Errorf("deployment %q needs a credential, but TOLLGATE_CREDENTIALS_DIR is not set", deployment.ID)
		}
		raw, err := os.ReadFile(filepath.Join(dir, deployment.CredentialRef)) //nolint:gosec // policy allows only plain names
		if err != nil {
			return nil, fmt.Errorf("credential for deployment %q: %w", deployment.ID, err)
		}
		secret := strings.TrimSpace(string(raw))
		if secret == "" || strings.ContainsFunc(secret, func(r rune) bool { return r <= ' ' || r > '~' }) {
			return nil, fmt.Errorf("credential for deployment %q must be one line of printable characters", deployment.ID)
		}
		credentials[deployment.CredentialRef] = secret
	}
	return credentials, nil
}

// newTracerProvider always creates traces, so logs have trace IDs. It exports
// them only when the standard OTLP endpoint variable is set.
func newTracerProvider(ctx context.Context, getenv func(string) string) (*sdktrace.TracerProvider, error) {
	options := []sdktrace.TracerProviderOption{
		sdktrace.WithResource(resource.NewSchemaless(semconv.ServiceName("tollgate-gateway"))),
	}
	if getenv("OTEL_EXPORTER_OTLP_ENDPOINT") != "" {
		exporter, err := otlptracehttp.New(ctx)
		if err != nil {
			return nil, err
		}
		options = append(options, sdktrace.WithBatcher(exporter))
	}
	return sdktrace.NewTracerProvider(options...), nil
}

func valueOr(value, fallback string) string {
	if value == "" {
		return fallback
	}
	return value
}
