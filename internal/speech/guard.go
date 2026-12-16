package speech

import (
	"strings"
	"sync/atomic"
	"time"
	"unicode"
)

const (
	NegationWindowRunes = 4
)

// GuardRule configures a tenant compliance rule with phrases, homophone/pinyin aliases, and action.
type GuardRule struct {
	ID         string
	Code       string
	Phrases    []string
	Aliases    []string
	Action     string
	Reply      string
	TransferTo string
	Priority   int
	Enabled    bool
}

// GuardHit represents one matched rule occurrence after negation-window evaluation.
type GuardHit struct {
	RuleID     string
	Code       string
	Phrase     string
	Action     string
	Reply      string
	TransferTo string
	Priority   int
	StartByte  int
	EndByte    int
	Exempted   bool
	NegPrefix  string
}

// GuardAlert is emitted immediately (<=15ms) when a non-exempted flush_transfer rule fires.
type GuardAlert struct {
	CallID    string
	Hit       GuardHit
	Transcript string
	LatencyUS int64
	FiredAt   time.Time
}

// GuardResult summarizes scanning a single ASR fragment.
type GuardResult struct {
	Hits          []GuardHit
	FlushTransfer bool
	TopHit        *GuardHit
	ScanNanos     int64
}

var negationMarkers = [][]rune{
	[]rune("未出现"),
	[]rune("并没有"),
	[]rune("没有"),
	[]rune("并无"),
	[]rune("并非"),
	[]rune("不是"),
	[]rune("不会"),
	[]rune("不用"),
	[]rune("不要"),
	[]rune("没"),
	[]rune("无"),
	[]rune("未"),
	[]rune("不"),
	[]rune("非"),
	[]rune("别"),
}

// Built-in compact homophone/pinyin equivalence pairs for common compliance triggers.
var homophoneEquiv = map[string][]string{
	"投诉": {"头诉", "投宿", "tousu"},
	"人工": {"人公", "rengong"},
	"报警": {"保警", "baojing"},
	"起诉": {"启诉", "qisu"},
	"曝光": {"爆光", "baoguang"},
	"自杀": {"自沙", "zisha"},
}

type guardSnapshot struct {
	pages    [256]*[256]uint16
	extra    map[rune]uint16
	alphaSz  int
	base     []int32
	check    []int32
	fail     []int32
	outLink  []int32
	outputs  [][]int
	rules    []GuardRule
	patLens  []int
	patRules []int
}

func (s *guardSnapshot) runeCode(r rune) uint16 {
	if r >= 0 && r <= 0xFFFF {
		pg := s.pages[r>>8]
		if pg == nil {
			return 0
		}
		return pg[r&0xFF]
	}
	if s.extra == nil {
		return 0
	}
	return s.extra[r]
}

func (s *guardSnapshot) getOrAssignCode(r rune) uint16 {
	if c := s.runeCode(r); c != 0 {
		return c
	}
	s.alphaSz++
	code := uint16(s.alphaSz)
	if r >= 0 && r <= 0xFFFF {
		hi := r >> 8
		if s.pages[hi] == nil {
			s.pages[hi] = new([256]uint16)
		}
		s.pages[hi][r&0xFF] = code
	} else {
		if s.extra == nil {
			s.extra = make(map[rune]uint16)
		}
		s.extra[r] = code
	}
	return code
}

func (s *guardSnapshot) stepDAT(state int32, code uint16) int32 {
	if code == 0 || state < 0 || int(state) >= len(s.base) {
		return -1
	}
	b := s.base[state]
	if b <= 0 {
		return -1
	}
	nxt := b + int32(code)
	if nxt < 0 || int(nxt) >= len(s.check) || s.check[nxt] != state {
		return -1
	}
	return nxt
}

type buildTrieNode struct {
	edges map[uint16]int
	outs  []int
}

