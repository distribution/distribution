package scheduler

import (
	"bytes"
	"context"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/distribution/distribution/v3"
	"github.com/distribution/distribution/v3/registry/storage"
	"github.com/distribution/distribution/v3/registry/storage/driver"
	"github.com/distribution/distribution/v3/registry/storage/driver/inmemory"
	"github.com/distribution/reference"
	"github.com/opencontainers/go-digest"
)

var errStorage = errors.New("storage unavailable")

type testDriver struct {
	driver.StorageDriver
	redirectDuration                  time.Duration
	beforeSave                        func() error
	beforeRemove                      func(context.Context)
	failUnlink, failRemove, failProbe bool
	walks, lists                      atomic.Int64
	beforeList                        func(string)
	beforeStat                        func(string) error
}

func (d *testDriver) RedirectGrace() time.Duration { return d.redirectDuration }

func (d *testDriver) PutContent(ctx context.Context, path string, b []byte) error {
	if path == checkpointPath && d.beforeSave != nil {
		if err := d.beforeSave(); err != nil {
			return err
		}
	}
	return d.StorageDriver.PutContent(ctx, path, b)
}

func (d *testDriver) Delete(ctx context.Context, path string) error {
	if d.failUnlink && strings.HasSuffix(path, "/link") || d.failRemove && strings.Contains(path, "/blobs/") {
		return errStorage
	}
	if d.beforeRemove != nil && strings.Contains(path, "/blobs/") {
		d.beforeRemove(ctx)
		if err := ctx.Err(); err != nil {
			return err
		}
	}
	return d.StorageDriver.Delete(ctx, path)
}

func (d *testDriver) GetContent(ctx context.Context, path string) ([]byte, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if d.failProbe && strings.HasSuffix(path, "/link") {
		return nil, errStorage
	}
	return d.StorageDriver.GetContent(ctx, path)
}

func (d *testDriver) Walk(ctx context.Context, path string, fn driver.WalkFn, opts ...func(*driver.WalkOptions)) error {
	d.walks.Add(1)
	return d.StorageDriver.Walk(ctx, path, fn, opts...)
}

func (d *testDriver) List(ctx context.Context, path string) ([]string, error) {
	d.lists.Add(1)
	if d.beforeList != nil {
		d.beforeList(path)
	}
	return d.StorageDriver.List(ctx, path)
}

func (d *testDriver) Stat(ctx context.Context, path string) (driver.FileInfo, error) {
	if d.beforeStat != nil {
		if err := d.beforeStat(path); err != nil {
			return nil, err
		}
	}
	return d.StorageDriver.Stat(ctx, path)
}

// Step the production worker explicitly to model a crash between any two
// storage operations, without the final checkpoint that Stop would write.
type mirror struct {
	t     *testing.T
	ctx   context.Context
	d     *testDriver
	ns    distribution.Namespace
	store storage.Cache
	c     *Cache
}

func newMirror(t *testing.T) *mirror {
	t.Helper()
	d := &testDriver{StorageDriver: inmemory.New()}
	ns, err := storage.NewRegistry(t.Context(), d, storage.EnableDelete)
	if err != nil {
		t.Fatal(err)
	}
	m := &mirror{t: t, ctx: t.Context(), d: d, ns: ns, store: storage.CacheFor(ns)}
	m.restart()
	return m
}

func (m *mirror) restart() {
	m.t.Helper()
	cp, err := readCheckpoint(m.ctx, m.d)
	if err != nil {
		m.t.Fatal(err)
	}
	m.c = newCache(m.d, m.store, time.Minute, cp)
}

func (m *mirror) startWorker(ttl time.Duration) {
	m.t.Helper()
	c, err := NewCache(m.ctx, m.d, m.store, ttl)
	if err != nil {
		m.t.Fatal(err)
	}
	m.c = c
}

func (m *mirror) acquire(k key) *Handle {
	m.t.Helper()
	a, err := m.c.Acquire(m.ctx, storage.CacheLink(k))
	if err != nil {
		m.t.Fatal(err)
	}
	return a
}

// write stores bytes directly, including when simulating a write outside
// the scheduler between two runs.
func (m *mirror) write(k key, data string) (digest.Digest, error) {
	m.t.Helper()
	name, err := reference.WithName(k.Repository)
	if err != nil {
		m.t.Fatal(err)
	}
	repo, err := m.ns.Repository(m.ctx, name)
	if err != nil {
		m.t.Fatal(err)
	}
	ctx := storage.WithPutDigestAlgorithm(m.ctx, k.Digest.Algorithm())
	desc, err := repo.Blobs(ctx).Put(ctx, "", []byte(data))
	return desc.Digest, err
}

func (m *mirror) put(repo, data string, afterWrite func() error) (key, error) {
	m.t.Helper()
	k := key{Repository: repo, Digest: digest.FromString(data)}
	a := m.acquire(k)
	defer a.Release()
	err := a.Publish(m.ctx, func() (digest.Digest, error) {
		dgst, err := m.write(k, data)
		if err == nil && afterWrite != nil {
			err = afterWrite()
		}
		return dgst, err
	})
	return k, err
}

func (m *mirror) publish(repo, data string) key {
	m.t.Helper()
	k, err := m.put(repo, data, nil)
	if err != nil {
		m.t.Fatal(err)
	}
	return k
}

