package scheduler

import (
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/distribution/reference"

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
		// Callbacks for different digests can run at the same time.
		mu.Lock()
		defer mu.Unlock()
		if len(remainingRepos) == 0 {
			t.Fatal("Incorrect expiry count")
		}
		_, ok := remainingRepos[repoName.String()]
		if !ok {
			t.Fatalf("Trying to remove nonexistent repo: %s", repoName)
		}
		t.Log("removing", repoName)
		delete(remainingRepos, repoName.String())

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

// sharedRef returns a reference to the same digest in the repository repo.
func sharedRef(t *testing.T, repo string) reference.Canonical {
	t.Helper()
	ref, err := reference.Parse(repo + "@sha256:" + strings.Repeat("d", 64))
	if err != nil {
		t.Fatalf("could not parse reference: %v", err)
	}
	return ref.(reference.Canonical)
}

// startScheduler returns a started scheduler. onExpire can be nil.
func startScheduler(t *testing.T, onExpire expiryFunc, onReconcile Reconciler) *TTLExpirationScheduler {
	t.Helper()
	s := New(dcontext.Background(), inmemory.New(), "/ttl")
	s.reconcileRetry = time.Millisecond
	if onExpire == nil {
		onExpire = func(reference.Reference) error { return nil }
	}
	s.OnBlobExpire(onExpire)
	s.OnReconcile(onReconcile)
	if err := s.Start(); err != nil {
		t.Fatalf("Error starting ttlExpirationScheduler: %s", err)
	}
	t.Cleanup(func() { _ = s.Stop() })
	return s
}

func TestAddBlobIfAbsent(t *testing.T) {
	s := startScheduler(t, nil, nil)
	ref := sharedRef(t, "repo")

	if added, err := s.AddBlobIfAbsent(ref, time.Hour); err != nil || !added {
		t.Fatalf("first call: added=%v err=%v, want true and no error", added, err)
	}
	first := s.entries[ref.String()]

	if added, err := s.AddBlobIfAbsent(ref, time.Hour); err != nil || added {
		t.Fatalf("second call: added=%v err=%v, want false and no error", added, err)
	}
	if s.entries[ref.String()] != first {
		t.Fatal("AddBlobIfAbsent replaced an existing entry")
	}
}

func TestShared(t *testing.T) {
	s := startScheduler(t, nil, nil)
	refA, refB := sharedRef(t, "repo-a"), sharedRef(t, "repo-b")

	if s.Shared(refA) {
		t.Fatal("no entry has the digest, but Shared reports true")
	}
	_ = s.AddBlob(refA, time.Hour)
	if s.Shared(refA) {
		t.Fatal("only refA has the digest, but Shared(refA) reports true")
	}
	if !s.Shared(refB) {
		t.Fatal("refA has the digest, but Shared(refB) reports false")
	}

	// refB expires. After that, refA is again the only entry.
	_ = s.AddBlob(refB, time.Millisecond)
	for deadline := time.Now().Add(5 * time.Second); s.Shared(refA); {
		if time.Now().After(deadline) {
			t.Fatal("refB expired, but Shared(refA) still reports true")
		}
		time.Sleep(time.Millisecond)
	}
}

// A refresh must win against a timer that fired but did not expire the
// entry yet.
func TestRefreshAfterTimerFired(t *testing.T) {
	expired := make(chan struct{}, 1)
	s := startScheduler(t, func(reference.Reference) error {
		expired <- struct{}{}
		return nil
	}, nil)
	ref := sharedRef(t, "repo")

	// The timer fires, then it waits for the digest lock.
	unlock := s.LockDigest(ref.Digest())
	_ = s.AddBlob(ref, time.Millisecond)
	time.Sleep(50 * time.Millisecond)
	_ = s.AddBlob(ref, time.Hour)
	unlock()

	select {
	case <-expired:
		t.Fatal("the entry expired after a refresh")
	case <-time.After(100 * time.Millisecond):
	}
	if !s.Shared(sharedRef(t, "other")) {
		t.Fatal("the refreshed entry is not in the scheduler")
	}
}

// Expiry must stay paused while the reconciler fails, and start when the
// reconciler succeeds.
func TestExpiryWaitsForReconcile(t *testing.T) {
	expired := make(chan struct{}, 2)
	release := make(chan struct{})
	var attempts atomic.Int32
	found := sharedRef(t, "found")

	s := startScheduler(t, func(reference.Reference) error {
		expired <- struct{}{}
		return nil
	}, func(s *TTLExpirationScheduler) error {
		if attempts.Add(1) == 1 {
			return errors.New("storage failure")
		}
		<-release
		_, err := s.AddBlobIfAbsent(found, time.Millisecond)
		return err
	})
	_ = s.AddBlob(sharedRef(t, "repo"), time.Millisecond)

	select {
	case <-expired:
		t.Fatal("an entry expired before the reconciler succeeded")
	case <-time.After(100 * time.Millisecond):
	}

	// The entry of the test and the entry of the reconciler expire.
	close(release)
	for range 2 {
		select {
		case <-expired:
		case <-time.After(5 * time.Second):
			t.Fatal("expiry did not start after the reconciler succeeded")
		}
	}
	if got := attempts.Load(); got != 2 {
		t.Fatalf("the reconciler ran %d times, want 2", got)
	}
}