func compileGuardSnapshot(rules []GuardRule) (*guardSnapshot, error) {
	snap := &guardSnapshot{
		alphaSz: 0,
	}

	trie := []buildTrieNode{{edges: make(map[uint16]int)}}
	var compiledRules []GuardRule
	var patLens []int
	var patRules []int

	addPattern := func(ruleIdx int, pat string) {
		norm := normalizeGuardRunes(pat)
		if len(norm) == 0 {
			return
		}
		patIdx := len(patLens)
		patLens = append(patLens, len(norm))
		patRules = append(patRules, ruleIdx)

		cur := 0
		for _, r := range norm {
			code := snap.getOrAssignCode(r)
			nxt, ok := trie[cur].edges[code]
			if !ok {
				nxt = len(trie)
				trie = append(trie, buildTrieNode{edges: make(map[uint16]int)})
				trie[cur].edges[code] = nxt
			}
			cur = nxt
		}
		trie[cur].outs = append(trie[cur].outs, patIdx)
	}

	for _, r := range rules {
		if !r.Enabled {
			continue
		}
		ruleIdx := len(compiledRules)
		compiledRules = append(compiledRules, r)
		for _, ph := range r.Phrases {
			addPattern(ruleIdx, ph)
			normPh := string(normalizeGuardRunes(ph))
			if extras, ok := homophoneEquiv[normPh]; ok {
				for _, ex := range extras {
					addPattern(ruleIdx, ex)
				}
			}
		}
		for _, al := range r.Aliases {
			addPattern(ruleIdx, al)
		}
	}

	if len(patLens) == 0 {
		return nil, ErrEmptyRules
	}

	// Build Double-Array representation from trie.
	capGuess := len(trie)*2 + snap.alphaSz + 16
	base := make([]int32, capGuess)
	check := make([]int32, capGuess)
	for i := range check {
		check[i] = -1
	}
	// State 0 is root.
	check[0] = 0

	ensureSize := func(idx int) {
		if idx < len(check) {
			return
		}
		newCap := len(check) * 2
		for newCap <= idx {
			newCap *= 2
		}
		nb := make([]int32, newCap)
		nc := make([]int32, newCap)
		copy(nb, base)
		copy(nc, check)
		for i := len(check); i < newCap; i++ {
			nc[i] = -1
		}
		base = nb
		check = nc
	}

	trieToDAT := make([]int32, len(trie))
	trieToDAT[0] = 0
	datToTrie := make([]int, capGuess)
	datToTrie[0] = 0
	maxDAT := 0

	queue := make([]int, 0, len(trie))
	queue = append(queue, 0)
	nextBaseHint := int32(1)

	for head := 0; head < len(queue); head++ {
		tNode := queue[head]
		dState := trieToDAT[tNode]
		edges := trie[tNode].edges
		if len(edges) == 0 {
			continue
		}
		codes := make([]uint16, 0, len(edges))
		for c := range edges {
			codes = append(codes, c)
		}

		// Find first base b >= nextBaseHint where all b + code slots are free.
		b := nextBaseHint
		for {
			ok := true
			maxSlot := int(b) + snap.alphaSz
			ensureSize(maxSlot + 1)
			if cap(datToTrie) <= maxSlot {
				nd := make([]int, len(check))
				copy(nd, datToTrie)
				datToTrie = nd
			}
			for _, c := range codes {
				slot := int(b) + int(c)
				if check[slot] != -1 {
					ok = false
					break
				}
			}
			if ok {
				break
			}
			b++
		}
		base[dState] = b
		for _, c := range codes {
			slot := int(b) + int(c)
			check[slot] = dState
			childTrie := edges[c]
			trieToDAT[childTrie] = int32(slot)
			datToTrie[slot] = childTrie
			if slot > maxDAT {
				maxDAT = slot
			}
			queue = append(queue, childTrie)
		}
		for int(nextBaseHint) < len(check) && check[nextBaseHint] != -1 {
			nextBaseHint++
		}
	}

	datLen := maxDAT + 1
	snap.base = base[:datLen]
	snap.check = check[:datLen]
	snap.fail = make([]int32, datLen)
	snap.outLink = make([]int32, datLen)
	for i := range snap.outLink {
		snap.outLink[i] = -1
	}
	snap.outputs = make([][]int, datLen)
	for tIdx, dIdx := range trieToDAT {
		if len(trie[tIdx].outs) > 0 {
			cp := make([]int, len(trie[tIdx].outs))
			copy(cp, trie[tIdx].outs)
			snap.outputs[dIdx] = cp
		}
	}

	// BFS failure & output suffix links over Double-Array states.
	bfs := make([]int32, 0, len(trie))
	for c := 1; c <= snap.alphaSz; c++ {
		nxt := snap.stepDAT(0, uint16(c))
		if nxt > 0 {
			snap.fail[nxt] = 0
			snap.outLink[nxt] = -1
			bfs = append(bfs, nxt)
		}
	}
	for head := 0; head < len(bfs); head++ {
		curr := bfs[head]
		tNode := datToTrie[curr]
		for c, childTrie := range trie[tNode].edges {
			child := trieToDAT[childTrie]
			f := snap.fail[curr]
			for f != 0 {
				if nxt := snap.stepDAT(f, c); nxt > 0 {
					f = nxt
					break
				}
				f = snap.fail[f]
			}
			if f == 0 {
				if nxt := snap.stepDAT(0, c); nxt > 0 && nxt != child {
					f = nxt
				}
			}
			snap.fail[child] = f
			if len(snap.outputs[f]) > 0 {
				snap.outLink[child] = f
			} else {
				snap.outLink[child] = snap.outLink[f]
			}
			bfs = append(bfs, child)
		}
	}

	snap.rules = compiledRules
	snap.patLens = patLens
	snap.patRules = patRules
	return snap, nil
}

