package filesystem

import (
	"bytes"
	"context"
	"math"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"testing"

	storagedriver "github.com/distribution/distribution/v3/registry/storage/driver"
	"github.com/distribution/distribution/v3/registry/storage/driver/testsuites"
	"github.com/prometheus/client_golang/prometheus"
	"github.com/stretchr/testify/require"
	"go.opentelemetry.io/otel"
	"go.opentelemetry.io/otel/attribute"
	sdktrace "go.opentelemetry.io/otel/sdk/trace"
	"go.opentelemetry.io/otel/sdk/trace/tracetest"
)

func newDriverConstructor(tb testing.TB) testsuites.DriverConstructor {
	root := tb.TempDir()

	return func() (storagedriver.StorageDriver, error) {
		return FromParameters(map[string]any{
			"rootdirectory": root,
		})
	}
}

func TestFilesystemDriverSuite(t *testing.T) {
	testsuites.Driver(t, newDriverConstructor(t), false)
}

func TestDeleteWithOpenFile(t *testing.T) {
	const dir = "/uploads/id"
	const file = dir + "/data"

	for _, target := range []string{file, dir} {
		t.Run("delete"+target, func(t *testing.T) {
			d := New(DriverParameters{RootDirectory: t.TempDir(), MaxThreads: minThreads})
			w, err := d.Writer(t.Context(), file, false)
			require.NoError(t, err)
			defer w.Close()
			r, err := d.Reader(t.Context(), file, 0)
			require.NoError(t, err)
			defer r.Close()

			require.NoError(t, d.Delete(t.Context(), target))
			_, err = d.Stat(t.Context(), target)
			require.ErrorAs(t, err, &storagedriver.PathNotFoundError{})
		})
	}
}

func TestPutContent(t *testing.T) {
	root := t.TempDir()
	d := New(DriverParameters{RootDirectory: root, MaxThreads: minThreads})
	ctx := context.Background()
	const key = "/uploads/id/startedat"

	for _, content := range []string{"initial content", "shorter", ""} {
		require.NoError(t, d.PutContent(ctx, key, []byte(content)))
		got, err := d.GetContent(ctx, key)
		require.NoError(t, err)
		require.Equal(t, content, string(got))

		entries, err := os.ReadDir(filepath.Join(root, "uploads", "id"))
		require.NoError(t, err)
		require.Len(t, entries, 1, "temporary files must not be left behind")
		require.Equal(t, "startedat", entries[0].Name())
	}
}

func TestPutContentMoveFailure(t *testing.T) {
	root := t.TempDir()
	d := New(DriverParameters{RootDirectory: root, MaxThreads: minThreads})
	ctx := context.Background()

	// A nonempty directory cannot be replaced by the temporary file.
	dest := filepath.Join(root, "target")
	require.NoError(t, os.Mkdir(dest, 0o755))
	marker := filepath.Join(dest, "keep")
	require.NoError(t, os.WriteFile(marker, []byte("original"), 0o644))

	require.Error(t, d.PutContent(ctx, "/target", []byte("replacement")))
	got, err := os.ReadFile(marker)
	require.NoError(t, err)
	require.Equal(t, "original", string(got))
	entries, err := os.ReadDir(root)
	require.NoError(t, err)
	require.Len(t, entries, 1, "failed renames must not leave temporary files")
	require.Equal(t, "target", entries[0].Name())
}

func TestPathNotFoundErrorIncludesRootDirectory(t *testing.T) {
	root := t.TempDir()
	d := New(DriverParameters{
		RootDirectory: root,
		MaxThreads:    minThreads,
	})

	missingPath := "/docker/registry/v2/blobs"
	_, err := d.Stat(context.Background(), missingPath)
	if err == nil {
		t.Fatal("expected error stating missing path")
	}

	pathNotFound, ok := err.(storagedriver.PathNotFoundError)
	if !ok {
		t.Fatalf("expected PathNotFoundError, got %T: %v", err, err)
	}

	errStr := pathNotFound.Error()
	if !strings.Contains(errStr, root) {
		t.Fatalf("expected error to contain rootdirectory %q, got %q", root, errStr)
	}
	if !strings.Contains(errStr, missingPath) {
		t.Fatalf("expected error to contain storage path %q, got %q", missingPath, errStr)
	}
}

