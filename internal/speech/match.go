package speech

import (
	"errors"
	"sort"
	"strings"
	"unicode"
)

var ErrEmptyRules = errors.New("speech: at least one non-empty red-line rule is required")

// Rule defines a red-line trigger phrase and its deterministic compliance action.
type Rule struct {
	ID       string
	Phrase   string
	Category string
	Action   string
	Priority int
}

// Match describes an exact occurrence of a compiled Rule inside scanned text.
type Match struct {
	RuleID    string
	Phrase    string
	Category  string
	Action    string
	Priority  int
	StartByte int
	EndByte   int
}

type acNode struct {
	next    map[rune]int
	fail    int
	outLink int
	outputs []int // indices into Automaton.rules
}

// Automaton is an immutable, lock-free Aho-Corasick multi-pattern matcher
// operating over normalized Unicode rune streams with <0.1s scan latency.
type Automaton struct {
	nodes    []acNode
	rules    []Rule
	ruleLens []int // normalized rune length of each compiled rule
}

// Compile builds an Aho-Corasick trie, failure transitions, and dictionary suffix links.
func Compile(rules []Rule) (*Automaton, error) {
	nodes := []acNode{{
		next:    make(map[rune]int),
		fail:    0,
		outLink: -1,
	}}
	var compiledRules []Rule
	var ruleLens []int

	for _, r := range rules {
		normRunes := normalizePhrase(r.Phrase)
		if len(normRunes) == 0 {
			continue
		}
		ruleIdx := len(compiledRules)
		compiledRules = append(compiledRules, r)
		ruleLens = append(ruleLens, len(normRunes))

		state := 0
		for _, ch := range normRunes {
			nxt, exists := nodes[state].next[ch]
			if !exists {
				nxt = len(nodes)
				nodes = append(nodes, acNode{
					next:    make(map[rune]int),
					fail:    0,
					outLink: -1,
				})
				nodes[state].next[ch] = nxt
			}
			state = nxt
		}
		nodes[state].outputs = append(nodes[state].outputs, ruleIdx)
	}

	if len(compiledRules) == 0 {
		return nil, ErrEmptyRules
	}

	// Breadth-first construction of failure links and output suffix links.
	queue := make([]int, 0, len(nodes))
	for _, child := range nodes[0].next {
		nodes[child].fail = 0
		nodes[child].outLink = -1
		queue = append(queue, child)
	}

	for head := 0; head < len(queue); head++ {
		curr := queue[head]
		for ch, child := range nodes[curr].next {
			f := nodes[curr].fail
			for f != 0 {
				if target, ok := nodes[f].next[ch]; ok {
					f = target
					break
				}
				f = nodes[f].fail
			}
			if f == 0 {
				if target, ok := nodes[0].next[ch]; ok && target != child {
					f = target
				}
			}
			nodes[child].fail = f
			if len(nodes[f].outputs) > 0 {
				nodes[child].outLink = f
			} else {
				nodes[child].outLink = nodes[f].outLink
			}
			queue = append(queue, child)
		}
	}

	return &Automaton{
		nodes:    nodes,
		rules:    compiledRules,
		ruleLens: ruleLens,
	}, nil
}

type runeSpan struct {
	startByte int
	endByte   int
}

// Scan executes a single linear pass O(N + M) over text, skipping inter-token whitespace
// and punctuation evasion characters while mapping hits back to exact byte offsets.
func (a *Automaton) Scan(text string) []Match {
	if a == nil || text == "" {
		return []Match{}
	}

	spans := make([]runeSpan, 0, len(text)/2+1)
	matches := make([]Match, 0)
	state := 0

	for byteIdx, r := range text {
		if isIgnorableSeparator(r) {
			continue
		}
		ch := unicode.ToLower(r)
		spans = append(spans, runeSpan{
			startByte: byteIdx,
			endByte:   byteIdx + len(string(r)),
		})
		normPos := len(spans) - 1

		for state != 0 {
			if nxt, ok := a.nodes[state].next[ch]; ok {
				state = nxt
				break
			}
			state = a.nodes[state].fail
		}
		if state == 0 {
			if nxt, ok := a.nodes[0].next[ch]; ok {
				state = nxt
			}
		}

		for hitState := state; hitState > 0; hitState = a.nodes[hitState].outLink {
			for _, ruleIdx := range a.nodes[hitState].outputs {
				pLen := a.ruleLens[ruleIdx]
				firstNormIdx := normPos - pLen + 1
				if firstNormIdx < 0 {
					continue
				}
				rule := a.rules[ruleIdx]
				matches = append(matches, Match{
					RuleID:    rule.ID,
					Phrase:    rule.Phrase,
					Category:  rule.Category,
					Action:    rule.Action,
					Priority:  rule.Priority,
					StartByte: spans[firstNormIdx].startByte,
					EndByte:   spans[normPos].endByte,
				})
			}
			if a.nodes[hitState].outLink <= 0 {
				break
			}
		}
	}

	if len(matches) > 1 {
		sort.SliceStable(matches, func(i, j int) bool {
			if matches[i].StartByte != matches[j].StartByte {
				return matches[i].StartByte < matches[j].StartByte
			}
			if matches[i].Priority != matches[j].Priority {
				return matches[i].Priority > matches[j].Priority
			}
			return (matches[i].EndByte - matches[i].StartByte) > (matches[j].EndByte - matches[j].StartByte)
		})
	}
	return matches
}

// MatchUrgent returns the highest-priority red-line match in text, if any.
func (a *Automaton) MatchUrgent(text string) (Match, bool) {
	hits := a.Scan(text)
	if len(hits) == 0 {
		return Match{}, false
	}
	best := hits[0]
	for _, m := range hits[1:] {
		if m.Priority > best.Priority || (m.Priority == best.Priority && m.StartByte < best.StartByte) {
			best = m
		}
	}
	return best, true
}

func normalizePhrase(phrase string) []rune {
	trimmed := strings.TrimSpace(phrase)
	out := make([]rune, 0, len(trimmed))
	for _, r := range trimmed {
		if isIgnorableSeparator(r) {
			continue
		}
		out = append(out, unicode.ToLower(r))
	}
	return out
}

func isIgnorableSeparator(r rune) bool {
	return unicode.IsSpace(r) || unicode.IsPunct(r) || unicode.IsSymbol(r)
}
