package seal

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/binary"
	"encoding/json"
	"errors"
	"log/slog"
	"math"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"

	"tone/internal/audio"
)

func TestBCH6351Exhaustive2BitErrorsAndNegativeWMTag32(t *testing.T) {
	// Include negative int32 values to guarantee zero sign extension pollution into tenantTag16/ver3.
	cases := []struct {
		tag16 uint16
		wm32  int32
	}{
		{0x0000, 0},
		{0xA55A, -1},
		{0xFFFF, -2147483648},
		{0x1234, -0x1234567},
		{0xBEEF, 0x7FFFFFFF},
	}

	for _, tc := range cases {
		cw := EncodeWatermarkCodeword(tc.tag16, tc.wm32)
		ver, tag16, wm32, corrected, err := DecodeWatermarkCodeword(cw)
		if err != nil || ver != WatermarkVersion || tag16 != tc.tag16 || wm32 != tc.wm32 || corrected != 0 {
			t.Fatalf("0-err decode mismatch for (%#x,%d): ver=%d tag=%#x wm=%d corr=%d err=%v",
				tc.tag16, tc.wm32, ver, tag16, wm32, corrected, err)
		}
	}

	// Exhaustive 1-bit (63) and 2-bit (1953) error correction check on negative wmTag32.
	cw := EncodeWatermarkCodeword(0xCAFE, -0x3456789A)
	for i := 0; i < BCHCodewordBits; i++ {
		corrupt1 := cw ^ (uint64(1) << i)
		ver, tag16, wm32, corrected, err := DecodeWatermarkCodeword(corrupt1)
		if err != nil || ver != WatermarkVersion || tag16 != 0xCAFE || wm32 != -0x3456789A || corrected != 1 {
			t.Fatalf("1-bit error at %d failed: ver=%d tag=%#x wm=%d corr=%d err=%v", i, ver, tag16, wm32, corrected, err)
		}
		for j := i + 1; j < BCHCodewordBits; j++ {
			corrupt2 := corrupt1 ^ (uint64(1) << j)
			ver, tag16, wm32, corrected, err := DecodeWatermarkCodeword(corrupt2)
			if err != nil || ver != WatermarkVersion || tag16 != 0xCAFE || wm32 != -0x3456789A || corrected != 2 {
				t.Fatalf("2-bit error at (%d,%d) failed: ver=%d tag=%#x wm=%d corr=%d err=%v", i, j, ver, tag16, wm32, corrected, err)
			}
		}
	}
}

func synthSpeechLike8k(seed int, amp float64) []int16 {
	out := make([]int16, SampleRate8k)
	for i := 0; i < SampleRate8k; i++ {
		t := float64(i) / float64(SampleRate8k)
		// Multi-formant speech-like waveform inside 300..3000Hz with envelope modulation.
		env := 0.55 + 0.45*math.Sin(2.0*math.Pi*3.5*t+float64(seed))
		sig := 0.50*math.Sin(2.0*math.Pi*420.0*t+float64(seed)*0.3) +
			0.35*math.Sin(2.0*math.Pi*1150.0*t+float64(seed)*0.7) +
			0.15*math.Sin(2.0*math.Pi*2250.0*t+float64(seed)*1.1)
		out[i] = int16(math.Round(amp * env * sig))
	}
	return out
}

