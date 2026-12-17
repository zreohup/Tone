package store

import (
	"encoding/json"
	"errors"
	"log/slog"
	"time"
)

var (
	ErrEmptyTenant         = errors.New("store: empty tenant id")
	ErrInvalidArgument     = errors.New("store: invalid argument")
	ErrNotFound            = errors.New("store: record not found")
	ErrRankLocked          = errors.New("store: schedule locked by higher source_rank")
	ErrLeftChannelEvidence = errors.New("store: right channel (channel=1) customer audio evidence required")
	ErrVDISlotBusy         = errors.New("store: vdi slot holds live session")
	ErrDeviceQuota         = errors.New("store: device quota exceeded")
	ErrDeviceRevoked       = errors.New("store: device revoked")
	ErrLastOrgAdmin        = errors.New("store: last active org_admin protected")
	ErrInsufficientFunds   = errors.New("store: insufficient balance for lease")
	ErrClockPoison         = errors.New("store: monotonic clock poison rejected")
	ErrAuditImmutable      = errors.New("store: audit mutation forbidden")
	ErrAlreadyBootstrapped = errors.New("store: tenant already bootstrapped")
	ErrOpsManagedLocked    = errors.New("store: resource locked by ops_managed policy")
	ErrLockWithoutResource = errors.New("store: lock_without_effective_resource")
	ErrOpsTenantProtected  = errors.New("store: ops_tenant_protected")
)

type Tenant struct {
	TenantID            string          `json:"tenant_id"`
	Code                string          `json:"code,omitempty"`
	Name                string          `json:"name"`
	Edition             string          `json:"edition"`
	Tier                string          `json:"tier"`
	Status              string          `json:"status"`
	GroupID             string          `json:"group_id"`
	Meta                json.RawMessage `json:"meta"`
	BalanceMicros       int64           `json:"balance_micros"`
	FrozenMicros        int64           `json:"frozen_micros"`
	CreditMicros        int64           `json:"credit_micros"`
	MonthlyUsedMicros   int64           `json:"monthly_used_micros"`
	MonthlyCapMicros    int64           `json:"monthly_cap_micros"`
	KBSpaceID           int64           `json:"kb_space_id"`
	DEKWrap             []byte          `json:"-"`
	AuthVer             int             `json:"auth_ver"`
	AuthCfg             json.RawMessage `json:"auth_cfg,omitempty"`
	SIPMode             string          `json:"sip_mode"`
	ModelMode           string          `json:"model_mode"`
	AllowGlobalFallback bool            `json:"allow_global_fallback"`
	CredEpoch           int64           `json:"cred_epoch"`
	CreatedAt           time.Time       `json:"created_at"`
	UpdatedAt           time.Time       `json:"updated_at"`
}

func (t Tenant) LogValue() slog.Value {
	return slog.GroupValue(
		slog.String("tenant_id", t.TenantID),
		slog.String("name", t.Name),
		slog.String("edition", t.Edition),
		slog.String("status", t.Status),
		slog.String("sip_mode", t.SIPMode),
		slog.String("model_mode", t.ModelMode),
		slog.Bool("allow_global_fallback", t.AllowGlobalFallback),
		slog.Int64("cred_epoch", t.CredEpoch),
		slog.String("dek_wrap", "[REDACTED]"),
	)
}

type Trunk struct {
	TenantID      string          `json:"tenant_id"`
	ID            string          `json:"id"`
	Name          string          `json:"name"`
	Mode          string          `json:"mode"`
	Host          string          `json:"host"`
	Port          int             `json:"port"`
	Transport     string          `json:"transport"`
	Callers       []string        `json:"callers"`
	Region        string          `json:"region"`
	CPSLimit      int             `json:"cps_limit"`
	MaxLines      int             `json:"max_lines"`
	InboundResv   int             `json:"inbound_resv"`
	RetryCap24h   int             `json:"retry_cap_24h"`
	NullCoolSec   int             `json:"null_cool_sec"`
	QuietHours    json.RawMessage `json:"quiet_hours"`
	Enabled       bool            `json:"enabled"`
	AuthUser      string          `json:"auth_user,omitempty"`
	SecretEnc     []byte          `json:"-"`
	HasSecret     bool            `json:"has_secret"`
	SecretHint    string          `json:"secret_hint,omitempty"`
	ManagedBy     string          `json:"managed_by"`
	ProbeStatus   string          `json:"probe_status"`
	ProbeRTTMS    *int            `json:"probe_rtt_ms,omitempty"`
	ProbeDetail   string          `json:"probe_detail,omitempty"`
	ProbeAt       *time.Time      `json:"probe_at,omitempty"`
	RegSourceAddr string          `json:"reg_source_addr,omitempty"`
	RegContactURI string          `json:"reg_contact_uri,omitempty"`
	RegUserAgent  string          `json:"reg_user_agent,omitempty"`
	LastRegAt     *time.Time      `json:"last_reg_at,omitempty"`
	RegExpiresAt  *time.Time      `json:"reg_expires_at,omitempty"`
	ConfigRev     int64           `json:"config_rev"`
	CreatedAt     time.Time       `json:"created_at"`
	UpdatedAt     time.Time       `json:"updated_at"`
}

func (t Trunk) LogValue() slog.Value {
	return slog.GroupValue(
		slog.String("tenant_id", t.TenantID),
		slog.String("id", t.ID),
		slog.String("name", t.Name),
		slog.String("mode", t.Mode),
		slog.String("host", t.Host),
		slog.Int("port", t.Port),
		slog.String("managed_by", t.ManagedBy),
		slog.Bool("has_secret", t.HasSecret),
		slog.String("secret_enc", "[REDACTED]"),
	)
}

const ProtocolLocalOmni = "local_omni"

