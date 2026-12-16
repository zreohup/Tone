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
	"net"
	"net/http"
	"os"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"vox/internal/api"
	"vox/internal/audio"
	"vox/internal/kb"
	"vox/internal/llm"
	"vox/internal/mcp"
	"vox/internal/outbox"
	"vox/internal/seal"
	"vox/internal/speech"
	"vox/internal/store"
	"vox/internal/tenant"
)

const (
	mediaWSGUID            = "258EAFA5-E914-47DA-95CA-C5AB0DC85B11"
	defaultHandoffInterval = 55 * time.Minute
	defaultHandoffGrace    = 3 * time.Minute
)

// mediaWSConfig configures the full-duplex FreeSWITCH /internal/media/ws endpoint.
type mediaWSConfig struct {
	Edition          string
	Bridge           *voxMediaBridge
	InferPool        *seal.InferencePool
	Guard            *speech.GuardEngine
	LiveRouter       *speech.LiveRouter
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
	Metrics          *voxMetrics
	Logger           *slog.Logger
}

type liveCallHandle struct {
	mu           sync.Mutex
	once         sync.Once
	pacer        *audio.Pacer
	sess         speech.LiveSession
	tasks        *speech.TaskRelay
	voicePool    *api.VoicePool
	lease        api.SlotLease
	profile      *api.LiveProfile
	liveCfg      *speech.LiveConfig
	disconnected bool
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

type mediaWSServer struct {
	cfg        mediaWSConfig
	activeLive sync.Map // callID -> *liveCallHandle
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
	return &mediaWSServer{cfg: cfg}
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

// InternalHandler returns an http.Handler validating VOX_MEDIA_TOKEN or loopback IP for :8090/internal/media/ws.
func (s *mediaWSServer) InternalHandler() http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if tok := strings.TrimSpace(s.cfg.MediaToken); tok != "" {
			got := strings.TrimSpace(r.Header.Get("X-Vox-Media-Token"))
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

// DisconnectAI physically terminates the AI voice session for callID in <35ms.
func (s *mediaWSServer) DisconnectAI(callID string) error {
	cid := strings.TrimSpace(callID)
	if cid == "" {
		return nil
	}
	if raw, ok := s.activeLive.LoadAndDelete(cid); ok {
		if handle, ok := raw.(*liveCallHandle); ok {
			handle.ForceDisconnect()
		}
	}
	return nil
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
	meta := mediaSessionMeta{
		Direction: firstNonEmpty(r.URL.Query().Get("direction"), r.Header.Get("X-Call-Direction")),
		Caller:    firstNonEmpty(r.URL.Query().Get("caller"), r.URL.Query().Get("from"), r.Header.Get("X-Caller")),
		Callee:    firstNonEmpty(r.URL.Query().Get("callee"), r.URL.Query().Get("to"), r.Header.Get("X-Callee")),
		RouteID:   firstNonEmpty(r.URL.Query().Get("route_id"), r.Header.Get("X-Route-ID")),
		TrunkID:   firstNonEmpty(r.URL.Query().Get("trunk_id"), r.Header.Get("X-Trunk-ID")),
		EntryID:   firstNonEmpty(r.URL.Query().Get("entry_id"), r.Header.Get("X-Entry-ID")),
		BatchID:   firstNonEmpty(r.URL.Query().Get("batch_id"), r.Header.Get("X-Batch-ID")),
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
	Direction string
	Caller    string
	Callee    string
	RouteID   string
	TrunkID   string
	EntryID   string
	BatchID   string
}

type callSpeechProfile struct {
	VoiceID       string
	SystemPrompt  string
	Greeting      string
	SoothingText  string
	Objective     string
	StrictCascade bool
	RouteID       string
	SchemaID      string
	AutoExtract   bool
	GroupID       string
	KBIDs         []string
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
	Type        string `json:"type"`
	Text        string `json:"text,omitempty"`
	Channel     int16  `json:"channel,omitempty"`
	Kind        string `json:"kind,omitempty"`
	Interrupted bool   `json:"interrupted,omitempty"`
	Final       bool   `json:"final,omitempty"`
	PCMB64      string `json:"pcm_b64,omitempty"`
	Active      *bool  `json:"active,omitempty"`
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

	// Resolve per-route + per-tenant speech_cfg and dual-track UUIDv7 call record.
	callSpeech := s.resolveCallSpeechProfile(ctx, tenantID, meta)
	dbCallID := callID
	resolvedEntryID := meta.EntryID
	if s.cfg.PGStore != nil {
		initCtx, initCancel := context.WithTimeout(ctx, 5*time.Second)
		if strings.EqualFold(meta.Direction, "inbound") && resolvedEntryID == "" && meta.Caller != "" {
			if ent, _, eErr := s.cfg.PGStore.EnsureEntryByPhone(initCtx, tenantID, meta.Caller, ""); eErr == nil {
				resolvedEntryID = ent.ID
			} else {
				log.Warn("ensure inbound entry by phone failed", slog.Any("err", eErr))
			}
		}
		if tracked, tErr := s.cfg.PGStore.UpsertCallTrack(initCtx, tenantID, store.Call{
			ID:        callID,
			ExtCallID: callID,
			Direction: meta.Direction,
			TrunkID:   meta.TrunkID,
			RouteID:   firstNonEmpty(meta.RouteID, callSpeech.RouteID),
			EntryID:   resolvedEntryID,
			BatchID:   meta.BatchID,
			Caller:    meta.Caller,
			Callee:    meta.Callee,
			Status:    "active",
			StartedAt: &callStart,
			WMTag32:   wmTag32,
		}); tErr == nil {
			dbCallID = tracked.ID
			if tracked.EntryID != "" {
				resolvedEntryID = tracked.EntryID
			}
		} else {
			log.Warn("upsert call track failed", slog.Any("err", tErr))
		}
		initCancel()
	}

	// Per-call non-blocking async utterance persistence queue (drained with WithoutCancel on hangup).
	persistCh := make(chan store.Utterance, 128)
	persistDone := make(chan struct{})
	var (
		committedMu     sync.Mutex
		committedUtters []store.Utterance
		persistOnce     sync.Once
		persistClosed   atomic.Bool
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
		persistOnce.Do(func() {
			persistClosed.Store(true)
			close(persistCh)
		})
	}

	safeWS := newWSSafeConn(conn)
	writeFrame := func(op byte, payload []byte) error {
		return safeWS.WriteFrame(op, payload)
	}
	writeJSON := func(v any) {
		if wErr := safeWS.WriteJSON(v); wErr != nil {
			log.Warn("media ws write json failed", slog.Any("err", wErr))
		}
	}

	// Bounded-memory (<256 KB) incremental 1s stereo WAV + QIM + vox.seal.v2 writer bound to dbCallID.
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

	handle := &liveCallHandle{voicePool: s.cfg.VoicePool}
	pacer := audio.NewPacer(audio.PacerConfig{
		RingCapacity:       400, // 8.0s @ 20ms
		TargetBufMS:        2800,
		MaxPipeMS:          6400,
		Backpressure:       true,
		EmitSilenceOnEmpty: false,
		SilenceByte:        0xFF,
		SilenceLen:         audio.FrameSamples20ms * 2,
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

	sessCtx, sessCancel := context.WithCancel(ctx)
	defer func() {
		sessCancel()
		s.activeLive.Delete(callID)
		handle.ForceDisconnect()
	}()

	var (
		memMu          sync.Mutex
		warmMemory     []speech.MemoryTurn
		turnMu         sync.Mutex
		aiTurnBuf      strings.Builder
		custTurnBuf    strings.Builder
		aiTurnSeq      int
		custTurnSeq    int
		aiTurnStartMS  int
		custTurnStart  int
		utterSeq       int
		pendingAIKind  string
		aiTurns        atomic.Int64
		custTurns      atomic.Int64
		guardHits      atomic.Int64
		resolutionMu   sync.Mutex
		callResolution = "ai_auto"
		pcm16Queue     []int16
		bargeCount     int
		echoBlocked    int
		lastNearAt     atomic.Int64
	)
	setResolution := func(res string) {
		resolutionMu.Lock()
		callResolution = res
		resolutionMu.Unlock()
	}
	enqueueUtterance := func(seq int, ch int16, startMS, endMS int, text, kind string, interrupted bool) {
		trimmed := strings.TrimSpace(text)
		if trimmed == "" || persistClosed.Load() {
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
		select {
		case persistCh <- item:
		default:
			log.Warn("persistCh full; dropping utterance", slog.Int("seq", seq), slog.String("kind", kind))
		}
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
			return reply, nil
		},
	})
	handle.tasks = taskRelay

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
						clean := llm.ScrubText(ev.Text)
						turnMu.Lock()
						if aiTurnSeq == 0 {
							utterSeq++
							aiTurnSeq = utterSeq
							aiTurnStartMS = nowMS
						}
						seq := aiTurnSeq
						startMS := aiTurnStartMS
						if ev.Final {
							finalText := clean
							if aiTurnBuf.Len() > 0 && !strings.HasPrefix(clean, aiTurnBuf.String()) {
								aiTurnBuf.WriteString(clean)
								finalText = aiTurnBuf.String()
							}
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
							if s.cfg.Bridge != nil {
								s.cfg.Bridge.emitCallUtterance(tenantID, callID, seq, 0, finalText)
							}
						} else {
							aiTurnBuf.WriteString(clean)
							partial := aiTurnBuf.String()
							turnMu.Unlock()
							if s.cfg.Bridge != nil {
								s.cfg.Bridge.emitCallUtterance(tenantID, callID, seq, 0, partial)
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
						}
						if s.cfg.Bridge != nil {
							s.cfg.Bridge.emitCallUtterance(tenantID, callID, seq, 1, evalText)
						}
					}
				case speech.LiveEventToolCall:
					if ev.ToolName == speech.ToolRunTask && callSpeech.SoothingText != "" {
						turnMu.Lock()
						pendingAIKind = "soothing"
						turnMu.Unlock()
						_ = sess.SpeakSoothing(callSpeech.SoothingText)
					}
					ack := taskRelay.HandleToolCall(ev.ToolCallID, ev.ToolName, ev.ToolArgs)
					_ = sess.InjectToolResult(ev.ToolCallID, ack, false)
				}
			}
			// Unexpected close (not hangup/takeover) triggers hot failover.
			if !handle.isDisconnected() && sessCtx.Err() == nil {
				select {
				case failoverCh <- drvKind:
				default:
				}
			}
		}()
	}

	openAndBind := func(excludeProvider string, memory []speech.MemoryTurn) (string, error) {
		if s.cfg.LiveRouter == nil {
			return "", nil
		}
		candidates, lease, prof := s.buildLiveCandidates(sessCtx, tenantID, callID, excludeProvider, callSpeech)
		baseGuard := s.resolveBaseGuard(sessCtx, tenantID)
		if prof != nil && len(prof.GuardRules) > 0 {
			callGuardPtr.Store(mergeDynamicGuardRules(baseGuard, prof.GuardRules))
		} else {
			callGuardPtr.Store(baseGuard)
		}
		if len(candidates) == 0 {
			return "", speech.ErrAllTiersFailed
		}
		opened, drvKind, err := s.cfg.LiveRouter.Open(sessCtx, candidates, memory)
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
					writeJSON(map[string]any{"type": "media.failover", "call_id": callID, "driver": nextDrv})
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
		"type":       "media.ready",
		"call_id":    callID,
		"db_call_id": dbCallID,
		"tenant_id":  tenantID,
		"wm_tag32":   wmTag32,
	})

	// Turn-0 Greeting: speak via active live session or emit/persist directly when configured.
	if greet := llm.ScrubText(strings.TrimSpace(callSpeech.Greeting)); greet != "" {
		if sess := handle.getSession(); sess != nil {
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
				if s.cfg.Bridge != nil {
					s.cfg.Bridge.emitCallUtterance(tenantID, callID, gSeq, 0, greet)
				}
			}
		} else {
			turnMu.Lock()
			utterSeq++
			gSeq := utterSeq
			turnMu.Unlock()
			appendMemory("assistant", greet)
			enqueueUtterance(gSeq, 0, 0, int(time.Since(callStart).Milliseconds()), greet, "greeting", false)
			if s.cfg.Bridge != nil {
				s.cfg.Bridge.emitCallUtterance(tenantID, callID, gSeq, 0, greet)
			}
			writeJSON(map[string]any{
				"type":    "greeting.sent",
				"call_id": callID,
				"seq":     gSeq,
				"text":    greet,
			})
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
		case 0x2: // Binary: uplink Ch1 8kHz PCM16 LE from customer
			if len(payload) < 2 {
				continue
			}
			pcm8k := bytesToPCM16(payload)
			if wavWriter != nil {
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

			upOut := make([]int16, len(pcm8k)*2)
			n16, uErr := up8to16.Process(upOut, pcm8k)
			if uErr == nil && n16 > 0 && vadStream != nil {
				pcm16Queue = append(pcm16Queue, upOut[:n16]...)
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
					textOut = llm.ScrubText(msg.Text)
				}
				if s.cfg.Bridge != nil {
					s.cfg.Bridge.emitCallUtterance(tenantID, callID, seq, ch, textOut)
				}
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
			}
		}
	}

