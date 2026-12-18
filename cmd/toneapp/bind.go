package main

import (
	"bytes"
	"context"
	"crypto/aes"
	"crypto/cipher"
	"crypto/ed25519"
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"regexp"
	"runtime"
	"strings"
	"sync"
	"time"
	"unicode/utf8"
)

const (
	maxLockDraftBytes     = 2048
	maxUnlockFailures     = 3
	maxAudioCipherBytes   = 128 * 1024
	defaultRequestTimeout = 10 * time.Second
	diagRingCap           = 40
	diagThrottleWindow    = 10 * time.Second
	diagMaxThrottleKeys   = 256
	diagMaxMsgBytes       = 512
	diagMaxDetailBytes    = 2048
	diagReportPath        = "/api/v1/diag/report"
)

// BridgeConfig configures the native Bridge shell dependencies.
type BridgeConfig struct {
	KeyTag           string
	VDISealPath      string
	VDIRootPub       ed25519.PublicKey
	DiscoverOpts     DiscoverOpts
	UserEndpointFile string
	Window           WindowCtrl
	Signer           KeySigner
	HTTPClient       *http.Client
	BaseURL          string
	CASHA256         string
	CASHA256Pins     []string
}

// LoginInput represents credentials submitted from the P1 UI (never storing tokens in WebView).
type LoginInput struct {
	TenantCode        string `json:"tenant_code"`
	Login             string `json:"login"`
	PasswordOrSSOCode string `json:"password_or_sso_code"`
	TOTPCode          string `json:"totp_code,omitempty"`
	ShiftPINOptional  string `json:"shift_pin_optional,omitempty"`
	Endpoint          string `json:"endpoint,omitempty"`
}

// SessionUser holds public identity fields exposed to WebView.
type SessionUser struct {
	ID          string `json:"id"`
	TenantID    string `json:"tenant_id"`
	Role        string `json:"role"`
	Login       string `json:"login"`
	DisplayName string `json:"display_name,omitempty"`
}

// SessionView is returned to the frontend with ZERO raw JWT or refresh tokens.
type SessionView struct {
	Authenticated      bool        `json:"authenticated"`
	EnrollmentRequired bool        `json:"enrollment_required,omitempty"`
	EnrollTicket       string      `json:"enroll_ticket,omitempty"`
	FPPrefix           string      `json:"fp_prefix,omitempty"`
	ExpiresInSec       int         `json:"expires_in_sec,omitempty"`
	AttemptsLeft       int         `json:"attempts_left,omitempty"`
	Edition            string      `json:"edition,omitempty"`
	OpsEnabled         bool        `json:"ops_enabled,omitempty"`
	TLSCertSHA256      string      `json:"tls_cert_sha256,omitempty"`
	User               SessionUser `json:"user"`
	DeviceID           string      `json:"device_id,omitempty"`
	DeviceKind         string      `json:"device_kind,omitempty"`
	ExpiresIn          int         `json:"expires_in,omitempty"`
	SeatState          string      `json:"seat_state,omitempty"`
}

// EnrollCodeInput submits a 6-digit pairing code and 202 enroll_ticket to POST /api/v1/devices/enroll-by-code.
type EnrollCodeInput struct {
	EnrollTicket     string `json:"enroll_ticket"`
	Code6            string `json:"code6"`
	Label            string `json:"label,omitempty"`
	ShiftPINOptional string `json:"shift_pin_optional,omitempty"`
}

// UnlockInput submits lock-screen unlock credentials to POST /api/v1/auth/unlock.
type UnlockInput struct {
	CredentialKind string `json:"credential_kind"`
	Secret         string `json:"secret"`
}

// UnlockView describes the unlock outcome without exposing tokens.
type UnlockView struct {
	Unlocked  bool   `json:"unlocked"`
	SeatState string `json:"seat_state"`
	Wiped     bool   `json:"wiped,omitempty"`
}

// APIResp wraps an HTTP response returned across the Wails IPC bridge.
type APIResp struct {
	Status  int               `json:"status"`
	Body    string            `json:"body"`
	Headers map[string]string `json:"headers,omitempty"`
}

// APIBinResp wraps a lossless binary HTTP response returned across the Wails IPC bridge.
type APIBinResp struct {
	Status      int               `json:"status"`
	ContentType string            `json:"content_type"`
	BodyB64     string            `json:"body_b64"`
	Err         string            `json:"err,omitempty"`
	Headers     map[string]string `json:"headers,omitempty"`
}

// DevicePubKeyView exposes the device P-256 SPKI DER public key and SHA-256 fingerprint for enrollment.
type DevicePubKeyView struct {
	PubDERB64   string `json:"pub_der_b64"`
	FPSHA256Hex string `json:"fp_sha256_hex"`
	Kind        string `json:"kind"`
}

// VoiceTicketView exposes non-secret metadata for an active per-call ephemeral voice ticket.
type VoiceTicketView struct {
	CallID    string `json:"call_id"`
	ExpiresAt string `json:"expires_at,omitempty"`
	Ready     bool   `json:"ready"`
}

type sealedDraft struct {
	tenantID  string
	userID    string
	nonce     []byte
	cipherBuf []byte
}

type diagLogEntry struct {
	TimeUTC string            `json:"time_utc"`
	Level   string            `json:"level"`
	Source  string            `json:"source"`
	Message string            `json:"message"`
	Attrs   map[string]string `json:"attrs,omitempty"`
}

type diagReportPayload struct {
	Component  string         `json:"component"`
	ErrorCode  string         `json:"error_code"`
	Severity   string         `json:"severity"`
	Summary    string         `json:"summary"`
	Detail     string         `json:"detail,omitempty"`
	DeviceID   string         `json:"device_id,omitempty"`
	DeviceKind string         `json:"device_kind"`
	FPPrefix   string         `json:"fp_prefix,omitempty"`
	Preauth    bool           `json:"preauth,omitempty"`
	Logs       []diagLogEntry `json:"logs,omitempty"`
}

// Bridge is the single exported struct bound to Wails v2 WebView IPC.
type Bridge struct {
	mu             sync.RWMutex
	cfg            BridgeConfig
	signer         KeySigner
	win            WindowCtrl
	idle           *IdleMonitor
	httpClient     *http.Client
	baseURL        string
	caSHA256       string
	caSHA256Pins   []string
	meta           MetaView
	accessToken    string
	refreshToken   string
	sessionUser    SessionUser
	deviceID       string
	deviceKind     string
	activeConnID   string
	wsReadyCh      chan struct{}
	wsSess         *wsSession
	wsFailStreak   int
	unlockFailures int
	draftKey       []byte
	drafts         map[string]*sealedDraft
	streamKeys     map[string][]byte
	voiceTicketCall string
	voiceTicket     []byte
	vdiSealRaw      []byte
	vdiSeal         *VDIPoolSeal
	windowFocused   bool
	diagMu          sync.Mutex
	diagRing        []diagLogEntry
	diagLastSent    map[string]time.Time
	diagSem         chan struct{}
	diagCtx         context.Context
	diagCancel      context.CancelFunc
	diagWG          sync.WaitGroup
	nowFn           func() time.Time
}

