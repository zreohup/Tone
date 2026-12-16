package speech

import (
	"encoding/binary"
	"math"
	"math/cmplx"
	"math/rand"
	"testing"
)

func synthSineFloat(freqHz float64, sampleRate, count int, amp float64) []float64 {
	out := make([]float64, count)
	step := 2.0 * math.Pi * freqHz / float64(sampleRate)
	for i := 0; i < count; i++ {
		out[i] = amp * math.Sin(step*float64(i))
	}
	return out
}

func encodeTestWAV16(samples [][]int16, sampleRate int) []byte {
	ch := len(samples)
	frames := len(samples[0])
	dataSize := frames * ch * 2
	out := make([]byte, 44+dataSize)

	copy(out[0:4], "RIFF")
	binary.LittleEndian.PutUint32(out[4:8], uint32(36+dataSize))
	copy(out[8:12], "WAVE")
	copy(out[12:16], "fmt ")
	binary.LittleEndian.PutUint32(out[16:20], 16)
	binary.LittleEndian.PutUint16(out[20:22], 1) // PCM
	binary.LittleEndian.PutUint16(out[22:24], uint16(ch))
	binary.LittleEndian.PutUint32(out[24:28], uint32(sampleRate))
	binary.LittleEndian.PutUint32(out[28:32], uint32(sampleRate*ch*2))
	binary.LittleEndian.PutUint16(out[32:34], uint16(ch*2))
	binary.LittleEndian.PutUint16(out[34:36], 16)
	copy(out[36:40], "data")
	binary.LittleEndian.PutUint32(out[40:44], uint32(dataSize))

	pos := 44
	for f := 0; f < frames; f++ {
		for c := 0; c < ch; c++ {
			binary.LittleEndian.PutUint16(out[pos:pos+2], uint16(samples[c][f]))
			pos += 2
		}
	}
	return out
}

func encodeTestWAVFloat32(samples [][]float32, sampleRate int) []byte {
	ch := len(samples)
	frames := len(samples[0])
	dataSize := frames * ch * 4
	out := make([]byte, 44+dataSize)

	copy(out[0:4], "RIFF")
	binary.LittleEndian.PutUint32(out[4:8], uint32(36+dataSize))
	copy(out[8:12], "WAVE")
	copy(out[12:16], "fmt ")
	binary.LittleEndian.PutUint32(out[16:20], 16)
	binary.LittleEndian.PutUint16(out[20:22], 3) // IEEE float
	binary.LittleEndian.PutUint16(out[22:24], uint16(ch))
	binary.LittleEndian.PutUint32(out[24:28], uint32(sampleRate))
	binary.LittleEndian.PutUint32(out[28:32], uint32(sampleRate*ch*4))
	binary.LittleEndian.PutUint16(out[32:34], uint16(ch*4))
	binary.LittleEndian.PutUint16(out[34:36], 32)
	copy(out[36:40], "data")
	binary.LittleEndian.PutUint32(out[40:44], uint32(dataSize))

	pos := 44
	for f := 0; f < frames; f++ {
		for c := 0; c < ch; c++ {
			binary.LittleEndian.PutUint32(out[pos:pos+4], math.Float32bits(samples[c][f]))
			pos += 4
		}
	}
	return out
}

func measurePeakFreqHz(pcm []int16, sampleRate int) float64 {
	// Analyze steady-state interior with a power-of-2 Hann-windowed FFT + parabolic peak interpolation.
	const n = 8192
	start := (len(pcm) - n) / 2
	if start < 0 {
		start = 0
	}
	buf := make([]complex128, n)
	for i := 0; i < n && start+i < len(pcm); i++ {
		w := 0.5 * (1.0 - math.Cos(2.0*math.Pi*float64(i)/float64(n)))
		buf[i] = complex(float64(pcm[start+i])*w, 0)
	}
	fftRadix2(buf, false)

	bestBin := 1
	bestMag := -1.0
	for k := 1; k < n/2; k++ {
		m := cmplx.Abs(buf[k])
		if m > bestMag {
			bestMag = m
			bestBin = k
		}
	}

	// Quadratic interpolation on log-magnitude around peak bin.
	if bestBin > 1 && bestBin < n/2-1 {
		y0 := math.Log(cmplx.Abs(buf[bestBin-1]) + 1e-12)
		y1 := math.Log(cmplx.Abs(buf[bestBin]) + 1e-12)
		y2 := math.Log(cmplx.Abs(buf[bestBin+1]) + 1e-12)
		denom := y0 - 2*y1 + y2
		if math.Abs(denom) > 1e-12 {
			delta := 0.5 * (y0 - y2) / denom
			return (float64(bestBin) + delta) * float64(sampleRate) / float64(n)
		}
	}
	return float64(bestBin) * float64(sampleRate) / float64(n)
}

