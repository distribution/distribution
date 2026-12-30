package proxy

import (
	"bufio"
	"cmp"
	"context"
	"crypto/tls"
	"crypto/x509"
	"encoding/base64"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/netip"
	"net/url"
	"os"
	"slices"
	"sync"
	"syscall"
	"time"

	"golang.org/x/net/proxy"

	"github.com/distribution/distribution/v3/configuration"
	"github.com/distribution/distribution/v3/internal/client/auth/challenge"
)

// Only the origins selected by the operator may use internal addresses.
type upstreamTransport struct {
	registryTransport
	trusted  map[string]struct{} // proxy.trustedredirects
	lookupIP func(context.Context, string, string) ([]netip.Addr, error)

	mu        sync.Mutex
	redirects map[string]redirectRoute // direct (empty key), HTTP_PROXY, HTTPS_PROXY
}

// registryTransport is also used for authentication, where the token service
// may have a different origin from the registry.
type registryTransport struct {
	origin      string
	base        http.RoundTripper
	registryTLS *http.Transport
}

func (t *registryTransport) RoundTrip(r *http.Request) (*http.Response, error) {
	return t.forOrigin(challenge.CanonicalOrigin(r.URL)).RoundTrip(r)
}

func (t *registryTransport) forOrigin(origin string) http.RoundTripper {
	if t.registryTLS != nil && origin != "" && origin == t.origin {
		return t.registryTLS
	}
	return t.base
}

const upstreamDialTimeout = 30 * time.Second

type redirectRoute struct {
	proxyURL  string
	transport *http.Transport
}

func newProxyTransport(cfg configuration.ProxyTLS, remoteURL *url.URL, redirects map[string]struct{}) (*upstreamTransport, error) {
	upstream := newUpstreamTransport(remoteURL, redirects, http.DefaultTransport)
	hasCert, hasKey := cfg.Certificate != "", cfg.Key != ""
	if hasCert != hasKey {
		return nil, errors.New("proxy.tls.certificate and proxy.tls.key must be provided together")
	}
	if !hasCert && len(cfg.RootCAs) == 0 && !cfg.InsecureSkipVerify {
		return upstream, nil
	}
	if remoteURL.Scheme != "https" || upstream.origin == "" {
		return nil, errors.New("proxy.tls requires a valid HTTPS proxy.remoteurl")
	}

	tlsConfig := &tls.Config{
		InsecureSkipVerify: cfg.InsecureSkipVerify,
	}
	if hasCert {
		cert, err := tls.LoadX509KeyPair(cfg.Certificate, cfg.Key)
		if err != nil {
			return nil, fmt.Errorf("load TLS key pair from %s and %s: %w", cfg.Certificate, cfg.Key, err)
		}
		tlsConfig.Certificates = []tls.Certificate{cert}
	}
	if len(cfg.RootCAs) > 0 {
		pool := x509.NewCertPool()
		for _, ca := range cfg.RootCAs {
			caPEM, err := os.ReadFile(ca)
			if err != nil {
				return nil, fmt.Errorf("reading root CA %s: %w", ca, err)
			}

			if !pool.AppendCertsFromPEM(caPEM) {
				return nil, fmt.Errorf("could not add CA to pool from %s", ca)
			}
		}
		tlsConfig.RootCAs = pool
	}

	base, ok := upstream.base.(*http.Transport)
	if !ok {
		return nil, fmt.Errorf("cannot configure proxy TLS on %T", upstream.base)
	}
	upstream.registryTLS = base.Clone()
	upstream.registryTLS.TLSClientConfig = tlsConfig
	return upstream, nil
}

func newUpstreamTransport(remote *url.URL, trusted map[string]struct{}, base http.RoundTripper) *upstreamTransport {
	return &upstreamTransport{
		registryTransport: registryTransport{origin: challenge.CanonicalOrigin(remote), base: base},
		trusted:           trusted,
		lookupIP:          net.DefaultResolver.LookupNetIP,
		redirects:         make(map[string]redirectRoute),
	}
}

func (t *upstreamTransport) RoundTrip(r *http.Request) (*http.Response, error) {
	tr, err := t.transportFor(r)
	if err != nil {
		if r.Body != nil {
			r.Body.Close()
		}
		return nil, err
	}
	return tr.RoundTrip(r)
}

