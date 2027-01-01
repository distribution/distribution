package handlers

import (
	"encoding/json"
	"errors"
	"expvar"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/distribution/distribution/v3"
	"github.com/distribution/distribution/v3/configuration"
	"github.com/distribution/distribution/v3/internal/dcontext"
	"github.com/distribution/distribution/v3/registry/api/errcode"
	v2 "github.com/distribution/distribution/v3/registry/api/v2"
	"github.com/distribution/distribution/v3/registry/auth"
	_ "github.com/distribution/distribution/v3/registry/auth/silly"
	"github.com/distribution/distribution/v3/registry/storage"
	memorycache "github.com/distribution/distribution/v3/registry/storage/cache/memory"
	"github.com/distribution/distribution/v3/registry/storage/driver/inmemory"
	"github.com/sirupsen/logrus"
	hookstest "github.com/sirupsen/logrus/hooks/test"
)

// TestAppDispatcher builds an application with a test dispatcher and ensures
// that requests are properly dispatched and the handlers are constructed.
// This only tests the dispatch mechanism. The underlying dispatchers must be
// tested individually.
func TestAppDispatcher(t *testing.T) {
	driver := inmemory.New()
	ctx := dcontext.Background()
	registry, err := storage.NewRegistry(ctx, driver, storage.BlobDescriptorCacheProvider(memorycache.NewInMemoryBlobDescriptorCacheProvider(0)), storage.EnableDelete, storage.EnableRedirect)
	if err != nil {
		t.Fatalf("error creating registry: %v", err)
	}
	app := &App{
		Config:   &configuration.Configuration{},
		Context:  ctx,
		router:   newV2Router(""),
		driver:   driver,
		registry: registry,
	}
	server := httptest.NewServer(app)
	defer server.Close()

	varCheckingDispatcher := func(expectedVars map[string]string) dispatchFunc {
		return func(ctx *Context, r *http.Request, w http.ResponseWriter) {
			// Always checks the same name context
			if ctx.Repository.Named().Name() != getName(ctx) {
				t.Fatalf("unexpected name: %q != %q", ctx.Repository.Named().Name(), "foo/bar")
			}

			// Check that we have all that is expected
			for expectedK, expectedV := range expectedVars {
				if ctx.Value(expectedK) != expectedV {
					t.Fatalf("unexpected %s in context vars: %q != %q", expectedK, ctx.Value(expectedK), expectedV)
				}
			}

			// Check that we only have variables that are expected
			for k, v := range ctx.Value("vars").(map[string]string) {
				_, ok := expectedVars[k]

				if !ok { // name is checked on context
					// We have an unexpected key, fail
					t.Fatalf("unexpected key %q in vars with value %q", k, v)
				}
			}

			w.WriteHeader(http.StatusOK)
		}
	}

	for _, testcase := range []struct {
		endpoint string
		path     string
		vars     map[string]string
	}{
		{
			endpoint: v2.RouteNameManifest,
			path:     "/v2/foo/bar/manifests/sometag",
			vars: map[string]string{
				"name":      "foo/bar",
				"reference": "sometag",
			},
		},
		{
			endpoint: v2.RouteNameTags,
			path:     "/v2/foo/bar/tags/list",
			vars: map[string]string{
				"name": "foo/bar",
			},
		},
		{
			endpoint: v2.RouteNameBlobUpload,
			path:     "/v2/foo/bar/blobs/uploads/",
			vars: map[string]string{
				"name": "foo/bar",
			},
		},
		{
			endpoint: v2.RouteNameBlobUploadChunk,
			path:     "/v2/foo/bar/blobs/uploads/theuuid",
			vars: map[string]string{
				"name": "foo/bar",
				"uuid": "theuuid",
			},
		},
	} {
		app.register(testcase.endpoint, varCheckingDispatcher(testcase.vars))

		resp, err := http.Get(server.URL + testcase.path)
		if err != nil {
			t.Fatal(err)
		}
		defer resp.Body.Close()

		if resp.StatusCode != http.StatusOK {
			t.Fatalf("unexpected status code: %v != %v", resp.StatusCode, http.StatusOK)
		}
	}
}

