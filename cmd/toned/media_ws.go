package main

import (
	"bufio"
	"context"
	"crypto/sha1"
	"crypto/subtle"
	"encoding/base64"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"math"
	"net"
	"net/http"
	"os"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"tone/internal/api"
	"tone/internal/audio"
	"tone/internal/kb"
	"tone/internal/llm"
	"tone/internal/mcp"
	"tone/internal/outbox"
	"tone/internal/seal"
	"tone/internal/speech"
	"tone/internal/store"
	"tone/internal/tenant"
	"tone/internal/trunk"
)

const (
	mediaWSGUID            = "258EAFA5-E914-47DA-95CA-C5AB0DC85B11"
	defaultHandoffInterval = 55 * time.Minute
	defaultHandoffGrace    = 3 * time.Minute
)

// mediaWSConfig configures the full-duplex FreeSWITCH /internal/media/ws endpoint.
type mediaWSConfig struct {
	Edition          string
	Bridge           *toneMediaBridge
	InferPool        *seal.InferencePool
	Guard            *speech.GuardEngine
	LiveRouter       *speech.LiveRouter
	SpeechRouter     *speech.TenantSpeechRouter
	VoiceResolver    *speech.VoiceResolver
	LLMRouter        *llm.TenantRouter
	Vault            *seal.Vault
	VoicePool        *api.VoicePool
	VoiceDispatch    *api.VoiceDispatchClient
	DispatchToken    string
	MediaToken       string
	MCPGateway       *mcp.Gateway
	Store            mcp.Backend
	PGStore          *store.Store
	KBClient         *kb.Client
	LLM              llm.Source
	BotClient        *outbox.DSBotClient
	DefaultGroupID   string
	AudioDir         string
	SealSecret       []byte
	QIMKey           []byte
	TenantTag16      uint16
	RequireTicket    bool
	StrictCascade    bool
	HandoffInterval  time.Duration
	HandoffGrace     time.Duration
	CascadeResponder func(ctx context.Context, transcript string) (string, error)
	Metrics          *toneMetrics
	TrunkGate        *trunk.RedisGate
	Logger           *slog.Logger
}

type liveCallHandle struct {
	mu             sync.Mutex
	once           sync.Once
	tenantID       string
	callID         string
	dbCallID       string
	direction      string
	deptID         string
	deptName       string
	seatName       string
	customerName   string
	phone          string
	purpose        string
	startedAt      time.Time
	lastUtterances []api.LiveUtterance
	guardHits      int
	needsAttention bool
	pacer          *audio.Pacer
	lastNearAt     *atomic.Int64
	appendMem      func(role, text string)
	sess           speech.LiveSession
	tasks          *speech.TaskRelay
	voicePool      *api.VoicePool
	lease          api.SlotLease
	profile        *api.LiveProfile
	liveCfg        *speech.LiveConfig
	engineMode     string
	disconnected   bool
}

// ForceDisconnect cuts the cloud/local voice session immediately (<10ms local + <25ms ESL),
// cancels background tasks, releases the Redis concurrency slot, and zeroes ephemeral secrets.
func (h *liveCallHandle) ForceDisconnect() audio.PlaybackReceipt {
	var rec audio.PlaybackReceipt
	if h == nil {
		return rec
	}
	h.once.Do(func() {
		h.mu.Lock()
		h.disconnected = true
		p := h.pacer
		s := h.sess
		t := h.tasks
		vp := h.voicePool
		lease := h.lease
		prof := h.profile
		cfg := h.liveCfg
		h.sess = nil
		h.mu.Unlock()

		if p != nil {
			rec = p.ResetHardReceipt()
		}
		if s != nil {
			_ = s.CancelResponse(rec.RunID, rec.TurnID, rec.PlayedAudioMS)
			_ = s.Close()
		}
		if t != nil {
			t.CancelAll()
		}
		if vp != nil && lease.Provider != "" {
			rCtx, cancel := context.WithTimeout(context.Background(), 500*time.Millisecond)
			_ = vp.ReleaseSlot(rCtx, lease)
			cancel()
		}
		if prof != nil {
			prof.Clear()
		}
		if cfg != nil {
			cfg.Clear()
		}
	})
	return rec
}

func (h *liveCallHandle) isDisconnected() bool {
	h.mu.Lock()
	d := h.disconnected
	h.mu.Unlock()
	return d
}

func (h *liveCallHandle) swapSession(next speech.LiveSession, nextLease api.SlotLease, nextProf *api.LiveProfile, nextCfg *speech.LiveConfig) (old speech.LiveSession, oldLease api.SlotLease, oldProf *api.LiveProfile, oldCfg *speech.LiveConfig) {
	h.mu.Lock()
	old, oldLease, oldProf, oldCfg = h.sess, h.lease, h.profile, h.liveCfg
	h.sess = next
	h.lease = nextLease
	h.profile = nextProf
	h.liveCfg = nextCfg
	h.mu.Unlock()
	return old, oldLease, oldProf, oldCfg
}

func (h *liveCallHandle) getSession() speech.LiveSession {
	h.mu.Lock()
	s := h.sess
	h.mu.Unlock()
	return s
}

func (h *liveCallHandle) recordUtterance(seq int, ch int16, text string) {
	trimmed := strings.TrimSpace(text)
	if h == nil || trimmed == "" {
		return
	}
	item := api.LiveUtterance{
		CallID:  h.callID,
		Seq:     seq,
		Channel: ch,
		Text:    trimQuoteRunes(trimmed, 120),
	}
	h.mu.Lock()
	h.lastUtterances = append(h.lastUtterances, item)
	if len(h.lastUtterances) > 4 {
		h.lastUtterances = append([]api.LiveUtterance(nil), h.lastUtterances[len(h.lastUtterances)-4:]...)
	}
	h.mu.Unlock()
}

func (h *liveCallHandle) snapshot() api.LiveCallSnapshot {
	if h == nil {
		return api.LiveCallSnapshot{}
	}
	h.mu.Lock()
	utters := make([]api.LiveUtterance, len(h.lastUtterances))
	copy(utters, h.lastUtterances)
	durSec := 0
	if !h.startedAt.IsZero() {
		if d := int(time.Since(h.startedAt).Seconds()); d > 0 {
			durSec = d
		}
	}
	snap := api.LiveCallSnapshot{
		CallID:         h.callID,
		Direction:      h.direction,
		DeptID:         h.deptID,
		DeptName:       h.deptName,
		SeatName:       h.seatName,
		CustomerName:   h.customerName,
		Phone:          h.phone,
		Purpose:        h.purpose,
		StartedAt:      h.startedAt,
		DurationSec:    durSec,
		LastUtterances: utters,
		GuardHits:      h.guardHits,
		NeedsAttention: h.needsAttention,
		EngineMode:     h.engineMode,
	}
	h.mu.Unlock()
	return snap
}

func (h *liveCallHandle) markAttention(isGuardHit bool) {
	if h == nil {
		return
	}
	h.mu.Lock()
	h.needsAttention = true
	if isGuardHit {
		h.guardHits++
	}
	h.mu.Unlock()
}

func (h *liveCallHandle) seatNameCopy() string {
	if h == nil {
		return ""
	}
	h.mu.Lock()
	sn := h.seatName
	h.mu.Unlock()
	return sn
}

func (h *liveCallHandle) setEngineMode(mode string) {
	if h == nil {
		return
	}
	h.mu.Lock()
	h.engineMode = strings.TrimSpace(mode)
	h.mu.Unlock()
}

func (h *liveCallHandle) engineModeCopy() string {
	if h == nil {
		return ""
	}
	h.mu.Lock()
	m := h.engineMode
	h.mu.Unlock()
	return m
}

func resolveEngineMode(drvKind, omniMode string) string {
	switch strings.ToLower(strings.TrimSpace(drvKind)) {
	case speech.DriverLocalOmni:
		if strings.EqualFold(strings.TrimSpace(omniMode), "local_omni_hybrid") {
			return "local_omni_hybrid"
		}
		return "local_omni_native"
	case speech.DriverLocalCascade:
		return "local_cascade"
	case "":
		return ""
	default:
		return "cloud_realtime"
	}
}

type mediaWSServer struct {
	cfg           mediaWSConfig
	voiceResolver *speech.VoiceResolver
	activeLive    sync.Map // callID -> *liveCallHandle
}

func newMediaWSServer(cfg mediaWSConfig) *mediaWSServer {
	if cfg.Logger == nil {
		cfg.Logger = slog.Default()
	}
	if cfg.Guard == nil {
		cfg.Guard = speech.NewGuardEngine(nil)
	}
	if cfg.HandoffInterval <= 0 {
		cfg.HandoffInterval = defaultHandoffInterval
	}
	if cfg.HandoffGrace <= 0 {
		cfg.HandoffGrace = defaultHandoffGrace
	}
	vr := cfg.VoiceResolver
	if vr == nil {
		var lookup speech.VoiceLookup
		if cfg.PGStore != nil {
			lookup = cfg.PGStore
		}
		vr = speech.NewVoiceResolver(lookup, speech.NewVoiceRefCache(128, 32<<20))
	}
	return &mediaWSServer{
		cfg:           cfg,
		voiceResolver: vr,
	}
}

// LoopbackHandler serves in-browser / desktop mic loopback test sessions reusing the main pipeline.
func (s *mediaWSServer) LoopbackHandler() http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		r2 := r.Clone(r.Context())
		r2.Header.Set("X-Call-Direction", "loopback_test")
		s.serve(w, r2, false)
	})
}

type wsSafeConn struct {
	mu   sync.Mutex
	conn net.Conn
}

func newWSSafeConn(conn net.Conn) *wsSafeConn {
	return &wsSafeConn{conn: conn}
}

func (c *wsSafeConn) WriteFrame(op byte, payload []byte) error {
	c.mu.Lock()
	defer c.mu.Unlock()
	return writeServerWSFrame(c.conn, op, payload)
}

func (c *wsSafeConn) WriteJSON(v any) error {
	raw, err := json.Marshal(v)
	if err != nil {
		return err
	}
	return c.WriteFrame(0x1, raw)
}

func normalizePhoneNumber(raw string) string {
	s := strings.TrimSpace(raw)
	if idx := strings.Index(strings.ToLower(s), "sip:"); idx >= 0 {
		s = s[idx+4:]
	}
	if at := strings.IndexByte(s, '@'); at >= 0 {
		s = s[:at]
	}
	var b strings.Builder
	for _, r := range s {
		if r >= '0' && r <= '9' {
			b.WriteRune(r)
		}
	}
	digits := b.String()
	if strings.HasPrefix(digits, "86") && len(digits) > 10 {
		digits = digits[2:]
	}
	return digits
}

// PortalHandler returns an http.Handler enforcing single-use vct_* call tickets for :8080/internal/media/ws.
func (s *mediaWSServer) PortalHandler() http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		s.serve(w, r, true)
	})
}

// InternalHandler returns an http.Handler validating TONE_MEDIA_TOKEN or loopback IP for :8090/internal/media/ws.
func (s *mediaWSServer) InternalHandler() http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if tok := strings.TrimSpace(s.cfg.MediaToken); tok != "" {
			got := strings.TrimSpace(r.Header.Get("X-Tone-Media-Token"))
			if got == "" {
				got = strings.TrimSpace(r.URL.Query().Get("media_token"))
			}
			if subtle.ConstantTimeCompare([]byte(got), []byte(tok)) != 1 {
				http.Error(w, "unauthorized internal media token", http.StatusUnauthorized)
				return
			}
		} else if !isLoopbackRemote(r.RemoteAddr) {
			http.Error(w, "loopback required for internal media ws", http.StatusForbidden)
			return
		}
		s.serve(w, r, s.cfg.RequireTicket)
	})
}

func isLoopbackRemote(remoteAddr string) bool {
	host := strings.TrimSpace(remoteAddr)
	if h, _, err := net.SplitHostPort(host); err == nil {
		host = h
	}
	if strings.EqualFold(host, "localhost") || host == "" {
		return true
	}
	ip := net.ParseIP(host)
	return ip != nil && ip.IsLoopback()
}

func (s *mediaWSServer) findActiveHandle(idOrExt string) (*liveCallHandle, bool) {
	id := strings.TrimSpace(idOrExt)
	if id == "" {
		return nil, false
	}
	if raw, ok := s.activeLive.Load(id); ok {
		if handle, ok := raw.(*liveCallHandle); ok && handle != nil && !handle.isDisconnected() &&
			(handle.callID == id || handle.dbCallID == id) {
			return handle, true
		}
	}
	var matched *liveCallHandle
	s.activeLive.Range(func(_, raw any) bool {
		handle, ok := raw.(*liveCallHandle)
		if !ok || handle == nil || handle.isDisconnected() {
			return true
		}
		if handle.callID == id || handle.dbCallID == id {
			matched = handle
			return false
		}
		return true
	})
	return matched, matched != nil
}

func (s *mediaWSServer) findActiveCall(tenantID, idOrExt string) (*liveCallHandle, bool) {
	tid := strings.TrimSpace(tenantID)
	id := strings.TrimSpace(idOrExt)
	if tid == "" || id == "" {
		return nil, false
	}
	if raw, ok := s.activeLive.Load(id); ok {
		if handle, ok := raw.(*liveCallHandle); ok && handle != nil && !handle.isDisconnected() &&
			handle.tenantID == tid && (handle.callID == id || handle.dbCallID == id) {
			return handle, true
		}
	}
	var matched *liveCallHandle
	s.activeLive.Range(func(_, raw any) bool {
		handle, ok := raw.(*liveCallHandle)
		if !ok || handle == nil || handle.isDisconnected() || handle.tenantID != tid {
			return true
		}
		if handle.callID == id || handle.dbCallID == id {
			matched = handle
			return false
		}
		return true
	})
	return matched, matched != nil
}

// ResolveSwitchUUID resolves either a DB UUIDv7 (dbCallID) or FreeSWITCH channel UUID (callID)
// to the real FreeSWITCH channel UUID for an active call owned by tenantID.
func (s *mediaWSServer) ResolveSwitchUUID(tenantID, idOrExt string) (string, bool) {
	handle, ok := s.findActiveCall(tenantID, idOrExt)
	if !ok {
		return "", false
	}
	if cid := strings.TrimSpace(handle.callID); cid != "" {
		return cid, true
	}
	return "", false
}

// DisconnectAI physically terminates the AI voice session for callID in <35ms.
func (s *mediaWSServer) DisconnectAI(callID string) error {
	cid := strings.TrimSpace(callID)
	if cid == "" {
		return nil
	}
	handle, ok := s.findActiveHandle(cid)
	if !ok {
		if raw, loaded := s.activeLive.LoadAndDelete(cid); loaded {
			if h, hOK := raw.(*liveCallHandle); hOK && h != nil {
				handle = h
				ok = true
			}
		}
	}
	if ok && handle != nil {
		s.activeLive.Delete(cid)
		if handle.callID != "" {
			s.activeLive.Delete(handle.callID)
		}
		if handle.dbCallID != "" {
			s.activeLive.Delete(handle.dbCallID)
		}
		handle.ForceDisconnect()
	}
	return nil
}

// HasActiveCall reports whether callID is currently active and owned by tenantID.
func (s *mediaWSServer) HasActiveCall(tenantID, callID string) bool {
	_, ok := s.findActiveCall(tenantID, callID)
	return ok
}

// ActiveCallsSnapshot returns a tenant-isolated snapshot of all live non-loopback calls.
func (s *mediaWSServer) ActiveCallsSnapshot(tenantID string) []api.LiveCallSnapshot {
	tid := strings.TrimSpace(tenantID)
	if s == nil || tid == "" {
		return []api.LiveCallSnapshot{}
	}
	seen := make(map[*liveCallHandle]struct{}, 8)
	out := make([]api.LiveCallSnapshot, 0, 8)
	s.activeLive.Range(func(_, raw any) bool {
		h, ok := raw.(*liveCallHandle)
		if !ok || h == nil || h.isDisconnected() || h.tenantID != tid {
			return true
		}
		if strings.EqualFold(h.direction, "loopback_test") {
			return true
		}
		if _, dup := seen[h]; dup {
			return true
		}
		seen[h] = struct{}{}
		out = append(out, h.snapshot())
		return true
	})
	return out
}

func (s *mediaWSServer) wsHub() *api.WSHub {
	if s == nil || s.cfg.Bridge == nil {
		return nil
	}
	s.cfg.Bridge.hubMu.RLock()
	h := s.cfg.Bridge.hub
	s.cfg.Bridge.hubMu.RUnlock()
	return h
}

func (s *mediaWSServer) emitCallActiveEvent(tenantID string, h *liveCallHandle) {
	if hub := s.wsHub(); hub != nil && h != nil {
		hub.EmitCallActive(tenantID, h.snapshot())
	}
}

func (s *mediaWSServer) emitCallEndedEvent(tenantID, callID string) {
	if hub := s.wsHub(); hub != nil {
		hub.EmitCallEnded(tenantID, callID)
	}
}

func (s *mediaWSServer) emitCallUtteranceMeta(tenantID, callID string, seq int, channel int16, text string, spec speech.SessionSpec) {
	if hub := s.wsHub(); hub != nil {
		hub.EmitCallUtteranceWithMeta(tenantID, callID, seq, channel, text, api.CallUtteranceMeta{
			DeptID:    spec.DeptID,
			DeptName:  spec.DeptName,
			SeatName:  spec.SeatName,
			Direction: spec.Direction,
		})
	}
}

// SteerCall injects a live steering directive into an active call owned by tenantID.
// When speakNow is false, the directive is injected into session memory for the next turn.
// When speakNow is true, it waits briefly for a silence window and speaks the prompt immediately.
func (s *mediaWSServer) SteerCall(ctx context.Context, tenantID, callID, directive string, speakNow bool) error {
	tid := strings.TrimSpace(tenantID)
	cid := strings.TrimSpace(callID)
	rawDir := strings.TrimSpace(directive)
	if tid == "" || cid == "" || rawDir == "" {
		return errors.New("steer_call: tenant_id, call_id, and directive are required")
	}
	handle, ok := s.findActiveCall(tid, cid)
	if !ok {
		if other, found := s.findActiveHandle(cid); found && other.tenantID != tid {
			return fmt.Errorf("steer_call: call %s does not belong to tenant", cid)
		}
		return fmt.Errorf("steer_call: call %s is not active", cid)
	}
	dir := scrubIdentityText(handle.seatNameCopy(), rawDir)
	if dir == "" {
		return errors.New("steer_call: tenant_id, call_id, and directive are required")
	}
	sess := handle.getSession()
	if sess == nil {
		return fmt.Errorf("steer_call: live session unavailable for call %s", cid)
	}

	memText := "实时话术指引：" + dir
	if !speakNow {
		if err := sess.InjectMemory([]speech.MemoryTurn{{Role: "system", Text: memText, At: time.Now().UTC()}}); err != nil {
			return fmt.Errorf("steer_call: inject memory: %w", err)
		}
		if handle.appendMem != nil {
			handle.appendMem("system", memText)
		}
		return nil
	}

	if err := waitSilenceWindow(ctx, handle, 1500*time.Millisecond); err != nil {
		return fmt.Errorf("steer_call: %w", err)
	}
	if handle.isDisconnected() {
		return fmt.Errorf("steer_call: call %s disconnected", cid)
	}
	if latest := handle.getSession(); latest != nil {
		sess = latest
	}
	if injErr := sess.InjectMemory([]speech.MemoryTurn{{Role: "system", Text: memText, At: time.Now().UTC()}}); injErr != nil {
		s.cfg.Logger.Warn("steer_call inject memory before speak failed", slog.String("call_id", cid), slog.Any("err", injErr))
	}
	if handle.appendMem != nil {
		handle.appendMem("system", memText)
	}
	if err := sess.SpeakSoothing(dir); err != nil {
		return fmt.Errorf("steer_call: speak directive: %w", err)
	}
	return nil
}

func waitSilenceWindow(ctx context.Context, handle *liveCallHandle, maxWait time.Duration) error {
	if handle == nil {
		return nil
	}
	isQuiet := func() bool {
		pacerIdle := handle.pacer == nil || handle.pacer.Queued() == 0
		nearQuiet := handle.lastNearAt == nil || handle.lastNearAt.Load() == 0 ||
			time.Since(time.Unix(0, handle.lastNearAt.Load())) >= 250*time.Millisecond
		return pacerIdle && nearQuiet
	}
	if isQuiet() {
		return nil
	}
	deadline := time.NewTimer(maxWait)
	tick := time.NewTicker(50 * time.Millisecond)
	defer deadline.Stop()
	defer tick.Stop()
	for {
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-deadline.C:
			return nil
		case <-tick.C:
			if handle.isDisconnected() || isQuiet() {
				return nil
			}
		}
	}
}

