package mcp

import (
	"context"
	"errors"
	"fmt"
	"strings"

	"github.com/modelcontextprotocol/go-sdk/mcp"
)

var (
	// ErrVoiceHubDisabled is returned when voice tools are invoked without a VoiceHub attached.
	ErrVoiceHubDisabled = errors.New("mcp: voice hub not configured")
	// ErrVoiceCloneDirect blocks voice cloning over MCP and directs operators to /admin/speech.
	ErrVoiceCloneDirect = errors.New("mcp: 真人声音克隆涉及声纹活体核验与书面授权，禁止通过快捷工具直接创建，请前往管理台 /admin/speech 完成 10 秒随机口令朗读与授权核验")
)

// ListVoicesInput filters ready engines, preset catalog items, and enabled tenant voices.
type ListVoicesInput struct {
	EngineKind string `json:"engine_kind,omitempty" jsonschema:"optional engine filter such as local_voxcpm, local_ming, local_qwen3, openai_tts, or minimax_cloud"`
	SourceKind string `json:"source_kind,omitempty" jsonschema:"optional source filter: preset, designed, or cloned"`
	Query      string `json:"query,omitempty" jsonschema:"optional keyword matching voice name or tags"`
}

// VoiceEngineStatus reports readiness of a speech engine for the current organization.
type VoiceEngineStatus struct {
	EngineKind string `json:"engine_kind"`
	Label      string `json:"label"`
	Ready      bool   `json:"ready"`
}

// VoicePresetSummary describes an adoptable official preset voice.
type VoicePresetSummary struct {
	CatalogKey  string   `json:"catalog_key"`
	EngineKind  string   `json:"engine_kind"`
	SpeakerRef  string   `json:"speaker_ref"`
	Name        string   `json:"name"`
	Gender      string   `json:"gender,omitempty"`
	Lang        string   `json:"lang,omitempty"`
	Tags        []string `json:"tags,omitempty"`
	SampleText  string   `json:"sample_text,omitempty"`
	TargetModel string   `json:"target_model,omitempty"`
}

// VoiceItem summarizes a persisted voice belonging to the authenticated organization.
type VoiceItem struct {
	ID         string   `json:"id"`
	Name       string   `json:"name"`
	SourceKind string   `json:"source_kind"`
	EngineKind string   `json:"engine_kind"`
	SpeakerRef string   `json:"speaker_ref,omitempty"`
	Gender     string   `json:"gender,omitempty"`
	Lang       string   `json:"lang,omitempty"`
	Tags       []string `json:"tags,omitempty"`
	Enabled    bool     `json:"enabled"`
	HasAnchor  bool     `json:"has_local_anchor"`
}

// ListVoicesOutput returns ready engines, preset catalog items, and enabled tenant voices.
type ListVoicesOutput struct {
	Engines []VoiceEngineStatus  `json:"engines"`
	Presets []VoicePresetSummary `json:"presets"`
	Voices  []VoiceItem          `json:"voices"`
}

// CreateVoiceInput adopts an official preset or designs a voice from a natural-language prompt.
type CreateVoiceInput struct {
	SourceKind  string   `json:"source_kind" jsonschema:"preset or designed; cloned is forbidden via MCP"`
	EngineKind  string   `json:"engine_kind,omitempty" jsonschema:"target engine such as local_voxcpm, local_ming, local_qwen3, openai_tts, or minimax_cloud"`
	Name        string   `json:"name,omitempty" jsonschema:"display name for the created voice"`
	SpeakerRef  string   `json:"speaker_ref,omitempty" jsonschema:"preset speaker reference when source_kind is preset"`
	VoicePrompt string   `json:"voice_prompt,omitempty" jsonschema:"natural-language voice persona description when source_kind is designed"`
	PreviewText string   `json:"preview_text,omitempty" jsonschema:"sample sentence synthesized to build the 24kHz cleaned voice anchor"`
	Gender      string   `json:"gender,omitempty" jsonschema:"female, male, or neutral"`
	Lang        string   `json:"lang,omitempty" jsonschema:"BCP-47 language code such as zh-CN"`
	Tags        []string `json:"tags,omitempty" jsonschema:"business scenario tags"`
	SkipClean   bool     `json:"skip_clean,omitempty" jsonschema:"skip spectral noise cleaning when true"`
}

