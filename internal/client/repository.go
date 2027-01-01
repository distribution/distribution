package client

import (
	"bytes"
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"path"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/distribution/distribution/v3"
	"github.com/distribution/distribution/v3/internal/client/transport"
	v2 "github.com/distribution/distribution/v3/registry/api/v2"
	"github.com/distribution/distribution/v3/registry/storage/cache"
	"github.com/distribution/distribution/v3/registry/storage/cache/memory"
	"github.com/distribution/reference"
	"github.com/opencontainers/go-digest"
	v1 "github.com/opencontainers/image-spec/specs-go/v1"
)

// Registry provides an interface for calling Repositories, which returns a catalog of repositories.
type Registry interface {
	Repositories(ctx context.Context, repos []string, last string) (n int, err error)
}

// checkHTTPRedirect is a callback that can manipulate redirected HTTP
// requests. It is used to preserve Accept and Range headers.
func checkHTTPRedirect(req *http.Request, via []*http.Request) error {
	if len(via) >= 10 {
		return errors.New("stopped after 10 redirects")
	}

	if len(via) > 0 {
		for headerName, headerVals := range via[0].Header {
			if headerName != "Accept" && headerName != "Range" {
				continue
			}
			for _, val := range headerVals {
				// Don't add to redirected request if redirected
				// request already has a header with the same
				// name and value.
				if !slices.Contains(req.Header[headerName], val) {
					req.Header.Add(headerName, val)
				}
			}
		}
	}

	return nil
}

// NewRegistry creates a registry namespace which can be used to get a listing of repositories
func NewRegistry(baseURL string, transport http.RoundTripper) (Registry, error) {
	ub, err := v2.NewURLBuilderFromString(baseURL, false)
	if err != nil {
		return nil, err
	}

	client := &http.Client{
		Transport:     transport,
		Timeout:       1 * time.Minute,
		CheckRedirect: checkHTTPRedirect,
	}

	return &registry{
		client: client,
		ub:     ub,
	}, nil
}

type registry struct {
	client *http.Client
	ub     *v2.URLBuilder
}

// Repositories returns a lexigraphically sorted catalog given a base URL.  The 'entries' slice will be filled up to the size
// of the slice, starting at the value provided in 'last'.  The number of entries will be returned along with io.EOF if there
// are no more entries
func (r *registry) Repositories(ctx context.Context, entries []string, last string) (int, error) {

	values := buildCatalogValues(len(entries), last)
	u, err := r.ub.BuildCatalogURL(values)
	if err != nil {
		return 0, err
	}

	req, err := http.NewRequestWithContext(ctx, http.MethodGet, u, nil)
	if err != nil {
		return 0, err
	}
	resp, err := r.client.Do(req)
	if err != nil {
		return 0, err
	}
	defer resp.Body.Close()

	if err := HandleHTTPResponseError(resp); err != nil {
		return 0, err
	}

	var ctlg struct {
		Repositories []string `json:"repositories"`
	}
	decoder := json.NewDecoder(resp.Body)

	if err := decoder.Decode(&ctlg); err != nil {
		return 0, err
	}

	copy(entries, ctlg.Repositories)
	numFilled := len(ctlg.Repositories)

	if resp.Header.Get("Link") == "" {
		return numFilled, io.EOF
	}

	return numFilled, nil
}

// NewRepository creates a new Repository for the given repository name and base URL.
func NewRepository(name reference.Named, baseURL string, transport http.RoundTripper) (distribution.Repository, error) {
	ub, err := v2.NewURLBuilderFromString(baseURL, false)
	if err != nil {
		return nil, err
	}

	return &repository{
		client: &http.Client{
			Transport:     transport,
			CheckRedirect: checkHTTPRedirect,
			// TODO(dmcgowan): create cookie jar
		},
		ub:   ub,
		name: name,
	}, nil
}

type repository struct {
	client *http.Client
	ub     *v2.URLBuilder
	name   reference.Named
}

func (r *repository) Named() reference.Named {
	return r.name
}

func (r *repository) Blobs(ctx context.Context) distribution.BlobStore {
	descriptors := memory.NewInMemoryBlobDescriptorCacheProvider(memory.UnlimitedSize)
	return &blobs{
		descriptors: descriptors,
		name:        r.name,
		ub:          r.ub,
		client:      r.client,
		statter: cache.NewCachedBlobStatter(descriptors, &blobStatter{
			name:   r.name,
			ub:     r.ub,
			client: r.client,
		}),
	}
}

