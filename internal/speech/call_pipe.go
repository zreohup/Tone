package speech

import (
	"fmt"
	"sort"
	"strings"
)

const (
	DialectMandarinClear = "mandarin_clear"
	DialectMatch         = "match_dialect"
	DialectEscalateHeavy = "escalate_heavy"

	AmbientNone       = "none"
	AmbientHallSoft   = "hall_soft"
	AmbientOfficeDesk = "office_desk"
	AmbientRoomWarm   = "room_warm"

	IMPolicyOff        = "off"
	IMPolicyUrgentOnly = "urgent_only"
	IMPolicyActionable = "actionable"
	IMPolicyAll        = "all"

	DefaultSeatName    = "值班专员"
	DefaultSeatRole    = "接待专员"
	DefaultAmbientKind = AmbientOfficeDesk
	DefaultAmbientDB   = -40
	DefaultIMPolicy    = IMPolicyActionable

	MinAmbientDB = -56
	MaxAmbientDB = -24

	MandarinMinSpeed = 0.92
	MandarinMaxSpeed = 1.00

	LowConfThreshold         = 0.45
	LowConfMaxTurns          = 2
	DialectUnclearOutcomeTag = "dialect_unclear"
	DialectEscalationClosing = "实在抱歉，这边通话信号有点听不太清，我先帮您把事项登记下来，稍后安排熟悉当地口音的同事给您回电确认，请您保持电话畅通。"
)

// TenantLayer holds L1 organization-wide defaults from tenant and speech_cfg records.
type TenantLayer struct {
	OrgName     string
	BasePrompt  string
	GreetingTpl string
	VoiceID     string
	VoiceMeta   map[string]any
	TTSSpeed    float64
	Hotwords    []string
	AmbientKind string
	AmbientDB   int
	GroupID     string
	IMPolicy    string
	DialectMode string
}

// DeptLayer holds L2 department persona, dialect, acoustic, and escalation settings.
type DeptLayer struct {
	DeptID      string
	DeptName    string
	SeatName    string
	SeatRole    string
	Persona     string
	GreetingTpl string
	DialectMode string
	Hotwords    []string
	VoiceID     string
	VoiceMeta   map[string]any
	AmbientKind string
	AmbientDB   int
	KBID        string
	GroupID     string
	IMPolicy    string
}

// RouteLayer holds L3 route-level overrides bound to a DID or outbound route.
type RouteLayer struct {
	BasePrompt  string
	GreetingTpl string
	VoiceID     string
	VoiceMeta   map[string]any
	KBID        string
	GroupID     string
	DialectMode string
	AmbientKind string
	AmbientDB   int
	IMPolicy    string
}

// CallLayer holds L4 per-call customer profile, brief, entry, and call metadata overrides.
type CallLayer struct {
	Direction    string
	CustomerID   string
	CustomerName string
	Phone        string
	Tags         string
	EntryNote    string
	HistoryBrief string
	CallPurpose  string
	Variables    map[string]string
	EntryVoiceID string
	MetaVoiceID  string
	VoiceMeta    map[string]any
	DialectMode  string
	TTSSpeed     float64
	GreetingTpl  string
	KBID         string
	GroupID      string
	IMPolicy     string
}

// SessionSpecInput supplies the four precedence layers (L1 Tenant -> L2 Dept ->
// L3 Route -> L4 Per-Call) merged by LoadSessionSpec.
type SessionSpecInput struct {
	Tenant TenantLayer
	Dept   DeptLayer
	Route  RouteLayer
	Call   CallLayer
}

// SessionSpec is the immutable per-call cognitive and acoustic specification
// shared identically by full-duplex live drivers and the local cascade driver.
type SessionSpec struct {
	OrgName           string
	DeptID            string
	DeptName          string
	SeatName          string
	SeatRole          string
	Persona           string
	Direction         string
	CustomerID        string
	CustomerName      string
	Phone             string
	Tags              string
	EntryNote         string
	HistoryBrief      string
	CallPurpose       string
	Variables         map[string]string
	KBID              string
	VoiceID           string
	DialectMode       string
	Dialect           string
	ReplyLanguage     string
	TTSSpeed          float64
	EscalateOnLowConf bool
	Hotwords          []string
	AmbientKind       string
	AmbientDB         int
	GroupID           string
	IMPolicy          string
	BasePrompt        string
	GreetingTpl       string
}

