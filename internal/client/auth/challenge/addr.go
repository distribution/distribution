package challenge

import (
	"fmt"
	"net/netip"
	"net/url"
	"strconv"
	"strings"
	"unicode/utf8"

	"golang.org/x/net/idna"
)

// FROM: https://golang.org/src/net/http/http.go
// Given a string of the form "host", "host:port", or "[ipv6::address]:port",
// return true if the string includes a port.
func hasPort(s string) bool { return strings.LastIndex(s, ":") > strings.LastIndex(s, "]") }

// FROM: http://golang.org/src/net/http/transport.go
var portMap = map[string]string{
	"http":  "80",
	"https": "443",
}

// canonicalAddr returns url.Host but always lower-cased with a ":port" suffix
// FROM: http://golang.org/src/net/http/transport.go
func canonicalAddr(url *url.URL) string {
	addr := strings.ToLower(url.Host)
	if !hasPort(addr) {
		return addr + ":" + portMap[url.Scheme]
	}
	return addr
}

// normalizedURL returns the endpoint URL in canonical form.
func normalizedURL(endpoint url.URL) string {
	endpoint.Host = canonicalAddr(&endpoint)
	return endpoint.String()
}

// CanonicalOrigin returns the normalized HTTP(S) origin, or "" for an invalid origin.
func CanonicalOrigin(u *url.URL) string {
	if u == nil || (u.Scheme != "http" && u.Scheme != "https") {
		return ""
	}
	return originWithHost(u, canonicalHost(u))
}

func canonicalHost(u *url.URL) string {
	host := u.Hostname()
	switch {
	case strings.HasPrefix(u.Host, "["):
		addr, err := netip.ParseAddr(host)
		if err != nil || !addr.Is6() {
			return ""
		}
		return "[" + addr.String() + "]"
	case strings.Contains(host, ":"):
		return ""
	case strings.ContainsFunc(host, func(r rune) bool { return r >= utf8.RuneSelf }):
		name, err := idna.Lookup.ToASCII(host)
		if err != nil {
			return ""
		}
		return name
	default:
		// Like net/http, use ASCII hostnames directly, including internal names.
		return strings.ToLower(host)
	}
}

func originWithHost(u *url.URL, host string) string {
	if host == "" {
		return ""
	}
	origin := u.Scheme + "://" + host
	port := u.Port()
	if port == "" || port == portMap[u.Scheme] {
		return origin
	}
	return origin + ":" + port
}

// validRealmHostname checks the labels of a canonical ASCII hostname.
func validRealmHostname(host string) bool {
	for label := range strings.SplitSeq(host, ".") {
		if label == "" {
			return false
		}
		for _, c := range label {
			if c >= 'a' && c <= 'z' || c >= '0' && c <= '9' || c == '-' || c == '_' {
				continue
			}
			return false
		}
	}
	return true
}

// HTTPSOrigin returns the canonical origin of an HTTPS Bearer realm, or "" if invalid.
func HTTPSOrigin(u *url.URL) string {
	if u == nil || u.Scheme != "https" || u.User != nil || strings.HasSuffix(u.Host, ":") {
		return ""
	}
	host := canonicalHost(u)
	// canonicalHost has already validated bracketed IPv6 addresses. Exclude zones.
	if strings.Contains(host, "%") || (!strings.HasPrefix(host, "[") && !validRealmHostname(host)) {
		return ""
	}
	if port := u.Port(); port != "" {
		if _, err := strconv.ParseUint(port, 10, 16); err != nil || port[0] == '0' {
			return ""
		}
	}
	return originWithHost(u, host)
}

// TrustedRealmOrigins validates and normalizes the additional Bearer token origins.
func TrustedRealmOrigins(remoteURL string, realms []string) (map[string]struct{}, error) {
	return trustedHTTPSOrigins("proxy.trustedrealms", remoteURL, realms)
}

// TrustedRedirectOrigins validates and normalizes the HTTPS origins a pull-through
// cache may follow redirects to even when they resolve to non-public addresses.
func TrustedRedirectOrigins(remoteURL string, redirects []string) (map[string]struct{}, error) {
	return trustedHTTPSOrigins("proxy.trustedredirects", remoteURL, redirects)
}

func trustedHTTPSOrigins(field, remoteURL string, entries []string) (map[string]struct{}, error) {
	if len(entries) == 0 {
		return nil, nil
	}
	upstream, err := url.Parse(remoteURL)
	if err != nil || upstream.Scheme != "https" || upstream.User != nil || CanonicalOrigin(upstream) == "" {
		return nil, fmt.Errorf("%s requires a valid HTTPS proxy.remoteurl", field)
	}
	origins := make(map[string]struct{}, len(entries))
	for i, raw := range entries {
		u, err := url.Parse(raw)
		origin := HTTPSOrigin(u)
		// url.Parse discards an empty fragment, so check the raw delimiters.
		if err != nil || origin == "" || strings.ContainsAny(raw, "?#") || (u.Path != "" && u.Path != "/") {
			return nil, fmt.Errorf("%s[%d] must be an exact HTTPS origin without userinfo, a path, query or fragment", field, i)
		}
		origins[origin] = struct{}{}
	}
	return origins, nil
}