type ProviderCred struct {
	TenantID    string          `json:"tenant_id"`
	ID          string          `json:"id"`
	Category    string          `json:"category"`
	Protocol    string          `json:"protocol"`
	Name        string          `json:"name"`
	BaseURL     string          `json:"base_url"`
	ModelName   string          `json:"model_name"`
	AuthScheme  string          `json:"auth_scheme"`
	AuthHeader  string          `json:"auth_header"`
	ExtraCfg    json.RawMessage `json:"extra_cfg"`
	SecretEnc   []byte          `json:"-"`
	HasSecret   bool            `json:"has_secret"`
	SecretHint  string          `json:"secret_hint,omitempty"`
	EncVer      int16           `json:"enc_ver"`
	ManagedBy   string          `json:"managed_by"`
	Priority    int16           `json:"priority"`
	IsDefault   bool            `json:"is_default"`
	Enabled     bool            `json:"enabled"`
	ProbeStatus string          `json:"probe_status"`
	ProbeRTTMS  *int            `json:"probe_rtt_ms,omitempty"`
	ProbeDetail string          `json:"probe_detail,omitempty"`
	ProbeAt     *time.Time      `json:"probe_at,omitempty"`
	CreatedAt   time.Time       `json:"created_at"`
	UpdatedAt   time.Time       `json:"updated_at"`
}

func (c ProviderCred) LogValue() slog.Value {
	return slog.GroupValue(
		slog.String("tenant_id", c.TenantID),
		slog.String("id", c.ID),
		slog.String("category", c.Category),
		slog.String("protocol", c.Protocol),
		slog.String("name", c.Name),
		slog.String("managed_by", c.ManagedBy),
		slog.Bool("has_secret", c.HasSecret),
		slog.String("secret_enc", "[REDACTED]"),
	)
}

type ProviderCredEnvelope struct {
	TenantID            string          `json:"tenant_id"`
	CredID              string          `json:"cred_id"`
	Category            string          `json:"category"`
	Protocol            string          `json:"protocol"`
	Name                string          `json:"name,omitempty"`
	BaseURL             string          `json:"base_url"`
	ModelName           string          `json:"model_name"`
	AuthScheme          string          `json:"auth_scheme"`
	AuthHeader          string          `json:"auth_header"`
	ExtraCfg            json.RawMessage `json:"extra_cfg"`
	SecretEnc           []byte          `json:"-"`
	SecretHint          string          `json:"secret_hint,omitempty"`
	ManagedBy           string          `json:"managed_by"`
	Priority            int16           `json:"priority"`
	IsDefault           bool            `json:"is_default"`
	DEKWrap             []byte          `json:"-"`
	ModelMode           string          `json:"model_mode,omitempty"`
	AllowGlobalFallback bool            `json:"allow_global_fallback"`
	CredEpoch           int64           `json:"cred_epoch,omitempty"`
	UpdatedAt           time.Time       `json:"updated_at,omitempty"`
}

func (e ProviderCredEnvelope) LogValue() slog.Value {
	return slog.GroupValue(
		slog.String("tenant_id", e.TenantID),
		slog.String("cred_id", e.CredID),
		slog.String("category", e.Category),
		slog.String("protocol", e.Protocol),
		slog.String("managed_by", e.ManagedBy),
		slog.String("secret_enc", "[REDACTED]"),
		slog.String("dek_wrap", "[REDACTED]"),
	)
}

type ProviderCredChain struct {
	TenantID            string                 `json:"tenant_id"`
	ModelMode           string                 `json:"model_mode"`
	AllowGlobalFallback bool                   `json:"allow_global_fallback"`
	CredEpoch           int64                  `json:"cred_epoch"`
	DEKWrap             []byte                 `json:"-"`
	Creds               []ProviderCredEnvelope `json:"creds"`
}

func (c ProviderCredChain) LogValue() slog.Value {
	return slog.GroupValue(
		slog.String("tenant_id", c.TenantID),
		slog.String("model_mode", c.ModelMode),
		slog.Bool("allow_global_fallback", c.AllowGlobalFallback),
		slog.Int64("cred_epoch", c.CredEpoch),
		slog.Int("cred_count", len(c.Creds)),
		slog.String("dek_wrap", "[REDACTED]"),
	)
}

type SIPRegCred struct {
	TenantID  string `json:"tenant_id"`
	TrunkID   string `json:"trunk_id"`
	ManagedBy string `json:"managed_by"`
	AuthUser  string `json:"auth_user"`
	SecretEnc []byte `json:"-"`
	DEKWrap   []byte `json:"-"`
	Enabled   bool   `json:"enabled"`
}

func (c SIPRegCred) LogValue() slog.Value {
	return slog.GroupValue(
		slog.String("tenant_id", c.TenantID),
		slog.String("trunk_id", c.TrunkID),
		slog.String("managed_by", c.ManagedBy),
		slog.String("auth_user", c.AuthUser),
		slog.Bool("enabled", c.Enabled),
		slog.String("secret_enc", "[REDACTED]"),
		slog.String("dek_wrap", "[REDACTED]"),
	)
}

type TenantDEKRow struct {
	TenantID string `json:"tenant_id"`
	DEKWrap  []byte `json:"-"`
}

func (r TenantDEKRow) LogValue() slog.Value {
	return slog.GroupValue(
		slog.String("tenant_id", r.TenantID),
		slog.String("dek_wrap", "[REDACTED]"),
	)
}

type TrunkProbeUpdate struct {
	Status string
	RTTMS  *int
	Detail string
	At     time.Time
}

type ProviderCredProbeUpdate struct {
	Status string
	RTTMS  *int
	Detail string
	At     time.Time
}

type SIPRegTouchInput struct {
	TenantID   string
	TrunkID    string
	SourceAddr string
	ContactURI string
	UserAgent  string
	ExpiresSec int
}

