package scheduler

import (
	"time"

	"github.com/distribution/distribution/v3/registry/storage"
	"github.com/opencontainers/go-digest"
)

// A key identifies a layer or manifest revision in one repository.
type key storage.CacheLink

// entryState records what this process knows about a repository link.
type entryState uint8

const (
	unverified entryState = iota
	verified
	// An unlink returned an error in this process. The link may be gone,
	// but a surviving link still has its original deadline.
	unlinkFailed
	// The last checkpoint marked the link for removal. A pull may
	// have recreated it before the scheduler restarted.
	interrupted
)

func (s entryState) cleanupPending() bool {
	return s == unlinkFailed || s == interrupted
}

// Publishing a link creates a new entry. Only its in-memory state can change.
type entry struct {
	state  entryState
	Expiry time.Time     `json:"expiry"`
	Target digest.Digest `json:"target,omitempty"`
}

func newEntry(k key, target digest.Digest, expiry time.Time) *entry {
	e := &entry{Expiry: expiry}
	if target != k.Digest {
		e.Target = target
	}
	return e
}

func (e *entry) target(k key) digest.Digest {
	if e.Target != "" {
		return e.Target
	}
	return k.Digest
}

// A schedule tracks repository links and physical blobs independently.
// It is not safe for concurrent use. Once the cache starts, callers must
// hold Cache.mu for both reads and writes.
type schedule struct {
	links     map[key]*entry
	owners    map[digest.Digest]int
	aliases   map[digest.Digest]int
	deletions map[digest.Digest]uint64 // Revision at which each removal was queued.
	revision  uint64
}

func newSchedule(cp checkpoint) schedule {
	s := schedule{
		links:     cp.Entries,
		owners:    make(map[digest.Digest]int),
		aliases:   make(map[digest.Digest]int),
		deletions: make(map[digest.Digest]uint64, len(cp.Deletions)),
	}
	if s.links == nil {
		s.links = make(map[key]*entry)
	}
	for k, e := range cp.Pending {
		e.state = interrupted
		s.links[k] = e
	}
	for k, e := range s.links {
		s.addOwner(k, e.target(k))
	}
	for _, d := range cp.Deletions {
		if s.owners[d] == 0 {
			s.deletions[d] = 0
		}
	}
	return s
}

// verify records the result of a storage lookup. Keep the original deadline
// when the link still points to the same data. A link found after an
// interrupted unlink may have been recreated, so give it a fresh deadline.
func (s *schedule) verify(k key, target digest.Digest, expiry time.Time) {
	old := s.links[k]
	if target == "" {
		if old != nil {
			s.drop(k)
		}
		return
	}
	if old != nil && old.state != interrupted && old.target(k) == target {
		old.state = verified
		return
	}
	e := newEntry(k, target, expiry)
	e.state = verified
	s.set(k, e)
}

// reconcileExpiry compares the stored target with the saved entry and
// reports whether the worker should proceed with the removal.
func (s *schedule) reconcileExpiry(k key, actual digest.Digest, expiry time.Time) bool {
	e := s.links[k]
	if actual == "" {
		if e.state.cleanupPending() {
			return true
		}
		// A missing active link isn't proof of an interrupted unlink.
		// Leave its data for the age-based cleanup.
		s.drop(k)
		return false
	}
	if e.state != interrupted && e.target(k) == actual {
		return true
	}
	// A refill may have reached storage after the last save.
	s.set(k, newEntry(k, actual, expiry))
	return false
}

// set updates the link's ownership and cancels pending deletion of its data.
func (s *schedule) set(k key, e *entry) {
	if s.links[k] != nil {
		s.drop(k)
	}
	target := e.target(k)
	s.links[k] = e
	s.addOwner(k, target)
	delete(s.deletions, target)
	s.revision++
}

func (s *schedule) addOwner(k key, target digest.Digest) {
	s.owners[target]++
	if k.Digest != target {
		s.aliases[k.Digest]++
	}
}

// lastAlias reports whether unlinking k should clear its global alias.
func (s *schedule) lastAlias(k key) bool {
	return s.aliases[k.Digest] == 1 && s.links[k].target(k) != k.Digest
}

// drop forgets a link and returns its target without queuing a deletion.
func (s *schedule) drop(k key) digest.Digest {
	target := s.links[k].target(k)
	delete(s.links, k)
	s.revision++
	if target != k.Digest {
		s.aliases[k.Digest]--
		if s.aliases[k.Digest] == 0 {
			delete(s.aliases, k.Digest)
		}
	}
	s.owners[target]--
	if s.owners[target] == 0 {
		delete(s.owners, target)
	}
	return target
}

// recordUnlink reports whether the removed link was the last owner.
// Queue the blob in that case so a failed or deferred removal can be retried.
func (s *schedule) recordUnlink(k key) bool {
	target := s.drop(k)
	if s.owners[target] != 0 {
		return false
	}
	s.queue(target)
	return true
}

func (s *schedule) queue(d digest.Digest) {
	s.revision++
	s.deletions[d] = s.revision
}

// A refill can cancel a deletion and a later sweep can queue the same
// digest again during a save. The new request needs its own checkpoint.
func (s *schedule) canDelete(d digest.Digest, saved uint64) bool {
	queued, ok := s.deletions[d]
	return ok && queued <= saved && s.owners[d] == 0
}

func (s *schedule) removed(d digest.Digest) {
	delete(s.deletions, d)
	s.revision++
}
