package auth

import (
	"bytes"
	"context"
	"crypto/sha256"
	"crypto/tls"
	"crypto/x509"
	"encoding/base32"
	"encoding/binary"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/netip"
	"net/url"
	"os"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"time"
)

// EndpointConfig represents a discovered toned connection target and optional TLS pin.
type EndpointConfig struct {
	URL        string `json:"url"`
	TenantCode string `json:"tenant_code"`
	CASHA256   string `json:"ca_sha256,omitempty"`
	Source     string `json:"source,omitempty"`
}

// SRVResolver abstracts DNS SRV and TXT lookups for testability.
type SRVResolver interface {
	LookupSRV(ctx context.Context, service, proto, name string) (string, []*net.SRV, error)
	LookupTXT(ctx context.Context, name string) ([]string, error)
}

// MDNSResolver abstracts multicast DNS fallback discovery.
type MDNSResolver interface {
	DiscoverLocal(ctx context.Context) (EndpointConfig, error)
}

// DiscoverOpts configures the 4-level VLAN endpoint discovery pipeline.
type DiscoverOpts struct {
	EndpointFilePath string
	SearchDomains    []string
	ShortCode        string
	Edition          string
	CloudPortalURL   string
	HTTPClient       *http.Client
	SRV              SRVResolver
	MDNS             MDNSResolver
}

// DefaultEndpointPath returns the OS-specific read-only MSI/PKG endpoint.json path.
func DefaultEndpointPath() string {
	switch runtime.GOOS {
	case "darwin":
		return "/Library/Application Support/Tone/endpoint.json"
	case "windows":
		base := os.Getenv("ProgramData")
		if base == "" {
			base = `C:\ProgramData`
		}
		return filepath.Join(base, "Tone", "endpoint.json")
	default:
		return "/etc/tone/endpoint.json"
	}
}

// LoadEndpointFile parses P0 endpoint.json and validates URL and optional ca_sha256 pin format.
func LoadEndpointFile(path string) (EndpointConfig, error) {
	if strings.TrimSpace(path) == "" {
		path = DefaultEndpointPath()
	}
	raw, err := os.ReadFile(path)
	if err != nil {
		return EndpointConfig{}, fmt.Errorf("read endpoint config: %w", err)
	}
	var cfg EndpointConfig
	if err := json.Unmarshal(raw, &cfg); err != nil {
		return EndpointConfig{}, fmt.Errorf("decode endpoint config: %w", err)
	}
	cfg.URL = strings.TrimRight(strings.TrimSpace(cfg.URL), "/")
	cfg.TenantCode = strings.TrimSpace(cfg.TenantCode)
	cfg.CASHA256 = strings.ToLower(strings.TrimSpace(cfg.CASHA256))
	if cfg.URL == "" {
		return EndpointConfig{}, fmt.Errorf("endpoint url is required")
	}
	if _, err := url.ParseRequestURI(cfg.URL); err != nil {
		return EndpointConfig{}, fmt.Errorf("invalid endpoint url: %w", err)
	}
	if cfg.CASHA256 != "" && !isValidHexSHA256(cfg.CASHA256) {
		return EndpointConfig{}, NewDomainError(CodeTLSPinMismatch, "invalid ca_sha256 pin format")
	}
	cfg.Source = "p0_file"
	return cfg, nil
}

func isValidHexSHA256(s string) bool {
	if len(s) != 64 {
		return false
	}
	_, err := hex.DecodeString(s)
	return err == nil
}

