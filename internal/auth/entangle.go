package auth

import (
	"bytes"
	"crypto/ed25519"
	"crypto/rand"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"runtime"
	"sort"
	"strconv"
	"strings"
	"time"

	"golang.org/x/crypto/chacha20poly1305"
	"golang.org/x/crypto/hkdf"
	"golang.org/x/sys/unix"
)

const (
	LicWrapInfo       = "vox.lic.wrap.v3"
	LicPackKeyInfo    = "vox.key.pack.v3"
	LicQIMKeyInfo     = "vox.key.qim.v3"
	LicONNXKeyInfo    = "vox.key.onnx.v3"
	DBDEKWrapInfo     = "vox.db.dek.v3"
	LicGraceDays      = 30
	MigrationGraceDur = 72 * time.Hour
	ClockSkewMargin   = 10 * time.Minute
)

// LicenseLevel represents the 4-tier non-locking degradation state.
type LicenseLevel string

const (
	LevelL0Active     LicenseLevel = "L0_active"
	LevelL1Warn       LicenseLevel = "L1_warn"
	LevelL2Grace      LicenseLevel = "L2_grace"
	LevelL3Restricted LicenseLevel = "L3_restricted"
)

// LicClaims captures the RFC 8785 canonicalized license payload fields.
type LicClaims struct {
	Edition    string   `json:"edition"`
	ExpiresAt  int64    `json:"expires_at"`
	GraceDays  int      `json:"grace_days"`
	IssuedAt   int64    `json:"issued_at"`
	LicID      string   `json:"lic_id"`
	MaxDevices int      `json:"max_devices"`
	MaxLines   int      `json:"max_lines"`
	MaxSeats   int      `json:"max_seats"`
	OrgName    string   `json:"org_name"`
	Packs      []string `json:"packs"`
	Profile    string   `json:"profile"`
	Tag16      int      `json:"tag16"`
	TenantID   string   `json:"tenant_id"`
	VDISlots   int      `json:"vdi_slots"`
	Ver        int      `json:"ver"`
}

// WrappedSlot stores a per-anchor XChaCha20-Poly1305 wrapped M_asset.
type WrappedSlot struct {
	Nonce      []byte `json:"nonce"`
	Ciphertext []byte `json:"ciphertext"`
}

// LicEnvelope represents the full signed and hardware-coupled .lic container.
type LicEnvelope struct {
	Claims     json.RawMessage `json:"claims"`
	SigEd25519 []byte          `json:"sig_ed25519"`
	Salt16     []byte          `json:"salt_16b"`
	Slots      [4]WrappedSlot  `json:"slots"`
}

// HostAnchors contains machine-bound hardware or virtualized anchors.
type HostAnchors struct {
	// Baremetal 4 anchors:
	BoardID     string
	CPUID       string
	RootFSUUID  string
	PhysicalMAC string

	// Virtualized 3 anchors:
	SystemUUID string
	DataFSUUID string
	PGSystemID string
}

// UnsealedAssets holds working domain keys derived from M_asset (which is immediately zeroed).
type UnsealedAssets struct {
	Claims         LicClaims
	CanonicalJSON  []byte
	MatchedSlot    int
	MigrationGrace bool
	KPack          [32]byte
	KQIM           [32]byte
	KONNX          [32]byte
}

// Clear physically zeroes all derived key material.
func (u *UnsealedAssets) Clear() {
	ClearBytes(u.KPack[:])
	ClearBytes(u.KQIM[:])
	ClearBytes(u.KONNX[:])
}

// ClearBytes physically zeroes b in memory and retains liveness across the wipe.
func ClearBytes(b []byte) {
	if len(b) == 0 {
		return
	}
	clear(b)
	runtime.KeepAlive(b)
}

// LockSecretBytes pins secret memory pages against swapping where OS limits permit.
func LockSecretBytes(b []byte) error {
	if len(b) == 0 {
		return nil
	}
	return unix.Mlock(b)
}