func TestRequestErrorLogLimits(t *testing.T) {
	logger, hook := hookstest.NewNullLogger()
	ctx := dcontext.WithLogger(t.Context(), logrus.NewEntry(logger))
	long := strings.Repeat("a", 300)
	req := httptest.NewRequest(http.MethodGet, "/v2/", nil)
	req.Header.Set("User-Agent", long)
	req.Header.Set("Referer", long[:256])
	ctx = dcontext.WithRequest(ctx, req)
	ctx = dcontext.WithLogger(ctx, dcontext.GetRequestLogger(ctx))

	detail := errors.New(long)
	short := map[string]string{"name": "test"}
	errs := make(errcode.Errors, 21)
	for i := range errs {
		errs[i] = errcode.ErrorCodeUnknown.WithDetail(detail)
	}
	errs[0] = errcode.ErrorCodeUnknown.WithDetail(short)
	errs[2] = errcode.ErrorCodeDenied
	errs[3] = detail
	new(App).logError(ctx, errs)

	entries := hook.AllEntries()
	if len(entries) != 20 {
		t.Fatalf("logged %d errors, want 20", len(entries))
	}
	if got := entries[0].Data["err.count"]; got != len(errs) {
		t.Errorf("err.count = %v, want %d", got, len(errs))
	}
	if !reflect.DeepEqual(entries[0].Data["err.detail"], short) {
		t.Error("short structured detail changed")
	}
	if entries[0].Data["http.request.referer"] != long[:256] {
		t.Error("field at the byte limit was truncated")
	}
	want := long[:253] + "..."
	if entries[1].Data["http.request.useragent"] != want || entries[1].Data["err.detail"] != want {
		t.Error("expected both user agent and error detail to be truncated")
	}
	if fields := entries[2].Data; fields["err.code"] != errcode.ErrorCodeDenied || fields["err.detail"] != nil {
		t.Errorf("unexpected fields for a bare error code: %v", fields)
	}
	if fields := entries[3].Data; fields["err.code"] != errcode.ErrorCodeUnknown || fields["err.message"] != want {
		t.Errorf("unexpected fields for a plain error: %v", fields)
	}
	if ctx.Value("http.request.useragent") != long || errs[1].(errcode.Error).Detail != detail {
		t.Error("logging modified the request or response")
	}
}

func TestBlobUploadRemovesMultipartFiles(t *testing.T) {
	// FormValue spills file parts larger than 32 MiB to disk.
	body := "--test\r\n" + `Content-Disposition: form-data; name="file"; filename="blob"` +
		"\r\n\r\n" + strings.Repeat("x", (32<<20)+1) + "\r\n--test--\r\n"
	for _, tc := range []struct {
		name   string
		auth   configuration.Auth
		status int
	}{
		{"rejected", configuration.Auth{"silly": {"realm": "test", "service": "test"}}, http.StatusUnauthorized},
		{"accepted", nil, http.StatusAccepted},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			t.Setenv("TMPDIR", dir)
			t.Setenv("TMP", dir) // Windows
			app := NewApp(t.Context(), &configuration.Configuration{
				Storage: configuration.Storage{"inmemory": nil},
				Auth:    tc.auth,
			})
			req := httptest.NewRequest(http.MethodPost, "/v2/probe/blobs/uploads/", strings.NewReader(body))
			req.Header.Set("Content-Type", "multipart/form-data; boundary=test")
			rec := httptest.NewRecorder()
			app.ServeHTTP(rec, req)
			if rec.Code != tc.status {
				t.Fatalf("status = %d, want %d", rec.Code, tc.status)
			}
			files, err := os.ReadDir(dir)
			if err != nil {
				t.Fatal(err)
			}
			if len(files) != 0 {
				t.Errorf("temporary files after request: %v", files)
			}
		})
	}
}

func TestBlobUploadValidatesQueryBeforeReadingBody(t *testing.T) {
	app := NewApp(t.Context(), &configuration.Configuration{
		Storage: configuration.Storage{"inmemory": nil},
	})
	defer app.Shutdown()

	start := httptest.NewRecorder()
	app.ServeHTTP(start, httptest.NewRequest(http.MethodPost, "/v2/probe/blobs/uploads/", nil))
	if start.Code != http.StatusAccepted {
		t.Fatalf("starting upload: status = %d, want 202", start.Code)
	}

	// A valid _state reaches digest validation. Neither lookup should parse the body.
	body := &countingReader{r: strings.NewReader("--test--\r\n")}
	req := httptest.NewRequest(http.MethodPut, start.Header().Get("Location"), body)
	req.Header.Set("Content-Type", "multipart/form-data; boundary=test")
	rec := httptest.NewRecorder()
	app.ServeHTTP(rec, req)
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("missing digest: status = %d, want 400", rec.Code)
	}
	resp := rec.Result()
	defer resp.Body.Close()
	checkBodyHasErrorCodes(t, "missing digest", resp, errcode.ErrorCodeDigestInvalid)
	if body.n != 0 {
		t.Errorf("read %d bytes before validating upload query", body.n)
	}
}