// LoadSessionSpec merges L1 Tenant -> L2 Dept -> L3 Route -> L4 Per-Call layers
// into a normalized SessionSpec with resolved dialect mode, TTS speed, hotwords,
// ambient parameters, and escalation policy.
func LoadSessionSpec(in SessionSpecInput) SessionSpec {
	vars := copyStringMap(in.Call.Variables)

	seatName := firstNonEmpty(in.Dept.SeatName, DefaultSeatName)
	seatRole := firstNonEmpty(in.Dept.SeatRole, DefaultSeatRole)

	customerName := CleanCustomerName(in.Call.CustomerName)
	if customerName == "" && vars != nil {
		if v := CleanCustomerName(vars["customer_name"]); v != "" {
			customerName = v
		} else if v := CleanCustomerName(vars["name"]); v != "" {
			customerName = v
		}
	}

	callPurpose := strings.TrimSpace(in.Call.CallPurpose)
	if callPurpose == "" && vars != nil {
		callPurpose = strings.TrimSpace(vars["callback_reason"])
	}

	// VoiceID priority: Call.Meta -> Entry -> Route -> Dept -> SpeechCfg (Tenant).
	voiceID, voiceMeta := resolveVoiceAndMeta(in)

	// DialectMode priority: L4 Call -> L3 Route -> L2 Dept -> L1 Tenant -> default.
	dialectMode := normalizeDialectMode(firstNonEmpty(
		in.Call.DialectMode,
		in.Route.DialectMode,
		in.Dept.DialectMode,
		in.Tenant.DialectMode,
	))

	rawSpeed := in.Tenant.TTSSpeed
	if in.Call.TTSSpeed > 0 {
		rawSpeed = in.Call.TTSSpeed
	}

	var (
		dialect           string
		replyLanguage     string
		ttsSpeed          float64
		escalateOnLowConf bool
	)

	switch dialectMode {
	case DialectMatch:
		dialect, replyLanguage = resolveVoiceDialect(voiceMeta)
		ttsSpeed = clampFloat(rawSpeed, 0.50, 2.00, 1.00)
	case DialectEscalateHeavy:
		replyLanguage = "zh-CN"
		ttsSpeed = clampFloat(rawSpeed, MandarinMinSpeed, MandarinMaxSpeed, MandarinMinSpeed)
		escalateOnLowConf = true
	default:
		dialectMode = DialectMandarinClear
		replyLanguage = "zh-CN"
		ttsSpeed = clampFloat(rawSpeed, MandarinMinSpeed, MandarinMaxSpeed, MandarinMinSpeed)
	}

	ambientKind := normalizeAmbientKind(firstNonEmpty(
		in.Route.AmbientKind,
		in.Dept.AmbientKind,
		in.Tenant.AmbientKind,
	))
	ambientDB := resolveAmbientDB(in.Route.AmbientDB, in.Dept.AmbientDB, in.Tenant.AmbientDB)

	groupID := firstNonEmpty(
		in.Call.GroupID,
		in.Route.GroupID,
		in.Dept.GroupID,
		in.Tenant.GroupID,
	)
	imPolicy := normalizeIMPolicy(firstNonEmpty(
		in.Call.IMPolicy,
		in.Route.IMPolicy,
		in.Dept.IMPolicy,
		in.Tenant.IMPolicy,
	))

	return SessionSpec{
		OrgName:           strings.TrimSpace(in.Tenant.OrgName),
		DeptID:            strings.TrimSpace(in.Dept.DeptID),
		DeptName:          strings.TrimSpace(in.Dept.DeptName),
		SeatName:          seatName,
		SeatRole:          seatRole,
		Persona:           strings.TrimSpace(in.Dept.Persona),
		Direction:         strings.TrimSpace(in.Call.Direction),
		CustomerID:        strings.TrimSpace(in.Call.CustomerID),
		CustomerName:      customerName,
		Phone:             strings.TrimSpace(in.Call.Phone),
		Tags:              strings.TrimSpace(in.Call.Tags),
		EntryNote:         strings.TrimSpace(in.Call.EntryNote),
		HistoryBrief:      strings.TrimSpace(in.Call.HistoryBrief),
		CallPurpose:       callPurpose,
		Variables:         vars,
		KBID:              firstNonEmpty(in.Call.KBID, in.Route.KBID, in.Dept.KBID),
		VoiceID:           voiceID,
		DialectMode:       dialectMode,
		Dialect:           dialect,
		ReplyLanguage:     replyLanguage,
		TTSSpeed:          ttsSpeed,
		EscalateOnLowConf: escalateOnLowConf,
		Hotwords:          mergeHotwords(in.Tenant.Hotwords, in.Dept.Hotwords),
		AmbientKind:       ambientKind,
		AmbientDB:         ambientDB,
		GroupID:           groupID,
		IMPolicy:          imPolicy,
		BasePrompt:        firstNonEmpty(in.Route.BasePrompt, in.Tenant.BasePrompt),
		GreetingTpl:       firstNonEmpty(in.Call.GreetingTpl, in.Route.GreetingTpl, in.Dept.GreetingTpl, in.Tenant.GreetingTpl),
	}
}