func (t *upstreamTransport) transportFor(r *http.Request) (http.RoundTripper, error) {
	origin := challenge.CanonicalOrigin(r.URL)
	// Listed redirects may use private addresses. Only the registry gets proxy.tls.
	if _, trusted := t.trusted[origin]; origin != "" && (origin == t.origin || trusted) {
		return t.forOrigin(origin), nil
	}
	base, ok := t.base.(*http.Transport)
	if !ok || origin == "" {
		return nil, errors.New("cannot verify upstream redirect destination")
	}
	var forward *url.URL
	if base.Proxy != nil {
		var err error
		forward, err = base.Proxy(r)
		if err != nil {
			return nil, err
		}
	}

	var route, proxyURL string
	if forward != nil {
		if forward.Hostname() == "" {
			return nil, errors.New("missing forward proxy hostname")
		}
		route, proxyURL = r.URL.Scheme, forward.String()
	}
	t.mu.Lock()
	defer t.mu.Unlock()
	if pool, ok := t.redirects[route]; ok {
		if pool.proxyURL == proxyURL {
			return pool.transport, nil
		}
		pool.transport.CloseIdleConnections()
	}
	tr := base.Clone()
	if len(tr.TLSNextProto) != 0 || tr.DialTLSContext != nil || tr.DialTLS != nil { //nolint:staticcheck // The legacy TLS dialer can also bypass the address check.
		return nil, errors.New("cannot verify upstream redirects with a custom TLS transport")
	}
	if tr.TLSClientConfig != nil {
		// Use the redirect hostname and let net/http advertise its enabled protocols.
		tr.TLSClientConfig.ServerName = ""
		tr.TLSClientConfig.NextProtos = nil
	}
	tr.Proxy = nil
	tr.DialContext = dialPublic
	if forward != nil {
		proxyURL := *forward // The connection pool owns its proxy settings.
		tr.DialContext = func(ctx context.Context, network, address string) (net.Conn, error) {
			return t.dialViaProxy(ctx, network, address, &proxyURL, base)
		}
	}
	t.redirects[route] = redirectRoute{proxyURL, tr}
	return tr, nil
}

func (t *upstreamTransport) CloseIdleConnections() {
	if t.registryTLS != nil {
		t.registryTLS.CloseIdleConnections()
	}
	t.mu.Lock()
	defer t.mu.Unlock()
	for _, route := range t.redirects {
		route.transport.CloseIdleConnections()
	}
	clear(t.redirects)
}

var (
	errNoPublicAddress = errors.New("refusing non-public upstream redirect destination")
	nat64              = netip.MustParsePrefix("64:ff9b::/96")
	globalIPv6         = netip.MustParsePrefix("2000::/3")
)

// Exclude special-purpose ranges within global unicast, including protocol
// anycast addresses that may reach services on the local network.
// https://www.iana.org/assignments/iana-ipv4-special-registry/
// https://www.iana.org/assignments/iana-ipv6-special-registry/
var specialPurposePrefixes = [...]netip.Prefix{
	netip.MustParsePrefix("0.0.0.0/8"),
	netip.MustParsePrefix("100.64.0.0/10"),
	netip.MustParsePrefix("192.0.0.0/24"),
	netip.MustParsePrefix("192.0.2.0/24"),
	netip.MustParsePrefix("192.88.99.0/24"),
	netip.MustParsePrefix("198.18.0.0/15"),
	netip.MustParsePrefix("198.51.100.0/24"),
	netip.MustParsePrefix("203.0.113.0/24"),
	netip.MustParsePrefix("240.0.0.0/4"),
	netip.MustParsePrefix("2001::/23"),
	netip.MustParsePrefix("2001:db8::/32"),
	netip.MustParsePrefix("2002::/16"),
	netip.MustParsePrefix("3fff::/20"),
}

func publicAddress(ip netip.Addr) bool {
	if ip.Zone() != "" {
		return false
	}
	if nat64.Contains(ip) {
		// The well-known NAT64 prefix routes to the embedded IPv4 address.
		bytes := ip.As16()
		ip = netip.AddrFrom4([4]byte(bytes[12:]))
	}
	ip = ip.Unmap()
	if ip.Is4() {
		if !ip.IsGlobalUnicast() || ip.IsPrivate() {
			return false
		}
	} else if !globalIPv6.Contains(ip) {
		return false
	}
	for _, prefix := range specialPurposePrefixes {
		if prefix.Contains(ip) {
			return false
		}
	}
	return true
}

func dialPublic(ctx context.Context, network, address string) (net.Conn, error) {
	// Control checks each resolved socket address, including IPv4/IPv6 fallback.
	d := net.Dialer{Timeout: upstreamDialTimeout, Control: func(_, address string, _ syscall.RawConn) error {
		target, _ := netip.ParseAddrPort(address)
		if !publicAddress(target.Addr()) {
			return errNoPublicAddress
		}
		return nil
	}}
	conn, err := d.DialContext(ctx, network, address)
	if errors.Is(err, errNoPublicAddress) {
		return nil, errNoPublicAddress // The wrapped dial error exposes the resolved address.
	}
	return conn, err
}