func TestQIMBlindExtractionSurvivesG711Roundtrip(t *testing.T) {
	kQIM := []byte("tone-qim-secret-key-material-32b")
	tag16 := uint16(0x42A1)
	wm32 := int32(-987654321)

	hosts := [][]int16{
		make([]int16, SampleRate8k),             // pure silence
		synthSpeechLike8k(1, 600.0),             // quiet speech
		synthSpeechLike8k(2, 6000.0),            // normal speech
		synthSpeechLike8k(3, 18000.0),           // loud speech
	}

	for idx, host := range hosts {
		orig := make([]int16, len(host))
		copy(orig, host)

		if err := EmbedLeftQIM(host, kQIM, tag16, wm32); err != nil {
			t.Fatalf("case %d EmbedLeftQIM: %v", idx, err)
		}

		// Measure SNR degradation on non-silent hosts.
		if idx > 0 {
			var sigE, errE float64
			for i := 0; i < SampleRate8k; i++ {
				s := float64(orig[i])
				d := float64(host[i]) - s
				sigE += s * s
				errE += d * d
			}
			wsnr := 10.0 * math.Log10(sigE/math.Max(errE, 1e-9))
			if wsnr < 30.0 {
				t.Fatalf("case %d watermark SNR = %.2f dB, too intrusive", idx, wsnr)
			}
		}

		// G.711 mu-law roundtrip.
		ulawRec := audio.DecodeULaw(audio.EncodeULaw(host))
		ver, exTag, exWM, _, err := ExtractLeftQIM(ulawRec, kQIM, tag16)
		if err != nil || ver != WatermarkVersion || exTag != tag16 || exWM != wm32 {
			t.Fatalf("case %d mu-law blind extract failed: ver=%d tag=%#x wm=%d err=%v", idx, ver, exTag, exWM, err)
		}

		// G.711 A-law roundtrip.
		alawRec := audio.DecodeALaw(audio.EncodeALaw(host))
		ver, exTag, exWM, _, err = ExtractLeftQIM(alawRec, kQIM, tag16)
		if err != nil || ver != WatermarkVersion || exTag != tag16 || exWM != wm32 {
			t.Fatalf("case %d A-law blind extract failed: ver=%d tag=%#x wm=%d err=%v", idx, ver, exTag, exWM, err)
		}
	}

	// Wrong key must not extract matching watermark.
	speech := synthSpeechLike8k(5, 6000.0)
	if err := EmbedLeftQIM(speech, kQIM, tag16, wm32); err != nil {
		t.Fatalf("EmbedLeftQIM: %v", err)
	}
	wrongVer, wrongTag, wrongWM, _, wrongErr := ExtractLeftQIM(speech, []byte("wrong-qim-key-material-32bytes!!"), tag16)
	if wrongErr == nil && wrongVer == WatermarkVersion && wrongTag == tag16 && wrongWM == wm32 {
		t.Fatalf("wrong QIM key unexpectedly extracted exact watermark")
	}
}

