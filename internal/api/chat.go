package api

import (
	"errors"
	"net/http"
	"net/netip"
	"net/url"
	"strconv"
	"strings"

	"golang.org/x/net/publicsuffix"
)

type chatConfigResponse struct {
	Enabled  bool   `json:"enabled"`
	URL      string `json:"url"`
	SameSite bool   `json:"same_site"`
}

// ParseChatURL validates and normalizes WAYPOINT_CHAT_URL to an origin string
// (scheme://host[:port] with no path, query, fragment, or credentials).
// An empty value disables embedded chat without error. Only https:// origins
// and loopback http:// origins (localhost, 127.0.0.1) are accepted; IPv6
// literals are rejected because CSP frame-src grammar does not permit them.
func ParseChatURL(raw string) (string, error) {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return "", nil
	}
	for _, r := range raw {
		if r <= 0x20 || r == 0x7f {
			return "", errors.New("contains whitespace or control characters")
		}
	}
	u, err := url.Parse(raw)
	if err != nil {
		return "", errors.New("malformed URL")
	}
	scheme := strings.ToLower(u.Scheme)
	if scheme != "https" && scheme != "http" {
		return "", errors.New("scheme is not allowed (use https or loopback http)")
	}
	if u.Opaque != "" {
		return "", errors.New("must be an origin URL (scheme://host)")
	}
	if u.User != nil {
		return "", errors.New("must not contain embedded credentials")
	}
	if u.RawQuery != "" || u.ForceQuery || u.Fragment != "" || u.RawFragment != "" {
		return "", errors.New("must not contain a query string or fragment")
	}
	if u.RawPath != "" || (u.Path != "" && u.Path != "/") {
		return "", errors.New("must be an origin without a path")
	}
	if u.Host == "" || strings.HasSuffix(u.Host, ":") {
		return "", errors.New("missing or invalid host")
	}

	host := u.Hostname()
	if host == "" {
		return "", errors.New("missing host")
	}
	port := u.Port()
	if port != "" {
		n, err := parsePort(port)
		if err != nil {
			return "", err
		}
		if (scheme == "https" && n == 443) || (scheme == "http" && n == 80) {
			port = ""
		} else {
			port = strconv.Itoa(n)
		}
	}

	var normHost string
	if addr, err := netip.ParseAddr(host); err == nil {
		if addr.Is6() {
			return "", errors.New("IPv6 literal origins are not supported by browser CSP frame-src (use a hostname or IPv4 address such as localhost or 127.0.0.1)")
		}
		if addr.Zone() != "" {
			return "", errors.New("unsupported IP address form")
		}
		if scheme == "http" && addr != netip.AddrFrom4([4]byte{127, 0, 0, 1}) {
			return "", errors.New("plaintext http is only allowed for loopback origins (localhost or 127.0.0.1)")
		}
		normHost = addr.String()
	} else {
		if strings.Contains(host, ":") {
			return "", errors.New("invalid host")
		}
		host = strings.ToLower(host)
		if !isValidHostname(host) {
			return "", errors.New("invalid hostname")
		}
		if scheme == "http" && host != "localhost" {
			return "", errors.New("plaintext http is only allowed for loopback origins (localhost or 127.0.0.1)")
		}
		normHost = host
	}

	if port != "" {
		return scheme + "://" + normHost + ":" + port, nil
	}
	return scheme + "://" + normHost, nil
}

func parsePort(p string) (int, error) {
	for i := 0; i < len(p); i++ {
		if p[i] < '0' || p[i] > '9' {
			return 0, errors.New("invalid port")
		}
	}
	n, err := strconv.Atoi(p)
	if err != nil || n < 1 || n > 65535 {
		return 0, errors.New("invalid port")
	}
	return n, nil
}

