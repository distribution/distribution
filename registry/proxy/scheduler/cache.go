package scheduler

import (
	"context"
	"fmt"
	"maps"
	"sync"
	"time"

	"github.com/distribution/distribution/v3/internal/dcontext"
	"github.com/distribution/distribution/v3/registry/storage"
	"github.com/distribution/distribution/v3/registry/storage/cache"
	"github.com/distribution/distribution/v3/registry/storage/driver"
	"github.com/opencontainers/go-digest"
)

// Cache manages expiry for one pull-through namespace. Only its worker
// unlinks content. Requests reserve the physical digest while using it.
type Cache struct {
	store     storage.Cache
	driver    driver.StorageDriver
	ttl       time.Duration
	redirects redirectProtection

	cancel  context.CancelFunc
	done    chan struct{}
	stopErr error

	mu                sync.Mutex
	schedule          schedule
	reservations      reservations
	redirectDeadlines map[digest.Digest]time.Time

	// Only the worker writes checkpoints and processes saved entries.
	saved      uint64
	next       time.Time
	retryLinks map[key]*entry
	retryBlobs []digest.Digest
}

// NewCache restores scheduled links without walking storage. Disabled
// caches return nil after invalidating old deadlines.
func NewCache(ctx context.Context, d driver.StorageDriver, store storage.Cache, ttl time.Duration) (*Cache, error) {
	cp, err := readCheckpoint(ctx, d)
	if err != nil {
		return nil, fmt.Errorf("reading proxy schedule: %w", err)
	}
	if ttl <= 0 || !store.DeleteEnabled() {
		if err := cp.reset(ctx, d, store); err != nil {
			return nil, fmt.Errorf("resetting proxy schedule: %w", err)
		}
		return nil, nil
	}
	if err := cp.restore(ctx, d, store); err != nil {
		return nil, fmt.Errorf("restoring proxy schedule: %w", err)
	}

	ctx, cancel := context.WithCancel(ctx)
	c := newCache(d, store, ttl, cp)
	c.cancel = cancel
	go c.run(ctx)
	return c, nil
}

// newCache takes ownership of the decoded schedule.
func newCache(d driver.StorageDriver, store storage.Cache, ttl time.Duration, cp checkpoint) *Cache {
	c := &Cache{
		store:             store,
		driver:            d,
		ttl:               ttl,
		redirects:         cp.Redirects,
		done:              make(chan struct{}),
		schedule:          newSchedule(cp),
		redirectDeadlines: make(map[digest.Digest]time.Time),
		retryLinks:        cp.Pending,
		retryBlobs:        cp.Deletions,
	}
	for _, e := range c.schedule.links {
		if e.state != interrupted && (c.next.IsZero() || e.Expiry.Before(c.next)) {
			c.next = e.Expiry
		}
	}
	return c
}

// Acquire returns a handle that protects a repository link and its data
// from expiry while the caller reads or fills the cache. Multiple requests
// can hold handles for the same digest. A cache miss still needs protection.
//
// Call Release when finished. If expiry is disabled, Acquire returns
// a nil handle whose methods are safe to call.
func (c *Cache) Acquire(ctx context.Context, link storage.CacheLink) (*Handle, error) {
	if c == nil {
		return nil, nil
	}
	group, err := c.reserve(ctx, link.Digest)
	if err != nil {
		return nil, err
	}
	h := &Handle{cache: c, link: key(link), group: group}
	if err := h.lookup(ctx); err != nil {
		h.Release()
		return nil, err
	}
	return h, nil
}

// reserve waits for an ongoing removal to finish without holding the cache lock.
func (c *Cache) reserve(ctx context.Context, d digest.Digest) (*requestGroup, error) {
	for {
		c.mu.Lock()
		group, wait := c.reservations.tryReserve(d)
		c.mu.Unlock()
		if wait == nil {
			return group, nil
		}
		select {
		case <-ctx.Done():
			return nil, ctx.Err()
		case <-wait:
		}
	}
}

// Stop waits for both workers and the final schedule save.
func (c *Cache) Stop() error {
	if c == nil {
		return nil
	}
	c.cancel()
	<-c.done
	return c.stopErr
}

func (c *Cache) run(ctx context.Context) {
	defer close(c.done)
	// Slow listings must not stall normal expiry or periodic saves.
	var sweeper sync.WaitGroup
	sweeper.Go(func() { c.sweep(ctx) })
	ticker := time.NewTicker(indexSaveFrequency)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			sweeper.Wait()
			final, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
			// Flush changes without authorizing new unlinks. We won't run
			// another expiry pass before exit.
			c.stopErr = c.save(final, time.Time{})
			cancel()
			return
		case <-ticker.C:
			c.tick(ctx, time.Now())
		}
	}
}