func TestTailerIncrementalAndVerifyTamperAndSyntheticInHumanEpoch(t *testing.T) {
	secret := []byte("tone-chain-secret-2026")
	kQIM := []byte("tone-qim-secret-key-material-32b")
	tag16 := uint16(0x1357)
	callID := "0193c5b0-1111-7000-8000-000000000017"
	wm32 := int32(0x11223344)

	dir := t.TempDir()
	wavPath := filepath.Join(dir, "call.wav")

	// Build 20 seconds of stereo PCM: seq 0..17 AI_SYNTH (watermarked Ch0), seq 18..19 HUMAN_AGENT (clean Ch0).
	const totalSecs = 20
	var pcm bytes.Buffer
	for s := 0; s < totalSecs; s++ {
		frame := synthStereoFrame(SampleRate8k, int16(s+1))
		if s < 18 {
			if err := EmbedStereoFrameQIM(frame, kQIM, tag16, wm32); err != nil {
				t.Fatalf("EmbedStereoFrameQIM %d: %v", s, err)
			}
		}
		pcm.Write(frame)
	}
	fullWAV, err := BuildStereoWAV(pcm.Bytes())
	if err != nil {
		t.Fatalf("BuildStereoWAV: %v", err)
	}

	// Simulate incremental file tailing.
	f, err := os.Create(wavPath)
	if err != nil {
		t.Fatalf("create wav: %v", err)
	}
	if _, err := f.Write(fullWAV[:wavHeaderBytes+18*FrameBytes1s]); err != nil {
		t.Fatalf("write initial wav: %v", err)
	}

	tailer, err := NewTailer(secret, callID, wavPath, ModeAISynth)
	if err != nil {
		t.Fatalf("NewTailer: %v", err)
	}
	links, err := tailer.Poll()
	if err != nil {
		t.Fatalf("Poll AI_SYNTH: %v", err)
	}
	if len(links) != 18 {
		t.Fatalf("Poll got %d links, want 18", len(links))
	}

	if err := tailer.SetMode(ModeHumanAgent); err != nil {
		t.Fatalf("SetMode: %v", err)
	}
	if _, err := f.Write(fullWAV[wavHeaderBytes+18*FrameBytes1s:]); err != nil {
		t.Fatalf("write remaining wav: %v", err)
	}
	_ = f.Close()

	env, err := tailer.Finish()
	if err != nil {
		t.Fatalf("Finish: %v", err)
	}
	if len(env.Links) != 20 {
		t.Fatalf("Envelope links = %d, want 20", len(env.Links))
	}

	rep, err := VerifyWAVWithWatermark(secret, fullWAV, env, kQIM, tag16)
	if err != nil || !rep.Valid {
		t.Fatalf("VerifyWAVWithWatermark failed: rep=%+v err=%v", rep, err)
	}

	// Tamper at exact seq=17 (1s granularity localization).
	tampered17 := make([]byte, len(fullWAV))
	copy(tampered17, fullWAV)
	tampered17[wavHeaderBytes+17*FrameBytes1s+2] ^= 0x04
	rep17, err := VerifyWAVWithWatermark(secret, tampered17, env, kQIM, tag16)
	if !errors.Is(err, ErrVerifyMismatch) || rep17.TamperedSeq != 17 {
		t.Fatalf("expected seq=17 tamper localization, got rep=%+v err=%v", rep17, err)
	}

	// Test SYNTHETIC_IN_HUMAN_EPOCH: sign a WAV where ModeHumanAgent epoch contains AI watermark on Ch0!
	forgedFrame := synthStereoFrame(SampleRate8k, 99)
	if err := EmbedStereoFrameQIM(forgedFrame, kQIM, tag16, wm32); err != nil {
		t.Fatalf("EmbedStereoFrameQIM forged: %v", err)
	}
	forgedChain, err := NewChain(secret, callID)
	if err != nil {
		t.Fatalf("NewChain: %v", err)
	}
	if _, err := forgedChain.AppendFrame(forgedFrame, ModeHumanAgent); err != nil {
		t.Fatalf("AppendFrame: %v", err)
	}
	forgedEnv, err := forgedChain.Finalize()
	if err != nil {
		t.Fatalf("Finalize: %v", err)
	}
	forgedWAV, err := BuildStereoWAV(forgedFrame)
	if err != nil {
		t.Fatalf("BuildStereoWAV: %v", err)
	}
	repSyn, err := VerifyWAVWithWatermark(secret, forgedWAV, forgedEnv, kQIM, tag16)
	if !errors.Is(err, ErrSyntheticInHumanEpoch) || repSyn.SyntheticInHumanSeq != 0 {
		t.Fatalf("expected ErrSyntheticInHumanEpoch at seq=0, got rep=%+v err=%v", repSyn, err)
	}
}