// GuardEngine provides lock-free atomic.Pointer hot-reloading and <30us partial-ASR compliance scanning
// with 4-character negation prefix window exemption and <=15ms flush triggering.
type GuardEngine struct {
	active  atomic.Pointer[guardSnapshot]
	onFlush func(GuardAlert)
}

// NewGuardEngine creates a GuardEngine with an optional flush_transfer alert callback.
func NewGuardEngine(onFlush func(GuardAlert)) *GuardEngine {
	return &GuardEngine{onFlush: onFlush}
}

// Reload compiles rules off-lock and atomically swaps the active Double-Array AC snapshot (<100ms).
func (e *GuardEngine) Reload(rules []GuardRule) error {
	snap, err := compileGuardSnapshot(rules)
	if err != nil {
		return err
	}
	e.active.Store(snap)
	return nil
}

// Rules returns a deep copy of the currently active compiled GuardRule slice.
func (e *GuardEngine) Rules() []GuardRule {
	if e == nil {
		return nil
	}
	snap := e.active.Load()
	if snap == nil || len(snap.rules) == 0 {
		return nil
	}
	out := make([]GuardRule, len(snap.rules))
	for i, r := range snap.rules {
		cp := r
		if r.Phrases != nil {
			cp.Phrases = make([]string, len(r.Phrases))
			copy(cp.Phrases, r.Phrases)
		}
		if r.Aliases != nil {
			cp.Aliases = make([]string, len(r.Aliases))
			copy(cp.Aliases, r.Aliases)
		}
		out[i] = cp
	}
	return out
}

