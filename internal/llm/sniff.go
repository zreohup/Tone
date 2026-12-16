package llm

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/netip"
	"sort"
	"strings"
	"sync"
	"time"
)

const (
	defaultSniffTimeout  = 2200 * time.Millisecond
	maxSniffTimeout      = 2500 * time.Millisecond
	sniffMaxConcurrency  = 8
	sniffMaxResponseSize = 256 * 1024
)

// SniffReq configures an on-premise local/LAN compute and speech port sniff.
type SniffReq struct {
	Hosts   []string
	Timeout time.Duration
	Ports   []SniffPortSpec
}

// SniffPortSpec describes a single service port template to probe.
type SniffPortSpec struct {
	Port     int
	Category string
	Protocol string
	Name     string
}

// SniffEndpoint describes a discovered local inference or speech service.
type SniffEndpoint struct {
	Category     string   `json:"category"`
	Protocol     string   `json:"protocol"`
	Name         string   `json:"name"`
	BaseURL      string   `json:"base_url"`
	Models       []string `json:"models,omitempty"`
	Voices       []string `json:"voices,omitempty"`
	Capabilities []string `json:"capabilities,omitempty"`
	LatencyMs    int64    `json:"latency_ms"`
	Reachable    bool     `json:"reachable"`
}

func defaultSniffPorts() []SniffPortSpec {
	return []SniffPortSpec{
		{Port: 8000, Category: CategoryChat, Protocol: ProtocolStrataLocal, Name: "Strata"},
		{Port: 11434, Category: CategoryChat, Protocol: ProtocolOpenAICompat, Name: "LocalInference"},
		{Port: 8001, Category: CategoryASR, Protocol: "local_asr", Name: "LocalASR"},
		{Port: 8002, Category: CategoryTTS, Protocol: "local_tts", Name: "CosyVoice3"},
		{Port: 8003, Category: CategoryTTS, Protocol: "local_qwen3", Name: "Qwen3-TTS"},
		{Port: 8004, Category: CategoryTTS, Protocol: "local_moss", Name: "OpenMOSS"},
		{Port: 8005, Category: CategoryTTS, Protocol: "local_ming", Name: "Ming-3.0"},
		{Port: 8006, Category: CategoryTTS, Protocol: "local_voxcpm", Name: "VoxCPM2"},
		{Port: 17493, Category: CategoryTTS, Protocol: "openai_tts", Name: "Voicebox"},
	}
}

// SniffLocal probes local and admin-specified LAN hosts for Strata (:8000),
// local inference (:11434), local ASR (:8001), CosyVoice3 (:8002),
// Qwen3-TTS (:8003), OpenMOSS (:8004), Ming-3.0 (:8005), VoxCPM2 (:8006),
// and Voicebox (:17493) services.
func SniffLocal(ctx context.Context, client *http.Client, req SniffReq) ([]SniffEndpoint, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	timeout := req.Timeout
	if timeout <= 0 {
		timeout = defaultSniffTimeout
	}
	if timeout > maxSniffTimeout {
		timeout = maxSniffTimeout
	}
	probeCtx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()

	httpClient := client
	if httpClient == nil {
		httpClient = &http.Client{
			Timeout: timeout,
			Transport: &http.Transport{
				DialContext: (&net.Dialer{
					Timeout: 900 * time.Millisecond,
				}).DialContext,
			},
		}
	}

	hosts := normalizeSniffHosts(req.Hosts)
	ports := req.Ports
	if len(ports) == 0 {
		ports = defaultSniffPorts()
	}

	type probeTask struct {
		host string
		spec SniffPortSpec
	}
	tasks := make([]probeTask, 0, len(hosts)*len(ports))
	for _, h := range hosts {
		for _, spec := range ports {
			if isBlockedControlPort(spec.Port) {
				continue
			}
			tasks = append(tasks, probeTask{host: h, spec: spec})
		}
	}

	sem := make(chan struct{}, sniffMaxConcurrency)
	var mu sync.Mutex
	var wg sync.WaitGroup
	found := make([]SniffEndpoint, 0, len(tasks))

	for _, t := range tasks {
		task := t
		wg.Add(1)
		go func() {
			defer wg.Done()
			select {
			case sem <- struct{}{}:
			case <-probeCtx.Done():
				return
			}
			defer func() { <-sem }()

			ep, ok := sniffOneEndpoint(probeCtx, httpClient, task.host, task.spec)
			if !ok {
				return
			}
			mu.Lock()
			found = append(found, ep)
			mu.Unlock()
		}()
	}
	wg.Wait()

	sort.Slice(found, func(i, j int) bool {
		if found[i].Category != found[j].Category {
			return found[i].Category < found[j].Category
		}
		return found[i].BaseURL < found[j].BaseURL
	})
	return found, nil
}