// legacyAlias writes a SHA-512 layer link pointing at the SHA-256 digest.
// The target data may be missing.
func (m *mirror) legacyAlias(repo, data string) key {
	m.t.Helper()
	alias := key{Repository: repo, Digest: digest.SHA512.FromString(data)}
	path := "/docker/registry/v2/repositories/" + repo + "/_layers/sha512/" + alias.Digest.Encoded() + "/link"
	if err := m.d.PutContent(m.ctx, path, []byte(digest.FromString(data))); err != nil {
		m.t.Fatal(err)
	}
	return alias
}

type wantStored struct {
	link bool
	data bool // Physical bytes at the requested digest, even for an alias.
}

func (m *mirror) check(k key, want wantStored) {
	m.t.Helper()
	target, err := m.store.Resolve(m.ctx, storage.CacheLink(k))
	if err != nil || (target != "") != want.link {
		m.t.Fatalf("link %v: target %q, %v, want present=%t", k, target, err, want.link)
	}
	_, err = m.store.Stat(m.ctx, k.Digest)
	if want.data && err != nil || !want.data && !errors.Is(err, distribution.ErrBlobUnknown) {
		m.t.Fatalf("data %s: %v, want present=%t", k.Digest, err, want.data)
	}
}

func TestCacheExpiryFailures(t *testing.T) {
	m := newMirror(t)
	k := m.publish("one", "shared")
	now := m.c.schedule.links[k].Expiry
	m.c.tick(m.ctx, now.Add(-time.Second))
	m.d.beforeSave = func() error { return errStorage }
	m.c.tick(m.ctx, now)
	m.check(k, wantStored{link: true, data: true})
	if m.c.retryLinks[k] != nil {
		t.Fatal("failed save made an entry eligible for unlink")
	}

	m.d.beforeSave = nil
	m.d.failUnlink = true
	m.c.tick(m.ctx, now)
	m.check(k, wantStored{link: true, data: true})
	m.restart()
	// A link marked for removal may have been recreated before the crash.
	m.acquire(k).Release()
	m.d.failUnlink = false
	m.c.tick(m.ctx, time.Now())
	m.check(k, wantStored{link: true, data: true})
	m.d.failRemove = true
	m.c.tick(m.ctx, m.c.schedule.links[k].Expiry)
	m.check(k, wantStored{link: false, data: true})

	// A pull after a crash sees the missing link and fails to refill it.
	// It must leave the interrupted cleanup retryable.
	m.restart()
	a := m.acquire(k)
	if a.Local() {
		t.Fatal("missing link reported as a hit")
	}
	a.Release()
	m.c.tick(m.ctx, now.Add(-time.Hour))
	m.check(k, wantStored{link: false, data: true})
	m.restart()
	m.d.failRemove = false
	m.c.tick(m.ctx, now.Add(-time.Hour))
	m.check(k, wantStored{link: false, data: false})
}

func TestCacheFailedPublication(t *testing.T) {
	m := newMirror(t)
	stale := m.publish("one", "shared")
	if err := m.store.Unlink(m.ctx, storage.CacheLink(stale), stale.Digest); err != nil {
		t.Fatal(err)
	}
	for _, k := range []key{stale, {Repository: "one", Digest: digest.FromString("missing"), Manifest: true}} {
		a := m.acquire(k)
		ctx, cancel := context.WithCancel(m.ctx)
		err := a.Publish(ctx, func() (digest.Digest, error) {
			// The write failed before publishing a link. Its canceled
			// context must not prevent the scheduler from confirming that.
			cancel()
			return "", ctx.Err()
		})
		cancel()
		a.Release()
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("publishing %v: got %v, want cancellation", k, err)
		}
		if len(m.c.schedule.links) != 0 || m.c.reservations.busy(k.Digest) || len(m.c.schedule.owners) != 0 {
			t.Fatalf("failed publication left %v scheduled or reserved", k)
		}
	}
}

func TestCacheOverlappingMiss(t *testing.T) {
	m := newMirror(t)
	k := key{Repository: "one", Digest: digest.FromString("shared")}
	first := m.acquire(k)
	defer first.Release()
	m.d.failProbe = true
	m.acquire(k).Release()
	// A miss is specific to the repository and link kind.
	for _, other := range []key{
		{Repository: "two", Digest: k.Digest},
		{Repository: k.Repository, Digest: k.Digest, Manifest: true},
	} {
		if _, err := m.c.Acquire(m.ctx, storage.CacheLink(other)); !errors.Is(err, errStorage) {
			t.Fatalf("reused a miss for %v: %v", other, err)
		}
	}
	m.d.failProbe = false
	m.publish("one", "shared")
	if !first.Local() {
		t.Fatal("a concurrent fill did not supersede the miss")
	}
}

func TestCacheSaveDuringPublication(t *testing.T) {
	m := newMirror(t)
	k := m.publish("one", "shared")
	restored := m.publish("restored", "unchanged")
	m.c.tick(m.ctx, time.Now())
	m.restart()
	now := m.c.schedule.links[k].Expiry
	var added key
	m.d.beforeSave = func() error {
		// Verification alone must not invalidate the saved deadline.
		m.acquire(restored).Release()
		// Neither of these already-overdue instances is in the snapshot.
		added = m.publish("two", "other")
		m.c.mu.Lock()
		defer m.c.mu.Unlock()
		m.c.schedule.set(k, newEntry(k, k.Digest, now))
		return nil
	}
	m.c.tick(m.ctx, now.Add(time.Hour))
	m.check(k, wantStored{link: true, data: true})
	m.check(added, wantStored{link: true, data: true})
	m.check(restored, wantStored{link: false, data: false})
	m.d.beforeSave = nil
	m.c.tick(m.ctx, now.Add(time.Hour))
	m.check(k, wantStored{link: false, data: false})
	m.check(added, wantStored{link: false, data: false})
}

