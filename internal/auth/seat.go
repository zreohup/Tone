package auth

import (
	"context"
	"crypto/hmac"
	"crypto/sha1"
	"crypto/subtle"
	"encoding/base64"
	"errors"
	"fmt"
	"strconv"
	"strings"
	"time"
)

const (
	SeatLeaseTTL     = 45 * time.Second
	SeatLeaseTTLMS   = int64(45_000)
	IdleLockWindow   = 180 * time.Second
	SIPEphemeralTTL  = 90 * time.Second
	TURNEphemeralTTL = 1 * time.Hour
	MaxUnlockFails   = 3
)

// SeatState represents the 180s away_locked and standby_queued lifecycle state.
type SeatState string

const (
	StateActiveReady   SeatState = "active_ready"
	StateInCall        SeatState = "in_call"
	StateStandbyQueued SeatState = "standby_queued"
	StateAwayLocked    SeatState = "away_locked"
	StateColdLogin     SeatState = "cold_login"
)

// EphemeralCreds carries short-lived HMAC credentials for Kamailio auth_ephemeral or coturn.
type EphemeralCreds struct {
	Username  string    `json:"username"`
	Password  string    `json:"password"`
	ExpiresAt time.Time `json:"expires_at"`
}

// SeatLease summarizes the atomic Redis seat acquisition result.
type SeatLease struct {
	State   SeatState       `json:"state"`
	Evicted []string        `json:"evicted,omitempty"`
	SIP     *EphemeralCreds `json:"sip,omitempty"`
	TURN    *EphemeralCreds `json:"turn,omitempty"`
}

// EvictHook is triggered within a <50ms budget when a user's prior session is superseded.
type EvictHook func(ctx context.Context, tenantID, userID string, oldDeviceConnIDs []string) error

// SeatHub coordinates Redis atomic Lua seat leases, supersede evictions, and HMAC credentials.
type SeatHub struct {
	KV         KV
	SIPSecret  []byte
	TURNSecret []byte
	OnEvict    EvictHook
	NowFn      func() time.Time
}

// NewSeatHub builds a SeatHub.
func NewSeatHub(kv KV, sipSecret, turnSecret []byte, onEvict EvictHook) *SeatHub {
	return &SeatHub{
		KV:         kv,
		SIPSecret:  append([]byte(nil), sipSecret...),
		TURNSecret: append([]byte(nil), turnSecret...),
		OnEvict:    onEvict,
		NowFn:      time.Now,
	}
}

func seatsZSetKey(tid string) string    { return "tone:seats:" + tid }
func seatWaitKey(tid string) string     { return "tone:seat_wait:" + tid }
func shiftUnlockKey(tid, did, uid string) string {
	return "tone:unlock:" + tid + ":" + did + ":" + uid
}

// AcquireOrRenew atomically prunes expired leases, evicts prior sessions of uid, and acquires/renews seat N.
func (h *SeatHub) AcquireOrRenew(ctx context.Context, tid, uid, did, connID string, maxSeats int) (SeatLease, error) {
	if h == nil || h.KV == nil {
		return SeatLease{}, fmt.Errorf("seat hub kv unavailable")
	}
	if maxSeats < 1 {
		return SeatLease{}, NewDomainError(CodeSeatLimitReached, "max_seats must be >= 1")
	}
	now := time.Now()
	if h.NowFn != nil {
		now = h.NowFn()
	}
	res, err := h.KV.SeatAcquireAtomic(
		ctx, seatsZSetKey(tid), seatWaitKey(tid),
		uid, did, connID, now.UTC().UnixMilli(), SeatLeaseTTLMS, maxSeats,
	)
	if err != nil {
		return SeatLease{}, fmt.Errorf("atomic seat acquire: %w", err)
	}
	if len(res.Evicted) > 0 && h.OnEvict != nil {
		evictCtx, cancel := context.WithTimeout(ctx, 50*time.Millisecond)
		evErr := h.OnEvict(evictCtx, tid, uid, res.Evicted)
		cancel()
		if evErr != nil {
			return SeatLease{}, fmt.Errorf("supersede eviction failed: %w", evErr)
		}
	}
	if res.Status == string(StateStandbyQueued) {
		return SeatLease{
			State:   StateStandbyQueued,
			Evicted: res.Evicted,
		}, nil
	}
	sipCreds := IssueSIPCredentials(h.SIPSecret, tid, uid, did, now)
	turnCreds := IssueTURNCredentials(h.TURNSecret, tid, uid, now)
	return SeatLease{
		State:   StateActiveReady,
		Evicted: res.Evicted,
		SIP:     &sipCreds,
		TURN:    &turnCreds,
	}, nil
}

