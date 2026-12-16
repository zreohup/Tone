package speech

import (
	"regexp"
	"sort"
	"strings"
	"unicode"
)

const (
	maxCustomerNameRunes = 32
	maxContextFieldRunes = 200
	maxContextBlockRunes = 800
)

// CallContext carries per-call customer profile, business purpose, and custom
// variables injected into greetings and conversation system prompts.
type CallContext struct {
	Direction      string
	CustomerID     string
	CustomerName   string
	Phone          string
	Tags           string
	EntryNote      string
	LatestBrief    string
	CallbackReason string
	Variables      map[string]string
}

var (
	reLeadingUnknownGreeting = regexp.MustCompile(`^\s*\{\{\s*(?:name|customer_name)\s*\}\}[\s，,、]*(您好|你好)`)
	reTemplateToken          = regexp.MustCompile(`\{\{\s*([^{}\s]+)\s*\}\}`)
	reAnyTemplateBraces      = regexp.MustCompile(`\{\{[^{}]*\}\}`)
	reMultiSpace             = regexp.MustCompile(`[ \t]{2,}`)
)

// IsTempCustomerName reports whether name is empty, pure phone digits, or an
// auto-generated temporary prefix ("来电客户-" / "外呼客户-").
func IsTempCustomerName(name string) bool {
	s := strings.TrimSpace(name)
	if s == "" {
		return true
	}
	if strings.HasPrefix(s, "来电客户-") || strings.HasPrefix(s, "外呼客户-") ||
		strings.HasPrefix(s, "来电客户－") || strings.HasPrefix(s, "外呼客户－") {
		return true
	}
	hasDigit := false
	for _, r := range s {
		switch {
		case r >= '0' && r <= '9':
			hasDigit = true
		case r == '+' || r == '-' || r == ' ' || r == '(' || r == ')' || r == '－':
			continue
		default:
			return false
		}
	}
	return hasDigit
}

// CleanCustomerName returns an empty string when name is a temporary system
// label or pure digits; otherwise it strips control chars and angle brackets
// and caps the rune length.
func CleanCustomerName(name string) string {
	if IsTempCustomerName(name) {
		return ""
	}
	cleaned := sanitizeField(name, maxCustomerNameRunes)
	if IsTempCustomerName(cleaned) {
		return ""
	}
	return cleaned
}

// RenderTemplate safely substitutes {{name}}, {{customer_name}}, {{phone}},
// {{callback_reason}}, and any {{key}} in cc.Variables. When the customer has
// no real name, leading "{{name}}您好" / "{{customer_name}}，您好" /
// "{{name}}，你好" collapse naturally into "您好" or "你好", and any unreplaced
// double-brace tokens are stripped.
func RenderTemplate(tpl string, cc CallContext) string {
	if tpl == "" {
		return ""
	}
	cleanName := CleanCustomerName(cc.CustomerName)
	if cleanName == "" && cc.Variables != nil {
		if v := CleanCustomerName(cc.Variables["customer_name"]); v != "" {
			cleanName = v
		} else if v := CleanCustomerName(cc.Variables["name"]); v != "" {
			cleanName = v
		}
	}
	phone := sanitizeField(cc.Phone, 32)
	if phone == "" && cc.Variables != nil {
		phone = sanitizeField(cc.Variables["phone"], 32)
	}
	reason := sanitizeField(cc.CallbackReason, maxContextFieldRunes)
	if reason == "" && cc.Variables != nil {
		reason = sanitizeField(cc.Variables["callback_reason"], maxContextFieldRunes)
	}

	out := tpl
	if cleanName == "" {
		out = reLeadingUnknownGreeting.ReplaceAllString(out, "$1")
	}

	out = reTemplateToken.ReplaceAllStringFunc(out, func(match string) string {
		sub := reTemplateToken.FindStringSubmatch(match)
		if len(sub) < 2 {
			return ""
		}
		key := strings.TrimSpace(sub[1])
		switch strings.ToLower(key) {
		case "name", "customer_name":
			return cleanName
		case "phone":
			return phone
		case "callback_reason":
			return reason
		}
		if cc.Variables != nil {
			if v, ok := cc.Variables[key]; ok {
				return sanitizeField(v, maxContextFieldRunes)
			}
			lower := strings.ToLower(key)
			for k, v := range cc.Variables {
				if strings.ToLower(strings.TrimSpace(k)) == lower {
					return sanitizeField(v, maxContextFieldRunes)
				}
			}
		}
		return ""
	})

	out = reAnyTemplateBraces.ReplaceAllString(out, "")
	out = strings.ReplaceAll(out, "，，", "，")
	out = strings.ReplaceAll(out, ",,", ",")
	out = reMultiSpace.ReplaceAllString(out, " ")
	out = strings.TrimLeft(out, " \t，,、")
	return strings.TrimSpace(out)
}

