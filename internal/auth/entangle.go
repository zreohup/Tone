package auth

import (
	"bytes"
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"os/exec"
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
	LicWrapInfo       = "tone.lic.wrap.v3"
	LicPackKeyInfo    = "tone.key.pack.v3"
	LicQIMKeyInfo     = "tone.key.qim.v3"
	LicONNXKeyInfo    = "tone.key.onnx.v3"
	DBDEKWrapInfo     = "tone.db.dek.v3"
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

// CollectHostAnchors collects real hardware/OS anchors for the requested profile ("baremetal" or "virtualized").
// On Linux it reads SMBIOS DMI IDs, /proc/cpuinfo, statfs/data UUIDs, and /sys/class/net physical PCIe NIC MACs;
// on macOS it reads IOPlatformUUID/IOPlatformSerialNumber, sysctl CPU/model, statfs Fsid, and physical NIC MACs;
// falling back cleanly to hostname/env overrides when hardware sysfs probes are unavailable.
func CollectHostAnchors(profile string) HostAnchors {
	var out HostAnchors
	host, _ := os.Hostname()
	if host == "" {
		host = "tone-host"
	}

	switch runtime.GOOS {
	case "linux":
		out.SystemUUID = firstNonEmptyFile(
			"/sys/class/dmi/id/product_uuid",
			"/etc/machine-id",
		)
		boardSerial := firstNonEmptyFile("/sys/class/dmi/id/board_serial")
		boardUUID := firstNonEmptyFile("/sys/class/dmi/id/board_uuid")
		if boardSerial != "" || boardUUID != "" {
			out.BoardID = strings.TrimSpace(boardUUID + ":" + boardSerial)
		} else {
			out.BoardID = out.SystemUUID
		}
		out.CPUID = readLinuxCPUID()
		out.RootFSUUID = firstNonEmpty(readStatfsID("/"), readFirstDiskUUID("/dev/disk/by-uuid"))
		out.DataFSUUID = firstNonEmpty(
			strings.TrimSpace(os.Getenv("TONE_DATA_UUID")),
			readStatfsID("/var/lib/tone"),
			out.RootFSUUID,
		)
		if macs, err := CollectPhysicalNICMACs("/sys/class/net"); err == nil && len(macs) > 0 {
			out.PhysicalMAC = macs[0]
		}
	case "darwin":
		platUUID, platSerial := readDarwinIOPlatform()
		out.SystemUUID = firstNonEmpty(platUUID, readSysctl("kern.uuid"))
		out.BoardID = firstNonEmpty(platSerial, out.SystemUUID)
		out.CPUID = firstNonEmpty(readSysctl("machdep.cpu.brand_string"), readSysctl("hw.model"))
		out.RootFSUUID = readStatfsID("/")
		out.DataFSUUID = firstNonEmpty(strings.TrimSpace(os.Getenv("TONE_DATA_UUID")), readStatfsID("/var/lib/tone"), out.RootFSUUID)
		out.PhysicalMAC = firstPhysicalNetMAC()
	default:
		out.SystemUUID = firstNonEmpty(strings.TrimSpace(os.Getenv("TONE_SYSTEM_UUID")), host)
		out.BoardID = out.SystemUUID
		out.CPUID = runtime.GOOS + "/" + runtime.GOARCH
		out.RootFSUUID = firstNonEmpty(strings.TrimSpace(os.Getenv("TONE_DATA_UUID")), host)
		out.DataFSUUID = out.RootFSUUID
		out.PhysicalMAC = firstPhysicalNetMAC()
	}

	out.PGSystemID = firstNonEmpty(
		strings.TrimSpace(os.Getenv("TONE_PG_SYSID")),
		firstNonEmptyFile("/var/lib/tone/pg_sysid"),
		out.DataFSUUID,
		host,
	)

	// Ensure deterministic non-empty anchors if running in stripped containers.
	out.SystemUUID = firstNonEmpty(out.SystemUUID, host)
	out.BoardID = firstNonEmpty(out.BoardID, out.SystemUUID)
	out.CPUID = firstNonEmpty(out.CPUID, runtime.GOOS+"/"+runtime.GOARCH)
	out.RootFSUUID = firstNonEmpty(out.RootFSUUID, host)
	out.DataFSUUID = firstNonEmpty(out.DataFSUUID, out.RootFSUUID)
	out.PhysicalMAC = firstNonEmpty(out.PhysicalMAC, firstPhysicalNetMAC(), "02:00:00:00:00:01")

	switch strings.ToLower(strings.TrimSpace(profile)) {
	case "baremetal":
		return HostAnchors{
			BoardID:     out.BoardID,
			CPUID:       out.CPUID,
			RootFSUUID:  out.RootFSUUID,
			PhysicalMAC: out.PhysicalMAC,
		}
	case "virtualized":
		return HostAnchors{
			SystemUUID: out.SystemUUID,
			DataFSUUID: out.DataFSUUID,
			PGSystemID: out.PGSystemID,
		}
	default:
		return out
	}
}

func firstNonEmpty(vals ...string) string {
	for _, v := range vals {
		if trimmed := strings.TrimSpace(v); trimmed != "" {
			return trimmed
		}
	}
	return ""
}

func firstNonEmptyFile(paths ...string) string {
	for _, p := range paths {
		if b, err := os.ReadFile(p); err == nil {
			if s := strings.TrimSpace(string(b)); s != "" {
				return s
			}
		}
	}
	return ""
}

func readStatfsID(path string) string {
	var st unix.Statfs_t
	if err := unix.Statfs(path, &st); err != nil {
		return ""
	}
	return fmt.Sprintf("%08x-%08x", uint32(st.Fsid.Val[0]), uint32(st.Fsid.Val[1]))
}

func readFirstDiskUUID(dir string) string {
	ents, err := os.ReadDir(dir)
	if err != nil || len(ents) == 0 {
		return ""
	}
	names := make([]string, 0, len(ents))
	for _, e := range ents {
		if n := strings.TrimSpace(e.Name()); n != "" {
			names = append(names, n)
		}
	}
	sort.Strings(names)
	if len(names) == 0 {
		return ""
	}
	return names[0]
}

func readLinuxCPUID() string {
	raw, err := os.ReadFile("/proc/cpuinfo")
	if err != nil {
		return runtime.GOARCH
	}
	var vendor, family, model, stepping string
	for _, line := range strings.Split(string(raw), "\n") {
		k, v, ok := strings.Cut(line, ":")
		if !ok {
			continue
		}
		k = strings.TrimSpace(k)
		v = strings.TrimSpace(v)
		switch k {
		case "vendor_id":
			if vendor == "" {
				vendor = v
			}
		case "cpu family":
			if family == "" {
				family = v
			}
		case "model":
			if model == "" {
				model = v
			}
		case "stepping":
			if stepping == "" {
				stepping = v
			}
		}
	}
	sig := strings.Trim(strings.Join([]string{vendor, family, model, stepping}, ":"), ":")
	if sig == "" {
		return runtime.GOARCH
	}
	return sig
}

func readDarwinIOPlatform() (uuidStr, serialStr string) {
	ctx, cancel := context.WithTimeout(context.Background(), 1500*time.Millisecond)
	defer cancel()
	out, err := exec.CommandContext(ctx, "ioreg", "-rd1", "-c", "IOPlatformExpertDevice").Output()
	if err != nil {
		return "", ""
	}
	for _, line := range strings.Split(string(out), "\n") {
		if strings.Contains(line, `"IOPlatformUUID"`) {
			if _, val, ok := strings.Cut(line, "="); ok {
				uuidStr = strings.Trim(strings.TrimSpace(val), `"`)
			}
		} else if strings.Contains(line, `"IOPlatformSerialNumber"`) {
			if _, val, ok := strings.Cut(line, "="); ok {
				serialStr = strings.Trim(strings.TrimSpace(val), `"`)
			}
		}
	}
	return uuidStr, serialStr
}

func readSysctl(name string) string {
	ctx, cancel := context.WithTimeout(context.Background(), 1000*time.Millisecond)
	defer cancel()
	out, err := exec.CommandContext(ctx, "sysctl", "-n", name).Output()
	if err != nil {
		return ""
	}
	return strings.TrimSpace(string(out))
}

func firstPhysicalNetMAC() string {
	ifaces, err := net.Interfaces()
	if err != nil {
		return ""
	}
	var macs []string
	for _, ifc := range ifaces {
		if ifc.Flags&net.FlagLoopback != 0 || len(ifc.HardwareAddr) < 6 {
			continue
		}
		skip := false
		for _, pfx := range []string{"lo", "docker", "br-", "veth", "tun", "tap", "wg", "virbr", "utun", "awdl", "llw", "gif", "stf", "anpi", "bridge"} {
			if strings.HasPrefix(ifc.Name, pfx) {
				skip = true
				break
			}
		}
		if skip {
			continue
		}
		mac := strings.ToLower(ifc.HardwareAddr.String())
		if mac != "" && mac != "00:00:00:00:00:00" {
			macs = append(macs, mac)
		}
	}
	sort.Strings(macs)
	if len(macs) == 0 {
		return ""
	}
	return macs[0]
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

// ParseAndVerifyLicense decodes a base64 (or raw JSON) .lic payload, canonicalizes claims via RFC 8785,
// verifies the Ed25519 signature against pub, and returns parsed claims and envelope.
func ParseAndVerifyLicense(pub ed25519.PublicKey, licBase64 string) (LicClaims, LicEnvelope, error) {
	trimmed := strings.TrimSpace(licBase64)
	if trimmed == "" {
		return LicClaims{}, LicEnvelope{}, NewDomainError(CodePoPSignatureInvalid, "empty license payload")
	}
	var rawEnv []byte
	if strings.HasPrefix(trimmed, "{") {
		rawEnv = []byte(trimmed)
	} else {
		var err error
		rawEnv, err = decodeBase64Flexible(trimmed)
		if err != nil {
			return LicClaims{}, LicEnvelope{}, WrapDomainError(CodePoPSignatureInvalid, "invalid license base64 encoding", err)
		}
	}
	canon, claims, env, err := parseAndVerifyEnvelope(pub, rawEnv)
	if err != nil {
		return LicClaims{}, LicEnvelope{}, err
	}
	env.Claims = json.RawMessage(canon)
	return claims, env, nil
}

func parseAndVerifyEnvelope(pub ed25519.PublicKey, rawEnv []byte) ([]byte, LicClaims, LicEnvelope, error) {
	if len(pub) != ed25519.PublicKeySize {
		return nil, LicClaims{}, LicEnvelope{}, fmt.Errorf("invalid ed25519 public key")
	}
	var env LicEnvelope
	if err := json.Unmarshal(rawEnv, &env); err != nil {
		return nil, LicClaims{}, LicEnvelope{}, fmt.Errorf("decode lic envelope: %w", err)
	}
	if len(env.Salt16) != 16 {
		return nil, LicClaims{}, LicEnvelope{}, fmt.Errorf("invalid license salt length")
	}
	canon, err := CanonicalizeJSON(env.Claims)
	if err != nil {
		return nil, LicClaims{}, LicEnvelope{}, err
	}
	if !ed25519.Verify(pub, canon, env.SigEd25519) {
		return nil, LicClaims{}, LicEnvelope{}, NewDomainError(CodePoPSignatureInvalid, "license ed25519 signature invalid")
	}
	var claims LicClaims
	if err := json.Unmarshal(canon, &claims); err != nil {
		return nil, LicClaims{}, LicEnvelope{}, fmt.Errorf("decode lic claims: %w", err)
	}
	return canon, claims, env, nil
}

// ParseLicensePubKeys parses comma-separated 32-byte hex Ed25519 public keys (primary,secondary...).
func ParseLicensePubKeys(csvHex string) ([]ed25519.PublicKey, error) {
	var keys []ed25519.PublicKey
	for _, part := range strings.Split(csvHex, ",") {
		trimmed := strings.TrimSpace(part)
		if trimmed == "" {
			continue
		}
		raw, err := hex.DecodeString(trimmed)
		if err != nil || len(raw) != ed25519.PublicKeySize {
			return nil, fmt.Errorf("invalid ed25519 license public key hex")
		}
		keys = append(keys, ed25519.PublicKey(raw))
	}
	return keys, nil
}

// ParseAndVerifyLicenseAny verifies a .lic payload against primary or any rotated secondary Ed25519 public key.
func ParseAndVerifyLicenseAny(pubs []ed25519.PublicKey, licBase64 string) (LicClaims, LicEnvelope, error) {
	if len(pubs) == 0 {
		return LicClaims{}, LicEnvelope{}, fmt.Errorf("no license public keys configured")
	}
	var lastErr error
	for _, pub := range pubs {
		claims, env, err := ParseAndVerifyLicense(pub, licBase64)
		if err == nil {
			return claims, env, nil
		}
		lastErr = err
	}
	return LicClaims{}, LicEnvelope{}, lastErr
}

// UnsealBootstrap verifies Ed25519, unwraps M_asset via HKDF+XChaCha20-Poly1305, derives working keys,
// and immediately zeroes M_asset. Any 1-bit tamper or skipped verify fails AEAD decryption cleanly.
func UnsealBootstrap(pub ed25519.PublicKey, rawEnv []byte, anchors HostAnchors) (UnsealedAssets, error) {
	canon, claims, env, err := parseAndVerifyEnvelope(pub, rawEnv)
	if err != nil {
		return UnsealedAssets{}, err
	}
	return unsealAfterVerify(canon, claims, env, anchors)
}

// UnsealBootstrapAny verifies and unseals a .lic payload against primary or rotated secondary public keys.
func UnsealBootstrapAny(pubs []ed25519.PublicKey, rawEnv []byte, anchors HostAnchors) (UnsealedAssets, error) {
	if len(pubs) == 0 {
		return UnsealedAssets{}, fmt.Errorf("no license public keys configured")
	}
	var lastErr error
	for _, pub := range pubs {
		assets, err := UnsealBootstrap(pub, rawEnv, anchors)
		if err == nil {
			return assets, nil
		}
		lastErr = err
	}
	return UnsealedAssets{}, lastErr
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
	r := hkdf.New(sha256.New, tenantAnchor, []byte("tone.db.salt.v3"), []byte(DBDEKWrapInfo))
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
	r := hkdf.New(sha256.New, tenantAnchor, []byte("tone.db.salt.v3"), []byte(DBDEKWrapInfo))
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
