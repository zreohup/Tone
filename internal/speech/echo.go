package speech

import (
	"math"
	"sync"
	"time"
)

const (
	DefaultEchoAttenDB  = 12.0
	DefaultEchoMarginDB = 6.0
	DefaultEchoTailDur  = 200 * time.Millisecond
)

// EchoBargeGuard prevents PSTN speakerphone echo from self-interrupting AI Ch0 playback.
// When Ch0 is active (or within the 200ms acoustic echo tail), Ch1 barge-in requires both
// VAD speech probability >= threshold AND near-end RMS energy >= +6 dB above the attenuated Ch0 baseline.
type EchoBargeGuard struct {
	mu           sync.Mutex
	echoAttenDB  float64
	echoMarginDB float64
	tailDur      time.Duration
	farEndDB     float64
	farEndActive bool
	lastFarAt    time.Time
}

// NewEchoBargeGuard initializes an echo-aware barge-in guard.
func NewEchoBargeGuard(echoAttenDB, marginDB float64) *EchoBargeGuard {
	if echoAttenDB <= 0 {
		echoAttenDB = DefaultEchoAttenDB
	}
	if marginDB <= 0 {
		marginDB = DefaultEchoMarginDB
	}
	return &EchoBargeGuard{
		echoAttenDB:  echoAttenDB,
		echoMarginDB: marginDB,
		tailDur:      DefaultEchoTailDur,
		farEndDB:     -96.0,
	}
}

// FrameRMSDB returns short-term RMS energy in dBFS for a PCM16 slice.
func FrameRMSDB(pcm []int16) float64 {
	if len(pcm) == 0 {
		return -96.0
	}
	var sumSq float64
	for _, s := range pcm {
		f := float64(s) / 32768.0
		sumSq += f * f
	}
	rms := math.Sqrt(sumSq / float64(len(pcm)))
	if rms < 1e-5 {
		return -96.0
	}
	return 20.0 * math.Log10(rms)
}

// ObserveFarEnd updates the smoothed Ch0 (AI downlink) energy baseline.
func (g *EchoBargeGuard) ObserveFarEnd(ch0PCM []int16, active bool, now time.Time) float64 {
	if now.IsZero() {
		now = time.Now()
	}
	db := FrameRMSDB(ch0PCM)
	g.mu.Lock()
	defer g.mu.Unlock()
	if active && db > -60.0 {
		if !g.farEndActive || db > g.farEndDB {
			g.farEndDB = db
		} else {
			g.farEndDB = 0.7*g.farEndDB + 0.3*db
		}
		g.farEndActive = true
		g.lastFarAt = now
	} else if g.farEndActive && now.Sub(g.lastFarAt) > g.tailDur {
		g.farEndActive = false
		g.farEndDB = -96.0
	}
	return g.farEndDB
}

// FarEndState returns the current tracked Ch0 RMS dBFS and whether echo gating is active.
func (g *EchoBargeGuard) FarEndState(now time.Time) (ch0DB float64, active bool) {
	if now.IsZero() {
		now = time.Now()
	}
	g.mu.Lock()
	defer g.mu.Unlock()
	if g.farEndActive && now.Sub(g.lastFarAt) <= g.tailDur {
		return g.farEndDB, true
	}
	return -96.0, false
}

// AllowBargeIn evaluates whether Ch1 audio passes both VAD probability and the +6 dB echo margin.
func (g *EchoBargeGuard) AllowBargeIn(ch1PCM []int16, vadProb, vadThreshold float32, now time.Time) (allowed bool, nearDB, echoFloorDB float64) {
	nearDB = FrameRMSDB(ch1PCM)
	ch0DB, active := g.FarEndState(now)
	echoFloorDB = ch0DB - g.echoAttenDB
	if vadProb < vadThreshold {
		return false, nearDB, echoFloorDB
	}
	if active && ch0DB > -60.0 && nearDB < echoFloorDB+g.echoMarginDB {
		return false, nearDB, echoFloorDB
	}
	return true, nearDB, echoFloorDB
}
