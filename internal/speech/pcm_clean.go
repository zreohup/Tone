package speech

import (
	"encoding/binary"
	"fmt"
	"math"
	"math/cmplx"
	"sort"
)

const (
	targetSampleRate = 24000
	sincHalfLobes    = 16
	maxHalfWidth     = 128
	maxPolyPhases    = 256
	hpfCutoffHz      = 80.0
	stftSize         = 512
	stftHop          = 256
	wienerMinGain    = 0.251188643150958 // -12 dB floor
	wienerBeta       = 0.90              // decision-directed smoothing
	wienerOverSub    = 1.6               // order-statistic bias compensation
)

// Resample24K decodes RIFF WAV (16-bit PCM or 32-bit IEEE float, mono or multi-channel)
// or raw int16le mono PCM at hintRate, resamples cleanly to 24000 Hz mono int16le
// using a Hann-windowed sinc rational resampler, and returns raw PCM bytes, a 24kHz
// mono RIFF WAV payload, and the estimated SNR in dB.
func Resample24K(raw []byte, hintRate int) (pcm24k []byte, wav24k []byte, snrDB float64, err error) {
	if len(raw) == 0 {
		return nil, nil, 0, ErrInvalidWAV
	}

	var (
		mono []float64
		sr   int
	)

	if isRIFFWave(raw) {
		mono, sr, err = decodeWAVToMonoFloat(raw)
		if err != nil {
			return nil, nil, 0, err
		}
	} else {
		if hintRate <= 0 {
			hintRate = targetSampleRate
		}
		sr = hintRate
		n := len(raw) / 2
		if sr == targetSampleRate {
			samples := bytesToInt16LE(raw[:n*2])
			pcmOut := make([]byte, n*2)
			copy(pcmOut, raw[:n*2])
			return pcmOut, EncodeMonoWAV(samples, targetSampleRate), ComputePCM16SNRdB(samples), nil
		}
		mono = make([]float64, n)
		for i := 0; i < n; i++ {
			s := int16(binary.LittleEndian.Uint16(raw[i*2 : i*2+2]))
			mono[i] = float64(s) / 32768.0
		}
	}

	if len(mono) == 0 {
		return []byte{}, EncodeMonoWAV(nil, targetSampleRate), 0, nil
	}

	resampled := resampleFloatMono(mono, sr, targetSampleRate)
	samples := floatToInt16(resampled)
	pcmOut := int16ToBytesLE(samples)
	return pcmOut, EncodeMonoWAV(samples, targetSampleRate), ComputePCM16SNRdB(samples), nil
}

// CleanNoise applies an 80 Hz 2nd-order Butterworth high-pass filter followed by
// 512-point STFT soft-mask Wiener attenuation (12 dB max floor reduction) to 24kHz
// mono int16le PCM bytes, suppressing stationary background noise while preserving
// speech formants.
func CleanNoise(pcm24k []byte) []byte {
	n := len(pcm24k) / 2
	if n == 0 {
		return []byte{}
	}

	x := make([]float64, n)
	for i := 0; i < n; i++ {
		s := int16(binary.LittleEndian.Uint16(pcm24k[i*2 : i*2+2]))
		x[i] = float64(s) / 32768.0
	}

	// Stage 1: 2nd-order Butterworth 80 Hz high-pass filter.
	hp := applyButterworthHPF(x, hpfCutoffHz, targetSampleRate)

	// Stage 2: STFT soft-mask Wiener spectral cleaning.
	cleaned := applySTFTWiener(hp)

	return int16ToBytesLE(floatToInt16(cleaned))
}

func isRIFFWave(b []byte) bool {
	return len(b) >= 12 && string(b[0:4]) == "RIFF" && string(b[8:12]) == "WAVE"
}

