package audio

import (
	"encoding/binary"
	"math"
	"strings"
	"sync"
)

const (
	AmbientNone       = "none"
	AmbientHallSoft   = "hall_soft"
	AmbientOfficeDesk = "office_desk"
	AmbientRoomWarm   = "room_warm"

	ambientLoopSamples = SampleRate8k * 4 // 4.0 seconds @ 8kHz (32000 samples)
	ambientMinDB       = -56
	ambientMaxDB       = -24
	ambientDefaultDB   = -40
)

type ambientProfile struct {
	seed       uint64
	envSeed    uint64
	hpHz       float64
	lpHz       float64
	pinkWeight float64
	envDepth   float64
}

var (
	ambientProfiles = map[string]ambientProfile{
		AmbientHallSoft: {
			seed:       0x9e3779b97f4a7c15,
			envSeed:    0x6a09e667f3bcc908,
			hpHz:       120.0,
			lpHz:       2200.0,
			pinkWeight: 0.65,
			envDepth:   0.14,
		},
		AmbientOfficeDesk: {
			seed:       0xbf58476d1ce4e5b9,
			envSeed:    0xbb67ae8584caa73b,
			hpHz:       140.0,
			lpHz:       2600.0,
			pinkWeight: 0.78,
			envDepth:   0.10,
		},
		AmbientRoomWarm: {
			seed:       0x94d049bb133111eb,
			envSeed:    0x3c6ef372fe94f82b,
			hpHz:       120.0,
			lpHz:       1800.0,
			pinkWeight: 0.55,
			envDepth:   0.12,
		},
	}

	ambientLoops map[string][]float32
)

func init() {
	ambientLoops = make(map[string][]float32, len(ambientProfiles))
	for kind, prof := range ambientProfiles {
		ambientLoops[kind] = buildAmbientLoop(prof)
	}
}

// prng64 is a deterministic xorshift64* generator for reproducible noise synthesis.
type prng64 struct {
	state uint64
}

func (p *prng64) nextUnit() float64 {
	x := p.state
	x ^= x >> 12
	x ^= x << 25
	x ^= x >> 27
	p.state = x
	v := x * 0x2545f4914f6cdd1d
	// Map upper 53 bits to [-1.0, 1.0).
	u := float64(v>>11) * (1.0 / float64(uint64(1)<<53))
	return u*2.0 - 1.0
}

// biquad implements a 2nd-order direct-form II transposed IIR filter.
type biquad struct {
	b0, b1, b2 float64
	a1, a2     float64
	z1, z2     float64
}

func newButterworthHP(fc, fs float64) biquad {
	k := math.Tan(math.Pi * fc / fs)
	k2 := k * k
	sqrt2 := math.Sqrt2
	norm := 1.0 / (1.0 + sqrt2*k + k2)
	return biquad{
		b0: norm,
		b1: -2.0 * norm,
		b2: norm,
		a1: 2.0 * (k2 - 1.0) * norm,
		a2: (1.0 - sqrt2*k + k2) * norm,
	}
}

func newButterworthLP(fc, fs float64) biquad {
	k := math.Tan(math.Pi * fc / fs)
	k2 := k * k
	sqrt2 := math.Sqrt2
	norm := 1.0 / (1.0 + sqrt2*k + k2)
	return biquad{
		b0: k2 * norm,
		b1: 2.0 * k2 * norm,
		b2: k2 * norm,
		a1: 2.0 * (k2 - 1.0) * norm,
		a2: (1.0 - sqrt2*k + k2) * norm,
	}
}

func (b *biquad) step(x float64) float64 {
	y := b.b0*x + b.z1
	b.z1 = b.b1*x - b.a1*y + b.z2
	b.z2 = b.b2*x - b.a2*y
	return y
}

