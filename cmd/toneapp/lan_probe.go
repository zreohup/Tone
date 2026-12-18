package main

import (
	"context"
	"crypto/sha256"
	"crypto/tls"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/netip"
	"net/url"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"time"
)

const (
	lanProbeWorkers      = 64
	lanProbeTotalTimeout = 2500 * time.Millisecond
	lanProbeDialTimeout  = 700 * time.Millisecond
)

// LANNode describes a discovered Tone node on the local network with verified TOFU fingerprint.
type LANNode struct {
	Endpoint      string `json:"endpoint"`
	BrandName     string `json:"brand_name"`
	TenantCode    string `json:"tenant_code"`
	Edition       string `json:"edition"`
	OpsEnabled    bool   `json:"ops_enabled"`
	TLSCertSHA256 string `json:"tls_cert_sha256,omitempty"`
	LatencyMs     int64  `json:"latency_ms"`
}

func userEndpointFilePath() (string, error) {
	if env := strings.TrimSpace(os.Getenv("TONE_USER_ENDPOINT_FILE")); env != "" {
		return env, nil
	}
	cfgDir, err := os.UserConfigDir()
	if err != nil || strings.TrimSpace(cfgDir) == "" {
		home, hErr := os.UserHomeDir()
		if hErr != nil {
			return "", fmt.Errorf("resolve user config dir: %w", hErr)
		}
		cfgDir = filepath.Join(home, ".config")
	}
	return filepath.Join(cfgDir, "Tone", "endpoint.json"), nil
}

func isIgnoredLANIface(name string) bool {
	lower := strings.ToLower(strings.TrimSpace(name))
	for _, prefix := range []string{
		"lo", "docker", "br-", "veth", "cni", "virbr",
		"flannel", "calico", "utun", "awdl", "llw", "bridge",
	} {
		if strings.HasPrefix(lower, prefix) {
			return true
		}
	}
	return false
}

func collectLocalPrivateIPv4s() []netip.Addr {
	ifaces, err := net.Interfaces()
	if err != nil {
		return nil
	}
	var out []netip.Addr
	seen := make(map[netip.Addr]struct{})
	for _, iface := range ifaces {
		if iface.Flags&net.FlagUp == 0 || iface.Flags&net.FlagLoopback != 0 {
			continue
		}
		if isIgnoredLANIface(iface.Name) {
			continue
		}
		addrs, aErr := iface.Addrs()
		if aErr != nil {
			continue
		}
		for _, a := range addrs {
			ipNet, ok := a.(*net.IPNet)
			if !ok || ipNet.IP == nil {
				continue
			}
			v4 := ipNet.IP.To4()
			if v4 == nil {
				continue
			}
			addr, ok := netip.AddrFromSlice(v4)
			if !ok || !addr.IsPrivate() {
				continue
			}
			if _, dup := seen[addr]; !dup {
				seen[addr] = struct{}{}
				out = append(out, addr)
			}
		}
	}
	return out
}

func buildLANProbeTargets(localIPs []netip.Addr) []string {
	seen := make(map[string]struct{}, 512)
	targets := make([]string, 0, 512)
	add := func(u string) {
		if _, ok := seen[u]; !ok {
			seen[u] = struct{}{}
			targets = append(targets, u)
		}
	}
	add("https://127.0.0.1:8443")
	add("http://127.0.0.1:8080")

	subnets := 0
	for _, ip := range localIPs {
		b := ip.As4()
		add(fmt.Sprintf("https://%d.%d.%d.%d:8443", b[0], b[1], b[2], b[3]))
		add(fmt.Sprintf("http://%d.%d.%d.%d:8080", b[0], b[1], b[2], b[3]))
		if subnets >= 2 {
			continue
		}
		subnets++
		for last := 1; last <= 254; last++ {
			host := fmt.Sprintf("%d.%d.%d.%d", b[0], b[1], b[2], last)
			add("https://" + host + ":8443")
			add("http://" + host + ":8080")
		}
	}
	return targets
}