func TestNewAppRejectsConflictingAuth(t *testing.T) {
	defer func() {
		got := recover()
		if err, ok := got.(error); !ok || !strings.Contains(err.Error(), "multiple auth providers") {
			t.Fatalf("expected panic for conflicting auth providers, got %v", got)
		}
	}()
	NewApp(t.Context(), &configuration.Configuration{
		Auth: configuration.Auth{"none": {}, "htpasswd": {}},
	})
}

// TestNewApp covers the creation of an application via NewApp with a
// configuration.
func TestNewApp(t *testing.T) {
	ctx := dcontext.Background()
	config := configuration.Configuration{
		Storage: configuration.Storage{
			"inmemory": nil,
			"maintenance": configuration.Parameters{"uploadpurging": map[any]any{
				"enabled": false,
			}},
		},
		Auth: configuration.Auth{
			// For now, we simply test that new auth results in a viable
			// application.
			"silly": {
				"realm":   "realm-test",
				"service": "service-test",
			},
		},
	}

	// Mostly, with this test, given a sane configuration, we are simply
	// ensuring that NewApp doesn't panic. We might want to tweak this
	// behavior.
	app := NewApp(ctx, &config)

	server := httptest.NewServer(app)
	defer server.Close()
	builder, err := v2.NewURLBuilderFromString(server.URL, false)
	if err != nil {
		t.Fatalf("error creating urlbuilder: %v", err)
	}

	baseURL, err := builder.BuildBaseURL()
	if err != nil {
		t.Fatalf("error creating baseURL: %v", err)
	}

	// TODO(stevvooe): The rest of this test might belong in the API tests.

	// Just hit the app and make sure we get a 401 Unauthorized error.
	req, err := http.Get(baseURL)
	if err != nil {
		t.Fatalf("unexpected error during GET: %v", err)
	}
	defer req.Body.Close()

	if req.StatusCode != http.StatusUnauthorized {
		t.Fatalf("unexpected status code during request: %v", err)
	}

	if req.Header.Get("Content-Type") != "application/json" {
		t.Fatalf("unexpected content-type: %v != %v", req.Header.Get("Content-Type"), "application/json")
	}

	expectedAuthHeader := "Bearer realm=\"realm-test\",service=\"service-test\""
	if e, a := expectedAuthHeader, req.Header.Get("WWW-Authenticate"); e != a {
		t.Fatalf("unexpected WWW-Authenticate header: %q != %q", e, a)
	}

	var errs errcode.Errors
	dec := json.NewDecoder(req.Body)
	if err := dec.Decode(&errs); err != nil {
		t.Fatalf("error decoding error response: %v", err)
	}

	err2, ok := errs[0].(errcode.ErrorCoder)
	if !ok {
		t.Fatalf("not an ErrorCoder: %#v", errs[0])
	}
	if err2.ErrorCode() != errcode.ErrorCodeUnauthorized {
		t.Fatalf("unexpected error code: %v != %v", err2.ErrorCode(), errcode.ErrorCodeUnauthorized)
	}
}

// TestNewAppMaintenanceFromEnv covers maintenance sections that were created by
// environment variables, which the configuration parser stores as
// map[string]any instead of the map[any]any decoded from yaml.
func TestNewAppMaintenanceFromEnv(t *testing.T) {
	ctx := dcontext.Background()
	config := configuration.Configuration{
		Storage: configuration.Storage{
			"inmemory": nil,
			"maintenance": configuration.Parameters{
				"uploadpurging": map[string]any{
					"enabled": false,
				},
				"readonly": map[string]any{
					"enabled": true,
				},
			},
		},
	}

	app := NewApp(ctx, &config)
	defer app.Shutdown()

	select {
	case <-app.purgerDone:
		// upload purging is disabled, so no purger goroutine was started
	default:
		t.Fatal("expected upload purging to be disabled")
	}
	if !app.readOnly {
		t.Fatal("expected registry to be in read-only mode")
	}
}