// Release frees a seat and promotes the earliest standby queued session if any.
func (h *SeatHub) Release(ctx context.Context, tid, uid, did, connID string, maxSeats int) (string, error) {
	if h == nil || h.KV == nil {
		return "", fmt.Errorf("seat hub kv unavailable")
	}
	now := time.Now()
	if h.NowFn != nil {
		now = h.NowFn()
	}
	member := uid + ":" + did + ":" + connID
	return h.KV.SeatReleaseAtomic(ctx, seatsZSetKey(tid), seatWaitKey(tid), member, now.UTC().UnixMilli(), SeatLeaseTTLMS, maxSeats)
}

// ActiveSeatCount returns the current live seat occupancy after pruning expired entries.
func (h *SeatHub) ActiveSeatCount(ctx context.Context, tid string) (int64, error) {
	if h == nil || h.KV == nil {
		return 0, fmt.Errorf("seat hub kv unavailable")
	}
	now := time.Now()
	if h.NowFn != nil {
		now = h.NowFn()
	}
	if err := h.KV.ZRemRangeByScore(ctx, seatsZSetKey(tid), -1e18, float64(now.UTC().UnixMilli())); err != nil {
		return 0, err
	}
	return h.KV.ZCard(ctx, seatsZSetKey(tid))
}

// IssueSIPCredentials issues Kamailio auth_ephemeral 90s HMAC-SHA1 credentials.
func IssueSIPCredentials(secret []byte, tid, uid, did string, now time.Time) EphemeralCreds {
	exp := now.UTC().Add(SIPEphemeralTTL)
	username := fmt.Sprintf("%d:%s:%s:%s", exp.Unix(), tid, uid, did)
	return EphemeralCreds{
		Username:  username,
		Password:  computeHMACSHA1B64(secret, username),
		ExpiresAt: exp,
	}
}

// IssueTURNCredentials issues coturn 1h HMAC-SHA1 REST credentials.
func IssueTURNCredentials(secret []byte, tid, uid string, now time.Time) EphemeralCreds {
	exp := now.UTC().Add(TURNEphemeralTTL)
	username := fmt.Sprintf("%d:%s:%s", exp.Unix(), tid, uid)
	return EphemeralCreds{
		Username:  username,
		Password:  computeHMACSHA1B64(secret, username),
		ExpiresAt: exp,
	}
}

// VerifyEphemeralHMAC verifies a Kamailio/coturn HMAC username/password pair and expiry.
func VerifyEphemeralHMAC(secret []byte, username, password string, now time.Time) bool {
	tsStr, _, ok := strings.Cut(username, ":")
	if !ok {
		return false
	}
	expUnix, err := strconv.ParseInt(tsStr, 10, 64)
	if err != nil || expUnix < now.UTC().Unix() {
		return false
	}
	expected := computeHMACSHA1B64(secret, username)
	return subtle.ConstantTimeCompare([]byte(expected), []byte(password)) == 1
}

func computeHMACSHA1B64(secret []byte, msg string) string {
	mac := hmac.New(sha1.New, secret)
	mac.Write([]byte(msg))
	return base64.StdEncoding.EncodeToString(mac.Sum(nil))
}

// SetShiftUnlockPIN stores a 4-6 digit shift-only Argon2id unlock hash in Redis (zero DB persistence).
func (h *SeatHub) SetShiftUnlockPIN(ctx context.Context, tid, did, uid, pin string, ttl time.Duration) error {
	if h == nil || h.KV == nil {
		return fmt.Errorf("seat hub kv unavailable")
	}
	if len(pin) < 4 || len(pin) > 6 {
		return NewDomainError(CodeInvalidCredentials, "shift unlock pin must be 4-6 digits")
	}
	for _, r := range pin {
		if r < '0' || r > '9' {
			return NewDomainError(CodeInvalidCredentials, "shift unlock pin must be numeric")
		}
	}
	if ttl <= 0 {
		ttl = 24 * time.Hour
	}
	hashed, err := HashArgon2id(pin)
	if err != nil {
		return err
	}
	return h.KV.SetPX(ctx, shiftUnlockKey(tid, did, uid), hashed, ttl)
}

