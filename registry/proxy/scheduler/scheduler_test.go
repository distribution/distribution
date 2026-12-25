package scheduler

import (
	"encoding/json"
	"errors"
	"fmt"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/distribution/reference"
	"github.com/opencontainers/go-digest"

	"github.com/distribution/distribution/v3/internal/dcontext"
	"github.com/distribution/distribution/v3/registry/storage/driver/inmemory"
)

func testRefs(t *testing.T) (reference.Reference, reference.Reference, reference.Reference) {
	ref1, err := reference.Parse("testrepo@sha256:aaaaeaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa")
	if err != nil {
		t.Fatalf("could not parse reference: %v", err)
	}

	ref2, err := reference.Parse("testrepo@sha256:bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb")
	if err != nil {
		t.Fatalf("could not parse reference: %v", err)
	}

	ref3, err := reference.Parse("testrepo@sha256:cccccccccccccccccccccccccccccccccccccccccccccccccccccccccccccccc")
	if err != nil {
		t.Fatalf("could not parse reference: %v", err)
	}

	return ref1, ref2, ref3
}

func testRefsN(t *testing.T, n int) []reference.Canonical {
	refs := make([]reference.Canonical, 0, n)
	for i := range n {
		name := "testrepo@sha256:" + fmt.Sprintf("%064d", i)

		ref, err := reference.Parse(name)
		if err != nil {
			t.Fatalf("could not parse reference: %v", err)
		}

		canonical, ok := ref.(reference.Canonical)
		if !ok {
			t.Fatalf("not canonical reference: %v", ref)
		}

		refs = append(refs, canonical)
	}

	return refs
}

func TestSchedule(t *testing.T) {
	refs := testRefsN(t, 20)
	timeUnit := time.Millisecond

	remainingRepos := map[string]bool{}
	for _, ref := range refs {
		remainingRepos[ref.String()] = true
	}

	var mu sync.Mutex
	s := New(dcontext.Background(), inmemory.New(), "/ttl")
	deleteFunc := func(repoName reference.Reference) error {
		if len(remainingRepos) == 0 {
			t.Fatal("Incorrect expiry count")
		}
		_, ok := remainingRepos[repoName.String()]
		if !ok {
			t.Fatalf("Trying to remove nonexistent repo: %s", repoName)
		}
		t.Log("removing", repoName)
		mu.Lock()
		delete(remainingRepos, repoName.String())
		mu.Unlock()

		return nil
	}
	s.onBlobExpire = deleteFunc
	err := s.Start()
	if err != nil {
		t.Fatalf("Error starting ttlExpirationScheduler: %s", err)
	}

	for i, ref := range refs {
		_ = s.AddBlob(ref, time.Duration(i)*timeUnit)
	}

	// Ensure all repos are deleted
	<-time.After(50 * timeUnit)

	mu.Lock()
	defer mu.Unlock()
	if len(remainingRepos) != 0 {
		t.Fatalf("Repositories remaining: %#v", remainingRepos)
	}
}

func TestRestoreOld(t *testing.T) {
	ref1, ref2, _ := testRefs(t)
	remainingRepos := map[string]bool{
		ref1.String(): true,
		ref2.String(): true,
	}

	var wg sync.WaitGroup
	wg.Add(len(remainingRepos))
	var mu sync.Mutex
	deleteFunc := func(r reference.Reference) error {
		mu.Lock()
		defer mu.Unlock()
		if r.String() == ref1.String() && len(remainingRepos) == 2 {
			t.Errorf("ref1 should not be removed first")
		}
		_, ok := remainingRepos[r.String()]
		if !ok {
			t.Fatalf("Trying to remove nonexistent repo: %s", r)
		}
		delete(remainingRepos, r.String())
		wg.Done()
		return nil
	}

	timeUnit := time.Millisecond
	serialized, err := json.Marshal(&map[string]schedulerEntry{
		ref1.String(): {
			Expiry:    time.Now().Add(10 * timeUnit),
			Key:       ref1.String(),
			EntryType: 0,
		},
		ref2.String(): {
			Expiry:    time.Now().Add(-3 * timeUnit), // TTL passed, should be removed first
			Key:       ref2.String(),
			EntryType: 0,
		},
	})
	if err != nil {
		t.Fatalf("Error serializing test data: %s", err.Error())
	}

	ctx := dcontext.Background()
	pathToStatFile := "/ttl"
	fs := inmemory.New()
	err = fs.PutContent(ctx, pathToStatFile, serialized)
	if err != nil {
		t.Fatal("Unable to write serialized data to fs")
	}
	s := New(dcontext.Background(), fs, "/ttl")
	s.OnBlobExpire(deleteFunc)
	err = s.Start()
	if err != nil {
		t.Fatalf("Error starting ttlExpirationScheduler: %s", err)
	}
	defer func(s *TTLExpirationScheduler) {
		err := s.Stop()
		if err != nil {
			t.Fatalf("Error stopping ttlExpirationScheduler: %s", err)
		}
	}(s)

	wg.Wait()
	mu.Lock()
	defer mu.Unlock()
	if len(remainingRepos) != 0 {
		t.Fatalf("Repositories remaining: %#v", remainingRepos)
	}
}

