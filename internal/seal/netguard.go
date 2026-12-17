package seal

import (
	"context"
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/netip"
	"net/url"
	"strconv"
	"strings"
	"syscall"
	"time"
)

var (
	ErrSSRFBlocked         = errors.New("seal: destination address blocked by network policy")
	ErrSchemeBlocked       = errors.New("seal: url scheme blocked by network policy")
	ErrPortBlocked         = errors.New("seal: destination port blocked by network policy")
	ErrCrossOriginRedirect = errors.New("seal: cross-origin redirect blocked")
)

var (
	defaultBlockedPorts = []uint16{8081, 18080, 5432, 6379, 17830}

	prefixCloudMetadataV4 = netip.MustParsePrefix("169.254.0.0/16")
	prefixLinkLocalV6     = netip.MustParsePrefix("fe80::/10")
	prefixCGNAT           = netip.MustParsePrefix("100.64.0.0/10")
	prefixThisNetV4       = netip.MustParsePrefix("0.0.0.0/8")
	prefixBenchmarkV4     = netip.MustParsePrefix("198.18.0.0/15")
	prefixTestNet1        = netip.MustParsePrefix("192.0.2.0/24")
	prefixTestNet2        = netip.MustParsePrefix("198.51.100.0/24")
	prefixTestNet3        = netip.MustParsePrefix("203.0.113.0/24")
	prefixReservedV4      = netip.MustParsePrefix("240.0.0.0/4")
	prefixDocV6           = netip.MustParsePrefix("2001:db8::/32")
	prefixNAT64WellKnown  = netip.MustParsePrefix("64:ff9b::/96")
	prefixNAT64Local      = netip.MustParsePrefix("64:ff9b:1::/48")
)

// NetPolicy enforces dial-time SSRF and redirect isolation for cloud and onprem editions.
type NetPolicy struct {
	Edition       string
	BlockedPorts  map[uint16]struct{}
	AllowLoopback bool
}

// DefaultNetPolicy returns the standard SSRF policy for "cloud" or "onprem".
// Unknown editions fail closed using strict cloud rules.
func DefaultNetPolicy(edition string) NetPolicy {
	ed := strings.ToLower(strings.TrimSpace(edition))
	ports := make(map[uint16]struct{}, len(defaultBlockedPorts))
	for _, p := range defaultBlockedPorts {
		ports[p] = struct{}{}
	}
	return NetPolicy{
		Edition:       ed,
		BlockedPorts:  ports,
		AllowLoopback: ed == "onprem",
	}
}

func (p NetPolicy) isPortBlocked(port uint16) bool {
	if p.BlockedPorts != nil {
		_, blocked := p.BlockedPorts[port]
		return blocked
	}
	for _, bp := range defaultBlockedPorts {
		if bp == port {
			return true
		}
	}
	return false
}

