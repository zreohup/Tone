package auth

import (
	"crypto/ed25519"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"strings"
	"time"
)

const (
	EvalLicenseDays = 30
	EvalLicenseTier = "eval_30d"
)

// HostFingerprintSHA256 computes a deterministic 64-character lowercase hex SHA-256 fingerprint
// over the host's hardware anchors for the given profile ("baremetal" or "virtualized").
func HostFingerprintSHA256(profile string, anchors HostAnchors) string {
	prof := normalizeAnchorProfile(profile)
	var canonical string
	if prof == "virtualized" {
		canonical = strings.Join([]string{
			"tone-fp-v1",
			prof,
			strings.TrimSpace(anchors.SystemUUID),
			strings.TrimSpace(anchors.DataFSUUID),
			strings.TrimSpace(anchors.PGSystemID),
		}, "|")
	} else {
		canonical = strings.Join([]string{
			"tone-fp-v1",
			prof,
			strings.TrimSpace(anchors.BoardID),
			strings.TrimSpace(anchors.CPUID),
			strings.TrimSpace(anchors.RootFSUUID),
			strings.TrimSpace(anchors.PhysicalMAC),
		}, "|")
	}
	sum := sha256.Sum256([]byte(canonical))
	return hex.EncodeToString(sum[:])
}

// HostHardwareFingerprint collects the current host's anchors for profile ("baremetal" or "virtualized")
// and returns its deterministic 64-character lowercase hex SHA-256 fingerprint.
func HostHardwareFingerprint(profile string) string {
	prof := normalizeAnchorProfile(profile)
	return HostFingerprintSHA256(prof, CollectHostAnchors(prof))
}

// IssueEvalLicense mints a 30-day hardware-bound onprem evaluation .lic envelope signed with priv.
// If anchors is empty, it automatically collects the current host's hardware anchors for profile.
func IssueEvalLicense(priv ed25519.PrivateKey, tenantID, orgName, profile string, anchors HostAnchors, now time.Time) ([]byte, LicClaims, error) {
	if len(priv) != ed25519.PrivateKeySize {
		return nil, LicClaims{}, fmt.Errorf("invalid ed25519 private key")
	}
	if now.IsZero() {
		now = time.Now().UTC()
	} else {
		now = now.UTC()
	}
	prof := normalizeAnchorProfile(profile)
	if anchors == (HostAnchors{}) {
		anchors = CollectHostAnchors(prof)
	}
	tid := strings.TrimSpace(tenantID)
	if tid == "" {
		tid = "local"
	}
	org := strings.TrimSpace(orgName)
	if org == "" {
		org = "Tone Evaluation"
	}

	var idRand [8]byte
	if _, err := rand.Read(idRand[:]); err != nil {
		return nil, LicClaims{}, err
	}
	claims := LicClaims{
		Edition:    "onprem",
		IssuedAt:   now.Unix(),
		ExpiresAt:  now.Add(EvalLicenseDays * 24 * time.Hour).Unix(),
		GraceDays:  0,
		LicID:      "eval_" + hex.EncodeToString(idRand[:]),
		MaxDevices: 20,
		MaxLines:   8,
		MaxSeats:   10,
		OrgName:    org,
		Packs:      []string{"default"},
		Profile:    prof,
		Tag16:      1,
		TenantID:   tid,
		VDISlots:   2,
		Ver:        3,
	}

	mAsset := make([]byte, 32)
	defer ClearBytes(mAsset)
	if _, err := rand.Read(mAsset); err != nil {
		return nil, LicClaims{}, err
	}
	blob, err := SealLicense(priv, claims, anchors, mAsset)
	if err != nil {
		return nil, LicClaims{}, err
	}
	return blob, claims, nil
}

// EvaluateLicenseClock applies ClampClock monotonic watermarking while honoring claims.GraceDays
// (0 grace days for 30-day evaluation licenses, commercial grace window otherwise) without locking
// inbound calls, urgent transfer, or recording verification in L3.
func EvaluateLicenseClock(claims LicClaims, wallNow, maxSeenAt time.Time, graceUntil *time.Time, monoDelta time.Duration) ClockEval {
	var expiresAt time.Time
	if claims.ExpiresAt > 0 {
		expiresAt = time.Unix(claims.ExpiresAt, 0).UTC()
	}
	eval := ClampClock(wallNow, maxSeenAt, expiresAt, graceUntil, monoDelta)
	if eval.ClockPoisonRejected || eval.ClockRollback || expiresAt.IsZero() {
		return eval
	}

	isEval := strings.HasPrefix(claims.LicID, "eval_")
	graceDays := claims.GraceDays
	if graceDays < 0 {
		graceDays = 0
	}
	if !isEval && graceDays == 0 {
		graceDays = LicGraceDays
	}

	graceLimit := expiresAt.Add(time.Duration(graceDays) * 24 * time.Hour)
	switch {
	case wallNow.After(graceLimit):
		eval.Level = LevelL3Restricted
		eval.AllowOutboundBatch = false
	case wallNow.After(expiresAt):
		eval.Level = LevelL2Grace
		eval.AllowOutboundBatch = true
	case graceUntil != nil && !wallNow.After(*graceUntil):
		eval.Level = LevelL2Grace
		eval.AllowOutboundBatch = true
	case expiresAt.Sub(wallNow) <= 15*24*time.Hour:
		eval.Level = LevelL1Warn
		eval.AllowOutboundBatch = true
	default:
		eval.Level = LevelL0Active
		eval.AllowOutboundBatch = true
	}
	return eval
}

func normalizeAnchorProfile(profile string) string {
	switch strings.ToLower(strings.TrimSpace(profile)) {
	case "virtualized":
		return "virtualized"
	default:
		return "baremetal"
	}
}
