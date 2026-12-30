package egress

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"mime"
	"net"
	"net/http"
	"net/netip"
	"net/url"
	"path"
	"strings"
	"syscall"
	"time"
	"unicode"
	"unicode/utf8"

	"git.jmann.me/claude/waypoint/internal/tracing"
)

const (
	// MaxCheckReportBytes bounds how much of an external check report Waypoint
	// reads into memory (1 MiB).
	MaxCheckReportBytes = 1 << 20
	checkReportTimeout  = 10 * time.Second
)

var (
	// ErrReportUntrusted is returned when a check URL does not match any
	// explicitly configured trusted report prefix.
	ErrReportUntrusted = errors.New("check report URL is not on a trusted host")
	// ErrReportRedirect is returned when a check report server answers with a
	// 3xx redirect (redirects are never followed).
	ErrReportRedirect = errors.New("the check report server redirected")
	// ErrReportContentType is returned when a check report server answers with
	// a non-text/markdown Content-Type or binary body.
	ErrReportContentType = errors.New("the check report is not plain text or markdown")
)

// reportMetadataHostnames are cloud instance-metadata hostnames that must never
// be configured or fetched as check-report endpoints.
var reportMetadataHostnames = map[string]bool{
	"metadata.google.internal": true,
	"metadata.goog":            true,
	"metadata":                 true,
}

// reportMetadataAddrs are canonical cloud instance-metadata IPs (AWS IMDS
// IPv4/IPv6, ECS task metadata, Alibaba Cloud, Oracle Cloud).
var reportMetadataAddrs = map[netip.Addr]bool{
	netip.MustParseAddr("169.254.169.254"): true,
	netip.MustParseAddr("169.254.170.2"):   true,
	netip.MustParseAddr("100.100.100.200"): true,
	netip.MustParseAddr("192.0.0.192"):     true,
	netip.MustParseAddr("fd00:ec2::254"):   true,
}

type checkReportPrefix struct {
	canonical     string
	scheme        string
	host          string // lowercase hostname without brackets or trailing dot
	port          string // canonical port ("80", "443", or explicit)
	pathPrefix    string // "" for whole origin, else cleaned "/reports" (no trailing slash)
	literalIP     bool
	allowLoopback bool
}

// ParseCheckReportURLs parses WAYPOINT_CHECK_REPORT_URLS: a comma-separated
// list of trusted http(s) origins or path prefixes (for example,
// "http://10.2.0.246:15380/reports/" or "https://checks.example.com"). Empty
// input returns nil, nil.
func ParseCheckReportURLs(raw string) ([]string, error) {
	if strings.TrimSpace(raw) == "" {
		return nil, nil
	}
	var out []string
	seen := map[string]bool{}
	for _, part := range strings.Split(raw, ",") {
		part = strings.TrimSpace(part)
		if part == "" {
			continue
		}
		p, err := parseCheckReportPrefix(part)
		if err != nil {
			return nil, err
		}
		if !seen[p.canonical] {
			seen[p.canonical] = true
			out = append(out, p.canonical)
		}
	}
	return out, nil
}

func parseCheckReportPrefix(raw string) (checkReportPrefix, error) {
	u, host, port, isIP, isLoopback, err := parseCheckReportEndpoint(raw, true)
	if err != nil {
		return checkReportPrefix{}, err
	}
	cleanPath, err := cleanCheckReportPath(u)
	if err != nil {
		return checkReportPrefix{}, err
	}
	if cleanPath == "/" {
		cleanPath = ""
	}
	canonicalHost := net.JoinHostPort(host, port)
	if (u.Scheme == "http" && port == "80") || (u.Scheme == "https" && port == "443") {
		if isIP && strings.Contains(host, ":") {
			canonicalHost = "[" + host + "]"
		} else {
			canonicalHost = host
		}
	}
	canonical := u.Scheme + "://" + canonicalHost + cleanPath
	return checkReportPrefix{
		canonical:     canonical,
		scheme:        u.Scheme,
		host:          host,
		port:          port,
		pathPrefix:    cleanPath,
		literalIP:     isIP,
		allowLoopback: isLoopback,
	}, nil
}

