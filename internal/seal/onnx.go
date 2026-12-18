package seal

import (
	"context"
	"crypto/rand"
	"encoding/binary"
	"errors"
	"fmt"
	"log/slog"
	"math"
	"runtime"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"unicode"
	"unsafe"

	"golang.org/x/crypto/chacha20poly1305"
)

const (
	ONNXMagic           = "TONEONNX1"
	ONNXKeySize         = chacha20poly1305.KeySize   // 32 bytes
	ONNXNonceSize       = chacha20poly1305.NonceSizeX // 24 bytes
	ONNXWorkerCount     = 4
	VADContextSamples   = 32
	VADNewSamples       = 256
	VADWindowSamples    = VADContextSamples + VADNewSamples // 288 samples @ 16kHz
	VADStateFloats      = 2 * 1 * 128                       // Silero VAD v5 state tensor [2, 1, 128]
	VADSampleRate16k    = int64(16000)
	VADHangoverMS       = 320
	VADBargeInMS        = 160
	VADFrameMS          = 16 // 256 / 16000 = 16ms
	EmbeddingDim        = 192
	DefaultCosineMin    = float32(0.78)
	MinEnrollSNRdB      = 18.0
	MinEnrollTranscript = 0.90
)

var (
	ErrInvalidONNXKey    = errors.New("seal: onnx key must be 32 bytes")
	ErrInvalidONNXBlob   = errors.New("seal: malformed or tampered encrypted onnx blob")
	ErrPoolClosed        = errors.New("seal: inference pool closed")
	ErrLowEnrollSNR      = errors.New("seal: enrollment audio snr below 18.0 dB")
	ErrLowEnrollAccuracy = errors.New("seal: enrollment transcript accuracy below 90%")
	ErrInvalidEmbedding  = errors.New("seal: embedding must be 192 float32 dims")
)

// EncryptONNX encrypts plaintext ONNX model bytes in memory with XChaCha20-Poly1305.
func EncryptONNX(key32 []byte, plaintext []byte) ([]byte, error) {
	if len(key32) != ONNXKeySize {
		return nil, ErrInvalidONNXKey
	}
	aead, err := chacha20poly1305.NewX(key32)
	if err != nil {
		return nil, err
	}
	nonce := make([]byte, ONNXNonceSize)
	if _, err := rand.Read(nonce); err != nil {
		return nil, err
	}
	out := make([]byte, len(ONNXMagic)+ONNXNonceSize, len(ONNXMagic)+ONNXNonceSize+len(plaintext)+aead.Overhead())
	copy(out[:len(ONNXMagic)], ONNXMagic)
	copy(out[len(ONNXMagic):], nonce)
	out = aead.Seal(out, nonce, plaintext, []byte(ONNXMagic))
	return out, nil
}

// DecryptONNX decrypts an encrypted .onnx.enc blob purely in memory with XChaCha20-Poly1305.
func DecryptONNX(key32 []byte, encBlob []byte) ([]byte, error) {
	if len(key32) != ONNXKeySize {
		return nil, ErrInvalidONNXKey
	}
	hdrLen := len(ONNXMagic) + ONNXNonceSize
	if len(encBlob) <= hdrLen || string(encBlob[:len(ONNXMagic)]) != ONNXMagic {
		return nil, ErrInvalidONNXBlob
	}
	aead, err := chacha20poly1305.NewX(key32)
	if err != nil {
		return nil, err
	}
	nonce := encBlob[len(ONNXMagic):hdrLen]
	cipher := encBlob[hdrLen:]
	plain, err := aead.Open(nil, nonce, cipher, []byte(ONNXMagic))
	if err != nil {
		return nil, ErrInvalidONNXBlob
	}
	return plain, nil
}

// ORTHealth exposes the live runtime status of native ONNX Runtime sessions.
type ORTHealth struct {
	Status      string `json:"status"` // "online" or "degraded"
	VADLoaded   bool   `json:"vad_loaded"`
	VoiceLoaded bool   `json:"voice_loaded"`
	LibPath     string `json:"lib_path,omitempty"`
	Warning     string `json:"warning,omitempty"`
}