type SpeechCfg struct {
	TenantID      string    `json:"tenant_id"`
	ID            string    `json:"id"`
	Code          string    `json:"code"`
	Name          string    `json:"name"`
	IsDefault     bool      `json:"is_default"`
	ASRKind       string    `json:"asr_kind"`
	ASRURL        string    `json:"asr_url"`
	TTSKind       string    `json:"tts_kind"`
	TTSURL        string    `json:"tts_url"`
	Speed         float64   `json:"speed"`
	SilenceMS     int       `json:"silence_ms"`
	BargeMS       int       `json:"barge_ms"`
	Hotwords      []string  `json:"hotwords"`
	VoiceID       string    `json:"voice_id,omitempty"`
	SystemPrompt  string    `json:"system_prompt,omitempty"`
	Greeting      string    `json:"greeting,omitempty"`
	SoothingText  string    `json:"soothing_text,omitempty"`
	Objective     string    `json:"objective,omitempty"`
	StrictCascade bool      `json:"strict_cascade,omitempty"`
	CreatedAt     time.Time `json:"created_at"`
	UpdatedAt     time.Time `json:"updated_at"`
}

type Voice struct {
	TenantID      string          `json:"tenant_id"`
	ID            string          `json:"id"`
	Name          string          `json:"name"`
	SpeakerRef    string          `json:"speaker_ref"`
	Phrase        string          `json:"phrase"`
	SealHash      string          `json:"seal_hash"`
	SNRdB         float64         `json:"snr_db"`
	Enabled       bool            `json:"enabled"`
	Role          string          `json:"role,omitempty"`
	Embedding     []byte          `json:"embedding,omitempty"`
	CosineMin     float32         `json:"cosine_min,omitempty"`
	AuthDocHash   string          `json:"auth_doc_hash,omitempty"`
	SourceKind    string          `json:"source_kind"`
	EngineKind    string          `json:"engine_kind"`
	TargetModel   string          `json:"target_model,omitempty"`
	VoicePrompt   string          `json:"voice_prompt,omitempty"`
	PreviewText   string          `json:"preview_text,omitempty"`
	RefWAVPath    string          `json:"ref_wav_path,omitempty"`
	RefTranscript string          `json:"ref_transcript,omitempty"`
	Gender        string          `json:"gender"`
	Lang          string          `json:"lang"`
	Tags          []string        `json:"tags"`
	FallbackID    string          `json:"fallback_id,omitempty"`
	Meta          json.RawMessage `json:"meta"`
	CreatedAt     time.Time       `json:"created_at"`
}

type SchemaFieldSpec struct {
	Key          string   `json:"key"`
	Label        string   `json:"label"`
	Type         string   `json:"type,omitempty"`
	DataType     string   `json:"data_type,omitempty"`
	Required     bool     `json:"required,omitempty"`
	NeedEvidence bool     `json:"need_evidence,omitempty"`
	Options      []string `json:"options,omitempty"`
	Pattern      string   `json:"pattern,omitempty"`
}

type Schema struct {
	TenantID     string          `json:"tenant_id"`
	ID           string          `json:"id"`
	Code         string          `json:"code"`
	Title        string          `json:"title"`
	Version      int             `json:"version"`
	Spec         json.RawMessage `json:"spec"`
	NeedEvidence bool            `json:"need_evidence"`
	ReviewSig    string          `json:"review_sig,omitempty"`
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
	Phase      string    `json:"phase,omitempty"`
	Aliases    []string  `json:"aliases,omitempty"`
	CreatedAt  time.Time `json:"created_at"`
	UpdatedAt  time.Time `json:"updated_at"`
}

type Dept struct {
	TenantID    string    `json:"tenant_id"`
	ID          string    `json:"id"`
	Code        string    `json:"code"`
	Name        string    `json:"name"`
	SeatName    string    `json:"seat_name"`
	SeatRole    string    `json:"seat_role"`
	Persona     string    `json:"persona"`
	Greeting    string    `json:"greeting"`
	DialectMode string    `json:"dialect_mode"`
	Hotwords    []string  `json:"hotwords"`
	VoiceID     string    `json:"voice_id"`
	AmbientKind string    `json:"ambient_kind"`
	AmbientDB   int       `json:"ambient_db"`
	KBID        string    `json:"kb_id"`
	GroupID     string    `json:"group_id"`
	IMPolicy    string    `json:"im_policy"`
	MaxInbound  int       `json:"max_inbound"`
	MaxOutbound int       `json:"max_outbound"`
	Priority    int       `json:"priority"`
	Enabled     bool      `json:"enabled"`
	CreatedAt   time.Time `json:"created_at"`
	UpdatedAt   time.Time `json:"updated_at"`
}

type Route struct {
	TenantID      string     `json:"tenant_id"`
	ID            string     `json:"id"`
	Code          string     `json:"code"`
	Name          string     `json:"name"`
	Direction     string     `json:"direction"`
	DID           string     `json:"did"`
	TrunkID       string     `json:"trunk_id"`
	DeptID        string     `json:"dept_id,omitempty"`
	SpeechID      string     `json:"speech_id"`
	SchemaID      string     `json:"schema_id"`
	VoiceID       string     `json:"voice_id"`
	KBID          string     `json:"kb_id"`
	GroupID       string     `json:"group_id"`
	Greeting      string     `json:"greeting"`
	SystemPrompt  string     `json:"system_prompt,omitempty"`
	SoothingText  string     `json:"soothing_text,omitempty"`
	AutoExtract   bool       `json:"auto_extract"`
	Enabled       bool       `json:"enabled"`
	DIDVerified   bool       `json:"did_verified,omitempty"`
	DailyLimit    int        `json:"daily_limit,omitempty"`
	CooldownUntil *time.Time `json:"cooldown_until,omitempty"`
	MaxRetries    int        `json:"max_retries"`
	RetryDelaySec int        `json:"retry_delay_sec"`
	CreatedAt     time.Time  `json:"created_at"`
	UpdatedAt     time.Time  `json:"updated_at"`
}