func parseCheckReportEndpoint(raw string, isPrefix bool) (u *url.URL, host, port string, isIP, isLoopback bool, err error) {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return nil, "", "", false, false, errors.New("empty URL")
	}
	if strings.IndexFunc(raw, unicode.IsControl) >= 0 {
		return nil, "", "", false, false, errors.New("URL contains control characters")
	}
	u, err = url.Parse(raw)
	if err != nil {
		// Do not echo raw url.Parse errors, which contain the input URL and
		// may include embedded credentials.
		return nil, "", "", false, false, errors.New("invalid URL")
	}
	u.Scheme = strings.ToLower(u.Scheme)
	if u.Scheme != "http" && u.Scheme != "https" {
		return nil, "", "", false, false, fmt.Errorf("scheme %q must be http or https", u.Scheme)
	}
	if u.User != nil {
		return nil, "", "", false, false, errors.New("URL must not include credentials")
	}
	if isPrefix && (u.RawQuery != "" || u.ForceQuery || u.Fragment != "") {
		return nil, "", "", false, false, errors.New("trusted check report prefix must not include a query or fragment")
	}
	rawHost := strings.ToLower(u.Hostname())
	if rawHost == "" {
		return nil, "", "", false, false, errors.New("URL has no host")
	}
	if strings.Contains(rawHost, "%") {
		return nil, "", "", false, false, errors.New("host must not contain a zone identifier")
	}
	host = strings.TrimSuffix(rawHost, ".")
	if host == "" || strings.HasPrefix(host, ".") || strings.HasSuffix(host, ".") || strings.Contains(host, "..") {
		return nil, "", "", false, false, fmt.Errorf("invalid host %q", rawHost)
	}
	if reportMetadataHostnames[host] {
		return nil, "", "", false, false, fmt.Errorf("cloud metadata host %q is not allowed", host)
	}
	if ip, parseErr := netip.ParseAddr(host); parseErr == nil {
		ip = ip.WithZone("").Unmap()
		if isBlockedReportIP(ip) {
			return nil, "", "", false, false, fmt.Errorf("address %s is not allowed", ip)
		}
		isIP = true
		isLoopback = ip.IsLoopback()
		host = ip.String()
	} else {
		if strings.Contains(host, ":") {
			return nil, "", "", false, false, fmt.Errorf("invalid IPv6 host %q", rawHost)
		}
		if isNonCanonicalNumericHost(host) {
			return nil, "", "", false, false, fmt.Errorf("non-canonical numeric host %q is not allowed", rawHost)
		}
		isLoopback = host == "localhost" || strings.HasSuffix(host, ".localhost")
	}
	port = u.Port()
	if port == "" {
		if u.Scheme == "https" {
			port = "443"
		} else {
			port = "80"
		}
	}
	return u, host, port, isIP, isLoopback, nil
}

// cleanCheckReportPath validates and cleans a URL's path, rejecting any
// traversal ("..") or backslash sequences in either raw or decoded form.
func cleanCheckReportPath(u *url.URL) (string, error) {
	rawPath := u.RawPath
	if rawPath == "" {
		rawPath = u.Path
	}
	for _, s := range []string{rawPath, u.Path} {
		if strings.ContainsRune(s, '\\') {
			return "", errors.New("path must not contain backslashes")
		}
		lower := strings.ToLower(s)
		if strings.Contains(lower, "%2e") || strings.Contains(lower, "%2f") || strings.Contains(lower, "%5c") {
			return "", errors.New("path must not contain encoded path separators or dots")
		}
		for _, seg := range strings.Split(s, "/") {
			if seg == ".." {
				return "", errors.New("path must not contain '..' segments")
			}
		}
	}
	if u.Path == "" {
		return "/", nil
	}
	cleaned := path.Clean("/" + strings.TrimPrefix(u.Path, "/"))
	if cleaned == "." {
		cleaned = "/"
	}
	return cleaned, nil
}