// PinnedTLSConfig builds a tls.Config enforcing VerifyConnection SHA-256 certificate pinning.
func PinnedTLSConfig(caSHA256Hex string, base *tls.Config) (*tls.Config, error) {
	pinHex := strings.ToLower(strings.TrimSpace(caSHA256Hex))
	var cfg *tls.Config
	if base != nil {
		cfg = base.Clone()
	} else {
		cfg = &tls.Config{MinVersion: tls.VersionTLS12}
	}
	if pinHex == "" {
		return cfg, nil
	}
	wantPin, err := hex.DecodeString(pinHex)
	if err != nil || len(wantPin) != 32 {
		return nil, NewDomainError(CodeTLSPinMismatch, "invalid tls sha256 pin")
	}
	// VerifyConnection inspects PeerCertificates directly and validates chain + pin.
	cfg.InsecureSkipVerify = true
	cfg.VerifyConnection = func(cs tls.ConnectionState) error {
		if len(cs.PeerCertificates) == 0 {
			return NewDomainError(CodeTLSPinMismatch, "missing peer certificate")
		}
		leaf := cs.PeerCertificates[0]
		if cs.ServerName != "" {
			if err := leaf.VerifyHostname(cs.ServerName); err != nil {
				return WrapDomainError(CodeTLSPinMismatch, "tls hostname mismatch", err)
			}
		}
		matchedPin := false
		roots := x509.NewCertPool()
		inter := x509.NewCertPool()
		for idx, cert := range cs.PeerCertificates {
			sum := sha256.Sum256(cert.Raw)
			if bytes.Equal(sum[:], wantPin) {
				matchedPin = true
				roots.AddCert(cert)
			} else if idx > 0 {
				inter.AddCert(cert)
			}
		}
		if !matchedPin {
			return NewDomainError(CodeTLSPinMismatch, "server certificate chain does not match ca_sha256 pin")
		}
		opts := x509.VerifyOptions{
			DNSName:       cs.ServerName,
			Roots:         roots,
			Intermediates: inter,
		}
		if _, err := leaf.Verify(opts); err != nil {
			return WrapDomainError(CodeTLSPinMismatch, "pinned certificate chain verification failed", err)
		}
		return nil
	}
	return cfg, nil
}

// DiscoverSRV queries _toned._tcp.<domain> SRV + TXT records concurrently with 1200ms timeout.
func DiscoverSRV(ctx context.Context, resolver SRVResolver, domains []string) (EndpointConfig, error) {
	if resolver == nil {
		resolver = net.DefaultResolver
	}
	clean := make([]string, 0, len(domains))
	seen := make(map[string]struct{}, len(domains))
	for _, d := range domains {
		d = strings.Trim(strings.TrimSpace(d), ".")
		if d == "" {
			continue
		}
		if _, ok := seen[d]; ok {
			continue
		}
		seen[d] = struct{}{}
		clean = append(clean, d)
	}
	if len(clean) == 0 {
		return EndpointConfig{}, fmt.Errorf("no search domains configured")
	}

	cctx, cancel := context.WithTimeout(ctx, 1200*time.Millisecond)
	defer cancel()

	type result struct {
		cfg EndpointConfig
		err error
	}
	ch := make(chan result, len(clean))
	var wg sync.WaitGroup
	for _, domain := range clean {
		wg.Add(1)
		go func(dom string) {
			defer wg.Done()
			_, srvs, err := resolver.LookupSRV(cctx, "toned", "tcp", dom)
			if err != nil || len(srvs) == 0 {
				ch <- result{err: fmt.Errorf("srv lookup %s: %w", dom, err)}
				return
			}
			best := srvs[0]
			for _, cand := range srvs[1:] {
				if cand.Priority < best.Priority || (cand.Priority == best.Priority && cand.Weight > best.Weight) {
					best = cand
				}
			}
			host := strings.TrimRight(best.Target, ".")
			cfg := EndpointConfig{
				URL:    fmt.Sprintf("https://%s:%d", host, best.Port),
				Source: "p1_dns_srv",
			}
			if txts, tErr := resolver.LookupTXT(cctx, "_toned._tcp."+dom); tErr == nil {
				for _, txt := range txts {
					for _, part := range strings.Split(txt, ";") {
						kv := strings.SplitN(strings.TrimSpace(part), "=", 2)
						if len(kv) != 2 {
							continue
						}
						switch strings.ToLower(strings.TrimSpace(kv[0])) {
						case "tenant", "tenant_code":
							cfg.TenantCode = strings.TrimSpace(kv[1])
						case "ca_sha256", "pin":
							cfg.CASHA256 = strings.ToLower(strings.TrimSpace(kv[1]))
						}
					}
				}
			}
			ch <- result{cfg: cfg}
		}(domain)
	}
	wg.Wait()
	close(ch)

	for r := range ch {
		if r.err == nil && r.cfg.URL != "" {
			return r.cfg, nil
		}
	}
	return EndpointConfig{}, fmt.Errorf("no _toned._tcp SRV record found")
}