// CheckAddr validates the unmapped destination IP and port before socket connection.
func (p NetPolicy) CheckAddr(addr netip.Addr, port uint16) error {
	if !addr.IsValid() {
		return fmt.Errorf("%w: invalid address", ErrSSRFBlocked)
	}
	if p.isPortBlocked(port) {
		return fmt.Errorf("%w: port %d", ErrPortBlocked, port)
	}

	// Unmap IPv4-mapped IPv6 addresses (e.g. ::ffff:127.0.0.1, ::ffff:169.254.169.254).
	addr = addr.Unmap()

	// Unwrap RFC 6052 well-known NAT64 (64:ff9b::/96) and block RFC 8215 local NAT64 (64:ff9b:1::/48)
	// so IPv6-encoded metadata/loopback/private IPv4 targets can never bypass SSRF checks.
	if prefixNAT64Local.Contains(addr) {
		return fmt.Errorf("%w: nat64 local %s", ErrSSRFBlocked, addr.String())
	}
	if prefixNAT64WellKnown.Contains(addr) {
		b := addr.As16()
		embeddedV4 := netip.AddrFrom4([4]byte{b[12], b[13], b[14], b[15]})
		if err := p.CheckAddr(embeddedV4, port); err != nil {
			return err
		}
		if strings.ToLower(strings.TrimSpace(p.Edition)) != "onprem" {
			return fmt.Errorf("%w: nat64 %s", ErrSSRFBlocked, addr.String())
		}
		return nil
	}

	// Always block unspecified, multicast, link-local, and cloud metadata ranges in both editions.
	if addr.IsUnspecified() ||
		addr.IsMulticast() ||
		addr.IsLinkLocalUnicast() ||
		addr.IsLinkLocalMulticast() ||
		addr.IsInterfaceLocalMulticast() ||
		prefixCloudMetadataV4.Contains(addr) ||
		prefixLinkLocalV6.Contains(addr) ||
		prefixThisNetV4.Contains(addr) ||
		prefixReservedV4.Contains(addr) {
		return fmt.Errorf("%w: %s", ErrSSRFBlocked, addr.String())
	}

	if strings.ToLower(strings.TrimSpace(p.Edition)) == "onprem" {
		if addr.IsLoopback() && !p.AllowLoopback {
			return fmt.Errorf("%w: loopback %s", ErrSSRFBlocked, addr.String())
		}
		return nil
	}

	// Cloud edition: strictly block loopback, RFC 1918, ULA, CGNAT, and non-global addresses.
	if addr.IsLoopback() {
		if p.AllowLoopback {
			return nil
		}
		return fmt.Errorf("%w: loopback %s", ErrSSRFBlocked, addr.String())
	}
	if addr.IsPrivate() ||
		prefixCGNAT.Contains(addr) ||
		prefixBenchmarkV4.Contains(addr) ||
		prefixTestNet1.Contains(addr) ||
		prefixTestNet2.Contains(addr) ||
		prefixTestNet3.Contains(addr) ||
		prefixDocV6.Contains(addr) ||
		!addr.IsGlobalUnicast() {
		return fmt.Errorf("%w: %s", ErrSSRFBlocked, addr.String())
	}
	return nil
}

// CheckURL validates URL scheme, host, port, and IP literals prior to dialing.
func (p NetPolicy) CheckURL(rawURL string) error {
	u, err := url.Parse(strings.TrimSpace(rawURL))
	if err != nil {
		return fmt.Errorf("%w: %v", ErrSchemeBlocked, err)
	}
	scheme := strings.ToLower(u.Scheme)
	isOnPrem := strings.ToLower(strings.TrimSpace(p.Edition)) == "onprem"
	switch scheme {
	case "https", "wss":
	case "http", "ws":
		if !isOnPrem {
			return fmt.Errorf("%w: %s requires https/wss in cloud edition", ErrSchemeBlocked, scheme)
		}
	default:
		return fmt.Errorf("%w: unsupported scheme %q", ErrSchemeBlocked, scheme)
	}

	host := strings.TrimRight(strings.ToLower(strings.TrimSpace(u.Hostname())), ".")
	if host == "" {
		return fmt.Errorf("%w: empty host", ErrSSRFBlocked)
	}
	port, err := effectiveURLPort(scheme, u.Port())
	if err != nil {
		return fmt.Errorf("%w: %v", ErrPortBlocked, err)
	}
	if p.isPortBlocked(port) {
		return fmt.Errorf("%w: port %d", ErrPortBlocked, port)
	}

	if ip, parseErr := netip.ParseAddr(host); parseErr == nil {
		return p.CheckAddr(ip, port)
	}
	if !isOnPrem && !p.AllowLoopback && (host == "localhost" || strings.HasSuffix(host, ".localhost")) {
		return fmt.Errorf("%w: localhost blocked in cloud edition", ErrSSRFBlocked)
	}
	return nil
}

