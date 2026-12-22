package handlers

import (
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"strconv"

	"github.com/distribution/distribution/v3"
	"github.com/distribution/distribution/v3/registry/api/errcode"
	"github.com/opencontainers/image-spec/specs-go"
	v1 "github.com/opencontainers/image-spec/specs-go/v1"
)

// referrersDispatcher handles requests for the referrers of a manifest digest.
func referrersDispatcher(ctx *Context, r *http.Request, w http.ResponseWriter) {
	if r.Method != http.MethodGet {
		writeMethodNotAllowed(w, r, allowGet)
		return
	}

	rh := referrersHandler{Context: ctx}
	rh.GetReferrers(w, r)
}

// referrersHandler handles requests for the referrers of a manifest digest.
type referrersHandler struct {
	*Context
}

const maxReferrersPageSize = 100

// GetReferrers returns an OCI image index listing manifests that reference
// the given subject digest. Supports optional ?artifactType= filtering per
// the OCI Distribution Spec v1.1.
func (rh *referrersHandler) GetReferrers(w http.ResponseWriter, r *http.Request) {
	dgst, err := getDigest(rh)
	if err != nil {
		rh.Errors = append(rh.Errors, errcode.ErrorCodeDigestInvalid.WithDetail(err))
		return
	}

	query := r.URL.Query()
	artifactType := query.Get("artifactType")
	limit := maxReferrersPageSize
	if n := query.Get("n"); n != "" {
		limit, err = strconv.Atoi(n)
		if err != nil || limit < 1 {
			rh.Errors = append(rh.Errors, errcode.ErrorCodePaginationNumberInvalid.WithDetail(n))
			return
		}
		if limit > maxReferrersPageSize {
			limit = maxReferrersPageSize
			query.Set("n", strconv.Itoa(limit))
		}
	}

	manifests, err := rh.Repository.Manifests(rh)
	if err != nil {
		rh.addListingError(err)
		return
	}
	lister, ok := manifests.(distribution.ReferrerLister)
	if !ok {
		http.NotFound(w, r)
		return
	}
	descriptors, next, err := lister.Referrers(rh, rh.Repository.Tags(rh), dgst, artifactType, query.Get("last"), limit)
	if err != nil {
		rh.addListingError(err)
		return
	}
	if next != "" {
		query.Set("last", next)
		link := url.URL{Path: r.URL.Path, RawPath: r.URL.RawPath, RawQuery: query.Encode()}
		w.Header().Set("Link", fmt.Sprintf(`<%s>; rel="next"`, link.String()))
	}

	// Ensure we return an empty array, not null.
	if descriptors == nil {
		descriptors = []v1.Descriptor{}
	}

	// Build the OCI Image Index response per the spec.
	index := v1.Index{
		Versioned: specs.Versioned{SchemaVersion: 2},
		MediaType: v1.MediaTypeImageIndex,
		Manifests: descriptors,
	}

	w.Header().Set("Content-Type", v1.MediaTypeImageIndex)

	// Per OCI spec, include the applied filter in the response header.
	if artifactType != "" {
		w.Header().Set("OCI-Filters-Applied", "artifactType")
	}

	encoder := json.NewEncoder(w)
	encoder.SetEscapeHTML(false)
	if err := encoder.Encode(index); err != nil {
		rh.Errors = append(rh.Errors, errcode.ErrorCodeUnknown.WithDetail(err))
	}
}

func (rh *referrersHandler) addListingError(err error) {
	if _, ok := errors.AsType[distribution.ErrRepositoryUnknown](err); ok {
		rh.Errors = append(rh.Errors, errcode.ErrorCodeNameUnknown.WithDetail(rh.Repository.Named().Name()))
	} else if errors.Is(err, distribution.ErrAccessDenied) {
		rh.Errors = append(rh.Errors, errcode.ErrorCodeDenied)
	} else if errors.Is(err, distribution.ErrInvalidReferrersCursor) {
		rh.Errors = append(rh.Errors, errcode.ErrorCodeDigestInvalid.WithDetail(err.Error()))
	} else if errs, ok := errors.AsType[errcode.Errors](err); ok {
		rh.Errors = append(rh.Errors, errs...)
	} else if coded, ok := errors.AsType[errcode.Error](err); ok {
		rh.Errors = append(rh.Errors, coded)
	} else {
		rh.Errors = append(rh.Errors, errcode.ErrorCodeUnknown.WithDetail(err.Error()))
	}
}