func (r *repository) Manifests(ctx context.Context, options ...distribution.ManifestServiceOption) (distribution.ManifestService, error) {
	// todo(richardscothern): options should be sent over the wire
	return &manifests{
		name:   r.name,
		ub:     r.ub,
		client: r.client,
		etags:  make(map[string]string),
	}, nil
}

func (r *repository) Tags(ctx context.Context) distribution.TagService {
	return &tags{
		client: r.client,
		ub:     r.ub,
		name:   r.Named(),
	}
}

// tags implements remote tagging operations.
type tags struct {
	client *http.Client
	ub     *v2.URLBuilder
	name   reference.Named
}

// All returns all tags
func (t *tags) All(ctx context.Context) ([]string, error) {
	listURLStr, err := t.ub.BuildTagsURL(t.name)
	if err != nil {
		return nil, err
	}

	listURL, err := url.Parse(listURLStr)
	if err != nil {
		return nil, err
	}

	var allTags []string
	for {
		req, err := http.NewRequestWithContext(ctx, http.MethodGet, listURL.String(), nil)
		if err != nil {
			return nil, err
		}
		resp, err := t.client.Do(req)
		if err != nil {
			return allTags, err
		}
		defer resp.Body.Close()

		if err := HandleHTTPResponseError(resp); err != nil {
			return allTags, err
		}

		b, err := io.ReadAll(resp.Body)
		if err != nil {
			return allTags, err
		}

		tagsResponse := struct {
			Tags []string `json:"tags"`
		}{}
		if err := json.Unmarshal(b, &tagsResponse); err != nil {
			return allTags, err
		}
		allTags = append(allTags, tagsResponse.Tags...)
		if link := resp.Header.Get("Link"); link != "" {
			firsLink, _, _ := strings.Cut(link, ";")
			linkURL, err := url.Parse(strings.Trim(firsLink, "<>"))
			if err != nil {
				return allTags, err
			}

			listURL = listURL.ResolveReference(linkURL)
		} else {
			return allTags, nil
		}
	}
}

func descriptorFromResponse(response *http.Response) (v1.Descriptor, error) {
	desc := v1.Descriptor{}
	headers := response.Header

	ctHeader := headers.Get("Content-Type")
	if ctHeader == "" {
		return v1.Descriptor{}, errors.New("missing or empty Content-Type header")
	}
	desc.MediaType = ctHeader

	digestHeader := headers.Get("Docker-Content-Digest")
	if digestHeader == "" {
		data, err := io.ReadAll(response.Body)
		if err != nil {
			return v1.Descriptor{}, err
		}
		_, desc, err := distribution.UnmarshalManifest(ctHeader, data)
		if err != nil {
			return v1.Descriptor{}, err
		}
		return desc, nil
	}

	dgst, err := digest.Parse(digestHeader)
	if err != nil {
		return v1.Descriptor{}, err
	}
	desc.Digest = dgst

	lengthHeader := headers.Get("Content-Length")
	if lengthHeader == "" {
		return v1.Descriptor{}, errors.New("missing or empty Content-Length header")
	}
	length, err := strconv.ParseInt(lengthHeader, 10, 64)
	if err != nil {
		return v1.Descriptor{}, err
	}
	desc.Size = length

	return desc, nil
}

// Get issues a HEAD request for a Manifest against its named endpoint in order
// to construct a descriptor for the tag.  If the registry doesn't support HEADing
// a manifest, fallback to GET.
func (t *tags) Get(ctx context.Context, tag string) (v1.Descriptor, error) {
	ref, err := reference.WithTag(t.name, tag)
	if err != nil {
		return v1.Descriptor{}, err
	}
	u, err := t.ub.BuildManifestURL(ref)
	if err != nil {
		return v1.Descriptor{}, err
	}

	newRequest := func(method string) (*http.Response, error) {
		req, err := http.NewRequestWithContext(ctx, method, u, nil)
		if err != nil {
			return nil, err
		}

		for _, t := range distribution.ManifestMediaTypes() {
			req.Header.Add("Accept", t)
		}
		resp, err := t.client.Do(req)
		return resp, err
	}

	resp, err := newRequest(http.MethodHead)
	if err != nil {
		return v1.Descriptor{}, err
	}
	defer resp.Body.Close()

	switch {
	case resp.StatusCode >= 200 && resp.StatusCode < 400 && len(resp.Header.Get("Docker-Content-Digest")) > 0:
		// if the response is a success AND a Docker-Content-Digest can be retrieved from the headers
		return descriptorFromResponse(resp)
	default:
		// if the response is an error - there will be no body to decode.
		// Issue a GET request:
		//   - for data from a server that does not handle HEAD
		//   - to get error details in case of a failure
		resp, err = newRequest(http.MethodGet)
		if err != nil {
			return v1.Descriptor{}, err
		}
		defer resp.Body.Close()

		if resp.StatusCode >= 200 && resp.StatusCode < 400 {
			return descriptorFromResponse(resp)
		}
		return v1.Descriptor{}, HandleHTTPResponseError(resp)
	}
}

