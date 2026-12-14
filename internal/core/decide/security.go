package decide

import (
	"context"
	"fmt"
	"net"
	"net/http"
	"net/netip"
	"net/url"
	"strings"
	"time"
)

// defaultHTTPTimeout is applied by NewSafeHTTPClient when the caller supplies
// neither a base client nor a timeout.
const defaultHTTPTimeout = 30 * time.Second

// metadataHostnames are cloud instance-metadata hostnames, which hand out
// credentials to anything that can reach them.
var metadataHostnames = map[string]bool{
	"metadata.google.internal": true,
	"metadata.goog":            true,
	"metadata":                 true,
}

// metadataAddrs are canonical cloud instance-metadata IP addresses (AWS IMDS
// IPv4/IPv6, ECS task metadata, Alibaba Cloud, and Oracle Cloud).
var metadataAddrs = map[netip.Addr]bool{
	netip.MustParseAddr("169.254.169.254"): true,
	netip.MustParseAddr("169.254.170.2"):   true,
	netip.MustParseAddr("100.100.100.200"): true,
	netip.MustParseAddr("192.0.0.192"):     true,
	netip.MustParseAddr("fd00:ec2::254"):   true,
}

func normalizeHost(host string) string {
	return strings.TrimSuffix(strings.ToLower(host), ".")
}

func isNumericLabel(s string) bool {
	if s == "" {
		return false
	}
	if strings.HasPrefix(s, "0x") {
		if len(s) == 2 {
			return false
		}
		for i := 2; i < len(s); i++ {
			c := s[i]
			if (c < '0' || c > '9') && (c < 'a' || c > 'f') {
				return false
			}
		}
		return true
	}
	for i := 0; i < len(s); i++ {
		if s[i] < '0' || s[i] > '9' {
			return false
		}
	}
	return true
}

// isNonCanonicalNumericHost reports whether every dot-separated label of host
// is numeric (decimal, octal, or 0x-prefixed hex). Callers only invoke this
// after netip.ParseAddr rejects host, so canonical IPv4 dotted quads are
// handled as IP literals while integer, shorthand, octal, and hex forms
// (e.g. 2852039166, 127.1, 0x7f000001, 0177.0.0.1) are refused.
func isNonCanonicalNumericHost(host string) bool {
	if host == "" {
		return false
	}
	for _, label := range strings.Split(host, ".") {
		if !isNumericLabel(label) {
			return false
		}
	}
	return true
}

func isLoopbackHost(host string) bool {
	if addr, err := netip.ParseAddr(host); err == nil {
		return addr.WithZone("").Unmap().IsLoopback()
	}
	return host == "localhost" || strings.HasSuffix(host, ".localhost")
}

func checkAddr(addr netip.Addr, allowLoopback bool) error {
	if !addr.IsValid() {
		return fmt.Errorf("%w: invalid address", ErrEndpointBlocked)
	}
	addr = addr.WithZone("").Unmap()
	if metadataAddrs[addr] {
		return fmt.Errorf("%w: %s is a cloud metadata host", ErrEndpointBlocked, addr)
	}
	switch {
	case addr.IsLoopback():
		if !allowLoopback {
			return fmt.Errorf("%w: loopback address %s", ErrEndpointBlocked, addr)
		}
	case addr.IsLinkLocalUnicast(), addr.IsLinkLocalMulticast(), addr.IsUnspecified(), addr.IsMulticast():
		return fmt.Errorf("%w: address %s", ErrEndpointBlocked, addr)
	}
	return nil
}

