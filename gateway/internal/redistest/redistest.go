// Package redistest finds the Redis server for tests. The scripts run inside
// Redis, so a replacement in memory would not prove much.
package redistest

import (
	"crypto/rand"
	"net"
	"net/url"
	"os"
	"strings"
	"sync"
	"testing"
	"time"
)

// Address returns the server to test with. Without one, the test is skipped,
// but never in CI.
func Address(t *testing.T) string {
	t.Helper()
	address := os.Getenv("TOLLGATE_TEST_REDIS")
	if address == "" {
		address = "redis://127.0.0.1:16379"
	}
	u, err := url.Parse(address)
	if err != nil {
		t.Fatal(err)
	}
	if !reachable(u.Host) {
		if os.Getenv("CI") != "" {
			t.Fatalf("no Redis at %s", u.Host)
		}
		t.Skipf("no Redis at %s. The gateway README shows how to start one", u.Host)
	}
	return address
}

var (
	once sync.Once
	up   bool
)

// reachable tries for a moment, because a busy machine refuses some connections.
func reachable(host string) bool {
	once.Do(func() {
		for range 10 {
			probe, err := net.DialTimeout("tcp", host, time.Second) //nolint:noctx,gosec // an address the developer sets
			if err == nil {
				_ = probe.Close()
				up = true
				return
			}
			time.Sleep(100 * time.Millisecond)
		}
	})
	return up
}

// ID returns a name that no other test uses, so tests can share one server.
func ID(prefix string) string { return prefix + "_" + strings.ToLower(rand.Text()) }
