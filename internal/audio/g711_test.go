package audio

import (
	"errors"
	"math"
	"testing"
)

func TestG711ULawAndALawCodecPrecision(t *testing.T) {
	if got := LinearToULaw(0); got != 0xFF {
		t.Fatalf("LinearToULaw(0) = 0x%02X, want 0xFF", got)
	}
	if got := ULawToLinear(0xFF); got != 0 {
		t.Fatalf("ULawToLinear(0xFF) = %d, want 0", got)
	}
	if got := LinearToALaw(0); got != 0xD5 {
		t.Fatalf("LinearToALaw(0) = 0x%02X, want 0xD5", got)
	}
	if got := ALawToLinear(0xD5); got != 8 {
		t.Fatalf("ALawToLinear(0xD5) = %d, want +8 mid-riser step", got)
	}

	testVectors := []int16{-32768, -30000, -16384, -4096, -1000, -128, -16, 0, 16, 128, 1000, 4096, 16384, 30000, 32767}
	ulawEncoded := EncodeULaw(testVectors)
	ulawDecoded := DecodeULaw(ulawEncoded)
	alawEncoded := EncodeALaw(testVectors)
	alawDecoded := DecodeALaw(alawEncoded)

	for i, orig := range testVectors {
		uDiff := math.Abs(float64(orig) - float64(ulawDecoded[i]))
		maxUTol := math.Max(16.0, math.Abs(float64(orig))*0.06)
		if uDiff > maxUTol {
			t.Fatalf("mu-law sample %d decoded=%d diff=%.1f exceeds tol=%.1f", orig, ulawDecoded[i], uDiff, maxUTol)
		}

		aDiff := math.Abs(float64(orig) - float64(alawDecoded[i]))
		maxATol := math.Max(24.0, math.Abs(float64(orig))*0.06)
		if aDiff > maxATol {
			t.Fatalf("A-law sample %d decoded=%d diff=%.1f exceeds tol=%.1f", orig, alawDecoded[i], aDiff, maxATol)
		}
	}
}

func Test20msFrameRMSdBFS(t *testing.T) {
	silence := make([]int16, FrameSamples20ms)
	if db := FrameRMSdBFS(silence); db != SilenceFloorDBFS {
		t.Fatalf("silence RMS = %.2f, want %.2f", db, SilenceFloorDBFS)
	}
	if db := FrameRMSdBFS(nil); db != SilenceFloorDBFS {
		t.Fatalf("empty RMS = %.2f, want %.2f", db, SilenceFloorDBFS)
	}

	// Full-scale 1kHz sine wave over exact 20ms (20 integer cycles at 8kHz = 160 samples).
	sine := make([]int16, FrameSamples20ms)
	for i := 0; i < FrameSamples20ms; i++ {
		rad := 2.0 * math.Pi * 1000.0 * float64(i) / float64(SampleRate8k)
		sine[i] = int16(math.Round(32767.0 * math.Sin(rad)))
	}
	sineDB := FrameRMSdBFS(sine)
	if math.Abs(sineDB-(-3.0103)) > 0.05 {
		t.Fatalf("full-scale sine RMS = %.4f dBFS, want ~ -3.0103 dBFS", sineDB)
	}

	uFrame := EncodeULaw(sine)
	uDB, err := ULawFrame20msRMSdBFS(uFrame)
	if err != nil {
		t.Fatalf("ULawFrame20msRMSdBFS error: %v", err)
	}
	if math.Abs(uDB-(-3.01)) > 0.25 {
		t.Fatalf("G.711 mu-law sine RMS = %.4f dBFS, want ~ -3.01 dBFS", uDB)
	}

	aFrame := EncodeALaw(sine)
	aDB, err := ALawFrame20msRMSdBFS(aFrame)
	if err != nil {
		t.Fatalf("ALawFrame20msRMSdBFS error: %v", err)
	}
	if math.Abs(aDB-(-3.01)) > 0.25 {
		t.Fatalf("G.711 A-law sine RMS = %.4f dBFS, want ~ -3.01 dBFS", aDB)
	}

	if _, err := ULawFrame20msRMSdBFS(uFrame[:80]); !errors.Is(err, ErrInvalid20msFrame) {
		t.Fatalf("expected ErrInvalid20msFrame on 10ms slice, got %v", err)
	}
	if _, err := ALawFrame20msRMSdBFS(aFrame[:159]); !errors.Is(err, ErrInvalid20msFrame) {
		t.Fatalf("expected ErrInvalid20msFrame on 159-byte slice, got %v", err)
	}
}
