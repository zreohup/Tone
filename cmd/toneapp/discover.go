package main

import (
	"bufio"
	"bytes"
	"context"
	"crypto/sha256"
	"crypto/tls"
	"encoding/base32"
	"encoding/binary"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"time"
)

// EndpointConfig matches P0 system readonly endpoint.json schema.
type EndpointConfig struct {
	URL          string   `json:"url"`
	TenantCode   string   `json:"tenant_code"`
	CASHA256     string   `json:"ca_sha256,omitempty"`
	CASHA256Pins []string `json:"ca_sha256_pins,omitempty"`
}

// BrandMeta holds white-label brand metadata returned by GET /api/v1/meta.
type BrandMeta struct {
	Name    string `json:"name"`
	LogoURL string `json:"logo_url"`
}

// MetaView is returned to the WebView frontend by Bridge.Discover.
type MetaView struct {
	Endpoint      string    `json:"endpoint"`
	Source        string    `json:"source"`
	TenantCode    string    `json:"tenant_code"`
	Edition       string    `json:"edition"`
	OpsEnabled    bool      `json:"ops_enabled"`
	TLSCertSHA256 string    `json:"tls_cert_sha256,omitempty"`
	ServerUnixMs  int64     `json:"server_unix_ms,omitempty"`
	MinClientVer  string    `json:"min_client_ver"`
	Brand         BrandMeta `json:"brand"`
	VDIEnabled    bool      `json:"vdi_enabled"`
	PinnedCA      bool      `json:"pinned_ca"`
}

// DiscoverOpts overrides system paths and network probes for configuration or testing.
type DiscoverOpts struct {
	EndpointFile     string
	ResolvConfPath   string
	SearchDomains    []string
	CloudDiscoverURL string
	MDNSAddr         string
	DisableMDNS      bool
	AllowHTTP        bool
}

var stdPortTable = []uint16{8443, 443, 8080, 8081, 8444, 9443, 8000, 8843, 9000, 9080, 9090, 7443, 8445, 8446, 8447, 8448}
var base32NoPad = base32.StdEncoding.WithPadding(base32.NoPadding)

func defaultEndpointFilePath() string {
	if env := strings.TrimSpace(os.Getenv("TONE_ENDPOINT_FILE")); env != "" {
		return env
	}
	switch runtime.GOOS {
	case "darwin":
		return "/Library/Application Support/Tone/endpoint.json"
	case "windows":
		pd := os.Getenv("ProgramData")
		if pd == "" {
			pd = `C:\ProgramData`
		}
		return filepath.Join(pd, "Tone", "endpoint.json")
	default:
		return "/etc/tone/endpoint.json"
	}
}

