package middleware

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/netip"
	"strings"
	"sync"
	"time"

	"github.com/distribution/distribution/v3/internal/dcontext"
	"github.com/distribution/distribution/v3/internal/requestutil"
)

const (
	// ipRangesURL is the URL to get definition of AWS IPs
	defaultIPRangesURL = "https://ip-ranges.amazonaws.com/ip-ranges.json"
	// updateFrequency tells how frequently AWS IPs need to be updated
	defaultUpdateFrequency = time.Hour * 12
)

// newAWSIPs returns a New awsIP object.
// If awsRegion is `nil`, it accepts any region. Otherwise, it only allow the regions specified
func newAWSIPs(ctx context.Context, host string, updateFrequency time.Duration, awsRegion []string) (*awsIPs, error) {
	ips := &awsIPs{
		host:            host,
		updateFrequency: updateFrequency,
		awsRegion:       awsRegion,
		updaterStopChan: make(chan bool),
	}
	if err := ips.tryUpdate(ctx); err != nil {
		if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
			return nil, err
		}
		dcontext.GetLogger(ctx).WithError(err).Warn("failed to update AWS IP")
	}
	go ips.updater()
	return ips, nil
}

// awsIPs tracks a list of AWS ips, filtered by awsRegion
type awsIPs struct {
	host            string
	updateFrequency time.Duration
	ipv4            []net.IPNet
	ipv6            []net.IPNet
	mutex           sync.RWMutex
	awsRegion       []string
	updaterStopChan chan bool
	initialized     bool
}

type awsIPResponse struct {
	Prefixes   []prefixEntry `json:"prefixes"`
	V6Prefixes []prefixEntry `json:"ipv6_prefixes"`
}

type prefixEntry struct {
	IPV4Prefix string `json:"ip_prefix"`
	IPV6Prefix string `json:"ipv6_prefix"`
	Region     string `json:"region"`
	Service    string `json:"service"`
}

func fetchAWSIPs(ctx context.Context, url string) (awsIPResponse, error) {
	var response awsIPResponse
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
	if err != nil {
		return response, err
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		return response, err
	}
	defer resp.Body.Close()

	if resp.StatusCode != 200 {
		body, _ := io.ReadAll(resp.Body)
		return response, fmt.Errorf("failed to fetch network data. response = %s", body)
	}
	decoder := json.NewDecoder(resp.Body)
	err = decoder.Decode(&response)
	if err != nil {
		return response, err
	}
	return response, nil
}

// tryUpdate attempts to download the new set of ip addresses.
// tryUpdate must be thread safe with contains
func (s *awsIPs) tryUpdate(ctx context.Context) error {
	response, err := fetchAWSIPs(ctx, s.host)
	if err != nil {
		return err
	}

	var ipv4 []net.IPNet
	var ipv6 []net.IPNet

	processAddress := func(output *[]net.IPNet, prefix string, region string) {
		regionAllowed := false
		if len(s.awsRegion) > 0 {
			for _, ar := range s.awsRegion {
				if strings.EqualFold(region, ar) {
					regionAllowed = true
					break
				}
			}
		} else {
			regionAllowed = true
		}

		_, network, err := net.ParseCIDR(prefix)
		if err != nil {
			dcontext.GetLoggerWithFields(dcontext.Background(), map[any]any{
				"cidr": prefix,
			}).Error("unparseable cidr")
			return
		}
		if regionAllowed {
			*output = append(*output, *network)
		}
	}

	for _, prefix := range response.Prefixes {
		processAddress(&ipv4, prefix.IPV4Prefix, prefix.Region)
	}
	for _, prefix := range response.V6Prefixes {
		processAddress(&ipv6, prefix.IPV6Prefix, prefix.Region)
	}
	s.mutex.Lock()
	defer s.mutex.Unlock()
	// Update each attr of awsips atomically.
	s.ipv4 = ipv4
	s.ipv6 = ipv6
	s.initialized = true
	return nil
}

// This function is meant to be run in a background goroutine.
// It will periodically update the ips from aws.
func (s *awsIPs) updater() {
	ctx := context.TODO()
	defer close(s.updaterStopChan)
	for {
		time.Sleep(s.updateFrequency)
		select {
		case <-s.updaterStopChan:
			dcontext.GetLogger(ctx).Info("aws ip updater received stop signal")
			return
		default:
			err := s.tryUpdate(ctx)
			if err != nil {
				dcontext.GetLogger(ctx).WithError(err).Error("git  AWS IP")
			}
		}
	}
}

// getCandidateNetworks returns either the ipv4 or ipv6 networks
// that were last read from aws. The networks returned
// have the same type as the ip address provided.
func (s *awsIPs) getCandidateNetworks(ip net.IP) []net.IPNet {
	s.mutex.RLock()
	defer s.mutex.RUnlock()
	if ip.To4() != nil {
		return s.ipv4
	} else if ip.To16() != nil {
		return s.ipv6
	} else {
		dcontext.GetLoggerWithFields(dcontext.Background(), map[any]any{
			"ip": ip,
		}).Error("unknown ip address format")
		// assume mismatch, pass through cloudfront
		return nil
	}
}

// Contains determines whether the host is within aws.
func (s *awsIPs) contains(ip net.IP) bool {
	networks := s.getCandidateNetworks(ip)
	for _, network := range networks {
		if network.Contains(ip) {
			return true
		}
	}
	return false
}

