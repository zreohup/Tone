package store

import (
	"encoding/json"
	"errors"
	"time"
)

var (
	ErrEmptyTenant         = errors.New("store: empty tenant id")
	ErrInvalidArgument     = errors.New("store: invalid argument")
	ErrNotFound            = errors.New("store: record not found")
	ErrRankLocked          = errors.New("store: schedule locked by higher source_rank")
	ErrLeftChannelEvidence = errors.New("store: right channel (channel=1) customer audio evidence required")
)

type Tenant struct {
	TenantID  string          `json:"tenant_id"`
	Name      string          `json:"name"`
	Edition   string          `json:"edition"`
	Tier      string          `json:"tier"`
	Status    string          `json:"status"`
	GroupID   string          `json:"group_id"`
	Meta      json.RawMessage `json:"meta"`
	CreatedAt time.Time       `json:"created_at"`
	UpdatedAt time.Time       `json:"updated_at"`
}

type Trunk struct {
	TenantID    string          `json:"tenant_id"`
	ID          string          `json:"id"`
	Name        string          `json:"name"`
	Mode        string          `json:"mode"`
	Host        string          `json:"host"`
	Port        int             `json:"port"`
	Transport   string          `json:"transport"`
	Callers     []string        `json:"callers"`
	Region      string          `json:"region"`
	CPSLimit    int             `json:"cps_limit"`
	MaxLines    int             `json:"max_lines"`
	RetryCap24h int             `json:"retry_cap_24h"`
	NullCoolSec int             `json:"null_cool_sec"`
	QuietHours  json.RawMessage `json:"quiet_hours"`
	Enabled     bool            `json:"enabled"`
	CreatedAt   time.Time       `json:"created_at"`
	UpdatedAt   time.Time       `json:"updated_at"`
}

type SpeechCfg struct {
	TenantID  string    `json:"tenant_id"`
	ID        string    `json:"id"`
	Code      string    `json:"code"`
	Name      string    `json:"name"`
	IsDefault bool      `json:"is_default"`
	ASRKind   string    `json:"asr_kind"`
	ASRURL    string    `json:"asr_url"`
	TTSKind   string    `json:"tts_kind"`
	TTSURL    string    `json:"tts_url"`
	Speed     float64   `json:"speed"`
	SilenceMS int       `json:"silence_ms"`
	BargeMS   int       `json:"barge_ms"`
	Hotwords  []string  `json:"hotwords"`
	CreatedAt time.Time `json:"created_at"`
	UpdatedAt time.Time `json:"updated_at"`
}

type Voice struct {
	TenantID   string    `json:"tenant_id"`
	ID         string    `json:"id"`
	Name       string    `json:"name"`
	SpeakerRef string    `json:"speaker_ref"`
	Phrase     string    `json:"phrase"`
	SealHash   string    `json:"seal_hash"`
	SNRdB      float64   `json:"snr_db"`
	Enabled    bool      `json:"enabled"`
	CreatedAt  time.Time `json:"created_at"`
}

type Schema struct {
	TenantID     string          `json:"tenant_id"`
	ID           string          `json:"id"`
	Code         string          `json:"code"`
	Title        string          `json:"title"`
	Version      int             `json:"version"`
	Spec         json.RawMessage `json:"spec"`
	NeedEvidence bool            `json:"need_evidence"`
	CreatedAt    time.Time       `json:"created_at"`
	UpdatedAt    time.Time       `json:"updated_at"`
}

type Guard struct {
	TenantID   string    `json:"tenant_id"`
	ID         string    `json:"id"`
	Code       string    `json:"code"`
	Phrases    []string  `json:"phrases"`
	Pattern    string    `json:"pattern"`
	Action     string    `json:"action"`
	Reply      string    `json:"reply"`
	TransferTo string    `json:"transfer_to"`
	Enabled    bool      `json:"enabled"`
	CreatedAt  time.Time `json:"created_at"`
	UpdatedAt  time.Time `json:"updated_at"`
}

type Route struct {
	TenantID  string    `json:"tenant_id"`
	ID        string    `json:"id"`
	Code      string    `json:"code"`
	Name      string    `json:"name"`
	Direction string    `json:"direction"`
	DID       string    `json:"did"`
	TrunkID   string    `json:"trunk_id"`
	SpeechID  string    `json:"speech_id"`
	SchemaID  string    `json:"schema_id"`
	VoiceID   string    `json:"voice_id"`
	KBID      string    `json:"kb_id"`
	GroupID   string    `json:"group_id"`
	Greeting  string    `json:"greeting"`
	Enabled   bool      `json:"enabled"`
	CreatedAt time.Time `json:"created_at"`
	UpdatedAt time.Time `json:"updated_at"`
}

type Entry struct {
	TenantID  string          `json:"tenant_id"`
	ID        string          `json:"id"`
	ExtID     string          `json:"ext_id"`
	Name      string          `json:"name"`
	Phone     string          `json:"phone"`
	Region    string          `json:"region"`
	Tags      string          `json:"tags"`
	Attrs     json.RawMessage `json:"attrs"`
	OptOut    bool            `json:"opt_out"`
	CreatedAt time.Time       `json:"created_at"`
	UpdatedAt time.Time       `json:"updated_at"`
}

