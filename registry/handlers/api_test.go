package handlers

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"expvar"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/http/httputil"
	"net/url"
	"os"
	"path"
	"path/filepath"
	"reflect"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/alicebob/miniredis/v2"
	"github.com/distribution/distribution/v3"
	"github.com/distribution/distribution/v3/configuration"
	"github.com/distribution/distribution/v3/internal/dcontext"
	"github.com/distribution/distribution/v3/manifest/manifestlist"
	"github.com/distribution/distribution/v3/manifest/ocischema"
	"github.com/distribution/distribution/v3/manifest/schema2"
	"github.com/distribution/distribution/v3/registry/api/errcode"
	v2 "github.com/distribution/distribution/v3/registry/api/v2"
	"github.com/distribution/distribution/v3/registry/storage"
	storagedriver "github.com/distribution/distribution/v3/registry/storage/driver"
	"github.com/distribution/distribution/v3/registry/storage/driver/factory"
	_ "github.com/distribution/distribution/v3/registry/storage/driver/filesystem"
	_ "github.com/distribution/distribution/v3/registry/storage/driver/inmemory"
	"github.com/distribution/distribution/v3/testutil"
	"github.com/distribution/reference"
	"github.com/gorilla/handlers"
	"github.com/opencontainers/go-digest"
	"github.com/opencontainers/image-spec/specs-go"
	v1 "github.com/opencontainers/image-spec/specs-go/v1"
	"github.com/sirupsen/logrus"
	hookstest "github.com/sirupsen/logrus/hooks/test"
)

var (
	headerConfig = http.Header{
		"X-Content-Type-Options": []string{"nosniff"},
	}
	emptyJSONDescriptor = distribution.Descriptor{
		MediaType: v1.DescriptorEmptyJSON.MediaType,
		Size:      v1.DescriptorEmptyJSON.Size,
		Digest:    v1.DescriptorEmptyJSON.Digest,
	}
)

const (
	// digestSha256EmptyTar is the canonical sha256 digest of empty data
	digestSha256EmptyTar = "sha256:e3b0c44298fc1c149afbf4c8996fb92427ae41e4649b934ca495991b7852b855"
)

// TestCheckAPI hits the base endpoint (/v2/) ensures we return the specified
// 200 OK response.
func TestCheckAPI(t *testing.T) {
	env := newTestEnv(t, false)
	defer env.Shutdown()
	baseURL, err := env.builder.BuildBaseURL()
	if err != nil {
		t.Fatalf("unexpected error building base url: %v", err)
	}

	resp, err := http.Get(baseURL)
	if err != nil {
		t.Fatalf("unexpected error issuing request: %v", err)
	}
	defer resp.Body.Close()

	checkResponse(t, "issuing api base check", resp, http.StatusOK)
	checkHeaders(t, resp, http.Header{
		"Content-Type":   []string{"application/json"},
		"Content-Length": []string{"2"},
	})

	p, err := io.ReadAll(resp.Body)
	if err != nil {
		t.Fatalf("unexpected error reading response body: %v", err)
	}

	if string(p) != "{}" {
		t.Fatalf("unexpected response body: %v", string(p))
	}
}

// TestCatalogAPI tests the /v2/_catalog endpoint
func TestCatalogAPI(t *testing.T) {
	env := newTestEnv(t, false)
	defer env.Shutdown()

	maxEntries := env.config.Catalog.MaxEntries
	allCatalog := []string{
		"foo/aaaa", "foo/bbbb", "foo/cccc", "foo/dddd", "foo/eeee", "foo/ffff",
	}

	chunkLen := maxEntries - 1

	catalogURL, err := env.builder.BuildCatalogURL()
	if err != nil {
		t.Fatalf("unexpected error building catalog url: %v", err)
	}

	// -----------------------------------
	// Case No. 1: Empty catalog
	resp, err := http.Get(catalogURL)
	if err != nil {
		t.Fatalf("unexpected error issuing request: %v", err)
	}
	defer resp.Body.Close()

	checkResponse(t, "issuing catalog api check", resp, http.StatusOK)

	var ctlg struct {
		Repositories []string `json:"repositories"`
	}

	dec := json.NewDecoder(resp.Body)
	if err := dec.Decode(&ctlg); err != nil {
		t.Fatalf("error decoding fetched manifest: %v", err)
	}

	// No images pushed = no image returned
	if len(ctlg.Repositories) != 0 {
		t.Fatalf("repositories returned unexpected entries (expected: %d, returned: %d)", 0, len(ctlg.Repositories))
	}

	// No pagination should be returned
	if resp.Header.Get("Link") != "" {
		t.Fatal("repositories has more data when none expected")
	}

	for _, image := range allCatalog {
		createRepository(env, t, image, "sometag")
	}

	// -----------------------------------
	// Case No. 2: Catalog populated & n is not provided nil (n internally will be min(100, maxEntries))

	resp, err = http.Get(catalogURL)
	if err != nil {
		t.Fatalf("unexpected error issuing request: %v", err)
	}
	defer resp.Body.Close()

	checkResponse(t, "issuing catalog api check", resp, http.StatusOK)

	dec = json.NewDecoder(resp.Body)
	if err = dec.Decode(&ctlg); err != nil {
		t.Fatalf("error decoding fetched manifest: %v", err)
	}

	// it must match max entries
	if len(ctlg.Repositories) != maxEntries {
		t.Fatalf("repositories returned unexpected entries (expected: %d, returned: %d)", maxEntries, len(ctlg.Repositories))
	}

	// it must return the first maxEntries entries from the catalog
	for _, image := range allCatalog[:maxEntries] {
		if !contains(ctlg.Repositories, image) {
			t.Fatalf("didn't find our repository '%s' in the catalog", image)
		}
	}

	// fail if there's no pagination
	link := resp.Header.Get("Link")
	if link == "" {
		t.Fatal("repositories has less data than expected")
	}
	// -----------------------------------
	// Case No. 2.1: Second page (n internally will be min(100, maxEntries))

	// build pagination link
	values := checkLink(t, link, maxEntries, ctlg.Repositories[len(ctlg.Repositories)-1])

	catalogURL, err = env.builder.BuildCatalogURL(values)
	if err != nil {
		t.Fatalf("unexpected error building catalog url: %v", err)
	}

	resp, err = http.Get(catalogURL)
	if err != nil {
		t.Fatalf("unexpected error issuing request: %v", err)
	}
	defer resp.Body.Close()

	checkResponse(t, "issuing catalog api check", resp, http.StatusOK)

	dec = json.NewDecoder(resp.Body)
	if err = dec.Decode(&ctlg); err != nil {
		t.Fatalf("error decoding fetched manifest: %v", err)
	}

	expectedRemainder := len(allCatalog) - maxEntries

	if len(ctlg.Repositories) != expectedRemainder {
		t.Fatalf("repositories returned unexpected entries (expected: %d, returned: %d)", expectedRemainder, len(ctlg.Repositories))
	}

	// -----------------------------------
	// Case No. 3: request n = maxentries
	values = url.Values{
		"last": []string{""},
		"n":    []string{strconv.Itoa(maxEntries)},
	}

	catalogURL, err = env.builder.BuildCatalogURL(values)
	if err != nil {
		t.Fatalf("unexpected error building catalog url: %v", err)
	}

	resp, err = http.Get(catalogURL)
	if err != nil {
		t.Fatalf("unexpected error issuing request: %v", err)
	}
	defer resp.Body.Close()

	checkResponse(t, "issuing catalog api check", resp, http.StatusOK)

	dec = json.NewDecoder(resp.Body)
	if err = dec.Decode(&ctlg); err != nil {
		t.Fatalf("error decoding fetched manifest: %v", err)
	}

	if len(ctlg.Repositories) != maxEntries {
		t.Fatalf("repositories returned unexpected entries (expected: %d, returned: %d)", maxEntries, len(ctlg.Repositories))
	}

	// fail if there's no pagination
	link = resp.Header.Get("Link")
	if link == "" {
		t.Fatal("repositories has less data than expected")
	}

	// -----------------------------------
	// Case No. 3.1: Second (last) page

	// build pagination link
	values = checkLink(t, link, maxEntries, ctlg.Repositories[len(ctlg.Repositories)-1])

	catalogURL, err = env.builder.BuildCatalogURL(values)
	if err != nil {
		t.Fatalf("unexpected error building catalog url: %v", err)
	}

	resp, err = http.Get(catalogURL)
	if err != nil {
		t.Fatalf("unexpected error issuing request: %v", err)
	}
	defer resp.Body.Close()

	checkResponse(t, "issuing catalog api check", resp, http.StatusOK)

	dec = json.NewDecoder(resp.Body)
	if err = dec.Decode(&ctlg); err != nil {
		t.Fatalf("error decoding fetched manifest: %v", err)
	}

	expectedRemainder = len(allCatalog) - maxEntries

	if len(ctlg.Repositories) != expectedRemainder {
		t.Fatalf("repositories returned unexpected entries (expected: %d, returned: %d)", expectedRemainder, len(ctlg.Repositories))
	}

	// -----------------------------------
	// Case No. 4: request n < maxentries

	values = url.Values{
		"n": []string{strconv.Itoa(chunkLen)},
	}

	catalogURL, err = env.builder.BuildCatalogURL(values)
	if err != nil {
		t.Fatalf("unexpected error building catalog url: %v", err)
	}

	resp, err = http.Get(catalogURL)
	if err != nil {
		t.Fatalf("unexpected error issuing request: %v", err)
	}
	defer resp.Body.Close()

	checkResponse(t, "issuing catalog api check", resp, http.StatusOK)

	dec = json.NewDecoder(resp.Body)
	if err = dec.Decode(&ctlg); err != nil {
		t.Fatalf("error decoding fetched manifest: %v", err)
	}

	// returns the requested amount
	if len(ctlg.Repositories) != chunkLen {
		t.Fatalf("repositories returned unexpected entries (expected: %d, returned: %d)", expectedRemainder, len(ctlg.Repositories))
	}

	// fail if there's no pagination
	link = resp.Header.Get("Link")
	if link == "" {
		t.Fatal("repositories has less data than expected")
	}

	// -----------------------------------
	// Case No. 4.1: request n < maxentries (second page)

	// build pagination link
	values = checkLink(t, link, chunkLen, ctlg.Repositories[len(ctlg.Repositories)-1])

	catalogURL, err = env.builder.BuildCatalogURL(values)
	if err != nil {
		t.Fatalf("unexpected error building catalog url: %v", err)
	}

	resp, err = http.Get(catalogURL)
	if err != nil {
		t.Fatalf("unexpected error issuing request: %v", err)
	}
	defer resp.Body.Close()

	checkResponse(t, "issuing catalog api check", resp, http.StatusOK)

	dec = json.NewDecoder(resp.Body)
	if err = dec.Decode(&ctlg); err != nil {
		t.Fatalf("error decoding fetched manifest: %v", err)
	}

	expectedRemainder = len(allCatalog) - chunkLen

	if len(ctlg.Repositories) != expectedRemainder {
		t.Fatalf("repositories returned unexpected entries (expected: %d, returned: %d)", expectedRemainder, len(ctlg.Repositories))
	}

	// -----------------------------------
	// Case No. 5: request n > maxentries

	values = url.Values{
		"n": []string{strconv.Itoa(maxEntries + 10)},
	}

	catalogURL, err = env.builder.BuildCatalogURL(values)
	if err != nil {
		t.Fatalf("unexpected error building catalog url: %v", err)
	}

	resp, err = http.Get(catalogURL)
	if err != nil {
		t.Fatalf("unexpected error issuing request: %v", err)
	}
	defer resp.Body.Close()

	checkResponse(t, "issuing catalog api check", resp, http.StatusBadRequest)
	// nolint:errcheck
	checkBodyHasErrorCodes(t, "invalid number of results requested", resp, errcode.ErrorCodePaginationNumberInvalid)

	// -----------------------------------
	// Case No. 6: request n > maxentries but <= total catalog

	values = url.Values{
		"n": []string{strconv.Itoa(len(allCatalog))},
	}

	catalogURL, err = env.builder.BuildCatalogURL(values)
	if err != nil {
		t.Fatalf("unexpected error building catalog url: %v", err)
	}

	resp, err = http.Get(catalogURL)
	if err != nil {
		t.Fatalf("unexpected error issuing request: %v", err)
	}
	defer resp.Body.Close()

	checkResponse(t, "issuing catalog api check", resp, http.StatusBadRequest)
	// nolint:errcheck
	checkBodyHasErrorCodes(t, "invalid number of results requested", resp, errcode.ErrorCodePaginationNumberInvalid)

	// -----------------------------------
	// Case No. 7: n = 0
	values = url.Values{
		"n": []string{"0"},
	}

	catalogURL, err = env.builder.BuildCatalogURL(values)
	if err != nil {
		t.Fatalf("unexpected error building catalog url: %v", err)
	}

	resp, err = http.Get(catalogURL)
	if err != nil {
		t.Fatalf("unexpected error issuing request: %v", err)
	}
	defer resp.Body.Close()

	checkResponse(t, "issuing catalog api check", resp, http.StatusOK)

	dec = json.NewDecoder(resp.Body)
	if err = dec.Decode(&ctlg); err != nil {
		t.Fatalf("error decoding fetched manifest: %v", err)
	}

	// it must match max entries
	if len(ctlg.Repositories) != 0 {
		t.Fatalf("repositories returned unexpected entries (expected: %d, returned: %d)", 0, len(ctlg.Repositories))
	}

	// -----------------------------------
	// Case No. 8: n = -1
	values = url.Values{
		"n": []string{"-1"},
	}

	catalogURL, err = env.builder.BuildCatalogURL(values)
	if err != nil {
		t.Fatalf("unexpected error building catalog url: %v", err)
	}

	resp, err = http.Get(catalogURL)
	if err != nil {
		t.Fatalf("unexpected error issuing request: %v", err)
	}
	defer resp.Body.Close()

	checkResponse(t, "issuing catalog api check", resp, http.StatusBadRequest)
	// nolint:errcheck
	checkBodyHasErrorCodes(t, "invalid number of results requested", resp, errcode.ErrorCodePaginationNumberInvalid)

	// -----------------------------------
	// Case No. 9: n = 5, max = 5, total catalog = 4
	values = url.Values{
		"n": []string{strconv.Itoa(maxEntries)},
	}

	envWithLessImages := newTestEnv(t, false)
	for _, image := range allCatalog[0:(maxEntries - 1)] {
		createRepository(envWithLessImages, t, image, "sometag")
	}

	catalogURL, err = envWithLessImages.builder.BuildCatalogURL(values)

	if err != nil {
		t.Fatalf("unexpected error building catalog url: %v", err)
	}

	resp, err = http.Get(catalogURL)
	if err != nil {
		t.Fatalf("unexpected error issuing request: %v", err)
	}
	defer resp.Body.Close()

	checkResponse(t, "issuing catalog api check", resp, http.StatusOK)

	dec = json.NewDecoder(resp.Body)
	if err = dec.Decode(&ctlg); err != nil {
		t.Fatalf("error decoding fetched manifest: %v", err)
	}

	// it must match max entries
	if len(ctlg.Repositories) != maxEntries-1 {
		t.Fatalf("repositories returned unexpected entries (expected: %d, returned: %d)", maxEntries-1, len(ctlg.Repositories))
	}
}

// TestTagsAPI tests the /v2/<name>/tags/list endpoint
func TestTagsAPI(t *testing.T) {
	env := newTestEnv(t, false)
	defer env.Shutdown()

	imageName, err := reference.WithName("test")
	if err != nil {
		t.Fatalf("unable to parse reference: %v", err)
	}

	tags := []string{
		"2j2ar",
		"asj9e",
		"jyi7b",
		"kb0j5",
		"sb71y",
	}

	for _, tag := range tags {
		createRepository(env, t, imageName.Name(), tag)
	}

	tt := []struct {
		name               string
		queryParams        url.Values
		expectedStatusCode int
		expectedBody       tagsAPIResponse
		expectedBodyErr    *errcode.ErrorCode
		expectedLinkHeader string
	}{
		{
			name:               "no query parameters",
			expectedStatusCode: http.StatusOK,
			expectedBody:       tagsAPIResponse{Name: imageName.Name(), Tags: tags},
		},
		{
			name:               "empty last query parameter",
			queryParams:        url.Values{"last": []string{""}},
			expectedStatusCode: http.StatusOK,
			expectedBody:       tagsAPIResponse{Name: imageName.Name(), Tags: tags},
		},
		{
			name:               "empty n query parameter",
			queryParams:        url.Values{"n": []string{""}},
			expectedStatusCode: http.StatusOK,
			expectedBody:       tagsAPIResponse{Name: imageName.Name(), Tags: tags},
		},
		{
			name:               "empty last and n query parameters",
			queryParams:        url.Values{"last": []string{""}, "n": []string{""}},
			expectedStatusCode: http.StatusOK,
			expectedBody:       tagsAPIResponse{Name: imageName.Name(), Tags: tags},
		},
		{
			name:               "negative n query parameter",
			queryParams:        url.Values{"n": []string{"-1"}},
			expectedStatusCode: http.StatusBadRequest,
			expectedBodyErr:    &errcode.ErrorCodePaginationNumberInvalid,
		},
		{
			name:               "non integer n query parameter",
			queryParams:        url.Values{"n": []string{"foo"}},
			expectedStatusCode: http.StatusBadRequest,
			expectedBodyErr:    &errcode.ErrorCodePaginationNumberInvalid,
		},
		{
			name:               "1st page",
			queryParams:        url.Values{"n": []string{"2"}},
			expectedStatusCode: http.StatusOK,
			expectedBody: tagsAPIResponse{Name: imageName.Name(), Tags: []string{
				"2j2ar",
				"asj9e",
			}},
			expectedLinkHeader: `</v2/test/tags/list?last=asj9e&n=2>; rel="next"`,
		},
		{
			name:               "nth page",
			queryParams:        url.Values{"last": []string{"asj9e"}, "n": []string{"1"}},
			expectedStatusCode: http.StatusOK,
			expectedBody: tagsAPIResponse{Name: imageName.Name(), Tags: []string{
				"jyi7b",
			}},
			expectedLinkHeader: `</v2/test/tags/list?last=jyi7b&n=1>; rel="next"`,
		},
		{
			name:               "last page",
			queryParams:        url.Values{"last": []string{"jyi7b"}, "n": []string{"3"}},
			expectedStatusCode: http.StatusOK,
			expectedBody: tagsAPIResponse{Name: imageName.Name(), Tags: []string{
				"kb0j5",
				"sb71y",
			}},
		},
		{
			name:               "page after last tag",
			queryParams:        url.Values{"last": []string{"sb71y"}, "n": []string{"1"}},
			expectedStatusCode: http.StatusOK,
			expectedBody:       tagsAPIResponse{Name: imageName.Name(), Tags: []string{}},
		},
		{
			name:               "page size bigger than full list",
			queryParams:        url.Values{"n": []string{"100"}},
			expectedStatusCode: http.StatusOK,
			expectedBody:       tagsAPIResponse{Name: imageName.Name(), Tags: tags},
		},
		{
			name:               "after marker",
			queryParams:        url.Values{"last": []string{"jyi7b"}},
			expectedStatusCode: http.StatusOK,
			expectedBody: tagsAPIResponse{Name: imageName.Name(), Tags: []string{
				"kb0j5",
				"sb71y",
			}},
		},
		{
			name:               "after non existent marker",
			queryParams:        url.Values{"last": []string{"does-not-exist"}, "n": []string{"3"}},
			expectedStatusCode: http.StatusOK,
			expectedBody: tagsAPIResponse{Name: imageName.Name(), Tags: []string{
				"jyi7b",
				"kb0j5",
				"sb71y",
			}},
			expectedLinkHeader: `</v2/test/tags/list?last=sb71y&n=3>; rel="next"`,
		},
	}

	for _, test := range tt {
		t.Run(test.name, func(t *testing.T) {
			tagsURL, err := env.builder.BuildTagsURL(imageName, test.queryParams)
			if err != nil {
				t.Fatalf("unexpected error building tags URL: %v", err)
			}

			resp, err := http.Get(tagsURL)
			if err != nil {
				t.Fatalf("unexpected error issuing request: %v", err)
			}
			defer resp.Body.Close()

			if resp.StatusCode != test.expectedStatusCode {
				t.Fatalf("expected response status code to be %d, got %d", test.expectedStatusCode, resp.StatusCode)
			}

			if test.expectedBodyErr != nil {
				// nolint:errcheck
				checkBodyHasErrorCodes(t, "invalid number of results requested", resp, *test.expectedBodyErr)
			} else {
				var body tagsAPIResponse
				dec := json.NewDecoder(resp.Body)
				if err := dec.Decode(&body); err != nil {
					t.Fatalf("unexpected error decoding response body: %v", err)
				}
				if !reflect.DeepEqual(body, test.expectedBody) {
					t.Fatalf("expected response body to be:\n%#v\ngot:\n%#v", test.expectedBody, body)
				}
			}

			if resp.Header.Get("Link") != test.expectedLinkHeader {
				t.Fatalf("expected response Link header to be %q, got %q", test.expectedLinkHeader, resp.Header.Get("Link"))
			}
		})
	}
}