func (s *mediaWSServer) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	s.serve(w, r, s.cfg.RequireTicket)
}

func (s *mediaWSServer) serve(w http.ResponseWriter, r *http.Request, requireTicket bool) {
	callID := strings.TrimSpace(r.URL.Query().Get("call_id"))
	if callID == "" {
		callID = strings.TrimSpace(r.Header.Get("X-Call-ID"))
	}
	if callID == "" {
		callID = fmt.Sprintf("call-%d", time.Now().UTC().UnixNano())
	}
	tenantID := strings.TrimSpace(r.URL.Query().Get("tenant_id"))
	if tenantID == "" {
		tenantID = strings.TrimSpace(r.Header.Get("X-Tenant-ID"))
	}
	if tenantID == "" {
		tenantID = tenant.LocalID
	}

	ticket := strings.TrimSpace(r.URL.Query().Get("ticket"))
	if ticket == "" {
		ticket = strings.TrimSpace(r.Header.Get("X-Voice-Ticket"))
	}
	if s.cfg.VoicePool != nil && (requireTicket || ticket != "") {
		if _, err := s.cfg.VoicePool.ConsumeCallTicket(r.Context(), tenantID, callID, ticket); err != nil {
			http.Error(w, "unauthorized voice ticket", http.StatusUnauthorized)
			return
		}
	}

	if !strings.EqualFold(strings.TrimSpace(r.Header.Get("Upgrade")), "websocket") {
		http.Error(w, "websocket upgrade required", http.StatusUpgradeRequired)
		return
	}
	secKey := strings.TrimSpace(r.Header.Get("Sec-WebSocket-Key"))
	if secKey == "" {
		http.Error(w, "missing Sec-WebSocket-Key", http.StatusBadRequest)
		return
	}
	hj, ok := w.(http.Hijacker)
	if !ok {
		http.Error(w, "hijack unsupported", http.StatusInternalServerError)
		return
	}

	wmTag32 := store.ComputeWMTag32(tenantID, callID)
	if rawWM := strings.TrimSpace(r.URL.Query().Get("wm_tag32")); rawWM != "" {
		if parsed, pErr := strconv.ParseInt(rawWM, 10, 32); pErr == nil {
			wmTag32 = int32(parsed)
		}
	}
	reqID := strings.TrimSpace(r.Header.Get("X-Request-ID"))
	sampleRate := 8000
	if rawSR := firstNonEmpty(r.URL.Query().Get("sample_rate"), r.Header.Get("X-Sample-Rate")); rawSR != "" {
		if parsedSR, srErr := strconv.Atoi(rawSR); srErr == nil && (parsedSR == 8000 || parsedSR == 16000) {
			sampleRate = parsedSR
		}
	}
	meta := mediaSessionMeta{
		Direction:  firstNonEmpty(r.URL.Query().Get("direction"), r.Header.Get("X-Call-Direction")),
		Caller:     firstNonEmpty(r.URL.Query().Get("caller"), r.URL.Query().Get("from"), r.Header.Get("X-Caller")),
		Callee:     firstNonEmpty(r.URL.Query().Get("callee"), r.URL.Query().Get("to"), r.Header.Get("X-Callee")),
		RouteID:    firstNonEmpty(r.URL.Query().Get("route_id"), r.Header.Get("X-Route-ID")),
		DeptID:     firstNonEmpty(r.URL.Query().Get("dept_id"), r.Header.Get("X-Dept-ID")),
		TrunkID:    firstNonEmpty(r.URL.Query().Get("trunk_id"), r.Header.Get("X-Trunk-ID")),
		EntryID:    firstNonEmpty(r.URL.Query().Get("entry_id"), r.Header.Get("X-Entry-ID")),
		BatchID:    firstNonEmpty(r.URL.Query().Get("batch_id"), r.Header.Get("X-Batch-ID")),
		VoiceID:    firstNonEmpty(r.URL.Query().Get("voice_id"), r.Header.Get("X-Voice-ID")),
		SampleRate: sampleRate,
	}
	if meta.Direction == "" {
		meta.Direction = "inbound"
	}

	conn, rw, err := hj.Hijack()
	if err != nil {
		return
	}
	defer conn.Close()

	h := sha1.Sum([]byte(secKey + mediaWSGUID))
	accept := base64.StdEncoding.EncodeToString(h[:])
	resp := "HTTP/1.1 101 Switching Protocols\r\n" +
		"Upgrade: websocket\r\n" +
		"Connection: Upgrade\r\n" +
		"Sec-WebSocket-Accept: " + accept + "\r\n\r\n"
	if _, err := rw.WriteString(resp); err != nil {
		return
	}
	if err := rw.Flush(); err != nil {
		return
	}

	s.handleSession(r.Context(), conn, rw.Reader, tenantID, callID, reqID, wmTag32, meta)
}

type mediaSessionMeta struct {
	Direction  string
	Caller     string
	Callee     string
	RouteID    string
	DeptID     string
	TrunkID    string
	EntryID    string
	BatchID    string
	VoiceID    string
	SampleRate int
}

type callSpeechProfile struct {
	VoiceID          string
	RouteVoiceID     string
	SpeechCfgVoiceID string
	SystemPrompt     string
	Greeting         string
	SoothingText     string
	Objective        string
	StrictCascade    bool
	RouteID          string
	DeptID           string
	TrunkID          string
	SchemaID         string
	AutoExtract      bool
	GroupID          string
	KBIDs            []string
	Context          speech.CallContext
	Timezone         string
	Dept             store.Dept
	Spec             speech.SessionSpec
	RolePrompt       string
	RoutePrompt      string
	RouteGreeting    string
	RouteKBID        string
	RouteGroupID     string
	TenantPrompt     string
	TenantGreeting   string
	TenantSpeed      float64
	TenantHotwords   []string
}

func firstNonEmpty(vals ...string) string {
	for _, v := range vals {
		if t := strings.TrimSpace(v); t != "" {
			return t
		}
	}
	return ""
}

type mediaWSControl struct {
	Type        string   `json:"type"`
	Text        string   `json:"text,omitempty"`
	Channel     int16    `json:"channel,omitempty"`
	Kind        string   `json:"kind,omitempty"`
	Interrupted bool     `json:"interrupted,omitempty"`
	Final       bool     `json:"final,omitempty"`
	Confidence  *float64 `json:"confidence,omitempty"`
	PCMB64      string   `json:"pcm_b64,omitempty"`
	Active      *bool    `json:"active,omitempty"`
	SampleRate  int      `json:"sample_rate,omitempty"`
}

func scrubIdentityText(seatName, text string) string {
	if text == "" {
		return ""
	}
	sc := llm.NewIdentityScrubber(seatName)
	return sc.Push(text) + sc.Flush()
}

func isLowConfidenceUtterance(text string, conf *float64) bool {
	if conf != nil && *conf >= 0 && *conf < speech.LowConfThreshold {
		return true
	}
	trimmed := strings.TrimSpace(text)
	if trimmed == "" {
		return true
	}
	lower := strings.ToLower(trimmed)
	if lower == "[unk]" || lower == "<unk>" || lower == "unk" {
		return true
	}
	var meaningful int
	for _, r := range trimmed {
		switch r {
		case ' ', '\t', '\n', '\r', '?', '？', '!', '！', '.', '。', ',', '，', '、', ';', '；', ':', '：', '~', '～', '…', '□', '\uFFFD', '-', '_', '*':
			continue
		default:
			meaningful++
		}
	}
	return meaningful < 2
}

func applySpecToLiveConfig(cfg *speech.LiveConfig, spec speech.SessionSpec) {
	if cfg == nil {
		return
	}
	if strings.TrimSpace(spec.ReplyLanguage) != "" {
		cfg.ReplyLanguage = spec.ReplyLanguage
	}
	if spec.Dialect != "" || len(spec.Hotwords) > 0 || spec.TTSSpeed > 0 {
		if cfg.Headers == nil {
			cfg.Headers = make(map[string]string, 3)
		}
		if spec.Dialect != "" {
			cfg.Headers["X-Tone-Dialect"] = spec.Dialect
		}
		if len(spec.Hotwords) > 0 {
			cfg.Headers["X-Tone-Hotwords"] = strings.Join(spec.Hotwords, ",")
		}
		if spec.TTSSpeed > 0 {
			cfg.Headers["X-Tone-TTS-Speed"] = strconv.FormatFloat(spec.TTSSpeed, 'f', 2, 64)
		}
	}
}

func (s *mediaWSServer) activeLLM() llm.Source {
	if s.cfg.LLMRouter != nil {
		return s.cfg.LLMRouter
	}
	return s.cfg.LLM
}

// truncateTextByPlayback truncates an AI utterance proportionally to playedMS / queuedMS on barge-in.
func truncateTextByPlayback(text string, playedMS, queuedMS int64) string {
	trimmed := strings.TrimSpace(text)
	if trimmed == "" || queuedMS <= 0 || playedMS >= queuedMS {
		return trimmed
	}
	if playedMS <= 0 {
		return ""
	}
	runes := []rune(trimmed)
	keep := int(float64(len(runes)) * float64(playedMS) / float64(queuedMS))
	if keep < 1 {
		keep = 1
	}
	if keep > len(runes) {
		keep = len(runes)
	}
	return string(runes[:keep])
}