type Entry struct {
	TenantID   string          `json:"tenant_id"`
	ID         string          `json:"id"`
	ExtID      string          `json:"ext_id"`
	Name       string          `json:"name"`
	Phone      string          `json:"phone"`
	Region     string          `json:"region"`
	Tags       string          `json:"tags"`
	LockedTags []string        `json:"locked_tags,omitempty"`
	Attrs      json.RawMessage `json:"attrs"`
	OptOut     bool            `json:"opt_out"`
	Timezone   string          `json:"timezone,omitempty"`
	GateMode   string          `json:"gate_mode,omitempty"`
	VoiceID    string          `json:"voice_id,omitempty"`
	CreatedAt  time.Time       `json:"created_at"`
	UpdatedAt  time.Time       `json:"updated_at"`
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
	TenantID       string          `json:"tenant_id"`
	ID             string          `json:"id"`
	ExtCallID      string          `json:"ext_call_id,omitempty"`
	BatchID        string          `json:"batch_id,omitempty"`
	RouteID        string          `json:"route_id"`
	TrunkID        string          `json:"trunk_id"`
	EntryID        string          `json:"entry_id"`
	DeptID         string          `json:"dept_id,omitempty"`
	QueueKey       string          `json:"queue_key,omitempty"`
	Priority       int             `json:"priority,omitempty"`
	Direction      string          `json:"direction"`
	Caller         string          `json:"caller"`
	Callee         string          `json:"callee"`
	Status         string          `json:"status"`
	Resolution     string          `json:"resolution,omitempty"`
	GuardHits      int             `json:"guard_hits,omitempty"`
	AITurns        int             `json:"ai_turns,omitempty"`
	CustTurns      int             `json:"cust_turns,omitempty"`
	Summary        string          `json:"summary,omitempty"`
	StartedAt      *time.Time      `json:"started_at,omitempty"`
	AnsweredAt     *time.Time      `json:"answered_at,omitempty"`
	EndedAt        *time.Time      `json:"ended_at,omitempty"`
	DurationSec    int             `json:"duration_sec"`
	WAVPath        string          `json:"wav_path"`
	SealHash       string          `json:"seal_hash"`
	HangupCause    string          `json:"hangup_cause"`
	Meta           json.RawMessage `json:"meta"`
	WMTag32        int32           `json:"wm_tag32"`
	GateState      string          `json:"gate_state,omitempty"`
	ProtectedMeta  json.RawMessage `json:"protected_meta,omitempty"`
	LeaseID        string          `json:"lease_id,omitempty"`
	ReservedMicros int64           `json:"reserved_micros,omitempty"`
	CostMicros     int64           `json:"cost_micros,omitempty"`
	SealBits       int64           `json:"seal_bits,omitempty"`
	SealManifest   json.RawMessage `json:"seal_manifest,omitempty"`
	CreatedAt      time.Time       `json:"created_at"`
}

type CallFilter struct {
	Status     string
	Direction  string
	EntryID    string
	BatchID    string
	Resolution string
	Query      string
	From       *time.Time
	To         *time.Time
	Limit      int
	Offset     int
}

type Utterance struct {
	TenantID    string    `json:"tenant_id"`
	CallID      string    `json:"call_id"`
	Seq         int       `json:"seq"`
	Channel     int16     `json:"channel"`
	Kind        string    `json:"kind,omitempty"`
	StartMS     int       `json:"start_ms"`
	EndMS       int       `json:"end_ms"`
	Text        string    `json:"text"`
	Confidence  float64   `json:"confidence"`
	AudioHash   string    `json:"audio_hash"`
	Speaker     string    `json:"speaker,omitempty"`
	Interrupted bool      `json:"interrupted,omitempty"`
	CreatedAt   time.Time `json:"created_at"`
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
	Status    string          `json:"status,omitempty"`
	Intent    string          `json:"intent,omitempty"`
	CreatedAt time.Time       `json:"created_at"`
	UpdatedAt time.Time       `json:"updated_at,omitempty"`
}

type FollowupNote struct {
	At         time.Time  `json:"at"`
	ActorID    string     `json:"actor_id"`
	ActorName  string     `json:"actor_name,omitempty"`
	Note       string     `json:"note"`
	OutcomeTag string     `json:"outcome_tag,omitempty"`
	Status     string     `json:"status,omitempty"`
	Intent     string     `json:"intent,omitempty"`
	RemindAt   *time.Time `json:"remind_at,omitempty"`
}

type Brief struct {
	TenantID      string         `json:"tenant_id"`
	ID            string         `json:"id"`
	CallID        string         `json:"call_id"`
	EntryID       string         `json:"entry_id,omitempty"`
	RecordID      string         `json:"record_id,omitempty"`
	DeptID        string         `json:"dept_id,omitempty"`
	Kind          string         `json:"kind,omitempty"`
	Title         string         `json:"title"`
	Summary       string         `json:"summary"`
	Level         string         `json:"level"`
	Tags          []string       `json:"tags"`
	GroupID       string         `json:"group_id"`
	Status        string         `json:"status,omitempty"`
	OutcomeTag    string         `json:"outcome_tag,omitempty"`
	LatestNote    string         `json:"latest_note,omitempty"`
	NotesLog      []FollowupNote `json:"notes_log,omitempty"`
	RemindAt      *time.Time     `json:"remind_at,omitempty"`
	RemindFiredAt *time.Time     `json:"remind_fired_at,omitempty"`
	AutoCallback  bool           `json:"auto_callback,omitempty"`
	ClaimedBy     string         `json:"claimed_by,omitempty"`
	ClaimedUntil  *time.Time     `json:"claimed_until,omitempty"`
	ResolvedAt    *time.Time     `json:"resolved_at,omitempty"`
	CreatedAt     time.Time      `json:"created_at"`
	UpdatedAt     time.Time      `json:"updated_at,omitempty"`
}

