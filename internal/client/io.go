package client

import (
	"fmt"
	"io"
)

const (
	// maxManifestBodySize and maxBlobGetSize match the limits the registry
	// applies to manifest uploads and to blobs read back from local storage.
	maxManifestBodySize = 4 * 1024 * 1024
	maxBlobGetSize      = 4 * 1024 * 1024

	// maxListBodySize bounds a catalog or tag list response. A tag list
	// requested without pagination holds every tag of a repository, so this
	// is deliberately generous.
	maxListBodySize = 16 * 1024 * 1024

	// maxErrorBodySize bounds how much of an error response body is read.
	maxErrorBodySize = 1024 * 1024
)

// readAllLimited reads all of r. Unlike io.LimitReader, it returns an error
// when r holds more than limit bytes instead of truncating.
func readAllLimited(r io.Reader, limit int64) ([]byte, error) {
	b, err := io.ReadAll(io.LimitReader(r, limit+1))
	if err != nil {
		return nil, err
	}
	if int64(len(b)) > limit {
		return nil, fmt.Errorf("response body exceeds %d bytes", limit)
	}
	return b, nil
}