func TestCacheUseDuringExpiry(t *testing.T) {
	m := newMirror(t)
	k := m.publish("one", "shared")
	other := m.publish("three", "other")
	a := m.acquire(k)
	now := m.c.schedule.links[other].Expiry
	m.c.tick(m.ctx, now)
	m.check(k, wantStored{link: true, data: true})
	m.check(other, wantStored{link: false, data: false})
	a.Release()

	m.c.ttl += time.Minute // Both writes can occur on the same clock tick.
	// Commit has published its link, but has not returned to the caller.
	b, err := m.put("two", "shared", func() error {
		// An existing owner can still read without waiting for this commit.
		reader := m.acquire(k)
		if !reader.Local() {
			t.Fatal("verified owner unavailable during another publication")
		}
		// Releasing the reader twice must leave the writer's reservation intact.
		reader.Release()
		reader.Release()
		m.c.tick(m.ctx, now)
		m.check(k, wantStored{link: true, data: true})
		m.d.failProbe = true
		return errStorage
	})
	if !errors.Is(err, errStorage) {
		t.Fatalf("got %v, want commit failure", err)
	}
	m.c.tick(m.ctx, now)
	m.d.failProbe = false
	// The tentative owner protects the data even when the first link expires.
	m.check(b, wantStored{link: true, data: true})
	a = m.acquire(b)
	if !a.Local() {
		t.Fatal("failed to recover a published link")
	}
	a.Release()
	m.c.tick(m.ctx, now)
	m.check(k, wantStored{link: false, data: true})
	m.check(b, wantStored{link: true, data: true})
	m.c.tick(m.ctx, m.c.schedule.links[b].Expiry)
	m.check(b, wantStored{link: false, data: false})
}

func TestCacheCancelDuringPublication(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		m := newMirror(t)
		link := storage.CacheLink{Repository: "one", Digest: digest.FromString("shared")}
		writer := m.acquire(key(link))
		defer writer.Release()
		waiter := m.acquire(key(link))
		defer waiter.Release()
		err := writer.Publish(m.ctx, func() (digest.Digest, error) {
			ctx, cancel := context.WithCancel(m.ctx)
			errs := make(chan error, 2)
			go func() {
				a, err := m.c.Acquire(ctx, link)
				a.Release()
				errs <- err
			}()
			go func() {
				errs <- waiter.Publish(ctx, func() (digest.Digest, error) {
					t.Error("canceled publication reached storage")
					return "", errStorage
				})
			}()
			synctest.Wait()
			cancel()
			for range 2 {
				if err := <-errs; !errors.Is(err, context.Canceled) {
					t.Fatalf("waiting for publication: %v", err)
				}
			}
			return "", errStorage
		})
		if !errors.Is(err, errStorage) {
			t.Fatal(err)
		}
	})
}

func TestCachePublicationDuringRemoval(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		m := newMirror(t)
		k := m.publish("one", "shared")
		// The scheduler has yet to discover this legacy alias.
		alias := m.legacyAlias("other", "shared")
		removing, resume := make(chan struct{}), make(chan struct{})
		m.d.beforeRemove = func(context.Context) {
			close(removing)
			<-resume
		}
		go m.c.tick(m.ctx, m.c.schedule.links[k].Expiry)
		<-removing

		other := m.publish("three", "independent")
		m.check(other, wantStored{link: true, data: true})
		next := key{Repository: "two", Digest: k.Digest}

		// Cancellation while waiting for the target must release the alias.
		ctx, cancel := context.WithCancel(m.ctx)
		result := make(chan error, 1)
		go func() {
			a, err := m.c.Acquire(ctx, storage.CacheLink(alias))
			a.Release()
			result <- err
		}()
		synctest.Wait()
		cancel()
		if err := <-result; !errors.Is(err, context.Canceled) || m.c.reservations.busy(alias.Digest) {
			t.Fatalf("cancelling alias lookup: %v, reservations %v", err, m.c.reservations)
		}
		if _, err := m.c.Acquire(ctx, storage.CacheLink(next)); !errors.Is(err, context.Canceled) {
			t.Fatalf("waiting for expiry: %v", err)
		}
		acquired := make(chan *Handle, 1)
		go func() {
			a, err := m.c.Acquire(m.ctx, storage.CacheLink(next))
			if err != nil {
				t.Error(err)
			}
			acquired <- a
		}()
		synctest.Wait()
		select {
		case <-acquired:
			t.Fatal("acquired data still being deleted")
		default:
		}
		close(resume)
		a := <-acquired
		defer a.Release()
		if a.Local() {
			t.Fatal("acquired a removed link")
		}
		m.publish("two", "shared")
		m.check(next, wantStored{link: true, data: true})
	})
}