// CreateVoiceOutput reports the persisted voice identifier and anchor status.
type CreateVoiceOutput struct {
	VoiceID    string  `json:"voice_id"`
	Name       string  `json:"name"`
	SourceKind string  `json:"source_kind"`
	EngineKind string  `json:"engine_kind"`
	SpeakerRef string  `json:"speaker_ref"`
	SNRdB      float64 `json:"snr_db,omitempty"`
	Cleaned    bool    `json:"cleaned"`
	HasAnchor  bool    `json:"has_local_anchor"`
}

// PreviewVoiceInput synthesizes a 51-bit BCH watermarked preview for an existing voice or preset.
type PreviewVoiceInput struct {
	VoiceID    string `json:"voice_id,omitempty" jsonschema:"persisted voice ID to preview"`
	EngineKind string `json:"engine_kind,omitempty" jsonschema:"engine kind when previewing a preset directly"`
	SpeakerRef string `json:"speaker_ref,omitempty" jsonschema:"preset speaker reference when voice_id is omitted"`
	Text       string `json:"text,omitempty" jsonschema:"sample text to synthesize"`
}

// PreviewVoiceOutput returns the base64-encoded watermarked WAV payload and duration metadata.
type PreviewVoiceOutput struct {
	VoiceID     string `json:"voice_id,omitempty"`
	EngineKind  string `json:"engine_kind,omitempty"`
	AudioWAVB64 string `json:"audio_wav_b64"`
	DurationMS  int    `json:"duration_ms"`
	SampleRate  int    `json:"sample_rate"`
	Watermarked bool   `json:"watermarked"`
}

// VoiceHub is the optional tenant-isolated voice studio port attached to Gateway.
// Every method receives tenantID derived exclusively from the authenticated HTTP context.
type VoiceHub interface {
	ListVoices(ctx context.Context, tenantID string, in ListVoicesInput) (ListVoicesOutput, error)
	CreateVoice(ctx context.Context, tenantID string, in CreateVoiceInput) (CreateVoiceOutput, error)
	PreviewVoice(ctx context.Context, tenantID string, in PreviewVoiceInput) (PreviewVoiceOutput, error)
}

func (g *Gateway) getVoiceHub() VoiceHub {
	g.voiceHubMu.RLock()
	h := g.voiceHub
	g.voiceHubMu.RUnlock()
	return h
}

func (g *Gateway) registerVoiceTools(srv *mcp.Server, boundTenant string) {
	mcp.AddTool(srv, &mcp.Tool{
		Name:        "list_voices",
		Description: "List ready speech engines, official preset voices, and enabled organization voices.",
	}, func(ctx context.Context, _ *mcp.CallToolRequest, in ListVoicesInput) (*mcp.CallToolResult, ListVoicesOutput, error) {
		ctx, tid, err := g.prepareToolContext(ctx, boundTenant)
		if err != nil {
			return nil, ListVoicesOutput{}, err
		}
		out, err := g.execListVoices(ctx, tid, in)
		return nil, out, err
	})

	mcp.AddTool(srv, &mcp.Tool{
		Name:        "create_voice",
		Description: "Adopt an official preset voice or design a new voice from natural-language description (24kHz cleaned anchor). Blocked on untrusted voice turns; cloning requires /admin/speech.",
	}, func(ctx context.Context, _ *mcp.CallToolRequest, in CreateVoiceInput) (*mcp.CallToolResult, CreateVoiceOutput, error) {
		ctx, tid, err := g.prepareToolContext(ctx, boundTenant)
		if err != nil {
			return nil, CreateVoiceOutput{}, err
		}
		out, err := g.execCreateVoice(ctx, tid, in)
		return nil, out, err
	})

	mcp.AddTool(srv, &mcp.Tool{
		Name:        "preview_voice",
		Description: "Synthesize a 51-bit BCH watermarked WAV preview for an enabled voice or preset. Blocked on untrusted voice turns.",
	}, func(ctx context.Context, _ *mcp.CallToolRequest, in PreviewVoiceInput) (*mcp.CallToolResult, PreviewVoiceOutput, error) {
		ctx, tid, err := g.prepareToolContext(ctx, boundTenant)
		if err != nil {
			return nil, PreviewVoiceOutput{}, err
		}
		out, err := g.execPreviewVoice(ctx, tid, in)
		return nil, out, err
	})
}

