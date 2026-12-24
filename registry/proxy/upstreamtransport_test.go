package proxy

import (
	"bufio"
	"cmp"
	"context"
	"crypto/tls"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"net/url"
	"testing"
)

func TestPublicAddress(t *testing.T) {
	for _, address := range []string{
		"0.0.0.0", "0.0.0.1", "127.0.0.1", "10.1.2.3", "172.16.0.1", "192.168.1.1",
		"100.64.0.1", "169.254.1.1", "224.0.0.1", "::", "::1", "fd00::1", "fe80::1%en0",
		"ff02::1", "::ffff:127.0.0.1", "64:ff9b::a00:1", "fec0::1", "64:ff9b:1::1",
		"2001::1", "2002::1", "2606:4700:4700::1111%en0", "::ffff:8.8.8.8%en0",
		"192.0.0.8", "198.19.255.255", "240.0.0.1", "::ffff:192.0.2.1", "64:ff9b::198.18.0.1",
		"2001:1::4", "2001:2::1", "2001:db8::1", "3fff:fff::1",
		"192.0.0.9", "64:ff9b::192.0.0.10", "2001:1::3", "2001:4:112::1", "2001:3f::1",
	} {
		if publicAddress(netip.MustParseAddr(address)) {
			t.Errorf("accepted restricted address %s", address)
		}
	}
	for _, address := range []string{
		"8.8.8.8", "2606:4700:4700::1111", "::ffff:8.8.8.8", "64:ff9b::808:808",
	} {
		if !publicAddress(netip.MustParseAddr(address)) {
			t.Errorf("rejected public address %s", address)
		}
	}
}

func TestUpstreamTransportTrustsOnlyConfiguredOrigin(t *testing.T) {
	remote := parseTestURL(t, "https://127.0.0.1:5000")
	base := &http.Transport{DialContext: func(context.Context, string, string) (net.Conn, error) {
		return nil, errors.New("unexpected dial through the configured transport")
	}}
	tr := newUpstreamTransport(remote, nil, base)
	defer tr.CloseIdleConnections()
	client := &http.Client{Transport: tr}
	for _, target := range []string{
		"https://127.0.0.2:5000/v2/",
		"https://127.0.0.1:5001/v2/",
		"http://127.0.0.1:5000/v2/",
	} {
		resp, err := client.Head(target)
		if resp != nil {
			resp.Body.Close()
		}
		var urlErr *url.Error
		if !errors.As(err, &urlErr) || urlErr.Err != errNoPublicAddress {
			t.Errorf("HEAD %s: got %v, want a policy error without the resolved address", target, err)
		}
	}
}

func TestUpstreamTransportTrustsListedRedirectOrigins(t *testing.T) {
	remote := parseTestURL(t, "https://127.0.0.1:5000")
	errConfigured := errors.New("dialed through the configured transport")
	base := &http.Transport{DialContext: func(context.Context, string, string) (net.Conn, error) {
		return nil, errConfigured
	}}
	trusted := map[string]struct{}{"https://127.0.0.2:5000": {}}
	tr := newUpstreamTransport(remote, trusted, base)
	defer tr.CloseIdleConnections()
	client := &http.Client{Transport: tr}
	for target, want := range map[string]error{
		"https://127.0.0.2:5000/v2/": errConfigured,
		"https://127.0.0.2:5001/v2/": errNoPublicAddress,
		"http://127.0.0.2:5000/v2/":  errNoPublicAddress,
		"https://127.0.0.3:5000/v2/": errNoPublicAddress,
	} {
		resp, err := client.Head(target)
		if resp != nil {
			resp.Body.Close()
		}
		if !errors.Is(err, want) {
			t.Errorf("HEAD %s: got %v, want %v", target, err, want)
		}
	}
}

func TestForwardProxyRejectsInternalDNS(t *testing.T) {
	tr := upstreamTransport{lookupIP: func(context.Context, string, string) ([]netip.Addr, error) {
		return []netip.Addr{netip.MustParseAddr("10.1.2.3"), netip.MustParseAddr("fd00::1")}, nil
	}}
	_, err := tr.dialViaProxy(t.Context(), "tcp", "cdn.invalid:443", parseTestURL(t, "http://forward.invalid"), &http.Transport{})
	if !errors.Is(err, errNoPublicAddress) {
		t.Fatalf("dial error = %v, want %v", err, errNoPublicAddress)
	}
}