// NewBridge initializes hardware/VDI key signing, idle monitoring, and memory-only credential storage.
func NewBridge(cfg BridgeConfig) (*Bridge, error) {
	signer := cfg.Signer
	var seal *VDIPoolSeal
	var sealRaw []byte
	if signer == nil {
		if strings.TrimSpace(cfg.VDISealPath) != "" {
			var err error
			seal, sealRaw, err = LoadVDISeal(cfg.VDISealPath, cfg.VDIRootPub, time.Now())
			if err != nil {
				return nil, err
			}
			signer, err = NewLockedMemKey("vdi_ephemeral")
			if err != nil {
				return nil, err
			}
		} else {
			var err error
			signer, err = AcquirePhysicalSigner(cfg.KeyTag)
			if err != nil {
				return nil, err
			}
		}
	}
	client := cfg.HTTPClient
	if client == nil {
		var err error
		client, err = BuildPinnedHTTPClientMulti(cfg.CASHA256, cfg.CASHA256Pins, defaultRequestTimeout)
		if err != nil {
			return nil, err
		}
	}
	win := cfg.Window
	if win == nil {
		win = NewTrayState()
	}
	draftKey, err := deriveLockDraftKey(signer)
	if err != nil {
		return nil, fmt.Errorf("init draft key: %w", err)
	}
	diagCtx, diagCancel := context.WithCancel(context.Background())
	b := &Bridge{
		cfg:           cfg,
		signer:        signer,
		win:           win,
		httpClient:    client,
		baseURL:       strings.TrimRight(strings.TrimSpace(cfg.BaseURL), "/"),
		caSHA256:      strings.TrimSpace(cfg.CASHA256),
		caSHA256Pins:  append([]string(nil), cfg.CASHA256Pins...),
		wsReadyCh:     make(chan struct{}),
		draftKey:      draftKey,
		drafts:        make(map[string]*sealedDraft),
		streamKeys:    make(map[string][]byte),
		vdiSealRaw:    sealRaw,
		vdiSeal:       seal,
		windowFocused: true,
		diagRing:      make([]diagLogEntry, 0, diagRingCap),
		diagLastSent:  make(map[string]time.Time),
		diagSem:       make(chan struct{}, 4),
		diagCtx:       diagCtx,
		diagCancel:    diagCancel,
		nowFn:         time.Now,
	}
	b.idle = NewIdleMonitor(func(reason string) {
		b.handleIdleLock(reason)
	})
	return b, nil
}

// SetWindow updates the WindowCtrl (used by the Wails runtime startup hook).
func (b *Bridge) SetWindow(w WindowCtrl) {
	if w == nil {
		return
	}
	b.mu.Lock()
	b.win = w
	b.mu.Unlock()
}

// SetWindowFocused records whether the desktop window currently holds user focus.
func (b *Bridge) SetWindowFocused(focused bool) {
	b.mu.Lock()
	b.windowFocused = focused
	b.mu.Unlock()
}

// Close releases hardware/locked key material and zeroizes secrets.
func (b *Bridge) Close() {
	b.ClearSession()
	if b.diagCancel != nil {
		b.diagCancel()
	}
	b.diagWG.Wait()
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.signer != nil {
		b.signer.Destroy()
	}
	clear(b.draftKey)
}

func (b *Bridge) handleIdleLock(reason string) {
	b.mu.RLock()
	hasSession := b.accessToken != ""
	win := b.win
	b.mu.RUnlock()
	b.ClearVoiceTicket()
	if !hasSession {
		return
	}
	if _, err := b.CallAPI(http.MethodPost, "/api/v1/rtc/presence", `{"state":"away_locked"}`, true); err != nil {
		win.EmitEvent("auth.presence_error", err.Error())
	}
	b.mu.Lock()
	b.clearVoiceTicketLocked()
	b.activeConnID = ""
	b.mu.Unlock()
	win.EmitEvent("auth.away_locked", reason)
}

// LockWorkspace immediately zeroizes ephemeral call tickets and triggers away-lock.
func (b *Bridge) LockWorkspace(reason string) {
	if strings.TrimSpace(reason) == "" {
		reason = "manual_lock"
	}
	b.ClearVoiceTicket()
	b.handleIdleLock(reason)
}

// RequestVoiceTicket requests a single-use per-call voice ticket and holds it strictly in mutable Go memory.
func (b *Bridge) RequestVoiceTicket(callID string) (VoiceTicketView, error) {
	cid := strings.TrimSpace(callID)
	if cid == "" {
		return VoiceTicketView{}, errors.New("callID required")
	}
	resp, err := b.CallAPI(http.MethodPost, "/api/v1/calls/"+url.PathEscape(cid)+"/voice-ticket", "{}", true)
	if err != nil {
		return VoiceTicketView{}, err
	}
	if resp.Status < 200 || resp.Status >= 300 {
		return VoiceTicketView{}, fmt.Errorf("voice-ticket HTTP %d: %s", resp.Status, strings.TrimSpace(resp.Body))
	}
	var parsed struct {
		Ticket    string `json:"ticket"`
		CallID    string `json:"call_id"`
		ExpiresAt string `json:"expires_at"`
	}
	if err := json.Unmarshal([]byte(resp.Body), &parsed); err != nil {
		return VoiceTicketView{}, fmt.Errorf("decode voice-ticket: %w", err)
	}
	rawTicket := strings.TrimSpace(parsed.Ticket)
	if rawTicket == "" {
		return VoiceTicketView{}, errors.New("voice-ticket response missing ticket")
	}
	buf := make([]byte, len(rawTicket))
	copy(buf, rawTicket)

	b.mu.Lock()
	b.clearVoiceTicketLocked()
	b.voiceTicketCall = cid
	b.voiceTicket = buf
	b.mu.Unlock()

	return VoiceTicketView{
		CallID:    cid,
		ExpiresAt: parsed.ExpiresAt,
		Ready:     true,
	}, nil
}

// ClearVoiceTicket physically overwrites and discards any in-memory ephemeral voice ticket.
func (b *Bridge) ClearVoiceTicket() {
	b.mu.Lock()
	b.clearVoiceTicketLocked()
	b.mu.Unlock()
}

func (b *Bridge) clearVoiceTicketLocked() {
	if len(b.voiceTicket) > 0 {
		zeroizeBytes(b.voiceTicket)
	}
	b.voiceTicket = nil
	b.voiceTicketCall = ""
}

// Discover executes the 4-level discovery chain and caches pinned client + meta.
func (b *Bridge) Discover(manualInput string) (MetaView, error) {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	meta, client, err := DiscoverEndpoint(ctx, manualInput, b.cfg.DiscoverOpts)
	if err != nil {
		return MetaView{}, err
	}
	b.mu.Lock()
	b.meta = meta
	b.baseURL = meta.Endpoint
	if client != nil {
		b.httpClient = client
	}
	b.mu.Unlock()
	return meta, nil
}

// GetDevicePubKey returns the hardware or locked-memory P-256 SPKI DER public key (base64) and SHA-256 fingerprint.
func (b *Bridge) GetDevicePubKey() (DevicePubKeyView, error) {
	b.mu.RLock()
	signer := b.signer
	b.mu.RUnlock()
	if signer == nil {
		return DevicePubKeyView{}, errors.New("device key signer unavailable")
	}
	pubDER, err := signer.PublicDER()
	if err != nil {
		return DevicePubKeyView{}, err
	}
	fp, err := signer.FingerprintSHA256()
	if err != nil {
		return DevicePubKeyView{}, err
	}
	return DevicePubKeyView{
		PubDERB64:   base64.StdEncoding.EncodeToString(pubDER),
		FPSHA256Hex: fp,
		Kind:        signer.Kind(),
	}, nil
}

