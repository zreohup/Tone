package main

import (
	"context"
	"sync"
	"time"
)

const (
	CallStateIdle   = "IDLE"
	CallStateRing   = "RINGING"
	CallStateInCall = "IN_CALL"

	defaultIdlePoll      = 5 * time.Second
	defaultIdleThreshold = 180 * time.Second
	minIdleThreshold     = 60 * time.Second
	maxIdleThreshold     = 600 * time.Second
)

// IdleMonitor polls OS keyboard/mouse idle time and lock events every 5s.
// It freezes and resets the timer during RINGING or IN_CALL and triggers away_locked only in IDLE.
type IdleMonitor struct {
	mu           sync.Mutex
	callState    string
	locked       bool
	threshold    time.Duration
	pollInterval time.Duration
	resumeAt     time.Time
	hasBaseline  bool
	baseOSIdle   float64
	probeIdle    func() (float64, error)
	probeOSLock  func() bool
	nowFn        func() time.Time
	onLock       func(reason string)
}

// NewIdleMonitor constructs a monitor with 5s polling and 180s IDLE threshold.
func NewIdleMonitor(onLock func(reason string)) *IdleMonitor {
	now := time.Now()
	return &IdleMonitor{
		callState:    CallStateIdle,
		threshold:    defaultIdleThreshold,
		pollInterval: defaultIdlePoll,
		resumeAt:     now,
		probeIdle:    SystemIdleSeconds,
		probeOSLock:  IsOSScreenLocked,
		nowFn:        time.Now,
		onLock:       onLock,
	}
}

// SetThreshold updates the idle threshold clamped to [60s, 600s].
func (m *IdleMonitor) SetThreshold(d time.Duration) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if d < minIdleThreshold {
		d = minIdleThreshold
	}
	if d > maxIdleThreshold {
		d = maxIdleThreshold
	}
	m.threshold = d
}

// SetCallState updates the active call state; RINGING/IN_CALL freezes the idle timer.
func (m *IdleMonitor) SetCallState(state string) {
	m.mu.Lock()
	defer m.mu.Unlock()
	switch state {
	case CallStateRing, CallStateInCall:
		m.callState = state
		m.hasBaseline = false
	default:
		wasBusy := m.callState != CallStateIdle
		m.callState = CallStateIdle
		if wasBusy {
			m.resumeAt = m.nowFn()
			if m.probeIdle != nil {
				if secs, err := m.probeIdle(); err == nil {
					m.baseOSIdle = secs
					m.hasBaseline = true
				}
			}
		}
	}
}

// CallState returns the current normalized call state.
func (m *IdleMonitor) CallState() string {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.callState
}

// ResetUnlocked clears locked state after successful unlock or fresh sign-in.
func (m *IdleMonitor) ResetUnlocked() {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.locked = false
	m.resumeAt = m.nowFn()
	if m.probeIdle != nil {
		if secs, err := m.probeIdle(); err == nil {
			m.baseOSIdle = secs
			m.hasBaseline = true
		}
	}
}

// EvaluateOnce evaluates a single idle + OS lock sample and fires onLock if IDLE threshold is reached.
func (m *IdleMonitor) EvaluateOnce(osIdleSec float64, osLocked bool) bool {
	m.mu.Lock()
	if m.callState != CallStateIdle {
		// Freeze and reset timer during active ringing or call.
		m.hasBaseline = false
		m.mu.Unlock()
		return false
	}
	if m.locked {
		m.mu.Unlock()
		return false
	}
	if osLocked {
		m.locked = true
		cb := m.onLock
		m.mu.Unlock()
		if cb != nil {
			cb("os_lock")
		}
		return true
	}

	effective := osIdleSec
	if m.hasBaseline {
		if osIdleSec < m.baseOSIdle {
			// User produced new physical input after call ended; baseline no longer needed.
			m.hasBaseline = false
		} else {
			sinceResume := m.nowFn().Sub(m.resumeAt).Seconds()
			delta := osIdleSec - m.baseOSIdle
			if sinceResume < delta {
				effective = sinceResume
			} else {
				effective = delta
			}
		}
	}

	if effective >= m.threshold.Seconds() {
		m.locked = true
		cb := m.onLock
		m.mu.Unlock()
		if cb != nil {
			cb("idle_180s")
		}
		return true
	}
	m.mu.Unlock()
	return false
}

// Run polls OS idle state until ctx is cancelled.
func (m *IdleMonitor) Run(ctx context.Context) {
	m.mu.Lock()
	interval := m.pollInterval
	m.mu.Unlock()
	if interval <= 0 {
		interval = defaultIdlePoll
	}
	ticker := time.NewTicker(interval)
	defer ticker.Stop()

	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			m.mu.Lock()
			probeIdle := m.probeIdle
			probeLock := m.probeOSLock
			m.mu.Unlock()

			var secs float64
			if probeIdle != nil {
				if s, err := probeIdle(); err == nil {
					secs = s
				}
			}
			osLocked := false
			if probeLock != nil {
				osLocked = probeLock()
			}
			m.EvaluateOnce(secs, osLocked)
		}
	}
}
