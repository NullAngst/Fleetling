// Package registry asks image registries for the current digest of a tag,
// so Fleetling can tell when a stack's image has an update. It uses
// github.com/google/go-containerregistry for the request and the token
// handshake. Anonymous only: private registries are out of scope.
//
// Results are cached for six hours, so opening a stack page doesn't hit
// Docker Hub's pull-rate limit. A HEAD request for a manifest doesn't
// count against that limit anyway.
package registry

import (
	"context"
	"errors"
	"net/http"
	"strings"
	"sync"
	"time"

	"github.com/google/go-containerregistry/pkg/authn"
	"github.com/google/go-containerregistry/pkg/name"
	"github.com/google/go-containerregistry/pkg/v1/remote"
)

// TTL is how long a remote digest is trusted.
const TTL = 6 * time.Hour

// errTTL is how long a failed request is remembered. Long enough that a
// registry that is down isn't asked on every page load, short enough that
// a network blip doesn't leave an image "unknown" for the rest of the day.
const errTTL = 10 * time.Minute

type entry struct {
	digest string
	err    error
	at     time.Time
	local  string // the local digests this was asked for
}

func (e entry) fresh(now time.Time) bool {
	ttl := TTL
	if e.err != nil {
		ttl = errTTL
	}
	return now.Sub(e.at) < ttl
}

// Checker caches remote digests by reference.
type Checker struct {
	Transport http.RoundTripper // nil uses the default, which honors HTTPS_PROXY
	Now       func() time.Time

	mu    sync.Mutex
	cache map[string]entry
}

// NewChecker returns a checker with an empty cache.
func NewChecker() *Checker { return &Checker{cache: map[string]entry{}} }

func (c *Checker) now() time.Time {
	if c.Now != nil {
		return c.Now()
	}
	return time.Now()
}

// Digest returns the registry's manifest digest for ref, from the cache
// when it is fresh. Errors are cached too, for a shorter time.
//
// local is the local image's RepoDigests. When those changed since the
// last request, the image was pulled again in between, and a cached digest
// from before that pull would call the image just pulled out of date.
func (c *Checker) Digest(ctx context.Context, ref string, local ...string) (string, error) {
	have := strings.Join(local, " ")
	c.mu.Lock()
	if e, ok := c.cache[ref]; ok && e.fresh(c.now()) && e.local == have {
		c.mu.Unlock()
		return e.digest, e.err
	}
	c.mu.Unlock()

	digest, err := c.head(ctx, ref)
	if err != nil && errors.Is(ctx.Err(), context.Canceled) {
		// The browser left before the registry answered. That says nothing
		// about the registry, so the next page load asks again.
		return "", err
	}
	c.mu.Lock()
	c.cache[ref] = entry{digest: digest, err: err, at: c.now(), local: have}
	c.mu.Unlock()
	return digest, err
}

// Cached returns a cached result without asking the registry. ok is false
// when there is nothing fresh.
func (c *Checker) Cached(ref string) (digest string, ok bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	e, found := c.cache[ref]
	if !found || e.err != nil || c.now().Sub(e.at) >= TTL {
		return "", false
	}
	return e.digest, true
}

func (c *Checker) head(ctx context.Context, ref string) (string, error) {
	r, err := name.ParseReference(ref)
	if err != nil {
		return "", err
	}
	ctx, cancel := context.WithTimeout(ctx, 15*time.Second)
	defer cancel()
	opts := []remote.Option{remote.WithContext(ctx), remote.WithAuth(authn.Anonymous)}
	if c.Transport != nil {
		opts = append(opts, remote.WithTransport(c.Transport))
	}
	desc, err := remote.Head(r, opts...)
	if err != nil {
		return "", err
	}
	return desc.Digest.String(), nil
}

// Status is the update state of one image.
type Status string

const (
	StatusCurrent   Status = "current"   // the local image is what the tag points at
	StatusAvailable Status = "available" // the tag points at something newer
	StatusLocal     Status = "local"     // built here or pinned by digest; nothing to compare
	StatusUnknown   Status = "unknown"   // the registry didn't answer
)

// Compare checks a local image's RepoDigests against the remote digest of
// ref. RepoDigests hold "repo@sha256:..." for every digest the image was
// pulled as; Docker records the index digest for multi-arch tags, which
// is what a HEAD on the tag returns.
func Compare(ref string, repoDigests []string, remoteDigest string) Status {
	r, err := name.ParseReference(ref)
	if err != nil {
		return StatusUnknown
	}
	if _, ok := r.(name.Digest); ok {
		return StatusLocal // pinned by digest: it never moves
	}
	if len(repoDigests) == 0 {
		return StatusLocal
	}
	repo := r.Context().Name()
	for _, rd := range repoDigests {
		n, d, ok := strings.Cut(rd, "@")
		if !ok {
			continue
		}
		local, err := name.NewRepository(n)
		if err != nil || local.Name() != repo {
			continue
		}
		if d == remoteDigest {
			return StatusCurrent
		}
	}
	return StatusAvailable
}
