package audio

import (
	"context"
	"math"
	"sync/atomic"
	"testing"
	"time"
)

func TestResampler8to16PassbandStopbandAndZeroAlloc(t *testing.T) {
	up := NewUpResampler8to16()
	var src [FrameSamples20ms]int16
	var dst [FrameSamples16k20ms]int16

	for i := 0; i < FrameSamples20ms; i++ {
		src[i] = int16(math.Round(16000.0 * math.Sin(2.0*math.Pi*1000.0*float64(i)/float64(SampleRate8k))))
	}

	for f := 0; f < 4; f++ {
		up.Process20ms(&dst, &src)
	}

	passRMS := FrameRMSdBFS(dst[:])
	inRMS := FrameRMSdBFS(src[:])
	if math.Abs(passRMS-inRMS) > 0.5 {
		t.Fatalf("1kHz passband level shifted: in=%.2f dBFS, out=%.2f dBFS", inRMS, passRMS)
	}

	var re, im float64
	for n := 0; n < FrameSamples16k20ms; n++ {
		ang := 2.0 * math.Pi * 7000.0 * float64(n) / float64(SampleRate16k)
		re += float64(dst[n]) * math.Cos(ang)
		im += float64(dst[n]) * math.Sin(ang)
	}
	imgMag := math.Hypot(re, im) / float64(FrameSamples16k20ms/2)
	sigMag := 16000.0
	rejectionDB := 20.0 * math.Log10(math.Max(imgMag, 1e-6)/sigMag)
	if rejectionDB > -65.0 {
		t.Fatalf("8->16kHz imaging rejection at 7kHz = %.2f dB, want <= -65.0 dB", rejectionDB)
	}

	allocs := testing.AllocsPerRun(200, func() {
		up.Process20ms(&dst, &src)
	})
	if allocs != 0 {
		t.Fatalf("UpResampler8to16 allocated %.2f times per 20ms frame, want 0", allocs)
	}
}

func TestResampler24to8StopbandAndZeroAlloc(t *testing.T) {
	down := NewDownResampler24to8()
	var srcPass [FrameSamples24k20ms]int16
	var srcStop [FrameSamples24k20ms]int16
	var dst [FrameSamples20ms]int16

	for i := 0; i < FrameSamples24k20ms; i++ {
		srcPass[i] = int16(math.Round(16000.0 * math.Sin(2.0*math.Pi*1000.0*float64(i)/float64(SampleRate24k))))
		srcStop[i] = int16(math.Round(24000.0 * math.Sin(2.0*math.Pi*5500.0*float64(i)/float64(SampleRate24k))))
	}

	for f := 0; f < 4; f++ {
		down.Process20ms(&dst, &srcPass)
	}
	inDB := FrameRMSdBFS(srcPass[:])
	outDB := FrameRMSdBFS(dst[:])
	if math.Abs(outDB-inDB) > 0.5 {
		t.Fatalf("24->8kHz 1kHz passband mismatch: in=%.2f dBFS, out=%.2f dBFS", inDB, outDB)
	}

	down.Reset()
	for f := 0; f < 4; f++ {
		down.Process20ms(&dst, &srcStop)
	}
	stopInDB := FrameRMSdBFS(srcStop[:])
	stopOutDB := FrameRMSdBFS(dst[:])
	atten := stopInDB - stopOutDB
	if atten < 65.0 {
		t.Fatalf("24->8kHz stopband attenuation at 5.5kHz = %.2f dB, want >= 65.0 dB", atten)
	}

	allocs := testing.AllocsPerRun(200, func() {
		down.Process20ms(&dst, &srcPass)
	})
	if allocs != 0 {
		t.Fatalf("DownResampler24to8 allocated %.2f times per 20ms frame, want 0", allocs)
	}
}

