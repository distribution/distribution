package proxy

import (
	"cmp"
	"container/list"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"slices"
	"sync"
	"time"

	"github.com/distribution/distribution/v3"
	"github.com/distribution/distribution/v3/internal/dcontext"
	"github.com/distribution/distribution/v3/registry/storage"
	"github.com/distribution/distribution/v3/registry/storage/driver"
	"github.com/distribution/reference"
	"github.com/opencontainers/go-digest"
)

const lruStatePath = "/docker/registry/v2/proxy-lru.json"

// Only a drained mirror writes an index. Entries are ordered oldest first.
type lruIndex struct {
	Blobs []savedBlob `json:"blobs"`
}

type savedBlob struct {
	Digest  digest.Digest      `json:"digest"`
	Size    *int64             `json:"size"`
	Links   []storage.BlobLink `json:"links"`
	Missing bool               `json:"missing,omitempty"`
}

type cacheEntry struct {
	digest   digest.Digest
	size     int64
	links    []storage.BlobLink
	position *list.Element
	retryAt  time.Time
	waiting  bool // eviction skipped this entry while it was in use
}

// The eviction unit is a physical blob. All repositories using the same
// bytes share one position in the queue and one charge against the limit.
type blobCache struct {
	mu          sync.Mutex
	order       list.List // least recently used at the front
	entries     map[digest.Digest]*cacheEntry
	users       map[digest.Digest]int
	used, limit int64
	store       storage.ProxyCache
	statter     distribution.BlobStatter

	closed   bool
	evicting digest.Digest
	evicted  chan struct{}
	wake     chan struct{}
	stop     context.CancelFunc
	done     chan error
}

func newBlobCache(ctx context.Context, ns distribution.Namespace, drv driver.StorageDriver, limit int64) (*blobCache, error) {
	store, ok := ns.(storage.ProxyCache)
	if !ok {
		return nil, errors.New("proxy.evictionpolicy.lru.maxsize requires a registry implementing storage.ProxyCache")
	}
	c := &blobCache{
		limit:   limit,
		store:   store,
		statter: ns.BlobStatter(),
		users:   make(map[digest.Digest]int),
		wake:    make(chan struct{}, 1),
		done:    make(chan error, 1),
	}
	if err := c.load(ctx, drv); err != nil {
		return nil, fmt.Errorf("indexing proxy cache: %w", err)
	}
	ctx, c.stop = context.WithCancel(ctx)
	go func() {
		defer close(c.done)
		c.run(ctx)
		c.done <- c.save(ctx, drv)
	}()
	return c, nil
}

// Switching eviction policies invalidates the previous policy's saved state.
func discardCacheState(ctx context.Context, drv driver.StorageDriver, path string) error {
	info, err := drv.Stat(ctx, path)
	if err == nil {
		// Delete is recursive. Only a file can be saved eviction state.
		if info.IsDir() {
			return nil
		}
		err = drv.Delete(ctx, path)
	}
	if errors.As(err, &driver.PathNotFoundError{}) {
		return nil
	}
	if err != nil {
		return err
	}
	if path == lruStatePath {
		dcontext.GetLogger(ctx).Warn("Disabled LRU eviction. Existing cached content has no TTL deadlines and may occupy storage indefinitely. Use an empty storage root for a fresh cache.")
	}
	return nil
}

func (c *blobCache) load(ctx context.Context, drv driver.StorageDriver) error {
	data, err := drv.GetContent(ctx, lruStatePath)
	if err != nil && !errors.As(err, &driver.PathNotFoundError{}) {
		return err
	}
	if err == nil {
		if err := c.store.ValidateCache(); err != nil {
			return err
		}
		// Consume the index before changing storage. A crash leaves no
		// snapshot that the next process could mistake for current state.
		if err := drv.Delete(ctx, lruStatePath); err != nil {
			return err
		}
		err = c.restore(data)
		if err == nil {
			return nil
		}
		dcontext.GetLogger(ctx).WithError(err).Warn("Ignoring invalid proxy cache index")
	}

	dcontext.GetLogger(ctx).Info("Scanning storage to rebuild the proxy cache index")
	blobs, err := c.store.PrepareCache(ctx)
	if err != nil {
		return err
	}
	// TTL mode discards the LRU index, so a switch from TTL always
	// comes through this scan. Old deadlines must not expire new pulls.
	if err := discardCacheState(ctx, drv, ttlStatePath); err != nil {
		return fmt.Errorf("discarding old TTL deadlines: %w", err)
	}
	c.entries = make(map[digest.Digest]*cacheEntry, len(blobs))
	// Content first seen on startup (including a switch from TTL) has no
	// recorded access time. Use its modification time as the initial order.
	type pendingBlob struct {
		entry *cacheEntry
		blob  *storage.CachedBlob
	}
	fresh := make([]pendingBlob, 0, len(blobs))
	for d, blob := range blobs {
		e := c.entry(d)
		e.links = blob.Links
		if !blob.HasData {
			// Keep dangling links for a future pull, but don't queue them.
			continue
		}
		e.size = blob.Size
		c.used += blob.Size
		fresh = append(fresh, pendingBlob{entry: e, blob: blob})
	}
	slices.SortFunc(fresh, func(a, b pendingBlob) int {
		return cmp.Or(a.blob.ModTime.Compare(b.blob.ModTime), cmp.Compare(a.entry.digest, b.entry.digest))
	})
	for _, item := range fresh {
		c.enqueue(item.entry, false)
	}
	return nil
}