func (t *tags) Lookup(ctx context.Context, digest v1.Descriptor) ([]string, error) {
	panic("not implemented")
}

func (t *tags) List(ctx context.Context, limit int, last string) ([]string, error) {
	if limit < 0 {
		tags, err := t.All(ctx)
		if err != nil {
			return tags, err
		}
		// return io.EOF, indicating that there are no more tags to list
		return tags, io.EOF
	}
	v := url.Values{}
	v.Add("n", strconv.Itoa(limit))
	if last != "" {
		v.Add("last", last)
	}
	listURLStr, err := t.ub.BuildTagsURL(t.name, v)
	if err != nil {
		return nil, err
	}

	listURL, err := url.Parse(listURLStr)
	if err != nil {
		return nil, err
	}

	preAlloc := min(limit, 1000)
	tags := make([]string, 0, preAlloc)
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, listURL.String(), nil)
	if err != nil {
		return nil, err
	}
	resp, err := t.client.Do(req)
	if err != nil {
		return tags, err
	}
	defer resp.Body.Close()

	if err := HandleHTTPResponseError(resp); err != nil {
		return tags, err
	}

	b, err := io.ReadAll(resp.Body)
	if err != nil {
		return tags, err
	}

	tagsResponse := struct {
		Tags []string `json:"tags"`
	}{}
	if err := json.Unmarshal(b, &tagsResponse); err != nil {
		return tags, err
	}
	tags = append(tags, tagsResponse.Tags...)
	// if there is a Link header, return nil to indicate that there are more tags to list
	// otherwise return io.EOF to indicate that there are no more tags to list
	if link := resp.Header.Get("Link"); link != "" {
		return tags, nil
	}
	return tags, io.EOF
}

func (t *tags) Tag(ctx context.Context, tag string, desc distribution.Descriptor) error {
	panic("not implemented")
}

func (t *tags) Untag(ctx context.Context, tag string) error {
	ref, err := reference.WithTag(t.name, tag)
	if err != nil {
		return err
	}
	u, err := t.ub.BuildManifestURL(ref)
	if err != nil {
		return err
	}

	req, err := http.NewRequestWithContext(ctx, http.MethodDelete, u, nil)
	if err != nil {
		return err
	}

	resp, err := t.client.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()

	return HandleHTTPResponseError(resp)
}

type manifests struct {
	name   reference.Named
	ub     *v2.URLBuilder
	client *http.Client
	etags  map[string]string
}

func (ms *manifests) Exists(ctx context.Context, dgst digest.Digest) (bool, error) {
	ref, err := reference.WithDigest(ms.name, dgst)
	if err != nil {
		return false, err
	}
	u, err := ms.ub.BuildManifestURL(ref)
	if err != nil {
		return false, err
	}

	req, err := http.NewRequestWithContext(ctx, http.MethodHead, u, nil)
	if err != nil {
		return false, err
	}

	mediaTypes := distribution.ManifestMediaTypes()
	for _, t := range mediaTypes {
		req.Header.Add("Accept", t)
	}

	resp, err := ms.client.Do(req)
	if err != nil {
		return false, err
	}
	defer resp.Body.Close()

	if resp.StatusCode == http.StatusNotFound {
		return false, nil
	}

	if err := HandleHTTPResponseError(resp); err != nil {
		return false, err
	}
	return true, nil
}

// AddEtagToTag allows a client to supply an eTag to Get which will be
// used for a conditional HTTP request.  If the eTag matches, a nil manifest
// and ErrManifestNotModified error will be returned. etag is automatically
// quoted when added to this map.
func AddEtagToTag(tag, etag string) distribution.ManifestServiceOption {
	return etagOption{tag, etag}
}

type etagOption struct{ tag, etag string }

func (o etagOption) Apply(ms distribution.ManifestService) error {
	if ms, ok := ms.(*manifests); ok {
		ms.etags[o.tag] = fmt.Sprintf(`"%s"`, o.etag)
		return nil
	}
	return fmt.Errorf("etag options is a client-only option")
}

// ReturnContentDigest allows a client to set a the content digest on
// a successful request from the 'Docker-Content-Digest' header. This
// returned digest is represents the digest which the registry uses
// to refer to the content and can be used to delete the content.
func ReturnContentDigest(dgst *digest.Digest) distribution.ManifestServiceOption {
	return contentDigestOption{dgst}
}