type OutboxItem struct {
	TenantID    string          `json:"tenant_id"`
	ID          int64           `json:"id"`
	Topic       string          `json:"topic"`
	GroupID     string          `json:"group_id"`
	DedupKey    string          `json:"dedup_key"`
	Payload     json.RawMessage `json:"payload"`
	Status      string          `json:"status"`
	Attempts    int             `json:"attempts"`
	NextAt      time.Time       `json:"next_at"`
	LeasedUntil *time.Time      `json:"leased_until,omitempty"`
	LastErr     string          `json:"last_err"`
	CreatedAt   time.Time       `json:"created_at"`
	UpdatedAt   time.Time       `json:"updated_at"`
}

type AuthCandidate struct {
	TenantID      string     `json:"tenant_id"`
	UserID        string     `json:"user_id"`
	UserName      string     `json:"user_name"`
	PwdHash       string     `json:"pwd_hash"`
	Role          string     `json:"role"`
	Status        string     `json:"status"`
	AuthVer       int        `json:"auth_ver"`
	MustChangePwd bool       `json:"must_change_pwd"`
	TOTPEnc       []byte     `json:"totp_enc,omitempty"`
	LockedUntil   *time.Time `json:"locked_until,omitempty"`
	Edition       string     `json:"edition"`
	TenantStatus  string     `json:"tenant_status"`
	AllowedRooms  []string   `json:"allowed_rooms"`
}

type User struct {
	TenantID      string     `json:"tenant_id"`
	ID            string     `json:"id"`
	Login         string     `json:"login"`
	Email         string     `json:"email"`
	Name          string     `json:"name"`
	PwdHash       string     `json:"-"`
	Role          string     `json:"role"`
	TOTPEnc       []byte     `json:"-"`
	MustChangePwd bool       `json:"must_change_pwd"`
	AllowedRooms  []string   `json:"allowed_rooms"`
	Status        string     `json:"status"`
	AuthVer       int        `json:"auth_ver"`
	FailedCnt     int16      `json:"failed_cnt"`
	LockedUntil   *time.Time `json:"locked_until,omitempty"`
	LastLoginAt   *time.Time `json:"last_login_at,omitempty"`
	CreatedAt     time.Time  `json:"created_at"`
	UpdatedAt     time.Time  `json:"updated_at"`
}

type UserPatch struct {
	ID            string
	Name          *string
	Email         *string
	Role          *string
	Status        *string
	PwdHash       *string
	TOTPEnc       []byte
	MustChangePwd *bool
	AllowedRooms  []string
	SetRooms      bool
}

type UserFilter struct {
	Role   string
	Status string
	Query  string
	Limit  int
}

type Device struct {
	TenantID     string     `json:"tenant_id"`
	ID           string     `json:"id"`
	Kind         string     `json:"kind"`
	SlotKey      string     `json:"slot_key"`
	ActiveUserID string     `json:"active_user_id,omitempty"`
	Label        string     `json:"label"`
	OSInfo       string     `json:"os_info"`
	PubKey       []byte     `json:"pub_key"`
	FPSHA256     []byte     `json:"fp_sha256"`
	RTSHA256     []byte     `json:"-"`
	LastIP       string     `json:"last_ip"`
	SessVer      int        `json:"sess_ver"`
	Status       string     `json:"status"`
	ApprovedBy   string     `json:"approved_by"`
	LastSeenAt   time.Time  `json:"last_seen_at"`
	RevokedAt    *time.Time `json:"revoked_at,omitempty"`
	CreatedAt    time.Time  `json:"created_at"`
	UpdatedAt    time.Time  `json:"updated_at"`
}

type DeviceEnroll struct {
	Kind            string
	SlotKey         string
	Label           string
	OSInfo          string
	PubKey          []byte
	FPSHA256        []byte
	LastIP          string
	Status          string
	ApprovedBy      string
	ReplaceDeviceID string
}

type VDIRebind struct {
	SlotKey  string
	NewPub   []byte
	FPSHA256 []byte
	IP       string
}

type License struct {
	TenantID   string     `json:"tenant_id"`
	ID         string     `json:"id"`
	SerialNo   string     `json:"serial_no"`
	Profile    string     `json:"profile"`
	Tag16      int        `json:"tag16"`
	MaxDevices int        `json:"max_devices"`
	VDISlots   int        `json:"vdi_slots"`
	MaxSeats   int        `json:"max_seats"`
	MaxLines   int        `json:"max_lines"`
	Packs      []string   `json:"packs"`
	RawBlob    []byte     `json:"raw_blob,omitempty"`
	SigEd25519 []byte     `json:"sig_ed25519,omitempty"`
	IssuedAt   time.Time  `json:"issued_at"`
	ExpiresAt  time.Time  `json:"expires_at"`
	GraceUntil *time.Time `json:"grace_until,omitempty"`
	MaxSeenAt  time.Time  `json:"max_seen_at"`
	ClockSkew  bool       `json:"clock_skew"`
	Status     string     `json:"status"`
	CreatedAt  time.Time  `json:"created_at"`
	UpdatedAt  time.Time  `json:"updated_at"`
}