func TestCacheStartupWithoutWalk(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		m := newMirror(t)
		k := m.publish("one", "shared")
		m.c.tick(m.ctx, time.Now())
		m.d.failProbe = true
		m.startWorker(time.Minute)
		defer m.c.Stop()
		synctest.Wait()
		if m.d.walks.Load() != 0 || m.d.lists.Load() != 0 {
			t.Fatal("startup enumerated storage")
		}
		if _, err := m.c.Acquire(m.ctx, storage.CacheLink(k)); !errors.Is(err, errStorage) {
			t.Fatalf("first lookup: %v", err)
		}
		if m.c.schedule.owners[k.Digest] != 1 {
			t.Fatal("transient read error removed an owner")
		}
		m.d.failProbe = false
		var saves atomic.Int64
		m.d.beforeSave = func() error { saves.Add(1); return nil }
		a := m.acquire(k)
		if !a.Local() {
			t.Fatal("restored link missing")
		}
		a.Release()
		m.d.failProbe = true
		m.acquire(k).Release()
		m.d.failProbe = false
		time.Sleep(indexSaveFrequency)
		synctest.Wait()
		if n := saves.Load(); n != 0 {
			t.Fatalf("read-only verification triggered %d schedule writes", n)
		}
		time.Sleep(time.Minute - indexSaveFrequency)
		synctest.Wait()
		m.check(k, wantStored{link: false, data: false})
	})
}

func TestCacheRejectsInvalidCheckpoint(t *testing.T) {
	m := newMirror(t)
	dgst := digest.FromString("layer").String()
	link := `{"b/one@` + dgst + `":{"expiry":"2026-01-01T00:00:00Z"}}`
	for _, raw := range []string{
		`{"version":2,"entries":`,
		`{"version":3,"entries":{}}`,
		`{"version":2,"entries":{"d/` + dgst + `":{"expiry":"2026-01-01T00:00:00Z"}}}`,
		`{"version":2,"entries":{},"pending":{"b/one@` + dgst + `":null}}`,
		`{"version":2,"entries":{},"deletions":["invalid"]}`,
		`{"version":2,"entries":` + link + `,"pending":` + link + `}`,
	} {
		if err := m.d.PutContent(m.ctx, checkpointPath, []byte(raw)); err != nil {
			t.Fatal(err)
		}
		if c, err := NewCache(m.ctx, m.d, m.store, time.Minute); err == nil {
			c.Stop()
			t.Fatalf("accepted invalid checkpoint %s", raw)
		}
		if got, err := m.d.GetContent(m.ctx, checkpointPath); err != nil || string(got) != raw {
			t.Fatalf("startup changed an invalid checkpoint: %q, %v", got, err)
		}
	}
}

func TestCacheStopBeforeFirstTick(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		m := newMirror(t)
		m.startWorker(time.Second)
		k := m.publish("one", "shared")
		time.Sleep(2 * time.Second)
		if err := m.c.Stop(); err != nil {
			t.Fatal(err)
		}
		m.restart()
		m.c.tick(m.ctx, time.Now())
		m.check(k, wantStored{link: false, data: false})
	})
}

func TestCacheStopDuringRemoval(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		m := newMirror(t)
		removing := make(chan struct{})
		m.d.beforeRemove = func(ctx context.Context) {
			close(removing)
			<-ctx.Done()
		}
		m.startWorker(time.Second)
		expired := m.publish("one", "expired")
		<-removing
		live := m.publish("two", "live")
		if err := m.c.Stop(); err != nil {
			t.Fatal(err)
		}
		m.check(expired, wantStored{link: false, data: true})

		// The final save must preserve both the interrupted deletion and
		// a fill completed while the deletion was blocked.
		m.d.beforeRemove = nil
		m.restart()
		m.c.tick(m.ctx, time.Now())
		m.check(expired, wantStored{link: false, data: false})
		m.check(live, wantStored{link: true, data: true})
		m.c.tick(m.ctx, time.Now().Add(time.Second))
		m.check(live, wantStored{link: false, data: false})
	})
}

func TestCacheUpgrade(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		m := newMirror(t)
		// The upgrade also turned off redirects. An older signed URL
		// must outlive both imported deadlines.
		m.d.redirectDuration = time.Minute
		k := m.publish("one", "shared")
		name := k.Repository + "@" + k.Digest.String()
		until := time.Now().Add(10 * time.Second)
		alias := m.legacyAlias("two", "shared")
		aliasName := alias.Repository + "@" + alias.Digest.String()
		missing := "gone@" + alias.Digest.String()
		writeLegacy := func(other schedulerEntry) []byte {
			t.Helper()
			legacy, err := json.Marshal(map[string]schedulerEntry{
				name:      {Key: name, Expiry: until, EntryType: entryTypeBlob},
				missing:   {Key: missing, Expiry: until, EntryType: entryTypeBlob},
				other.Key: other,
			})
			if err != nil {
				t.Fatal(err)
			}
			if err := m.d.PutContent(m.ctx, legacyPath, legacy); err != nil {
				t.Fatal(err)
			}
			return legacy
		}

		// A malformed owner must not leave a partially imported schedule.
		for _, bad := range []schedulerEntry{
			{Key: "two:latest", Expiry: until},
			{Key: aliasName},
			{Key: aliasName, Expiry: until, EntryType: -1},
		} {
			writeLegacy(bad)
			c, err := NewCache(m.ctx, m.d, m.store, time.Hour)
			if err == nil || !strings.Contains(err.Error(), bad.Key) {
				c.Stop()
				t.Fatalf("expected an error identifying %q, got %v", bad.Key, err)
			}
			if _, err := m.d.GetContent(m.ctx, checkpointPath); !errors.As(err, new(driver.PathNotFoundError)) {
				t.Fatalf("expected no checkpoint after failed import, got %v", err)
			}
		}

		legacy := writeLegacy(schedulerEntry{Key: aliasName, Expiry: until.Add(10 * time.Second), EntryType: entryTypeBlob})
		m.startWorker(time.Hour)
		defer m.c.Stop()
		if len(m.c.schedule.links) != 2 {
			t.Fatalf("expected only the two existing links, got %v", m.c.schedule.links)
		}
		m.acquire(k).Release()
		// The SHA-512 alias has its own deadline but shares the SHA-256 data.
		time.Sleep(10 * time.Second)
		synctest.Wait()
		m.check(k, wantStored{link: false, data: true})
		m.check(alias, wantStored{link: true, data: false})
		time.Sleep(10 * time.Second)
		synctest.Wait()
		m.check(alias, wantStored{link: false, data: false})
		m.check(k, wantStored{link: false, data: true})
		time.Sleep(40 * time.Second)
		synctest.Wait()
		m.check(k, wantStored{link: false, data: false})
		raw, err := m.d.GetContent(m.ctx, legacyPath)
		if err != nil || !bytes.Equal(raw, legacy) {
			t.Fatalf("changed legacy file: %v", err)
		}
		if m.d.walks.Load() != 0 || m.d.lists.Load() != 0 {
			t.Fatal("upgrade enumerated storage")
		}
	})
}