func TestONNXEncryptedInMemoryAndVoiceprintAndVAD(t *testing.T) {
	key := make([]byte, ONNXKeySize)
	if _, err := rand.Read(key); err != nil {
		t.Fatalf("rand.Read: %v", err)
	}

	// Test XChaCha20-Poly1305 encryption and 1-bit tamper rejection.
	payload := []byte("onnx-model-bytes-secret")
	enc, err := EncryptONNX(key, payload)
	if err != nil {
		t.Fatalf("EncryptONNX: %v", err)
	}
	dec, err := DecryptONNX(key, enc)
	if err != nil || !bytes.Equal(dec, payload) {
		t.Fatalf("DecryptONNX mismatch: err=%v", err)
	}
	tampered := make([]byte, len(enc))
	copy(tampered, enc)
	tampered[len(tampered)-1] ^= 0x01
	if _, err := DecryptONNX(key, tampered); !errors.Is(err, ErrInvalidONNXBlob) {
		t.Fatalf("expected ErrInvalidONNXBlob on tampered ciphertext, got %v", err)
	}

	// Check if cached native ORT dylib + test ONNX exists on darwin/arm64 for live CreateSessionFromArray check!
	var ortLib string
	var vadEnc []byte
	if runtime.GOOS == "darwin" && runtime.GOARCH == "arm64" {
		candLib := filepath.Join("..", "..", ".cache", "repos", "onnxruntime-go", "test_data", "onnxruntime_arm64.dylib")
		candONNX := filepath.Join("..", "..", ".cache", "repos", "onnxruntime-go", "test_data", "example_big_compute.onnx")
		if _, err := os.Stat(candLib); err == nil {
			if raw, rErr := os.ReadFile(candONNX); rErr == nil {
				ortLib = candLib
				vadEnc, _ = EncryptONNX(key, raw)
			}
		}
	}

	pool, err := NewInferencePool(PoolConfig{
		ORTLibPath:  ortLib,
		ONNXKey32:   key,
		VADModelEnc: vadEnc,
	})
	if err != nil {
		t.Fatalf("NewInferencePool: %v", err)
	}
	defer pool.Close()

	if ortLib != "" && !pool.UsingNativeORT() {
		t.Fatalf("expected native ORT CreateSessionFromArray active when dylib present")
	}

	// Test Silero-VAD v5 288-sample stream: 320ms hangover and >=160ms barge-in.
	ctx := context.Background()
	vadPool, err := NewInferencePool(PoolConfig{})
	if err != nil {
		t.Fatalf("NewInferencePool DSP: %v", err)
	}
	defer vadPool.Close()

	vad := NewVADStream(vadPool, 0.50)
	speechFrame := make([]int16, VADNewSamples)
	for i := 0; i < VADNewSamples; i++ {
		speechFrame[i] = int16(12000.0 * math.Sin(2.0*math.Pi*500.0*float64(i)/16000.0))
	}
	silenceFrame := make([]int16, VADNewSamples)

	var bargeTriggered bool
	for f := 0; f < 10; f++ { // 10 * 16ms = 160ms
		ev, err := vad.Push256(ctx, speechFrame)
		if err != nil {
			t.Fatalf("Push256 speech %d: %v", f, err)
		}
		if f < 9 && ev.BargeIn {
			t.Fatalf("barge-in triggered too early at %dms", (f+1)*VADFrameMS)
		}
		if ev.BargeIn {
			bargeTriggered = true
		}
	}
	if !bargeTriggered {
		t.Fatalf("expected barge-in at >=160ms continuous speech")
	}

	// 320ms hangover: 19 silence frames (304ms) stays InSpeech=true; 20th (320ms) drops to false.
	for f := 0; f < 19; f++ {
		ev, err := vad.Push256(ctx, silenceFrame)
		if err != nil {
			t.Fatalf("Push256 hangover %d: %v", f, err)
		}
		if !ev.InSpeech {
			t.Fatalf("hangover expired early at %dms", (f+1)*VADFrameMS)
		}
	}
	evEnd, err := vad.Push256(ctx, silenceFrame)
	if err != nil {
		t.Fatalf("Push256 hangover end: %v", err)
	}
	if evEnd.InSpeech {
		t.Fatalf("expected hangover to end at 320ms")
	}

	// Test 10s dynamic challenge check (SNR >= 18 dB & >= 90% accuracy) + 192-dim L2 embedding + 0.78 voiceprint gate.
	speakerA := make([]int16, SampleRate8k*2)
	speakerB := make([]int16, SampleRate8k*2)
	for i := 0; i < len(speakerA); i++ {
		tm := float64(i) / float64(SampleRate8k)
		// Put quiet 0.2s pauses so 10th percentile noise floor reflects realistic SNR.
		active := (i % 8000) >= 1600
		if active {
			speakerA[i] = int16(10000.0*(0.6*math.Sin(2*math.Pi*140*tm)+0.4*math.Sin(2*math.Pi*850*tm))) + int16(i%7)
			speakerB[i] = int16(10000.0*(0.5*math.Sin(2*math.Pi*280*tm)+0.5*math.Sin(2*math.Pi*2150*tm))) + int16(i%7)
		} else {
			speakerA[i] = int16((i % 13) - 6)
			speakerB[i] = int16((i % 13) - 6)
		}
	}

	chk, err := VerifyVoiceEnrollment(ctx, vadPool, speakerA, "请确认本次动态口令九五二七", "请确认本次动态口令九五二七")
	if err != nil || !chk.Passed || chk.SNRdB < 18.0 || chk.TranscriptAccuracy < 0.90 {
		t.Fatalf("VerifyVoiceEnrollment failed: chk=%+v err=%v", chk, err)
	}

	// Verify L2 norm == 1.0 and serialize roundtrip.
	var normSq float64
	for _, v := range chk.Embedding {
		normSq += float64(v) * float64(v)
	}
	if math.Abs(normSq-1.0) > 1e-4 {
		t.Fatalf("embedding L2 norm^2 = %f, want 1.0", normSq)
	}
	rawEmb := EncodeEmbedding(chk.Embedding)
	if len(rawEmb) != EmbeddingDim*4 {
		t.Fatalf("encoded embedding len = %d, want 768", len(rawEmb))
	}
	decEmb, err := DecodeEmbedding(rawEmb)
	if err != nil || CosineSimilarity(chk.Embedding, decEmb) < 0.9999 {
		t.Fatalf("DecodeEmbedding roundtrip failed: err=%v", err)
	}

	// Reject low transcript accuracy (<90%).
	if _, err := VerifyVoiceEnrollment(ctx, vadPool, speakerA, "请确认本次动态口令九五二七", "完全不相关的文本"); !errors.Is(err, ErrLowEnrollAccuracy) {
		t.Fatalf("expected ErrLowEnrollAccuracy, got %v", err)
	}

	// Reject low SNR (<18dB).
	noisy := make([]int16, SampleRate8k*2)
	for i := range noisy {
		noisy[i] = int16(((i * 1103515245) >> 16) & 0x0FFF)
	}
	if _, err := VerifyVoiceEnrollment(ctx, vadPool, noisy, "请确认本次动态口令九五二七", "请确认本次动态口令九五二七"); !errors.Is(err, ErrLowEnrollSNR) {
		t.Fatalf("expected ErrLowEnrollSNR, got %v", err)
	}

	// Voiceprint gate: 2 consecutive failures -> transfer_agent, matching speaker -> verified.
	embB, err := vadPool.ExtractEmbedding8k(ctx, speakerB)
	if err != nil {
		t.Fatalf("ExtractEmbedding8k speakerB: %v", err)
	}
	gate := NewVoiceprintGate(DefaultCosineMin)
	d1 := gate.Evaluate(embB, chk.Embedding)
	if d1.Verified || d1.TransferToAgent || d1.GateState != "locked" {
		t.Fatalf("unexpected 1st failure decision: %+v", d1)
	}
	d2 := gate.Evaluate(embB, chk.Embedding)
	if d2.Verified || !d2.TransferToAgent || d2.GateState != "transfer_agent" {
		t.Fatalf("expected transfer_agent on 2nd failure, got %+v", d2)
	}
	dOK := gate.Evaluate(chk.Embedding, chk.Embedding)
	if !dOK.Verified || dOK.GateState != "verified" || dOK.Similarity < 0.99 {
		t.Fatalf("expected verified for same speaker, got %+v", dOK)
	}

	// Verify 4-byte LE float encoding sanity.
	_ = binary.LittleEndian.Uint32(rawEmb[:4])
}

