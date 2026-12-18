package auth

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"strconv"
	"strings"
	"sync"
	"time"
)

const (
	MaxConcurrentStreams   = 2
	StreamChunkSeconds     = 2
	StreamMaxDurPer60s     = 300
	StreamMaxDurPer1h      = 3600
	StreamShortCallMaxSec  = 6
	StreamShortCallWeight  = int64(150)  // 0.15 in milli-call units
	StreamFullCallWeight   = int64(1000) // 1.00 in milli-call units
	StreamLongCallMinSec   = 20
	StreamTruncFetchMaxSec = 10
	StreamTruncMinRatio    = 0.30
	StreamTruncWindow      = 15 * time.Minute
	StreamTruncThreshold   = 15
	StreamMaxCallsPer1h    = 120
	StreamMaxCallsPer24h   = 300
	StreamMaxStepUpFails   = 3
	StreamFreezeTTL        = 1 * time.Hour
)

// QABatchGrant authorizes temporarily elevated audit playback quotas issued by org_admin.
type QABatchGrant struct {
	TenantID   string `json:"tenant_id"`
	UserID     string `json:"user_id"`
	GrantedBy  string `json:"granted_by"`
	MaxCalls1h int    `json:"max_calls_1h"`
	MaxCalls24 int    `json:"max_calls_24h"`
	ExpiresAt  int64  `json:"expires_at"`
}

// StreamHandle represents an active ephemeral AES-256-GCM playback stream key.
type StreamHandle struct {
	StreamID        string
	CallID          string
	ConnID          string
	UserID          string
	TenantID        string
	CallDurationSec int
	Key             []byte
	FetchedSec      int
	StartedAt       time.Time
}

// StreamDecision reports playback guard checks, step-up challenges, or freeze errors.
type StreamDecision struct {
	Allowed        bool
	StepUpRequired bool
	StepUpReason   string
	EvictedStreams []string
}

// StreamGuard enforces the 4D anti-scraping state machine for /api/v1/calls/:id/stream.
type StreamGuard struct {
	KV    KV
	NowFn func() time.Time

	mu      sync.Mutex
	streams map[string]*StreamHandle
}

// NewStreamGuard constructs a StreamGuard backed by KV.
func NewStreamGuard(kv KV) *StreamGuard {
	return &StreamGuard{
		KV:      kv,
		NowFn:   time.Now,
		streams: make(map[string]*StreamHandle),
	}
}

func streamRingKey(cid string) string       { return "tone:astrm:" + cid }
func dur60Key(uid string) string            { return "tone:adur60:" + uid }
func dur1hKey(uid string) string            { return "tone:adur1h:" + uid }
func truncZSetKey(uid string) string        { return "tone:atrunc:" + uid }
func callSet1hKey(uid string) string        { return "tone:acallset1h:" + uid }
func callSet24hKey(uid string) string       { return "tone:acallset24h:" + uid }
func callsMilli1hKey(uid string) string    { return "tone:acalls1h:" + uid }
func callsMilli24hKey(uid string) string   { return "tone:acalls24h:" + uid }
func qaGrantKey(tid, uid string) string     { return "tone:qagrant:" + tid + ":" + uid }
func streamFreezeKey(uid string) string     { return "tone:afreeze:" + uid }
func streamStepChallengeKey(uid string) string { return "tone:astep:" + uid }
func streamStepFailKey(uid string) string   { return "tone:astepfail:" + uid }

func (g *StreamGuard) now() time.Time {
	if g != nil && g.NowFn != nil {
		return g.NowFn()
	}
	return time.Now()
}

// GrantQABatch stores an org_admin-issued temporary batch quota grant in Redis.
func (g *StreamGuard) GrantQABatch(ctx context.Context, actorRole string, grant QABatchGrant) error {
	if actorRole != RoleOrgAdmin {
		return NewDomainError(CodeDesktopClientRequired, "only org_admin can issue qa_batch_grant")
	}
	if g == nil || g.KV == nil {
		return fmt.Errorf("stream guard kv unavailable")
	}
	if grant.TenantID == "" || grant.UserID == "" || grant.MaxCalls1h <= 0 || grant.MaxCalls24 <= 0 {
		return fmt.Errorf("invalid qa_batch_grant parameters")
	}
	var ttl time.Duration
	if grant.ExpiresAt <= 0 {
		ttl = 4 * time.Hour
		grant.ExpiresAt = g.now().Add(ttl).Unix()
	} else {
		ttl = time.Unix(grant.ExpiresAt, 0).Sub(g.now())
	}
	if ttl <= 0 {
		return fmt.Errorf("qa_batch_grant already expired")
	}
	raw, err := json.Marshal(grant)
	if err != nil {
		return err
	}
	return g.KV.SetPX(ctx, qaGrantKey(grant.TenantID, grant.UserID), string(raw), ttl)
}

