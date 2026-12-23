package handlers

import (
	"net/http"

	"github.com/distribution/distribution/v3"
	"github.com/distribution/distribution/v3/internal/dcontext"
	"github.com/distribution/distribution/v3/registry/api/errcode"
	"github.com/opencontainers/go-digest"
)

// blobDispatcher handles http blob requests.
func blobDispatcher(ctx *Context, r *http.Request, w http.ResponseWriter) {
	dgst, err := getDigest(ctx)
	if err != nil {
		ctx.Errors = append(ctx.Errors, errcode.ErrorCodeDigestInvalid.WithDetail(err))
		return
	}

	bh := blobHandler{
		Context: ctx,
		Digest:  dgst,
	}

	switch r.Method {
	case http.MethodGet, http.MethodHead:
		bh.GetBlob(w, r)
	case http.MethodDelete:
		if ctx.readOnly {
			writeMethodNotAllowed(w, r, allowGetHead)
			return
		}
		bh.DeleteBlob(w, r)
	default:
		if ctx.readOnly {
			writeMethodNotAllowed(w, r, allowGetHead)
			return
		}
		writeMethodNotAllowed(w, r, allowBlob)
	}
}

// blobHandler serves http blob requests.
type blobHandler struct {
	*Context

	Digest digest.Digest
}

// GetBlob fetches the binary data from backend storage returns it in the
// response.
func (bh *blobHandler) GetBlob(w http.ResponseWriter, r *http.Request) {
	dcontext.GetLogger(bh).Debug("GetBlob")
	blobs := bh.Repository.Blobs(bh)
	// An LRU pull must resolve the original link under its eviction guard.
	dgst := bh.Digest
	if !bh.App.isCache || bh.App.readOnly || bh.App.Config.Proxy.EvictionPolicy.LRU.MaxSize == 0 {
		desc, err := blobs.Stat(bh, dgst)
		if err != nil {
			bh.handleBlobError(err)
			return
		}
		dgst = desc.Digest
	}
	if err := blobs.ServeBlob(bh, w, r, dgst); err != nil {
		bh.handleBlobError(err)
	}
}

func (bh *blobHandler) handleBlobError(err error) {
	dcontext.GetLogger(bh).Debugf("unexpected error getting blob HTTP handler: %v", err)
	if err == distribution.ErrBlobUnknown {
		bh.Errors = append(bh.Errors, errcode.ErrorCodeBlobUnknown.WithDetail(bh.Digest))
		return
	}
	bh.Errors = append(bh.Errors, toErrcodeErrors(err)...)
}

// DeleteBlob deletes a layer blob
func (bh *blobHandler) DeleteBlob(w http.ResponseWriter, r *http.Request) {
	dcontext.GetLogger(bh).Debug("DeleteBlob")

	blobs := bh.Repository.Blobs(bh)
	err := blobs.Delete(bh, bh.Digest)
	if err != nil {
		switch err {
		case distribution.ErrUnsupported:
			bh.Errors = append(bh.Errors, errcode.ErrorCodeUnsupported)
			return
		case distribution.ErrBlobUnknown:
			bh.Errors = append(bh.Errors, errcode.ErrorCodeBlobUnknown)
			return
		default:
			bh.Errors = append(bh.Errors, err)
			dcontext.GetLogger(bh).Errorf("Unknown error deleting blob: %s", err.Error())
			return
		}
	}

	w.Header().Set("Content-Length", "0")
	w.WriteHeader(http.StatusAccepted)
}
