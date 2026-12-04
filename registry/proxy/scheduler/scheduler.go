package scheduler

import (
	"context"
	"encoding/json"
	"fmt"
	"hash/maphash"
	"strings"
	"sync"
	"time"

	"github.com/distribution/distribution/v3/internal/dcontext"
	"github.com/distribution/distribution/v3/registry/storage/driver"
	"github.com/distribution/reference"
	"github.com/opencontainers/go-digest"
)

// onTTLExpiryFunc is called when a repository's TTL expires
type expiryFunc func(reference.Reference) error

// Reconciler schedules the references that storage contains but the
// scheduler does not know. It adds them with AddBlobIfAbsent.
type Reconciler func(*TTLExpirationScheduler) error

const (
	entryTypeBlob = iota
	entryTypeManifest
	indexSaveFrequency = 5 * time.Second

	// lockStripes is the number of locks that all digests share.
	lockStripes = 256
)

// lockSeed assigns each digest to a lock stripe.
var lockSeed = maphash.MakeSeed()

// schedulerEntry represents an entry in the scheduler
// fields are exported for serialization
type schedulerEntry struct {
	Key       string    `json:"Key"`
	Expiry    time.Time `json:"ExpiryData"`
	EntryType int       `json:"EntryType"`

	timer *time.Timer
}

// New returns a new instance of the scheduler
func New(ctx context.Context, driver driver.StorageDriver, path string) *TTLExpirationScheduler {
	return &TTLExpirationScheduler{
		entries:         make(map[string]*schedulerEntry),
		refs:            make(map[digest.Digest]int),
		driver:          driver,
		pathToStateFile: path,
		ctx:             ctx,
		stopped:         true,
		ready:           make(chan struct{}),
		reconcileRetry:  time.Minute,
		doneChan:        make(chan struct{}),
		saveTimer:       time.NewTicker(indexSaveFrequency),
	}
}

// TTLExpirationScheduler is a scheduler used to perform actions
// when TTLs expire
type TTLExpirationScheduler struct {
	sync.Mutex

	entries map[string]*schedulerEntry
	// refs is the number of entries for each digest.
	refs map[digest.Digest]int

	driver          driver.StorageDriver
	ctx             context.Context
	pathToStateFile string

	stopped bool

	onBlobExpire     expiryFunc
	onManifestExpire expiryFunc
	onReconcile      Reconciler

	// locks serialise the expiry and the creation of links for a digest.
	locks [lockStripes]sync.Mutex
	// ready is closed when the reconciler has completed. Expiry waits for it.
	ready          chan struct{}
	reconcileRetry time.Duration

	indexDirty bool
	saveTimer  *time.Ticker
	doneChan   chan struct{}
}

// OnBlobExpire is called when a scheduled blob's TTL expires
func (ttles *TTLExpirationScheduler) OnBlobExpire(f expiryFunc) {
	ttles.Lock()
	defer ttles.Unlock()

	ttles.onBlobExpire = f
}

// OnManifestExpire is called when a scheduled manifest's TTL expires
func (ttles *TTLExpirationScheduler) OnManifestExpire(f expiryFunc) {
	ttles.Lock()
	defer ttles.Unlock()

	ttles.onManifestExpire = f
}

// OnReconcile sets the reconciler that Start runs in the background. No
// entry expires until the reconciler succeeds. Call it before Start.
func (ttles *TTLExpirationScheduler) OnReconcile(r Reconciler) {
	ttles.Lock()
	defer ttles.Unlock()

	ttles.onReconcile = r
}

// AddBlob schedules a blob cleanup after ttl expires
func (ttles *TTLExpirationScheduler) AddBlob(blobRef reference.Canonical, ttl time.Duration) error {
	ttles.Lock()
	defer ttles.Unlock()

	if ttles.stopped {
		return fmt.Errorf("scheduler not started")
	}

	ttles.add(blobRef, ttl, entryTypeBlob)
	return nil
}

