package audio

import (
	"errors"
	"math"
)

const (
	SampleRate16k = 16000
	SampleRate24k = 24000

	FrameSamples16k20ms = (SampleRate16k * FrameDurationMS) / 1000 // 320 samples
	FrameSamples24k20ms = (SampleRate24k * FrameDurationMS) / 1000 // 480 samples

	upPhases      = 2
	upTapsPerPh   = 64
	upTotalTaps   = upPhases * upTapsPerPh // 128 taps at 16kHz
	upCutoffHz    = 3800.0
	downFactor      = 3
	downTotalTaps   = 192 // 192 taps at 24kHz
	downCutoffHz    = 3800.0
	down16Factor    = 2
	down16TotalTaps = 128 // 128 taps at 16kHz
	kaiserBeta      = 7.2
)

var (
	ErrInvalidBufferLen = errors.New("audio: invalid resampler buffer length")

	upPolyphaseCoeffs [upPhases][upTapsPerPh]float32
	downCoeffs        [downTotalTaps]float32
	down16Coeffs      [down16TotalTaps]float32
)

func init() {
	initUpCoeffs()
	initDownCoeffs()
	initDown16Coeffs()
}

func besselI0(x float64) float64 {
	sum := 1.0
	term := 1.0
	halfX := 0.5 * x
	for k := 1; k <= 25; k++ {
		f := halfX / float64(k)
		term *= f * f
		sum += term
	}
	return sum
}

func kaiserWindow(n, total int, beta float64) float64 {
	if total <= 1 {
		return 1.0
	}
	ratio := (2.0*float64(n))/float64(total-1) - 1.0
	arg := 1.0 - ratio*ratio
	if arg < 0 {
		arg = 0
	}
	return besselI0(beta*math.Sqrt(arg)) / besselI0(beta)
}

func initUpCoeffs() {
	fc := upCutoffHz / float64(SampleRate16k)
	mid := float64(upTotalTaps-1) / 2.0
	var proto [upTotalTaps]float64
	var sum float64
	for n := 0; n < upTotalTaps; n++ {
		d := float64(n) - mid
		var sinc float64
		if math.Abs(d) < 1e-12 {
			sinc = 2.0 * fc
		} else {
			sinc = math.Sin(2.0*math.Pi*fc*d) / (math.Pi * d)
		}
		v := sinc * kaiserWindow(n, upTotalTaps, kaiserBeta)
		proto[n] = v
		sum += v
	}
	scale := float64(upPhases) / sum
	for p := 0; p < upPhases; p++ {
		var pSum float64
		for k := 0; k < upTapsPerPh; k++ {
			idx := k*upPhases + p
			c := proto[idx] * scale
			pSum += c
			upPolyphaseCoeffs[p][k] = float32(c)
		}
		if pSum > 0 {
			norm := float32(1.0 / pSum)
			for k := 0; k < upTapsPerPh; k++ {
				upPolyphaseCoeffs[p][k] *= norm
			}
		}
	}
}

func initDownCoeffs() {
	fc := downCutoffHz / float64(SampleRate24k)
	mid := float64(downTotalTaps-1) / 2.0
	var proto [downTotalTaps]float64
	var sum float64
	for n := 0; n < downTotalTaps; n++ {
		d := float64(n) - mid
		var sinc float64
		if math.Abs(d) < 1e-12 {
			sinc = 2.0 * fc
		} else {
			sinc = math.Sin(2.0*math.Pi*fc*d) / (math.Pi * d)
		}
		v := sinc * kaiserWindow(n, downTotalTaps, kaiserBeta)
		proto[n] = v
		sum += v
	}
	scale := 1.0 / sum
	for n := 0; n < downTotalTaps; n++ {
		downCoeffs[n] = float32(proto[n] * scale)
	}
}

func initDown16Coeffs() {
	fc := downCutoffHz / float64(SampleRate16k)
	mid := float64(down16TotalTaps-1) / 2.0
	var proto [down16TotalTaps]float64
	var sum float64
	for n := 0; n < down16TotalTaps; n++ {
		d := float64(n) - mid
		var sinc float64
		if math.Abs(d) < 1e-12 {
			sinc = 2.0 * fc
		} else {
			sinc = math.Sin(2.0*math.Pi*fc*d) / (math.Pi * d)
		}
		v := sinc * kaiserWindow(n, down16TotalTaps, kaiserBeta)
		proto[n] = v
		sum += v
	}
	scale := 1.0 / sum
	for n := 0; n < down16TotalTaps; n++ {
		down16Coeffs[n] = float32(proto[n] * scale)
	}
}

func clampInt16(v float32) int16 {
	rounded := math.Round(float64(v))
	if rounded > 32767.0 {
		return 32767
	}
	if rounded < -32768.0 {
		return -32768
	}
	return int16(rounded)
}

// UpResampler8to16 performs zero-allocation 1:2 polyphase anti-aliasing interpolation from 8kHz to 16kHz.
type UpResampler8to16 struct {
	hist [upTapsPerPh * 2]float32
	pos  int
}

// NewUpResampler8to16 allocates a dedicated stateful 8kHz->16kHz resampler for a single call leg.
func NewUpResampler8to16() *UpResampler8to16 {
	return &UpResampler8to16{}
}

