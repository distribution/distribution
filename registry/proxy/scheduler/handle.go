package scheduler

import (
	"context"
	"errors"
	"time"

	"github.com/distribution/distribution/v3"
	"github.com/distribution/distribution/v3/registry/storage"
	"github.com/distribution/distribution/v3/registry/storage/cache"
	"github.com/opencontainers/go-digest"
)

// Handle protects the requested digest and any legacy alias target during a request.
// A nil Handle is the normal fast path with expiry disabled.
type Handle struct {
	cache       *Cache
	link        key
	aliasTarget digest.Digest
	group       *requestGroup
	released    bool // Protected by Cache.mu.
}

// lookup checks the real link and data on the first read after restart
// or a missed save. The two link kinds share descriptor cache keys.
func (h *Handle) lookup(ctx context.Context) error {
	c, k := h.cache, h.link
	c.mu.Lock()
	e := c.schedule.links[k]
	// Verified native links can be read while another repository publishes
	// the same digest. Aliases also need to reserve their physical target.
	ready := e != nil && e.state == verified && e.Target == ""
	c.mu.Unlock()
	if ready {
		return nil
	}

	if err := h.group.lock(ctx); err != nil {
		return err
	}
	defer h.group.unlock()

	// Another request may have published the link while we waited.
	c.mu.Lock()
	e = c.schedule.links[k]
	c.mu.Unlock()
	if e != nil && e.state == verified {
		return h.reserveTarget(ctx, e.target(k))
	}
	if e == nil && h.group.missing != nil && *h.group.missing == k {
		return nil
	}

	target, err := c.store.Resolve(ctx, storage.CacheLink(k))
	if err != nil {
		return err
	}
	if target == "" {
		// Let the worker finish cleanup if the link is already gone.
		if e != nil && e.state.cleanupPending() {
			return nil
		}
		h.group.missing = &h.link
	}
	if err := h.reserveTarget(ctx, target); err != nil {
		return err
	}
	exists, err := h.hasData(ctx, target)
	if err != nil {
		return err
	}
	if !exists {
		target = ""
	}

	c.mu.Lock()
	c.schedule.verify(k, target, time.Now().Add(c.ttl))
	c.mu.Unlock()
	return nil
}

// An alias can point to a blob expiring under another repository's native
// digest. Reserve that blob before checking or reading it.
func (h *Handle) reserveTarget(ctx context.Context, target digest.Digest) error {
	if target == "" || target == h.link.Digest {
		return nil
	}
	if _, err := h.cache.reserve(ctx, target); err != nil {
		return err
	}
	h.aliasTarget = target
	return nil
}

// Release drops this handle's reservations. Repeated calls have no effect.
func (h *Handle) Release() {
	if h == nil {
		return
	}
	c := h.cache
	c.mu.Lock()
	defer c.mu.Unlock()

	if h.released {
		return
	}
	h.released = true
	c.reservations.release(h.link.Digest)
	if h.aliasTarget != "" {
		c.reservations.release(h.aliasTarget)
	}
}

// Local reports whether the requested kind of link exists. Blob and
// manifest services may otherwise return each other's cached descriptors.
func (h *Handle) Local() bool {
	if h == nil {
		return true
	}
	h.cache.mu.Lock()
	defer h.cache.mu.Unlock()
	e := h.cache.schedule.links[h.link]
	return e != nil && e.state == verified
}

// LocalContext keeps a cached descriptor from redirecting a read to a
// different physical blob. Only non-canonical digests can be legacy aliases.
func (h *Handle) LocalContext(ctx context.Context) context.Context {
	if h == nil || h.link.Digest.Algorithm() == digest.Canonical {
		return ctx
	}
	// A refill may have replaced a missing legacy blob with a native one.
	h.cache.mu.Lock()
	e := h.cache.schedule.links[h.link]
	h.cache.mu.Unlock()
	if e == nil {
		return ctx
	}
	return cache.WithExpectedTarget(ctx, h.link.Digest, e.target(h.link))
}

// TracksRedirects reports whether to record redirects for this request.
func (h *Handle) TracksRedirects() bool {
	return h != nil && h.cache.redirects.Duration > 0
}

// Redirected extends the retention of the physical data for an issued URL.
func (h *Handle) Redirected() {
	if h == nil {
		return
	}
	c := h.cache
	c.mu.Lock()
	// A concurrent refill can replace a missing alias with native data
	// between Acquire and the local read.
	if e := c.schedule.links[h.link]; e != nil {
		c.redirectDeadlines[e.target(h.link)] = time.Now().Add(c.redirects.Duration)
	}
	c.mu.Unlock()
}

// Publish serializes only the final local write. A late fill must not
// replace an existing healthy alias or reset another request's deadline.
func (h *Handle) Publish(ctx context.Context, write func() (digest.Digest, error)) error {
	if h == nil {
		_, err := write()
		return err
	}
	if err := h.group.lock(ctx); err != nil {
		return err
	}
	defer h.group.unlock()
	c := h.cache
	k := h.link
	if h.Local() {
		// A transient read error can trigger a fill for a healthy link.
		target, err := c.store.Resolve(ctx, storage.CacheLink(k))
		if err != nil {
			return err
		}
		if exists, err := h.hasData(ctx, target); err != nil || exists {
			return err
		}
		// The verified hit is stale even if the replacement write fails.
		c.mu.Lock()
		c.schedule.drop(k)
		c.mu.Unlock()
	}

	h.group.missing = nil
	target, err := write()
	state := verified
	if err != nil {
		// A timed-out commit may still have published the link. Give the
		// lookup its own deadline while other writers wait for this digest.
		probeCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
		actual, probeErr := c.store.Resolve(probeCtx, storage.CacheLink(k))
		cancel()
		if probeErr != nil {
			// Keep a tentative owner until a later lookup or expiry can verify it.
			actual = k.Digest
			err = errors.Join(err, probeErr)
		}
		if actual == "" {
			return err
		}
		target, state = actual, unverified
	}

	c.mu.Lock()
	defer c.mu.Unlock()
	e := newEntry(k, target, time.Now().Add(c.ttl))
	e.state = state
	c.schedule.set(k, e)
	return err
}

// hasData checks the resolved target without trusting cached descriptors.
func (h *Handle) hasData(ctx context.Context, target digest.Digest) (bool, error) {
	if target == "" {
		return false, nil
	}
	store := h.cache.store
	if _, err := store.Stat(ctx, target); !errors.Is(err, distribution.ErrBlobUnknown) {
		return err == nil, err
	}
	// A missing legacy target will be replaced by a native digest.
	if target != h.link.Digest {
		return false, store.ClearAlias(ctx, cache.Alias{Source: h.link.Digest, Target: target})
	}
	return false, nil
}
