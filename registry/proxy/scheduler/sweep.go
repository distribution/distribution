package scheduler

import (
	"context"
	"fmt"
	"maps"
	"time"

	"github.com/distribution/distribution/v3/internal/dcontext"
	"github.com/opencontainers/go-digest"
)

const sweepInterval = 5 * time.Minute

// Each algorithm uses 256 digest prefixes. Follow the wall clock so a
// restart doesn't send every mirror back to prefix 00. Missed prefixes
// come around again without a persistent cursor.
func (c *Cache) sweep(ctx context.Context) {
	now := time.Now()
	next := now.Truncate(sweepInterval).Add(sweepInterval)
	timer := time.NewTimer(next.Sub(now))
	defer timer.Stop()
	prefix := byte(next.Unix() / int64(sweepInterval/time.Second))
	for {
		select {
		case <-ctx.Done():
			return
		case <-timer.C:
		}
		// Advance by one even if listing this prefix takes longer than
		// the interval. Skipping ahead could strand the same prefixes.
		timer.Reset(sweepInterval)
		now = time.Now()
		c.mu.Lock()
		maps.DeleteFunc(c.redirectDeadlines, func(_ digest.Digest, expiry time.Time) bool {
			return !now.Before(expiry)
		})
		c.mu.Unlock()
		for _, alg := range []digest.Algorithm{digest.SHA256, digest.SHA384, digest.SHA512} {
			if ctx.Err() != nil {
				return
			}
			if err := c.sweepPrefix(ctx, alg, prefix, time.Now()); err != nil && ctx.Err() == nil {
				dcontext.GetLogger(ctx).WithError(err).Warnf("checking proxy blobs under %s/%02x", alg, prefix)
			}
		}
		prefix++
	}
}

// sweepPrefix finds data left behind between publication and the next
// schedule save, including writes that never created a repository link.
// It only queues work. The expiry worker owns all actual deletion.
func (c *Cache) sweepPrefix(ctx context.Context, alg digest.Algorithm, prefix byte, now time.Time) error {
	if now.Before(c.redirects.Expiry) {
		return nil
	}
	blobs, err := c.store.ListBlobs(ctx, alg, prefix)
	if err != nil {
		return err
	}
	var firstErr error
	for _, d := range blobs {
		if err := ctx.Err(); err != nil {
			return err
		}
		c.mu.Lock()
		skip := c.protected(d, now)
		c.mu.Unlock()
		if skip {
			continue
		}
		modified, err := c.store.BlobModTime(ctx, d)
		if err != nil {
			// A single unreadable object shouldn't block its entire prefix.
			if firstErr == nil {
				firstErr = fmt.Errorf("checking %s: %w", d, err)
			}
			continue
		}
		if modified.IsZero() || now.Before(modified.Add(c.ttl)) {
			continue
		}

		// A pull may have adopted or republished the blob during Stat.
		c.mu.Lock()
		if !c.protected(d, now) {
			c.schedule.queue(d)
		}
		c.mu.Unlock()
	}
	return firstErr
}

// protected reports whether the sweep must leave d alone. Caller holds mu.
func (c *Cache) protected(d digest.Digest, now time.Time) bool {
	_, queued := c.schedule.deletions[d]
	return c.schedule.owners[d] != 0 || queued ||
		c.reservations.busy(d) ||
		now.Before(c.redirectDeadlines[d])
}
