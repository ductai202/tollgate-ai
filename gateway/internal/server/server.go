// Package server is the gateway's HTTP front end and request lifecycle.
package server

import (
	"context"
	"encoding/json/v2"
	"errors"
	"log/slog"
	"net"
	"net/http"
	"sync/atomic"
	"time"

	"go.opentelemetry.io/otel/propagation"
	"go.opentelemetry.io/otel/trace"

	"github.com/ductai202/tollgate-ai/gateway/internal/policy"
)

// Config holds the limits that keep one request from harming others.
type Config struct {
	RequestTimeout      time.Duration // whole request, including streaming
	BodyTimeout         time.Duration // receiving the request body
	ConnectTimeout      time.Duration // reaching the provider
	ProviderIdleTimeout time.Duration // silence from the provider while streaming
	KeepAliveInterval   time.Duration // silence toward the client before a comment
	WriteTimeout        time.Duration // one write to the client
	DrainTimeout        time.Duration // active requests during shutdown
	MaxRequestBytes     int64
	MaxResponseBytes    int64 // non-streaming provider response
	MaxEventBytes       int   // one streaming event
}

// DefaultConfig returns the defaults described in docs/architecture.
func DefaultConfig() Config {
	return Config{
		RequestTimeout:      10 * time.Minute,
		BodyTimeout:         30 * time.Second,
		ConnectTimeout:      3 * time.Second,
		ProviderIdleTimeout: 60 * time.Second,
		KeepAliveInterval:   10 * time.Second,
		WriteTimeout:        30 * time.Second,
		DrainTimeout:        25 * time.Second,
		MaxRequestBytes:     2 << 20,
		MaxResponseBytes:    16 << 20,
		MaxEventBytes:       1 << 20,
	}
}

// Reasons a request is cut short. They travel as context causes.
var (
	errDeadline     = errors.New("request deadline exceeded")
	errProviderIdle = errors.New("provider sent nothing for too long")
	errShutdown     = errors.New("gateway is shutting down")
)

// Server serves the public API.
type Server struct {
	config      Config
	policies    *policy.Store
	credentials Credentials
	logger      *slog.Logger
	tracer      trace.Tracer
	traces      propagation.TextMapPropagator
	upstream    *http.Client
	public      *http.Server
	ready       atomic.Bool
	life        context.Context // cancelled when the drain window ends
	endLife     context.CancelFunc
}

// Credentials returns the provider secret for a credential_ref. Its errors must
// not contain the secret.
type Credentials func(ref string) (string, error)

// New returns a server that enforces the policy in the store. It asks for a
// credential on each call, so a secret can be added or replaced at any time.
func New(config Config, policies *policy.Store, credentials Credentials, logger *slog.Logger, tracers trace.TracerProvider) *Server {
	s := &Server{
		config:      config,
		policies:    policies,
		credentials: credentials,
		logger:      logger,
		tracer:      tracers.Tracer("github.com/ductai202/tollgate-ai/gateway"),
		traces:      propagation.TraceContext{},
		upstream:    newUpstreamClient(config),
	}
	s.life, s.endLife = context.WithCancel(context.Background())
	mux := http.NewServeMux()
	mux.HandleFunc("POST /v1/chat/completions", s.handle("chat.completions", s.chat))
	mux.HandleFunc("GET /v1/models", s.handle("models", s.models))
	mux.HandleFunc("/", s.handle("not_found", s.notFound))
	s.public = &http.Server{
		Handler:           mux,
		ReadHeaderTimeout: 10 * time.Second,
		IdleTimeout:       2 * time.Minute,
		MaxHeaderBytes:    32 << 10,
		ErrorLog:          slog.NewLogLogger(logger.Handler(), slog.LevelWarn),
	}
	s.ready.Store(true)
	return s
}

// Serve accepts connections until Shutdown. It always returns a non-nil error,
// which is http.ErrServerClosed after a normal shutdown.
func (s *Server) Serve(listener net.Listener) error { return s.public.Serve(listener) }

// Shutdown stops accepting connections, gives active requests the drain window,
// then ends the remaining ones with an explicit error.
func (s *Server) Shutdown() {
	s.ready.Store(false)
	drain, cancel := context.WithTimeout(context.Background(), s.config.DrainTimeout)
	defer cancel()
	err := s.public.Shutdown(drain)
	s.endLife()
	if err != nil {
		const farewell = 5 * time.Second // enough to deliver the terminal errors
		final, cancel := context.WithTimeout(context.Background(), farewell)
		defer cancel()
		if err := s.public.Shutdown(final); err != nil {
			s.logger.Error("connections closed without a terminal error", "detail", err.Error())
			_ = s.public.Close()
		}
	}
	s.upstream.CloseIdleConnections()
}

// policyStatus is for operators. It shows what a client must not see.
type policyStatus struct {
	Freshness  policy.Freshness  `json:"freshness"`
	Version    int64             `json:"version,omitzero"`
	AgeSeconds int64             `json:"age_seconds"`
	Problem    string            `json:"problem,omitzero"` // why the last update failed
	Unusable   []policy.Unusable `json:"unusable"`
}

// OpsHandler serves the probes and the state of the policy. It belongs on an
// internal port. problem tells why the last policy update failed.
func (s *Server) OpsHandler(problem func() string) http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("GET /livez", func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(http.StatusOK) })
	mux.HandleFunc("GET /readyz", func(w http.ResponseWriter, _ *http.Request) {
		if !s.ready.Load() || s.policies.Current() == nil {
			w.WriteHeader(http.StatusServiceUnavailable)
		}
	})
	mux.HandleFunc("GET /policy", func(w http.ResponseWriter, _ *http.Request) {
		snapshot, freshness, age := s.policies.Status()
		status := policyStatus{Freshness: freshness, AgeSeconds: int64(age.Seconds()), Problem: problem(), Unusable: []policy.Unusable{}}
		if snapshot != nil {
			status.Version, status.Unusable = snapshot.Version, snapshot.Unusable(s.credentials)
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.MarshalWrite(w, status)
	})
	return mux
}

type modelList struct {
	Object string  `json:"object"`
	Data   []model `json:"data"`
}

type model struct {
	ID      string `json:"id"`
	Object  string `json:"object"`
	Created int64  `json:"created"`
	OwnedBy string `json:"owned_by"`
}

func (s *Server) models(ex *exchange) {
	key, apiErr := ex.authenticate()
	if apiErr != nil {
		ex.fail(outcomeRejected, apiErr)
		return
	}
	list := modelList{Object: "list", Data: []model{}}
	for _, name := range key.Aliases {
		list.Data = append(list.Data, model{ID: name, Object: "model", Created: ex.snapshot.IssuedAt.Unix(), OwnedBy: "tollgate"})
	}
	body, err := json.Marshal(list)
	if err != nil {
		panic(err) // plain strings and integers always marshal
	}
	ex.respond(body)
}

func (s *Server) notFound(ex *exchange) {
	ex.fail(outcomeRejected, errNotFound())
}