// buildAmbientLoop synthesizes a seamless 4.0s (32000-sample @ 8kHz) unit-RMS natural room
// noise loop using deterministic pink/brownian noise, a telephone-band Butterworth bandpass,
// a slow organic noise-driven room-tone envelope, and equal-power zero-crossing loop wrapping.
func buildAmbientLoop(prof ambientProfile) []float32 {
	const (
		settleLen = 2000
		xfadeLen  = 1600 // 200ms equal-power crossfade
	)
	total := settleLen + ambientLoopSamples + xfadeLen
	rng := prng64{state: prof.seed}
	envRng := prng64{state: prof.envSeed}

	hp := newButterworthHP(prof.hpHz, float64(SampleRate8k))
	lp := newButterworthLP(prof.lpHz, float64(SampleRate8k))

	// Paul Kellet 7-pole pink noise filter state + leaky brownian integrator.
	var p0, p1, p2, p3, p4, p5, p6 float64
	var brown float64

	// Ultra-slow organic room-tone envelope (1-pole IIR on independent PRNG, ~0.35 Hz).
	envAlpha := 1.0 - math.Exp(-2.0*math.Pi*0.35/float64(SampleRate8k))
	envState := 0.0
	rawEnv := make([]float64, ambientLoopSamples+xfadeLen)
	rawSig := make([]float64, ambientLoopSamples+xfadeLen)

	brownWeight := 1.0 - prof.pinkWeight
	for i := 0; i < total; i++ {
		w := rng.nextUnit()
		p0 = 0.99886*p0 + w*0.0555179
		p1 = 0.99332*p1 + w*0.0750759
		p2 = 0.96900*p2 + w*0.1538520
		p3 = 0.86650*p3 + w*0.3104856
		p4 = 0.55000*p4 + w*0.5329522
		p5 = -0.7616*p5 - w*0.0168980
		pink := (p0 + p1 + p2 + p3 + p4 + p5 + p6 + w*0.5362) * 0.11
		p6 = w * 0.115926

		brown = 0.92*brown + w*0.07
		mixed := prof.pinkWeight*pink + brownWeight*brown
		bp := lp.step(hp.step(mixed))

		envState += envAlpha * (envRng.nextUnit() - envState)
		if i >= settleLen {
			idx := i - settleLen
			rawSig[idx] = bp
			rawEnv[idx] = envState
		}
	}

	// Normalize the organic envelope to [1 - envDepth, 1 + envDepth].
	var envMax float64
	for _, e := range rawEnv {
		if a := math.Abs(e); a > envMax {
			envMax = a
		}
	}
	if envMax > 1e-9 {
		for i := range rawSig {
			mod := 1.0 + prof.envDepth*(rawEnv[i]/envMax)
			rawSig[i] *= mod
		}
	}

	// Equal-power crossfade tail into head so loop[ambientLoopSamples-1] flows seamlessly into loop[0].
	loop := make([]float64, ambientLoopSamples)
	copy(loop, rawSig[:ambientLoopSamples])
	tail := rawSig[ambientLoopSamples : ambientLoopSamples+xfadeLen]
	for i := 0; i < xfadeLen; i++ {
		t := float64(i) / float64(xfadeLen)
		wOut := math.Cos(0.5 * math.Pi * t)
		wIn := math.Sin(0.5 * math.Pi * t)
		loop[i] = loop[i]*wIn + tail[i]*wOut
	}

	// Remove residual DC offset.
	var mean float64
	for _, v := range loop {
		mean += v
	}
	mean /= float64(ambientLoopSamples)
	for i := range loop {
		loop[i] -= mean
	}

	// Rotate loop to start at the cleanest zero-crossing boundary.
	bestIdx := 0
	bestScore := math.MaxFloat64
	for i := 0; i < ambientLoopSamples; i++ {
		prev := loop[(i+ambientLoopSamples-1)%ambientLoopSamples]
		curr := loop[i]
		if (prev <= 0 && curr >= 0) || (prev >= 0 && curr <= 0) {
			score := math.Abs(curr) + math.Abs(prev) + math.Abs(curr-prev)
			if score < bestScore {
				bestScore = score
				bestIdx = i
			}
		}
	}

	rotated := make([]float64, ambientLoopSamples)
	copy(rotated, loop[bestIdx:])
	copy(rotated[ambientLoopSamples-bestIdx:], loop[:bestIdx])

	// Normalize to exact unit RMS so AmbientTrack gain directly targets dBFS.
	var sumSq float64
	for _, v := range rotated {
		sumSq += v * v
	}
	rms := math.Sqrt(sumSq / float64(ambientLoopSamples))
	invRMS := 1.0
	if rms > 1e-12 {
		invRMS = 1.0 / rms
	}

	out := make([]float32, ambientLoopSamples)
	for i, v := range rotated {
		out[i] = float32(v * invRMS)
	}
	return out
}

