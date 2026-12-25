package distribution

import (
	"bytes"
	"context"
	"crypto/tls"
	"crypto/x509"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/ductai202/tollgate-ai/gateway/internal/policy"
)

// controlPlane answers the poller without a network, so the tests can use a fake clock.
type controlPlane struct {
	mu         sync.Mutex // the poller reads while a test changes the answer
	body, etag string
	status     int
	down       bool
	delay      time.Duration
	requests   []*http.Request
}

func (c *controlPlane) RoundTrip(r *http.Request) (*http.Response, error) {
	time.Sleep(c.delay)
	c.mu.Lock()
	defer c.mu.Unlock()
	c.requests = append(c.requests, r)
	if c.down {
		return nil, errors.New("connection refused")
	}
	resp := &http.Response{StatusCode: http.StatusOK, Header: http.Header{"Etag": {c.etag}, "Location": {"https://other.example.com/"}}, Body: io.NopCloser(strings.NewReader(c.body)), Request: r}
	switch {
	case c.status != 0:
		resp.StatusCode = c.status
	case c.etag != "" && r.Header.Get("If-None-Match") == c.etag:
		resp.StatusCode, resp.Body = http.StatusNotModified, http.NoBody
	}
	return resp, nil
}

func (c *controlPlane) change(change func()) {
	c.mu.Lock()
	defer c.mu.Unlock()
	change()
}

type fixture struct {
	*controlPlane
	poller *Poller
	store  *policy.Store
	logs   *bytes.Buffer
	secret error
}

func setup(t *testing.T) *fixture {
	t.Helper()
	f := &fixture{controlPlane: &controlPlane{}, store: &policy.Store{}, logs: &bytes.Buffer{}}
	options := policy.Options{AllowedHosts: []string{"127.0.0.1:9090"}, AllowInsecureFake: true}
	poller, err := New("https://control.example.com", false, func() (string, error) { return "canary-token", nil }, options, f.store,
		func(string) (string, error) { return "", f.secret }, slog.New(slog.NewTextHandler(f.logs, nil)))
	if err != nil {
		t.Fatal(err)
	}
	poller.client.Transport = f.controlPlane
	f.poller = poller
	f.publish(t, 1)
	return f
}

func (f *fixture) publish(t *testing.T, version int) {
	t.Helper()
	raw, err := os.ReadFile("../../../contracts/snapshot/examples/development.json")
	if err != nil {
		t.Fatal(err)
	}
	f.body = strings.Replace(string(raw), `"version": 1,`, `"version": `+string(rune('0'+version))+`,`, 1)
	f.etag = `"` + string(rune('0'+version)) + `"`
}

// run starts the poller and waits for its first poll.
func (f *fixture) run(t *testing.T) {
	t.Helper()
	ctx, stop := context.WithCancel(t.Context())
	t.Cleanup(stop)
	go f.poller.Run(ctx)
	synctest.Wait()
}

func after(d time.Duration) {
	time.Sleep(d)
	synctest.Wait()
}

func (f *fixture) expect(t *testing.T, version int64, freshness policy.Freshness) {
	t.Helper()
	held, state, age := f.store.Status()
	var got int64
	if held != nil {
		got = held.Version
	}
	if got != version || state != freshness {
		t.Errorf("version %d is %s after %s, want version %d and %s", got, state, age, version, freshness)
	}
	usable := freshness == policy.Fresh || freshness == policy.Stale
	if (f.store.Current() != nil) != usable {
		t.Errorf("usable = %v while %s", !usable, freshness)
	}
}

// Covers INV-09.
func TestFreshnessDuringAnOutage(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		f := setup(t)
		f.expect(t, 0, policy.Missing)
		f.run(t)
		f.expect(t, 1, policy.Fresh)
		after(time.Hour) // "not modified" answers keep it fresh
		f.expect(t, 1, policy.Fresh)

		f.change(func() { f.down = true })
		after(20 * time.Second)
		f.expect(t, 1, policy.Fresh)
		after(20 * time.Second)
		f.expect(t, 1, policy.Stale)
		after(14 * time.Minute)
		f.expect(t, 1, policy.Stale)
		after(time.Minute)
		f.expect(t, 1, policy.Expired)

		f.change(func() { f.down = false })
		after(7 * time.Second)
		f.expect(t, 1, policy.Fresh)
		for _, want := range []string{"freshness=stale", "freshness=expired", "connection refused"} {
			if !strings.Contains(f.logs.String(), want) {
				t.Errorf("no log line with %q", want)
			}
		}
		if lines := strings.Count(f.logs.String(), "policy update failed"); lines < 14 || lines > 17 {
			t.Errorf("%d reminders in 16 minutes, want about one per minute", lines)
		}
		if f.poller.Problem() != "" {
			t.Errorf("problem after recovery = %q", f.poller.Problem())
		}
	})
}