func newTOFUProbeClient(timeout time.Duration) *http.Client {
	tr := &http.Transport{
		DialContext: (&net.Dialer{
			Timeout: timeout,
		}).DialContext,
		TLSHandshakeTimeout: timeout,
		DisableKeepAlives:   true,
		TLSClientConfig: &tls.Config{
			MinVersion:         tls.VersionTLS12,
			InsecureSkipVerify: true, // Leaf SHA-256 is verified against /api/v1/meta tls_cert_sha256.
		},
	}
	return &http.Client{
		Timeout:   timeout,
		Transport: tr,
	}
}

func probeSingleLANTarget(ctx context.Context, client *http.Client, baseURL string) (LANNode, bool) {
	cleanBase := strings.TrimRight(strings.TrimSpace(baseURL), "/")
	if cleanBase == "" {
		return LANNode{}, false
	}
	reqCtx, cancel := context.WithTimeout(ctx, lanProbeDialTimeout)
	defer cancel()

	req, err := http.NewRequestWithContext(reqCtx, http.MethodGet, cleanBase+"/api/v1/meta", nil)
	if err != nil {
		return LANNode{}, false
	}
	start := time.Now()
	resp, err := client.Do(req)
	if err != nil {
		return LANNode{}, false
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return LANNode{}, false
	}
	body, err := io.ReadAll(io.LimitReader(resp.Body, 1<<18))
	if err != nil {
		return LANNode{}, false
	}
	var payload struct {
		Edition       string    `json:"edition"`
		OpsEnabled    bool      `json:"ops_enabled"`
		TLSCertSHA256 string    `json:"tls_cert_sha256"`
		TenantCode    string    `json:"tenant_code"`
		Brand         BrandMeta `json:"brand"`
	}
	if err := json.Unmarshal(body, &payload); err != nil {
		return LANNode{}, false
	}
	edition := strings.ToLower(strings.TrimSpace(payload.Edition))
	if edition != "onprem" && edition != "cloud" {
		return LANNode{}, false
	}

	var leafPin string
	if strings.HasPrefix(cleanBase, "https://") {
		if resp.TLS == nil || len(resp.TLS.PeerCertificates) == 0 {
			return LANNode{}, false
		}
		sum := sha256.Sum256(resp.TLS.PeerCertificates[0].Raw)
		leafPin = hex.EncodeToString(sum[:])
		declared := strings.ToLower(strings.TrimSpace(payload.TLSCertSHA256))
		if declared != "" && declared != leafPin {
			// Reject transparent TLS interception or proxy cert mismatch.
			return LANNode{}, false
		}
	}

	brandName := strings.TrimSpace(payload.Brand.Name)
	if brandName == "" {
		brandName = "Tone"
	}
	tenantCode := strings.TrimSpace(payload.TenantCode)
	if tenantCode == "" {
		tenantCode = "local"
	}
	latency := time.Since(start).Milliseconds()
	if latency < 1 {
		latency = 1
	}
	return LANNode{
		Endpoint:      cleanBase,
		BrandName:     brandName,
		TenantCode:    tenantCode,
		Edition:       edition,
		OpsEnabled:    payload.OpsEnabled,
		TLSCertSHA256: leafPin,
		LatencyMs:     latency,
	}, true
}

