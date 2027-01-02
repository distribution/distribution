package proxy

import (
	"context"
	"errors"
	"reflect"
	"sort"
	"sync"
	"testing"

	"github.com/distribution/distribution/v3"
	"github.com/distribution/distribution/v3/registry/api/errcode"
	v1 "github.com/opencontainers/image-spec/specs-go/v1"
)

type mockTagStore struct {
	mapping map[string]v1.Descriptor
	sync.Mutex
	distribution.TagService
}

func (m *mockTagStore) Get(ctx context.Context, tag string) (v1.Descriptor, error) {
	m.Lock()
	defer m.Unlock()

	if d, ok := m.mapping[tag]; ok {
		return d, nil
	}
	return v1.Descriptor{}, distribution.ErrTagUnknown{}
}

func (m *mockTagStore) Tag(ctx context.Context, tag string, desc v1.Descriptor) error {
	m.Lock()
	defer m.Unlock()

	m.mapping[tag] = desc
	return nil
}

func (m *mockTagStore) Untag(ctx context.Context, tag string) error {
	m.Lock()
	defer m.Unlock()

	if _, ok := m.mapping[tag]; ok {
		delete(m.mapping, tag)
		return nil
	}
	return distribution.ErrTagUnknown{}
}

func (m *mockTagStore) All(ctx context.Context) ([]string, error) {
	m.Lock()
	defer m.Unlock()

	tags := make([]string, 0, len(m.mapping))
	for tag := range m.mapping {
		tags = append(tags, tag)
	}

	return tags, nil
}

func (m *mockTagStore) Lookup(ctx context.Context, digest distribution.Descriptor) ([]string, error) {
	panic("not implemented")
}

func (m *mockTagStore) List(ctx context.Context, limit int, last string) ([]string, error) {
	m.Lock()
	defer m.Unlock()
	tags := make([]string, 0, len(m.mapping))
	for tag := range m.mapping {
		tags = append(tags, tag)
	}
	sort.Strings(tags)
	result := make([]string, 0, limit)
	for _, tag := range tags {
		if tag > last && len(result) < limit {
			result = append(result, tag)
		}
	}
	return result, nil
}

func testProxyTagService(local, remote map[string]distribution.Descriptor) *proxyTagService {
	if local == nil {
		local = make(map[string]v1.Descriptor)
	}
	if remote == nil {
		remote = make(map[string]v1.Descriptor)
	}
	return &proxyTagService{
		localTags:      &mockTagStore{mapping: local},
		remoteTags:     &mockTagStore{mapping: remote},
		authChallenger: &mockChallenger{},
	}
}