func TestCacheUpgradeWithExpiryDisabled(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		m := newMirror(t)
		first := m.publish("one", "shared")
		name := first.Repository + "@" + first.Digest.String()
		legacy, err := json.Marshal(map[string]schedulerEntry{
			name: {Key: name, Expiry: time.Now().Add(time.Second), EntryType: entryTypeBlob},
		})
		if err != nil {
			t.Fatal(err)
		}
		if err := m.d.PutContent(m.ctx, legacyPath, legacy); err != nil {
			t.Fatal(err)
		}

		// The old timer knows nothing about links added while expiry is off.
		m.startWorker(0)
		second := m.publish("two", "shared")
		m.startWorker(time.Hour)
		defer m.c.Stop()
		time.Sleep(indexSaveFrequency)
		synctest.Wait()
		m.check(second, wantStored{link: true, data: true})
		m.check(first, wantStored{link: true, data: true})
	})
}

func TestCacheSweep(t *testing.T) {
	m := newMirror(t)
	m.c.ttl = time.Hour
	known := m.publish("one", "shared")
	m.c.tick(m.ctx, time.Now())
	forgotten := m.publish("two", "not saved")
	m.restart()
	// Leave only the data, like a crash before the link was written.
	if err := m.store.Unlink(m.ctx, storage.CacheLink(forgotten), forgotten.Digest); err != nil {
		t.Fatal(err)
	}
	other := m.publish("three", "still linked")
	m.restart()
	now := time.Now()
	old := now.Add(2 * m.c.ttl)
	m.d.beforeStat = func(p string) error {
		if strings.Contains(p, known.Digest.Encoded()) {
			t.Fatal("checked data for a known owner")
		}
		return nil
	}
	m.scan(known, old)
	m.d.beforeStat = nil
	m.scan(forgotten, now)
	m.c.tick(m.ctx, now)
	m.check(forgotten, wantStored{link: false, data: true})
	m.scan(forgotten, old)
	m.scan(other, old)
	m.c.tick(m.ctx, old)
	m.check(forgotten, wantStored{link: false, data: false})
	m.check(other, wantStored{link: true, data: false})
	m.check(known, wantStored{link: true, data: true})
	m.publish("three", "still linked")
	m.check(other, wantStored{link: true, data: true})
}

func (m *mirror) scan(k key, now time.Time) {
	m.t.Helper()
	hexDigest, err := hex.DecodeString(k.Digest.Encoded())
	if err != nil {
		m.t.Fatal(err)
	}
	if err := m.c.sweepPrefix(m.ctx, k.Digest.Algorithm(), hexDigest[0], now); err != nil {
		m.t.Fatal(err)
	}
}

func TestCacheSweepRechecksUse(t *testing.T) {
	for _, scenario := range []string{"read", "publish", "redirect", "failed save", "failed removal"} {
		t.Run(scenario, func(t *testing.T) {
			m := newMirror(t)
			k := m.publish("one", "shared")
			m.restart()
			old := time.Now().Add(time.Hour)
			m.scan(k, old)
			switch scenario {
			case "read":
				// A cold pull protects the physical target before Commit.
				a := m.acquire(key{Repository: "other", Digest: k.Digest})
				m.c.tick(m.ctx, old)
				m.check(k, wantStored{link: true, data: true})
				a.Release()
			case "publish":
				var b key
				m.d.beforeSave = func() error {
					m.d.beforeSave = nil
					b = m.publish("other", "shared")
					return nil
				}
				m.c.tick(m.ctx, time.Now())
				m.check(b, wantStored{link: true, data: true})
			case "redirect":
				m.c.redirectDeadlines[k.Digest] = old.Add(time.Minute)
				m.c.tick(m.ctx, old)
				m.check(k, wantStored{link: true, data: true})
			case "failed save":
				m.d.beforeSave = func() error { return errStorage }
				m.c.tick(m.ctx, old)
				m.check(k, wantStored{link: true, data: true})
				m.d.beforeSave = nil
			case "failed removal":
				m.d.failRemove = true
				m.c.tick(m.ctx, old)
				m.check(k, wantStored{link: true, data: true})
				m.restart()
				m.d.failRemove = false
			}
			m.c.tick(m.ctx, old.Add(time.Hour))
			m.check(k, wantStored{link: true, data: false})
		})
	}
}

