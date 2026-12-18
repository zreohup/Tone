package seal

import (
	"bytes"
	"encoding/hex"
	"math"
	"math/rand"
	"net/netip"
	"path/filepath"
	"testing"
)

func TestPropVaultRestartAndSubkeyDeterminism(t *testing.T) {
	rng := rand.New(rand.NewSource(2026121601))
	for i := 0; i < 60; i++ {
		keyPath := filepath.Join(t.TempDir(), "secrets", "seal_secret")
		t.Setenv("TONE_SEAL_KEY", "")
		t.Setenv("TONE_SEAL_KEY_PREV", "")
		t.Setenv("TONE_SEAL_KEY_FILE", "")

		v1, err := EnsureOrLoadVault(keyPath)
		if err != nil {
			t.Fatalf("iter %d: EnsureOrLoadVault create: %v", i, err)
		}
		tid := "t_" + randHex(rng, 6)
		dek := make([]byte, 32)
		rng.Read(dek)
		dekWrap, err := v1.WrapDEK(tid, dek)
		if err != nil {
			t.Fatalf("iter %d: WrapDEK: %v", i, err)
		}
		aad := CredAAD{
			TenantID:  tid,
			Kind:      "cred:tts",
			ManagedBy: "tenant",
			RecordID:  "rec_" + randHex(rng, 4),
		}
		pt := make([]byte, 1+rng.Intn(256))
		rng.Read(pt)
		ct, err := v1.SealSecret(dekWrap, aad, pt)
		if err != nil {
			t.Fatalf("iter %d: SealSecret: %v", i, err)
		}
		subA1, err := v1.DeriveSubkey(PurposeTOTPAES256, 32)
		if err != nil {
			t.Fatalf("iter %d: DeriveSubkey A: %v", i, err)
		}
		subB1, err := v1.DeriveSubkey(PurposeLicEd25519, 32)
		if err != nil {
			t.Fatalf("iter %d: DeriveSubkey B: %v", i, err)
		}
		if bytes.Equal(subA1, subB1) {
			t.Fatalf("iter %d: domain separation violated between distinct subkey purposes", i)
		}
		v1.Close()

		// Simulated process restart reading only persisted keyPath.
		v2, err := EnsureOrLoadVault(keyPath)
		if err != nil {
			t.Fatalf("iter %d: EnsureOrLoadVault reload: %v", i, err)
		}
		if err := v2.BorrowSecret(dekWrap, aad, ct, func(got []byte) error {
			if !bytes.Equal(got, pt) {
				t.Fatalf("iter %d: plaintext mismatch after restart", i)
			}
			return nil
		}); err != nil {
			t.Fatalf("iter %d: BorrowSecret after restart: %v", i, err)
		}
		subA2, err := v2.DeriveSubkey(PurposeTOTPAES256, 32)
		if err != nil {
			t.Fatalf("iter %d: DeriveSubkey reload: %v", i, err)
		}
		if !bytes.Equal(subA1, subA2) {
			t.Fatalf("iter %d: DeriveSubkey not deterministic across restart", i)
		}
		v2.Close()
	}
}

func TestPropVaultAADNonMalleability(t *testing.T) {
	rng := rand.New(rand.NewSource(2026121602))
	kek := make([]byte, 32)
	rng.Read(kek)
	v, err := NewVault(kek, nil)
	if err != nil {
		t.Fatalf("NewVault: %v", err)
	}
	defer v.Close()

	for i := 0; i < 200; i++ {
		tid := "t_" + randHex(rng, 4)
		dek := make([]byte, 32)
		rng.Read(dek)
		dekWrap, err := v.WrapDEK(tid, dek)
		if err != nil {
			t.Fatalf("WrapDEK: %v", err)
		}
		aad := CredAAD{
			TenantID:  tid,
			Kind:      "cred:tts",
			ManagedBy: "tenant",
			RecordID:  "id_" + randHex(rng, 4),
		}
		pt := make([]byte, 16+rng.Intn(64))
		rng.Read(pt)
		ct, err := v.SealSecret(dekWrap, aad, pt)
		if err != nil {
			t.Fatalf("SealSecret: %v", err)
		}

		// Mutate each AAD dimension independently (including Wave 11 provider_cred vs cred:tts bug).
		mutants := []CredAAD{
			{TenantID: tid + "_other", Kind: aad.Kind, ManagedBy: aad.ManagedBy, RecordID: aad.RecordID},
			{TenantID: aad.TenantID, Kind: "provider_cred", ManagedBy: aad.ManagedBy, RecordID: aad.RecordID},
			{TenantID: aad.TenantID, Kind: aad.Kind, ManagedBy: "ops", RecordID: aad.RecordID},
			{TenantID: aad.TenantID, Kind: aad.Kind, ManagedBy: aad.ManagedBy, RecordID: aad.RecordID + "_x"},
		}
		for mIdx, badAAD := range mutants {
			if err := v.BorrowSecret(dekWrap, badAAD, ct, func([]byte) error { return nil }); err == nil {
				t.Fatalf("iter %d mutant %d: BorrowSecret succeeded with mutated AAD %+v", i, mIdx, badAAD)
			}
		}
	}
}