func rmsPCM16(pcm []int16) float64 {
	if len(pcm) == 0 {
		return 0
	}
	var sum float64
	for _, s := range pcm {
		v := float64(s)
		sum += v * v
	}
	return math.Sqrt(sum / float64(len(pcm)))
}

func TestResample24K(t *testing.T) {
	const toneHz = 440.0

	cases := []struct {
		name      string
		srcRate   int
		inSamples int
		wantOut   int
	}{
		{name: "48kHz_exact_1to2", srcRate: 48000, inSamples: 48000, wantOut: 24000},
		{name: "44.1kHz_exact_80to147_full", srcRate: 44100, inSamples: 44100, wantOut: 24000},
		{name: "44.1kHz_exact_80to147_block", srcRate: 44100, inSamples: 14700, wantOut: 8000},
		{name: "32kHz_exact_3to4", srcRate: 32000, inSamples: 32000, wantOut: 24000},
		{name: "16kHz_exact_3to2", srcRate: 16000, inSamples: 16000, wantOut: 24000},
		{name: "8kHz_exact_3to1", srcRate: 8000, inSamples: 8000, wantOut: 24000},
		{name: "arbitrary_44123Hz", srcRate: 44123, inSamples: 44123, wantOut: 24000},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			sig := synthSineFloat(toneHz, tc.srcRate, tc.inSamples, 0.5)
			inPCM := floatToInt16(sig)
			inWAV := EncodeMonoWAV(inPCM, tc.srcRate)

			pcm24k, wav24k, snrDB, err := Resample24K(inWAV, 0)
			if err != nil {
				t.Fatalf("Resample24K(%s) failed: %v", tc.name, err)
			}
			gotSamples := len(pcm24k) / 2
			if gotSamples != tc.wantOut {
				t.Fatalf("sample count = %d, want %d", gotSamples, tc.wantOut)
			}

			decPCM, decSR, err := DecodeMonoWAV(wav24k)
			if err != nil {
				t.Fatalf("DecodeMonoWAV failed: %v", err)
			}
			if decSR != 24000 {
				t.Fatalf("wav sample rate = %d, want 24000", decSR)
			}
			if len(decPCM) != tc.wantOut {
				t.Fatalf("wav sample count = %d, want %d", len(decPCM), tc.wantOut)
			}
			if snrDB <= 0 {
				t.Fatalf("expected positive snrDB, got %.2f", snrDB)
			}

			if gotSamples >= 8192 {
				gotFreq := measurePeakFreqHz(decPCM, 24000)
				drift := math.Abs(gotFreq - toneHz)
				if drift > 0.5 {
					t.Fatalf("fundamental freq = %.3f Hz (drift %.3f Hz > 0.5 Hz)", gotFreq, drift)
				}
				t.Logf("%s: samples=%d, freq=%.3f Hz (drift=%.4f Hz), snr=%.2f dB", tc.name, gotSamples, gotFreq, drift, snrDB)
			}
		})
	}

	t.Run("stereo_16bit_wav_downmix", func(t *testing.T) {
		inF := synthSineFloat(toneHz, 48000, 24000, 0.6)
		left := floatToInt16(inF)
		right := make([]int16, len(left))
		copy(right, left)
		wav := encodeTestWAV16([][]int16{left, right}, 48000)

		pcm24k, wav24k, _, err := Resample24K(wav, 0)
		if err != nil {
			t.Fatalf("stereo 16-bit Resample24K failed: %v", err)
		}
		if len(pcm24k)/2 != 12000 {
			t.Fatalf("got %d samples, want 12000", len(pcm24k)/2)
		}
		decPCM, decSR, err := DecodeMonoWAV(wav24k)
		if err != nil || decSR != 24000 {
			t.Fatalf("DecodeMonoWAV failed: sr=%d err=%v", decSR, err)
		}
		gotFreq := measurePeakFreqHz(decPCM, 24000)
		if math.Abs(gotFreq-toneHz) > 0.5 {
			t.Fatalf("stereo 16-bit freq = %.3f Hz, want %.1f Hz", gotFreq, toneHz)
		}
	})

	t.Run("stereo_32bit_float_wav", func(t *testing.T) {
		inF := synthSineFloat(toneHz, 44100, 44100, 0.5)
		left := make([]float32, len(inF))
		right := make([]float32, len(inF))
		for i, v := range inF {
			left[i] = float32(v)
			right[i] = float32(v)
		}
		wav := encodeTestWAVFloat32([][]float32{left, right}, 44100)

		pcm24k, wav24k, _, err := Resample24K(wav, 0)
		if err != nil {
			t.Fatalf("stereo float32 Resample24K failed: %v", err)
		}
		if len(pcm24k)/2 != 24000 {
			t.Fatalf("got %d samples, want 24000", len(pcm24k)/2)
		}
		decPCM, decSR, err := DecodeMonoWAV(wav24k)
		if err != nil || decSR != 24000 {
			t.Fatalf("DecodeMonoWAV failed: sr=%d err=%v", decSR, err)
		}
		gotFreq := measurePeakFreqHz(decPCM, 24000)
		if math.Abs(gotFreq-toneHz) > 0.5 {
			t.Fatalf("stereo float32 freq = %.3f Hz, want %.1f Hz", gotFreq, toneHz)
		}
	})

	t.Run("raw_pcm_hint_rate_and_default", func(t *testing.T) {
		sig := synthSineFloat(toneHz, 16000, 16000, 0.5)
		raw := int16ToBytesLE(floatToInt16(sig))
		pcm24k, _, _, err := Resample24K(raw, 16000)
		if err != nil {
			t.Fatalf("raw 16kHz Resample24K failed: %v", err)
		}
		if len(pcm24k)/2 != 24000 {
			t.Fatalf("got %d samples, want 24000", len(pcm24k)/2)
		}

		// hintRate <= 0 defaults to 24000 Hz pass-through.
		pcmPass, _, _, err := Resample24K(raw, 0)
		if err != nil {
			t.Fatalf("raw default-rate Resample24K failed: %v", err)
		}
		if len(pcmPass) != len(raw) {
			t.Fatalf("pass-through len = %d, want %d", len(pcmPass), len(raw))
		}
	})

	t.Run("empty_input_returns_error", func(t *testing.T) {
		if _, _, _, err := Resample24K(nil, 24000); err == nil {
			t.Fatal("expected error for empty input")
		}
	})
}

