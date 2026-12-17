package speech

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"
)

const (
	maxCandidateTags = 2
	minCandidateRune = 2
	maxCandidateRune = 10
	maxTagQuoteRunes = 160
	maxTagReasonRune = 80
)

var tagExtractLLMTimeout = 3 * time.Second

// TagDefSpec describes an active tag definition available for post-call matching.
type TagDefSpec struct {
	Name       string
	GroupCode  string
	Exclusive  bool
	Criteria   string
	Kind       string
	AutoOptOut bool
	EscalateIM bool
}

// TagUtterance represents one transcript turn with its channel (1 = customer).
type TagUtterance struct {
	Seq     int
	Channel int
	Text    string
}

// TagMatch represents a matched preset tag or an extracted candidate tag.
type TagMatch struct {
	Name         string
	Candidate    bool
	UtteranceSeq int
	Quote        string
	Reason       string
}

// TagExtractInput provides transcript turns, call metadata, and tag definitions.
type TagExtractInput struct {
	Utterances  []TagUtterance
	Direction   string
	DurationSec int
	Resolution  string
	CurrentTags []string
	LockedTags  []string
	Defs        []TagDefSpec
	LLMFunc     func(ctx context.Context, systemPrompt, userPrompt string) (string, error)
}

// TagExtractOutput holds verified preset matches and sanitized candidate tags.
type TagExtractOutput struct {
	Matched    []TagMatch
	Candidates []TagMatch
	UsedLLM    bool
}

// SignalTagInput captures deterministic telephony reachability signals.
type SignalTagInput struct {
	Answered           bool
	AttemptNo          int
	RetriesExhausted   bool
	DurationSec        int
	CustomerUtterances int
	OptOutSpoken       bool
}

type llmTagPayload struct {
	Matched    []llmTagItem `json:"matched"`
	Candidates []llmTagItem `json:"candidates"`
}

type llmTagItem struct {
	Name         string `json:"name"`
	UtteranceSeq int    `json:"utterance_seq"`
	Reason       string `json:"reason"`
}

type llmCallResult struct {
	raw string
	err error
}

var (
	builtinTagCues = map[string][]string{
		"高意向": {
			"很有兴趣", "感兴趣", "马上办", "今天就办", "现在就办",
			"可以签约", "准备签约", "发个合同", "把合同发", "怎么付款",
			"怎么缴费", "预约一下", "帮我预约", "尽快安排", "安排一下",
			"需要办理", "我要办", "我想办",
		},
		"考虑中": {
			"考虑一下", "考虑考虑", "再想想", "回头再说", "商量一下",
			"对比一下", "再看看", "过两天再说", "晚点答复", "先了解一下",
		},
		"暂不需要": {
			"暂不需要", "暂时不需要", "暂时不用", "不需要了", "不需要",
			"不用了", "不考虑", "没兴趣", "不感兴趣", "不用考虑",
			"先不用", "目前不需要",
		},
		"要求免打扰": {
			"不要再打", "别再打", "不要打了", "别打了", "免打扰",
			"退订", "拉黑", "不要联系", "别联系", "别给我打",
		},
		"需人工回电": {
			"人工回电", "转人工", "找人工", "专员回电", "回个电话",
			"给我回电", "晚点再打", "稍后回电",
		},
	}

	doubleNegationPrefixes = []string{
		"并不是", "倒不是", "也不是", "绝不是", "可不是", "才不是",
		"没有说", "不代表", "不等于", "不是", "并非", "没说", "未说",
	}

	positiveNegationPrefixes = []string{
		"不太", "并不", "不是", "并非", "没有", "无需", "不要", "不", "没", "别", "未",
	}

	negativeCueStarts = []string{
		"暂时不", "暂不", "不要", "不用", "不", "没", "无", "非", "别", "拒",
	}

	candidateBannedSubstrings = []string{
		"ai", "bot", "llm", "gpt",
		"机器人", "智能助理", "智能客服", "人工智能", "语音助手", "大模型",
		"来电客户", "外呼客户",
	}

	honorificSuffixes = []string{
		"先生", "女士", "小姐",
	}
)