func TestTheExactLimits(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		f := setup(t)
		if err := f.poller.poll(t.Context()); err != nil {
			t.Fatal(err)
		}
		after(policy.FreshFor)
		f.expect(t, 1, policy.Fresh)
		after(1)
		f.expect(t, 1, policy.Stale)
		after(policy.ServeFor - policy.FreshFor - 1)
		f.expect(t, 1, policy.Stale)
		after(1)
		f.expect(t, 1, policy.Expired)
	})
}

// A slow answer must not look fresher than it is.
func TestAgeCountsFromTheQuestion(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		f := setup(t)
		f.delay = 8 * time.Second
		for range 2 { // a new version, then "not modified"
			if err := f.poller.poll(t.Context()); err != nil {
				t.Fatal(err)
			}
			if _, _, age := f.store.Status(); age != f.delay {
				t.Errorf("age = %s, want %s", age, f.delay)
			}
		}
	})
}

func TestGivesUpOnAControlPlaneThatNeverAnswers(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		f := setup(t)
		f.poller.client.Transport = roundTrip(func(r *http.Request) (*http.Response, error) {
			select {
			case <-r.Context().Done():
				return nil, r.Context().Err()
			case <-time.After(time.Hour):
				return nil, errors.New("waited an hour")
			}
		})
		started := time.Now()
		if err := f.poller.poll(t.Context()); err == nil || time.Since(started) != pollTimeout {
			t.Errorf("error = %v after %s", err, time.Since(started))
		}
	})
}

// A poll that times out must also give up its connection.
func TestAConnectionThatWentSilentIsReplaced(t *testing.T) {
	doc, err := os.ReadFile("../../../contracts/snapshot/examples/development.json")
	if err != nil {
		t.Fatal(err)
	}
	var silent atomic.Value // the address of the client whose connection is dead
	silent.Store("")
	backend := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if silent.CompareAndSwap("next", r.RemoteAddr) || silent.Load() == r.RemoteAddr {
			<-r.Context().Done()
			return
		}
		_, _ = w.Write(doc)
	}))
	backend.EnableHTTP2 = true
	backend.StartTLS()
	defer backend.Close()

	options := policy.Options{AllowedHosts: []string{"127.0.0.1:9090"}, AllowInsecureFake: true}
	poller, err := New(backend.URL, false, func() (string, error) { return "t", nil }, options, &policy.Store{}, nil, slog.New(slog.DiscardHandler))
	if err != nil {
		t.Fatal(err)
	}
	transport, ok := poller.client.Transport.(*http.Transport)
	if !ok || transport.Proxy != nil {
		t.Fatal("policy must not travel through a proxy")
	}
	roots := x509.NewCertPool()
	roots.AddCert(backend.Certificate())
	transport.TLSClientConfig = &tls.Config{RootCAs: roots, MinVersion: tls.VersionTLS12}
	if err := poller.poll(t.Context()); err != nil {
		t.Fatal(err)
	}
	poller.client.Timeout = 300 * time.Millisecond
	silent.Store("next")
	if err := poller.poll(t.Context()); err == nil {
		t.Fatal("the silent connection answered")
	}
	poller.client.Timeout = 5 * time.Second
	if err := poller.poll(t.Context()); err != nil {
		t.Errorf("the next poll used the silent connection again: %v", err)
	}
}

// Network errors name a new local port each time, and must still not fill the log.
func TestAProblemThatLastsIsNotLoggedEachTime(t *testing.T) {
	f := setup(t)
	for i := range 5 {
		f.poller.report(fmt.Errorf("read tcp 10.0.0.5:%d: connection reset", 50000+i))
	}
	if lines := strings.Count(f.logs.String(), "policy update failed"); lines != 1 {
		t.Errorf("%d lines", lines)
	}
}

