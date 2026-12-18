package seal

import (
	"crypto/hmac"
	"crypto/sha256"
	"encoding/binary"
	"errors"
	"math"
)

const (
	qimBlockLen  = 126
	qimMinBin    = 19 // ~603 Hz at 8kHz / (2*126)
	qimMaxBin    = 81 // ~2571 Hz at 8kHz / (2*126)
	qimBandCount = qimMaxBin - qimMinBin + 1
	qimMinDelta  = 480.0
	qimMaskRatio = 0.24
)

var (
	ErrEmptyQIMKey    = errors.New("seal: qim key must not be empty")
	ErrInvalid1sAudio = errors.New("seal: 1s 8kHz audio frame requires 8000 samples (32000 stereo bytes)")

	dctMat [qimBlockLen][qimBlockLen]float64
)

func init() {
	s0 := math.Sqrt(1.0 / float64(qimBlockLen))
	sk := math.Sqrt(2.0 / float64(qimBlockLen))
	for k := 0; k < qimBlockLen; k++ {
		scale := sk
		if k == 0 {
			scale = s0
		}
		for n := 0; n < qimBlockLen; n++ {
			dctMat[k][n] = scale * math.Cos(math.Pi*float64(k)*(2.0*float64(n)+1.0)/(2.0*float64(qimBlockLen)))
		}
	}
}

type qimBitKey struct {
	binA   int
	binB   int
	cosT   float64
	sinT   float64
	dither float64 // normalized [0, 1)
}

func deriveBitKeys(kQIM []byte, tenantTag16 uint16) [BCHCodewordBits]qimBitKey {
	var out [BCHCodewordBits]qimBitKey
	var msg [3]byte
	binary.BigEndian.PutUint16(msg[0:2], tenantTag16)

	for i := 0; i < BCHCodewordBits; i++ {
		msg[2] = byte(i)
		mac := hmac.New(sha256.New, kQIM)
		mac.Write([]byte("tone-qim-v2|"))
		mac.Write(msg[:])
		sum := mac.Sum(nil)

		aOff := int(binary.BigEndian.Uint16(sum[0:2])) % qimBandCount
		bOff := int(binary.BigEndian.Uint16(sum[2:4])) % (qimBandCount - 1)
		if bOff >= aOff {
			bOff++
		}
		theta := (float64(binary.BigEndian.Uint32(sum[4:8])) / float64(uint64(1)<<32)) * 2.0 * math.Pi
		dith := float64(binary.BigEndian.Uint32(sum[8:12])) / float64(uint64(1)<<32)

		out[i] = qimBitKey{
			binA:   qimMinBin + aOff,
			binB:   qimMinBin + bOff,
			cosT:   math.Cos(theta),
			sinT:   math.Sin(theta),
			dither: dith,
		}
	}
	return out
}

func forwardDCT126(in []int16, dst *[qimBlockLen]float64) float64 {
	var energy float64
	var x [qimBlockLen]float64
	for n := 0; n < qimBlockLen; n++ {
		v := float64(in[n])
		x[n] = v
		energy += v * v
	}
	for k := 0; k < qimBlockLen; k++ {
		row := &dctMat[k]
		var acc float64
		for n := 0; n < qimBlockLen; n++ {
			acc += row[n] * x[n]
		}
		dst[k] = acc
	}
	return energy
}

func inverseDCT126(coeffs *[qimBlockLen]float64, out []int16) {
	for n := 0; n < qimBlockLen; n++ {
		var acc float64
		for k := 0; k < qimBlockLen; k++ {
			acc += dctMat[k][n] * coeffs[k]
		}
		r := math.Round(acc)
		if r > 32767.0 {
			r = 32767.0
		} else if r < -32768.0 {
			r = -32768.0
		}
		out[n] = int16(r)
	}
}

func computeAdaptiveDelta(totalEnergy, proj float64) float64 {
	perpEnergy := totalEnergy - proj*proj
	if perpEnergy < 0 {
		perpEnergy = 0
	}
	rmsPerp := math.Sqrt(perpEnergy / float64(qimBlockLen-1))
	delta := qimMaskRatio * rmsPerp
	if delta < 160.0 {
		delta = 160.0
	}
	// On near-zero silence, floor delta above A-law's +/-8 mid-riser square-wave step.
	silenceFloor := 480.0 - 3.0*rmsPerp
	if silenceFloor > delta {
		delta = silenceFloor
	}
	return delta
}