func (s *mediaWSServer) handleSession(
	ctx context.Context,
	conn net.Conn,
	br *bufio.Reader,
	tenantID, callID, reqID string,
	wmTag32 int32,
	meta mediaSessionMeta,
) {
	if s.cfg.Metrics != nil {
		s.cfg.Metrics.activeCalls.Add(1)
		defer s.cfg.Metrics.activeCalls.Add(-1)
	}
	callStart := time.Now().UTC()
	log := s.cfg.Logger.With(
		slog.String("call_id", callID),
		slog.String("tenant_id", tenantID),
		slog.String("request_id", reqID),
	)
	log.Info("media ws session started")

	// Resolve per-route + per-tenant speech_cfg, customer profile, and dual-track UUIDv7 call record.
	callSpeech := s.resolveCallSpeechProfile(ctx, tenantID, meta)
	dbCallID := callID
	resolvedEntryID := meta.EntryID
	var (
		resolvedEntry *store.Entry
		callMetaRaw   json.RawMessage
		latestBrief   *store.Brief
		trackedDeptID string
	)
	if s.cfg.PGStore != nil {
		initCtx, initCancel := context.WithTimeout(ctx, 5*time.Second)
		customerPhone := meta.Caller
		fallbackPrefix := "来电客户"
		if strings.EqualFold(meta.Direction, "outbound") {
			customerPhone = meta.Callee
			fallbackPrefix = "外呼客户"
		}
		if !strings.EqualFold(meta.Direction, "loopback_test") && strings.TrimSpace(customerPhone) != "" {
			if ent, _, eErr := s.cfg.PGStore.EnsureEntryByPhone(initCtx, tenantID, customerPhone, fallbackPrefix); eErr == nil {
				resolvedEntry = &ent
				if resolvedEntryID == "" {
					resolvedEntryID = ent.ID
				}
			} else {
				log.Warn("ensure entry by phone failed", slog.Any("err", eErr))
			}
		}
		if resolvedEntry == nil && resolvedEntryID != "" {
			if entries, fErr := s.cfg.PGStore.FindEntries(initCtx, tenantID, store.EntryQuery{Limit: 200}); fErr == nil {
				for i := range entries {
					if entries[i].ID == resolvedEntryID {
						e := entries[i]
						resolvedEntry = &e
						break
					}
				}
			}
		}
		if tracked, tErr := s.cfg.PGStore.UpsertCallTrack(initCtx, tenantID, store.Call{
			ID:        callID,
			ExtCallID: callID,
			Direction: meta.Direction,
			TrunkID:   firstNonEmpty(meta.TrunkID, callSpeech.TrunkID),
			RouteID:   firstNonEmpty(meta.RouteID, callSpeech.RouteID),
			DeptID:    firstNonEmpty(meta.DeptID, callSpeech.DeptID),
			EntryID:   resolvedEntryID,
			BatchID:   meta.BatchID,
			Caller:    meta.Caller,
			Callee:    meta.Callee,
			Status:    "active",
			StartedAt: &callStart,
			WMTag32:   wmTag32,
		}); tErr == nil {
			dbCallID = tracked.ID
			callMetaRaw = tracked.Meta
			trackedDeptID = tracked.DeptID
			if tracked.EntryID != "" {
				resolvedEntryID = tracked.EntryID
			}
			if tracked.BatchID != "" {
				meta.BatchID = tracked.BatchID
			}
			if tracked.TrunkID != "" {
				meta.TrunkID = tracked.TrunkID
			}
			if tracked.RouteID != "" && callSpeech.RouteID == "" {
				meta.RouteID = tracked.RouteID
				callSpeech = s.resolveCallSpeechProfile(initCtx, tenantID, meta)
			}
		} else {
			log.Warn("upsert call track failed", slog.Any("err", tErr))
		}
		if resolvedEntry == nil && resolvedEntryID != "" {
			if entries, fErr := s.cfg.PGStore.FindEntries(initCtx, tenantID, store.EntryQuery{Limit: 200}); fErr == nil {
				for i := range entries {
					if entries[i].ID == resolvedEntryID {
						e := entries[i]
						resolvedEntry = &e
						break
					}
				}
			}
		}
		if resolvedEntryID != "" {
			if briefs, bErr := s.cfg.PGStore.ListBriefsFiltered(initCtx, tenantID, store.BriefFilter{
				EntryID: resolvedEntryID,
				Limit:   1,
			}); bErr == nil && len(briefs) > 0 {
				b := briefs[0]
				latestBrief = &b
			}
		}
		initCancel()
	}
	cc := buildCallContext(meta, resolvedEntry, callMetaRaw, latestBrief)
	applyCallContext(&callSpeech, cc)
	if resolvedEntry != nil && strings.TrimSpace(resolvedEntry.Timezone) != "" {
		callSpeech.Timezone = strings.TrimSpace(resolvedEntry.Timezone)
	}

	// Instant 4-layer merge (L1 Tenant -> L2 Dept -> L3 Route -> L4 Entry/Brief/Call.Meta).
	specCtx, specCancel := context.WithTimeout(ctx, 2*time.Second)
	s.loadCallSessionSpec(specCtx, tenantID, meta, &callSpeech, resolvedEntry, trackedDeptID)
	specCancel()
	seatName := callSpeech.Spec.SeatName

	safeWS := newWSSafeConn(conn)
	writeFrame := func(op byte, payload []byte) error {
		return safeWS.WriteFrame(op, payload)
	}
	writeJSON := func(v any) {
		if wErr := safeWS.WriteJSON(v); wErr != nil {
			log.Warn("media ws write json failed", slog.Any("err", wErr))
		}
	}

	// Inbound trunk & department concurrency lease via TrunkGate (released on hangup).
	if s.cfg.TrunkGate != nil && strings.EqualFold(meta.Direction, "inbound") {
		gateCtx, gateCancel := context.WithTimeout(ctx, 2*time.Second)
		inTrunkID, maxLines := s.resolveInboundTrunkQuota(gateCtx, tenantID, firstNonEmpty(meta.TrunkID, callSpeech.TrunkID))
		if inTrunkID != "" {
			dec, rErr := s.cfg.TrunkGate.ReserveInbound(
				gateCtx,
				inTrunkID,
				firstNonEmpty(callSpeech.Spec.DeptID, callSpeech.Dept.ID, "default"),
				callID,
				maxLines,
				callSpeech.Dept.MaxInbound,
				time.Now(),
			)
			gateCancel()
			if rErr != nil {
				log.Warn("reserve inbound trunk slot failed", slog.String("trunk_id", inTrunkID), slog.Any("err", rErr))
			} else if !dec.Allowed {
				log.Warn("inbound call denied by trunk gate",
					slog.String("trunk_id", inTrunkID),
					slog.String("dept_id", callSpeech.Spec.DeptID),
					slog.String("code", string(dec.Code)),
				)
				writeJSON(map[string]any{
					"type":    "media.denied",
					"call_id": callID,
					"code":    string(dec.Code),
				})
				_ = writeFrame(0x8, nil)
				return
			} else {
				relTrunkID := inTrunkID
				defer func() {
					relCtx, relCancel := context.WithTimeout(context.WithoutCancel(ctx), 2*time.Second)
					defer relCancel()
					if relErr := s.cfg.TrunkGate.ReleaseCall(relCtx, relTrunkID, callID); relErr != nil {
						log.Warn("release inbound trunk slot failed", slog.String("trunk_id", relTrunkID), slog.Any("err", relErr))
					}
				}()
			}
		} else {
			gateCancel()
		}
	}

	// Per-call non-blocking async utterance persistence queue (drained with WithoutCancel on hangup).
	persistCh := make(chan store.Utterance, 128)
	persistDone := make(chan struct{})
	var (
		committedMu     sync.Mutex
		committedUtters []store.Utterance
		persistMu       sync.Mutex
		persistClosed   bool
	)
	drainBaseCtx := context.WithoutCancel(ctx)
	go func() {
		defer close(persistDone)
		for u := range persistCh {
			if s.cfg.PGStore != nil {
				uCtx, uCancel := context.WithTimeout(drainBaseCtx, 3*time.Second)
				saved, iErr := s.cfg.PGStore.InsertUtterance(uCtx, tenantID, u)
				uCancel()
				if iErr != nil {
					log.Warn("persist call utterance failed", slog.Int("seq", u.Seq), slog.Int("channel", int(u.Channel)), slog.Any("err", iErr))
					continue
				}
				committedMu.Lock()
				committedUtters = append(committedUtters, saved)
				committedMu.Unlock()
			} else {
				committedMu.Lock()
				committedUtters = append(committedUtters, u)
				committedMu.Unlock()
			}
		}
	}()
	closePersist := func() {
		persistMu.Lock()
		if !persistClosed {
			persistClosed = true
			close(persistCh)
		}
		persistMu.Unlock()
	}

	// Bounded-memory (<256 KB) incremental 1s stereo WAV + QIM + tone.seal.v2 writer bound to dbCallID.
	var wavWriter *seal.StreamWAVWriter
	if strings.TrimSpace(s.cfg.AudioDir) != "" {
		w, wErr := seal.NewStreamWAVWriter(seal.StreamWAVConfig{
			Dir:         s.cfg.AudioDir,
			FileStem:    sanitizeCode(dbCallID),
			CallID:      dbCallID,
			SealSecret:  s.cfg.SealSecret,
			QIMKey:      s.cfg.QIMKey,
			TenantTag16: s.cfg.TenantTag16,
			WMTag32:     wmTag32,
			InitialMode: seal.ModeAISynth,
		})
		if wErr != nil {
			log.Warn("init stream wav writer failed", slog.Any("err", wErr))
		} else {
			wavWriter = w
		}
	}

	echoGuard := speech.NewEchoBargeGuard(speech.DefaultEchoAttenDB, speech.DefaultEchoMarginDB)
	up8to16 := audio.NewUpResampler8to16()
	down16to8 := audio.NewDownResampler16to8()
	isLoopback := strings.EqualFold(meta.Direction, "loopback_test")
	uplinkRate := meta.SampleRate
	if uplinkRate != 16000 {
		uplinkRate = 8000
	}
	var pcm16OddCarry []int16

	handle := &liveCallHandle{
		tenantID:     tenantID,
		callID:       callID,
		dbCallID:     dbCallID,
		direction:    meta.Direction,
		deptID:       callSpeech.Spec.DeptID,
		deptName:     callSpeech.Spec.DeptName,
		seatName:     seatName,
		customerName: callSpeech.Spec.CustomerName,
		phone:        firstNonEmpty(callSpeech.Spec.Phone, cc.Phone),
		purpose:      callSpeech.Spec.CallPurpose,
		startedAt:    callStart,
		voicePool:    s.cfg.VoicePool,
	}
	ambientTrack := audio.NewAmbientTrack(callSpeech.Spec.AmbientKind, callSpeech.Spec.AmbientDB)
	pacer := audio.NewPacer(audio.PacerConfig{
		RingCapacity:       400, // 8.0s @ 20ms
		TargetBufMS:        2800,
		MaxPipeMS:          6400,
		Backpressure:       true,
		EmitSilenceOnEmpty: ambientTrack != nil && !isLoopback,
		SilenceByte:        0xFF,
		SilenceLen:         audio.FrameSamples20ms * 2,
		Ambient:            ambientTrack,
		OnChunkCompleted: func(r audio.PlaybackReceipt) {
			if sess := handle.getSession(); sess != nil {
				_ = sess.SendPlaybackReceipt(speech.PlaybackReceipt{
					RunID:         r.RunID,
					TurnID:        r.TurnID,
					ChunkID:       r.ChunkID,
					PlayedAudioMS: r.PlayedAudioMS,
				})
			}
		},
	})
	handle.pacer = pacer
	s.activeLive.Store(callID, handle)
	if dbCallID != "" && dbCallID != callID {
		s.activeLive.Store(dbCallID, handle)
	}
	if !isLoopback {
		s.emitCallActiveEvent(tenantID, handle)
	}

	sessCtx, sessCancel := context.WithCancel(ctx)
	defer func() {
		sessCancel()
		s.activeLive.Delete(callID)
		if dbCallID != "" && dbCallID != callID {
			s.activeLive.Delete(dbCallID)
		}
		handle.ForceDisconnect()
		if !isLoopback {
			s.emitCallEndedEvent(tenantID, callID)
		}
	}()

	var (
		memMu                   sync.Mutex
		warmMemory              []speech.MemoryTurn
		turnMu                  sync.Mutex
		aiTurnBuf               strings.Builder
		custTurnBuf             strings.Builder
		aiTurnSeq               int
		custTurnSeq             int
		aiTurnStartMS           int
		custTurnStart           int
		utterSeq                int
		pendingAIKind           string
		lowConfStreak           int
		outcomeTag              string
		aiScrubber              = llm.NewIdentityScrubber(seatName)
		aiTurns                 atomic.Int64
		custTurns               atomic.Int64
		guardHits               atomic.Int64
		sessionHasASR           atomic.Bool
		sessionHasTTS           atomic.Bool
		speechGovernanceBlocked atomic.Bool
		resolutionMu            sync.Mutex
		callResolution          = "ai_auto"
		pcm16Queue              []int16
		bargeCount              int
		echoBlocked             int
		lastNearAt              atomic.Int64
		hangupRequested         bool
		offlineTurnMu           sync.Mutex
		offlineTurnCancel       context.CancelFunc
		offlineInSpeech         bool
		offlineVoicedFrames     int
		offlineSilenceFrames    int
	)
	cancelOfflineTurn := func() {
		offlineTurnMu.Lock()
		if offlineTurnCancel != nil {
			offlineTurnCancel()
			offlineTurnCancel = nil
		}
		offlineTurnMu.Unlock()
	}
	defer cancelOfflineTurn()

	emitLoopbackUtterance := func(seq int, ch int16, text string) {
		if !isLoopback {
			return
		}
		trimmed := strings.TrimSpace(text)
		if trimmed == "" {
			return
		}
		role := "ai"
		if ch == 1 {
			role = "caller"
		}
		writeJSON(map[string]any{
			"type":    "utterance",
			"call_id": callID,
			"seq":     seq,
			"channel": ch,
			"role":    role,
			"text":    trimmed,
		})
	}

	playOfflineLoopbackPCM := func(text string) {
		if !isLoopback || speechGovernanceBlocked.Load() {
			return
		}
		cancelOfflineTurn()
		turnCtx, turnCancel := context.WithCancel(sessCtx)
		offlineTurnMu.Lock()
		offlineTurnCancel = turnCancel
		offlineTurnMu.Unlock()
		pcm8k := synthesizeLoopbackChimePCM8k(text)
		go func() {
			defer turnCancel()
			if len(pcm8k) == 0 || turnCtx.Err() != nil {
				return
			}
			echoGuard.ObserveFarEnd(pcm8k, true, time.Now())
			if wavWriter != nil {
				_ = wavWriter.WriteLeft(pcm8k)
			}
			raw := pcm16ToBytes(pcm8k)
			const chunkBytes = audio.FrameSamples20ms * 2
			turnEpoch := pacer.Epoch()
			for off := 0; off < len(raw); off += chunkBytes {
				if turnCtx.Err() != nil || pacer.Epoch() != turnEpoch {
					return
				}
				end := off + chunkBytes
				if end > len(raw) {
					end = len(raw)
				}
				if qErr := enqueuePacerFrame(turnCtx, pacer, raw[off:end], "loopback", "offline", "chk", 20, handle.isDisconnected); qErr != nil {
					return
				}
			}
		}()
	}
	setResolution := func(res string) {
		resolutionMu.Lock()
		callResolution = res
		resolutionMu.Unlock()
	}
	enqueueUtterance := func(seq int, ch int16, startMS, endMS int, text, kind string, interrupted bool) {
		trimmed := strings.TrimSpace(text)
		if trimmed == "" {
			return
		}
		if kind == "" {
			kind = "speech"
		}
		if startMS < 0 {
			startMS = 0
		}
		if endMS < startMS {
			endMS = startMS
		}
		if ch == 1 {
			custTurns.Add(1)
		} else {
			aiTurns.Add(1)
		}
		handle.recordUtterance(seq, ch, trimmed)
		item := store.Utterance{
			TenantID:    tenantID,
			CallID:      dbCallID,
			Seq:         seq,
			Channel:     ch,
			StartMS:     startMS,
			EndMS:       endMS,
			Text:        trimmed,
			Kind:        kind,
			Interrupted: interrupted,
		}
		persistMu.Lock()
		if !persistClosed {
			select {
			case persistCh <- item:
			default:
				log.Warn("persistCh full; dropping utterance", slog.Int("seq", seq), slog.String("kind", kind))
			}
		}
		persistMu.Unlock()
	}

	appendMemory := func(role, text string) {
		trimmed := strings.TrimSpace(text)
		if trimmed == "" {
			return
		}
		memMu.Lock()
		warmMemory = append(warmMemory, speech.MemoryTurn{Role: role, Text: trimmed, At: time.Now().UTC()})
		if len(warmMemory) > 16 {
			warmMemory = warmMemory[len(warmMemory)-16:]
		}
		memMu.Unlock()
	}
	handle.lastNearAt = &lastNearAt
	handle.appendMem = appendMemory
	snapshotMemory := func() []speech.MemoryTurn {
		memMu.Lock()
		cp := make([]speech.MemoryTurn, len(warmMemory))
		copy(cp, warmMemory)
		memMu.Unlock()
		return cp
	}

	var vadPool *seal.InferencePool
	var ownPool bool
	if s.cfg.InferPool != nil {
		vadPool = s.cfg.InferPool
	} else {
		p, pErr := seal.NewInferencePool(seal.PoolConfig{Logger: log})
		if pErr == nil {
			vadPool = p
			ownPool = true
			defer func() {
				if ownPool {
					vadPool.Close()
				}
			}()
		}
	}
	var vadStream *seal.VADStream
	if vadPool != nil {
		vadStream = seal.NewVADStream(vadPool, 0.50)
	}

	// Per-call GuardEngine (merges baseline + dynamic LiveProfile.GuardRules).
	var callGuardPtr atomic.Pointer[speech.GuardEngine]
	callGuardPtr.Store(s.resolveBaseGuard(sessCtx, tenantID))

	// Wire non-blocking dual-brain TaskRelay with call.task_status & call.voice_state events.
	taskRelay := speech.NewTaskRelay(sessCtx, speech.TaskRelayConfig{
		TenantID: tenantID,
		CallID:   callID,
		IsSpeaking: func() bool {
			return pacer.Queued() > 0
		},
		OnStateChange: func(running bool) {
			if s.cfg.Bridge == nil {
				return
			}
			if running {
				s.cfg.Bridge.emitVoiceState(tenantID, callID, "task_running")
			} else if !handle.isDisconnected() {
				s.cfg.Bridge.emitVoiceState(tenantID, callID, "live")
			}
		},
		OnTaskEvent: func(taskID, status string) {
			if s.cfg.Bridge != nil {
				s.cfg.Bridge.emitTaskStatus(tenantID, callID, taskID, status)
			}
		},
		FastMCPExec: func(tCtx context.Context, tid, cid, toolHint string, args map[string]any) (string, error) {
			out, fErr := s.execFastMCP(tCtx, tid, cid, toolHint, args)
			if fErr == nil && strings.TrimSpace(out) != "" {
				turnMu.Lock()
				pendingAIKind = "tool_reply"
				turnMu.Unlock()
			}
			return out, fErr
		},
		BackgroundExec: func(tCtx context.Context, _ string, cid, taskID, wrappedObj string) (string, error) {
			if s.cfg.BotClient == nil {
				return "", errors.New("ds-bot client unavailable")
			}
			gid := firstNonEmpty(callSpeech.GroupID, s.cfg.DefaultGroupID, "default")
			reply, bErr := s.cfg.BotClient.RunVoiceTask(tCtx, gid, cid, taskID, wrappedObj, 15)
			if bErr != nil {
				if errors.Is(bErr, context.DeadlineExceeded) {
					turnMu.Lock()
					pendingAIKind = "tool_reply"
					turnMu.Unlock()
					return "已为您登记工单跟进，稍后会有专人回电通知。", nil
				}
				return "", bErr
			}
			turnMu.Lock()
			pendingAIKind = "tool_reply"
			turnMu.Unlock()
			if strings.TrimSpace(reply) == "" {
				return "后台协同任务已处理完成。", nil
			}
			return scrubIdentityText(seatName, reply), nil
		},
	})
	handle.tasks = taskRelay

	checkDialectEscalation := func(text string, conf *float64) {
		if !callSpeech.Spec.EscalateOnLowConf {
			return
		}
		turnMu.Lock()
		if isLowConfidenceUtterance(text, conf) {
			lowConfStreak++
		} else {
			lowConfStreak = 0
		}
		shouldEsc := speech.ShouldEscalateDialect(callSpeech.Spec, lowConfStreak) && outcomeTag != speech.DialectUnclearOutcomeTag
		if shouldEsc {
			outcomeTag = speech.DialectUnclearOutcomeTag
		}
		turnMu.Unlock()
		if !shouldEsc {
			return
		}
		handle.markAttention(false)
		closing := scrubIdentityText(seatName, speech.DialectEscalationClosing)
		nowMS := int(time.Since(callStart).Milliseconds())
		spoken := false
		if sess := handle.getSession(); sess != nil {
			turnMu.Lock()
			pendingAIKind = "dialect_closing"
			turnMu.Unlock()
			if sErr := sess.SpeakSoothing(closing); sErr == nil {
				spoken = true
			} else {
				turnMu.Lock()
				pendingAIKind = ""
				turnMu.Unlock()
			}
		}
		if !spoken {
			turnMu.Lock()
			utterSeq++
			cSeq := utterSeq
			turnMu.Unlock()
			appendMemory("assistant", closing)
			enqueueUtterance(cSeq, 0, nowMS, nowMS, closing, "dialect_closing", false)
			s.emitCallUtteranceMeta(tenantID, callID, cSeq, 0, closing, callSpeech.Spec)
		}
		writeJSON(map[string]any{
			"type":        "dialect.escalated",
			"call_id":     callID,
			"outcome_tag": speech.DialectUnclearOutcomeTag,
			"text":        closing,
		})
	}

	// Open initial realtime session & start supervisor loop (mid-call failover + 55m Session Handoff).
	var failoverCh = make(chan string, 4)
	startSessionPump := func(sess speech.LiveSession, drvKind string) {
		go func() {
			for ev := range sess.Events() {
				switch ev.Kind {
				case speech.LiveEventState:
					if s.cfg.Bridge != nil && ev.State != "" {
						s.cfg.Bridge.emitVoiceState(tenantID, callID, ev.State)
					}
				case speech.LiveEventError:
					log.Warn("realtime voice session error; triggering failover", slog.String("driver", drvKind), slog.Any("err", ev.Err))
					select {
					case failoverCh <- drvKind:
					default:
					}
					return
				case speech.LiveEventAudio:
					if len(ev.PCM8k) == 0 {
						continue
					}
					echoGuard.ObserveFarEnd(ev.PCM8k, true, time.Now())
					if wavWriter != nil {
						_ = wavWriter.WriteLeft(ev.PCM8k)
					}
					raw := pcm16ToBytes(ev.PCM8k)
					const chunkBytes = audio.FrameSamples20ms * 2
					turnEpoch := pacer.Epoch()
					for off := 0; off < len(raw); off += chunkBytes {
						if pacer.Epoch() != turnEpoch {
							break
						}
						end := off + chunkBytes
						if end > len(raw) {
							end = len(raw)
						}
						if qErr := enqueuePacerFrame(sessCtx, pacer, raw[off:end], ev.RunID, ev.TurnID, ev.ChunkID, 20, handle.isDisconnected); qErr != nil {
							break
						}
					}
				case speech.LiveEventTranscript:
					nowMS := int(time.Since(callStart).Milliseconds())
					if ev.Channel == 0 {
						turnMu.Lock()
						if aiTurnSeq == 0 {
							utterSeq++
							aiTurnSeq = utterSeq
							aiTurnStartMS = nowMS
							aiScrubber.Reset()
						}
						seq := aiTurnSeq
						startMS := aiTurnStartMS
						if ev.Final {
							var finalText string
							if aiTurnBuf.Len() == 0 {
								finalText = scrubIdentityText(seatName, ev.Text)
							} else {
								scrubbedFull := scrubIdentityText(seatName, ev.Text)
								if strings.HasPrefix(scrubbedFull, aiTurnBuf.String()) {
									finalText = scrubbedFull
								} else {
									aiTurnBuf.WriteString(aiScrubber.Push(ev.Text))
									aiTurnBuf.WriteString(aiScrubber.Flush())
									finalText = scrubIdentityText(seatName, aiTurnBuf.String())
								}
							}
							aiScrubber.Reset()
							kind := pendingAIKind
							if kind == "" {
								kind = "speech"
							}
							pendingAIKind = ""
							aiTurnBuf.Reset()
							aiTurnSeq = 0
							turnMu.Unlock()
							appendMemory("assistant", finalText)
							enqueueUtterance(seq, 0, startMS, nowMS, finalText, kind, false)
							emitLoopbackUtterance(seq, 0, finalText)
							if isLoopback && !sessionHasTTS.Load() && !speechGovernanceBlocked.Load() {
								playOfflineLoopbackPCM(finalText)
							}
							s.emitCallUtteranceMeta(tenantID, callID, seq, 0, finalText, callSpeech.Spec)
						} else {
							chunkClean := aiScrubber.Push(ev.Text)
							aiTurnBuf.WriteString(chunkClean)
							partial := aiTurnBuf.String()
							turnMu.Unlock()
							if partial != "" {
								s.emitCallUtteranceMeta(tenantID, callID, seq, 0, partial, callSpeech.Spec)
							}
						}
					} else {
						turnMu.Lock()
						if custTurnSeq == 0 {
							utterSeq++
							custTurnSeq = utterSeq
							custTurnStart = nowMS
						}
						seq := custTurnSeq
						startMS := custTurnStart
						var evalText string
						if ev.Final {
							evalText = ev.Text
							if custTurnBuf.Len() > 0 && !strings.HasPrefix(ev.Text, custTurnBuf.String()) {
								custTurnBuf.WriteString(ev.Text)
								evalText = custTurnBuf.String()
							}
							custTurnBuf.Reset()
							custTurnSeq = 0
						} else {
							custTurnBuf.WriteString(ev.Text)
							evalText = custTurnBuf.String()
						}
						turnMu.Unlock()

						if cg := callGuardPtr.Load(); cg != nil && evalText != "" {
							gres := cg.EvaluatePartial(callID, evalText)
							if gres.FlushTransfer && gres.TopHit != nil {
								guardHits.Add(1)
								handle.markAttention(true)
								setResolution("guard_intercepted")
								// Flush any in-flight AI utterance as guard_cutoff before ForceDisconnect.
								turnMu.Lock()
								if aiTurnBuf.Len() > 0 {
									cutSeq := aiTurnSeq
									if cutSeq == 0 {
										utterSeq++
										cutSeq = utterSeq
									}
									cutText := aiTurnBuf.String()
									cutStart := aiTurnStartMS
									aiTurnBuf.Reset()
									aiTurnSeq = 0
									turnMu.Unlock()
									enqueueUtterance(cutSeq, 0, cutStart, nowMS, cutText, "guard_cutoff", true)
								} else {
									turnMu.Unlock()
								}
								enqueueUtterance(seq, 1, startMS, nowMS, evalText, "speech", false)
								handle.ForceDisconnect()
								if s.cfg.Bridge != nil {
									s.cfg.Bridge.emitVoiceState(tenantID, callID, "takeover")
									s.cfg.Bridge.HandleRedlineBrake(sessCtx, tenantID, speech.GuardAlert{
										CallID:     callID,
										Hit:        *gres.TopHit,
										Transcript: evalText,
										FiredAt:    time.Now(),
									})
								}
								writeJSON(map[string]any{
									"type":           "guard.brake",
									"call_id":        callID,
									"matched_code":   gres.TopHit.Code,
									"matched_phrase": gres.TopHit.Phrase,
								})
								continue
							}
						}
						if ev.Final {
							appendMemory("user", evalText)
							enqueueUtterance(seq, 1, startMS, nowMS, evalText, "speech", false)
							emitLoopbackUtterance(seq, 1, evalText)
							checkDialectEscalation(evalText, nil)
						}
						s.emitCallUtteranceMeta(tenantID, callID, seq, 1, evalText, callSpeech.Spec)
					}
				case speech.LiveEventToolCall:
					if ev.ToolName == speech.ToolRunTask {
						if soothing := scrubIdentityText(seatName, strings.TrimSpace(callSpeech.SoothingText)); soothing != "" {
							turnMu.Lock()
							pendingAIKind = "soothing"
							turnMu.Unlock()
							_ = sess.SpeakSoothing(soothing)
						}
					}
					ack := taskRelay.HandleToolCall(ev.ToolCallID, ev.ToolName, ev.ToolArgs)
					_ = sess.InjectToolResult(ev.ToolCallID, ack, false)
				}
			}
			// Unexpected close (not hangup/takeover) triggers hot failover.
			if !handle.isDisconnected() && sessCtx.Err() == nil && handle.getSession() == sess {
				select {
				case failoverCh <- drvKind:
				default:
				}
			}
		}()
	}

	openAndBind := func(excludeProvider string, memory []speech.MemoryTurn) (string, error) {
		if s.cfg.SpeechRouter != nil {
			baseGuard := s.resolveBaseGuard(sessCtx, tenantID)
			callGuardPtr.Store(baseGuard)
			responder := s.cfg.CascadeResponder
			if responder == nil {
				responder = s.defaultCascadeResponder(tenantID, callSpeech)
			}
			strictCascade := s.cfg.StrictCascade || callSpeech.StrictCascade
			failoverFromOmni := strings.EqualFold(strings.TrimSpace(excludeProvider), speech.DriverLocalOmni)
			if failoverFromOmni {
				_, rtAllowFB, rtChainErr := s.cfg.SpeechRouter.ResolveChain(sessCtx, tenantID, speech.CategoryRealtime, "")
				if rtChainErr == nil && !rtAllowFB {
					return "", speech.ErrAllTiersFailed
				}
				strictCascade = true
			}
			isOnPrem := s.isOnPrem()
			callCtx := sessCtx
			var ttsClients speech.ResolvedTTSClients
			var ttsClientsResolved bool
			var hasOmni bool
			var omniMode string
			baseCfg := speech.LiveConfig{
				CallID:        callID,
				TenantID:      tenantID,
				VoiceID:       callSpeech.VoiceID,
				SystemPrompt:  []byte(composeCallSystemPrompt(callSpeech)),
				StrictCascade: strictCascade,
				Tools:         speech.DefaultVoiceTools(),
				Responder:     responder,
			}
			applySpecToLiveConfig(&baseCfg, callSpeech.Spec)
			var resolvedVoice speech.ResolvedCallVoice
			if isOnPrem || strictCascade {
				if isOnPrem && !strictCascade {
					hasOmni, omniMode = s.cfg.SpeechRouter.HasLocalOmni(sessCtx, tenantID)
				}
				if hasOmni {
					ttsCreds, ttsAllowFB, ttsChainErr := s.cfg.SpeechRouter.ResolveChain(sessCtx, tenantID, speech.CategoryTTS, "")
					ttsBlocked := ttsChainErr == nil && len(ttsCreds) == 0 && !ttsAllowFB
					if !ttsBlocked {
						if resolvedClients, ttsErr := s.cfg.SpeechRouter.ResolveTTSClients(sessCtx, tenantID, ""); ttsErr == nil && hasResolvedTTS(resolvedClients) {
							ttsClients = resolvedClients
							ttsClientsResolved = true
							callCtx = speech.WithTTSClients(callCtx, ttsClients)
							baseCfg.TTS = ttsClients.Cosy
						}
					}
					resolvedVoice = s.resolveCallVoice(callCtx, tenantID, callSpeech, meta.VoiceID, speech.DriverLocalOmni, false, isOnPrem)
					hasCustomVoice := strings.HasPrefix(strings.TrimSpace(resolvedVoice.VoiceID), "vc_")
					if omniMode == "local_omni_hybrid" {
						if ttsBlocked && !ttsClientsResolved {
							speechGovernanceBlocked.Store(true)
							sessionHasASR.Store(false)
							sessionHasTTS.Store(false)
							return "", speech.ErrNoSpeechCreds
						}
						baseCfg.VoiceID = firstNonEmpty(resolvedVoice.VoiceID, resolvedVoice.SpeakerRef, "Serena")
					} else if hasCustomVoice && ttsClientsResolved {
						baseCfg.VoiceID = resolvedVoice.VoiceID
					}
					omniCtxCfg := speech.LocalOmniConfig{
						SeatName: seatName,
						Dialect:  callSpeech.Spec.ReplyLanguage,
					}
					if omniMode == "local_omni_hybrid" || (hasCustomVoice && ttsClientsResolved) {
						rv := resolvedVoice
						omniCtxCfg.ResolvedVoice = &rv
					}
					callCtx = speech.WithLocalOmniConfig(callCtx, omniCtxCfg)
					sessionHasASR.Store(true)
					sessionHasTTS.Store(true)
				} else {
					asrCreds, asrAllowFB, asrChainErr := s.cfg.SpeechRouter.ResolveChain(sessCtx, tenantID, speech.CategoryASR, "")
					ttsCreds, ttsAllowFB, ttsChainErr := s.cfg.SpeechRouter.ResolveChain(sessCtx, tenantID, speech.CategoryTTS, "")
					asrBlocked := asrChainErr == nil && len(asrCreds) == 0 && !asrAllowFB
					ttsBlocked := ttsChainErr == nil && len(ttsCreds) == 0 && !ttsAllowFB
					if asrBlocked && ttsBlocked {
						speechGovernanceBlocked.Store(true)
						sessionHasASR.Store(false)
						sessionHasTTS.Store(false)
						return "", speech.ErrNoSpeechCreds
					}
					if !asrBlocked {
						if asrCli, asrErr := s.cfg.SpeechRouter.ResolveASR(sessCtx, tenantID, ""); asrErr == nil && asrCli != nil {
							baseCfg.ASR = asrCli
							sessionHasASR.Store(true)
						} else {
							sessionHasASR.Store(false)
						}
					} else {
						sessionHasASR.Store(false)
					}
					if !ttsBlocked {
						if resolvedClients, ttsErr := s.cfg.SpeechRouter.ResolveTTSClients(sessCtx, tenantID, ""); ttsErr == nil && hasResolvedTTS(resolvedClients) {
							ttsClients = resolvedClients
							ttsClientsResolved = true
							callCtx = speech.WithTTSClients(callCtx, ttsClients)
							baseCfg.TTS = ttsClients.Cosy
							sessionHasTTS.Store(true)
						} else {
							sessionHasTTS.Store(false)
						}
					} else {
						sessionHasTTS.Store(false)
					}
					if failoverFromOmni && (baseCfg.ASR == nil || (!ttsClientsResolved && baseCfg.TTS == nil)) {
						return "", speech.ErrAllTiersFailed
					}
					cloudTTSReady := !isOnPrem && ttsClients.MiniMax != nil
					resolvedVoice = s.resolveCallVoice(callCtx, tenantID, callSpeech, meta.VoiceID, speech.DriverLocalCascade, cloudTTSReady, isOnPrem)
					baseCfg.VoiceID = firstNonEmpty(resolvedVoice.VoiceID, resolvedVoice.SpeakerRef, "Serena")
				}
			} else {
				sessionHasASR.Store(true)
				sessionHasTTS.Store(true)
				rtEntries, _, _ := s.cfg.SpeechRouter.ResolveChain(sessCtx, tenantID, speech.CategoryRealtime, "")
				primaryCloud := ""
				for _, entry := range rtEntries {
					if excludeProvider != "" && strings.EqualFold(entry.Protocol, excludeProvider) {
						continue
					}
					primaryCloud = entry.Protocol
					break
				}
				if primaryCloud == "" {
					if resolvedClients, ttsErr := s.cfg.SpeechRouter.ResolveTTSClients(sessCtx, tenantID, ""); ttsErr == nil && hasResolvedTTS(resolvedClients) {
						ttsClients = resolvedClients
						ttsClientsResolved = true
						callCtx = speech.WithTTSClients(callCtx, ttsClients)
						baseCfg.TTS = ttsClients.Cosy
					}
					cloudTTSReady := !isOnPrem && ttsClients.MiniMax != nil
					resolvedVoice = s.resolveCallVoice(callCtx, tenantID, callSpeech, meta.VoiceID, speech.DriverLocalCascade, cloudTTSReady, isOnPrem)
					baseCfg.StrictCascade = true
					baseCfg.VoiceID = firstNonEmpty(resolvedVoice.VoiceID, resolvedVoice.SpeakerRef, "Serena")
					baseCfg.Model = ""
				} else {
					resolvedVoice = s.resolveCallVoice(callCtx, tenantID, callSpeech, meta.VoiceID, driverToVoiceEngine(primaryCloud), false, isOnPrem)
					if strings.TrimSpace(resolvedVoice.SpeakerRef) != "" {
						baseCfg.VoiceID = resolvedVoice.SpeakerRef
					}
					if resolvedVoice.Mode == "cloud" && strings.TrimSpace(resolvedVoice.TargetModel) != "" {
						baseCfg.Model = resolvedVoice.TargetModel
					}
				}
			}
			opened, drvKind, err := s.cfg.SpeechRouter.OpenLive(callCtx, tenantID, "", baseCfg, memory)
			if err == nil && drvKind == speech.DriverLocalCascade && !baseCfg.StrictCascade {
				if !ttsClientsResolved {
					if resolvedClients, ttsErr := s.cfg.SpeechRouter.ResolveTTSClients(sessCtx, tenantID, ""); ttsErr == nil && hasResolvedTTS(resolvedClients) {
						ttsClients = resolvedClients
						ttsClientsResolved = true
						callCtx = speech.WithTTSClients(callCtx, ttsClients)
						baseCfg.TTS = ttsClients.Cosy
					}
				}
				cloudTTSReady := !isOnPrem && ttsClients.MiniMax != nil
				localVoice := s.resolveCallVoice(callCtx, tenantID, callSpeech, meta.VoiceID, speech.DriverLocalCascade, cloudTTSReady, isOnPrem)
				localRef := firstNonEmpty(localVoice.VoiceID, localVoice.SpeakerRef, "Serena")
				if localRef != baseCfg.VoiceID {
					_ = opened.Close()
					baseCfg.StrictCascade = true
					baseCfg.VoiceID = localRef
					baseCfg.Model = ""
					opened, drvKind, err = s.cfg.SpeechRouter.OpenLive(callCtx, tenantID, "", baseCfg, memory)
				}
			}
			if err != nil {
				if errors.Is(err, speech.ErrNoSpeechCreds) {
					speechGovernanceBlocked.Store(true)
				}
				return "", err
			}
			cfgCopy := baseCfg
			handle.setEngineMode(resolveEngineMode(drvKind, omniMode))
			if !isLoopback {
				s.emitCallActiveEvent(tenantID, handle)
			}
			oldSess, oldLease, oldProf, oldCfg := handle.swapSession(opened, api.SlotLease{}, nil, &cfgCopy)
			taskRelay.SetSession(opened)
			if oldSess != nil {
				_ = oldSess.Close()
			}
			if s.cfg.VoicePool != nil && oldLease.Provider != "" {
				_ = s.cfg.VoicePool.ReleaseSlot(context.Background(), oldLease)
			}
			if oldProf != nil {
				oldProf.Clear()
			}
			if oldCfg != nil {
				oldCfg.Clear()
			}
			if hasOmni && drvKind == speech.DriverLocalCascade {
				writeJSON(map[string]any{
					"type":        "media.failover",
					"call_id":     callID,
					"from_driver": speech.DriverLocalOmni,
					"driver":      drvKind,
					"engine_mode": handle.engineModeCopy(),
				})
				if s.cfg.PGStore != nil {
					detail, _ := json.Marshal(map[string]any{
						"call_id":     callID,
						"db_call_id":  dbCallID,
						"from_driver": speech.DriverLocalOmni,
						"to_driver":   drvKind,
						"engine_mode": handle.engineModeCopy(),
						"reason":      "dial_failover",
					})
					aCtx, aCancel := context.WithTimeout(context.WithoutCancel(sessCtx), 3*time.Second)
					_ = s.cfg.PGStore.AppendAudit(aCtx, tenantID, store.AuditEntry{
						ActorID:    "system:toned",
						ActorRole:  "system",
						AuthFactor: "internal",
						Action:     "voice.engine.failover",
						TargetKind: "call",
						TargetID:   dbCallID,
						Detail:     detail,
					})
					aCancel()
				}
			}
			if s.cfg.Bridge != nil {
				s.cfg.Bridge.emitVoiceState(tenantID, callID, "live")
			}
			startSessionPump(opened, drvKind)
			return drvKind, nil
		}
		if s.cfg.LiveRouter == nil {
			return "", nil
		}
		callCtx, candidates, lease, prof := s.buildLiveCandidates(sessCtx, tenantID, callID, excludeProvider, meta.VoiceID, callSpeech)
		baseGuard := s.resolveBaseGuard(sessCtx, tenantID)
		if prof != nil && len(prof.GuardRules) > 0 {
			callGuardPtr.Store(mergeDynamicGuardRules(baseGuard, prof.GuardRules))
		} else {
			callGuardPtr.Store(baseGuard)
		}
		if len(candidates) == 0 {
			return "", speech.ErrAllTiersFailed
		}
		opened, drvKind, err := s.cfg.LiveRouter.Open(callCtx, candidates, memory)
		if err != nil {
			if s.cfg.VoicePool != nil && lease.Provider != "" {
				_ = s.cfg.VoicePool.ReleaseSlot(context.Background(), lease)
			}
			if prof != nil {
				prof.Clear()
			}
			return "", err
		}
		cfgCopy := candidates[0]
		if cfgCopy.DriverKind != speech.DriverLocalCascade || cfgCopy.ASR != nil {
			sessionHasASR.Store(true)
		}
		if cfgCopy.DriverKind != speech.DriverLocalCascade || cfgCopy.TTS != nil {
			sessionHasTTS.Store(true)
		} else if ctxClients, ok := speech.TTSClientsFromContext(callCtx); ok && hasResolvedTTS(ctxClients) {
			sessionHasTTS.Store(true)
		}
		handle.setEngineMode(resolveEngineMode(drvKind, ""))
		if !isLoopback {
			s.emitCallActiveEvent(tenantID, handle)
		}
		oldSess, oldLease, oldProf, oldCfg := handle.swapSession(opened, lease, prof, &cfgCopy)
		taskRelay.SetSession(opened)
		if oldSess != nil {
			_ = oldSess.Close()
		}
		if s.cfg.VoicePool != nil && oldLease.Provider != "" {
			_ = s.cfg.VoicePool.ReleaseSlot(context.Background(), oldLease)
		}
		if oldProf != nil {
			oldProf.Clear()
		}
		if oldCfg != nil {
			oldCfg.Clear()
		}
		if s.cfg.Bridge != nil {
			s.cfg.Bridge.emitVoiceState(tenantID, callID, "live")
		}
		startSessionPump(opened, drvKind)
		return drvKind, nil
	}

	if drvKind, err := openAndBind("", nil); err == nil && drvKind != "" {
		log.Info("realtime voice session opened", slog.String("driver", drvKind))
	} else if err != nil {
		log.Warn("realtime voice session open skipped", slog.Any("err", err))
	}

	// Background session supervisor: mid-call hot failover + 55m silent-window Session Handoff.
	go func() {
		handoffTimer := time.NewTimer(s.cfg.HandoffInterval)
		defer handoffTimer.Stop()
		for {
			select {
			case <-sessCtx.Done():
				return
			case failedDriver := <-failoverCh:
				if handle.isDisconnected() || sessCtx.Err() != nil {
					return
				}
				if nextDrv, fErr := openAndBind(failedDriver, snapshotMemory()); fErr != nil {
					log.Warn("mid-call failover exhausted", slog.String("failed", failedDriver), slog.Any("err", fErr))
				} else {
					log.Info("mid-call hot failover succeeded", slog.String("from", failedDriver), slog.String("to", nextDrv))
					writeJSON(map[string]any{
						"type":        "media.failover",
						"call_id":     callID,
						"from_driver": failedDriver,
						"driver":      nextDrv,
						"engine_mode": handle.engineModeCopy(),
					})
					if s.cfg.PGStore != nil {
						detail, _ := json.Marshal(map[string]any{
							"call_id":     callID,
							"db_call_id":  dbCallID,
							"from_driver": failedDriver,
							"to_driver":   nextDrv,
							"engine_mode": handle.engineModeCopy(),
							"reason":      "mid_call_failover",
						})
						aCtx, aCancel := context.WithTimeout(context.WithoutCancel(sessCtx), 3*time.Second)
						_ = s.cfg.PGStore.AppendAudit(aCtx, tenantID, store.AuditEntry{
							ActorID:    "system:toned",
							ActorRole:  "system",
							AuthFactor: "internal",
							Action:     "voice.engine.failover",
							TargetKind: "call",
							TargetID:   dbCallID,
							Detail:     detail,
						})
						aCancel()
					}
				}
			case <-handoffTimer.C:
				if handle.isDisconnected() || sessCtx.Err() != nil {
					return
				}
				// Wait for dual-end silence window (or grace deadline) before swapping session.
				graceDeadline := time.NewTimer(s.cfg.HandoffGrace)
				poll := time.NewTicker(100 * time.Millisecond)
			waitSilence:
				for {
					quietNear := time.Since(time.Unix(0, lastNearAt.Load())) >= 250*time.Millisecond
					if pacer.Queued() == 0 && quietNear {
						break waitSilence
					}
					select {
					case <-sessCtx.Done():
						graceDeadline.Stop()
						poll.Stop()
						return
					case <-graceDeadline.C:
						break waitSilence
					case <-poll.C:
					}
				}
				graceDeadline.Stop()
				poll.Stop()
				if nextDrv, hErr := openAndBind("", snapshotMemory()); hErr != nil {
					log.Warn("55m session handoff failed", slog.Any("err", hErr))
				} else {
					log.Info("55m silent-window session handoff complete", slog.String("driver", nextDrv))
					writeJSON(map[string]any{"type": "media.handoff", "call_id": callID, "driver": nextDrv})
				}
				handoffTimer.Reset(s.cfg.HandoffInterval)
			}
		}
	}()

	paceCtx, paceCancel := context.WithCancel(sessCtx)
	defer paceCancel()
	go func() {
		_ = pacer.Run(paceCtx, func(frame []byte, _ uint64, _ uint64) error {
			return writeFrame(0x2, frame)
		})
	}()

	writeJSON(map[string]any{
		"type":        "media.ready",
		"call_id":     callID,
		"db_call_id":  dbCallID,
		"tenant_id":   tenantID,
		"wm_tag32":    wmTag32,
		"engine_mode": handle.engineModeCopy(),
	})

	// Turn-0 Greeting: speak via active live session or emit/persist directly when configured.
	greet := scrubIdentityText(seatName, strings.TrimSpace(callSpeech.Greeting))
	if greet == "" && isLoopback && !speechGovernanceBlocked.Load() {
		greet = scrubIdentityText(seatName, "您好，这里是语音线路连通测试通道，请说出您的需求。")
	}
	if greet != "" {
		if sess := handle.getSession(); sess != nil && (!isLoopback || sessionHasTTS.Load()) {
			turnMu.Lock()
			pendingAIKind = "greeting"
			turnMu.Unlock()
			if gErr := sess.SpeakSoothing(greet); gErr != nil {
				turnMu.Lock()
				pendingAIKind = ""
				utterSeq++
				gSeq := utterSeq
				turnMu.Unlock()
				appendMemory("assistant", greet)
				enqueueUtterance(gSeq, 0, 0, int(time.Since(callStart).Milliseconds()), greet, "greeting", false)
				emitLoopbackUtterance(gSeq, 0, greet)
				s.emitCallUtteranceMeta(tenantID, callID, gSeq, 0, greet, callSpeech.Spec)
				if isLoopback && !speechGovernanceBlocked.Load() {
					playOfflineLoopbackPCM(greet)
				}
			}
		} else {
			turnMu.Lock()
			utterSeq++
			gSeq := utterSeq
			turnMu.Unlock()
			appendMemory("assistant", greet)
			enqueueUtterance(gSeq, 0, 0, int(time.Since(callStart).Milliseconds()), greet, "greeting", false)
			emitLoopbackUtterance(gSeq, 0, greet)
			s.emitCallUtteranceMeta(tenantID, callID, gSeq, 0, greet, callSpeech.Spec)
			writeJSON(map[string]any{
				"type":    "greeting.sent",
				"call_id": callID,
				"seq":     gSeq,
				"text":    greet,
			})
			if isLoopback && !speechGovernanceBlocked.Load() {
				playOfflineLoopbackPCM(greet)
			}
		}
	}

	for {
		op, payload, err := readClientWSFrame(br)
		if err != nil {
			if !errors.Is(err, io.EOF) && !errors.Is(err, net.ErrClosed) {
				log.Debug("media ws read closed", slog.Any("err", err))
			}
			break
		}
		switch op {
		case 0x8: // Close
			_ = writeFrame(0x8, nil)
			goto finalize
		case 0x9: // Ping
			_ = writeFrame(0xA, payload)
		case 0x2: // Binary: uplink Ch1 PCM16 LE from customer (8kHz default, or 16kHz if declared)
			if len(payload) < 2 {
				continue
			}
			var pcm8k []int16
			var pcm16ForVAD []int16
			if uplinkRate == 16000 {
				raw16 := bytesToPCM16(payload)
				pcm16ForVAD = raw16
				combined := raw16
				if len(pcm16OddCarry) > 0 {
					combined = make([]int16, len(pcm16OddCarry)+len(raw16))
					copy(combined, pcm16OddCarry)
					copy(combined[len(pcm16OddCarry):], raw16)
					pcm16OddCarry = pcm16OddCarry[:0]
				}
				if len(combined)%2 == 1 {
					pcm16OddCarry = append(pcm16OddCarry[:0], combined[len(combined)-1])
					combined = combined[:len(combined)-1]
				}
				if len(combined) >= 2 {
					downOut := make([]int16, len(combined)/2)
					if n8, dErr := down16to8.Process(downOut, combined); dErr == nil && n8 > 0 {
						pcm8k = downOut[:n8]
					}
				}
			} else {
				pcm8k = bytesToPCM16(payload)
				upOut := make([]int16, len(pcm8k)*2)
				if n16, uErr := up8to16.Process(upOut, pcm8k); uErr == nil && n16 > 0 {
					pcm16ForVAD = upOut[:n16]
				}
			}
			if wavWriter != nil && len(pcm8k) > 0 {
				_ = wavWriter.WriteRight(pcm8k)
			}
			now := time.Now()
			nearDB := speech.FrameRMSDB(pcm8k)
			if nearDB > -45.0 {
				lastNearAt.Store(now.UnixNano())
			}
			if s.cfg.Bridge != nil {
				s.cfg.Bridge.emitCallLevel(tenantID, callID, nearDB)
			}

			if isLoopback && !sessionHasASR.Load() && !speechGovernanceBlocked.Load() && len(pcm8k) > 0 {
				if nearDB >= -42.0 {
					offlineInSpeech = true
					offlineVoicedFrames++
					offlineSilenceFrames = 0
				} else if offlineInSpeech {
					offlineSilenceFrames++
					if offlineVoicedFrames >= 4 && offlineSilenceFrames >= 10 {
						offlineInSpeech = false
						offlineVoicedFrames = 0
						offlineSilenceFrames = 0
						nowMS := int(time.Since(callStart).Milliseconds())
						turnMu.Lock()
						utterSeq++
						cSeq := utterSeq
						utterSeq++
						aSeq := utterSeq
						turnMu.Unlock()
						callerNote := "已收到语音输入"
						replyText := scrubIdentityText(seatName, buildOfflineLoopbackReply(callerNote))
						appendMemory("user", callerNote)
						enqueueUtterance(cSeq, 1, nowMS, nowMS, callerNote, "speech", false)
						emitLoopbackUtterance(cSeq, 1, callerNote)
						appendMemory("assistant", replyText)
						enqueueUtterance(aSeq, 0, nowMS, nowMS, replyText, "speech", false)
						emitLoopbackUtterance(aSeq, 0, replyText)
						playOfflineLoopbackPCM(replyText)
					}
				}
			}

			if len(pcm16ForVAD) > 0 && vadStream != nil {
				pcm16Queue = append(pcm16Queue, pcm16ForVAD...)
				ch0DB, aiActive := echoGuard.FarEndState(now)
				for len(pcm16Queue) >= seal.VADNewSamples {
					frame16 := pcm16Queue[:seal.VADNewSamples]
					ev, vErr := vadStream.Push256EchoAware(sessCtx, frame16, ch0DB, aiActive)
					pcm16Queue = pcm16Queue[seal.VADNewSamples:]
					if vErr != nil {
						continue
					}
					if sess := handle.getSession(); sess != nil {
						if ev.EchoSuppressed {
							_ = sess.SendPCM16k(make([]int16, len(frame16)))
						} else {
							_ = sess.SendPCM16k(frame16)
						}
					}
					if ev.EchoSuppressed {
						echoBlocked++
						writeJSON(map[string]any{
							"type":          "vad.echo_suppressed",
							"call_id":       callID,
							"prob":          ev.Prob,
							"near_db":       ev.NearDB,
							"echo_floor_db": ev.EchoFloorDB,
						})
					} else if ev.BargeIn {
						bargeCount++
						cancelOfflineTurn()
						rec := pacer.ResetHardReceipt()
						// Calibrate AI warmMemory and persist barge_truncated utterance by PlayedAudioMS / QueuedTurnMS.
						turnMu.Lock()
						if aiTurnBuf.Len() > 0 {
							truncated := truncateTextByPlayback(aiTurnBuf.String(), rec.PlayedAudioMS, rec.QueuedTurnMS)
							bSeq := aiTurnSeq
							if bSeq == 0 {
								utterSeq++
								bSeq = utterSeq
							}
							bStart := aiTurnStartMS
							aiTurnBuf.Reset()
							aiTurnSeq = 0
							pendingAIKind = ""
							turnMu.Unlock()
							appendMemory("assistant", truncated)
							enqueueUtterance(bSeq, 0, bStart, int(time.Since(callStart).Milliseconds()), truncated, "barge_truncated", true)
						} else {
							turnMu.Unlock()
						}
						if sess := handle.getSession(); sess != nil {
							_ = sess.CancelResponse(rec.RunID, rec.TurnID, rec.PlayedAudioMS)
						}
						if s.cfg.Bridge != nil {
							if cli := s.cfg.Bridge.activeESL(); cli != nil {
								bCtx, cancel := context.WithTimeout(sessCtx, 25*time.Millisecond)
								_ = cli.UUIDBreak(bCtx, callID)
								cancel()
							}
						}
						writeJSON(map[string]any{
							"type":            "vad.barge_in",
							"call_id":         callID,
							"prob":            ev.Prob,
							"near_db":         ev.NearDB,
							"speech_ms":       ev.SpeechMS,
							"played_audio_ms": rec.PlayedAudioMS,
						})
					}
				}
			}

		case 0x1: // Text JSON control / AI downlink / transcript
			var msg mediaWSControl
			if jErr := json.Unmarshal(payload, &msg); jErr != nil {
				continue
			}
			switch msg.Type {
			case "start":
				if msg.SampleRate == 8000 || msg.SampleRate == 16000 {
					uplinkRate = msg.SampleRate
					pcm16OddCarry = pcm16OddCarry[:0]
				}
				writeJSON(map[string]any{
					"type":        "start.ack",
					"call_id":     callID,
					"sample_rate": uplinkRate,
				})

			case "barge_in":
				bargeCount++
				cancelOfflineTurn()
				rec := pacer.ResetHardReceipt()
				turnMu.Lock()
				if aiTurnBuf.Len() > 0 {
					truncated := truncateTextByPlayback(aiTurnBuf.String(), rec.PlayedAudioMS, rec.QueuedTurnMS)
					bSeq := aiTurnSeq
					if bSeq == 0 {
						utterSeq++
						bSeq = utterSeq
					}
					bStart := aiTurnStartMS
					aiTurnBuf.Reset()
					aiTurnSeq = 0
					pendingAIKind = ""
					turnMu.Unlock()
					appendMemory("assistant", truncated)
					enqueueUtterance(bSeq, 0, bStart, int(time.Since(callStart).Milliseconds()), truncated, "barge_truncated", true)
				} else {
					turnMu.Unlock()
				}
				if sess := handle.getSession(); sess != nil {
					_ = sess.CancelResponse(rec.RunID, rec.TurnID, rec.PlayedAudioMS)
				}
				writeJSON(map[string]any{
					"type":            "barge_in",
					"call_id":         callID,
					"played_audio_ms": rec.PlayedAudioMS,
				})

			case "hangup":
				hangupRequested = true
				goto finalize

			case "ai_audio":
				raw, dErr := base64.StdEncoding.DecodeString(msg.PCMB64)
				if dErr != nil || len(raw) < 2 {
					continue
				}
				pcm8k := bytesToPCM16(raw)
				active := true
				if msg.Active != nil {
					active = *msg.Active
				}
				echoGuard.ObserveFarEnd(pcm8k, active, time.Now())
				if wavWriter != nil {
					_ = wavWriter.WriteLeft(pcm8k)
				}
				const chunkBytes = audio.FrameSamples20ms * 2
				turnEpoch := pacer.Epoch()
				for off := 0; off < len(raw); off += chunkBytes {
					if pacer.Epoch() != turnEpoch {
						break
					}
					end := off + chunkBytes
					if end > len(raw) {
						end = len(raw)
					}
					if qErr := enqueuePacerFrame(sessCtx, pacer, raw[off:end], "ai", "turn", "chk", 20, handle.isDisconnected); qErr != nil {
						break
					}
				}

			case "transcript":
				turnMu.Lock()
				utterSeq++
				seq := utterSeq
				turnMu.Unlock()
				ch := msg.Channel
				nowMS := int(time.Since(callStart).Milliseconds())
				textOut := msg.Text
				if ch == 0 {
					textOut = scrubIdentityText(seatName, msg.Text)
				}
				s.emitCallUtteranceMeta(tenantID, callID, seq, ch, textOut, callSpeech.Spec)
				kind := strings.TrimSpace(msg.Kind)
				if kind == "" {
					kind = "speech"
				}
				if ch == 1 {
					if msg.Final {
						appendMemory("user", textOut)
						enqueueUtterance(seq, 1, nowMS, nowMS, textOut, kind, msg.Interrupted)
					}
				} else if msg.Final {
					appendMemory("assistant", textOut)
					enqueueUtterance(seq, 0, nowMS, nowMS, textOut, kind, msg.Interrupted)
				}
				if cg := callGuardPtr.Load(); cg != nil && textOut != "" {
					gres := cg.EvaluatePartial(callID, textOut)
					if gres.FlushTransfer && gres.TopHit != nil {
						guardHits.Add(1)
						handle.markAttention(true)
						setResolution("guard_intercepted")
						if !msg.Final && ch == 1 {
							enqueueUtterance(seq, 1, nowMS, nowMS, textOut, "speech", false)
						}
						handle.ForceDisconnect()
						if s.cfg.Bridge != nil {
							s.cfg.Bridge.emitVoiceState(tenantID, callID, "takeover")
							s.cfg.Bridge.HandleRedlineBrake(sessCtx, tenantID, speech.GuardAlert{
								CallID:     callID,
								Hit:        *gres.TopHit,
								Transcript: textOut,
								FiredAt:    time.Now(),
							})
						}
						writeJSON(map[string]any{
							"type":           "guard.brake",
							"call_id":        callID,
							"matched_code":   gres.TopHit.Code,
							"matched_phrase": gres.TopHit.Phrase,
						})
						continue
					}
				}
				writeJSON(map[string]any{
					"type":    "utterance.ack",
					"call_id": callID,
					"seq":     seq,
				})
				if ch == 1 && msg.Final {
					checkDialectEscalation(textOut, msg.Confidence)
				}
				if isLoopback && msg.Final && strings.TrimSpace(textOut) != "" {
					emitLoopbackUtterance(seq, ch, textOut)
					if ch == 1 && !speechGovernanceBlocked.Load() {
						responder := s.cfg.CascadeResponder
						if responder == nil {
							responder = s.defaultCascadeResponder(tenantID, callSpeech)
						}
						rCtx, rCancel := context.WithTimeout(sessCtx, 5*time.Second)
						reply, rErr := responder(rCtx, textOut)
						rCancel()
						if errors.Is(rErr, llm.ErrNoCredsConfigured) {
							continue
						}
						cleanReply := scrubIdentityText(seatName, strings.TrimSpace(reply))
						if cleanReply == "" {
							cleanReply = scrubIdentityText(seatName, buildOfflineLoopbackReply(textOut))
						}
						if cleanReply != "" {
							turnMu.Lock()
							utterSeq++
							aiSeq := utterSeq
							turnMu.Unlock()
							replyMS := int(time.Since(callStart).Milliseconds())
							appendMemory("assistant", cleanReply)
							enqueueUtterance(aiSeq, 0, replyMS, replyMS, cleanReply, "speech", false)
							emitLoopbackUtterance(aiSeq, 0, cleanReply)
							s.emitCallUtteranceMeta(tenantID, callID, aiSeq, 0, cleanReply, callSpeech.Spec)
							playOfflineLoopbackPCM(cleanReply)
						}
					}
				}
			}
		}
	}

finalize:
	cancelOfflineTurn()
	sessCancel()
	paceCancel()
	handle.ForceDisconnect()

	// Drain async utterance persistence queue under WithoutCancel (15s ceiling).
	closePersist()
	drainCtx, drainCancel := context.WithTimeout(context.WithoutCancel(ctx), 15*time.Second)
	select {
	case <-persistDone:
	case <-drainCtx.Done():
		log.Warn("persistCh drain timed out before hangup finalize")
	}

	flushedSec := 0
	var wavPath, sealHash string
	var sealManifest json.RawMessage
	if wavWriter != nil {
		flushedSec = wavWriter.FlushedSeconds()
		finalPath, sealPath, fErr := wavWriter.Finalize()
		if fErr != nil {
			log.Warn("finalize stream stereo wav failed", slog.Any("err", fErr))
		} else {
			wavPath = finalPath
			if sealPath != "" {
				if rawSeal, rErr := os.ReadFile(sealPath); rErr == nil {
					sealManifest = json.RawMessage(rawSeal)
					var env struct {
						FinalMAC  string `json:"final_mac"`
						ChainHash string `json:"chain_hash"`
					}
					if json.Unmarshal(rawSeal, &env) == nil {
						sealHash = firstNonEmpty(env.FinalMAC, env.ChainHash)
					}
				}
			}
		}
	}

	sealStatus := "unsealed"
	if wavPath != "" && len(sealManifest) > 0 && len(s.cfg.SealSecret) > 0 {
		var env seal.Envelope
		if uErr := json.Unmarshal(sealManifest, &env); uErr == nil {
			if wavBytes, rErr := os.ReadFile(wavPath); rErr == nil {
				if vErr := seal.VerifyWAV(s.cfg.SealSecret, wavBytes, env); vErr == nil {
					sealStatus = "verified"
				} else {
					sealStatus = "verify_failed"
					log.Warn("wav seal verification failed", slog.Any("err", vErr))
				}
			} else {
				sealStatus = "verify_failed"
			}
		} else {
			sealStatus = "verify_failed"
		}
	}

	durSec := flushedSec
	if wallSec := int(time.Since(callStart).Seconds()); wallSec > durSec {
		durSec = wallSec
	}
	resolutionMu.Lock()
	finalRes := callResolution
	resolutionMu.Unlock()
	turnMu.Lock()
	finalOutcomeTag := outcomeTag
	turnMu.Unlock()
	committedMu.Lock()
	uttersSnap := append([]store.Utterance(nil), committedUtters...)
	committedMu.Unlock()

	var extractedFields map[string]any
	if s.cfg.PGStore != nil {
		extractedFields = s.finalizeCallAndExtract(drainCtx, log, tenantID, dbCallID, resolvedEntryID, meta, callSpeech, uttersSnap, callFinalizeMeta{
			DurationSec:  durSec,
			WAVPath:      wavPath,
			SealHash:     sealHash,
			SealManifest: sealManifest,
			Resolution:   finalRes,
			OutcomeTag:   finalOutcomeTag,
			GuardHits:    int(guardHits.Load()),
			AITurns:      int(aiTurns.Load()),
			CustTurns:    int(custTurns.Load()),
		})
	} else if isLoopback || hangupRequested {
		rightUtters := make([]store.Utterance, 0, len(uttersSnap))
		validRightSeq := make(map[int]string, len(uttersSnap))
		for _, u := range uttersSnap {
			if u.Channel == 1 && strings.TrimSpace(u.Text) != "" {
				rightUtters = append(rightUtters, u)
				validRightSeq[u.Seq] = u.Text
			}
		}
		if recData, _ := s.extractRightChannelRecord(drainCtx, tenantID, nil, rightUtters, validRightSeq); len(recData) > 0 {
			_ = json.Unmarshal(recData, &extractedFields)
		}
	}
	if extractedFields == nil {
		extractedFields = map[string]any{}
	}
	if hangupRequested || isLoopback {
		writeJSON(map[string]any{
			"type":        "summary",
			"call_id":     dbCallID,
			"fields":      extractedFields,
			"seal_status": sealStatus,
		})
		if hangupRequested {
			_ = writeFrame(0x8, nil)
		}
	}
	drainCancel()

	log.Info("media ws session closed",
		slog.String("db_call_id", dbCallID),
		slog.Int("flushed_seconds", flushedSec),
		slog.Int("barge_ins", bargeCount),
		slog.Int("echo_suppressed", echoBlocked),
		slog.Int64("ai_turns", aiTurns.Load()),
		slog.Int64("cust_turns", custTurns.Load()),
	)
}