func normalizeSniffHosts(rawHosts []string) []string {
	seen := make(map[string]struct{}, len(rawHosts)+2)
	out := make([]string, 0, len(rawHosts)+2)
	addHost := func(raw string) {
		h := strings.TrimSpace(raw)
		if h == "" {
			return
		}
		h = strings.TrimPrefix(h, "http://")
		h = strings.TrimPrefix(h, "https://")
		h = strings.TrimRight(h, "/")
		if hostOnly, _, err := net.SplitHostPort(h); err == nil {
			h = hostOnly
		}
		if h == "" || !isAllowedSniffHost(h) {
			return
		}
		key := strings.ToLower(h)
		if _, exists := seen[key]; exists {
			return
		}
		seen[key] = struct{}{}
		out = append(out, h)
	}

	if len(rawHosts) == 0 {
		addHost("127.0.0.1")
		return out
	}
	for _, h := range rawHosts {
		addHost(h)
	}
	if len(out) == 0 {
		addHost("127.0.0.1")
	}
	return out
}

func isAllowedSniffHost(host string) bool {
	if strings.EqualFold(host, "localhost") || strings.EqualFold(host, "host.docker.internal") {
		return true
	}
	addr, err := netip.ParseAddr(host)
	if err != nil {
		// Allow local hostnames without path/query characters.
		return !strings.ContainsAny(host, "/?#@\\ ")
	}
	addr = addr.Unmap()
	if addr.IsLinkLocalUnicast() || addr.IsLinkLocalMulticast() || addr.IsMulticast() || addr.IsUnspecified() {
		return false
	}
	return true
}

func isBlockedControlPort(port int) bool {
	switch port {
	case 8081, 18080, 5432, 6379, 17830:
		return true
	default:
		return port <= 0 || port > 65535
	}
}

func sniffOneEndpoint(ctx context.Context, client *http.Client, host string, spec SniffPortSpec) (SniffEndpoint, bool) {
	baseURL := fmt.Sprintf("http://%s", net.JoinHostPort(host, fmt.Sprintf("%d", spec.Port)))
	start := time.Now()

	switch spec.Category {
	case CategoryChat:
		models, ok := fetchOpenAIModels(ctx, client, baseURL+"/v1/models")
		if !ok && spec.Port == 11434 {
			models, ok = fetchLocalTags(ctx, client, baseURL+"/api/tags")
		}
		if !ok {
			return SniffEndpoint{}, false
		}
		return SniffEndpoint{
			Category:  spec.Category,
			Protocol:  spec.Protocol,
			Name:      spec.Name,
			BaseURL:   baseURL,
			Models:    models,
			LatencyMs: time.Since(start).Milliseconds(),
			Reachable: true,
		}, true

	case CategoryASR:
		if !probeHTTPReachable(ctx, client, baseURL+"/health") &&
			!probeHTTPReachable(ctx, client, baseURL+"/v1/health") &&
			!probeHTTPReachable(ctx, client, baseURL+"/") {
			return SniffEndpoint{}, false
		}
		return SniffEndpoint{
			Category:  spec.Category,
			Protocol:  spec.Protocol,
			Name:      spec.Name,
			BaseURL:   baseURL,
			LatencyMs: time.Since(start).Milliseconds(),
			Reachable: true,
		}, true

	case CategoryTTS:
		voices, declaredCaps, ok := fetchTTSVoices(ctx, client, baseURL)
		if !ok {
			return SniffEndpoint{}, false
		}
		caps := probeTTSCapabilities(ctx, client, baseURL, voices, declaredCaps)
		return SniffEndpoint{
			Category:     spec.Category,
			Protocol:     spec.Protocol,
			Name:         spec.Name,
			BaseURL:      baseURL,
			Voices:       voices,
			Capabilities: caps,
			LatencyMs:    time.Since(start).Milliseconds(),
			Reachable:    true,
		}, true

	default:
		if !probeHTTPReachable(ctx, client, baseURL+"/health") {
			return SniffEndpoint{}, false
		}
		return SniffEndpoint{
			Category:  spec.Category,
			Protocol:  spec.Protocol,
			Name:      spec.Name,
			BaseURL:   baseURL,
			LatencyMs: time.Since(start).Milliseconds(),
			Reachable: true,
		}, true
	}
}