// UnlockSecretBytes releases mlock after wiping secret memory.
func UnlockSecretBytes(b []byte) error {
	if len(b) == 0 {
		return nil
	}
	ClearBytes(b)
	return unix.Munlock(b)
}

// CanonicalizeJSON implements RFC 8785 JCS canonicalization (recursive key sort, zero whitespace).
func CanonicalizeJSON(raw []byte) ([]byte, error) {
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.UseNumber()
	var v any
	if err := dec.Decode(&v); err != nil {
		return nil, fmt.Errorf("jcs decode: %w", err)
	}
	if err := dec.Decode(&struct{}{}); !errors.Is(err, io.EOF) {
		return nil, fmt.Errorf("jcs trailing tokens")
	}
	var buf bytes.Buffer
	if err := writeJCSValue(&buf, v); err != nil {
		return nil, err
	}
	return buf.Bytes(), nil
}

func writeJCSValue(buf *bytes.Buffer, v any) error {
	switch val := v.(type) {
	case nil:
		buf.WriteString("null")
	case bool:
		if val {
			buf.WriteString("true")
		} else {
			buf.WriteString("false")
		}
	case json.Number:
		// Normalize numeric representation per RFC 8785.
		s := val.String()
		if f, err := strconv.ParseFloat(s, 64); err == nil {
			if i, iErr := val.Int64(); iErr == nil && float64(i) == f {
				buf.WriteString(strconv.FormatInt(i, 10))
				return nil
			}
			buf.WriteString(strconv.FormatFloat(f, 'g', -1, 64))
			return nil
		}
		buf.WriteString(s)
	case string:
		b, err := json.Marshal(val)
		if err != nil {
			return err
		}
		buf.Write(b)
	case []any:
		buf.WriteByte('[')
		for i, item := range val {
			if i > 0 {
				buf.WriteByte(',')
			}
			if err := writeJCSValue(buf, item); err != nil {
				return err
			}
		}
		buf.WriteByte(']')
	case map[string]any:
		keys := make([]string, 0, len(val))
		for k := range val {
			keys = append(keys, k)
		}
		sort.Strings(keys)
		buf.WriteByte('{')
		for i, k := range keys {
			if i > 0 {
				buf.WriteByte(',')
			}
			kb, err := json.Marshal(k)
			if err != nil {
				return err
			}
			buf.Write(kb)
			buf.WriteByte(':')
			if err := writeJCSValue(buf, val[k]); err != nil {
				return err
			}
		}
		buf.WriteByte('}')
	default:
		return fmt.Errorf("unsupported jcs type %T", v)
	}
	return nil
}

// IsPhysicalNetIface validates permanent physical NIC eligibility (rejects docker/br/veth/tun virtual links).
func IsPhysicalNetIface(name string, hasDeviceSymlink bool, sysType int) bool {
	if !hasDeviceSymlink || sysType != 1 {
		return false
	}
	for _, pfx := range []string{"lo", "docker", "br-", "veth", "tun", "tap", "wg", "virbr"} {
		if strings.HasPrefix(name, pfx) {
			return false
		}
	}
	return true
}

// CollectPhysicalNICMACs inspects /sys/class/net on Linux hosts to extract sorted physical NIC MAC addresses.
func CollectPhysicalNICMACs(sysClassNet string) ([]string, error) {
	if sysClassNet == "" {
		sysClassNet = "/sys/class/net"
	}
	entries, err := os.ReadDir(sysClassNet)
	if err != nil {
		return nil, err
	}
	var macs []string
	for _, ent := range entries {
		name := ent.Name()
		devPath := filepath.Join(sysClassNet, name, "device")
		_, devErr := os.Stat(devPath)
		typeRaw, tErr := os.ReadFile(filepath.Join(sysClassNet, name, "type"))
		if tErr != nil {
			continue
		}
		sysType, convErr := strconv.Atoi(strings.TrimSpace(string(typeRaw)))
		if convErr != nil {
			continue
		}
		if !IsPhysicalNetIface(name, devErr == nil, sysType) {
			continue
		}
		addrRaw, aErr := os.ReadFile(filepath.Join(sysClassNet, name, "address"))
		if aErr != nil {
			continue
		}
		mac := strings.ToLower(strings.TrimSpace(string(addrRaw)))
		if mac != "" && mac != "00:00:00:00:00:00" {
			macs = append(macs, mac)
		}
	}
	sort.Strings(macs)
	return macs, nil
}