func guardRulesFromStore(rows []store.Guard) []speech.GuardRule {
	var rules []speech.GuardRule
	for _, g := range rows {
		if !g.Enabled {
			continue
		}
		rules = append(rules, speech.GuardRule{
			ID:         g.ID,
			Code:       g.Code,
			Phrases:    append([]string(nil), g.Phrases...),
			Aliases:    append([]string(nil), g.Aliases...),
			Action:     g.Action,
			Reply:      g.Reply,
			TransferTo: g.TransferTo,
			Priority:   50,
			Enabled:    g.Enabled,
		})
	}
	return rules
}

func (s *mediaWSServer) resolveBaseGuard(ctx context.Context, tenantID string) *speech.GuardEngine {
	base := s.cfg.Guard
	if s.cfg.PGStore != nil && strings.TrimSpace(tenantID) != "" {
		if rows, err := s.cfg.PGStore.ListGuards(ctx, tenantID); err == nil {
			if rules := guardRulesFromStore(rows); len(rules) > 0 {
				eng := speech.NewGuardEngine(nil)
				if eng.Reload(rules) == nil {
					return eng
				}
			}
		}
	}
	return base
}

func mergeDynamicGuardRules(base *speech.GuardEngine, phrases []string) *speech.GuardEngine {
	var rules []speech.GuardRule
	if base != nil {
		rules = append(rules, base.Rules()...)
	}
	if len(phrases) > 0 {
		rules = append(rules, speech.GuardRule{
			ID:       "dynamic_profile_guard",
			Code:     "dynamic_redline",
			Phrases:  append([]string(nil), phrases...),
			Action:   "flush_transfer",
			Priority: 100,
			Enabled:  true,
		})
	}
	if len(rules) == 0 {
		return base
	}
	eng := speech.NewGuardEngine(nil)
	if err := eng.Reload(rules); err != nil {
		return base
	}
	return eng
}

