package speech

import (
	"encoding/json"
	"regexp"
	"strconv"
	"strings"
	"time"
	_ "time/tzdata"
)

const maxCallbackReasonRunes = 120

type quietWindow struct {
	startMin int
	endMin   int
}

func (w quietWindow) contains(minuteOfDay int) bool {
	if w.startMin == w.endMin {
		return false
	}
	if w.startMin < w.endMin {
		return minuteOfDay >= w.startMin && minuteOfDay < w.endMin
	}
	return minuteOfDay >= w.startMin || minuteOfDay < w.endMin
}

var (
	callbackIntentCues = []string{
		"再打",
		"回电",
		"回拨",
		"联系我",
		"再联系",
		"晚点打",
		"晚点联系",
		"稍后打",
		"稍后联系",
		"过会打",
		"过会儿打",
		"回头打",
		"回头联系",
		"改天打",
		"改天联系",
		"在忙",
		"开会",
		"开车",
		"方便接",
		"不方便",
		"打给我",
		"打过来",
		"给我打",
	}

	reRelHalfHour  = regexp.MustCompile(`半个?小时(?:之?后|以后|再)`)
	reRelQuarter   = regexp.MustCompile(`一刻钟(?:之?后|以后|再)`)
	reRelHoursHalf = regexp.MustCompile(`([0-9一二两三四五六七八九十]+)个半小时(?:之?后|以后|再)|([0-9一二两三四五六七八九十]+)小时半(?:之?后|以后|再)`)
	reRelHours     = regexp.MustCompile(`([0-9一二两三四五六七八九十]+)个?小时(?:之?后|以后|再)`)
	reRelMinutes   = regexp.MustCompile(`([0-9一二两三四五六七八九十]+)分钟(?:之?后|以后|再)`)

	reWeekdayAnchor = regexp.MustCompile(`(上|这|本|下)?(?:周|星期|礼拜)([一二三四五六日天])`)
	reClockChinese  = regexp.MustCompile(`([0-9]{1,2}|[零〇一二两三四五六七八九十]{1,3})[点时](?:(半)|(三刻)|(一刻)|([0-9]{1,2}|[零〇一二三四五六七八九十]{1,3})分?)?`)
	reClockColon    = regexp.MustCompile(`\b([0-2]?[0-9])[:：]([0-5][0-9])\b`)
)

// ParseCallbackTime deterministically parses customer right-channel utterances
// for spoken callback requests. It requires BOTH a callback intent cue and a
// time expression so ordinary business dates are never misclassified.
// Results are evaluated in loc (default Asia/Shanghai) and deferred to the
// first compliant 15-minute mark if they fall inside quietHours.
func ParseCallbackTime(now time.Time, loc *time.Location, quietHours []byte, utterances []string) (remindAt time.Time, reason string, matched bool) {
	if len(utterances) == 0 {
		return time.Time{}, "", false
	}
	if loc == nil {
		loc = loadShanghaiLocation()
	}
	if now.IsZero() {
		now = time.Now()
	}
	base := now.In(loc)
	windows := parseQuietWindows(quietHours)

	// Pass 1: single utterance contains both callback intent cue and time expression (latest wins).
	for i := len(utterances) - 1; i >= 0; i-- {
		raw := strings.TrimSpace(utterances[i])
		if raw == "" {
			continue
		}
		norm := normalizeFullWidth(raw)
		if !hasCallbackIntent(norm) {
			continue
		}
		if t, ok := parseSpokenTime(base, loc, norm); ok {
			t = deferOutOfQuiet(t, loc, windows)
			return t, sanitizeField(raw, maxCallbackReasonRunes), true
		}
	}

	// Pass 2: adjacent utterance pair where intent and time span two consecutive turns.
	for i := len(utterances) - 1; i >= 1; i-- {
		prev := strings.TrimSpace(utterances[i-1])
		curr := strings.TrimSpace(utterances[i])
		if prev == "" || curr == "" {
			continue
		}
		combined := prev + "，" + curr
		norm := normalizeFullWidth(combined)
		if !hasCallbackIntent(norm) {
			continue
		}
		if t, ok := parseSpokenTime(base, loc, norm); ok {
			t = deferOutOfQuiet(t, loc, windows)
			return t, sanitizeField(combined, maxCallbackReasonRunes), true
		}
	}

	return time.Time{}, "", false
}

