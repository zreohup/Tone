package llm

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"
	"time"
)

const (
	defaultChatProbeTimeout = 8 * time.Second
	CompatModeStrictOpenAI  = "strict_openai_payload"
)

// ProbeReq carries draft or transiently unsealed parameters for a minimal streaming chat probe.
type ProbeReq struct {
	Protocol   string
	BaseURL    string
	ModelName  string
	AuthScheme string
	AuthHeader string
	ExtraCfg   map[string]any
	Secret     []byte
}

// ProbeResult captures the outcome and first-token latency of a chat provider probe.
type ProbeResult struct {
	OK           bool   `json:"ok"`
	FirstTokenMs int64  `json:"first_token_ms"`
	Detail       string `json:"detail"`
	CompatMode   string `json:"compat_mode,omitempty"`
}

// ProbeStoredChat transiently borrows the encrypted credential secret and probes the chat endpoint.
func ProbeStoredChat(ctx context.Context, client *http.Client, opener SecretOpener, entry CredEntry) ProbeResult {
	baseReq := ProbeReq{
		Protocol:   entry.Protocol,
		BaseURL:    entry.BaseURL,
		ModelName:  entry.ModelName,
		AuthScheme: entry.AuthScheme,
		AuthHeader: entry.AuthHeader,
		ExtraCfg:   entry.ExtraCfg,
	}
	if strings.EqualFold(entry.AuthScheme, AuthSchemeNone) || len(entry.SecretEnc) == 0 {
		return ProbeChat(ctx, client, baseReq)
	}
	if opener == nil {
		return ProbeResult{OK: false, Detail: ErrSecretOpenerNil.Error()}
	}
	var out ProbeResult
	kind := "cred:" + entry.Category
	err := opener.BorrowSecret(ctx, entry.TenantID, kind, entry.ManagedBy, entry.ID, entry.DEKWrap, entry.SecretEnc, func(plain []byte) error {
		reqCopy := baseReq
		reqCopy.Secret = make([]byte, len(plain))
		copy(reqCopy.Secret, plain)
		out = ProbeChat(ctx, client, reqCopy)
		return nil
	})
	if err != nil {
		return ProbeResult{OK: false, Detail: err.Error()}
	}
	return out
}

// ProbeChat sends a minimal streaming request to measure TTFT and detects whether
// the upstream accepts zero-thinking extension fields. It zeroes req.Secret before returning.
func ProbeChat(ctx context.Context, client *http.Client, req ProbeReq) ProbeResult {
	defer clear(req.Secret)

	if ctx == nil {
		ctx = context.Background()
	}
	if _, hasDeadline := ctx.Deadline(); !hasDeadline {
		var cancel context.CancelFunc
		ctx, cancel = context.WithTimeout(ctx, defaultChatProbeTimeout)
		defer cancel()
	}
	if client == nil {
		client = http.DefaultClient
	}

	declaredAPI := protocolToLLMAPI(req.Protocol)
	effAPI, endpoint, err := resolveEndpoint(req.BaseURL, declaredAPI)
	if err != nil {
		return ProbeResult{OK: false, Detail: err.Error()}
	}
	model := strings.TrimSpace(req.ModelName)
	if model == "" {
		return ProbeResult{OK: false, Detail: "llm: model_name required"}
	}

	headers := buildAuthHeaders(req.AuthScheme, req.AuthHeader, req.Secret)
	defer zeroHeaderMap(headers)
	if effAPI == apiAnthropicMessages {
		if _, ok := headers["anthropic-version"]; !ok {
			headers["anthropic-version"] = anthropicAPIVersion
		}
	}

	ttft, status, detail, err := runSingleChatProbe(ctx, client, effAPI, endpoint, model, headers, false)
	if err == nil {
		return ProbeResult{
			OK:           true,
			FirstTokenMs: ttft,
			Detail:       detail,
		}
	}

	// If an OpenAI-compatible upstream rejects extension fields (400/422), retry once with strict standard payload.
	if effAPI == apiOpenAICompletions && (status == http.StatusBadRequest || status == http.StatusUnprocessableEntity) {
		strictTTFT, _, strictDetail, strictErr := runSingleChatProbe(ctx, client, effAPI, endpoint, model, headers, true)
		if strictErr == nil {
			return ProbeResult{
				OK:           true,
				FirstTokenMs: strictTTFT,
				Detail:       strictDetail,
				CompatMode:   CompatModeStrictOpenAI,
			}
		}
	}

	return ProbeResult{
		OK:           false,
		FirstTokenMs: ttft,
		Detail:       err.Error(),
	}
}