finalize:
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

	durSec := flushedSec
	if wallSec := int(time.Since(callStart).Seconds()); wallSec > durSec {
		durSec = wallSec
	}
	resolutionMu.Lock()
	finalRes := callResolution
	resolutionMu.Unlock()
	committedMu.Lock()
	uttersSnap := append([]store.Utterance(nil), committedUtters...)
	committedMu.Unlock()

	if s.cfg.PGStore != nil {
		s.finalizeCallAndExtract(drainCtx, log, tenantID, dbCallID, resolvedEntryID, meta, callSpeech, uttersSnap, callFinalizeMeta{
			DurationSec:  durSec,
			WAVPath:      wavPath,
			SealHash:     sealHash,
			SealManifest: sealManifest,
			Resolution:   finalRes,
			GuardHits:    int(guardHits.Load()),
			AITurns:      int(aiTurns.Load()),
			CustTurns:    int(custTurns.Load()),
		})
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

func (s *mediaWSServer) buildLiveCandidates(ctx context.Context, tenantID, callID, excludeProvider string, sp callSpeechProfile) ([]speech.LiveConfig, api.SlotLease, *api.LiveProfile) {
	responder := s.cfg.CascadeResponder
	if responder == nil {
		responder = s.defaultCascadeResponder(tenantID, sp)
	}
	strictCascade := s.cfg.StrictCascade || sp.StrictCascade
	localCfg := speech.LiveConfig{
		CallID:        callID,
		TenantID:      tenantID,
		DriverKind:    speech.DriverLocalCascade,
		VoiceID:       sp.VoiceID,
		SystemPrompt:  []byte(composeCallSystemPrompt(sp)),
		StrictCascade: strictCascade,
		Tools:         speech.DefaultVoiceTools(),
		Responder:     responder,
	}
	if s.cfg.Bridge != nil {
		localCfg.ASR = s.cfg.Bridge.asr
		localCfg.TTS = s.cfg.Bridge.tts
	}
	if strings.EqualFold(s.cfg.Edition, string(tenant.ModeOnPrem)) || strictCascade {
		return []speech.LiveConfig{localCfg}, api.SlotLease{}, nil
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
				return []speech.LiveConfig{localCfg}, lease, prof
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
			cloudCfg := speech.LiveConfig{
				CallID:         callID,
				TenantID:       tenantID,
				DriverKind:     prof.DriverKind,
				EndpointURL:    prof.EndpointURL,
				Model:          prof.Model,
				VoiceID:        prof.VoiceID,
				Scenario:       prof.Scenario,
				ReplyLanguage:  prof.ReplyLanguage,
				IdleTimeoutSec: prof.IdleTimeoutSec,
				DeliveryLeadMS: prof.DeliveryLeadMS,
				StrictCascade:  prof.StrictCascade,
				EphemeralAuth:  append([]byte(nil), prof.EphemeralAuth...),
				SystemPrompt:   append([]byte(nil), prof.SystemPrompt...),
				Tools:          tools,
			}
			return []speech.LiveConfig{cloudCfg, localCfg}, lease, prof
		}
	}
	return []speech.LiveConfig{localCfg}, lease, nil
}