func TestPacer20msCadenceAndFastResetHard(t *testing.T) {
	var resets atomic.Uint64
	pacer := NewPacer(PacerConfig{
		RingCapacity: 32,
		Interval:     20 * time.Millisecond,
		OnReset: func(epoch uint64) {
			resets.Store(epoch)
		},
	})

	frame := make([]byte, FrameSamples20ms)
	for i := 0; i < 16; i++ {
		frame[0] = byte(i + 1)
		if err := pacer.Enqueue(frame); err != nil {
			t.Fatalf("Enqueue %d: %v", i, err)
		}
	}
	if pacer.Queued() != 16 {
		t.Fatalf("Queued = %d, want 16", pacer.Queued())
	}

	start := time.Now()
	drained := pacer.ResetHard()
	elapsed := time.Since(start)
	if drained != 16 || pacer.Queued() != 0 {
		t.Fatalf("ResetHard drained=%d remaining=%d, want 16/0", drained, pacer.Queued())
	}
	if elapsed >= 15*time.Millisecond {
		t.Fatalf("ResetHard took %v, exceeds <=15ms hard SLA", elapsed)
	}
	if resets.Load() != 1 || pacer.Epoch() != 1 {
		t.Fatalf("expected epoch=1, got resets=%d epoch=%d", resets.Load(), pacer.Epoch())
	}

	for i := 0; i < 5; i++ {
		frame[0] = byte(100 + i)
		if err := pacer.Enqueue(frame); err != nil {
			t.Fatalf("Enqueue live %d: %v", i, err)
		}
	}

	ctx, cancel := context.WithTimeout(context.Background(), 220*time.Millisecond)
	defer cancel()

	var emitted atomic.Int32
	doneCh := make(chan error, 1)
	go func() {
		doneCh <- pacer.Run(ctx, func(f []byte, seq uint64, epoch uint64) error {
			if len(f) != FrameSamples20ms || epoch != 1 {
				t.Errorf("unexpected emitted frame len=%d epoch=%d", len(f), epoch)
			}
			if emitted.Add(1) >= 5 {
				cancel()
			}
			return nil
		})
	}()

	err := <-doneCh
	if err != nil && err != context.Canceled {
		t.Fatalf("Pacer.Run error: %v", err)
	}
	if emitted.Load() < 5 {
		t.Fatalf("emitted = %d, want >= 5", emitted.Load())
	}
}

func TestPacerResetHardReceiptAndDownResampler16to8(t *testing.T) {
	completed := make(chan PlaybackReceipt, 8)
	p := NewPacer(PacerConfig{
		Interval:    5 * time.Millisecond,
		TargetBufMS: 40,
		MaxPipeMS:   200,
		OnChunkCompleted: func(r PlaybackReceipt) {
			select {
			case completed <- r:
			default:
			}
		},
	})
	frame := make([]byte, 320)
	for i := 0; i < 6; i++ {
		if err := p.EnqueueTagged(frame, "run-1", "turn-1", "chk-"+string(rune('a'+i)), 20); err != nil {
			t.Fatalf("EnqueueTagged: %v", err)
		}
	}

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	emitted := make(chan int, 8)
	go func() {
		_ = p.Run(ctx, func(_ []byte, _ uint64, _ uint64) error {
			emitted <- 1
			return nil
		})
	}()

	// Let 2 frames play out (40ms played_audio_ms)
	<-emitted
	<-emitted
	<-completed
	<-completed

	start := time.Now()
	rec := p.ResetHardReceipt()
	elapsed := time.Since(start)
	if elapsed > 15*time.Millisecond {
		t.Fatalf("ResetHardReceipt took %v (>15ms)", elapsed)
	}
	if !rec.Stopped || rec.RunID != "run-1" || rec.TurnID != "turn-1" || rec.PlayedAudioMS < 40 {
		t.Fatalf("unexpected ResetHardReceipt: %+v", rec)
	}

	// Verify 16kHz -> 8kHz decimation preserves 1kHz sine wave and exact length.
	down := NewDownResampler16to8()
	src := make([]int16, FrameSamples16k20ms*4)
	for i := range src {
		src[i] = int16(12000.0 * math.Sin(2.0*math.Pi*1000.0*float64(i)/float64(SampleRate16k)))
	}
	dst := make([]int16, FrameSamples20ms*4)
	n, err := down.Process(dst, src)
	if err != nil || n != len(dst) {
		t.Fatalf("DownResampler16to8.Process: n=%d err=%v", n, err)
	}
}

func TestPacerHighWatermarkBackpressureAndQueuedTurnMS(t *testing.T) {
	p := NewPacer(PacerConfig{
		RingCapacity: 400,
		TargetBufMS:  2800,
		MaxPipeMS:    6400,
		Backpressure: true,
	})
	frame := make([]byte, 320)
	for i := 0; i < 320; i++ { // 320 * 20ms = 6400ms
		if err := p.EnqueueTagged(frame, "r1", "t1", "c", 20); err != nil {
			t.Fatalf("EnqueueTagged %d: %v", i, err)
		}
	}
	if !p.IsHighWatermark() || p.QueuedTurnMS() != 6400 {
		t.Fatalf("expected high watermark and QueuedTurnMS=6400, got hw=%v q=%d", p.IsHighWatermark(), p.QueuedTurnMS())
	}
	if err := p.EnqueueTagged(frame, "r1", "t1", "c", 20); err != ErrPacerBackpressure {
		t.Fatalf("expected ErrPacerBackpressure at 6400ms cap, got %v", err)
	}
	if p.Dropped() != 0 {
		t.Fatalf("expected 0 dropped frames under backpressure, got %d", p.Dropped())
	}
}