func (g *StreamGuard) loadQAGrant(ctx context.Context, tid, uid string) (QABatchGrant, bool) {
	if g == nil || g.KV == nil {
		return QABatchGrant{}, false
	}
	raw, err := g.KV.Get(ctx, qaGrantKey(tid, uid))
	if err != nil {
		return QABatchGrant{}, false
	}
	var grant QABatchGrant
	if uErr := json.Unmarshal([]byte(raw), &grant); uErr != nil {
		return QABatchGrant{}, false
	}
	if grant.ExpiresAt > 0 && g.now().Unix() > grant.ExpiresAt {
		return QABatchGrant{}, false
	}
	return grant, true
}

func (g *StreamGuard) isFrozen(ctx context.Context, uid string) bool {
	if g == nil || g.KV == nil {
		return false
	}
	_, err := g.KV.Get(ctx, streamFreezeKey(uid))
	return err == nil
}

// StartStream verifies quota, registers a ring-buffered AES-256-GCM key (evicting K-2), and returns StreamHandle.
func (g *StreamGuard) StartStream(ctx context.Context, tid, uid, connID, callID string, callDurationSec int) (*StreamHandle, StreamDecision, error) {
	if g == nil || g.KV == nil {
		return nil, StreamDecision{}, fmt.Errorf("stream guard kv unavailable")
	}
	if g.isFrozen(ctx, uid) {
		return nil, StreamDecision{}, NewDomainError(CodeAudioRateFrozen, "audio playback session frozen")
	}
	if reason, err := g.KV.Get(ctx, streamStepChallengeKey(uid)); err == nil && reason != "" {
		return nil, StreamDecision{Allowed: false, StepUpRequired: true, StepUpReason: reason}, nil
	}

	max1h := StreamMaxCallsPer1h
	max24h := StreamMaxCallsPer24h
	if grant, ok := g.loadQAGrant(ctx, tid, uid); ok {
		if grant.MaxCalls1h > max1h {
			max1h = grant.MaxCalls1h
		}
		if grant.MaxCalls24 > max24h {
			max24h = grant.MaxCalls24
		}
	}

	weight := StreamFullCallWeight
	if callDurationSec <= StreamShortCallMaxSec {
		weight = StreamShortCallWeight
	}

	if added, err := g.KV.SAddTTL(ctx, callSet1hKey(uid), callID, 1*time.Hour); err != nil {
		return nil, StreamDecision{}, err
	} else if added {
		m1h, mErr := g.KV.IncrByWindow(ctx, callsMilli1hKey(uid), weight, 1*time.Hour)
		if mErr != nil {
			return nil, StreamDecision{}, mErr
		}
		if m1h > int64(max1h)*StreamFullCallWeight {
			return nil, StreamDecision{}, NewDomainError(CodeAudioRateFrozen, "1h distinct call quota exceeded")
		}
	}

	if added, err := g.KV.SAddTTL(ctx, callSet24hKey(uid), callID, 24*time.Hour); err != nil {
		return nil, StreamDecision{}, err
	} else if added {
		m24h, mErr := g.KV.IncrByWindow(ctx, callsMilli24hKey(uid), weight, 24*time.Hour)
		if mErr != nil {
			return nil, StreamDecision{}, mErr
		}
		if m24h > int64(max24h)*StreamFullCallWeight {
			return nil, StreamDecision{}, NewDomainError(CodeAudioRateFrozen, "24h distinct call quota exceeded")
		}
	}

	var idRand [12]byte
	if _, err := rand.Read(idRand[:]); err != nil {
		return nil, StreamDecision{}, err
	}
	streamID := "strm_" + hex.EncodeToString(idRand[:])
	key := make([]byte, 32)
	if _, err := rand.Read(key); err != nil {
		return nil, StreamDecision{}, err
	}

	evicted, err := g.KV.RingPush(ctx, streamRingKey(connID), streamID, MaxConcurrentStreams, 30*time.Minute)
	if err != nil {
		ClearBytes(key)
		return nil, StreamDecision{}, err
	}

	handle := &StreamHandle{
		StreamID:        streamID,
		CallID:          callID,
		ConnID:          connID,
		UserID:          uid,
		TenantID:        tid,
		CallDurationSec: callDurationSec,
		Key:             key,
		StartedAt:       g.now(),
	}

	g.mu.Lock()
	for _, evID := range evicted {
		if old, ok := g.streams[evID]; ok {
			ClearBytes(old.Key)
			delete(g.streams, evID)
		}
	}
	g.streams[streamID] = handle
	g.mu.Unlock()

	return handle, StreamDecision{
		Allowed:        true,
		EvictedStreams: evicted,
	}, nil
}