type contentDigestOption struct{ digest *digest.Digest }

func (o contentDigestOption) Apply(ms distribution.ManifestService) error {
	return nil
}

func (ms *manifests) Get(ctx context.Context, dgst digest.Digest, options ...distribution.ManifestServiceOption) (distribution.Manifest, error) {
	var (
		digestOrTag string
		ref         reference.Named
		err         error
		contentDgst *digest.Digest
		mediaTypes  []string
	)

	for _, option := range options {
		switch opt := option.(type) {
		case distribution.WithTagOption:
			digestOrTag = opt.Tag
			ref, err = reference.WithTag(ms.name, opt.Tag)
			if err != nil {
				return nil, err
			}
		case contentDigestOption:
			contentDgst = opt.digest
		case distribution.WithManifestMediaTypesOption:
			mediaTypes = opt.MediaTypes
		default:
			err := option.Apply(ms)
			if err != nil {
				return nil, err
			}
		}
	}

	// byDigest records whether the caller pinned the manifest by digest (as
	// opposed to fetching by tag). When true, the returned content must hash to
	// the requested digest.
	byDigest := digestOrTag == ""
	if digestOrTag == "" {
		digestOrTag = dgst.String()
		ref, err = reference.WithDigest(ms.name, dgst)
		if err != nil {
			return nil, err
		}
	}

	if len(mediaTypes) == 0 {
		mediaTypes = distribution.ManifestMediaTypes()
	}

	u, err := ms.ub.BuildManifestURL(ref)
	if err != nil {
		return nil, err
	}

	req, err := http.NewRequestWithContext(ctx, http.MethodGet, u, nil)
	if err != nil {
		return nil, err
	}

	for _, t := range mediaTypes {
		req.Header.Add("Accept", t)
	}

	if _, ok := ms.etags[digestOrTag]; ok {
		req.Header.Set("If-None-Match", ms.etags[digestOrTag])
	}

	resp, err := ms.client.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	if resp.StatusCode == http.StatusNotModified {
		return nil, distribution.ErrManifestNotModified
	}
	if err := HandleHTTPResponseError(resp); err != nil {
		return nil, err
	}

	if contentDgst != nil {
		dgst, err := digest.Parse(resp.Header.Get("Docker-Content-Digest"))
		if err == nil {
			*contentDgst = dgst
		}
	}
	mt := resp.Header.Get("Content-Type")
	body, err := io.ReadAll(resp.Body)
	if err != nil {
		return nil, err
	}

	// When the manifest was requested by digest, verify that the content the
	// registry returned actually hashes to that digest. The server-supplied
	// Docker-Content-Digest header is not trustworthy: a malicious registry or
	// a MITM can forge it while serving arbitrary bytes. Without this check,
	// digest pinning provides no integrity guarantee.
	if byDigest {
		// Reject a digest whose algorithm is unsupported/unavailable rather
		// than letting dgst.Verifier() panic; such a digest cannot be verified,
		// so fail closed.
		if err := dgst.Validate(); err != nil {
			return nil, err
		}
		verifier := dgst.Verifier()
		if _, err := verifier.Write(body); err != nil {
			return nil, err
		}
		if !verifier.Verified() {
			return nil, fmt.Errorf("manifest digest mismatch: requested %s but received content does not match", dgst)
		}
	}

	m, _, err := distribution.UnmarshalManifest(mt, body)
	if err != nil {
		return nil, err
	}
	return m, nil
}

// Put puts a manifest.  A tag can be specified using an options parameter which uses some shared state to hold the
// tag name in order to build the correct upload URL.
func (ms *manifests) Put(ctx context.Context, m distribution.Manifest, options ...distribution.ManifestServiceOption) (digest.Digest, error) {
	ref := ms.name
	var tagged bool

	for _, option := range options {
		if opt, ok := option.(distribution.WithTagOption); ok {
			var err error
			ref, err = reference.WithTag(ref, opt.Tag)
			if err != nil {
				return "", err
			}
			tagged = true
		} else {
			err := option.Apply(ms)
			if err != nil {
				return "", err
			}
		}
	}
	mediaType, p, err := m.Payload()
	if err != nil {
		return "", err
	}

	if !tagged {
		// generate a canonical digest and Put by digest
		_, d, err := distribution.UnmarshalManifest(mediaType, p)
		if err != nil {
			return "", err
		}
		ref, err = reference.WithDigest(ref, d.Digest)
		if err != nil {
			return "", err
		}
	}

	manifestURL, err := ms.ub.BuildManifestURL(ref)
	if err != nil {
		return "", err
	}

	putRequest, err := http.NewRequestWithContext(ctx, http.MethodPut, manifestURL, bytes.NewReader(p))
	if err != nil {
		return "", err
	}

	putRequest.Header.Set("Content-Type", mediaType)

	resp, err := ms.client.Do(putRequest)
	if err != nil {
		return "", err
	}
	defer resp.Body.Close()

	if err := HandleHTTPResponseError(resp); err != nil {
		return "", err
	}

	dgst, err := digest.Parse(resp.Header.Get("Docker-Content-Digest"))
	if err != nil {
		return "", err
	}

	return dgst, nil
}