// EvaluatePartial scans text lock-free, checks 4-rune negation prefix windows, and invokes onFlush immediately
// if a non-exempted flush_transfer rule matches.
func (e *GuardEngine) EvaluatePartial(callID, text string) GuardResult {
	start := time.Now()
	snap := e.active.Load()
	if snap == nil || text == "" {
		return GuardResult{ScanNanos: time.Since(start).Nanoseconds()}
	}

	var stackSpans [64]runeSpan
	var stackRunes [64]rune
	spans := stackSpans[:0]
	normRunes := stackRunes[:0]

	var hits []GuardHit
	state := int32(0)

	for byteIdx, r := range text {
		if isIgnorableSeparator(r) {
			continue
		}
		ch := normalizeRune(r)
		spans = append(spans, runeSpan{
			startByte: byteIdx,
			endByte:   byteIdx + runeUTF8Len(r),
		})
		normRunes = append(normRunes, ch)
		normPos := len(normRunes) - 1

		code := snap.runeCode(ch)
		if code == 0 {
			state = 0
			continue
		}

		for state != 0 {
			if nxt := snap.stepDAT(state, code); nxt > 0 {
				state = nxt
				break
			}
			state = snap.fail[state]
		}
		if state == 0 {
			if nxt := snap.stepDAT(0, code); nxt > 0 {
				state = nxt
			}
		}

		for hs := state; hs > 0; hs = snap.outLink[hs] {
			for _, patIdx := range snap.outputs[hs] {
				pLen := snap.patLens[patIdx]
				firstIdx := normPos - pLen + 1
				if firstIdx < 0 {
					continue
				}
				rule := snap.rules[snap.patRules[patIdx]]
				exempted, negPrefix := checkNegationPrefix(normRunes, firstIdx)
				action := rule.Action
				if exempted && (action == "flush_transfer" || action == "transfer") {
					action = "observe"
				}
				hits = append(hits, GuardHit{
					RuleID:     rule.ID,
					Code:       rule.Code,
					Phrase:     text[spans[firstIdx].startByte:spans[normPos].endByte],
					Action:     action,
					Reply:      rule.Reply,
					TransferTo: rule.TransferTo,
					Priority:   rule.Priority,
					StartByte:  spans[firstIdx].startByte,
					EndByte:    spans[normPos].endByte,
					Exempted:   exempted,
					NegPrefix:  negPrefix,
				})
			}
			if snap.outLink[hs] <= 0 {
				break
			}
		}
	}

	res := GuardResult{
		Hits:      hits,
		ScanNanos: time.Since(start).Nanoseconds(),
	}
	for i := range hits {
		h := &hits[i]
		if res.TopHit == nil || h.Priority > res.TopHit.Priority {
			cp := *h
			res.TopHit = &cp
		}
		if !h.Exempted && (h.Action == "flush_transfer" || h.Action == "transfer") {
			res.FlushTransfer = true
		}
	}

	if res.FlushTransfer && e.onFlush != nil && res.TopHit != nil {
		var trigger GuardHit
		for _, h := range hits {
			if !h.Exempted && (h.Action == "flush_transfer" || h.Action == "transfer") {
				if trigger.RuleID == "" || h.Priority > trigger.Priority {
					trigger = h
				}
			}
		}
		e.onFlush(GuardAlert{
			CallID:     callID,
			Hit:        trigger,
			Transcript: text,
			LatencyUS:  time.Since(start).Microseconds(),
			FiredAt:    time.Now(),
		})
	}

	return res
}

func checkNegationPrefix(runes []rune, matchStart int) (exempted bool, prefix string) {
	if matchStart <= 0 {
		return false, ""
	}
	winStart := matchStart - NegationWindowRunes
	if winStart < 0 {
		winStart = 0
	}
	win := runes[winStart:matchStart]

	negCount := 0
	var matched []string
	for i := 0; i < len(win); {
		hitLen := 0
		for _, mk := range negationMarkers {
			if i+len(mk) <= len(win) && runesEqual(win[i:i+len(mk)], mk) {
				hitLen = len(mk)
				matched = append(matched, string(mk))
				break
			}
		}
		if hitLen > 0 {
			negCount++
			i += hitLen
		} else {
			i++
		}
	}

	// Single negation (odd count) exempts flush_transfer; double negation (even count) preserves trigger.
	if negCount%2 == 1 {
		return true, strings.Join(matched, "+")
	}
	return false, ""
}

func runesEqual(a, b []rune) bool {
	if len(a) != len(b) {
		return false
	}
	for i := range a {
		if a[i] != b[i] {
			return false
		}
	}
	return true
}

func normalizeRune(r rune) rune {
	// Convert fullwidth ASCII (U+FF01..U+FF5E) to halfwidth.
	if r >= 0xFF01 && r <= 0xFF5E {
		r -= 0xFEE0
	}
	return unicode.ToLower(r)
}

func normalizeGuardRunes(s string) []rune {
	trimmed := strings.TrimSpace(s)
	out := make([]rune, 0, len(trimmed))
	for _, r := range trimmed {
		if isIgnorableSeparator(r) {
			continue
		}
		out = append(out, normalizeRune(r))
	}
	return out
}

func runeUTF8Len(r rune) int {
	switch {
	case r <= 0x7F:
		return 1
	case r <= 0x7FF:
		return 2
	case r <= 0xFFFF:
		return 3
	default:
		return 4
	}
}
