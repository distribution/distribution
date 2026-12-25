package handlers

import (
	"context"
	"fmt"
	"net/http"
	"path"
	"regexp"
	"strings"

	v2 "github.com/distribution/distribution/v3/registry/api/v2"
	"github.com/distribution/reference"
	"github.com/opencontainers/go-digest"
)

var (
	anchoredNameRegexp = regexp.MustCompile("^" + reference.NameRegexp.String() + "$")
	anchoredTagRegexp  = regexp.MustCompile("^" + reference.TagRegexp.String() + "$")
)

// routeVars holds path parameters extracted by v2Router for a matched request.
type routeVars struct {
	name      string
	reference string
	digest    string
	uuid      string
}

type routeMatch struct {
	routeName string
	handler   http.Handler
	vars      routeVars
}

// routeVarsContext exposes matched route variables on context.Context under
// "vars.<key>", "<key>", and "vars" (lazily constructed as map[string]string).
type routeVarsContext struct {
	context.Context
	routeVars
}

func (ctx *routeVarsContext) Value(key any) any {
	if keyStr, ok := key.(string); ok {
		switch keyStr {
		case "vars.name", "name":
			if ctx.name != "" {
				return ctx.name
			}
		case "vars.reference", "reference":
			if ctx.reference != "" {
				return ctx.reference
			}
		case "vars.digest", "digest":
			if ctx.digest != "" {
				return ctx.digest
			}
		case "vars.uuid", "uuid":
			if ctx.uuid != "" {
				return ctx.uuid
			}
		case "vars":
			return ctx.varsMap()
		}
	}
	return ctx.Context.Value(key)
}

func (ctx *routeVarsContext) varsMap() map[string]string {
	m := make(map[string]string, 2)
	if ctx.name != "" {
		m["name"] = ctx.name
	}
	if ctx.reference != "" {
		m["reference"] = ctx.reference
	}
	if ctx.digest != "" {
		m["digest"] = ctx.digest
	}
	if ctx.uuid != "" {
		m["uuid"] = ctx.uuid
	}
	return m
}

// v2Router routes HTTP requests for the registry v2 API using prefix/suffix
// matching instead of gorilla/mux.
type v2Router struct {
	prefix string

	base            http.Handler
	catalog         http.Handler
	tags            http.Handler
	referrers       http.Handler
	manifest        http.Handler
	blob            http.Handler
	blobUpload      http.Handler
	blobUploadChunk http.Handler
}

func newV2Router(prefix string) *v2Router {
	return &v2Router{
		prefix: strings.TrimSuffix(prefix, "/"),
	}
}

func (rt *v2Router) register(routeName string, handler http.Handler) {
	switch routeName {
	case v2.RouteNameBase:
		rt.base = handler
	case v2.RouteNameCatalog:
		rt.catalog = handler
	case v2.RouteNameTags:
		rt.tags = handler
	case v2.RouteNameReferrers:
		rt.referrers = handler
	case v2.RouteNameManifest:
		rt.manifest = handler
	case v2.RouteNameBlob:
		rt.blob = handler
	case v2.RouteNameBlobUpload:
		rt.blobUpload = handler
	case v2.RouteNameBlobUploadChunk:
		rt.blobUploadChunk = handler
	default:
		panic(fmt.Sprintf("unknown v2 route name: %q", routeName))
	}
}

// match resolves reqPath against the v2 API routes.
// If redirectPath is non-empty, the caller should respond with 301 Moved Permanently.
// Otherwise, if ok is true, m contains the matched route, handler, and variables.
func (rt *v2Router) match(reqPath string) (m routeMatch, redirectPath string, ok bool) {
	if p := cleanPath(reqPath); p != reqPath {
		return routeMatch{}, p, false
	}

	p := reqPath
	if rt.prefix != "" {
		var hasPrefix bool
		p, hasPrefix = strings.CutPrefix(p, rt.prefix)
		if !hasPrefix {
			return routeMatch{}, "", false
		}
	}

	if p == "/v2" {
		if rt.base != nil {
			return routeMatch{}, rt.prefix + "/v2/", false
		}
		return routeMatch{}, "", false
	}

	rest, hasV2 := strings.CutPrefix(p, "/v2/")
	if !hasV2 {
		return routeMatch{}, "", false
	}

	if rest == "" {
		if rt.base == nil {
			return routeMatch{}, "", false
		}
		return routeMatch{routeName: v2.RouteNameBase, handler: rt.base}, "", true
	}

	if rest == "_catalog" {
		if rt.catalog == nil {
			return routeMatch{}, "", false
		}
		return routeMatch{routeName: v2.RouteNameCatalog, handler: rt.catalog}, "", true
	}
	if rest == "_catalog/" {
		if rt.catalog != nil {
			return routeMatch{}, rt.prefix + "/v2/_catalog", false
		}
		return routeMatch{}, "", false
	}

	if strings.HasSuffix(rest, "/") {
		if name, isUpload := strings.CutSuffix(rest, "/blobs/uploads/"); isUpload {
			if rt.blobUpload != nil && isValidName(name) {
				return routeMatch{
					routeName: v2.RouteNameBlobUpload,
					handler:   rt.blobUpload,
					vars:      routeVars{name: name},
				}, "", true
			}
			return routeMatch{}, "", false
		}

		// StrictSlash: redirect trailing slash on non-trailing-slash routes.
		trimmed := rest[:len(rest)-1]
		if _, matched := rt.matchNoTrailingSlash(trimmed); matched {
			return routeMatch{}, reqPath[:len(reqPath)-1], false
		}
		return routeMatch{}, "", false
	}

	// StrictSlash: redirect missing trailing slash on /blobs/uploads/.
	if name, isUpload := strings.CutSuffix(rest, "/blobs/uploads"); isUpload {
		if rt.blobUpload != nil && isValidName(name) {
			return routeMatch{}, reqPath + "/", false
		}
		return routeMatch{}, "", false
	}

	m, ok = rt.matchNoTrailingSlash(rest)
	return m, "", ok
}