// PoolConfig configures the 4-worker LockOSThread inference pool.
type PoolConfig struct {
	ORTLibPath       string
	ONNXKey32        []byte
	VADModelEnc      []byte
	VoiceModelEnc    []byte
	VADInputName     string
	VADStateInName   string
	VADSRInName      string
	VADOutputName    string
	VADStateOutName  string
	EmbInputName     string
	EmbOutputName    string
	Logger           *slog.Logger
}

type inferKind uint8

const (
	inferVAD inferKind = iota + 1
	inferEmbed
)

type inferJob struct {
	kind   inferKind
	vadIn  [VADWindowSamples]float32
	embIn  []int16
	doneCh chan inferResult
}

type inferResult struct {
	vadProb float32
	emb     [EmbeddingDim]float32
	err     error
}

// InferencePool runs a fixed 4-worker runtime.LockOSThread() micro-batch pool.
// When an encrypted .onnx.enc model and native libonnxruntime are supplied, sessions are loaded
// directly from memory via CreateSessionFromArray with zero /tmp disk writes and immediate plaintext zeroing.
// When native libonnxruntime is unavailable, deterministic pure-Go DSP inference serves as the active backend.
type InferencePool struct {
	vadSess         *ortSession
	embSess         *ortSession
	vadInName       string
	vadStateInName  string
	vadSRInName     string
	vadOutName      string
	vadStateOutName string
	embInName       string
	embOutName      string
	vadStateMu      sync.Mutex
	vadState        [VADStateFloats]float32
	logger          *slog.Logger
	health          ORTHealth
	jobs            chan inferJob
	quit            chan struct{}
	wg              sync.WaitGroup
	closeOnce       sync.Once
	closed          atomic.Bool
	ortActive       atomic.Bool
}

// NewInferencePool initializes encrypted ONNX sessions (if configured) and starts 4 LockOSThread workers.
func NewInferencePool(cfg PoolConfig) (*InferencePool, error) {
	logger := cfg.Logger
	if logger == nil {
		logger = slog.Default()
	}
	p := &InferencePool{
		vadInName:       firstNonEmptyStr(cfg.VADInputName, "input"),
		vadStateInName:  firstNonEmptyStr(cfg.VADStateInName, "state"),
		vadSRInName:     firstNonEmptyStr(cfg.VADSRInName, "sr"),
		vadOutName:      firstNonEmptyStr(cfg.VADOutputName, "output"),
		vadStateOutName: firstNonEmptyStr(cfg.VADStateOutName, "stateN"),
		embInName:       firstNonEmptyStr(cfg.EmbInputName, "input"),
		embOutName:      firstNonEmptyStr(cfg.EmbOutputName, "output"),
		logger:          logger,
		health: ORTHealth{
			Status:  "degraded",
			LibPath: strings.TrimSpace(cfg.ORTLibPath),
		},
		jobs: make(chan inferJob, 64),
		quit: make(chan struct{}),
	}

	var warnings []string

	if len(cfg.VADModelEnc) > 0 {
		plain, err := DecryptONNX(cfg.ONNXKey32, cfg.VADModelEnc)
		if err != nil {
			return nil, fmt.Errorf("decrypt vad model: %w", err)
		}
		if strings.TrimSpace(cfg.ORTLibPath) == "" {
			msg := "vad model provided without ORTLibPath; falling back to DSP VAD"
			warnings = append(warnings, msg)
			logger.Warn("onnx runtime unavailable", slog.String("model", "vad"), slog.String("reason", msg))
		} else {
			sess, sErr := newORTMemorySession(cfg.ORTLibPath, plain, 1)
			if sErr != nil {
				msg := "vad ort load failed: " + sErr.Error()
				warnings = append(warnings, msg)
				logger.Warn("onnx runtime load failed; falling back to DSP", slog.String("model", "vad"), slog.String("lib", cfg.ORTLibPath), slog.Any("err", sErr))
			} else {
				p.vadSess = sess
				p.health.VADLoaded = true
				p.ortActive.Store(true)
			}
		}
		clear(plain)
	}

	if len(cfg.VoiceModelEnc) > 0 {
		plain, err := DecryptONNX(cfg.ONNXKey32, cfg.VoiceModelEnc)
		if err != nil {
			if p.vadSess != nil {
				p.vadSess.close()
			}
			return nil, fmt.Errorf("decrypt voice model: %w", err)
		}
		if strings.TrimSpace(cfg.ORTLibPath) == "" {
			msg := "voice model provided without ORTLibPath; falling back to DSP embedding"
			warnings = append(warnings, msg)
			logger.Warn("onnx runtime unavailable", slog.String("model", "voice"), slog.String("reason", msg))
		} else {
			sess, sErr := newORTMemorySession(cfg.ORTLibPath, plain, 1)
			if sErr != nil {
				msg := "voice ort load failed: " + sErr.Error()
				warnings = append(warnings, msg)
				logger.Warn("onnx runtime load failed; falling back to DSP", slog.String("model", "voice"), slog.String("lib", cfg.ORTLibPath), slog.Any("err", sErr))
			} else {
				p.embSess = sess
				p.health.VoiceLoaded = true
				p.ortActive.Store(true)
			}
		}
		clear(plain)
	}

	if p.ortActive.Load() {
		p.health.Status = "online"
	} else if len(warnings) == 0 {
		msg := "no native onnx models loaded; running pure-Go DSP backend"
		warnings = append(warnings, msg)
		logger.Warn("onnx runtime degraded", slog.String("reason", msg))
	}
	if len(warnings) > 0 {
		p.health.Warning = strings.Join(warnings, "; ")
	}

	for w := 0; w < ONNXWorkerCount; w++ {
		p.wg.Add(1)
		go p.worker()
	}
	return p, nil
}