func composeCallSystemPrompt(sp callSpeechProfile) string {
	var parts []string
	if p := strings.TrimSpace(sp.SystemPrompt); p != "" {
		parts = append(parts, p)
	}
	if obj := strings.TrimSpace(sp.Objective); obj != "" {
		parts = append(parts, "业务目标："+obj)
	}
	return strings.Join(parts, "\n")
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
		out.SchemaID = rt.SchemaID
		out.AutoExtract = rt.AutoExtract
		out.GroupID = rt.GroupID
		if strings.TrimSpace(rt.VoiceID) != "" {
			out.VoiceID = rt.VoiceID
		}
		if strings.TrimSpace(rt.Greeting) != "" {
			out.Greeting = rt.Greeting
		}
		if strings.TrimSpace(rt.SystemPrompt) != "" {
			out.SystemPrompt = rt.SystemPrompt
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
		if out.VoiceID == "" {
			out.VoiceID = cfg.VoiceID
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

type callFinalizeMeta struct {
	DurationSec  int
	WAVPath      string
	SealHash     string
	SealManifest json.RawMessage
	Resolution   string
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
) {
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
	validRightSeq := make(map[int]string, len(utters))
	for _, u := range utters {
		if u.Channel == 1 && strings.TrimSpace(u.Text) != "" {
			rightUtters = append(rightUtters, u)
			validRightSeq[u.Seq] = u.Text
		}
	}

	// Transaction 2: Auto-extract structured right-channel evidence record (3-layer schemas.spec safety gate).
	var savedRecordID string
	if len(rightUtters) > 0 && strings.TrimSpace(sp.SchemaID) != "" && sp.AutoExtract {
		var schemaSpec json.RawMessage
		if schemas, sErr := s.cfg.PGStore.ListSchemas(ctx, tenantID); sErr == nil {
			for _, sc := range schemas {
				if sc.ID == sp.SchemaID || sc.Code == sp.SchemaID {
					schemaSpec = sc.Spec
					break
				}
			}
		}
		recData, evItems := s.extractRightChannelRecord(ctx, tenantID, schemaSpec, rightUtters, validRightSeq)
		if len(evItems) > 0 && len(recData) > 0 {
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

	// Transaction 3: Create follow-up brief (isolated from FinalizeCall & UpsertRecord).
	if len(rightUtters) > 0 || fm.GuardHits > 0 || fm.Resolution != "ai_auto" {
		level := "normal"
		if fm.GuardHits > 0 || fm.Resolution == "guard_intercepted" {
			level = "urgent"
		}
		title := "AI 通话跟进简报"
		if meta.Caller != "" {
			title = fmt.Sprintf("通话跟进 (%s)", meta.Caller)
		}
		tags := []string{fm.Resolution}
		if fm.GuardHits > 0 {
			tags = append(tags, "guard_hit")
		}
		if _, bErr := s.cfg.PGStore.CreateBrief(ctx, tenantID, store.Brief{
			CallID:   dbCallID,
			EntryID:  entryID,
			RecordID: savedRecordID,
			Kind:     "postcall",
			Title:    title,
			Summary:  summary,
			Level:    level,
			Status:   "open",
			Tags:     tags,
			GroupID:  firstNonEmpty(sp.GroupID, s.cfg.DefaultGroupID),
		}); bErr != nil {
			log.Warn("create post-hangup brief failed", slog.String("db_call_id", dbCallID), slog.Any("err", bErr))
		}
	}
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
		return fmt.Sprintf("AI 播报 %d 轮，客户未发言（%s）", aiCount, resolution)
	}
	joined := strings.Join(custParts, "；")
	runes := []rune(joined)
	if len(runes) > 180 {
		joined = string(runes[:180]) + "…"
	}
	return fmt.Sprintf("客户发言 %d 轮 / AI 回复 %d 轮（%s）：%s", len(custParts), aiCount, resolution, joined)
}

type schemaFieldDef struct {
	Key     string   `json:"key"`
	Label   string   `json:"label"`
	Type    string   `json:"type"`
	Options []string `json:"options"`
	Pattern string   `json:"pattern"`
}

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
	var spec struct {
		Fields []schemaFieldDef `json:"fields"`
	}
	if len(schemaSpec) > 0 {
		_ = json.Unmarshal(schemaSpec, &spec)
	}
	if len(spec.Fields) == 0 {
		return buildRightChannelRecord(rightUtters, validRightSeq)
	}

	utterBySeq := make(map[int]store.Utterance, len(rightUtters))
	for _, u := range rightUtters {
		utterBySeq[u.Seq] = u
	}

	// Gate 3a: Try LLM structured extraction with 3s bounded timeout; fall back deterministically on failure/timeout.
	dataMap := make(map[string]any)
	evidence := make([]store.EvidenceItem, 0, len(spec.Fields))
	allowedFields := make(map[string]schemaFieldDef, len(spec.Fields))
	for _, f := range spec.Fields {
		if k := strings.TrimSpace(f.Key); k != "" {
			allowedFields[k] = f
		}
	}

	if s.cfg.LLM != nil {
		llmCtx, cancel := context.WithTimeout(ctx, 3*time.Second)
		var lines []string
		for _, u := range rightUtters {
			lines = append(lines, fmt.Sprintf("[seq=%d] %s", u.Seq, u.Text))
		}
		prompt := "根据以下客户原话，仅提取符合 schema 字段定义的 JSON（格式: {\"values\":{key:val},\"evidence\":[{\"field\":key,\"utterance_seq\":seq}]}），严禁编造。\nSchema: " + string(schemaSpec) + "\n客户发言:\n" + strings.Join(lines, "\n")
		var sb strings.Builder
		_, llmErr := s.cfg.LLM.Stream(tenant.WithID(llmCtx, tenantID), llm.TurnReq{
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

	// Gate 3b: Deterministic enum/regex extraction for any fields not filled by LLM.
	for _, f := range spec.Fields {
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

func validateSchemaFieldValue(f schemaFieldDef, val any) bool {
	if val == nil {
		return false
	}
	switch strings.ToLower(strings.TrimSpace(f.Type)) {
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
		if s.cfg.LLM == nil {
			if kbContext != "" {
				return llm.ScrubText(kbContext), nil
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
		msgs := make([]llm.Message, 0, 2)
		if len(sysParts) > 0 {
			msgs = append(msgs, llm.Message{Role: "system", Content: strings.Join(sysParts, "\n\n")})
		}
		msgs = append(msgs, llm.Message{Role: "user", Content: transcript})
		var sb strings.Builder
		_, err := s.cfg.LLM.Stream(tenant.WithID(ctx, tenantID), llm.TurnReq{Messages: msgs}, func(delta string) error {
			sb.WriteString(delta)
			return nil
		})
		if err != nil {
			return "", err
		}
		return llm.ScrubText(sb.String()), nil
	}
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