func enqueuePacerFrame(
	ctx context.Context,
	pacer *audio.Pacer,
	frame []byte,
	runID, turnID, chunkID string,
	durMS int64,
	isDisconnected func() bool,
) error {
	if pacer == nil {
		return nil
	}
	for {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		if isDisconnected != nil && isDisconnected() {
			return nil
		}
		epoch := pacer.Epoch()
		err := pacer.EnqueueTagged(frame, runID, turnID, chunkID, durMS)
		if err == nil {
			return nil
		}
		if !errors.Is(err, audio.ErrPacerBackpressure) {
			return err
		}
		if pacer.Epoch() != epoch {
			return nil
		}
		timer := time.NewTimer(20 * time.Millisecond)
		select {
		case <-ctx.Done():
			timer.Stop()
			return ctx.Err()
		case <-timer.C:
		}
		if pacer.Epoch() != epoch {
			return nil
		}
	}
}

func driverToVoiceEngine(driverKind string) string {
	switch strings.ToLower(strings.TrimSpace(driverKind)) {
	case speech.DriverMOSSLive, speech.EngineMOSSCloud:
		return speech.EngineMOSSCloud
	case speech.DriverDoubaoRT, speech.EngineDoubaoCloud:
		return speech.EngineDoubaoCloud
	case speech.DriverBailianRT, speech.EngineBailianCloud:
		return speech.EngineBailianCloud
	case speech.DriverLocalCascade:
		return speech.DriverLocalCascade
	default:
		return ""
	}
}

func (s *mediaWSServer) isOnPrem() bool {
	return strings.EqualFold(s.cfg.Edition, string(tenant.ModeOnPrem)) ||
		strings.EqualFold(strings.TrimSpace(os.Getenv("TONE_NET_MODE")), string(tenant.ModeOnPrem))
}

func hasResolvedTTS(c speech.ResolvedTTSClients) bool {
	return c.Cosy != nil || c.Qwen3 != nil || c.MOSS != nil || c.Ming != nil || c.VoxCPM != nil || c.OpenAITTS != nil || c.MiniMax != nil
}

func (s *mediaWSServer) resolveCallVoice(ctx context.Context, tenantID string, sp callSpeechProfile, taskVoiceID, targetEngine string, cloudTTSReady, isOnPrem bool) speech.ResolvedCallVoice {
	routeVoiceID := strings.TrimSpace(sp.RouteVoiceID)
	speechVoiceID := strings.TrimSpace(sp.SpeechCfgVoiceID)
	if routeVoiceID == "" && speechVoiceID == "" {
		routeVoiceID = strings.TrimSpace(sp.VoiceID)
	}
	in := speech.VoiceResolveInput{
		TenantID:         tenantID,
		RouteVoiceID:     routeVoiceID,
		TaskVoiceID:      strings.TrimSpace(taskVoiceID),
		SpeechCfgVoiceID: speechVoiceID,
		TargetEngine:     targetEngine,
		CloudTTSReady:    cloudTTSReady,
		OnPrem:           isOnPrem,
	}
	if s.voiceResolver == nil {
		return speech.NewVoiceResolver(nil, nil).ResolveCallVoice(ctx, in)
	}
	return s.voiceResolver.ResolveCallVoice(ctx, in)
}