func isValidHostname(h string) bool {
	if len(h) == 0 || len(h) > 253 {
		return false
	}
	labels := strings.Split(h, ".")
	for _, label := range labels {
		if len(label) == 0 || len(label) > 63 {
			return false
		}
		if label[0] == '-' || label[len(label)-1] == '-' {
			return false
		}
		for i := 0; i < len(label); i++ {
			c := label[i]
			if (c < 'a' || c > 'z') && (c < '0' || c > '9') && c != '-' {
				return false
			}
		}
	}
	// Reject numeric-ending labels (decimal or 0x hex): valid canonical IPv4
	// addresses were already accepted by netip.ParseAddr above, while malformed
	// IPv4 (192.168.1.300) fails browser URL parsing and non-canonical IPv4
	// shorthands (127.1, 12345, 192.168.1.0x10) mismatch canonical CSP frame-src.
	return !isNumericLabel(labels[len(labels)-1])
}

func isNumericLabel(label string) bool {
	if len(label) == 0 {
		return false
	}
	if strings.HasPrefix(label, "0x") {
		hex := label[2:]
		if len(hex) == 0 {
			return true
		}
		for i := 0; i < len(hex); i++ {
			c := hex[i]
			if (c < '0' || c > '9') && (c < 'a' || c > 'f') {
				return false
			}
		}
		return true
	}
	for i := 0; i < len(label); i++ {
		if label[i] < '0' || label[i] > '9' {
			return false
		}
	}
	return true
}

// sameSite reports whether two origins are schemefully same-site for browser
// SameSite=Lax cookies: identical scheme plus matching registrable domain
// (eTLD+1), or exact match for IP addresses and single-label/loopback hosts.
func sameSite(originA, originB string) bool {
	a, errA := url.Parse(strings.TrimSpace(originA))
	b, errB := url.Parse(strings.TrimSpace(originB))
	if errA != nil || errB != nil {
		return false
	}
	if a.Scheme == "" || b.Scheme == "" || !strings.EqualFold(a.Scheme, b.Scheme) {
		return false
	}
	ha := strings.ToLower(a.Hostname())
	hb := strings.ToLower(b.Hostname())
	if ha == "" || hb == "" {
		return false
	}

	ipA, errIPa := netip.ParseAddr(ha)
	ipB, errIPb := netip.ParseAddr(hb)
	if errIPa == nil || errIPb == nil {
		return errIPa == nil && errIPb == nil && ipA.Unmap() == ipB.Unmap()
	}

	if ha == "localhost" || hb == "localhost" {
		return ha == hb
	}

	regA, errRegA := publicsuffix.EffectiveTLDPlusOne(ha)
	regB, errRegB := publicsuffix.EffectiveTLDPlusOne(hb)
	if errRegA != nil || errRegB != nil {
		return ha == hb
	}
	return regA == regB
}

func (s *Server) waypointOrigin(r *http.Request) string {
	base, baseErr := url.Parse(strings.TrimSpace(s.cfg.BaseURL))
	hasBase := baseErr == nil && base != nil && base.Scheme != "" && base.Hostname() != ""

	if r.Host != "" {
		reqURL, err := url.Parse("http://" + r.Host)
		if err == nil && reqURL.Hostname() != "" {
			scheme := "http"
			if r.TLS != nil {
				scheme = "https"
			} else if s.trusted(peerIP(r)) {
				proto := strings.TrimSpace(strings.Split(r.Header.Get("X-Forwarded-Proto"), ",")[0])
				if strings.EqualFold(proto, "https") {
					scheme = "https"
				}
			}
			// If BaseURL declares https:// for this exact host, preserve https
			// even when a proxy omits X-Forwarded-Proto or isn't in TrustedProxies.
			if scheme == "http" && hasBase && strings.EqualFold(base.Scheme, "https") &&
				strings.EqualFold(base.Hostname(), reqURL.Hostname()) {
				scheme = "https"
			}
			return scheme + "://" + r.Host
		}
	}
	if hasBase {
		return strings.TrimSpace(s.cfg.BaseURL)
	}
	return ""
}

func (s *Server) chatConfig(_ http.ResponseWriter, r *http.Request) (any, error) {
	if s.cfg.ChatURL == "" {
		return chatConfigResponse{Enabled: false}, nil
	}
	return chatConfigResponse{
		Enabled:  true,
		URL:      s.cfg.ChatURL,
		SameSite: sameSite(s.waypointOrigin(r), s.cfg.ChatURL),
	}, nil
}
