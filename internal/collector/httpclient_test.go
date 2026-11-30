package collector

import (
	"crypto/tls"
	"errors"
	"testing"
)

// ---------------------------------------------------------------- #16

func okBuild(calls *int) func() (*tls.Config, error) {
	return func() (*tls.Config, error) { *calls++; return &tls.Config{}, nil }
}

// A hit must not run the build callback: assembling a cert pool is the expensive
// part, and the first version of this cache did it before consulting the entry.
func TestClientCacheDoesNotBuildOnHit(t *testing.T) {
	c := NewClientCache()
	calls := 0

	first, err := c.Get("ns/c1", "rev-a", Pooled, okBuild(&calls))
	if err != nil {
		t.Fatal(err)
	}
	second, err := c.Get("ns/c1", "rev-a", Pooled, okBuild(&calls))
	if err != nil {
		t.Fatal(err)
	}
	if first != second {
		t.Error("a second call with the same revision returned a different client")
	}
	if calls != 1 {
		t.Errorf("build ran %d times, want once", calls)
	}

	other, err := c.Get("ns/c2", "rev-a", Pooled, okBuild(&calls))
	if err != nil {
		t.Fatal(err)
	}
	if other == first {
		t.Error("two clusters share one client")
	}
}

// A changed trust pool has to rebuild, or a rotated CA would never apply.
func TestClientCacheRebuildsWhenRevisionChanges(t *testing.T) {
	c := NewClientCache()
	calls := 0

	first, _ := c.Get("ns/c1", "rev-a", Pooled, okBuild(&calls))
	rotated, _ := c.Get("ns/c1", "rev-b", Pooled, okBuild(&calls))
	if rotated == first {
		t.Fatal("a changed revision reused the old client")
	}
	if calls != 2 {
		t.Errorf("build ran %d times, want twice", calls)
	}
	if len(c.entries) != 1 {
		t.Errorf("entries = %d, want the old one replaced", len(c.entries))
	}
}

func TestClientCacheBuildError(t *testing.T) {
	c := NewClientCache()
	_, err := c.Get("ns/c1", "rev", Pooled, func() (*tls.Config, error) {
		return nil, errBuild
	})
	if err == nil {
		t.Fatal("expected the build error to surface")
	}
	if len(c.entries) != 0 {
		t.Error("a failed build was cached")
	}
}

var errBuild = errors.New("bad CA")

func TestClientCacheEvict(t *testing.T) {
	c := NewClientCache()
	calls := 0
	_, _ = c.Get("ns/c1", "rev", Pooled, okBuild(&calls))
	c.Evict("ns/c1")
	if len(c.entries) != 0 {
		t.Fatal("evict left the entry behind")
	}
	c.Evict("ns/missing")

	var nilCache *ClientCache
	got, err := nilCache.Get("k", "rev", Pooled, okBuild(&calls))
	if err != nil || got == nil {
		t.Fatalf("nil cache: client=%v err=%v", got, err)
	}
	nilCache.Evict("k")
}

// The transport must carry an idle timeout: a hand-built one defaults to none, which
// is what let discarded transports pin connections for the life of the process.
func TestClientTransportBoundsIdleConnections(t *testing.T) {
	client, transport := newTLSClient(&tls.Config{}, Pooled)
	if transport.IdleConnTimeout == 0 {
		t.Error("transport has no idle timeout")
	}
	if client.Timeout != applyRequestTimeout {
		t.Errorf("client timeout = %v", client.Timeout)
	}
	if transport.DisableKeepAlives {
		t.Error("the apply path wants keep-alive; without it every apply re-handshakes")
	}

	// The streaming client is cached like any other, but must never hand a pooled
	// connection to a stream that lasts minutes: doing so dropped the SSE stream,
	// which invalidated the ApplyCache, which re-applied, which reloaded the
	// target's subscription.
	streaming, streamingTransport := newTLSClient(&tls.Config{}, Streaming)
	if streaming.Timeout != 0 {
		t.Errorf("streaming client timeout = %v, want none", streaming.Timeout)
	}
	if !streamingTransport.DisableKeepAlives {
		t.Error("the streaming transport reuses pooled connections")
	}
}
