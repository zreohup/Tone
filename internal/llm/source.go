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
	"net/url"
	"os"
	"strings"
	"sync/atomic"
	"time"
)

const (
	// DefaultFirstTokenSLA defines the maximum wait duration for the primary route
	// to deliver its first non-empty text delta before canceling and switching to backup.
	DefaultFirstTokenSLA = 400 * time.Millisecond

	// ProtocolLocalOmni identifies an on-premise native-audio multimodal voice engine.
	ProtocolLocalOmni = "local_omni"

	apiOpenAICompletions = "openai-completions"
	apiOpenAIResponses   = "openai-responses"
	apiAnthropicMessages = "anthropic-messages"

	defaultAnthropicMaxTokens = 1024
	anthropicAPIVersion       = "2023-06-01"

	slaWaiting   int32 = 0
	slaCommitted int32 = 1
	slaTimedOut  int32 = 2
)

var (
	ErrSourceClosed        = errors.New("llm: source closed")
	ErrNoAvailableRoute    = errors.New("llm: no available route")
	ErrEmptyMessages       = errors.New("llm: messages must not be empty")
	ErrFirstTokenTimeout   = errors.New("llm: primary first token exceeded sla")
	ErrEmptyUpstreamStream = errors.New("llm: upstream closed stream without text delta")
)

// Message represents a single conversational turn message.
type Message struct {
	Role    string `json:"role"`
	Content string `json:"content"`
}

// TurnReq specifies the input parameters for a streaming voice conversation turn.
type TurnReq struct {
	Messages    []Message
	MaxTokens   int
	Temperature *float64
}

// RouteMeta describes a selected primary or backup model inference route.
type RouteMeta struct {
	Provider string
	Model    string
	BaseURL  string
	Backup   bool
}

// TurnResult captures the completed response text, routing metadata, and first-token latency.
type TurnResult struct {
	Text         string
	Route        RouteMeta
	FirstTokenMs int64
	UsedBackup   bool
}

// Source provides real-time streaming generation with automatic backup failover.
type Source interface {
	Stream(ctx context.Context, req TurnReq, onDelta func(chunk string) error) (TurnResult, error)
	Routes(ctx context.Context) ([]RouteMeta, error)
	Close() error
}

type sourceOptions struct {
	httpClient    *http.Client
	firstTokenSLA time.Duration
	onReload      func(routes []RouteMeta)
	envLookup     func(key string) (string, bool)
}

// Option customizes a DSHSource instance.
type Option func(*sourceOptions)

// WithHTTPClient sets a custom HTTP client for outbound streaming requests.
func WithHTTPClient(client *http.Client) Option {
	return func(o *sourceOptions) {
		if client != nil {
			o.httpClient = client
		}
	}
}

// WithFirstTokenSLA overrides the primary-to-backup first-token timeout threshold.
func WithFirstTokenSLA(d time.Duration) Option {
	return func(o *sourceOptions) {
		if d > 0 {
			o.firstTokenSLA = d
		}
	}
}

// WithOnReload registers a callback invoked whenever DSH configuration hot-reloads.
func WithOnReload(fn func(routes []RouteMeta)) Option {
	return func(o *sourceOptions) {
		o.onReload = fn
	}
}

// WithEnvLookup overrides environment variable lookup for hermetic credential resolution.
func WithEnvLookup(fn func(key string) (string, bool)) Option {
	return func(o *sourceOptions) {
		if fn != nil {
			o.envLookup = fn
		}
	}
}

func defaultSourceOptions() sourceOptions {
	return sourceOptions{
		firstTokenSLA: DefaultFirstTokenSLA,
		envLookup:     os.LookupEnv,
	}
}

type routeTarget struct {
	meta     RouteMeta
	api      string
	endpoint string
	headers  map[string]string
}

type callbackAbortError struct {
	cause error
}

func (e callbackAbortError) Error() string {
	return e.cause.Error()
}

func (e callbackAbortError) Unwrap() error {
	return e.cause
}

type committedStreamError struct {
	cause error
}

func (e committedStreamError) Error() string {
	return e.cause.Error()
}

func (e committedStreamError) Unwrap() error {
	return e.cause
}