// save snapshots the schedule. The worker is the only saver, including
// on shutdown. Never hold mu for JSON encoding or storage I/O.
func (c *Cache) save(ctx context.Context, now time.Time) error {
	c.mu.Lock()
	if c.saved == c.schedule.revision && (c.next.IsZero() || now.Before(c.next)) {
		c.mu.Unlock()
		return nil
	}
	entries, revision := maps.Clone(c.schedule.links), c.schedule.revision
	deletions := make([]digest.Digest, 0, len(c.schedule.deletions))
	for d := range c.schedule.deletions {
		deletions = append(deletions, d)
	}
	c.mu.Unlock()

	cp := checkpoint{
		Version:   checkpointVersion,
		Redirects: c.redirects,
		Entries:   entries,
		Pending:   make(map[key]*entry),
		Deletions: deletions,
	}
	var next time.Time
	for k, e := range cp.Entries {
		// A saved deletion survives a clock change. A refill under the
		// same key gets a new entry and must keep its own deadline.
		if c.retryLinks[k] == e || !now.Before(e.Expiry) {
			cp.Pending[k] = e
			delete(cp.Entries, k)
		} else if next.IsZero() || e.Expiry.Before(next) {
			next = e.Expiry
		}
	}
	if err := cp.write(ctx, c.driver); err != nil {
		return err
	}
	// Both retry paths check that the saved work is still current.
	c.saved, c.next = revision, next
	c.retryLinks, c.retryBlobs = cp.Pending, cp.Deletions
	return nil
}

func (c *Cache) tick(ctx context.Context, now time.Time) {
	if err := c.save(ctx, now); err != nil {
		if ctx.Err() == nil {
			dcontext.GetLogger(ctx).WithError(err).Error("saving proxy expiry schedule")
		}
		return
	}
	// Give new publications a chance to reach the next checkpoint even
	// when a backlog of slow deletions takes several ticks to drain.
	deadline := time.Now().Add(indexSaveFrequency)
	for k, e := range c.retryLinks {
		if ctx.Err() != nil {
			return
		}
		if err := c.expire(ctx, k, e, now); err != nil && ctx.Err() == nil {
			dcontext.GetLogger(ctx).WithError(err).Warnf("expiring cached link %s", k.Digest)
		}
		if time.Now().After(deadline) {
			break
		}
	}
	for i, d := range c.retryBlobs {
		if ctx.Err() != nil {
			return
		}
		if err := c.retryBlob(ctx, d, now); err != nil && ctx.Err() == nil {
			dcontext.GetLogger(ctx).WithError(err).Warnf("removing cached blob %s", d)
		}
		if time.Now().After(deadline) {
			// Continue with the next digest if the saved snapshot is reused.
			c.retryBlobs = append(c.retryBlobs[i+1:], c.retryBlobs[:i+1]...)
			break
		}
	}
}

func (c *Cache) finishRemoval() {
	c.mu.Lock()
	c.reservations.finishRemoval()
	c.mu.Unlock()
}

func (c *Cache) expire(ctx context.Context, k key, e *entry, now time.Time) error {
	target := e.target(k)
	c.mu.Lock()
	if c.schedule.links[k] != e || !c.reservations.beginRemoval(k.Digest, target) {
		c.mu.Unlock()
		return nil
	}
	needsLookup := e.state != verified
	lastAlias := c.schedule.lastAlias(k)
	retain := now.Before(c.redirects.Expiry) || now.Before(c.redirectDeadlines[target])
	c.mu.Unlock()
	defer c.finishRemoval()

	link := storage.CacheLink(k)
	if needsLookup {
		actual, err := c.store.Resolve(ctx, link)
		if err != nil {
			return err
		}
		c.mu.Lock()
		proceed := c.schedule.reconcileExpiry(k, actual, now.Add(c.ttl))
		c.mu.Unlock()
		if !proceed {
			return nil
		}
	}
	if lastAlias {
		if err := c.store.ClearAlias(ctx, cache.Alias{Source: k.Digest, Target: target}); err != nil {
			return err
		}
	}
	if err := c.store.Unlink(ctx, link, target); err != nil {
		// Storage may have removed the link before returning the error.
		// Recheck it on the next pull or expiry attempt.
		c.mu.Lock()
		e.state = unlinkFailed
		c.mu.Unlock()
		return err
	}

	c.mu.Lock()
	lastOwner := c.schedule.recordUnlink(k)
	c.mu.Unlock()
	if !lastOwner || retain {
		return nil
	}
	// The saved unlink covers a crash before the next checkpoint.
	return c.removeBlob(ctx, target)
}

func (c *Cache) retryBlob(ctx context.Context, d digest.Digest, now time.Time) error {
	c.mu.Lock()
	if !c.schedule.canDelete(d, c.saved) || now.Before(c.redirects.Expiry) || now.Before(c.redirectDeadlines[d]) {
		c.mu.Unlock()
		return nil
	}
	reserved := c.reservations.beginRemoval(d)
	c.mu.Unlock()
	if !reserved {
		return nil
	}
	defer c.finishRemoval()
	return c.removeBlob(ctx, d)
}

func (c *Cache) removeBlob(ctx context.Context, target digest.Digest) error {
	if err := c.store.RemoveBlob(ctx, target); err != nil {
		return err
	}
	c.mu.Lock()
	delete(c.redirectDeadlines, target)
	c.schedule.removed(target)
	c.mu.Unlock()
	return nil
}