func TestCacheRequeueDuringCheckpoint(t *testing.T) {
	m := newMirror(t)
	k := m.publish("one", "object")
	m.restart()
	now := time.Now().Add(time.Hour)
	m.scan(k, now)
	m.d.beforeSave = func() error {
		m.d.beforeSave = nil
		// A pull adopts the blob, cancelling its deletion. The link then
		// disappears and the next sweep queues the same digest again.
		a := m.acquire(k)
		if err := m.store.Unlink(m.ctx, storage.CacheLink(k), k.Digest); err != nil {
			return err
		}
		err := a.Publish(m.ctx, func() (digest.Digest, error) { return "", errStorage })
		a.Release()
		if !errors.Is(err, errStorage) {
			t.Fatalf("failed refill returned %v", err)
		}
		m.scan(k, now)
		return nil
	}
	m.c.tick(m.ctx, now)
	m.check(k, wantStored{link: false, data: true})
	m.c.tick(m.ctx, now)
	m.check(k, wantStored{link: false, data: false})
}

func dataForPrefix(prefix byte, label string) string {
	want := fmt.Sprintf("%02x", prefix)
	for i := 0; ; i++ {
		data := fmt.Sprintf("%s-%d", label, i)
		if strings.HasPrefix(digest.FromString(data).Encoded(), want) {
			return data
		}
	}
}

func TestCacheSweepTimer(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		m := newMirror(t)
		now := time.Now()
		first := now.Truncate(sweepInterval).Add(sweepInterval)
		prefix := byte(first.Unix() / int64(sweepInterval/time.Second))
		k := m.publish("one", dataForPrefix(prefix, "first"))
		next := m.publish("two", dataForPrefix(prefix+1, "second"))
		// Discard both timers and let the normal workers reclaim the data.
		m.startWorker(time.Second)
		defer m.c.Stop()
		synctest.Wait()
		m.c.mu.Lock()
		m.c.redirectDeadlines[digest.FromString("untracked")] = first
		m.c.redirectDeadlines[next.Digest] = first.Add(sweepInterval)
		m.c.mu.Unlock()
		time.Sleep(first.Sub(now) + 2*indexSaveFrequency)
		synctest.Wait()
		m.c.mu.Lock()
		if len(m.c.redirectDeadlines) != 1 || m.c.redirectDeadlines[next.Digest].IsZero() {
			t.Errorf("remaining redirect deadlines: %v", m.c.redirectDeadlines)
		}
		m.c.mu.Unlock()
		m.check(k, wantStored{link: true, data: false})
		m.check(next, wantStored{link: true, data: true})
		time.Sleep(sweepInterval)
		synctest.Wait()
		m.check(next, wantStored{link: true, data: false})
		if m.d.lists.Load() != 6 || m.d.walks.Load() != 0 {
			t.Fatalf("two intervals: %d lists, %d walks", m.d.lists.Load(), m.d.walks.Load())
		}
	})
}

func TestCacheSweepDuringLookup(t *testing.T) {
	m := newMirror(t)
	k := m.publish("one", "shared")
	m.restart()
	m.d.beforeStat = func(string) error {
		m.d.beforeStat = nil
		m.acquire(k).Release()
		return nil
	}
	m.scan(k, time.Now().Add(time.Hour))
	if _, queued := m.c.schedule.deletions[k.Digest]; m.c.schedule.links[k] == nil || queued {
		t.Fatal("queued a blob adopted during the age check")
	}
}

func TestCacheSweepStatFailure(t *testing.T) {
	m := newMirror(t)
	a := m.publish("one", dataForPrefix(0xff, "one"))
	b := m.publish("two", dataForPrefix(0xff, "two"))
	m.restart()
	m.d.beforeStat = func(p string) error {
		if strings.Contains(p, a.Digest.Encoded()) {
			return errStorage
		}
		return nil
	}
	now := time.Now().Add(time.Hour)
	if err := m.c.sweepPrefix(m.ctx, digest.SHA256, 0xff, now); !errors.Is(err, errStorage) {
		t.Fatalf("sweep: %v, want stat error", err)
	}
	m.d.beforeStat = nil
	m.c.tick(m.ctx, now)
	m.check(a, wantStored{link: true, data: true})
	m.check(b, wantStored{link: true, data: false})
	m.scan(a, now)
	m.c.tick(m.ctx, now)
	m.check(a, wantStored{link: true, data: false})
}

func TestCacheSlowExpiry(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		m := newMirror(t)
		keys := []key{m.publish("one", "first"), m.publish("two", "second")}
		now := m.c.schedule.links[keys[1]].Expiry
		var added key
		m.d.beforeRemove = func(context.Context) {
			if added.Digest == "" {
				time.Sleep(2 * indexSaveFrequency)
				added = m.publish("three", "new")
				return
			}
			// The new link must be saved before the second slow deletion.
			cp, err := readCheckpoint(m.ctx, m.d)
			if err != nil || cp.Entries[added] == nil {
				t.Fatalf("missing publication during slow expiry: %v", err)
			}
		}
		m.c.tick(m.ctx, now)
		// Saving the new link after a clock change must keep the other deletion pending.
		m.c.tick(m.ctx, now.Add(-time.Hour))
		m.check(added, wantStored{link: true, data: true})
		for _, k := range keys {
			m.check(k, wantStored{link: false, data: false})
		}
	})
}