func (ms *manifests) Delete(ctx context.Context, dgst digest.Digest) error {
	ref, err := reference.WithDigest(ms.name, dgst)
	if err != nil {
		return err
	}
	u, err := ms.ub.BuildManifestURL(ref)
	if err != nil {
		return err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodDelete, u, nil)
	if err != nil {
		return err
	}

	resp, err := ms.client.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()

	return HandleHTTPResponseError(resp)
}

// todo(richardscothern): Restore interface and implementation with merge of #1050
/*func (ms *manifests) Enumerate(ctx context.Context, manifests []distribution.Manifest, last distribution.Manifest) (n int, err error) {
	panic("not supported")
}*/

type blobs struct {
	name   reference.Named
	ub     *v2.URLBuilder
	client *http.Client

	statter     distribution.BlobDescriptorService
	descriptors distribution.BlobStatter
	distribution.BlobDeleter
}

func sanitizeLocation(location, base string) (string, error) {
	baseURL, err := url.Parse(base)
	if err != nil {
		return "", err
	}

	locationURL, err := url.Parse(location)
	if err != nil {
		return "", err
	}

	return baseURL.ResolveReference(locationURL).String(), nil
}

func (bs *blobs) Stat(ctx context.Context, dgst digest.Digest) (v1.Descriptor, error) {
	return bs.statter.Stat(ctx, dgst)
}

// Get fetches the blob for dgst and verifies that the returned content hashes
// to it. Because the blob is content-addressed, a malicious registry or a MITM
// can serve arbitrary bytes for a digest-pinned request; buffering and hashing
// the whole body is what makes digest pinning meaningful. Callers that need an
// integrity guarantee should use Get rather than Open (see Open).
func (bs *blobs) Get(ctx context.Context, dgst digest.Digest) ([]byte, error) {
	// Reject a digest whose algorithm is unsupported/unavailable rather than
	// letting dgst.Verifier() panic; such a digest cannot be verified, so fail
	// closed.
	if err := dgst.Validate(); err != nil {
		return nil, err
	}
	reader, err := bs.Open(ctx, dgst)
	if err != nil {
		return nil, err
	}
	defer reader.Close()

	body, err := io.ReadAll(reader)
	if err != nil {
		return nil, err
	}

	verifier := dgst.Verifier()
	if _, err := verifier.Write(body); err != nil {
		return nil, err
	}
	if !verifier.Verified() {
		return nil, fmt.Errorf("blob digest mismatch: requested %s but received content does not match", dgst)
	}
	return body, nil
}

// Open returns a reader that streams the blob for dgst. The returned content is
// NOT verified against dgst: a content digest can only be checked once the whole
// blob has been read, but Open hands bytes to the caller as they stream (and a
// caller may read only part of the blob or seek), so verification cannot be
// guaranteed in a single pass. Callers that rely on the digest for integrity
// must use Get, which buffers and verifies the entire blob before returning it.
func (bs *blobs) Open(ctx context.Context, dgst digest.Digest) (io.ReadSeekCloser, error) {
	ref, err := reference.WithDigest(bs.name, dgst)
	if err != nil {
		return nil, err
	}
	blobURL, err := bs.ub.BuildBlobURL(ref)
	if err != nil {
		return nil, err
	}

	return transport.NewHTTPReadSeeker(ctx, bs.client, blobURL, func(resp *http.Response) error {
		if resp.StatusCode == http.StatusNotFound {
			return distribution.ErrBlobUnknown
		}
		return HandleHTTPResponseError(resp)
	}), nil
}