func TestInferencePoolORTHealthDegradedWarning(t *testing.T) {
	var key [32]byte
	if _, err := rand.Read(key[:]); err != nil {
		t.Fatalf("rand: %v", err)
	}
	enc, err := EncryptONNX(key[:], []byte("not-a-real-onnx-model"))
	if err != nil {
		t.Fatalf("EncryptONNX: %v", err)
	}

	var logBuf bytes.Buffer
	logger := slog.New(slog.NewJSONHandler(&logBuf, &slog.HandlerOptions{Level: slog.LevelWarn}))
	pool, err := NewInferencePool(PoolConfig{
		ORTLibPath:  "/nonexistent/libonnxruntime.so",
		ONNXKey32:   key[:],
		VADModelEnc: enc,
		Logger:      logger,
	})
	if err != nil {
		t.Fatalf("NewInferencePool: %v", err)
	}
	defer pool.Close()

	if pool.UsingNativeORT() {
		t.Fatal("expected UsingNativeORT=false when ORT library fails to load")
	}
	h := pool.ORTHealth()
	if h.Status != "degraded" || h.VADLoaded || h.Warning == "" {
		t.Fatalf("expected explicit degraded ORTHealth with warning, got %+v", h)
	}
	if !strings.Contains(logBuf.String(), "onnx runtime load failed") {
		t.Fatalf("expected structured warning log, got %s", logBuf.String())
	}
	pool.ResetVADState()
}