// FormatContextBlock builds a structured Chinese context block for system
// prompt injection. Control characters (\r, \n, \t) and angle brackets (<, >)
// are stripped, every field is capped to 200 runes, and the full block is
// capped to 800 runes to prevent cross-call prompt injection.
func FormatContextBlock(cc CallContext) string {
	var lines []string

	if dir := formatDirection(cc.Direction); dir != "" {
		lines = append(lines, "通话方向："+dir)
	}
	if cid := sanitizeField(cc.CustomerID, maxContextFieldRunes); cid != "" {
		lines = append(lines, "客户编号："+cid)
	}
	if name := CleanCustomerName(cc.CustomerName); name != "" {
		lines = append(lines, "客户称呼："+name)
	}
	if phone := sanitizeField(cc.Phone, maxContextFieldRunes); phone != "" {
		lines = append(lines, "联系电话："+phone)
	}
	if tags := sanitizeField(cc.Tags, maxContextFieldRunes); tags != "" {
		lines = append(lines, "客户标签："+tags)
	}
	reason := sanitizeField(cc.CallbackReason, maxContextFieldRunes)
	if reason == "" && cc.Variables != nil {
		reason = sanitizeField(cc.Variables["callback_reason"], maxContextFieldRunes)
	}
	if reason != "" {
		lines = append(lines, "本次事由："+reason)
	}
	if note := sanitizeField(cc.EntryNote, maxContextFieldRunes); note != "" {
		lines = append(lines, "客户备注："+note)
	}
	if brief := sanitizeField(cc.LatestBrief, maxContextFieldRunes); brief != "" {
		lines = append(lines, "历史跟进："+brief)
	}

	if len(cc.Variables) > 0 {
		keys := make([]string, 0, len(cc.Variables))
		for k := range cc.Variables {
			lower := strings.ToLower(strings.TrimSpace(k))
			if lower == "" || lower == "name" || lower == "customer_name" || lower == "phone" || lower == "callback_reason" {
				continue
			}
			keys = append(keys, k)
		}
		sort.Strings(keys)
		var pairs []string
		for _, k := range keys {
			ck := sanitizeField(k, 40)
			cv := sanitizeField(cc.Variables[k], maxContextFieldRunes)
			if ck != "" && cv != "" {
				pairs = append(pairs, ck+"="+cv)
			}
		}
		if len(pairs) > 0 {
			lines = append(lines, "扩展信息："+truncateRunes(strings.Join(pairs, "；"), maxContextFieldRunes))
		}
	}

	if len(lines) == 0 {
		return ""
	}

	block := "「当通客户与任务背景」\n" + strings.Join(lines, "\n")
	return truncateRunes(block, maxContextBlockRunes)
}

func formatDirection(raw string) string {
	switch strings.ToLower(strings.TrimSpace(raw)) {
	case "":
		return ""
	case "inbound":
		return "呼入"
	case "outbound":
		return "外呼"
	default:
		return sanitizeField(raw, 32)
	}
}

func sanitizeField(s string, maxRunes int) string {
	if s == "" {
		return ""
	}
	var b strings.Builder
	b.Grow(len(s))
	lastSpace := false
	for _, r := range s {
		if r == '<' || r == '>' {
			continue
		}
		if r == '\r' || r == '\n' || r == '\t' || unicode.IsControl(r) {
			if !lastSpace && b.Len() > 0 {
				b.WriteByte(' ')
				lastSpace = true
			}
			continue
		}
		if r == ' ' {
			if lastSpace {
				continue
			}
			lastSpace = true
			b.WriteByte(' ')
			continue
		}
		lastSpace = false
		b.WriteRune(r)
	}
	out := strings.TrimSpace(b.String())
	if maxRunes > 0 {
		out = truncateRunes(out, maxRunes)
	}
	return out
}

func truncateRunes(s string, limit int) string {
	if limit <= 0 {
		return ""
	}
	runes := []rune(s)
	if len(runes) <= limit {
		return s
	}
	return string(runes[:limit])
}