// ComputeSlotHashes computes the 4 anchor slot hashes for baremetal (C(4,3)) or virtualized (3-anchor + 72h slot 3).
func ComputeSlotHashes(profile string, a HostAnchors) ([4][32]byte, error) {
	var out [4][32]byte
	switch profile {
	case "baremetal":
		if a.BoardID == "" || a.CPUID == "" || a.RootFSUUID == "" || a.PhysicalMAC == "" {
			return out, fmt.Errorf("baremetal profile requires all 4 hardware anchors")
		}
		combos := [4][]string{
			{a.BoardID, a.CPUID, a.RootFSUUID},
			{a.BoardID, a.CPUID, a.PhysicalMAC},
			{a.BoardID, a.RootFSUUID, a.PhysicalMAC},
			{a.CPUID, a.RootFSUUID, a.PhysicalMAC},
		}
		for i, c := range combos {
			out[i] = sha256.Sum256([]byte("bm|" + strconv.Itoa(i) + "|" + strings.Join(c, "|")))
		}
		return out, nil
	case "virtualized":
		if a.DataFSUUID == "" || a.PGSystemID == "" {
			return out, fmt.Errorf("virtualized profile requires data_fs_uuid and pg_system_id")
		}
		for i := 0; i < 3; i++ {
			out[i] = sha256.Sum256([]byte("vm|" + strconv.Itoa(i) + "|" + a.SystemUUID + "|" + a.DataFSUUID + "|" + a.PGSystemID))
		}
		// Slot 3 binds only (DataFSUUID, PGSystemID) to enable 72h cold-migration grace when SystemUUID changes.
		out[3] = sha256.Sum256([]byte("vm|3|" + a.DataFSUUID + "|" + a.PGSystemID))
		return out, nil
	default:
		return out, fmt.Errorf("unsupported hardware anchor profile %q", profile)
	}
}

func deriveWrapKey(slotHash [32]byte, canonSHA256 [32]byte, salt16 []byte) ([32]byte, error) {
	var ikm [64]byte
	copy(ikm[0:32], slotHash[:])
	copy(ikm[32:64], canonSHA256[:])
	defer ClearBytes(ikm[:])

	r := hkdf.New(sha256.New, ikm[:], salt16, []byte(LicWrapInfo))
	var kWrap [32]byte
	if _, err := io.ReadFull(r, kWrap[:]); err != nil {
		return kWrap, fmt.Errorf("hkdf wrap key: %w", err)
	}
	return kWrap, nil
}

func deriveAssetSubkey(mAsset []byte, salt16 []byte, info string) ([32]byte, error) {
	var out [32]byte
	r := hkdf.New(sha256.New, mAsset, salt16, []byte(info))
	if _, err := io.ReadFull(r, out[:]); err != nil {
		return out, fmt.Errorf("hkdf %s: %w", info, err)
	}
	return out, nil
}

