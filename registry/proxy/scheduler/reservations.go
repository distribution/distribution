package scheduler

import (
	"context"
	"slices"
	"sync"

	"github.com/opencontainers/go-digest"
)

// reservations tracks overlapping requests and the single expiry worker.
// Callers hold Cache.mu across schedule checks and reservation changes.
type reservations struct {
	active map[digest.Digest]*requestGroup

	// One removal can cover both an alias and its physical target.
	removing []digest.Digest
	done     chan struct{}
}

// A requestGroup coordinates overlapping requests for one digest.
// Cache.mu protects count. The publication lock protects missing.
type requestGroup struct {
	count   int
	once    sync.Once
	publish chan struct{}
	missing *key
}

// lock serializes discovery and publication for a digest. A caller can
// cancel its wait for another request's storage operation. Verified native
// reads bypass this lock and need no channel.
func (g *requestGroup) lock(ctx context.Context) error {
	g.once.Do(func() {
		g.publish = make(chan struct{}, 1)
	})
	select {
	case <-ctx.Done():
		return ctx.Err()
	case g.publish <- struct{}{}:
		// Both cases can be ready when the previous writer releases.
		if err := ctx.Err(); err != nil {
			g.unlock()
			return err
		}
		return nil
	}
}

func (g *requestGroup) unlock() { <-g.publish }

// tryReserve joins the active requests for d or returns a channel to wait on
// before retrying. The caller must release Cache.mu before waiting.
func (r *reservations) tryReserve(d digest.Digest) (*requestGroup, <-chan struct{}) {
	if slices.Contains(r.removing, d) {
		if r.done == nil {
			r.done = make(chan struct{})
		}
		return nil, r.done
	}
	if r.active == nil {
		r.active = make(map[digest.Digest]*requestGroup)
	}
	g := r.active[d]
	if g == nil {
		g = &requestGroup{}
		r.active[d] = g
	}
	g.count++
	return g, nil
}

func (r *reservations) release(d digest.Digest) {
	g := r.active[d]
	g.count--
	if g.count == 0 {
		delete(r.active, d)
	}
}

func (r *reservations) busy(d digest.Digest) bool {
	return r.active[d] != nil || slices.Contains(r.removing, d)
}

// beginRemoval reserves all digests together. Expiry never waits for a request.
func (r *reservations) beginRemoval(digests ...digest.Digest) bool {
	if len(r.removing) != 0 {
		return false
	}
	for _, d := range digests {
		if r.active[d] != nil {
			return false
		}
	}
	r.removing = digests
	return true
}

func (r *reservations) finishRemoval() {
	r.removing = nil
	if r.done != nil {
		close(r.done)
		r.done = nil
	}
}
