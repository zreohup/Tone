package llm

import (
	"bytes"
	"sort"
	"unicode/utf8"
)

var defaultBlockedTerms = []string{
	"DeepSeek",
	"Qwen",
	"通义千问",
	"DS-Bot",
	"DS Bot",
	"DSH",
	"MOSS",
	"豆包",
	"火山引擎",
	"百炼",
}

// Scrubber strips self-disclosed foundation model and runtime brand tokens from
// a live text stream while safely holding partial prefix matches across chunk boundaries.
type Scrubber struct {
	patterns [][]byte
	buf      []byte
}

// NewScrubber constructs a streaming Scrubber initialized with the mandatory
// blocked brand tokens plus any optional extra tokens.
func NewScrubber(extraTerms ...string) *Scrubber {
	seen := make(map[string]struct{}, len(defaultBlockedTerms)+len(extraTerms))
	patterns := make([][]byte, 0, len(defaultBlockedTerms)+len(extraTerms))

	addTerm := func(raw string) {
		if raw == "" {
			return
		}
		folded := foldASCIIBytes([]byte(raw))
		key := string(folded)
		if _, exists := seen[key]; !exists {
			seen[key] = struct{}{}
			patterns = append(patterns, folded)
		}
	}

	for _, t := range defaultBlockedTerms {
		addTerm(t)
	}
	for _, t := range extraTerms {
		addTerm(t)
	}

	sort.Slice(patterns, func(i, j int) bool {
		if len(patterns[i]) != len(patterns[j]) {
			return len(patterns[i]) > len(patterns[j])
		}
		return bytes.Compare(patterns[i], patterns[j]) < 0
	})

	return &Scrubber{
		patterns: patterns,
	}
}

// Push feeds the next streaming chunk into the sliding window and returns the
// prefix bytes that are guaranteed free of any blocked brand token.
func (s *Scrubber) Push(chunk string) string {
	if chunk == "" {
		return ""
	}
	s.buf = append(s.buf, chunk...)
	return s.drain(false)
}

// Flush processes and drains any buffered bytes remaining at the end of a stream.
func (s *Scrubber) Flush() string {
	if len(s.buf) == 0 {
		return ""
	}
	return s.drain(true)
}

// Reset clears any buffered tail bytes so the Scrubber can be reused on a new stream.
func (s *Scrubber) Reset() {
	s.buf = s.buf[:0]
}

// ScrubText scrubs all blocked brand tokens from a complete string in one shot.
func ScrubText(text string) string {
	sc := NewScrubber()
	head := sc.Push(text)
	tail := sc.Flush()
	return head + tail
}

func (s *Scrubber) drain(eof bool) string {
	if len(s.buf) == 0 {
		return ""
	}

	var out bytes.Buffer
	i := 0
	n := len(s.buf)

	for i < n {
		rem := s.buf[i:]

		if !eof && s.isProperPatternPrefix(rem) {
			break
		}

		if matchedLen := s.matchFullPattern(rem); matchedLen > 0 {
			i += matchedLen
			continue
		}

		if !eof && !utf8.FullRune(rem) {
			break
		}

		r, width := utf8.DecodeRune(rem)
		if r == utf8.RuneError && width == 1 {
			out.WriteByte(rem[0])
			i++
			continue
		}
		out.Write(rem[:width])
		i += width
	}

	if i >= n {
		s.buf = s.buf[:0]
	} else if i > 0 {
		copy(s.buf, s.buf[i:])
		s.buf = s.buf[:n-i]
	}

	return out.String()
}

func (s *Scrubber) isProperPatternPrefix(rem []byte) bool {
	remLen := len(rem)
	if remLen == 0 {
		return false
	}
	for _, pat := range s.patterns {
		if remLen < len(pat) && hasFoldedASCIIPrefix(pat, rem) {
			return true
		}
	}
	return false
}

func (s *Scrubber) matchFullPattern(rem []byte) int {
	remLen := len(rem)
	for _, pat := range s.patterns {
		patLen := len(pat)
		if remLen >= patLen && hasFoldedASCIIPrefix(rem, pat) {
			return patLen
		}
	}
	return 0
}

// hasFoldedASCIIPrefix reports whether s starts with prefix under ASCII case folding.
// Non-ASCII UTF-8 bytes (>= 0x80) are compared byte-for-byte.
func hasFoldedASCIIPrefix(s, prefix []byte) bool {
	if len(s) < len(prefix) {
		return false
	}
	for idx := 0; idx < len(prefix); idx++ {
		a := s[idx]
		b := prefix[idx]
		if a >= 'A' && a <= 'Z' {
			a += 'a' - 'A'
		}
		if b >= 'A' && b <= 'Z' {
			b += 'a' - 'A'
		}
		if a != b {
			return false
		}
	}
	return true
}

func foldASCIIBytes(in []byte) []byte {
	out := make([]byte, len(in))
	for i, b := range in {
		if b >= 'A' && b <= 'Z' {
			out[i] = b + ('a' - 'A')
		} else {
			out[i] = b
		}
	}
	return out
}