// EmbedLeftQIM embeds a 51-bit BCH(63,51) watermark into 8000 samples (1s at 8kHz) of the left channel (Ch0)
// using 600-2600Hz block DCT-QIM keyed by kQIM and tenantTag16.
func EmbedLeftQIM(left8k []int16, kQIM []byte, tenantTag16 uint16, wmTag32 int32) error {
	if len(kQIM) == 0 {
		return ErrEmptyQIMKey
	}
	if len(left8k) < SampleRate8k {
		return ErrInvalid1sAudio
	}

	cw := EncodeWatermarkCodeword(tenantTag16, wmTag32)
	keys := deriveBitKeys(kQIM, tenantTag16)
	var coeffs [qimBlockLen]float64

	for bitPos := 0; bitPos < BCHCodewordBits; bitPos++ {
		block := left8k[bitPos*qimBlockLen : (bitPos+1)*qimBlockLen]
		energy := forwardDCT126(block, &coeffs)

		k := keys[bitPos]
		p := coeffs[k.binA]*k.cosT + coeffs[k.binB]*k.sinT
		delta := computeAdaptiveDelta(energy, p)
		dith := (k.dither - 0.5) * delta

		bit := int((cw >> (BCHCodewordBits - 1 - bitPos)) & 1)
		offset := float64(bit) * (0.5 * delta)
		pd := p - dith
		q := math.Round((pd-offset)/delta)*delta + offset
		pNew := q + dith
		diff := pNew - p

		coeffs[k.binA] += diff * k.cosT
		coeffs[k.binB] += diff * k.sinT
		inverseDCT126(&coeffs, block)
	}
	return nil
}

// ExtractLeftQIM blindly extracts and BCH-decodes the 51-bit watermark from 8000 samples of Ch0.
func ExtractLeftQIM(left8k []int16, kQIM []byte, tenantTag16 uint16) (ver uint8, extractedTag16 uint16, wmTag32 int32, corrected int, err error) {
	if len(kQIM) == 0 {
		return 0, 0, 0, 0, ErrEmptyQIMKey
	}
	if len(left8k) < SampleRate8k {
		return 0, 0, 0, 0, ErrInvalid1sAudio
	}

	keys := deriveBitKeys(kQIM, tenantTag16)
	var coeffs [qimBlockLen]float64
	var cw uint64

	for bitPos := 0; bitPos < BCHCodewordBits; bitPos++ {
		block := left8k[bitPos*qimBlockLen : (bitPos+1)*qimBlockLen]
		energy := forwardDCT126(block, &coeffs)

		k := keys[bitPos]
		p := coeffs[k.binA]*k.cosT + coeffs[k.binB]*k.sinT
		delta := computeAdaptiveDelta(energy, p)
		dith := (k.dither - 0.5) * delta

		pd := p - dith
		r0 := pd - math.Round(pd/delta)*delta
		r1 := (pd - 0.5*delta) - math.Round((pd-0.5*delta)/delta)*delta
		if math.Abs(r1) < math.Abs(r0) {
			cw |= uint64(1) << (BCHCodewordBits - 1 - bitPos)
		}
	}

	return DecodeWatermarkCodeword(cw)
}

// EmbedStereoFrameQIM embeds the BCH(63,51) watermark into Ch0 (left) of a 32000-byte 1s stereo PCM frame,
// leaving Ch1 (right customer audio) completely untouched.
func EmbedStereoFrameQIM(stereoPCM []byte, kQIM []byte, tenantTag16 uint16, wmTag32 int32) error {
	if len(stereoPCM) != FrameBytes1s {
		return ErrInvalid1sAudio
	}
	var left [SampleRate8k]int16
	for i := 0; i < SampleRate8k; i++ {
		left[i] = int16(binary.LittleEndian.Uint16(stereoPCM[i*4 : i*4+2]))
	}
	if err := EmbedLeftQIM(left[:], kQIM, tenantTag16, wmTag32); err != nil {
		return err
	}
	for i := 0; i < SampleRate8k; i++ {
		binary.LittleEndian.PutUint16(stereoPCM[i*4:i*4+2], uint16(left[i]))
	}
	return nil
}

// ExtractStereoFrameQIM blindly extracts the watermark from Ch0 (left) of a 32000-byte 1s stereo PCM frame.
func ExtractStereoFrameQIM(stereoPCM []byte, kQIM []byte, tenantTag16 uint16) (ver uint8, extractedTag16 uint16, wmTag32 int32, corrected int, err error) {
	if len(stereoPCM) != FrameBytes1s {
		return 0, 0, 0, 0, ErrInvalid1sAudio
	}
	var left [SampleRate8k]int16
	for i := 0; i < SampleRate8k; i++ {
		left[i] = int16(binary.LittleEndian.Uint16(stereoPCM[i*4 : i*4+2]))
	}
	return ExtractLeftQIM(left[:], kQIM, tenantTag16)
}