// CheckLocalOmniAddr validates destination IP and port for local_omni endpoints.
// Always blocks protected internal ports and metadata/link-local ranges.
// In onprem edition, allows ONLY loopback, RFC 1918, RFC 6598 CGNAT, and IPv6 ULA.
// In cloud edition, enforces strict cloud SSRF rules via CheckAddr.
func (p NetPolicy) CheckLocalOmniAddr(addr netip.Addr, port uint16) error {
	if !addr.IsValid() {
		return fmt.Errorf("%w: invalid address", ErrSSRFBlocked)
	}
	if p.isPortBlocked(port) {
		return fmt.Errorf("%w: port %d", ErrPortBlocked, port)
	}

	addr = addr.Unmap()

	if prefixNAT64Local.Contains(addr) {
		return fmt.Errorf("%w: nat64 local %s", ErrSSRFBlocked, addr.String())
	}
	if prefixNAT64WellKnown.Contains(addr) {
		b := addr.As16()
		embeddedV4 := netip.AddrFrom4([4]byte{b[12], b[13], b[14], b[15]})
		if err := p.CheckLocalOmniAddr(embeddedV4, port); err != nil {
			return err
		}
		if strings.ToLower(strings.TrimSpace(p.Edition)) != "onprem" {
			return fmt.Errorf("%w: nat64 %s", ErrSSRFBlocked, addr.String())
		}
		return nil
	}

	if addr.IsUnspecified() ||
		addr.IsMulticast() ||
		addr.IsLinkLocalUnicast() ||
		addr.IsLinkLocalMulticast() ||
		addr.IsInterfaceLocalMulticast() ||
		prefixCloudMetadataV4.Contains(addr) ||
		prefixLinkLocalV6.Contains(addr) ||
		prefixThisNetV4.Contains(addr) ||
		prefixReservedV4.Contains(addr) {
		return fmt.Errorf("%w: %s", ErrSSRFBlocked, addr.String())
	}

	if strings.ToLower(strings.TrimSpace(p.Edition)) == "onprem" {
		if addr.IsLoopback() {
			if !p.AllowLoopback {
				return fmt.Errorf("%w: loopback %s", ErrSSRFBlocked, addr.String())
			}
			return nil
		}
		if addr.IsPrivate() || prefixCGNAT.Contains(addr) {
			return nil
		}
		return fmt.Errorf("%w: local_omni requires loopback or private LAN address in onprem edition: %s", ErrSSRFBlocked, addr.String())
	}

	return p.CheckAddr(addr, port)
}

func isPrivateLANHostname(host string) bool {
	if !strings.Contains(host, ".") {
		return true
	}
	for _, sfx := range []string{
		".local",
		".internal",
		".lan",
		".localdomain",
		".home.arpa",
		".corp",
		".intranet",
		".private",
		".svc",
		".cluster.local",
	} {
		if strings.HasSuffix(host, sfx) {
			return true
		}
	}
	return false
}