func TestWriterBufferSize(t *testing.T) {
	ctx := context.Background()

	for _, tc := range []struct {
		name     string
		size     uint64
		expected int
	}{
		{name: "unset", size: 0, expected: int(defaultWriteBufferSize)},
		{name: "configured", size: 64 * 1024, expected: 64 * 1024},
		{name: "too large", size: math.MaxUint64, expected: int(defaultWriteBufferSize)},
	} {
		t.Run(tc.name, func(t *testing.T) {
			d := New(DriverParameters{
				RootDirectory:   t.TempDir(),
				MaxThreads:      minThreads,
				WriteBufferSize: tc.size,
			})

			w, err := d.Writer(ctx, "/file", false)
			require.NoError(t, err)
			require.Equal(t, tc.expected, w.(*fileWriter).bw.Size())

			// Write more than one buffer's worth of data in small chunks so
			// that the buffer is both filled and flushed.
			contents := bytes.Repeat([]byte("0123456789abcdef"), tc.expected/8+1)
			for chunk := range slices.Chunk(contents, 1000) {
				_, err := w.Write(chunk)
				require.NoError(t, err)
			}
			require.Equal(t, int64(len(contents)), w.Size())
			require.NoError(t, w.Commit(ctx))
			require.NoError(t, w.Close())

			got, err := d.GetContent(ctx, "/file")
			require.NoError(t, err)
			require.Equal(t, contents, got)
		})
	}
}

func BenchmarkFilesystemDriverSuite(b *testing.B) {
	testsuites.BenchDriver(b, newDriverConstructor(b))
}

func TestListNames(t *testing.T) {
	// Isolate the global tracer provider, including across repeated test runs.
	if os.Getenv("GO_TEST_LIST_NAMES") != "1" {
		cmd := exec.Command(os.Args[0], "-test.run=^TestListNames$", "-test.v")
		cmd.Env = append(os.Environ(), "GO_TEST_LIST_NAMES=1")
		output, err := cmd.CombinedOutput()
		require.NoError(t, err, "%s", output)
		return
	}

	recorder := tracetest.NewSpanRecorder()
	provider := sdktrace.NewTracerProvider(sdktrace.WithSpanProcessor(recorder))
	otel.SetTracerProvider(provider)
	t.Cleanup(func() { require.NoError(t, provider.Shutdown(context.Background())) })
	ctx, parent := provider.Tracer("test").Start(context.Background(), "listing")
	defer parent.End()
	d, err := FromParameters(map[string]any{"rootdirectory": t.TempDir()})
	require.NoError(t, err)
	require.NoError(t, d.PutContent(ctx, "/tags/z", nil))
	require.NoError(t, d.PutContent(ctx, "/tags/a/link", nil))

	listCount := func(t *testing.T) uint64 {
		t.Helper()
		families, err := prometheus.DefaultGatherer.Gather()
		require.NoError(t, err)
		for _, family := range families {
			if family.GetName() != "registry_storage_action_seconds" {
				continue
			}
			for _, metric := range family.Metric {
				var driver, action string
				for _, label := range metric.Label {
					switch label.GetName() {
					case "driver":
						driver = label.GetValue()
					case "action":
						action = label.GetValue()
					}
				}
				if driver == "filesystem" && action == "List" {
					return metric.GetHistogram().GetSampleCount()
				}
			}
		}
		return 0
	}
	listNames := func(t *testing.T, path string, observations uint64) ([]string, error) {
		t.Helper()
		recorder.Reset()
		before := listCount(t)
		names, err := storagedriver.ListNames(ctx, d, path)
		spans := recorder.Ended()
		require.Len(t, spans, 1)
		require.Equal(t, "List", spans[0].Name())
		require.Equal(t, parent.SpanContext(), spans[0].Parent())
		require.Contains(t, spans[0].Attributes(), attribute.String("io.cncf.distribution.storage.driver.name", "filesystem"))
		require.Contains(t, spans[0].Attributes(), attribute.String("io.cncf.distribution.storage.path", path))
		require.Equal(t, before+observations, listCount(t))
		return names, err
	}

	names, err := listNames(t, "/tags", 1)
	require.NoError(t, err)
	require.ElementsMatch(t, []string{"z", "a"}, names)
	original := slices.Clone(names)
	next, err := listNames(t, "/tags", 1)
	require.NoError(t, err)
	next[0] = "changed"
	require.Equal(t, original, names, "results must not share their slice")
	keys, err := d.List(ctx, "/tags")
	require.NoError(t, err)
	require.ElementsMatch(t, []string{"/tags/z", "/tags/a"}, keys)

	names, err = listNames(t, "/", 1)
	require.NoError(t, err)
	require.Equal(t, []string{"tags"}, names)
	keys, err = d.List(ctx, "/")
	require.NoError(t, err)
	require.Equal(t, []string{"/tags"}, keys)

	for _, tc := range []struct {
		path         string
		observations uint64
	}{
		{"/missing", 1},
		{"/tags/z", 1},
		{"relative", 0},
		{"/tags/", 0},
		{"/tags/invalid!", 0},
	} {
		t.Run(tc.path, func(t *testing.T) {
			_, wantErr := d.List(ctx, tc.path)
			require.Error(t, wantErr)
			got, err := listNames(t, tc.path, tc.observations)
			require.Nil(t, got)
			require.Equal(t, wantErr, err)
		})
	}

	require.NoError(t, d.Delete(ctx, "/tags/a"))
	names, err = listNames(t, "/tags", 1)
	require.NoError(t, err)
	require.Equal(t, []string{"z"}, names)
	require.NoError(t, d.Delete(ctx, "/tags/z"))
	names, err = listNames(t, "/tags", 1)
	require.NoError(t, err)
	require.Empty(t, names)
}

