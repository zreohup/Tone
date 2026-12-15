package audio

import (
	"errors"
	"math"
)

const (
	SampleRate8k     = 8000
	FrameDurationMS  = 20
	FrameSamples20ms = (SampleRate8k * FrameDurationMS) / 1000 // 160 samples
	SilenceFloorDBFS = -96.0
	fullScalePCM16   = 32768.0

	ulawBias = 0x84 // 132
	ulawClip = 32635
)

var (
	ErrInvalid20msFrame = errors.New("audio: 8kHz 20ms G.711 frame must be 160 bytes")

	ulawDecodeLUT [256]int16
	alawDecodeLUT [256]int16
)

func init() {
	for i := 0; i < 256; i++ {
		ulawDecodeLUT[i] = decodeULawByte(byte(i))
		alawDecodeLUT[i] = decodeALawByte(byte(i))
	}
}

func decodeULawByte(u byte) int16 {
	v := ^u
	exp := int((v >> 4) & 0x07)
	mantissa := int(v & 0x0F)
	mag := (((mantissa << 3) + ulawBias) << exp) - ulawBias
	if (v & 0x80) != 0 {
		return int16(-mag)
	}
	return int16(mag)
}

func decodeALawByte(a byte) int16 {
	v := a ^ 0x55
	exp := int((v >> 4) & 0x07)
	mantissa := int(v & 0x0F)
	var mag int
	if exp == 0 {
		mag = (mantissa << 4) + 8
	} else {
		mag = ((mantissa << 4) + 0x108) << (exp - 1)
	}
	if (v & 0x80) != 0 {
		return int16(mag)
	}
	return int16(-mag)
}

// LinearToULaw encodes a 16-bit signed linear PCM sample into an ITU-T G.711 mu-law byte.
func LinearToULaw(pcm int16) byte {
	var mask byte
	var mag int
	if pcm < 0 {
		mag = -int(pcm)
		mask = 0x7F
	} else {
		mag = int(pcm)
		mask = 0xFF
	}
	if mag > ulawClip {
		mag = ulawClip
	}
	mag += ulawBias

	exp := 0
	for v := mag >> 8; v > 0 && exp < 7; v >>= 1 {
		exp++
	}
	mantissa := (mag >> (exp + 3)) & 0x0F
	return byte((exp<<4)|mantissa) ^ mask
}

// ULawToLinear decodes an ITU-T G.711 mu-law byte into a 16-bit signed linear PCM sample.
func ULawToLinear(u byte) int16 {
	return ulawDecodeLUT[u]
}

// LinearToALaw encodes a 16-bit signed linear PCM sample into an ITU-T G.711 A-law byte.
func LinearToALaw(pcm int16) byte {
	var sign int
	mag := int(pcm)
	if mag < 0 {
		mag = -mag - 1
		if mag < 0 {
			mag = 0
		}
		sign = 0x00
	} else {
		sign = 0x80
	}
	if mag > 32767 {
		mag = 32767
	}

	var exp int
	var mantissa int
	if mag >= 256 {
		exp = 1
		for v := mag >> 9; v > 0 && exp < 7; v >>= 1 {
			exp++
		}
		mantissa = (mag >> (exp + 3)) & 0x0F
	} else {
		exp = 0
		mantissa = (mag >> 4) & 0x0F
	}
	return byte(sign|(exp<<4)|mantissa) ^ 0x55
}

// ALawToLinear decodes an ITU-T G.711 A-law byte into a 16-bit signed linear PCM sample.
func ALawToLinear(a byte) int16 {
	return alawDecodeLUT[a]
}

// EncodeULaw encodes a slice of 16-bit PCM samples into G.711 mu-law bytes.
func EncodeULaw(pcm []int16) []byte {
	out := make([]byte, len(pcm))
	for i, s := range pcm {
		out[i] = LinearToULaw(s)
	}
	return out
}

// DecodeULaw decodes G.711 mu-law bytes into 16-bit signed PCM samples.
func DecodeULaw(ulaw []byte) []int16 {
	out := make([]int16, len(ulaw))
	for i, b := range ulaw {
		out[i] = ulawDecodeLUT[b]
	}
	return out
}

// EncodeALaw encodes a slice of 16-bit PCM samples into G.711 A-law bytes.
func EncodeALaw(pcm []int16) []byte {
	out := make([]byte, len(pcm))
	for i, s := range pcm {
		out[i] = LinearToALaw(s)
	}
	return out
}

// DecodeALaw decodes G.711 A-law bytes into 16-bit signed PCM samples.
func DecodeALaw(alaw []byte) []int16 {
	out := make([]int16, len(alaw))
	for i, b := range alaw {
		out[i] = alawDecodeLUT[b]
	}
	return out
}

// FrameRMSdBFS computes Root-Mean-Square level in dBFS relative to int16 full scale (32768).
// Empty or zero-energy frames clamp deterministically to SilenceFloorDBFS (-96.0 dBFS).
func FrameRMSdBFS(pcm []int16) float64 {
	if len(pcm) == 0 {
		return SilenceFloorDBFS
	}
	var sumSq float64
	for _, s := range pcm {
		v := float64(s)
		sumSq += v * v
	}
	rms := math.Sqrt(sumSq / float64(len(pcm)))
	if rms <= 0 {
		return SilenceFloorDBFS
	}
	db := 20.0 * math.Log10(rms/fullScalePCM16)
	if db < SilenceFloorDBFS {
		return SilenceFloorDBFS
	}
	return db
}

// ULawFrame20msRMSdBFS validates an exact 20ms 8kHz mu-law frame (160 bytes) and returns its RMS dBFS.
func ULawFrame20msRMSdBFS(frame []byte) (float64, error) {
	if len(frame) != FrameSamples20ms {
		return SilenceFloorDBFS, ErrInvalid20msFrame
	}
	var sumSq float64
	for _, b := range frame {
		v := float64(ulawDecodeLUT[b])
		sumSq += v * v
	}
	rms := math.Sqrt(sumSq / float64(FrameSamples20ms))
	if rms <= 0 {
		return SilenceFloorDBFS, nil
	}
	db := 20.0 * math.Log10(rms/fullScalePCM16)
	if db < SilenceFloorDBFS {
		return SilenceFloorDBFS, nil
	}
	return db, nil
}

// ALawFrame20msRMSdBFS validates an exact 20ms 8kHz A-law frame (160 bytes) and returns its RMS dBFS.
func ALawFrame20msRMSdBFS(frame []byte) (float64, error) {
	if len(frame) != FrameSamples20ms {
		return SilenceFloorDBFS, ErrInvalid20msFrame
	}
	var sumSq float64
	for _, b := range frame {
		v := float64(alawDecodeLUT[b])
		sumSq += v * v
	}
	rms := math.Sqrt(sumSq / float64(FrameSamples20ms))
	if rms <= 0 {
		return SilenceFloorDBFS, nil
	}
	db := 20.0 * math.Log10(rms/fullScalePCM16)
	if db < SilenceFloorDBFS {
		return SilenceFloorDBFS, nil
	}
	return db, nil
}