func TestCacheSlowSweep(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		m := newMirror(t)
		started, resume := make(chan struct{}), make(chan struct{})
		m.d.beforeList = func(p string) {
			if m.d.lists.Load() == 1 {
				close(started)
				<-resume
			}
		}
		m.startWorker(10 * time.Second)
		defer m.c.Stop()
		<-started
		defer close(resume)
		k := m.publish("one", "shared")
		time.Sleep(10 * time.Second)
		synctest.Wait()
		m.check(k, wantStored{link: false, data: false})
	})
}

func TestCacheRestoresLegacyAlias(t *testing.T) {
	m := newMirror(t)
	k := m.publish("one", "shared")
	m.c.tick(m.ctx, time.Now())
	alias := m.legacyAlias("two", "shared")
	m.restart()
	m.c.ttl += time.Minute // The alias must outlive the original link.
	a := m.acquire(alias)
	// A read through the alias also protects the native digest.
	m.c.tick(m.ctx, m.c.schedule.links[k].Expiry)
	m.check(k, wantStored{link: true, data: true})
	err := a.Publish(m.ctx, func() (digest.Digest, error) {
		t.Fatal("rewrote a healthy alias")
		return "", nil
	})
	a.Release()
	if err != nil {
		t.Fatal(err)
	}
	m.c.tick(m.ctx, m.c.schedule.links[k].Expiry)
	m.check(k, wantStored{link: false, data: true})
	// Conversely, expiry of the alias must wait for a native request.
	reader := m.acquire(k)
	m.c.tick(m.ctx, m.c.schedule.links[alias].Expiry)
	m.check(k, wantStored{link: false, data: true})
	reader.Release()
	m.d.failRemove = true
	m.c.tick(m.ctx, m.c.schedule.links[alias].Expiry)
	m.c.tick(m.ctx, time.Now())
	m.restart()
	m.d.failRemove = false
	m.c.tick(m.ctx, time.Now())
	m.check(k, wantStored{link: false, data: false})
}

func TestCacheRedirectAfterAliasRefill(t *testing.T) {
	m := newMirror(t)
	m.c.redirects.Duration = 20 * time.Minute
	native := m.legacyAlias("one", "shared")

	// The first request reserves a missing legacy target. A concurrent
	// request refills the link under its native digest before the 307.
	reader := m.acquire(native)
	writer := m.acquire(native)
	err := writer.Publish(m.ctx, func() (digest.Digest, error) {
		return m.write(native, "shared")
	})
	writer.Release()
	if err != nil {
		t.Fatal(err)
	}
	reader.Redirected()
	reader.Release()
	m.c.tick(m.ctx, time.Now().Add(2*time.Minute))
	m.check(native, wantStored{link: false, data: true})
	m.c.tick(m.ctx, time.Now().Add(m.c.redirects.Duration))
	m.check(native, wantStored{link: false, data: false})
}

func TestCacheRecoveryChangedTarget(t *testing.T) {
	m := newMirror(t)
	direct := m.publish("one", "shared")
	alias := key{Repository: "two", Digest: digest.SHA512.FromString("shared")}
	// The old alias deadline must not apply to a native upload on restart.
	deadline := time.Now().Add(-time.Hour)
	m.c.schedule.set(alias, newEntry(alias, direct.Digest, deadline))
	if err := m.c.save(m.ctx, deadline.Add(-time.Minute)); err != nil {
		t.Fatal(err)
	}
	if _, err := m.write(alias, "shared"); err != nil {
		t.Fatal(err)
	}
	m.restart()
	m.c.tick(m.ctx, time.Now())
	m.check(alias, wantStored{link: true, data: true})
	if got := m.c.schedule.links[alias].target(alias); got != alias.Digest {
		t.Fatalf("restored old alias target %s", got)
	}
	m.c.tick(m.ctx, time.Now().Add(time.Hour))
	m.check(alias, wantStored{link: false, data: false})
	m.check(direct, wantStored{link: false, data: false})
}

func TestCacheRecoveryMissingLink(t *testing.T) {
	m := newMirror(t)
	k := m.publish("one", "shared")
	m.c.tick(m.ctx, time.Now())
	if err := m.store.Unlink(m.ctx, storage.CacheLink(k), k.Digest); err != nil {
		t.Fatal(err)
	}
	m.restart()
	m.c.tick(m.ctx, time.Now().Add(time.Hour))
	m.check(k, wantStored{link: false, data: true})
	if len(m.c.schedule.links) != 0 || len(m.c.schedule.deletions) != 0 {
		t.Fatal("missing link retained as an owner")
	}
}

func TestCacheRetryRestoredUnlink(t *testing.T) {
	m := newMirror(t)
	removed := m.publish("one", "removed")
	intact := m.publish("one", "intact")
	m.c.tick(m.ctx, time.Now())
	m.restart()

	expiry := m.c.schedule.links[intact].Expiry
	m.d.failUnlink = true
	m.c.tick(m.ctx, expiry)
	m.d.failUnlink = false
	// One delete reached storage despite the error. The other didn't.
	if err := m.store.Unlink(m.ctx, storage.CacheLink(removed), removed.Digest); err != nil {
		t.Fatal(err)
	}
	// A pull that doesn't refill the missing link must leave cleanup pending.
	m.acquire(removed).Release()
	m.c.tick(m.ctx, expiry.Add(indexSaveFrequency))
	m.check(removed, wantStored{link: false, data: false})
	m.check(intact, wantStored{link: false, data: false})
}