// Reset zeroes the internal FIR delay line.
func (r *UpResampler8to16) Reset() {
	clear(r.hist[:])
	r.pos = 0
}

// Process resamples src (8kHz PCM16) into dst (16kHz PCM16) with zero heap allocations.
func (r *UpResampler8to16) Process(dst, src []int16) (int, error) {
	need := len(src) * upPhases
	if len(dst) < need {
		return 0, ErrInvalidBufferLen
	}
	outIdx := 0
	for _, s := range src {
		f := float32(s)
		r.hist[r.pos] = f
		r.hist[r.pos+upTapsPerPh] = f

		base := r.pos + upTapsPerPh
		var acc0, acc1 float32
		c0 := &upPolyphaseCoeffs[0]
		c1 := &upPolyphaseCoeffs[1]
		for k := 0; k < upTapsPerPh; k++ {
			sample := r.hist[base-k]
			acc0 += sample * c0[k]
			acc1 += sample * c1[k]
		}
		dst[outIdx] = clampInt16(acc0)
		dst[outIdx+1] = clampInt16(acc1)
		outIdx += 2

		r.pos++
		if r.pos == upTapsPerPh {
			r.pos = 0
		}
	}
	return need, nil
}

// Process20ms resamples a 20ms 8kHz frame (160 samples) into a 20ms 16kHz frame (320 samples).
func (r *UpResampler8to16) Process20ms(dst *[FrameSamples16k20ms]int16, src *[FrameSamples20ms]int16) {
	_, _ = r.Process(dst[:], src[:])
}

// DownResampler24to8 performs zero-allocation 3:1 anti-aliasing decimation from 24kHz to 8kHz.
type DownResampler24to8 struct {
	hist [downTotalTaps * 2]float32
	pos  int
}

// NewDownResampler24to8 allocates a dedicated stateful 24kHz->8kHz resampler for a single call leg.
func NewDownResampler24to8() *DownResampler24to8 {
	return &DownResampler24to8{}
}

// Reset zeroes the internal FIR delay line.
func (r *DownResampler24to8) Reset() {
	clear(r.hist[:])
	r.pos = 0
}

// Process decimates src (24kHz PCM16, multiple of 3) into dst (8kHz PCM16) with zero heap allocations.
func (r *DownResampler24to8) Process(dst, src []int16) (int, error) {
	if len(src)%downFactor != 0 {
		return 0, ErrInvalidBufferLen
	}
	need := len(src) / downFactor
	if len(dst) < need {
		return 0, ErrInvalidBufferLen
	}
	outIdx := 0
	for i := 0; i < len(src); i += downFactor {
		for j := 0; j < downFactor; j++ {
			f := float32(src[i+j])
			r.hist[r.pos] = f
			r.hist[r.pos+downTotalTaps] = f
			r.pos++
			if r.pos == downTotalTaps {
				r.pos = 0
			}
		}

		end := r.pos + downTotalTaps - 1
		var acc float32
		for k := 0; k < downTotalTaps; k++ {
			acc += r.hist[end-k] * downCoeffs[k]
		}
		dst[outIdx] = clampInt16(acc)
		outIdx++
	}
	return need, nil
}

// Process20ms decimates a 20ms 24kHz frame (480 samples) into a 20ms 8kHz frame (160 samples).
func (r *DownResampler24to8) Process20ms(dst *[FrameSamples20ms]int16, src *[FrameSamples24k20ms]int16) {
	_, _ = r.Process(dst[:], src[:])
}

// DownResampler16to8 performs zero-allocation 2:1 anti-aliasing decimation from 16kHz to 8kHz.
type DownResampler16to8 struct {
	hist [down16TotalTaps * 2]float32
	pos  int
}

// NewDownResampler16to8 allocates a dedicated stateful 16kHz->8kHz resampler for a single call leg.
func NewDownResampler16to8() *DownResampler16to8 {
	return &DownResampler16to8{}
}

// Reset zeroes the internal FIR delay line.
func (r *DownResampler16to8) Reset() {
	clear(r.hist[:])
	r.pos = 0
}

// Process decimates src (16kHz PCM16, multiple of 2) into dst (8kHz PCM16).
func (r *DownResampler16to8) Process(dst, src []int16) (int, error) {
	if len(src)%down16Factor != 0 {
		return 0, ErrInvalidBufferLen
	}
	need := len(src) / down16Factor
	if len(dst) < need {
		return 0, ErrInvalidBufferLen
	}
	outIdx := 0
	for i := 0; i < len(src); i += down16Factor {
		for j := 0; j < down16Factor; j++ {
			f := float32(src[i+j])
			r.hist[r.pos] = f
			r.hist[r.pos+down16TotalTaps] = f
			r.pos++
			if r.pos == down16TotalTaps {
				r.pos = 0
			}
		}
		end := r.pos + down16TotalTaps - 1
		var acc float32
		for k := 0; k < down16TotalTaps; k++ {
			acc += r.hist[end-k] * down16Coeffs[k]
		}
		dst[outIdx] = clampInt16(acc)
		outIdx++
	}
	return need, nil
}

// Process20ms decimates a 20ms 16kHz frame (320 samples) into a 20ms 8kHz frame (160 samples).
func (r *DownResampler16to8) Process20ms(dst *[FrameSamples20ms]int16, src *[FrameSamples16k20ms]int16) {
	_, _ = r.Process(dst[:], src[:])
}