func TestCleanNoise(t *testing.T) {
	const sr = 24000
	// Build 2.0s synthetic clip:
	// [0.0s..0.5s] silence + stationary noise + 50Hz hum + DC offset
	// [0.5s..1.5s] voiced harmonic speech (220/660/1320/2200 Hz) + same noise
	// [1.5s..2.0s] silence + same noise
	const totalSamples = sr * 2
	rng := rand.New(rand.NewSource(42))

	cleanRef := make([]float64, totalSamples)
	noisy := make([]float64, totalSamples)

	for i := 0; i < totalSamples; i++ {
		ts := float64(i) / float64(sr)
		// Stationary broadband noise (~ -32 dBFS) + 50 Hz mains hum + DC offset.
		noise := rng.NormFloat64()*0.025 + 0.015*math.Sin(2.0*math.Pi*50.0*ts) + 0.02

		var speech float64
		if i >= sr/2 && i < (sr*3)/2 {
			// Smooth fade-in/out envelope over 20ms to avoid clicks.
			env := 1.0
			rel := i - sr/2
			rem := (sr*3)/2 - 1 - i
			if rel < 480 {
				env = float64(rel) / 480.0
			} else if rem < 480 {
				env = float64(rem) / 480.0
			}
			speech = env * (0.30*math.Sin(2.0*math.Pi*220.0*ts) +
				0.18*math.Sin(2.0*math.Pi*660.0*ts) +
				0.10*math.Sin(2.0*math.Pi*1320.0*ts) +
				0.05*math.Sin(2.0*math.Pi*2200.0*ts))
		}
		cleanRef[i] = speech
		noisy[i] = speech + noise
	}

	noisyPCM := floatToInt16(noisy)
	noisyBytes := int16ToBytesLE(noisyPCM)
	cleanedBytes := CleanNoise(noisyBytes)

	if len(cleanedBytes) != len(noisyBytes) {
		t.Fatalf("CleanNoise len = %d, want %d", len(cleanedBytes), len(noisyBytes))
	}
	cleanedPCM := bytesToInt16LE(cleanedBytes)

	// Measure silence RMS drop (skip first/last 50ms of silence to avoid HPF startup transient).
	silStart, silEnd := 1200, sr/2-1200
	silRMSBefore := rmsPCM16(noisyPCM[silStart:silEnd])
	silRMSAfter := rmsPCM16(cleanedPCM[silStart:silEnd])
	silDropDB := 20.0 * math.Log10(silRMSBefore/silRMSAfter)

	if silDropDB < 8.0 {
		t.Fatalf("silence RMS reduction = %.2f dB, want >= 8.0 dB (before=%.1f after=%.1f)", silDropDB, silRMSBefore, silRMSAfter)
	}

	// Measure trailing silence segment as well.
	sil2Start, sil2End := (sr*3)/2+1200, totalSamples-1200
	sil2RMSBefore := rmsPCM16(noisyPCM[sil2Start:sil2End])
	sil2RMSAfter := rmsPCM16(cleanedPCM[sil2Start:sil2End])
	sil2DropDB := 20.0 * math.Log10(sil2RMSBefore/sil2RMSAfter)
	if sil2DropDB < 8.0 {
		t.Fatalf("trailing silence RMS reduction = %.2f dB, want >= 8.0 dB", sil2DropDB)
	}

	// Measure clip-level SNR improvement via ComputePCM16SNRdB.
	snrBefore := ComputePCM16SNRdB(noisyPCM)
	snrAfter := ComputePCM16SNRdB(cleanedPCM)
	if snrAfter <= snrBefore {
		t.Fatalf("ComputePCM16SNRdB did not improve: before=%.2f dB, after=%.2f dB", snrBefore, snrAfter)
	}

	// Measure speech-segment SNR against HPF-aligned clean reference (Butterworth HPF is causal IIR).
	refHP := applyButterworthHPF(cleanRef, hpfCutoffHz, sr)
	spStart, spEnd := sr/2+1200, (sr*3)/2-1200
	var sigPow, errBeforePow, errAfterPow float64
	for i := spStart; i < spEnd; i++ {
		ref := refHP[i] * 32768.0
		eb := float64(noisyPCM[i]) - cleanRef[i]*32768.0
		ea := float64(cleanedPCM[i]) - ref
		sigPow += ref * ref
		errBeforePow += eb * eb
		errAfterPow += ea * ea
	}
	speechSNRBefore := 10.0 * math.Log10(sigPow/errBeforePow)
	speechSNRAfter := 10.0 * math.Log10(sigPow/errAfterPow)
	if speechSNRAfter <= speechSNRBefore {
		t.Fatalf("speech-segment SNR did not improve: before=%.2f dB, after=%.2f dB", speechSNRBefore, speechSNRAfter)
	}

	// Verify DC offset was removed by 80 Hz HPF.
	var dcSum float64
	for _, s := range cleanedPCM[silStart:silEnd] {
		dcSum += float64(s)
	}
	dcMean := math.Abs(dcSum / float64(silEnd-silStart))
	if dcMean > 25.0 {
		t.Fatalf("residual DC offset = %.2f (int16 units), expected near 0", dcMean)
	}

	t.Logf("CleanNoise: silenceDrop1=%.2f dB, silenceDrop2=%.2f dB, clipSNR %.2f->%.2f dB, speechSNR %.2f->%.2f dB, residualDC=%.2f",
		silDropDB, sil2DropDB, snrBefore, snrAfter, speechSNRBefore, speechSNRAfter, dcMean)

	// Verify broadband-only stationary noise (no DC/hum) still drops >= 8 dB via STFT Wiener alone.
	t.Run("broadband_only_wiener", func(t *testing.T) {
		rng2 := rand.New(rand.NewSource(99))
		bb := make([]float64, totalSamples)
		for i := 0; i < totalSamples; i++ {
			ts := float64(i) / float64(sr)
			n := rng2.NormFloat64() * 0.03
			var sp float64
			if i >= sr/2 && i < (sr*3)/2 {
				sp = 0.35*math.Sin(2.0*math.Pi*300.0*ts) + 0.15*math.Sin(2.0*math.Pi*900.0*ts)
			}
			bb[i] = sp + n
		}
		inPCM := floatToInt16(bb)
		outPCM := bytesToInt16LE(CleanNoise(int16ToBytesLE(inPCM)))
		dropDB := 20.0 * math.Log10(rmsPCM16(inPCM[silStart:silEnd])/rmsPCM16(outPCM[silStart:silEnd]))
		if dropDB < 8.0 || dropDB > 12.5 {
			t.Fatalf("broadband silence drop = %.2f dB, want in [8.0, 12.5] dB", dropDB)
		}
		snrIn := ComputePCM16SNRdB(inPCM)
		snrOut := ComputePCM16SNRdB(outPCM)
		if snrOut <= snrIn {
			t.Fatalf("broadband SNR did not improve: %.2f -> %.2f dB", snrIn, snrOut)
		}
		t.Logf("broadband_only_wiener: silenceDrop=%.2f dB, clipSNR %.2f->%.2f dB", dropDB, snrIn, snrOut)
	})

	// Edge cases: empty and short buffers.
	if out := CleanNoise(nil); len(out) != 0 {
		t.Fatalf("expected empty output for nil input, got %d bytes", len(out))
	}
	short := make([]byte, 100)
	if out := CleanNoise(short); len(out) != 100 {
		t.Fatalf("expected 100 bytes for short input, got %d", len(out))
	}
}
