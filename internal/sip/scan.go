package sip

import (
	"context"
	"crypto/tls"
	"errors"
	"net"
	"net/netip"
	"sort"
	"strings"
	"sync"
	"syscall"
	"time"
)

const (
	// DefaultScanConcurrency is the default bounded worker count for LAN SIP gateway scanning.
	DefaultScanConcurrency = 64
	// MaxScanConcurrency caps concurrent socket probes to avoid exhausting file descriptors.
	MaxScanConcurrency = 128
	// DefaultScanMaxDuration bounds the total on-demand /24 scan strictly below 2.8s.
	DefaultScanMaxDuration = 2500 * time.Millisecond
	// HardScanMaxDuration is the hard ceiling enforced on every LAN scan (< 2.8s).
	HardScanMaxDuration = 2750 * time.Millisecond
	// DefaultScanHostTimeout is the per-host probe timeout during a /24 scan.
	DefaultScanHostTimeout = 400 * time.Millisecond
)

var (
	ErrInvalidScanCIDR    = errors.New("sip: scan cidr must be a private ipv4 /24..32 subnet")
	ErrNoPrivateInterface = errors.New("sip: no eligible private ipv4 network interface found")

	cgnatPrefix     = netip.MustParsePrefix("100.64.0.0/10")
	linkLocalPrefix = netip.MustParsePrefix("169.254.0.0/16")
)

// ScanRequest configures an admin-triggered on-demand LAN voice gateway scan.
type ScanRequest struct {
	CIDR           string // optional private IPv4 "/24" (or smaller); auto-detected if empty
	Ports          []int  // default [5060, 5061]
	Concurrency    int    // default 64, capped at 128
	PerHostTimeout time.Duration
	MaxDuration    time.Duration
	AllowLoopback  bool // only for local loopback testing; false in production
	TLSConfig      *tls.Config
	DialControl    func(network, address string, c syscall.RawConn) error
}

// ScanHit represents one discovered LAN SIP voice gateway endpoint.
type ScanHit struct {
	IP         string `json:"ip"`
	Port       int    `json:"port"`
	Transport  string `json:"transport"`
	SIPCode    int    `json:"sip_code"`
	RTTMS      int    `json:"rtt_ms"`
	UserAgent  string `json:"user_agent,omitempty"`
	VendorHint string `json:"vendor_hint,omitempty"`
}

// DetectPrivateSubnets returns unique private IPv4 /24 prefixes from active non-virtual host NICs,
// excluding lo, docker*, br-*, veth*, cni*, and link-local 169.254.0.0/16 addresses.
func DetectPrivateSubnets() ([]netip.Prefix, error) {
	ifaces, err := net.Interfaces()
	if err != nil {
		return nil, err
	}

	seen := make(map[netip.Prefix]struct{})
	var out []netip.Prefix

	for _, iface := range ifaces {
		if (iface.Flags & net.FlagUp) == 0 {
			continue
		}
		if (iface.Flags & net.FlagLoopback) != 0 {
			continue
		}
		if isExcludedInterface(iface.Name) {
			continue
		}
		addrs, aErr := iface.Addrs()
		if aErr != nil {
			continue
		}
		for _, raw := range addrs {
			ipNet, ok := raw.(*net.IPNet)
			if !ok || ipNet.IP == nil {
				continue
			}
			v4 := ipNet.IP.To4()
			if v4 == nil {
				continue
			}
			addr, ok := netip.AddrFromSlice(v4)
			if !ok {
				continue
			}
			if !isPrivateScanAddr(addr) {
				continue
			}
			p24 := netip.PrefixFrom(addr, 24).Masked()
			if _, exists := seen[p24]; !exists {
				seen[p24] = struct{}{}
				out = append(out, p24)
			}
		}
	}

	sort.Slice(out, func(i, j int) bool {
		return out[i].Addr().Compare(out[j].Addr()) < 0
	})
	if len(out) == 0 {
		return nil, ErrNoPrivateInterface
	}
	return out, nil
}