func resolveEndpoint(rawBaseURL, declaredAPI string) (effAPI string, endpoint string, err error) {
	base := strings.TrimRight(strings.TrimSpace(rawBaseURL), "/")
	if base == "" {
		return "", "", errors.New("llm: empty base url")
	}
	parsed, parseErr := url.Parse(base)
	if parseErr != nil || (parsed.Scheme != "http" && parsed.Scheme != "https") || parsed.Host == "" {
		return "", "", fmt.Errorf("llm: invalid base url %q", rawBaseURL)
	}

	apiLower := strings.ToLower(strings.TrimSpace(declaredAPI))
	baseLower := strings.ToLower(base)

	switch {
	case apiLower == apiAnthropicMessages || strings.HasSuffix(baseLower, "/anthropic"):
		effAPI = apiAnthropicMessages
		switch {
		case strings.HasSuffix(baseLower, "/v1/messages") || strings.HasSuffix(baseLower, "/messages"):
			endpoint = base
		case strings.HasSuffix(baseLower, "/v1"):
			endpoint = base + "/messages"
		default:
			endpoint = base + "/v1/messages"
		}
		return effAPI, endpoint, nil

	case apiLower == apiOpenAIResponses:
		effAPI = apiOpenAIResponses
		switch {
		case strings.HasSuffix(baseLower, "/responses"):
			endpoint = base
		case parsed.Path == "" || parsed.Path == "/":
			endpoint = base + "/v1/responses"
		default:
			endpoint = base + "/responses"
		}
		return effAPI, endpoint, nil

	default:
		effAPI = apiOpenAICompletions
		switch {
		case strings.HasSuffix(baseLower, "/chat/completions"):
			endpoint = base
		case parsed.Path == "" || parsed.Path == "/":
			endpoint = base + "/v1/chat/completions"
		default:
			endpoint = base + "/chat/completions"
		}
		return effAPI, endpoint, nil
	}
}

func executeTurn(
	ctx context.Context,
	client *http.Client,
	firstTokenSLA time.Duration,
	targets []routeTarget,
	req TurnReq,
	onDelta func(chunk string) error,
) (TurnResult, error) {
	if err := ctx.Err(); err != nil {
		return TurnResult{}, err
	}
	if len(req.Messages) == 0 {
		return TurnResult{}, ErrEmptyMessages
	}
	if len(targets) == 0 {
		return TurnResult{}, ErrNoAvailableRoute
	}
	if firstTokenSLA <= 0 {
		firstTokenSLA = DefaultFirstTokenSLA
	}
	if client == nil {
		client = http.DefaultClient
	}

	turnStart := time.Now()
	hasBackup := len(targets) > 1

	primaryRes, primaryErr := streamRouteAttempt(ctx, client, targets[0], req, onDelta, turnStart, hasBackup, firstTokenSLA)
	if primaryErr == nil {
		primaryRes.UsedBackup = false
		return primaryRes, nil
	}

	var cbErr callbackAbortError
	if errors.As(primaryErr, &cbErr) {
		return TurnResult{}, cbErr.cause
	}
	var committedErr committedStreamError
	if errors.As(primaryErr, &committedErr) {
		return TurnResult{}, committedErr.cause
	}
	if ctx.Err() != nil || !hasBackup {
		return TurnResult{}, primaryErr
	}

	backupTarget := targets[1]
	backupTarget.meta.Backup = true
	backupRes, backupErr := streamRouteAttempt(ctx, client, backupTarget, req, onDelta, turnStart, false, 0)
	if backupErr != nil {
		var backupCBErr callbackAbortError
		if errors.As(backupErr, &backupCBErr) {
			return TurnResult{}, backupCBErr.cause
		}
		var backupCommittedErr committedStreamError
		if errors.As(backupErr, &backupCommittedErr) {
			return TurnResult{}, backupCommittedErr.cause
		}
		return TurnResult{}, fmt.Errorf("llm: backup route (%s/%s) failed after primary error (%w): %v",
			backupTarget.meta.Provider, backupTarget.meta.Model, primaryErr, backupErr)
	}
	backupRes.Route.Backup = true
	backupRes.UsedBackup = true
	return backupRes, nil
}