// AddBlobIfAbsent schedules a blob cleanup if blobRef has no entry. It
// reports whether it added an entry.
func (ttles *TTLExpirationScheduler) AddBlobIfAbsent(blobRef reference.Canonical, ttl time.Duration) (bool, error) {
	ttles.Lock()
	defer ttles.Unlock()

	if ttles.stopped {
		return false, fmt.Errorf("scheduler not started")
	}

	if _, present := ttles.entries[blobRef.String()]; present {
		return false, nil
	}

	ttles.add(blobRef, ttl, entryTypeBlob)
	return true, nil
}

// AddManifest schedules a manifest cleanup after ttl expires
func (ttles *TTLExpirationScheduler) AddManifest(manifestRef reference.Canonical, ttl time.Duration) error {
	ttles.Lock()
	defer ttles.Unlock()

	if ttles.stopped {
		return fmt.Errorf("scheduler not started")
	}

	ttles.add(manifestRef, ttl, entryTypeManifest)
	return nil
}

// Shared reports whether an entry other than ref has the digest of ref.
func (ttles *TTLExpirationScheduler) Shared(ref reference.Canonical) bool {
	ttles.Lock()
	defer ttles.Unlock()

	others := ttles.refs[ref.Digest()]
	if _, present := ttles.entries[ref.String()]; present {
		others--
	}
	return others > 0
}

// LockDigest blocks the expiry of dgst until the caller calls the returned
// function. Hold the lock to create a repository link and schedule it.
func (ttles *TTLExpirationScheduler) LockDigest(dgst digest.Digest) func() {
	lock := &ttles.locks[maphash.String(lockSeed, string(dgst))%lockStripes]
	lock.Lock()
	return lock.Unlock
}

// Start starts the scheduler
func (ttles *TTLExpirationScheduler) Start() error {
	ttles.Lock()
	defer ttles.Unlock()

	err := ttles.readState()
	if err != nil {
		return err
	}

	if !ttles.stopped {
		return fmt.Errorf("scheduler already started")
	}

	dcontext.GetLogger(ttles.ctx).Infof("Starting cached object TTL expiration scheduler...")
	ttles.stopped = false

	// Start timer for each deserialized entry
	for _, entry := range ttles.entries {
		entry.timer = ttles.startTimer(entry, time.Until(entry.Expiry))
	}

	go ttles.reconcile(ttles.onReconcile)

	// Start a ticker to periodically save the entries index

	go func() {
		for {
			select {
			case <-ttles.saveTimer.C:
				ttles.Lock()
				if !ttles.indexDirty {
					ttles.Unlock()
					continue
				}

				err := ttles.writeState()
				if err != nil {
					dcontext.GetLogger(ttles.ctx).Errorf("Error writing scheduler state: %s", err)
				} else {
					ttles.indexDirty = false
				}
				ttles.Unlock()

			case <-ttles.doneChan:
				return
			}
		}
	}()

	return nil
}

// reconcile runs r until it succeeds. Then the entries can expire.
func (ttles *TTLExpirationScheduler) reconcile(r Reconciler) {
	for r != nil {
		err := r(ttles)
		if err == nil {
			break
		}
		dcontext.GetLogger(ttles.ctx).Errorf("Error reconciling scheduler state, expiry is paused: %s", err)

		select {
		case <-time.After(ttles.reconcileRetry):
		case <-ttles.doneChan:
			return
		}
	}

	close(ttles.ready)
}

