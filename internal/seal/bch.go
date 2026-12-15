package seal

import "errors"

const (
	// BCH(63, 51, t=2) under primitive polynomial x^6 + x + 1 (0x43).
	BCHCodewordBits  = 63
	BCHInfoBits      = 51
	BCHParityBits    = 12
	WatermarkVersion = uint8(0b010)

	bchPrimPoly = 0x43 // x^6 + x + 1
	bchMask51   = (uint64(1) << BCHInfoBits) - 1
	bchMask12   = (uint64(1) << BCHParityBits) - 1
)

var (
	ErrBCHUncorrectable = errors.New("seal: bch(63,51) exceeded 2-bit error correction capacity")
	ErrWatermarkVersion = errors.New("seal: unsupported watermark protocol version")

	gfAlphaTo [64]uint8
	gfIndexOf [64]int8
	bchGen13  uint64
)

func init() {
	// Construct GF(2^6) log/antilog tables modulo x^6 + x + 1.
	x := uint8(1)
	for i := 0; i < 63; i++ {
		gfAlphaTo[i] = x
		gfIndexOf[x] = int8(i)
		x <<= 1
		if (x & 0x40) != 0 {
			x ^= bchPrimPoly
		}
	}
	gfAlphaTo[63] = 0
	gfIndexOf[0] = -1

	// Minimal polynomial m3(x) = prod_{j in {3, 6, 12, 24, 48, 33}} (x + alpha^j) over GF(2).
	// Compute coefficients in GF(2^6) and verify they lie in {0, 1}.
	roots := [6]int{3, 6, 12, 24, 48, 33}
	var poly [7]uint8
	poly[0] = 1
	for _, r := range roots {
		alphaR := gfAlphaTo[r]
		var next [7]uint8
		for deg := 6; deg >= 0; deg-- {
			if poly[deg] == 0 {
				continue
			}
			if deg+1 <= 6 {
				next[deg+1] ^= poly[deg]
			}
			next[deg] ^= gfMul(poly[deg], alphaR)
		}
		poly = next
	}
	var m3 uint64
	for deg := 0; deg <= 6; deg++ {
		if (poly[deg] & 1) != 0 {
			m3 |= uint64(1) << deg
		}
	}

	// Generator polynomial g(x) = m1(x) * m3(x) over GF(2), degree 12.
	bchGen13 = polyMulGF2(uint64(bchPrimPoly), m3)
}

func gfMul(a, b uint8) uint8 {
	if a == 0 || b == 0 {
		return 0
	}
	sum := int(gfIndexOf[a]) + int(gfIndexOf[b])
	if sum >= 63 {
		sum -= 63
	}
	return gfAlphaTo[sum]
}

func gfDiv(a, b uint8) uint8 {
	if a == 0 || b == 0 {
		return 0
	}
	diff := int(gfIndexOf[a]) - int(gfIndexOf[b])
	if diff < 0 {
		diff += 63
	}
	return gfAlphaTo[diff]
}

func gfPowAlpha(exp int) uint8 {
	e := exp % 63
	if e < 0 {
		e += 63
	}
	return gfAlphaTo[e]
}

func polyMulGF2(a, b uint64) uint64 {
	var res uint64
	for i := 0; i < 64; i++ {
		if (b>>i)&1 != 0 {
			res ^= a << i
		}
	}
	return res
}

func bchRemainder12(shifted uint64) uint64 {
	rem := shifted
	for bit := 62; bit >= 12; bit-- {
		if (rem>>bit)&1 != 0 {
			rem ^= bchGen13 << (bit - 12)
		}
	}
	return rem & bchMask12
}

func evalSyndromes(cw uint64) (s1, s3 uint8) {
	for p := 0; p < BCHCodewordBits; p++ {
		if (cw>>p)&1 != 0 {
			s1 ^= gfAlphaTo[p]
			s3 ^= gfAlphaTo[(3*p)%63]
		}
	}
	return s1, s3
}

// PackWatermark51 packs [3b ver=0b010 | 16b tenant_tag16 | 32b wm_tag32] into a 51-bit big-endian payload.
// wmTag32 is cast via uint64(uint32(wmTag32)) to prevent signed bit-extension into upper bits.
func PackWatermark51(tenantTag16 uint16, wmTag32 int32) uint64 {
	return (uint64(WatermarkVersion) << 48) |
		(uint64(tenantTag16) << 32) |
		uint64(uint32(wmTag32))
}