func streamRouteAttempt(
	parentCtx context.Context,
	client *http.Client,
	target routeTarget,
	req TurnReq,
	onDelta func(chunk string) error,
	turnStart time.Time,
	armFirstTokenSLA bool,
	firstTokenSLA time.Duration,
) (res TurnResult, retErr error) {
	attemptCtx, cancelAttempt := context.WithCancel(parentCtx)
	var slaState atomic.Int32
	var slaTimer *time.Timer
	timerDone := make(chan struct{})

	if armFirstTokenSLA {
		slaTimer = time.NewTimer(firstTokenSLA)
		go func() {
			defer close(timerDone)
			select {
			case <-slaTimer.C:
				if slaState.CompareAndSwap(slaWaiting, slaTimedOut) {
					cancelAttempt()
				}
			case <-attemptCtx.Done():
			}
		}()
	} else {
		close(timerDone)
	}

	defer func() {
		if slaTimer != nil {
			slaTimer.Stop()
		}
		cancelAttempt()
		<-timerDone
	}()

	bodyBytes, err := encodeRequestPayload(target, req)
	if err != nil {
		return TurnResult{}, err
	}

	httpReq, err := http.NewRequestWithContext(attemptCtx, http.MethodPost, target.endpoint, bytes.NewReader(bodyBytes))
	if err != nil {
		return TurnResult{}, fmt.Errorf("llm: build request: %w", err)
	}
	httpReq.Header.Set("Content-Type", "application/json")
	httpReq.Header.Set("Accept", "text/event-stream")
	for k, v := range target.headers {
		if v != "" {
			httpReq.Header.Set(k, v)
		}
	}

	resp, doErr := client.Do(httpReq)
	if doErr != nil {
		if armFirstTokenSLA && slaState.Load() == slaTimedOut && parentCtx.Err() == nil {
			return TurnResult{}, ErrFirstTokenTimeout
		}
		return TurnResult{}, doErr
	}
	defer func() {
		if closeErr := resp.Body.Close(); closeErr != nil && retErr == nil {
			retErr = closeErr
		}
	}()

	if resp.StatusCode >= http.StatusBadRequest {
		snippet, readErr := io.ReadAll(io.LimitReader(resp.Body, 2048))
		if readErr != nil {
			return TurnResult{}, fmt.Errorf("llm: upstream http %d", resp.StatusCode)
		}
		msg := strings.TrimSpace(string(snippet))
		if msg == "" {
			return TurnResult{}, fmt.Errorf("llm: upstream http %d", resp.StatusCode)
		}
		return TurnResult{}, fmt.Errorf("llm: upstream http %d: %s", resp.StatusCode, msg)
	}

	return consumeSSE(attemptCtx, parentCtx, resp.Body, target, onDelta, turnStart, armFirstTokenSLA, &slaState, slaTimer)
}

func encodeRequestPayload(target routeTarget, req TurnReq) ([]byte, error) {
	switch target.api {
	case apiAnthropicMessages:
		var sysParts []string
		msgs := make([]Message, 0, len(req.Messages))
		for _, m := range req.Messages {
			if strings.EqualFold(m.Role, "system") {
				if strings.TrimSpace(m.Content) != "" {
					sysParts = append(sysParts, m.Content)
				}
				continue
			}
			msgs = append(msgs, m)
		}
		if len(msgs) == 0 {
			msgs = append(msgs, Message{Role: "user", Content: strings.Join(sysParts, "\n")})
			sysParts = nil
		}
		maxTok := req.MaxTokens
		if maxTok <= 0 {
			maxTok = defaultAnthropicMaxTokens
		}
		payload := map[string]any{
			"model":      target.meta.Model,
			"messages":   msgs,
			"max_tokens": maxTok,
			"stream":     true,
		}
		if len(sysParts) > 0 {
			payload["system"] = strings.Join(sysParts, "\n")
		}
		if req.Temperature != nil {
			payload["temperature"] = *req.Temperature
		}
		return json.Marshal(payload)

	case apiOpenAIResponses:
		payload := map[string]any{
			"model":     target.meta.Model,
			"input":     req.Messages,
			"stream":    true,
			"reasoning": map[string]any{"effort": "none"},
		}
		if req.MaxTokens > 0 {
			payload["max_output_tokens"] = req.MaxTokens
		}
		if req.Temperature != nil {
			payload["temperature"] = *req.Temperature
		}
		return json.Marshal(payload)

	default:
		payload := map[string]any{
			"model":            target.meta.Model,
			"messages":         req.Messages,
			"stream":           true,
			"reasoning_effort": "none",
			"chat_template_kwargs": map[string]any{
				"enable_thinking": false,
			},
		}
		if req.MaxTokens > 0 {
			payload["max_tokens"] = req.MaxTokens
		}
		if req.Temperature != nil {
			payload["temperature"] = *req.Temperature
		}
		return json.Marshal(payload)
	}
}