// ReadResolvSearchDomains reads DHCP search/domain suffixes from /etc/resolv.conf.
func ReadResolvSearchDomains() []string {
	raw, err := os.ReadFile("/etc/resolv.conf")
	if err != nil {
		return nil
	}
	var out []string
	for _, line := range strings.Split(string(raw), "\n") {
		line = strings.TrimSpace(line)
		if line == "" || strings.HasPrefix(line, "#") || strings.HasPrefix(line, ";") {
			continue
		}
		fields := strings.Fields(line)
		if len(fields) >= 2 && (fields[0] == "search" || fields[0] == "domain") {
			for _, f := range fields[1:] {
				if trimmed := strings.Trim(f, "."); trimmed != "" {
					out = append(out, trimmed)
				}
			}
		}
	}
	return out
}

// Standard 6-bit port map for compact 8-char Base32 onprem short codes.
var compactPortTable = []int{
	8443, 443, 8080, 8081, 80,
}

var shortCodeBase32 = base32.StdEncoding.WithPadding(base32.NoPadding)

// CRC8Maxim computes standard CRC-8/MAXIM (polynomial 0x31, reflected 0x8C).
func CRC8Maxim(data []byte) byte {
	var crc byte
	for _, b := range data {
		crc ^= b
		for i := 0; i < 8; i++ {
			if crc&0x01 != 0 {
				crc = (crc >> 1) ^ 0x8C
			} else {
				crc >>= 1
			}
		}
	}
	return crc
}

// EncodeOnPremShortCode encodes an internal IPv4 + port into an offline Base32 short code with CRC-8/MAXIM.
// Intranet RFC1918/loopback addresses with standard/offset ports fit into an exact 8-char Base32 token;
// general IPv4 addresses or custom ports use the 10-char 48-bit Base32 envelope.
func EncodeOnPremShortCode(ipStr string, port int) (string, error) {
	addr, err := netip.ParseAddr(strings.TrimSpace(ipStr))
	if err != nil || !addr.Is4() {
		return "", fmt.Errorf("invalid ipv4 address %q", ipStr)
	}
	if port <= 0 || port > 65535 {
		return "", fmt.Errorf("invalid port %d", port)
	}
	v4 := addr.As4()
	if portIdx, ok := encodeCompactPort(port); ok {
		if classBits, host24, fits := packIntranet26(v4); fits {
			// 40-bit layout: [2b class | 24b host | 6b portIdx | 8b CRC-8/MAXIM]
			hi32 := (uint32(classBits) << 30) | (host24 << 6) | uint32(portIdx&0x3f)
			var payload [5]byte
			binary.BigEndian.PutUint32(payload[0:4], hi32)
			payload[4] = CRC8Maxim(payload[0:4])
			return shortCodeBase32.EncodeToString(payload[:]), nil
		}
	}
	// 48-bit layout: [32b IPv4 | 8b portCode | 8b CRC-8/MAXIM] -> 10 Base32 chars.
	var payload [6]byte
	copy(payload[0:4], v4[:])
	portIdx, ok := encodeFullPortByte(port)
	if !ok {
		return "", fmt.Errorf("port %d outside short-code range", port)
	}
	payload[4] = portIdx
	payload[5] = CRC8Maxim(payload[0:5])
	return shortCodeBase32.EncodeToString(payload[:]), nil
}

// DecodeOnPremShortCode verifies CRC-8/MAXIM and reconstructs https://<ip>:<port> offline.
func DecodeOnPremShortCode(code string) (EndpointConfig, error) {
	norm := strings.ToUpper(strings.TrimSpace(code))
	norm = strings.ReplaceAll(norm, "-", "")
	norm = strings.ReplaceAll(norm, " ", "")
	raw, err := shortCodeBase32.DecodeString(norm)
	if err != nil {
		return EndpointConfig{}, fmt.Errorf("decode short code: %w", err)
	}
	switch len(raw) {
	case 5:
		if raw[4] != CRC8Maxim(raw[0:4]) {
			return EndpointConfig{}, fmt.Errorf("short code crc8/maxim mismatch")
		}
		hi32 := binary.BigEndian.Uint32(raw[0:4])
		classBits := byte((hi32 >> 30) & 0x03)
		host24 := (hi32 >> 6) & 0x00ffffff
		portIdx := int(hi32 & 0x3f)
		v4, ok := unpackIntranet26(classBits, host24)
		if !ok {
			return EndpointConfig{}, fmt.Errorf("invalid compact ipv4 class")
		}
		port, ok := decodeCompactPort(portIdx)
		if !ok {
			return EndpointConfig{}, fmt.Errorf("invalid compact port index")
		}
		ip := net.IPv4(v4[0], v4[1], v4[2], v4[3]).String()
		return EndpointConfig{
			URL:        fmt.Sprintf("https://%s:%d", ip, port),
			TenantCode: "local",
			Source:     "p2_onprem_short_code",
		}, nil
	case 6:
		if raw[5] != CRC8Maxim(raw[0:5]) {
			return EndpointConfig{}, fmt.Errorf("short code crc8/maxim mismatch")
		}
		port, ok := decodeFullPortByte(raw[4])
		if !ok {
			return EndpointConfig{}, fmt.Errorf("invalid port index %d", raw[4])
		}
		ip := net.IPv4(raw[0], raw[1], raw[2], raw[3]).String()
		return EndpointConfig{
			URL:        fmt.Sprintf("https://%s:%d", ip, port),
			TenantCode: "local",
			Source:     "p2_onprem_short_code",
		}, nil
	default:
		return EndpointConfig{}, fmt.Errorf("invalid short code length %d", len(raw))
	}
}