func decodeWAVToMonoFloat(wav []byte) ([]float64, int, error) {
	if len(wav) < 44 {
		return nil, 0, ErrInvalidWAV
	}

	var (
		hasFmt        bool
		hasData       bool
		audioFormat   uint16
		numChannels   uint16
		sampleRate    int
		bitsPerSample uint16
		dataPayload   []byte
	)

	offset := 12
	for offset+8 <= len(wav) {
		chunkID := string(wav[offset : offset+4])
		chunkSize := int(binary.LittleEndian.Uint32(wav[offset+4 : offset+8]))
		offset += 8
		if chunkSize < 0 || offset+chunkSize > len(wav) {
			if chunkID == "data" && offset <= len(wav) {
				dataPayload = wav[offset:]
				hasData = true
				break
			}
			return nil, 0, ErrInvalidWAV
		}
		body := wav[offset : offset+chunkSize]
		switch chunkID {
		case "fmt ":
			if len(body) < 16 {
				return nil, 0, ErrInvalidWAV
			}
			audioFormat = binary.LittleEndian.Uint16(body[0:2])
			numChannels = binary.LittleEndian.Uint16(body[2:4])
			sampleRate = int(binary.LittleEndian.Uint32(body[4:8]))
			bitsPerSample = binary.LittleEndian.Uint16(body[14:16])
			if audioFormat == 0xFFFE && len(body) >= 40 {
				audioFormat = binary.LittleEndian.Uint16(body[24:26])
			}
			hasFmt = true
		case "data":
			dataPayload = body
			hasData = true
		}
		offset += chunkSize
		if chunkSize%2 == 1 && offset < len(wav) {
			offset++
		}
		if hasFmt && hasData {
			break
		}
	}

	if !hasFmt || !hasData || sampleRate <= 0 || numChannels == 0 || numChannels > 8 {
		return nil, 0, ErrInvalidWAV
	}

	ch := int(numChannels)
	invCh := 1.0 / float64(ch)

	switch {
	case audioFormat == 1 && bitsPerSample == 16:
		frameBytes := ch * 2
		frames := len(dataPayload) / frameBytes
		out := make([]float64, frames)
		for f := 0; f < frames; f++ {
			base := f * frameBytes
			var sum float64
			for c := 0; c < ch; c++ {
				s := int16(binary.LittleEndian.Uint16(dataPayload[base+c*2 : base+c*2+2]))
				sum += float64(s) / 32768.0
			}
			out[f] = sum * invCh
		}
		return out, sampleRate, nil

	case audioFormat == 3 && bitsPerSample == 32:
		frameBytes := ch * 4
		frames := len(dataPayload) / frameBytes
		out := make([]float64, frames)
		for f := 0; f < frames; f++ {
			base := f * frameBytes
			var sum float64
			for c := 0; c < ch; c++ {
				v := float64(math.Float32frombits(binary.LittleEndian.Uint32(dataPayload[base+c*4 : base+c*4+4])))
				if math.IsNaN(v) || math.IsInf(v, 0) {
					v = 0
				}
				if v > 1.0 {
					v = 1.0
				} else if v < -1.0 {
					v = -1.0
				}
				sum += v
			}
			out[f] = sum * invCh
		}
		return out, sampleRate, nil

	default:
		return nil, 0, fmt.Errorf("%w: format=%d bits=%d", ErrInvalidWAV, audioFormat, bitsPerSample)
	}
}

func resampleFloatMono(in []float64, srcRate, dstRate int) []float64 {
	if len(in) == 0 || srcRate <= 0 || dstRate <= 0 {
		return nil
	}
	if srcRate == dstRate {
		out := make([]float64, len(in))
		copy(out, in)
		return out
	}

	g := gcdInt(dstRate, srcRate)
	up := dstRate / g
	down := srcRate / g
	outLen := int((int64(len(in)) * int64(up)) / int64(down))
	if outLen <= 0 {
		return nil
	}

	ratio := float64(up) / float64(down)
	cutoff := 0.95 * math.Min(1.0, ratio)
	halfWidth := int(math.Ceil(float64(sincHalfLobes) / cutoff))
	if halfWidth < sincHalfLobes {
		halfWidth = sincHalfLobes
	}
	if halfWidth > maxHalfWidth {
		halfWidth = maxHalfWidth
	}
	radius := float64(halfWidth)
	taps := 2*halfWidth + 1

	out := make([]float64, outLen)
	inLen := len(in)

	if up <= maxPolyPhases {
		// Precompute exact rational polyphase Hann-windowed sinc filter bank.
		bank := make([][]float64, up)
		for p := 0; p < up; p++ {
			frac := float64(p) / float64(up)
			k := buildSincKernel(frac, cutoff, halfWidth, radius)
			bank[p] = k
		}

		for n := 0; n < outLen; n++ {
			num := int64(n) * int64(down)
			center := int(num / int64(up))
			phase := int(num % int64(up))
			kernel := bank[phase]
			start := center - halfWidth
			var acc float64
			for j := 0; j < taps; j++ {
				idx := start + j
				if idx >= 0 && idx < inLen {
					acc += in[idx] * kernel[j]
				}
			}
			out[n] = acc
		}
		return out
	}

	// Fallback for large irrational-like ratios: compute kernel per sample.
	step := float64(down) / float64(up)
	for n := 0; n < outLen; n++ {
		t := float64(n) * step
		center := int(math.Floor(t))
		frac := t - float64(center)
		kernel := buildSincKernel(frac, cutoff, halfWidth, radius)
		start := center - halfWidth
		var acc float64
		for j := 0; j < taps; j++ {
			idx := start + j
			if idx >= 0 && idx < inLen {
				acc += in[idx] * kernel[j]
			}
		}
		out[n] = acc
	}
	return out
}

