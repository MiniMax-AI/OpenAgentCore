package contracts

import (
	"context"
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/netip"
	"net/url"
	"strings"
	"time"
)

// ErrSSRFBlocked indicates an outbound HTTP destination was rejected by SSRF policy.
var ErrSSRFBlocked = errors.New("outbound destination blocked by SSRF policy")

var (
	ssrfCgnatPrefix = netip.MustParsePrefix("100.64.0.0/10")
	ssrfUlaPrefix   = netip.MustParsePrefix("fc00::/7")
)

// IsSSRFHostIPAllowed checks whether an IP address is permitted under SSRF policy.
func IsSSRFHostIPAllowed(ip net.IP, allowPrivate bool, allowedCIDRs []netip.Prefix) bool {
	if allowPrivate {
		return true
	}
	addr, ok := netip.AddrFromSlice(ip)
	if !ok {
		return false
	}
	addr = addr.Unmap()
	for _, p := range allowedCIDRs {
		if p.Contains(addr) {
			return true
		}
	}
	if addr.IsLoopback() || addr.IsPrivate() || addr.IsLinkLocalUnicast() || addr.IsLinkLocalMulticast() ||
		addr.IsMulticast() || addr.IsUnspecified() || !addr.IsGlobalUnicast() {
		return false
	}
	if ssrfCgnatPrefix.Contains(addr) || ssrfUlaPrefix.Contains(addr) {
		return false
	}
	return true
}

// ValidateOutboundURL validates URL syntax, allowed schemes, host presence, and rejects userinfo credentials.
func ValidateOutboundURL(rawURL string, allowHTTP bool) (*url.URL, error) {
	trimmed := strings.TrimSpace(rawURL)
	if trimmed == "" {
		return nil, fmt.Errorf("%w: URL must not be empty", ErrSSRFBlocked)
	}
	u, err := url.Parse(trimmed)
	if err != nil {
		return nil, fmt.Errorf("%w: invalid URL: %v", ErrSSRFBlocked, err)
	}
	sch := strings.ToLower(u.Scheme)
	if sch != "https" && !(allowHTTP && sch == "http") {
		return nil, fmt.Errorf("%w: unsupported URL scheme %q", ErrSSRFBlocked, u.Scheme)
	}
	if u.User != nil {
		return nil, fmt.Errorf("%w: URL userinfo is forbidden", ErrSSRFBlocked)
	}
	if strings.TrimSpace(u.Hostname()) == "" {
		return nil, fmt.Errorf("%w: URL host is required", ErrSSRFBlocked)
	}
	return u, nil
}

// NewSSRFSafeHTTPClient creates an HTTP client whose transport validates resolved IPs before dialing
// and refuses HTTP redirects (returning http.ErrUseLastResponse on 3xx).
func NewSSRFSafeHTTPClient(allowPrivate bool, allowedCIDRs []netip.Prefix, timeout time.Duration) *http.Client {
	if timeout <= 0 {
		timeout = 10 * time.Second
	}
	dialer := &net.Dialer{Timeout: 5 * time.Second, KeepAlive: 30 * time.Second}
	tr := &http.Transport{
		DisableKeepAlives: true,
		DialContext: func(ctx context.Context, network, address string) (net.Conn, error) {
			host, port, err := net.SplitHostPort(address)
			if err != nil {
				return nil, err
			}
			var targetIP net.IP
			if parsed := net.ParseIP(host); parsed != nil {
				if !IsSSRFHostIPAllowed(parsed, allowPrivate, allowedCIDRs) {
					return nil, fmt.Errorf("%w: %s", ErrSSRFBlocked, parsed.String())
				}
				targetIP = parsed
			} else {
				addrs, err := net.DefaultResolver.LookupIPAddr(ctx, host)
				if err != nil {
					return nil, err
				}
				if len(addrs) == 0 {
					return nil, fmt.Errorf("%w: no A/AAAA records for %s", ErrSSRFBlocked, host)
				}
				for _, a := range addrs {
					if !IsSSRFHostIPAllowed(a.IP, allowPrivate, allowedCIDRs) {
						return nil, fmt.Errorf("%w: %s -> %s", ErrSSRFBlocked, host, a.IP.String())
					}
					if targetIP == nil {
						targetIP = a.IP
					}
				}
			}
			return dialer.DialContext(ctx, network, net.JoinHostPort(targetIP.String(), port))
		},
	}
	return &http.Client{
		Timeout:   timeout,
		Transport: tr,
		CheckRedirect: func(_ *http.Request, _ []*http.Request) error {
			return http.ErrUseLastResponse
		},
	}
}

// CheckOutboundHostSSRF validates URL syntax and resolves its host IPs against SSRF policy.
func CheckOutboundHostSSRF(ctx context.Context, rawURL string, allowPrivate bool, allowedCIDRs []netip.Prefix) (*url.URL, error) {
	u, err := ValidateOutboundURL(rawURL, allowPrivate)
	if err != nil {
		return nil, err
	}
	if allowPrivate {
		return u, nil
	}
	host := strings.TrimSpace(u.Hostname())
	if parsed := net.ParseIP(host); parsed != nil {
		if !IsSSRFHostIPAllowed(parsed, false, allowedCIDRs) {
			return nil, fmt.Errorf("%w: %s", ErrSSRFBlocked, parsed.String())
		}
		return u, nil
	}
	lookupCtx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	addrs, lErr := net.DefaultResolver.LookupIPAddr(lookupCtx, host)
	if lErr != nil {
		return nil, fmt.Errorf("%w: DNS lookup failed for %s: %v", ErrSSRFBlocked, host, lErr)
	}
	if len(addrs) == 0 {
		return nil, fmt.Errorf("%w: no A/AAAA records for %s", ErrSSRFBlocked, host)
	}
	for _, a := range addrs {
		if !IsSSRFHostIPAllowed(a.IP, false, allowedCIDRs) {
			return nil, fmt.Errorf("%w: %s -> %s", ErrSSRFBlocked, host, a.IP.String())
		}
	}
	return u, nil
}