func TestPropVaultKEKRotationAndZeroing(t *testing.T) {
	rng := rand.New(rand.NewSource(2026121603))
	for i := 0; i < 80; i++ {
		k1 := make([]byte, 32)
		k2 := make([]byte, 32)
		rng.Read(k1)
		rng.Read(k2)
		if bytes.Equal(k1, k2) {
			k2[0] ^= 0xFF
		}

		v1, err := NewVault(k1, nil)
		if err != nil {
			t.Fatalf("v1: %v", err)
		}
		tid := "org_" + randHex(rng, 4)
		dek := make([]byte, 32)
		rng.Read(dek)
		wrap1, err := v1.WrapDEK(tid, dek)
		if err != nil {
			t.Fatalf("WrapDEK: %v", err)
		}
		aad := CredAAD{TenantID: tid, Kind: "trunk", ManagedBy: "tenant", RecordID: "trk_1"}
		pt := []byte("secret_" + randHex(rng, 12))
		ct, err := v1.SealSecret(wrap1, aad, pt)
		if err != nil {
			t.Fatalf("SealSecret: %v", err)
		}
		v1.Close()

		// Rotate: k2 primary + k1 previous -> RewrapDEK.
		vRot, err := NewVault(k2, k1)
		if err != nil {
			t.Fatalf("vRot: %v", err)
		}
		wrap2, changed, err := vRot.RewrapDEK(tid, wrap1)
		if err != nil {
			t.Fatalf("RewrapDEK: %v", err)
		}
		if !changed {
			t.Fatalf("iter %d: expected RewrapDEK changed=true", i)
		}
		vRot.Close()

		// Drop k1 completely: k2-only must still open ct and BorrowSecret must zero buffer after return.
		v2, err := NewVault(k2, nil)
		if err != nil {
			t.Fatalf("v2: %v", err)
		}
		var borrowedSlice []byte
		if err := v2.BorrowSecret(wrap2, aad, ct, func(plain []byte) error {
			if !bytes.Equal(plain, pt) {
				t.Fatalf("iter %d: BorrowSecret plaintext mismatch", i)
			}
			borrowedSlice = plain
			return nil
		}); err != nil {
			t.Fatalf("BorrowSecret: %v", err)
		}
		for idx, b := range borrowedSlice {
			if b != 0 {
				t.Fatalf("iter %d: BorrowSecret failed to zero byte %d (got 0x%02x)", i, idx, b)
			}
		}
		v2.Close()
	}
}