func firstNonEmptyStr(val, fallback string) string {
	if s := strings.TrimSpace(val); s != "" {
		return s
	}
	return fallback
}

// UsingNativeORT reports whether at least one native ONNX Runtime session is active via CreateSessionFromArray.
func (p *InferencePool) UsingNativeORT() bool {
	return p != nil && p.ortActive.Load()
}

// ORTHealth returns the explicit health state and degradation reason of native ONNX Runtime sessions.
func (p *InferencePool) ORTHealth() ORTHealth {
	if p == nil {
		return ORTHealth{Status: "degraded", Warning: "inference pool not initialized"}
	}
	return p.health
}

// ResetVADState zeroes the recurrent Silero VAD v5 hidden state tensor [2, 1, 128].
func (p *InferencePool) ResetVADState() {
	if p == nil {
		return
	}
	p.vadStateMu.Lock()
	clear(p.vadState[:])
	p.vadStateMu.Unlock()
}

func (p *InferencePool) worker() {
	runtime.LockOSThread()
	defer runtime.UnlockOSThread()
	defer p.wg.Done()

	for {
		select {
		case <-p.quit:
			return
		case job, ok := <-p.jobs:
			if !ok {
				return
			}
			var res inferResult
			switch job.kind {
			case inferVAD:
				res.vadProb, res.err = p.evalVAD288(job.vadIn[:])
			case inferEmbed:
				res.emb, res.err = p.evalEmbed8k(job.embIn)
			}
			job.doneCh <- res
		}
	}
}

// Close shuts down the 4 OS-locked workers and releases native ORT sessions.
func (p *InferencePool) Close() {
	if p == nil {
		return
	}
	p.closeOnce.Do(func() {
		p.closed.Store(true)
		close(p.quit)
		p.wg.Wait()
		if p.vadSess != nil {
			p.vadSess.close()
		}
		if p.embSess != nil {
			p.embSess.close()
		}
	})
}