// SealLicense signs canonical claims with Ed25519 and wraps 32B M_asset into 4 hardware anchor slots.
func SealLicense(priv ed25519.PrivateKey, claims LicClaims, anchors HostAnchors, mAsset []byte) ([]byte, error) {
	if len(priv) != ed25519.PrivateKeySize {
		return nil, fmt.Errorf("invalid ed25519 private key")
	}
	if len(mAsset) != 32 {
		return nil, fmt.Errorf("mAsset must be 32 bytes")
	}
	if len(claims.Packs) == 0 {
		claims.Packs = []string{"default"}
	}
	rawClaims, err := json.Marshal(claims)
	if err != nil {
		return nil, err
	}
	canon, err := CanonicalizeJSON(rawClaims)
	if err != nil {
		return nil, err
	}
	canonHash := sha256.Sum256(canon)
	sig := ed25519.Sign(priv, canon)

	salt16 := make([]byte, 16)
	if _, err := rand.Read(salt16); err != nil {
		return nil, err
	}
	slotHashes, err := ComputeSlotHashes(claims.Profile, anchors)
	if err != nil {
		return nil, err
	}

	env := LicEnvelope{
		Claims:     json.RawMessage(canon),
		SigEd25519: sig,
		Salt16:     salt16,
	}
	for i := 0; i < 4; i++ {
		kWrap, kErr := deriveWrapKey(slotHashes[i], canonHash, salt16)
		if kErr != nil {
			return nil, kErr
		}
		aead, aErr := chacha20poly1305.NewX(kWrap[:])
		ClearBytes(kWrap[:])
		if aErr != nil {
			return nil, aErr
		}
		nonce := make([]byte, chacha20poly1305.NonceSizeX)
		if _, nErr := rand.Read(nonce); nErr != nil {
			return nil, nErr
		}
		ct := aead.Seal(nil, nonce, mAsset, canon)
		env.Slots[i] = WrappedSlot{Nonce: nonce, Ciphertext: ct}
	}
	return json.Marshal(env)
}

// UnsealBootstrap verifies Ed25519, unwraps M_asset via HKDF+XChaCha20-Poly1305, derives working keys,
// and immediately zeroes M_asset. Any 1-bit tamper or skipped verify fails AEAD decryption cleanly.
func UnsealBootstrap(pub ed25519.PublicKey, rawEnv []byte, anchors HostAnchors) (UnsealedAssets, error) {
	if len(pub) != ed25519.PublicKeySize {
		return UnsealedAssets{}, fmt.Errorf("invalid ed25519 public key")
	}
	var env LicEnvelope
	if err := json.Unmarshal(rawEnv, &env); err != nil {
		return UnsealedAssets{}, fmt.Errorf("decode lic envelope: %w", err)
	}
	if len(env.Salt16) != 16 {
		return UnsealedAssets{}, fmt.Errorf("invalid license salt length")
	}
	canon, err := CanonicalizeJSON(env.Claims)
	if err != nil {
		return UnsealedAssets{}, err
	}
	if !ed25519.Verify(pub, canon, env.SigEd25519) {
		return UnsealedAssets{}, NewDomainError(CodePoPSignatureInvalid, "license ed25519 signature invalid")
	}
	var claims LicClaims
	if err := json.Unmarshal(canon, &claims); err != nil {
		return UnsealedAssets{}, fmt.Errorf("decode lic claims: %w", err)
	}
	return unsealAfterVerify(canon, claims, env, anchors)
}

// unsealWithSkippedVerifyForTest isolates cryptographic coupling against binary NOP tampering.
func unsealWithoutSigCheck(rawEnv []byte, anchors HostAnchors) (UnsealedAssets, error) {
	var env LicEnvelope
	if err := json.Unmarshal(rawEnv, &env); err != nil {
		return UnsealedAssets{}, err
	}
	canon, err := CanonicalizeJSON(env.Claims)
	if err != nil {
		return UnsealedAssets{}, err
	}
	var claims LicClaims
	if err := json.Unmarshal(canon, &claims); err != nil {
		return UnsealedAssets{}, err
	}
	return unsealAfterVerify(canon, claims, env, anchors)
}

