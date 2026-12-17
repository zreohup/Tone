package speech

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"sync"
	"time"
)

const (
	DriverMOSSLive     = "moss_live"
	DriverDoubaoRT     = "doubao_rt"
	DriverBailianRT    = "bailian_rt"
	DriverLocalCascade = "local_cascade"
)

var (
	ErrUnknownDriver  = errors.New("speech: unknown realtime voice driver")
	ErrSessionClosed  = errors.New("speech: realtime voice session closed")
	ErrEndpointEmpty  = errors.New("speech: realtime voice endpoint required")
	ErrAllTiersFailed = errors.New("speech: all realtime voice tiers unavailable")
)

// LiveToolDef declares a tool exposed to the realtime voice model (strictly run_task & task_status).
type LiveToolDef struct {
	Name        string         `json:"name"`
	Description string         `json:"description"`
	Parameters  map[string]any `json:"parameters"`
}

// LiveConfig carries ephemeral per-call connection settings (zero static vendor URLs/keys in binary).
type LiveConfig struct {
	CallID         string
	TenantID       string
	DriverKind     string
	EndpointURL    string
	Model          string
	VoiceID        string
	Scenario       string // "eager", "normal", "cautious"
	ReplyLanguage  string
	IdleTimeoutSec int
	DeliveryLeadMS int
	StrictCascade  bool
	EphemeralAuth  []byte
	SystemPrompt   []byte
	Headers        map[string]string
	Tools          []LiveToolDef

	// Local cascade dependencies (used by local_cascade driver).
	ASR       *AsrServeClient
	TTS       *CosyVoiceClient
	Responder func(ctx context.Context, transcript string) (string, error)
}

// Clear physically zeroes ephemeral auth and prompt bytes in memory.
func (c *LiveConfig) Clear() {
	if c == nil {
		return
	}
	clear(c.EphemeralAuth)
	clear(c.SystemPrompt)
	c.EphemeralAuth = nil
	c.SystemPrompt = nil
}

// MemoryTurn captures a short-term conversation turn for warm replay across failover/reconnect.
type MemoryTurn struct {
	Role string    `json:"role"` // "user" or "assistant"
	Text string    `json:"text"`
	At   time.Time `json:"at"`
}

// PlaybackReceipt communicates played_audio_ms progress or barge-in truncation to the realtime driver.
type PlaybackReceipt struct {
	RunID         string `json:"run_id,omitempty"`
	TurnID        string `json:"turn_id,omitempty"`
	ChunkID       string `json:"chunk_id,omitempty"`
	PlayedAudioMS int64  `json:"played_audio_ms"`
	Stopped       bool   `json:"stopped,omitempty"`
}

// LiveEventKind categorizes normalized events emitted by any LiveSession.
type LiveEventKind string

const (
	LiveEventAudio      LiveEventKind = "audio"
	LiveEventTranscript LiveEventKind = "transcript"
	LiveEventBargeIn    LiveEventKind = "barge_in"
	LiveEventToolCall   LiveEventKind = "tool_call"
	LiveEventState      LiveEventKind = "state"
	LiveEventError      LiveEventKind = "error"
)

// LiveEvent is the normalized event envelope produced by all 4 realtime voice drivers.
type LiveEvent struct {
	Kind       LiveEventKind
	PCM8k      []int16
	RunID      string
	TurnID     string
	ChunkID    string
	Text       string
	Channel    int16 // 0=AI, 1=Customer
	Final      bool
	State      string // "live", "standby", "resumed", "closed"
	ToolCallID string
	ToolName   string
	ToolArgs   json.RawMessage
	Err        error
}

// LiveDriver dials a normalized full-duplex realtime voice session.
type LiveDriver interface {
	Kind() string
	Dial(ctx context.Context, cfg LiveConfig) (LiveSession, error)
}