func (bs *blobs) ServeBlob(ctx context.Context, w http.ResponseWriter, r *http.Request, dgst digest.Digest) error {
	if r.Method == http.MethodGet && r.Header.Get("Range") != "" {
		return bs.serveBlobRange(ctx, w, r, dgst)
	}

	desc, err := bs.statter.Stat(ctx, dgst)
	if err != nil {
		return err
	}

	w.Header().Set("Content-Length", strconv.FormatInt(desc.Size, 10))
	w.Header().Set("Content-Type", desc.MediaType)
	w.Header().Set("Docker-Content-Digest", dgst.String())
	w.Header().Set("Etag", dgst.String())

	if r.Method == http.MethodHead {
		return nil
	}

	blob, err := bs.Open(ctx, dgst)
	if err != nil {
		return err
	}
	defer blob.Close()

	_, err = io.CopyN(w, blob, desc.Size)
	return err
}

// serveBlobRange relays partial responses without interpreting ranges.
// If the origin sends a complete blob, verify it before forwarding it.
func (bs *blobs) serveBlobRange(ctx context.Context, w http.ResponseWriter, r *http.Request, dgst digest.Digest) error {
	ref, err := reference.WithDigest(bs.name, dgst)
	if err != nil {
		return err
	}
	blobURL, err := bs.ub.BuildBlobURL(ref)
	if err != nil {
		return err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, blobURL, nil)
	if err != nil {
		return err
	}
	req.Header.Set("Range", r.Header.Get("Range"))
	if value := r.Header.Get("If-Range"); value != "" {
		req.Header.Set("If-Range", value)
	}
	// Byte offsets refer to the encoded representation. Prevent the transport
	// from requesting gzip and transparently decoding the origin response.
	req.Header.Set("Accept-Encoding", "identity")
	resp, err := transport.DoBlobRequest(bs.client, req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	var body io.Reader = resp.Body
	switch resp.StatusCode {
	case http.StatusOK:
		// The origin ignored Range or If-Range selected the whole blob.
		// Stage it on disk to keep memory bounded without populating the cache.
		if err := dgst.Validate(); err != nil {
			return err
		}
		// Use the descriptor from the registry's earlier Stat without making
		// another origin request while the response body is open.
		size := resp.ContentLength
		if desc, err := bs.descriptors.Stat(ctx, dgst); err == nil {
			if size >= 0 && size != desc.Size {
				return distribution.ErrBlobInvalidLength
			}
			size = desc.Size
		}
		if size < 0 {
			return distribution.ErrBlobInvalidLength
		}
		f, err := os.CreateTemp("", "registry-blob-*")
		if err != nil {
			return err
		}
		defer os.Remove(f.Name())
		defer f.Close()
		verifier := dgst.Verifier()
		// Read one extra byte to detect an oversized chunked response.
		n, err := io.Copy(io.MultiWriter(f, verifier), io.LimitReader(resp.Body, size+1))
		if err != nil {
			return err
		}
		if n != size {
			return distribution.ErrBlobInvalidLength
		}
		if !verifier.Verified() {
			return distribution.ErrBlobInvalidDigest{Digest: dgst, Reason: errors.New("content does not match digest")}
		}
		body = io.NewSectionReader(f, 0, n)
	case http.StatusPartialContent, http.StatusRequestedRangeNotSatisfiable:
	case http.StatusNotFound:
		return distribution.ErrBlobUnknown
	default:
		if err := HandleHTTPResponseError(resp); err != nil {
			return err
		}
		return &UnexpectedHTTPStatusError{Status: resp.Status}
	}

	// Forward representation metadata, excluding even allowlisted fields named
	// by Connection. Never relay origin cookies or hop-by-hop headers.
	headers := resp.Header.Clone()
	for _, value := range headers.Values("Connection") {
		for _, name := range strings.Split(value, ",") {
			headers.Del(strings.TrimSpace(name))
		}
	}
	for _, name := range []string{
		"Content-Type", "Content-Length", "Content-Range", "Content-Encoding",
		"Accept-Ranges", "Etag", "Last-Modified", "Cache-Control", "Expires", "Vary",
		"Docker-Content-Digest",
	} {
		w.Header().Del(name)
		for _, value := range headers.Values(name) {
			w.Header().Add(name, value)
		}
	}
	// Redirect targets may omit registry metadata. Use the resolved blob digest
	// when a successful response does not provide one.
	if resp.StatusCode == http.StatusOK || (resp.StatusCode == http.StatusPartialContent &&
		w.Header().Get("Docker-Content-Digest") == "") {
		w.Header().Set("Docker-Content-Digest", dgst.String())
	}
	w.WriteHeader(resp.StatusCode)
	if _, err := io.Copy(w, body); err != nil {
		// Headers and possibly binary data have already been sent. Returning an
		// error would let the registry append JSON to an incomplete response.
		panic(http.ErrAbortHandler)
	}
	return nil
}

func (bs *blobs) Put(ctx context.Context, mediaType string, p []byte) (v1.Descriptor, error) {
	writer, err := bs.Create(ctx)
	if err != nil {
		return v1.Descriptor{}, err
	}
	dgstr := digest.Canonical.Digester()
	n, err := io.Copy(writer, io.TeeReader(bytes.NewReader(p), dgstr.Hash()))
	if err != nil {
		return v1.Descriptor{}, err
	}
	if n < int64(len(p)) {
		return v1.Descriptor{}, fmt.Errorf("short copy: wrote %d of %d", n, len(p))
	}

	return writer.Commit(ctx, v1.Descriptor{
		MediaType: mediaType,
		Size:      int64(len(p)),
		Digest:    dgstr.Digest(),
	})
}

type optionFunc func(any) error

func (f optionFunc) Apply(v any) error {
	return f(v)
}

// WithMountFrom returns a BlobCreateOption which designates that the blob should be
// mounted from the given canonical reference.
func WithMountFrom(ref reference.Canonical) distribution.BlobCreateOption {
	return optionFunc(func(v any) error {
		opts, ok := v.(*distribution.CreateOptions)
		if !ok {
			return fmt.Errorf("unexpected options type: %T", v)
		}

		opts.Mount.ShouldMount = true
		opts.Mount.From = ref

		return nil
	})
}

func (bs *blobs) Create(ctx context.Context, options ...distribution.BlobCreateOption) (distribution.BlobWriter, error) {
	var opts distribution.CreateOptions

	for _, option := range options {
		err := option.Apply(&opts)
		if err != nil {
			return nil, err
		}
	}

	var values []url.Values

	if opts.Mount.ShouldMount {
		values = append(values, url.Values{"from": {opts.Mount.From.Name()}, "mount": {opts.Mount.From.Digest().String()}})
	}

	u, err := bs.ub.BuildBlobUploadURL(bs.name, values...)
	if err != nil {
		return nil, err
	}

	req, err := http.NewRequestWithContext(ctx, http.MethodPost, u, nil)
	if err != nil {
		return nil, err
	}

	resp, err := bs.client.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()

	switch resp.StatusCode {
	case http.StatusCreated:
		desc, err := bs.statter.Stat(ctx, opts.Mount.From.Digest())
		if err != nil {
			return nil, err
		}
		return nil, distribution.ErrBlobMounted{From: opts.Mount.From, Descriptor: desc}
	case http.StatusAccepted:
		// TODO(dmcgowan): Check for invalid UUID
		uuid := resp.Header.Get("Docker-Upload-UUID")
		if uuid == "" {
			// uuid is expected to be the last path element
			_, uuid = path.Split(resp.Header.Get("Location"))
		}
		if uuid == "" {
			return nil, errors.New("cannot retrieve docker upload UUID")
		}

		location, err := sanitizeLocation(resp.Header.Get("Location"), u)
		if err != nil {
			return nil, err
		}

		return &httpBlobUpload{
			ctx:       ctx,
			statter:   bs.statter,
			client:    bs.client,
			uuid:      uuid,
			startedAt: time.Now(),
			location:  location,
		}, nil
	default:
		return nil, HandleHTTPResponseError(resp)
	}
}

func (bs *blobs) Resume(ctx context.Context, id string) (distribution.BlobWriter, error) {
	location, err := bs.ub.BuildBlobUploadChunkURL(bs.name, id)
	if err != nil {
		return nil, err
	}

	return &httpBlobUpload{
		ctx:       ctx,
		statter:   bs.statter,
		client:    bs.client,
		uuid:      id,
		startedAt: time.Now(),
		location:  location,
	}, nil
}

func (bs *blobs) Delete(ctx context.Context, dgst digest.Digest) error {
	return bs.statter.Clear(ctx, dgst)
}

type blobStatter struct {
	name   reference.Named
	ub     *v2.URLBuilder
	client *http.Client
}

func (bs *blobStatter) Stat(ctx context.Context, dgst digest.Digest) (v1.Descriptor, error) {
	ref, err := reference.WithDigest(bs.name, dgst)
	if err != nil {
		return v1.Descriptor{}, err
	}
	u, err := bs.ub.BuildBlobURL(ref)
	if err != nil {
		return v1.Descriptor{}, err
	}

	req, err := http.NewRequestWithContext(ctx, http.MethodHead, u, nil)
	if err != nil {
		return v1.Descriptor{}, err
	}
	resp, err := transport.DoBlobRequest(bs.client, req)
	if err != nil {
		return v1.Descriptor{}, err
	}
	defer resp.Body.Close()

	switch resp.StatusCode {
	case http.StatusUnauthorized, http.StatusForbidden, http.StatusMethodNotAllowed:
		// Some registries (e.g. public.ecr.aws) reject HEAD on blobs while
		// serving GET with the same credentials.
		return bs.statWithRangedGet(ctx, u, dgst)
	}

	if resp.StatusCode == http.StatusNotFound {
		return v1.Descriptor{}, distribution.ErrBlobUnknown
	}

	if err := HandleHTTPResponseError(resp); err != nil {
		return v1.Descriptor{}, err
	}

	lengthHeader := resp.Header.Get("Content-Length")
	if lengthHeader == "" {
		return v1.Descriptor{}, fmt.Errorf("missing content-length header for request: %s", u)
	}

	length, err := strconv.ParseInt(lengthHeader, 10, 64)
	if err != nil {
		return v1.Descriptor{}, fmt.Errorf("error parsing content-length: %v", err)
	}

	return v1.Descriptor{
		MediaType: cmp.Or(resp.Header.Get("Content-Type"), "application/octet-stream"),
		Size:      length,
		Digest:    dgst,
	}, nil
}

// statWithRangedGet stats a blob with a GET of its first byte, reading the
// total size from Content-Range (or Content-Length if the range is ignored).
func (bs *blobStatter) statWithRangedGet(ctx context.Context, u string, dgst digest.Digest) (v1.Descriptor, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, u, nil)
	if err != nil {
		return v1.Descriptor{}, err
	}
	req.Header.Set("Range", "bytes=0-0")

	resp, err := bs.client.Do(req)
	if err != nil {
		return v1.Descriptor{}, err
	}
	defer resp.Body.Close()

	if resp.StatusCode == http.StatusNotFound {
		return v1.Descriptor{}, distribution.ErrBlobUnknown
	}

	var length int64
	switch resp.StatusCode {
	case http.StatusPartialContent, http.StatusRequestedRangeNotSatisfiable:
		// An empty blob has no first byte: the range is unsatisfiable and the
		// server answers 416 with "Content-Range: bytes */0" (RFC 9110 15.5.17).
		length, err = parseContentRangeLength(resp.Header.Get("Content-Range"))
		if err != nil {
			return v1.Descriptor{}, fmt.Errorf("%v for request: %s", err, u)
		}
	default:
		if err := HandleHTTPResponseError(resp); err != nil {
			return v1.Descriptor{}, err
		}
		lengthHeader := resp.Header.Get("Content-Length")
		if lengthHeader == "" {
			return v1.Descriptor{}, fmt.Errorf("missing content-length header for request: %s", u)
		}
		length, err = strconv.ParseInt(lengthHeader, 10, 64)
		if err != nil {
			return v1.Descriptor{}, fmt.Errorf("error parsing content-length: %v", err)
		}
	}

	return v1.Descriptor{
		MediaType: resp.Header.Get("Content-Type"),
		Size:      length,
		Digest:    dgst,
	}, nil
}

