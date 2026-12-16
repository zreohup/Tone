package speech

import (
	"math"
	"testing"
	"time"
)

func synthTonePCM(n int, amp float64) []int16 {
	out := make([]int16, n)
	for i := 0; i < n; i++ {
		out[i] = int16(amp * math.Sin(2.0*math.Pi*440.0*float64(i)/16000.0))
	}
	return out
}

func TestEchoBargeGuardRejectsLowEchoAndAllowsLoudHumanBargeIn(t *testing.T) {
	guard := NewEchoBargeGuard(12.0, 6.0)
	now := time.Now()

	// AI Ch0 active at strong level (~ -9.2 dBFS).
	aiFrame := synthTonePCM(256, 16000)
	ch0DB := guard.ObserveFarEnd(aiFrame, true, now)
	if ch0DB < -12.0 {
		t.Fatalf("expected strong Ch0 dB, got %.2f", ch0DB)
	}

	// PSTN speakerphone echo leaking onto Ch1 at -24 dBFS (attenuated by ~15 dB).
	// Even if VAD returns prob=0.92, nearDB < echoFloorDB + 6 dB MUST reject barge-in.
	echoFrame := synthTonePCM(256, 2800)
	allowed, nearDB, floorDB := guard.AllowBargeIn(echoFrame, 0.92, 0.50, now.Add(20*time.Millisecond))
	if allowed {
		t.Fatalf("expected low-amplitude echo to be rejected (nearDB=%.2f floorDB=%.2f)", nearDB, floorDB)
	}

	// Genuine human customer speaking loudly (~ -6 dBFS, > +6 dB above echo floor) MUST pass barge-in.
	humanFrame := synthTonePCM(256, 22000)
	allowed, nearDB, floorDB = guard.AllowBargeIn(humanFrame, 0.90, 0.50, now.Add(40*time.Millisecond))
	if !allowed {
		t.Fatalf("expected loud human speech to pass barge-in (nearDB=%.2f floorDB=%.2f)", nearDB, floorDB)
	}
}
