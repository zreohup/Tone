package audio_test

import (
	"bytes"
	"context"
	"encoding/binary"
	"math"
	"sync"
	"testing"
	"time"

	"tone/internal/audio"
	"tone/internal/seal"
)

func pcmBytesToInt16(b []byte) []int16 {
	out := make([]int16, len(b)/2)
	for i := range out {
		out[i] = int16(binary.LittleEndian.Uint16(b[i*2 : i*2+2]))
	}
	return out
}

func int16ToPCMBytes(pcm []int16) []byte {
	out := make([]byte, len(pcm)*2)
	for i, s := range pcm {
		binary.LittleEndian.PutUint16(out[i*2:i*2+2], uint16(s))
	}
	return out
}

func TestPacerAmbientEmptyWindowAndSpeechMix(t *testing.T) {
	tr := audio.NewAmbientTrack(audio.AmbientHallSoft, -40)
	p := audio.NewPacer(audio.PacerConfig{
		RingCapacity:       32,
		Interval:           5 * time.Millisecond,
		EmitSilenceOnEmpty: true,
		Ambient:            tr,
	})

	// Build 3 speech frames (1kHz tone @ ~-12 dBFS).
	speechFrames := make([][]byte, 3)
	speechCopies := make([][]byte, 3)
	for f := 0; f < 3; f++ {
		pcm := make([]int16, audio.FrameSamples20ms)
		for i := range pcm {
			idx := f*audio.FrameSamples20ms + i
			pcm[i] = int16(math.Round(8000.0 * math.Sin(2.0*math.Pi*1000.0*float64(idx)/float64(audio.SampleRate8k))))
		}
		raw := int16ToPCMBytes(pcm)
		speechFrames[f] = raw
		speechCopies[f] = append([]byte(nil), raw...)
		if err := p.Enqueue(raw); err != nil {
			t.Fatalf("Enqueue %d: %v", f, err)
		}
	}

	ctx, cancel := context.WithTimeout(context.Background(), 500*time.Millisecond)
	defer cancel()

	var (
		mu      sync.Mutex
		emitted [][]byte
	)
	done := make(chan error, 1)
	go func() {
		done <- p.Run(ctx, func(frame []byte, seq uint64, epoch uint64) error {
			mu.Lock()
			emitted = append(emitted, append([]byte(nil), frame...))
			n := len(emitted)
			mu.Unlock()
			if n >= 11 {
				cancel()
			}
			return nil
		})
	}()

	if err := <-done; err != nil && err != context.Canceled {
		t.Fatalf("Pacer.Run: %v", err)
	}

	// Verify caller speech buffers were never mutated.
	for i := range speechFrames {
		if !bytes.Equal(speechFrames[i], speechCopies[i]) {
			t.Fatalf("speech frame %d was mutated by Pacer", i)
		}
	}

	if len(emitted) < 11 {
		t.Fatalf("emitted %d frames, want >= 11", len(emitted))
	}

	// First 3 frames are speech+ambient mixed.
	for i := 0; i < 3; i++ {
		if len(emitted[i]) != audio.FrameSamples20ms*2 {
			t.Fatalf("speech frame %d len = %d, want %d", i, len(emitted[i]), audio.FrameSamples20ms*2)
		}
		if bytes.Equal(emitted[i], speechCopies[i]) {
			t.Fatalf("speech frame %d was not mixed with ambient", i)
		}
	}

	// Remaining 8 frames are empty-window continuous ambient (never all-zero).
	var emptySamples []int16
	zeroFrame := make([]byte, audio.FrameSamples20ms*2)
	for i := 3; i < 11; i++ {
		if len(emitted[i]) != audio.FrameSamples20ms*2 {
			t.Fatalf("empty frame %d len = %d, want %d", i, len(emitted[i]), audio.FrameSamples20ms*2)
		}
		if bytes.Equal(emitted[i], zeroFrame) {
			t.Fatalf("empty frame %d is all-zero silence, want continuous ambient", i)
		}
		emptySamples = append(emptySamples, pcmBytesToInt16(emitted[i])...)
	}

	emptyDB := audio.FrameRMSdBFS(emptySamples)
	if math.Abs(emptyDB-(-40.0)) > 3.0 {
		t.Fatalf("empty-window ambient RMS = %.2f dBFS, want near -40.0 dBFS (±3 dB)", emptyDB)
	}
}

