package audio

import (
	"bytes"
	"encoding/binary"
	"math/rand"
	"testing"
)

// TestPropAmbientMixNonMutationAndSaturation proves I-6:
// For any speechPCM slice (including extreme +/-32767 spikes) and any AmbientKind/dB,
// MixFrame never mutates speechPCM (preserving left-channel 51-bit BCH watermark),
// preserves exact byte length, and saturates cleanly without int16 wraparound.
func TestPropAmbientMixNonMutationAndSaturation(t *testing.T) {
	rng := rand.New(rand.NewSource(2026121704))
	kinds := []string{AmbientNone, AmbientHallSoft, AmbientOfficeDesk, AmbientRoomWarm, "unknown"}

	for i := 0; i < 300; i++ {
		kind := kinds[rng.Intn(len(kinds))]
		db := -80 + rng.Intn(85)
		track := NewAmbientTrack(kind, db)

		samples := 1 + rng.Intn(320)
		in := make([]byte, samples*2)
		for s := 0; s < samples; s++ {
			var v int16
			switch rng.Intn(5) {
			case 0:
				v = 32767
			case 1:
				v = -32768
			default:
				v = int16(rng.Intn(65536) - 32768)
			}
			binary.LittleEndian.PutUint16(in[s*2:], uint16(v))
		}
		orig := append([]byte(nil), in...)

		if track == nil {
			if kind != AmbientNone && kind != "unknown" {
				t.Fatalf("iter %d: expected non-nil track for kind=%q", i, kind)
			}
			continue
		}
		out := track.MixFrame(in)
		if !bytes.Equal(in, orig) {
			t.Fatalf("iter %d: MixFrame mutated caller speechPCM (watermark corruption risk)", i)
		}
		if len(out) != len(in) {
			t.Fatalf("iter %d: length mismatch got=%d want=%d", i, len(out), len(in))
		}
		// Verify extreme positive spikes never wrap negative and vice versa.
		for s := 0; s < samples; s++ {
			sv := int16(binary.LittleEndian.Uint16(orig[s*2:]))
			ov := int16(binary.LittleEndian.Uint16(out[s*2:]))
			if sv == 32767 && ov < 0 {
				t.Fatalf("iter %d sample %d: positive wraparound 32767 -> %d", i, s, ov)
			}
			if sv == -32768 && ov > 0 {
				t.Fatalf("iter %d sample %d: negative wraparound -32768 -> %d", i, s, ov)
			}
		}
	}
}
