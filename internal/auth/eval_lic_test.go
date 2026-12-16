package auth

import (
	"crypto/ed25519"
	"crypto/rand"
	"encoding/base64"
	"encoding/json"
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

func TestEvalLicenseAutoAnchorsAndEnvelopeContract(t *testing.T) {
	fpBM1 := HostHardwareFingerprint("baremetal")
	fpBM2 := HostHardwareFingerprint("baremetal")
	if len(fpBM1) != 64 || fpBM1 != fpBM2 {
		t.Fatalf("HostHardwareFingerprint(baremetal) unstable or wrong len: %q", fpBM1)
	}
	fpVM := HostHardwareFingerprint("virtualized")
	if len(fpVM) != 64 || fpVM == fpBM1 {
		t.Fatalf("HostHardwareFingerprint(virtualized) invalid: %q", fpVM)
	}

	pub, priv, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatalf("GenerateKey: %v", err)
	}
	now := time.Date(2026, 12, 16, 8, 30, 0, 0, time.UTC)

	// Zero anchors auto-collects host anchors and emits a 30-day Unix-second signed .lic envelope.
	blob, claims, err := IssueEvalLicense(priv, "local", "Auto Org", "baremetal", HostAnchors{}, now)
	if err != nil {
		t.Fatalf("IssueEvalLicense auto anchors: %v", err)
	}
	if claims.IssuedAt != now.Unix() || claims.ExpiresAt != now.Add(EvalLicenseDays*24*time.Hour).Unix() {
		t.Fatalf("unexpected unix timestamps: issued=%d expires=%d", claims.IssuedAt, claims.ExpiresAt)
	}

	// Verify envelope JSON shape matches api licenseVerifier.Parse contract (claims + sig_ed25519 + int64 timestamps).
	var env struct {
		Claims    json.RawMessage `json:"claims"`
		SigB64    string          `json:"sig_ed25519"`
		Salt16B64 string          `json:"salt_16b"`
	}
	if err := json.Unmarshal(blob, &env); err != nil {
		t.Fatalf("unmarshal eval envelope: %v", err)
	}
	sigBytes, err := base64.StdEncoding.DecodeString(env.SigB64)
	if err != nil || len(sigBytes) != ed25519.SignatureSize {
		t.Fatalf("invalid sig_ed25519 in envelope: len=%d err=%v", len(sigBytes), err)
	}
	canon, err := CanonicalizeJSON(env.Claims)
	if err != nil {
		t.Fatalf("CanonicalizeJSON claims: %v", err)
	}
	if !ed25519.Verify(pub, canon, sigBytes) {
		t.Fatalf("ed25519.Verify failed on canonicalized claims")
	}

	var rawClaims map[string]json.RawMessage
	if err := json.Unmarshal(env.Claims, &rawClaims); err != nil {
		t.Fatalf("unmarshal rawClaims: %v", err)
	}
	var issuedSec, expiresSec int64
	if err := json.Unmarshal(rawClaims["issued_at"], &issuedSec); err != nil || issuedSec != now.Unix() {
		t.Fatalf("issued_at must be integer unix seconds, got %s (err=%v)", rawClaims["issued_at"], err)
	}
	if err := json.Unmarshal(rawClaims["expires_at"], &expiresSec); err != nil || expiresSec != now.Add(30*24*time.Hour).Unix() {
		t.Fatalf("expires_at must be integer unix seconds, got %s (err=%v)", rawClaims["expires_at"], err)
	}

	// Verify ParseAndVerifyLicense and UnsealBootstrap round-trip.
	licB64 := base64.StdEncoding.EncodeToString(blob)
	parsedClaims, _, err := ParseAndVerifyLicense(pub, licB64)
	if err != nil {
		t.Fatalf("ParseAndVerifyLicense: %v", err)
	}
	if parsedClaims.LicID != claims.LicID || parsedClaims.ExpiresAt != claims.ExpiresAt {
		t.Fatalf("parsed claims mismatch: got %+v want %+v", parsedClaims, claims)
	}
	unsealed, err := UnsealBootstrap(pub, blob, CollectHostAnchors("baremetal"))
	if err != nil {
		t.Fatalf("UnsealBootstrap auto anchors: %v", err)
	}
	unsealed.Clear()

	// Virtualized profile round-trip.
	vmAnchors := HostAnchors{SystemUUID: "VM-SYS-1", DataFSUUID: "VM-DATA-1", PGSystemID: "PG-1001"}
	vmBlob, vmClaims, err := IssueEvalLicense(priv, "local", "VM Org", "virtualized", vmAnchors, now)
	if err != nil {
		t.Fatalf("IssueEvalLicense virtualized: %v", err)
	}
	if vmClaims.Profile != "virtualized" {
		t.Fatalf("vm profile = %q, want virtualized", vmClaims.Profile)
	}
	vmUnsealed, err := UnsealBootstrap(pub, vmBlob, vmAnchors)
	if err != nil {
		t.Fatalf("UnsealBootstrap virtualized: %v", err)
	}
	vmUnsealed.Clear()

	// Invalid private key must fail.
	if _, _, err := IssueEvalLicense(ed25519.PrivateKey("short"), "local", "Org", "baremetal", vmAnchors, now); err == nil {
		t.Fatalf("expected error for invalid private key")
	}
}