// TestTagsAPIMaxTagsClamp verifies that the tags/list endpoint clamps an n
// query parameter greater than the server's configured MaxTags down to MaxTags
// rather than returning 400 — the OCI distribution-spec permits a server to
// return fewer than n results when a Link header is provided.
func TestTagsAPIMaxTagsClamp(t *testing.T) {
	config := configuration.Configuration{
		Storage: configuration.Storage{
			"inmemory":    configuration.Parameters{},
			"maintenance": configuration.Parameters{"uploadpurging": map[any]any{"enabled": false}},
		},
		Catalog: configuration.Catalog{MaxEntries: 5},
		Tags:    configuration.Tags{MaxTags: 2},
	}
	config.HTTP.Headers = headerConfig
	env := newTestEnvWithConfig(t, &config)
	defer env.Shutdown()

	imageName, err := reference.WithName("test")
	if err != nil {
		t.Fatalf("unable to parse reference: %v", err)
	}

	tags := []string{"2j2ar", "asj9e", "jyi7b", "kb0j5", "sb71y"}
	for _, tag := range tags {
		createRepository(env, t, imageName.Name(), tag)
	}

	tagsURL, err := env.builder.BuildTagsURL(imageName, url.Values{"n": []string{"100"}})
	if err != nil {
		t.Fatalf("unexpected error building tags URL: %v", err)
	}

	resp, err := http.Get(tagsURL)
	if err != nil {
		t.Fatalf("unexpected error issuing request: %v", err)
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusOK {
		t.Fatalf("expected response status code to be %d, got %d", http.StatusOK, resp.StatusCode)
	}

	var body tagsAPIResponse
	if err := json.NewDecoder(resp.Body).Decode(&body); err != nil {
		t.Fatalf("unexpected error decoding response body: %v", err)
	}
	expected := tagsAPIResponse{Name: imageName.Name(), Tags: []string{"2j2ar", "asj9e"}}
	if !reflect.DeepEqual(body, expected) {
		t.Fatalf("expected response body to be:\n%+v\ngot:\n%+v", expected, body)
	}

	wantLink := `</v2/test/tags/list?last=asj9e&n=2>; rel="next"`
	if got := resp.Header.Get("Link"); got != wantLink {
		t.Fatalf("expected response Link header to be %q, got %q", wantLink, got)
	}
}

// TestTagsAPISortedByUpdated tests the /v2/<name>/tags/list endpoint with sort=updated.
func TestTagsAPISortedByUpdated(t *testing.T) {
	env := newTestEnv(t, false)
	defer env.Shutdown()

	imageName, err := reference.WithName("test")
	if err != nil {
		t.Fatalf("unable to parse reference: %v", err)
	}

	// Create tags; order of creation intentionally differs from alphabetical order.
	creationOrder := []string{"kb0j5", "2j2ar", "sb71y", "asj9e", "jyi7b"}
	for _, tag := range creationOrder {
		createRepository(env, t, imageName.Name(), tag)
	}

	t.Run("sort=updated returns all tags", func(t *testing.T) {
		tagsURL, err := env.builder.BuildTagsURL(imageName, url.Values{"sort": []string{"updated"}})
		if err != nil {
			t.Fatalf("unexpected error building tags URL: %v", err)
		}
		resp, err := http.Get(tagsURL)
		if err != nil {
			t.Fatalf("unexpected error issuing request: %v", err)
		}
		defer resp.Body.Close()

		if resp.StatusCode != http.StatusOK {
			t.Fatalf("expected status 200, got %d", resp.StatusCode)
		}

		var body tagsAPIResponse
		if err := json.NewDecoder(resp.Body).Decode(&body); err != nil {
			t.Fatalf("unexpected error decoding response body: %v", err)
		}

		if body.Name != imageName.Name() {
			t.Errorf("expected name %q, got %q", imageName.Name(), body.Name)
		}

		// All tags must be present.
		if len(body.Tags) != len(creationOrder) {
			t.Fatalf("expected %d tags, got %d", len(creationOrder), len(body.Tags))
		}
		got := make(map[string]bool, len(body.Tags))
		for _, tag := range body.Tags {
			got[tag] = true
		}
		for _, tag := range creationOrder {
			if !got[tag] {
				t.Errorf("tag %q missing from response", tag)
			}
		}
	})

	t.Run("sort=updated with n paginates correctly", func(t *testing.T) {
		// Fetch first page.
		tagsURL, err := env.builder.BuildTagsURL(imageName, url.Values{
			"sort": []string{"updated"},
			"n":    []string{"2"},
		})
		if err != nil {
			t.Fatalf("unexpected error building tags URL: %v", err)
		}
		resp, err := http.Get(tagsURL)
		if err != nil {
			t.Fatalf("unexpected error issuing request: %v", err)
		}
		defer resp.Body.Close()

		if resp.StatusCode != http.StatusOK {
			t.Fatalf("expected status 200, got %d", resp.StatusCode)
		}

		var firstPage tagsAPIResponse
		if err := json.NewDecoder(resp.Body).Decode(&firstPage); err != nil {
			t.Fatalf("unexpected error decoding response body: %v", err)
		}
		if len(firstPage.Tags) != 2 {
			t.Fatalf("expected 2 tags on first page, got %d", len(firstPage.Tags))
		}

		// Parse the Link header and verify sort=updated is preserved, then use
		// the URL from the header directly (not reconstructed) for the next page.
		linkHeader := resp.Header.Get("Link")
		if linkHeader == "" {
			t.Fatal("expected Link header for first page")
		}
		nextURL := checkTagsLink(t, linkHeader, env.server.URL, 2, firstPage.Tags[len(firstPage.Tags)-1], "updated")

		// Fetch second page via the Link header URL.
		resp2, err := http.Get(nextURL)
		if err != nil {
			t.Fatalf("unexpected error issuing request: %v", err)
		}
		defer resp2.Body.Close()

		if resp2.StatusCode != http.StatusOK {
			t.Fatalf("expected status 200, got %d", resp2.StatusCode)
		}

		var secondPage tagsAPIResponse
		if err := json.NewDecoder(resp2.Body).Decode(&secondPage); err != nil {
			t.Fatalf("unexpected error decoding response body: %v", err)
		}
		if len(secondPage.Tags) != 2 {
			t.Fatalf("expected 2 tags on second page, got %d", len(secondPage.Tags))
		}

		// No overlap between pages.
		firstSet := make(map[string]bool)
		for _, tag := range firstPage.Tags {
			firstSet[tag] = true
		}
		for _, tag := range secondPage.Tags {
			if firstSet[tag] {
				t.Errorf("tag %q appeared on both pages", tag)
			}
		}
	})

	t.Run("no sort param preserves alphabetical order (backward compat)", func(t *testing.T) {
		tagsURL, err := env.builder.BuildTagsURL(imageName, nil)
		if err != nil {
			t.Fatalf("unexpected error building tags URL: %v", err)
		}
		resp, err := http.Get(tagsURL)
		if err != nil {
			t.Fatalf("unexpected error issuing request: %v", err)
		}
		defer resp.Body.Close()

		var body tagsAPIResponse
		if err := json.NewDecoder(resp.Body).Decode(&body); err != nil {
			t.Fatalf("unexpected error decoding response body: %v", err)
		}

		alphabetical := slices.Sorted(slices.Values(creationOrder))
		if !reflect.DeepEqual(body.Tags, alphabetical) {
			t.Errorf("expected alphabetical order %v, got %v", alphabetical, body.Tags)
		}
	})

	t.Run("unrecognized sort value returns 400", func(t *testing.T) {
		tagsURL, err := env.builder.BuildTagsURL(imageName, url.Values{"sort": []string{"invalid"}})
		if err != nil {
			t.Fatalf("unexpected error building tags URL: %v", err)
		}
		resp, err := http.Get(tagsURL)
		if err != nil {
			t.Fatalf("unexpected error issuing request: %v", err)
		}
		defer resp.Body.Close()

		if resp.StatusCode != http.StatusBadRequest {
			t.Fatalf("expected status 400, got %d", resp.StatusCode)
		}
	})
}

// TestTagsAPISortedByUpdatedMaxTagsClamp verifies that sort=updated respects
// the server's configured MaxTags limit, clamping an oversized n rather than
// returning 400.
func TestTagsAPISortedByUpdatedMaxTagsClamp(t *testing.T) {
	config := configuration.Configuration{
		Storage: configuration.Storage{
			"inmemory":    configuration.Parameters{},
			"maintenance": configuration.Parameters{"uploadpurging": map[any]any{"enabled": false}},
		},
		Catalog: configuration.Catalog{MaxEntries: 5},
		Tags:    configuration.Tags{MaxTags: 2},
	}
	config.HTTP.Headers = headerConfig
	env := newTestEnvWithConfig(t, &config)
	defer env.Shutdown()

	imageName, err := reference.WithName("test")
	if err != nil {
		t.Fatalf("unable to parse reference: %v", err)
	}

	tags := []string{"2j2ar", "asj9e", "jyi7b", "kb0j5", "sb71y"}
	for _, tag := range tags {
		createRepository(env, t, imageName.Name(), tag)
	}

	tagsURL, err := env.builder.BuildTagsURL(imageName, url.Values{
		"sort": []string{"updated"},
		"n":    []string{"100"},
	})
	if err != nil {
		t.Fatalf("unexpected error building tags URL: %v", err)
	}

	resp, err := http.Get(tagsURL)
	if err != nil {
		t.Fatalf("unexpected error issuing request: %v", err)
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusOK {
		t.Fatalf("expected response status code to be %d, got %d", http.StatusOK, resp.StatusCode)
	}

	var body tagsAPIResponse
	if err := json.NewDecoder(resp.Body).Decode(&body); err != nil {
		t.Fatalf("unexpected error decoding response body: %v", err)
	}
	if len(body.Tags) != 2 {
		t.Fatalf("expected 2 tags (clamped by MaxTags), got %d", len(body.Tags))
	}

	linkHeader := resp.Header.Get("Link")
	if linkHeader == "" {
		t.Fatal("expected Link header indicating more results")
	}
	checkTagsLink(t, linkHeader, env.server.URL, 2, body.Tags[len(body.Tags)-1], "updated")
}

func checkLink(t *testing.T, urlStr string, numEntries int, last string) url.Values {
	re := regexp.MustCompile("<(/v2/_catalog.*)>; rel=\"next\"")
	matches := re.FindStringSubmatch(urlStr)

	if len(matches) != 2 {
		t.Fatal("Catalog link address response was incorrect")
	}
	linkURL, _ := url.Parse(matches[1])
	urlValues := linkURL.Query()

	if urlValues.Get("n") != strconv.Itoa(numEntries) {
		t.Fatalf("Catalog link entry size is incorrect (expected: %v, returned: %v)", urlValues.Get("n"), strconv.Itoa(numEntries))
	}

	if urlValues.Get("last") != last {
		t.Fatal("Catalog link last entry is incorrect")
	}

	return urlValues
}

// checkTagsLink parses a tags Link header, asserts n, last, and sort values,
// and returns the full URL (prefixed with serverURL) ready for the next request.
func checkTagsLink(t *testing.T, linkHeader, serverURL string, numEntries int, last, sort string) string {
	t.Helper()
	re := regexp.MustCompile(`<(/v2/[^>]*/tags/list[^>]*)>; rel="next"`)
	matches := re.FindStringSubmatch(linkHeader)
	if len(matches) != 2 {
		t.Fatalf("tags link header was incorrect: %q", linkHeader)
	}
	linkURL, err := url.Parse(matches[1])
	if err != nil {
		t.Fatalf("failed to parse tags link URL: %v", err)
	}
	q := linkURL.Query()
	if q.Get("n") != strconv.Itoa(numEntries) {
		t.Errorf("link n param: expected %d, got %q", numEntries, q.Get("n"))
	}
	if q.Get("last") != last {
		t.Errorf("link last param: expected %q, got %q", last, q.Get("last"))
	}
	if sort != "" && q.Get("sort") != sort {
		t.Errorf("link sort param: expected %q, got %q", sort, q.Get("sort"))
	}
	return serverURL + matches[1]
}

func contains(elems []string, e string) bool {
	return slices.Contains(elems, e)
}

func TestURLPrefix(t *testing.T) {
	config := configuration.Configuration{
		Storage: configuration.Storage{
			"inmemory": configuration.Parameters{},
			"maintenance": configuration.Parameters{"uploadpurging": map[any]any{
				"enabled": false,
			}},
		},
	}
	config.HTTP.Prefix = "/test/"
	config.HTTP.Headers = headerConfig

	env := newTestEnvWithConfig(t, &config)
	defer env.Shutdown()

	baseURL, err := env.builder.BuildBaseURL()
	if err != nil {
		t.Fatalf("unexpected error building base url: %v", err)
	}

	parsed, _ := url.Parse(baseURL)
	if !strings.HasPrefix(parsed.Path, config.HTTP.Prefix) {
		t.Fatalf("Prefix %v not included in test url %v", config.HTTP.Prefix, baseURL)
	}

	resp, err := http.Get(baseURL)
	if err != nil {
		t.Fatalf("unexpected error issuing request: %v", err)
	}
	defer resp.Body.Close()

	checkResponse(t, "issuing api base check", resp, http.StatusOK)
	checkHeaders(t, resp, http.Header{
		"Content-Type":   []string{"application/json"},
		"Content-Length": []string{"2"},
	})
}

type blobArgs struct {
	imageName   reference.Named
	layerFile   io.ReadSeeker
	layerDigest digest.Digest
}

func makeBlobArgs(t *testing.T) blobArgs {
	layerFile, layerDigest, err := testutil.CreateRandomTarFile()
	if err != nil {
		t.Fatalf("error creating random layer file: %v", err)
	}

	args := blobArgs{
		layerFile:   layerFile,
		layerDigest: layerDigest,
	}
	args.imageName, _ = reference.WithName("foo/bar")
	return args
}

type closeErrorBlobWriter struct {
	distribution.BlobWriter
	err error
}

func (w closeErrorBlobWriter) Close() error {
	_ = w.BlobWriter.Close()
	return w.err
}

func TestBlobUploadResponseCloseError(t *testing.T) {
	env := newTestEnv(t, false)
	defer env.Shutdown()
	name, err := reference.WithName("foo/bar")
	if err != nil {
		t.Fatal(err)
	}
	repository, err := env.app.registry.Repository(env.ctx, name)
	if err != nil {
		t.Fatal(err)
	}
	upload, err := repository.Blobs(env.ctx).Create(env.ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer upload.Cancel(env.ctx)
	if _, err := upload.Write([]byte{1}); err != nil {
		t.Fatal(err)
	}
	closeErr := errors.New("upload close failed")
	buh := &blobUploadHandler{
		Context: &Context{
			App:        env.app,
			Context:    env.ctx,
			Repository: repository,
			urlBuilder: env.builder,
		},
		Upload: closeErrorBlobWriter{BlobWriter: upload, err: closeErr},
		UUID:   upload.ID(),
	}
	w := httptest.NewRecorder()
	r := httptest.NewRequest(http.MethodPatch, "/", nil)
	if err := buh.blobUploadResponse(w, r); !errors.Is(err, closeErr) {
		t.Fatalf("blobUploadResponse error = %v, want %v", err, closeErr)
	}
	for _, header := range []string{"Location", "Range", "Docker-Upload-UUID", "Content-Length"} {
		if value := w.Header().Get(header); value != "" {
			t.Errorf("failed upload advertised %s: %q", header, value)
		}
	}
}

// TestBlobAPI conducts a full test of the of the blob api.
func TestBlobAPI(t *testing.T) {
	deleteEnabled := false
	env1 := newTestEnv(t, deleteEnabled)
	defer env1.Shutdown()
	args := makeBlobArgs(t)
	testBlobAPI(t, env1, args)

	deleteEnabled = true
	env2 := newTestEnv(t, deleteEnabled)
	defer env2.Shutdown()
	args = makeBlobArgs(t)
	testBlobAPI(t, env2, args)
}

func TestBlobAPIFilesystem(t *testing.T) {
	config := configuration.Configuration{
		Storage: configuration.Storage{
			"filesystem": configuration.Parameters{"rootdirectory": t.TempDir()},
			"maintenance": configuration.Parameters{"uploadpurging": map[any]any{
				"enabled": false,
			}},
		},
	}
	config.HTTP.Headers = headerConfig
	env := newTestEnvWithConfig(t, &config)
	defer env.Shutdown()
	testBlobAPI(t, env, makeBlobArgs(t))
}

// The registry answers GET and HEAD with BLOB_UNKNOWN when the blob file is missing
// on disk and the blob descriptor cache still has its descriptor.
func TestBlobAPIFilesystemMissingFile(t *testing.T) {
	root := t.TempDir()
	config := configuration.Configuration{
		Storage: configuration.Storage{
			"filesystem": configuration.Parameters{"rootdirectory": root},
			"cache":      configuration.Parameters{"blobdescriptor": "inmemory"},
			"maintenance": configuration.Parameters{"uploadpurging": map[any]any{
				"enabled": false,
			}},
		},
	}
	config.HTTP.Headers = headerConfig
	env := newTestEnvWithConfig(t, &config)
	defer env.Shutdown()

	args := makeBlobArgs(t)
	uploadURLBase, _ := startPushLayer(t, env, args.imageName)
	blobURL := pushLayer(t, env.builder, args.imageName, args.layerDigest, uploadURLBase, args.layerFile)

	// Remove the blob file; the cached descriptor stays.
	if err := os.RemoveAll(filepath.Join(root, "docker/registry/v2/blobs")); err != nil {
		t.Fatal(err)
	}
	resp, err := http.Head(blobURL)
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	checkResponse(t, "checking a blob whose file is missing", resp, http.StatusNotFound)
	resp, err = http.Get(blobURL)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	checkResponse(t, "fetching a blob whose file is missing", resp, http.StatusNotFound)
	checkBodyHasErrorCodes(t, "fetching a blob whose file is missing", resp, errcode.ErrorCodeBlobUnknown)
}

func TestBlobDelete(t *testing.T) {
	deleteEnabled := true
	env := newTestEnv(t, deleteEnabled)
	defer env.Shutdown()

	args := makeBlobArgs(t)
	env = testBlobAPI(t, env, args)
	testBlobDelete(t, env, args)
}

func TestRelativeURL(t *testing.T) {
	config := configuration.Configuration{
		Storage: configuration.Storage{
			"inmemory": configuration.Parameters{},
			"maintenance": configuration.Parameters{"uploadpurging": map[any]any{
				"enabled": false,
			}},
		},
	}
	config.HTTP.Headers = headerConfig
	config.HTTP.RelativeURLs = false
	env := newTestEnvWithConfig(t, &config)
	defer env.Shutdown()
	ref, _ := reference.WithName("foo/bar")
	uploadURLBaseAbs, _ := startPushLayer(t, env, ref)

	u, err := url.Parse(uploadURLBaseAbs)
	if err != nil {
		t.Fatal(err)
	}
	if !u.IsAbs() {
		t.Fatal("Relative URL returned from blob upload chunk with non-relative configuration")
	}

	args := makeBlobArgs(t)
	resp, err := doPushLayer(t, env.builder, ref, args.layerDigest, uploadURLBaseAbs, args.layerFile)
	if err != nil {
		t.Fatalf("unexpected error doing layer push relative url: %v", err)
	}
	defer resp.Body.Close()
	checkResponse(t, "relativeurl blob upload", resp, http.StatusCreated)
	u, err = url.Parse(resp.Header.Get("Location"))
	if err != nil {
		t.Fatal(err)
	}
	if !u.IsAbs() {
		t.Fatal("Relative URL returned from blob upload with non-relative configuration")
	}

	config.HTTP.RelativeURLs = true
	args = makeBlobArgs(t)
	uploadURLBaseRelative, _ := startPushLayer(t, env, ref)
	u, err = url.Parse(uploadURLBaseRelative)
	if err != nil {
		t.Fatal(err)
	}
	if u.IsAbs() {
		t.Fatal("Absolute URL returned from blob upload chunk with relative configuration")
	}

	// Start a new upload in absolute mode to get a valid base URL
	config.HTTP.RelativeURLs = false
	uploadURLBaseAbs, _ = startPushLayer(t, env, ref)
	u, err = url.Parse(uploadURLBaseAbs)
	if err != nil {
		t.Fatal(err)
	}
	if !u.IsAbs() {
		t.Fatal("Relative URL returned from blob upload chunk with non-relative configuration")
	}

	// Complete upload with relative URLs enabled to ensure the final location is relative
	config.HTTP.RelativeURLs = true
	resp, err = doPushLayer(t, env.builder, ref, args.layerDigest, uploadURLBaseAbs, args.layerFile)
	if err != nil {
		t.Fatalf("unexpected error doing layer push relative url: %v", err)
	}
	defer resp.Body.Close()

	checkResponse(t, "relativeurl blob upload", resp, http.StatusCreated)
	u, err = url.Parse(resp.Header.Get("Location"))
	if err != nil {
		t.Fatal(err)
	}
	if u.IsAbs() {
		t.Fatal("Relative URL returned from blob upload with non-relative configuration")
	}
}

func TestBlobDeleteDisabled(t *testing.T) {
	deleteEnabled := false
	env := newTestEnv(t, deleteEnabled)
	defer env.Shutdown()
	args := makeBlobArgs(t)

	imageName := args.imageName
	layerDigest := args.layerDigest
	ref, _ := reference.WithDigest(imageName, layerDigest)
	layerURL, err := env.builder.BuildBlobURL(ref)
	if err != nil {
		t.Fatalf("error building url: %v", err)
	}

	resp, err := httpDelete(layerURL)
	if err != nil {
		t.Fatalf("unexpected error deleting when disabled: %v", err)
	}
	defer resp.Body.Close()

	checkResponse(t, "status of disabled delete", resp, http.StatusMethodNotAllowed)
}

func testBlobAPI(t *testing.T, env *testEnv, args blobArgs) *testEnv {
	// TODO(stevvooe): This test code is complete junk but it should cover the
	// complete flow. This must be broken down and checked against the
	// specification *before* we submit the final to docker core.
	imageName := args.imageName
	layerFile := args.layerFile
	layerDigest := args.layerDigest

	// -----------------------------------
	// Test fetch for non-existent content
	ref, _ := reference.WithDigest(imageName, layerDigest)
	layerURL, err := env.builder.BuildBlobURL(ref)
	if err != nil {
		t.Fatalf("error building url: %v", err)
	}

	resp, err := http.Get(layerURL)
	if err != nil {
		t.Fatalf("unexpected error fetching non-existent layer: %v", err)
	}
	defer resp.Body.Close()

	checkResponse(t, "fetching non-existent content", resp, http.StatusNotFound)

	// ------------------------------------------
	// Test head request for non-existent content
	resp, err = http.Head(layerURL)
	if err != nil {
		t.Fatalf("unexpected error checking head on non-existent layer: %v", err)
	}
	defer resp.Body.Close()

	checkResponse(t, "checking head on non-existent layer", resp, http.StatusNotFound)

	// ------------------------------------------
	// Start an upload, check the status then cancel
	uploadURLBase, uploadUUID := startPushLayer(t, env, imageName)

	// A status check should work
	resp, err = http.Get(uploadURLBase)
	if err != nil {
		t.Fatalf("unexpected error getting upload status: %v", err)
	}
	defer resp.Body.Close()

	checkResponse(t, "status of deleted upload", resp, http.StatusNoContent)
	checkHeaders(t, resp, http.Header{
		"Location":           []string{"*"},
		"Range":              []string{"0-0"},
		"Docker-Upload-UUID": []string{uploadUUID},
	})

	req, err := http.NewRequest(http.MethodDelete, uploadURLBase, nil)
	if err != nil {
		t.Fatalf("unexpected error creating delete request: %v", err)
	}

	resp, err = http.DefaultClient.Do(req)
	if err != nil {
		t.Fatalf("unexpected error sending delete request: %v", err)
	}
	defer resp.Body.Close()
	checkResponse(t, "deleting upload", resp, http.StatusNoContent)

	// A status check should result in 404
	resp, err = http.Get(uploadURLBase)
	if err != nil {
		t.Fatalf("unexpected error getting upload status: %v", err)
	}
	defer resp.Body.Close()
	checkResponse(t, "status of deleted upload", resp, http.StatusNotFound)

	// -----------------------------------------
	// Do layer push with an empty body and different digest
	uploadURLBase, _ = startPushLayer(t, env, imageName)
	resp, err = doPushLayer(t, env.builder, imageName, layerDigest, uploadURLBase, bytes.NewReader([]byte{}))
	if err != nil {
		t.Fatalf("unexpected error doing bad layer push: %v", err)
	}
	defer resp.Body.Close()

	checkResponse(t, "bad layer push", resp, http.StatusBadRequest)
	// nolint:errcheck
	checkBodyHasErrorCodes(t, "bad layer push", resp, errcode.ErrorCodeDigestInvalid)

	// -----------------------------------------
	// Do layer push with an empty body and correct digest
	zeroDigest, err := digest.FromReader(bytes.NewReader([]byte{}))
	if err != nil {
		t.Fatalf("unexpected error digesting empty buffer: %v", err)
	}

	uploadURLBase, _ = startPushLayer(t, env, imageName)
	pushLayer(t, env.builder, imageName, zeroDigest, uploadURLBase, bytes.NewReader([]byte{}))

	// -----------------------------------------
	// Do layer push with an empty body and correct digest

	// This is a valid but empty tarfile!
	emptyTar := bytes.Repeat([]byte("\x00"), 1024)
	emptyDigest, err := digest.FromReader(bytes.NewReader(emptyTar))
	if err != nil {
		t.Fatalf("unexpected error digesting empty tar: %v", err)
	}

	uploadURLBase, _ = startPushLayer(t, env, imageName)
	pushLayer(t, env.builder, imageName, emptyDigest, uploadURLBase, bytes.NewReader(emptyTar))

	// ------------------------------------------
	// Now, actually do successful upload.
	layerLength, err := layerFile.Seek(0, io.SeekEnd)
	if err != nil {
		t.Fatalf("unexpected error seeking layer: %v", err)
	}
	if _, err := layerFile.Seek(0, io.SeekStart); err != nil {
		t.Fatalf("unexpected error seeking layer: %v", err)
	}

	uploadURLBase, _ = startPushLayer(t, env, imageName)
	pushLayer(t, env.builder, imageName, layerDigest, uploadURLBase, layerFile)

	// ------------------------------------------
	// Now, push just a chunk
	if _, err := layerFile.Seek(0, io.SeekStart); err != nil {
		t.Fatalf("unexpected error seeking layer: %v", err)
	}

	canonicalDigester := digest.Canonical.Digester()
	if _, err := io.Copy(canonicalDigester.Hash(), layerFile); err != nil {
		t.Fatalf("error copying to digest: %v", err)
	}
	canonicalDigest := canonicalDigester.Digest()

	if _, err := layerFile.Seek(0, io.SeekStart); err != nil {
		t.Fatalf("unexpected error seeking layer: %v", err)
	}
	uploadURLBase, _ = startPushLayer(t, env, imageName)
	uploadURLBase, dgst := pushChunk(t, env.builder, imageName, uploadURLBase, layerFile, layerLength)

	// -----------------------------------------
	// Check the chunk upload status
	_, end, err := getUploadStatus(uploadURLBase)
	if err != nil {
		t.Fatalf("unexpected error doing chunk upload check: %v", err)
	}
	if end+1 != layerLength {
		t.Fatalf("getting wrong chunk upload status: %d", end)
	}

	finishUpload(t, env.builder, imageName, uploadURLBase, dgst)

	// -----------------------------------------
	// Push the layer in chunks as sha512, declaring the algorithm up front,
	// and fetch it back by its sha512 digest
	if _, err := layerFile.Seek(0, io.SeekStart); err != nil {
		t.Fatalf("unexpected error seeking layer: %v", err)
	}
	sha512Digest, err := digest.SHA512.FromReader(layerFile)
	if err != nil {
		t.Fatalf("error copying to digest: %v", err)
	}
	if _, err := layerFile.Seek(0, io.SeekStart); err != nil {
		t.Fatalf("unexpected error seeking layer: %v", err)
	}

	uploadURLBase, _ = startPushLayerWithAlgorithm(t, env, imageName, digest.SHA512)
	// Querying upload status must preserve the declared digest-algorithm in
	// the returned Location's _state token.
	statusResp, err := http.Get(uploadURLBase)
	if err != nil {
		t.Fatalf("unexpected error getting sha512 upload status: %v", err)
	}
	defer statusResp.Body.Close()
	checkResponse(t, "getting sha512 upload status", statusResp, http.StatusNoContent)
	statusLoc, err := url.Parse(statusResp.Header.Get("Location"))
	if err != nil {
		t.Fatalf("error parsing upload status Location: %v", err)
	}
	statusState, err := hmacKey(env.config.HTTP.Secret).unpackUploadState(statusLoc.Query().Get("_state"))
	if err != nil {
		t.Fatalf("error unpacking upload status state: %v", err)
	}
	if statusState.DigestAlgorithm != digest.SHA512 {
		t.Fatalf("upload status lost digest-algorithm: got %q, want %q", statusState.DigestAlgorithm, digest.SHA512)
	}
	uploadURLBase = statusResp.Header.Get("Location")
	uploadURLBase, _ = pushChunk(t, env.builder, imageName, uploadURLBase, layerFile, layerLength)
	sha512LayerURL := finishUpload(t, env.builder, imageName, uploadURLBase, sha512Digest)

	resp, err = http.Get(sha512LayerURL)
	if err != nil {
		t.Fatalf("unexpected error fetching layer by sha512 digest: %v", err)
	}
	defer resp.Body.Close()
	checkResponse(t, "fetching layer by sha512 digest", resp, http.StatusOK)
	checkHeaders(t, resp, http.Header{
		"Content-Length":        []string{fmt.Sprint(layerLength)},
		"Docker-Content-Digest": []string{sha512Digest.String()},
	})
	sha512Verifier := sha512Digest.Verifier()
	if _, err := io.Copy(sha512Verifier, resp.Body); err != nil {
		t.Fatalf("unexpected error reading response body: %v", err)
	}
	if !sha512Verifier.Verified() {
		t.Fatal("response body did not pass sha512 verification")
	}

	// Only sha256 and sha512 are supported, whether declared up front or
	// when completing the upload (sha384 is registered, but not defined by
	// the spec).
	for _, alg := range []digest.Algorithm{"sha257", digest.SHA384} {
		resp, err = http.Post(layerUploadStartURL(t, env, imageName, alg), "", nil)
		if err != nil {
			t.Fatalf("unexpected error starting layer push: %v", err)
		}
		defer resp.Body.Close()
		checkResponse(t, "starting layer push with unsupported digest-algorithm "+string(alg), resp, http.StatusBadRequest)
		// nolint:errcheck
		checkBodyHasErrorCodes(t, "starting layer push with unsupported digest-algorithm "+string(alg), resp, errcode.ErrorCodeDigestInvalid)
	}

	uploadURLBase, _ = startPushLayer(t, env, imageName)
	resp, err = doPushLayer(t, env.builder, imageName, digest.SHA384.FromBytes(emptyTar), uploadURLBase, bytes.NewReader(emptyTar))
	if err != nil {
		t.Fatalf("unexpected error doing sha384 layer push: %v", err)
	}
	defer resp.Body.Close()
	checkResponse(t, "sha384 layer push", resp, http.StatusBadRequest)
	// nolint:errcheck
	checkBodyHasErrorCodes(t, "sha384 layer push", resp, errcode.ErrorCodeDigestInvalid)

	// -----------------------------------------
	// The server can reject a range while the transport is still reading
	// the body, so give each request its own reader.
	chunk := make([]byte, 20)

	uploadURLBase, _ = startPushLayer(t, env, imageName)
	sizeInvalid := chunkOptions{
		contentRange: "0-20",
	}
	resp, err = doPushChunk(t, uploadURLBase, bytes.NewReader(chunk), sizeInvalid)
	if err != nil {
		t.Fatalf("unexpected error doing push layer request: %v", err)
	}
	defer resp.Body.Close()
	checkResponse(t, "putting size invalid chunk", resp, http.StatusBadRequest)

	uploadURLBase, _ = startPushLayer(t, env, imageName)
	outOfOrder := chunkOptions{
		contentRange: "3-22",
	}
	resp, err = doPushChunk(t, uploadURLBase, bytes.NewReader(chunk), outOfOrder)
	if err != nil {
		t.Fatalf("unexpected error doing push layer request: %v", err)
	}
	defer resp.Body.Close()
	checkResponse(t, "putting range out of order chunk", resp, http.StatusRequestedRangeNotSatisfiable)

	// ------------------------
	// Use a head request to see if the layer exists.
	resp, err = http.Head(layerURL)
	if err != nil {
		t.Fatalf("unexpected error checking head on existing layer: %v", err)
	}
	defer resp.Body.Close()
	checkResponse(t, "checking head on existing layer", resp, http.StatusOK)
	checkHeaders(t, resp, http.Header{
		"Content-Length":        []string{fmt.Sprint(layerLength)},
		"Docker-Content-Digest": []string{canonicalDigest.String()},
	})

	// ----------------
	// Fetch the layer!
	resp, err = http.Get(layerURL)
	if err != nil {
		t.Fatalf("unexpected error fetching layer: %v", err)
	}
	defer resp.Body.Close()
	checkResponse(t, "fetching layer", resp, http.StatusOK)
	checkHeaders(t, resp, http.Header{
		"Content-Length":        []string{fmt.Sprint(layerLength)},
		"Docker-Content-Digest": []string{canonicalDigest.String()},
	})

	// Verify the body
	verifier := layerDigest.Verifier()
	if _, err := io.Copy(verifier, resp.Body); err != nil {
		t.Fatalf("unexpected error reading response body: %v", err)
	}

	if !verifier.Verified() {
		t.Fatal("response body did not pass verification")
	}

	// ----------------
	// Fetch the layer with an invalid digest
	badURL := strings.Replace(layerURL, "sha256", "sha257", 1)
	resp, err = http.Get(badURL)
	if err != nil {
		t.Fatalf("unexpected error fetching layer: %v", err)
	}
	defer resp.Body.Close()
	checkResponse(t, "fetching layer bad digest", resp, http.StatusBadRequest)

	// Cache headers
	resp, err = http.Get(layerURL)
	if err != nil {
		t.Fatalf("unexpected error fetching layer: %v", err)
	}
	defer resp.Body.Close()
	checkResponse(t, "fetching layer", resp, http.StatusOK)
	checkHeaders(t, resp, http.Header{
		"Content-Length":        []string{fmt.Sprint(layerLength)},
		"Docker-Content-Digest": []string{canonicalDigest.String()},
		"ETag":                  []string{fmt.Sprintf(`"%s"`, canonicalDigest)},
		"Cache-Control":         []string{"max-age=31536000"},
	})

	// Matching etag, gives 304
	etag := resp.Header.Get("Etag")
	req, err = http.NewRequest(http.MethodGet, layerURL, nil)
	if err != nil {
		t.Fatalf("Error constructing request: %s", err)
	}
	req.Header.Set("If-None-Match", etag)

	resp, err = http.DefaultClient.Do(req)
	if err != nil {
		t.Fatalf("Error constructing request: %s", err)
	}
	defer resp.Body.Close()
	checkResponse(t, "fetching layer with etag", resp, http.StatusNotModified)

	// Send an If-Match value that does not match the ETag of the blob.
	// The registry must answer with 412 Precondition Failed.
	req, err = http.NewRequest(http.MethodGet, layerURL, nil)
	if err != nil {
		t.Fatalf("Error constructing request: %s", err)
	}
	req.Header.Set("If-Match", `"different"`)

	resp, err = http.DefaultClient.Do(req)
	if err != nil {
		t.Fatalf("Error constructing request: %s", err)
	}
	defer resp.Body.Close()
	checkResponse(t, "in response to request with bad If-Match value", resp, http.StatusPreconditionFailed)
	// The registry sends this 412 without a body, so the response
	// must announce a Content-Length of 0.
	if resp.ContentLength != 0 {
		t.Fatalf("412 response announces Content-Length %d, want 0", resp.ContentLength)
	}

	// Non-matching etag, gives 200
	req, err = http.NewRequest(http.MethodGet, layerURL, nil)
	if err != nil {
		t.Fatalf("Error constructing request: %s", err)
	}
	req.Header.Set("If-None-Match", "")
	resp, err = http.DefaultClient.Do(req)
	if err != nil {
		t.Fatalf("Error constructing request: %s", err)
	}
	defer resp.Body.Close()
	checkResponse(t, "fetching layer with invalid etag", resp, http.StatusOK)

	// Missing tests:
	// 	- Upload the same tar file under and different repository and
	//       ensure the content remains uncorrupted.
	return env
}

func testBlobDelete(t *testing.T, env *testEnv, args blobArgs) {
	// Upload a layer
	imageName := args.imageName
	layerFile := args.layerFile
	layerDigest := args.layerDigest

	ref, _ := reference.WithDigest(imageName, layerDigest)
	layerURL, err := env.builder.BuildBlobURL(ref)
	if err != nil {
		t.Fatal(err)
	}
	// ---------------
	// Delete a layer
	resp, err := httpDelete(layerURL)
	if err != nil {
		t.Fatalf("unexpected error deleting layer: %v", err)
	}
	defer resp.Body.Close()

	checkResponse(t, "deleting layer", resp, http.StatusAccepted)
	checkHeaders(t, resp, http.Header{
		"Content-Length": []string{"0"},
	})

	// ---------------
	// Try and get it back
	// Use a head request to see if the layer exists.
	resp, err = http.Head(layerURL)
	if err != nil {
		t.Fatalf("unexpected error checking head on existing layer: %v", err)
	}
	defer resp.Body.Close()

	checkResponse(t, "checking existence of deleted layer", resp, http.StatusNotFound)

	// Delete already deleted layer
	resp, err = httpDelete(layerURL)
	if err != nil {
		t.Fatalf("unexpected error deleting layer: %v", err)
	}
	defer resp.Body.Close()

	checkResponse(t, "deleting layer", resp, http.StatusNotFound)

	// ----------------
	// Attempt to delete a layer with an invalid digest
	badURL := strings.Replace(layerURL, "sha256", "sha257", 1)
	resp, err = httpDelete(badURL)
	if err != nil {
		t.Fatalf("unexpected error fetching layer: %v", err)
	}
	defer resp.Body.Close()

	checkResponse(t, "deleting layer bad digest", resp, http.StatusBadRequest)

	// ----------------
	// Reupload previously deleted blob
	if _, err := layerFile.Seek(0, io.SeekStart); err != nil {
		t.Fatalf("unexpected error seeking layer: %v", err)
	}

	uploadURLBase, _ := startPushLayer(t, env, imageName)
	pushLayer(t, env.builder, imageName, layerDigest, uploadURLBase, layerFile)

	if _, err := layerFile.Seek(0, io.SeekStart); err != nil {
		t.Fatalf("unexpected error seeking layer: %v", err)
	}
	canonicalDigester := digest.Canonical.Digester()
	if _, err := io.Copy(canonicalDigester.Hash(), layerFile); err != nil {
		t.Fatalf("error copying to digest: %v", err)
	}
	canonicalDigest := canonicalDigester.Digest()

	// ------------------------
	// Use a head request to see if it exists
	resp, err = http.Head(layerURL)
	if err != nil {
		t.Fatalf("unexpected error checking head on existing layer: %v", err)
	}
	defer resp.Body.Close()

	layerLength, _ := layerFile.Seek(0, io.SeekEnd)
	checkResponse(t, "checking head on reuploaded layer", resp, http.StatusOK)
	checkHeaders(t, resp, http.Header{
		"Content-Length":        []string{fmt.Sprint(layerLength)},
		"Docker-Content-Digest": []string{canonicalDigest.String()},
	})
}

func TestDeleteDisabled(t *testing.T) {
	env := newTestEnv(t, false)
	defer env.Shutdown()

	imageName, _ := reference.WithName("foo/bar")
	// "build" our layer file
	layerFile, layerDigest, err := testutil.CreateRandomTarFile()
	if err != nil {
		t.Fatalf("error creating random layer file: %v", err)
	}

	ref, _ := reference.WithDigest(imageName, layerDigest)
	layerURL, err := env.builder.BuildBlobURL(ref)
	if err != nil {
		t.Fatal("Error building blob URL")
	}
	uploadURLBase, _ := startPushLayer(t, env, imageName)
	pushLayer(t, env.builder, imageName, layerDigest, uploadURLBase, layerFile)

	resp, err := httpDelete(layerURL)
	if err != nil {
		t.Fatalf("unexpected error deleting layer: %v", err)
	}
	defer resp.Body.Close()

	checkResponse(t, "deleting layer with delete disabled", resp, http.StatusMethodNotAllowed)
}

// Blobs and manifests of a repository share the blob descriptor cache, so a
// lookup can succeed for a digest that is only linked as the other kind, for
// example when a client passes an image ID to the manifest endpoint.
func TestDeleteDigestOfOtherKind(t *testing.T) {
	env := newTestEnvWithConfig(t, &configuration.Configuration{
		Storage: configuration.Storage{
			"inmemory":    nil,
			"delete":      {"enabled": true},
			"cache":       {"blobdescriptor": "inmemory"},
			"maintenance": {"uploadpurging": map[any]any{"enabled": false}},
		},
		HTTP: configuration.HTTP{Headers: headerConfig},
	})
	defer env.Shutdown()

	imageName, _ := reference.WithName("foo/bar")
	manifestDigest := createRepository(env, t, imageName.Name(), "latest")

	blob := []byte("not a manifest")
	blobDigest := digest.FromBytes(blob)
	uploadURLBase, _ := startPushLayer(t, env, imageName)
	pushLayer(t, env.builder, imageName, blobDigest, uploadURLBase, bytes.NewReader(blob))

	manifestURL := func(dgst digest.Digest) string {
		ref, _ := reference.WithDigest(imageName, dgst)
		u, err := env.builder.BuildManifestURL(ref)
		checkErr(t, err, "building manifest URL")
		return u
	}
	blobURL := func(dgst digest.Digest) string {
		ref, _ := reference.WithDigest(imageName, dgst)
		u, err := env.builder.BuildBlobURL(ref)
		checkErr(t, err, "building blob URL")
		return u
	}

	for _, tc := range []struct {
		name      string
		existing  string
		deleteURL string
		code      errcode.ErrorCode
	}{
		{"blob digest as manifest", blobURL(blobDigest), manifestURL(blobDigest), errcode.ErrorCodeManifestUnknown},
		{"manifest digest as blob", manifestURL(manifestDigest), blobURL(manifestDigest), errcode.ErrorCodeBlobUnknown},
	} {
		t.Run(tc.name, func(t *testing.T) {
			// The first fetch puts the descriptor in the cache.
			resp, err := http.Get(tc.existing)
			checkErr(t, err, "fetching content")
			defer resp.Body.Close()
			checkResponse(t, "fetching content", resp, http.StatusOK)

			resp, err = httpDelete(tc.deleteURL)
			checkErr(t, err, "deleting unknown digest")
			defer resp.Body.Close()
			checkResponse(t, "deleting unknown digest", resp, http.StatusNotFound)
			checkBodyHasErrorCodes(t, "deleting unknown digest", resp, tc.code)

			resp, err = http.Get(tc.existing)
			checkErr(t, err, "fetching content after the delete")
			defer resp.Body.Close()
			checkResponse(t, "fetching content after the delete", resp, http.StatusOK)
		})
	}
}

func TestReadOnlyBlobPullSkipsRedis(t *testing.T) {
	ctx := t.Context()
	server := miniredis.RunT(t)
	cfg := &configuration.Configuration{
		Storage: configuration.Storage{
			"inmemory":    nil,
			"cache":       {"blobdescriptor": "redis"},
			"maintenance": {"readonly": map[any]any{"enabled": true}},
		},
	}
	cfg.Redis.Options.Addrs = []string{server.Addr()}
	vars := expvar.Get("registry").(*expvar.Map)
	if previous := vars.Get("redis"); previous != nil {
		defer vars.Set("redis", previous)
	} else {
		defer vars.Delete("redis")
	}
	app := NewApp(ctx, cfg)
	defer app.Shutdown()
	defer app.redis.Close()

	name, _ := reference.WithName("test")
	repo, err := app.registry.Repository(ctx, name)
	if err != nil {
		t.Fatal(err)
	}
	desc, err := repo.Blobs(ctx).Put(ctx, "application/octet-stream", []byte("layer"))
	if err != nil {
		t.Fatal(err)
	}
	// Simulate eviction just before a pull during garbage collection.
	server.FlushAll()
	req := httptest.NewRequest(http.MethodGet, "/v2/test/blobs/"+desc.Digest.String(), nil)
	rec := httptest.NewRecorder()
	app.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK || rec.Body.String() != "layer" {
		t.Fatalf("blob pull returned %d: %q", rec.Code, rec.Body.String())
	}
	if keys := server.Keys(); len(keys) != 0 {
		t.Fatalf("read-only pull repopulated Redis: %v", keys)
	}
}

func TestProxyReadOnly(t *testing.T) {
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		t.Errorf("read-only mirror contacted upstream for %s", r.URL)
	}))
	defer upstream.Close()
	app := NewApp(t.Context(), &configuration.Configuration{
		Proxy: configuration.Proxy{RemoteURL: upstream.URL},
		Storage: configuration.Storage{
			"inmemory":    nil,
			"delete":      {"enabled": true},
			"maintenance": {"readonly": map[any]any{"enabled": true}},
		},
	})
	defer app.Shutdown()
	req := httptest.NewRequest(http.MethodGet, "/v2/test/blobs/"+digest.FromString("missing").String(), nil)
	rec := httptest.NewRecorder()
	app.ServeHTTP(rec, req)
	if rec.Code != http.StatusNotFound {
		t.Fatalf("read-only cache miss returned %d: %s", rec.Code, rec.Body)
	}
}