// ProbeLANTargets concurrently probes the given candidate URLs with bounded workers and TOFU verification.
func ProbeLANTargets(ctx context.Context, targets []string, maxWorkers int) []LANNode {
	if len(targets) == 0 {
		return nil
	}
	if maxWorkers <= 0 {
		maxWorkers = lanProbeWorkers
	}
	if maxWorkers > len(targets) {
		maxWorkers = len(targets)
	}
	probeCtx, cancel := context.WithTimeout(ctx, lanProbeTotalTimeout)
	defer cancel()

	client := newTOFUProbeClient(lanProbeDialTimeout)
	jobs := make(chan string, len(targets))
	for _, t := range targets {
		jobs <- t
	}
	close(jobs)

	var mu sync.Mutex
	byHost := make(map[string]LANNode)
	var wg sync.WaitGroup
	wg.Add(maxWorkers)
	for i := 0; i < maxWorkers; i++ {
		go func() {
			defer wg.Done()
			for target := range jobs {
				if probeCtx.Err() != nil {
					return
				}
				node, ok := probeSingleLANTarget(probeCtx, client, target)
				if !ok {
					continue
				}
				u, err := url.Parse(node.Endpoint)
				if err != nil {
					continue
				}
				hostKey := u.Hostname()
				mu.Lock()
				prev, exists := byHost[hostKey]
				if !exists || (strings.HasPrefix(node.Endpoint, "https://") && !strings.HasPrefix(prev.Endpoint, "https://")) {
					byHost[hostKey] = node
				}
				mu.Unlock()
			}
		}()
	}
	wg.Wait()

	nodes := make([]LANNode, 0, len(byHost))
	for _, n := range byHost {
		nodes = append(nodes, n)
	}
	sort.Slice(nodes, func(i, j int) bool {
		if nodes[i].LatencyMs != nodes[j].LatencyMs {
			return nodes[i].LatencyMs < nodes[j].LatencyMs
		}
		return nodes[i].Endpoint < nodes[j].Endpoint
	})
	return nodes
}

// ProbeLANNodes scans localhost and local private /24 subnets for Tone endpoints.
func ProbeLANNodes(ctx context.Context) []LANNode {
	targets := buildLANProbeTargets(collectLocalPrivateIPv4s())
	return ProbeLANTargets(ctx, targets, lanProbeWorkers)
}

// SaveTOFUConfig atomically persists a TOFU-pinned endpoint configuration with 0600 permissions.
func SaveTOFUConfig(targetPath string, cfg EndpointConfig) error {
	cleanURL := strings.TrimRight(strings.TrimSpace(cfg.URL), "/")
	if !strings.HasPrefix(cleanURL, "https://") && !strings.HasPrefix(cleanURL, "http://") {
		return errors.New("endpoint url must start with https:// or http://")
	}
	cfg.URL = cleanURL
	if strings.TrimSpace(cfg.TenantCode) == "" {
		cfg.TenantCode = "local"
	}
	pins, err := parseCAPins(cfg.CASHA256, cfg.CASHA256Pins)
	if err != nil {
		return err
	}
	if len(pins) > 0 {
		cfg.CASHA256 = pins[0]
		cfg.CASHA256Pins = pins
	}
	if targetPath == "" {
		targetPath, err = userEndpointFilePath()
		if err != nil {
			return err
		}
	}
	dir := filepath.Dir(targetPath)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return fmt.Errorf("create endpoint config dir: %w", err)
	}
	raw, err := json.MarshalIndent(cfg, "", "  ")
	if err != nil {
		return fmt.Errorf("marshal endpoint config: %w", err)
	}
	raw = append(raw, '\n')

	tmp, err := os.CreateTemp(dir, ".endpoint-*.tmp")
	if err != nil {
		return fmt.Errorf("create temp endpoint file: %w", err)
	}
	tmpName := tmp.Name()
	cleanup := true
	defer func() {
		if cleanup {
			if rmErr := os.Remove(tmpName); rmErr != nil && !errors.Is(rmErr, os.ErrNotExist) {
				return
			}
		}
	}()
	if err := tmp.Chmod(0o600); err != nil {
		if cErr := tmp.Close(); cErr != nil {
			return fmt.Errorf("chmod temp endpoint: %w", err)
		}
		return fmt.Errorf("chmod temp endpoint: %w", err)
	}
	if _, err := tmp.Write(raw); err != nil {
		if cErr := tmp.Close(); cErr != nil {
			return fmt.Errorf("write temp endpoint: %w", err)
		}
		return fmt.Errorf("write temp endpoint: %w", err)
	}
	if err := tmp.Sync(); err != nil {
		if cErr := tmp.Close(); cErr != nil {
			return fmt.Errorf("sync temp endpoint: %w", err)
		}
		return fmt.Errorf("sync temp endpoint: %w", err)
	}
	if err := tmp.Close(); err != nil {
		return fmt.Errorf("close temp endpoint: %w", err)
	}
	if err := os.Rename(tmpName, targetPath); err != nil {
		return fmt.Errorf("atomic replace endpoint config: %w", err)
	}
	cleanup = false
	return nil
}