func (c *blobCache) restore(data []byte) error {
	var index lruIndex
	if err := json.Unmarshal(data, &index); err != nil {
		return err
	}
	if index.Blobs == nil {
		return errors.New("missing blob index")
	}
	// Validate all paths and sizes before putting anything on the queue.
	entries := make(map[digest.Digest]*cacheEntry, len(index.Blobs))
	var used int64
	for _, b := range index.Blobs {
		if b.Digest.Validate() != nil || entries[b.Digest] != nil {
			return fmt.Errorf("invalid or duplicate proxy cache digest %q", b.Digest)
		}
		if b.Size == nil || b.Links == nil {
			return fmt.Errorf("missing size or links for %q", b.Digest)
		}
		size := *b.Size
		if size < 0 || size > math.MaxInt64-used || (b.Missing && size != 0) {
			return fmt.Errorf("invalid proxy cache entry for %q", b.Digest)
		}
		for _, link := range b.Links {
			if _, err := reference.WithName(link.Repository); err != nil {
				return err
			}
		}
		entries[b.Digest] = &cacheEntry{digest: b.Digest, size: size, links: b.Links}
		used += size
	}
	c.entries, c.used = entries, used
	for _, b := range index.Blobs {
		if !b.Missing {
			c.enqueue(entries[b.Digest], false)
		}
	}
	return nil
}

func (c *blobCache) entry(d digest.Digest) *cacheEntry {
	e := c.entries[d]
	if e == nil {
		e = &cacheEntry{digest: d}
		c.entries[d] = e
	}
	return e
}

// Failed writes may leave data without a usable repository link.
// Evict these, oversized blobs and orphans before usable content.
func (c *blobCache) enqueue(e *cacheEntry, failed bool) {
	if failed || e.size > c.limit || len(e.links) == 0 {
		e.position = c.order.PushFront(e)
		return
	}
	e.position = c.order.PushBack(e)
}

// Protect the physical blob until the caller finishes reading or publishing it.
func (c *blobCache) acquire(ctx context.Context, d digest.Digest) error {
	for {
		c.mu.Lock()
		if c.closed {
			c.mu.Unlock()
			return context.Canceled
		}
		if c.evicting == "" || c.evicting != d {
			c.users[d]++
			c.mu.Unlock()
			return nil
		}
		done := c.evicted
		c.mu.Unlock()
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-done:
		}
	}
}

func (c *blobCache) finish(d digest.Digest, success bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.users[d]--
	lastReader := c.users[d] == 0
	if lastReader {
		delete(c.users, d)
	}

	e := c.entries[d]
	if e == nil || e.position == nil {
		return
	}
	promoted := success && e.size <= c.limit && e.position != c.order.Back()
	if promoted {
		c.order.MoveToBack(e.position)
	}
	// Promotion can expose a new victim even while other pulls are active.
	if e.waiting && (promoted || lastReader) {
		e.waiting = false
		c.wakeIfOverLimit()
	}
}

func (c *blobCache) wakeIfOverLimit() {
	if c.used <= c.limit {
		return
	}
	select {
	case c.wake <- struct{}{}:
	default:
	}
}