func buildSincKernel(frac, cutoff float64, halfWidth int, radius float64) []float64 {
	taps := 2*halfWidth + 1
	k := make([]float64, taps)
	var sum float64
	for j := 0; j < taps; j++ {
		d := float64(j-halfWidth) - frac
		if math.Abs(d) >= radius {
			continue
		}
		w := 0.5 * (1.0 + math.Cos(math.Pi*d/radius))
		v := cutoff * sinc(cutoff*d) * w
		k[j] = v
		sum += v
	}
	if sum != 0 {
		inv := 1.0 / sum
		for j := range k {
			k[j] *= inv
		}
	}
	return k
}

func sinc(x float64) float64 {
	if math.Abs(x) < 1e-12 {
		return 1.0
	}
	px := math.Pi * x
	return math.Sin(px) / px
}

func gcdInt(a, b int) int {
	if a < 0 {
		a = -a
	}
	if b < 0 {
		b = -b
	}
	for b != 0 {
		a, b = b, a%b
	}
	if a == 0 {
		return 1
	}
	return a
}

func applyButterworthHPF(in []float64, cutoffHz, sampleRate float64) []float64 {
	omega := 2.0 * math.Pi * cutoffHz / sampleRate
	cosW := math.Cos(omega)
	sinW := math.Sin(omega)
	alpha := sinW / math.Sqrt2

	a0 := 1.0 + alpha
	b0 := ((1.0 + cosW) * 0.5) / a0
	b1 := -(1.0 + cosW) / a0
	b2 := b0
	a1 := (-2.0 * cosW) / a0
	a2 := (1.0 - alpha) / a0

	out := make([]float64, len(in))
	var z1, z2 float64
	for i, x := range in {
		y := b0*x + z1
		z1 = b1*x - a1*y + z2
		z2 = b2*x - a2*y
		out[i] = y
	}
	return out
}

func applySTFTWiener(in []float64) []float64 {
	n := len(in)
	if n == 0 {
		return nil
	}

	// Build sqrt-Hann window so analysis*synthesis = periodic Hann (exact COLA at 50% hop).
	win := make([]float64, stftSize)
	for i := 0; i < stftSize; i++ {
		h := 0.5 * (1.0 - math.Cos(2.0*math.Pi*float64(i)/float64(stftSize)))
		win[i] = math.Sqrt(h)
	}

	// Pad stftHop zeros on both sides so every sample in [0, n) gets full overlap coverage.
	padLen := stftHop + n + stftHop
	numFrames := (padLen-stftSize)/stftHop + 1
	if numFrames < 1 {
		numFrames = 1
	}
	totalLen := (numFrames-1)*stftHop + stftSize
	padded := make([]float64, totalLen)
	copy(padded[stftHop:], in)

	bins := stftSize/2 + 1
	spectra := make([][]complex128, numFrames)
	frameEnergy := make([]float64, numFrames)

	for f := 0; f < numFrames; f++ {
		buf := make([]complex128, stftSize)
		base := f * stftHop
		for i := 0; i < stftSize; i++ {
			buf[i] = complex(padded[base+i]*win[i], 0)
		}
		fftRadix2(buf, false)
		spectra[f] = buf

		var energy float64
		for k := 0; k < bins; k++ {
			r, im := real(buf[k]), imag(buf[k])
			p := r*r + im*im
			if k > 0 && k < bins-1 {
				energy += 2.0 * p
			} else {
				energy += p
			}
		}
		frameEnergy[f] = energy
	}

	// Estimate noise floor PSD from lowest-energy interior frames.
	noisePSD := estimateNoisePSD(spectra, frameEnergy, numFrames, bins)

	// Apply decision-directed soft-mask Wiener attenuation and overlap-add synthesis.
	outBuf := make([]float64, totalLen)
	prevOutPow := make([]float64, bins)
	gainFloor := wienerMinGain

	for f := 0; f < numFrames; f++ {
		spec := spectra[f]
		for k := 0; k < bins; k++ {
			r, im := real(spec[k]), imag(spec[k])
			pow := r*r + im*im
			nPow := noisePSD[k] * wienerOverSub

			var gain float64
			if nPow <= 1e-18 {
				gain = 1.0
			} else {
				postSNR := pow / nPow
				instXi := postSNR - 1.0
				if instXi < 0 {
					instXi = 0
				}
				var xi float64
				if f == 0 {
					xi = instXi
				} else {
					xi = wienerBeta*(prevOutPow[k]/nPow) + (1.0-wienerBeta)*instXi
				}
				gain = xi / (1.0 + xi)
				if gain < gainFloor {
					gain = gainFloor
				} else if gain > 1.0 {
					gain = 1.0
				}
			}

			gC := complex(gain, 0)
			spec[k] *= gC
			if k > 0 && k < bins-1 {
				spec[stftSize-k] *= gC
			}
			prevOutPow[k] = gain * gain * pow
		}

		fftRadix2(spec, true)
		base := f * stftHop
		for i := 0; i < stftSize; i++ {
			outBuf[base+i] += real(spec[i]) * win[i]
		}
	}

	out := make([]float64, n)
	copy(out, outBuf[stftHop:stftHop+n])
	return out
}