func unsealAfterVerify(canon []byte, claims LicClaims, env LicEnvelope, anchors HostAnchors) (UnsealedAssets, error) {
	slotHashes, err := ComputeSlotHashes(claims.Profile, anchors)
	if err != nil {
		return UnsealedAssets{}, err
	}
	canonHash := sha256.Sum256(canon)
	var mAsset []byte
	matchedSlot := -1
	for i := 0; i < 4; i++ {
		slot := env.Slots[i]
		if len(slot.Nonce) != chacha20poly1305.NonceSizeX || len(slot.Ciphertext) == 0 {
			continue
		}
		kWrap, kErr := deriveWrapKey(slotHashes[i], canonHash, env.Salt16)
		if kErr != nil {
			continue
		}
		aead, aErr := chacha20poly1305.NewX(kWrap[:])
		ClearBytes(kWrap[:])
		if aErr != nil {
			continue
		}
		pt, oErr := aead.Open(nil, slot.Nonce, slot.Ciphertext, canon)
		if oErr == nil && len(pt) == 32 {
			mAsset = pt
			matchedSlot = i
			break
		}
		ClearBytes(pt)
	}
	if matchedSlot < 0 {
		return UnsealedAssets{}, NewDomainError(CodePoPSignatureInvalid, "license hardware anchor unseal failed")
	}
	defer ClearBytes(mAsset)

	kPack, err := deriveAssetSubkey(mAsset, env.Salt16, LicPackKeyInfo)
	if err != nil {
		return UnsealedAssets{}, err
	}
	kQIM, err := deriveAssetSubkey(mAsset, env.Salt16, LicQIMKeyInfo)
	if err != nil {
		return UnsealedAssets{}, err
	}
	kONNX, err := deriveAssetSubkey(mAsset, env.Salt16, LicONNXKeyInfo)
	if err != nil {
		return UnsealedAssets{}, err
	}

	return UnsealedAssets{
		Claims:         claims,
		CanonicalJSON:  canon,
		MatchedSlot:    matchedSlot,
		MigrationGrace: claims.Profile == "virtualized" && matchedSlot == 3,
		KPack:          kPack,
		KQIM:           kQIM,
		KONNX:          kONNX,
	}, nil
}

// WrapDEK wraps database DEK_db using a permanent tenant anchor (zero expires_at or time.Now coupling).
func WrapDEK(tenantAnchor, dek []byte) ([]byte, error) {
	if len(tenantAnchor) < 16 || len(dek) != 32 {
		return nil, fmt.Errorf("invalid tenant anchor or dek size")
	}
	r := hkdf.New(sha256.New, tenantAnchor, []byte("vox.db.salt.v3"), []byte(DBDEKWrapInfo))
	var k [32]byte
	if _, err := io.ReadFull(r, k[:]); err != nil {
		return nil, err
	}
	defer ClearBytes(k[:])
	aead, err := chacha20poly1305.NewX(k[:])
	if err != nil {
		return nil, err
	}
	nonce := make([]byte, chacha20poly1305.NonceSizeX)
	if _, err := rand.Read(nonce); err != nil {
		return nil, err
	}
	ct := aead.Seal(nil, nonce, dek, []byte(DBDEKWrapInfo))
	out := make([]byte, len(nonce)+len(ct))
	copy(out, nonce)
	copy(out[len(nonce):], ct)
	return out, nil
}

// UnwrapDEK unwraps DEK_db independently of license expiration or wall clock.
func UnwrapDEK(tenantAnchor, wrapped []byte) ([]byte, error) {
	if len(tenantAnchor) < 16 || len(wrapped) <= chacha20poly1305.NonceSizeX {
		return nil, fmt.Errorf("invalid wrapped dek")
	}
	r := hkdf.New(sha256.New, tenantAnchor, []byte("vox.db.salt.v3"), []byte(DBDEKWrapInfo))
	var k [32]byte
	if _, err := io.ReadFull(r, k[:]); err != nil {
		return nil, err
	}
	defer ClearBytes(k[:])
	aead, err := chacha20poly1305.NewX(k[:])
	if err != nil {
		return nil, err
	}
	nonce := wrapped[:chacha20poly1305.NonceSizeX]
	ct := wrapped[chacha20poly1305.NonceSizeX:]
	return aead.Open(nil, nonce, ct, []byte(DBDEKWrapInfo))
}