func TestGet(t *testing.T) {
	remoteDesc := v1.Descriptor{Size: 42}
	remoteTag := "remote"
	proxyTags := testProxyTagService(map[string]v1.Descriptor{remoteTag: remoteDesc}, nil)

	ctx := context.Background()

	// Get pre-loaded tag
	d, err := proxyTags.Get(ctx, remoteTag)
	if err != nil {
		t.Fatal(err)
	}

	if proxyTags.authChallenger.(*mockChallenger).count != 1 {
		t.Fatalf("Expected 1 auth challenge call, got %#v", proxyTags.authChallenger)
	}

	if !reflect.DeepEqual(d, remoteDesc) {
		t.Fatal("unable to get put tag")
	}

	local, err := proxyTags.localTags.Get(ctx, remoteTag)
	if err != nil {
		t.Fatal("remote tag not pulled into store")
	}

	if !reflect.DeepEqual(local, remoteDesc) {
		t.Fatal("unexpected descriptor pulled through")
	}

	// Manually overwrite remote tag
	newRemoteDesc := v1.Descriptor{Size: 43}
	err = proxyTags.remoteTags.Tag(ctx, remoteTag, newRemoteDesc)
	if err != nil {
		t.Fatal(err)
	}

	d, err = proxyTags.Get(ctx, remoteTag)
	if err != nil {
		t.Fatal(err)
	}

	if proxyTags.authChallenger.(*mockChallenger).count != 2 {
		t.Fatalf("Expected 2 auth challenge calls, got %#v", proxyTags.authChallenger)
	}

	if !reflect.DeepEqual(d, newRemoteDesc) {
		t.Fatal("unable to get put tag")
	}

	_, err = proxyTags.localTags.Get(ctx, remoteTag)
	if err != nil {
		t.Fatal("remote tag not pulled into store")
	}

	// untag, ensure it's removed locally, but present in remote
	err = proxyTags.Untag(ctx, remoteTag)
	if err != nil {
		t.Fatal(err)
	}

	_, err = proxyTags.localTags.Get(ctx, remoteTag)
	if err == nil {
		t.Fatal("Expected error getting Untag'd tag")
	}

	_, err = proxyTags.remoteTags.Get(ctx, remoteTag)
	if err != nil {
		t.Fatal("remote tag should not be untagged with proxyTag.Untag")
	}

	_, err = proxyTags.Get(ctx, remoteTag)
	if err != nil {
		t.Fatal("untagged tag should be pulled through")
	}

	if proxyTags.authChallenger.(*mockChallenger).count != 3 {
		t.Fatalf("Expected 3 auth challenge calls, got %#v", proxyTags.authChallenger)
	}

	// Add another tag.  Ensure both tags appear in 'All'
	err = proxyTags.remoteTags.Tag(ctx, "funtag", v1.Descriptor{Size: 42})
	if err != nil {
		t.Fatal(err)
	}

	all, err := proxyTags.All(ctx)
	if err != nil {
		t.Fatal(err)
	}

	if len(all) != 2 {
		t.Fatalf("Unexpected tag length returned from All() : %d ", len(all))
	}

	sort.Strings(all)
	if all[0] != "funtag" && all[1] != "remote" {
		t.Fatalf("Unexpected tags returned from All() : %v ", all)
	}

	list, err := proxyTags.List(ctx, 1, "")
	if err != nil {
		t.Fatal(err)
	}

	if len(list) != 1 {
		t.Fatalf("Unexpected tag length returned from List() : %d ", len(list))
	}

	if list[0] != "funtag" {
		t.Fatalf("Unexpected tags returned from List() : %v ", list)
	}

	list2, err := proxyTags.List(ctx, 1, "funtag")
	if err != nil {
		t.Fatal(err)
	}

	if len(list2) != 1 {
		t.Fatalf("Unexpected tag length returned from List() : %d ", len(list2))
	}

	if list2[0] != "remote" {
		t.Fatalf("Unexpected tags returned from List() : %v ", list2)
	}

	if proxyTags.authChallenger.(*mockChallenger).count != 6 {
		t.Fatalf("Expected 6 auth challenge calls, got %#v", proxyTags.authChallenger)
	}
}

type failingTagStore struct {
	distribution.TagService
	err error
}

func (f failingTagStore) Get(context.Context, string) (v1.Descriptor, error) {
	return v1.Descriptor{}, f.err
}

type failingChallenger struct {
	authChallenger
	err error
}

func (f failingChallenger) tryEstablishChallenges(context.Context) error {
	return f.err
}

func TestGetUpstreamError(t *testing.T) {
	rateLimited := errcode.Errors{errcode.ErrorCodeTooManyRequests.WithMessage("rate limited")}
	cached := v1.Descriptor{Size: 42}

	for _, tc := range []struct {
		name      string
		local     map[string]v1.Descriptor
		remoteErr error
		wantErr   error
	}{
		{name: "not cached", remoteErr: rateLimited, wantErr: rateLimited},
		{name: "cached", local: map[string]v1.Descriptor{"latest": cached}, remoteErr: rateLimited},
	} {
		t.Run(tc.name, func(t *testing.T) {
			proxyTags := testProxyTagService(tc.local, nil)
			proxyTags.remoteTags = failingTagStore{err: tc.remoteErr}

			desc, err := proxyTags.Get(context.Background(), "latest")
			if !reflect.DeepEqual(err, tc.wantErr) {
				t.Fatalf("got error %#v, want %#v", err, tc.wantErr)
			}
			if tc.wantErr == nil && !reflect.DeepEqual(desc, cached) {
				t.Fatalf("got descriptor %v, want the cached one", desc)
			}
		})
	}

	t.Run("challenge failed", func(t *testing.T) {
		unreachable := errors.New("upstream unreachable")
		proxyTags := testProxyTagService(nil, nil)
		proxyTags.authChallenger = failingChallenger{err: unreachable}

		if _, err := proxyTags.Get(context.Background(), "latest"); !errors.Is(err, unreachable) {
			t.Fatalf("got error %v, want %v", err, unreachable)
		}
	})
}