// ShouldEscalateDialect reports whether the current session should politely
// close and escalate to human follow-up due to consecutive low-confidence turns.
func ShouldEscalateDialect(spec SessionSpec, lowConfStreak int) bool {
	return spec.EscalateOnLowConf && lowConfStreak >= LowConfMaxTurns
}

// CompileRolePrompt compiles the unified 4-section system prompt shared
// identically by full-duplex live drivers and the local cascade driver:
//  1. 岗位身份与沟通准则 (including anti-interrogation zero-self-disclosure rules)
//  2. 语言与方言应答规则
//  3. 通话对象与历史脉络
//  4. 本通核心目的与核实清单
func CompileRolePrompt(spec SessionSpec) string {
	seatName := sanitizeField(firstNonEmpty(spec.SeatName, DefaultSeatName), 40)
	seatRole := sanitizeField(firstNonEmpty(spec.SeatRole, DefaultSeatRole), 40)
	orgName := sanitizeField(spec.OrgName, 80)
	deptName := sanitizeField(spec.DeptName, 80)
	persona := sanitizeField(spec.Persona, 400)
	basePrompt := sanitizeField(spec.BasePrompt, 400)

	var b strings.Builder

	// Section 1: 岗位身份与沟通准则
	b.WriteString("【岗位身份与沟通准则】\n")
	var idParts []string
	if orgName != "" {
		idParts = append(idParts, "所属机构："+orgName)
	}
	if deptName != "" {
		idParts = append(idParts, "所属部门："+deptName)
	}
	idParts = append(idParts, fmt.Sprintf("当班称呼：%s（%s）", seatName, seatRole))
	b.WriteString(strings.Join(idParts, "；") + "。\n")
	if persona != "" {
		b.WriteString("岗位职责与服务边界：" + persona + "\n")
	}
	if basePrompt != "" {
		b.WriteString("补充业务规范：" + basePrompt + "\n")
	}
	b.WriteString("沟通铁律：全程以真人当班专员口吻自然交流，语气温和简洁、单轮只确认一件事；若对方追问或质疑你的身份，请自然报出所属部门与本人姓名并直接回应对方刚刚提出的业务诉求，严禁自称或承认非人工身份。\n\n")

	// Section 2: 语言与方言应答规则
	b.WriteString("【语言与方言应答规则】\n")
	switch normalizeDialectMode(spec.DialectMode) {
	case DialectMatch:
		if label := formatDialectLabel(spec.Dialect); label != "" {
			b.WriteString(fmt.Sprintf("应答策略：识别对方口语表达，优先使用自然亲切的%s口语简短回复，确保对方听得清楚舒心。\n", label))
		} else {
			b.WriteString("应答策略：贴合对方口语习惯亲切简短回复，吐字清晰、不生硬。\n")
		}
	case DialectEscalateHeavy:
		b.WriteString("应答策略：听懂对方地方口音与口语后，使用语速温和、发音清晰的普通话复述核对；若连续两轮仍因重度口音或线路噪音无法听清关键信息，礼貌致歉并告知已登记事项、稍后安排熟悉当地口音的同事回电，随后自然收口。\n")
	default:
		b.WriteString("应答策略：听懂对方地方口音与口语后，统一使用语速温和、发音清晰的普通话复述核对并简短应答，不生硬模仿方言。\n")
	}
	if len(spec.Hotwords) > 0 {
		cleanHot := make([]string, 0, len(spec.Hotwords))
		for _, w := range spec.Hotwords {
			if cw := sanitizeField(w, 32); cw != "" {
				cleanHot = append(cleanHot, cw)
			}
		}
		if len(cleanHot) > 0 {
			b.WriteString("本地常用词参考：" + truncateRunes(strings.Join(cleanHot, "、"), 200) + "\n")
		}
	}
	b.WriteString("\n")

	// Section 3: 通话对象与历史脉络
	b.WriteString("【通话对象与历史脉络】\n")
	var ctxLines []string
	if dir := formatDirection(spec.Direction); dir != "" {
		ctxLines = append(ctxLines, "通话方向："+dir)
	}
	if cid := sanitizeField(spec.CustomerID, maxContextFieldRunes); cid != "" {
		ctxLines = append(ctxLines, "客户编号："+cid)
	}
	if name := CleanCustomerName(spec.CustomerName); name != "" {
		ctxLines = append(ctxLines, "客户称呼："+name)
	}
	if phone := sanitizeField(spec.Phone, 32); phone != "" {
		ctxLines = append(ctxLines, "联系电话："+phone)
	}
	if tags := sanitizeField(spec.Tags, maxContextFieldRunes); tags != "" {
		ctxLines = append(ctxLines, "客户标签："+tags)
	}
	if note := sanitizeField(spec.EntryNote, maxContextFieldRunes); note != "" {
		ctxLines = append(ctxLines, "客户备注："+note)
	}
	if brief := sanitizeField(spec.HistoryBrief, maxContextFieldRunes); brief != "" {
		ctxLines = append(ctxLines, "历史脉络："+brief)
	}
	if len(ctxLines) == 0 {
		b.WriteString("暂无既有客户档案，请在沟通中礼貌核实对方称呼与具体诉求。\n\n")
	} else {
		b.WriteString(strings.Join(ctxLines, "\n") + "\n\n")
	}

	// Section 4: 本通核心目的与核实清单
	b.WriteString("【本通核心目的与核实清单】\n")
	var goalLines []string
	if purpose := sanitizeField(spec.CallPurpose, maxContextFieldRunes); purpose != "" {
		goalLines = append(goalLines, "核心事由："+purpose)
	}
	if len(spec.Variables) > 0 {
		keys := make([]string, 0, len(spec.Variables))
		for k := range spec.Variables {
			lower := strings.ToLower(strings.TrimSpace(k))
			if lower == "" || lower == "name" || lower == "customer_name" || lower == "phone" || lower == "callback_reason" ||
				lower == "seat_name" || lower == "dept_name" || lower == "org_name" || lower == "seat_role" {
				continue
			}
			keys = append(keys, k)
		}
		sort.Strings(keys)
		var items []string
		for _, k := range keys {
			ck := sanitizeField(k, 40)
			cv := sanitizeField(spec.Variables[k], maxContextFieldRunes)
			if ck != "" && cv != "" {
				items = append(items, ck+"="+cv)
			}
		}
		if len(items) > 0 {
			goalLines = append(goalLines, "待核实信息："+truncateRunes(strings.Join(items, "；"), maxContextFieldRunes))
		}
	}
	if len(goalLines) == 0 {
		b.WriteString("先了解对方来电核心需求，逐项核实关键时间与细节，遇到超权限事项礼貌登记并告知由负责同事跟进。\n")
	} else {
		b.WriteString(strings.Join(goalLines, "\n") + "\n")
	}

	return strings.TrimSpace(b.String())
}

