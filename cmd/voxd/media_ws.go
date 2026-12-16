package main

import (
	"bufio"
	"context"
	"crypto/sha1"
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
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"time"

	"vox/internal/api"
	"vox/internal/audio"
	"vox/internal/llm"
	"vox/internal/mcp"
	"vox/internal/outbox"
	"vox/internal/seal"
	"vox/internal/speech"
	"vox/internal/store"
	"vox/internal/tenant"
)

const mediaWSGUID = "258EAFA5-E914-47DA-95CA-C5AB0DC85B11"

// mediaWSConfig configures the full-duplex FreeSWITCH /internal/media/ws endpoint.
type mediaWSConfig struct {
	Edition       string
	Bridge        *voxMediaBridge
	InferPool     *seal.InferencePool
	Guard         *speech.GuardEngine
	LiveRouter    *speech.LiveRouter
	VoicePool     *api.VoicePool
	VoiceDispatch *api.VoiceDispatchClient
	Store         mcp.Backend
	BotClient     *outbox.DSBotClient
	AudioDir      string
	SealSecret    []byte
	QIMKey        []byte
	TenantTag16   uint16
	RequireTicket bool
	Metrics       *voxMetrics
	Logger        *slog.Logger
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

func (h *liveCallHandle) setSession(s speech.LiveSession) {
	h.mu.Lock()
	h.sess = s
	h.mu.Unlock()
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
	return &mediaWSServer{cfg: cfg}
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

	// Single-use anti-replay ticket validation (fail-closed 401 on replay, expiry, or tenant/call mismatch).
	ticket := strings.TrimSpace(r.URL.Query().Get("ticket"))
	if ticket == "" {
		ticket = strings.TrimSpace(r.Header.Get("X-Voice-Ticket"))
	}
	if s.cfg.VoicePool != nil && (s.cfg.RequireTicket || ticket != "") {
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

	echoGuard := speech.NewEchoBargeGuard(speech.DefaultEchoAttenDB, speech.DefaultEchoMarginDB)
	up8to16 := audio.NewUpResampler8to16()

	handle := &liveCallHandle{voicePool: s.cfg.VoicePool}
	pacer := audio.NewPacer(audio.PacerConfig{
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
	defer func() {
		s.activeLive.Delete(callID)
		handle.ForceDisconnect()
	}()

	var (
		ch0Mu       sync.Mutex
		ch0All      []int16
		ch1All      []int16
		memMu       sync.Mutex
		warmMemory  []speech.MemoryTurn
		pcm16Queue  []int16
		utterSeq    int
		bargeCount  int
		echoBlocked int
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

	// Open realtime voice session via LiveRouter (onprem -> local_cascade; cloud -> VoicePool + Dispatch).
	var liveSess speech.LiveSession
	if s.cfg.LiveRouter != nil {
		candidates, lease, prof := s.buildLiveCandidates(ctx, tenantID, callID)
		handle.lease = lease
		handle.profile = prof
		if len(candidates) > 0 {
			liveCfgCopy := candidates[0]
			handle.liveCfg = &liveCfgCopy
			if opened, driverKind, dErr := s.cfg.LiveRouter.Open(ctx, candidates, nil); dErr == nil {
				liveSess = opened
				handle.setSession(opened)
				log.Info("realtime voice session opened", slog.String("driver", driverKind))
			} else {
				log.Warn("realtime voice session open skipped", slog.Any("err", dErr))
			}
		}
	}

	// Wire non-blocking dual-brain TaskRelay.
	taskRelay := speech.NewTaskRelay(ctx, speech.TaskRelayConfig{
		TenantID: tenantID,
		CallID:   callID,
		Session:  liveSess,
		IsSpeaking: func() bool {
			return pacer.Queued() > 0
		},
		FastMCPExec: func(tCtx context.Context, tid, cid, toolHint string, args map[string]any) (string, error) {
			return s.execFastMCP(tCtx, tid, cid, toolHint, args)
		},
		BackgroundExec: func(tCtx context.Context, _ string, cid, wrappedObj string) (string, error) {
			if s.cfg.BotClient == nil {
				return "", errors.New("ds-bot client unavailable")
			}
			_, err := s.cfg.BotClient.IngestTranscriptEvent(tCtx, "default", cid, wrappedObj, "task-"+cid)
			if err != nil {
				return "", err
			}
			return "后台协同任务已提交处理。", nil
		},
	})
	handle.tasks = taskRelay

	paceCtx, paceCancel := context.WithCancel(ctx)
	defer paceCancel()
	go func() {
		_ = pacer.Run(paceCtx, func(frame []byte, _ uint64, _ uint64) error {
			return writeFrame(0x2, frame)
		})
	}()

	// Pump outbound audio, transcripts, and tool calls from LiveSession.
	if liveSess != nil {
		go func(sess speech.LiveSession) {
			for ev := range sess.Events() {
				switch ev.Kind {
				case speech.LiveEventAudio:
					if len(ev.PCM8k) == 0 {
						continue
					}
					echoGuard.ObserveFarEnd(ev.PCM8k, true, time.Now())
					ch0Mu.Lock()
					ch0All = append(ch0All, ev.PCM8k...)
					ch0Mu.Unlock()
					raw := pcm16ToBytes(ev.PCM8k)
					const chunkBytes = audio.FrameSamples20ms * 2
					for off := 0; off < len(raw); off += chunkBytes {
						end := off + chunkBytes
						if end > len(raw) {
							end = len(raw)
						}
						_ = pacer.EnqueueTagged(raw[off:end], ev.RunID, ev.TurnID, ev.ChunkID, 20)
					}
				case speech.LiveEventTranscript:
					text := ev.Text
					if ev.Channel == 0 {
						text = llm.ScrubText(text)
						appendMemory("assistant", text)
					} else {
						appendMemory("user", text)
						if s.cfg.Guard != nil && text != "" {
							gres := s.cfg.Guard.EvaluatePartial(callID, text)
							if gres.FlushTransfer && gres.TopHit != nil {
								handle.ForceDisconnect()
								alert := speech.GuardAlert{
									CallID:     callID,
									Hit:        *gres.TopHit,
									Transcript: text,
									FiredAt:    time.Now(),
								}
								if s.cfg.Bridge != nil {
									s.cfg.Bridge.HandleRedlineBrake(ctx, tenantID, alert)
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
					}
					utterSeq++
					if s.cfg.Bridge != nil {
						s.cfg.Bridge.emitCallUtterance(tenantID, callID, utterSeq, ev.Channel, text)
					}
				case speech.LiveEventToolCall:
					ack := taskRelay.HandleToolCall(ev.ToolCallID, ev.ToolName, ev.ToolArgs)
					_ = sess.InjectToolResult(ev.ToolCallID, ack, false)
				}
			}
		}(liveSess)
	}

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
			ch1All = append(ch1All, pcm8k...)
			now := time.Now()
			nearDB := speech.FrameRMSDB(pcm8k)
			if s.cfg.Bridge != nil {
				s.cfg.Bridge.emitCallLevel(tenantID, callID, nearDB)
			}

			// Upsample 8kHz -> 16kHz and evaluate echo-aware Silero VAD v5.
			upOut := make([]int16, len(pcm8k)*2)
			n16, uErr := up8to16.Process(upOut, pcm8k)
			if uErr == nil && n16 > 0 && vadStream != nil {
				pcm16Queue = append(pcm16Queue, upOut[:n16]...)
				ch0DB, aiActive := echoGuard.FarEndState(now)
				for len(pcm16Queue) >= seal.VADNewSamples {
					frame16 := pcm16Queue[:seal.VADNewSamples]
					ev, vErr := vadStream.Push256EchoAware(ctx, frame16, ch0DB, aiActive)
					pcm16Queue = pcm16Queue[seal.VADNewSamples:]
					if vErr != nil {
						continue
					}
					if sess := handle.getSession(); sess != nil {
						if ev.EchoSuppressed {
							// Gate background/echo audio with zero-PCM so cloud VAD never false-triggers.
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
						if sess := handle.getSession(); sess != nil {
							_ = sess.CancelResponse(rec.RunID, rec.TurnID, rec.PlayedAudioMS)
						}
						if s.cfg.Bridge != nil {
							if cli := s.cfg.Bridge.activeESL(); cli != nil {
								bCtx, cancel := context.WithTimeout(ctx, 25*time.Millisecond)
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
				ch0Mu.Lock()
				ch0All = append(ch0All, pcm8k...)
				ch0Mu.Unlock()
				const chunkBytes = audio.FrameSamples20ms * 2
				for off := 0; off < len(raw); off += chunkBytes {
					end := off + chunkBytes
					if end > len(raw) {
						end = len(raw)
					}
					_ = pacer.EnqueueTagged(raw[off:end], "ai", "turn", "chk", 20)
				}

			case "transcript":
				utterSeq++
				ch := msg.Channel
				if s.cfg.Bridge != nil {
					s.cfg.Bridge.emitCallUtterance(tenantID, callID, utterSeq, ch, msg.Text)
				}
				if ch == 1 {
					appendMemory("user", msg.Text)
				} else {
					appendMemory("assistant", msg.Text)
				}
				if s.cfg.Guard != nil && msg.Text != "" {
					gres := s.cfg.Guard.EvaluatePartial(callID, msg.Text)
					if gres.FlushTransfer && gres.TopHit != nil {
						handle.ForceDisconnect()
						alert := speech.GuardAlert{
							CallID:     callID,
							Hit:        *gres.TopHit,
							Transcript: msg.Text,
							FiredAt:    time.Now(),
						}
						if s.cfg.Bridge != nil {
							s.cfg.Bridge.HandleRedlineBrake(ctx, tenantID, alert)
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
	paceCancel()
	handle.ForceDisconnect()
	ch0Mu.Lock()
	ch0Snap := append([]int16(nil), ch0All...)
	ch0Mu.Unlock()
	if err := s.writeSealedRecording(callID, wmTag32, ch0Snap, ch1All); err != nil {
		log.Warn("write sealed stereo recording failed", slog.Any("err", err))
	}
	log.Info("media ws session closed",
		slog.Int("ch0_samples", len(ch0Snap)),
		slog.Int("ch1_samples", len(ch1All)),
		slog.Int("barge_ins", bargeCount),
		slog.Int("echo_suppressed", echoBlocked),
	)
}

func (s *mediaWSServer) buildLiveCandidates(ctx context.Context, tenantID, callID string) ([]speech.LiveConfig, api.SlotLease, *api.LiveProfile) {
	localCfg := speech.LiveConfig{
		CallID:     callID,
		TenantID:   tenantID,
		DriverKind: speech.DriverLocalCascade,
		Tools:      speech.DefaultVoiceTools(),
	}
	if s.cfg.Bridge != nil {
		localCfg.ASR = s.cfg.Bridge.asr
		localCfg.TTS = s.cfg.Bridge.tts
	}
	if strings.EqualFold(s.cfg.Edition, string(tenant.ModeOnPrem)) {
		return []speech.LiveConfig{localCfg}, api.SlotLease{}, nil
	}

	var lease api.SlotLease
	var providerHint string
	if s.cfg.VoicePool != nil {
		if acq, err := s.cfg.VoicePool.AcquireSlot(ctx, tenantID, callID, api.DefaultVoiceSlotTTL); err == nil {
			lease = acq
			providerHint = acq.Provider
		}
	}

	if s.cfg.VoiceDispatch != nil {
		if prof, err := s.cfg.VoiceDispatch.Dispatch(ctx, tenantID, callID, "", providerHint); err == nil && prof != nil {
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
				EphemeralAuth:  append([]byte(nil), prof.EphemeralAuth...),
				SystemPrompt:   append([]byte(nil), prof.SystemPrompt...),
				Tools:          speech.DefaultVoiceTools(),
			}
			return []speech.LiveConfig{cloudCfg, localCfg}, lease, prof
		}
	}
	return []speech.LiveConfig{localCfg}, lease, nil
}

func (s *mediaWSServer) execFastMCP(ctx context.Context, tenantID, callID, toolHint string, args map[string]any) (string, error) {
	if s.cfg.Store == nil {
		return "", errors.New("mcp store unavailable")
	}
	untrustedCtx := mcp.WithUntrustedTurn(ctx, mcp.TurnUntrustedVoice, callID)
	rawArgs, err := json.Marshal(args)
	if err != nil {
		return "", err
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
		return "", fmt.Errorf("tool %q requires approval or background execution", toolHint)
	}
}

func (s *mediaWSServer) writeSealedRecording(callID string, wmTag32 int32, ch0, ch1 []int16) error {
	if strings.TrimSpace(s.cfg.AudioDir) == "" {
		return nil
	}
	totalSamples := len(ch0)
	if len(ch1) > totalSamples {
		totalSamples = len(ch1)
	}
	if totalSamples == 0 {
		return nil
	}
	// Pad to exact 1-second 8kHz frame boundary for vox.seal.v2 & 51-bit BCH QIM.
	rem := totalSamples % seal.SampleRate8k
	if rem != 0 {
		totalSamples += seal.SampleRate8k - rem
	}
	left := make([]int16, totalSamples)
	right := make([]int16, totalSamples)
	copy(left, ch0)
	copy(right, ch1)

	if len(s.cfg.QIMKey) > 0 {
		for off := 0; off+seal.SampleRate8k <= totalSamples; off += seal.SampleRate8k {
			if err := seal.EmbedLeftQIM(left[off:off+seal.SampleRate8k], s.cfg.QIMKey, s.cfg.TenantTag16, wmTag32); err != nil {
				return fmt.Errorf("embed left qim: %w", err)
			}
		}
	}

	stereo := make([]byte, totalSamples*4)
	for i := 0; i < totalSamples; i++ {
		binary.LittleEndian.PutUint16(stereo[i*4:i*4+2], uint16(left[i]))
		binary.LittleEndian.PutUint16(stereo[i*4+2:i*4+4], uint16(right[i]))
	}
	wavBytes, err := seal.BuildStereoWAV(stereo)
	if err != nil {
		return fmt.Errorf("build stereo wav: %w", err)
	}

	if err := os.MkdirAll(s.cfg.AudioDir, 0o750); err != nil {
		return fmt.Errorf("mkdir audio dir: %w", err)
	}
	safeName := sanitizeCode(callID)
	wavPath := filepath.Join(s.cfg.AudioDir, safeName+".wav")
	if err := os.WriteFile(wavPath, wavBytes, 0o600); err != nil {
		return fmt.Errorf("write wav: %w", err)
	}

	if len(s.cfg.SealSecret) > 0 {
		chain, cErr := seal.NewChain(s.cfg.SealSecret, callID)
		if cErr != nil {
			return fmt.Errorf("new seal chain: %w", cErr)
		}
		for off := 0; off+seal.FrameBytes1s <= len(stereo); off += seal.FrameBytes1s {
			if _, aErr := chain.AppendFrame(stereo[off:off+seal.FrameBytes1s], seal.ModeAISynth); aErr != nil {
				return fmt.Errorf("append seal frame: %w", aErr)
			}
		}
		env, fErr := chain.Finalize()
		if fErr != nil {
			return fmt.Errorf("finalize seal chain: %w", fErr)
		}
		envRaw, mErr := json.MarshalIndent(env, "", "  ")
		if mErr != nil {
			return fmt.Errorf("marshal seal envelope: %w", mErr)
		}
		if err := os.WriteFile(filepath.Join(s.cfg.AudioDir, safeName+".seal.json"), envRaw, 0o600); err != nil {
			return fmt.Errorf("write seal manifest: %w", err)
		}
	}
	return nil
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