func loadShanghaiLocation() *time.Location {
	loc, err := time.LoadLocation("Asia/Shanghai")
	if err != nil {
		return time.FixedZone("CST", 8*3600)
	}
	return loc
}

func normalizeFullWidth(s string) string {
	var b strings.Builder
	b.Grow(len(s))
	for _, r := range s {
		if r >= '０' && r <= '９' {
			b.WriteRune('0' + (r - '０'))
		} else {
			b.WriteRune(r)
		}
	}
	return b.String()
}

func hasCallbackIntent(s string) bool {
	for _, cue := range callbackIntentCues {
		if strings.Contains(s, cue) {
			return true
		}
	}
	return false
}

func parseSpokenTime(base time.Time, loc *time.Location, s string) (time.Time, bool) {
	// 1. Relative duration expressions take highest precision priority.
	if dur, ok := parseRelativeDuration(s); ok {
		t := base.Add(dur)
		return time.Date(t.Year(), t.Month(), t.Day(), t.Hour(), t.Minute(), 0, 0, loc), true
	}

	// 2. Absolute / anchored day + period + clock time.
	dayOffset, hasDayAnchor, implicitPeriod, pastWeekday := parseDayAnchor(base, s)
	if pastWeekday {
		return time.Time{}, false
	}

	period := parsePeriod(s)
	if period == "" {
		period = implicitPeriod
	}

	hour, minute, hasClock := parseClockTime(s)
	if !hasDayAnchor && period == "" && !hasClock {
		return time.Time{}, false
	}

	if hasClock {
		if period == "evening" && hour == 12 {
			hour = 0
			dayOffset++
		} else {
			hour = adjustHourForPeriod(hour, period)
		}
	} else {
		switch period {
		case "morning":
			hour, minute = 9, 0
		case "midday":
			hour, minute = 12, 0
		case "afternoon":
			hour, minute = 14, 0
		case "evening":
			hour, minute = 19, 0
		default:
			// Bare day anchor like "明天再打给我" defaults to morning 09:00.
			hour, minute = 9, 0
		}
	}

	targetDay := base.AddDate(0, 0, dayOffset)
	candidate := time.Date(targetDay.Year(), targetDay.Month(), targetDay.Day(), hour, minute, 0, 0, loc)

	// Disambiguate bare same-day clock time (e.g. "三点再打" at 10:00 -> 15:00).
	if !hasDayAnchor && period == "" && hasClock && !candidate.After(base) {
		if hour >= 1 && hour <= 11 {
			pm := time.Date(targetDay.Year(), targetDay.Month(), targetDay.Day(), hour+12, minute, 0, 0, loc)
			if pm.After(base) {
				candidate = pm
			}
		}
	}

	// If no explicit future day anchor was given and candidate is still in the past, roll forward.
	if !hasDayAnchor && !candidate.After(base) {
		candidate = candidate.AddDate(0, 0, 1)
	} else if hasDayAnchor && dayOffset == 0 && !candidate.After(base) {
		// Same-day anchor (e.g. weekday matched today) already passed: roll 7d for weekday, or 1d otherwise.
		if reWeekdayAnchor.MatchString(s) {
			candidate = candidate.AddDate(0, 0, 7)
		} else {
			candidate = candidate.AddDate(0, 0, 1)
		}
	}

	return candidate, true
}

