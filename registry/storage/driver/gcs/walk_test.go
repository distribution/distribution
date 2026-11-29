package gcs

import (
	"context"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"slices"
	"testing"
	"time"

	"cloud.google.com/go/storage"
	storagedriver "github.com/distribution/distribution/v3/registry/storage/driver"
	"google.golang.org/api/option"
)

// Each page accounts for one objects.list request. Any Stat or visit to a
// skipped directory is an unexpected request.
type walkPage struct {
	prefix, startOffset, pageToken string
	body                           string
}

func newWalkDriver(t *testing.T, root string, pages ...walkPage) *driver {
	t.Helper()
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if len(pages) == 0 || r.Method != http.MethodGet || r.URL.Path != "/storage/v1/b/test/o" {
			t.Errorf("unexpected GCS request: %s %s", r.Method, r.URL)
			http.Error(w, "unexpected request", http.StatusBadRequest)
			return
		}
		page := pages[0]
		pages = pages[1:]
		q := r.URL.Query()
		if q.Get("delimiter") != "/" || q.Get("includeTrailingDelimiter") != "true" {
			t.Errorf("expected a directory listing with marker metadata, got %v", q)
		}
		if q.Get("prefix") != page.prefix || q.Get("startOffset") != page.startOffset || q.Get("pageToken") != page.pageToken {
			t.Errorf("got list query %v, want prefix %q, offset %q, token %q", q, page.prefix, page.startOffset, page.pageToken)
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, page.body)
	}))
	t.Cleanup(func() {
		server.Close()
		if len(pages) != 0 {
			t.Errorf("missing %d GCS list requests, next prefix %q", len(pages), pages[0].prefix)
		}
	})
	client, err := storage.NewClient(t.Context(), option.WithEndpoint(server.URL+"/storage/v1/"), option.WithHTTPClient(server.Client()))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = client.Close() })
	return &driver{bucket: client.Bucket("test"), rootDirectory: root}
}

func TestWalkFileShadowsDirectory(t *testing.T) {
	d := newWalkDriver(t, "", walkPage{body: `{
		"items":[{"name":"a","size":"71"},{"name":"a/"}],
		"prefixes":["a/"]
	}`})
	var got []string
	err := d.Walk(t.Context(), "/", func(info storagedriver.FileInfo) error {
		got = append(got, info.Path())
		if info.IsDir() || info.Size() != 71 {
			t.Errorf("expected the file at /a, got %+v", info)
		}
		return nil
	})
	if err != nil || !slices.Equal(got, []string{"/a"}) {
		t.Errorf("walked %v, error %v", got, err)
	}
}