// BindVDI performs POST /api/v1/devices/vdi-bind for ephemeral VDI workstations.
func (b *Bridge) BindVDI(hostLabel string) error {
	b.mu.RLock()
	seal := b.vdiSeal
	sealRaw := b.vdiSealRaw
	signer := b.signer
	b.mu.RUnlock()
	if seal == nil || len(sealRaw) == 0 {
		return errors.New("vdi_pool.seal not loaded")
	}
	machineID, err := ReadStableMachineID()
	if err != nil {
		return err
	}
	pubDER, err := signer.PublicDER()
	if err != nil {
		return err
	}
	fp, err := signer.FingerprintSHA256()
	if err != nil {
		return err
	}
	payload, err := json.Marshal(map[string]string{
		"vdi_pool_seal_b64": base64.StdEncoding.EncodeToString(sealRaw),
		"slot_key_hex":      ComputeVDISlotKey(seal.PoolID, machineID),
		"new_pub_der_b64":   base64.StdEncoding.EncodeToString(pubDER),
		"fp_sha256_hex":     fp,
		"host_label":        hostLabel,
	})
	if err != nil {
		return err
	}
	resp, err := b.CallAPI(http.MethodPost, "/api/v1/devices/vdi-bind", string(payload), false)
	if err != nil {
		return err
	}
	if resp.Status == http.StatusConflict {
		return fmt.Errorf("vdi_slot_busy: %s", resp.Body)
	}
	if resp.Status < 200 || resp.Status >= 300 {
		return fmt.Errorf("vdi-bind HTTP %d: %s", resp.Status, resp.Body)
	}
	return nil
}

// SignIn authenticates via hardware PoP, keeping access and refresh tokens exclusively in Go memory.
func (b *Bridge) SignIn(req LoginInput) (SessionView, error) {
	if strings.TrimSpace(req.Endpoint) != "" {
		b.mu.Lock()
		b.baseURL = strings.TrimRight(strings.TrimSpace(req.Endpoint), "/")
		b.mu.Unlock()
	}
	b.mu.RLock()
	baseURL := b.baseURL
	client := b.httpClient
	signer := b.signer
	vdiSeal := b.vdiSeal
	b.mu.RUnlock()

	if baseURL == "" {
		return SessionView{}, errors.New("endpoint not discovered")
	}
	if vdiSeal != nil && signer.Kind() == "vdi_ephemeral" {
		hostLabel, hostErr := os.Hostname()
		if hostErr != nil {
			hostLabel = "vdi-node"
		}
		if err := b.BindVDI(hostLabel); err != nil {
			return SessionView{}, err
		}
	}

	pubDER, err := signer.PublicDER()
	if err != nil {
		return SessionView{}, err
	}
	fp, err := signer.FingerprintSHA256()
	if err != nil {
		return SessionView{}, err
	}
	tenantCode := strings.TrimSpace(req.TenantCode)
	if tenantCode == "" {
		tenantCode = "local"
	}
	challengeStr := tenantCode + "|" + req.Login + "|" + fp
	challengeDigest := sha256.Sum256([]byte(challengeStr))
	challengeSig, err := signer.Sign(challengeDigest)
	if err != nil {
		return SessionView{}, err
	}

	bodyMap := map[string]string{
		"tenant_code":          tenantCode,
		"login":                req.Login,
		"password_or_sso_code": req.PasswordOrSSOCode,
		"totp_code":            req.TOTPCode,
		"device_pub_der_b64":   base64.StdEncoding.EncodeToString(pubDER),
		"fp_sha256_hex":        fp,
		"challenge":            challengeStr,
		"challenge_sig_b64":    base64.RawURLEncoding.EncodeToString(challengeSig),
	}
	if req.ShiftPINOptional != "" {
		bodyMap["shift_pin_optional"] = req.ShiftPINOptional
	}
	rawBody, err := json.Marshal(bodyMap)
	if err != nil {
		return SessionView{}, err
	}

	popHeader, err := SignPoP(signer, http.MethodPost, "/api/v1/auth/login", "BOOTSTRAP", rawBody, time.Now())
	if err != nil {
		return SessionView{}, err
	}

	ctx, cancel := context.WithTimeout(context.Background(), defaultRequestTimeout)
	defer cancel()
	httpReq, err := http.NewRequestWithContext(ctx, http.MethodPost, baseURL+"/api/v1/auth/login", bytes.NewReader(rawBody))
	if err != nil {
		return SessionView{}, err
	}
	httpReq.Header.Set("Content-Type", "application/json")
	httpReq.Header.Set("X-Tone-PoP", popHeader)

	resp, err := client.Do(httpReq)
	if err != nil {
		return SessionView{}, err
	}
	defer resp.Body.Close()
	respBytes, err := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	if err != nil {
		return SessionView{}, err
	}

	if resp.StatusCode == http.StatusAccepted {
		var pending struct {
			EnrollTicket string `json:"enroll_ticket"`
			FPPrefix     string `json:"fp_prefix"`
			ExpiresIn    int    `json:"expires_in"`
			ExpiresInSec int    `json:"expires_in_sec"`
			AttemptsLeft int    `json:"attempts_left"`
			Edition      string `json:"edition"`
			OpsEnabled   bool   `json:"ops_enabled"`
		}
		if jErr := json.Unmarshal(respBytes, &pending); jErr != nil {
			pending.FPPrefix = ""
		}
		fpPrefix := strings.TrimSpace(pending.FPPrefix)
		if fpPrefix == "" && len(fp) >= 12 {
			fpPrefix = fp[:12]
		}
		expSec := pending.ExpiresInSec
		if expSec <= 0 {
			expSec = pending.ExpiresIn
		}
		return SessionView{
			Authenticated:      false,
			EnrollmentRequired: true,
			EnrollTicket:       strings.TrimSpace(pending.EnrollTicket),
			FPPrefix:           fpPrefix,
			ExpiresInSec:       expSec,
			AttemptsLeft:       pending.AttemptsLeft,
			Edition:            strings.TrimSpace(pending.Edition),
			OpsEnabled:         pending.OpsEnabled,
			DeviceKind:         signer.Kind(),
		}, nil
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return SessionView{}, fmt.Errorf("login HTTP %d: %s", resp.StatusCode, strings.TrimSpace(string(respBytes)))
	}

	return b.applyAuthenticatedSession(respBytes, signer)
}

func (b *Bridge) applyAuthenticatedSession(respBytes []byte, signer KeySigner) (SessionView, error) {
	var parsed struct {
		AccessToken   string      `json:"access_token"`
		RefreshToken  string      `json:"refresh_token"`
		ExpiresIn     int         `json:"expires_in"`
		Edition       string      `json:"edition"`
		OpsEnabled    bool        `json:"ops_enabled"`
		TLSCertSHA256 string      `json:"tls_cert_sha256"`
		User          SessionUser `json:"user"`
		Device        struct {
			ID   string `json:"id"`
			Kind string `json:"kind"`
		} `json:"device"`
		SeatState string `json:"seat_state"`
	}
	if err := json.Unmarshal(respBytes, &parsed); err != nil {
		return SessionView{}, fmt.Errorf("decode session response: %w", err)
	}
	if parsed.AccessToken == "" {
		return SessionView{}, errors.New("session response missing access_token")
	}

	b.mu.Lock()
	// Account change invalidates any leftover draft belonging to another user.
	if b.sessionUser.ID != "" && b.sessionUser.ID != parsed.User.ID {
		b.zeroizeDraftsLocked()
	}
	b.accessToken = parsed.AccessToken
	b.refreshToken = parsed.RefreshToken
	b.sessionUser = parsed.User
	b.deviceID = parsed.Device.ID
	if parsed.Device.Kind != "" {
		b.deviceKind = parsed.Device.Kind
	} else if signer != nil {
		b.deviceKind = signer.Kind()
	}
	edition := strings.TrimSpace(parsed.Edition)
	if edition == "" {
		edition = b.meta.Edition
	}
	opsEnabled := parsed.OpsEnabled || b.meta.OpsEnabled
	certPin := strings.TrimSpace(parsed.TLSCertSHA256)
	if certPin == "" {
		certPin = b.meta.TLSCertSHA256
	}
	b.unlockFailures = 0
	b.activeConnID = ""
	b.wsReadyCh = make(chan struct{})
	devKind := b.deviceKind
	b.mu.Unlock()
	b.idle.ResetUnlocked()
	b.startWSLoop()

	return SessionView{
		Authenticated: true,
		Edition:       edition,
		OpsEnabled:    opsEnabled,
		TLSCertSHA256: certPin,
		User:          parsed.User,
		DeviceID:      parsed.Device.ID,
		DeviceKind:    devKind,
		ExpiresIn:     parsed.ExpiresIn,
		SeatState:     parsed.SeatState,
	}, nil
}