type ClockSyncResult struct {
	Status              string     `json:"status"`
	ClockSkew           bool       `json:"clock_skew"`
	ClockPoisonRejected bool       `json:"clock_poison_rejected"`
	GraceUntil          *time.Time `json:"grace_until,omitempty"`
	ExpiresAt           time.Time  `json:"expires_at"`
	MaxSeenAt           time.Time  `json:"max_seen_at"`
}

type LeaseReceipt struct {
	TenantID       string `json:"tenant_id"`
	CallID         string `json:"call_id"`
	ReservedMicros int64  `json:"reserved_micros"`
	BalanceMicros  int64  `json:"balance_micros"`
	FrozenMicros   int64  `json:"frozen_micros"`
}

type AuditEntry struct {
	TenantID   string          `json:"tenant_id"`
	ID         string          `json:"id"`
	ActorID    string          `json:"actor_id"`
	ActorRole  string          `json:"actor_role"`
	DeviceID   string          `json:"device_id,omitempty"`
	AuthFactor string          `json:"auth_factor"`
	Action     string          `json:"action"`
	TargetKind string          `json:"target_kind"`
	TargetID   string          `json:"target_id,omitempty"`
	IPAddr     string          `json:"ip_addr,omitempty"`
	Detail     json.RawMessage `json:"detail"`
	PrevHash   []byte          `json:"prev_hash,omitempty"`
	RowHash    []byte          `json:"row_hash,omitempty"`
	CreatedAt  time.Time       `json:"created_at"`
}

type AuditFilter struct {
	Action   string
	ActorID  string
	Limit    int
	Offset   int
}

type DiagLogEntry struct {
	TimeUTC string            `json:"time_utc"`
	Level   string            `json:"level"`
	Source  string            `json:"source,omitempty"`
	Message string            `json:"message"`
	Attrs   map[string]string `json:"attrs,omitempty"`
}

type DiagIncident struct {
	TenantID     string         `json:"tenant_id"`
	ID           string         `json:"id"`
	Fingerprint  string         `json:"fingerprint"`
	Source       string         `json:"source"`
	Severity     string         `json:"severity"`
	Status       string         `json:"status"`
	Component    string         `json:"component"`
	ErrorCode    string         `json:"error_code"`
	Summary      string         `json:"summary"`
	Detail       string         `json:"detail"`
	Logs         []DiagLogEntry `json:"logs"`
	ClientIP     string         `json:"client_ip,omitempty"`
	NodeOrHost   string         `json:"node_or_host,omitempty"`
	DeviceID     string         `json:"device_id,omitempty"`
	DeviceKind   string         `json:"device_kind,omitempty"`
	FPPrefix     string         `json:"fp_prefix,omitempty"`
	UserID       string         `json:"user_id,omitempty"`
	Occurrences  int            `json:"occurrences"`
	DispatchedAt *time.Time     `json:"dispatched_at,omitempty"`
	DSBotPending bool           `json:"dsbot_pending"`
	ThreadKey    string         `json:"thread_key"`
	FirstSeenAt  time.Time      `json:"first_seen_at"`
	LastSeenAt   time.Time      `json:"last_seen_at"`
	AckedAt      *time.Time     `json:"acked_at,omitempty"`
	AckedBy      string         `json:"acked_by,omitempty"`
	ResolvedAt   *time.Time     `json:"resolved_at,omitempty"`
	CreatedAt    time.Time      `json:"created_at"`
	UpdatedAt    time.Time      `json:"updated_at"`
}

type DiagIncidentUpsertResult struct {
	Incident       DiagIncident `json:"incident"`
	Created        bool         `json:"created"`
	ShouldDispatch bool         `json:"should_dispatch"`
}

type DiagFilter struct {
	Status    string
	Severity  string
	Component string
	Limit     int
	Offset    int
}

type DiagOutboxStats struct {
	Pending int64 `json:"pending"`
	Leased  int64 `json:"leased"`
	Failed  int64 `json:"failed"`
	Sent    int64 `json:"sent"`
}

type OpsTenantSummary struct {
	TenantID            string          `json:"tenant_id"`
	Code                string          `json:"code,omitempty"`
	Name                string          `json:"name"`
	Edition             string          `json:"edition"`
	Tier                string          `json:"tier"`
	Status              string          `json:"status"`
	GroupID             string          `json:"group_id"`
	Meta                json.RawMessage `json:"meta"`
	BalanceMicros       int64           `json:"balance_micros"`
	FrozenMicros        int64           `json:"frozen_micros"`
	CreditMicros        int64           `json:"credit_micros"`
	MonthlyUsedMicros   int64           `json:"monthly_used_micros"`
	MonthlyCapMicros    int64           `json:"monthly_cap_micros"`
	KBSpaceID           int64           `json:"kb_space_id"`
	SIPMode             string          `json:"sip_mode"`
	ModelMode           string          `json:"model_mode"`
	AllowGlobalFallback bool            `json:"allow_global_fallback"`
	CredEpoch           int64           `json:"cred_epoch"`
	CreatedAt           time.Time       `json:"created_at"`
	UpdatedAt           time.Time       `json:"updated_at"`
	UserCount           int64           `json:"user_count"`
	ActiveDeviceCount   int64           `json:"active_device_count"`
	RouteCount          int64           `json:"route_count"`
	KBDocCount          int64           `json:"kb_doc_count"`
	KBChunkCount        int64           `json:"kb_chunk_count"`
	InboundCallCount    int64           `json:"inbound_call_count"`
	OutboundCallCount   int64           `json:"outbound_call_count"`
	TodayCallCount      int64           `json:"today_call_count"`
	AnsweredCallCount   int64           `json:"answered_call_count"`
	RecordCount         int64           `json:"record_count"`
	OpenBriefCount      int64           `json:"open_brief_count"`
	SchedBriefCount     int64           `json:"sched_brief_count"`
}

