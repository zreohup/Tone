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

	s.handleSession(r.Context(), conn, rw.Reader, tenantID, callID, reqID, wmTag32)
}

type mediaWSControl struct {
	Type    string `json:"type"`
	Text    string `json:"text,omitempty"`
	Channel int16  `json:"channel,omitempty"`
	Final   bool   `json:"final,omitempty"`
	PCMB64  string `json:"pcm_b64,omitempty"`
	Active  *bool  `json:"active,omitempty"`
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
) {
	if s.cfg.Metrics != nil {
		s.cfg.Metrics.activeCalls.Add(1)
		defer s.cfg.Metrics.activeCalls.Add(-1)
	}
	log := s.cfg.Logger.With(
		slog.String("call_id", callID),
		slog.String("tenant_id", tenantID),
		slog.String("request_id", reqID),
	)
	log.Info("media ws session started")

	var writeMu sync.Mutex
	writeFrame := func(op byte, payload []byte) error {
		writeMu.Lock()
		defer writeMu.Unlock()
		return writeServerWSFrame(conn, op, payload)
	}
	writeJSON := func(v any) {
		raw, err := json.Marshal(v)
		if err != nil {
			return
		}
		if wErr := writeFrame(0x1, raw); wErr != nil {
			log.Warn("media ws write json failed", slog.Any("err", wErr))
		}
	}

	// Bounded-memory (<256 KB) incremental 1s stereo WAV + QIM + vox.seal.v2 writer.
	var wavWriter *seal.StreamWAVWriter
	if strings.TrimSpace(s.cfg.AudioDir) != "" {
		w, wErr := seal.NewStreamWAVWriter(seal.StreamWAVConfig{
			Dir:         s.cfg.AudioDir,
			FileStem:    sanitizeCode(callID),
			CallID:      callID,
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
		memMu       sync.Mutex
		warmMemory  []speech.MemoryTurn
		turnMu      sync.Mutex
		aiTurnBuf   strings.Builder
		custTurnBuf strings.Builder
		aiTurnSeq   int
		custTurnSeq int
		utterSeq    int
		pcm16Queue  []int16
		bargeCount  int
		echoBlocked int
		lastNearAt  atomic.Int64
	)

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
			return s.execFastMCP(tCtx, tid, cid, toolHint, args)
		},
		BackgroundExec: func(tCtx context.Context, _ string, cid, taskID, wrappedObj string) (string, error) {
			if s.cfg.BotClient == nil {
				return "", errors.New("ds-bot client unavailable")
			}
			gid := strings.TrimSpace(s.cfg.DefaultGroupID)
			if gid == "" {
				gid = "default"
			}
			reply, bErr := s.cfg.BotClient.RunVoiceTask(tCtx, gid, cid, taskID, wrappedObj, 15)
			if bErr != nil {
				if errors.Is(bErr, context.DeadlineExceeded) {
					return "已为您登记工单跟进，稍后会有专人回电通知。", nil
				}
				return "", bErr
			}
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
					if ev.Channel == 0 {
						clean := llm.ScrubText(ev.Text)
						turnMu.Lock()
						if aiTurnSeq == 0 {
							utterSeq++
							aiTurnSeq = utterSeq
						}
						seq := aiTurnSeq
						if ev.Final {
							finalText := clean
							if aiTurnBuf.Len() > 0 && !strings.HasPrefix(clean, aiTurnBuf.String()) {
								aiTurnBuf.WriteString(clean)
								finalText = aiTurnBuf.String()
							}
							aiTurnBuf.Reset()
							aiTurnSeq = 0
							turnMu.Unlock()
							appendMemory("assistant", finalText)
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
						}
						seq := custTurnSeq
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
						}
						if s.cfg.Bridge != nil {
							s.cfg.Bridge.emitCallUtterance(tenantID, callID, seq, 1, evalText)
						}
					}
				case speech.LiveEventToolCall:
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
		candidates, lease, prof := s.buildLiveCandidates(sessCtx, tenantID, callID, excludeProvider)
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
		"type":      "media.ready",
		"call_id":   callID,
		"tenant_id": tenantID,
		"wm_tag32":  wmTag32,
	})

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
						// Calibrate AI warmMemory by PlayedAudioMS / QueuedTurnMS before cancelling upstream.
						turnMu.Lock()
						if aiTurnBuf.Len() > 0 {
							truncated := truncateTextByPlayback(aiTurnBuf.String(), rec.PlayedAudioMS, rec.QueuedTurnMS)
							aiTurnBuf.Reset()
							aiTurnSeq = 0
							turnMu.Unlock()
							appendMemory("assistant", truncated)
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
				utterSeq++
				ch := msg.Channel
				if s.cfg.Bridge != nil {
					s.cfg.Bridge.emitCallUtterance(tenantID, callID, utterSeq, ch, msg.Text)
				}
				if ch == 1 {
					if msg.Final {
						appendMemory("user", msg.Text)
					}
				} else if msg.Final {
					appendMemory("assistant", llm.ScrubText(msg.Text))
				}
				if cg := callGuardPtr.Load(); cg != nil && msg.Text != "" {
					gres := cg.EvaluatePartial(callID, msg.Text)
					if gres.FlushTransfer && gres.TopHit != nil {
						handle.ForceDisconnect()
						if s.cfg.Bridge != nil {
							s.cfg.Bridge.emitVoiceState(tenantID, callID, "takeover")
							s.cfg.Bridge.HandleRedlineBrake(sessCtx, tenantID, speech.GuardAlert{
								CallID:     callID,
								Hit:        *gres.TopHit,
								Transcript: msg.Text,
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
					"seq":     utterSeq,
				})
			}
		}
	}

finalize:
	sessCancel()
	paceCancel()
	handle.ForceDisconnect()
	flushedSec := 0
	if wavWriter != nil {
		flushedSec = wavWriter.FlushedSeconds()
		if _, _, fErr := wavWriter.Finalize(); fErr != nil {
			log.Warn("finalize stream stereo wav failed", slog.Any("err", fErr))
		}
	}
	log.Info("media ws session closed",
		slog.Int("flushed_seconds", flushedSec),
		slog.Int("barge_ins", bargeCount),
		slog.Int("echo_suppressed", echoBlocked),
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

func (s *mediaWSServer) buildLiveCandidates(ctx context.Context, tenantID, callID, excludeProvider string) ([]speech.LiveConfig, api.SlotLease, *api.LiveProfile) {
	responder := s.cfg.CascadeResponder
	if responder == nil {
		responder = s.defaultCascadeResponder(tenantID)
	}
	localCfg := speech.LiveConfig{
		CallID:        callID,
		TenantID:      tenantID,
		DriverKind:    speech.DriverLocalCascade,
		StrictCascade: s.cfg.StrictCascade,
		Tools:         speech.DefaultVoiceTools(),
		Responder:     responder,
	}
	if s.cfg.Bridge != nil {
		localCfg.ASR = s.cfg.Bridge.asr
		localCfg.TTS = s.cfg.Bridge.tts
	}
	if strings.EqualFold(s.cfg.Edition, string(tenant.ModeOnPrem)) || s.cfg.StrictCascade {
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

func (s *mediaWSServer) defaultCascadeResponder(tenantID string) func(ctx context.Context, transcript string) (string, error) {
	return func(ctx context.Context, transcript string) (string, error) {
		var kbContext string
		if s.cfg.KBClient != nil {
			res, _ := s.cfg.KBClient.SearchFailOpen(ctx, kb.SearchRequest{Query: transcript})
			if len(res.Hits) > 0 {
				kbContext = res.Hits[0].Content
			}
		}
		if s.cfg.LLM == nil {
			if kbContext != "" {
				return llm.ScrubText(kbContext), nil
			}
			return "", nil
		}
		msgs := []llm.Message{{Role: "user", Content: transcript}}
		if kbContext != "" {
			msgs = append([]llm.Message{{Role: "system", Content: kbContext}}, msgs...)
		}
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