func TestDeleteReadOnly(t *testing.T) {
	env := newTestEnv(t, true)
	defer env.Shutdown()

	imageName, _ := reference.WithName("foo/bar")
	// "build" our layer file
	layerFile, layerDigest, err := testutil.CreateRandomTarFile()
	if err != nil {
		t.Fatalf("error creating random layer file: %v", err)
	}

	ref, _ := reference.WithDigest(imageName, layerDigest)
	layerURL, err := env.builder.BuildBlobURL(ref)
	if err != nil {
		t.Fatal("Error building blob URL")
	}
	uploadURLBase, _ := startPushLayer(t, env, imageName)
	pushLayer(t, env.builder, imageName, layerDigest, uploadURLBase, layerFile)

	env.app.readOnly = true

	resp, err := httpDelete(layerURL)
	if err != nil {
		t.Fatalf("unexpected error deleting layer: %v", err)
	}
	defer resp.Body.Close()

	checkResponse(t, "deleting layer in read-only mode", resp, http.StatusMethodNotAllowed)
}

func TestStartPushReadOnly(t *testing.T) {
	env := newTestEnv(t, true)
	defer env.Shutdown()
	env.app.readOnly = true

	imageName, _ := reference.WithName("foo/bar")

	layerUploadURL, err := env.builder.BuildBlobUploadURL(imageName)
	if err != nil {
		t.Fatalf("unexpected error building layer upload url: %v", err)
	}

	resp, err := http.Post(layerUploadURL, "", nil)
	if err != nil {
		t.Fatalf("unexpected error starting layer push: %v", err)
	}
	defer resp.Body.Close()

	checkResponse(t, "starting push in read-only mode", resp, http.StatusMethodNotAllowed)
}

