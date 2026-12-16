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
	ErrVDISlotBusy         = errors.New("store: vdi slot holds live session")
	ErrDeviceQuota         = errors.New("store: device quota exceeded")
	ErrDeviceRevoked       = errors.New("store: device revoked")
	ErrLastOrgAdmin        = errors.New("store: last active org_admin protected")
	ErrInsufficientFunds   = errors.New("store: insufficient balance for lease")
	ErrClockPoison         = errors.New("store: monotonic clock poison rejected")
	ErrAuditImmutable      = errors.New("store: audit mutation forbidden")
	ErrAlreadyBootstrapped = errors.New("store: tenant already bootstrapped")
)

type Tenant struct {
	TenantID          string          `json:"tenant_id"`
	Code              string          `json:"code,omitempty"`
	Name              string          `json:"name"`
	Edition           string          `json:"edition"`
	Tier              string          `json:"tier"`
	Status            string          `json:"status"`
	GroupID           string          `json:"group_id"`
	Meta              json.RawMessage `json:"meta"`
	BalanceMicros     int64           `json:"balance_micros"`
	FrozenMicros      int64           `json:"frozen_micros"`
	CreditMicros      int64           `json:"credit_micros"`
	MonthlyUsedMicros int64           `json:"monthly_used_micros"`
	MonthlyCapMicros  int64           `json:"monthly_cap_micros"`
	KBSpaceID         int64           `json:"kb_space_id"`
	DEKWrap           []byte          `json:"dek_wrap,omitempty"`
	AuthVer           int             `json:"auth_ver"`
	AuthCfg           json.RawMessage `json:"auth_cfg,omitempty"`
	CreatedAt         time.Time       `json:"created_at"`
	UpdatedAt         time.Time       `json:"updated_at"`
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
	AuthUser    string          `json:"auth_user,omitempty"`
	SecretEnc   []byte          `json:"secret_enc,omitempty"`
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
	TenantID    string    `json:"tenant_id"`
	ID          string    `json:"id"`
	Name        string    `json:"name"`
	SpeakerRef  string    `json:"speaker_ref"`
	Phrase      string    `json:"phrase"`
	SealHash    string    `json:"seal_hash"`
	SNRdB       float64   `json:"snr_db"`
	Enabled     bool      `json:"enabled"`
	Role        string    `json:"role,omitempty"`
	Embedding   []byte    `json:"embedding,omitempty"`
	CosineMin   float32   `json:"cosine_min,omitempty"`
	AuthDocHash string    `json:"auth_doc_hash,omitempty"`
	CreatedAt   time.Time `json:"created_at"`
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

type Route struct {
	TenantID      string     `json:"tenant_id"`
	ID            string     `json:"id"`
	Code          string     `json:"code"`
	Name          string     `json:"name"`
	Direction     string     `json:"direction"`
	DID           string     `json:"did"`
	TrunkID       string     `json:"trunk_id"`
	SpeechID      string     `json:"speech_id"`
	SchemaID      string     `json:"schema_id"`
	VoiceID       string     `json:"voice_id"`
	KBID          string     `json:"kb_id"`
	GroupID       string     `json:"group_id"`
	Greeting      string     `json:"greeting"`
	Enabled       bool       `json:"enabled"`
	DIDVerified   bool       `json:"did_verified,omitempty"`
	DailyLimit    int        `json:"daily_limit,omitempty"`
	CooldownUntil *time.Time `json:"cooldown_until,omitempty"`
	CreatedAt     time.Time  `json:"created_at"`
	UpdatedAt     time.Time  `json:"updated_at"`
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
	Timezone  string          `json:"timezone,omitempty"`
	GateMode  string          `json:"gate_mode,omitempty"`
	VoiceID   string          `json:"voice_id,omitempty"`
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
	TenantID       string          `json:"tenant_id"`
	ID             string          `json:"id"`
	RouteID        string          `json:"route_id"`
	TrunkID        string          `json:"trunk_id"`
	EntryID        string          `json:"entry_id"`
	Direction      string          `json:"direction"`
	Caller         string          `json:"caller"`
	Callee         string          `json:"callee"`
	Status         string          `json:"status"`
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
	Status    string
	Direction string
	EntryID   string
	Limit     int
	Offset    int
}

type Utterance struct {
	TenantID    string    `json:"tenant_id"`
	CallID      string    `json:"call_id"`
	Seq         int       `json:"seq"`
	Channel     int16     `json:"channel"`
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
	CreatedAt time.Time       `json:"created_at"`
}

type Brief struct {
	TenantID     string     `json:"tenant_id"`
	ID           string     `json:"id"`
	CallID       string     `json:"call_id"`
	EntryID      string     `json:"entry_id,omitempty"`
	Kind         string     `json:"kind,omitempty"`
	Title        string     `json:"title"`
	Summary      string     `json:"summary"`
	Level        string     `json:"level"`
	Tags         []string   `json:"tags"`
	GroupID      string     `json:"group_id"`
	ClaimedBy    string     `json:"claimed_by,omitempty"`
	ClaimedUntil *time.Time `json:"claimed_until,omitempty"`
	ResolvedAt   *time.Time `json:"resolved_at,omitempty"`
	CreatedAt    time.Time  `json:"created_at"`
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