// ClearShiftUnlockPIN deletes the ephemeral shift PIN on session end or lock reset.
func (h *SeatHub) ClearShiftUnlockPIN(ctx context.Context, tid, did, uid string) error {
	if h == nil || h.KV == nil {
		return nil
	}
	return h.KV.Del(ctx, shiftUnlockKey(tid, did, uid))
}

// VerifyUnlockSecret validates password against userPwdHash (if non-empty) or SSO shift PIN in Redis.
func (h *SeatHub) VerifyUnlockSecret(ctx context.Context, tid, did, uid, userPwdHash, candidate string) (bool, error) {
	if strings.TrimSpace(userPwdHash) != "" {
		return VerifyArgon2id(candidate, userPwdHash)
	}
	if h == nil || h.KV == nil {
		return false, errors.New("seat hub kv unavailable")
	}
	pinHash, err := h.KV.Get(ctx, shiftUnlockKey(tid, did, uid))
	if err != nil {
		return false, nil
	}
	return VerifyArgon2id(candidate, pinHash)
}

// SeatSession models the client/server 180s away_locked + IN_CALL freeze + standby_queued state machine.
type SeatSession struct {
	State           SeatState
	IdleSince       time.Time
	FailedUnlockCnt int
	SealedDraft     []byte
}

// NewSeatSession initializes a SeatSession in ActiveReady or StandbyQueued.
func NewSeatSession(initial SeatState, now time.Time) *SeatSession {
	if initial == "" {
		initial = StateActiveReady
	}
	return &SeatSession{
		State:     initial,
		IdleSince: now,
	}
}

// OnActivity resets the 180s idle timer while in ActiveReady or StandbyQueued.
func (s *SeatSession) OnActivity(now time.Time) {
	if s.State == StateActiveReady || s.State == StateStandbyQueued {
		s.IdleSince = now
	}
}

// OnCallStart freezes the idle timer and transitions ActiveReady -> InCall.
func (s *SeatSession) OnCallStart() {
	if s.State == StateActiveReady || s.State == StateStandbyQueued {
		s.State = StateInCall
	}
}

// OnCallEnd transitions InCall -> ActiveReady and restarts the 180s idle clock.
func (s *SeatSession) OnCallEnd(now time.Time) {
	if s.State == StateInCall {
		s.State = StateActiveReady
		s.IdleSince = now
	}
}

// TickIdle checks if >=180s elapsed (or OS screen locked) outside IN_CALL and locks the session.
// Returns true iff the state transitioned to StateAwayLocked on this tick.
func (s *SeatSession) TickIdle(now time.Time, osLocked bool, draft []byte) bool {
	if s.State == StateInCall || s.State == StateAwayLocked || s.State == StateColdLogin {
		return false
	}
	if !osLocked && now.Sub(s.IdleSince) < IdleLockWindow {
		return false
	}
	s.State = StateAwayLocked
	s.FailedUnlockCnt = 0
	if len(draft) > 0 {
		s.SealedDraft = append([]byte(nil), draft...)
	}
	return true
}

// Unlock processes an unlock attempt from StateAwayLocked; 3 failures transition to StateColdLogin and zero draft.
func (s *SeatSession) Unlock(secretValid, seatAcquired bool, now time.Time) SeatState {
	if s.State != StateAwayLocked {
		return s.State
	}
	if !secretValid {
		s.FailedUnlockCnt++
		if s.FailedUnlockCnt >= MaxUnlockFails {
			s.ForceColdLogin()
		}
		return s.State
	}
	s.FailedUnlockCnt = 0
	s.IdleSince = now
	if seatAcquired {
		s.State = StateActiveReady
	} else {
		s.State = StateStandbyQueued
	}
	return s.State
}

// ForceColdLogin wipes sealed memory draft and moves to ColdLogin.
func (s *SeatSession) ForceColdLogin() {
	ClearBytes(s.SealedDraft)
	s.SealedDraft = nil
	s.FailedUnlockCnt = 0
	s.State = StateColdLogin
}