// ValidateEndpointURL parses a decision endpoint and refuses one a model
// must not be called at: not http(s), with credentials in the URL, a cloud
// metadata host, a non-canonical numeric host, or (as an IP literal)
// link-local, unspecified or multicast. Loopback is allowed only when
// allowLoopback is set, for a local model.
func ValidateEndpointURL(raw string, allowLoopback bool) (*url.URL, error) {
	u, err := url.Parse(strings.TrimSpace(raw))
	if err != nil {
		return nil, fmt.Errorf("%w: %v", ErrEndpointBlocked, err)
	}
	if u.Scheme != "http" && u.Scheme != "https" {
		return nil, fmt.Errorf("%w: scheme %q is not http or https", ErrEndpointBlocked, u.Scheme)
	}
	if u.User != nil {
		return nil, fmt.Errorf("%w: URL has embedded credentials", ErrEndpointBlocked)
	}
	rawHost := strings.ToLower(u.Hostname())
	if rawHost == "" {
		return nil, fmt.Errorf("%w: no host", ErrEndpointBlocked)
	}
	if strings.Contains(rawHost, "%") {
		return nil, fmt.Errorf("%w: host %q has a zone identifier", ErrEndpointBlocked, rawHost)
	}
	host := normalizeHost(rawHost)
	if host == "" || strings.HasPrefix(host, ".") || strings.HasSuffix(host, ".") || strings.Contains(host, "..") {
		return nil, fmt.Errorf("%w: invalid host %q", ErrEndpointBlocked, rawHost)
	}
	if metadataHostnames[host] {
		return nil, fmt.Errorf("%w: %s is a cloud metadata host", ErrEndpointBlocked, host)
	}
	if addr, err := netip.ParseAddr(host); err == nil {
		if err := checkAddr(addr, allowLoopback); err != nil {
			return nil, err
		}
	} else {
		if strings.Contains(host, ":") {
			return nil, fmt.Errorf("%w: invalid IPv6 host %q", ErrEndpointBlocked, rawHost)
		}
		if isNonCanonicalNumericHost(host) {
			return nil, fmt.Errorf("%w: non-canonical numeric host %q", ErrEndpointBlocked, rawHost)
		}
		if host == "localhost" || strings.HasSuffix(host, ".localhost") {
			if !allowLoopback {
				return nil, fmt.Errorf("%w: loopback host %s", ErrEndpointBlocked, host)
			}
		}
	}
	return u, nil
}

type ipResolver interface {
	LookupNetIP(ctx context.Context, network, host string) ([]netip.Addr, error)
}

func safeDialContext(resolver ipResolver, dialer *net.Dialer, allowLoopback, loopbackOnly bool) func(ctx context.Context, network, addr string) (net.Conn, error) {
	if dialer == nil {
		dialer = &net.Dialer{Timeout: 30 * time.Second, KeepAlive: 30 * time.Second}
	}
	return safeDialContextWith(resolver, dialer.DialContext, allowLoopback, loopbackOnly)
}

func safeDialContextWith(resolver ipResolver, dialFn func(context.Context, string, string) (net.Conn, error), allowLoopback, loopbackOnly bool) func(ctx context.Context, network, addr string) (net.Conn, error) {
	if resolver == nil {
		resolver = net.DefaultResolver
	}
	if dialFn == nil {
		dialFn = (&net.Dialer{Timeout: 30 * time.Second, KeepAlive: 30 * time.Second}).DialContext
	}
	return func(ctx context.Context, network, addr string) (net.Conn, error) {
		host, port, err := net.SplitHostPort(addr)
		if err != nil {
			return nil, fmt.Errorf("%w: invalid dial address %q: %v", ErrEndpointBlocked, addr, err)
		}
		rawHost := strings.ToLower(host)
		if rawHost == "" || strings.Contains(rawHost, "%") {
			return nil, fmt.Errorf("%w: invalid host %q", ErrEndpointBlocked, host)
		}
		norm := normalizeHost(rawHost)
		if norm == "" || strings.HasPrefix(norm, ".") || strings.HasSuffix(norm, ".") || strings.Contains(norm, "..") {
			return nil, fmt.Errorf("%w: invalid host %q", ErrEndpointBlocked, host)
		}
		if metadataHostnames[norm] {
			return nil, fmt.Errorf("%w: %s is a cloud metadata host", ErrEndpointBlocked, norm)
		}

		var ips []netip.Addr
		if ip, parseErr := netip.ParseAddr(norm); parseErr == nil {
			ips = []netip.Addr{ip}
		} else {
			if strings.Contains(norm, ":") {
				return nil, fmt.Errorf("%w: invalid IPv6 host %q", ErrEndpointBlocked, host)
			}
			if isNonCanonicalNumericHost(norm) {
				return nil, fmt.Errorf("%w: non-canonical numeric host %q", ErrEndpointBlocked, host)
			}
			ipNet := "ip"
			switch network {
			case "tcp4", "udp4":
				ipNet = "ip4"
			case "tcp6", "udp6":
				ipNet = "ip6"
			}
			resolved, lookupErr := resolver.LookupNetIP(ctx, ipNet, norm)
			if lookupErr != nil {
				return nil, lookupErr
			}
			if len(resolved) == 0 {
				return nil, fmt.Errorf("%w: host %q resolved to no addresses", ErrEndpointBlocked, host)
			}
			ips = resolved
		}

		validated := make([]netip.Addr, 0, len(ips))
		for _, ip := range ips {
			if err := checkAddr(ip, allowLoopback); err != nil {
				return nil, err
			}
			unmapped := ip.WithZone("").Unmap()
			if loopbackOnly && !unmapped.IsLoopback() {
				return nil, fmt.Errorf("%w: plaintext bearer endpoint %q resolved to non-loopback address %s", ErrEndpointBlocked, host, unmapped)
			}
			validated = append(validated, unmapped)
		}

		var lastErr error
		for _, ip := range validated {
			if err := ctx.Err(); err != nil {
				return nil, err
			}
			conn, dialErr := dialFn(ctx, network, net.JoinHostPort(ip.String(), port))
			if dialErr == nil {
				return conn, nil
			}
			lastErr = dialErr
		}
		return nil, lastErr
	}
}