func parseTrustedProxyEntry(entry string) (netip.Prefix, error) {
	s := strings.TrimSpace(entry)
	if s == "" {
		return netip.Prefix{}, fmt.Errorf("empty trusted proxy entry")
	}
	if prefix, err := netip.ParsePrefix(s); err == nil {
		if prefix.Addr().Is4In6() && prefix.Bits() >= 96 {
			return netip.PrefixFrom(prefix.Addr().Unmap(), prefix.Bits()-96).Masked(), nil
		}
		return prefix.Masked(), nil
	}
	if addr, err := netip.ParseAddr(s); err == nil && addr.Zone() == "" {
		addr = addr.Unmap()
		return netip.PrefixFrom(addr, addr.BitLen()), nil
	}
	return netip.Prefix{}, fmt.Errorf("invalid trusted proxy IP or CIDR %q", s)
}

func parseTrustedProxies(raw any) ([]netip.Prefix, error) {
	if raw == nil {
		return nil, nil
	}

	var entries []string
	switch v := raw.(type) {
	case string:
		if strings.TrimSpace(v) == "" {
			return nil, nil
		}
		for part := range strings.SplitSeq(v, ",") {
			entries = append(entries, part)
		}
	case []string:
		entries = v
	case []any:
		entries = make([]string, 0, len(v))
		for _, elem := range v {
			s, ok := elem.(string)
			if !ok {
				return nil, fmt.Errorf("trustedproxies entries must be strings")
			}
			entries = append(entries, s)
		}
	default:
		return nil, fmt.Errorf("trustedproxies must be a list or comma-separated string of IP addresses or CIDRs")
	}

	prefixes := make([]netip.Prefix, 0, len(entries))
	for _, entry := range entries {
		prefix, err := parseTrustedProxyEntry(entry)
		if err != nil {
			return nil, err
		}
		prefixes = append(prefixes, prefix)
	}
	return prefixes, nil
}

func isTrustedProxy(addr netip.Addr, trustedProxies []netip.Prefix) bool {
	for _, prefix := range trustedProxies {
		if prefix.Contains(addr) {
			return true
		}
	}
	return false
}

func parseRemoteAddr(remoteAddr string) (netip.Addr, error) {
	host := remoteAddr
	if h, _, err := net.SplitHostPort(remoteAddr); err == nil {
		host = h
	}
	addr, err := netip.ParseAddr(host)
	if err != nil || addr.Zone() != "" {
		return netip.Addr{}, fmt.Errorf("invalid ip address from requester: %s", remoteAddr)
	}
	return addr.Unmap(), nil
}

// parseIPFromRequest extracts the client IP address from the request.
// By default it uses the direct peer address (request.RemoteAddr) and ignores
// forwarding headers. When trustedProxies is configured and the peer matches,
// it walks X-Forwarded-For from right to left and returns the first IP outside
// trustedProxies. If no X-Forwarded-For header is present, the trusted peer
// address itself is returned; if every hop in X-Forwarded-For matches
// trustedProxies, the leftmost hop is returned.
func parseIPFromRequest(request *http.Request, trustedProxies []netip.Prefix) (net.IP, error) {
	peerAddr, err := parseRemoteAddr(request.RemoteAddr)
	if err != nil {
		return nil, err
	}

	if !isTrustedProxy(peerAddr, trustedProxies) {
		return net.IP(peerAddr.AsSlice()), nil
	}

	xffValues := request.Header.Values("X-Forwarded-For")
	if len(xffValues) == 0 {
		// A trusted peer sent no X-Forwarded-For header (for example, a direct
		// request from the proxy host or a proxy that omits the header). Fall back
		// to the peer address rather than reading X-Real-Ip: private/VPC proxies
		// will not match AWS public ranges and will safely route through
		// CloudFront, whereas a public AWS peer in trustedProxies is evaluated on
		// its own IP.
		return net.IP(peerAddr.AsSlice()), nil
	}

	var hops []string
	for _, v := range xffValues {
		for part := range strings.SplitSeq(v, ",") {
			hops = append(hops, strings.TrimSpace(part))
		}
	}

	var clientAddr netip.Addr
	for i := len(hops) - 1; i >= 0; i-- {
		addr, err := netip.ParseAddr(hops[i])
		if err != nil || addr.Zone() != "" {
			return nil, fmt.Errorf("invalid X-Forwarded-For ip address: %q", hops[i])
		}
		addr = addr.Unmap()
		clientAddr = addr
		if !isTrustedProxy(addr, trustedProxies) {
			return net.IP(addr.AsSlice()), nil
		}
	}

	// Every hop in X-Forwarded-For matched trustedProxies (for example, an
	// internal client inside the trusted CIDR or an overly broad range like
	// 0.0.0.0/0). Return the leftmost hop as the earliest known address in the
	// trusted chain.
	return net.IP(clientAddr.AsSlice()), nil
}

// eligibleForS3 checks if a request is eligible for using S3 directly.
// Returns true only when the client IP belongs to an allowed AWS range.
func eligibleForS3(request *http.Request, awsIPs *awsIPs, trustedProxies []netip.Prefix) bool {
	if awsIPs != nil && awsIPs.initialized {
		if addr, err := parseIPFromRequest(request, trustedProxies); err == nil {
			loggerField := map[any]any{
				"user-client": requestutil.TruncateLogField(request.UserAgent()),
				"ip":          addr.String(),
			}
			if awsIPs.contains(addr) {
				dcontext.GetLoggerWithFields(request.Context(), loggerField).Info("request from the allowed AWS region, skipping CloudFront")
				return true
			}
			dcontext.GetLoggerWithFields(request.Context(), loggerField).Warn("request not from the allowed AWS region, fallback to CloudFront")
		} else {
			dcontext.GetLogger(request.Context()).WithError(err).Warn("failed to parse ip address from context, fallback to CloudFront")
		}
	}
	return false
}