func (s *mediaWSServer) buildLiveCandidates(ctx context.Context, tenantID, callID, excludeProvider, taskVoiceID string, sp callSpeechProfile) (context.Context, []speech.LiveConfig, api.SlotLease, *api.LiveProfile) {
	callCtx := ctx
	responder := s.cfg.CascadeResponder
	if responder == nil {
		responder = s.defaultCascadeResponder(tenantID, sp)
	}
	strictCascade := s.cfg.StrictCascade || sp.StrictCascade
	isOnPrem := s.isOnPrem()
	var ttsClients speech.ResolvedTTSClients
	var hasDynamicTTS bool
	if s.cfg.SpeechRouter != nil {
		if resolvedClients, err := s.cfg.SpeechRouter.ResolveTTSClients(ctx, tenantID, ""); err == nil && hasResolvedTTS(resolvedClients) {
			ttsClients = resolvedClients
			hasDynamicTTS = true
			callCtx = speech.WithTTSClients(callCtx, ttsClients)
		}
	}
	cloudTTSReady := !isOnPrem && ttsClients.MiniMax != nil
	localVoice := s.resolveCallVoice(callCtx, tenantID, sp, taskVoiceID, speech.DriverLocalCascade, cloudTTSReady, isOnPrem)
	localCfg := speech.LiveConfig{
		CallID:        callID,
		TenantID:      tenantID,
		DriverKind:    speech.DriverLocalCascade,
		VoiceID:       firstNonEmpty(localVoice.VoiceID, localVoice.SpeakerRef, "Serena"),
		SystemPrompt:  []byte(composeCallSystemPrompt(sp)),
		StrictCascade: strictCascade,
		Tools:         speech.DefaultVoiceTools(),
		Responder:     responder,
	}
	applySpecToLiveConfig(&localCfg, sp.Spec)
	if s.cfg.Bridge != nil {
		localCfg.ASR = s.cfg.Bridge.asr
		if !hasDynamicTTS {
			localCfg.TTS = s.cfg.Bridge.tts
		}
	}
	if hasDynamicTTS {
		localCfg.TTS = ttsClients.Cosy
	}
	if isOnPrem || strictCascade {
		return callCtx, []speech.LiveConfig{localCfg}, api.SlotLease{}, nil
	}

	var preferred []string
	for _, tier := range api.DefaultProviderTiers() {
		if tier.Kind != excludeProvider {
			preferred = append(preferred, tier.Kind)
		}
	}
	var lease api.SlotLease
	var providerHint string
	if s.cfg.VoicePool != nil {
		if acq, err := s.cfg.VoicePool.AcquireSlot(ctx, tenantID, callID, api.DefaultVoiceSlotTTL, preferred...); err == nil {
			lease = acq
			providerHint = acq.Provider
		}
	}

	if s.cfg.VoiceDispatch != nil && providerHint != speech.DriverLocalCascade {
		if prof, err := s.cfg.VoiceDispatch.Dispatch(ctx, tenantID, callID, s.cfg.DispatchToken, providerHint); err == nil && prof != nil {
			if prof.StrictCascade {
				localCfg.StrictCascade = true
				return callCtx, []speech.LiveConfig{localCfg}, lease, prof
			}
			tools := speech.DefaultVoiceTools()
			if len(prof.Tools) > 0 {
				var custom []speech.LiveToolDef
				for _, m := range prof.Tools {
					name, _ := m["name"].(string)
					if name == speech.ToolRunTask || name == speech.ToolTaskStatus {
						desc, _ := m["description"].(string)
						params, _ := m["parameters"].(map[string]any)
						custom = append(custom, speech.LiveToolDef{Name: name, Description: desc, Parameters: params})
					}
				}
				if len(custom) > 0 {
					tools = custom
				}
			}
			cloudVoiceID := strings.TrimSpace(prof.VoiceID)
			cloudModel := strings.TrimSpace(prof.Model)
			if cloudVoiceID == "" || strings.HasPrefix(cloudVoiceID, "vc_") {
				cloudVoice := s.resolveCallVoice(callCtx, tenantID, sp, taskVoiceID, driverToVoiceEngine(prof.DriverKind), false, isOnPrem)
				if strings.TrimSpace(cloudVoice.SpeakerRef) != "" {
					cloudVoiceID = cloudVoice.SpeakerRef
				}
				if cloudVoice.Mode == "cloud" && cloudModel == "" && strings.TrimSpace(cloudVoice.TargetModel) != "" {
					cloudModel = cloudVoice.TargetModel
				}
			}
			cloudPrompt := append([]byte(nil), prof.SystemPrompt...)
			if len(cloudPrompt) == 0 {
				cloudPrompt = []byte(composeCallSystemPrompt(sp))
			} else if ctxBlock := strings.TrimSpace(speech.FormatContextBlock(sp.Context)); ctxBlock != "" {
				rendered := speech.RenderTemplate(string(cloudPrompt), sp.Context)
				cloudPrompt = []byte(rendered + "\n" + ctxBlock)
			}
			cloudCfg := speech.LiveConfig{
				CallID:         callID,
				TenantID:       tenantID,
				DriverKind:     prof.DriverKind,
				EndpointURL:    prof.EndpointURL,
				Model:          cloudModel,
				VoiceID:        cloudVoiceID,
				Scenario:       prof.Scenario,
				ReplyLanguage:  firstNonEmpty(sp.Spec.ReplyLanguage, prof.ReplyLanguage),
				IdleTimeoutSec: prof.IdleTimeoutSec,
				DeliveryLeadMS: prof.DeliveryLeadMS,
				StrictCascade:  prof.StrictCascade,
				EphemeralAuth:  append([]byte(nil), prof.EphemeralAuth...),
				SystemPrompt:   cloudPrompt,
				Tools:          tools,
			}
			applySpecToLiveConfig(&cloudCfg, sp.Spec)
			return callCtx, []speech.LiveConfig{cloudCfg, localCfg}, lease, prof
		}
	}
	return callCtx, []speech.LiveConfig{localCfg}, lease, nil
}

func composeCallSystemPrompt(sp callSpeechProfile) string {
	if rp := strings.TrimSpace(sp.RolePrompt); rp != "" {
		return rp
	}
	var parts []string
	if p := strings.TrimSpace(speech.RenderTemplate(sp.SystemPrompt, sp.Context)); p != "" {
		parts = append(parts, p)
	}
	if obj := strings.TrimSpace(sp.Objective); obj != "" {
		parts = append(parts, "业务目标："+obj)
	}
	if ctxBlock := strings.TrimSpace(speech.FormatContextBlock(sp.Context)); ctxBlock != "" {
		parts = append(parts, ctxBlock)
	}
	return strings.Join(parts, "\n")
}

func buildCallContext(meta mediaSessionMeta, ent *store.Entry, callMeta json.RawMessage, latestBrief *store.Brief) speech.CallContext {
	cc := speech.CallContext{
		Direction:  meta.Direction,
		CustomerID: strings.TrimSpace(meta.EntryID),
	}
	if strings.EqualFold(meta.Direction, "outbound") {
		cc.Phone = strings.TrimSpace(meta.Callee)
	} else {
		cc.Phone = strings.TrimSpace(meta.Caller)
	}
	if ent != nil {
		cc.CustomerID = firstNonEmpty(ent.ID, cc.CustomerID)
		cc.CustomerName = speech.CleanCustomerName(ent.Name)
		cc.Phone = firstNonEmpty(ent.Phone, cc.Phone)
		cc.Tags = strings.TrimSpace(ent.Tags)
		cc.EntryNote = extractEntryNote(ent.Attrs)
	}
	if len(callMeta) > 0 {
		var raw map[string]any
		if json.Unmarshal(callMeta, &raw) == nil && len(raw) > 0 {
			if varsRaw, ok := raw["variables"].(map[string]any); ok && len(varsRaw) > 0 {
				cc.Variables = make(map[string]string, len(varsRaw))
				for k, v := range varsRaw {
					if v == nil {
						continue
					}
					if sv := strings.TrimSpace(fmt.Sprint(v)); sv != "" {
						cc.Variables[strings.TrimSpace(k)] = sv
					}
				}
			}
			if reason, ok := raw["callback_reason"].(string); ok && strings.TrimSpace(reason) != "" {
				cc.CallbackReason = strings.TrimSpace(reason)
			}
			if cc.CallbackReason == "" && cc.Variables != nil {
				cc.CallbackReason = strings.TrimSpace(cc.Variables["callback_reason"])
			}
			if cc.CustomerName == "" {
				for _, key := range []string{"customer_name", "target_name", "name"} {
					if s, ok := raw[key].(string); ok {
						if clean := speech.CleanCustomerName(s); clean != "" {
							cc.CustomerName = clean
							break
						}
					}
				}
			}
			if cc.CustomerName == "" && cc.Variables != nil {
				for _, key := range []string{"customer_name", "name"} {
					if clean := speech.CleanCustomerName(cc.Variables[key]); clean != "" {
						cc.CustomerName = clean
						break
					}
				}
			}
		}
	}
	if latestBrief != nil {
		cc.LatestBrief = firstNonEmpty(latestBrief.LatestNote, latestBrief.Summary)
	}
	return cc
}

func applyCallContext(sp *callSpeechProfile, cc speech.CallContext) {
	if sp == nil {
		return
	}
	sp.Context = cc
	sp.Greeting = speech.RenderTemplate(sp.Greeting, cc)
	sp.SystemPrompt = speech.RenderTemplate(sp.SystemPrompt, cc)
}

func extractEntryNote(attrs json.RawMessage) string {
	if len(attrs) == 0 {
		return ""
	}
	var m map[string]any
	if json.Unmarshal(attrs, &m) != nil {
		return ""
	}
	for _, key := range []string{"note", "notes", "remark", "memo"} {
		if v, ok := m[key].(string); ok && strings.TrimSpace(v) != "" {
			return strings.TrimSpace(v)
		}
	}
	return ""
}

func (s *mediaWSServer) resolveCallSpeechProfile(ctx context.Context, tenantID string, meta mediaSessionMeta) callSpeechProfile {
	out := callSpeechProfile{AutoExtract: true}
	if s.cfg.PGStore == nil || strings.TrimSpace(tenantID) == "" {
		return out
	}
	rCtx, cancel := context.WithTimeout(ctx, 2*time.Second)
	defer cancel()

	applyRoute := func(rt store.Route) string {
		out.RouteID = rt.ID
		out.DeptID = strings.TrimSpace(rt.DeptID)
		out.TrunkID = strings.TrimSpace(rt.TrunkID)
		out.SchemaID = rt.SchemaID
		out.AutoExtract = rt.AutoExtract
		out.GroupID = rt.GroupID
		out.RouteGroupID = strings.TrimSpace(rt.GroupID)
		out.RouteKBID = strings.TrimSpace(rt.KBID)
		if strings.TrimSpace(rt.VoiceID) != "" {
			out.RouteVoiceID = strings.TrimSpace(rt.VoiceID)
			out.VoiceID = out.RouteVoiceID
		}
		if strings.TrimSpace(rt.Greeting) != "" {
			out.Greeting = rt.Greeting
			out.RouteGreeting = rt.Greeting
		}
		if strings.TrimSpace(rt.SystemPrompt) != "" {
			out.SystemPrompt = rt.SystemPrompt
			out.RoutePrompt = rt.SystemPrompt
		}
		if strings.TrimSpace(rt.SoothingText) != "" {
			out.SoothingText = rt.SoothingText
		}
		if strings.TrimSpace(rt.KBID) != "" {
			for _, k := range strings.Split(rt.KBID, ",") {
				if tk := strings.TrimSpace(k); tk != "" {
					out.KBIDs = append(out.KBIDs, tk)
				}
			}
		}
		return rt.SpeechID
	}

	var speechID string
	if rid := strings.TrimSpace(meta.RouteID); rid != "" {
		if rt, err := s.cfg.PGStore.GetRoute(rCtx, tenantID, rid); err == nil {
			speechID = applyRoute(rt)
		}
	} else if routes, err := s.cfg.PGStore.ListRoutesRich(rCtx, tenantID); err == nil && len(routes) > 0 {
		targetNum := normalizePhoneNumber(meta.Callee)
		if strings.EqualFold(meta.Direction, "outbound") {
			targetNum = normalizePhoneNumber(meta.Caller)
		}
		var matched *store.Route
		var fallback *store.Route
		for i := range routes {
			rt := &routes[i]
			if !rt.Enabled {
				continue
			}
			if fallback == nil {
				fallback = rt
			}
			normDID := normalizePhoneNumber(rt.DID)
			if targetNum != "" && normDID != "" && (normDID == targetNum || strings.HasSuffix(targetNum, normDID) || strings.HasSuffix(normDID, targetNum)) {
				matched = rt
				break
			}
		}
		if matched == nil && (strings.EqualFold(meta.Direction, "loopback_test") || len(routes) == 1) {
			matched = fallback
		}
		if matched != nil {
			speechID = applyRoute(*matched)
		}
	}

	if cfg, err := s.cfg.PGStore.GetSpeechCfg(rCtx, tenantID, speechID); err == nil {
		out.TenantPrompt = cfg.SystemPrompt
		out.TenantGreeting = cfg.Greeting
		out.TenantSpeed = cfg.Speed
		out.TenantHotwords = append([]string(nil), cfg.Hotwords...)
		if strings.TrimSpace(cfg.VoiceID) != "" {
			out.SpeechCfgVoiceID = strings.TrimSpace(cfg.VoiceID)
			if out.VoiceID == "" {
				out.VoiceID = out.SpeechCfgVoiceID
			}
		}
		if out.SystemPrompt == "" {
			out.SystemPrompt = cfg.SystemPrompt
		}
		if out.Greeting == "" {
			out.Greeting = cfg.Greeting
		}
		if out.SoothingText == "" {
			out.SoothingText = cfg.SoothingText
		}
		if out.Objective == "" {
			out.Objective = cfg.Objective
		}
		if cfg.StrictCascade {
			out.StrictCascade = true
		}
	}
	return out
}

func (s *mediaWSServer) loadVoiceMeta(ctx context.Context, tenantID, voiceID string) map[string]any {
	vid := strings.TrimSpace(voiceID)
	if s.cfg.PGStore == nil || strings.TrimSpace(tenantID) == "" || vid == "" {
		return nil
	}
	v, err := s.cfg.PGStore.GetVoice(ctx, tenantID, vid)
	if err != nil || len(v.Meta) == 0 {
		return nil
	}
	var m map[string]any
	if json.Unmarshal(v.Meta, &m) != nil {
		return nil
	}
	return m
}

func (s *mediaWSServer) loadCallSessionSpec(
	ctx context.Context,
	tenantID string,
	meta mediaSessionMeta,
	sp *callSpeechProfile,
	ent *store.Entry,
	trackedDeptID string,
) {
	if sp == nil {
		return
	}
	var ten store.Tenant
	var dpt store.Dept
	if s.cfg.PGStore != nil && strings.TrimSpace(tenantID) != "" {
		if tRow, tErr := s.cfg.PGStore.GetTenant(ctx, tenantID); tErr == nil {
			ten = tRow
		}
		deptKey := firstNonEmpty(meta.DeptID, sp.DeptID, trackedDeptID)
		if deptKey != "" {
			if dRow, dErr := s.cfg.PGStore.GetDept(ctx, tenantID, deptKey); dErr == nil {
				dpt = dRow
			}
		}
		if dpt.ID == "" {
			if defDept, dErr := s.cfg.PGStore.EnsureDefaultDept(ctx, tenantID); dErr == nil {
				dpt = defDept
			}
		}
	}

	entryVoiceID := ""
	if ent != nil {
		entryVoiceID = strings.TrimSpace(ent.VoiceID)
	}
	callVoiceID := firstNonEmpty(meta.VoiceID, entryVoiceID)
	spec := speech.LoadSessionSpec(speech.SessionSpecInput{
		Tenant: speech.TenantLayer{
			OrgName:     ten.Name,
			BasePrompt:  sp.TenantPrompt,
			GreetingTpl: sp.TenantGreeting,
			VoiceID:     sp.SpeechCfgVoiceID,
			VoiceMeta:   s.loadVoiceMeta(ctx, tenantID, sp.SpeechCfgVoiceID),
			TTSSpeed:    sp.TenantSpeed,
			Hotwords:    sp.TenantHotwords,
			GroupID:     ten.GroupID,
		},
		Dept: speech.DeptLayer{
			DeptID:      dpt.ID,
			DeptName:    dpt.Name,
			SeatName:    dpt.SeatName,
			SeatRole:    dpt.SeatRole,
			Persona:     dpt.Persona,
			GreetingTpl: dpt.Greeting,
			DialectMode: dpt.DialectMode,
			Hotwords:    dpt.Hotwords,
			VoiceID:     dpt.VoiceID,
			VoiceMeta:   s.loadVoiceMeta(ctx, tenantID, dpt.VoiceID),
			AmbientKind: dpt.AmbientKind,
			AmbientDB:   dpt.AmbientDB,
			KBID:        dpt.KBID,
			GroupID:     dpt.GroupID,
			IMPolicy:    dpt.IMPolicy,
		},
		Route: speech.RouteLayer{
			BasePrompt:  sp.RoutePrompt,
			GreetingTpl: sp.RouteGreeting,
			VoiceID:     sp.RouteVoiceID,
			VoiceMeta:   s.loadVoiceMeta(ctx, tenantID, sp.RouteVoiceID),
			KBID:        sp.RouteKBID,
			GroupID:     sp.RouteGroupID,
		},
		Call: speech.CallLayer{
			Direction:    meta.Direction,
			CustomerID:   sp.Context.CustomerID,
			CustomerName: sp.Context.CustomerName,
			Phone:        sp.Context.Phone,
			Tags:         sp.Context.Tags,
			EntryNote:    sp.Context.EntryNote,
			HistoryBrief: sp.Context.LatestBrief,
			CallPurpose:  firstNonEmpty(sp.Context.CallbackReason, sp.Objective),
			Variables:    sp.Context.Variables,
			EntryVoiceID: entryVoiceID,
			MetaVoiceID:  meta.VoiceID,
			VoiceMeta:    s.loadVoiceMeta(ctx, tenantID, callVoiceID),
		},
	})

	sp.Dept = dpt
	sp.DeptID = firstNonEmpty(spec.DeptID, sp.DeptID)
	sp.Spec = spec
	sp.RolePrompt = speech.CompileRolePrompt(spec)
	if strings.TrimSpace(spec.GreetingTpl) != "" || !strings.EqualFold(meta.Direction, "loopback_test") {
		sp.Greeting = speech.RenderTurn0Greeting(spec.GreetingTpl, spec)
	}
	if spec.VoiceID != "" {
		sp.VoiceID = spec.VoiceID
	}
	if spec.GroupID != "" {
		sp.GroupID = spec.GroupID
	}
	if spec.KBID != "" {
		seen := make(map[string]struct{}, 4)
		var kbIDs []string
		for _, k := range strings.Split(spec.KBID, ",") {
			if tk := strings.TrimSpace(k); tk != "" {
				if _, dup := seen[tk]; !dup {
					seen[tk] = struct{}{}
					kbIDs = append(kbIDs, tk)
				}
			}
		}
		if len(kbIDs) > 0 {
			sp.KBIDs = kbIDs
		}
	}
}

func (s *mediaWSServer) resolveInboundTrunkQuota(ctx context.Context, tenantID, trunkID string) (string, int) {
	tid := strings.TrimSpace(trunkID)
	if s.cfg.PGStore == nil || strings.TrimSpace(tenantID) == "" {
		return tid, 0
	}
	if tid != "" {
		if tr, err := s.cfg.PGStore.GetTrunk(ctx, tenantID, tid); err == nil {
			return tr.ID, tr.MaxLines
		}
		return tid, 0
	}
	trunks, err := s.cfg.PGStore.ListTrunks(ctx, tenantID)
	if err != nil {
		return "", 0
	}
	for _, tr := range trunks {
		if tr.Enabled {
			return tr.ID, tr.MaxLines
		}
	}
	return "", 0
}

type callFinalizeMeta struct {
	DurationSec  int
	WAVPath      string
	SealHash     string
	SealManifest json.RawMessage
	Resolution   string
	OutcomeTag   string
	GuardHits    int
	AITurns      int
	CustTurns    int
}

