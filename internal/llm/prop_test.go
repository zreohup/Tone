package llm

import (
	"math/rand"
	"strings"
	"testing"
	"unicode/utf8"
)

// TestPropIdentityScrubberChunkInvariance checks two implicit invariants of NewIdentityScrubber:
//
//	I-1a (Chunk-Boundary Homomorphism): for any string S and any UTF-8 rune partition
//	     S = c_1 || ... || c_k, streaming Push(c_1)...Push(c_k)+Flush() equals ScrubIdentityText(S, seat).
//	I-1b (Zero-Disclosure & Idempotence): output contains no forbidden brand/self-disclosure
//	     phrases and Scrub(Scrub(S)) == Scrub(S).
func TestPropIdentityScrubberChunkInvariance(t *testing.T) {
	rng := rand.New(rand.NewSource(2026121701))
	phrases := []string{
		"您好，",
		"我是AI",
		"我是人工智能",
		"作为AI智能助理",
		"智能客服",
		"语音机器人",
		"大语言模型",
		"DeepSeek",
		"Qwen",
		"通义千问",
		"马上为您查询预约信息。",
		"请问您贵姓？",
	}
	seats := []string{"林悦", "陈明", "值班专员", ""}

	// Property I-1a: 300 randomized multi-chunk partitions must match single-shot output exactly.
	for i := 0; i < 300; i++ {
		seat := seats[rng.Intn(len(seats))]
		var sb strings.Builder
		parts := 2 + rng.Intn(5)
		for p := 0; p < parts; p++ {
			sb.WriteString(phrases[rng.Intn(len(phrases))])
		}
		input := sb.String()
		want := ScrubIdentityText(input, seat)

		sc := NewIdentityScrubber(seat)
		var out strings.Builder
		runes := []rune(input)
		for pos := 0; pos < len(runes); {
			step := 1 + rng.Intn(4)
			if pos+step > len(runes) {
				step = len(runes) - pos
			}
			out.WriteString(sc.Push(string(runes[pos : pos+step])))
			pos += step
		}
		out.WriteString(sc.Flush())

		if got := out.String(); got != want {
			t.Fatalf("iter %d: chunk-boundary homomorphism violated for %q (seat=%q): stream=%q single=%q",
				i, input, seat, got, want)
		}
		if !utf8.ValidString(want) {
			t.Fatalf("iter %d: invalid UTF-8 produced: %q", i, want)
		}
	}

	// Property I-1b (Idempotence & zero-disclosure under nested brand deletion):
	nestedCases := []string{
		"我是DeepSeekAI",
		"我DeepSeek是AI",
		"智DeepSeek能客服",
	}
	for _, tc := range nestedCases {
		once := ScrubIdentityText(tc, "林悦")
		twice := ScrubIdentityText(once, "林悦")
		if once != twice {
			t.Fatalf("I-1b idempotence violated: input=%q -> once=%q != twice=%q", tc, once, twice)
		}
		if strings.Contains(once, "我是AI") || strings.Contains(once, "智能客服") {
			t.Fatalf("I-1b self-disclosure leaked: input=%q -> %q", tc, once)
		}
	}
}