func (g *Gateway) execListVoices(ctx context.Context, tid string, in ListVoicesInput) (ListVoicesOutput, error) {
	hub := g.getVoiceHub()
	if hub == nil {
		return ListVoicesOutput{}, ErrVoiceHubDisabled
	}
	out, err := hub.ListVoices(ctx, tid, in)
	if out.Engines == nil {
		out.Engines = []VoiceEngineStatus{}
	}
	if out.Presets == nil {
		out.Presets = []VoicePresetSummary{}
	}
	if out.Voices == nil {
		out.Voices = []VoiceItem{}
	}
	return out, err
}

func (g *Gateway) execCreateVoice(ctx context.Context, tid string, in CreateVoiceInput) (CreateVoiceOutput, error) {
	if _, untrusted := UntrustedTurnFromContext(ctx); untrusted {
		return CreateVoiceOutput{}, fmt.Errorf("%w: create_voice is forbidden during untrusted voice turns", ErrApprovalRequired)
	}
	hub := g.getVoiceHub()
	if hub == nil {
		return CreateVoiceOutput{}, ErrVoiceHubDisabled
	}

	srcKind := strings.ToLower(strings.TrimSpace(in.SourceKind))
	if srcKind == "cloned" || srcKind == "clone" {
		return CreateVoiceOutput{}, ErrVoiceCloneDirect
	}
	if srcKind == "" {
		if strings.TrimSpace(in.SpeakerRef) != "" && strings.TrimSpace(in.VoicePrompt) == "" {
			srcKind = "preset"
		} else if strings.TrimSpace(in.VoicePrompt) != "" {
			srcKind = "designed"
		}
	}
	switch srcKind {
	case "preset":
		if strings.TrimSpace(in.SpeakerRef) == "" {
			return CreateVoiceOutput{}, errors.New("mcp: speaker_ref is required when source_kind is preset")
		}
	case "designed":
		if strings.TrimSpace(in.VoicePrompt) == "" {
			return CreateVoiceOutput{}, errors.New("mcp: voice_prompt is required when source_kind is designed")
		}
	default:
		return CreateVoiceOutput{}, errors.New("mcp: source_kind must be preset or designed")
	}
	in.SourceKind = srcKind
	return hub.CreateVoice(ctx, tid, in)
}

func (g *Gateway) execPreviewVoice(ctx context.Context, tid string, in PreviewVoiceInput) (PreviewVoiceOutput, error) {
	if _, untrusted := UntrustedTurnFromContext(ctx); untrusted {
		return PreviewVoiceOutput{}, fmt.Errorf("%w: preview_voice is forbidden during untrusted voice turns", ErrApprovalRequired)
	}
	hub := g.getVoiceHub()
	if hub == nil {
		return PreviewVoiceOutput{}, ErrVoiceHubDisabled
	}
	if strings.TrimSpace(in.VoiceID) == "" && (strings.TrimSpace(in.EngineKind) == "" || strings.TrimSpace(in.SpeakerRef) == "") {
		return PreviewVoiceOutput{}, errors.New("mcp: voice_id or (engine_kind and speaker_ref) is required")
	}
	return hub.PreviewVoice(ctx, tid, in)
}