func TestSOCKS5hRedirectUsesResolvedIP(t *testing.T) {
	client, conn := net.Pipe()
	defer conn.Close()
	base := &http.Transport{DialContext: func(context.Context, string, string) (net.Conn, error) { return client, nil }}
	forward := parseTestURL(t, "socks5h://127.0.0.1:0")
	tr := upstreamTransport{lookupIP: func(context.Context, string, string) ([]netip.Addr, error) {
		return []netip.Addr{netip.MustParseAddr("8.8.8.8")}, nil
	}}
	dialErr := make(chan error, 1)
	go func() {
		defer client.Close()
		_, err := tr.dialViaProxy(t.Context(), "tcp", "cdn.invalid:443", forward, base)
		dialErr <- err
	}()
	// Select no authentication, then read the SOCKS5 CONNECT address and port.
	if _, err := io.CopyN(io.Discard, conn, 3); err != nil {
		t.Fatal(err)
	}
	if _, err := conn.Write([]byte{5, 0}); err != nil {
		t.Fatal(err)
	}
	var request [10]byte
	if _, err := io.ReadFull(conn, request[:]); err != nil {
		t.Fatal(err)
	}
	if want := [10]byte{5, 1, 0, 1, 8, 8, 8, 8, 0x01, 0xbb}; request != want {
		t.Fatalf("SOCKS5 CONNECT = %x, want IPv4 address 8.8.8.8:443 (%x)", request, want)
	}
	reply := [10]byte{5, 0, 0, 1} // Acknowledge the tunnel locally without forwarding.
	if _, err := conn.Write(reply[:]); err != nil {
		t.Fatal(err)
	}
	if err := <-dialErr; err != nil {
		t.Fatal(err)
	}
}

// The forward proxy terminates the tunnel in the test. It never dials the
// numeric destination. The inner HTTP request must retain the CDN hostname.
func TestForwardProxyConnectsToCheckedIP(t *testing.T) {
	cert := httptest.NewTLSServer(http.NotFoundHandler())
	defer cert.Close()
	for _, tc := range []struct{ proxyScheme, proxyPort, scheme, port string }{
		{"", "80", "http", "80"}, {"http", "80", "https", "443"},
		{"https", "443", "http", "80"}, {"https", "443", "https", "443"},
	} {
		t.Run(cmp.Or(tc.proxyScheme, "implicit-http")+"-to-"+tc.scheme, func(t *testing.T) {
			forward := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.Method == http.MethodConnect && r.Host == "8.8.4.4:"+tc.port {
					w.WriteHeader(http.StatusBadGateway)
					return
				}
				if r.Method != http.MethodConnect || r.Host != "8.8.8.8:"+tc.port {
					t.Errorf("unexpected forward proxy request %s %s", r.Method, r.Host)
					w.WriteHeader(http.StatusBadRequest)
					return
				}
				if r.Header.Get("Proxy-Authorization") != "Basic dTpw" {
					t.Error("incorrect CONNECT credentials")
				}
				conn, _, err := w.(http.Hijacker).Hijack()
				if err != nil {
					t.Error(err)
					return
				}
				defer conn.Close()
				if _, err := io.WriteString(conn, "HTTP/1.1 200 Connection Established\r\n\r\n"); err != nil {
					t.Error(err)
					return
				}
				if tc.scheme == "https" {
					conn = tls.Server(conn, cert.TLS)
				}
				inner, err := http.ReadRequest(bufio.NewReader(conn))
				if err != nil {
					t.Error(err)
					return
				}
				if inner.Host != "example.com" || inner.URL.RequestURI() != "/blob?sig=test" || inner.Header.Get("Proxy-Authorization") != "" {
					t.Errorf("unexpected tunneled request %s %s", inner.Host, inner.URL)
				}
				fmt.Fprint(conn, "HTTP/1.1 200 OK\r\nContent-Length: 2\r\nConnection: close\r\n\r\nok")
			}))
			if tc.proxyScheme == "https" {
				forward.StartTLS()
			} else {
				forward.Start()
			}
			defer forward.Close()

			proxyURL := &url.URL{Scheme: tc.proxyScheme, Host: "127.0.0.1", User: url.UserPassword("u", "p")}
			base := cert.Client().Transport.(*http.Transport).Clone()
			base.TLSClientConfig.ServerName = "registry.internal"
			base.DialContext = func(ctx context.Context, network, addr string) (net.Conn, error) {
				if addr != net.JoinHostPort(proxyURL.Host, tc.proxyPort) {
					return nil, fmt.Errorf("unexpected dial address %q", addr)
				}
				return (&net.Dialer{}).DialContext(ctx, network, forward.Listener.Addr().String())
			}
			base.Proxy = http.ProxyURL(proxyURL)
			tr := newUpstreamTransport(parseTestURL(t, "https://registry.invalid"), nil, base)
			defer tr.CloseIdleConnections()
			tr.lookupIP = func(_ context.Context, _, host string) ([]netip.Addr, error) {
				if host != "example.com" {
					return nil, fmt.Errorf("unexpected lookup for %s", host)
				}
				return []netip.Addr{netip.MustParseAddr("10.0.0.1"), netip.MustParseAddr("8.8.4.4"), netip.MustParseAddr("8.8.8.8")}, nil
			}
			client := &http.Client{Transport: tr}
			resp, err := client.Get(tc.scheme + "://example.com/blob?sig=test")
			if err != nil {
				t.Fatal(err)
			}
			defer resp.Body.Close()
			body, err := io.ReadAll(resp.Body)
			if err != nil || string(body) != "ok" {
				t.Fatalf("reading tunneled response returned %q, %v", body, err)
			}
		})
	}
}