func crc8Maxim(data []byte) byte {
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

// EncodeOnpremShortCode encodes an internal IPv4 and standard port into an 8-char Base32 CRC-8/MAXIM code.
func EncodeOnpremShortCode(ip net.IP, port uint16) (string, error) {
	v4 := ip.To4()
	if v4 == nil {
		return "", errors.New("ipv4 address required")
	}
	portIdx := -1
	for i, p := range stdPortTable {
		if p == port {
			portIdx = i
			break
		}
	}
	if portIdx >= 0 {
		var buf [5]byte
		copy(buf[0:4], v4)
		crc := crc8Maxim([]byte{v4[0], v4[1], v4[2], v4[3], byte(portIdx)})
		buf[4] = byte(portIdx<<4) | (crc & 0x0F)
		return base32NoPad.EncodeToString(buf[:]), nil
	}
	var buf [6]byte
	copy(buf[0:4], v4)
	portByte := byte(0)
	if port >= 8000 && port <= 8255 {
		portByte = byte(port - 8000)
	} else {
		return "", fmt.Errorf("unsupported short-code port %d", port)
	}
	buf[4] = portByte
	buf[5] = crc8Maxim(buf[0:5])
	return base32NoPad.EncodeToString(buf[:]), nil
}

// DecodeOnpremShortCode decodes an 8-char (or 10-char) Base32 offline arithmetic code into https://<ip>:<port>.
func DecodeOnpremShortCode(code string) (string, error) {
	norm := strings.ToUpper(strings.TrimSpace(code))
	norm = strings.ReplaceAll(norm, "-", "")
	raw, err := base32NoPad.DecodeString(norm)
	if err != nil {
		return "", fmt.Errorf("invalid base32 short code: %w", err)
	}
	switch len(raw) {
	case 5:
		portIdx := int(raw[4] >> 4)
		gotNib := raw[4] & 0x0F
		wantCRC := crc8Maxim([]byte{raw[0], raw[1], raw[2], raw[3], byte(portIdx)}) & 0x0F
		if gotNib != wantCRC {
			return "", errors.New("short code crc8 mismatch")
		}
		ip := net.IPv4(raw[0], raw[1], raw[2], raw[3]).String()
		return fmt.Sprintf("https://%s:%d", ip, stdPortTable[portIdx]), nil
	case 6:
		wantCRC := crc8Maxim(raw[0:5])
		if raw[5] != wantCRC {
			return "", errors.New("short code crc8 mismatch")
		}
		ip := net.IPv4(raw[0], raw[1], raw[2], raw[3]).String()
		port := uint16(8000) + uint16(raw[4])
		return fmt.Sprintf("https://%s:%d", ip, port), nil
	default:
		return "", errors.New("invalid short code payload length")
	}
}

func parseCAPins(single string, extra []string) ([]string, error) {
	seen := make(map[string]struct{})
	var pins []string
	addParts := func(raw string) error {
		for _, part := range strings.Split(raw, ",") {
			pin := strings.ToLower(strings.TrimSpace(part))
			if pin == "" {
				continue
			}
			if _, err := hex.DecodeString(pin); err != nil || len(pin) != 64 {
				return errors.New("invalid ca_sha256 pin format")
			}
			if _, dup := seen[pin]; !dup {
				seen[pin] = struct{}{}
				pins = append(pins, pin)
			}
		}
		return nil
	}
	if err := addParts(single); err != nil {
		return nil, err
	}
	for _, item := range extra {
		if err := addParts(item); err != nil {
			return nil, err
		}
	}
	return pins, nil
}

func buildPinnedTLSConfig(caSHA256Hex string, extraPins ...string) (*tls.Config, error) {
	pins, err := parseCAPins(caSHA256Hex, extraPins)
	if err != nil {
		return nil, err
	}
	tlsCfg := &tls.Config{
		MinVersion: tls.VersionTLS12,
	}
	if len(pins) > 0 {
		pinSet := make(map[string]struct{}, len(pins))
		for _, p := range pins {
			pinSet[p] = struct{}{}
		}
		// Accept self-signed private enterprise CAs ONLY when exact SHA-256 fingerprint matches any pinned CA.
		tlsCfg.InsecureSkipVerify = true
		tlsCfg.VerifyConnection = func(cs tls.ConnectionState) error {
			for _, cert := range cs.PeerCertificates {
				sum := sha256.Sum256(cert.Raw)
				if _, ok := pinSet[hex.EncodeToString(sum[:])]; ok {
					return nil
				}
			}
			return fmt.Errorf("tls_pin_mismatch: peer certificate sha256 does not match any pinned CA (%d configured)", len(pins))
		}
	}
	return tlsCfg, nil
}

// BuildPinnedHTTPClient creates an HTTP client enforcing Root/Leaf CA SHA-256 pinning (single or comma-separated pins).
func BuildPinnedHTTPClient(caSHA256Hex string, timeout time.Duration) (*http.Client, error) {
	return BuildPinnedHTTPClientMulti(caSHA256Hex, nil, timeout)
}

// BuildPinnedHTTPClientMulti creates an HTTP client enforcing Root/Leaf CA SHA-256 pinning across primary and secondary pins.
func BuildPinnedHTTPClientMulti(caSHA256Hex string, extraPins []string, timeout time.Duration) (*http.Client, error) {
	tlsCfg, err := buildPinnedTLSConfig(caSHA256Hex, extraPins...)
	if err != nil {
		return nil, err
	}
	tr := &http.Transport{
		TLSClientConfig:     tlsCfg,
		TLSHandshakeTimeout: 3 * time.Second,
	}
	return &http.Client{
		Timeout:   timeout,
		Transport: tr,
	}, nil
}

func readSearchDomains(resolvPath string) []string {
	if resolvPath == "" {
		resolvPath = "/etc/resolv.conf"
	}
	f, err := os.Open(resolvPath)
	if err != nil {
		return nil
	}
	defer f.Close()
	var domains []string
	seen := make(map[string]struct{})
	sc := bufio.NewScanner(f)
	for sc.Scan() {
		line := strings.TrimSpace(sc.Text())
		if line == "" || strings.HasPrefix(line, "#") || strings.HasPrefix(line, ";") {
			continue
		}
		fields := strings.Fields(line)
		if len(fields) < 2 {
			continue
		}
		if fields[0] == "search" || fields[0] == "domain" {
			for _, d := range fields[1:] {
				clean := strings.TrimSuffix(strings.TrimSpace(d), ".")
				if clean == "" || clean == "local" {
					continue
				}
				if _, ok := seen[clean]; !ok {
					seen[clean] = struct{}{}
					domains = append(domains, clean)
				}
			}
		}
	}
	return domains
}

func probeSRV(ctx context.Context, domains []string) (string, string, string, bool) {
	if len(domains) == 0 {
		return "", "", "", false
	}
	probeCtx, cancel := context.WithTimeout(ctx, 1200*time.Millisecond)
	defer cancel()

	type srvRes struct {
		url        string
		tenantCode string
		caSHA256   string
	}
	ch := make(chan srvRes, len(domains))
	res := net.Resolver{}
	for _, d := range domains {
		domain := d
		go func() {
			_, addrs, err := res.LookupSRV(probeCtx, "toned", "tcp", domain)
			if err != nil || len(addrs) == 0 {
				return
			}
			target := strings.TrimSuffix(addrs[0].Target, ".")
			if target == "" {
				return
			}
			scheme := "https"
			if addrs[0].Port == 80 || addrs[0].Port == 8080 {
				scheme = "http"
			}
			urlStr := fmt.Sprintf("%s://%s:%d", scheme, target, addrs[0].Port)
			var tenantCode, caPin string
			if txts, tErr := res.LookupTXT(probeCtx, "_toned._tcp."+domain); tErr == nil {
				for _, txt := range txts {
					for _, part := range strings.Split(txt, ";") {
						kv := strings.SplitN(strings.TrimSpace(part), "=", 2)
						if len(kv) != 2 {
							continue
						}
						switch kv[0] {
						case "tenant", "tenant_code":
							tenantCode = kv[1]
						case "ca_sha256":
							caPin = kv[1]
						}
					}
				}
			}
			select {
			case ch <- srvRes{url: urlStr, tenantCode: tenantCode, caSHA256: caPin}:
			case <-probeCtx.Done():
			}
		}()
	}
	select {
	case hit := <-ch:
		return hit.url, hit.tenantCode, hit.caSHA256, true
	case <-probeCtx.Done():
		return "", "", "", false
	}
}

func buildMDNSQuery(service string) []byte {
	var buf bytes.Buffer
	buf.Write([]byte{0x00, 0x00, 0x00, 0x00, 0x00, 0x01, 0x00, 0x00, 0x00, 0x00, 0x00, 0x00})
	for _, lbl := range strings.Split(strings.TrimSuffix(service, "."), ".") {
		buf.WriteByte(byte(len(lbl)))
		buf.WriteString(lbl)
	}
	buf.WriteByte(0x00)
	// QTYPE = PTR (12), QCLASS = IN (1)
	buf.Write([]byte{0x00, 0x0C, 0x00, 0x01})
	return buf.Bytes()
}

func probeMDNS(ctx context.Context, addr string) (string, bool) {
	if addr == "" {
		addr = "224.0.0.251:5353"
	}
	rAddr, err := net.ResolveUDPAddr("udp4", addr)
	if err != nil {
		return "", false
	}
	conn, err := net.ListenUDP("udp4", &net.UDPAddr{IP: net.IPv4zero, Port: 0})
	if err != nil {
		return "", false
	}
	defer conn.Close()

	deadline := time.Now().Add(1500 * time.Millisecond)
	if ctxDeadline, ok := ctx.Deadline(); ok && ctxDeadline.Before(deadline) {
		deadline = ctxDeadline
	}
	if err := conn.SetDeadline(deadline); err != nil {
		return "", false
	}
	if _, err := conn.WriteToUDP(buildMDNSQuery("_toned._tcp.local."), rAddr); err != nil {
		return "", false
	}

	pkt := make([]byte, 2048)
	n, src, err := conn.ReadFromUDP(pkt)
	if err != nil || n < 12 {
		return "", false
	}
	// Look for SRV record (type 33) port in minimal DNS answer scan, else use source IP:8443.
	port := uint16(8443)
	for i := 12; i+16 <= n; i++ {
		if pkt[i] == 0x00 && pkt[i+1] == 0x21 && pkt[i+2] == 0x00 && pkt[i+3] == 0x01 {
			rdLen := int(binary.BigEndian.Uint16(pkt[i+8 : i+10]))
			if rdLen >= 6 && i+10+6 <= n {
				port = binary.BigEndian.Uint16(pkt[i+14 : i+16])
				break
			}
		}
	}
	return fmt.Sprintf("https://%s:%d", src.IP.String(), port), true
}

func fetchMeta(ctx context.Context, client *http.Client, baseURL, source, tenantCode string, pinned bool) (MetaView, error) {
	cleanBase := strings.TrimRight(strings.TrimSpace(baseURL), "/")
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, cleanBase+"/api/v1/meta", nil)
	if err != nil {
		return MetaView{}, err
	}
	resp, err := client.Do(req)
	if err != nil {
		if strings.Contains(err.Error(), "tls_pin_mismatch") {
			return MetaView{}, fmt.Errorf("tls_pin_mismatch: %w", err)
		}
		return MetaView{}, err
	}
	defer resp.Body.Close()
	body, err := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	if err != nil {
		return MetaView{}, err
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return MetaView{}, fmt.Errorf("meta HTTP %d: %s", resp.StatusCode, strings.TrimSpace(string(body)))
	}
	var payload struct {
		Edition       string    `json:"edition"`
		OpsEnabled    bool      `json:"ops_enabled"`
		TLSCertSHA256 string    `json:"tls_cert_sha256"`
		ServerUnixMs  int64     `json:"server_unix_ms"`
		TenantCode    string    `json:"tenant_code"`
		MinClientVer  string    `json:"min_client_ver"`
		Brand         BrandMeta `json:"brand"`
		VDIEnabled    bool      `json:"vdi_enabled"`
	}
	if err := json.Unmarshal(body, &payload); err != nil {
		return MetaView{}, fmt.Errorf("decode meta: %w", err)
	}
	certPin := strings.ToLower(strings.TrimSpace(payload.TLSCertSHA256))
	if certPin == "" && resp.TLS != nil && len(resp.TLS.PeerCertificates) > 0 {
		sum := sha256.Sum256(resp.TLS.PeerCertificates[0].Raw)
		certPin = hex.EncodeToString(sum[:])
	}
	resolvedTenant := strings.TrimSpace(tenantCode)
	if resolvedTenant == "" {
		resolvedTenant = strings.TrimSpace(payload.TenantCode)
	}
	return MetaView{
		Endpoint:      cleanBase,
		Source:        source,
		TenantCode:    resolvedTenant,
		Edition:       payload.Edition,
		OpsEnabled:    payload.OpsEnabled,
		TLSCertSHA256: certPin,
		ServerUnixMs:  payload.ServerUnixMs,
		MinClientVer:  payload.MinClientVer,
		Brand:         payload.Brand,
		VDIEnabled:    payload.VDIEnabled,
		PinnedCA:      pinned,
	}, nil
}