func parseRelativeDuration(s string) (time.Duration, bool) {
	if reRelHalfHour.MatchString(s) {
		return 30 * time.Minute, true
	}
	if reRelQuarter.MatchString(s) {
		return 15 * time.Minute, true
	}
	if m := reRelHoursHalf.FindStringSubmatch(s); len(m) >= 3 {
		raw := m[1]
		if raw == "" {
			raw = m[2]
		}
		if n, ok := parseChineseOrArabicInt(raw); ok && n >= 0 && n <= 48 {
			return time.Duration(n)*time.Hour + 30*time.Minute, true
		}
	}
	if m := reRelHours.FindStringSubmatch(s); len(m) >= 2 {
		if n, ok := parseChineseOrArabicInt(m[1]); ok && n > 0 && n <= 72 {
			return time.Duration(n) * time.Hour, true
		}
	}
	if m := reRelMinutes.FindStringSubmatch(s); len(m) >= 2 {
		if n, ok := parseChineseOrArabicInt(m[1]); ok && n > 0 && n <= 24*60 {
			return time.Duration(n) * time.Minute, true
		}
	}
	return 0, false
}

func parseDayAnchor(base time.Time, s string) (offset int, hasAnchor bool, implicitPeriod string, isPast bool) {
	switch {
	case strings.Contains(s, "大后天"):
		return 3, true, "", false
	case strings.Contains(s, "后天") || strings.Contains(s, "后日"):
		return 2, true, "", false
	case strings.Contains(s, "明晚"):
		return 1, true, "evening", false
	case strings.Contains(s, "明早"):
		return 1, true, "morning", false
	case strings.Contains(s, "明天") || strings.Contains(s, "明日"):
		return 1, true, "", false
	case strings.Contains(s, "今晚"):
		return 0, true, "evening", false
	case strings.Contains(s, "今早"):
		return 0, true, "morning", false
	case strings.Contains(s, "今天") || strings.Contains(s, "今日"):
		return 0, true, "", false
	}

	if m := reWeekdayAnchor.FindStringSubmatch(s); len(m) >= 3 {
		prefix := m[1]
		if prefix == "上" {
			return 0, false, "", true
		}
		targetWd, ok := parseChineseWeekday(m[2])
		if !ok {
			return 0, false, "", false
		}
		if prefix == "下" {
			// Days until next week's Monday (ISO week Monday..Sunday) + offset from Monday.
			curISO := isoWeekday(base.Weekday())
			tgtISO := isoWeekday(targetWd)
			daysToNextMon := 8 - curISO
			return daysToNextMon + (tgtISO - 1), true, "", false
		}
		delta := (int(targetWd) - int(base.Weekday()) + 7) % 7
		return delta, true, "", false
	}
	return 0, false, "", false
}

func isoWeekday(w time.Weekday) int {
	if w == time.Sunday {
		return 7
	}
	return int(w)
}

func parseChineseWeekday(s string) (time.Weekday, bool) {
	switch s {
	case "一":
		return time.Monday, true
	case "二":
		return time.Tuesday, true
	case "三":
		return time.Wednesday, true
	case "四":
		return time.Thursday, true
	case "五":
		return time.Friday, true
	case "六":
		return time.Saturday, true
	case "日", "天":
		return time.Sunday, true
	default:
		return 0, false
	}
}

func parsePeriod(s string) string {
	switch {
	case strings.Contains(s, "上午") || strings.Contains(s, "早上") || strings.Contains(s, "早晨") || strings.Contains(s, "明早") || strings.Contains(s, "今早"):
		return "morning"
	case strings.Contains(s, "中午"):
		return "midday"
	case strings.Contains(s, "下午"):
		return "afternoon"
	case strings.Contains(s, "晚上") || strings.Contains(s, "今晚") || strings.Contains(s, "明晚") || strings.Contains(s, "傍晚") || strings.Contains(s, "夜里") || strings.Contains(s, "夜间"):
		return "evening"
	default:
		return ""
	}
}