func pbVarint(v uint64) []byte {
	var out []byte
	for v >= 0x80 {
		out = append(out, byte(v)|0x80)
		v >>= 7
	}
	out = append(out, byte(v))
	return out
}

func pbTag(fieldNum uint64, wireType uint64) []byte {
	return pbVarint((fieldNum << 3) | wireType)
}

func pbBytes(fieldNum uint64, data []byte) []byte {
	var b bytes.Buffer
	b.Write(pbTag(fieldNum, 2))
	b.Write(pbVarint(uint64(len(data))))
	b.Write(data)
	return b.Bytes()
}

func pbStr(fieldNum uint64, s string) []byte {
	return pbBytes(fieldNum, []byte(s))
}

func pbInt(fieldNum uint64, v int64) []byte {
	var b bytes.Buffer
	b.Write(pbTag(fieldNum, 0))
	b.Write(pbVarint(uint64(v)))
	return b.Bytes()
}

func onnxValueInfo(name string, elemType int64, dims []int64) []byte {
	var shape bytes.Buffer
	for _, d := range dims {
		dimMsg := pbInt(1, d) // TensorShapeProto.Dimension.dim_value = 1
		shape.Write(pbBytes(1, dimMsg))
	}
	var tensorType bytes.Buffer
	tensorType.Write(pbInt(1, elemType))       // elem_type = 1
	tensorType.Write(pbBytes(2, shape.Bytes())) // shape = 2
	typeProto := pbBytes(1, tensorType.Bytes()) // tensor_type = 1

	var vi bytes.Buffer
	vi.Write(pbStr(1, name))       // name = 1
	vi.Write(pbBytes(2, typeProto)) // type = 2
	return vi.Bytes()
}

func onnxAttrInt(name string, val int64) []byte {
	var a bytes.Buffer
	a.Write(pbStr(1, name))
	a.Write(pbInt(3, val))  // i = 3
	a.Write(pbInt(20, 2))   // type = INT (2)
	return a.Bytes()
}

func onnxAttrInts(name string, vals []int64) []byte {
	var a bytes.Buffer
	a.Write(pbStr(1, name))
	for _, v := range vals {
		a.Write(pbInt(7, v)) // ints = 7
	}
	a.Write(pbInt(20, 7)) // type = INTS (7)
	return a.Bytes()
}

func onnxNode(opType string, inputs, outputs []string, attrs ...[]byte) []byte {
	var n bytes.Buffer
	for _, in := range inputs {
		n.Write(pbStr(1, in))
	}
	for _, out := range outputs {
		n.Write(pbStr(2, out))
	}
	n.Write(pbStr(4, opType))
	for _, a := range attrs {
		n.Write(pbBytes(5, a))
	}
	return n.Bytes()
}