func TestPacerAmbientContinuousCursorAcrossBargeIn(t *testing.T) {
	tr := audio.NewAmbientTrack(audio.AmbientOfficeDesk, -40)
	ref := audio.NewAmbientTrack(audio.AmbientOfficeDesk, -40)

	p := audio.NewPacer(audio.PacerConfig{
		RingCapacity:       32,
		Interval:           5 * time.Millisecond,
		EmitSilenceOnEmpty: true,
		Ambient:            tr,
	})

	// Enqueue 10 silent-speech frames (zeros) so mixed output equals pure ambient for exact continuity check.
	zeroSpeech := make([]byte, audio.FrameSamples20ms*2)
	for i := 0; i < 10; i++ {
		if err := p.EnqueueTagged(zeroSpeech, "run-barge", "turn-1", "chk", 20); err != nil {
			t.Fatalf("EnqueueTagged %d: %v", i, err)
		}
	}

	ctx, cancel := context.WithTimeout(context.Background(), 500*time.Millisecond)
	defer cancel()

	emittedCh := make(chan []byte, 32)
	done := make(chan error, 1)
	go func() {
		done <- p.Run(ctx, func(frame []byte, seq uint64, epoch uint64) error {
			emittedCh <- append([]byte(nil), frame...)
			return nil
		})
	}()

	// Receive 2 frames before barge-in.
	var received [][]byte
	received = append(received, <-emittedCh)
	received = append(received, <-emittedCh)

	cursorBeforeReset := tr.Cursor()
	start := time.Now()
	rec := p.ResetHardReceipt()
	elapsed := time.Since(start)
	if elapsed >= 15*time.Millisecond {
		t.Fatalf("ResetHardReceipt took %v, exceeds 15ms SLA", elapsed)
	}
	if !rec.Stopped || rec.DrainedFrames == 0 {
		t.Fatalf("expected stopped receipt with drained frames, got %+v", rec)
	}
	if tr.Cursor() < cursorBeforeReset {
		t.Fatalf("ambient cursor regressed across barge-in: before=%d after=%d", cursorBeforeReset, tr.Cursor())
	}

	// Collect 4 post-barge-in empty ambient frames.
	for i := 0; i < 4; i++ {
		received = append(received, <-emittedCh)
	}
	cancel()
	if err := <-done; err != nil && err != context.Canceled {
		t.Fatalf("Pacer.Run: %v", err)
	}

	// Verify exact sample-by-sample continuity across the barge-in boundary against reference track.
	for i, got := range received {
		want := ref.NextFrameBytes(audio.FrameSamples20ms * 2)
		if !bytes.Equal(got, want) {
			t.Fatalf("frame %d broke ambient phase continuity across barge-in", i)
		}
	}
}

func TestPacerAmbientPreservesLeftChannelBCHWatermark(t *testing.T) {
	// Synthesize 1.0s (8000 samples @ 8kHz) speech-like harmonic waveform for Ch0 (left).
	left := make([]int16, audio.SampleRate8k)
	for i := range left {
		ts := float64(i) / float64(audio.SampleRate8k)
		v := 7000.0*math.Sin(2.0*math.Pi*420.0*ts) +
			4500.0*math.Sin(2.0*math.Pi*980.0*ts) +
			2500.0*math.Sin(2.0*math.Pi*1650.0*ts)
		left[i] = int16(math.Round(v))
	}

	kQIM := []byte("tone-gate20-ambient-watermark-key-32b!")
	const tenantTag16 uint16 = 0x5A3C
	const wantWMTag32 int32 = 123456789

	if err := seal.EmbedLeftQIM(left, kQIM, tenantTag16, wantWMTag32); err != nil {
		t.Fatalf("EmbedLeftQIM: %v", err)
	}

	watermarkedBytes := int16ToPCMBytes(left)
	origSnapshot := append([]byte(nil), watermarkedBytes...)

	tr := audio.NewAmbientTrack(audio.AmbientRoomWarm, -40)
	p := audio.NewPacer(audio.PacerConfig{
		RingCapacity:       64,
		Interval:           2 * time.Millisecond,
		EmitSilenceOnEmpty: true,
		Ambient:            tr,
	})

	const totalFrames = audio.SampleRate8k / audio.FrameSamples20ms // 50 frames = 1.0s
	for f := 0; f < totalFrames; f++ {
		chunk := watermarkedBytes[f*audio.FrameSamples20ms*2 : (f+1)*audio.FrameSamples20ms*2]
		if err := p.Enqueue(chunk); err != nil {
			t.Fatalf("Enqueue frame %d: %v", f, err)
		}
	}

	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()

	var (
		mu          sync.Mutex
		mixedCount  int
		diffedCount int
	)
	done := make(chan error, 1)
	go func() {
		done <- p.Run(ctx, func(frame []byte, seq uint64, epoch uint64) error {
			mu.Lock()
			idx := mixedCount
			mixedCount++
			if idx < totalFrames {
				origChunk := origSnapshot[idx*audio.FrameSamples20ms*2 : (idx+1)*audio.FrameSamples20ms*2]
				if !bytes.Equal(frame, origChunk) {
					diffedCount++
				}
			}
			doneNow := mixedCount >= totalFrames
			mu.Unlock()
			if doneNow {
				cancel()
			}
			return nil
		})
	}()

	if err := <-done; err != nil && err != context.Canceled {
		t.Fatalf("Pacer.Run: %v", err)
	}
	if diffedCount == 0 {
		t.Fatal("expected outbound Pacer frames to include ambient mix")
	}

	// 1. Original watermarked speech PCM must remain 100% unmutated.
	if !bytes.Equal(watermarkedBytes, origSnapshot) {
		t.Fatal("original watermarked left-channel PCM was mutated")
	}

	// 2. Round-trip left-channel PCM through G.711 mu-law and verify 100% blind BCH extraction.
	leftClean := pcmBytesToInt16(watermarkedBytes)
	g711RoundTrip := audio.DecodeULaw(audio.EncodeULaw(leftClean))
	_, gotTenantTag, gotWMTag, _, err := seal.ExtractLeftQIM(g711RoundTrip, kQIM, tenantTag16)
	if err != nil {
		t.Fatalf("ExtractLeftQIM after G.711 round-trip failed: %v", err)
	}
	if gotTenantTag != tenantTag16 || gotWMTag != wantWMTag32 {
		t.Fatalf("extracted watermark mismatch: got (0x%04x, %d), want (0x%04x, %d)",
			gotTenantTag, gotWMTag, tenantTag16, wantWMTag32)
	}
}