// RenderTurn0Greeting renders the opening greeting using RenderTemplate while
// injecting {{seat_name}}, {{seat_role}}, {{dept_name}}, and {{org_name}} and
// cleanly collapsing empty or temporary customer names.
func RenderTurn0Greeting(tpl string, spec SessionSpec) string {
	templateStr := strings.TrimSpace(tpl)
	if templateStr == "" {
		templateStr = strings.TrimSpace(spec.GreetingTpl)
	}

	seatName := firstNonEmpty(spec.SeatName, DefaultSeatName)
	seatRole := firstNonEmpty(spec.SeatRole, DefaultSeatRole)

	if templateStr == "" {
		var parts []string
		if spec.OrgName != "" {
			parts = append(parts, spec.OrgName)
		}
		if spec.DeptName != "" {
			parts = append(parts, spec.DeptName)
		}
		where := strings.Join(parts, "")
		if where != "" {
			templateStr = "{{name}}您好，这里是" + where + "，我是" + seatName + "，请问有什么可以帮您？"
		} else {
			templateStr = "{{name}}您好，我是" + seatName + "，请问有什么可以帮您？"
		}
	}

	vars := copyStringMap(spec.Variables)
	if vars == nil {
		vars = make(map[string]string, 4)
	}
	vars["seat_name"] = seatName
	vars["seat_role"] = seatRole
	vars["dept_name"] = strings.TrimSpace(spec.DeptName)
	vars["org_name"] = strings.TrimSpace(spec.OrgName)

	cc := CallContext{
		Direction:      spec.Direction,
		CustomerID:     spec.CustomerID,
		CustomerName:   spec.CustomerName,
		Phone:          spec.Phone,
		Tags:           spec.Tags,
		EntryNote:      spec.EntryNote,
		LatestBrief:    spec.HistoryBrief,
		CallbackReason: spec.CallPurpose,
		Variables:      vars,
	}
	return RenderTemplate(templateStr, cc)
}

