package trunk

import (
	"fmt"
	"testing"
	"time"
)

func TestCurfewWindowBoundaries(t *testing.T) {
	cst := time.FixedZone("CST", 8*3600)
	gate := NewGate(DefaultPolicy(cst))

	cases := []struct {
		hour      int
		min       int
		wantBlock bool
	}{
		{hour: 7, min: 59, wantBlock: true},
		{hour: 8, min: 29, wantBlock: true},
		{hour: 8, min: 30, wantBlock: false},
		{hour: 11, min: 59, wantBlock: false},
		{hour: 12, min: 0, wantBlock: true},
		{hour: 13, min: 59, wantBlock: true},
		{hour: 14, min: 0, wantBlock: false},
		{hour: 20, min: 59, wantBlock: false},
		{hour: 21, min: 0, wantBlock: true},
		{hour: 23, min: 45, wantBlock: true},
	}

	for _, tc := range cases {
		ts := time.Date(2026, 12, 14, tc.hour, tc.min, 0, 0, cst)
		dec := gate.EvaluateAndReserve(fmt.Sprintf("1380000%02d%02d", tc.hour, tc.min), ts)
		if tc.wantBlock {
			if dec.Allowed || dec.Code != DenyCurfewWindow || dec.RetryAfter <= 0 {
				t.Fatalf("at %02d:%02d expected DenyCurfewWindow, got %+v", tc.hour, tc.min, dec)
			}
		} else if !dec.Allowed {
			t.Fatalf("at %02d:%02d expected Allowed=true, got %+v", tc.hour, tc.min, dec)
		}
	}
}

func TestSingleNumberCPSCooldown24hCapAndTrunkCPS(t *testing.T) {
	cst := time.FixedZone("CST", 8*3600)
	policy := DefaultPolicy(cst)
	policy.MaxTrunkCPS = 3
	policy.MaxNumberCPS = 1
	policy.MaxAttempts24h = 2
	policy.MinRedialGap = 2 * time.Hour
	gate := NewGate(policy)

	base := time.Date(2026, 12, 14, 9, 0, 0, 0, cst)

	// First dial to +86-138-1234-5678 succeeds.
	d1 := gate.EvaluateAndReserve("+86 138-1234-5678", base)
	if !d1.Allowed || d1.AttemptsLast24 != 1 {
		t.Fatalf("first dial failed: %+v", d1)
	}

	// Immediate second dial 200ms later (even formatted without +86) hits single-number CPS limit.
	dBurst := gate.EvaluateAndReserve("13812345678", base.Add(200*time.Millisecond))
	if dBurst.Allowed || dBurst.Code != DenyNumberCPS {
		t.Fatalf("expected DenyNumberCPS on 200ms burst, got %+v", dBurst)
	}

	// Dial 30 minutes later hits 2h minimum redial cooldown.
	dCool := gate.EvaluateAndReserve("13812345678", base.Add(30*time.Minute))
	if dCool.Allowed || dCool.Code != DenyNumberCooldown {
		t.Fatalf("expected DenyNumberCooldown at +30m, got %+v", dCool)
	}

	// Dial 2h05m later (11:05 CST, outside curfew) succeeds as attempt #2 of 2.
	d2 := gate.EvaluateAndReserve("13812345678", base.Add(2*time.Hour+5*time.Minute))
	if !d2.Allowed || d2.AttemptsLast24 != 2 {
		t.Fatalf("second dial at +2h05m failed: %+v", d2)
	}

	// Third dial within 24h (16:00 CST) hits 24h max attempts cap.
	dCap := gate.EvaluateAndReserve("13812345678", base.Add(7*time.Hour))
	if dCap.Allowed || dCap.Code != DenyNumber24hCap {
		t.Fatalf("expected DenyNumber24hCap on 3rd attempt in 24h, got %+v", dCap)
	}

	// After 24h + 1m from attempt #1 (next day 09:01 CST), rolling 24h slot expires and allows redial.
	dNextDay := gate.EvaluateAndReserve("13812345678", base.Add(24*time.Hour+time.Minute))
	if !dNextDay.Allowed {
		t.Fatalf("expected 24h window expiry to permit redial next day, got %+v", dNextDay)
	}

	// Trunk CPS check: fire 3 distinct numbers within 100ms at 10:00 CST next day -> 4th blocked by DenyTrunkCPS.
	t0 := time.Date(2026, 12, 15, 10, 0, 0, 0, cst)
	for i := 0; i < 3; i++ {
		dec := gate.EvaluateAndReserve(fmt.Sprintf("1390000111%d", i), t0.Add(time.Duration(i*10)*time.Millisecond))
		if !dec.Allowed {
			t.Fatalf("trunk dial %d unexpectedly denied: %+v", i, dec)
		}
	}
	dTrunk := gate.EvaluateAndReserve("13900001119", t0.Add(50*time.Millisecond))
	if dTrunk.Allowed || dTrunk.Code != DenyTrunkCPS {
		t.Fatalf("expected DenyTrunkCPS on 4th dial in 1s window, got %+v", dTrunk)
	}

	// 1.01s after t0, trunk CPS sliding window frees capacity.
	dRecovered := gate.EvaluateAndReserve("13900001119", t0.Add(1010*time.Millisecond))
	if !dRecovered.Allowed {
		t.Fatalf("expected trunk CPS recovery after 1s window, got %+v", dRecovered)
	}
}