func estimateNoisePSD(spectra [][]complex128, frameEnergy []float64, numFrames, bins int) []float64 {
	// Exclude zero-padded boundary frames when enough interior frames exist.
	startFrame, endFrame := 0, numFrames
	if numFrames > 4 {
		startFrame = 1
		endFrame = numFrames - 1
	}

	type frameRank struct {
		idx    int
		energy float64
	}
	ranked := make([]frameRank, 0, endFrame-startFrame)
	for f := startFrame; f < endFrame; f++ {
		ranked = append(ranked, frameRank{idx: f, energy: frameEnergy[f]})
	}
	sort.Slice(ranked, func(i, j int) bool {
		return ranked[i].energy < ranked[j].energy
	})

	count := len(ranked) / 6 // lowest ~16.7% of frames
	if count < 1 {
		count = 1
	}
	if count > len(ranked) {
		count = len(ranked)
	}

	psd := make([]float64, bins)
	invCount := 1.0 / float64(count)
	for i := 0; i < count; i++ {
		spec := spectra[ranked[i].idx]
		for k := 0; k < bins; k++ {
			r, im := real(spec[k]), imag(spec[k])
			psd[k] += (r*r + im*im) * invCount
		}
	}
	return psd
}

func fftRadix2(a []complex128, inverse bool) {
	n := len(a)
	if n <= 1 {
		return
	}

	// Bit-reversal permutation.
	for i, j := 1, 0; i < n; i++ {
		bit := n >> 1
		for ; j&bit != 0; bit >>= 1 {
			j ^= bit
		}
		j ^= bit
		if i < j {
			a[i], a[j] = a[j], a[i]
		}
	}

	sign := -2.0 * math.Pi
	if inverse {
		sign = 2.0 * math.Pi
	}

	for length := 2; length <= n; length <<= 1 {
		ang := sign / float64(length)
		wLen := cmplx.Rect(1, ang)
		half := length >> 1
		for i := 0; i < n; i += length {
			w := complex(1, 0)
			for j := 0; j < half; j++ {
				u := a[i+j]
				v := a[i+j+half] * w
				a[i+j] = u + v
				a[i+j+half] = u - v
				w *= wLen
			}
		}
	}

	if inverse {
		invN := complex(1.0/float64(n), 0)
		for i := range a {
			a[i] *= invN
		}
	}
}

func bytesToInt16LE(raw []byte) []int16 {
	n := len(raw) / 2
	out := make([]int16, n)
	for i := 0; i < n; i++ {
		out[i] = int16(binary.LittleEndian.Uint16(raw[i*2 : i*2+2]))
	}
	return out
}

func int16ToBytesLE(samples []int16) []byte {
	out := make([]byte, len(samples)*2)
	for i, s := range samples {
		binary.LittleEndian.PutUint16(out[i*2:i*2+2], uint16(s))
	}
	return out
}

func floatToInt16(in []float64) []int16 {
	out := make([]int16, len(in))
	for i, v := range in {
		if math.IsNaN(v) || math.IsInf(v, 0) {
			continue
		}
		scaled := math.Round(v * 32768.0)
		if scaled > 32767.0 {
			scaled = 32767.0
		} else if scaled < -32768.0 {
			scaled = -32768.0
		}
		out[i] = int16(scaled)
	}
	return out
}