// InferVAD288 runs Silero-VAD v5 288-sample (32 context + 256 new @ 16kHz) speech probability inference.
func (p *InferencePool) InferVAD288(ctx context.Context, win288 []float32) (float32, error) {
	if p == nil || p.closed.Load() {
		return 0, ErrPoolClosed
	}
	if len(win288) != VADWindowSamples {
		return 0, fmt.Errorf("seal: vad window must be %d samples, got %d", VADWindowSamples, len(win288))
	}
	job := inferJob{
		kind:   inferVAD,
		doneCh: make(chan inferResult, 1),
	}
	copy(job.vadIn[:], win288)

	select {
	case <-ctx.Done():
		return 0, ctx.Err()
	case p.jobs <- job:
	}
	select {
	case <-ctx.Done():
		return 0, ctx.Err()
	case res := <-job.doneCh:
		return res.vadProb, res.err
	}
}

// ExtractEmbedding8k extracts an L2-normalized 192-dim speaker embedding from 8kHz PCM16 audio.
func (p *InferencePool) ExtractEmbedding8k(ctx context.Context, pcm8k []int16) ([EmbeddingDim]float32, error) {
	var zero [EmbeddingDim]float32
	if p == nil || p.closed.Load() {
		return zero, ErrPoolClosed
	}
	if len(pcm8k) < 160 {
		return zero, errors.New("seal: audio too short for embedding extraction")
	}
	job := inferJob{
		kind:   inferEmbed,
		embIn:  pcm8k,
		doneCh: make(chan inferResult, 1),
	}
	select {
	case <-ctx.Done():
		return zero, ctx.Err()
	case p.jobs <- job:
	}
	select {
	case <-ctx.Done():
		return zero, ctx.Err()
	case res := <-job.doneCh:
		return res.emb, res.err
	}
}

func (p *InferencePool) evalVAD288(win []float32) (float32, error) {
	if p.vadSess != nil {
		p.vadStateMu.Lock()
		stateIn := p.vadState
		p.vadStateMu.Unlock()

		sr := [1]int64{VADSampleRate16k}
		outProb := [1]float32{}
		var stateOut [VADStateFloats]float32

		err := p.vadSess.runTensors(
			[]ortTensorIn{
				{
					Name:     p.vadInName,
					ElemType: ortElemTypeFloat32,
					Data:     unsafe.Pointer(&win[0]),
					ByteLen:  len(win) * 4,
					Shape:    []int64{1, int64(len(win))},
				},
				{
					Name:     p.vadStateInName,
					ElemType: ortElemTypeFloat32,
					Data:     unsafe.Pointer(&stateIn[0]),
					ByteLen:  len(stateIn) * 4,
					Shape:    []int64{2, 1, 128},
				},
				{
					Name:     p.vadSRInName,
					ElemType: ortElemTypeInt64,
					Data:     unsafe.Pointer(&sr[0]),
					ByteLen:  8,
					Shape:    []int64{1},
				},
			},
			[]ortTensorOut{
				{
					Name:    p.vadOutName,
					Data:    unsafe.Pointer(&outProb[0]),
					ByteLen: 4,
				},
				{
					Name:    p.vadStateOutName,
					Data:    unsafe.Pointer(&stateOut[0]),
					ByteLen: len(stateOut) * 4,
				},
			},
		)
		runtime.KeepAlive(win)
		runtime.KeepAlive(stateIn)
		runtime.KeepAlive(sr)
		if err == nil {
			p.vadStateMu.Lock()
			p.vadState = stateOut
			p.vadStateMu.Unlock()
			prob := outProb[0]
			if prob < 0 {
				prob = 0
			} else if prob > 1 {
				prob = 1
			}
			return prob, nil
		}
		p.logger.Warn("ort vad inference error; falling back to dsp", slog.Any("err", err))
	}
	return dspVADProbability(win), nil
}

func (p *InferencePool) evalEmbed8k(pcm8k []int16) ([EmbeddingDim]float32, error) {
	if p.embSess != nil {
		floats := make([]float32, len(pcm8k))
		for i, s := range pcm8k {
			floats[i] = float32(s) / 32768.0
		}
		out := make([]float32, EmbeddingDim)
		shape := []int64{1, int64(len(floats))}
		if err := p.embSess.runFloat32(p.embInName, floats, shape, p.embOutName, out); err == nil {
			var emb [EmbeddingDim]float32
			copy(emb[:], out)
			normalizeL2(&emb)
			return emb, nil
		} else {
			p.logger.Warn("ort voice embedding error; falling back to dsp", slog.Any("err", err))
		}
	}
	return dspEmbedding192(pcm8k), nil
}