func (ttles *TTLExpirationScheduler) add(r reference.Reference, ttl time.Duration, eType int) {
	entry := &schedulerEntry{
		Key:       r.String(),
		Expiry:    time.Now().Add(ttl),
		EntryType: eType,
	}
	oldEntry, present := ttles.entries[entry.Key]
	if present && oldEntry.timer != nil {
		oldEntry.timer.Stop()
	}
	if !present {
		dcontext.GetLogger(ttles.ctx).Infof("Adding new scheduler entry for %s with ttl=%s", entry.Key, time.Until(entry.Expiry))
		ttles.refs[digestOf(entry.Key)]++
	}
	ttles.entries[entry.Key] = entry
	entry.timer = ttles.startTimer(entry, ttl)
	ttles.indexDirty = true
}

func (ttles *TTLExpirationScheduler) startTimer(entry *schedulerEntry, ttl time.Duration) *time.Timer {
	return time.AfterFunc(ttl, func() {
		// Expiry starts after the reconciler has scheduled all stored links.
		select {
		case <-ttles.ready:
		case <-ttles.doneChan:
			return
		}

		// Serialise with the expiry and the creation of links for the digest.
		defer ttles.LockDigest(digestOf(entry.Key))()

		ttles.Lock()
		defer ttles.Unlock()

		// A refresh replaced this entry after its timer fired.
		if ttles.entries[entry.Key] != entry {
			return
		}

		var f expiryFunc

		switch entry.EntryType {
		case entryTypeBlob:
			f = ttles.onBlobExpire
		case entryTypeManifest:
			f = ttles.onManifestExpire
		default:
			f = func(reference.Reference) error {
				return fmt.Errorf("scheduler entry type")
			}
		}

		ref, err := reference.Parse(entry.Key)
		if err == nil {
			// Release the lock: the callback does I/O and queries the scheduler.
			ttles.Unlock()
			err = f(ref)
			ttles.Lock()
			if err != nil {
				dcontext.GetLogger(ttles.ctx).Errorf("Scheduler error returned from OnExpire(%s): %s", entry.Key, err)
			}
		} else {
			dcontext.GetLogger(ttles.ctx).Errorf("Error unpacking reference: %s", err)
		}

		// The callback or a refresh scheduled the reference again.
		if ttles.entries[entry.Key] != entry {
			return
		}

		delete(ttles.entries, entry.Key)
		dgst := digestOf(entry.Key)
		ttles.refs[dgst]--
		if ttles.refs[dgst] == 0 {
			delete(ttles.refs, dgst)
		}
		ttles.indexDirty = true
	})
}

// digestOf returns the digest of an entry key, "<name>@<digest>".
func digestOf(key string) digest.Digest {
	return digest.Digest(key[strings.LastIndexByte(key, '@')+1:])
}

// Stop stops the scheduler.
func (ttles *TTLExpirationScheduler) Stop() error {
	ttles.Lock()
	defer ttles.Unlock()

	err := ttles.writeState()
	if err != nil {
		err = fmt.Errorf("error writing scheduler state: %w", err)
	}

	for _, entry := range ttles.entries {
		entry.timer.Stop()
	}

	close(ttles.doneChan)
	ttles.saveTimer.Stop()
	ttles.stopped = true
	return err
}

func (ttles *TTLExpirationScheduler) writeState() error {
	jsonBytes, err := json.Marshal(ttles.entries)
	if err != nil {
		return err
	}

	err = ttles.driver.PutContent(ttles.ctx, ttles.pathToStateFile, jsonBytes)
	if err != nil {
		return err
	}

	return nil
}

func (ttles *TTLExpirationScheduler) readState() error {
	if _, err := ttles.driver.Stat(ttles.ctx, ttles.pathToStateFile); err != nil {
		switch err := err.(type) {
		case driver.PathNotFoundError:
			return nil
		default:
			return err
		}
	}

	bytes, err := ttles.driver.GetContent(ttles.ctx, ttles.pathToStateFile)
	if err != nil {
		return err
	}

	err = json.Unmarshal(bytes, &ttles.entries)
	if err != nil {
		return err
	}

	clear(ttles.refs)
	for key := range ttles.entries {
		ttles.refs[digestOf(key)]++
	}
	return nil
}
