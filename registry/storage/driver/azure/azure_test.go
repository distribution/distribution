package azure

import (
	"bytes"
	"context"
	"errors"
	"math/rand"
	"net/http"
	"os"
	"strconv"
	"strings"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"github.com/Azure/azure-sdk-for-go/sdk/azcore/policy"
	"github.com/Azure/azure-sdk-for-go/sdk/azcore/streaming"
	"github.com/Azure/azure-sdk-for-go/sdk/storage/azblob/blob"
	"github.com/Azure/azure-sdk-for-go/sdk/storage/azblob/container"
	storagedriver "github.com/distribution/distribution/v3/registry/storage/driver"
	"github.com/distribution/distribution/v3/registry/storage/driver/testsuites"
)

const (
	envCredentialsType = "AZURE_STORAGE_CREDENTIALS_TYPE"
	envAccountName     = "AZURE_STORAGE_ACCOUNT_NAME"
	envAccountKey      = "AZURE_STORAGE_ACCOUNT_KEY"
	envContainer       = "AZURE_STORAGE_CONTAINER"
	envServiceURL      = "AZURE_SERVICE_URL"
	envRootDirectory   = "AZURE_ROOT_DIRECTORY"
	envSkipVerify      = "AZURE_SKIP_VERIFY"
)

var (
	azureDriverConstructor func() (storagedriver.StorageDriver, error)
	skipCheck              func(tb testing.TB)
)

func init() {
	var (
		accountName     string
		accountKey      string
		container       string
		serviceURL      string
		rootDirectory   string
		credentialsType string
		skipVerify      string
	)

	config := []struct {
		env       string
		value     *string
		missingOk bool
	}{
		{envAccountName, &accountName, false},
		{envAccountKey, &accountKey, true},
		{envContainer, &container, true},
		{envServiceURL, &serviceURL, false},
		{envRootDirectory, &rootDirectory, true},
		{envCredentialsType, &credentialsType, true},
		{envSkipVerify, &skipVerify, true},
	}

	missing := []string{}
	for _, v := range config {
		*v.value = os.Getenv(v.env)
		if *v.value == "" && !v.missingOk {
			missing = append(missing, v.env)
		}
	}

	skipVerifyBool, err := strconv.ParseBool(skipVerify)
	if err != nil {
		// NOTE(milosgajdos): if we fail to parse AZURE_SKIP_VERIFY
		// we default to verifying TLS certs
		skipVerifyBool = false
	}

	azureDriverConstructor = func() (storagedriver.StorageDriver, error) {
		parameters := map[string]any{
			"container":     container,
			"accountname":   accountName,
			"accountkey":    accountKey,
			"serviceurl":    serviceURL,
			"rootdirectory": rootDirectory,
			"credentials": map[string]any{
				"type": credentialsType,
			},
			"skipverify": skipVerifyBool,
		}
		params, err := NewParameters(parameters)
		if err != nil {
			return nil, err
		}
		return New(context.Background(), params)
	}

	// Skip Azure storage driver tests if environment variable parameters are not provided
	skipCheck = func(tb testing.TB) {
		tb.Helper()

		if len(missing) > 0 {
			tb.Skipf("Must set %s environment variables to run Azure tests", strings.Join(missing, ", "))
		}
	}
}

func TestAzureDriverSuite(t *testing.T) {
	skipCheck(t)
	skipVerify, err := strconv.ParseBool(os.Getenv(envSkipVerify))
	if err != nil {
		skipVerify = false
	}
	testsuites.Driver(t, azureDriverConstructor, skipVerify)
}

func BenchmarkAzureDriverSuite(b *testing.B) {
	skipCheck(b)
	testsuites.BenchDriver(b, azureDriverConstructor)
}

var letterRunes = []rune("abcdefghijklmnopqrstuvwxyzABCDEFGHIJKLMNOPQRSTUVWXYZ")

func randStringRunes(n int) string {
	b := make([]rune, n)
	for i := range b {
		b[i] = letterRunes[rand.Intn(len(letterRunes))]
	}
	return string(b)
}