func dspVADProbability(win []float32) float32 {
	if len(win) > VADContextSamples {
		win = win[VADContextSamples:]
	}
	var sumSq float64
	var zcr int
	prevPos := win[0] >= 0
	for i := 0; i < len(win); i++ {
		v := float64(win[i])
		sumSq += v * v
		curPos := win[i] >= 0
		if i > 0 && curPos != prevPos {
			zcr++
		}
		prevPos = curPos
	}
	rms := math.Sqrt(sumSq / float64(len(win)))
	if rms < 1e-6 {
		return 0.01
	}
	db := 20.0 * math.Log10(rms)
	// Typical speech sits in [-42 dBFS, -3 dBFS] with ZCR < 0.35 at 16kHz.
	zcrRate := float64(zcr) / float64(len(win))
	energyScore := (db + 45.0) / 25.0
	if energyScore < 0 {
		energyScore = 0
	} else if energyScore > 1 {
		energyScore = 1
	}
	if zcrRate > 0.45 {
		energyScore *= 0.4
	}
	return float32(energyScore)
}

func dspEmbedding192(pcm8k []int16) [EmbeddingDim]float32 {
	// Extract spectral-envelope + pitch-harmonic signature across 8kHz frames and project to 192 L2-normalized dims.
	const frameLen = 160 // 20ms @ 8kHz
	const hop = 80
	const numBands = 48

	var bandEnergy [numBands]float64
	var bandSq [numBands]float64
	frames := 0

	for start := 0; start+frameLen <= len(pcm8k); start += hop {
		frames++
		var x [frameLen]float64
		for n := 0; n < frameLen; n++ {
			w := 0.5 - 0.5*math.Cos(2.0*math.Pi*float64(n)/float64(frameLen-1))
			x[n] = (float64(pcm8k[start+n]) / 32768.0) * w
		}
		// Evaluate 48 Goertzel/DFT frequency bins across 80Hz..3840Hz (80Hz spacing).
		for b := 0; b < numBands; b++ {
			freq := float64(80 + b*80)
			omega := 2.0 * math.Pi * freq / float64(SampleRate8k)
			coeff := 2.0 * math.Cos(omega)
			var q1, q2 float64
			for n := 0; n < frameLen; n++ {
				q0 := coeff*q1 - q2 + x[n]
				q2 = q1
				q1 = q0
			}
			mag2 := q1*q1 + q2*q2 - q1*q2*coeff
			if mag2 < 1e-12 {
				mag2 = 1e-12
			}
			logE := math.Log(mag2)
			bandEnergy[b] += logE
			bandSq[b] += logE * logE
		}
	}

	var emb [EmbeddingDim]float32
	if frames == 0 {
		emb[0] = 1.0
		return emb
	}
	invF := 1.0 / float64(frames)

	// Center spectral envelope across bands so loudness cancels out (speaker timbre invariance).
	var meanAcrossBands float64
	var meanBands [numBands]float64
	var stdBands [numBands]float64
	for b := 0; b < numBands; b++ {
		m := bandEnergy[b] * invF
		meanBands[b] = m
		meanAcrossBands += m
		v := bandSq[b]*invF - m*m
		if v < 0 {
			v = 0
		}
		stdBands[b] = math.Sqrt(v)
	}
	meanAcrossBands /= float64(numBands)

	// Populate 192 dims: [0..47] centered spectral envelope, [48..95] spectral std,
	// [96..143] first spectral slope, [144..191] second spectral curvature.
	for b := 0; b < numBands; b++ {
		emb[b] = float32(meanBands[b] - meanAcrossBands)
		emb[numBands+b] = float32(stdBands[b])
		prev := meanBands[b]
		if b > 0 {
			prev = meanBands[b-1]
		}
		nxt := meanBands[b]
		if b+1 < numBands {
			nxt = meanBands[b+1]
		}
		emb[2*numBands+b] = float32(nxt - prev)
		emb[3*numBands+b] = float32(nxt - 2.0*meanBands[b] + prev)
	}
	normalizeL2(&emb)
	return emb
}