// EnrollWithCode completes 6-digit pairing using hardware/locked P-256 signature and activates the session.
func (b *Bridge) EnrollWithCode(enrollTicket, code6, label string) (SessionView, error) {
	return b.enrollWithCodeInput(EnrollCodeInput{
		EnrollTicket: enrollTicket,
		Code6:        code6,
		Label:        label,
	})
}

func (b *Bridge) enrollWithCodeInput(req EnrollCodeInput) (SessionView, error) {
	enrollTicket := strings.TrimSpace(req.EnrollTicket)
	code6 := strings.TrimSpace(req.Code6)
	if enrollTicket == "" {
		return SessionView{}, errors.New("enroll_ticket required")
	}
	if len(code6) != 6 {
		return SessionView{}, errors.New("6-digit enrollment code required")
	}
	b.mu.RLock()
	baseURL := b.baseURL
	client := b.httpClient
	signer := b.signer
	vdiSeal := b.vdiSeal
	b.mu.RUnlock()

	if baseURL == "" {
		return SessionView{}, errors.New("endpoint not discovered")
	}
	if signer == nil {
		return SessionView{}, errors.New("device key signer unavailable")
	}
	pubDER, err := signer.PublicDER()
	if err != nil {
		return SessionView{}, err
	}
	fp, err := signer.FingerprintSHA256()
	if err != nil {
		return SessionView{}, err
	}

	challengeStr := enrollTicket + "|" + code6 + "|" + fp
	challengeDigest := sha256.Sum256([]byte(challengeStr))
	challengeSig, err := signer.Sign(challengeDigest)
	if err != nil {
		return SessionView{}, err
	}

	label := strings.TrimSpace(req.Label)
	if label == "" {
		if host, hErr := os.Hostname(); hErr == nil && strings.TrimSpace(host) != "" {
			label = strings.TrimSpace(host)
		} else {
			label = "tone-desktop"
		}
	}
	bodyMap := map[string]string{
		"enroll_ticket":     enrollTicket,
		"code6":             code6,
		"label":             label,
		"os_info":           runtime.GOOS + "/" + runtime.GOARCH,
		"pub_der_b64":       base64.StdEncoding.EncodeToString(pubDER),
		"fp_sha256_hex":     fp,
		"challenge_sig_b64": base64.RawURLEncoding.EncodeToString(challengeSig),
	}
	if vdiSeal != nil {
		if machineID, mErr := ReadStableMachineID(); mErr == nil && strings.TrimSpace(machineID) != "" {
			bodyMap["slot_key"] = ComputeVDISlotKey(vdiSeal.PoolID, machineID)
		}
	}
	if pin := strings.TrimSpace(req.ShiftPINOptional); pin != "" {
		bodyMap["shift_pin_optional"] = pin
	}

	rawBody, err := json.Marshal(bodyMap)
	if err != nil {
		return SessionView{}, err
	}
	const enrollPath = "/api/v1/devices/enroll-by-code"
	popHeader, err := SignPoP(signer, http.MethodPost, enrollPath, "BOOTSTRAP", rawBody, time.Now())
	if err != nil {
		return SessionView{}, err
	}

	ctx, cancel := context.WithTimeout(context.Background(), defaultRequestTimeout)
	defer cancel()
	httpReq, err := http.NewRequestWithContext(ctx, http.MethodPost, baseURL+enrollPath, bytes.NewReader(rawBody))
	if err != nil {
		return SessionView{}, err
	}
	httpReq.Header.Set("Content-Type", "application/json")
	httpReq.Header.Set("X-Tone-PoP", popHeader)

	resp, err := client.Do(httpReq)
	if err != nil {
		return SessionView{}, err
	}
	defer resp.Body.Close()
	respBytes, err := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	if err != nil {
		return SessionView{}, err
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return SessionView{}, fmt.Errorf("enroll-by-code HTTP %d: %s", resp.StatusCode, strings.TrimSpace(string(respBytes)))
	}
	return b.applyAuthenticatedSession(respBytes, signer)
}

// CallAPI proxies REST and /api/bot calls from WebView, attaching Bearer JWT and live X-Tone-PoP.
func (b *Bridge) CallAPI(method, path, bodyJSON string, needPoP bool) (APIResp, error) {
	return b.CallAPIWithHeaders(method, path, bodyJSON, needPoP, nil)
}

// CallAPIWithHeaders proxies REST calls with optional extra headers (such as X-Tone-StepUp).
func (b *Bridge) CallAPIWithHeaders(method, path, bodyJSON string, needPoP bool, extraHeaders map[string]string) (APIResp, error) {
	status, respBytes, _, headers, err := b.doAPIRequest(method, path, bodyJSON, needPoP, extraHeaders, 4<<20)
	if err != nil {
		return APIResp{}, err
	}
	return APIResp{
		Status:  status,
		Body:    string(respBytes),
		Headers: headers,
	}, nil
}

// CallAPIBinary proxies REST calls returning raw binary payloads (WAV/ZIP) encoded as lossless Base64.
func (b *Bridge) CallAPIBinary(method, path, bodyJSON string, needPoP bool) (APIBinResp, error) {
	status, respBytes, contentType, headers, err := b.doAPIRequest(method, path, bodyJSON, needPoP, nil, 32<<20)
	if err != nil {
		return APIBinResp{}, err
	}
	var errMsg string
	if status >= 400 {
		errMsg = strings.TrimSpace(string(respBytes))
	}
	return APIBinResp{
		Status:      status,
		ContentType: contentType,
		BodyB64:     base64.StdEncoding.EncodeToString(respBytes),
		Err:         errMsg,
		Headers:     headers,
	}, nil
}