// TestNewAppUploadPurgingPartialConfig checks that an uploadpurging section
// which sets only some keys, such as one created by a single environment
// variable, keeps the defaults for the others.
func TestNewAppUploadPurgingPartialConfig(t *testing.T) {
	for _, tc := range []struct {
		name          string
		uploadPurging any
	}{
		{"env", map[string]any{"age": "111168h"}},
		{"yaml", map[any]any{"dryrun": true}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			app := NewApp(t.Context(), &configuration.Configuration{
				Storage: configuration.Storage{
					"inmemory":    nil,
					"maintenance": configuration.Parameters{"uploadpurging": tc.uploadPurging},
				},
			})
			defer app.Shutdown()

			select {
			case <-app.purgerDone:
				t.Fatal("expected upload purging to be running")
			default:
			}
		})
	}
}

type testAppCloser struct {
	distribution.Namespace
	auth.AccessController
	err                 error
	ctxCancelledOnClose bool
	app                 *App
}

func (m *testAppCloser) Close() error {
	m.ctxCancelledOnClose = m.app.Context.Err() != nil
	return m.err
}

func TestAppShutdownStopsUploadPurger(t *testing.T) {
	ctx := dcontext.Background()
	config := configuration.Configuration{
		Storage: configuration.Storage{
			"inmemory": configuration.Parameters{},
			"maintenance": configuration.Parameters{
				"uploadpurging": map[any]any{
					"enabled":  true,
					"age":      "168h",
					"interval": "24h",
					"dryrun":   false,
				},
			},
		},
	}
	app := NewApp(ctx, &config)
	if app.purgerDone == nil {
		t.Fatal("expected purgerDone channel to be initialized")
	}

	if err := app.Shutdown(); err != nil {
		t.Fatalf("unexpected error on Shutdown: %v", err)
	}

	select {
	case <-app.purgerDone:
		// upload purger goroutine exited
	case <-time.After(5 * time.Second):
		t.Fatal("upload purger goroutine did not exit within timeout after Shutdown")
	}

	select {
	case <-app.Context.Done():
	default:
		t.Fatal("expected app context to be cancelled after Shutdown")
	}
}

func TestAppShutdownDefersCancelAfterRegistryClose(t *testing.T) {
	ctx := dcontext.Background()
	config := configuration.Configuration{
		Storage: configuration.Storage{
			"inmemory": configuration.Parameters{},
		},
	}
	app := NewApp(ctx, &config)
	registry := &testAppCloser{app: app, err: errors.New("closing registry")}
	controller := &testAppCloser{app: app, err: errors.New("closing auth controller")}
	app.registry = registry
	app.accessController = controller

	err := app.Shutdown()
	if !errors.Is(err, registry.err) || !errors.Is(err, controller.err) {
		t.Fatalf("expected both shutdown errors, got %v", err)
	}
	if registry.ctxCancelledOnClose || controller.ctxCancelledOnClose {
		t.Fatal("app context canceled before shutdown completed")
	}
	select {
	case <-app.Context.Done():
	default:
		t.Fatal("expected app context to be cancelled after Shutdown completes")
	}
}

func TestConfigureRedisExpvar(t *testing.T) {
	registry, ok := expvar.Get("registry").(*expvar.Map)
	if !ok {
		t.Fatal("missing registry expvar")
	}
	previous := registry.Get("redis")

	var cfg configuration.Configuration
	cfg.Redis.Options.Addrs = []string{"127.0.0.1:6379"}
	cfg.Redis.Options.Password = "redis-secret"
	cfg.HTTP.Secret = "http-secret"
	app := &App{Context: t.Context()}
	app.configureRedis(&cfg)
	defer app.redis.Close()
	if previous != nil {
		defer registry.Set("redis", previous)
	} else {
		defer registry.Delete("redis")
	}
	// The idle client should expose only the active connection count.
	if v := registry.Get("redis"); v == nil || v.String() != `{"Active":0}` {
		t.Error("expected only the active connection count in Redis diagnostics")
	}
}