func TestCommitAfterMove(t *testing.T) {
	skipCheck(t)

	driver, err := azureDriverConstructor()
	if err != nil {
		t.Fatalf("unexpected error creating azure driver: %v", err)
	}

	contents := randStringRunes(4 * 1024 * 1024)
	sourcePath := "/source/file"
	destPath := "/dest/file"
	ctx := context.Background()

	// nolint:errcheck
	defer driver.Delete(ctx, sourcePath)
	// nolint:errcheck
	defer driver.Delete(ctx, destPath)

	writer, err := driver.Writer(ctx, sourcePath, false)
	if err != nil {
		t.Fatalf("unexpected error from driver.Writer: %v", err)
	}

	_, err = writer.Write([]byte(contents))
	if err != nil {
		t.Fatalf("writer.Write: unexpected error: %v", err)
	}

	err = writer.Commit(ctx)
	if err != nil {
		t.Fatalf("writer.Commit: unexpected error: %v", err)
	}

	err = writer.Close()
	if err != nil {
		t.Fatalf("writer.Close: unexpected error: %v", err)
	}

	_, err = driver.GetContent(ctx, sourcePath)
	if err != nil {
		t.Fatalf("driver.GetContent(sourcePath): unexpected error: %v", err)
	}

	err = driver.Move(ctx, sourcePath, destPath)
	if err != nil {
		t.Fatalf("driver.Move: unexpected error: %v", err)
	}

	_, err = driver.GetContent(ctx, destPath)
	if err != nil {
		t.Fatalf("GetContent(destPath): unexpected error: %v", err)
	}
}

func azureDriverForTest(t *testing.T) (storagedriver.StorageDriver, *driver) {
	t.Helper()
	skipCheck(t)

	storageDriver, err := azureDriverConstructor()
	if err != nil {
		t.Fatalf("unexpected error creating azure driver: %v", err)
	}

	azureDriver, ok := storageDriver.(*Driver)
	if !ok {
		t.Fatalf("unexpected azure driver type: %T", storageDriver)
	}
	internalDriver, ok := azureDriver.baseEmbed.Base.StorageDriver.(*driver)
	if !ok {
		t.Fatalf("unexpected internal azure driver type: %T", azureDriver.baseEmbed.Base.StorageDriver)
	}

	return storageDriver, internalDriver
}

func assertBlobType(t *testing.T, internalDriver *driver, path string, expected blob.BlobType) {
	t.Helper()

	props, err := internalDriver.client.NewBlobClient(internalDriver.blobName(path)).GetProperties(context.Background(), nil)
	if err != nil {
		t.Fatalf("GetProperties(%s): unexpected error: %v", path, err)
	}
	if props.BlobType == nil {
		t.Fatalf("GetProperties(%s): missing BlobType", path)
	}
	if *props.BlobType != expected {
		t.Fatalf("GetProperties(%s): expected blob type %s, got %s", path, expected, *props.BlobType)
	}
}

func TestPutContentCreatesBlockBlob(t *testing.T) {
	storageDriver, internalDriver := azureDriverForTest(t)

	ctx := context.Background()
	path := "/putcontent-blockblob-" + randStringRunes(16)
	contents := []byte("sha256:b708172ade643851b2b21c7b543bee28f732fd76d68e550b9dab16eb007ae4c0")

	defer func() {
		_ = storageDriver.Delete(ctx, path)
	}()

	if err := storageDriver.PutContent(ctx, path, contents); err != nil {
		t.Fatalf("PutContent: unexpected error: %v", err)
	}

	assertBlobType(t, internalDriver, path, blob.BlobTypeBlockBlob)

	got, err := storageDriver.GetContent(ctx, path)
	if err != nil {
		t.Fatalf("GetContent: unexpected error: %v", err)
	}
	if !bytes.Equal(got, contents) {
		t.Fatalf("GetContent: expected %q, got %q", contents, got)
	}
}

