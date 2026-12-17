package audio

import (
	"bytes"
	"encoding/binary"
	"math"
	"testing"
)

func TestAmbientTrackPresetsAndClamping(t *testing.T) {
	if tr := NewAmbientTrack(AmbientNone, -40); tr != nil {
		t.Fatalf("expected nil for %q, got %+v", AmbientNone, tr)
	}
	if tr := NewAmbientTrack("", -40); tr != nil {
		t.Fatalf("expected nil for empty kind, got %+v", tr)
	}
	if tr := NewAmbientTrack("nonexistent", -40); tr != nil {
		t.Fatalf("expected nil for unknown kind, got %+v", tr)
	}

	def := NewAmbientTrack("  OFFICE_DESK ", 0)
	if def == nil || def.Kind() != AmbientOfficeDesk || def.DB() != -40 {
		t.Fatalf("unexpected default track: %+v", def)
	}

	low := NewAmbientTrack(AmbientHallSoft, -90)
	if low == nil || low.DB() != -56 {
		t.Fatalf("expected clamp to -56 dBFS, got %+v", low)
	}

	high := NewAmbientTrack(AmbientRoomWarm, -5)
	if high == nil || high.DB() != -24 {
		t.Fatalf("expected clamp to -24 dBFS, got %+v", high)
	}
}

func TestAmbientLoopsBroadbandLevelAndSmoothWrap(t *testing.T) {
	presets := []string{AmbientHallSoft, AmbientOfficeDesk, AmbientRoomWarm}
	for _, kind := range presets {
		t.Run(kind, func(t *testing.T) {
			tr := NewAmbientTrack(kind, -40)
			if tr == nil {
				t.Fatalf("NewAmbientTrack(%q, -40) returned nil", kind)
			}

			full := make([]int16, ambientLoopSamples)
			for off := 0; off < ambientLoopSamples; off += FrameSamples20ms {
				tr.NextFrame(full[off : off+FrameSamples20ms])
			}
			if tr.Cursor() != 0 {
				t.Fatalf("cursor after full loop = %d, want 0", tr.Cursor())
			}

			// Verify wrap-around determinism: next 20ms frame equals first 20ms frame.
			wrapFrame := make([]int16, FrameSamples20ms)
			tr.NextFrame(wrapFrame)
			for i := 0; i < FrameSamples20ms; i++ {
				if wrapFrame[i] != full[i] {
					t.Fatalf("loop wrap mismatch at sample %d: got %d, want %d", i, wrapFrame[i], full[i])
				}
			}

			// 1. RMS level near target -40 dBFS.
			rmsDB := FrameRMSdBFS(full)
			if math.Abs(rmsDB-(-40.0)) > 1.0 {
				t.Fatalf("%s RMS = %.2f dBFS, want within 1.0 dB of -40.0 dBFS", kind, rmsDB)
			}

			// 2. Smooth zero-crossing loop boundary (no click/pop at wrap).
			var sumSq float64
			for _, s := range full {
				v := float64(s)
				sumSq += v * v
			}
			rmsLinear := math.Sqrt(sumSq / float64(len(full)))
			edgeDelta := math.Abs(float64(full[0]) - float64(full[ambientLoopSamples-1]))
			if edgeDelta > rmsLinear*0.5 {
				t.Fatalf("%s wrap edge delta = %.2f exceeds 0.5*RMS (%.2f)", kind, edgeDelta, rmsLinear*0.5)
			}

			// 3. Broadband spectral dispersion across telephone band (160Hz..2000Hz) via Welch PSD,
			// proving the loop is broadband room noise and NOT a single-tone sine wave.
			const (
				winN    = 1024
				numSegs = 16
				minFreq = 160.0
				maxFreq = 2000.0
				numBins = 24
			)
			powers := make([]float64, numBins)
			var totalPow, maxBinPow float64
			for b := 0; b < numBins; b++ {
				freq := minFreq + (maxFreq-minFreq)*float64(b)/float64(numBins-1)
				var binPow float64
				for seg := 0; seg < numSegs; seg++ {
					slice := full[seg*winN : (seg+1)*winN]
					var re, im float64
					for n := 0; n < winN; n++ {
						w := 0.5 - 0.5*math.Cos(2.0*math.Pi*float64(n)/float64(winN-1))
						ang := 2.0 * math.Pi * freq * float64(n) / float64(SampleRate8k)
						x := float64(slice[n]) * w
						re += x * math.Cos(ang)
						im += x * math.Sin(ang)
					}
					binPow += re*re + im*im
				}
				binPow /= float64(numSegs)
				powers[b] = binPow
				totalPow += binPow
				if binPow > maxBinPow {
					maxBinPow = binPow
				}
			}
			if totalPow <= 0 {
				t.Fatalf("%s total passband power is zero", kind)
			}
			if ratio := maxBinPow / totalPow; ratio > 0.25 {
				t.Fatalf("%s dominant bin holds %.1f%% of passband energy (looks tonal, want <= 25%%)", kind, ratio*100)
			}

			// Spectral flatness (geometric mean / arithmetic mean) across 4 sub-bands.
			bandPow := make([]float64, 4)
			for b, p := range powers {
				bandPow[b*4/numBins] += p
			}
			var logSum, linSum float64
			for _, bp := range bandPow {
				if bp <= 0 {
					t.Fatalf("%s has empty frequency sub-band: %v", kind, bandPow)
				}
				logSum += math.Log(bp)
				linSum += bp
			}
			flatness := math.Exp(logSum/float64(len(bandPow))) / (linSum / float64(len(bandPow)))
			if flatness < 0.15 {
				t.Fatalf("%s 4-band spectral flatness = %.3f, want >= 0.15 (broadband noise)", kind, flatness)
			}
		})
	}
}

func TestAmbientMixFrameSaturatesAndNeverMutatesInput(t *testing.T) {
	tr := NewAmbientTrack(AmbientOfficeDesk, -24)
	if tr == nil {
		t.Fatal("expected non-nil track")
	}

	speech := make([]byte, FrameSamples20ms*2)
	for i := 0; i < FrameSamples20ms; i++ {
		var val int16
		switch i % 4 {
		case 0:
			val = 32767
		case 1:
			val = -32768
		case 2:
			val = 12000
		case 3:
			val = -12000
		}
		binary.LittleEndian.PutUint16(speech[i*2:i*2+2], uint16(val))
	}
	orig := append([]byte(nil), speech...)

	mixed := tr.MixFrame(speech)
	if !bytes.Equal(speech, orig) {
		t.Fatal("MixFrame mutated caller speechPCM buffer")
	}
	if len(mixed) != len(speech) {
		t.Fatalf("mixed len = %d, want %d", len(mixed), len(speech))
	}
	if bytes.Equal(mixed, orig) {
		t.Fatal("mixed output identical to input; expected ambient contribution")
	}

	// Verify saturating clamp (no sign flip / wraparound on extremes).
	for i := 0; i < FrameSamples20ms; i++ {
		out := int16(binary.LittleEndian.Uint16(mixed[i*2 : i*2+2]))
		switch i % 4 {
		case 0:
			if out < 20000 {
				t.Fatalf("sample %d wrapped around from +32767 to %d", i, out)
			}
		case 1:
			if out > -20000 {
				t.Fatalf("sample %d wrapped around from -32768 to %d", i, out)
			}
		}
	}
}
