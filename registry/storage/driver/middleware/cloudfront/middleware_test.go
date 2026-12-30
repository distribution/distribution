package middleware

import (
	"context"
	"net/http"
	"os"
	"strings"
	"testing"
	"time"

	storagedriver "github.com/distribution/distribution/v3/registry/storage/driver"
	"github.com/stretchr/testify/require"
)

func TestNoConfig(t *testing.T) {
	options := make(map[string]any)
	_, err := newCloudFrontStorageMiddleware(context.Background(), nil, options)
	require.ErrorContains(t, err, "no baseurl provided")
}

func TestCloudFrontStorageMiddlewareGenerateKey(t *testing.T) {
	options := map[string]any{
		"baseurl":    "example.com",
		"privatekey": newTestPrivateKeyFile(t),
		"keypairid":  "test",
	}
	storageDriver, err := newCloudFrontStorageMiddleware(context.Background(), nil, options)
	require.NoError(t, err)
	require.NotNil(t, storageDriver)
}

type mockS3Driver struct {
	storagedriver.StorageDriver
}

func (m mockS3Driver) S3BucketKey(path string) string {
	return strings.TrimPrefix(path, "/")
}

func (m mockS3Driver) RedirectURL(_ *http.Request, path string) (string, error) {
	return "https://s3.example.com" + path, nil
}

func newTestPrivateKeyFile(t *testing.T) string {
	t.Helper()
	privk := `-----BEGIN RSA PRIVATE KEY-----
MIICXQIBAAKBgQCy0ZZsItDuYoX3y6hWqyU9YdH/0B+tlOhvjlaJqvkmAIBBatVV
VAShnEAEircBwV3i08439WYgjXnrZ0FjXBTjTKWwCsbpuWJY1w8hqHW3VDivUo1n
F9WTeclVJuEMhmiAhek3dhUdATaEDqBNskXMofSgKmQHqhPdXCgDmnzKoQIDAQAB
AoGBAJM0xI8qrjLAeqa+SktmwtZgM99StvFPt3U2iPj1/fsRyIOR7iM7ckCUf4L9
qqBQTfjQAmDArR05OlfW/dZM1IfUagiAh+Ss7KTt+re1U0sNwoAk8yJlbYAD+0Qy
vuMowSDoMnGe/5RJbdqK9n5lUZ7aZk8ybumJeuHb/ykVkU7tAkEA6LoqdQAZ9wwX
7l0gewwCiAFCYMTuGQcvd5OcjToeCQOgn94YZHQybm1DtGg3+c1raVE5M0xw7Hbs
P6KCC+Le4wJBAMSzXB7DpBFOpd8AvGNkfo/ESGCDHg3JbNxQh531zeD6Gmm4uEF+
42J1CVMyPLw5NoBh83GK08FftwN9xXIZw6sCQBnfiJTVXA2hJI/1foTvguCH8086
1ZWmvNo4aPEyguBRrOvZDzEr0eeA8kP+SirVcZmV1Bwl5XAEkKNKd9bGdC0CQFLi
wY61Ig2o9nxh8wBu+GXccCM7HQ7yMc0kogEN8xM6UKb8D6iJr4dtieBk6vLlqPGw
VMUjmteBXb064liSQsECQQDAdw9jH1Y7SJf/aujlrIuzeei3hJ6HdP1OrfM24CK1
pZeMRablbPQdp8/1NyIwimq1VlG0ohQ4P6qhW7E09ZMC
-----END RSA PRIVATE KEY-----
`
	file, err := os.CreateTemp(t.TempDir(), "pkey")
	require.NoError(t, err)
	_, err = file.WriteString(privk)
	require.NoError(t, err)
	require.NoError(t, file.Close())
	return file.Name()
}

func TestCloudFrontTrustedProxiesConfig(t *testing.T) {
	keyPath := newTestPrivateKeyFile(t)

	_, err := newCloudFrontStorageMiddleware(context.Background(), mockS3Driver{}, map[string]any{
		"baseurl":        "https://cf.example.com/",
		"privatekey":     keyPath,
		"keypairid":      "test",
		"trustedproxies": "not-a-cidr",
	})
	require.ErrorContains(t, err, "invalid trusted proxy IP or CIDR")

	driver, err := newCloudFrontStorageMiddleware(context.Background(), mockS3Driver{}, map[string]any{
		"baseurl":        "https://cf.example.com/",
		"privatekey":     keyPath,
		"keypairid":      "test",
		"trustedproxies": []any{"10.0.0.0/8", "172.16.0.10"},
	})
	require.NoError(t, err)
	require.Len(t, driver.(*cloudFrontStorageMiddleware).trustedProxies, 2)
}

func TestCloudFrontRedirectURL(t *testing.T) {
	keyPath := newTestPrivateKeyFile(t)
	ipServer := setupTest(awsIPResponse{
		Prefixes: []prefixEntry{{IPV4Prefix: "3.5.140.0/22", Region: "us-east-1"}},
	})
	defer ipServer.Close()

	newMW := func(trustedProxies any, duration time.Duration) storagedriver.StorageDriver {
		t.Helper()
		opts := map[string]any{
			"baseurl":      "https://cf.example.com/",
			"privatekey":   keyPath,
			"keypairid":    "test",
			"duration":     duration,
			"ipfilteredby": "awsregion",
			"awsregion":    "us-east-1",
			"iprangesurl":  serverIPRanges(ipServer),
		}
		if trustedProxies != nil {
			opts["trustedproxies"] = trustedProxies
		}
		driver, err := newCloudFrontStorageMiddleware(context.Background(), mockS3Driver{}, opts)
		require.NoError(t, err)
		return driver
	}

	directMW := newMW(nil, time.Hour)
	proxiedMW := newMW("10.0.0.0/8", time.Minute)

	// Either CloudFront or S3 can issue the longer-lived URL.
	require.Equal(t, time.Hour, storagedriver.RedirectGrace(directMW))
	require.Equal(t, storagedriver.DefaultRedirectURLLifetime, storagedriver.RedirectGrace(proxiedMW))

	tests := []struct {
		name       string
		driver     storagedriver.StorageDriver
		remoteAddr string
		xff        string
		wantPrefix string
	}{
		{"direct AWS peer goes to S3", directMW, "3.5.140.10:12345", "", "https://s3.example.com/"},
		{"spoofed XFF without trustedproxies goes to CloudFront", directMW, "127.0.0.1:12345", "3.5.140.10", "https://cf.example.com/"},
		{"trusted proxy forwarding AWS client goes to S3", proxiedMW, "10.0.1.5:12345", "3.5.140.10", "https://s3.example.com/"},
		{"trusted proxy with spoofed left hop goes to CloudFront", proxiedMW, "10.0.1.5:12345", "3.5.140.10, 198.51.100.9", "https://cf.example.com/"},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			req := &http.Request{RemoteAddr: tc.remoteAddr, Header: make(http.Header)}
			if tc.xff != "" {
				req.Header.Set("X-Forwarded-For", tc.xff)
			}
			got, err := tc.driver.RedirectURL(req, "/blobs/sha256/abc")
			require.NoError(t, err)
			require.True(t, strings.HasPrefix(got, tc.wantPrefix), "got URL %q, want prefix %q", got, tc.wantPrefix)
		})
	}
}