func httpDelete(url string) (*http.Response, error) {
	req, err := http.NewRequest(http.MethodDelete, url, nil)
	if err != nil {
		return nil, err
	}

	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		return nil, err
	}

	return resp, err
}

type manifestArgs struct {
	imageName reference.Named
	mediaType string
	manifest  distribution.Manifest
	dgst      digest.Digest
}

func TestPutManifestLogLimits(t *testing.T) {
	env := newTestEnv(t, false)
	defer env.Shutdown()

	logged := func(n int) int {
		logger, hook := hookstest.NewNullLogger()
		logger.SetLevel(logrus.DebugLevel)
		ctx := dcontext.WithLogger(t.Context(), logrus.NewEntry(logger))
		manifest := v1.Manifest{
			Versioned: specs.Versioned{SchemaVersion: 2},
			MediaType: v1.MediaTypeImageManifest,
			Config:    v1.Descriptor{MediaType: v1.MediaTypeImageConfig, Digest: digest.FromString("config")},
		}
		for i := range n {
			manifest.Layers = append(manifest.Layers, v1.Descriptor{
				MediaType: v1.MediaTypeImageManifest,
				Digest:    digest.FromString(fmt.Sprint(i)),
			})
		}
		body, err := json.Marshal(manifest)
		checkErr(t, err, "marshalling manifest")
		req := httptest.NewRequestWithContext(ctx, http.MethodPut, "/v2/test/manifests/latest", bytes.NewReader(body))
		req.Header.Set("Content-Type", manifest.MediaType)
		rec := httptest.NewRecorder()
		env.app.ServeHTTP(rec, req)

		resp := rec.Result()
		defer resp.Body.Close()
		checkResponse(t, "putting manifest", resp, http.StatusBadRequest)
		errs, _, _ := checkBodyHasErrorCodes(t, "putting manifest", resp, errcode.ErrorCodeManifestBlobUnknown)
		if len(errs) != n+1 { // layers and config
			t.Fatalf("got %d errors, want %d", len(errs), n+1)
		}
		return len(hook.AllEntries())
	}

	// Once the error limit is reached, more missing references should only
	// grow the response, even with storage debug logging enabled.
	if a, b := logged(20), logged(40); a < 20 || a != b {
		t.Errorf("20 and 40 missing layers produced %d and %d log entries", a, b)
	}
}

func TestPutManifestInvalidReferenceDigest(t *testing.T) {
	env := newTestEnv(t, false)
	defer env.Shutdown()

	repo, err := reference.WithName("foo/invalid-digest")
	checkErr(t, err, "creating repository name")
	ref, err := reference.WithTag(repo, "latest")
	checkErr(t, err, "creating tag reference")
	manifestURL, err := env.builder.BuildManifestURL(ref)
	checkErr(t, err, "building manifest URL")

	for _, mediaType := range []string{
		v1.MediaTypeImageIndex,
		manifestlist.MediaTypeManifestList,
		v1.MediaTypeImageManifest,
		schema2.MediaTypeManifest,
	} {
		for _, dgst := range []digest.Digest{
			"notadigest",
			"sha256:abcd",
			"md5:d41d8cd98f00b204e9800998ecf8427e",
		} {
			descriptor := v1.Descriptor{Digest: dgst, Size: 1}
			var manifest any
			switch mediaType {
			case v1.MediaTypeImageIndex, manifestlist.MediaTypeManifestList:
				manifest = v1.Index{
					Versioned: specs.Versioned{SchemaVersion: 2},
					MediaType: mediaType,
					Manifests: []v1.Descriptor{descriptor},
				}
			default:
				manifest = v1.Manifest{
					Versioned: specs.Versioned{SchemaVersion: 2},
					MediaType: mediaType,
					Config:    descriptor,
				}
			}

			msg := fmt.Sprintf("putting %s manifest with reference %s", mediaType, dgst)
			resp := putManifest(t, msg, manifestURL, mediaType, manifest)
			defer resp.Body.Close()
			if resp.StatusCode != http.StatusBadRequest {
				t.Fatalf("unexpected status %s: expected %d, got %d", msg, http.StatusBadRequest, resp.StatusCode)
			}
			checkBodyHasErrorCodes(t, msg, resp, errcode.ErrorCodeDigestInvalid, errcode.ErrorCodeManifestBlobUnknown)
		}
	}
}

func TestPutManifestInvalidStoredDigest(t *testing.T) {
	env := newTestEnv(t, false)
	defer env.Shutdown()

	repo, err := reference.WithName("foo/invalid-stored-digest")
	checkErr(t, err, "creating repository name")
	ref, err := reference.WithTag(repo, "latest")
	checkErr(t, err, "creating tag reference")
	manifestURL, err := env.builder.BuildManifestURL(ref)
	checkErr(t, err, "building manifest URL")

	for _, mediaType := range []string{
		v1.MediaTypeImageIndex,
		manifestlist.MediaTypeManifestList,
		v1.MediaTypeImageManifest,
		schema2.MediaTypeManifest,
	} {
		for _, storedDigest := range []string{
			"notadigest",
			"sha256:abcd",
			"md5:d41d8cd98f00b204e9800998ecf8427e",
		} {
			t.Run(mediaType+"/"+storedDigest, func(t *testing.T) {
				descriptor := v1.Descriptor{Digest: digest.FromString("child"), Size: 1}
				var manifest any
				var linkPath string
				switch mediaType {
				case v1.MediaTypeImageIndex, manifestlist.MediaTypeManifestList:
					manifest = v1.Index{
						Versioned: specs.Versioned{SchemaVersion: 2},
						MediaType: mediaType,
						Manifests: []v1.Descriptor{descriptor},
					}
					linkPath = path.Join("/docker/registry/v2/repositories", repo.Name(), "_manifests/revisions/sha256", descriptor.Digest.Encoded(), "link")
				default:
					manifest = v1.Manifest{
						Versioned: specs.Versioned{SchemaVersion: 2},
						MediaType: mediaType,
						Config:    descriptor,
					}
					linkPath = path.Join("/docker/registry/v2/repositories", repo.Name(), "_layers/sha256", descriptor.Digest.Encoded(), "link")
				}
				checkErr(t, env.app.driver.PutContent(env.ctx, linkPath, []byte(storedDigest)), "writing damaged link")

				msg := "putting manifest with damaged stored link"
				resp := putManifest(t, msg, manifestURL, mediaType, manifest)
				defer resp.Body.Close()
				if resp.StatusCode != http.StatusInternalServerError {
					t.Fatalf("unexpected status for damaged stored link: expected %d, got %d", http.StatusInternalServerError, resp.StatusCode)
				}
				checkBodyHasErrorCodes(t, msg, resp, errcode.ErrorCodeUnknown, errcode.ErrorCodeManifestBlobUnknown)
			})
		}
	}
}

func TestManifestAPI(t *testing.T) {
	schema2Repo, _ := reference.WithName("foo/schema2")

	deleteEnabled := false
	env1 := newTestEnv(t, deleteEnabled)
	defer env1.Shutdown()
	schema2Args := testManifestAPISchema2(t, env1, schema2Repo, "schema2tag")
	testManifestAPIManifestList(t, env1, schema2Args)

	deleteEnabled = true
	env2 := newTestEnv(t, deleteEnabled)
	defer env2.Shutdown()
	schema2Args = testManifestAPISchema2(t, env2, schema2Repo, "schema2tag")
	testManifestAPIManifestList(t, env2, schema2Args)
}

func TestManifestAPI_DeleteTag(t *testing.T) {
	env := newTestEnv(t, true)
	defer env.Shutdown()

	imageName, err := reference.WithName("foo/bar")
	checkErr(t, err, "building image name")

	tag := "latest"
	dgst := createRepository(env, t, imageName.Name(), tag)

	ref, err := reference.WithTag(imageName, tag)
	checkErr(t, err, "building tag reference")

	u, err := env.builder.BuildManifestURL(ref)
	checkErr(t, err, "building tag URL")

	resp, err := httpDelete(u)
	m := "deleting tag"
	checkErr(t, err, m)
	defer resp.Body.Close()

	checkResponse(t, m, resp, http.StatusAccepted)
	if resp.Body != http.NoBody {
		t.Fatal("unexpected response body")
	}

	msg := "checking tag no longer exists"
	resp, err = http.Get(u)
	checkErr(t, err, msg)
	defer resp.Body.Close()
	checkResponse(t, msg, resp, http.StatusNotFound)

	digestRef, err := reference.WithDigest(imageName, dgst)
	checkErr(t, err, "building manifest digest reference")

	u, err = env.builder.BuildManifestURL(digestRef)
	checkErr(t, err, "building manifest URL")

	msg = "checking manifest still exists"
	resp, err = http.Head(u)
	checkErr(t, err, msg)
	defer resp.Body.Close()
	checkResponse(t, msg, resp, http.StatusOK)
}

func TestManifestAPI_DeleteTag_Unknown(t *testing.T) {
	env := newTestEnv(t, true)
	defer env.Shutdown()

	imageName, err := reference.WithName("foo/bar")
	checkErr(t, err, "building named object")

	ref, err := reference.WithTag(imageName, "latest")
	checkErr(t, err, "building tag reference")

	u, err := env.builder.BuildManifestURL(ref)
	checkErr(t, err, "building tag URL")

	resp, err := httpDelete(u)
	msg := "deleting unknown tag"
	checkErr(t, err, msg)
	defer resp.Body.Close()

	checkResponse(t, msg, resp, http.StatusNotFound)
	// nolint:errcheck
	checkBodyHasErrorCodes(t, msg, resp, errcode.ErrorCodeManifestUnknown)
}

func TestManifestAPI_DeleteTag_ReadOnly(t *testing.T) {
	env := newTestEnv(t, false)
	defer env.Shutdown()
	env.app.readOnly = true

	imageName, err := reference.WithName("foo/bar")
	checkErr(t, err, "building named object")

	ref, err := reference.WithTag(imageName, "latest")
	checkErr(t, err, "building tag reference")

	u, err := env.builder.BuildManifestURL(ref)
	checkErr(t, err, "building URL")

	resp, err := httpDelete(u)
	msg := "deleting tag"
	checkErr(t, err, msg)
	defer resp.Body.Close()

	checkResponse(t, msg, resp, http.StatusMethodNotAllowed)
}

func TestManifestAPI_DeleteTag_DeleteDisabled(t *testing.T) {
	env := newTestEnv(t, false)
	defer env.Shutdown()

	imageName, err := reference.WithName("foo/bar")
	checkErr(t, err, "building named object")

	tag := "latest"
	createRepository(env, t, imageName.Name(), tag)

	ref, err := reference.WithTag(imageName, tag)
	checkErr(t, err, "building tag reference")

	u, err := env.builder.BuildManifestURL(ref)
	checkErr(t, err, "building tag URL")

	resp, err := httpDelete(u)
	msg := "deleting tag with delete disabled"
	checkErr(t, err, msg)
	defer resp.Body.Close()

	checkResponse(t, msg, resp, http.StatusMethodNotAllowed)
	// nolint:errcheck
	checkBodyHasErrorCodes(t, msg, resp, errcode.ErrorCodeUnsupported)

	msg = "checking tag exists after rejected delete"
	resp, err = http.Get(u)
	checkErr(t, err, msg)
	defer resp.Body.Close()
	checkResponse(t, msg, resp, http.StatusOK)
}

func TestManifestAPI_NameTooLong(t *testing.T) {
	config := configuration.Configuration{
		Storage: configuration.Storage{
			"inmemory":    configuration.Parameters{},
			"cache":       configuration.Parameters{"blobdescriptor": "inmemory"},
			"maintenance": configuration.Parameters{"uploadpurging": map[any]any{"enabled": false}},
		},
	}
	config.HTTP.Headers = headerConfig
	env := newTestEnvWithConfig(t, &config)
	defer env.Shutdown()

	// "foo" is a domain to WithName but part of the path (docker.io/foo/...) to the cache.
	for _, tc := range []struct {
		name string
		repo string
	}{
		{
			name: "rejected by reference.WithName",
			repo: "foo/" + strings.Repeat("a", reference.RepositoryNameTotalLengthMax+1),
		},
		{
			name: "rejected by the blob descriptor cache",
			repo: "foo/" + strings.Repeat("a", reference.RepositoryNameTotalLengthMax),
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			resp, err := http.Get(env.server.URL + "/v2/" + tc.repo + "/manifests/latest")
			checkErr(t, err, tc.name)
			defer resp.Body.Close()

			checkResponse(t, tc.name, resp, http.StatusBadRequest)
			// nolint:errcheck
			checkBodyHasErrorCodes(t, tc.name, resp, errcode.ErrorCodeNameInvalid)
		})
	}
}

// storageManifestErrDriverFactory implements the factory.StorageDriverFactory interface.
type storageManifestErrDriverFactory struct{}

const (
	repositoryWithManifestNotFound    = "manifesttagnotfound"
	repositoryWithManifestInvalidPath = "manifestinvalidpath"
	repositoryWithManifestBadLink     = "manifestbadlink"
	repositoryWithGenericStorageError = "genericstorageerr"
)

func (factory *storageManifestErrDriverFactory) Create(ctx context.Context, parameters map[string]any) (storagedriver.StorageDriver, error) {
	// Initialize the mock driver
	errGenericStorage := errors.New("generic storage error")
	return &mockErrorDriver{
		returnErrs: []mockErrorMapping{
			{
				pathMatch: fmt.Sprintf("%s/_manifests/tags", repositoryWithManifestNotFound),
				content:   nil,
				err:       storagedriver.PathNotFoundError{},
			},
			{
				pathMatch: fmt.Sprintf("%s/_manifests/tags", repositoryWithManifestInvalidPath),
				content:   nil,
				err:       storagedriver.InvalidPathError{},
			},
			{
				pathMatch: fmt.Sprintf("%s/_manifests/tags", repositoryWithManifestBadLink),
				content:   []byte("this is a bad sha"),
				err:       nil,
			},
			{
				pathMatch: fmt.Sprintf("%s/_manifests/tags", repositoryWithGenericStorageError),
				content:   nil,
				err:       errGenericStorage,
			},
		},
	}, nil
}

type mockErrorMapping struct {
	pathMatch string
	content   []byte
	err       error
}

// mockErrorDriver implements StorageDriver to force storage error on manifest request
type mockErrorDriver struct {
	storagedriver.StorageDriver
	returnErrs []mockErrorMapping
}

func (dr *mockErrorDriver) GetContent(ctx context.Context, path string) ([]byte, error) {
	for _, returns := range dr.returnErrs {
		if strings.Contains(path, returns.pathMatch) {
			return returns.content, returns.err
		}
	}
	return nil, errors.New("Unknown storage error")
}

func TestGetManifestWithStorageError(t *testing.T) {
	factory.Register("storagemanifesterror", &storageManifestErrDriverFactory{})
	config := configuration.Configuration{
		Storage: configuration.Storage{
			"storagemanifesterror": configuration.Parameters{},
			"maintenance": configuration.Parameters{"uploadpurging": map[any]any{
				"enabled": false,
			}},
		},
	}
	config.HTTP.Headers = headerConfig
	env1 := newTestEnvWithConfig(t, &config)
	defer env1.Shutdown()

	repo, _ := reference.WithName(repositoryWithManifestNotFound)
	testManifestWithStorageError(t, env1, repo, http.StatusNotFound, errcode.ErrorCodeManifestUnknown)

	repo, _ = reference.WithName(repositoryWithGenericStorageError)
	testManifestWithStorageError(t, env1, repo, http.StatusInternalServerError, errcode.ErrorCodeUnknown)

	repo, _ = reference.WithName(repositoryWithManifestInvalidPath)
	testManifestWithStorageError(t, env1, repo, http.StatusInternalServerError, errcode.ErrorCodeUnknown)

	repo, _ = reference.WithName(repositoryWithManifestBadLink)
	testManifestWithStorageError(t, env1, repo, http.StatusInternalServerError, errcode.ErrorCodeUnknown)
}