// DiscoverEndpoint runs P0 (endpoint.json) -> P1 (DNS SRV) -> P2 (manual code/URL) -> P3 (mDNS) discovery.
func DiscoverEndpoint(ctx context.Context, manualInput string, opts DiscoverOpts) (MetaView, *http.Client, error) {
	input := strings.TrimSpace(manualInput)
	epFile := opts.EndpointFile
	if epFile == "" {
		epFile = defaultEndpointFilePath()
	}

	// P0: System readonly endpoint.json (or user TOFU endpoint.json) + Root/Leaf CA Pinning.
	if input == "" {
		candidateFiles := []struct {
			path   string
			source string
		}{
			{path: epFile, source: "p0_endpoint_file"},
		}
		if opts.EndpointFile == "" {
			if userEP, uErr := userEndpointFilePath(); uErr == nil && userEP != "" && userEP != epFile {
				candidateFiles = append(candidateFiles, struct {
					path   string
					source string
				}{path: userEP, source: "p0_user_tofu"})
			}
		}
		for _, cand := range candidateFiles {
			raw, err := os.ReadFile(cand.path)
			if err != nil {
				continue
			}
			var cfg EndpointConfig
			if jsonErr := json.Unmarshal(raw, &cfg); jsonErr != nil {
				return MetaView{}, nil, fmt.Errorf("parse endpoint.json: %w", jsonErr)
			}
			if strings.TrimSpace(cfg.URL) != "" {
				pins, pErr := parseCAPins(cfg.CASHA256, cfg.CASHA256Pins)
				if pErr != nil {
					return MetaView{}, nil, pErr
				}
				client, cErr := BuildPinnedHTTPClientMulti(cfg.CASHA256, cfg.CASHA256Pins, 3*time.Second)
				if cErr != nil {
					return MetaView{}, nil, cErr
				}
				meta, mErr := fetchMeta(ctx, client, cfg.URL, cand.source, cfg.TenantCode, len(pins) > 0)
				if mErr != nil {
					return MetaView{}, nil, mErr
				}
				return meta, client, nil
			}
		}

		// P1: DHCP search suffix DNS SRV (_toned._tcp.<domain>).
		domains := opts.SearchDomains
		if len(domains) == 0 {
			if envD := strings.TrimSpace(os.Getenv("TONE_SEARCH_DOMAINS")); envD != "" {
				domains = strings.Split(envD, ",")
			} else {
				domains = readSearchDomains(opts.ResolvConfPath)
			}
		}
		if srvURL, tCode, caPin, ok := probeSRV(ctx, domains); ok {
			client, cErr := BuildPinnedHTTPClient(caPin, 3*time.Second)
			if cErr == nil {
				if meta, mErr := fetchMeta(ctx, client, srvURL, "p1_dns_srv", tCode, caPin != ""); mErr == nil {
					return meta, client, nil
				} else if strings.Contains(mErr.Error(), "tls_pin_mismatch") {
					return MetaView{}, nil, mErr
				}
			}
		}
	}

	// P2: Manual URL, onprem 8-char Base32 CRC-8/MAXIM code, or cloud 6~8 char org code.
	if input != "" {
		if strings.HasPrefix(input, "https://") || strings.HasPrefix(input, "http://") {
			client, err := BuildPinnedHTTPClient("", 3*time.Second)
			if err != nil {
				return MetaView{}, nil, err
			}
			meta, err := fetchMeta(ctx, client, input, "p2_manual_url", "", false)
			if err != nil {
				return MetaView{}, nil, err
			}
			return meta, client, nil
		}
		if decodedURL, err := DecodeOnpremShortCode(input); err == nil {
			client, cErr := BuildPinnedHTTPClient("", 3*time.Second)
			if cErr != nil {
				return MetaView{}, nil, cErr
			}
			meta, mErr := fetchMeta(ctx, client, decodedURL, "p2_onprem_code", "local", false)
			if mErr != nil {
				return MetaView{}, nil, mErr
			}
			return meta, client, nil
		}
		cloudDir := opts.CloudDiscoverURL
		if cloudDir == "" {
			cloudDir = strings.TrimSpace(os.Getenv("TONE_CLOUD_DISCOVER_URL"))
		}
		if cloudDir != "" && len(input) >= 6 && len(input) <= 8 {
			client, cErr := BuildPinnedHTTPClient("", 3*time.Second)
			if cErr != nil {
				return MetaView{}, nil, cErr
			}
			reqBody, mErr := json.Marshal(map[string]string{"code": strings.ToUpper(input)})
			if mErr != nil {
				return MetaView{}, nil, mErr
			}
			req, rErr := http.NewRequestWithContext(ctx, http.MethodPost, strings.TrimRight(cloudDir, "/")+"/api/v1/auth/discover", bytes.NewReader(reqBody))
			if rErr != nil {
				return MetaView{}, nil, rErr
			}
			req.Header.Set("Content-Type", "application/json")
			resp, dErr := client.Do(req)
			if dErr != nil {
				return MetaView{}, nil, dErr
			}
			rawResp, readErr := io.ReadAll(io.LimitReader(resp.Body, 1<<16))
			resp.Body.Close()
			if readErr != nil {
				return MetaView{}, nil, readErr
			}
			if resp.StatusCode >= 200 && resp.StatusCode < 300 {
				var resolved EndpointConfig
				if json.Unmarshal(rawResp, &resolved) == nil && resolved.URL != "" {
					pins, pinErr := parseCAPins(resolved.CASHA256, resolved.CASHA256Pins)
					if pinErr != nil {
						return MetaView{}, nil, pinErr
					}
					pinnedClient, pErr := BuildPinnedHTTPClientMulti(resolved.CASHA256, resolved.CASHA256Pins, 3*time.Second)
					if pErr != nil {
						return MetaView{}, nil, pErr
					}
					meta, mErr := fetchMeta(ctx, pinnedClient, resolved.URL, "p2_cloud_code", resolved.TenantCode, len(pins) > 0)
					if mErr != nil {
						return MetaView{}, nil, mErr
					}
					return meta, pinnedClient, nil
				}
			}
		}
		return MetaView{}, nil, errors.New("invalid or unreachable space code")
	}

	// P3: Same-subnet mDNS fallback (_toned._tcp.local., 1500ms).
	if !opts.DisableMDNS {
		if mdnsURL, ok := probeMDNS(ctx, opts.MDNSAddr); ok {
			client, cErr := BuildPinnedHTTPClient("", 3*time.Second)
			if cErr == nil {
				if meta, mErr := fetchMeta(ctx, client, mdnsURL, "p3_mdns", "", false); mErr == nil {
					return meta, client, nil
				}
			}
		}
	}

	return MetaView{}, nil, errors.New("no endpoint discovered via P0-P3")
}