func normalizeL2(v *[EmbeddingDim]float32) {
	var sum float64
	for i := 0; i < EmbeddingDim; i++ {
		val := float64(v[i])
		sum += val * val
	}
	if sum <= 0 {
		v[0] = 1.0
		return
	}
	inv := float32(1.0 / math.Sqrt(sum))
	for i := 0; i < EmbeddingDim; i++ {
		v[i] *= inv
	}
}

// CosineSimilarity computes cosine similarity between two L2-normalized 192-dim embeddings.
func CosineSimilarity(a, b [EmbeddingDim]float32) float32 {
	var dot, normA, normB float64
	for i := 0; i < EmbeddingDim; i++ {
		av := float64(a[i])
		bv := float64(b[i])
		dot += av * bv
		normA += av * av
		normB += bv * bv
	}
	if normA <= 0 || normB <= 0 {
		return 0
	}
	return float32(dot / (math.Sqrt(normA) * math.Sqrt(normB)))
}

// EncodeEmbedding serializes a 192-dim float32 embedding to 768 little-endian bytes for BYTEA storage.
func EncodeEmbedding(emb [EmbeddingDim]float32) []byte {
	out := make([]byte, EmbeddingDim*4)
	for i := 0; i < EmbeddingDim; i++ {
		binary.LittleEndian.PutUint32(out[i*4:i*4+4], math.Float32bits(emb[i]))
	}
	return out
}

// DecodeEmbedding deserializes 768 little-endian bytes back to [192]float32.
func DecodeEmbedding(raw []byte) ([EmbeddingDim]float32, error) {
	var out [EmbeddingDim]float32
	if len(raw) != EmbeddingDim*4 {
		return out, ErrInvalidEmbedding
	}
	for i := 0; i < EmbeddingDim; i++ {
		out[i] = math.Float32frombits(binary.LittleEndian.Uint32(raw[i*4 : i*4+4]))
	}
	return out, nil
}

// VADEvent summarizes Silero-VAD v5 streaming frame state including hangover and barge-in detection.
type VADEvent struct {
	Prob           float32
	InSpeech       bool
	BargeIn        bool
	EchoSuppressed bool
	SpeechMS       int
	NearDB         float64
	EchoFloorDB    float64
}

// VADStream maintains the 32-sample history context for 288-sample Silero-VAD v5 frames,
// enforcing 320ms hangover, >=160ms barge-in triggering, and +6 dB echo-aware barge-in gating.
type VADStream struct {
	pool          *InferencePool
	ctx32         [VADContextSamples]float32
	win288        [VADWindowSamples]float32
	threshold     float32
	hangoverMS    int
	bargeInMS     int
	speechRunMS   int
	hangoverRemMS int
	inSpeech      bool
	echoAttenDB   float64
	echoMarginDB  float64
}

// NewVADStream initializes a stateful Silero-VAD v5 stream bound to pool.
func NewVADStream(pool *InferencePool, threshold float32) *VADStream {
	if threshold <= 0 || threshold >= 1 {
		threshold = 0.50
	}
	return &VADStream{
		pool:         pool,
		threshold:    threshold,
		hangoverMS:   VADHangoverMS,
		bargeInMS:    VADBargeInMS,
		echoAttenDB:  12.0,
		echoMarginDB: 6.0,
	}
}

// PCM16RMSDB computes short-term RMS energy in dBFS for a PCM16 frame.
func PCM16RMSDB(pcm []int16) float64 {
	if len(pcm) == 0 {
		return -96.0
	}
	var sumSq float64
	for _, s := range pcm {
		f := float64(s) / 32768.0
		sumSq += f * f
	}
	rms := math.Sqrt(sumSq / float64(len(pcm)))
	if rms < 1e-5 {
		return -96.0
	}
	return 20.0 * math.Log10(rms)
}