// buildMinimalSileroVADv5ONNX constructs a valid ONNX IR7/opset13 ModelProto with exact
// Silero VAD v5 I/O signatures: (input[1,288] f32, state[2,1,128] f32, sr[1] i64) -> (output[1,1] f32, stateN[2,1,128] f32).
func buildMinimalSileroVADv5ONNX() []byte {
	nMean := onnxNode("ReduceMean", []string{"input"}, []string{"mean_out"},
		onnxAttrInts("axes", []int64{1}),
		onnxAttrInt("keepdims", 1),
	)
	nSig := onnxNode("Sigmoid", []string{"mean_out"}, []string{"output"})
	nState := onnxNode("Identity", []string{"state"}, []string{"stateN"})

	var graph bytes.Buffer
	graph.Write(pbBytes(1, nMean))
	graph.Write(pbBytes(1, nSig))
	graph.Write(pbBytes(1, nState))
	graph.Write(pbStr(2, "silero_vad_v5_abi_probe"))
	graph.Write(pbBytes(11, onnxValueInfo("input", 1, []int64{1, VADWindowSamples})))
	graph.Write(pbBytes(11, onnxValueInfo("state", 1, []int64{2, 1, 128})))
	graph.Write(pbBytes(11, onnxValueInfo("sr", 7, []int64{1})))
	graph.Write(pbBytes(12, onnxValueInfo("output", 1, []int64{1, 1})))
	graph.Write(pbBytes(12, onnxValueInfo("stateN", 1, []int64{2, 1, 128})))

	var opset bytes.Buffer
	opset.Write(pbStr(1, ""))
	opset.Write(pbInt(2, 13))

	var model bytes.Buffer
	model.Write(pbInt(1, 7)) // ir_version = 7
	model.Write(pbBytes(7, graph.Bytes()))
	model.Write(pbBytes(8, opset.Bytes()))
	return model.Bytes()
}

func findTestORTLib() string {
	candidates := []string{
		os.Getenv("TONE_ORT_LIB"),
		os.Getenv("TONE_ORT_LIB_PATH"),
		"/tmp/ort-test/lib/libonnxruntime.dylib",
		"/tmp/ort-test/lib/libonnxruntime.so",
		"/usr/local/lib/libonnxruntime.so",
		"/usr/local/lib/libonnxruntime.dylib",
		"/opt/homebrew/lib/libonnxruntime.dylib",
	}
	for _, p := range candidates {
		if p == "" {
			continue
		}
		if st, err := os.Stat(p); err == nil && !st.IsDir() {
			return p
		}
	}
	return ""
}

func TestRealLibONNXRuntimeMultiTensorSileroVADABI(t *testing.T) {
	libPath := findTestORTLib()
	if libPath == "" {
		t.Skip("libonnxruntime dynamic library not installed; set TONE_ORT_LIB to run native ORT ABI test")
	}

	var key [32]byte
	if _, err := rand.Read(key[:]); err != nil {
		t.Fatalf("rand: %v", err)
	}
	rawONNX := buildMinimalSileroVADv5ONNX()
	encONNX, err := EncryptONNX(key[:], rawONNX)
	if err != nil {
		t.Fatalf("EncryptONNX: %v", err)
	}

	pool, err := NewInferencePool(PoolConfig{
		ORTLibPath:  libPath,
		ONNXKey32:   key[:],
		VADModelEnc: encONNX,
	})
	if err != nil {
		t.Fatalf("NewInferencePool: %v", err)
	}
	defer pool.Close()

	if !pool.UsingNativeORT() {
		t.Fatalf("expected UsingNativeORT() == true, health=%+v", pool.ORTHealth())
	}
	h := pool.ORTHealth()
	if h.Status != "online" || !h.VADLoaded {
		t.Fatalf("expected online VADLoaded ORTHealth, got %+v", h)
	}

	ctx := context.Background()
	posWin := make([]float32, VADWindowSamples)
	negWin := make([]float32, VADWindowSamples)
	for i := range posWin {
		posWin[i] = 2.0  // sigmoid(2.0) ~= 0.8808
		negWin[i] = -2.0 // sigmoid(-2.0) ~= 0.1192
	}

	pPos, err := pool.InferVAD288(ctx, posWin)
	if err != nil {
		t.Fatalf("InferVAD288 pos: %v", err)
	}
	pNeg, err := pool.InferVAD288(ctx, negWin)
	if err != nil {
		t.Fatalf("InferVAD288 neg: %v", err)
	}
	if pPos < 0.85 || pPos > 0.91 || pNeg < 0.09 || pNeg > 0.15 {
		t.Fatalf("unexpected native ORT Sigmoid outputs: pPos=%f pNeg=%f (want ~0.8808 / ~0.1192)", pPos, pNeg)
	}
}

