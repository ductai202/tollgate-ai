// Package distribution keeps the gateway's policy up to date by asking the
// control plane for it. It runs beside the requests and never blocks one.
package distribution

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"math/rand/v2"
	"net/http"
	"net/url"
	"sync/atomic"
	"time"

	"github.com/ductai202/tollgate-ai/gateway/internal/policy"
)

const (
	interval    = 5 * time.Second
	jitter      = time.Second // replicas that start together must not stay together
	pollTimeout = 10 * time.Second
	maxBytes    = 32 << 20
	remindEvery = time.Minute // a problem that lasts is logged again this often
)

// Poller asks for the snapshot and puts it into a store.
type Poller struct {
	url     string
	token   func() (string, error) // read for each poll, so it can be rotated
	options policy.Options
	store   *policy.Store
	secrets func(ref string) (string, error)
	logger  *slog.Logger
	client  *http.Client

	problem atomic.Pointer[string] // of the last poll, nil if it succeeded

	// Used only by the goroutine that runs the poller.
	etag     string
	state    policy.Freshness
	loggedAt time.Time // of the last logged problem, zero after a success
}

// New returns a poller for the control plane at baseURL. Plain HTTP carries the
// token and all key hashes in the open, so it must be allowed explicitly.
func New(baseURL string, allowInsecure bool, token func() (string, error), options policy.Options, store *policy.Store, credentials func(ref string) (string, error), logger *slog.Logger) (*Poller, error) {
	u, err := url.Parse(baseURL)
	if err != nil || u.Host == "" || u.User != nil || (u.Path != "" && u.Path != "/") || u.RawQuery != "" || u.Fragment != "" {
		return nil, errors.New("the control plane URL must be only a scheme and host")
	}
	if u.Scheme != "https" && (u.Scheme != "http" || !allowInsecure) {
		return nil, errors.New("the control plane URL must use https")
	}
	// HTTP/1 only. With HTTP/2, a poll that times out keeps its connection, so one
	// silent connection could block every poll until the policy expires.
	var protocols http.Protocols
	protocols.SetHTTP1(true)
	return &Poller{
		url: u.Scheme + "://" + u.Host + "/internal/v1/snapshot", token: token, options: options, store: store, secrets: credentials, logger: logger,
		state: policy.Missing,
		client: &http.Client{
			Timeout: pollTimeout,
			// No Proxy: an environment variable must not be able to redirect policy.
			Transport: &http.Transport{Protocols: &protocols, TLSHandshakeTimeout: pollTimeout, IdleConnTimeout: 90 * time.Second},
			// A redirect could hand policy over to another host.
			CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
		},
	}, nil
}

// Run polls until ctx ends.
func (p *Poller) Run(ctx context.Context) {
	defer p.client.CloseIdleConnections()
	for {
		err := p.poll(ctx)
		if ctx.Err() != nil {
			return
		}
		p.report(err)
		wait := interval - jitter + rand.N(2*jitter) //nolint:gosec // spreading load needs no secret randomness
		select {
		case <-ctx.Done():
			return
		case <-time.After(wait):
		}
	}
}

// Problem describes why the last poll failed, or returns "" if it did not. A nil
// poller has no problems.
func (p *Poller) Problem() string {
	if p == nil {
		return ""
	}
	if problem := p.problem.Load(); problem != nil {
		return *problem
	}
	return ""
}

func (p *Poller) poll(ctx context.Context) error {
	token, err := p.token()
	if err != nil {
		return fmt.Errorf("read the service token: %w", err)
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, p.url, nil)
	if err != nil {
		return err
	}
	req.Header.Set("Authorization", "Bearer "+token)
	if p.etag != "" {
		req.Header.Set("If-None-Match", p.etag)
	}
	asked := time.Now()
	resp, err := p.client.Do(req)
	if err != nil {
		return err
	}
	defer func() { _ = resp.Body.Close() }()
	current, _, _ := p.store.Status()
	switch {
	case resp.StatusCode == http.StatusNotModified && current != nil:
		p.store.Confirm(current, asked)
		return nil
	case resp.StatusCode != http.StatusOK:
		return fmt.Errorf("the control plane answered with status %d", resp.StatusCode)
	}
	raw, err := io.ReadAll(io.LimitReader(resp.Body, maxBytes+1))
	if err != nil {
		return err
	}
	if len(raw) > maxBytes {
		return fmt.Errorf("the snapshot is larger than %d bytes", maxBytes)
	}
	next, err := policy.Parse(raw, p.options)
	if err != nil {
		return err
	}
	if current != nil {
		if next.Version < current.Version {
			return fmt.Errorf("version %d is older than version %d, which is in force", next.Version, current.Version)
		}
		if next.Version == current.Version && !next.IssuedAt.Equal(current.IssuedAt) {
			return fmt.Errorf("version %d was issued twice with different content", next.Version)
		}
	}
	p.store.Confirm(next, asked)
	p.etag = resp.Header.Get("ETag")
	if current == nil || next.Version != current.Version {
		p.logger.Info("policy in force", "policy_version", next.Version)
		for _, off := range next.Unusable(p.secrets) {
			p.logger.Error("model switched off", "deployment", off.ID, "detail", off.Reason)
		}
	}
	return nil
}

// report logs a problem when it appears and while it lasts, and each change of
// freshness. Problem always has the latest cause. These lines are what an operator's alerts look for.
func (p *Poller) report(err error) {
	snapshot, state, age := p.store.Status()
	if err == nil {
		p.problem.Store(nil)
		p.loggedAt = time.Time{}
	} else {
		problem := err.Error()
		p.problem.Store(&problem)
		if time.Since(p.loggedAt) >= remindEvery {
			p.loggedAt = time.Now()
			p.logger.Error("policy update failed", "detail", problem)
		}
	}
	if state == p.state {
		return
	}
	level := slog.LevelInfo
	if state != policy.Fresh {
		level = slog.LevelError
	}
	p.state = state
	p.logger.Log(context.Background(), level, "policy freshness changed",
		"freshness", string(state), "policy_version", snapshot.Version, "age_seconds", int64(age.Seconds()))
}