// Push256 processes 256 new 16kHz PCM16 samples (16ms), prepending the 32-sample context window.
func (s *VADStream) Push256(ctx context.Context, pcm256 []int16) (VADEvent, error) {
	return s.Push256EchoAware(ctx, pcm256, -96.0, false)
}

// Push256EchoAware processes 256 new 16kHz Ch1 samples and enforces the +6 dB echo-aware barge-in
// gate whenever AI Ch0 playback is active so PSTN speakerphone echo never self-interrupts AI.
func (s *VADStream) Push256EchoAware(ctx context.Context, pcm256 []int16, ch0RMSDB float64, aiActive bool) (VADEvent, error) {
	if len(pcm256) != VADNewSamples {
		return VADEvent{}, fmt.Errorf("seal: expected %d new 16kHz samples, got %d", VADNewSamples, len(pcm256))
	}
	copy(s.win288[:VADContextSamples], s.ctx32[:])
	for i := 0; i < VADNewSamples; i++ {
		f := float32(pcm256[i]) / 32768.0
		s.win288[VADContextSamples+i] = f
	}
	copy(s.ctx32[:], s.win288[VADNewSamples:])

	prob, err := s.pool.InferVAD288(ctx, s.win288[:])
	if err != nil {
		return VADEvent{}, err
	}

	nearDB := PCM16RMSDB(pcm256)
	echoFloorDB := ch0RMSDB - s.echoAttenDB
	echoSuppressed := false
	isSpeech := prob >= s.threshold
	if isSpeech && aiActive && ch0RMSDB > -60.0 && nearDB < echoFloorDB+s.echoMarginDB {
		echoSuppressed = true
		isSpeech = false
	}

	bargeIn := false
	if isSpeech {
		s.inSpeech = true
		s.hangoverRemMS = s.hangoverMS
		s.speechRunMS += VADFrameMS
		if s.speechRunMS >= s.bargeInMS {
			bargeIn = true
		}
	} else {
		if s.hangoverRemMS > 0 {
			s.hangoverRemMS -= VADFrameMS
			if s.hangoverRemMS <= 0 {
				s.hangoverRemMS = 0
				s.inSpeech = false
				s.speechRunMS = 0
			}
		} else {
			s.inSpeech = false
			s.speechRunMS = 0
		}
	}

	return VADEvent{
		Prob:           prob,
		InSpeech:       s.inSpeech,
		BargeIn:        bargeIn,
		EchoSuppressed: echoSuppressed,
		SpeechMS:       s.speechRunMS,
		NearDB:         nearDB,
		EchoFloorDB:    echoFloorDB,
	}, nil
}

// VoiceprintGate tracks consecutive speaker verification attempts against cosine_min (0.78).
type VoiceprintGate struct {
	CosineMin        float32
	MaxFailures      int
	ConsecutiveFails int
}

// GateDecision reports the outcome of a voiceprint gate check.
type GateDecision struct {
	Similarity      float32
	Verified        bool
	TransferToAgent bool
	GateState       string
	Failures        int
}

// NewVoiceprintGate creates a voiceprint gate with default cosine >= 0.78 and 2-failure agent transfer.
func NewVoiceprintGate(cosineMin float32) *VoiceprintGate {
	if cosineMin <= 0 {
		cosineMin = DefaultCosineMin
	}
	return &VoiceprintGate{
		CosineMin:   cosineMin,
		MaxFailures: 2,
	}
}

// Evaluate compares candidate against enrolled target embedding, locking or transferring after 2 consecutive failures.
func (g *VoiceprintGate) Evaluate(candidate, target [EmbeddingDim]float32) GateDecision {
	sim := CosineSimilarity(candidate, target)
	if sim >= g.CosineMin {
		g.ConsecutiveFails = 0
		return GateDecision{
			Similarity: sim,
			Verified:   true,
			GateState:  "verified",
			Failures:   0,
		}
	}
	g.ConsecutiveFails++
	transfer := g.ConsecutiveFails >= g.MaxFailures
	state := "locked"
	if transfer {
		state = "transfer_agent"
	}
	return GateDecision{
		Similarity:      sim,
		Verified:        false,
		TransferToAgent: transfer,
		GateState:       state,
		Failures:        g.ConsecutiveFails,
	}
}