func (b *Bridge) doAPIRequest(method, path, bodyJSON string, needPoP bool, extraHeaders map[string]string, maxRespBytes int64) (int, []byte, string, map[string]string, error) {
	b.mu.RLock()
	baseURL := b.baseURL
	client := b.httpClient
	token := b.accessToken
	connID := b.activeConnID
	signer := b.signer
	b.mu.RUnlock()

	if baseURL == "" {
		return 0, nil, "", nil, errors.New("endpoint not discovered")
	}
	cleanMethod := strings.ToUpper(strings.TrimSpace(method))
	if cleanMethod == "" {
		cleanMethod = http.MethodGet
	}
	cleanPath := strings.TrimSpace(path)
	if !strings.HasPrefix(cleanPath, "/") {
		return 0, nil, "", nil, errors.New("relative path starting with / required")
	}
	parsedPath, err := url.Parse(cleanPath)
	if err != nil || parsedPath.IsAbs() {
		return 0, nil, "", nil, errors.New("invalid relative path")
	}

	var bodyBytes []byte
	var bodyReader io.Reader
	if bodyJSON != "" {
		bodyBytes = []byte(bodyJSON)
		bodyReader = bytes.NewReader(bodyBytes)
	}

	ctx, cancel := context.WithTimeout(context.Background(), defaultRequestTimeout)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, cleanMethod, baseURL+cleanPath, bodyReader)
	if err != nil {
		return 0, nil, "", nil, err
	}
	if len(bodyBytes) > 0 {
		req.Header.Set("Content-Type", "application/json")
	}
	if token != "" {
		req.Header.Set("Authorization", "Bearer "+token)
	}
	for k, v := range extraHeaders {
		if strings.TrimSpace(k) != "" && v != "" {
			req.Header.Set(k, v)
		}
	}
	if needPoP {
		pop, pErr := SignPoP(signer, cleanMethod, cleanPath, connID, bodyBytes, time.Now())
		if pErr != nil {
			return 0, nil, "", nil, pErr
		}
		req.Header.Set("X-Tone-PoP", pop)
	}

	isDiagReportPath := parsedPath.Path == diagReportPath
	resp, err := client.Do(req)
	if err != nil {
		if !isDiagReportPath {
			b.recordAndReportDiag("api", "api_transport_error", "critical",
				fmt.Sprintf("%s %s transport error", cleanMethod, parsedPath.Path), err.Error())
		}
		return 0, nil, "", nil, err
	}
	defer resp.Body.Close()
	respBytes, err := io.ReadAll(io.LimitReader(resp.Body, maxRespBytes))
	if err != nil {
		if !isDiagReportPath {
			b.recordAndReportDiag("api", "api_read_error", "warn",
				fmt.Sprintf("%s %s read error", cleanMethod, parsedPath.Path), err.Error())
		}
		return 0, nil, "", nil, err
	}
	if resp.StatusCode >= 500 && !isDiagReportPath {
		b.recordAndReportDiag("api", fmt.Sprintf("http_%d", resp.StatusCode), "critical",
			fmt.Sprintf("%s %s HTTP %d", cleanMethod, parsedPath.Path, resp.StatusCode), string(respBytes))
	}
	headers := make(map[string]string, len(resp.Header))
	for k, vals := range resp.Header {
		if len(vals) > 0 {
			headers[k] = vals[0]
		}
	}
	return resp.StatusCode, respBytes, resp.Header.Get("Content-Type"), headers, nil
}

// SetStreamKey registers a 32-byte AES-256-GCM key for a call's encrypted audio chunks.
func (b *Bridge) SetStreamKey(callID string, key []byte) error {
	if callID == "" || len(key) != 32 {
		return errors.New("callID and 32-byte AES key required")
	}
	cp := make([]byte, 32)
	copy(cp, key)
	b.mu.Lock()
	if old, ok := b.streamKeys[callID]; ok {
		clear(old)
	}
	b.streamKeys[callID] = cp
	b.mu.Unlock()
	return nil
}

func decodeB64Flexible(s string) ([]byte, error) {
	trimmed := strings.TrimSpace(s)
	if trimmed == "" {
		return nil, errors.New("empty base64 value")
	}
	if b, err := base64.StdEncoding.DecodeString(trimmed); err == nil {
		return b, nil
	}
	if b, err := base64.RawStdEncoding.DecodeString(trimmed); err == nil {
		return b, nil
	}
	return base64.RawURLEncoding.DecodeString(trimmed)
}

func zeroizeBytes(b []byte) {
	if len(b) == 0 {
		return
	}
	clear(b)
	runtime.KeepAlive(b)
}

// FetchAudioChunk pulls an AES-256-GCM encrypted JSON chunk and decrypts PCM strictly in Go memory.
func (b *Bridge) FetchAudioChunk(callID string, chunkIdx int) ([]byte, error) {
	if strings.TrimSpace(callID) == "" || chunkIdx < 0 {
		return nil, errors.New("invalid callID or chunkIdx")
	}
	b.mu.RLock()
	baseURL := b.baseURL
	client := b.httpClient
	token := b.accessToken
	connID := b.activeConnID
	signer := b.signer
	focused := b.windowFocused
	var streamKey []byte
	if k, ok := b.streamKeys[callID]; ok {
		streamKey = append([]byte(nil), k...)
	}
	b.mu.RUnlock()
	defer func() {
		zeroizeBytes(streamKey)
	}()

	if baseURL == "" {
		return nil, errors.New("endpoint not discovered")
	}
	pathWithQuery := fmt.Sprintf("/api/v1/calls/%s/stream?chunk=%d", url.PathEscape(callID), chunkIdx)
	pop, err := SignPoP(signer, http.MethodGet, pathWithQuery, connID, nil, time.Now())
	if err != nil {
		return nil, err
	}

	ctx, cancel := context.WithTimeout(context.Background(), defaultRequestTimeout)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, baseURL+pathWithQuery, nil)
	if err != nil {
		return nil, err
	}
	if token != "" {
		req.Header.Set("Authorization", "Bearer "+token)
	}
	req.Header.Set("X-Tone-PoP", pop)
	if focused {
		req.Header.Set("X-Tone-Focused", "1")
	} else {
		req.Header.Set("X-Tone-Focused", "0")
	}

	resp, err := client.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()

	respBuf, err := io.ReadAll(io.LimitReader(resp.Body, maxAudioCipherBytes))
	defer zeroizeBytes(respBuf)
	if err != nil {
		return nil, err
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return nil, fmt.Errorf("stream HTTP %d", resp.StatusCode)
	}

	var chunkEnv struct {
		CallID        string `json:"call_id"`
		ChunkIdx      int    `json:"chunk_idx"`
		NonceB64      string `json:"nonce_b64"`
		CiphertextB64 string `json:"ciphertext_b64"`
		StreamKeyB64  string `json:"stream_key_b64"`
	}
	if err := json.Unmarshal(respBuf, &chunkEnv); err != nil {
		return nil, fmt.Errorf("decode audio chunk json: %w", err)
	}
	if chunkEnv.StreamKeyB64 != "" {
		decodedKey, decErr := decodeB64Flexible(chunkEnv.StreamKeyB64)
		if decErr != nil || len(decodedKey) != 32 {
			zeroizeBytes(decodedKey)
			return nil, errors.New("invalid stream_key_b64")
		}
		zeroizeBytes(streamKey)
		streamKey = decodedKey
	} else if hdrKey := strings.TrimSpace(resp.Header.Get("X-Tone-Stream-Key")); hdrKey != "" {
		decodedKey, decErr := decodeB64Flexible(hdrKey)
		if decErr != nil || len(decodedKey) != 32 {
			zeroizeBytes(decodedKey)
			return nil, errors.New("invalid stream key header")
		}
		zeroizeBytes(streamKey)
		streamKey = decodedKey
	}
	if len(streamKey) != 32 {
		return nil, errors.New("missing 32-byte AES-256-GCM stream key")
	}

	ctBuf, err := decodeB64Flexible(chunkEnv.CiphertextB64)
	defer zeroizeBytes(ctBuf)
	if err != nil {
		return nil, fmt.Errorf("decode ciphertext_b64: %w", err)
	}

	var nonce []byte
	var ct []byte
	if strings.TrimSpace(chunkEnv.NonceB64) != "" {
		nDec, nErr := decodeB64Flexible(chunkEnv.NonceB64)
		defer zeroizeBytes(nDec)
		if nErr != nil || len(nDec) != 12 {
			return nil, errors.New("invalid nonce_b64")
		}
		nonce = nDec
		ct = ctBuf
	} else {
		if len(ctBuf) < 12+16 {
			return nil, errors.New("encrypted chunk too short")
		}
		nonce = ctBuf[:12]
		ct = ctBuf[12:]
	}

	blk, err := aes.NewCipher(streamKey)
	if err != nil {
		return nil, err
	}
	gcm, err := cipher.NewGCM(blk)
	if err != nil {
		return nil, err
	}
	plain, err := gcm.Open(nil, nonce, ct, nil)
	if err != nil {
		return nil, fmt.Errorf("decrypt audio chunk: %w", err)
	}
	return plain, nil
}