// ExtractCallTags extracts customer tags from right-channel (Channel == 1)
// utterances using a 3-second bounded LLM JSON pass with deterministic
// criteria and Chinese cue fallback.
func ExtractCallTags(ctx context.Context, in TagExtractInput) TagExtractOutput {
	validRightSeq := make(map[int]string)
	rightTurns := make([]TagUtterance, 0, len(in.Utterances))
	for _, u := range in.Utterances {
		if u.Channel != 1 {
			continue
		}
		text := strings.TrimSpace(u.Text)
		if text == "" {
			continue
		}
		validRightSeq[u.Seq] = text
		rightTurns = append(rightTurns, TagUtterance{
			Seq:     u.Seq,
			Channel: 1,
			Text:    text,
		})
	}
	if len(validRightSeq) == 0 {
		return TagExtractOutput{}
	}

	defByName := make(map[string]TagDefSpec, len(in.Defs))
	existingLower := make(map[string]struct{}, len(in.Defs))
	for _, d := range in.Defs {
		name := strings.TrimSpace(d.Name)
		if name == "" {
			continue
		}
		d.Name = name
		defByName[name] = d
		existingLower[strings.ToLower(name)] = struct{}{}
	}

	if in.LLMFunc != nil {
		if out, ok := runLLMTagExtraction(ctx, in, rightTurns, validRightSeq, defByName, existingLower); ok {
			return out
		}
	}

	return runDeterministicTagFallback(in.Defs, rightTurns)
}

// ExtractSignalTags derives deterministic reachability and opt-out tags
// directly from call outcome signals without invoking an LLM.
func ExtractSignalTags(in SignalTagInput) []TagMatch {
	var out []TagMatch
	if !in.Answered {
		switch {
		case in.RetriesExhausted:
			out = append(out, TagMatch{
				Name:   "重拨耗尽",
				Reason: "外呼重试次数已耗尽",
			})
		case in.AttemptNo >= 2:
			out = append(out, TagMatch{
				Name:   "连续未接",
				Reason: "连续多次外呼未接通",
			})
		default:
			out = append(out, TagMatch{
				Name:   "未接通",
				Reason: "外呼未能接通",
			})
		}
	} else {
		if in.DurationSec < 4 && in.CustomerUtterances == 0 {
			out = append(out, TagMatch{
				Name:   "接通秒挂",
				Reason: "接通不足4秒且客户未发言",
			})
		} else {
			out = append(out, TagMatch{
				Name:   "已接通",
				Reason: "通话已正常接通",
			})
		}
	}
	if in.OptOutSpoken {
		out = append(out, TagMatch{
			Name:   "要求免打扰",
			Reason: "客户通话中明确要求免打扰",
		})
	}
	return out
}

func runLLMTagExtraction(
	ctx context.Context,
	in TagExtractInput,
	rightTurns []TagUtterance,
	validRightSeq map[int]string,
	defByName map[string]TagDefSpec,
	existingLower map[string]struct{},
) (TagExtractOutput, bool) {
	if ctx == nil {
		ctx = context.Background()
	}
	timeout := tagExtractLLMTimeout
	if timeout <= 0 {
		timeout = 3 * time.Second
	}
	llmCtx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()

	sysPrompt, userPrompt := buildTagExtractPrompts(in, rightTurns)
	ch := make(chan llmCallResult, 1)
	go func() {
		raw, err := in.LLMFunc(llmCtx, sysPrompt, userPrompt)
		ch <- llmCallResult{raw: raw, err: err}
	}()

	var res llmCallResult
	select {
	case <-llmCtx.Done():
		return TagExtractOutput{}, false
	case res = <-ch:
		if res.err != nil {
			return TagExtractOutput{}, false
		}
	}

	jsonBody := extractJSONObject(res.raw)
	if jsonBody == "" {
		return TagExtractOutput{}, false
	}

	var payload llmTagPayload
	if err := json.Unmarshal([]byte(jsonBody), &payload); err != nil {
		return TagExtractOutput{}, false
	}

	out := TagExtractOutput{UsedLLM: true}
	seenMatched := make(map[string]struct{}, len(payload.Matched))
	for _, item := range payload.Matched {
		name := strings.TrimSpace(item.Name)
		if name == "" {
			continue
		}
		if _, ok := defByName[name]; !ok {
			continue
		}
		quote, ok := validRightSeq[item.UtteranceSeq]
		if !ok {
			continue
		}
		if _, dup := seenMatched[name]; dup {
			continue
		}
		seenMatched[name] = struct{}{}
		out.Matched = append(out.Matched, TagMatch{
			Name:         name,
			Candidate:    false,
			UtteranceSeq: item.UtteranceSeq,
			Quote:        sanitizeField(quote, maxTagQuoteRunes),
			Reason:       sanitizeField(item.Reason, maxTagReasonRune),
		})
	}

	seenCand := make(map[string]struct{}, maxCandidateTags)
	for _, item := range payload.Candidates {
		if len(out.Candidates) >= maxCandidateTags {
			break
		}
		quote, ok := validRightSeq[item.UtteranceSeq]
		if !ok {
			continue
		}
		cleanName, ok := sanitizeCandidateTag(item.Name)
		if !ok {
			continue
		}
		lower := strings.ToLower(cleanName)
		if _, exists := existingLower[lower]; exists {
			continue
		}
		if _, dup := seenCand[lower]; dup {
			continue
		}
		seenCand[lower] = struct{}{}
		out.Candidates = append(out.Candidates, TagMatch{
			Name:         cleanName,
			Candidate:    true,
			UtteranceSeq: item.UtteranceSeq,
			Quote:        sanitizeField(quote, maxTagQuoteRunes),
			Reason:       sanitizeField(item.Reason, maxTagReasonRune),
		})
	}

	return out, true
}