func TestPropNetPolicySSRFInvariants(t *testing.T) {
	rng := rand.New(rand.NewSource(2026121604))
	cloud := DefaultNetPolicy("cloud")
	onprem := DefaultNetPolicy("onprem")
	blockedPorts := []uint16{8081, 18080, 5432, 6379, 17830}

	for i := 0; i < 200; i++ {
		// Random link-local metadata 169.254.x.y + IPv4-mapped IPv6 form.
		v4Meta := netip.AddrFrom4([4]byte{169, 254, byte(rng.Intn(256)), byte(rng.Intn(256))})
		v6MappedMeta := netip.AddrFrom16([16]byte{0, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0xff, 0xff, 169, 254, v4Meta.As4()[2], v4Meta.As4()[3]})
		if err := cloud.CheckAddr(v4Meta, 443); err == nil {
			t.Fatalf("cloud allowed metadata v4 %s", v4Meta)
		}
		if err := cloud.CheckAddr(v6MappedMeta, 443); err == nil {
			t.Fatalf("cloud allowed mapped metadata v6 %s", v6MappedMeta)
		}
		if err := onprem.CheckAddr(v4Meta, 443); err == nil {
			t.Fatalf("onprem allowed metadata v4 %s", v4Meta)
		}
		if err := onprem.CheckAddr(v6MappedMeta, 443); err == nil {
			t.Fatalf("onprem allowed mapped metadata v6 %s", v6MappedMeta)
		}

		// Random RFC1918 10.x.y.z + IPv4-mapped IPv6 form.
		v4Priv := netip.AddrFrom4([4]byte{10, byte(rng.Intn(256)), byte(rng.Intn(256)), byte(1 + rng.Intn(254))})
		v6MappedPriv := netip.AddrFrom16([16]byte{0, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0xff, 0xff, 10, v4Priv.As4()[1], v4Priv.As4()[2], v4Priv.As4()[3]})
		if err := cloud.CheckAddr(v4Priv, 443); err == nil {
			t.Fatalf("cloud allowed RFC1918 %s", v4Priv)
		}
		if err := cloud.CheckAddr(v6MappedPriv, 443); err == nil {
			t.Fatalf("cloud allowed mapped RFC1918 %s", v6MappedPriv)
		}
		if err := onprem.CheckAddr(v4Priv, 8000); err != nil {
			t.Fatalf("onprem unexpectedly blocked LAN compute %s:8000: %v", v4Priv, err)
		}

		// Internal control ports blocked in BOTH editions even on public/LAN IPs.
		bp := blockedPorts[i%len(blockedPorts)]
		if err := onprem.CheckAddr(v4Priv, bp); err == nil {
			t.Fatalf("onprem allowed blocked internal port %d", bp)
		}
		if err := cloud.CheckAddr(netip.MustParseAddr("1.1.1.1"), bp); err == nil {
			t.Fatalf("cloud allowed blocked internal port %d", bp)
		}
	}
}

func TestPropQIM51BitWatermarkRoundtrip(t *testing.T) {
	rng := rand.New(rand.NewSource(2026121605))
	kQIM := make([]byte, 32)
	rng.Read(kQIM)

	for i := 0; i < 60; i++ {
		tag16 := uint16(rng.Intn(65536))
		wm32 := int32(rng.Uint32()) // exercises both positive and negative int32 (MSB=1)
		pcm := make([]int16, SampleRate8k)
		amp := float64(500 + rng.Intn(8000))
		freq := 300.0 + float64(rng.Intn(1800))
		for s := range pcm {
			v := amp * math.Sin(2*math.Pi*freq*float64(s)/float64(SampleRate8k))
			pcm[s] = int16(v)
		}
		if err := EmbedLeftQIM(pcm, kQIM, tag16, wm32); err != nil {
			t.Fatalf("iter %d: EmbedLeftQIM: %v", i, err)
		}
		_, gotTag, gotWM, _, err := ExtractLeftQIM(pcm, kQIM, tag16)
		if err != nil {
			t.Fatalf("iter %d (tag=%d wm=%d amp=%.0f): ExtractLeftQIM: %v", i, tag16, wm32, amp, err)
		}
		if gotTag != tag16 || gotWM != wm32 {
			t.Fatalf("iter %d: watermark mismatch got (%d,%d) want (%d,%d)", i, gotTag, gotWM, tag16, wm32)
		}
	}

	// Hard-assert NAT64 (RFC 6052 / RFC 8215) cannot bypass SSRF rules in either edition.
	nat64Blocked := []string{
		"64:ff9b::169.254.169.254",
		"64:ff9b::127.0.0.1",
		"64:ff9b::10.0.0.1",
		"64:ff9b:1::169.254.169.254",
	}
	for _, raw := range nat64Blocked {
		a := netip.MustParseAddr(raw)
		if err := DefaultNetPolicy("cloud").CheckAddr(a, 80); err == nil {
			t.Fatalf("NAT64 SSRF bypass in cloud: %s was allowed", raw)
		}
	}
	if err := DefaultNetPolicy("onprem").CheckAddr(netip.MustParseAddr("64:ff9b::169.254.169.254"), 80); err == nil {
		t.Fatalf("NAT64 metadata bypass in onprem was allowed")
	}
	if err := DefaultNetPolicy("onprem").CheckAddr(netip.MustParseAddr("64:ff9b:1::1"), 80); err == nil {
		t.Fatalf("NAT64 local-use prefix in onprem was allowed")
	}

	// Verify 51-bit BCH watermark survives even 100% clipped DC 32767 PCM.
	clipped := make([]int16, SampleRate8k)
	for i := range clipped {
		clipped[i] = 32767
	}
	if err := EmbedLeftQIM(clipped, kQIM, 0x1234, -42); err != nil {
		t.Fatalf("Clipped32767 EmbedLeftQIM: %v", err)
	}
	_, gTag, gWM, _, exErr := ExtractLeftQIM(clipped, kQIM, 0x1234)
	if exErr != nil || gTag != 0x1234 || gWM != -42 {
		t.Fatalf("Clipped32767 ExtractLeftQIM failed: tag=0x%x wm=%d err=%v", gTag, gWM, exErr)
	}
}