func (s *mediaWSServer) finalizeCallAndExtract(
	ctx context.Context,
	log *slog.Logger,
	tenantID, dbCallID, entryID string,
	meta mediaSessionMeta,
	sp callSpeechProfile,
	utters []store.Utterance,
	fm callFinalizeMeta,
) map[string]any {
	summary := buildCallSummary(utters, fm.Resolution)
	endedAt := time.Now().UTC()

	// Transaction 1: Finalize calls row (isolated from brief/record extraction).
	if _, err := s.cfg.PGStore.FinalizeCall(ctx, tenantID, dbCallID, store.CallFinalizeInput{
		Status:       "completed",
		EndedAt:      &endedAt,
		DurationSec:  fm.DurationSec,
		WAVPath:      fm.WAVPath,
		SealHash:     fm.SealHash,
		SealManifest: fm.SealManifest,
		Resolution:   fm.Resolution,
		GuardHits:    fm.GuardHits,
		AITurns:      fm.AITurns,
		CustTurns:    fm.CustTurns,
		Summary:      summary,
	}); err != nil {
		log.Warn("finalize call row failed", slog.String("db_call_id", dbCallID), slog.Any("err", err))
	}

	// Collect committed right-channel (channel=1) utterances for 3-layer check_record_evidence() gate.
	rightUtters := make([]store.Utterance, 0, len(utters))
	rightTexts := make([]string, 0, len(utters))
	validRightSeq := make(map[int]string, len(utters))
	for _, u := range utters {
		if u.Channel == 1 && strings.TrimSpace(u.Text) != "" {
			rightUtters = append(rightUtters, u)
			rightTexts = append(rightTexts, strings.TrimSpace(u.Text))
			validRightSeq[u.Seq] = u.Text
		}
	}

	// Transaction 2: Auto-extract structured right-channel evidence record (3-layer schemas.spec safety gate).
	var savedRecordID string
	var extractedFields map[string]any
	if len(rightUtters) > 0 && sp.AutoExtract {
		var schemaSpec json.RawMessage
		if strings.TrimSpace(sp.SchemaID) != "" {
			if schemas, sErr := s.cfg.PGStore.ListSchemas(ctx, tenantID); sErr == nil {
				for _, sc := range schemas {
					if sc.ID == sp.SchemaID || sc.Code == sp.SchemaID {
						schemaSpec = sc.Spec
						break
					}
				}
			}
		}
		recData, evItems := s.extractRightChannelRecord(ctx, tenantID, schemaSpec, rightUtters, validRightSeq)
		if len(recData) > 0 {
			_ = json.Unmarshal(recData, &extractedFields)
		}
		if len(evItems) > 0 && len(recData) > 0 && strings.TrimSpace(sp.SchemaID) != "" {
			recID := fmt.Sprintf("rec_%s_%d", sanitizeCode(dbCallID), recordIDSeq.Add(1))
			if saved, rErr := s.cfg.PGStore.UpsertRecord(ctx, tenantID, store.Record{
				ID:       recID,
				CallID:   dbCallID,
				SchemaID: sp.SchemaID,
				EntryID:  entryID,
				Data:     recData,
				Evidence: evItems,
				Status:   "new",
				Intent:   inferCallIntent(rightUtters),
			}); rErr != nil {
				log.Warn("auto-extract right-channel record skipped", slog.String("db_call_id", dbCallID), slog.Any("err", rErr))
			} else {
				savedRecordID = saved.ID
			}
		}
	}

	// Real name auto-upgrade from right-channel evidence (never overwrites human-entered names).
	customerPhone := meta.Caller
	fallbackPrefix := "来电客户"
	if strings.EqualFold(meta.Direction, "outbound") {
		customerPhone = meta.Callee
		fallbackPrefix = "外呼客户"
	}
	resolvedPhone := firstNonEmpty(customerPhone, sp.Context.Phone)
	if !strings.EqualFold(meta.Direction, "loopback_test") && strings.TrimSpace(entryID) == "" && strings.TrimSpace(resolvedPhone) != "" {
		if ent, _, eErr := s.cfg.PGStore.EnsureEntryByPhone(ctx, tenantID, resolvedPhone, fallbackPrefix); eErr == nil {
			entryID = ent.ID
		} else {
			log.Warn("ensure entry during finalize failed", slog.String("db_call_id", dbCallID), slog.Any("err", eErr))
		}
	}

	customerName := speech.CleanCustomerName(sp.Context.CustomerName)
	if extractedName := extractCustomerNameFromEvidence(extractedFields, rightUtters); extractedName != "" {
		if strings.TrimSpace(entryID) != "" {
			if upgraded, uErr := s.cfg.PGStore.UpgradeEntryName(ctx, tenantID, entryID, extractedName); uErr != nil {
				log.Warn("upgrade entry name failed", slog.String("entry_id", entryID), slog.Any("err", uErr))
			} else if upgraded {
				customerName = extractedName
			}
		}
		if customerName == "" {
			customerName = extractedName
		}
	}

	// Post-call automatic customer tagging (Global ∪ CallDept defs, LLM + deterministic fallback + reachability signals).
	var (
		tagRes        store.TagApplyResult
		replacedNames []string
	)
	if !strings.EqualFold(meta.Direction, "loopback_test") && strings.TrimSpace(entryID) != "" {
		tagRes, replacedNames = s.applyPostCallAutoTags(ctx, log, tenantID, dbCallID, entryID, meta, sp, rightUtters, fm)
	}

	// Spoken callback auto-scheduling from right-channel utterances (quiet-hours aware).
	loc := loadCallLocation(sp.Timezone)
	quietHours := s.resolveCallQuietHours(ctx, tenantID, meta.TrunkID)
	remindAt, cbReason, cbMatched := speech.ParseCallbackTime(endedAt, loc, quietHours, rightTexts)
	var autoScheduledAt string

	// Transaction 3: Create follow-up brief (isolated from FinalizeCall & UpsertRecord).
	var savedBriefID string
	briefLevel := "normal"
	if len(rightUtters) > 0 || fm.GuardHits > 0 || fm.Resolution != "ai_auto" || cbMatched || fm.OutcomeTag != "" || len(tagRes.AddedTags) > 0 || tagRes.ShouldEscalateIM {
		if fm.GuardHits > 0 || fm.Resolution == "guard_intercepted" {
			briefLevel = "urgent"
		}
		title := "通话跟进简报"
		if customerName != "" {
			title = fmt.Sprintf("通话跟进 (%s)", customerName)
		} else if resolvedPhone != "" {
			title = fmt.Sprintf("通话跟进 (%s)", resolvedPhone)
		}
		tags := []string{fm.Resolution}
		if fm.GuardHits > 0 {
			tags = append(tags, "guard_hit")
		}
		if fm.OutcomeTag != "" {
			tags = append(tags, fm.OutcomeTag)
		}
		briefStatus := "open"
		briefSummary := summary
		briefNote := ""
		var briefRemindAt *time.Time
		autoCallback := false
		if cbMatched {
			briefStatus = "scheduled"
			tCopy := remindAt
			briefRemindAt = &tCopy
			autoCallback = true
			autoScheduledAt = remindAt.UTC().Format(time.RFC3339)
			tags = append(tags, "auto_callback")
			if cbReason != "" {
				briefNote = "客户口头约定回访：" + cbReason
				briefSummary = summary + "；约定回访：" + cbReason
			}
		}
		tags = mergeUniqueTagStrings(tags, tagRes.CurrentTags)
		if savedBrief, bErr := s.cfg.PGStore.CreateBrief(ctx, tenantID, store.Brief{
			CallID:       dbCallID,
			EntryID:      entryID,
			RecordID:     savedRecordID,
			DeptID:       sp.Spec.DeptID,
			Kind:         "postcall",
			Title:        title,
			Summary:      briefSummary,
			Level:        briefLevel,
			Status:       briefStatus,
			OutcomeTag:   fm.OutcomeTag,
			LatestNote:   briefNote,
			RemindAt:     briefRemindAt,
			AutoCallback: autoCallback,
			Tags:         tags,
			GroupID:      firstNonEmpty(sp.Spec.GroupID, sp.GroupID, s.cfg.DefaultGroupID),
		}); bErr != nil {
			log.Warn("create post-hangup brief failed", slog.String("db_call_id", dbCallID), slog.Any("err", bErr))
		} else {
			savedBriefID = savedBrief.ID
		}
	}

	// Transaction 4: Enqueue structured call_completed outbox event to wake ds-bot collaboration group.
	if !strings.EqualFold(meta.Direction, "loopback_test") {
		groupID := firstNonEmpty(sp.Spec.GroupID, sp.GroupID, s.cfg.DefaultGroupID)
		ev := outbox.CallCompletedEvent{
			CallID:          dbCallID,
			EntryID:         entryID,
			BriefID:         savedBriefID,
			RecordID:        savedRecordID,
			BatchID:         meta.BatchID,
			Direction:       meta.Direction,
			Phone:           resolvedPhone,
			CustomerName:    customerName,
			DurationSec:     fm.DurationSec,
			Resolution:      fm.Resolution,
			Summary:         summary,
			Transcript:      strings.Join(rightTexts, "\n"),
			Fields:          extractedFields,
			AutoScheduledAt: autoScheduledAt,
			GroupID:         groupID,
			CurrentTags:     tagRes.CurrentTags,
			AddedTags:       tagRes.AddedTags,
			ReplacedTags:    replacedNames,
			CandidateTags:   tagRes.CandidateTags,
		}
		if payloadJSON, mErr := json.Marshal(ev); mErr == nil {
			if eErr := s.cfg.PGStore.EnqueueCallCompleted(ctx, tenantID, dbCallID, payloadJSON); eErr != nil {
				log.Warn("enqueue call_completed failed", slog.String("db_call_id", dbCallID), slog.Any("err", eErr))
			}
		}

		// Transaction 5: Evaluate IM escalation policy and enqueue call_escalate action card when triggered.
		escIn := outbox.EscalationInput{
			IMPolicy:        sp.Spec.IMPolicy,
			GuardHits:       fm.GuardHits,
			Resolution:      fm.Resolution,
			BriefLevel:      briefLevel,
			OutcomeTag:      fm.OutcomeTag,
			NeedsDecision:   cbMatched || (briefLevel == "warn" && fm.OutcomeTag != speech.DialectUnclearOutcomeTag),
			HighValueRecord: savedRecordID != "" && inferCallIntent(rightUtters) == "high",
			TagEscalated:    tagRes.ShouldEscalateIM,
			Direction:       meta.Direction,
			DurationSec:     fm.DurationSec,
		}
		if shouldEsc, triggerKind := outbox.ShouldEscalateToIM(escIn); shouldEsc {
			escEv := outbox.EscalationEvent{
				CallID:        dbCallID,
				BriefID:       savedBriefID,
				DeptID:        sp.Spec.DeptID,
				DeptName:      sp.Spec.DeptName,
				SeatName:      sp.Spec.SeatName,
				GroupID:       groupID,
				CustomerName:  customerName,
				Phone:         resolvedPhone,
				Direction:     meta.Direction,
				Purpose:       sp.Spec.CallPurpose,
				Reason:        fm.OutcomeTag,
				TriggerKind:   triggerKind,
				Summary:       summary,
				Transcript:    strings.Join(rightTexts, "\n"),
				Fields:        extractedFields,
				CurrentTags:   tagRes.CurrentTags,
				AddedTags:     tagRes.AddedTags,
				ReplacedTags:  replacedNames,
				CandidateTags: tagRes.CandidateTags,
			}
			if rawEsc, mErr := json.Marshal(escEv); mErr == nil {
				if _, qErr := s.cfg.PGStore.EnqueueOutbox(ctx, tenantID, store.OutboxItem{
					Topic:    outbox.TopicCallEscalate,
					GroupID:  groupID,
					DedupKey: "im_esc:" + dbCallID,
					Payload:  rawEsc,
				}); qErr != nil {
					log.Warn("enqueue call_escalate failed", slog.String("db_call_id", dbCallID), slog.Any("err", qErr))
				}
			}
		}
	}
	return extractedFields
}

func (s *mediaWSServer) applyPostCallAutoTags(
	ctx context.Context,
	log *slog.Logger,
	tenantID, dbCallID, entryID string,
	meta mediaSessionMeta,
	sp callSpeechProfile,
	rightUtters []store.Utterance,
	fm callFinalizeMeta,
) (store.TagApplyResult, []string) {
	if s.cfg.PGStore == nil || strings.TrimSpace(entryID) == "" {
		return store.TagApplyResult{}, nil
	}
	entry, err := s.cfg.PGStore.GetEntry(ctx, tenantID, entryID)
	if err != nil {
		log.Warn("load entry for auto-tagging failed", slog.String("entry_id", entryID), slog.Any("err", err))
		return store.TagApplyResult{}, nil
	}
	if _, seedErr := s.cfg.PGStore.EnsureDefaultTags(ctx, tenantID); seedErr != nil {
		log.Warn("ensure default tags failed", slog.String("tenant_id", tenantID), slog.Any("err", seedErr))
	}
	deptID := firstNonEmpty(sp.Spec.DeptID, sp.DeptID, meta.DeptID)
	scope := deptID
	if scope == "" {
		scope = "global"
	}
	defs, dErr := s.cfg.PGStore.ListTagDefs(ctx, tenantID, scope, "")
	if dErr != nil {
		log.Warn("list tag defs for auto-tagging failed", slog.String("dept_id", deptID), slog.Any("err", dErr))
	}
	defSpecs := make([]speech.TagDefSpec, 0, len(defs))
	for _, d := range defs {
		if !d.Enabled {
			continue
		}
		defSpecs = append(defSpecs, speech.TagDefSpec{
			Name:       d.Name,
			GroupCode:  d.GroupCode,
			Exclusive:  d.Exclusive,
			Criteria:   d.Criteria,
			Kind:       d.Kind,
			AutoOptOut: d.AutoOptOut,
			EscalateIM: d.EscalateIM,
		})
	}

	tagUtters := make([]speech.TagUtterance, 0, len(rightUtters))
	for _, u := range rightUtters {
		tagUtters = append(tagUtters, speech.TagUtterance{
			Seq:     u.Seq,
			Channel: int(u.Channel),
			Text:    u.Text,
		})
	}

	var llmFn func(ctx context.Context, systemPrompt, userPrompt string) (string, error)
	if activeLLM := s.activeLLM(); activeLLM != nil {
		llmFn = func(llmCtx context.Context, systemPrompt, userPrompt string) (string, error) {
			var sb strings.Builder
			msgs := make([]llm.Message, 0, 2)
			if strings.TrimSpace(systemPrompt) != "" {
				msgs = append(msgs, llm.Message{Role: "system", Content: systemPrompt})
			}
			msgs = append(msgs, llm.Message{Role: "user", Content: userPrompt})
			_, sErr := activeLLM.Stream(tenant.WithID(llmCtx, tenantID), llm.TurnReq{
				Messages: msgs,
			}, func(delta string) error {
				sb.WriteString(delta)
				return nil
			})
			if sErr != nil {
				return "", sErr
			}
			return sb.String(), nil
		}
	}

	extractOut := speech.ExtractCallTags(ctx, speech.TagExtractInput{
		Utterances:  tagUtters,
		Direction:   meta.Direction,
		DurationSec: fm.DurationSec,
		Resolution:  fm.Resolution,
		CurrentTags: store.ParseEntryTags(entry.Tags),
		LockedTags:  entry.LockedTags,
		Defs:        defSpecs,
		LLMFunc:     llmFn,
	})
	signalMatches := speech.ExtractSignalTags(speech.SignalTagInput{
		Answered:           true,
		DurationSec:        fm.DurationSec,
		CustomerUtterances: len(rightUtters),
	})

	var (
		addTags        []string
		candidateNames []string
		primarySeq     *int
		primaryQuote   string
		primaryReason  string
	)
	for _, m := range extractOut.Matched {
		addTags = append(addTags, m.Name)
		if primarySeq == nil && m.UtteranceSeq > 0 {
			seqVal := m.UtteranceSeq
			primarySeq = &seqVal
			primaryQuote = m.Quote
			primaryReason = m.Reason
		}
	}
	for _, c := range extractOut.Candidates {
		candidateNames = append(candidateNames, c.Name)
		if primarySeq == nil && c.UtteranceSeq > 0 {
			seqVal := c.UtteranceSeq
			primarySeq = &seqVal
			primaryQuote = c.Quote
			primaryReason = c.Reason
		}
	}
	for _, sm := range signalMatches {
		addTags = append(addTags, sm.Name)
		if primaryReason == "" && sm.Reason != "" {
			primaryReason = sm.Reason
		}
	}

	if len(addTags) == 0 && len(candidateNames) == 0 {
		return store.TagApplyResult{
			EntryID:     entryID,
			CurrentTags: store.ParseEntryTags(entry.Tags),
			LockedTags:  entry.LockedTags,
		}, nil
	}

	seatName := firstNonEmpty(sp.Spec.SeatName, "值班专员")
	res, aErr := s.cfg.PGStore.ApplyCustomerTags(ctx, tenantID, store.TagApplyInput{
		EntryID:        entryID,
		CallID:         dbCallID,
		DeptID:         deptID,
		ActorKind:      "postcall_auto",
		ActorName:      seatName,
		AddTags:        addTags,
		CandidateNames: candidateNames,
		UtteranceSeq:   primarySeq,
		Quote:          primaryQuote,
		Reason:         primaryReason,
	})
	if aErr != nil {
		log.Warn("apply post-call auto tags failed", slog.String("entry_id", entryID), slog.String("db_call_id", dbCallID), slog.Any("err", aErr))
		return store.TagApplyResult{
			EntryID:     entryID,
			CurrentTags: store.ParseEntryTags(entry.Tags),
			LockedTags:  entry.LockedTags,
		}, nil
	}

	replacedNames := make([]string, 0, len(res.ReplacedTags))
	for _, rep := range res.ReplacedTags {
		if old := strings.TrimSpace(rep.Old); old != "" {
			replacedNames = append(replacedNames, old)
		}
	}
	if hub := s.wsHub(); hub != nil && (len(res.AddedTags) > 0 || len(replacedNames) > 0 || len(res.CandidateTags) > 0) {
		hub.EmitCallTagged(tenantID, dbCallID, entryID, res.AddedTags, replacedNames, res.CandidateTags)
	}
	return res, replacedNames
}

func mergeUniqueTagStrings(base, extra []string) []string {
	out := make([]string, 0, len(base)+len(extra))
	seen := make(map[string]struct{}, len(base)+len(extra))
	for _, list := range [][]string{base, extra} {
		for _, raw := range list {
			v := strings.TrimSpace(raw)
			if v == "" {
				continue
			}
			if _, dup := seen[v]; dup {
				continue
			}
			seen[v] = struct{}{}
			out = append(out, v)
		}
	}
	return out
}

func extractCustomerNameFromEvidence(extractedFields map[string]any, rightUtters []store.Utterance) string {
	for _, key := range []string{"customer_name", "name", "姓名"} {
		if v, ok := extractedFields[key]; ok && v != nil {
			if s, ok := v.(string); ok {
				if clean := speech.CleanCustomerName(s); clean != "" {
					return clean
				}
			}
		}
	}
	for _, u := range rightUtters {
		if m := reExtractNameCN.FindStringSubmatch(u.Text); len(m) >= 2 {
			if clean := speech.CleanCustomerName(m[1]); clean != "" {
				return clean
			}
		}
	}
	return ""
}

func loadCallLocation(tz string) *time.Location {
	name := strings.TrimSpace(tz)
	if name == "" {
		name = "Asia/Shanghai"
	}
	if loc, err := time.LoadLocation(name); err == nil {
		return loc
	}
	if loc, err := time.LoadLocation("Asia/Shanghai"); err == nil {
		return loc
	}
	return time.FixedZone("CST", 8*3600)
}

func (s *mediaWSServer) resolveCallQuietHours(ctx context.Context, tenantID, trunkID string) []byte {
	if s.cfg.PGStore == nil || strings.TrimSpace(tenantID) == "" {
		return nil
	}
	trunks, err := s.cfg.PGStore.ListTrunks(ctx, tenantID)
	if err != nil || len(trunks) == 0 {
		return nil
	}
	tid := strings.TrimSpace(trunkID)
	if tid != "" {
		for _, tr := range trunks {
			if tr.ID == tid && len(tr.QuietHours) > 0 {
				return tr.QuietHours
			}
		}
	}
	for _, tr := range trunks {
		if tr.Enabled && len(tr.QuietHours) > 0 {
			return tr.QuietHours
		}
	}
	return nil
}

func buildCallSummary(utters []store.Utterance, resolution string) string {
	if len(utters) == 0 {
		return "无有效对话记录（" + resolution + "）"
	}
	var custParts []string
	var aiCount int
	for _, u := range utters {
		if u.Channel == 1 {
			custParts = append(custParts, strings.TrimSpace(u.Text))
		} else {
			aiCount++
		}
	}
	if len(custParts) == 0 {
		return fmt.Sprintf("专员播报 %d 轮，客户未发言（%s）", aiCount, resolution)
	}
	joined := strings.Join(custParts, "；")
	runes := []rune(joined)
	if len(runes) > 180 {
		joined = string(runes[:180]) + "…"
	}
	return fmt.Sprintf("客户发言 %d 轮，专员回复 %d 轮（%s）：%s", len(custParts), aiCount, resolution, joined)
}