func resolveVoiceAndMeta(in SessionSpecInput) (string, map[string]any) {
	type candidate struct {
		id   string
		meta map[string]any
	}
	layers := []candidate{
		{id: strings.TrimSpace(in.Call.MetaVoiceID), meta: in.Call.VoiceMeta},
		{id: strings.TrimSpace(in.Call.EntryVoiceID), meta: in.Call.VoiceMeta},
		{id: strings.TrimSpace(in.Route.VoiceID), meta: in.Route.VoiceMeta},
		{id: strings.TrimSpace(in.Dept.VoiceID), meta: in.Dept.VoiceMeta},
		{id: strings.TrimSpace(in.Tenant.VoiceID), meta: in.Tenant.VoiceMeta},
	}

	voiceID := ""
	var chosenMeta map[string]any
	for _, c := range layers {
		if c.id != "" {
			voiceID = c.id
			chosenMeta = c.meta
			break
		}
	}
	if len(chosenMeta) == 0 {
		for _, m := range []map[string]any{in.Call.VoiceMeta, in.Route.VoiceMeta, in.Dept.VoiceMeta, in.Tenant.VoiceMeta} {
			if len(m) > 0 {
				chosenMeta = m
				break
			}
		}
	}
	return voiceID, chosenMeta
}

func resolveVoiceDialect(meta map[string]any) (string, string) {
	if len(meta) == 0 {
		return "", "zh-CN"
	}
	raw, _ := meta["dialect"].(string)
	norm := strings.ToLower(strings.TrimSpace(raw))
	if norm == "" {
		if lang, _ := meta["language"].(string); strings.TrimSpace(lang) != "" {
			return "", strings.TrimSpace(lang)
		}
		return "", "zh-CN"
	}
	switch norm {
	case "cantonese", "yue", "guangdong", "粤语":
		return "cantonese", "yue"
	case "sichuan", "zh-sichuan", "zh-cn-sichuan", "川渝", "四川话":
		return "sichuan", "zh-CN-sichuan"
	case "hokkien", "minnan", "nan", "闽南语":
		return "hokkien", "nan"
	case "wu", "wuu", "shanghainese", "吴语", "上海话":
		return "wu", "wuu"
	case "hakka", "hak", "客家话":
		return "hakka", "hak"
	case "northeast", "dongbei", "东北话":
		return "northeast", "zh-CN-northeast"
	default:
		return norm, norm
	}
}