// CheckLocalOmniURL validates URL scheme, host, port, and IP/hostname scope for local_omni.
// In onprem edition, only loopback and private LAN targets are permitted; public IPs and
// public cloud hostnames are rejected. In cloud edition, https/wss and cloud SSRF rules apply.
func (p NetPolicy) CheckLocalOmniURL(rawURL string) error {
	u, err := url.Parse(strings.TrimSpace(rawURL))
	if err != nil {
		return fmt.Errorf("%w: %v", ErrSchemeBlocked, err)
	}
	scheme := strings.ToLower(u.Scheme)
	isOnPrem := strings.ToLower(strings.TrimSpace(p.Edition)) == "onprem"
	switch scheme {
	case "https", "wss":
	case "http", "ws":
		if !isOnPrem {
			return fmt.Errorf("%w: %s requires https/wss in cloud edition", ErrSchemeBlocked, scheme)
		}
	default:
		return fmt.Errorf("%w: unsupported scheme %q", ErrSchemeBlocked, scheme)
	}

	host := strings.TrimRight(strings.ToLower(strings.TrimSpace(u.Hostname())), ".")
	if host == "" {
		return fmt.Errorf("%w: empty host", ErrSSRFBlocked)
	}
	port, err := effectiveURLPort(scheme, u.Port())
	if err != nil {
		return fmt.Errorf("%w: %v", ErrPortBlocked, err)
	}
	if p.isPortBlocked(port) {
		return fmt.Errorf("%w: port %d", ErrPortBlocked, port)
	}

	if ip, parseErr := netip.ParseAddr(host); parseErr == nil {
		return p.CheckLocalOmniAddr(ip, port)
	}

	if !isOnPrem {
		if !p.AllowLoopback && (host == "localhost" || strings.HasSuffix(host, ".localhost")) {
			return fmt.Errorf("%w: localhost blocked in cloud edition", ErrSSRFBlocked)
		}
		return nil
	}

	if host == "localhost" || strings.HasSuffix(host, ".localhost") {
		if !p.AllowLoopback {
			return fmt.Errorf("%w: loopback host %s", ErrSSRFBlocked, host)
		}
		return nil
	}

	if isPrivateLANHostname(host) {
		return nil
	}

	ctx, cancel := context.WithTimeout(context.Background(), 500*time.Millisecond)
	defer cancel()
	addrs, lookupErr := net.DefaultResolver.LookupNetIP(ctx, "ip", host)
	if lookupErr == nil && len(addrs) > 0 {
		for _, ip := range addrs {
			if err := p.CheckLocalOmniAddr(ip, port); err != nil {
				return err
			}
		}
		return nil
	}

	return fmt.Errorf("%w: public hostname %q blocked for local_omni in onprem edition", ErrSSRFBlocked, host)
}

func effectiveURLPort(scheme, rawPort string) (uint16, error) {
	if rawPort != "" {
		v, err := strconv.ParseUint(rawPort, 10, 16)
		if err != nil || v == 0 {
			return 0, fmt.Errorf("invalid port %q", rawPort)
		}
		return uint16(v), nil
	}
	switch scheme {
	case "https", "wss":
		return 443, nil
	case "http", "ws":
		return 80, nil
	default:
		return 0, fmt.Errorf("unknown default port for %s", scheme)
	}
}

// DialControl returns a net.Dialer.Control hook that validates the resolved peer IP and port at connect time,
// defeating DNS Rebinding and IPv4-mapped IPv6 bypasses.
func (p NetPolicy) DialControl() func(network, address string, c syscall.RawConn) error {
	return func(network, address string, _ syscall.RawConn) error {
		ap, err := netip.ParseAddrPort(address)
		if err != nil {
			return fmt.Errorf("%w: parse dial target %q: %v", ErrSSRFBlocked, address, err)
		}
		return p.CheckAddr(ap.Addr().Unmap(), ap.Port())
	}
}

// LocalOmniDialControl returns a net.Dialer.Control hook enforcing CheckLocalOmniAddr at connect time,
// defeating DNS Rebinding for local_omni endpoints.
func (p NetPolicy) LocalOmniDialControl() func(network, address string, c syscall.RawConn) error {
	return func(network, address string, _ syscall.RawConn) error {
		ap, err := netip.ParseAddrPort(address)
		if err != nil {
			return fmt.Errorf("%w: parse dial target %q: %v", ErrSSRFBlocked, address, err)
		}
		return p.CheckLocalOmniAddr(ap.Addr().Unmap(), ap.Port())
	}
}

// SafeLocalOmniDialer constructs a net.Dialer armed with LocalOmniDialControl.
func (p NetPolicy) SafeLocalOmniDialer(timeout time.Duration) *net.Dialer {
	if timeout <= 0 {
		timeout = 10 * time.Second
	}
	return &net.Dialer{
		Timeout:   timeout,
		KeepAlive: 30 * time.Second,
		Control:   p.LocalOmniDialControl(),
	}
}