func isNonCanonicalNumericHost(host string) bool {
	if host == "" {
		return false
	}
	for _, label := range strings.Split(host, ".") {
		if label == "" {
			return false
		}
		if strings.HasPrefix(label, "0x") {
			if len(label) == 2 {
				return false
			}
			for i := 2; i < len(label); i++ {
				c := label[i]
				if (c < '0' || c > '9') && (c < 'a' || c > 'f') {
					return false
				}
			}
			continue
		}
		for i := 0; i < len(label); i++ {
			if label[i] < '0' || label[i] > '9' {
				return false
			}
		}
	}
	return true
}

// isBlockedReportIP reports whether ip is unconditionally forbidden for check
// report fetches (cloud metadata, link-local, unspecified, multicast, and their
// NAT64/6to4 embedded forms).
func isBlockedReportIP(ip netip.Addr) bool {
	if !ip.IsValid() {
		return true
	}
	ip = ip.WithZone("").Unmap()
	if reportMetadataAddrs[ip] {
		return true
	}
	if v4, ok := embeddedIPv4(ip); ok && isBlockedReportIP(v4) {
		return true
	}
	return ip.IsUnspecified() || ip.IsLinkLocalUnicast() || ip.IsLinkLocalMulticast() ||
		ip.IsInterfaceLocalMulticast() || ip.IsMulticast()
}

// CheckReportFetcher safely fetches plain-text/markdown check reports from an
// explicit allowlist of trusted URL prefixes.
type CheckReportFetcher struct {
	prefixes []checkReportPrefix
	policy   Policy
	timeout  time.Duration
}

// NewCheckReportFetcher builds a CheckReportFetcher from validated URL
// prefixes. Empty urls returns nil, nil (fetching disabled).
func NewCheckReportFetcher(urls []string, policy Policy) (*CheckReportFetcher, error) {
	if len(urls) == 0 {
		return nil, nil
	}
	var prefixes []checkReportPrefix
	seen := map[string]bool{}
	for _, raw := range urls {
		raw = strings.TrimSpace(raw)
		if raw == "" {
			continue
		}
		p, err := parseCheckReportPrefix(raw)
		if err != nil {
			return nil, err
		}
		if !seen[p.canonical] {
			seen[p.canonical] = true
			prefixes = append(prefixes, p)
		}
	}
	if len(prefixes) == 0 {
		return nil, nil
	}
	return &CheckReportFetcher{
		prefixes: prefixes,
		policy:   policy,
		timeout:  checkReportTimeout,
	}, nil
}

// Match reports whether rawURL matches an explicitly configured trusted check
// report prefix.
func (f *CheckReportFetcher) Match(rawURL string) bool {
	_, _, ok := f.match(rawURL)
	return ok
}

func (f *CheckReportFetcher) match(rawURL string) (checkReportPrefix, *url.URL, bool) {
	if f == nil || len(f.prefixes) == 0 {
		return checkReportPrefix{}, nil, false
	}
	u, host, port, _, _, err := parseCheckReportEndpoint(rawURL, false)
	if err != nil {
		return checkReportPrefix{}, nil, false
	}
	cleanPath, err := cleanCheckReportPath(u)
	if err != nil {
		return checkReportPrefix{}, nil, false
	}
	for _, p := range f.prefixes {
		if u.Scheme != p.scheme || host != p.host || port != p.port {
			continue
		}
		if p.pathPrefix == "" || cleanPath == p.pathPrefix || strings.HasPrefix(cleanPath, p.pathPrefix+"/") {
			return p, u, true
		}
	}
	return checkReportPrefix{}, nil, false
}