func (t *upstreamTransport) dialViaProxy(ctx context.Context, network, address string, forward *url.URL, base *http.Transport) (net.Conn, error) {
	host, port, err := net.SplitHostPort(address)
	if err != nil {
		return nil, err
	}
	ctx, cancel := context.WithTimeout(ctx, upstreamDialTimeout)
	defer cancel()
	ips, err := t.lookupIP(ctx, "ip", host)
	if err != nil {
		return nil, err
	}
	ips = slices.DeleteFunc(ips, func(ip netip.Addr) bool { return !publicAddress(ip) })
	if len(ips) == 0 {
		return nil, errNoPublicAddress
	}
	// Give each remaining public address a share of the dial budget. The proxy
	// connects to the numeric address, so it cannot resolve a different one.
	deadline, _ := ctx.Deadline()
	for i, ip := range ips {
		target := net.JoinHostPort(ip.Unmap().String(), port)
		attempt, cancelAttempt := context.WithTimeout(ctx, time.Until(deadline)/time.Duration(len(ips)-i))
		var conn net.Conn
		conn, err = dialForwardProxy(attempt, network, target, forward, base)
		cancelAttempt()
		if err == nil {
			return conn, nil
		}
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
	}
	return nil, err
}

// forwardProxyDialer adapts the operator's TCP dialer for the SOCKS client.
type forwardProxyDialer func(context.Context, string, string) (net.Conn, error)

func (d forwardProxyDialer) Dial(network, addr string) (net.Conn, error) {
	return d(context.Background(), network, addr)
}

func (d forwardProxyDialer) DialContext(ctx context.Context, network, addr string) (net.Conn, error) {
	return d(ctx, network, addr)
}

// Tunnel to the checked IP while net/http retains the original Host and TLS name.
func dialForwardProxy(ctx context.Context, network, target string, forward *url.URL, base *http.Transport) (tunnel net.Conn, err error) {
	dial := forwardProxyDialer(base.DialContext)
	if dial == nil {
		dial = (&net.Dialer{}).DialContext
	}
	var port string
	switch forward.Scheme {
	case "socks5", "socks5h":
		d, err := proxy.FromURL(forward, dial)
		if err != nil {
			return nil, err
		}
		return d.(proxy.ContextDialer).DialContext(ctx, network, target)
	case "", "http":
		port = cmp.Or(forward.Port(), "80")
	case "https":
		port = cmp.Or(forward.Port(), "443")
	default:
		return nil, errors.New("unsupported forward proxy scheme")
	}

	header := base.ProxyConnectHeader
	if base.GetProxyConnectHeader != nil {
		header, err = base.GetProxyConnectHeader(ctx, forward, target)
		if err != nil {
			return nil, err
		}
	}
	if user := forward.User; user != nil {
		password, _ := user.Password()
		header = header.Clone()
		if header == nil {
			header = make(http.Header)
		}
		header.Set("Proxy-Authorization", "Basic "+base64.StdEncoding.EncodeToString([]byte(user.Username()+":"+password)))
	}
	req := &http.Request{Method: http.MethodConnect, URL: &url.URL{Opaque: target}, Host: target, Header: header}
	conn, err := dial(ctx, network, net.JoinHostPort(forward.Hostname(), port))
	if err != nil {
		return nil, err
	}
	if forward.Scheme == "https" {
		config := base.TLSClientConfig.Clone()
		if config == nil {
			config = &tls.Config{}
		}
		config.ServerName = forward.Hostname()
		config.NextProtos = []string{"http/1.1"}
		secured := tls.Client(conn, config)
		if err := secured.HandshakeContext(ctx); err != nil {
			conn.Close()
			return nil, err
		}
		conn = secured
	}
	stop := context.AfterFunc(ctx, func() { conn.Close() })
	defer func() {
		stop()
		if err == nil {
			err = ctx.Err()
		}
		if err != nil {
			conn.Close()
			tunnel = nil
		}
	}()
	if err := req.Write(conn); err != nil {
		return nil, err
	}
	// Bound the CONNECT response headers independently of the tunneled body.
	r := bufio.NewReader(io.LimitReader(conn, 1<<20))
	resp, err := http.ReadResponse(r, req) //nolint:bodyclose // The caller owns the tunnel on success. Errors close the connection.
	if err != nil {
		return nil, err
	}
	if base.OnProxyConnectResponse != nil {
		if err := base.OnProxyConnectResponse(ctx, forward, req, resp); err != nil {
			return nil, err
		}
	}
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("forward proxy CONNECT returned %d", resp.StatusCode)
	}
	if n := r.Buffered(); n > 0 {
		return &bufferedProxyConn{Conn: conn, reader: io.MultiReader(io.LimitReader(r, int64(n)), conn)}, nil
	}
	return conn, nil
}

type bufferedProxyConn struct {
	net.Conn
	reader io.Reader
}

func (c *bufferedProxyConn) Read(p []byte) (int, error) { return c.reader.Read(p) }