func TestPutContentMigratesLegacyAppendBlob(t *testing.T) {
	storageDriver, internalDriver := azureDriverForTest(t)

	ctx := context.Background()
	path := "/putcontent-legacy-appendblob-" + randStringRunes(16)
	contents := []byte("sha256:b708172ade643851b2b21c7b543bee28f732fd76d68e550b9dab16eb007ae4c0")
	legacyContents := append(append([]byte{}, contents...), contents...)
	appendBlobRef := internalDriver.client.NewAppendBlobClient(internalDriver.blobName(path))

	defer func() {
		_ = storageDriver.Delete(ctx, path)
	}()

	_ = storageDriver.Delete(ctx, path)
	if _, err := appendBlobRef.Create(ctx, nil); err != nil {
		t.Fatalf("AppendBlob.Create: unexpected error: %v", err)
	}
	if _, err := appendBlobRef.AppendBlock(ctx, streaming.NopCloser(bytes.NewReader(legacyContents)), nil); err != nil {
		t.Fatalf("AppendBlob.AppendBlock: unexpected error: %v", err)
	}

	if err := storageDriver.PutContent(ctx, path, contents); err != nil {
		t.Fatalf("PutContent: unexpected error: %v", err)
	}

	assertBlobType(t, internalDriver, path, blob.BlobTypeBlockBlob)

	got, err := storageDriver.GetContent(ctx, path)
	if err != nil {
		t.Fatalf("GetContent: unexpected error: %v", err)
	}
	if !bytes.Equal(got, contents) {
		t.Fatalf("GetContent: expected %q, got %q", contents, got)
	}
}

func TestConcurrentPutContentSamePath(t *testing.T) {
	storageDriver, internalDriver := azureDriverForTest(t)

	ctx := context.Background()
	path := "/putcontent-concurrent-" + randStringRunes(16)
	contents := []byte("sha256:b708172ade643851b2b21c7b543bee28f732fd76d68e550b9dab16eb007ae4c0")

	defer func() {
		_ = storageDriver.Delete(ctx, path)
	}()

	const writers = 16
	var wg sync.WaitGroup
	errs := make(chan error, writers)

	wg.Add(writers)
	for i := 0; i < writers; i++ {
		go func() {
			defer wg.Done()
			errs <- storageDriver.PutContent(ctx, path, contents)
		}()
	}
	wg.Wait()
	close(errs)

	for err := range errs {
		if err != nil {
			t.Fatalf("PutContent: unexpected error: %v", err)
		}
	}

	assertBlobType(t, internalDriver, path, blob.BlobTypeBlockBlob)

	got, err := storageDriver.GetContent(ctx, path)
	if err != nil {
		t.Fatalf("GetContent: unexpected error: %v", err)
	}
	if !bytes.Equal(got, contents) {
		t.Fatalf("GetContent: expected %q, got %q", contents, got)
	}
}

func TestParamParsing(t *testing.T) {
	expectErrors := []map[string]any{
		{},
		{"accountname": "acc1"},
	}
	for _, parameters := range expectErrors {
		if _, err := NewParameters(parameters); err == nil {
			t.Fatalf("Expected an error for parameter set: %v", parameters)
		}
	}
	input := []map[string]any{
		{"accountname": "acc1", "accountkey": "k1", "container": "c1", "max_retries": 1, "retry_delay": "10ms"},
		{"accountname": "acc1", "container": "c1", "credentials": map[string]any{"type": "default"}},
		{"accountname": "acc1", "container": "c1", "credentials": map[string]any{"type": "client_secret", "clientid": "c1", "tenantid": "t1", "secret": "s1"}},
	}
	expecteds := []DriverParameters{
		{
			Container: "c1", AccountName: "acc1", AccountKey: "k1",
			Realm: "core.windows.net", ServiceURL: "https://acc1.blob.core.windows.net",
			MaxRetries: 1, RetryDelay: "10ms",
		},
		{
			Container: "c1", AccountName: "acc1", Credentials: Credentials{Type: "default"},
			Realm: "core.windows.net", ServiceURL: "https://acc1.blob.core.windows.net",
			MaxRetries: 5, RetryDelay: "100ms",
		},
		{
			Container: "c1", AccountName: "acc1",
			Credentials: Credentials{Type: "client_secret", ClientID: "c1", TenantID: "t1", Secret: "s1"},
			Realm:       "core.windows.net", ServiceURL: "https://acc1.blob.core.windows.net",
			MaxRetries: 5, RetryDelay: "100ms",
		},
	}
	for i, expected := range expecteds {
		actual, err := NewParameters(input[i])
		if err != nil {
			t.Fatalf("Failed to parse: %v", input[i])
		}
		if *actual != expected {
			t.Fatalf("Expected: %v != %v", *actual, expected)
		}
	}
}

// copyResponse describes the copy headers on a start or poll response.
type copyResponse struct {
	status, id string
}