func deriveLockDraftKey(signer KeySigner) ([]byte, error) {
	saltRand := make([]byte, 32)
	if _, err := rand.Read(saltRand); err != nil {
		return nil, err
	}
	defer clear(saltRand)

	machineID, err := ReadStableMachineID()
	if err != nil {
		machineID = "local-host"
	}
	var fp string
	if signer != nil {
		if f, fErr := signer.FingerprintSHA256(); fErr == nil {
			fp = f
		}
	}
	ikm := make([]byte, 0, len(machineID)+len(fp)+len(saltRand)+2)
	ikm = append(ikm, []byte(machineID)...)
	ikm = append(ikm, '|')
	ikm = append(ikm, []byte(fp)...)
	ikm = append(ikm, '|')
	ikm = append(ikm, saltRand...)
	defer clear(ikm)

	// RFC 5869 HKDF-SHA256 Extract + single-block Expand (32 bytes).
	extract := hmac.New(sha256.New, []byte("tone-lock-draft-salt-v1"))
	extract.Write(ikm)
	prk := extract.Sum(nil)
	defer clear(prk)

	expand := hmac.New(sha256.New, prk)
	expand.Write([]byte("tone:desktop:draft:aes256gcm:v1"))
	expand.Write([]byte{0x01})
	return expand.Sum(nil), nil
}