func (rt *v2Router) matchNoTrailingSlash(rest string) (routeMatch, bool) {
	if name, ok := strings.CutSuffix(rest, "/tags/list"); ok {
		if rt.tags != nil && isValidName(name) {
			return routeMatch{
				routeName: v2.RouteNameTags,
				handler:   rt.tags,
				vars:      routeVars{name: name},
			}, true
		}
		return routeMatch{}, false
	}

	slash := strings.LastIndexByte(rest, '/')
	if slash <= 0 {
		return routeMatch{}, false
	}
	before := rest[:slash]
	param := rest[slash+1:]

	if name, ok := strings.CutSuffix(before, "/manifests"); ok {
		if rt.manifest != nil && isValidName(name) && isValidReference(param) {
			return routeMatch{
				routeName: v2.RouteNameManifest,
				handler:   rt.manifest,
				vars:      routeVars{name: name, reference: param},
			}, true
		}
		return routeMatch{}, false
	}

	if name, ok := strings.CutSuffix(before, "/referrers"); ok {
		if rt.referrers != nil && isValidName(name) && param != "" {
			return routeMatch{
				routeName: v2.RouteNameReferrers,
				handler:   rt.referrers,
				vars:      routeVars{name: name, digest: param},
			}, true
		}
		return routeMatch{}, false
	}

	if name, ok := strings.CutSuffix(before, "/blobs"); ok {
		if rt.blob != nil && isValidName(name) && isValidDigest(param) {
			return routeMatch{
				routeName: v2.RouteNameBlob,
				handler:   rt.blob,
				vars:      routeVars{name: name, digest: param},
			}, true
		}
		return routeMatch{}, false
	}

	if name, ok := strings.CutSuffix(before, "/blobs/uploads"); ok {
		if rt.blobUploadChunk != nil && isValidName(name) && isValidUUID(param) {
			return routeMatch{
				routeName: v2.RouteNameBlobUploadChunk,
				handler:   rt.blobUploadChunk,
				vars:      routeVars{name: name, uuid: param},
			}, true
		}
		return routeMatch{}, false
	}

	return routeMatch{}, false
}

func isValidName(name string) bool {
	return name != "" && anchoredNameRegexp.MatchString(name)
}

func isValidReference(ref string) bool {
	if ref == "" {
		return false
	}
	if strings.IndexByte(ref, ':') >= 0 {
		return digest.DigestRegexpAnchored.MatchString(ref)
	}
	return anchoredTagRegexp.MatchString(ref)
}

func isValidDigest(dgst string) bool {
	return dgst != "" && digest.DigestRegexpAnchored.MatchString(dgst)
}

func isValidUUID(s string) bool {
	if s == "" {
		return false
	}
	for i := 0; i < len(s); i++ {
		c := s[i]
		if (c >= 'a' && c <= 'z') ||
			(c >= 'A' && c <= 'Z') ||
			(c >= '0' && c <= '9') ||
			c == '-' || c == '_' || c == '.' || c == '=' {
			continue
		}
		return false
	}
	return true
}

func isSafeRedirectPath(p string) bool {
	if len(p) == 0 || p[0] != '/' {
		return false
	}
	if len(p) > 1 && (p[1] == '/' || p[1] == '\\') {
		return false
	}
	return true
}

func needsClean(p string) bool {
	if p == "" || p[0] != '/' {
		return true
	}
	for i := 0; i < len(p); i++ {
		if p[i] != '/' {
			continue
		}
		if i+1 < len(p) {
			if p[i+1] == '/' {
				return true
			}
			if p[i+1] == '.' {
				if i+2 == len(p) || p[i+2] == '/' {
					return true
				}
				if p[i+2] == '.' && (i+3 == len(p) || p[i+3] == '/') {
					return true
				}
			}
		}
	}
	return false
}

func cleanPath(p string) string {
	if !needsClean(p) {
		return p
	}
	if p == "" {
		return "/"
	}
	if p[0] != '/' {
		p = "/" + p
	}
	np := path.Clean(p)
	if p[len(p)-1] == '/' && np != "/" {
		np += "/"
	}
	return np
}