// A write may fail after publishing the data or link (for example during
// upload cleanup). Check the physical blob before discarding the attempt.
func (c *blobCache) record(ctx context.Context, d digest.Digest, link storage.BlobLink, size int64, writeErr error) {
	if writeErr != nil {
		if errors.As(writeErr, &distribution.ErrBlobInvalidDigest{}) ||
			errors.Is(writeErr, distribution.ErrBlobInvalidLength) {
			return
		}
		ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), time.Minute)
		defer cancel()
		desc, err := c.statter.Stat(ctx, d)
		if errors.Is(err, distribution.ErrBlobUnknown) {
			return
		}
		// On an inconclusive probe, charge the attempted size. Eviction
		// tolerates a missing data file or a link that was never published.
		if err == nil {
			size = desc.Size
		}
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	e := c.entry(d)
	if !slices.Contains(e.links, link) {
		e.links = append(e.links, link)
	}
	// A successful write supersedes an estimate from an inconclusive probe.
	if e.position == nil || writeErr == nil {
		c.used += size - e.size
		e.size = size
	}
	switch {
	case e.position == nil:
		c.enqueue(e, writeErr != nil)
	case e.size > c.limit:
		c.order.MoveToFront(e.position)
	}
	c.wakeIfOverLimit()
}

// A busy or failed item contributes only its own size to temporary
// overshoot. Keep looking if other entries alone still exceed the limit.
func (c *blobCache) victim(now time.Time) (*cacheEntry, time.Time) {
	// Prefer a new victim to a retry. Otherwise backoff can make the
	// same failed entries due again before we reach the rest of the queue.
	var due *cacheEntry
	var retry time.Time
	excess := c.used - c.limit
	for item := c.order.Front(); item != nil && excess > 0; item = item.Next() {
		e := item.Value.(*cacheEntry)
		switch {
		case now.Before(e.retryAt):
			if retry.IsZero() || e.retryAt.Before(retry) {
				retry = e.retryAt
			}
		case c.users[e.digest] != 0:
			e.waiting = true
		case e.retryAt.IsZero():
			return e, time.Time{}
		case due == nil || e.retryAt.Before(due.retryAt):
			due = e
		}
		excess -= e.size
	}
	return due, retry
}

func (c *blobCache) run(ctx context.Context) {
	var backoff time.Duration
	for ctx.Err() == nil {
		c.mu.Lock()
		e, retry := c.victim(time.Now())
		if e == nil {
			c.mu.Unlock()
			var retryDue <-chan time.Time
			if !retry.IsZero() {
				retryDue = time.After(time.Until(retry))
			}
			select {
			case <-ctx.Done():
				return
			case <-retryDue:
			case <-c.wake:
			}
			continue
		}
		c.evicting, c.evicted = e.digest, make(chan struct{})
		c.mu.Unlock()

		err := c.store.EvictBlob(ctx, e.digest, e.links)
		c.mu.Lock()
		c.evicting = ""
		close(c.evicted)
		if err == nil {
			delete(c.entries, e.digest)
			c.order.Remove(e.position)
			c.used -= e.size
			c.mu.Unlock()
			backoff = 0
			continue
		}
		e.retryAt = time.Now().Add(time.Minute)
		c.mu.Unlock()

		if ctx.Err() != nil {
			return
		}
		dcontext.GetLogger(ctx).WithError(err).Errorf("evicting cached blob %s", e.digest)
		// Skip a single bad object immediately. On consecutive failures
		// throttle the backend, even if new admissions wake the worker.
		if backoff > 0 {
			select {
			case <-ctx.Done():
				return
			case <-time.After(backoff):
			}
		}
		backoff = min(max(2*backoff, time.Second), 5*time.Second)
	}
}

func (c *blobCache) save(ctx context.Context, drv driver.StorageDriver) error {
	c.mu.Lock()
	c.closed = true
	active := len(c.users) != 0
	c.mu.Unlock()
	// An unfinished pull may still publish data after shutdown. Without
	// a snapshot, the next startup will discover it from storage.
	if active {
		return nil
	}
	index := lruIndex{Blobs: make([]savedBlob, 0, len(c.entries))}
	for item := c.order.Front(); item != nil; item = item.Next() {
		e := item.Value.(*cacheEntry)
		if !e.retryAt.IsZero() {
			// Eviction may have removed only some of the links.
			return nil
		}
		// Unlinked data has an explicit empty list. A missing or null
		// field on restore means we cannot trust the inventory.
		links := e.links
		if links == nil {
			links = []storage.BlobLink{}
		}
		index.Blobs = append(index.Blobs, savedBlob{Digest: e.digest, Size: &e.size, Links: links})
	}
	for _, e := range c.entries {
		if e.position == nil {
			index.Blobs = append(index.Blobs, savedBlob{Digest: e.digest, Size: &e.size, Links: e.links, Missing: true})
		}
	}
	data, err := json.Marshal(index)
	if err != nil {
		return err
	}
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), time.Minute)
	defer cancel()
	return drv.PutContent(ctx, lruStatePath, data)
}