func TestStopRestore(t *testing.T) {
	ref1, ref2, _ := testRefs(t)

	timeUnit := time.Millisecond
	remainingRepos := map[string]bool{
		ref1.String(): true,
		ref2.String(): true,
	}

	var mu sync.Mutex
	deleteFunc := func(r reference.Reference) error {
		mu.Lock()
		delete(remainingRepos, r.String())
		mu.Unlock()
		return nil
	}

	fs := inmemory.New()
	pathToStateFile := "/ttl"
	s := New(dcontext.Background(), fs, pathToStateFile)
	s.onBlobExpire = deleteFunc

	err := s.Start()
	if err != nil {
		t.Fatal(err)
	}
	s.add(ref1, 300*timeUnit, entryTypeBlob)
	s.add(ref2, 100*timeUnit, entryTypeBlob)

	// Start and stop before all operations complete
	// state will be written to fs
	err = s.Stop()
	if err != nil {
		t.Fatal(err)
	}
	time.Sleep(10 * time.Millisecond)

	// v2 will restore state from fs
	s2 := New(dcontext.Background(), fs, pathToStateFile)
	s2.onBlobExpire = deleteFunc
	err = s2.Start()
	if err != nil {
		t.Fatalf("Error starting v2: %s", err.Error())
	}

	<-time.After(500 * timeUnit)
	mu.Lock()
	defer mu.Unlock()
	if len(remainingRepos) != 0 {
		t.Fatalf("Repositories remaining: %#v", remainingRepos)
	}
}

func TestDoubleStart(t *testing.T) {
	s := New(dcontext.Background(), inmemory.New(), "/ttl")
	err := s.Start()
	if err != nil {
		t.Fatal("Unable to start scheduler")
	}
	err = s.Start()
	if err == nil {
		t.Fatal("Scheduler started twice without error")
	}
}

func TestOnLastBlobExpire(t *testing.T) {
	mustRef := func(s string) reference.Canonical {
		r, _ := reference.Parse(s)
		return r.(reference.Canonical)
	}
	const dgst = "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"
	refA, refB := mustRef("repo-a@sha256:"+dgst), mustRef("repo-b@sha256:"+dgst)

	synctest.Test(t, func(t *testing.T) {
		fs := inmemory.New()
		var expired, purged atomic.Int32
		s := New(dcontext.Background(), fs, "/ttl")
		s.OnBlobExpire(func(reference.Reference) error { expired.Add(1); return nil })
		s.OnLastBlobExpire(func(digest.Digest) error { purged.Add(1); return nil })
		if err := s.Start(); err != nil {
			t.Fatal(err)
		}
		_ = s.AddBlob(refA, 10*time.Second)
		_ = s.AddBlob(refA, 10*time.Second) // refresh must not double-count
		_ = s.AddBlob(refB, 25*time.Second)

		time.Sleep(15 * time.Second)
		synctest.Wait()
		if expired.Load() != 1 || purged.Load() != 0 {
			t.Fatalf("after first expiry: expired=%d purged=%d, want 1, 0", expired.Load(), purged.Load())
		}

		// Restart must preserve remaining refcount for refB and purge once refB expires.
		if err := s.Stop(); err != nil {
			t.Fatal(err)
		}
		s2 := New(dcontext.Background(), fs, "/ttl")
		s2.OnBlobExpire(func(reference.Reference) error { expired.Add(1); return nil })
		s2.OnLastBlobExpire(func(digest.Digest) error { purged.Add(1); return nil })
		if err := s2.Start(); err != nil {
			t.Fatal(err)
		}
		defer s2.Stop()

		time.Sleep(15 * time.Second)
		synctest.Wait()
		if expired.Load() != 2 || purged.Load() != 1 {
			t.Fatalf("after second expiry: expired=%d purged=%d, want 2, 1", expired.Load(), purged.Load())
		}
	})

	t.Run("skips purge on OnBlobExpire error", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			var purged atomic.Int32
			s := New(dcontext.Background(), inmemory.New(), "/ttl")
			s.OnBlobExpire(func(reference.Reference) error { return errors.New("fail") })
			s.OnLastBlobExpire(func(digest.Digest) error { purged.Add(1); return nil })
			if err := s.Start(); err != nil {
				t.Fatal(err)
			}
			defer s.Stop()

			_ = s.AddBlob(refA, 5*time.Second)
			time.Sleep(10 * time.Second)
			synctest.Wait()
			if purged.Load() != 0 {
				t.Fatalf("purged = %d, want 0", purged.Load())
			}
		})
	})
}