func TestCacheRefillAfterLostUnlinkReply(t *testing.T) {
	m := newMirror(t)
	k := m.publish("one", "shared")
	expiry := m.c.schedule.links[k].Expiry
	m.d.failUnlink = true
	m.c.tick(m.ctx, expiry)
	m.d.failUnlink = false
	// Storage removed the link but the worker still sees a retryable error.
	if err := m.store.Unlink(m.ctx, storage.CacheLink(k), k.Digest); err != nil {
		t.Fatal(err)
	}
	reader := m.acquire(k)
	if reader.Local() {
		t.Fatal("missing link reported as a hit after a failed unlink")
	}
	reader.Release()
	m.publish("one", "shared")
	if err := m.c.expire(m.ctx, k, m.c.retryLinks[k], expiry); err != nil {
		t.Fatal(err)
	}
	m.check(k, wantStored{link: true, data: true})
	m.c.tick(m.ctx, time.Now())
	m.check(k, wantStored{link: true, data: true})
	m.c.tick(m.ctx, m.c.schedule.links[k].Expiry)
	m.check(k, wantStored{link: false, data: false})
}

func TestCacheRefillCancelsPendingRemoval(t *testing.T) {
	m := newMirror(t)
	k := m.publish("one", "shared")
	m.d.failRemove = true
	m.c.tick(m.ctx, m.c.schedule.links[k].Expiry)
	m.check(k, wantStored{link: false, data: true})
	m.d.failRemove = false
	if err := m.c.save(m.ctx, time.Now()); err != nil {
		t.Fatal(err)
	}
	// Both fills miss the checkpoint. The restart restores one pending
	// deletion and the next sweep queues the other.
	refill := m.publish("two", "shared")
	swept := m.publish("three", "untracked")
	m.restart()
	m.scan(swept, time.Now().Add(m.c.ttl))

	m.acquire(refill).Release()
	m.acquire(swept).Release()
	m.c.tick(m.ctx, time.Now())
	m.check(refill, wantStored{link: true, data: true})
	m.check(swept, wantStored{link: true, data: true})
	m.c.tick(m.ctx, time.Now().Add(m.c.ttl))
	m.check(refill, wantStored{link: false, data: false})
	m.check(swept, wantStored{link: false, data: false})
}

func TestCacheRedirectsBeforeEnablingExpiry(t *testing.T) {
	m := newMirror(t)
	m.d.redirectDuration = 20 * time.Minute
	k := m.publish("one", "shared")
	ns, err := storage.NewRegistry(m.ctx, m.d, storage.EnableRedirect)
	if err != nil {
		t.Fatal(err)
	}
	// A fresh mirror with expiry disabled must not need checkpoint writes.
	m.d.beforeSave = func() error { return errStorage }
	if _, err := NewCache(m.ctx, m.d, storage.CacheFor(ns), 0); err != nil {
		t.Fatal(err)
	}
	m.d.beforeSave = nil
	// Restart with deletion enabled and redirects disabled.
	m.startWorker(time.Minute)
	if err := m.c.Stop(); err != nil {
		t.Fatal(err)
	}
	// A second restart must still honour the original redirect deadline.
	m.restart()
	now := time.Now()
	m.scan(k, now.Add(5*time.Minute))
	if m.d.lists.Load() != 0 {
		t.Fatal("listed blobs while earlier redirects were still protected")
	}
	m.c.tick(m.ctx, now.Add(5*time.Minute))
	m.check(k, wantStored{link: true, data: true})
	m.scan(k, now.Add(21*time.Minute))
	m.c.tick(m.ctx, now.Add(21*time.Minute))
	m.check(k, wantStored{link: true, data: false})
}

func TestCacheDisabled(t *testing.T) {
	for _, tc := range []struct {
		name string
		ttl  time.Duration
	}{
		{"zero TTL", 0},
		{"deletion disabled", time.Hour},
	} {
		t.Run(tc.name, func(t *testing.T) {
			m := newMirror(t)
			// The previous run could issue redirects. The next one cannot.
			m.c.redirects.Duration = 20 * time.Minute
			pending := m.publish("two", "other")
			m.d.failRemove = true
			m.c.tick(m.ctx, m.c.schedule.links[pending].Expiry)
			expiring := m.publish("one", "shared")
			m.c.ttl = time.Hour
			live := m.publish("two", "shared")
			// Stop after unlinking, while the last checkpoint still
			// contains a pending unlink, a live owner and a pending blob removal.
			m.c.tick(m.ctx, m.c.schedule.links[expiring].Expiry)
			m.check(expiring, wantStored{link: false, data: true})
			m.check(pending, wantStored{link: false, data: true})
			store := m.store
			if tc.ttl != 0 {
				ns, err := storage.NewRegistry(m.ctx, m.d)
				if err != nil {
					t.Fatal(err)
				}
				store = storage.CacheFor(ns)
			}
			c, err := NewCache(m.ctx, m.d, store, tc.ttl)
			if err != nil || c != nil {
				t.Fatalf("disabled scheduler: %v, %v", c, err)
			}
			refill := key{Repository: "three", Digest: pending.Digest}
			if _, err := m.write(refill, "other"); err != nil {
				t.Fatal(err)
			}
			m.d.failRemove = false
			m.restart()
			if len(m.c.schedule.links) != 0 {
				t.Fatalf("restored deadlines from before expiry was disabled: %v", m.c.schedule.links)
			}
			if got := m.c.redirects.Duration; got != 20*time.Minute {
				t.Fatalf("redirect duration after disabling expiry: got %v, want 20m", got)
			}
			m.c.tick(m.ctx, time.Now())
			m.check(live, wantStored{link: true, data: true})
			m.check(refill, wantStored{link: true, data: true})
		})
	}
}
