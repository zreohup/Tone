package seed

import (
	"crypto/rand"
	"errors"
	"path/filepath"
	"testing"
)

func TestCompileUnsealAndTraitorTag16(t *testing.T) {
	var kPack [32]byte
	if _, err := rand.Read(kPack[:]); err != nil {
		t.Fatalf("rand key: %v", err)
	}
	const wantTag = uint16(41925)

	blob, err := CompileTonePack(filepath.Join("..", "..", "packs", "default"), kPack, wantTag)
	if err != nil {
		t.Fatalf("CompileTonePack: %v", err)
	}

	pack, gotTag, err := UnsealTonePack(blob, kPack)
	if err != nil {
		t.Fatalf("UnsealTonePack: %v", err)
	}
	if gotTag != wantTag || pack.Code != "default" {
		t.Fatalf("unexpected unsealed pack: code=%s tag=%d", pack.Code, gotTag)
	}
	extracted, ok := ExtractSyntacticTag16(pack.SpeechCfg.SystemPrompt)
	if !ok || extracted != wantTag {
		t.Fatalf("syntactic traitor trace failed: ok=%v got=%d want=%d", ok, extracted, wantTag)
	}

	promptBuf, err := DecryptPackPrompt(blob, kPack)
	if err != nil {
		t.Fatalf("DecryptPackPrompt: %v", err)
	}
	if len(promptBuf) == 0 {
		t.Fatal("expected non-empty prompt bytes")
	}
	clear(promptBuf)

	// Wrong key or 1-bit tamper must fail unseal
	var badKey [32]byte
	copy(badKey[:], kPack[:])
	badKey[0] ^= 0x01
	if _, _, err := UnsealTonePack(blob, badKey); !errors.Is(err, ErrPackUnsealFailed) {
		t.Fatalf("expected ErrPackUnsealFailed on wrong key, got %v", err)
	}
	tampered := append([]byte(nil), blob...)
	tampered[len(tampered)-1] ^= 0x01
	if _, _, err := UnsealTonePack(tampered, kPack); !errors.Is(err, ErrPackUnsealFailed) {
		t.Fatalf("expected ErrPackUnsealFailed on 1-bit tamper, got %v", err)
	}
}