func TestManifestDelete(t *testing.T) {
	schema2Repo, _ := reference.WithName("foo/schema2")

	deleteEnabled := true
	env := newTestEnv(t, deleteEnabled)
	defer env.Shutdown()
	schema2Args := testManifestAPISchema2(t, env, schema2Repo, "schema2tag")
	testManifestDelete(t, env, schema2Args)
}

type cancelAfterRevisionDeleteDriver struct {
	storagedriver.StorageDriver
	cancel context.CancelFunc
}

func (d cancelAfterRevisionDeleteDriver) Delete(ctx context.Context, p string) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if strings.Contains(p, "/_manifests/tags/") {
		if _, ok := ctx.Deadline(); !ok {
			return errors.New("tag cleanup context has no deadline")
		}
	}
	if err := d.StorageDriver.Delete(ctx, p); err != nil {
		return err
	}
	if strings.Contains(p, "/_manifests/revisions/") {
		d.cancel()
	}
	return nil
}

func TestManifestDeleteCleansUpTagsAfterRequestCancellation(t *testing.T) {
	env := newTestEnv(t, true)
	defer env.Shutdown()

	const tag = "latest"
	image, err := reference.WithName("foo/bar")
	checkErr(t, err, "building image name")
	dgst := createRepository(env, t, image.Name(), tag)

	ctx, cancel := context.WithCancel(env.ctx)
	defer cancel()
	d := cancelAfterRevisionDeleteDriver{StorageDriver: env.app.driver, cancel: cancel}
	reg, err := storage.NewRegistry(env.ctx, d, storage.EnableDelete)
	checkErr(t, err, "opening registry")
	repo, err := reg.Repository(env.ctx, image)
	checkErr(t, err, "opening repository")

	handler := &manifestHandler{
		Context: &Context{App: env.app, Context: ctx, Repository: repo},
		Digest:  dgst,
	}
	recorder := httptest.NewRecorder()
	handler.DeleteManifest(recorder, httptest.NewRequestWithContext(ctx, http.MethodDelete, "/", nil))

	if !errors.Is(ctx.Err(), context.Canceled) {
		t.Fatal("manifest deletion did not cancel the request")
	}
	_, err = repo.Tags(env.ctx).Get(env.ctx, tag)
	var unknownTag distribution.ErrTagUnknown
	if !errors.As(err, &unknownTag) {
		t.Fatalf("Get(%q) = %v, want ErrTagUnknown (handler errors: %v)", tag, err, handler.Errors)
	}
	if len(handler.Errors) != 0 || recorder.Code != http.StatusAccepted {
		t.Fatalf("DeleteManifest returned HTTP %d with errors %v, want HTTP %d with no errors", recorder.Code, handler.Errors, http.StatusAccepted)
	}
}

func TestManifestDeleteDisabled(t *testing.T) {
	schema2Repo, _ := reference.WithName("foo/schema2")
	deleteEnabled := false
	env := newTestEnv(t, deleteEnabled)
	defer env.Shutdown()
	testManifestDeleteDisabled(t, env, schema2Repo)
}

func testManifestDeleteDisabled(t *testing.T, env *testEnv, imageName reference.Named) {
	ref, _ := reference.WithDigest(imageName, digestSha256EmptyTar)
	manifestURL, err := env.builder.BuildManifestURL(ref)
	if err != nil {
		t.Fatalf("unexpected error getting manifest url: %v", err)
	}

	resp, err := httpDelete(manifestURL)
	if err != nil {
		t.Fatalf("unexpected error deleting manifest %v", err)
	}
	defer resp.Body.Close()

	checkResponse(t, "status of disabled delete of manifest", resp, http.StatusMethodNotAllowed)
}

func testManifestWithStorageError(t *testing.T, env *testEnv, imageName reference.Named, expectedStatusCode int, expectedErrorCode errcode.ErrorCode) {
	tag := "latest"
	tagRef, _ := reference.WithTag(imageName, tag)
	manifestURL, err := env.builder.BuildManifestURL(tagRef)
	if err != nil {
		t.Fatalf("unexpected error getting manifest url: %v", err)
	}

	// -----------------------------
	// Attempt to fetch the manifest
	resp, err := http.Get(manifestURL)
	if err != nil {
		t.Fatalf("unexpected error getting manifest: %v", err)
	}
	defer resp.Body.Close()
	checkResponse(t, "getting non-existent manifest", resp, expectedStatusCode)
	// nolint:errcheck
	checkBodyHasErrorCodes(t, "getting non-existent manifest", resp, expectedErrorCode)
}

func testManifestAPISchema2(t *testing.T, env *testEnv, imageName reference.Named, tag string) manifestArgs {
	args := manifestArgs{
		imageName: imageName,
		mediaType: schema2.MediaTypeManifest,
	}

	tagRef, _ := reference.WithTag(imageName, tag)
	manifestURL, err := env.builder.BuildManifestURL(tagRef)
	if err != nil {
		t.Fatalf("unexpected error getting manifest url: %v", err)
	}

	// -----------------------------
	// Attempt to fetch the manifest
	resp, err := http.Get(manifestURL)
	if err != nil {
		t.Fatalf("unexpected error getting manifest: %v", err)
	}
	defer resp.Body.Close()

	checkResponse(t, "getting non-existent manifest", resp, http.StatusNotFound)
	// nolint:errcheck
	checkBodyHasErrorCodes(t, "getting non-existent manifest", resp, errcode.ErrorCodeManifestUnknown)

	tagsURL, err := env.builder.BuildTagsURL(imageName)
	if err != nil {
		t.Fatalf("unexpected error building tags url: %v", err)
	}

	resp, err = http.Get(tagsURL)
	if err != nil {
		t.Fatalf("unexpected error getting unknown tags: %v", err)
	}
	defer resp.Body.Close()

	// Check that we get an unknown repository error when asking for tags
	checkResponse(t, "getting unknown manifest tags", resp, http.StatusNotFound)
	// nolint:errcheck
	checkBodyHasErrorCodes(t, "getting unknown manifest tags", resp, errcode.ErrorCodeNameUnknown)

	// --------------------------------
	// Attempt to push manifest with missing config and missing layers
	manifest := &schema2.Manifest{
		Versioned: specs.Versioned{SchemaVersion: 2},
		MediaType: schema2.MediaTypeManifest,
		Config: v1.Descriptor{
			Digest:    "sha256:1a9ec845ee94c202b2d5da74a24f0ed2058318bfa9879fa541efaecba272e86b",
			Size:      3253,
			MediaType: schema2.MediaTypeImageConfig,
		},
		Layers: []v1.Descriptor{
			{
				Digest:    "sha256:463434349086340864309863409683460843608348608934092322395278926a",
				Size:      6323,
				MediaType: schema2.MediaTypeLayer,
			},
			{
				Digest:    "sha256:630923423623623423352523525237238023652897356239852383652aaaaaaa",
				Size:      6863,
				MediaType: schema2.MediaTypeLayer,
			},
		},
	}

	resp = putManifest(t, "putting missing config manifest", manifestURL, schema2.MediaTypeManifest, manifest)
	defer resp.Body.Close()
	checkResponse(t, "putting missing config manifest", resp, http.StatusBadRequest)
	_, p, counts := checkBodyHasErrorCodes(t, "putting missing config manifest", resp, errcode.ErrorCodeManifestBlobUnknown)

	expectedCounts := map[errcode.ErrorCode]int{
		errcode.ErrorCodeManifestBlobUnknown: 3,
	}

	if !reflect.DeepEqual(counts, expectedCounts) {
		t.Fatalf("unexpected number of error codes encountered: %v\n!=\n%v\n---\n%s", counts, expectedCounts, string(p))
	}

	// Push a config, and reference it in the manifest
	sampleConfig := []byte(`{
		"architecture": "amd64",
		"history": [
		  {
		    "created": "2015-10-31T22:22:54.690851953Z",
		    "created_by": "/bin/sh -c #(nop) ADD file:a3bc1e842b69636f9df5256c49c5374fb4eef1e281fe3f282c65fb853ee171c5 in /"
		  },
		  {
		    "created": "2015-10-31T22:22:55.613815829Z",
		    "created_by": "/bin/sh -c #(nop) CMD [\"sh\"]"
		  }
		],
		"rootfs": {
		  "diff_ids": [
		    "sha256:c6f988f4874bb0add23a778f753c65efe992244e148a1d2ec2a8b664fb66bbd1",
		    "sha256:5f70bf18a086007016e948b04aed3b82103a36bea41755b6cddfaf10ace3c6ef"
		  ],
		  "type": "layers"
		}
	}`)
	sampleConfigDigest := digest.FromBytes(sampleConfig)

	uploadURLBase, _ := startPushLayer(t, env, imageName)
	pushLayer(t, env.builder, imageName, sampleConfigDigest, uploadURLBase, bytes.NewReader(sampleConfig))
	manifest.Config.Digest = sampleConfigDigest
	manifest.Config.Size = int64(len(sampleConfig))

	// The manifest should still be invalid, because its layer doesn't exist
	resp = putManifest(t, "putting missing layer manifest", manifestURL, schema2.MediaTypeManifest, manifest)
	defer resp.Body.Close()
	checkResponse(t, "putting missing layer manifest", resp, http.StatusBadRequest)
	_, p, counts = checkBodyHasErrorCodes(t, "getting unknown manifest tags", resp, errcode.ErrorCodeManifestBlobUnknown)

	expectedCounts = map[errcode.ErrorCode]int{
		errcode.ErrorCodeManifestBlobUnknown: 2,
	}

	if !reflect.DeepEqual(counts, expectedCounts) {
		t.Fatalf("unexpected number of error codes encountered: %v\n!=\n%v\n---\n%s", counts, expectedCounts, string(p))
	}

	// Push 2 random layers
	expectedLayers := make(map[digest.Digest]io.ReadSeeker)

	for i := range manifest.Layers {
		rs, dgst, err := testutil.CreateRandomTarFile()
		if err != nil {
			t.Fatalf("error creating random layer %d: %v", i, err)
		}

		expectedLayers[dgst] = rs
		manifest.Layers[i].Digest = dgst

		uploadURLBase, _ := startPushLayer(t, env, imageName)
		pushLayer(t, env.builder, imageName, dgst, uploadURLBase, rs)
	}

	// -------------------
	// Push the manifest with all layers pushed.
	deserializedManifest, err := schema2.FromStruct(*manifest)
	if err != nil {
		t.Fatalf("could not create DeserializedManifest: %v", err)
	}
	_, canonical, err := deserializedManifest.Payload()
	if err != nil {
		t.Fatalf("could not get manifest payload: %v", err)
	}
	dgst := digest.FromBytes(canonical)
	args.dgst = dgst
	args.manifest = deserializedManifest

	digestRef, _ := reference.WithDigest(imageName, dgst)
	manifestDigestURL, err := env.builder.BuildManifestURL(digestRef)
	checkErr(t, err, "building manifest url")

	resp = putManifest(t, "putting manifest no error", manifestURL, schema2.MediaTypeManifest, manifest)
	defer resp.Body.Close()
	checkResponse(t, "putting manifest no error", resp, http.StatusCreated)
	checkHeaders(t, resp, http.Header{
		"Location":              []string{manifestDigestURL},
		"Docker-Content-Digest": []string{dgst.String()},
	})

	// --------------------
	// Push by digest -- should get same result
	resp = putManifest(t, "putting manifest by digest", manifestDigestURL, schema2.MediaTypeManifest, manifest)
	defer resp.Body.Close()
	checkResponse(t, "putting manifest by digest", resp, http.StatusCreated)
	checkHeaders(t, resp, http.Header{
		"Location":              []string{manifestDigestURL},
		"Docker-Content-Digest": []string{dgst.String()},
	})

	// --------------------
	// Push by sha512 digest, and fetch it back that way
	sha512Dgst := digest.SHA512.FromBytes(canonical)
	sha512Ref, _ := reference.WithDigest(imageName, sha512Dgst)
	manifestSha512URL, err := env.builder.BuildManifestURL(sha512Ref)
	checkErr(t, err, "building sha512 manifest url")

	resp = putManifest(t, "putting manifest by sha512 digest", manifestSha512URL, schema2.MediaTypeManifest, manifest)
	defer resp.Body.Close()
	checkResponse(t, "putting manifest by sha512 digest", resp, http.StatusCreated)
	checkHeaders(t, resp, http.Header{
		"Location":              []string{manifestSha512URL},
		"Docker-Content-Digest": []string{sha512Dgst.String()},
	})

	sha512Req, err := http.NewRequest(http.MethodGet, manifestSha512URL, nil)
	if err != nil {
		t.Fatalf("Error constructing request: %s", err)
	}
	sha512Req.Header.Set("Accept", schema2.MediaTypeManifest)
	resp, err = http.DefaultClient.Do(sha512Req)
	checkErr(t, err, "fetching manifest by sha512 digest")
	defer resp.Body.Close()
	checkResponse(t, "fetching manifest by sha512 digest", resp, http.StatusOK)
	checkHeaders(t, resp, http.Header{
		"Docker-Content-Digest": []string{sha512Dgst.String()},
	})
	fetchedBySha512, err := io.ReadAll(resp.Body)
	checkErr(t, err, "reading manifest fetched by sha512 digest")
	if !bytes.Equal(fetchedBySha512, canonical) {
		t.Fatal("manifest fetched by sha512 digest does not match")
	}

	// sha384 is registered, but not defined by the spec
	sha384Ref, _ := reference.WithDigest(imageName, digest.SHA384.FromBytes(canonical))
	manifestSha384URL, err := env.builder.BuildManifestURL(sha384Ref)
	checkErr(t, err, "building sha384 manifest url")
	resp = putManifest(t, "putting manifest by sha384 digest", manifestSha384URL, schema2.MediaTypeManifest, manifest)
	defer resp.Body.Close()
	checkResponse(t, "putting manifest by sha384 digest", resp, http.StatusBadRequest)
	// nolint:errcheck
	checkBodyHasErrorCodes(t, "putting manifest by sha384 digest", resp, errcode.ErrorCodeDigestInvalid)

	// ------------------
	// Fetch by tag name

	// HEAD requests should emit a logging entry and not contain a body
	hook := hookstest.NewGlobal()
	defer hook.Reset()

	headReq, err := http.NewRequest(http.MethodHead, manifestURL, nil)
	if err != nil {
		t.Fatalf("Error constructing request: %s", err)
	}
	headResp, err := http.DefaultClient.Do(headReq)
	if err != nil {
		t.Fatalf("unexpected error head manifest: %v", err)
	}
	defer headResp.Body.Close()

	checkResponse(t, "head uploaded manifest", headResp, http.StatusOK)
	checkHeaders(t, headResp, http.Header{
		"Docker-Content-Digest": []string{dgst.String()},
		"ETag":                  []string{fmt.Sprintf(`"%s"`, dgst)},
	})

	lastMsg := hook.LastEntry()
	if v := lastMsg.Data["http.request.method"]; v != http.MethodHead {
		t.Errorf("expected http.request.method to be %q, got %q", http.MethodHead, v)
	}
	if v := lastMsg.Data["http.response.status"]; v != http.StatusOK {
		t.Errorf("expected http.response.status to be %d, got %d", http.StatusOK, v)
	}

	headBody, err := io.ReadAll(headResp.Body)
	if err != nil {
		t.Fatalf("reading body for head manifest: %v", err)
	}

	if len(headBody) > 0 {
		t.Fatalf("unexpected body length for head manifest: %d", len(headBody))
	}

	req, err := http.NewRequest(http.MethodGet, manifestURL, nil)
	if err != nil {
		t.Fatalf("Error constructing request: %s", err)
	}
	req.Header.Set("Accept", schema2.MediaTypeManifest)
	resp, err = http.DefaultClient.Do(req)
	if err != nil {
		t.Fatalf("unexpected error fetching manifest: %v", err)
	}
	defer resp.Body.Close()

	checkResponse(t, "fetching uploaded manifest", resp, http.StatusOK)
	checkHeaders(t, resp, http.Header{
		"Docker-Content-Digest": []string{dgst.String()},
		"ETag":                  []string{fmt.Sprintf(`"%s"`, dgst)},
	})

	var fetchedManifest schema2.DeserializedManifest
	dec := json.NewDecoder(resp.Body)

	if err := dec.Decode(&fetchedManifest); err != nil {
		t.Fatalf("error decoding fetched manifest: %v", err)
	}

	_, fetchedCanonical, err := fetchedManifest.Payload()
	if err != nil {
		t.Fatalf("error getting manifest payload: %v", err)
	}

	if !bytes.Equal(fetchedCanonical, canonical) {
		t.Fatal("manifests do not match")
	}

	// ---------------
	// Fetch by digest

	// HEAD requests should not contain a body
	headReq, err = http.NewRequest(http.MethodHead, manifestDigestURL, nil)
	if err != nil {
		t.Fatalf("Error constructing request: %s", err)
	}
	headResp, err = http.DefaultClient.Do(headReq)
	if err != nil {
		t.Fatalf("unexpected error head manifest: %v", err)
	}
	defer headResp.Body.Close()

	checkResponse(t, "head uploaded manifest by digest", headResp, http.StatusOK)
	checkHeaders(t, headResp, http.Header{
		"Docker-Content-Digest": []string{dgst.String()},
		"ETag":                  []string{fmt.Sprintf(`"%s"`, dgst)},
	})

	headBody, err = io.ReadAll(headResp.Body)
	if err != nil {
		t.Fatalf("reading body for head manifest by digest: %v", err)
	}

	if len(headBody) > 0 {
		t.Fatalf("unexpected body length for head manifest: %d", len(headBody))
	}
	req, err = http.NewRequest(http.MethodGet, manifestDigestURL, nil)
	if err != nil {
		t.Fatalf("Error constructing request: %s", err)
	}
	req.Header.Set("Accept", schema2.MediaTypeManifest)
	resp, err = http.DefaultClient.Do(req)
	checkErr(t, err, "fetching manifest by digest")
	defer resp.Body.Close()

	checkResponse(t, "fetching uploaded manifest", resp, http.StatusOK)
	checkHeaders(t, resp, http.Header{
		"Docker-Content-Digest": []string{dgst.String()},
		"ETag":                  []string{fmt.Sprintf(`"%s"`, dgst)},
	})

	var fetchedManifestByDigest schema2.DeserializedManifest
	dec = json.NewDecoder(resp.Body)
	if err := dec.Decode(&fetchedManifestByDigest); err != nil {
		t.Fatalf("error decoding fetched manifest: %v", err)
	}

	_, fetchedCanonical, err = fetchedManifest.Payload()
	if err != nil {
		t.Fatalf("error getting manifest payload: %v", err)
	}

	if !bytes.Equal(fetchedCanonical, canonical) {
		t.Fatal("manifests do not match")
	}

	// Get by name with etag, gives 304
	etag := resp.Header.Get("Etag")
	req, err = http.NewRequest(http.MethodGet, manifestURL, nil)
	if err != nil {
		t.Fatalf("Error constructing request: %s", err)
	}
	req.Header.Set("If-None-Match", etag)
	resp, err = http.DefaultClient.Do(req)
	if err != nil {
		t.Fatalf("Error constructing request: %s", err)
	}
	defer resp.Body.Close()

	checkResponse(t, "fetching manifest by name with etag", resp, http.StatusNotModified)

	// Get by digest with etag, gives 304
	req, err = http.NewRequest(http.MethodGet, manifestDigestURL, nil)
	if err != nil {
		t.Fatalf("Error constructing request: %s", err)
	}
	req.Header.Set("If-None-Match", etag)
	resp, err = http.DefaultClient.Do(req)
	if err != nil {
		t.Fatalf("Error constructing request: %s", err)
	}
	defer resp.Body.Close()

	checkResponse(t, "fetching manifest by dgst with etag", resp, http.StatusNotModified)

	// Ensure that the tag is listed.
	resp, err = http.Get(tagsURL)
	if err != nil {
		t.Fatalf("unexpected error getting unknown tags: %v", err)
	}
	defer resp.Body.Close()

	checkResponse(t, "getting unknown manifest tags", resp, http.StatusOK)
	dec = json.NewDecoder(resp.Body)

	var tagsResponse tagsAPIResponse

	if err := dec.Decode(&tagsResponse); err != nil {
		t.Fatalf("unexpected error decoding error response: %v", err)
	}

	if tagsResponse.Name != imageName.Name() {
		t.Fatalf("tags name should match image name: %v != %v", tagsResponse.Name, imageName)
	}

	if len(tagsResponse.Tags) != 1 {
		t.Fatalf("expected some tags in response: %v", tagsResponse.Tags)
	}

	if tagsResponse.Tags[0] != tag {
		t.Fatalf("tag not as expected: %q != %q", tagsResponse.Tags[0], tag)
	}

	return args
}