var (
	reExtractPhoneCN   = regexp.MustCompile(`1[3-9]\d{9}`)
	reExtractPhoneGen  = regexp.MustCompile(`\d{7,12}`)
	reExtractNameCN    = regexp.MustCompile(`(?:我叫|我是|姓名(?:是|为)?|联系人(?:是|为)?)([\p{Han}A-Za-z]{2,6})`)
	reExtractTimeCN    = regexp.MustCompile(`(?:今天|明天|后天|下周[一二三四五六日天]?|周[一二三四五六日天]|\d{1,2}[月/.-]\d{1,2}[日号]?)(?:上午|中午|下午|晚上)?(?:\d{1,2}[:点时]\d{0,2})?`)
	reExtractAddressCN = regexp.MustCompile(`(?:地址(?:是|为)?|住在|位于|在)([^\s，。！？,!?]{2,28})`)
)

func (s *mediaWSServer) extractRightChannelRecord(
	ctx context.Context,
	tenantID string,
	schemaSpec json.RawMessage,
	rightUtters []store.Utterance,
	validRightSeq map[int]string,
) (json.RawMessage, []store.EvidenceItem) {
	if len(rightUtters) == 0 {
		return nil, nil
	}
	normSpec, normFields := store.NormalizeSchemaSpec(schemaSpec)
	if len(normFields) == 0 {
		return buildRightChannelRecord(rightUtters, validRightSeq)
	}

	utterBySeq := make(map[int]store.Utterance, len(rightUtters))
	for _, u := range rightUtters {
		utterBySeq[u.Seq] = u
	}

	// Gate 3a: Try LLM structured extraction with 3s bounded timeout; fall back deterministically on failure/timeout.
	dataMap := make(map[string]any)
	evidence := make([]store.EvidenceItem, 0, len(normFields))
	allowedFields := make(map[string]store.SchemaFieldSpec, len(normFields))
	for _, f := range normFields {
		if k := strings.TrimSpace(f.Key); k != "" {
			allowedFields[k] = f
		}
	}

	if activeLLM := s.activeLLM(); activeLLM != nil {
		llmCtx, cancel := context.WithTimeout(ctx, 3*time.Second)
		var lines []string
		for _, u := range rightUtters {
			lines = append(lines, fmt.Sprintf("[seq=%d] %s", u.Seq, u.Text))
		}
		prompt := "根据以下客户原话，仅提取符合 schema 字段定义的 JSON（格式: {\"values\":{key:val},\"evidence\":[{\"field\":key,\"utterance_seq\":seq}]}），严禁编造。\nSchema: " + string(normSpec) + "\n客户发言:\n" + strings.Join(lines, "\n")
		var sb strings.Builder
		_, llmErr := activeLLM.Stream(tenant.WithID(llmCtx, tenantID), llm.TurnReq{
			Messages: []llm.Message{{Role: "user", Content: prompt}},
		}, func(delta string) error {
			sb.WriteString(delta)
			return nil
		})
		cancel()
		if llmErr == nil {
			rawOut := strings.TrimSpace(sb.String())
			if start := strings.IndexByte(rawOut, '{'); start >= 0 {
				if end := strings.LastIndexByte(rawOut, '}'); end > start {
					var parsed struct {
						Values   map[string]any `json:"values"`
						Evidence []struct {
							Field        string `json:"field"`
							UtteranceSeq int    `json:"utterance_seq"`
						} `json:"evidence"`
					}
					if json.Unmarshal([]byte(rawOut[start:end+1]), &parsed) == nil {
						evSeqByField := make(map[string]int, len(parsed.Evidence))
						for _, ev := range parsed.Evidence {
							if _, ok := validRightSeq[ev.UtteranceSeq]; ok {
								evSeqByField[ev.Field] = ev.UtteranceSeq
							}
						}
						for k, val := range parsed.Values {
							fdef, ok := allowedFields[k]
							if !ok || !validateSchemaFieldValue(fdef, val) {
								continue
							}
							seq, hasSeq := evSeqByField[k]
							if !hasSeq {
								continue
							}
							u := utterBySeq[seq]
							dataMap[k] = val
							evidence = append(evidence, store.EvidenceItem{
								Field:        k,
								UtteranceSeq: seq,
								Quote:        trimQuoteRunes(u.Text, 120),
							})
						}
					}
				}
			}
		}
	}

	// Gate 3b: Deterministic enum/regex/rule-based extraction for any fields not filled by LLM.
	for _, f := range normFields {
		k := strings.TrimSpace(f.Key)
		if k == "" {
			continue
		}
		if _, exists := dataMap[k]; exists {
			continue
		}
		if len(f.Options) > 0 {
			for _, u := range rightUtters {
				matchedOpt := ""
				for _, opt := range f.Options {
					if opt != "" && strings.Contains(u.Text, opt) {
						matchedOpt = opt
						break
					}
				}
				if matchedOpt != "" {
					dataMap[k] = matchedOpt
					evidence = append(evidence, store.EvidenceItem{
						Field:        k,
						UtteranceSeq: u.Seq,
						Quote:        trimQuoteRunes(u.Text, 120),
					})
					break
				}
			}
			continue
		}
		if strings.TrimSpace(f.Pattern) != "" {
			if re, rErr := regexp.Compile(f.Pattern); rErr == nil {
				for _, u := range rightUtters {
					if m := re.FindString(u.Text); m != "" {
						dataMap[k] = m
						evidence = append(evidence, store.EvidenceItem{
							Field:        k,
							UtteranceSeq: u.Seq,
							Quote:        trimQuoteRunes(u.Text, 120),
						})
						break
					}
				}
			}
			continue
		}
		if val, u, ok := extractDeterministicField(f, rightUtters); ok {
			dataMap[k] = val
			evidence = append(evidence, store.EvidenceItem{
				Field:        k,
				UtteranceSeq: u.Seq,
				Quote:        trimQuoteRunes(u.Text, 120),
			})
		}
	}

	// Zero valid fields -> do not write an empty shell record.
	if len(dataMap) == 0 || len(evidence) == 0 {
		return nil, nil
	}
	raw, err := json.Marshal(dataMap)
	if err != nil {
		return nil, nil
	}
	return raw, evidence
}

func extractDeterministicField(f store.SchemaFieldSpec, rightUtters []store.Utterance) (any, store.Utterance, bool) {
	hint := strings.ToLower(strings.TrimSpace(f.Key + " " + f.Label + " " + f.DataType + " " + f.Type))
	switch {
	case strings.Contains(hint, "phone") || strings.Contains(hint, "mobile") || strings.Contains(hint, "tel") || strings.Contains(hint, "电话") || strings.Contains(hint, "手机"):
		for _, u := range rightUtters {
			if m := reExtractPhoneCN.FindString(u.Text); m != "" {
				return m, u, true
			}
			if m := reExtractPhoneGen.FindString(u.Text); m != "" {
				return m, u, true
			}
		}
	case strings.Contains(hint, "name") || strings.Contains(hint, "contact") || strings.Contains(hint, "姓名") || strings.Contains(hint, "联系人"):
		for _, u := range rightUtters {
			if sub := reExtractNameCN.FindStringSubmatch(u.Text); len(sub) >= 2 && strings.TrimSpace(sub[1]) != "" {
				return strings.TrimSpace(sub[1]), u, true
			}
		}
	case strings.Contains(hint, "time") || strings.Contains(hint, "date") || strings.Contains(hint, "schedule") || strings.Contains(hint, "时间") || strings.Contains(hint, "日期") || strings.Contains(hint, "预约"):
		for _, u := range rightUtters {
			if m := reExtractTimeCN.FindString(u.Text); m != "" {
				return m, u, true
			}
		}
	case strings.Contains(hint, "addr") || strings.Contains(hint, "location") || strings.Contains(hint, "building") || strings.Contains(hint, "room") || strings.Contains(hint, "地址") || strings.Contains(hint, "位置") || strings.Contains(hint, "楼栋"):
		for _, u := range rightUtters {
			if sub := reExtractAddressCN.FindStringSubmatch(u.Text); len(sub) >= 2 && strings.TrimSpace(sub[1]) != "" {
				return strings.TrimSpace(sub[1]), u, true
			}
		}
	case strings.Contains(hint, "issue") || strings.Contains(hint, "reason") || strings.Contains(hint, "summary") || strings.Contains(hint, "request") || strings.Contains(hint, "desc") || strings.Contains(hint, "remark") || strings.Contains(hint, "note") || strings.Contains(hint, "需求") || strings.Contains(hint, "问题") || strings.Contains(hint, "事由") || strings.Contains(hint, "备注"):
		for _, u := range rightUtters {
			if txt := trimQuoteRunes(u.Text, 120); txt != "" {
				return txt, u, true
			}
		}
	}
	return nil, store.Utterance{}, false
}

func validateSchemaFieldValue(f store.SchemaFieldSpec, val any) bool {
	if val == nil {
		return false
	}
	fieldType := strings.ToLower(strings.TrimSpace(firstNonEmpty(f.Type, f.DataType)))
	switch fieldType {
	case "enum":
		s, ok := val.(string)
		if !ok || strings.TrimSpace(s) == "" {
			return false
		}
		for _, opt := range f.Options {
			if opt == s {
				return true
			}
		}
		return false
	case "number", "integer":
		switch val.(type) {
		case float64, int, int64:
			return true
		default:
			return false
		}
	case "boolean", "bool":
		_, ok := val.(bool)
		return ok
	default:
		s, ok := val.(string)
		return ok && strings.TrimSpace(s) != ""
	}
}

func trimQuoteRunes(s string, maxLen int) string {
	trimmed := strings.TrimSpace(s)
	rq := []rune(trimmed)
	if len(rq) > maxLen {
		return string(rq[:maxLen])
	}
	return trimmed
}

func buildRightChannelRecord(rightUtters []store.Utterance, validRightSeq map[int]string) (json.RawMessage, []store.EvidenceItem) {
	if len(rightUtters) == 0 {
		return nil, nil
	}
	first := rightUtters[0]
	last := rightUtters[len(rightUtters)-1]
	if _, ok := validRightSeq[first.Seq]; !ok {
		return nil, nil
	}
	var allQuotes []string
	evidence := make([]store.EvidenceItem, 0, 2)
	seenSeq := make(map[int]struct{}, 2)
	for _, u := range rightUtters {
		allQuotes = append(allQuotes, u.Text)
	}
	addEvidence := func(field string, u store.Utterance) {
		if _, ok := validRightSeq[u.Seq]; !ok {
			return
		}
		if _, dup := seenSeq[u.Seq]; dup {
			return
		}
		seenSeq[u.Seq] = struct{}{}
		quote := strings.TrimSpace(u.Text)
		if rq := []rune(quote); len(rq) > 120 {
			quote = string(rq[:120])
		}
		evidence = append(evidence, store.EvidenceItem{
			Field:        field,
			UtteranceSeq: u.Seq,
			Quote:        quote,
		})
	}
	addEvidence("customer_request", first)
	if last.Seq != first.Seq {
		addEvidence("customer_confirmation", last)
	}
	dataMap := map[string]any{
		"customer_request":      first.Text,
		"customer_confirmation": last.Text,
		"utterance_count":       len(rightUtters),
		"transcript_excerpt":    strings.Join(allQuotes, " "),
	}
	raw, err := json.Marshal(dataMap)
	if err != nil {
		return nil, nil
	}
	return raw, evidence
}

func inferCallIntent(rightUtters []store.Utterance) string {
	var all strings.Builder
	for _, u := range rightUtters {
		all.WriteString(u.Text)
		all.WriteByte(' ')
	}
	txt := strings.ToLower(all.String())
	for _, kw := range []string{"不需要", "不用了", "别打", "拒接", "挂了"} {
		if strings.Contains(txt, kw) {
			return "rejected"
		}
	}
	for _, kw := range []string{"确认", "预约", "安排", "同意", "报价", "开通", "办理"} {
		if strings.Contains(txt, kw) {
			return "high"
		}
	}
	return "medium"
}

func (s *mediaWSServer) defaultCascadeResponder(tenantID string, sp callSpeechProfile) func(ctx context.Context, transcript string) (string, error) {
	return func(ctx context.Context, transcript string) (string, error) {
		var kbContext string
		if s.cfg.PGStore != nil || s.cfg.KBClient != nil {
			retriever := kb.NewHybridRetriever(s.cfg.PGStore, s.cfg.KBClient)
			if res, kErr := retriever.Search(ctx, kb.HybridSearchRequest{
				TenantID:         tenantID,
				Query:            transcript,
				Limit:            3,
				KnowledgeBaseIDs: sp.KBIDs,
			}); kErr == nil && len(res.Hits) > 0 {
				kbContext = kb.FormatSnippets(res.Hits, 900)
			}
		}
		activeLLM := s.activeLLM()
		if activeLLM == nil {
			if kbContext != "" {
				return scrubIdentityText(sp.Spec.SeatName, kbContext), nil
			}
			return "", nil
		}
		var sysParts []string
		if sysPrompt := composeCallSystemPrompt(sp); sysPrompt != "" {
			sysParts = append(sysParts, sysPrompt)
		}
		if kbContext != "" {
			sysParts = append(sysParts, "参考知识库：\n"+kbContext)
		}
		turns := speech.MemoryTurnsFromContext(ctx)
		msgs := make([]llm.Message, 0, len(turns)+2)
		if len(sysParts) > 0 {
			msgs = append(msgs, llm.Message{Role: "system", Content: strings.Join(sysParts, "\n\n")})
		}
		var lastHistRole, lastHistText string
		for _, t := range turns {
			txt := strings.TrimSpace(t.Text)
			if txt == "" {
				continue
			}
			role := strings.ToLower(strings.TrimSpace(t.Role))
			switch role {
			case "assistant", "ai", "bot":
				role = "assistant"
			case "system":
				role = "system"
			default:
				role = "user"
			}
			msgs = append(msgs, llm.Message{Role: role, Content: txt})
			lastHistRole = role
			lastHistText = txt
		}
		curText := strings.TrimSpace(transcript)
		if !(lastHistRole == "user" && lastHistText == curText && curText != "") {
			msgs = append(msgs, llm.Message{Role: "user", Content: transcript})
		}
		var sb strings.Builder
		_, err := activeLLM.Stream(tenant.WithID(ctx, tenantID), llm.TurnReq{Messages: msgs}, func(delta string) error {
			sb.WriteString(delta)
			return nil
		})
		if err != nil {
			return "", err
		}
		return scrubIdentityText(sp.Spec.SeatName, sb.String()), nil
	}
}

func buildOfflineLoopbackReply(callerText string) string {
	txt := strings.TrimSpace(callerText)
	switch {
	case strings.Contains(txt, "预约") || strings.Contains(txt, "安排"):
		return "好的，已为您记录预约信息，请补充您的联系电话或确认时间。"
	case strings.Contains(txt, "报修") || strings.Contains(txt, "故障") || strings.Contains(txt, "维修"):
		return "已记录您的报修诉求，请告知具体位置和联系方式，我们将尽快安排处理。"
	case strings.Contains(txt, "退费") || strings.Contains(txt, "退款") || strings.Contains(txt, "投诉"):
		return "已记录您的反馈事项，稍后将由专员核实并为您回电处理。"
	default:
		return "已收到您的需求，请问还有其他需要登记的信息吗？"
	}
}

// synthesizeLoopbackChimePCM8k generates a clear, audible 8kHz mono PCM16 harmonic prompt
// so air-gapped loopback trials always produce real audio without external TTS.
func synthesizeLoopbackChimePCM8k(text string) []int16 {
	runeCount := len([]rune(strings.TrimSpace(text)))
	durMS := 480
	if runeCount > 12 {
		durMS = 640
	}
	if runeCount > 28 {
		durMS = 800
	}
	totalSamples := (8000 * durMS) / 1000
	if totalSamples%audio.FrameSamples20ms != 0 {
		totalSamples += audio.FrameSamples20ms - (totalSamples % audio.FrameSamples20ms)
	}
	out := make([]int16, totalSamples)
	const (
		sr   = 8000.0
		amp  = 5200.0
		fade = 160 // 20ms smooth fade-in/out
	)
	half := totalSamples / 2
	for i := 0; i < totalSamples; i++ {
		t := float64(i) / sr
		f1, f2 := 440.0, 659.25
		if i >= half {
			f1, f2 = 523.25, 783.99
		}
		env := 1.0
		if i < fade {
			env = 0.5 * (1.0 - math.Cos(math.Pi*float64(i)/float64(fade)))
		} else if i >= totalSamples-fade {
			rem := totalSamples - 1 - i
			env = 0.5 * (1.0 - math.Cos(math.Pi*float64(rem)/float64(fade)))
		}
		sample := env * amp * (0.65*math.Sin(2.0*math.Pi*f1*t) + 0.35*math.Sin(2.0*math.Pi*f2*t))
		out[i] = int16(math.Round(sample))
	}
	return out
}

func (s *mediaWSServer) execFastMCP(ctx context.Context, tenantID, callID, toolHint string, args map[string]any) (string, error) {
	untrustedCtx := mcp.WithUntrustedTurn(ctx, mcp.TurnUntrustedVoice, callID)
	rawArgs, err := json.Marshal(args)
	if err != nil {
		return "", err
	}
	if s.cfg.MCPGateway != nil {
		return s.cfg.MCPGateway.InvokeTool(untrustedCtx, tenantID, toolHint, rawArgs)
	}
	if s.cfg.Store == nil {
		return "", errors.New("mcp gateway and store unavailable")
	}
	switch toolHint {
	case "find_entry":
		var in mcp.FindEntryInput
		_ = json.Unmarshal(rawArgs, &in)
		out, err := s.cfg.Store.FindEntry(untrustedCtx, tenantID, in)
		if err != nil {
			return "", err
		}
		b, _ := json.Marshal(out)
		return string(b), nil
	case "get_schedule":
		var in mcp.GetScheduleInput
		_ = json.Unmarshal(rawArgs, &in)
		out, err := s.cfg.Store.GetSchedule(untrustedCtx, tenantID, in)
		if err != nil {
			return "", err
		}
		b, _ := json.Marshal(out)
		return string(b), nil
	default:
		return "", fmt.Errorf("mcp: tool %q requires gateway approval lock", toolHint)
	}
}

func bytesToPCM16(b []byte) []int16 {
	n := len(b) / 2
	out := make([]int16, n)
	for i := 0; i < n; i++ {
		out[i] = int16(binary.LittleEndian.Uint16(b[i*2 : i*2+2]))
	}
	return out
}

func pcm16ToBytes(pcm []int16) []byte {
	out := make([]byte, len(pcm)*2)
	for i, s := range pcm {
		binary.LittleEndian.PutUint16(out[i*2:i*2+2], uint16(s))
	}
	return out
}

func readClientWSFrame(br *bufio.Reader) (byte, []byte, error) {
	hdr := make([]byte, 2)
	if _, err := io.ReadFull(br, hdr); err != nil {
		return 0, nil, err
	}
	op := hdr[0] & 0x0F
	masked := (hdr[1] & 0x80) != 0
	length := uint64(hdr[1] & 0x7F)
	switch length {
	case 126:
		ext := make([]byte, 2)
		if _, err := io.ReadFull(br, ext); err != nil {
			return 0, nil, err
		}
		length = uint64(binary.BigEndian.Uint16(ext))
	case 127:
		ext := make([]byte, 8)
		if _, err := io.ReadFull(br, ext); err != nil {
			return 0, nil, err
		}
		length = binary.BigEndian.Uint64(ext)
	}
	if length > (4 << 20) {
		return 0, nil, errors.New("media ws frame too large")
	}
	var mask [4]byte
	if masked {
		if _, err := io.ReadFull(br, mask[:]); err != nil {
			return 0, nil, err
		}
	}
	payload := make([]byte, length)
	if _, err := io.ReadFull(br, payload); err != nil {
		return 0, nil, err
	}
	if masked {
		for i := range payload {
			payload[i] ^= mask[i%4]
		}
	}
	return op, payload, nil
}

func writeServerWSFrame(w io.Writer, op byte, payload []byte) error {
	var hdr [10]byte
	hdr[0] = 0x80 | (op & 0x0F)
	n := len(payload)
	hlen := 2
	switch {
	case n <= 125:
		hdr[1] = byte(n)
	case n <= 65535:
		hdr[1] = 126
		binary.BigEndian.PutUint16(hdr[2:4], uint16(n))
		hlen = 4
	default:
		hdr[1] = 127
		binary.BigEndian.PutUint64(hdr[2:10], uint64(n))
		hlen = 10
	}
	if _, err := w.Write(hdr[:hlen]); err != nil {
		return err
	}
	if n > 0 {
		if _, err := w.Write(payload); err != nil {
			return err
		}
	}
	return nil
}