func fetchOpenAIModels(ctx context.Context, client *http.Client, endpoint string) ([]string, bool) {
	body, status, err := httpGetLimited(ctx, client, endpoint)
	if err != nil || status < http.StatusOK || status >= http.StatusMultipleChoices {
		return nil, false
	}
	var payload struct {
		Data []struct {
			ID string `json:"id"`
		} `json:"data"`
	}
	if unmarshalErr := json.Unmarshal(body, &payload); unmarshalErr != nil {
		return nil, false
	}
	models := make([]string, 0, len(payload.Data))
	for _, item := range payload.Data {
		if id := strings.TrimSpace(item.ID); id != "" {
			models = append(models, id)
		}
	}
	return models, true
}

func fetchLocalTags(ctx context.Context, client *http.Client, endpoint string) ([]string, bool) {
	body, status, err := httpGetLimited(ctx, client, endpoint)
	if err != nil || status < http.StatusOK || status >= http.StatusMultipleChoices {
		return nil, false
	}
	var payload struct {
		Models []struct {
			Name string `json:"name"`
		} `json:"models"`
	}
	if unmarshalErr := json.Unmarshal(body, &payload); unmarshalErr != nil {
		return nil, false
	}
	models := make([]string, 0, len(payload.Models))
	for _, item := range payload.Models {
		if name := strings.TrimSpace(item.Name); name != "" {
			models = append(models, name)
		}
	}
	return models, true
}

func fetchTTSVoices(ctx context.Context, client *http.Client, baseURL string) ([]string, []string, bool) {
	paths := []string{"/v1/voices", "/speakers", "/health", "/"}
	for _, p := range paths {
		body, status, err := httpGetLimited(ctx, client, baseURL+p)
		if err != nil || status < http.StatusOK || status >= http.StatusBadRequest {
			continue
		}
		voices := parseVoiceList(body)
		caps := parseCapabilityList(body)
		return voices, caps, true
	}
	return nil, nil, false
}

func probeTTSCapabilities(ctx context.Context, client *http.Client, baseURL string, voices, declared []string) []string {
	seen := make(map[string]struct{}, 4)
	addCap := func(c string) {
		c = strings.ToLower(strings.TrimSpace(c))
		if c != "" {
			seen[c] = struct{}{}
		}
	}
	for _, c := range declared {
		addCap(c)
	}
	if len(voices) > 0 {
		addCap("preset")
	}

	probeCap := func(path string) bool {
		pCtx, cancel := context.WithTimeout(ctx, 400*time.Millisecond)
		defer cancel()
		_, status, err := httpGetLimited(pCtx, client, baseURL+path)
		if err != nil {
			return false
		}
		return status >= http.StatusOK && status < http.StatusInternalServerError && status != http.StatusNotFound
	}

	if _, ok := seen["voice_design"]; !ok {
		if probeCap("/v1/voice-design") || probeCap("/v1/voice/generations") {
			addCap("voice_design")
		}
	}
	if _, ok := seen["zero_shot"]; !ok {
		if probeCap("/inference_zero_shot") || probeCap("/v1/tts/zero_shot") {
			addCap("zero_shot")
		}
	}

	if len(seen) == 0 {
		return nil
	}
	out := make([]string, 0, len(seen))
	for c := range seen {
		out = append(out, c)
	}
	sort.Strings(out)
	return out
}