// UnpackWatermark51 extracts and validates the 51-bit big-endian watermark payload.
func UnpackWatermark51(info51 uint64) (ver uint8, tenantTag16 uint16, wmTag32 int32, err error) {
	v := info51 & bchMask51
	ver = uint8((v >> 48) & 0x07)
	if ver != WatermarkVersion {
		return ver, 0, 0, ErrWatermarkVersion
	}
	tenantTag16 = uint16((v >> 32) & 0xFFFF)
	wmTag32 = int32(uint32(v & 0xFFFFFFFF))
	return ver, tenantTag16, wmTag32, nil
}

// EncodeBCH6351 computes systematic BCH(63,51,t=2) parity bits for info51.
func EncodeBCH6351(info51 uint64) uint64 {
	shifted := (info51 & bchMask51) << BCHParityBits
	parity := bchRemainder12(shifted)
	return shifted | parity
}

// DecodeBCH6351 decodes a 63-bit BCH(63,51,t=2) codeword, correcting up to 2 bit errors.
func DecodeBCH6351(codeword uint64) (info51 uint64, errorsCorrected int, err error) {
	cw := codeword & ((uint64(1) << BCHCodewordBits) - 1)
	s1, s3 := evalSyndromes(cw)
	if s1 == 0 && s3 == 0 {
		return (cw >> BCHParityBits) & bchMask51, 0, nil
	}
	if s1 == 0 && s3 != 0 {
		return 0, 0, ErrBCHUncorrectable
	}

	s1Cube := gfMul(gfMul(s1, s1), s1)
	if s3 == s1Cube {
		pos := int(gfIndexOf[s1])
		if pos < 0 || pos >= BCHCodewordBits {
			return 0, 0, ErrBCHUncorrectable
		}
		cw ^= uint64(1) << pos
		ns1, ns3 := evalSyndromes(cw)
		if ns1 != 0 || ns3 != 0 {
			return 0, 0, ErrBCHUncorrectable
		}
		return (cw >> BCHParityBits) & bchMask51, 1, nil
	}

	// Two-error Peterson locator: 1 + sigma1*z + sigma2*z^2 = 0, sigma1 = s1, sigma2 = (s3 ^ s1^3) / s1.
	sigma1 := s1
	sigma2 := gfDiv(s3^s1Cube, s1)
	if sigma2 == 0 {
		return 0, 0, ErrBCHUncorrectable
	}

	var roots [2]int
	rootCnt := 0
	for p := 0; p < BCHCodewordBits; p++ {
		invP := gfPowAlpha(-p)
		inv2P := gfPowAlpha(-2 * p)
		val := uint8(1) ^ gfMul(sigma1, invP) ^ gfMul(sigma2, inv2P)
		if val == 0 {
			if rootCnt >= 2 {
				return 0, 0, ErrBCHUncorrectable
			}
			roots[rootCnt] = p
			rootCnt++
		}
	}
	if rootCnt != 2 || roots[0] == roots[1] {
		return 0, 0, ErrBCHUncorrectable
	}

	cw ^= (uint64(1) << roots[0]) ^ (uint64(1) << roots[1])
	ns1, ns3 := evalSyndromes(cw)
	if ns1 != 0 || ns3 != 0 {
		return 0, 0, ErrBCHUncorrectable
	}
	return (cw >> BCHParityBits) & bchMask51, 2, nil
}

// EncodeWatermarkCodeword encodes tenantTag16 and wmTag32 into a 63-bit BCH(63,51) codeword.
func EncodeWatermarkCodeword(tenantTag16 uint16, wmTag32 int32) uint64 {
	return EncodeBCH6351(PackWatermark51(tenantTag16, wmTag32))
}

// DecodeWatermarkCodeword decodes and validates a 63-bit watermark codeword.
func DecodeWatermarkCodeword(codeword uint64) (ver uint8, tenantTag16 uint16, wmTag32 int32, corrected int, err error) {
	info51, n, err := DecodeBCH6351(codeword)
	if err != nil {
		return 0, 0, 0, 0, err
	}
	ver, tenantTag16, wmTag32, err = UnpackWatermark51(info51)
	if err != nil {
		return ver, 0, 0, n, err
	}
	return ver, tenantTag16, wmTag32, n, nil
}