func TestWalkListMetadata(t *testing.T) {
	d := newWalkDriver(t, "registry/",
		walkPage{prefix: "registry/tags/", body: `{
			"prefixes":["registry/tags/a-b/"],
			"nextPageToken":"next"
		}`},
		walkPage{prefix: "registry/tags/", pageToken: "next", body: `{
			"items":[
				{"name":"registry/tags/a/","updated":"2020-01-02T03:04:05Z"},
				{"name":"registry/tags/deleted","timeDeleted":"2020-01-02T03:04:05Z"}
			],
			"prefixes":["registry/tags/a/","registry/tags/a0/"]
		}`},
		walkPage{prefix: "registry/tags/a/", body: `{
			"items":[
				{"name":"registry/tags/a/","updated":"2020-01-02T03:04:05Z"},
				{"name":"registry/tags/a/link","size":"71","updated":"2020-01-02T03:04:05Z"}
			]
		}`},
		walkPage{prefix: "registry/tags/a-b/", body: `{
			"items":[{"name":"registry/tags/a-b/session","contentType":"application/x-docker-upload-session"}]
		}`},
	)

	modTime := time.Date(2020, 1, 2, 3, 4, 5, 0, time.UTC)
	var got []storagedriver.FileInfoFields
	err := d.Walk(t.Context(), "/tags", func(info storagedriver.FileInfo) error {
		got = append(got, storagedriver.FileInfoFields{Path: info.Path(), IsDir: info.IsDir(), Size: info.Size(), ModTime: info.ModTime()})
		if info.Path() == "/tags/a0" {
			return storagedriver.ErrSkipDir
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	want := []storagedriver.FileInfoFields{
		{Path: "/tags/a", IsDir: true, ModTime: modTime},
		{Path: "/tags/a/link", Size: 71, ModTime: modTime},
		{Path: "/tags/a-b", IsDir: true},
		{Path: "/tags/a0", IsDir: true},
	}
	if !slices.Equal(got, want) {
		t.Errorf("walked %+v, want %+v", got, want)
	}
}

func TestWalkStartAfter(t *testing.T) {
	const siblings = `{"items":[{"name":"tags/file"},{"name":"tags/file-more"}],"prefixes":["tags/file0/"]}`
	for _, tc := range []struct {
		name, dir, after string
		pages            []walkPage
		want             []string
		wantErr          error
	}{
		{
			name: "after file", dir: "/tags", after: "/tags/file",
			pages: []walkPage{{prefix: "tags/", startOffset: "tags/file", body: siblings}},
			want:  []string{"/tags/file-more", "/tags/file0"},
		},
		{
			name: "after missing file", dir: "/tags", after: "/tags/file-1",
			pages: []walkPage{{prefix: "tags/", startOffset: "tags/file-1", body: `{"items":[{"name":"tags/file-more"}],"prefixes":["tags/file/","tags/file0/"]}`}},
			want:  []string{"/tags/file-more", "/tags/file0"},
		},
		{
			name: "after directory", dir: "/", after: "/tags",
			pages: []walkPage{
				{startOffset: "tags", body: `{"prefixes":["tags/","tags-more/"]}`},
				{prefix: "tags/", body: siblings},
			},
			want: []string{"/tags/file", "/tags/file-more", "/tags/file0", "/tags-more"},
		},
		{
			name: "after walk root", dir: "/tags", after: "/tags",
			pages: []walkPage{{prefix: "tags/", body: siblings}},
			want:  []string{"/tags/file", "/tags/file-more", "/tags/file0"},
		},
		{name: "subtree before cursor", dir: "/tags", after: "/tags-more"},
		{
			name: "subtree after cursor", dir: "/a-b", after: "/a/c",
			pages: []walkPage{{prefix: "a-b/", body: `{"items":[{"name":"a-b/link"}]}`}},
			want:  []string{"/a-b/link"},
		},
		{
			name: "missing subtree after cursor", dir: "/a-b", after: "/a/c",
			pages:   []walkPage{{prefix: "a-b/", body: "{}"}},
			wantErr: storagedriver.PathNotFoundError{Path: "/a-b"},
		},
		{
			name: "no children after cursor", dir: "/tags", after: "/tags/z",
			pages: []walkPage{{prefix: "tags/", startOffset: "tags/z", body: "{}"}},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			d := newWalkDriver(t, "", tc.pages...)
			var got []string
			err := d.Walk(t.Context(), tc.dir, func(info storagedriver.FileInfo) error {
				got = append(got, info.Path())
				return storagedriver.ErrSkipDir
			}, storagedriver.WithStartAfterHint(tc.after))
			if !errors.Is(err, tc.wantErr) || !slices.Equal(got, tc.want) {
				t.Errorf("walked %v with error %v, want %v with error %v", got, err, tc.want, tc.wantErr)
			}
		})
	}
}

func TestWalkResumesAfterNestedFile(t *testing.T) {
	d := newWalkDriver(t, "",
		walkPage{startOffset: "a", body: `{"prefixes":["a-b/","a/"]}`},
		walkPage{prefix: "a/", startOffset: "a/file", body: `{"items":[{"name":"a/file"},{"name":"a/file-more"}]}`},
		walkPage{prefix: "a-b/", body: `{"items":[{"name":"a-b/link"}]}`},
	)
	var got []string
	err := d.Walk(t.Context(), "/", func(info storagedriver.FileInfo) error {
		got = append(got, info.Path())
		return nil
	}, storagedriver.WithStartAfterHint("/a/file"))
	want := []string{"/a/file-more", "/a-b", "/a-b/link"}
	if err != nil || !slices.Equal(got, want) {
		t.Errorf("walked %v with error %v, want %v", got, err, want)
	}
}

func TestWalkStopsAtCallbackError(t *testing.T) {
	callbackErr := errors.New("stop")
	for _, stop := range []error{callbackErr, storagedriver.ErrFilledBuffer} {
		t.Run(stop.Error(), func(t *testing.T) {
			d := newWalkDriver(t, "",
				walkPage{startOffset: "a", body: `{"prefixes":["a/","b/"]}`},
				walkPage{prefix: "a/", startOffset: "a/file", body: `{"items":[{"name":"a/file-more"}]}`},
			)
			var got []string
			err := d.Walk(t.Context(), "/", func(info storagedriver.FileInfo) error {
				got = append(got, info.Path())
				return stop
			}, storagedriver.WithStartAfterHint("/a/file"))
			if !slices.Equal(got, []string{"/a/file-more"}) {
				t.Errorf("walked %v", got)
			}
			wantErr := stop
			if stop == storagedriver.ErrFilledBuffer {
				wantErr = nil
			}
			if err != wantErr {
				t.Errorf("got error %v, want %v", err, wantErr)
			}
		})
	}
}

func TestWalkCancellation(t *testing.T) {
	d := newWalkDriver(t, "", walkPage{body: `{"items":[{"name":"a"},{"name":"b"}]}`})
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	var got []string
	err := d.Walk(ctx, "/", func(info storagedriver.FileInfo) error {
		got = append(got, info.Path())
		cancel()
		return nil
	})
	if !errors.Is(err, context.Canceled) || !slices.Equal(got, []string{"/a"}) {
		t.Errorf("walked %v, error %v", got, err)
	}
}

func TestWalkEmptyDirectory(t *testing.T) {
	for _, tc := range []struct {
		path, prefix, body string
		missing            bool
	}{
		{"/", "", "{}", false},
		{"/empty", "empty/", `{"items":[{"name":"empty/"}]}`, false},
		{"/missing", "missing/", "{}", true},
	} {
		t.Run(tc.path, func(t *testing.T) {
			d := newWalkDriver(t, "", walkPage{prefix: tc.prefix, body: tc.body})
			err := d.Walk(t.Context(), tc.path, func(info storagedriver.FileInfo) error {
				t.Errorf("unexpected child %q", info.Path())
				return nil
			})
			if tc.missing {
				if !errors.Is(err, storagedriver.PathNotFoundError{Path: tc.path}) {
					t.Errorf("expected missing path %q, got %v", tc.path, err)
				}
			} else if err != nil {
				t.Fatal(err)
			}
		})
	}
}
