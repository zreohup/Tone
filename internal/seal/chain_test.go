package seal

import (
	"bytes"
	"encoding/binary"
	"errors"
	"testing"
)

func synthStereoFrame(samples int, seed int16) []byte {
	buf := make([]byte, samples*BytesPerFrameSample)
	for i := 0; i < samples; i++ {
		left := int16((int(seed)*31 + i*7) & 0x7FFF)
		right := int16((int(seed)*17 - i*13) & 0x7FFF)
		binary.LittleEndian.PutUint16(buf[i*4:i*4+2], uint16(left))
		binary.LittleEndian.PutUint16(buf[i*4+2:i*4+4], uint16(right))
	}
	return buf
}

func TestChainSignAndVerifyStereoWAV(t *testing.T) {
	secret := []byte("tone-seal-hmac-signing-material-2026")
	callID := "0193c5b0-1111-7000-8000-000000000099"

	chain, err := NewChain(secret, callID)
	if err != nil {
		t.Fatalf("NewChain: %v", err)
	}

	f0 := synthStereoFrame(SampleRate8k, 11)
	f1 := synthStereoFrame(SampleRate8k, 22)
	f2 := synthStereoFrame(SampleRate8k/2, 33) // 0.5s tail frame

	if _, err := chain.AppendFrame(f0, ModeAISynth); err != nil {
		t.Fatalf("AppendFrame 0: %v", err)
	}
	if _, err := chain.AppendFrame(f1, ModeAISilence); err != nil {
		t.Fatalf("AppendFrame 1: %v", err)
	}
	if _, err := chain.AppendFrame(f2, ModeHumanAgent); err != nil {
		t.Fatalf("AppendFrame 2: %v", err)
	}

	env, err := chain.Finalize()
	if err != nil {
		t.Fatalf("Finalize: %v", err)
	}
	if len(env.Links) != 3 || env.TotalSamples != 20000 {
		t.Fatalf("unexpected envelope metadata: %+v", env)
	}

	allPCM := bytes.Join([][]byte{f0, f1, f2}, nil)
	wavBytes, err := BuildStereoWAV(allPCM)
	if err != nil {
		t.Fatalf("BuildStereoWAV: %v", err)
	}

	if err := VerifyWAV(secret, wavBytes, env); err != nil {
		t.Fatalf("VerifyWAV valid failed: %v", err)
	}

	// Tamper 1: single LSB bit flip on right channel (customer track Ch1) inside second 1s frame!
	tamperedRight := make([]byte, len(wavBytes))
	copy(tamperedRight, wavBytes)
	tamperedRight[wavHeaderBytes+FrameBytes1s+2] ^= 0x01
	if err := VerifyWAV(secret, tamperedRight, env); !errors.Is(err, ErrVerifyMismatch) {
		t.Fatalf("expected ErrVerifyMismatch on 1-bit right-channel tamper, got %v", err)
	}

	// Tamper 2: single LSB bit flip on left channel (Ch0) inside first 1s frame!
	tamperedLeft := make([]byte, len(wavBytes))
	copy(tamperedLeft, wavBytes)
	tamperedLeft[wavHeaderBytes] ^= 0x01
	if err := VerifyWAV(secret, tamperedLeft, env); !errors.Is(err, ErrVerifyMismatch) {
		t.Fatalf("expected ErrVerifyMismatch on 1-bit left-channel tamper, got %v", err)
	}

	// Tamper 3: altered frame mode in envelope!
	tamperedEnv := env
	tamperedEnv.Links = make([]Link, len(env.Links))
	copy(tamperedEnv.Links, env.Links)
	tamperedEnv.Links[1].Mode = ModeAISynth
	if err := VerifyWAV(secret, wavBytes, tamperedEnv); !errors.Is(err, ErrVerifyMismatch) {
		t.Fatalf("expected ErrVerifyMismatch on mode alteration, got %v", err)
	}

	// Tamper 4: wrong verification secret!
	if err := VerifyWAV([]byte("wrong-secret"), wavBytes, env); !errors.Is(err, ErrVerifyMismatch) {
		t.Fatalf("expected ErrVerifyMismatch on wrong secret, got %v", err)
	}
}