func randHex(rng *rand.Rand, nBytes int) string {
	b := make([]byte, nBytes)
	rng.Read(b)
	return hex.EncodeToString(b)
}

// TestPropLocalOmniNetPolicyInvariants verifies I-3 across 300 randomized IPv4/IPv6/port/URL inputs
// and probes Counterexample #2 (trailing-dot FQDN "localhost.").
func TestPropLocalOmniNetPolicyInvariants(t *testing.T) {
	rng := rand.New(rand.NewSource(2026121708))
	onprem := DefaultNetPolicy("onprem")
	cloud := DefaultNetPolicy("cloud")
	protectedPorts := []uint16{8081, 18080, 5432, 6379, 17830}

	// Protected internal ports must ALWAYS be blocked on any private or loopback IP.
	for _, port := range protectedPorts {
		for _, ipStr := range []string{"127.0.0.1", "10.0.0.1", "192.168.1.5", "::1", "fc00::1"} {
			if err := onprem.CheckLocalOmniAddr(netip.MustParseAddr(ipStr), port); err == nil {
				t.Fatalf("onprem CheckLocalOmniAddr allowed protected port %d on %s", port, ipStr)
			}
		}
	}

	// Random public IPv4 addresses must ALWAYS be rejected in onprem mode.
	for i := 0; i < 200; i++ {
		ip := netip.AddrFrom4([4]byte{
			byte(1 + rng.Intn(223)),
			byte(rng.Intn(256)),
			byte(rng.Intn(256)),
			byte(1 + rng.Intn(254)),
		})
		if ip.IsLoopback() || ip.IsPrivate() || prefixCGNAT.Contains(ip) ||
			ip.IsLinkLocalUnicast() || ip.IsMulticast() || ip.IsUnspecified() {
			continue
		}
		if err := onprem.CheckLocalOmniAddr(ip, 8007); err == nil {
			t.Fatalf("iter %d: onprem CheckLocalOmniAddr allowed public IP %s", i, ip)
		}
		// IPv4-mapped IPv6 form must also be rejected.
		mapped := netip.AddrFrom16([16]byte{0, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0xff, 0xff, ip.As4()[0], ip.As4()[1], ip.As4()[2], ip.As4()[3]})
		if err := onprem.CheckLocalOmniAddr(mapped, 8007); err == nil {
			t.Fatalf("iter %d: onprem CheckLocalOmniAddr allowed IPv4-mapped public IP %s", i, mapped)
		}
	}

	// Property I-3a/b: trailing-dot FQDN "https://localhost.:8007" must be blocked in cloud mode.
	if err := cloud.CheckURL("https://localhost.:8007"); err == nil {
		t.Fatalf("cloud.CheckURL(\"https://localhost.:8007\") allowed trailing-dot localhost")
	}
	if err := cloud.CheckLocalOmniURL("https://localhost.:8007"); err == nil {
		t.Fatalf("cloud.CheckLocalOmniURL(\"https://localhost.:8007\") allowed trailing-dot localhost")
	}
}