func packIntranet26(v4 [4]byte) (classBits byte, host24 uint32, ok bool) {
	switch {
	case v4[0] == 10:
		return 0, (uint32(v4[1]) << 16) | (uint32(v4[2]) << 8) | uint32(v4[3]), true
	case v4[0] == 172 && v4[1] >= 16 && v4[1] <= 31:
		return 1, (uint32(v4[1]-16) << 16) | (uint32(v4[2]) << 8) | uint32(v4[3]), true
	case v4[0] == 192 && v4[1] == 168:
		return 2, (uint32(v4[2]) << 8) | uint32(v4[3]), true
	case v4[0] == 127:
		return 3, (uint32(v4[1]) << 16) | (uint32(v4[2]) << 8) | uint32(v4[3]), true
	default:
		return 0, 0, false
	}
}

func unpackIntranet26(classBits byte, host24 uint32) ([4]byte, bool) {
	switch classBits {
	case 0:
		return [4]byte{10, byte(host24 >> 16), byte(host24 >> 8), byte(host24)}, true
	case 1:
		b1 := byte((host24 >> 16) & 0x0f)
		return [4]byte{172, 16 + b1, byte(host24 >> 8), byte(host24)}, true
	case 2:
		if host24 > 0xffff {
			return [4]byte{}, false
		}
		return [4]byte{192, 168, byte(host24 >> 8), byte(host24)}, true
	case 3:
		return [4]byte{127, byte(host24 >> 16), byte(host24 >> 8), byte(host24)}, true
	default:
		return [4]byte{}, false
	}
}

func encodeCompactPort(port int) (int, bool) {
	for i, p := range compactPortTable {
		if p == port {
			return i, true
		}
	}
	if port >= 8400 && port < 8400+(64-len(compactPortTable)) {
		return len(compactPortTable) + (port - 8400), true
	}
	return 0, false
}

func decodeCompactPort(idx int) (int, bool) {
	if idx < 0 || idx >= 64 {
		return 0, false
	}
	if idx < len(compactPortTable) {
		return compactPortTable[idx], true
	}
	return 8400 + (idx - len(compactPortTable)), true
}

func encodeFullPortByte(port int) (byte, bool) {
	for i, p := range compactPortTable {
		if p == port {
			return byte(i), true
		}
	}
	if port >= 8000 && port <= 8250 {
		return byte(len(compactPortTable) + (port - 8000)), true
	}
	return 0, false
}

func decodeFullPortByte(idx byte) (int, bool) {
	i := int(idx)
	if i < len(compactPortTable) {
		return compactPortTable[i], true
	}
	p := 8000 + (i - len(compactPortTable))
	if p > 8250 {
		return 0, false
	}
	return p, true
}