// ScanLANGateways performs an admin-triggered, strictly bounded RFC 3261 SIP OPTIONS sweep
// across a private IPv4 /24 (or narrower) subnet on ports 5060/5061, completing in < 2.8s.
func ScanLANGateways(ctx context.Context, req ScanRequest) ([]ScanHit, error) {
	prefix, err := resolveScanPrefix(req.CIDR, req.AllowLoopback)
	if err != nil {
		return nil, err
	}

	ports := normalizeScanPorts(req.Ports)
	concurrency := req.Concurrency
	if concurrency <= 0 {
		concurrency = DefaultScanConcurrency
	}
	if concurrency > MaxScanConcurrency {
		concurrency = MaxScanConcurrency
	}

	hostTimeout := req.PerHostTimeout
	if hostTimeout <= 0 {
		hostTimeout = DefaultScanHostTimeout
	}
	maxDur := req.MaxDuration
	if maxDur <= 0 {
		maxDur = DefaultScanMaxDuration
	}
	if maxDur > HardScanMaxDuration {
		maxDur = HardScanMaxDuration
	}

	scanCtx, cancel := context.WithTimeout(ctx, maxDur)
	defer cancel()

	hosts := enumeratePrefixHosts(prefix)
	type job struct {
		ip        string
		port      int
		transport string
	}
	jobs := make([]job, 0, len(hosts)*len(ports))
	for _, h := range hosts {
		ipStr := h.String()
		for _, port := range ports {
			tr := "udp"
			if port == 5061 {
				tr = "tls"
			}
			jobs = append(jobs, job{ip: ipStr, port: port, transport: tr})
		}
	}

	if concurrency > len(jobs) && len(jobs) > 0 {
		concurrency = len(jobs)
	}

	jobCh := make(chan job, len(jobs))
	for _, j := range jobs {
		jobCh <- j
	}
	close(jobCh)

	var (
		mu   sync.Mutex
		hits []ScanHit
		wg   sync.WaitGroup
	)

	for i := 0; i < concurrency; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for j := range jobCh {
				if scanCtx.Err() != nil {
					return
				}
				res := ProbeOptions(scanCtx, ProbeTarget{
					Host:        j.ip,
					Port:        j.port,
					Transport:   j.transport,
					Timeout:     hostTimeout,
					TLSConfig:   req.TLSConfig,
					DialControl: req.DialControl,
				})
				if res.Reachable {
					mu.Lock()
					hits = append(hits, ScanHit{
						IP:         res.Host,
						Port:       res.Port,
						Transport:  res.Transport,
						SIPCode:    res.SIPCode,
						RTTMS:      res.RTTMS,
						UserAgent:  res.UserAgent,
						VendorHint: res.VendorHint,
					})
					mu.Unlock()
				}
			}
		}()
	}

	wg.Wait()

	sort.Slice(hits, func(i, j int) bool {
		ai, errI := netip.ParseAddr(hits[i].IP)
		aj, errJ := netip.ParseAddr(hits[j].IP)
		if errI == nil && errJ == nil {
			if cmp := ai.Compare(aj); cmp != 0 {
				return cmp < 0
			}
		} else if hits[i].IP != hits[j].IP {
			return hits[i].IP < hits[j].IP
		}
		return hits[i].Port < hits[j].Port
	})
	return hits, nil
}

func resolveScanPrefix(rawCIDR string, allowLoopback bool) (netip.Prefix, error) {
	trimmed := strings.TrimSpace(rawCIDR)
	if trimmed == "" {
		subnets, err := DetectPrivateSubnets()
		if err != nil {
			return netip.Prefix{}, err
		}
		return subnets[0], nil
	}
	p, err := netip.ParsePrefix(trimmed)
	if err != nil {
		return netip.Prefix{}, ErrInvalidScanCIDR
	}
	addr := p.Addr().Unmap()
	if !addr.Is4() {
		return netip.Prefix{}, ErrInvalidScanCIDR
	}
	if p.Bits() < 24 || p.Bits() > 32 {
		return netip.Prefix{}, ErrInvalidScanCIDR
	}
	masked := netip.PrefixFrom(addr, p.Bits()).Masked()
	if linkLocalPrefix.Contains(addr) {
		return netip.Prefix{}, ErrInvalidScanCIDR
	}
	if addr.IsLoopback() {
		if !allowLoopback {
			return netip.Prefix{}, ErrInvalidScanCIDR
		}
		return masked, nil
	}
	if !isPrivateScanAddr(addr) {
		return netip.Prefix{}, ErrInvalidScanCIDR
	}
	return masked, nil
}

func isPrivateScanAddr(addr netip.Addr) bool {
	u := addr.Unmap()
	if !u.Is4() {
		return false
	}
	if linkLocalPrefix.Contains(u) || u.IsLoopback() || u.IsMulticast() || u.IsUnspecified() {
		return false
	}
	return u.IsPrivate() || cgnatPrefix.Contains(u)
}

func isExcludedInterface(name string) bool {
	lower := strings.ToLower(strings.TrimSpace(name))
	if lower == "lo" || lower == "lo0" {
		return true
	}
	prefixes := []string{"docker", "br-", "veth", "cni", "flannel", "virbr", "utun", "awdl", "llw", "bridge"}
	for _, p := range prefixes {
		if strings.HasPrefix(lower, p) {
			return true
		}
	}
	return false
}

func normalizeScanPorts(ports []int) []int {
	if len(ports) == 0 {
		return []int{5060, 5061}
	}
	seen := make(map[int]struct{}, len(ports))
	out := make([]int, 0, len(ports))
	for _, p := range ports {
		if p < 1 || p > 65535 {
			continue
		}
		if _, ok := seen[p]; !ok {
			seen[p] = struct{}{}
			out = append(out, p)
		}
	}
	if len(out) == 0 {
		return []int{5060, 5061}
	}
	return out
}

func enumeratePrefixHosts(p netip.Prefix) []netip.Addr {
	if p.Bits() == 32 {
		return []netip.Addr{p.Addr()}
	}
	if p.Bits() == 31 {
		a := p.Addr()
		return []netip.Addr{a, a.Next()}
	}
	var out []netip.Addr
	first := p.Addr()
	cur := first.Next() // skip network address
	for p.Contains(cur) {
		next := cur.Next()
		if !p.Contains(next) {
			break // skip broadcast address
		}
		out = append(out, cur)
		cur = next
	}
	return out
}