func runSingleChatProbe(
	ctx context.Context,
	client *http.Client,
	effAPI, endpoint, model string,
	headers map[string]string,
	strictPayload bool,
) (ttftMs int64, statusCode int, detail string, retErr error) {
	bodyBytes, err := encodeProbePayload(effAPI, model, strictPayload)
	if err != nil {
		return 0, 0, "", err
	}

	httpReq, err := http.NewRequestWithContext(ctx, http.MethodPost, endpoint, bytes.NewReader(bodyBytes))
	if err != nil {
		return 0, 0, "", fmt.Errorf("llm: build probe request: %w", err)
	}
	httpReq.Header.Set("Content-Type", "application/json")
	httpReq.Header.Set("Accept", "text/event-stream")
	for k, v := range headers {
		if v != "" {
			httpReq.Header.Set(k, v)
		}
	}

	start := time.Now()
	resp, doErr := client.Do(httpReq)
	if doErr != nil {
		return 0, 0, "", doErr
	}
	defer func() {
		if closeErr := resp.Body.Close(); closeErr != nil && retErr == nil {
			retErr = closeErr
		}
	}()

	if resp.StatusCode >= http.StatusBadRequest {
		snippet, readErr := io.ReadAll(io.LimitReader(resp.Body, 1024))
		if readErr != nil {
			return 0, resp.StatusCode, "", fmt.Errorf("llm: upstream http %d", resp.StatusCode)
		}
		msg := strings.TrimSpace(string(snippet))
		if msg == "" {
			return 0, resp.StatusCode, "", fmt.Errorf("llm: upstream http %d", resp.StatusCode)
		}
		return 0, resp.StatusCode, "", fmt.Errorf("llm: upstream http %d: %s", resp.StatusCode, msg)
	}

	reader := bufio.NewReaderSize(resp.Body, 16*1024)
	for {
		line, readErr := reader.ReadString('\n')
		if len(line) > 0 {
			trimmed := strings.TrimRight(line, "\r\n")
			if strings.HasPrefix(trimmed, "data:") {
				rawPayload := strings.TrimSpace(strings.TrimPrefix(trimmed, "data:"))
				if rawPayload == "[DONE]" {
					break
				}
				if rawPayload != "" {
					delta, stopStream, parseErr := extractSSEDelta(rawPayload, effAPI)
					if parseErr != nil {
						return 0, resp.StatusCode, "", parseErr
					}
					if delta != "" {
						return time.Since(start).Milliseconds(), resp.StatusCode, "ok", nil
					}
					if stopStream {
						break
					}
				}
			}
		}
		if readErr != nil {
			if errors.Is(readErr, io.EOF) {
				break
			}
			return 0, resp.StatusCode, "", readErr
		}
	}
	return 0, resp.StatusCode, "", ErrEmptyUpstreamStream
}

func encodeProbePayload(effAPI, model string, strict bool) ([]byte, error) {
	msgs := []Message{{Role: "user", Content: "hi"}}
	switch effAPI {
	case apiAnthropicMessages:
		return json.Marshal(map[string]any{
			"model":      model,
			"messages":   msgs,
			"max_tokens": 8,
			"stream":     true,
		})
	case apiOpenAIResponses:
		payload := map[string]any{
			"model":             model,
			"input":             msgs,
			"max_output_tokens": 8,
			"stream":            true,
		}
		if !strict {
			payload["reasoning"] = map[string]any{"effort": "none"}
		}
		return json.Marshal(payload)
	default:
		payload := map[string]any{
			"model":      model,
			"messages":   msgs,
			"max_tokens": 8,
			"stream":     true,
		}
		if !strict {
			payload["reasoning_effort"] = "none"
			payload["chat_template_kwargs"] = map[string]any{"enable_thinking": false}
		}
		return json.Marshal(payload)
	}
}