// Fetch reads a plain-text or markdown check report from rawURL when it matches
// an allowlisted prefix. It never follows redirects, never sends credentials or
// cookies, enforces connect-time IP checks, requires a text/plain or
// text/markdown Content-Type, and caps the body at MaxCheckReportBytes.
func (f *CheckReportFetcher) Fetch(ctx context.Context, rawURL string) (string, error) {
	p, u, ok := f.match(rawURL)
	if !ok {
		return "", ErrReportUntrusted
	}
	client := f.clientFor(p)
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, u.String(), nil)
	if err != nil {
		return "", err
	}
	req.Header.Set("Accept", "text/markdown, text/plain;q=0.9")
	req.Header.Set("User-Agent", "waypoint")

	resp, err := client.Do(req)
	if err != nil {
		return "", err
	}
	defer func() { _ = resp.Body.Close() }()

	if resp.StatusCode >= 300 && resp.StatusCode < 400 {
		return "", ErrReportRedirect
	}
	if resp.StatusCode != http.StatusOK {
		return "", &HTTPStatusError{Code: resp.StatusCode}
	}
	if !isTextOrMarkdownContentType(resp.Header.Get("Content-Type")) {
		return "", ErrReportContentType
	}
	body, err := io.ReadAll(io.LimitReader(resp.Body, MaxCheckReportBytes+1))
	if err != nil {
		return "", err
	}
	if bytes.IndexByte(body, 0) >= 0 {
		return "", ErrReportContentType
	}
	truncated := len(body) > MaxCheckReportBytes
	if truncated {
		body = trimValidUTF8(body[:MaxCheckReportBytes])
	}
	text := string(body)
	if truncated {
		if text != "" && !strings.HasSuffix(text, "\n") {
			text += "\n"
		}
		text += "(report truncated at 1 MiB)\n"
	}
	return text, nil
}

func (f *CheckReportFetcher) clientFor(p checkReportPrefix) *http.Client {
	allowLoopback := f.policy.AllowLoopback || p.allowLoopback
	blockPrivate := f.policy.BlockPrivate && !p.literalIP
	d := &net.Dialer{
		Timeout: min(f.timeout, 10*time.Second),
		Control: func(network, address string, _ syscall.RawConn) error {
			ap, err := netip.ParseAddrPort(address)
			if err != nil {
				return ErrBlocked
			}
			if !reportAddrAllowed(ap.Addr(), allowLoopback, blockPrivate) {
				return ErrBlocked
			}
			return nil
		},
	}
	tr := &http.Transport{
		Proxy:                 nil,
		DialContext:           d.DialContext,
		ForceAttemptHTTP2:     true,
		MaxIdleConns:          4,
		IdleConnTimeout:       30 * time.Second,
		TLSHandshakeTimeout:   min(f.timeout, 10*time.Second),
		ResponseHeaderTimeout: f.timeout,
		DisableKeepAlives:     true,
	}
	var rt http.RoundTripper = tr
	if tracing.Enabled() {
		rt = tracing.Transport(tr)
	}
	return &http.Client{
		Timeout:   f.timeout,
		Transport: rt,
		Jar:       nil,
		CheckRedirect: func(*http.Request, []*http.Request) error {
			return http.ErrUseLastResponse
		},
	}
}

func reportAddrAllowed(ip netip.Addr, allowLoopback, blockPrivate bool) bool {
	if isBlockedReportIP(ip) {
		return false
	}
	ip = ip.WithZone("").Unmap()
	if v4, ok := embeddedIPv4(ip); ok && !reportAddrAllowed(v4, allowLoopback, blockPrivate) {
		return false
	}
	if ip.IsLoopback() {
		return allowLoopback
	}
	if blockPrivate && (ip.IsPrivate() || cgnat.Contains(ip)) {
		return false
	}
	return true
}

func isTextOrMarkdownContentType(ct string) bool {
	ct = strings.TrimSpace(ct)
	if ct == "" {
		return false
	}
	media, _, err := mime.ParseMediaType(ct)
	if err != nil {
		return false
	}
	switch strings.ToLower(media) {
	case "text/plain", "text/markdown", "text/x-markdown":
		return true
	default:
		return false
	}
}

func trimValidUTF8(b []byte) []byte {
	for len(b) > 0 && !utf8.Valid(b) {
		b = b[:len(b)-1]
	}
	return b
}
