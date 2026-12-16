package auth

import (
	"crypto/ed25519"
	"crypto/rand"
	"strings"
	"testing"
	"time"
)

func TestEvalLicenseHardwareBoundAndClampClock(t *testing.T) {
	pub, priv, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatalf("GenerateKey: %v", err)
	}
	anchors := HostAnchors{
		BoardID:     "MB-EVAL-001",
		CPUID:       "INTEL-6-142-12",
		RootFSUUID:  "FS-ROOT-EVAL-01",
		PhysicalMAC: "aa:bb:cc:dd:ee:ff",
	}

	fp1 := HostFingerprintSHA256("baremetal", anchors)
	fp2 := HostFingerprintSHA256("baremetal", anchors)
	if len(fp1) != 64 || fp1 != fp2 {
		t.Fatalf("HostFingerprintSHA256 unstable or wrong len: %q", fp1)
	}
	otherAnchors := anchors
	otherAnchors.BoardID = "MB-OTHER-999"
	if HostFingerprintSHA256("baremetal", otherAnchors) == fp1 {
		t.Fatalf("HostFingerprintSHA256 did not change when anchor changed")
	}

	now := time.Date(2026, 12, 16, 12, 0, 0, 0, time.UTC)
	blob, claims, err := IssueEvalLicense(priv, "local", "Demo Org", "baremetal", anchors, now)
	if err != nil {
		t.Fatalf("IssueEvalLicense: %v", err)
	}
	if claims.Edition != "onprem" || claims.GraceDays != 0 || !strings.HasPrefix(claims.LicID, "eval_") {
		t.Fatalf("unexpected eval claims: %+v", claims)
	}
	wantExp := now.Add(EvalLicenseDays * 24 * time.Hour).Unix()
	if claims.ExpiresAt != wantExp {
		t.Fatalf("ExpiresAt = %d, want %d", claims.ExpiresAt, wantExp)
	}

	// Unseal succeeds on matching host anchors.
	unsealed, err := UnsealBootstrap(pub, blob, anchors)
	if err != nil {
		t.Fatalf("UnsealBootstrap eval: %v", err)
	}
	defer unsealed.Clear()

	// Unseal fails when 2+ anchors differ (different machine).
	wrongHost := HostAnchors{
		BoardID:     "OTHER-BOARD",
		CPUID:       "OTHER-CPU",
		RootFSUUID:  anchors.RootFSUUID,
		PhysicalMAC: anchors.PhysicalMAC,
	}
	if _, err := UnsealBootstrap(pub, blob, wrongHost); err == nil {
		t.Fatalf("expected hardware mismatch unseal failure")
	}

	// Day 1: active.
	day1 := EvaluateLicenseClock(claims, now.Add(24*time.Hour), now, nil, 24*time.Hour)
	if day1.Level != LevelL0Active || !day1.AllowOutboundBatch {
		t.Fatalf("day1 eval = %+v", day1)
	}

	// Day 20 (10 days left <= 15d): warn.
	day20 := EvaluateLicenseClock(claims, now.Add(20*24*time.Hour), now.Add(19*24*time.Hour), nil, 24*time.Hour)
	if day20.Level != LevelL1Warn || !day20.AllowOutboundBatch {
		t.Fatalf("day20 eval = %+v", day20)
	}

	// Day 31 (past 30-day eval with 0 grace): L3 restricted outbound, inbound & playback preserved.
	day31 := EvaluateLicenseClock(claims, now.Add(31*24*time.Hour), now.Add(30*24*time.Hour), nil, 24*time.Hour)
	if day31.Level != LevelL3Restricted || day31.AllowOutboundBatch || !day31.AllowInbound || !day31.AllowPlaybackAndVerify {
		t.Fatalf("day31 eval = %+v", day31)
	}

	// Clock rollback > 10m -> L3 restricted.
	rollback := EvaluateLicenseClock(claims, now.Add(5*24*time.Hour), now.Add(10*24*time.Hour), nil, time.Minute)
	if !rollback.ClockRollback || rollback.Level != LevelL3Restricted || rollback.AllowOutboundBatch {
		t.Fatalf("rollback eval = %+v", rollback)
	}

	// Forward 2036 clock poison -> rejected.
	poison := EvaluateLicenseClock(claims, time.Date(2036, 1, 1, 0, 0, 0, 0, time.UTC), now, nil, time.Minute)
	if !poison.ClockPoisonRejected {
		t.Fatalf("poison eval = %+v", poison)
	}
}