type TenantOpsPatch struct {
	Name                *string
	Tier                *string
	Status              *string
	MonthlyCapMicros    *int64
	CreditMicros        *int64
	SIPMode             *string
	ModelMode           *string
	AllowGlobalFallback *bool
	MetaPatch           map[string]any
}

type KBDoc struct {
	TenantID  string          `json:"tenant_id"`
	ID        string          `json:"id"`
	Title     string          `json:"title"`
	Kind      string          `json:"kind"`
	RawText   string          `json:"raw_text"`
	ChunkCfg  json.RawMessage `json:"chunk_cfg"`
	ChunkCnt  int             `json:"chunk_cnt"`
	IdxState  string          `json:"idx_state"`
	CreatedAt time.Time       `json:"created_at"`
	UpdatedAt time.Time       `json:"updated_at"`
}

type KBChunk struct {
	TenantID  string    `json:"tenant_id"`
	ID        string    `json:"id"`
	DocID     string    `json:"doc_id"`
	Seq       int       `json:"seq"`
	Heading   string    `json:"heading"`
	FAQQ      string    `json:"faq_q"`
	Content   string    `json:"content"`
	FTSTokens string    `json:"-"`
	CreatedAt time.Time `json:"created_at"`
}

type KBChunkHit struct {
	KBChunk
	DocTitle string  `json:"doc_title"`
	DocKind  string  `json:"doc_kind"`
	Score    float64 `json:"score"`
	Source   string  `json:"source"`
}

type CallFinalizeInput struct {
	Status       string
	EndedAt      *time.Time
	DurationSec  int
	WAVPath      string
	SealHash     string
	SealBits     int64
	SealManifest json.RawMessage
	HangupCause  string
	Resolution   string
	GuardHits    int
	AITurns      int
	CustTurns    int
	Summary      string
}

type CallTrendPoint struct {
	Bucket   string `json:"bucket"`
	Total    int64  `json:"total"`
	Inbound  int64  `json:"inbound"`
	Outbound int64  `json:"outbound"`
	Answered int64  `json:"answered"`
	AIAuto   int64  `json:"ai_auto"`
	Records  int64  `json:"records"`
}

type CallStats struct {
	TotalCalls       int64            `json:"total_calls"`
	InboundCalls     int64            `json:"inbound_calls"`
	OutboundCalls    int64            `json:"outbound_calls"`
	AnsweredCalls    int64            `json:"answered_calls"`
	QueuedCalls      int64            `json:"queued_calls"`
	DialingCalls     int64            `json:"dialing_calls"`
	CanceledCalls    int64            `json:"canceled_calls"`
	UnansweredCalls  int64            `json:"unanswered_calls"`
	AnswerRate       float64          `json:"answer_rate"`
	AvgDurationSec   float64          `json:"avg_duration_sec"`
	AIAutoCount      int64            `json:"ai_auto_count"`
	AIAutoRate       float64          `json:"ai_auto_rate"`
	TakeoverCount    int64            `json:"takeover_count"`
	TakeoverRate     float64          `json:"takeover_rate"`
	GuardIntercepted int64            `json:"guard_intercepted"`
	GuardRate        float64          `json:"guard_rate"`
	RecordCount      int64            `json:"record_count"`
	OpenBriefCount   int64            `json:"open_brief_count"`
	SchedBriefCount  int64            `json:"sched_brief_count"`
	DailyTrend       []CallTrendPoint `json:"daily_trend"`
	HourlyTrend      []CallTrendPoint `json:"hourly_trend"`
}

type RecordFilter struct {
	CallID   string
	SchemaID string
	EntryID  string
	Status   string
	Intent   string
	Query    string
	Limit    int
	Offset   int
}

type BriefFilter struct {
	Level   string
	Status  string
	EntryID string
	CallID  string
	DueOnly bool
	Limit   int
	Offset  int
}

type BriefFollowupInput struct {
	ActorID      string
	ActorName    string
	Status       string
	OutcomeTag   string
	Intent       string
	RecordStatus string
	Note         string
	RemindAt     *time.Time
	AutoCallback *bool
	Resolve      bool
}

type BatchTarget struct {
	EntryID   string            `json:"entry_id,omitempty"`
	BriefID   string            `json:"brief_id,omitempty"`
	Name      string            `json:"name,omitempty"`
	Phone     string            `json:"phone"`
	Variables map[string]string `json:"variables,omitempty"`
}

type BatchCreate struct {
	ID          string            `json:"id,omitempty"`
	Name        string            `json:"name"`
	Source      string            `json:"source"`
	RouteID     string            `json:"route_id,omitempty"`
	TrunkID     string            `json:"trunk_id,omitempty"`
	DeptID      string            `json:"dept_id,omitempty"`
	QueueKey    string            `json:"queue_key,omitempty"`
	Priority    int               `json:"priority,omitempty"`
	Caller      string            `json:"caller,omitempty"`
	CreatedBy   string            `json:"created_by,omitempty"`
	Variables   map[string]string `json:"variables,omitempty"`
	IncludeTags []string          `json:"include_tags,omitempty"`
	ExcludeTags []string          `json:"exclude_tags,omitempty"`
	Targets     []BatchTarget     `json:"targets"`
}

type Batch struct {
	ID            string    `json:"id"`
	Name          string    `json:"name"`
	Source        string    `json:"source"`
	RouteID       string    `json:"route_id,omitempty"`
	TrunkID       string    `json:"trunk_id,omitempty"`
	DeptID        string    `json:"dept_id,omitempty"`
	QueueKey      string    `json:"queue_key,omitempty"`
	Priority      int       `json:"priority,omitempty"`
	CreatedBy     string    `json:"created_by,omitempty"`
	Status        string    `json:"status,omitempty"`
	CreatedAt     time.Time `json:"created_at"`
	TotalCount    int64     `json:"total_count"`
	QueuedCount   int64     `json:"queued_count"`
	DialingCount  int64     `json:"dialing_count"`
	AnsweredCount int64     `json:"answered_count"`
	FailedCount   int64     `json:"failed_count"`
	RecordCount   int64     `json:"record_count"`
	SkippedOptOut int64     `json:"skipped_opt_out,omitempty"`
}