// EnrollmentCheck captures the 10s dynamic challenge liveness verification result (F-019).
type EnrollmentCheck struct {
	Passed             bool
	SNRdB              float64
	TranscriptAccuracy float64
	Embedding          [EmbeddingDim]float32
}

// ComputeSNRdB8k estimates speech-to-noise ratio in dB across 20ms frames of 8kHz audio.
func ComputeSNRdB8k(pcm8k []int16) float64 {
	const frameLen = 160
	if len(pcm8k) < frameLen*2 {
		return 0
	}
	energies := make([]float64, 0, len(pcm8k)/frameLen)
	for i := 0; i+frameLen <= len(pcm8k); i += frameLen {
		var sumSq float64
		for j := 0; j < frameLen; j++ {
			v := float64(pcm8k[i+j])
			sumSq += v * v
		}
		energies = append(energies, sumSq/float64(frameLen))
	}
	sort.Float64s(energies)
	noiseIdx := len(energies) / 10
	speechIdx := (len(energies) * 9) / 10
	if speechIdx >= len(energies) {
		speechIdx = len(energies) - 1
	}
	noiseP := energies[noiseIdx]
	speechP := energies[speechIdx]
	if speechP <= noiseP || speechP <= 0 {
		return 0
	}
	if noiseP < 1.0 {
		noiseP = 1.0
	}
	return 10.0 * math.Log10((speechP-noiseP)/noiseP)
}

func normalizeTranscriptRunes(s string) []rune {
	out := make([]rune, 0, len(s))
	for _, r := range s {
		if unicode.IsSpace(r) || unicode.IsPunct(r) || unicode.IsSymbol(r) {
			continue
		}
		out = append(out, unicode.ToLower(r))
	}
	return out
}

// TranscriptAccuracy computes normalized rune Levenshtein accuracy in [0, 1].
func TranscriptAccuracy(expected, actual string) float64 {
	a := normalizeTranscriptRunes(expected)
	b := normalizeTranscriptRunes(actual)
	if len(a) == 0 && len(b) == 0 {
		return 1.0
	}
	maxLen := len(a)
	if len(b) > maxLen {
		maxLen = len(b)
	}
	if maxLen == 0 {
		return 1.0
	}
	prev := make([]int, len(b)+1)
	curr := make([]int, len(b)+1)
	for j := range prev {
		prev[j] = j
	}
	for i := 1; i <= len(a); i++ {
		curr[0] = i
		for j := 1; j <= len(b); j++ {
			cost := 1
			if a[i-1] == b[j-1] {
				cost = 0
			}
			del := prev[j] + 1
			ins := curr[j-1] + 1
			sub := prev[j-1] + cost
			m := del
			if ins < m {
				m = ins
			}
			if sub < m {
				m = sub
			}
			curr[j] = m
		}
		prev, curr = curr, prev
	}
	return 1.0 - float64(prev[len(b)])/float64(maxLen)
}

// VerifyVoiceEnrollment enforces SNR >= 18.0 dB and >= 90% dynamic challenge transcript accuracy,
// then extracts the 192-dim L2-normalized speaker embedding.
func VerifyVoiceEnrollment(ctx context.Context, pool *InferencePool, pcm8k []int16, challengePhrase, transcript string) (EnrollmentCheck, error) {
	snr := ComputeSNRdB8k(pcm8k)
	acc := TranscriptAccuracy(challengePhrase, transcript)
	res := EnrollmentCheck{
		SNRdB:              snr,
		TranscriptAccuracy: acc,
	}
	if snr < MinEnrollSNRdB {
		return res, fmt.Errorf("%w: %.2f dB", ErrLowEnrollSNR, snr)
	}
	if acc < MinEnrollTranscript {
		return res, fmt.Errorf("%w: %.1f%%", ErrLowEnrollAccuracy, acc*100.0)
	}
	emb, err := pool.ExtractEmbedding8k(ctx, pcm8k)
	if err != nil {
		return res, err
	}
	res.Embedding = emb
	res.Passed = true
	return res, nil
}