func buildTagExtractPrompts(in TagExtractInput, rightTurns []TagUtterance) (string, string) {
	sysPrompt := strings.Join([]string{
		"你是企业通话客户标签提取器。仅根据客户右声道原话，从预设标签中选择命中项，并最多提炼2个库外高价值中文业务特征词作为候选新标签。",
		"严格要求：",
		"1. matched 中的 name 必须与给定预设标签名完全一致。",
		"2. 每条 matched 和 candidates 的 utterance_seq 必须是输入中真实存在的 seq 整数，禁止编造序号。",
		"3. candidates 最多2个，每个为2到10字的精炼中文或字母数字词，禁止包含标点符号、空格、手机号、人名或机器人等系统术语，且不得与预设标签重名。",
		"4. 仅输出合法 JSON 对象，格式：{\"matched\":[{\"name\":\"...\",\"utterance_seq\":1,\"reason\":\"...\"}],\"candidates\":[{\"name\":\"...\",\"utterance_seq\":1,\"reason\":\"...\"}]}。",
	}, "\n")

	var b strings.Builder
	b.WriteString("通话信息：")
	fmt.Fprintf(&b, "方向=%s，时长=%d秒，结局=%s\n",
		sanitizeField(in.Direction, 24),
		in.DurationSec,
		sanitizeField(in.Resolution, 40),
	)
	if len(in.CurrentTags) > 0 {
		b.WriteString("客户已有标签：")
		b.WriteString(sanitizeField(strings.Join(in.CurrentTags, "、"), 200))
		b.WriteByte('\n')
	}
	if len(in.LockedTags) > 0 {
		b.WriteString("人工锁定标签：")
		b.WriteString(sanitizeField(strings.Join(in.LockedTags, "、"), 200))
		b.WriteByte('\n')
	}
	if len(in.Defs) > 0 {
		b.WriteString("预设标签字典：\n")
		for _, d := range in.Defs {
			name := sanitizeField(d.Name, 32)
			if name == "" {
				continue
			}
			b.WriteString("- ")
			b.WriteString(name)
			if d.GroupCode != "" {
				b.WriteString(" [组:")
				b.WriteString(sanitizeField(d.GroupCode, 24))
				if d.Exclusive {
					b.WriteString("/互斥")
				}
				b.WriteByte(']')
			}
			if crit := sanitizeField(d.Criteria, 120); crit != "" {
				b.WriteString(" 口径：")
				b.WriteString(crit)
			}
			b.WriteByte('\n')
		}
	}
	b.WriteString("客户右声道原话：\n")
	for _, u := range rightTurns {
		fmt.Fprintf(&b, "[seq=%d] %s\n", u.Seq, sanitizeField(u.Text, maxTagQuoteRunes))
	}
	return sysPrompt, b.String()
}

func extractJSONObject(raw string) string {
	s := strings.TrimSpace(raw)
	if s == "" {
		return ""
	}
	if strings.HasPrefix(s, "```") {
		if nl := strings.IndexByte(s, '\n'); nl >= 0 {
			s = s[nl+1:]
		}
		if end := strings.LastIndex(s, "```"); end >= 0 {
			s = s[:end]
		}
		s = strings.TrimSpace(s)
	}
	start := strings.IndexByte(s, '{')
	end := strings.LastIndexByte(s, '}')
	if start < 0 || end <= start {
		return ""
	}
	return s[start : end+1]
}