func runMove(t *testing.T, ctx context.Context, retries int, start copyResponse, pendingPolls int, last copyResponse, want string) error {
	t.Helper()
	var calls []string
	opts := &container.ClientOptions{}
	opts.PerCallPolicies = []policy.Policy{PolicyFunc(func(req *policy.Request) (*http.Response, error) {
		r := req.Raw()
		resp := &http.Response{Request: r, Header: make(http.Header), Body: http.NoBody, StatusCode: http.StatusAccepted}
		var result copyResponse
		switch {
		case r.Method == http.MethodPut && r.URL.Query().Get("comp") == "":
			calls = append(calls, "start")
			result = start
		case r.Method == http.MethodHead:
			calls = append(calls, "poll")
			resp.StatusCode = http.StatusOK
			result = last
			if pendingPolls > 0 {
				result = start
				pendingPolls--
			}
		case r.Method == http.MethodPut && r.URL.Query().Get("comp") == "copy":
			calls = append(calls, "abort:"+r.URL.Query().Get("copyid"))
			resp.StatusCode = http.StatusNoContent
		case r.Method == http.MethodDelete:
			calls = append(calls, "delete:"+r.URL.Path)
		default:
			t.Fatalf("unexpected request: %s %s", r.Method, r.URL)
		}
		resp.Header.Set("x-ms-copy-status", result.status)
		resp.Header.Set("x-ms-copy-id", result.id)
		return resp, nil
	})}
	client, err := container.NewClientWithNoCredential("https://account.blob.core.windows.net/test", opts)
	if err != nil {
		t.Fatal(err)
	}
	d := driver{client: client, maxRetries: retries, retryDelay: time.Second}
	err = d.Move(ctx, "/src", "/dst")
	if got := strings.Join(calls, " "); got != want {
		t.Errorf("Move requests = %q, want %q (error: %v)", got, want, err)
	}
	return err
}

func TestMoveCopyStatus(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		for _, retries := range []int{-1, 1, 2, 5} {
			limit := max(0, retries)
			for _, status := range []string{"success", "failed", "aborted", "pending"} {
				// Zero pending responses means the start itself is terminal.
				for pending := 0; pending <= 6; pending++ {
					if pending == 0 && status == "pending" {
						continue
					}
					last := copyResponse{status, "id"}
					start := last
					if pending > 0 {
						start = copyResponse{"pending", "id"}
					}
					polls := min(pending, limit)
					if status == "pending" {
						polls = limit
					}
					want := "start" + strings.Repeat(" poll", polls)
					success := pending <= limit && status == "success"
					if success {
						want += " delete:/test/src"
					} else if pending > limit || status == "pending" {
						want += " abort:id"
					}
					err := runMove(t, t.Context(), retries, start, max(0, pending-1), last, want)
					if (err == nil) != success {
						t.Errorf("Move with retries=%d, pending=%d, status=%s: error = %v, want success=%t", retries, pending, status, err, success)
					}
				}
			}
		}
	})
}

func TestMoveInvalidCopyResponse(t *testing.T) {
	pending := copyResponse{"pending", "id"}
	for _, tc := range []struct {
		start, last copyResponse
		want        string
	}{
		{copyResponse{"unknown", "id"}, copyResponse{}, "start"},
		{copyResponse{"", "id"}, copyResponse{}, "start"},
		{copyResponse{"pending", ""}, copyResponse{}, "start"},
		{pending, copyResponse{"", "id"}, "start poll"},
		{pending, copyResponse{"unknown", "id"}, "start poll"},
		{pending, copyResponse{"pending", ""}, "start poll"},
		{pending, copyResponse{"success", "other"}, "start poll"},
		{pending, copyResponse{"pending", "other"}, "start poll"},
	} {
		if err := runMove(t, t.Context(), 1, tc.start, 0, tc.last, tc.want); err == nil {
			t.Fatalf("Move succeeded with start=%v poll=%v", tc.start, tc.last)
		}
	}
}

func TestMoveCancelBackoff(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		ctx, cancel := context.WithTimeout(t.Context(), time.Millisecond)
		defer cancel()
		start := time.Now()
		pending := copyResponse{"pending", "id"}
		err := runMove(t, ctx, 2, pending, 0, pending, "start poll")
		if !errors.Is(err, context.DeadlineExceeded) || time.Since(start) != time.Millisecond {
			t.Errorf("Move returned %v after %s, want deadline exceeded after 1ms", err, time.Since(start))
		}
	})
}