func parseCapabilityList(body []byte) []string {
	var obj struct {
		Capabilities []string `json:"capabilities"`
	}
	if err := json.Unmarshal(body, &obj); err != nil || len(obj.Capabilities) == 0 {
		return nil
	}
	return cleanStrings(obj.Capabilities)
}

func parseVoiceList(body []byte) []string {
	var arr []string
	if err := json.Unmarshal(body, &arr); err == nil && len(arr) > 0 {
		return cleanStrings(arr)
	}
	var arrObj []struct {
		ID         string `json:"id"`
		Name       string `json:"name"`
		SpeakerRef string `json:"speaker_ref"`
	}
	if err := json.Unmarshal(body, &arrObj); err == nil && len(arrObj) > 0 {
		out := make([]string, 0, len(arrObj))
		for _, item := range arrObj {
			if id := strings.TrimSpace(item.ID); id != "" {
				out = append(out, id)
			} else if ref := strings.TrimSpace(item.SpeakerRef); ref != "" {
				out = append(out, ref)
			} else if name := strings.TrimSpace(item.Name); name != "" {
				out = append(out, name)
			}
		}
		if len(out) > 0 {
			return out
		}
	}
	var obj struct {
		Voices   json.RawMessage `json:"voices"`
		Speakers json.RawMessage `json:"speakers"`
		Data     []struct {
			ID         string `json:"id"`
			Name       string `json:"name"`
			SpeakerRef string `json:"speaker_ref"`
		} `json:"data"`
	}
	if err := json.Unmarshal(body, &obj); err != nil {
		return nil
	}
	if len(obj.Voices) > 0 {
		if parsed := parseVoiceList(obj.Voices); len(parsed) > 0 {
			return parsed
		}
	}
	if len(obj.Speakers) > 0 {
		if parsed := parseVoiceList(obj.Speakers); len(parsed) > 0 {
			return parsed
		}
	}
	out := make([]string, 0, len(obj.Data))
	for _, d := range obj.Data {
		if id := strings.TrimSpace(d.ID); id != "" {
			out = append(out, id)
		} else if ref := strings.TrimSpace(d.SpeakerRef); ref != "" {
			out = append(out, ref)
		} else if name := strings.TrimSpace(d.Name); name != "" {
			out = append(out, name)
		}
	}
	return out
}

func cleanStrings(in []string) []string {
	out := make([]string, 0, len(in))
	for _, s := range in {
		if trimmed := strings.TrimSpace(s); trimmed != "" {
			out = append(out, trimmed)
		}
	}
	return out
}

func probeHTTPReachable(ctx context.Context, client *http.Client, endpoint string) bool {
	_, status, err := httpGetLimited(ctx, client, endpoint)
	if err != nil {
		return false
	}
	return status >= http.StatusOK && status < http.StatusInternalServerError
}

func httpGetLimited(ctx context.Context, client *http.Client, endpoint string) ([]byte, int, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, endpoint, nil)
	if err != nil {
		return nil, 0, err
	}
	resp, err := client.Do(req)
	if err != nil {
		return nil, 0, err
	}
	defer func() {
		if closeErr := resp.Body.Close(); closeErr != nil && err == nil {
			err = closeErr
		}
	}()
	body, readErr := io.ReadAll(io.LimitReader(resp.Body, sniffMaxResponseSize))
	if readErr != nil && !errors.Is(readErr, io.EOF) {
		return nil, resp.StatusCode, readErr
	}
	return body, resp.StatusCode, nil
}