// Covers FS-18, INV-03, and INV-13.
func TestKeepsThePolicyInForceWhenAnUpdateIsRefused(t *testing.T) {
	tests := map[string]struct {
		change func(*fixture)
		want   string
	}{
		"not JSON":         {func(f *fixture) { f.body = "<html>" }, "decode"},
		"cut off":          {func(f *fixture) { f.body = f.body[:len(f.body)/2] }, "decode"},
		"unknown field":    {func(f *fixture) { f.body = strings.Replace(f.body, "{", `{"surprise": 1,`, 1) }, "surprise"},
		"older":            {func(f *fixture) { f.publish(t, 1) }, "older"},
		"issued twice":     {func(f *fixture) { f.body = strings.Replace(f.body, `"issued_at": "20`, `"issued_at": "19`, 1) }, "twice"},
		"too large":        {func(f *fixture) { f.body = strings.Repeat(" ", maxBytes+1) }, "larger"},
		"wrong token":      {func(f *fixture) { f.status = http.StatusUnauthorized }, "401"},
		"redirect":         {func(f *fixture) { f.status = http.StatusFound }, "302"},
		"server error":     {func(f *fixture) { f.status = http.StatusInternalServerError }, "500"},
		"unreadable token": {func(f *fixture) { f.poller.token = func() (string, error) { return "", errors.New("no such file") } }, "service token"},
	}
	for name, test := range tests {
		t.Run(name, func(t *testing.T) {
			f := setup(t)
			f.publish(t, 2)
			if err := f.poller.poll(t.Context()); err != nil {
				t.Fatal(err)
			}
			held := f.store.Current()
			f.etag = `"other"`
			test.change(f)
			asked := len(f.requests)
			err := f.poller.poll(t.Context())
			if len(f.requests) > asked+1 {
				t.Error("it asked another host")
			}
			if err == nil || !strings.Contains(err.Error(), test.want) {
				t.Errorf("error = %v, want one about %q", err, test.want)
			}
			if f.store.Current() != held {
				t.Error("the policy in force was replaced")
			}
			f.poller.report(err)
			if !strings.Contains(f.poller.Problem(), test.want) || !strings.Contains(f.logs.String(), test.want) {
				t.Error("the operator cannot see the reason")
			}
			if strings.Contains(f.logs.String(), "canary") {
				t.Error("a secret is in the log")
			}
		})
	}
}

// A refused update must not renew the old policy: it may contain a revocation.
func TestRefusedUpdatesLetThePolicyExpire(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		f := setup(t)
		f.run(t)
		f.change(func() { f.body, f.etag = "{}", `"2"` })
		after(policy.ServeFor + time.Minute)
		f.expect(t, 1, policy.Expired)
		f.change(func() { f.publish(t, 2) })
		after(7 * time.Second)
		f.expect(t, 2, policy.Fresh)
	})
}

func TestAnUnexpectedNotModifiedIsNotPolicy(t *testing.T) {
	f := setup(t)
	f.status = http.StatusNotModified
	if err := f.poller.poll(t.Context()); err == nil || f.store.Current() != nil {
		t.Errorf("error = %v, policy = %v", err, f.store.Current())
	}
}

func TestAsksWithTheTokenAndTheLastVersion(t *testing.T) {
	f := setup(t)
	for range 2 {
		if err := f.poller.poll(t.Context()); err != nil {
			t.Fatal(err)
		}
	}
	first, second := f.requests[0], f.requests[1]
	if first.URL.String() != "https://control.example.com/internal/v1/snapshot" || first.Header.Get("Authorization") != "Bearer canary-token" {
		t.Errorf("request = %s %v", first.URL, first.Header)
	}
	if first.Header.Get("If-None-Match") != "" || second.Header.Get("If-None-Match") != `"1"` {
		t.Errorf("If-None-Match = %q, then %q", first.Header.Get("If-None-Match"), second.Header.Get("If-None-Match"))
	}
}

func TestReplicasSpreadTheirPolls(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		f := setup(t)
		var times []time.Duration
		started := time.Now()
		transport := f.controlPlane
		f.poller.client.Transport = roundTrip(func(r *http.Request) (*http.Response, error) {
			times = append(times, time.Since(started))
			return transport.RoundTrip(r)
		})
		f.run(t)
		after(10 * time.Minute)
		different := map[time.Duration]bool{}
		for i := 1; i < len(times); i++ {
			wait := times[i] - times[i-1]
			if wait < interval-jitter || wait > interval+jitter {
				t.Fatalf("waited %s", wait)
			}
			different[wait] = true
		}
		if len(different) < 50 {
			t.Errorf("only %d different waits in %d polls", len(different), len(times))
		}
	})
}

type roundTrip func(*http.Request) (*http.Response, error)

func (f roundTrip) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

func TestReportsModelsThatAreSwitchedOff(t *testing.T) {
	f := setup(t)
	f.poller.options.AllowedHosts = nil
	if err := f.poller.poll(t.Context()); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(f.logs.String(), "model switched off") || !strings.Contains(f.logs.String(), "allowlist") {
		t.Errorf("logs = %s", f.logs)
	}
	f.expect(t, 1, policy.Fresh)
}

func TestNewRefusesUnsafeAddresses(t *testing.T) {
	for address, insecure := range map[string]bool{
		"http://control.example.com": false, "ftp://control.example.com": true, "control.example.com": true, "": true,
		"https://user@control.example.com": false, "https://control.example.com/path": false, "https://control.example.com?x=1": false,
	} {
		if _, err := New(address, insecure, nil, policy.Options{}, nil, nil, nil); err == nil {
			t.Errorf("%q was accepted", address)
		}
	}
	if _, err := New("http://control:8080/", true, nil, policy.Options{}, nil, nil, nil); err != nil {
		t.Errorf("allowed plain http: %v", err)
	}
}