func sanitizeCandidateTag(raw string) (string, bool) {
	s := strings.TrimSpace(raw)
	if s == "" {
		return "", false
	}
	n := utf8.RuneCountInString(s)
	if n < minCandidateRune || n > maxCandidateRune {
		return "", false
	}

	digits := 0
	maxConsecDigits := 0
	curDigits := 0
	for _, r := range s {
		switch {
		case unicode.Is(unicode.Han, r):
			curDigits = 0
		case (r >= 'a' && r <= 'z') || (r >= 'A' && r <= 'Z'):
			curDigits = 0
		case r >= '0' && r <= '9':
			digits++
			curDigits++
			if curDigits > maxConsecDigits {
				maxConsecDigits = curDigits
			}
		default:
			return "", false
		}
	}

	if digits == n || digits >= 7 || maxConsecDigits >= 6 {
		return "", false
	}

	lower := strings.ToLower(s)
	for _, banned := range candidateBannedSubstrings {
		if strings.Contains(lower, banned) {
			return "", false
		}
	}
	for _, suffix := range honorificSuffixes {
		if strings.HasSuffix(s, suffix) && n <= 4 {
			return "", false
		}
	}

	return s, true
}

func runDeterministicTagFallback(defs []TagDefSpec, rightTurns []TagUtterance) TagExtractOutput {
	out := TagExtractOutput{UsedLLM: false}
	seen := make(map[string]struct{}, len(defs))
	for _, d := range defs {
		name := strings.TrimSpace(d.Name)
		if name == "" {
			continue
		}
		if d.Kind != "" && d.Kind != "preset" {
			continue
		}
		if _, dup := seen[name]; dup {
			continue
		}

		cues := collectDefCues(d)
		if len(cues) == 0 {
			continue
		}

		if match, ok := matchCuesAgainstTurns(name, cues, rightTurns); ok {
			seen[name] = struct{}{}
			out.Matched = append(out.Matched, match)
		}
	}
	return out
}

func collectDefCues(d TagDefSpec) []string {
	var cues []string
	seen := make(map[string]struct{})
	add := func(raw string) {
		c := strings.TrimSpace(raw)
		if utf8.RuneCountInString(c) < 2 {
			return
		}
		key := strings.ToLower(c)
		if _, dup := seen[key]; dup {
			return
		}
		seen[key] = struct{}{}
		cues = append(cues, c)
	}

	if d.Criteria != "" {
		parts := strings.FieldsFunc(d.Criteria, func(r rune) bool {
			switch r {
			case '；', ';', '，', ',', '、', '|', '\n', '\r':
				return true
			default:
				return false
			}
		})
		for _, p := range parts {
			add(p)
		}
	}

	if builtin, ok := builtinTagCues[d.Name]; ok {
		for _, c := range builtin {
			add(c)
		}
	}
	if d.AutoOptOut {
		for _, c := range builtinTagCues["要求免打扰"] {
			add(c)
		}
	}
	add(d.Name)
	return cues
}

func matchCuesAgainstTurns(tagName string, cues []string, rightTurns []TagUtterance) (TagMatch, bool) {
	for _, turn := range rightTurns {
		norm := normalizeFullWidth(turn.Text)
		lowerNorm := strings.ToLower(norm)
		for _, cue := range cues {
			normCue := strings.ToLower(normalizeFullWidth(cue))
			if matchCueWithoutNegation(lowerNorm, normCue) {
				return TagMatch{
					Name:         tagName,
					Candidate:    false,
					UtteranceSeq: turn.Seq,
					Quote:        sanitizeField(turn.Text, maxTagQuoteRunes),
					Reason:       sanitizeField("命中口径："+cue, maxTagReasonRune),
				}, true
			}
		}
	}
	return TagMatch{}, false
}

func matchCueWithoutNegation(text, cue string) bool {
	if cue == "" || text == "" {
		return false
	}
	isNegCue := hasNegativeCueStart(cue)
	offset := 0
	for offset < len(text) {
		idx := strings.Index(text[offset:], cue)
		if idx < 0 {
			return false
		}
		absIdx := offset + idx
		prefix := text[:absIdx]
		if !isNegatedPrefix(prefix, isNegCue) {
			return true
		}
		offset = absIdx + len(cue)
	}
	return false
}

func hasNegativeCueStart(cue string) bool {
	for _, p := range negativeCueStarts {
		if strings.HasPrefix(cue, p) {
			return true
		}
	}
	return false
}

func isNegatedPrefix(prefix string, isNegCue bool) bool {
	trimmed := strings.TrimRight(prefix, " \t，,、")
	if trimmed == "" {
		return false
	}
	if isNegCue {
		for _, neg := range doubleNegationPrefixes {
			if strings.HasSuffix(trimmed, neg) {
				return true
			}
		}
		return false
	}
	for _, neg := range positiveNegationPrefixes {
		if strings.HasSuffix(trimmed, neg) {
			return true
		}
	}
	return false
}