type EntryQuery struct {
	Query         string
	Region        string
	ExcludeOptOut bool
	Limit         int
}

type Resource struct {
	TenantID  string          `json:"tenant_id"`
	ID        string          `json:"id"`
	ParentID  string          `json:"parent_id"`
	Kind      string          `json:"kind"`
	Code      string          `json:"code"`
	Name      string          `json:"name"`
	Capacity  int             `json:"capacity"`
	Meta      json.RawMessage `json:"meta"`
	Active    bool            `json:"active"`
	CreatedAt time.Time       `json:"created_at"`
	UpdatedAt time.Time       `json:"updated_at"`
}

type Schedule struct {
	TenantID   string    `json:"tenant_id"`
	ID         string    `json:"id"`
	ResourceID string    `json:"resource_id"`
	SlotDate   string    `json:"slot_date"`
	SlotWindow string    `json:"slot_window"`
	Status     string    `json:"status"`
	QuotaTotal int       `json:"quota_total"`
	QuotaUsed  int       `json:"quota_used"`
	SourceRank int       `json:"source_rank"`
	Reason     string    `json:"reason"`
	UpdatedBy  string    `json:"updated_by"`
	CreatedAt  time.Time `json:"created_at"`
	UpdatedAt  time.Time `json:"updated_at"`
}

type ScheduleFilter struct {
	ResourceID string
	FromDate   string
	ToDate     string
	Status     string
}

type PutScheduleResult struct {
	Schedule Schedule `json:"schedule"`
	OutboxID int64    `json:"outbox_id"`
}

type Call struct {
	TenantID    string          `json:"tenant_id"`
	ID          string          `json:"id"`
	RouteID     string          `json:"route_id"`
	TrunkID     string          `json:"trunk_id"`
	EntryID     string          `json:"entry_id"`
	Direction   string          `json:"direction"`
	Caller      string          `json:"caller"`
	Callee      string          `json:"callee"`
	Status      string          `json:"status"`
	StartedAt   *time.Time      `json:"started_at,omitempty"`
	AnsweredAt  *time.Time      `json:"answered_at,omitempty"`
	EndedAt     *time.Time      `json:"ended_at,omitempty"`
	DurationSec int             `json:"duration_sec"`
	WAVPath     string          `json:"wav_path"`
	SealHash    string          `json:"seal_hash"`
	HangupCause string          `json:"hangup_cause"`
	Meta        json.RawMessage `json:"meta"`
	CreatedAt   time.Time       `json:"created_at"`
}

type CallFilter struct {
	Status    string
	Direction string
	EntryID   string
	Limit     int
	Offset    int
}

type Utterance struct {
	TenantID   string    `json:"tenant_id"`
	CallID     string    `json:"call_id"`
	Seq        int       `json:"seq"`
	Channel    int16     `json:"channel"`
	StartMS    int       `json:"start_ms"`
	EndMS      int       `json:"end_ms"`
	Text       string    `json:"text"`
	Confidence float64   `json:"confidence"`
	AudioHash  string    `json:"audio_hash"`
	CreatedAt  time.Time `json:"created_at"`
}

type EvidenceItem struct {
	Field        string `json:"field,omitempty"`
	UtteranceSeq int    `json:"utterance_seq"`
	Quote        string `json:"quote,omitempty"`
}

type Record struct {
	TenantID  string          `json:"tenant_id"`
	ID        string          `json:"id"`
	CallID    string          `json:"call_id"`
	SchemaID  string          `json:"schema_id"`
	EntryID   string          `json:"entry_id,omitempty"`
	Data      json.RawMessage `json:"data"`
	Evidence  []EvidenceItem  `json:"evidence"`
	CreatedAt time.Time       `json:"created_at"`
}

type Brief struct {
	TenantID  string    `json:"tenant_id"`
	ID        string    `json:"id"`
	CallID    string    `json:"call_id"`
	Title     string    `json:"title"`
	Summary   string    `json:"summary"`
	Level     string    `json:"level"`
	Tags      []string  `json:"tags"`
	GroupID   string    `json:"group_id"`
	CreatedAt time.Time `json:"created_at"`
}

type OutboxItem struct {
	TenantID  string          `json:"tenant_id"`
	ID        int64           `json:"id"`
	Topic     string          `json:"topic"`
	GroupID   string          `json:"group_id"`
	DedupKey  string          `json:"dedup_key"`
	Payload   json.RawMessage `json:"payload"`
	Status    string          `json:"status"`
	Attempts  int             `json:"attempts"`
	NextAt    time.Time       `json:"next_at"`
	LastErr   string          `json:"last_err"`
	CreatedAt time.Time       `json:"created_at"`
	UpdatedAt time.Time       `json:"updated_at"`
}