// ResolveCloudShortCode queries the cloud discovery portal for a 6-8 character org code.
func ResolveCloudShortCode(ctx context.Context, portalURL, code string, hc *http.Client) (EndpointConfig, error) {
	norm := strings.ToUpper(strings.TrimSpace(code))
	stripped := strings.ReplaceAll(norm, "-", "")
	if len(stripped) < 6 || len(stripped) > 8 {
		return EndpointConfig{}, fmt.Errorf("cloud short code must be 6-8 characters")
	}
	for _, r := range stripped {
		if !((r >= 'A' && r <= 'Z') || (r >= '0' && r <= '9')) {
			return EndpointConfig{}, fmt.Errorf("cloud short code contains invalid character %q", r)
		}
	}
	base := strings.TrimRight(strings.TrimSpace(portalURL), "/")
	if base == "" {
		return EndpointConfig{}, fmt.Errorf("cloud portal url required")
	}
	if hc == nil {
		hc = &http.Client{Timeout: 3 * time.Second}
	}
	endpoint := base + "/api/v1/discover?code=" + url.QueryEscape(norm)
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, endpoint, nil)
	if err != nil {
		return EndpointConfig{}, err
	}
	resp, err := hc.Do(req)
	if err != nil {
		return EndpointConfig{}, fmt.Errorf("cloud discover request: %w", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return EndpointConfig{}, fmt.Errorf("cloud discover status %d", resp.StatusCode)
	}
	body, err := io.ReadAll(io.LimitReader(resp.Body, 16384))
	if err != nil {
		return EndpointConfig{}, err
	}
	var cfg EndpointConfig
	if err := json.Unmarshal(body, &cfg); err != nil {
		return EndpointConfig{}, fmt.Errorf("decode cloud discover payload: %w", err)
	}
	cfg.URL = strings.TrimRight(strings.TrimSpace(cfg.URL), "/")
	if cfg.URL == "" {
		return EndpointConfig{}, fmt.Errorf("cloud discover returned empty url")
	}
	if cfg.TenantCode == "" {
		cfg.TenantCode = norm
	}
	cfg.Source = "p2_cloud_short_code"
	return cfg, nil
}

type udpMDNSResolver struct{}

// DiscoverLocal queries _toned._tcp.local. over multicast UDP 224.0.0.251:5353 with 1500ms timeout.
func (udpMDNSResolver) DiscoverLocal(ctx context.Context) (EndpointConfig, error) {
	cctx, cancel := context.WithTimeout(ctx, 1500*time.Millisecond)
	defer cancel()

	conn, err := net.ListenUDP("udp4", &net.UDPAddr{IP: net.IPv4zero, Port: 0})
	if err != nil {
		return EndpointConfig{}, fmt.Errorf("listen mdns socket: %w", err)
	}
	defer conn.Close()

	if dl, ok := cctx.Deadline(); ok {
		if sErr := conn.SetDeadline(dl); sErr != nil {
			return EndpointConfig{}, sErr
		}
	}

	query := buildMDNSQuery("_toned._tcp.local")
	dst := &net.UDPAddr{IP: net.IPv4(224, 0, 0, 251), Port: 5353}
	if _, err := conn.WriteToUDP(query, dst); err != nil {
		return EndpointConfig{}, fmt.Errorf("send mdns query: %w", err)
	}

	buf := make([]byte, 2048)
	for {
		n, _, rErr := conn.ReadFromUDP(buf)
		if rErr != nil {
			return EndpointConfig{}, fmt.Errorf("mdns timeout or read error: %w", rErr)
		}
		if cfg, ok := parseMDNSResponse(buf[:n]); ok {
			return cfg, nil
		}
	}
}

func buildMDNSQuery(qname string) []byte {
	var b bytes.Buffer
	b.Write([]byte{0x00, 0x00, 0x00, 0x00, 0x00, 0x01, 0x00, 0x00, 0x00, 0x00, 0x00, 0x00})
	for _, label := range strings.Split(strings.Trim(qname, "."), ".") {
		b.WriteByte(byte(len(label)))
		b.WriteString(label)
	}
	b.WriteByte(0)
	// QTYPE=PTR (12), QCLASS=IN (1)
	b.Write([]byte{0x00, 0x0c, 0x00, 0x01})
	return b.Bytes()
}