// LiveSession represents a live full-duplex realtime voice session.
type LiveSession interface {
	Kind() string
	SendPCM16k(pcm16 []int16) error
	SendPlaybackReceipt(r PlaybackReceipt) error
	CancelResponse(runID, itemID string, playedMS int64) error
	InjectMemory(turns []MemoryTurn) error
	InjectToolResult(callID, output string, speak bool) error
	SpeakSoothing(text string) error
	Events() <-chan LiveEvent
	Close() error
}

// LiveRouter orchestrates edition-aware routing (air-gapped onprem vs multi-tier cloud failover)
// and warm short-term memory replay on reconnect/spillover.
type LiveRouter struct {
	edition string
	mu      sync.RWMutex
	drivers map[string]LiveDriver
}

// NewLiveRouter creates a LiveRouter registered with all 5 native Go realtime voice drivers.
func NewLiveRouter(edition string) *LiveRouter {
	r := &LiveRouter{
		edition: strings.ToLower(strings.TrimSpace(edition)),
		drivers: make(map[string]LiveDriver, 5),
	}
	r.Register(NewMOSSDriver())
	r.Register(NewDoubaoDriver())
	r.Register(NewBailianDriver())
	r.Register(NewLocalOmniDriver())
	r.Register(NewCascadeDriver())
	return r
}

// Register adds or replaces a LiveDriver by Kind().
func (r *LiveRouter) Register(d LiveDriver) {
	if d == nil {
		return
	}
	r.mu.Lock()
	r.drivers[d.Kind()] = d
	r.mu.Unlock()
}

// Open dials the first available candidate tier and replays warmMemory if non-empty.
// When StrictCascade is enabled, Open strictly forces local_cascade.
// On EDITION=onprem, Open blocks public cloud realtime drivers while allowing local_omni
// and falling back to local_cascade.
func (r *LiveRouter) Open(ctx context.Context, candidates []LiveConfig, warmMemory []MemoryTurn) (LiveSession, string, error) {
	strictCascade := false
	hasLocalOmni := false
	for _, c := range candidates {
		if c.StrictCascade {
			strictCascade = true
		}
		if c.DriverKind == DriverLocalOmni {
			hasLocalOmni = true
		}
	}
	if strictCascade || (r.edition == "onprem" && !hasLocalOmni) {
		var cascadeCfg LiveConfig
		for _, c := range candidates {
			if c.DriverKind == DriverLocalCascade {
				cascadeCfg = c
				break
			}
		}
		cascadeCfg.DriverKind = DriverLocalCascade
		cascadeCfg.StrictCascade = true
		return r.dialOne(ctx, cascadeCfg, warmMemory)
	}

	var lastErr error
	for _, c := range candidates {
		if r.edition == "onprem" && c.DriverKind != DriverLocalOmni && c.DriverKind != DriverLocalCascade {
			continue
		}
		sess, kind, err := r.dialOne(ctx, c, warmMemory)
		if err == nil {
			return sess, kind, nil
		}
		lastErr = err
	}
	if lastErr != nil {
		return nil, "", fmt.Errorf("%w: %v", ErrAllTiersFailed, lastErr)
	}
	return nil, "", ErrAllTiersFailed
}

func (r *LiveRouter) dialOne(ctx context.Context, cfg LiveConfig, warmMemory []MemoryTurn) (LiveSession, string, error) {
	r.mu.RLock()
	drv, ok := r.drivers[cfg.DriverKind]
	r.mu.RUnlock()
	if !ok {
		return nil, "", fmt.Errorf("%w: %q", ErrUnknownDriver, cfg.DriverKind)
	}
	sess, err := drv.Dial(ctx, cfg)
	if err != nil {
		return nil, "", err
	}
	if len(warmMemory) > 0 {
		if mErr := sess.InjectMemory(warmMemory); mErr != nil {
			_ = sess.Close()
			return nil, "", fmt.Errorf("inject warm memory (%s): %w", cfg.DriverKind, mErr)
		}
	}
	return sess, drv.Kind(), nil
}