func TestNotificationEndpointConfig(t *testing.T) {
	var logs strings.Builder
	logger := logrus.New()
	logger.SetOutput(&logs)
	app := &App{Context: dcontext.WithLogger(t.Context(), logrus.NewEntry(logger))}
	endpoint := configuration.Endpoint{
		Name:    "test-webhook",
		URL:     "https://example.com/webhook/url-secret",
		Headers: http.Header{"Authorization": {"Bearer header-secret"}},
	}
	cfg := app.notificationEndpointConfig(endpoint)
	if cfg.Headers.Get("Authorization") != "Bearer header-secret" {
		t.Error("missing authorization header for delivery")
	}
	if !strings.Contains(logs.String(), "test-webhook") {
		t.Fatal("expected endpoint name in startup log")
	}
	if strings.Contains(logs.String(), "url-secret") || strings.Contains(logs.String(), "header-secret") {
		t.Error("startup log contains notification credentials")
	}
}

// Test the access record accumulator
func TestAppendAccessRecords(t *testing.T) {
	repo := "testRepo"

	expectedResource := auth.Resource{
		Type: "repository",
		Name: repo,
	}

	expectedPullRecord := auth.Access{
		Resource: expectedResource,
		Action:   "pull",
	}
	expectedPushRecord := auth.Access{
		Resource: expectedResource,
		Action:   "push",
	}
	expectedDeleteRecord := auth.Access{
		Resource: expectedResource,
		Action:   "delete",
	}

	records := []auth.Access{}
	result := appendAccessRecords(records, http.MethodGet, repo)
	expectedResult := []auth.Access{expectedPullRecord}
	if ok := reflect.DeepEqual(result, expectedResult); !ok {
		t.Fatal("Actual access record differs from expected")
	}

	records = []auth.Access{}
	result = appendAccessRecords(records, http.MethodHead, repo)
	expectedResult = []auth.Access{expectedPullRecord}
	if ok := reflect.DeepEqual(result, expectedResult); !ok {
		t.Fatal("Actual access record differs from expected")
	}

	records = []auth.Access{}
	result = appendAccessRecords(records, http.MethodPost, repo)
	expectedResult = []auth.Access{expectedPullRecord, expectedPushRecord}
	if ok := reflect.DeepEqual(result, expectedResult); !ok {
		t.Fatal("Actual access record differs from expected")
	}

	records = []auth.Access{}
	result = appendAccessRecords(records, http.MethodPut, repo)
	expectedResult = []auth.Access{expectedPullRecord, expectedPushRecord}
	if ok := reflect.DeepEqual(result, expectedResult); !ok {
		t.Fatal("Actual access record differs from expected")
	}

	records = []auth.Access{}
	result = appendAccessRecords(records, http.MethodPatch, repo)
	expectedResult = []auth.Access{expectedPullRecord, expectedPushRecord}
	if ok := reflect.DeepEqual(result, expectedResult); !ok {
		t.Fatal("Actual access record differs from expected")
	}

	records = []auth.Access{}
	result = appendAccessRecords(records, http.MethodDelete, repo)
	expectedResult = []auth.Access{expectedDeleteRecord}
	if ok := reflect.DeepEqual(result, expectedResult); !ok {
		t.Fatal("Actual access record differs from expected")
	}
}

type countingReader struct {
	r io.Reader
	n int
}

func (c *countingReader) Read(p []byte) (int, error) {
	n, err := c.r.Read(p)
	c.n += n
	return n, err
}

// TestAuthorizedDoesNotReadBody checks that an unauthenticated request is
// rejected without the request body being read.
func TestAuthorizedDoesNotReadBody(t *testing.T) {
	config := configuration.Configuration{
		Storage: configuration.Storage{
			"inmemory": nil,
			"maintenance": configuration.Parameters{"uploadpurging": map[any]any{
				"enabled": false,
			}},
		},
		Auth: configuration.Auth{
			"silly": {
				"realm":   "realm-test",
				"service": "service-test",
			},
		},
	}
	app := NewApp(dcontext.Background(), &config)

	body := &countingReader{r: strings.NewReader("from=foo%2Fbar&mount=sha256%3Aabc")}
	req := httptest.NewRequest(http.MethodPost, "/v2/foo/baz/blobs/uploads/?from=foo/bar", body)
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	rec := httptest.NewRecorder()
	app.ServeHTTP(rec, req)

	if rec.Code != http.StatusUnauthorized {
		t.Fatalf("unexpected status code: %d", rec.Code)
	}
	if body.n != 0 {
		t.Fatalf("request body was read before authorization: %d bytes", body.n)
	}
}