func testManifestAPIManifestList(t *testing.T, env *testEnv, args manifestArgs) {
	imageName := args.imageName
	tag := "manifestlisttag"

	tagRef, _ := reference.WithTag(imageName, tag)
	manifestURL, err := env.builder.BuildManifestURL(tagRef)
	if err != nil {
		t.Fatalf("unexpected error getting manifest url: %v", err)
	}

	// --------------------------------
	// Attempt to push manifest list that refers to an unknown manifest
	manifestList := &manifestlist.ManifestList{
		Versioned: specs.Versioned{SchemaVersion: 2},
		MediaType: manifestlist.MediaTypeManifestList,
		Manifests: []manifestlist.ManifestDescriptor{
			{
				Descriptor: v1.Descriptor{
					Digest:    "sha256:1a9ec845ee94c202b2d5da74a24f0ed2058318bfa9879fa541efaecba272e86b",
					Size:      3253,
					MediaType: schema2.MediaTypeManifest,
				},
				Platform: manifestlist.PlatformSpec{
					Architecture: "amd64",
					OS:           "linux",
				},
			},
		},
	}

	resp := putManifest(t, "putting missing manifest manifestlist", manifestURL, manifestlist.MediaTypeManifestList, manifestList)
	defer resp.Body.Close()
	checkResponse(t, "putting missing manifest manifestlist", resp, http.StatusBadRequest)
	_, p, counts := checkBodyHasErrorCodes(t, "putting missing manifest manifestlist", resp, errcode.ErrorCodeManifestBlobUnknown)

	expectedCounts := map[errcode.ErrorCode]int{
		errcode.ErrorCodeManifestBlobUnknown: 1,
	}

	if !reflect.DeepEqual(counts, expectedCounts) {
		t.Fatalf("unexpected number of error codes encountered: %v\n!=\n%v\n---\n%s", counts, expectedCounts, string(p))
	}

	// -------------------
	// Push a manifest list that references an actual manifest
	manifestList.Manifests[0].Digest = args.dgst
	deserializedManifestList, err := manifestlist.FromDescriptors(manifestList.Manifests)
	if err != nil {
		t.Fatalf("could not create DeserializedManifestList: %v", err)
	}
	_, canonical, err := deserializedManifestList.Payload()
	if err != nil {
		t.Fatalf("could not get manifest list payload: %v", err)
	}
	dgst := digest.FromBytes(canonical)

	digestRef, _ := reference.WithDigest(imageName, dgst)
	manifestDigestURL, err := env.builder.BuildManifestURL(digestRef)
	checkErr(t, err, "building manifest url")

	resp = putManifest(t, "putting manifest list no error", manifestURL, manifestlist.MediaTypeManifestList, deserializedManifestList)
	defer resp.Body.Close()
	checkResponse(t, "putting manifest list no error", resp, http.StatusCreated)
	checkHeaders(t, resp, http.Header{
		"Location":              []string{manifestDigestURL},
		"Docker-Content-Digest": []string{dgst.String()},
	})

	// --------------------
	// Push by digest -- should get same result
	resp = putManifest(t, "putting manifest list by digest", manifestDigestURL, manifestlist.MediaTypeManifestList, deserializedManifestList)
	defer resp.Body.Close()
	checkResponse(t, "putting manifest list by digest", resp, http.StatusCreated)
	checkHeaders(t, resp, http.Header{
		"Location":              []string{manifestDigestURL},
		"Docker-Content-Digest": []string{dgst.String()},
	})

	// ------------------
	// Fetch by tag name
	req, err := http.NewRequest(http.MethodGet, manifestURL, nil)
	if err != nil {
		t.Fatalf("Error constructing request: %s", err)
	}
	// multiple headers in mixed list format to ensure we parse correctly server-side
	req.Header.Set("Accept", fmt.Sprintf(` %s ; q=0.8 `, manifestlist.MediaTypeManifestList))
	req.Header.Add("Accept", schema2.MediaTypeManifest)
	resp, err = http.DefaultClient.Do(req)
	if err != nil {
		t.Fatalf("unexpected error fetching manifest list: %v", err)
	}
	defer resp.Body.Close()

	checkResponse(t, "fetching uploaded manifest list", resp, http.StatusOK)
	checkHeaders(t, resp, http.Header{
		"Docker-Content-Digest": []string{dgst.String()},
		"ETag":                  []string{fmt.Sprintf(`"%s"`, dgst)},
	})

	var fetchedManifestList manifestlist.DeserializedManifestList
	dec := json.NewDecoder(resp.Body)

	if err := dec.Decode(&fetchedManifestList); err != nil {
		t.Fatalf("error decoding fetched manifest list: %v", err)
	}

	_, fetchedCanonical, err := fetchedManifestList.Payload()
	if err != nil {
		t.Fatalf("error getting manifest list payload: %v", err)
	}

	if !bytes.Equal(fetchedCanonical, canonical) {
		t.Fatal("manifest lists do not match")
	}

	// ---------------
	// Fetch by digest
	req, err = http.NewRequest(http.MethodGet, manifestDigestURL, nil)
	if err != nil {
		t.Fatalf("Error constructing request: %s", err)
	}
	req.Header.Set("Accept", manifestlist.MediaTypeManifestList)
	resp, err = http.DefaultClient.Do(req)
	checkErr(t, err, "fetching manifest list by digest")
	defer resp.Body.Close()

	checkResponse(t, "fetching uploaded manifest list", resp, http.StatusOK)
	checkHeaders(t, resp, http.Header{
		"Docker-Content-Digest": []string{dgst.String()},
		"ETag":                  []string{fmt.Sprintf(`"%s"`, dgst)},
	})

	var fetchedManifestListByDigest manifestlist.DeserializedManifestList
	dec = json.NewDecoder(resp.Body)
	if err := dec.Decode(&fetchedManifestListByDigest); err != nil {
		t.Fatalf("error decoding fetched manifest: %v", err)
	}

	_, fetchedCanonical, err = fetchedManifestListByDigest.Payload()
	if err != nil {
		t.Fatalf("error getting manifest list payload: %v", err)
	}

	if !bytes.Equal(fetchedCanonical, canonical) {
		t.Fatal("manifests do not match")
	}

	// Get by name with etag, gives 304
	etag := resp.Header.Get("Etag")
	req, err = http.NewRequest(http.MethodGet, manifestURL, nil)
	if err != nil {
		t.Fatalf("Error constructing request: %s", err)
	}
	req.Header.Set("If-None-Match", etag)
	resp, err = http.DefaultClient.Do(req)
	if err != nil {
		t.Fatalf("Error constructing request: %s", err)
	}
	defer resp.Body.Close()

	checkResponse(t, "fetching manifest by name with etag", resp, http.StatusNotModified)

	// Get by digest with etag, gives 304
	req, err = http.NewRequest(http.MethodGet, manifestDigestURL, nil)
	if err != nil {
		t.Fatalf("Error constructing request: %s", err)
	}
	req.Header.Set("If-None-Match", etag)
	resp, err = http.DefaultClient.Do(req)
	if err != nil {
		t.Fatalf("Error constructing request: %s", err)
	}
	defer resp.Body.Close()

	checkResponse(t, "fetching manifest by dgst with etag", resp, http.StatusNotModified)
}

func testManifestDelete(t *testing.T, env *testEnv, args manifestArgs) {
	imageName := args.imageName
	dgst := args.dgst
	manifest := args.manifest

	ref, _ := reference.WithDigest(imageName, dgst)
	manifestDigestURL, _ := env.builder.BuildManifestURL(ref)
	// ---------------
	// Delete by digest
	resp, err := httpDelete(manifestDigestURL)
	checkErr(t, err, "deleting manifest by digest")
	defer resp.Body.Close()

	checkResponse(t, "deleting manifest", resp, http.StatusAccepted)
	checkHeaders(t, resp, http.Header{
		"Content-Length": []string{"0"},
	})

	// ---------------
	// Attempt to fetch deleted manifest
	resp, err = http.Get(manifestDigestURL)
	checkErr(t, err, "fetching deleted manifest by digest")
	defer resp.Body.Close()

	checkResponse(t, "fetching deleted manifest", resp, http.StatusNotFound)

	// ---------------
	// Delete already deleted manifest by digest
	resp, err = httpDelete(manifestDigestURL)
	checkErr(t, err, "re-deleting manifest by digest")
	defer resp.Body.Close()

	checkResponse(t, "re-deleting manifest", resp, http.StatusNotFound)

	// --------------------
	// Re-upload manifest by digest
	resp = putManifest(t, "putting manifest", manifestDigestURL, args.mediaType, manifest)
	defer resp.Body.Close()
	checkResponse(t, "putting manifest", resp, http.StatusCreated)
	checkHeaders(t, resp, http.Header{
		"Location":              []string{manifestDigestURL},
		"Docker-Content-Digest": []string{dgst.String()},
	})

	// ---------------
	// Attempt to fetch re-uploaded deleted digest
	resp, err = http.Get(manifestDigestURL)
	checkErr(t, err, "fetching re-uploaded manifest by digest")
	defer resp.Body.Close()

	checkResponse(t, "fetching re-uploaded manifest", resp, http.StatusOK)
	checkHeaders(t, resp, http.Header{
		"Docker-Content-Digest": []string{dgst.String()},
	})

	// ---------------
	// Attempt to delete an unknown manifest
	unknownDigest := digest.Digest("sha256:aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa")
	unknownRef, _ := reference.WithDigest(imageName, unknownDigest)
	unknownManifestDigestURL, err := env.builder.BuildManifestURL(unknownRef)
	checkErr(t, err, "building unknown manifest url")

	resp, err = httpDelete(unknownManifestDigestURL)
	checkErr(t, err, "delting unknown manifest by digest")
	defer resp.Body.Close()
	checkResponse(t, "fetching deleted manifest", resp, http.StatusNotFound)

	// --------------------
	// Upload manifest by tag
	tag := "atag"
	tagRef, _ := reference.WithTag(imageName, tag)
	manifestTagURL, _ := env.builder.BuildManifestURL(tagRef)
	resp = putManifest(t, "putting manifest by tag", manifestTagURL, args.mediaType, manifest)
	defer resp.Body.Close()
	checkResponse(t, "putting manifest by tag", resp, http.StatusCreated)
	checkHeaders(t, resp, http.Header{
		"Location":              []string{manifestDigestURL},
		"Docker-Content-Digest": []string{dgst.String()},
	})

	tagsURL, err := env.builder.BuildTagsURL(imageName)
	if err != nil {
		t.Fatalf("unexpected error building tags url: %v", err)
	}

	// Ensure that the tag is listed.
	resp, err = http.Get(tagsURL)
	if err != nil {
		t.Fatalf("unexpected error getting unknown tags: %v", err)
	}
	defer resp.Body.Close()

	dec := json.NewDecoder(resp.Body)
	var tagsResponse tagsAPIResponse
	if err := dec.Decode(&tagsResponse); err != nil {
		t.Fatalf("unexpected error decoding error response: %v", err)
	}

	if tagsResponse.Name != imageName.Name() {
		t.Fatalf("tags name should match image name: %v != %v", tagsResponse.Name, imageName)
	}

	if len(tagsResponse.Tags) != 1 {
		t.Fatalf("expected some tags in response: %v", tagsResponse.Tags)
	}

	if tagsResponse.Tags[0] != tag {
		t.Fatalf("tag not as expected: %q != %q", tagsResponse.Tags[0], tag)
	}

	// ---------------
	// Delete by digest
	resp, err = httpDelete(manifestDigestURL)
	checkErr(t, err, "deleting manifest by digest")
	defer resp.Body.Close()

	checkResponse(t, "deleting manifest with tag", resp, http.StatusAccepted)
	checkHeaders(t, resp, http.Header{
		"Content-Length": []string{"0"},
	})

	// Ensure that the tag is not listed.
	resp, err = http.Get(tagsURL)
	if err != nil {
		t.Fatalf("unexpected error getting unknown tags: %v", err)
	}
	defer resp.Body.Close()

	dec = json.NewDecoder(resp.Body)
	if err := dec.Decode(&tagsResponse); err != nil {
		t.Fatalf("unexpected error decoding error response: %v", err)
	}

	if tagsResponse.Name != imageName.Name() {
		t.Fatalf("tags name should match image name: %v != %v", tagsResponse.Name, imageName)
	}

	if len(tagsResponse.Tags) != 0 {
		t.Fatalf("expected 0 tags in response: %v", tagsResponse.Tags)
	}
}

type testEnv struct {
	ctx     context.Context
	config  configuration.Configuration
	app     *App
	server  *httptest.Server
	builder *v2.URLBuilder
}

func newTestEnvMirror(t *testing.T, deleteEnabled bool) *testEnv {
	upstreamEnv := newTestEnv(t, deleteEnabled)
	config := configuration.Configuration{
		Storage: configuration.Storage{
			"inmemory": configuration.Parameters{},
			"delete":   configuration.Parameters{"enabled": deleteEnabled},
			"maintenance": configuration.Parameters{"uploadpurging": map[any]any{
				"enabled": false,
			}},
		},
		Proxy: configuration.Proxy{
			RemoteURL: upstreamEnv.server.URL,
		},
		Catalog: configuration.Catalog{
			MaxEntries: 5,
		},
	}

	return newTestEnvWithConfig(t, &config)
}

func newTestEnv(t *testing.T, deleteEnabled bool) *testEnv {
	config := configuration.Configuration{
		Storage: configuration.Storage{
			"inmemory": configuration.Parameters{},
			"delete":   configuration.Parameters{"enabled": deleteEnabled},
			"maintenance": configuration.Parameters{"uploadpurging": map[any]any{
				"enabled": false,
			}},
		},
		Catalog: configuration.Catalog{
			MaxEntries: 5,
		},
		Tags: configuration.Tags{
			MaxTags: 1000,
		},
	}

	config.HTTP.Headers = headerConfig

	return newTestEnvWithConfig(t, &config)
}

func newFilesystemTestEnv(t *testing.T, deleteEnabled bool) *testEnv {
	config := configuration.Configuration{
		Storage: configuration.Storage{
			"filesystem": configuration.Parameters{"rootdirectory": t.TempDir()},
			"delete":     configuration.Parameters{"enabled": deleteEnabled},
			"maintenance": configuration.Parameters{"uploadpurging": map[any]any{
				"enabled": false,
			}},
		},
	}
	config.HTTP.Headers = headerConfig

	return newTestEnvWithConfig(t, &config)
}

func newTestEnvWithConfig(t *testing.T, config *configuration.Configuration) *testEnv {
	ctx := context.Background()

	app := NewApp(ctx, config)
	server := httptest.NewServer(handlers.CombinedLoggingHandler(os.Stderr, app))
	builder, err := v2.NewURLBuilderFromString(server.URL+config.HTTP.Prefix, false)
	if err != nil {
		t.Fatalf("error creating url builder: %v", err)
	}

	return &testEnv{
		ctx:     ctx,
		config:  *config,
		app:     app,
		server:  server,
		builder: builder,
	}
}

func (t *testEnv) Shutdown() {
	t.server.CloseClientConnections()
	t.server.Close()
}

func putManifest(t *testing.T, msg, url, contentType string, v any) *http.Response {
	var body []byte

	switch m := v.(type) {
	case json.RawMessage:
		body = m
	case *manifestlist.DeserializedManifestList:
		_, pl, err := m.Payload()
		if err != nil {
			t.Fatalf("error getting payload: %v", err)
		}
		body = pl
	default:
		var err error
		body, err = json.MarshalIndent(v, "", "   ")
		if err != nil {
			t.Fatalf("unexpected error marshaling %v: %v", v, err)
		}
	}

	req, err := http.NewRequest(http.MethodPut, url, bytes.NewReader(body))
	if err != nil {
		t.Fatalf("error creating request for %s: %v", msg, err)
	}

	if contentType != "" {
		req.Header.Set("Content-Type", contentType)
	}

	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatalf("error doing put request while %s: %v", msg, err)
	}

	return resp
}

func startPushLayer(t *testing.T, env *testEnv, name reference.Named) (location string, uuid string) {
	return startPushLayerWithAlgorithm(t, env, name, "")
}

// layerUploadStartURL returns the URL to POST to in order to start a layer
// upload, optionally declaring the digest algorithm it will be pushed with.
func layerUploadStartURL(t *testing.T, env *testEnv, name reference.Named, alg digest.Algorithm) string {
	layerUploadURL, err := env.builder.BuildBlobUploadURL(name)
	if err != nil {
		t.Fatalf("unexpected error building layer upload url: %v", err)
	}

	u, err := url.Parse(layerUploadURL)
	if err != nil {
		t.Fatalf("error parsing layer upload URL: %v", err)
	}
	if alg != "" {
		u.RawQuery = url.Values{"digest-algorithm": []string{string(alg)}}.Encode()
	}

	base, err := url.Parse(env.server.URL)
	if err != nil {
		t.Fatalf("error parsing server URL: %v", err)
	}

	return base.ResolveReference(u).String()
}

// startPushLayerWithAlgorithm is startPushLayer, declaring the digest
// algorithm the layer will be pushed with if alg is not empty.
func startPushLayerWithAlgorithm(t *testing.T, env *testEnv, name reference.Named, alg digest.Algorithm) (location string, uuid string) {
	layerUploadURL := layerUploadStartURL(t, env, name, alg)
	resp, err := http.Post(layerUploadURL, "", nil)
	if err != nil {
		t.Fatalf("unexpected error starting layer push: %v", err)
	}

	defer resp.Body.Close()

	checkResponse(t, fmt.Sprintf("pushing starting layer push %v", name.String()), resp, http.StatusAccepted)

	u, err := url.Parse(resp.Header.Get("Location"))
	if err != nil {
		t.Fatalf("error parsing location header: %v", err)
	}

	uuid = path.Base(u.Path)
	checkHeaders(t, resp, http.Header{
		"Location":           []string{"*"},
		"Content-Length":     []string{"0"},
		"Docker-Upload-UUID": []string{uuid},
	})

	return resp.Header.Get("Location"), uuid
}

// doPushLayer pushes the layer content returning the url on success returning
// the response. If you're only expecting a successful response, use pushLayer.
func doPushLayer(t *testing.T, ub *v2.URLBuilder, name reference.Named, dgst digest.Digest, uploadURLBase string, body io.Reader) (*http.Response, error) {
	u, err := url.Parse(uploadURLBase)
	if err != nil {
		t.Fatalf("unexpected error parsing pushLayer url: %v", err)
	}

	u.RawQuery = url.Values{
		"_state": u.Query()["_state"],
		"digest": []string{dgst.String()},
	}.Encode()

	uploadURL := u.String()

	// Just do a monolithic upload
	req, err := http.NewRequest(http.MethodPut, uploadURL, body)
	if err != nil {
		t.Fatalf("unexpected error creating new request: %v", err)
	}

	return http.DefaultClient.Do(req)
}

// pushLayer pushes the layer content returning the url on success.
func pushLayer(t *testing.T, ub *v2.URLBuilder, name reference.Named, dgst digest.Digest, uploadURLBase string, body io.Reader) string {
	digester := digest.Canonical.Digester()

	resp, err := doPushLayer(t, ub, name, dgst, uploadURLBase, io.TeeReader(body, digester.Hash()))
	if err != nil {
		t.Fatalf("unexpected error doing push layer request: %v", err)
	}
	defer resp.Body.Close()

	checkResponse(t, "putting monolithic chunk", resp, http.StatusCreated)

	if err != nil {
		t.Fatal("error generating sha256 digest of body")
	}

	sha256Dgst := digester.Digest()

	ref, _ := reference.WithDigest(name, sha256Dgst)
	expectedLayerURL, err := ub.BuildBlobURL(ref)
	if err != nil {
		t.Fatalf("error building expected layer url: %v", err)
	}

	checkHeaders(t, resp, http.Header{
		"Location":              []string{expectedLayerURL},
		"Content-Length":        []string{"0"},
		"Docker-Content-Digest": []string{sha256Dgst.String()},
	})

	return resp.Header.Get("Location")
}

func getUploadStatus(location string) (string, int64, error) {
	req, err := http.NewRequest(http.MethodGet, location, nil)
	if err != nil {
		return location, -1, err
	}

	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		return location, -1, err
	}

	defer resp.Body.Close()

	_, end, err := parseContentRange(resp.Header.Get("Range"))
	if err != nil {
		return location, -1, err
	}

	return resp.Header.Get("Location"), end, nil
}

func finishUpload(t *testing.T, ub *v2.URLBuilder, name reference.Named, uploadURLBase string, dgst digest.Digest) string {
	resp, err := doPushLayer(t, ub, name, dgst, uploadURLBase, nil)
	if err != nil {
		t.Fatalf("unexpected error doing push layer request: %v", err)
	}
	defer resp.Body.Close()

	checkResponse(t, "putting monolithic chunk", resp, http.StatusCreated)

	ref, _ := reference.WithDigest(name, dgst)
	expectedLayerURL, err := ub.BuildBlobURL(ref)
	if err != nil {
		t.Fatalf("error building expected layer url: %v", err)
	}

	checkHeaders(t, resp, http.Header{
		"Location":              []string{expectedLayerURL},
		"Content-Length":        []string{"0"},
		"Docker-Content-Digest": []string{dgst.String()},
	})

	return resp.Header.Get("Location")
}