// RecordChunk checks key liveness (else 403 stream_key_evicted) and accounts 60s / 1h decrypted audio duration.
func (g *StreamGuard) RecordChunk(ctx context.Context, connID, uid, streamID string, chunkSec int) (StreamDecision, error) {
	if g == nil || g.KV == nil {
		return StreamDecision{}, fmt.Errorf("stream guard kv unavailable")
	}
	if g.isFrozen(ctx, uid) {
		return StreamDecision{}, NewDomainError(CodeAudioRateFrozen, "audio playback session frozen")
	}
	active, err := g.KV.RingHas(ctx, streamRingKey(connID), streamID)
	if err != nil {
		return StreamDecision{}, err
	}
	if !active {
		return StreamDecision{}, NewDomainError(CodeStreamKeyEvicted, "stream key evicted by newer concurrent stream")
	}
	if chunkSec <= 0 {
		chunkSec = StreamChunkSeconds
	}

	g.mu.Lock()
	if h, ok := g.streams[streamID]; ok {
		h.FetchedSec += chunkSec
	}
	g.mu.Unlock()

	dur60, err := g.KV.IncrByWindow(ctx, dur60Key(uid), int64(chunkSec), 60*time.Second)
	if err != nil {
		return StreamDecision{}, err
	}
	dur1h, err := g.KV.IncrByWindow(ctx, dur1hKey(uid), int64(chunkSec), 1*time.Hour)
	if err != nil {
		return StreamDecision{}, err
	}
	if dur60 > StreamMaxDurPer60s || dur1h > StreamMaxDurPer1h {
		reason := "duration_bucket_exceeded"
		_ = g.KV.SetPX(ctx, streamStepChallengeKey(uid), reason, 15*time.Minute)
		return StreamDecision{
			Allowed:        false,
			StepUpRequired: true,
			StepUpReason:   reason,
		}, nil
	}
	return StreamDecision{Allowed: true}, nil
}

// CloseStream evaluates truncation behavior on >=20s calls while 100% exempting <=6s short calls.
func (g *StreamGuard) CloseStream(ctx context.Context, streamID string) (StreamDecision, error) {
	if g == nil || g.KV == nil {
		return StreamDecision{}, fmt.Errorf("stream guard kv unavailable")
	}
	g.mu.Lock()
	h, ok := g.streams[streamID]
	if ok {
		delete(g.streams, streamID)
	}
	g.mu.Unlock()
	if !ok {
		return StreamDecision{Allowed: true}, nil
	}
	defer ClearBytes(h.Key)

	// Short calls (<= 6s) are 100% exempt from truncation sniffer counting.
	if h.CallDurationSec <= StreamShortCallMaxSec {
		return StreamDecision{Allowed: true}, nil
	}

	if h.CallDurationSec >= StreamLongCallMinSec && h.FetchedSec < StreamTruncFetchMaxSec {
		ratio := float64(h.FetchedSec) / float64(h.CallDurationSec)
		if ratio < StreamTruncMinRatio {
			now := g.now()
			nowMS := float64(now.UTC().UnixMilli())
			cutoffMS := float64(now.Add(-StreamTruncWindow).UTC().UnixMilli())
			member := h.CallID + ":" + h.StreamID + ":" + strconv.FormatInt(now.UnixNano(), 10)
			if err := g.KV.ZAdd(ctx, truncZSetKey(h.UserID), nowMS, member); err != nil {
				return StreamDecision{}, err
			}
			if err := g.KV.ZRemRangeByScore(ctx, truncZSetKey(h.UserID), -1e18, cutoffMS); err != nil {
				return StreamDecision{}, err
			}
			cnt, err := g.KV.ZCount(ctx, truncZSetKey(h.UserID), cutoffMS, nowMS+1)
			if err != nil {
				return StreamDecision{}, err
			}
			if cnt >= StreamTruncThreshold {
				reason := "truncated_long_call_sniffer"
				if sErr := g.KV.SetPX(ctx, streamStepChallengeKey(h.UserID), reason, 15*time.Minute); sErr != nil {
					return StreamDecision{}, sErr
				}
				return StreamDecision{
					Allowed:        false,
					StepUpRequired: true,
					StepUpReason:   reason,
				}, nil
			}
		}
	}
	return StreamDecision{Allowed: true}, nil
}

// VerifyStreamStepUp validates Wails foreground focus + Step-up MFA; 3 failures freeze playback (429 audio_rate_frozen).
func (g *StreamGuard) VerifyStreamStepUp(ctx context.Context, uid string, focusActive, mfaValid bool) error {
	if g == nil || g.KV == nil {
		return fmt.Errorf("stream guard kv unavailable")
	}
	if g.isFrozen(ctx, uid) {
		return NewDomainError(CodeAudioRateFrozen, "audio playback session frozen")
	}
	if !focusActive || !mfaValid {
		fails, err := g.KV.IncrByWindow(ctx, streamStepFailKey(uid), 1, 15*time.Minute)
		if err != nil {
			return err
		}
		if fails >= StreamMaxStepUpFails {
			if fErr := g.KV.SetPX(ctx, streamFreezeKey(uid), "1", StreamFreezeTTL); fErr != nil {
				return fErr
			}
			return NewDomainError(CodeAudioRateFrozen, "playback frozen after repeated step-up failures or missing window focus")
		}
		return NewDomainError(CodeInvalidCredentials, strings.TrimSpace(fmt.Sprintf("step-up verification failed (%d/%d)", fails, StreamMaxStepUpFails)))
	}
	return g.KV.Del(ctx, streamStepChallengeKey(uid), streamStepFailKey(uid), truncZSetKey(uid))
}