type OutboundEnqueueReq struct {
	Phone        string            `json:"phone"`
	CustomerName string            `json:"customer_name,omitempty"`
	EntryID      string            `json:"entry_id,omitempty"`
	RouteID      string            `json:"route_id,omitempty"`
	TrunkID      string            `json:"trunk_id,omitempty"`
	DeptID       string            `json:"dept_id,omitempty"`
	QueueKey     string            `json:"queue_key,omitempty"`
	Priority     int               `json:"priority,omitempty"`
	Caller       string            `json:"caller,omitempty"`
	BatchID      string            `json:"batch_id,omitempty"`
	BriefID      string            `json:"brief_id,omitempty"`
	Reason       string            `json:"reason,omitempty"`
	DedupKey     string            `json:"dedup_key,omitempty"`
	AttemptNo    int               `json:"attempt_no,omitempty"`
	Variables    map[string]string `json:"variables,omitempty"`
}

type OutboundEnqueueResult struct {
	CallID        string `json:"call_id,omitempty"`
	EntryID       string `json:"entry_id,omitempty"`
	RouteID       string `json:"route_id,omitempty"`
	TrunkID       string `json:"trunk_id,omitempty"`
	DeptID        string `json:"dept_id,omitempty"`
	QueueKey      string `json:"queue_key,omitempty"`
	Priority      int    `json:"priority,omitempty"`
	Caller        string `json:"caller,omitempty"`
	SkippedOptOut bool   `json:"skipped_opt_out,omitempty"`
}

type TagDef struct {
	TenantID   string    `json:"tenant_id"`
	ID         string    `json:"id"`
	DeptID     string    `json:"dept_id"`
	Code       string    `json:"code"`
	Name       string    `json:"name"`
	GroupCode  string    `json:"group_code"`
	Exclusive  bool      `json:"exclusive"`
	Kind       string    `json:"kind"`
	Color      string    `json:"color"`
	Criteria   string    `json:"criteria"`
	AutoOptOut bool      `json:"auto_opt_out"`
	EscalateIM bool      `json:"escalate_im"`
	HitCount   int64     `json:"hit_count"`
	Enabled    bool      `json:"enabled"`
	CreatedAt  time.Time `json:"created_at"`
	UpdatedAt  time.Time `json:"updated_at"`
}

type TagReplacement struct {
	Old       string `json:"old"`
	New       string `json:"new"`
	GroupCode string `json:"group_code,omitempty"`
}

type TagEvent struct {
	TenantID     string           `json:"tenant_id"`
	ID           string           `json:"id"`
	EntryID      string           `json:"entry_id"`
	CallID       string           `json:"call_id,omitempty"`
	DeptID       string           `json:"dept_id,omitempty"`
	ActorKind    string           `json:"actor_kind"`
	ActorName    string           `json:"actor_name,omitempty"`
	AddedTags    []string         `json:"added_tags"`
	ReplacedTags []TagReplacement `json:"replaced_tags"`
	RemovedTags  []string         `json:"removed_tags"`
	AfterTags    []string         `json:"after_tags"`
	UtteranceSeq *int             `json:"utterance_seq,omitempty"`
	Quote        string           `json:"quote,omitempty"`
	Reason       string           `json:"reason,omitempty"`
	CreatedAt    time.Time        `json:"created_at"`
}

type TagApplyInput struct {
	EntryID        string   `json:"entry_id"`
	CallID         string   `json:"call_id,omitempty"`
	DeptID         string   `json:"dept_id,omitempty"`
	ActorKind      string   `json:"actor_kind"`
	ActorName      string   `json:"actor_name,omitempty"`
	AddTags        []string `json:"add_tags,omitempty"`
	RemoveTags     []string `json:"remove_tags,omitempty"`
	CandidateNames []string `json:"candidate_names,omitempty"`
	LockTags       []string `json:"lock_tags,omitempty"`
	UnlockTags     []string `json:"unlock_tags,omitempty"`
	ForceUnlock    bool     `json:"force_unlock,omitempty"`
	UtteranceSeq   *int     `json:"utterance_seq,omitempty"`
	Quote          string   `json:"quote,omitempty"`
	Reason         string   `json:"reason,omitempty"`
}

type TagApplyResult struct {
	EntryID          string           `json:"entry_id"`
	CurrentTags      []string         `json:"current_tags"`
	AddedTags        []string         `json:"added_tags"`
	ReplacedTags     []TagReplacement `json:"replaced_tags"`
	RemovedTags      []string         `json:"removed_tags"`
	CandidateTags    []string         `json:"candidate_tags"`
	LockedTags       []string         `json:"locked_tags"`
	AutoOptedOut     bool             `json:"auto_opted_out"`
	ShouldEscalateIM bool             `json:"should_escalate_im"`
	EventID          string           `json:"event_id,omitempty"`
}

type TagPromoteInput struct {
	DeptID     *string `json:"dept_id,omitempty"`
	Name       string  `json:"name,omitempty"`
	Code       string  `json:"code,omitempty"`
	GroupCode  string  `json:"group_code,omitempty"`
	Exclusive  *bool   `json:"exclusive,omitempty"`
	Color      string  `json:"color,omitempty"`
	Criteria   string  `json:"criteria,omitempty"`
	AutoOptOut *bool   `json:"auto_opt_out,omitempty"`
	EscalateIM *bool   `json:"escalate_im,omitempty"`
}
