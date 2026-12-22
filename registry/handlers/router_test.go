package handlers

import (
	"context"
	"net/http"
	"net/http/httptest"
	"reflect"
	"testing"

	v2 "github.com/distribution/distribution/v3/registry/api/v2"
)

func newTestV2Router(prefix string) *v2Router {
	rt := newV2Router(prefix)
	noop := http.HandlerFunc(func(http.ResponseWriter, *http.Request) {})
	for _, name := range []string{
		v2.RouteNameBase,
		v2.RouteNameCatalog,
		v2.RouteNameTags,
		v2.RouteNameReferrers,
		v2.RouteNameManifest,
		v2.RouteNameBlob,
		v2.RouteNameBlobUpload,
		v2.RouteNameBlobUploadChunk,
	} {
		rt.register(name, noop)
	}
	return rt
}

func TestV2RouterMatch(t *testing.T) {
	t.Parallel()

	tests := []struct {
		path         string
		routeName    string
		vars         routeVars
		redirectPath string
		noMatch      bool
	}{
		{
			path:      "/v2/",
			routeName: v2.RouteNameBase,
		},
		{
			path:         "/v2",
			redirectPath: "/v2/",
		},
		{
			path:      "/v2/_catalog",
			routeName: v2.RouteNameCatalog,
		},
		{
			path:         "/v2/_catalog/",
			redirectPath: "/v2/_catalog",
		},
		{
			path:      "/v2/foo/manifests/bar",
			routeName: v2.RouteNameManifest,
			vars:      routeVars{name: "foo", reference: "bar"},
		},
		{
			path:      "/v2/foo/bar/manifests/tag",
			routeName: v2.RouteNameManifest,
			vars:      routeVars{name: "foo/bar", reference: "tag"},
		},
		{
			path:      "/v2/foo/bar/manifests/sha256:abcdef01234567890",
			routeName: v2.RouteNameManifest,
			vars:      routeVars{name: "foo/bar", reference: "sha256:abcdef01234567890"},
		},
		{
			path:         "/v2/foo/bar/manifests/tag/",
			redirectPath: "/v2/foo/bar/manifests/tag",
		},
		{
			path:      "/v2/foo/bar/tags/list",
			routeName: v2.RouteNameTags,
			vars:      routeVars{name: "foo/bar"},
		},
		{
			path:         "/v2/foo/bar/tags/list/",
			redirectPath: "/v2/foo/bar/tags/list",
		},
		{
			path:      "/v2/docker.com/foo/bar/baz/tags/list",
			routeName: v2.RouteNameTags,
			vars:      routeVars{name: "docker.com/foo/bar/baz"},
		},
		{
			path:      "/v2/foo/bar/referrers/sha256:abcdef0919234",
			routeName: v2.RouteNameReferrers,
			vars:      routeVars{name: "foo/bar", digest: "sha256:abcdef0919234"},
		},
		{
			path:      "/v2/foo/bar/referrers/bogus",
			routeName: v2.RouteNameReferrers,
			vars:      routeVars{name: "foo/bar", digest: "bogus"},
		},
		{
			path:         "/v2/foo/bar/referrers/sha256:abcdef0919234/",
			redirectPath: "/v2/foo/bar/referrers/sha256:abcdef0919234",
		},
		{
			path:      "/v2/foo/bar/blobs/sha256:abcdef0919234",
			routeName: v2.RouteNameBlob,
			vars:      routeVars{name: "foo/bar", digest: "sha256:abcdef0919234"},
		},
		{
			path:      "/v2/foo/bar/blobs/uploads/",
			routeName: v2.RouteNameBlobUpload,
			vars:      routeVars{name: "foo/bar"},
		},
		{
			path:         "/v2/foo/bar/blobs/uploads",
			redirectPath: "/v2/foo/bar/blobs/uploads/",
		},
		{
			path:      "/v2/foo/bar/blobs/uploads/uuid",
			routeName: v2.RouteNameBlobUploadChunk,
			vars:      routeVars{name: "foo/bar", uuid: "uuid"},
		},
		{
			path:      "/v2/foo/bar/blobs/uploads/D95306FA-FAD3-4E36-8D41-CF1C93EF8286",
			routeName: v2.RouteNameBlobUploadChunk,
			vars:      routeVars{name: "foo/bar", uuid: "D95306FA-FAD3-4E36-8D41-CF1C93EF8286"},
		},
		{
			path:      "/v2/foo/bar/blobs/uploads/RDk1MzA2RkEtRkFEMy00RTM2LThENDEtQ0YxQzkzRUY4Mjg2IA_-==",
			routeName: v2.RouteNameBlobUploadChunk,
			vars:      routeVars{name: "foo/bar", uuid: "RDk1MzA2RkEtRkFEMy00RTM2LThENDEtQ0YxQzkzRUY4Mjg2IA_-=="},
		},
		{
			path:    "/v2/foo/bar/blobs/uploads/totalandcompletejunk++$$-==",
			noMatch: true,
		},
		{
			// Ambiguity: repo "foo/bar/manifests" with tag "tags"
			path:      "/v2/foo/bar/manifests/manifests/tags",
			routeName: v2.RouteNameManifest,
			vars:      routeVars{name: "foo/bar/manifests", reference: "tags"},
		},
		{
			// Ambiguity: tags list for repo "foo/bar/manifests"
			path:      "/v2/foo/bar/manifests/tags/list",
			routeName: v2.RouteNameTags,
			vars:      routeVars{name: "foo/bar/manifests"},
		},
		{
			path:      "/v2/locahost:8080/foo/bar/baz/manifests/tag",
			routeName: v2.RouteNameManifest,
			vars:      routeVars{name: "locahost:8080/foo/bar/baz", reference: "tag"},
		},
		{
			// Path traversal redirects to cleaned path
			path:         "/v2/foo/../../blobs/uploads/D95306FA-FAD3-4E36-8D41-CF1C93EF8286",
			redirectPath: "/blobs/uploads/D95306FA-FAD3-4E36-8D41-CF1C93EF8286",
		},
		{
			path:         "/v2/foo/../bar/baz/tags/list",
			redirectPath: "/v2/bar/baz/tags/list",
		},
		{
			// Bad unicode characters
			path:    "/v2/foo/blobs/uploads/不95306FA-FAD3-4E36-8D41-CF1C93EF8286",
			noMatch: true,
		},
		{
			path:    "/v2/foo/不bar/tags/list",
			noMatch: true,
		},
		{
			// Missing repository name
			path:    "/v2/blobs/uploads/",
			noMatch: true,
		},
		{
			path:    "/v2/tags/list",
			noMatch: true,
		},
		{
			path:    "/other/path",
			noMatch: true,
		},
	}

	for _, prefix := range []string{"", "/prefix", "/prefix/"} {
		rt := newTestV2Router(prefix)
		normPrefix := rt.prefix

		for _, tc := range tests {
			fullPath := normPrefix + tc.path
			m, redirectPath, ok := rt.match(fullPath)

			if tc.redirectPath != "" {
				// Path cleaning happens before prefix stripping, so /prefix/v2/foo/../../... cleans to /prefix/blobs/...
				expectedRedirect := cleanPath(fullPath)
				if expectedRedirect == fullPath {
					expectedRedirect = normPrefix + tc.redirectPath
				}
				if ok || redirectPath != expectedRedirect {
					t.Errorf("prefix=%q path=%q: got (ok=%v, redirect=%q), want (ok=false, redirect=%q)",
						prefix, fullPath, ok, redirectPath, expectedRedirect)
				}
				continue
			}

			if tc.noMatch {
				if ok || redirectPath != "" {
					t.Errorf("prefix=%q path=%q: expected no match, got (ok=%v, route=%q, redirect=%q)",
						prefix, fullPath, ok, m.routeName, redirectPath)
				}
				continue
			}

			if !ok || redirectPath != "" {
				t.Errorf("prefix=%q path=%q: expected match %q, got (ok=%v, redirect=%q)",
					prefix, fullPath, tc.routeName, ok, redirectPath)
				continue
			}
			if m.routeName != tc.routeName {
				t.Errorf("prefix=%q path=%q: routeName=%q, want %q", prefix, fullPath, m.routeName, tc.routeName)
			}
			if m.vars != tc.vars {
				t.Errorf("prefix=%q path=%q: vars=%+v, want %+v", prefix, fullPath, m.vars, tc.vars)
			}
		}
	}
}