// parseContentRangeLength returns the complete length of a Content-Range
// header, either "bytes <first>-<last>/<length>" or "bytes */<length>".
func parseContentRangeLength(contentRange string) (int64, error) {
	i := strings.LastIndex(contentRange, "/")
	if !strings.HasPrefix(contentRange, "bytes ") || i < 0 {
		return 0, fmt.Errorf("invalid content-range header %q", contentRange)
	}
	length, err := strconv.ParseInt(contentRange[i+1:], 10, 64)
	if err != nil {
		return 0, fmt.Errorf("error parsing content-range %q: %v", contentRange, err)
	}
	return length, nil
}

func buildCatalogValues(maxEntries int, last string) url.Values {
	values := url.Values{}

	if maxEntries > 0 {
		values.Add("n", strconv.Itoa(maxEntries))
	}

	if last != "" {
		values.Add("last", last)
	}

	return values
}

func (bs *blobStatter) Clear(ctx context.Context, dgst digest.Digest) error {
	ref, err := reference.WithDigest(bs.name, dgst)
	if err != nil {
		return err
	}
	blobURL, err := bs.ub.BuildBlobURL(ref)
	if err != nil {
		return err
	}

	req, err := http.NewRequestWithContext(ctx, http.MethodDelete, blobURL, nil)
	if err != nil {
		return err
	}

	resp, err := bs.client.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()

	return HandleHTTPResponseError(resp)
}

func (bs *blobStatter) SetDescriptor(ctx context.Context, dgst digest.Digest, desc v1.Descriptor) error {
	return nil
}