// StashLockDraft seals <2KB unsaved follow-up text into Go process memory with AES-256-GCM.
func (b *Bridge) StashLockDraft(briefID, text string) error {
	if strings.TrimSpace(briefID) == "" {
		return errors.New("briefID required")
	}
	if len(text) > maxLockDraftBytes {
		return fmt.Errorf("draft exceeds %d bytes", maxLockDraftBytes)
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	if len(b.draftKey) != 32 {
		return errors.New("draft encryption key unavailable")
	}
	uid := b.sessionUser.ID
	if uid == "" {
		return errors.New("no active user session")
	}
	tid := b.sessionUser.TenantID
	if tid == "" {
		tid = "local"
	}
	blk, err := aes.NewCipher(b.draftKey)
	if err != nil {
		return err
	}
	gcm, err := cipher.NewGCM(blk)
	if err != nil {
		return err
	}
	nonce := make([]byte, gcm.NonceSize())
	if _, err := rand.Read(nonce); err != nil {
		return err
	}
	aad := []byte(tid + "|" + uid + "|" + briefID)
	ct := gcm.Seal(nil, nonce, []byte(text), aad)
	if old, ok := b.drafts[briefID]; ok {
		clear(old.cipherBuf)
		clear(old.nonce)
	}
	b.drafts[briefID] = &sealedDraft{
		tenantID:  tid,
		userID:    uid,
		nonce:     nonce,
		cipherBuf: ct,
	}
	return nil
}

// PopLockDraft decrypts and returns a stashed draft only for the matching tenant_id and user_id, then erases it.
func (b *Bridge) PopLockDraft(briefID string) (string, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	d, ok := b.drafts[briefID]
	if !ok {
		return "", nil
	}
	delete(b.drafts, briefID)
	defer func() {
		clear(d.cipherBuf)
		clear(d.nonce)
	}()

	tid := b.sessionUser.TenantID
	if tid == "" {
		tid = "local"
	}
	if b.sessionUser.ID == "" || d.userID != b.sessionUser.ID || d.tenantID != tid || len(b.draftKey) != 32 {
		return "", nil
	}
	blk, err := aes.NewCipher(b.draftKey)
	if err != nil {
		return "", err
	}
	gcm, err := cipher.NewGCM(blk)
	if err != nil {
		return "", err
	}
	aad := []byte(tid + "|" + b.sessionUser.ID + "|" + briefID)
	plain, err := gcm.Open(nil, d.nonce, d.cipherBuf, aad)
	if err != nil {
		return "", err
	}
	out := string(plain)
	clear(plain)
	return out, nil
}

func (b *Bridge) zeroizeDraftsLocked() {
	for id, d := range b.drafts {
		clear(d.cipherBuf)
		clear(d.nonce)
		delete(b.drafts, id)
	}
	for id, k := range b.streamKeys {
		clear(k)
		delete(b.streamKeys, id)
	}
}

// ZeroizeDrafts physically overwrites all sealed drafts and stream keys in Go memory.
func (b *Bridge) ZeroizeDrafts() {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.zeroizeDraftsLocked()
}

// ClearSession wipes tokens, conn_id, voice ticket, drafts, and stream keys from Go memory.
func (b *Bridge) ClearSession() {
	b.stopWSLoop()
	b.mu.Lock()
	defer b.mu.Unlock()
	b.clearVoiceTicketLocked()
	b.zeroizeDraftsLocked()
	b.accessToken = ""
	b.refreshToken = ""
	b.activeConnID = ""
	b.wsFailStreak = 0
	b.wsReadyCh = make(chan struct{})
	b.sessionUser = SessionUser{}
	b.deviceID = ""
	b.unlockFailures = 0
}

// SwitchAccount clears all drafts and tokens for shift handoff.
func (b *Bridge) SwitchAccount() error {
	b.mu.RLock()
	hasToken := b.accessToken != ""
	b.mu.RUnlock()
	if hasToken {
		_, err := b.CallAPI(http.MethodPost, "/api/v1/auth/logout", "{}", true)
		if err != nil {
			b.win.EmitEvent("auth.logout_warn", err.Error())
		}
	}
	b.ClearSession()
	b.idle.ResetUnlocked()
	return nil
}

// UnlockSession verifies lock-screen credentials and wipes drafts after 3 consecutive failures.
func (b *Bridge) UnlockSession(req UnlockInput) (UnlockView, error) {
	rawBody, err := json.Marshal(req)
	if err != nil {
		return UnlockView{}, err
	}
	resp, err := b.CallAPI(http.MethodPost, "/api/v1/auth/unlock", string(rawBody), true)
	if err != nil {
		return UnlockView{}, err
	}
	var parsed struct {
		Unlocked  bool   `json:"unlocked"`
		SeatState string `json:"seat_state"`
	}
	if resp.Status >= 200 && resp.Status < 300 {
		if jErr := json.Unmarshal([]byte(resp.Body), &parsed); jErr == nil && parsed.Unlocked {
			b.mu.Lock()
			b.unlockFailures = 0
			b.mu.Unlock()
			b.idle.ResetUnlocked()
			return UnlockView{Unlocked: true, SeatState: parsed.SeatState}, nil
		}
	}

	b.mu.Lock()
	b.unlockFailures++
	failures := b.unlockFailures
	b.mu.Unlock()
	if failures >= maxUnlockFailures {
		b.ClearSession()
		b.win.EmitEvent("auth.lock_reset", "max_unlock_failures")
		return UnlockView{Unlocked: false, Wiped: true}, fmt.Errorf("unlock failed %d times: session wiped", failures)
	}
	return UnlockView{Unlocked: false}, fmt.Errorf("unlock rejected (attempt %d/%d)", failures, maxUnlockFailures)
}

// SetUrgentTop raises and pins the desktop window above fullscreen external software in <35ms.
func (b *Bridge) SetUrgentTop(enable bool) error {
	b.mu.RLock()
	win := b.win
	b.mu.RUnlock()
	if win == nil {
		return errors.New("window controller unavailable")
	}
	if enable {
		win.Unminimise()
		win.Show()
	}
	win.SetAlwaysOnTop(enable)
	return nil
}

// SetCallState updates the active call state ("IDLE", "RINGING", "IN_CALL") on the idle monitor.
// Returning to IDLE (call hangup) immediately zeroizes any ephemeral voice ticket in Go memory.
func (b *Bridge) SetCallState(state string) {
	b.idle.SetCallState(state)
	if strings.EqualFold(strings.TrimSpace(state), CallStateIdle) {
		b.ClearVoiceTicket()
	}
}

// IsInCall reports whether a call is actively ringing or connected.
func (b *Bridge) IsInCall() bool {
	if b.idle == nil {
		return false
	}
	st := b.idle.CallState()
	return st == CallStateInCall || st == CallStateRing
}

// HandleCloseRequest hides the window to system tray while keeping WSS and softphone alive.
func (b *Bridge) HandleCloseRequest() bool {
	b.mu.RLock()
	win := b.win
	b.mu.RUnlock()
	reason := "background"
	if b.IsInCall() {
		reason = "in_call"
	}
	if win != nil {
		win.Hide()
		win.EmitEvent("window.hidden_to_tray", reason)
	}
	return true
}

// RequestQuit guards against terminating the desktop app during an active call.
func (b *Bridge) RequestQuit() bool {
	b.mu.RLock()
	win := b.win
	b.mu.RUnlock()
	if b.IsInCall() {
		if win != nil {
			win.Unminimise()
			win.Show()
			win.EmitEvent("call.quit_blocked", "active_call")
		}
		return false
	}
	b.ClearSession()
	if win != nil {
		win.Quit()
	}
	return true
}

func (b *Bridge) emitEvent(name string, data ...any) {
	b.mu.RLock()
	win := b.win
	b.mu.RUnlock()
	if win != nil {
		win.EmitEvent(name, data...)
	}
}

// SetConnID stores the live WSS conn_id received from ws.ready.
func (b *Bridge) SetConnID(connID string) {
	cid := strings.TrimSpace(connID)
	b.mu.Lock()
	b.activeConnID = cid
	if cid != "" {
		b.wsFailStreak = 0
		if b.wsReadyCh != nil {
			select {
			case <-b.wsReadyCh:
			default:
				close(b.wsReadyCh)
			}
		}
	}
	b.mu.Unlock()
}

// HandleWSEvent processes authoritative WebSocket control frames from /api/v1/ws.
func (b *Bridge) HandleWSEvent(frameJSON string) error {
	var frame struct {
		Type   string `json:"type"`
		ConnID string `json:"conn_id"`
	}
	if err := json.Unmarshal([]byte(frameJSON), &frame); err != nil {
		return err
	}
	switch frame.Type {
	case "ws.ready":
		b.SetConnID(frame.ConnID)
		b.emitEvent("ws.ready", frameJSON)
	case "guard.alert":
		if err := b.SetUrgentTop(true); err != nil {
			return err
		}
		b.emitEvent("guard.alert", frameJSON)
	case "session.superseded":
		b.ClearSession()
		b.emitEvent("session.superseded", frameJSON)
	default:
		if strings.TrimSpace(frame.Type) != "" {
			b.emitEvent(frame.Type, frameJSON)
		}
	}
	return nil
}

var (
	reDiagBearer            = regexp.MustCompile(`(?i)\bBearer\s+[A-Za-z0-9\-._~+/]+=*`)
	reDiagPrefixToken       = regexp.MustCompile(`\b(?:dsb_live_[A-Za-z0-9._~+/=-]+|sk-[A-Za-z0-9._-]{3,}|(?:vst|vct|vrt)_[A-Za-z0-9._~+/=-]+)`)
	reDiagEscapedJSONSecret = regexp.MustCompile(`(?i)\\"([a-z0-9_.-]*(?:key|token|secret|password|pwd|authorization)[a-z0-9_.-]*)\\"\s*:\s*\\"(?:\\\\\\"|\\\\|\\[^"]|[^"\\])*\\"`)
	reDiagJSONSecret        = regexp.MustCompile(`(?i)"([a-z0-9_.-]*(?:key|token|secret|password|pwd|authorization)[a-z0-9_.-]*)"\s*:\s*"(?:\\.|[^"\\])*"`)
	reDiagInlineSecret      = regexp.MustCompile(`(?i)\b([a-z0-9_.-]*(?:key|token|secret|password|pwd|authorization)[a-z0-9_.-]*)\s*([=:])\s*(?:"([^"]*)"|'([^']*)'|([^\s,;}"'&]+))`)
	reDiagIntlPhone         = regexp.MustCompile(`\+[1-9]\d{0,2}(?:[- ]?\(?\d\)?){6,14}`)
	reDiagCNMobile          = regexp.MustCompile(`1[3-9]\d[- ]?\d{4}[- ]?\d{4}`)
)

func isASCIIDigit(b byte) bool {
	return b >= '0' && b <= '9'
}

func maskPhoneMatches(s string, re *regexp.Regexp, maskFn func(match string) string) string {
	locs := re.FindAllStringIndex(s, -1)
	if len(locs) == 0 {
		return s
	}
	var out strings.Builder
	out.Grow(len(s))
	last := 0
	for _, loc := range locs {
		start, end := loc[0], loc[1]
		if start > 0 && isASCIIDigit(s[start-1]) {
			continue
		}
		if end < len(s) && isASCIIDigit(s[end]) {
			continue
		}
		out.WriteString(s[last:start])
		out.WriteString(maskFn(s[start:end]))
		last = end
	}
	out.WriteString(s[last:])
	return out.String()
}

func isAlreadyRedactedDiagVal(val string) bool {
	if val == "[REDACTED]" || strings.EqualFold(val, "Bearer [REDACTED]") {
		return true
	}
	for _, p := range []string{"dsb_live_", "sk-", "vst_", "vct_", "vrt_"} {
		if val == p+"[REDACTED]" {
			return true
		}
	}
	return false
}

func redactDiagText(input string) string {
	if input == "" {
		return ""
	}
	out := reDiagBearer.ReplaceAllString(input, "Bearer [REDACTED]")
	out = reDiagPrefixToken.ReplaceAllStringFunc(out, func(m string) string {
		switch {
		case strings.HasPrefix(m, "dsb_live_"):
			return "dsb_live_[REDACTED]"
		case strings.HasPrefix(m, "sk-"):
			return "sk-[REDACTED]"
		case strings.HasPrefix(m, "vst_"):
			return "vst_[REDACTED]"
		case strings.HasPrefix(m, "vct_"):
			return "vct_[REDACTED]"
		case strings.HasPrefix(m, "vrt_"):
			return "vrt_[REDACTED]"
		default:
			return "[REDACTED]"
		}
	})
	out = reDiagEscapedJSONSecret.ReplaceAllString(out, `\"$1\":\"[REDACTED]\"`)
	out = reDiagJSONSecret.ReplaceAllString(out, `"$1":"[REDACTED]"`)
	out = reDiagInlineSecret.ReplaceAllStringFunc(out, func(m string) string {
		parts := reDiagInlineSecret.FindStringSubmatch(m)
		if len(parts) != 6 {
			return m
		}
		if parts[5] != "" {
			val := parts[5]
			if strings.EqualFold(val, "Bearer") || isAlreadyRedactedDiagVal(val) {
				return m
			}
			return parts[1] + parts[2] + "[REDACTED]"
		}
		if m[len(m)-1] == '"' {
			val := parts[3]
			if val == "" || isAlreadyRedactedDiagVal(val) {
				return m
			}
			return parts[1] + parts[2] + `"[REDACTED]"`
		}
		if m[len(m)-1] == '\'' {
			val := parts[4]
			if val == "" || isAlreadyRedactedDiagVal(val) {
				return m
			}
			return parts[1] + parts[2] + `'[REDACTED]'`
		}
		return m
	})
	out = maskPhoneMatches(out, reDiagIntlPhone, func(m string) string {
		var digits strings.Builder
		for i := 0; i < len(m); i++ {
			if isASCIIDigit(m[i]) {
				digits.WriteByte(m[i])
			}
		}
		d := digits.String()
		if len(d) < 7 {
			return m
		}
		prefixLen := 2
		if len(d) >= 10 {
			prefixLen = 3
		}
		return "+" + d[:prefixLen] + "****" + d[len(d)-4:]
	})
	out = maskPhoneMatches(out, reDiagCNMobile, func(m string) string {
		var digits strings.Builder
		for i := 0; i < len(m); i++ {
			if isASCIIDigit(m[i]) {
				digits.WriteByte(m[i])
			}
		}
		d := digits.String()
		if len(d) != 11 {
			return m
		}
		return d[:3] + "****" + d[7:]
	})
	return out
}

func truncateDiagUTF8(s string, maxBytes int) string {
	if len(s) <= maxBytes {
		return s
	}
	for maxBytes > 0 && !utf8.RuneStart(s[maxBytes]) {
		maxBytes--
	}
	return s[:maxBytes]
}

func normalizeDiagSeverity(severity string) string {
	switch strings.ToLower(strings.TrimSpace(severity)) {
	case "info":
		return "info"
	case "critical", "error", "fatal":
		return "critical"
	default:
		return "warn"
	}
}

func isDiagLoopTarget(fields ...string) bool {
	for _, f := range fields {
		if strings.Contains(strings.ToLower(f), diagReportPath) {
			return true
		}
	}
	return false
}

func (b *Bridge) pushDiagLog(level, source, message string) {
	cleanMsg := truncateDiagUTF8(redactDiagText(strings.TrimSpace(message)), diagMaxMsgBytes)
	cleanSrc := truncateDiagUTF8(strings.TrimSpace(source), 64)
	if cleanSrc == "" {
		cleanSrc = "desktop"
	}
	entry := diagLogEntry{
		TimeUTC: b.nowUTC().Format(time.RFC3339Nano),
		Level:   normalizeDiagSeverity(level),
		Source:  cleanSrc,
		Message: cleanMsg,
	}
	b.diagMu.Lock()
	if len(b.diagRing) >= diagRingCap {
		copy(b.diagRing, b.diagRing[1:])
		b.diagRing[len(b.diagRing)-1] = entry
	} else {
		b.diagRing = append(b.diagRing, entry)
	}
	b.diagMu.Unlock()
}

func (b *Bridge) snapshotDiagLogs() []diagLogEntry {
	b.diagMu.Lock()
	defer b.diagMu.Unlock()
	if len(b.diagRing) == 0 {
		return nil
	}
	out := make([]diagLogEntry, len(b.diagRing))
	copy(out, b.diagRing)
	return out
}

func (b *Bridge) nowUTC() time.Time {
	if b.nowFn != nil {
		return b.nowFn().UTC()
	}
	return time.Now().UTC()
}

func (b *Bridge) allowDiagSend(key string, now time.Time) bool {
	b.diagMu.Lock()
	defer b.diagMu.Unlock()
	if b.diagLastSent == nil {
		b.diagLastSent = make(map[string]time.Time)
	}
	if last, ok := b.diagLastSent[key]; ok && now.Sub(last) < diagThrottleWindow {
		return false
	}
	if len(b.diagLastSent) >= diagMaxThrottleKeys {
		for k, ts := range b.diagLastSent {
			if now.Sub(ts) >= diagThrottleWindow {
				delete(b.diagLastSent, k)
			}
		}
		if len(b.diagLastSent) >= diagMaxThrottleKeys {
			clear(b.diagLastSent)
		}
	}
	b.diagLastSent[key] = now
	return true
}

// ReportDiag records a scrubbed diagnostic log entry and asynchronously reports incidents to the server.
func (b *Bridge) ReportDiag(component, errorCode, severity, summary, detail string) error {
	b.recordAndReportDiag(component, errorCode, severity, summary, detail)
	return nil
}

func (b *Bridge) recordAndReportDiag(component, errorCode, severity, summary, detail string) {
	if isDiagLoopTarget(component, errorCode, summary, detail) {
		return
	}
	comp := truncateDiagUTF8(strings.TrimSpace(component), 64)
	if comp == "" {
		comp = "client"
	}
	code := truncateDiagUTF8(strings.TrimSpace(errorCode), 64)
	if code == "" {
		code = "client_error"
	}
	sev := normalizeDiagSeverity(severity)
	cleanSummary := truncateDiagUTF8(redactDiagText(strings.TrimSpace(summary)), diagMaxMsgBytes)
	cleanDetail := truncateDiagUTF8(redactDiagText(strings.TrimSpace(detail)), diagMaxDetailBytes)
	if cleanSummary == "" {
		cleanSummary = code
	}

	ringMsg := cleanSummary
	if cleanDetail != "" && cleanDetail != cleanSummary {
		ringMsg = cleanSummary + ": " + cleanDetail
	}
	b.pushDiagLog(sev, comp, ringMsg)

	now := b.nowUTC()
	fpKey := comp + "|" + code
	if !b.allowDiagSend(fpKey, now) {
		return
	}

	b.mu.RLock()
	baseURL := b.baseURL
	client := b.httpClient
	token := b.accessToken
	connID := b.activeConnID
	deviceID := b.deviceID
	signer := b.signer
	b.mu.RUnlock()

	if baseURL == "" || client == nil || b.diagCtx == nil || b.diagCtx.Err() != nil {
		return
	}

	var fpPrefix string
	if signer != nil {
		if fpHex, fpErr := signer.FingerprintSHA256(); fpErr == nil {
			if len(fpHex) > 12 {
				fpPrefix = fpHex[:12]
			} else {
				fpPrefix = fpHex
			}
		}
	}

	payload := diagReportPayload{
		Component:  comp,
		ErrorCode:  code,
		Severity:   sev,
		Summary:    cleanSummary,
		Detail:     cleanDetail,
		DeviceID:   deviceID,
		DeviceKind: "desktop",
		FPPrefix:   fpPrefix,
		Preauth:    token == "",
		Logs:       b.snapshotDiagLogs(),
	}
	rawBody, err := json.Marshal(payload)
	if err != nil {
		return
	}

	select {
	case b.diagSem <- struct{}{}:
	default:
		return
	}

	b.diagWG.Add(1)
	go func() {
		defer func() {
			<-b.diagSem
			b.diagWG.Done()
		}()
		reqCtx, cancel := context.WithTimeout(b.diagCtx, 5*time.Second)
		defer cancel()

		req, reqErr := http.NewRequestWithContext(reqCtx, http.MethodPost, baseURL+diagReportPath, bytes.NewReader(rawBody))
		if reqErr != nil {
			return
		}
		req.Header.Set("Content-Type", "application/json")
		if token != "" {
			req.Header.Set("Authorization", "Bearer "+token)
			if signer != nil {
				if pop, pErr := SignPoP(signer, http.MethodPost, diagReportPath, connID, rawBody, time.Now()); pErr == nil {
					req.Header.Set("X-Tone-PoP", pop)
				}
			}
		}
		resp, doErr := client.Do(req)
		if doErr != nil {
			return
		}
		if _, copyErr := io.Copy(io.Discard, io.LimitReader(resp.Body, 4096)); copyErr != nil {
			if closeErr := resp.Body.Close(); closeErr != nil {
				return
			}
			return
		}
		if closeErr := resp.Body.Close(); closeErr != nil {
			return
		}
	}()
}