func parseMDNSResponse(pkt []byte) (EndpointConfig, bool) {
	if len(pkt) < 12 {
		return EndpointConfig{}, false
	}
	qd := int(binary.BigEndian.Uint16(pkt[4:6]))
	an := int(binary.BigEndian.Uint16(pkt[6:8]))
	ns := int(binary.BigEndian.Uint16(pkt[8:10]))
	ar := int(binary.BigEndian.Uint16(pkt[10:12]))
	off := 12
	for i := 0; i < qd; i++ {
		_, next, ok := skipDNSName(pkt, off)
		if !ok || next+4 > len(pkt) {
			return EndpointConfig{}, false
		}
		off = next + 4
	}
	var host string
	var port uint16
	var ipStr string
	var tenant string
	total := an + ns + ar
	for i := 0; i < total; i++ {
		_, next, ok := skipDNSName(pkt, off)
		if !ok || next+10 > len(pkt) {
			break
		}
		rtype := binary.BigEndian.Uint16(pkt[next : next+2])
		rdlen := int(binary.BigEndian.Uint16(pkt[next+8 : next+10]))
		rdataOff := next + 10
		if rdataOff+rdlen > len(pkt) {
			break
		}
		switch rtype {
		case 33: // SRV
			if rdlen >= 6 {
				port = binary.BigEndian.Uint16(pkt[rdataOff+4 : rdataOff+6])
				if target, _, tok := readDNSName(pkt, rdataOff+6); tok {
					host = strings.TrimRight(target, ".")
				}
			}
		case 1: // A
			if rdlen == 4 {
				ipStr = net.IPv4(pkt[rdataOff], pkt[rdataOff+1], pkt[rdataOff+2], pkt[rdataOff+3]).String()
			}
		case 16: // TXT
			pos := rdataOff
			end := rdataOff + rdlen
			for pos < end {
				ln := int(pkt[pos])
				pos++
				if pos+ln > end {
					break
				}
				txt := string(pkt[pos : pos+ln])
				if k, v, found := strings.Cut(txt, "="); found && strings.EqualFold(k, "tenant") {
					tenant = v
				}
				pos += ln
			}
		}
		off = rdataOff + rdlen
	}
	if port == 0 {
		return EndpointConfig{}, false
	}
	target := ipStr
	if target == "" {
		target = host
	}
	if target == "" {
		return EndpointConfig{}, false
	}
	return EndpointConfig{
		URL:        "https://" + target + ":" + strconv.Itoa(int(port)),
		TenantCode: tenant,
		Source:     "p3_mdns",
	}, true
}

func skipDNSName(pkt []byte, off int) (string, int, bool) {
	return readDNSName(pkt, off)
}

func readDNSName(pkt []byte, off int) (string, int, bool) {
	var labels []string
	cur := off
	jumped := false
	endOff := off
	for steps := 0; steps < 64 && cur < len(pkt); steps++ {
		ln := int(pkt[cur])
		if ln == 0 {
			if !jumped {
				endOff = cur + 1
			}
			return strings.Join(labels, "."), endOff, true
		}
		if ln&0xc0 == 0xc0 {
			if cur+1 >= len(pkt) {
				return "", 0, false
			}
			ptr := int(binary.BigEndian.Uint16(pkt[cur:cur+2]) & 0x3fff)
			if !jumped {
				endOff = cur + 2
			}
			cur = ptr
			jumped = true
			continue
		}
		cur++
		if cur+ln > len(pkt) {
			return "", 0, false
		}
		labels = append(labels, string(pkt[cur:cur+ln]))
		cur += ln
		if !jumped {
			endOff = cur
		}
	}
	return "", 0, false
}

// DiscoverEndpoint executes the strict 4-level discovery pipeline (P0 -> P1 -> P2 -> P3).
func DiscoverEndpoint(ctx context.Context, opts DiscoverOpts) (EndpointConfig, error) {
	// P0: Read-only pre-provisioned endpoint.json
	p0Path := opts.EndpointFilePath
	if strings.TrimSpace(p0Path) == "" {
		p0Path = DefaultEndpointPath()
	}
	if cfg, err := LoadEndpointFile(p0Path); err == nil {
		return cfg, nil
	} else if HasCode(err, CodeTLSPinMismatch) {
		return EndpointConfig{}, err
	}

	// P1: DHCP Search Suffix DNS SRV
	domains := opts.SearchDomains
	if len(domains) == 0 {
		domains = ReadResolvSearchDomains()
	}
	if len(domains) > 0 {
		if cfg, err := DiscoverSRV(ctx, opts.SRV, domains); err == nil {
			return cfg, nil
		}
	}

	// P2: Cloud or On-Prem short code
	if code := strings.TrimSpace(opts.ShortCode); code != "" {
		if opts.Edition == "cloud" {
			if cfg, err := ResolveCloudShortCode(ctx, opts.CloudPortalURL, code, opts.HTTPClient); err == nil {
				return cfg, nil
			}
		} else {
			if cfg, err := DecodeOnPremShortCode(code); err == nil {
				return cfg, nil
			}
		}
	}

	// P3: Local mDNS _toned._tcp.local. fallback
	mdns := opts.MDNS
	if mdns == nil {
		mdns = udpMDNSResolver{}
	}
	if cfg, err := mdns.DiscoverLocal(ctx); err == nil {
		return cfg, nil
	}
	return EndpointConfig{}, fmt.Errorf("endpoint discovery failed across P0-P3")
}
