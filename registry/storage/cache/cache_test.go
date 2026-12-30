package cache

import (
	"context"
	"errors"
	"testing"

	"github.com/distribution/distribution/v3"
	digest "github.com/opencontainers/go-digest"
	v1 "github.com/opencontainers/image-spec/specs-go/v1"
)

func TestCacheSet(t *testing.T) {
	cache := newTestStatter()
	backend := newTestStatter()
	st := NewCachedBlobStatter(cache, backend)
	ctx := context.Background()

	dgst := digest.Digest("dontvalidate")
	_, err := st.Stat(ctx, dgst)
	if err != distribution.ErrBlobUnknown {
		t.Fatalf("Unexpected error %v, expected %v", err, distribution.ErrBlobUnknown)
	}

	desc := v1.Descriptor{
		Digest: dgst,
	}
	if err := backend.SetDescriptor(ctx, dgst, desc); err != nil {
		t.Fatal(err)
	}

	actual, err := st.Stat(ctx, dgst)
	if err != nil {
		t.Fatal(err)
	}
	if actual.Digest != desc.Digest {
		t.Fatalf("Unexpected descriptor %v, expected %v", actual, desc)
	}

	if len(cache.sets) != 1 || len(cache.sets[dgst]) == 0 {
		t.Fatal("Expected cache set")
	}
	if cache.sets[dgst][0].Digest != desc.Digest {
		t.Fatalf("Unexpected descriptor %v, expected %v", cache.sets[dgst][0], desc)
	}

	desc2 := v1.Descriptor{
		Digest: digest.Digest("dontvalidate 2"),
	}
	cache.sets[dgst] = append(cache.sets[dgst], desc2)

	actual, err = st.Stat(ctx, dgst)
	if err != nil {
		t.Fatal(err)
	}
	if actual.Digest != desc2.Digest {
		t.Fatalf("Unexpected descriptor %v, expected %v", actual, desc)
	}
}

func TestCacheError(t *testing.T) {
	cache := newErrTestStatter(errors.New("cache error"))
	backend := newTestStatter()
	st := NewCachedBlobStatter(cache, backend)
	ctx := context.Background()

	dgst := digest.Digest("dontvalidate")
	_, err := st.Stat(ctx, dgst)
	if err != distribution.ErrBlobUnknown {
		t.Fatalf("Unexpected error %v, expected %v", err, distribution.ErrBlobUnknown)
	}

	desc := v1.Descriptor{
		Digest: dgst,
	}
	if err := backend.SetDescriptor(ctx, dgst, desc); err != nil {
		t.Fatal(err)
	}

	actual, err := st.Stat(ctx, dgst)
	if err != nil {
		t.Fatal(err)
	}
	if actual.Digest != desc.Digest {
		t.Fatalf("Unexpected descriptor %v, expected %v", actual, desc)
	}

	if len(cache.sets) > 0 {
		t.Fatal("Set should not be called after stat error")
	}
}

func TestCacheClear(t *testing.T) {
	ctx := t.Context()
	dgst := digest.FromString("clear-test")

	t.Run("cache miss still clears backend", func(t *testing.T) {
		cache := newErrTestStatter(distribution.ErrBlobUnknown)
		backend := newTestStatter()
		st := NewCachedBlobStatter(cache, backend)

		if err := st.Clear(ctx, dgst); err != nil {
			t.Fatalf("expected nil error when cache returns ErrBlobUnknown, got: %v", err)
		}
		if len(backend.clears) != 1 || backend.clears[0] != dgst {
			t.Fatalf("expected backend Clear(%s), got %v", dgst, backend.clears)
		}
	})

	t.Run("cache error aborts before backend clear", func(t *testing.T) {
		cacheErr := errors.New("cache unavailable")
		cache := newErrTestStatter(cacheErr)
		backend := newTestStatter()
		st := NewCachedBlobStatter(cache, backend)

		if err := st.Clear(ctx, dgst); !errors.Is(err, cacheErr) {
			t.Fatalf("expected %v, got: %v", cacheErr, err)
		}
		if len(backend.clears) != 0 {
			t.Fatalf("expected backend Clear not to be called on cache error, got %v", backend.clears)
		}
	})

	t.Run("backend miss propagates ErrBlobUnknown", func(t *testing.T) {
		cache := newTestStatter()
		backend := newErrTestStatter(distribution.ErrBlobUnknown)
		st := NewCachedBlobStatter(cache, backend)

		if err := st.Clear(ctx, dgst); !errors.Is(err, distribution.ErrBlobUnknown) {
			t.Fatalf("expected ErrBlobUnknown, got: %v", err)
		}
	})
}

func newTestStatter() *testStatter {
	return &testStatter{
		stats: []digest.Digest{},
		sets:  map[digest.Digest][]v1.Descriptor{},
	}
}

func newErrTestStatter(err error) *testStatter {
	return &testStatter{
		sets: map[digest.Digest][]v1.Descriptor{},
		err:  err,
	}
}

type testStatter struct {
	stats  []digest.Digest
	sets   map[digest.Digest][]v1.Descriptor
	clears []digest.Digest
	err    error
}

func (s *testStatter) Stat(ctx context.Context, dgst digest.Digest) (v1.Descriptor, error) {
	if s.err != nil {
		return v1.Descriptor{}, s.err
	}

	if set := s.sets[dgst]; len(set) > 0 {
		return set[len(set)-1], nil
	}

	return v1.Descriptor{}, distribution.ErrBlobUnknown
}

func (s *testStatter) SetDescriptor(ctx context.Context, dgst digest.Digest, desc v1.Descriptor) error {
	s.sets[dgst] = append(s.sets[dgst], desc)
	return s.err
}

func (s *testStatter) Clear(ctx context.Context, dgst digest.Digest) error {
	s.clears = append(s.clears, dgst)
	return s.err
}