// AmbientTrack streams a continuous, loop-wrapped natural room-tone bed at a calibrated dBFS level.
type AmbientTrack struct {
	mu   sync.Mutex
	kind string
	db   int
	gain float64
	loop []float32
	pos  int
}

// NewAmbientTrack constructs an AmbientTrack for the given preset kind and target level in dBFS.
// Target dBFS is clamped to [-56, -24] (default -40 when db == 0). Returns nil for "none" or empty.
func NewAmbientTrack(kind string, db int) *AmbientTrack {
	norm := strings.ToLower(strings.TrimSpace(kind))
	if norm == "" || norm == AmbientNone {
		return nil
	}
	loop, ok := ambientLoops[norm]
	if !ok {
		return nil
	}
	if db == 0 {
		db = ambientDefaultDB
	} else if db < ambientMinDB {
		db = ambientMinDB
	} else if db > ambientMaxDB {
		db = ambientMaxDB
	}
	gain := fullScalePCM16 * math.Pow(10.0, float64(db)/20.0)
	return &AmbientTrack{
		kind: norm,
		db:   db,
		gain: gain,
		loop: loop,
	}
}

// Kind returns the normalized preset name of the ambient track.
func (t *AmbientTrack) Kind() string {
	if t == nil {
		return AmbientNone
	}
	return t.kind
}

// DB returns the clamped target level in dBFS.
func (t *AmbientTrack) DB() int {
	if t == nil {
		return 0
	}
	return t.db
}

// Cursor returns the current sample offset in the 4.0-second loop.
func (t *AmbientTrack) Cursor() int {
	if t == nil {
		return 0
	}
	t.mu.Lock()
	pos := t.pos
	t.mu.Unlock()
	return pos
}

func satInt16(v int) int16 {
	if v > 32767 {
		return 32767
	}
	if v < -32768 {
		return -32768
	}
	return int16(v)
}

func (t *AmbientTrack) nextSampleLocked() int16 {
	s := float64(t.loop[t.pos]) * t.gain
	t.pos++
	if t.pos >= len(t.loop) {
		t.pos = 0
	}
	return satInt16(int(math.Round(s)))
}

// NextFrame fills dst with continuous 16-bit PCM ambient samples without phase jumps.
func (t *AmbientTrack) NextFrame(dst []int16) {
	if t == nil || len(t.loop) == 0 || len(dst) == 0 {
		return
	}
	t.mu.Lock()
	for i := range dst {
		dst[i] = t.nextSampleLocked()
	}
	t.mu.Unlock()
}

// NextFrameBytes allocates and returns n bytes of little-endian 16-bit PCM ambient samples.
func (t *AmbientTrack) NextFrameBytes(n int) []byte {
	out := make([]byte, n)
	if t == nil || len(t.loop) == 0 || n < 2 {
		return out
	}
	t.mu.Lock()
	for i := 0; i+1 < n; i += 2 {
		binary.LittleEndian.PutUint16(out[i:i+2], uint16(t.nextSampleLocked()))
	}
	t.mu.Unlock()
	return out
}

// MixFrame linearly mixes continuous ambient samples into little-endian 16-bit speechPCM with
// saturating int16 clamping, returning a fresh slice so speechPCM is never mutated.
func (t *AmbientTrack) MixFrame(speechPCM []byte) []byte {
	out := make([]byte, len(speechPCM))
	if t == nil || len(t.loop) == 0 {
		copy(out, speechPCM)
		return out
	}
	t.mu.Lock()
	for i := 0; i+1 < len(speechPCM); i += 2 {
		s := int(int16(binary.LittleEndian.Uint16(speechPCM[i : i+2])))
		a := int(t.nextSampleLocked())
		binary.LittleEndian.PutUint16(out[i:i+2], uint16(satInt16(s+a)))
	}
	if len(speechPCM)%2 == 1 {
		out[len(speechPCM)-1] = speechPCM[len(speechPCM)-1]
	}
	t.mu.Unlock()
	return out
}