func TestFromParametersImpl(t *testing.T) {
	tests := []struct {
		params   map[string]any // technically the yaml can contain anything
		expected DriverParameters
		pass     bool
	}{
		// check we use default threads and root dirs
		{
			params: map[string]any{},
			expected: DriverParameters{
				RootDirectory:   defaultRootDirectory,
				MaxThreads:      defaultMaxThreads,
				WriteBufferSize: defaultWriteBufferSize,
			},
			pass: true,
		},
		// Testing initiation with a string maxThreads which can't be parsed
		{
			params: map[string]any{
				"maxthreads": "fail",
			},
			expected: DriverParameters{},
			pass:     false,
		},
		{
			params: map[string]any{
				"maxthreads": "100",
			},
			expected: DriverParameters{
				RootDirectory:   defaultRootDirectory,
				MaxThreads:      uint64(100),
				WriteBufferSize: defaultWriteBufferSize,
			},
			pass: true,
		},
		{
			params: map[string]any{
				"maxthreads": 100,
			},
			expected: DriverParameters{
				RootDirectory:   defaultRootDirectory,
				MaxThreads:      uint64(100),
				WriteBufferSize: defaultWriteBufferSize,
			},
			pass: true,
		},
		// check that we use minimum thread counts
		{
			params: map[string]any{
				"maxthreads": 1,
			},
			expected: DriverParameters{
				RootDirectory:   defaultRootDirectory,
				MaxThreads:      minThreads,
				WriteBufferSize: defaultWriteBufferSize,
			},
			pass: true,
		},
		{
			params: map[string]any{
				"writebuffersize": "1048576",
			},
			expected: DriverParameters{
				RootDirectory:   defaultRootDirectory,
				MaxThreads:      defaultMaxThreads,
				WriteBufferSize: uint64(1048576),
			},
			pass: true,
		},
		{
			params: map[string]any{
				"writebuffersize": 1048576,
			},
			expected: DriverParameters{
				RootDirectory:   defaultRootDirectory,
				MaxThreads:      defaultMaxThreads,
				WriteBufferSize: uint64(1048576),
			},
			pass: true,
		},
		// check that we use the minimum write buffer size
		{
			params: map[string]any{
				"writebuffersize": 1,
			},
			expected: DriverParameters{
				RootDirectory:   defaultRootDirectory,
				MaxThreads:      defaultMaxThreads,
				WriteBufferSize: defaultWriteBufferSize,
			},
			pass: true,
		},
		// Testing initiation with a string writebuffersize which can't be parsed
		{
			params: map[string]any{
				"writebuffersize": "fail",
			},
			expected: DriverParameters{},
			pass:     false,
		},
		{
			params: map[string]any{
				"writebuffersize": "18446744073709551615",
			},
			expected: DriverParameters{},
			pass:     false,
		},
	}

	for _, item := range tests {
		params, err := fromParametersImpl(item.params)

		if !item.pass {
			// We only need to assert that expected failures have an error
			if err == nil {
				t.Fatalf("expected error configuring filesystem driver with invalid param: %+v", item.params)
			}
			continue
		}

		if err != nil {
			t.Fatalf("unexpected error creating filesystem driver: %s", err)
		}
		// Note that we get a pointer to params back
		if !reflect.DeepEqual(*params, item.expected) {
			t.Fatalf("unexpected params from filesystem driver. expected %+v, got %+v", item.expected, params)
		}
	}
}

type filteredListDriver struct {
	*Driver
}

func (d *filteredListDriver) List(context.Context, string) ([]string, error) {
	return []string{"/tags/a"}, nil
}

func TestListNamesEmbeddedDriver(t *testing.T) {
	ctx := context.Background()
	d, err := FromParameters(map[string]any{"rootdirectory": t.TempDir()})
	require.NoError(t, err)
	require.NoError(t, d.PutContent(ctx, "/tags/a", nil))
	require.NoError(t, d.PutContent(ctx, "/tags/z", nil))
	wrapped := &filteredListDriver{Driver: d}
	names, err := storagedriver.ListNames(ctx, wrapped, "/tags")
	require.NoError(t, err)
	require.Equal(t, []string{"a"}, names)
}