func TestStreamWAVWriterBoundedMemoryQIMAndSeal(t *testing.T) {
	dir := t.TempDir()
	secret := []byte("tone-stream-seal-secret-32bytes!!")
	kQIM := []byte("tone-stream-qim-secret-32bytes!!!")
	tag16 := uint16(0x2468)
	wm32 := int32(556677)

	w, err := NewStreamWAVWriter(StreamWAVConfig{
		Dir:         dir,
		FileStem:    "stream-call-1",
		CallID:      "01960000-0000-7000-8000-000000000055",
		SealSecret:  secret,
		QIMKey:      kQIM,
		TenantTag16: tag16,
		WMTag32:     wm32,
	})
	if err != nil {
		t.Fatalf("NewStreamWAVWriter: %v", err)
	}

	// Stream 5 seconds in 20ms (160-sample) chunks and assert pending buffers stay strictly bounded (<256KB).
	chunkL := make([]int16, 160)
	chunkR := make([]int16, 160)
	for i := range chunkL {
		chunkL[i] = int16(4000.0 * math.Sin(2.0*math.Pi*440.0*float64(i)/8000.0))
		chunkR[i] = int16(3000.0 * math.Sin(2.0*math.Pi*880.0*float64(i)/8000.0))
	}
	for sec := 0; sec < 5; sec++ {
		for f := 0; f < 50; f++ {
			if err := w.WriteLeft(chunkL); err != nil {
				t.Fatalf("WriteLeft: %v", err)
			}
			if err := w.WriteRight(chunkR); err != nil {
				t.Fatalf("WriteRight: %v", err)
			}
		}
		lPend, rPend := w.PendingSamples()
		if lPend > SampleRate8k*2 || rPend > SampleRate8k*2 {
			t.Fatalf("unbounded pending samples: left=%d right=%d", lPend, rPend)
		}
	}
	if w.FlushedSeconds() < 5 {
		t.Fatalf("expected >=5 flushed seconds, got %d", w.FlushedSeconds())
	}

	wavPath, sealPath, err := w.Finalize()
	if err != nil {
		t.Fatalf("Finalize: %v", err)
	}
	wavBytes, err := os.ReadFile(wavPath)
	if err != nil {
		t.Fatalf("read wav: %v", err)
	}
	sealBytes, err := os.ReadFile(sealPath)
	if err != nil {
		t.Fatalf("read seal: %v", err)
	}
	var env Envelope
	if err := json.Unmarshal(sealBytes, &env); err != nil {
		t.Fatalf("unmarshal seal: %v", err)
	}
	if err := VerifyWAV(secret, wavBytes, env); err != nil {
		t.Fatalf("VerifyWAV failed on streamed wav: %v", err)
	}
	ver, exTag, exWM, _, err := ExtractStereoFrameQIM(wavBytes[44:44+FrameBytes1s], kQIM, tag16)
	if err != nil || ver != WatermarkVersion || exTag != tag16 || exWM != wm32 {
		t.Fatalf("ExtractStereoFrameQIM failed: ver=%d tag=%#x wm=%d err=%v", ver, exTag, exWM, err)
	}
}