type chunkOptions struct {
	// Content-Range header to set when pushing chunks
	contentRange string
}

func doPushChunk(t *testing.T, uploadURLBase string, body io.Reader, options chunkOptions) (*http.Response, error) {
	u, err := url.Parse(uploadURLBase)
	if err != nil {
		t.Fatalf("unexpected error parsing pushLayer url: %v", err)
	}

	u.RawQuery = url.Values{
		"_state": u.Query()["_state"],
	}.Encode()

	uploadURL := u.String()

	req, err := http.NewRequest(http.MethodPatch, uploadURL, body)
	if err != nil {
		t.Fatalf("unexpected error creating new request: %v", err)
	}
	req.Header.Set("Content-Type", "application/octet-stream")
	if options.contentRange != "" {
		req.Header.Set("Content-Range", options.contentRange)
	}

	resp, err := http.DefaultClient.Do(req)

	return resp, err
}

func pushChunk(t *testing.T, ub *v2.URLBuilder, name reference.Named, uploadURLBase string, body io.Reader, length int64) (string, digest.Digest) {
	digester := digest.Canonical.Digester()

	resp, err := doPushChunk(t, uploadURLBase, io.TeeReader(body, digester.Hash()), chunkOptions{})
	if err != nil {
		t.Fatalf("unexpected error doing push layer request: %v", err)
	}
	defer resp.Body.Close()

	checkResponse(t, "putting chunk", resp, http.StatusAccepted)

	if err != nil {
		t.Fatal("error generating sha256 digest of body")
	}

	checkHeaders(t, resp, http.Header{
		"Range":          []string{fmt.Sprintf("0-%d", length-1)},
		"Content-Length": []string{"0"},
	})

	return resp.Header.Get("Location"), digester.Digest()
}

func checkResponse(t *testing.T, msg string, resp *http.Response, expectedStatus int) {
	if resp.StatusCode != expectedStatus {
		t.Logf("unexpected status %s: expected %v, got %v", msg, expectedStatus, resp.StatusCode)
		maybeDumpResponse(t, resp)
		t.FailNow()
	}

	// We expect the headers included in the configuration, unless the
	// status code is 405 (Method Not Allowed), which means the handler
	// doesn't even get called.
	if resp.StatusCode != 405 && !reflect.DeepEqual(resp.Header["X-Content-Type-Options"], []string{"nosniff"}) {
		t.Logf("missing or incorrect header X-Content-Type-Options %s", msg)
		maybeDumpResponse(t, resp)
		t.FailNow()
	}
}

// checkBodyHasErrorCodes ensures the body is an error body and has the
// expected error codes, returning the error structure, the json slice and a
// count of the errors by code.
func checkBodyHasErrorCodes(t *testing.T, msg string, resp *http.Response, errorCodes ...errcode.ErrorCode) (errcode.Errors, []byte, map[errcode.ErrorCode]int) {
	p, err := io.ReadAll(resp.Body)
	if err != nil {
		t.Fatalf("unexpected error reading body %s: %v", msg, err)
	}

	var errs errcode.Errors
	if err := json.Unmarshal(p, &errs); err != nil {
		t.Fatalf("unexpected error decoding error response: %v", err)
	}

	if len(errs) == 0 {
		t.Fatal("expected errors in response")
	}

	// TODO(stevvooe): Shoot. The error setup is not working out. The content-
	// type headers are being set after writing the status code.
	// if resp.Header.Get("Content-Type") != "application/json" {
	// 	t.Fatalf("unexpected content type: %v != 'application/json'",
	// 		resp.Header.Get("Content-Type"))
	// }

	expected := map[errcode.ErrorCode]struct{}{}
	counts := map[errcode.ErrorCode]int{}

	// Initialize map with zeros for expected
	for _, code := range errorCodes {
		expected[code] = struct{}{}
		counts[code] = 0
	}

	for _, e := range errs {
		err, ok := e.(errcode.ErrorCoder)
		if !ok {
			t.Fatalf("not an ErrorCoder: %#v", e)
		}
		if _, ok := expected[err.ErrorCode()]; !ok {
			t.Fatalf("unexpected error code %v encountered during %s: %s ", err.ErrorCode(), msg, string(p))
		}
		counts[err.ErrorCode()]++
	}

	// Ensure that counts of expected errors were all non-zero
	for code := range expected {
		if counts[code] == 0 {
			t.Fatalf("expected error code %v not encountered during %s: %s", code, msg, string(p))
		}
	}

	return errs, p, counts
}

func maybeDumpResponse(t *testing.T, resp *http.Response) {
	if d, err := httputil.DumpResponse(resp, true); err != nil {
		t.Logf("error dumping response: %v", err)
	} else {
		t.Logf("response:\n%s", string(d))
	}
}

// matchHeaders checks that the response has at least the headers. If not, the
// test will fail. If a passed in header value is "*", any non-zero value will
// suffice as a match.
func checkHeaders(t *testing.T, resp *http.Response, headers http.Header) {
	t.Helper()

	for k, vs := range headers {
		if resp.Header.Get(k) == "" {
			t.Fatalf("response missing header %q", k)
		}

		for _, v := range vs {
			if v == "*" {
				// Just ensure there is some value.
				if len(resp.Header[http.CanonicalHeaderKey(k)]) > 0 {
					continue
				}
			}

			for _, hv := range resp.Header[http.CanonicalHeaderKey(k)] {
				if hv != v {
					t.Fatalf("%+v %v header value not matched in response: %q != %q", resp.Header, k, hv, v)
				}
			}
		}
	}
}

func checkErr(t *testing.T, err error, msg string) {
	if err != nil {
		t.Fatalf("unexpected error %s: %v", msg, err)
	}
}

func createRepository(env *testEnv, t *testing.T, imageName string, tag string) digest.Digest {
	imageNameRef, err := reference.WithName(imageName)
	if err != nil {
		t.Fatalf("unable to parse reference: %v", err)
	}

	tagRef, _ := reference.WithTag(imageNameRef, tag)
	manifestURL, err := env.builder.BuildManifestURL(tagRef)
	if err != nil {
		t.Fatalf("unexpected error getting manifest url: %v", err)
	}

	manifest := &schema2.Manifest{
		Versioned: specs.Versioned{SchemaVersion: 2},
		MediaType: schema2.MediaTypeManifest,
		Config: v1.Descriptor{
			Digest:    "sha256:1a9ec845ee94c202b2d5da74a24f0ed2058318bfa9879fa541efaecba272e86b",
			Size:      3253,
			MediaType: schema2.MediaTypeImageConfig,
		},
		Layers: []v1.Descriptor{
			{
				Digest:    "sha256:463434349086340864309863409683460843608348608934092322395278926a",
				Size:      6323,
				MediaType: schema2.MediaTypeLayer,
			},
		},
	}

	// Push a config, and reference it in the manifest
	sampleConfig := []byte(`{
		"architecture": "amd64",
		"history": [
		  {
		    "created": "2015-10-31T22:22:54.690851953Z",
		    "created_by": "/bin/sh -c #(nop) ADD file:a3bc1e842b69636f9df5256c49c5374fb4eef1e281fe3f282c65fb853ee171c5 in /"
		  },
		],
		"rootfs": {
		  "diff_ids": [
		    "sha256:c6f988f4874bb0add23a778f753c65efe992244e148a1d2ec2a8b664fb66bbd1",
		  ],
		  "type": "layers"
		}
	}`)
	sampleConfigDigest := digest.FromBytes(sampleConfig)

	uploadURLBase, _ := startPushLayer(t, env, imageNameRef)
	pushLayer(t, env.builder, imageNameRef, sampleConfigDigest, uploadURLBase, bytes.NewReader(sampleConfig))
	manifest.Config.Digest = sampleConfigDigest
	manifest.Config.Size = int64(len(sampleConfig))

	// Push random layers

	for i := range manifest.Layers {
		rs, dgst, err := testutil.CreateRandomTarFile()
		if err != nil {
			t.Fatalf("error creating random layer %d: %v", i, err)
		}
		manifest.Layers[i].Digest = dgst

		uploadURLBase, _ := startPushLayer(t, env, imageNameRef)
		pushLayer(t, env.builder, imageNameRef, dgst, uploadURLBase, rs)
	}

	// -------------------
	// Push the manifest with all layers pushed.
	deserializedManifest, err := schema2.FromStruct(*manifest)
	if err != nil {
		t.Fatalf("could not create DeserializedManifest: %v", err)
	}
	_, canonical, err := deserializedManifest.Payload()
	if err != nil {
		t.Fatalf("could not get manifest payload: %v", err)
	}
	dgst := digest.FromBytes(canonical)
	digestRef, _ := reference.WithDigest(imageNameRef, dgst)
	manifestDigestURL, err := env.builder.BuildManifestURL(digestRef)
	checkErr(t, err, "building manifest url")

	resp := putManifest(t, "putting manifest no error", manifestURL, schema2.MediaTypeManifest, manifest)
	defer resp.Body.Close()
	checkResponse(t, "putting manifest no error", resp, http.StatusCreated)
	checkHeaders(t, resp, http.Header{
		"Location":              []string{manifestDigestURL},
		"Docker-Content-Digest": []string{dgst.String()},
	})

	return dgst
}

// Test mutation operations on a registry configured as a cache.  Ensure that they return
// appropriate errors.
func TestRegistryAsCacheMutationAPIs(t *testing.T) {
	deleteEnabled := true
	env := newTestEnvMirror(t, deleteEnabled)
	defer env.Shutdown()

	imageName, _ := reference.WithName("foo/bar")
	tag := "latest"
	tagRef, _ := reference.WithTag(imageName, tag)
	manifestURL, err := env.builder.BuildManifestURL(tagRef)
	if err != nil {
		t.Fatalf("unexpected error building base url: %v", err)
	}

	// Manifest upload
	manifest := &schema2.Manifest{
		Versioned: specs.Versioned{SchemaVersion: 2},
		MediaType: schema2.MediaTypeManifest,
		Config: v1.Descriptor{
			Digest:    "sha256:1a9ec845ee94c202b2d5da74a24f0ed2058318bfa9879fa541efaecba272e86b",
			Size:      3253,
			MediaType: schema2.MediaTypeImageConfig,
		},
		Layers: []v1.Descriptor{
			{
				Digest:    "sha256:463434349086340864309863409683460843608348608934092322395278926a",
				Size:      6323,
				MediaType: schema2.MediaTypeLayer,
			},
			{
				Digest:    "sha256:630923423623623423352523525237238023652897356239852383652aaaaaaa",
				Size:      6863,
				MediaType: schema2.MediaTypeLayer,
			},
		},
	}

	resp := putManifest(t, "putting missing config manifest", manifestURL, schema2.MediaTypeManifest, manifest)
	defer resp.Body.Close()
	checkResponse(t, "putting missing config manifest", resp, errcode.ErrorCodeUnsupported.Descriptor().HTTPStatusCode)

	// Manifest Delete
	resp, err = httpDelete(manifestURL)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	defer resp.Body.Close()
	checkResponse(t, "deleting config manifest from cache", resp, errcode.ErrorCodeUnsupported.Descriptor().HTTPStatusCode)

	// Blob upload initialization
	layerUploadURL, err := env.builder.BuildBlobUploadURL(imageName)
	if err != nil {
		t.Fatalf("unexpected error building layer upload url: %v", err)
	}

	resp, err = http.Post(layerUploadURL, "", nil)
	if err != nil {
		t.Fatalf("unexpected error starting layer push: %v", err)
	}
	defer resp.Body.Close()

	checkResponse(t, fmt.Sprintf("starting layer push to cache %v", imageName), resp, errcode.ErrorCodeUnsupported.Descriptor().HTTPStatusCode)

	// Blob Delete
	ref, _ := reference.WithDigest(imageName, digestSha256EmptyTar)
	blobURL, _ := env.builder.BuildBlobURL(ref)
	resp, err = httpDelete(blobURL)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	defer resp.Body.Close()
	checkResponse(t, "deleting blob from cache", resp, errcode.ErrorCodeUnsupported.Descriptor().HTTPStatusCode)
}

func TestProxyBlobRedirects(t *testing.T) {
	const blob = "registry blob"
	const canary = "unexpected destination content"
	const token = "test-redirect-token"
	other := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		t.Errorf("off-origin server received %s %s", r.Method, r.URL.Path)
		io.WriteString(w, canary)
	}))
	defer other.Close()

	blobPath := "/v2/test/blobs/" + digest.FromString(blob).String()
	for _, tc := range []struct{ name, blockedMethod, byteRange string }{
		{"same origin", "", ""},
		{"off-origin stat", http.MethodHead, ""},
		{"off-origin stream", http.MethodGet, ""},
		{"off-origin range", http.MethodGet, "bytes=0-1"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			mux := http.NewServeMux()
			mux.HandleFunc("/v2/{$}", func(http.ResponseWriter, *http.Request) {})
			mux.HandleFunc(blobPath, func(w http.ResponseWriter, r *http.Request) {
				target := "/data"
				if r.Method == tc.blockedMethod {
					target = other.URL
				}
				http.Redirect(w, r, target+"?token="+token, http.StatusTemporaryRedirect)
			})
			mux.HandleFunc("/data", func(w http.ResponseWriter, r *http.Request) {
				if r.URL.Query().Get("token") != token {
					t.Error("redirect lost its query parameter")
				}
				http.ServeContent(w, r, "layer", time.Time{}, strings.NewReader(blob))
			})
			origin := httptest.NewServer(mux)
			defer origin.Close()

			config := &configuration.Configuration{
				Storage: configuration.Storage{
					"inmemory":    {},
					"maintenance": {"uploadpurging": map[any]any{"enabled": false}},
				},
				Proxy: configuration.Proxy{RemoteURL: origin.URL, TTL: new(time.Duration)},
			}
			config.Proxy.RangePassthrough = tc.byteRange != ""
			config.HTTP.Headers = headerConfig
			env := newTestEnvWithConfig(t, config)
			defer env.app.Shutdown()
			defer env.Shutdown()

			req, err := http.NewRequest(http.MethodGet, env.server.URL+blobPath, nil)
			if err != nil {
				t.Fatal(err)
			}
			if tc.byteRange != "" {
				req.Header.Set("Range", tc.byteRange)
			}
			resp, err := env.server.Client().Do(req)
			if err != nil {
				t.Fatal(err)
			}
			defer resp.Body.Close()
			if tc.blockedMethod != "" {
				checkResponse(t, tc.name, resp, http.StatusInternalServerError)
				_, body, _ := checkBodyHasErrorCodes(t, tc.name, resp, errcode.ErrorCodeUnknown)
				if bytes.Contains(body, []byte(canary)) {
					t.Errorf("error response contains off-origin blob data: %s", body)
				}
				if bytes.Contains(body, []byte(token)) {
					t.Error("error response contains redirect token")
				}
				return
			}
			checkResponse(t, tc.name, resp, http.StatusOK)
			body, err := io.ReadAll(resp.Body)
			if err != nil || string(body) != blob {
				t.Fatalf("reading blob returned %q, %v", body, err)
			}
		})
	}
}

func TestProxyBlobReadError(t *testing.T) {
	for _, tc := range []struct {
		name string
		size int
		body string
	}{
		{name: "first read fails", size: 4096},
		{name: "wrong content with correct length", size: 4096, body: strings.Repeat("y", 4096)},
		{name: "empty body fails digest verification", size: 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dgst := digest.FromString(strings.Repeat("x", 4096))
			blobPath := "/v2/foo/bar/blobs/" + dgst.String()
			origin := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.URL.Path == "/v2/" {
					return
				}
				if r.URL.Path != blobPath {
					http.NotFound(w, r)
					return
				}
				w.Header().Set("Content-Length", strconv.Itoa(tc.size))
				w.Header().Set("Content-Type", "application/octet-stream")
				w.Header().Set("Docker-Content-Digest", dgst.String())
				if r.Method == http.MethodGet {
					_, _ = io.WriteString(w, tc.body)
				}
			}))
			defer origin.Close()

			config := &configuration.Configuration{
				Storage: configuration.Storage{
					"inmemory":    {},
					"maintenance": {"uploadpurging": map[any]any{"enabled": false}},
				},
				Proxy: configuration.Proxy{RemoteURL: origin.URL, TTL: new(time.Duration)},
			}
			config.HTTP.Headers = headerConfig
			env := newTestEnvWithConfig(t, config)
			defer env.app.Shutdown()
			defer env.Shutdown()

			resp, err := env.server.Client().Get(env.server.URL + blobPath)
			if err != nil {
				t.Fatal(err)
			}
			defer resp.Body.Close()
			checkResponse(t, tc.name, resp, http.StatusInternalServerError)
			_, body, _ := checkBodyHasErrorCodes(t, tc.name, resp, errcode.ErrorCodeUnknown)
			if resp.ContentLength != int64(len(body)) {
				t.Errorf("Content-Length = %d for %d bytes of JSON", resp.ContentLength, len(body))
			}
			if got := resp.Header.Get("Content-Type"); got != "application/json" {
				t.Errorf("Content-Type = %q, want application/json", got)
			}
			for _, header := range []string{"ETag", "Docker-Content-Digest"} {
				if got := resp.Header.Get(header); got != "" {
					t.Errorf("unexpected %s on error response: %q", header, got)
				}
			}
		})
	}
}

func TestProxyManifestGetByTag(t *testing.T) {
	truthConfig := configuration.Configuration{
		Storage: configuration.Storage{
			"inmemory": configuration.Parameters{},
			"maintenance": configuration.Parameters{"uploadpurging": map[any]any{
				"enabled": false,
			}},
		},
	}
	truthConfig.HTTP.Headers = headerConfig

	imageName, _ := reference.WithName("foo/bar")
	tag := "latest"

	truthEnv := newTestEnvWithConfig(t, &truthConfig)
	defer truthEnv.Shutdown()
	// create a repository in the truth registry
	dgst := createRepository(truthEnv, t, imageName.Name(), tag)

	proxyConfig := configuration.Configuration{
		Storage: configuration.Storage{
			"inmemory": configuration.Parameters{},
		},
		Proxy: configuration.Proxy{
			RemoteURL: truthEnv.server.URL,
		},
	}
	proxyConfig.HTTP.Headers = headerConfig

	proxyEnv := newTestEnvWithConfig(t, &proxyConfig)
	defer proxyEnv.Shutdown()

	digestRef, _ := reference.WithDigest(imageName, dgst)
	manifestDigestURL, err := proxyEnv.builder.BuildManifestURL(digestRef)
	checkErr(t, err, "building manifest url")

	resp, err := http.Get(manifestDigestURL)
	checkErr(t, err, "fetching manifest from proxy by digest")
	defer resp.Body.Close()

	tagRef, _ := reference.WithTag(imageName, tag)
	manifestTagURL, err := proxyEnv.builder.BuildManifestURL(tagRef)
	checkErr(t, err, "building manifest url")

	resp, err = http.Get(manifestTagURL)
	checkErr(t, err, "fetching manifest from proxy by tag (error check 1)")
	defer resp.Body.Close()
	checkResponse(t, "fetching manifest from proxy by tag (response check 1)", resp, http.StatusOK)
	checkHeaders(t, resp, http.Header{
		"Docker-Content-Digest": []string{dgst.String()},
	})

	// Create another manifest in the remote with the same image/tag pair
	newDigest := createRepository(truthEnv, t, imageName.Name(), tag)
	if dgst == newDigest {
		t.Fatal("non-random test data")
	}

	// fetch it with the same proxy URL as before.  Ensure the updated content is at the same tag
	resp, err = http.Get(manifestTagURL)
	checkErr(t, err, "fetching manifest from proxy by tag (error check 2)")
	defer resp.Body.Close()
	checkResponse(t, "fetching manifest from proxy by tag (response check 2)", resp, http.StatusOK)
	checkHeaders(t, resp, http.Header{
		"Docker-Content-Digest": []string{newDigest.String()},
	})
}