func TestRouteVarsContext(t *testing.T) {
	t.Parallel()

	ctx := &routeVarsContext{
		Context: context.Background(),
		routeVars: routeVars{
			name:      "foo/bar",
			reference: "latest",
		},
	}

	if got := ctx.Value("vars.name"); got != "foo/bar" {
		t.Fatalf("vars.name = %v, want foo/bar", got)
	}
	if got := ctx.Value("name"); got != "foo/bar" {
		t.Fatalf("name = %v, want foo/bar", got)
	}
	if got := ctx.Value("vars.reference"); got != "latest" {
		t.Fatalf("vars.reference = %v, want latest", got)
	}
	if got := ctx.Value("vars.digest"); got != nil {
		t.Fatalf("vars.digest = %v, want nil", got)
	}

	wantMap := map[string]string{"name": "foo/bar", "reference": "latest"}
	if got := ctx.Value("vars"); !reflect.DeepEqual(got, wantMap) {
		t.Fatalf("vars = %#v, want %#v", got, wantMap)
	}
}

func TestAppRedirectSafety(t *testing.T) {
	t.Parallel()

	app := &App{router: newTestV2Router("")}

	tests := []struct {
		name         string
		target       string
		wantStatus   int
		wantLocation string
	}{
		{
			name:         "strict slash preserves query",
			target:       "/v2?foo=bar",
			wantStatus:   http.StatusMovedPermanently,
			wantLocation: "/v2/?foo=bar",
		},
		{
			name:         "cleaned path traversal",
			target:       "/v2/foo/../bar/tags/list",
			wantStatus:   http.StatusMovedPermanently,
			wantLocation: "/v2/bar/tags/list",
		},
		{
			name:       "backslash after leading slash rejected",
			target:     "/v2/../\\evil.com",
			wantStatus: http.StatusNotFound,
		},
		{
			name:         "absolute request URL produces relative location",
			target:       "http://evil.com/v2",
			wantStatus:   http.StatusMovedPermanently,
			wantLocation: "/v2/",
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			req := httptest.NewRequest(http.MethodGet, tc.target, nil)
			rec := httptest.NewRecorder()
			app.ServeHTTP(rec, req)

			if rec.Code != tc.wantStatus {
				t.Fatalf("status = %d, want %d (Location=%q)", rec.Code, tc.wantStatus, rec.Header().Get("Location"))
			}
			if got := rec.Header().Get("Location"); got != tc.wantLocation {
				t.Fatalf("Location = %q, want %q", got, tc.wantLocation)
			}
		})
	}
}

func BenchmarkV2RouterMatch(b *testing.B) {
	rt := newTestV2Router("")
	paths := []string{
		"/v2/",
		"/v2/library/ubuntu/manifests/latest",
		"/v2/library/ubuntu/manifests/sha256:0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef",
		"/v2/library/ubuntu/blobs/sha256:0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef",
		"/v2/library/ubuntu/blobs/uploads/",
		"/v2/library/ubuntu/blobs/uploads/D95306FA-FAD3-4E36-8D41-CF1C93EF8286",
		"/v2/library/ubuntu/tags/list",
	}
	b.ReportAllocs()
	for i := 0; i < b.N; i++ {
		if _, _, ok := rt.match(paths[i%len(paths)]); !ok {
			b.Fatal("expected match")
		}
	}
}