// SafeLocalOmniClient returns an http.Client using SafeLocalOmniDialer and strict same-origin redirect rules.
func (p NetPolicy) SafeLocalOmniClient(timeout time.Duration) *http.Client {
	if timeout <= 0 {
		timeout = 15 * time.Second
	}
	dialer := p.SafeLocalOmniDialer(timeout)
	tr := &http.Transport{
		DialContext:           dialer.DialContext,
		ForceAttemptHTTP2:     true,
		MaxIdleConns:          32,
		IdleConnTimeout:       60 * time.Second,
		TLSHandshakeTimeout:   minDuration(timeout, 10*time.Second),
		ExpectContinueTimeout: time.Second,
	}
	return &http.Client{
		Timeout:   timeout,
		Transport: tr,
		CheckRedirect: func(req *http.Request, via []*http.Request) error {
			if len(via) >= 3 {
				return errors.New("seal: stopped after 3 redirects")
			}
			if err := p.CheckLocalOmniURL(req.URL.String()); err != nil {
				return err
			}
			if len(via) > 0 && !sameURLOrigin(via[0].URL, req.URL) {
				return fmt.Errorf("%w: %s -> %s", ErrCrossOriginRedirect, via[0].URL.Host, req.URL.Host)
			}
			stripRedirectAuthHeaders(req)
			return nil
		},
	}
}

// SafeDialer constructs a net.Dialer armed with the policy's DialControl hook.
func (p NetPolicy) SafeDialer(timeout time.Duration) *net.Dialer {
	if timeout <= 0 {
		timeout = 10 * time.Second
	}
	return &net.Dialer{
		Timeout:   timeout,
		KeepAlive: 30 * time.Second,
		Control:   p.DialControl(),
	}
}

// SafeHTTPClient returns an http.Client using SafeDialer and a strict same-origin redirect policy
// that strips sensitive auth headers on redirects and rejects cross-origin hops.
func (p NetPolicy) SafeHTTPClient(timeout time.Duration) *http.Client {
	if timeout <= 0 {
		timeout = 15 * time.Second
	}
	dialer := p.SafeDialer(timeout)
	tr := &http.Transport{
		DialContext:           dialer.DialContext,
		ForceAttemptHTTP2:     true,
		MaxIdleConns:          32,
		IdleConnTimeout:       60 * time.Second,
		TLSHandshakeTimeout:   minDuration(timeout, 10*time.Second),
		ExpectContinueTimeout: time.Second,
	}
	return &http.Client{
		Timeout:   timeout,
		Transport: tr,
		CheckRedirect: func(req *http.Request, via []*http.Request) error {
			if len(via) >= 3 {
				return errors.New("seal: stopped after 3 redirects")
			}
			if err := p.CheckURL(req.URL.String()); err != nil {
				return err
			}
			if len(via) > 0 && !sameURLOrigin(via[0].URL, req.URL) {
				return fmt.Errorf("%w: %s -> %s", ErrCrossOriginRedirect, via[0].URL.Host, req.URL.Host)
			}
			stripRedirectAuthHeaders(req)
			return nil
		},
	}
}

func sameURLOrigin(a, b *url.URL) bool {
	if a == nil || b == nil {
		return false
	}
	as := strings.ToLower(a.Scheme)
	bs := strings.ToLower(b.Scheme)
	if as != bs {
		return false
	}
	if strings.ToLower(a.Hostname()) != strings.ToLower(b.Hostname()) {
		return false
	}
	ap, aErr := effectiveURLPort(as, a.Port())
	bp, bErr := effectiveURLPort(bs, b.Port())
	return aErr == nil && bErr == nil && ap == bp
}

func stripRedirectAuthHeaders(req *http.Request) {
	req.Header.Del("Authorization")
	req.Header.Del("X-Api-Key")
	req.Header.Del("Api-Key")
	req.Header.Del("Cookie")
}

func minDuration(a, b time.Duration) time.Duration {
	if a < b {
		return a
	}
	return b
}