func TestLegacyOCIManifestsRemainReadable(t *testing.T) {
	for _, test := range []struct {
		name         string
		artifactType string
		field        string
		value        json.RawMessage
	}{
		{name: "missing artifact type"},
		{name: "malformed subject", artifactType: "application/vnd.example.artifact", field: "subject", value: json.RawMessage(`"legacy extension"`)},
		{name: "malformed artifact type", field: "artifactType", value: json.RawMessage(`{"legacy":true}`)},
	} {
		t.Run(test.name, func(t *testing.T) {
			env := newTestEnv(t, false)
			t.Cleanup(env.Shutdown)

			name, err := reference.WithName("test/legacy-artifact")
			checkErr(t, err, "creating repository name")
			pushScratch(t, env, name)
			manifest, err := ocischema.FromStruct(ocischema.Manifest{
				Versioned:    specs.Versioned{SchemaVersion: 2},
				MediaType:    v1.MediaTypeImageManifest,
				ArtifactType: test.artifactType,
				Config:       emptyJSONDescriptor,
				Layers:       []distribution.Descriptor{emptyJSONDescriptor},
			})
			checkErr(t, err, "building legacy manifest")
			contentType, payload, err := manifest.Payload()
			checkErr(t, err, "reading manifest payload")
			if test.field != "" {
				var raw map[string]json.RawMessage
				checkErr(t, json.Unmarshal(payload, &raw), "decoding legacy manifest fixture")
				raw[test.field] = test.value
				payload, err = json.Marshal(raw)
				checkErr(t, err, "encoding legacy manifest fixture")
			}
			ref, err := reference.WithDigest(name, digest.FromBytes(payload))
			checkErr(t, err, "creating manifest reference")
			manifestURL, err := env.builder.BuildManifestURL(ref)
			checkErr(t, err, "building manifest URL")

			rejected := putManifest(t, "uploading the legacy manifest", manifestURL, contentType, json.RawMessage(payload))
			defer rejected.Body.Close()
			checkResponse(t, "uploading the legacy manifest", rejected, http.StatusBadRequest)
			checkBodyHasErrorCodes(t, "uploading the legacy manifest", rejected, errcode.ErrorCodeManifestInvalid)

			// Seed storage as if the manifest was uploaded before validation.
			repo, err := env.app.registry.Repository(env.ctx, name)
			checkErr(t, err, "opening the repository")
			manifests, err := repo.Manifests(env.ctx, storage.SkipReferrerIndexing())
			checkErr(t, err, "opening the manifest store")
			stored, _, err := distribution.UnmarshalManifest(contentType, payload)
			checkErr(t, err, "decoding legacy bytes for storage")
			_, err = manifests.Put(env.ctx, stored)
			checkErr(t, err, "seeding the legacy manifest")

			req, err := http.NewRequestWithContext(env.ctx, http.MethodGet, manifestURL, nil)
			checkErr(t, err, "building the manifest GET request")
			req.Header.Set("Accept", contentType)
			resp, err := env.server.Client().Do(req)
			checkErr(t, err, "fetching the legacy manifest")
			defer resp.Body.Close()
			checkResponse(t, "fetching the legacy manifest", resp, http.StatusOK)
			checkHeaders(t, resp, http.Header{
				"Content-Type":          {contentType},
				"Docker-Content-Digest": {ref.Digest().String()},
			})
			body, err := io.ReadAll(resp.Body)
			checkErr(t, err, "reading the manifest response")
			if !bytes.Equal(body, payload) {
				t.Errorf("GET body = %q, want stored manifest %q", body, payload)
			}
		})
	}
}

func TestArtifactManifest(t *testing.T) {
	for name, test := range map[string]struct {
		manifest      func(*testing.T, *testEnv, reference.Named) distribution.Manifest
		deleteSubject bool
	}{
		// The link is made when the subject already exists and is kept if the
		// subject is deleted
		"subject_exists": {
			manifest: func(t *testing.T, testEnv *testEnv, repo reference.Named) distribution.Manifest {
				subject := pushReferrersTestSubject(t, testEnv, repo)

				manifest, err := ocischema.FromStruct(ocischema.Manifest{
					Versioned:    specs.Versioned{SchemaVersion: 2},
					ArtifactType: "application/vnd.example.sbom.v1",
					Config:       emptyJSONDescriptor,
					Subject:      &subject,
				})
				if err != nil {
					t.Fatalf("Failed to create manifest: %s", err)
				}
				return manifest
			},
			deleteSubject: true,
		},
		// When an OCI Image Manifest with a subject field is PUT before its
		// subject, the subject's referrers link will be made in advance.
		"image_manifest_with_subject": {
			manifest: func(t *testing.T, testEnv *testEnv, repo reference.Named) distribution.Manifest {
				config, configDigest, err := testutil.CreateRandomTarFile()
				if err != nil {
					t.Fatalf("Failed to create test blob: %s", err)
				}
				url, _ := startPushLayer(t, testEnv, repo)
				pushLayer(t, testEnv.builder, repo, configDigest, url, config)
				manifest, err := ocischema.FromStruct(ocischema.Manifest{
					Versioned: specs.Versioned{SchemaVersion: 2},
					Config: distribution.Descriptor{
						MediaType: v1.MediaTypeImageConfig,
						Digest:    configDigest,
					},
					Subject: &distribution.Descriptor{
						MediaType: v1.MediaTypeImageManifest,
						Digest:    "sha256:ebe054f08821294feee7bc442014fdd38b4836d83781d8ba99d38eb50d0c9d85",
						Size:      99,
					},
				})
				if err != nil {
					t.Fatalf("Failed to create manifest: %s", err)
				}
				return manifest
			},
		},
		"image_index_with_subject": {
			manifest: func(t *testing.T, testEnv *testEnv, repo reference.Named) distribution.Manifest {
				index := &ocischema.DeserializedImageIndex{}
				payload, err := json.Marshal(ocischema.ImageIndex{
					Versioned:    specs.Versioned{SchemaVersion: 2},
					MediaType:    v1.MediaTypeImageIndex,
					ArtifactType: "application/vnd.example.sbom.v1",
					Subject: &v1.Descriptor{
						MediaType: v1.MediaTypeImageManifest,
						Digest:    "sha256:ebe054f08821294feee7bc442014fdd38b4836d83781d8ba99d38eb50d0c9d85",
						Size:      99,
					},
				})
				if err != nil {
					t.Fatalf("Failed to create image index payload: %s", err)
				}
				if err := index.UnmarshalJSON(payload); err != nil {
					t.Fatalf("Failed to create image index: %s", err)
				}
				return index
			},
		},
	} {
		t.Run(name, func(t *testing.T) {
			testEnv := newTestEnv(t, true)
			defer testEnv.Shutdown()

			repo, err := reference.WithName("myrepo/myimage")
			if err != nil {
				t.Fatalf("failed to make repo: %s", err)
			}

			manifest := test.manifest(t, testEnv, repo)

			contentType, payload, err := manifest.Payload()
			if err != nil {
				t.Fatalf("Failed to get raw manifest: %s", err)
			}
			ref, err := reference.WithDigest(repo, digest.FromBytes(payload))
			if err != nil {
				t.Fatalf("failed to make reference: %s", err)
			}

			manifestURL, err := testEnv.builder.BuildManifestURL(ref)
			if err != nil {
				t.Fatalf("Failed to build manifest URL: %s", err)
			}

			req, err := http.NewRequest(http.MethodPut, manifestURL, bytes.NewReader(payload))
			if err != nil {
				t.Fatalf("Failed to create artifact PUT request: %s", err)
			}
			req.Header.Set("Content-Type", contentType)

			res, err := http.DefaultClient.Do(req)
			if err != nil {
				t.Fatalf("Failed to PUT manifest: %s", err)
			}
			defer res.Body.Close()
			if res.StatusCode != http.StatusCreated {
				t.Fatalf("Incorrect status code for manifest PUT: %d, expected: %d", res.StatusCode, http.StatusCreated)
			}
			if res.Header.Get("Docker-Content-Digest") != ref.Digest().String() {
				t.Errorf("Incorrect Docker-Content-Digest header: %q, expected %q", res.Header.Get("Docker-Content-Digest"), ref.Digest().String())
			}

			referrer := manifest.(distribution.Referrer)
			endpoint := testEnv.server.URL + "/v2/" + repo.Name() + "/referrers/" + referrer.Subject().Digest.String()
			assertReferrer := func() {
				t.Helper()
				index := getReferrersTestIndex(t, endpoint)
				if len(index.Manifests) != 1 || index.Manifests[0].Digest != ref.Digest() {
					t.Fatalf("referrers = %+v, want %s", index.Manifests, ref.Digest())
				}
			}
			assertReferrer()

			location := res.Header.Get("Location")
			expectedStatus := http.StatusNotFound
			if contentType == v1.MediaTypeImageIndex {
				expectedStatus = http.StatusOK
			}
			for _, method := range []string{http.MethodGet, http.MethodHead} {
				req, err := http.NewRequest(method, location, nil)
				checkErr(t, err, "building a manifest request without Accept")
				resp, err := http.DefaultClient.Do(req)
				checkErr(t, err, "requesting a manifest without Accept")
				defer resp.Body.Close()
				checkResponse(t, method+" without Accept", resp, expectedStatus)
				if method == http.MethodGet && expectedStatus == http.StatusNotFound {
					checkBodyHasErrorCodes(t, "getting a manifest without Accept", resp, errcode.ErrorCodeManifestUnknown)
				}
			}

			req, err = http.NewRequest(http.MethodGet, location, nil)
			checkErr(t, err, "building a manifest request with Accept")
			req.Header.Set("Accept", contentType)
			res, err = http.DefaultClient.Do(req)
			if err != nil {
				t.Fatalf("Failed to GET manifest: %s", err)
			}
			defer res.Body.Close()
			if res.StatusCode != http.StatusOK {
				t.Fatalf("Incorrect status code for manifest GET: %d, expected: %d", res.StatusCode, http.StatusOK)
			}
			if res.Header.Get("Content-Type") != contentType {
				t.Errorf("Incorrect mediaType for manifest GET: %q, expected: %q", res.Header.Get("Content-Type"), contentType)
			}
			gotManifest, err := io.ReadAll(res.Body)
			if err != nil {
				t.Fatalf("Failed to read manifest GET body: %s", err)
			}
			if !reflect.DeepEqual(gotManifest, payload) {
				t.Errorf("Pulled manifest does not match pushed manifest, got:\n%s\nexpected:\n%s", string(gotManifest), string(payload))
			}

			if test.deleteSubject {
				// When a subject is deleted, it's referrers link remains
				subjectRef, err := reference.WithDigest(repo, referrer.Subject().Digest)
				if err != nil {
					t.Fatalf("Failed to build subject reference: %s", err)
				}
				subjectURL, err := testEnv.builder.BuildManifestURL(subjectRef)
				if err != nil {
					t.Errorf("Failed to build subject URL: %s", err)
				}

				req, err := http.NewRequest(http.MethodDelete, subjectURL, nil)
				if err != nil {
					t.Fatalf("Failed to create subject DELETE request: %s", err)
				}
				res, err := http.DefaultClient.Do(req)
				if err != nil {
					t.Fatalf("Failed to DELETE subject: %s", err)
				}
				defer res.Body.Close()
				if res.StatusCode != http.StatusAccepted {
					t.Fatalf("Incorrect status code for subject DELETE: %s", err)
				}

				assertReferrer()
			}

			// When an artifact manifest is DELETEd then it will not be found if you GET
			// it. Its subject's referrer link will be left dangling.
			req, err = http.NewRequest(http.MethodDelete, location, nil)
			if err != nil {
				t.Fatalf("Failed to create artifact DELETE request: %s", err)
			}

			res, err = http.DefaultClient.Do(req)
			if err != nil {
				t.Fatalf("Failed to DELETE manifest: %s", err)
			}
			defer res.Body.Close()
			if res.StatusCode != http.StatusAccepted {
				t.Fatalf("Incorrect status code for manifest DELETE: %d, expected: %d", res.StatusCode, http.StatusAccepted)
			}

			req, err = http.NewRequest(http.MethodGet, location, nil)
			if err != nil {
				t.Fatalf("Failed to create artifact GET request: %s", err)
			}
			req.Header.Set("Accept", v1.MediaTypeImageManifest)
			res, err = http.DefaultClient.Do(req)
			if err != nil {
				t.Fatalf("Failed to GET manifest: %s", err)
			}
			defer res.Body.Close()
			if res.StatusCode != http.StatusNotFound {
				t.Fatalf("Incorrect status code for manifest GET: %d, expected: %d", res.StatusCode, http.StatusNotFound)
			}
		})
	}
}

func TestManifestPutOCISubjectHeader(t *testing.T) {
	subject := v1.Descriptor{
		MediaType: v1.MediaTypeImageManifest,
		Digest:    v1.DescriptorEmptyJSON.Digest,
		Size:      v1.DescriptorEmptyJSON.Size,
	}
	const artifactType = "application/vnd.example.artifact"

	for name, test := range map[string]struct {
		mediaType    string
		artifactType string
		byDigest     bool
		subject      *v1.Descriptor
	}{
		"image_manifest_by_tag_with_subject":       {mediaType: v1.MediaTypeImageManifest, artifactType: artifactType, subject: &subject},
		"image_manifest_by_digest_without_subject": {mediaType: v1.MediaTypeImageManifest, artifactType: artifactType, byDigest: true},
		"image_index_by_tag_without_subject":       {mediaType: v1.MediaTypeImageIndex},
		"image_index_by_digest_with_subject":       {mediaType: v1.MediaTypeImageIndex, byDigest: true, subject: &subject},
	} {
		t.Run(name, func(t *testing.T) {
			env := newTestEnv(t, true)
			defer env.Shutdown()

			repo, err := reference.WithName("test/oci-subject")
			checkErr(t, err, "creating repository name")
			pushScratch(t, env, repo)

			payload := referrerTestPayload(t, test.mediaType, test.artifactType, test.subject)
			ref := "latest"
			if test.byDigest {
				ref = digest.FromBytes(payload).String()
			}
			manifestURL := env.server.URL + "/v2/" + repo.Name() + "/manifests/" + ref
			res := putManifest(t, "pushing manifest for OCI-Subject check", manifestURL, test.mediaType, payload)
			defer res.Body.Close()
			checkResponse(t, "pushing manifest for OCI-Subject check", res, http.StatusCreated)

			wantSubject := ""
			if test.subject != nil {
				wantSubject = test.subject.Digest.String()
			}
			if gotSubject := res.Header.Get("OCI-Subject"); gotSubject != wantSubject {
				t.Errorf("OCI-Subject = %q, want %q", gotSubject, wantSubject)
			}
		})
	}
}

func TestDockerManifestWithSubject(t *testing.T) {
	// Docker schema2 manifests do not register a subject.
	testEnv := newTestEnv(t, true)
	defer testEnv.Shutdown()

	repo, err := reference.WithName("test/repo")
	if err != nil {
		t.Fatalf("Failed to build repo: %s", err)
	}

	config, configDigest, err := testutil.CreateRandomTarFile()
	if err != nil {
		t.Fatalf("Failed to make config blob: %s", err)
	}
	url, _ := startPushLayer(t, testEnv, repo)
	pushLayer(t, testEnv.builder, repo, configDigest, url, config)
	layer, layerDigest, err := testutil.CreateRandomTarFile()
	if err != nil {
		t.Fatalf("Failed to make layer blob: %s", err)
	}
	url, _ = startPushLayer(t, testEnv, repo)
	pushLayer(t, testEnv.builder, repo, layerDigest, url, layer)

	manifest, err := schema2.FromStruct(schema2.Manifest{
		Versioned: specs.Versioned{
			SchemaVersion: 2,
		},
		MediaType: schema2.MediaTypeManifest,
		Config: distribution.Descriptor{
			MediaType: schema2.MediaTypeImageConfig,
			Digest:    configDigest,
			Size:      testutil.MustSeekerLen(config),
		},
		Layers: []distribution.Descriptor{
			{
				MediaType: schema2.MediaTypeLayer,
				Digest:    layerDigest,
				Size:      testutil.MustSeekerLen(layer),
			},
		},
	})
	if err != nil {
		t.Fatalf("Failed to make base manifest: %s", err)
	}
	var manifestFields map[string]interface{}
	_, payload, err := manifest.Payload()
	if err != nil {
		t.Fatalf("Failed to get base manifest payload: %s", err)
	}
	if err = json.Unmarshal(payload, &manifestFields); err != nil {
		t.Fatalf("Failed to unmarshal base manifest: %s", err)
	}
	subject := distribution.Descriptor{
		MediaType: schema2.MediaTypeManifest,
		Digest:    "sha256:118011bef6c697f7107cc0d788664a0f8c7d0316ce8d17673634155f5ecdba39",
		Size:      56,
	}
	manifestFields["subject"] = subject
	rawManifest, err := json.Marshal(manifestFields)
	checkErr(t, err, "encoding Docker manifest with subject")
	if err = manifest.UnmarshalJSON(rawManifest); err != nil {
		t.Fatalf("Failed to re-build manifest: %s", err)
	}

	ref, err := reference.WithTag(repo, "latest")
	if err != nil {
		t.Fatalf("Failed to build reference: %s", err)
	}
	if url, err = testEnv.builder.BuildManifestURL(ref); err != nil {
		t.Fatalf("Failed to build manifest url: %s", err)
	}
	res := putManifest(t, "putting manifest", url, schema2.MediaTypeManifest, manifest)
	if res.StatusCode != http.StatusCreated {
		t.Fatalf("Incorrect status code from manifest PUT: %d, expected: %d", res.StatusCode, http.StatusCreated)
	}
	defer res.Body.Close()

	if got := res.Header.Get("OCI-Subject"); got != "" {
		t.Errorf("Docker manifest returned OCI-Subject %q", got)
	}
	endpoint := testEnv.server.URL + "/v2/" + repo.Name() + "/referrers/" + subject.Digest.String()
	if got := getReferrersTestIndex(t, endpoint).Manifests; len(got) != 0 {
		t.Errorf("Docker manifest registered a subject: %+v", got)
	}
}

func TestArtifactManifestValidation(t *testing.T) {
	pushValidLayer := func(t *testing.T, env *testEnv, repo reference.Named) []distribution.Descriptor {
		t.Helper()
		content := make([]byte, 1024) // Two zero blocks form an empty tar archive.
		dgst := digest.FromBytes(content)
		location, _ := startPushLayer(t, env, repo)
		pushLayer(t, env.builder, repo, dgst, location, bytes.NewReader(content))
		return []distribution.Descriptor{{
			MediaType: v1.MediaTypeImageLayer,
			Digest:    dgst,
			Size:      int64(len(content)),
		}}
	}

	for name, test := range map[string]struct {
		config   func(*testing.T, *testEnv, reference.Named) distribution.Descriptor
		layers   func(*testing.T, *testEnv, reference.Named) []distribution.Descriptor
		wantCode int
	}{
		"layers_must_exist": {
			config: func(t *testing.T, testEnv *testEnv, repo reference.Named) distribution.Descriptor {
				pushScratch(t, testEnv, repo)
				return emptyJSONDescriptor
			},
			layers: func(t *testing.T, te *testEnv, n reference.Named) []distribution.Descriptor {
				// a layer which has not been uploaded
				return []distribution.Descriptor{
					{
						MediaType: v1.MediaTypeImageLayer,
						Digest:    "sha256:7688b6ef52555962d008fff894223582c484517cea7da49ee67800adc7fc8866",
						Size:      56,
					},
				}
			},
			wantCode: 400,
		},
		"config_must_be_set": {
			config: func(t *testing.T, testEnv *testEnv, repo reference.Named) distribution.Descriptor {
				return distribution.Descriptor{} // zero value
			},
			layers:   pushValidLayer,
			wantCode: 400,
		},
		"config_must_exist": {
			config: func(t *testing.T, testEnv *testEnv, repo reference.Named) distribution.Descriptor {
				return emptyJSONDescriptor // not uploaded
			},
			layers:   pushValidLayer,
			wantCode: 400,
		},
		"valid_blobs": {
			config: func(t *testing.T, testEnv *testEnv, repo reference.Named) distribution.Descriptor {
				pushScratch(t, testEnv, repo)
				return emptyJSONDescriptor
			},
			layers:   pushValidLayer,
			wantCode: 201,
		},
	} {
		t.Run(name, func(t *testing.T) {
			testEnv := newTestEnv(t, true)
			defer testEnv.Shutdown()

			repo, err := reference.WithName("myrepo/myimage")
			if err != nil {
				t.Fatalf("failed to make repo: %s", err)
			}

			manifest, err := ocischema.FromStruct(ocischema.Manifest{
				Versioned:    specs.Versioned{SchemaVersion: 2},
				Config:       test.config(t, testEnv, repo),
				ArtifactType: "application/vnd.example.sbom.v1",
				Layers:       test.layers(t, testEnv, repo),
			})
			if err != nil {
				t.Fatalf("Failed to make manifest: %s", err)
			}

			contentType, payload, err := manifest.Payload()
			if err != nil {
				t.Fatalf("Failed to get raw manifest: %s", err)
			}
			ref, err := reference.WithDigest(repo, digest.FromBytes(payload))
			if err != nil {
				t.Fatalf("failed to make reference: %s", err)
			}

			manifestURL, err := testEnv.builder.BuildManifestURL(ref)
			if err != nil {
				t.Fatalf("Failed to build manifest URL: %s", err)
			}

			req, err := http.NewRequest(http.MethodPut, manifestURL, bytes.NewReader(payload))
			if err != nil {
				t.Fatalf("Failed to create artifact PUT request: %s", err)
			}
			req.Header.Set("Content-Type", contentType)

			res, err := http.DefaultClient.Do(req)
			if err != nil {
				t.Fatalf("Failed to PUT manifest: %s", err)
			}
			defer res.Body.Close()
			if res.StatusCode != test.wantCode {
				t.Fatalf("Incorrect status code for manifest PUT: %d, expected: %d", res.StatusCode, test.wantCode)
			}
		})
	}
}

func pushScratch(t *testing.T, testEnv *testEnv, repo reference.Named) {
	url, _ := startPushLayer(t, testEnv, repo)
	pushLayer(t, testEnv.builder, repo, v1.DescriptorEmptyJSON.Digest, url, bytes.NewBuffer(v1.DescriptorEmptyJSON.Data))
}