func formatDialectLabel(dialect string) string {
	switch strings.ToLower(strings.TrimSpace(dialect)) {
	case "cantonese":
		return "粤语"
	case "sichuan":
		return "川渝方言"
	case "hokkien":
		return "闽南语"
	case "wu":
		return "吴语"
	case "hakka":
		return "客家话"
	case "northeast":
		return "东北方言"
	default:
		return sanitizeField(dialect, 24)
	}
}

func normalizeDialectMode(raw string) string {
	switch strings.ToLower(strings.TrimSpace(raw)) {
	case DialectMatch:
		return DialectMatch
	case DialectEscalateHeavy:
		return DialectEscalateHeavy
	default:
		return DialectMandarinClear
	}
}

func normalizeAmbientKind(raw string) string {
	switch strings.ToLower(strings.TrimSpace(raw)) {
	case AmbientNone:
		return AmbientNone
	case AmbientHallSoft:
		return AmbientHallSoft
	case AmbientRoomWarm:
		return AmbientRoomWarm
	case AmbientOfficeDesk:
		return AmbientOfficeDesk
	default:
		return DefaultAmbientKind
	}
}

func resolveAmbientDB(vals ...int) int {
	chosen := DefaultAmbientDB
	for _, v := range vals {
		if v != 0 {
			chosen = v
			break
		}
	}
	if chosen < MinAmbientDB {
		return MinAmbientDB
	}
	if chosen > MaxAmbientDB {
		return MaxAmbientDB
	}
	return chosen
}

func normalizeIMPolicy(raw string) string {
	switch strings.ToLower(strings.TrimSpace(raw)) {
	case IMPolicyOff:
		return IMPolicyOff
	case IMPolicyUrgentOnly:
		return IMPolicyUrgentOnly
	case IMPolicyAll:
		return IMPolicyAll
	case IMPolicyActionable:
		return IMPolicyActionable
	default:
		return DefaultIMPolicy
	}
}

func mergeHotwords(lists ...[]string) []string {
	seen := make(map[string]struct{})
	var out []string
	for _, list := range lists {
		for _, w := range list {
			trimmed := strings.TrimSpace(w)
			if trimmed == "" {
				continue
			}
			key := strings.ToLower(trimmed)
			if _, ok := seen[key]; ok {
				continue
			}
			seen[key] = struct{}{}
			out = append(out, trimmed)
		}
	}
	return out
}

func clampFloat(v, minVal, maxVal, fallback float64) float64 {
	if v <= 0 {
		v = fallback
	}
	if v < minVal {
		return minVal
	}
	if v > maxVal {
		return maxVal
	}
	return v
}

func firstNonEmpty(vals ...string) string {
	for _, v := range vals {
		if trimmed := strings.TrimSpace(v); trimmed != "" {
			return trimmed
		}
	}
	return ""
}

func copyStringMap(in map[string]string) map[string]string {
	if len(in) == 0 {
		return nil
	}
	out := make(map[string]string, len(in))
	for k, v := range in {
		out[k] = v
	}
	return out
}
