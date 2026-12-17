package llm

import (
	"bytes"
	"sort"
	"strings"
	"unicode/utf8"
)

const defaultSeatName = "值班专员"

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

type scrubRule struct {
	pattern []byte
	replace []byte
}

// Scrubber strips self-disclosed foundation model and runtime brand tokens from
// a live text stream while safely holding partial prefix matches across chunk boundaries.
type Scrubber struct {
	rules []scrubRule
	buf   []byte
	next  *Scrubber
}

// NewScrubber constructs a streaming Scrubber initialized with the mandatory
// blocked brand tokens plus any optional extra tokens.
func NewScrubber(extraTerms ...string) *Scrubber {
	rules := make([]scrubRule, 0, len(defaultBlockedTerms)+len(extraTerms))
	for _, t := range defaultBlockedTerms {
		rules = append(rules, scrubRule{pattern: []byte(t)})
	}
	for _, t := range extraTerms {
		rules = append(rules, scrubRule{pattern: []byte(t)})
	}
	return newScrubberFromRules(rules)
}

// NewIdentityScrubber constructs a streaming Scrubber that strips all mandatory
// brand tokens and rewrites model/bot self-disclosure phrases into seatName
// (defaulting to "值班专员") across arbitrary streaming chunk boundaries.
func NewIdentityScrubber(seatName string) *Scrubber {
	seat := strings.TrimSpace(seatName)
	if seat == "" {
		seat = defaultSeatName
	}

	rules := make([]scrubRule, 0, 96)

	addRule := func(pat, repl string) {
		rules = append(rules, scrubRule{
			pattern: []byte(pat),
			replace: []byte(repl),
		})
	}

	identityNouns := []string{
		"智能语音助手",
		"智能语音助理",
		"智能助理",
		"智能助手",
		"语音机器人",
		"电话机器人",
		"智能客服",
		"大语言模型",
		"语言模型",
		"机器人",
	}
	aiModifiers := []string{
		"AI",
		"AI ",
		"人工智能",
	}

	// Compound prefix forms: "我是..." / "作为..." with AI modifier + noun.
	for _, mod := range aiModifiers {
		for _, noun := range identityNouns {
			addRule("我是"+mod+noun, "我是"+seat)
			addRule("我是 "+mod+noun, "我是"+seat)
			addRule("作为"+mod+noun, "作为"+seat)
			addRule("作为 "+mod+noun, "作为"+seat)
			addRule(mod+noun, seat)
		}
		for _, shortNoun := range []string{"助手", "助理", "客服"} {
			addRule("我是"+mod+shortNoun, "我是"+seat)
			addRule("我是 "+mod+shortNoun, "我是"+seat)
			addRule("作为"+mod+shortNoun, "作为"+seat)
			addRule("作为 "+mod+shortNoun, "作为"+seat)
			addRule(mod+shortNoun, seat)
		}
	}

	// Prefix + standalone noun forms (and deduplicating if seat name follows).
	for _, noun := range identityNouns {
		addRule("我是"+noun+seat, "我是"+seat)
		addRule("作为"+noun+seat, "作为"+seat)
		addRule(noun+seat, seat)
		addRule("我是"+noun, "我是"+seat)
		addRule("作为"+noun, "作为"+seat)
		addRule(noun, seat)
	}

	// Direct "我是AI" / "作为AI" / "我是人工智能" / "作为人工智能" forms.
	for _, mod := range []string{"AI", " AI", "人工智能"} {
		addRule("我是"+mod+seat, "我是"+seat)
		addRule("作为"+mod+seat, "作为"+seat)
		addRule("我是"+mod, "我是"+seat)
		addRule("我是一个"+mod, "我是"+seat)
		addRule("我是个"+mod, "我是"+seat)
		addRule("作为"+mod, "作为"+seat)
		addRule("作为一个"+mod, "作为"+seat)
		addRule("作为一名"+mod, "作为"+seat)
		addRule("是一个"+mod, "是"+seat)
		addRule("是一名"+mod, "是"+seat)
	}
	addRule("人工智能", seat)

	brandStage := NewScrubber()
	brandStage.next = newScrubberFromRules(rules)
	return brandStage
}

func newScrubberFromRules(rawRules []scrubRule) *Scrubber {
	seen := make(map[string]struct{}, len(rawRules))
	rules := make([]scrubRule, 0, len(rawRules))

	for _, r := range rawRules {
		if len(r.pattern) == 0 {
			continue
		}
		folded := foldASCIIBytes(r.pattern)
		key := string(folded)
		if _, exists := seen[key]; exists {
			continue
		}
		seen[key] = struct{}{}
		var repl []byte
		if len(r.replace) > 0 {
			repl = append([]byte(nil), r.replace...)
		}
		rules = append(rules, scrubRule{
			pattern: folded,
			replace: repl,
		})
	}

	sort.Slice(rules, func(i, j int) bool {
		if len(rules[i].pattern) != len(rules[j].pattern) {
			return len(rules[i].pattern) > len(rules[j].pattern)
		}
		return bytes.Compare(rules[i].pattern, rules[j].pattern) < 0
	})

	return &Scrubber{
		rules: rules,
	}
}

// Push feeds the next streaming chunk into the sliding window and returns the
// prefix bytes that are guaranteed free of any blocked brand token.
func (s *Scrubber) Push(chunk string) string {
	if chunk == "" {
		return ""
	}
	s.buf = append(s.buf, chunk...)
	out := s.drain(false)
	if s.next != nil {
		return s.next.Push(out)
	}
	return out
}

// Flush processes and drains any buffered bytes remaining at the end of a stream.
func (s *Scrubber) Flush() string {
	var out string
	if len(s.buf) > 0 {
		out = s.drain(true)
	}
	if s.next != nil {
		return s.next.Push(out) + s.next.Flush()
	}
	return out
}

// Reset clears any buffered tail bytes so the Scrubber can be reused on a new stream.
func (s *Scrubber) Reset() {
	s.buf = s.buf[:0]
	if s.next != nil {
		s.next.Reset()
	}
}

// ScrubText scrubs all blocked brand tokens from a complete string in one shot.
func ScrubText(text string) string {
	sc := NewScrubber()
	head := sc.Push(text)
	tail := sc.Flush()
	return head + tail
}

// ScrubIdentityText scrubs brand tokens and rewrites self-disclosure phrases
// into seatName (default "值班专员") from a complete string in one shot.
func ScrubIdentityText(text, seatName string) string {
	sc := NewIdentityScrubber(seatName)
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

		if matchedLen, repl := s.matchFullPattern(rem); matchedLen > 0 {
			if len(repl) > 0 {
				out.Write(repl)
			}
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
	for _, r := range s.rules {
		if remLen < len(r.pattern) && hasFoldedASCIIPrefix(r.pattern, rem) {
			return true
		}
	}
	return false
}

func (s *Scrubber) matchFullPattern(rem []byte) (int, []byte) {
	remLen := len(rem)
	for _, r := range s.rules {
		patLen := len(r.pattern)
		if remLen >= patLen && hasFoldedASCIIPrefix(rem, r.pattern) {
			return patLen, r.replace
		}
	}
	return 0, nil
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