func newSafeTransport(allowLoopback, loopbackOnly bool, resolver ipResolver) http.RoundTripper {
	var tr *http.Transport
	if dt, ok := http.DefaultTransport.(*http.Transport); ok {
		tr = dt.Clone()
	} else {
		tr = &http.Transport{
			ForceAttemptHTTP2:     true,
			MaxIdleConns:          100,
			IdleConnTimeout:       90 * time.Second,
			TLSHandshakeTimeout:   10 * time.Second,
			ExpectContinueTimeout: 1 * time.Second,
		}
	}
	tr.Proxy = nil
	if resolver == nil {
		resolver = net.DefaultResolver
	}
	dialer := &net.Dialer{
		Timeout:   30 * time.Second,
		KeepAlive: 30 * time.Second,
	}
	tr.DialContext = safeDialContext(resolver, dialer, allowLoopback, loopbackOnly)
	return tr
}

// NewSafeHTTPClient returns a client for one endpoint: it never follows a
// redirect (a 3xx is returned as the response, so a bearer token can't be
// walked to another host), clears any cookie jar, requires https whenever
// bearerToken is set for a non-loopback host, and sends bearerToken only
// to baseURL's own scheme and host. base is the caller's client, with its own
// egress guard and transport; nil clones http.DefaultTransport with Proxy
// cleared, sets a connect-time IP-validating DialContext, and sets a default
// timeout when timeout is 0. When base is non-nil, timeout 0 leaves base's
// timeout intact.
func NewSafeHTTPClient(base *http.Client, baseURL *url.URL, bearerToken string, allowLoopback bool, timeout time.Duration) (*http.Client, error) {
	loopbackOnly := false
	if bearerToken != "" && baseURL != nil && !strings.EqualFold(baseURL.Scheme, "https") {
		host := normalizeHost(baseURL.Hostname())
		if !isLoopbackHost(host) {
			return nil, fmt.Errorf("%w: bearer token requires https for non-loopback host %s", ErrEndpointBlocked, host)
		}
		if !allowLoopback {
			return nil, fmt.Errorf("%w: loopback host %s", ErrEndpointBlocked, host)
		}
		loopbackOnly = true
	}

	var rt http.RoundTripper
	c := http.Client{}
	if base != nil {
		c = *base
		if base.Transport != nil {
			if tr, ok := base.Transport.(*http.Transport); ok {
				cl := tr.Clone()
				cl.DialContext = safeDialContextWith(net.DefaultResolver, cl.DialContext, allowLoopback, loopbackOnly)
				rt = cl
			} else {
				rt = base.Transport
			}
		} else {
			rt = newSafeTransport(allowLoopback, loopbackOnly, net.DefaultResolver)
		}
	} else {
		rt = newSafeTransport(allowLoopback, loopbackOnly, net.DefaultResolver)
	}
	c.Jar = nil
	if timeout > 0 {
		c.Timeout = timeout
	} else if base == nil {
		c.Timeout = defaultHTTPTimeout
	}
	c.CheckRedirect = func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }
	c.Transport = &bearerTransport{next: rt, base: baseURL, token: bearerToken}
	return &c, nil
}

// bearerTransport adds the bearer token to requests for the endpoint's host
// and removes any Authorization from requests for another.
type bearerTransport struct {
	next  http.RoundTripper
	base  *url.URL
	token string
}

func (t *bearerTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	same := t.base != nil &&
		req.URL != nil &&
		strings.EqualFold(req.URL.Scheme, t.base.Scheme) &&
		strings.EqualFold(req.URL.Host, t.base.Host) &&
		(req.Host == "" || strings.EqualFold(req.Host, t.base.Host))
	if same && t.token != "" {
		if !strings.EqualFold(req.URL.Scheme, "https") && !isLoopbackHost(normalizeHost(req.URL.Hostname())) {
			return nil, fmt.Errorf("%w: bearer token requires https for non-loopback host %s", ErrEndpointBlocked, req.URL.Hostname())
		}
		req = req.Clone(req.Context())
		req.Header.Set("Authorization", "Bearer "+t.token)
	} else if !same && req.Header.Get("Authorization") != "" {
		req = req.Clone(req.Context())
		req.Header.Del("Authorization")
	}
	return t.next.RoundTrip(req)
}
