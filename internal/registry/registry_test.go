package registry

import (
	"context"
	"io"
	"log"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/google/go-containerregistry/pkg/name"
	"github.com/google/go-containerregistry/pkg/registry"
	"github.com/google/go-containerregistry/pkg/v1/random"
	"github.com/google/go-containerregistry/pkg/v1/remote"
)

// push puts a random image at ref on the test registry and returns its digest.
func push(t *testing.T, ref string) string {
	t.Helper()
	img, err := random.Image(256, 1)
	if err != nil {
		t.Fatal(err)
	}
	r, err := name.ParseReference(ref)
	if err != nil {
		t.Fatal(err)
	}
	if err := remote.Write(r, img); err != nil {
		t.Fatal(err)
	}
	d, _ := img.Digest()
	return d.String()
}

func TestDigestAndCompare(t *testing.T) {
	srv := httptest.NewServer(registry.New())
	defer srv.Close()
	host := strings.TrimPrefix(srv.URL, "http://")
	ref := host + "/app:latest"
	old := push(t, ref)
	now := time.Now()
	c := NewChecker()
	c.Now = func() time.Time { return now }

	d, err := c.Digest(context.Background(), ref)
	if err != nil || d != old {
		t.Fatalf("digest: %s %v", d, err)
	}
	if Compare(ref, []string{host + "/app@" + old}, d) != StatusCurrent {
		t.Error("same digest not current")
	}
	// The tag moves. The cache still answers the old digest for 6 hours.
	newer := push(t, ref)
	if d, _ := c.Digest(context.Background(), ref); d != old {
		t.Error("cache not used")
	}
	now = now.Add(TTL + time.Minute)
	d, _ = c.Digest(context.Background(), ref)
	if d != newer {
		t.Fatalf("after the TTL: %s", d)
	}
	if Compare(ref, []string{host + "/app@" + old}, d) != StatusAvailable {
		t.Error("old local image not flagged")
	}
	if Compare(ref, nil, d) != StatusLocal || Compare(host+"/app@"+old, []string{host + "/app@" + old}, d) != StatusLocal {
		t.Error("local build or digest pin not treated as local")
	}
	// A digest under another repository name doesn't count.
	if Compare(ref, []string{host + "/other@" + d}, d) != StatusAvailable {
		t.Error("matched another repository's digest")
	}
	// Docker Hub short names compare against their full name.
	if Compare("nginx:latest", []string{"nginx@sha256:aa"}, "sha256:aa") != StatusCurrent {
		t.Error("short name not normalized")
	}
	if _, ok := c.Cached(ref); !ok {
		t.Error("fresh result not cached")
	}
	if _, err := c.Digest(context.Background(), host+"/missing:latest"); err == nil {
		t.Error("missing repo gave a digest")
	}
}

// countingRegistry answers with a registry that counts requests, and fails
// them all while down is set.
func countingRegistry(t *testing.T) (host string, hits *atomic.Int32, down *atomic.Bool) {
	t.Helper()
	hits, down = &atomic.Int32{}, &atomic.Bool{}
	real := registry.New(registry.Logger(log.New(io.Discard, "", 0)))
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits.Add(1)
		if down.Load() {
			http.Error(w, "down", http.StatusInternalServerError)
			return
		}
		real.ServeHTTP(w, r)
	}))
	t.Cleanup(srv.Close)
	return strings.TrimPrefix(srv.URL, "http://"), hits, down
}

// A failure is remembered, but not for the six hours a digest is.
func TestFailureIsRetriedSoon(t *testing.T) {
	host, hits, down := countingRegistry(t)
	ref := host + "/app:latest"
	want := push(t, ref)
	now := time.Now()
	c := NewChecker()
	c.Now = func() time.Time { return now }
	down.Store(true)
	if _, err := c.Digest(context.Background(), ref); err == nil {
		t.Fatal("a registry that is down gave a digest")
	}
	n := hits.Load()
	now = now.Add(errTTL - time.Second)
	if _, err := c.Digest(context.Background(), ref); err == nil || hits.Load() != n {
		t.Errorf("asked again right away (%d requests, %v)", hits.Load()-n, err)
	}
	down.Store(false)
	now = now.Add(2 * time.Second)
	if d, err := c.Digest(context.Background(), ref); err != nil || d != want {
		t.Errorf("after %s: %q %v", errTTL, d, err)
	}
}

// A page load that is cut off says nothing about the registry.
func TestCancelledRequestIsNotCached(t *testing.T) {
	host, _, _ := countingRegistry(t)
	ref := host + "/app:latest"
	want := push(t, ref)
	c := NewChecker()
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if _, err := c.Digest(ctx, ref); err == nil {
		t.Fatal("a cancelled request gave a digest")
	}
	if d, err := c.Digest(context.Background(), ref); err != nil || d != want {
		t.Errorf("next request: %q %v", d, err)
	}
}

// A pull moves the local image past a digest cached before it. The image
// just pulled must not be called out of date for the next six hours.
func TestPullAsksAgain(t *testing.T) {
	host, hits, _ := countingRegistry(t)
	ref, repo := host+"/app:latest", host+"/app@"
	old := push(t, ref)
	c := NewChecker()
	c.Digest(context.Background(), ref, repo+old)
	newer := push(t, ref)
	d, _ := c.Digest(context.Background(), ref, repo+newer)
	if Compare(ref, []string{repo + newer}, d) != StatusCurrent {
		t.Error("the image just pulled is flagged as out of date")
	}
	n := hits.Load()
	c.Digest(context.Background(), ref, repo+newer)
	if hits.Load() != n {
		t.Error("an unchanged local image didn't use the cache")
	}
}