// ProbeLANNodes discovers Tone nodes on the local network with TOFU TLS certificate verification.
func (b *Bridge) ProbeLANNodes() ([]LANNode, error) {
	ctx, cancel := context.WithTimeout(context.Background(), lanProbeTotalTimeout+300*time.Millisecond)
	defer cancel()
	nodes := ProbeLANNodes(ctx)
	if nodes == nil {
		return []LANNode{}, nil
	}
	return nodes, nil
}

// LanProbe delegates to ProbeLANNodes for callers using the short name.
func (b *Bridge) LanProbe() ([]LANNode, error) {
	return b.ProbeLANNodes()
}

// ConnectLANNode verifies and pins a discovered or user-selected endpoint, persisting it with 0600 permissions.
func (b *Bridge) ConnectLANNode(endpoint, tenantCode, certSHA256 string) (MetaView, error) {
	cleanURL := strings.TrimRight(strings.TrimSpace(endpoint), "/")
	if !strings.HasPrefix(cleanURL, "https://") && !strings.HasPrefix(cleanURL, "http://") {
		return MetaView{}, errors.New("endpoint url must start with https:// or http://")
	}
	pin := strings.ToLower(strings.TrimSpace(certSHA256))
	pins, err := parseCAPins(pin, nil)
	if err != nil {
		return MetaView{}, err
	}
	if strings.HasPrefix(cleanURL, "https://") && len(pins) == 0 {
		return MetaView{}, errors.New("tls_pin_required: https TOFU selection requires 64-hex cert sha256")
	}

	client, err := BuildPinnedHTTPClientMulti(pin, pins, defaultRequestTimeout)
	if err != nil {
		return MetaView{}, err
	}
	ctx, cancel := context.WithTimeout(context.Background(), 4*time.Second)
	defer cancel()

	meta, err := fetchMeta(ctx, client, cleanURL, "lan_tofu", strings.TrimSpace(tenantCode), len(pins) > 0)
	if err != nil {
		return MetaView{}, err
	}
	if len(pins) > 0 && meta.TLSCertSHA256 != "" && !strings.EqualFold(meta.TLSCertSHA256, pins[0]) {
		return MetaView{}, errors.New("tls_pin_mismatch: metadata cert fingerprint differs from pinned cert")
	}
	if meta.TLSCertSHA256 == "" && len(pins) > 0 {
		meta.TLSCertSHA256 = pins[0]
	}

	cfg := EndpointConfig{
		URL:          meta.Endpoint,
		TenantCode:   meta.TenantCode,
		CASHA256:     pin,
		CASHA256Pins: pins,
	}
	savePath := strings.TrimSpace(b.cfg.UserEndpointFile)
	if err := SaveTOFUConfig(savePath, cfg); err != nil {
		return MetaView{}, err
	}

	b.mu.Lock()
	b.meta = meta
	b.baseURL = meta.Endpoint
	b.caSHA256 = pin
	b.caSHA256Pins = pins
	b.httpClient = client
	b.mu.Unlock()
	return meta, nil
}

// SelectEndpoint verifies and pins a discovered endpoint with default tenant code.
func (b *Bridge) SelectEndpoint(rawURL, certSHA256 string) (MetaView, error) {
	return b.ConnectLANNode(rawURL, "", certSHA256)
}