// ClockEval captures ClampClock monotonic evaluation and L0-L3 non-locking capabilities.
type ClockEval struct {
	Level                     LicenseLevel `json:"level"`
	ClockPoisonRejected       bool         `json:"clock_poison_rejected"`
	ClockRollback             bool         `json:"clock_rollback"`
	NextMaxSeenAt             time.Time    `json:"next_max_seen_at"`
	AllowOutboundBatch        bool         `json:"allow_outbound_batch"`
	AllowInbound              bool         `json:"allow_inbound"`
	AllowUrgentTransfer       bool         `json:"allow_urgent_transfer"`
	AllowSingleUrgentCallback bool         `json:"allow_single_urgent_callback"`
	AllowPlaybackAndVerify    bool         `json:"allow_playback_and_verify"`
}

// ClampClock validates wallNow against maxSeenAt + monoDelta and returns L0-L3 degradation rights.
// L3 strictly disables batch outbound dialing while permanently preserving inbound, 0.1s urgent transfer,
// single urgent callback, and dual-track playback + seal verification.
func ClampClock(wallNow, maxSeenAt, expiresAt time.Time, graceUntil *time.Time, monoDelta time.Duration) ClockEval {
	if monoDelta < 0 {
		monoDelta = 0
	}
	eval := ClockEval{
		Level:                     LevelL0Active,
		NextMaxSeenAt:             maxSeenAt,
		AllowOutboundBatch:        true,
		AllowInbound:              true,
		AllowUrgentTransfer:       true,
		AllowSingleUrgentCallback: true,
		AllowPlaybackAndVerify:    true,
	}

	// Reject forward NTP poison (e.g. jump to 2036).
	if !maxSeenAt.IsZero() && wallNow.After(maxSeenAt.Add(monoDelta).Add(ClockSkewMargin)) {
		eval.ClockPoisonRejected = true
		return eval
	}

	// Detect deliberate clock rollback > 10m -> L3 restricted.
	if !maxSeenAt.IsZero() && wallNow.Add(ClockSkewMargin).Before(maxSeenAt) {
		eval.ClockRollback = true
		eval.Level = LevelL3Restricted
		eval.AllowOutboundBatch = false
		return eval
	}

	if wallNow.After(maxSeenAt) {
		eval.NextMaxSeenAt = wallNow
	}

	graceLimit := expiresAt.Add(LicGraceDays * 24 * time.Hour)
	switch {
	case wallNow.After(graceLimit):
		eval.Level = LevelL3Restricted
		eval.AllowOutboundBatch = false
	case wallNow.After(expiresAt):
		eval.Level = LevelL2Grace
	case graceUntil != nil && !wallNow.After(*graceUntil):
		eval.Level = LevelL2Grace
	case !expiresAt.IsZero() && expiresAt.Sub(wallNow) <= 15*24*time.Hour:
		eval.Level = LevelL1Warn
	default:
		eval.Level = LevelL0Active
	}
	return eval
}

// MonotonicAnchor pairs process boot wall clock with Go monotonic clock for 60s ticks.
type MonotonicAnchor struct {
	BootWall time.Time
	BootMono time.Time
}

// NewMonotonicAnchor records boot wall and monotonic clocks.
func NewMonotonicAnchor() MonotonicAnchor {
	now := time.Now()
	return MonotonicAnchor{BootWall: now.UTC(), BootMono: now}
}

// Elapsed returns monotonic duration since anchor creation.
func (a MonotonicAnchor) Elapsed(now time.Time) time.Duration {
	if now.IsZero() {
		now = time.Now()
	}
	return now.Sub(a.BootMono)
}