func parseClockTime(s string) (hour int, minute int, ok bool) {
	if m := reClockChinese.FindStringSubmatch(s); len(m) >= 6 {
		h, hOK := parseChineseOrArabicInt(m[1])
		if hOK && h >= 0 && h <= 24 {
			min := 0
			switch {
			case m[2] == "半":
				min = 30
			case m[3] == "三刻":
				min = 45
			case m[4] == "一刻":
				min = 15
			case m[5] != "":
				if mv, mOK := parseChineseOrArabicInt(m[5]); mOK && mv >= 0 && mv <= 59 {
					min = mv
				}
			}
			if h == 24 {
				h = 0
			}
			return h, min, true
		}
	}
	if m := reClockColon.FindStringSubmatch(s); len(m) >= 3 {
		h, errH := strconv.Atoi(m[1])
		min, errM := strconv.Atoi(m[2])
		if errH == nil && errM == nil && h >= 0 && h <= 23 && min >= 0 && min <= 59 {
			return h, min, true
		}
	}
	return 0, 0, false
}

func adjustHourForPeriod(hour int, period string) int {
	switch period {
	case "afternoon", "evening":
		if hour >= 1 && hour <= 11 {
			return hour + 12
		}
	case "midday":
		if hour >= 1 && hour <= 3 {
			return hour + 12
		}
	}
	return hour
}

func parseChineseOrArabicInt(raw string) (int, bool) {
	s := strings.TrimSpace(raw)
	if s == "" {
		return 0, false
	}
	if n, err := strconv.Atoi(s); err == nil {
		return n, true
	}

	digits := map[rune]int{
		'零': 0, '〇': 0,
		'一': 1, '二': 2, '两': 2,
		'三': 3, '四': 4, '五': 5,
		'六': 6, '七': 7, '八': 8, '九': 9,
	}

	runes := []rune(s)
	if len(runes) == 1 {
		if runes[0] == '十' {
			return 10, true
		}
		if v, ok := digits[runes[0]]; ok {
			return v, true
		}
		return 0, false
	}

	total := 0
	current := 0
	seen := false
	for _, r := range runes {
		if r == '十' {
			if current == 0 {
				current = 1
			}
			total += current * 10
			current = 0
			seen = true
			continue
		}
		v, ok := digits[r]
		if !ok {
			return 0, false
		}
		current = v
		seen = true
	}
	if !seen {
		return 0, false
	}
	return total + current, true
}

func defaultQuietWindows() []quietWindow {
	return []quietWindow{
		{startMin: 21 * 60, endMin: 8*60 + 30}, // 21:00 - 08:30
	}
}

func parseQuietWindows(raw []byte) []quietWindow {
	trimmed := strings.TrimSpace(string(raw))
	if trimmed == "" || trimmed == "null" || trimmed == "[]" || trimmed == "{}" {
		return defaultQuietWindows()
	}

	// 1. Array of range strings: ["21:00-08:30", "12:00-14:00"]
	var strList []string
	if err := json.Unmarshal(raw, &strList); err == nil && len(strList) > 0 {
		out := parseRangeStrings(strList)
		if len(out) > 0 {
			return out
		}
	}

	// 2. Array of range objects: [{"start":"21:00","end":"08:30"}] or [{"start_minute":1260,"end_minute":510}]
	var objList []map[string]any
	if err := json.Unmarshal(raw, &objList); err == nil && len(objList) > 0 {
		out := parseRangeObjects(objList)
		if len(out) > 0 {
			return out
		}
	}

	// 3. Single object: {"start":"21:00","end":"08:30"} or {"windows":[...]} or {"enabled":false}
	var obj map[string]any
	if err := json.Unmarshal(raw, &obj); err == nil && len(obj) > 0 {
		if enabled, ok := obj["enabled"].(bool); ok && !enabled {
			return nil
		}
		if w, ok := parseRangeObject(obj); ok {
			return []quietWindow{w}
		}
		for _, key := range []string{"windows", "ranges", "quiet_hours"} {
			if inner, ok := obj[key]; ok {
				if sub, err := json.Marshal(inner); err == nil {
					if ws := parseQuietWindows(sub); len(ws) > 0 {
						return ws
					}
				}
			}
		}
	}

	return defaultQuietWindows()
}