func consumeSSE(
	attemptCtx context.Context,
	parentCtx context.Context,
	body io.Reader,
	target routeTarget,
	onDelta func(chunk string) error,
	turnStart time.Time,
	armFirstTokenSLA bool,
	slaState *atomic.Int32,
	slaTimer *time.Timer,
) (TurnResult, error) {
	reader := bufio.NewReaderSize(body, 32*1024)
	scrubber := NewScrubber()
	var fullText strings.Builder
	var firstTokenMs int64
	committed := false

	commitFirstDelta := func() error {
		if !committed {
			if armFirstTokenSLA {
				if !slaState.CompareAndSwap(slaWaiting, slaCommitted) {
					return ErrFirstTokenTimeout
				}
				if slaTimer != nil {
					slaTimer.Stop()
				}
			}
			committed = true
			firstTokenMs = time.Since(turnStart).Milliseconds()
		}
		return nil
	}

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
					delta, stopStream, parseErr := extractSSEDelta(rawPayload, target.api)
					if parseErr != nil {
						if committed {
							return TurnResult{}, committedStreamError{cause: parseErr}
						}
						return TurnResult{}, parseErr
					}
					if delta != "" {
						if err := commitFirstDelta(); err != nil {
							return TurnResult{}, err
						}
						cleaned := scrubber.Push(delta)
						if cleaned != "" {
							fullText.WriteString(cleaned)
							if onDelta != nil {
								if cbErr := onDelta(cleaned); cbErr != nil {
									return TurnResult{}, callbackAbortError{cause: cbErr}
								}
							}
						}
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
			if armFirstTokenSLA && slaState.Load() == slaTimedOut && parentCtx.Err() == nil {
				return TurnResult{}, ErrFirstTokenTimeout
			}
			if attemptCtx.Err() != nil && parentCtx.Err() != nil {
				if committed {
					return TurnResult{}, committedStreamError{cause: parentCtx.Err()}
				}
				return TurnResult{}, parentCtx.Err()
			}
			if committed {
				return TurnResult{}, committedStreamError{cause: readErr}
			}
			return TurnResult{}, readErr
		}
	}

	if !committed {
		if armFirstTokenSLA && slaState.Load() == slaTimedOut && parentCtx.Err() == nil {
			return TurnResult{}, ErrFirstTokenTimeout
		}
		return TurnResult{}, ErrEmptyUpstreamStream
	}

	tail := scrubber.Flush()
	if tail != "" {
		fullText.WriteString(tail)
		if onDelta != nil {
			if cbErr := onDelta(tail); cbErr != nil {
				return TurnResult{}, callbackAbortError{cause: cbErr}
			}
		}
	}

	return TurnResult{
		Text:         fullText.String(),
		Route:        target.meta,
		FirstTokenMs: firstTokenMs,
		UsedBackup:   target.meta.Backup,
	}, nil
}

type openAISSEEnvelope struct {
	Type  string `json:"type,omitempty"`
	Delta string `json:"delta,omitempty"`
	Error *struct {
		Message string `json:"message"`
	} `json:"error,omitempty"`
	Choices []struct {
		Delta struct {
			Content string `json:"content"`
		} `json:"delta"`
	} `json:"choices,omitempty"`
}

type anthropicSSEEnvelope struct {
	Type  string `json:"type"`
	Error *struct {
		Message string `json:"message"`
	} `json:"error,omitempty"`
	Delta struct {
		Type string `json:"type"`
		Text string `json:"text"`
	} `json:"delta,omitempty"`
}

func extractSSEDelta(rawJSON string, api string) (delta string, stop bool, err error) {
	if api == apiAnthropicMessages {
		var env anthropicSSEEnvelope
		if unmarshalErr := json.Unmarshal([]byte(rawJSON), &env); unmarshalErr != nil {
			return "", false, fmt.Errorf("llm: decode anthropic sse: %w", unmarshalErr)
		}
		if env.Type == "error" || (env.Error != nil && env.Error.Message != "") {
			msg := "upstream stream error"
			if env.Error != nil && env.Error.Message != "" {
				msg = env.Error.Message
			}
			return "", false, fmt.Errorf("llm: %s", msg)
		}
		if env.Type == "message_stop" {
			return "", true, nil
		}
		if env.Type == "content_block_delta" && env.Delta.Text != "" {
			return env.Delta.Text, false, nil
		}
		return "", false, nil
	}

	var env openAISSEEnvelope
	if unmarshalErr := json.Unmarshal([]byte(rawJSON), &env); unmarshalErr != nil {
		return "", false, fmt.Errorf("llm: decode sse chunk: %w", unmarshalErr)
	}
	if env.Error != nil && env.Error.Message != "" {
		return "", false, fmt.Errorf("llm: upstream error: %s", env.Error.Message)
	}
	if api == apiOpenAIResponses {
		if env.Type == "response.completed" {
			return "", true, nil
		}
		if env.Type == "response.output_text.delta" && env.Delta != "" {
			return env.Delta, false, nil
		}
	}
	if len(env.Choices) == 0 {
		return "", false, nil
	}
	var sb strings.Builder
	for _, choice := range env.Choices {
		if choice.Delta.Content != "" {
			sb.WriteString(choice.Delta.Content)
		}
	}
	return sb.String(), false, nil
}

func cloneRoutes(in []RouteMeta) []RouteMeta {
	var out []RouteMeta
	if len(in) > 0 {
		out = make([]RouteMeta, len(in))
		copy(out, in)
	}
	return out
}