func parseRangeStrings(list []string) []quietWindow {
	var out []quietWindow
	for _, item := range list {
		s := strings.TrimSpace(item)
		s = strings.NewReplacer("–", "-", "—", "-", "~", "-").Replace(s)
		parts := strings.Split(s, "-")
		if len(parts) != 2 {
			continue
		}
		st, ok1 := parseHHMM(parts[0])
		en, ok2 := parseHHMM(parts[1])
		if ok1 && ok2 && st != en {
			out = append(out, quietWindow{startMin: st, endMin: en})
		}
	}
	return out
}

func parseRangeObjects(list []map[string]any) []quietWindow {
	var out []quietWindow
	for _, item := range list {
		if w, ok := parseRangeObject(item); ok {
			out = append(out, w)
		}
	}
	return out
}

func parseRangeObject(m map[string]any) (quietWindow, bool) {
	if st, ok1 := extractMinute(m, "start_minute", "StartMinute"); ok1 {
		if en, ok2 := extractMinute(m, "end_minute", "EndMinute"); ok2 && st != en {
			return quietWindow{startMin: st, endMin: en}, true
		}
	}
	var startStr, endStr string
	for _, k := range []string{"start", "from", "begin"} {
		if v, ok := m[k].(string); ok && strings.TrimSpace(v) != "" {
			startStr = v
			break
		}
	}
	for _, k := range []string{"end", "to", "until"} {
		if v, ok := m[k].(string); ok && strings.TrimSpace(v) != "" {
			endStr = v
			break
		}
	}
	if startStr != "" && endStr != "" {
		st, ok1 := parseHHMM(startStr)
		en, ok2 := parseHHMM(endStr)
		if ok1 && ok2 && st != en {
			return quietWindow{startMin: st, endMin: en}, true
		}
	}
	return quietWindow{}, false
}

func extractMinute(m map[string]any, keys ...string) (int, bool) {
	for _, k := range keys {
		if raw, ok := m[k]; ok {
			if f, ok := raw.(float64); ok {
				v := int(f)
				if v >= 0 && v <= 1440 {
					return v, true
				}
			}
		}
	}
	return 0, false
}

func parseHHMM(raw string) (int, bool) {
	s := strings.TrimSpace(raw)
	s = strings.ReplaceAll(s, "：", ":")
	parts := strings.Split(s, ":")
	if len(parts) != 2 {
		return 0, false
	}
	h, err1 := strconv.Atoi(strings.TrimSpace(parts[0]))
	m, err2 := strconv.Atoi(strings.TrimSpace(parts[1]))
	if err1 != nil || err2 != nil || h < 0 || h > 24 || m < 0 || m > 59 {
		return 0, false
	}
	if h == 24 && m > 0 {
		return 0, false
	}
	return h*60 + m, true
}

func deferOutOfQuiet(t time.Time, loc *time.Location, windows []quietWindow) time.Time {
	if len(windows) == 0 {
		return t.In(loc)
	}
	cur := t.In(loc)
	maxSteps := len(windows)*2 + 4
	for step := 0; step < maxSteps; step++ {
		mod := cur.Hour()*60 + cur.Minute()
		shifted := false
		for _, w := range windows {
			if !w.contains(mod) {
				continue
			}
			dayShift := 0
			if w.startMin > w.endMin && mod >= w.startMin {
				dayShift = 1
			}
			endHour := w.endMin / 60
			endMin := w.endMin % 60
			next := cur.AddDate(0, 0, dayShift)
			cur = time.Date(next.Year(), next.Month(), next.Day(), endHour, endMin, 0, 0, loc)
			cur = ceilQuarterHour(cur)
			shifted = true
			break
		}
		if !shifted {
			break
		}
	}
	return cur
}

func ceilQuarterHour(t time.Time) time.Time {
	if t.Minute()%15 == 0 && t.Second() == 0 && t.Nanosecond() == 0 {
		return t
	}
	rem := 15 - (t.Minute() % 15)
	if t.Minute()%15 == 0 {
		rem = 15
	}
	base := time.Date(t.Year(), t.Month(), t.Day(), t.Hour(), t.Minute(), 0, 0, t.Location())
	return base.Add(time.Duration(rem) * time.Minute)
}
