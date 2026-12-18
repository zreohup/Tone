package speech

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/binary"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"strings"
	"time"
)

const (
	cloudEngineBailian = "bailian_cloud"
	cloudEngineDoubao  = "doubao_cloud"
	cloudEngineMOSS    = "moss_cloud"
	EngineMiniMaxCloud = "minimax_cloud"

	defaultBailianCustomURL  = "https://dashscope.aliyuncs.com/api/v1/services/audio/tts/customization"
	defaultBailianPreviewURL = "https://dashscope.aliyuncs.com/api/v1/services/aigc/multimodal-generation/generation"
	defaultDoubaoDesignURL   = "https://openspeech.bytedance.com/api/v3/tts/voice_design"
	defaultDoubaoPreviewURL  = "https://openspeech.bytedance.com/api/v3/tts/unidirectional"
	defaultMOSSHTTPBase      = "https://api.mosi.cn"
	defaultMiniMaxBaseURL    = "https://api.minimax.chat"

	defaultBailianTargetModel = "cosyvoice-v3.5-plus"
	defaultBailianPreviewMod  = "cosyvoice-v2"
	defaultDoubaoResourceID   = "volc.service_type.10029"
	defaultDoubaoTargetModel  = "seed-tts-2.0"
	defaultMOSSDesignModel    = "moss-voice-design-2.0"
	defaultMOSSPreviewModel   = "moss-tts-realtime"
	defaultMiniMaxModel       = "speech-2.8-hd"
	defaultMiniMaxSampleRate  = 32000

	defaultCloudVoiceTimeout = 30 * time.Second
	defaultCloudSampleRate   = 24000
	maxCloudResponseBytes    = 16 << 20
	defaultCloudPreviewText  = "您好，请问有什么可以帮您？"
)

// ErrCloudBlockedOnPrem is returned before any network I/O when running in onprem mode.
var ErrCloudBlockedOnPrem = errors.New("speech: cloud voice operations blocked in onprem edition")

// CloudVoiceCred holds ephemeral credentials and endpoint overrides for commercial cloud voice APIs.
type CloudVoiceCred struct {
	BaseURL     string
	APIKey      string
	AppID       string
	AccessKey   string
	ResourceID  string
	TargetModel string
	Extra       map[string]string
}

// CloudDesignRequest describes a natural-language cloud voice design invocation.
type CloudDesignRequest struct {
	VoicePrompt   string
	PreviewText   string
	Prefix        string
	Lang          string
	LanguageHints []string
	TargetModel   string
	Candidates    int
}

// CloudVoiceClient manages catalog listing, natural-language design, registration,
// and preview synthesis for Bailian, Doubao, and MOSS Cloud with strict onprem air-gap enforcement.
type CloudVoiceClient struct {
	edition    string
	httpClient *http.Client
}

// NewCloudVoiceClient constructs a CloudVoiceClient bound to the active edition ("onprem" or "cloud").
func NewCloudVoiceClient(edition string, httpClient *http.Client) *CloudVoiceClient {
	if httpClient == nil {
		httpClient = &http.Client{Timeout: defaultCloudVoiceTimeout}
	}
	return &CloudVoiceClient{
		edition:    strings.ToLower(strings.TrimSpace(edition)),
		httpClient: httpClient,
	}
}

func (c *CloudVoiceClient) isOnPrem() bool {
	if c != nil && strings.EqualFold(strings.TrimSpace(c.edition), "onprem") {
		return true
	}
	return strings.EqualFold(strings.TrimSpace(os.Getenv("TONE_NET_MODE")), "onprem")
}

// BailianBuiltinVoices returns the 9 official Bailian cloud preset voices.
func BailianBuiltinVoices() []VoiceCatalogItem {
	return []VoiceCatalogItem{
		{
			CatalogKey:  cloudEngineBailian + ":longxiaochun_v2",
			EngineKind:  cloudEngineBailian,
			SpeakerRef:  "longxiaochun_v2",
			Name:        "龙小淳 · 知性温和女声",
			Gender:      "female",
			Lang:        "zh-CN",
			Tags:        []string{"客服", "知性", "温和"},
			SampleText:  "您好，这里是智能语音服务坐席，请问有什么可以帮您？",
			TargetModel: defaultBailianPreviewMod,
		},
		{
			CatalogKey:  cloudEngineBailian + ":longwan_v2",
			EngineKind:  cloudEngineBailian,
			SpeakerRef:  "longwan_v2",
			Name:        "龙婉 · 端庄标准女声",
			Gender:      "female",
			Lang:        "zh-CN",
			Tags:        []string{"政务", "标准", "端庄"},
			SampleText:  "您好，您的业务申请已受理，稍后将为您同步办理进度。",
			TargetModel: defaultBailianPreviewMod,
		},
		{
			CatalogKey:  cloudEngineBailian + ":longcheng_v2",
			EngineKind:  cloudEngineBailian,
			SpeakerRef:  "longcheng_v2",
			Name:        "龙橙 · 活力阳光男声",
			Gender:      "male",
			Lang:        "zh-CN",
			Tags:        []string{"通知", "活力", "年轻"},
			SampleText:  "您好，提醒您明天上午十点有一场预约确认，请合理安排时间。",
			TargetModel: defaultBailianPreviewMod,
		},
		{
			CatalogKey:  cloudEngineBailian + ":longhua_v2",
			EngineKind:  cloudEngineBailian,
			SpeakerRef:  "longhua_v2",
			Name:        "龙华 · 活泼明快女声",
			Gender:      "female",
			Lang:        "zh-CN",
			Tags:        []string{"明快", "活泼", "回访"},
			SampleText:  "您好，感谢您使用我们的服务，本次来电想听听您的使用体验。",
			TargetModel: defaultBailianPreviewMod,
		},
		{
			CatalogKey:  cloudEngineBailian + ":longshu_v2",
			EngineKind:  cloudEngineBailian,
			SpeakerRef:  "longshu_v2",
			Name:        "龙书 · 沉稳播报男声",
			Gender:      "male",
			Lang:        "zh-CN",
			Tags:        []string{"沉稳", "播报", "专业"},
			SampleText:  "您好，现为您播报最新服务公告与办理须知，请留意关键信息。",
			TargetModel: defaultBailianPreviewMod,
		},
		{
			CatalogKey:  cloudEngineBailian + ":Cherry",
			EngineKind:  cloudEngineBailian,
			SpeakerRef:  "Cherry",
			Name:        "Cherry · 亲和自然女声",
			Gender:      "female",
			Lang:        "zh-CN",
			Tags:        []string{"亲和", "自然", "双语"},
			SampleText:  "您好，很高兴为您服务，有任何问题都可以随时告诉我。",
			TargetModel: "qwen-tts-realtime",
		},
		{
			CatalogKey:  cloudEngineBailian + ":Serena",
			EngineKind:  cloudEngineBailian,
			SpeakerRef:  "Serena",
			Name:        "Serena · 温润安抚女声",
			Gender:      "female",
			Lang:        "zh-CN",
			Tags:        []string{"温润", "安抚", "客服"},
			SampleText:  "请您别着急，我马上为您核实详情并妥善处理。",
			TargetModel: "qwen-tts-realtime",
		},
		{
			CatalogKey:  cloudEngineBailian + ":Ethan",
			EngineKind:  cloudEngineBailian,
			SpeakerRef:  "Ethan",
			Name:        "Ethan · 干练商务男声",
			Gender:      "male",
			Lang:        "zh-CN",
			Tags:        []string{"商务", "干练", "双语"},
			SampleText:  "您好，这里是企业服务专席，现在为您确认本次预约安排。",
			TargetModel: "qwen-tts-realtime",
		},
		{
			CatalogKey:  cloudEngineBailian + ":Chelsie",
			EngineKind:  cloudEngineBailian,
			SpeakerRef:  "Chelsie",
			Name:        "Chelsie · 清亮甜美女声",
			Gender:      "female",
			Lang:        "zh-CN",
			Tags:        []string{"清亮", "甜美", "双语"},
			SampleText:  "您好，欢迎致电智能助手，请问需要查询哪项服务？",
			TargetModel: "qwen-tts-realtime",
		},
	}
}

// DoubaoBuiltinVoices returns curated Doubao Seed-TTS and Realtime preset voices.
func DoubaoBuiltinVoices() []VoiceCatalogItem {
	return []VoiceCatalogItem{
		{
			CatalogKey:  cloudEngineDoubao + ":zh_female_shuangkuaisisi_moon_bigtts",
			EngineKind:  cloudEngineDoubao,
			SpeakerRef:  "zh_female_shuangkuaisisi_moon_bigtts",
			Name:        "爽快思思 · 客服女声",
			Gender:      "female",
			Lang:        "zh-CN",
			Tags:        []string{"客服", "清晰", "明快"},
			SampleText:  "您好，这里是客户服务中心，请问有什么可以帮您？",
			TargetModel: defaultDoubaoTargetModel,
		},
		{
			CatalogKey:  cloudEngineDoubao + ":zh_female_tianmeixiaoyuan_moon_bigtts",
			EngineKind:  cloudEngineDoubao,
			SpeakerRef:  "zh_female_tianmeixiaoyuan_moon_bigtts",
			Name:        "甜美小源 · 温暖女声",
			Gender:      "female",
			Lang:        "zh-CN",
			Tags:        []string{"温暖", "亲和", "回访"},
			SampleText:  "您好，感谢您的信任与支持，祝您今天心情愉快。",
			TargetModel: defaultDoubaoTargetModel,
		},
		{
			CatalogKey:  cloudEngineDoubao + ":zh_male_wennuanahu_moon_bigtts",
			EngineKind:  cloudEngineDoubao,
			SpeakerRef:  "zh_male_wennuanahu_moon_bigtts",
			Name:        "温暖阿虎 · 沉稳男声",
			Gender:      "male",
			Lang:        "zh-CN",
			Tags:        []string{"沉稳", "可靠", "政务"},
			SampleText:  "您好，您的事项我们已登记在案，将按流程尽快为您办结。",
			TargetModel: defaultDoubaoTargetModel,
		},
		{
			CatalogKey:  cloudEngineDoubao + ":zh_male_shaonianzixin_moon_bigtts",
			EngineKind:  cloudEngineDoubao,
			SpeakerRef:  "zh_male_shaonianzixin_moon_bigtts",
			Name:        "少年梓辛 · 青年男声",
			Gender:      "male",
			Lang:        "zh-CN",
			Tags:        []string{"年轻", "活力", "通知"},
			SampleText:  "您好，来电确认您预约的服务时间，如需改期请直接告知我。",
			TargetModel: defaultDoubaoTargetModel,
		},
		{
			CatalogKey:  cloudEngineDoubao + ":zh_female_daimengchuanmei_moon_bigtts",
			EngineKind:  cloudEngineDoubao,
			SpeakerRef:  "zh_female_daimengchuanmei_moon_bigtts",
			Name:        "呆萌川妹 · 四川方言女声",
			Gender:      "female",
			Lang:        "zh-CN",
			Tags:        []string{"四川话", "方言", "亲切"},
			SampleText:  "你好呀，请问今天有啥子事情需要我帮你安排嘛？",
			TargetModel: defaultDoubaoTargetModel,
		},
		{
			CatalogKey:  cloudEngineDoubao + ":zh_female_yueyunv_moon_bigtts",
			EngineKind:  cloudEngineDoubao,
			SpeakerRef:  "zh_female_yueyunv_moon_bigtts",
			Name:        "粤语佳音 · 粤语女声",
			Gender:      "female",
			Lang:        "zh-HK",
			Tags:        []string{"粤语", "方言", "客服"},
			SampleText:  "你好，请问今日有咩可以帮到你？",
			TargetModel: defaultDoubaoTargetModel,
		},
		{
			CatalogKey:  cloudEngineDoubao + ":en_female_amanda_mars_bigtts",
			EngineKind:  cloudEngineDoubao,
			SpeakerRef:  "en_female_amanda_mars_bigtts",
			Name:        "Amanda · 中英双语女声",
			Gender:      "female",
			Lang:        "en-US",
			Tags:        []string{"双语", "英文", "国际"},
			SampleText:  "Hello, welcome to our service desk. How may I assist you today?",
			TargetModel: defaultDoubaoTargetModel,
		},
	}
}

// MOSSCloudBuiltinVoices returns curated MOSS Cloud preset voices.
func MOSSCloudBuiltinVoices() []VoiceCatalogItem {
	return []VoiceCatalogItem{
		{
			CatalogKey:  cloudEngineMOSS + ":moss_cloud_zh_f_warm",
			EngineKind:  cloudEngineMOSS,
			SpeakerRef:  "moss_cloud_zh_f_warm",
			Name:        "星语柔音 · 亲和女声",
			Gender:      "female",
			Lang:        "zh-CN",
			Tags:        []string{"亲和", "客服", "自然"},
			SampleText:  "您好，这里是智能语音助理，很高兴为您提供帮助。",
			TargetModel: defaultMOSSPreviewModel,
		},
		{
			CatalogKey:  cloudEngineMOSS + ":moss_cloud_zh_f_pro",
			EngineKind:  cloudEngineMOSS,
			SpeakerRef:  "moss_cloud_zh_f_pro",
			Name:        "星语知性 · 专业女声",
			Gender:      "female",
			Lang:        "zh-CN",
			Tags:        []string{"知性", "政务", "播报"},
			SampleText:  "您好，现为您核对办理清单与注意事项，请确认是否准确。",
			TargetModel: defaultMOSSPreviewModel,
		},
		{
			CatalogKey:  cloudEngineMOSS + ":moss_cloud_zh_m_steady",
			EngineKind:  cloudEngineMOSS,
			SpeakerRef:  "moss_cloud_zh_m_steady",
			Name:        "星语沉稳 · 商务男声",
			Gender:      "male",
			Lang:        "zh-CN",
			Tags:        []string{"沉稳", "商务", "专业"},
			SampleText:  "您好，这里是企业服务专线，请说明您需要处理的事项。",
			TargetModel: defaultMOSSPreviewModel,
		},
		{
			CatalogKey:  cloudEngineMOSS + ":moss_cloud_bilingual_f",
			EngineKind:  cloudEngineMOSS,
			SpeakerRef:  "moss_cloud_bilingual_f",
			Name:        "星语双语 · 国际女声",
			Gender:      "female",
			Lang:        "en-US",
			Tags:        []string{"双语", "英文", "清晰"},
			SampleText:  "Hello, thank you for calling. Please let me know how I can help.",
			TargetModel: defaultMOSSPreviewModel,
		},
	}
}

// MiniMaxBuiltinVoices returns curated MiniMax Speech preset voices.
func MiniMaxBuiltinVoices() []VoiceCatalogItem {
	return []VoiceCatalogItem{
		{
			CatalogKey:  EngineMiniMaxCloud + ":male-qn-qingse",
			EngineKind:  EngineMiniMaxCloud,
			SpeakerRef:  "male-qn-qingse",
			Name:        "青涩青年 · 清朗男声",
			Gender:      "male",
			Lang:        "zh-CN",
			Tags:        []string{"青年", "清朗", "通知"},
			SampleText:  "您好，来电为您确认本次预约安排，如有变动请随时告知。",
			TargetModel: defaultMiniMaxModel,
		},
		{
			CatalogKey:  EngineMiniMaxCloud + ":female-shaonv",
			EngineKind:  EngineMiniMaxCloud,
			SpeakerRef:  "female-shaonv",
			Name:        "元气少女 · 甜美女声",
			Gender:      "female",
			Lang:        "zh-CN",
			Tags:        []string{"甜美", "亲和", "回访"},
			SampleText:  "您好，感谢您的关注与支持，请问今天有什么可以帮您？",
			TargetModel: defaultMiniMaxModel,
		},
		{
			CatalogKey:  EngineMiniMaxCloud + ":female-yujie",
			EngineKind:  EngineMiniMaxCloud,
			SpeakerRef:  "female-yujie",
			Name:        "知性御姐 · 温润女声",
			Gender:      "female",
			Lang:        "zh-CN",
			Tags:        []string{"知性", "温润", "客服"},
			SampleText:  "您好，这里是客户服务专席，请详细说明您需要办理的事项。",
			TargetModel: defaultMiniMaxModel,
		},
		{
			CatalogKey:  EngineMiniMaxCloud + ":presenter_male",
			EngineKind:  EngineMiniMaxCloud,
			SpeakerRef:  "presenter_male",
			Name:        "标准播报 · 沉稳男声",
			Gender:      "male",
			Lang:        "zh-CN",
			Tags:        []string{"播报", "沉稳", "专业"},
			SampleText:  "您好，现为您播报最新服务通知与办理须知，请留意关键信息。",
			TargetModel: defaultMiniMaxModel,
		},
		{
			CatalogKey:  EngineMiniMaxCloud + ":presenter_female",
			EngineKind:  EngineMiniMaxCloud,
			SpeakerRef:  "presenter_female",
			Name:        "标准播报 · 端庄女声",
			Gender:      "female",
			Lang:        "zh-CN",
			Tags:        []string{"播报", "端庄", "政务"},
			SampleText:  "您好，您的业务申请已受理，我们将按流程尽快为您办结。",
			TargetModel: defaultMiniMaxModel,
		},
	}
}

// ListCloudCatalog returns merged builtin and remote/custom voices for a cloud provider.
// It immediately returns ErrCloudBlockedOnPrem with zero HTTP calls on onprem editions.
func (c *CloudVoiceClient) ListCloudCatalog(ctx context.Context, engineKind string, cred *CloudVoiceCred) ([]VoiceCatalogItem, error) {
	if c.isOnPrem() {
		return nil, ErrCloudBlockedOnPrem
	}
	if ctx == nil {
		ctx = context.Background()
	}

	switch strings.ToLower(strings.TrimSpace(engineKind)) {
	case cloudEngineBailian:
		return c.listBailianCatalog(ctx, cred)
	case cloudEngineDoubao:
		return c.listDoubaoCatalog(cred), nil
	case cloudEngineMOSS:
		return c.listMOSSCatalog(ctx, cred)
	case EngineMiniMaxCloud:
		return c.listMiniMaxCatalog(ctx, cred)
	default:
		return nil, fmt.Errorf("speech: unsupported cloud voice engine %q", engineKind)
	}
}

func (c *CloudVoiceClient) listBailianCatalog(ctx context.Context, cred *CloudVoiceCred) ([]VoiceCatalogItem, error) {
	items := BailianBuiltinVoices()
	if cred == nil || strings.TrimSpace(cred.APIKey) == "" {
		return items, nil
	}

	endpoint := resolveBailianCustomURL(cred.BaseURL)
	payload := map[string]any{
		"model": "voice-enrollment",
		"input": map[string]any{
			"action":     "list_voice",
			"page_index": 0,
			"page_size":  50,
		},
	}
	body, status, err := c.doJSONRequest(ctx, http.MethodPost, endpoint, map[string]string{
		"Authorization": "Bearer " + strings.TrimSpace(cred.APIKey),
	}, payload)
	if err != nil || status < 200 || status >= 300 {
		return items, nil
	}

	for i := range items {
		items[i].EngineReady = true
	}

	var resp struct {
		Output struct {
			VoiceList []struct {
				VoiceID     string `json:"voice_id"`
				TargetModel string `json:"target_model"`
				Status      string `json:"status"`
			} `json:"voice_list"`
			Voices []struct {
				VoiceID     string `json:"voice_id"`
				TargetModel string `json:"target_model"`
			} `json:"voices"`
		} `json:"output"`
	}
	if jErr := json.Unmarshal(body, &resp); jErr != nil {
		return items, nil
	}

	seen := make(map[string]struct{}, len(items))
	for _, it := range items {
		seen[it.SpeakerRef] = struct{}{}
	}
	appendRemote := func(voiceID, targetModel string) {
		vid := strings.TrimSpace(voiceID)
		if vid == "" {
			return
		}
		if _, dup := seen[vid]; dup {
			return
		}
		seen[vid] = struct{}{}
		tm := strings.TrimSpace(targetModel)
		if tm == "" {
			tm = defaultBailianTargetModel
		}
		items = append(items, VoiceCatalogItem{
			CatalogKey:  cloudEngineBailian + ":" + vid,
			EngineKind:  cloudEngineBailian,
			SpeakerRef:  vid,
			Name:        vid,
			Gender:      "neutral",
			Lang:        "zh-CN",
			Tags:        []string{"云端定制"},
			SampleText:  defaultCloudPreviewText,
			TargetModel: tm,
			EngineReady: true,
		})
	}
	for _, v := range resp.Output.VoiceList {
		appendRemote(v.VoiceID, v.TargetModel)
	}
	for _, v := range resp.Output.Voices {
		appendRemote(v.VoiceID, v.TargetModel)
	}
	return items, nil
}

func (c *CloudVoiceClient) listDoubaoCatalog(cred *CloudVoiceCred) []VoiceCatalogItem {
	items := DoubaoBuiltinVoices()
	ready := cred != nil && (strings.TrimSpace(cred.APIKey) != "" ||
		(strings.TrimSpace(cred.AppID) != "" && strings.TrimSpace(cred.AccessKey) != ""))
	for i := range items {
		items[i].EngineReady = ready
	}
	if cred == nil || cred.Extra == nil {
		return items
	}
	rawCustom := strings.TrimSpace(cred.Extra["custom_speakers"])
	if rawCustom == "" {
		return items
	}

	seen := make(map[string]struct{}, len(items))
	for _, it := range items {
		seen[it.SpeakerRef] = struct{}{}
	}

	customs := parseDoubaoCustomSpeakers(rawCustom, cred.TargetModel, ready)
	for _, it := range customs {
		if _, dup := seen[it.SpeakerRef]; dup {
			continue
		}
		seen[it.SpeakerRef] = struct{}{}
		items = append(items, it)
	}
	return items
}

func parseDoubaoCustomSpeakers(raw, defaultModel string, ready bool) []VoiceCatalogItem {
	tm := strings.TrimSpace(defaultModel)
	if tm == "" {
		tm = defaultDoubaoTargetModel
	}
	var out []VoiceCatalogItem

	// Try structured JSON array first.
	var objList []struct {
		SpeakerRef  string   `json:"speaker_ref"`
		SpeakerID   string   `json:"speaker_id"`
		VoiceType   string   `json:"voice_type"`
		Name        string   `json:"name"`
		Gender      string   `json:"gender"`
		Lang        string   `json:"lang"`
		Tags        []string `json:"tags"`
		TargetModel string   `json:"target_model"`
	}
	if err := json.Unmarshal([]byte(raw), &objList); err == nil && len(objList) > 0 {
		for _, o := range objList {
			ref := firstNonEmptyCloud(o.SpeakerRef, o.SpeakerID, o.VoiceType)
			if ref == "" {
				continue
			}
			name := firstNonEmptyCloud(o.Name, ref)
			gender := firstNonEmptyCloud(o.Gender, "neutral")
			lang := firstNonEmptyCloud(o.Lang, "zh-CN")
			tags := o.Tags
			if len(tags) == 0 {
				tags = []string{"云端定制"}
			}
			model := firstNonEmptyCloud(o.TargetModel, tm)
			out = append(out, VoiceCatalogItem{
				CatalogKey:  cloudEngineDoubao + ":" + ref,
				EngineKind:  cloudEngineDoubao,
				SpeakerRef:  ref,
				Name:        name,
				Gender:      gender,
				Lang:        lang,
				Tags:        tags,
				SampleText:  defaultCloudPreviewText,
				TargetModel: model,
				EngineReady: ready,
			})
		}
		return out
	}

	// Try JSON string array.
	var strList []string
	if err := json.Unmarshal([]byte(raw), &strList); err == nil && len(strList) > 0 {
		for _, s := range strList {
			if item, ok := parseDoubaoSpeakerToken(s, tm, ready); ok {
				out = append(out, item)
			}
		}
		return out
	}

	// Fallback: comma-separated list ("spk1,spk2" or "spk1:Display Name").
	for _, part := range strings.Split(raw, ",") {
		if item, ok := parseDoubaoSpeakerToken(part, tm, ready); ok {
			out = append(out, item)
		}
	}
	return out
}

func parseDoubaoSpeakerToken(token, targetModel string, ready bool) (VoiceCatalogItem, bool) {
	tok := strings.TrimSpace(token)
	if tok == "" {
		return VoiceCatalogItem{}, false
	}
	ref := tok
	name := tok
	if idx := strings.IndexByte(tok, ':'); idx > 0 {
		ref = strings.TrimSpace(tok[:idx])
		if n := strings.TrimSpace(tok[idx+1:]); n != "" {
			name = n
		}
	}
	if ref == "" {
		return VoiceCatalogItem{}, false
	}
	return VoiceCatalogItem{
		CatalogKey:  cloudEngineDoubao + ":" + ref,
		EngineKind:  cloudEngineDoubao,
		SpeakerRef:  ref,
		Name:        name,
		Gender:      "neutral",
		Lang:        "zh-CN",
		Tags:        []string{"云端定制"},
		SampleText:  defaultCloudPreviewText,
		TargetModel: targetModel,
		EngineReady: ready,
	}, true
}

func (c *CloudVoiceClient) listMOSSCatalog(ctx context.Context, cred *CloudVoiceCred) ([]VoiceCatalogItem, error) {
	items := MOSSCloudBuiltinVoices()
	if cred == nil || strings.TrimSpace(cred.APIKey) == "" {
		return items, nil
	}

	httpBase := deriveMOSSHTTPBase(cred.BaseURL)
	endpoint := httpBase + "/v1/audio/voices"
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, endpoint, nil)
	if err != nil {
		return items, nil
	}
	req.Header.Set("Authorization", "Bearer "+strings.TrimSpace(cred.APIKey))

	resp, err := c.httpClient.Do(req)
	if err != nil {
		return items, nil
	}
	defer func() { _ = resp.Body.Close() }()
	body, rErr := io.ReadAll(io.LimitReader(resp.Body, maxCloudResponseBytes))
	if rErr != nil || resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return items, nil
	}

	for i := range items {
		items[i].EngineReady = true
	}

	type mossVoiceEntry struct {
		VoiceID     string   `json:"voice_id"`
		ID          string   `json:"id"`
		Name        string   `json:"name"`
		Gender      string   `json:"gender"`
		Lang        string   `json:"lang"`
		Language    string   `json:"language"`
		Tags        []string `json:"tags"`
		TargetModel string   `json:"target_model"`
		Model       string   `json:"model"`
	}

	var parsed []mossVoiceEntry
	var envelope struct {
		Data   []mossVoiceEntry `json:"data"`
		Voices []mossVoiceEntry `json:"voices"`
	}
	if jErr := json.Unmarshal(body, &envelope); jErr == nil && (len(envelope.Data) > 0 || len(envelope.Voices) > 0) {
		parsed = append(parsed, envelope.Data...)
		parsed = append(parsed, envelope.Voices...)
	} else {
		var rawList []mossVoiceEntry
		if lErr := json.Unmarshal(body, &rawList); lErr == nil {
			parsed = rawList
		}
	}

	seen := make(map[string]struct{}, len(items))
	for _, it := range items {
		seen[it.SpeakerRef] = struct{}{}
	}
	for _, v := range parsed {
		ref := firstNonEmptyCloud(v.VoiceID, v.ID)
		if ref == "" {
			continue
		}
		if _, dup := seen[ref]; dup {
			continue
		}
		seen[ref] = struct{}{}
		tags := v.Tags
		if len(tags) == 0 {
			tags = []string{"云端音色"}
		}
		items = append(items, VoiceCatalogItem{
			CatalogKey:  cloudEngineMOSS + ":" + ref,
			EngineKind:  cloudEngineMOSS,
			SpeakerRef:  ref,
			Name:        firstNonEmptyCloud(v.Name, ref),
			Gender:      firstNonEmptyCloud(v.Gender, "neutral"),
			Lang:        firstNonEmptyCloud(v.Lang, v.Language, "zh-CN"),
			Tags:        tags,
			SampleText:  defaultCloudPreviewText,
			TargetModel: firstNonEmptyCloud(v.TargetModel, v.Model, defaultMOSSPreviewModel),
			EngineReady: true,
		})
	}
	return items, nil
}

func (c *CloudVoiceClient) listMiniMaxCatalog(ctx context.Context, cred *CloudVoiceCred) ([]VoiceCatalogItem, error) {
	items := MiniMaxBuiltinVoices()
	if cred == nil || strings.TrimSpace(cred.APIKey) == "" {
		return items, nil
	}

	endpoint := resolveMiniMaxURL(cred.BaseURL, "/v1/get_voice", miniMaxGroupID(cred))
	body, status, err := c.doJSONRequest(ctx, http.MethodPost, endpoint, map[string]string{
		"Authorization": "Bearer " + strings.TrimSpace(cred.APIKey),
	}, map[string]any{
		"voice_type": "all",
	})
	if err != nil || status < 200 || status >= 300 {
		return items, nil
	}

	for i := range items {
		items[i].EngineReady = true
	}

	type miniMaxVoiceEntry struct {
		VoiceID     string   `json:"voice_id"`
		VoiceName   string   `json:"voice_name"`
		Name        string   `json:"name"`
		Description []string `json:"description"`
	}
	var resp struct {
		SystemVoice     []miniMaxVoiceEntry `json:"system_voice"`
		VoiceCloning    []miniMaxVoiceEntry `json:"voice_cloning"`
		VoiceGeneration []miniMaxVoiceEntry `json:"voice_generation"`
		Voices          []miniMaxVoiceEntry `json:"voices"`
		Data            []miniMaxVoiceEntry `json:"data"`
	}
	if jErr := json.Unmarshal(body, &resp); jErr != nil {
		return items, nil
	}

	seen := make(map[string]struct{}, len(items))
	for _, it := range items {
		seen[it.SpeakerRef] = struct{}{}
	}
	targetModel := firstNonEmptyCloud(cred.TargetModel, defaultMiniMaxModel)
	appendEntries := func(entries []miniMaxVoiceEntry, defaultTag string) {
		for _, v := range entries {
			ref := strings.TrimSpace(v.VoiceID)
			if ref == "" {
				continue
			}
			if _, dup := seen[ref]; dup {
				continue
			}
			seen[ref] = struct{}{}
			tags := []string{defaultTag}
			if len(v.Description) > 0 {
				tags = v.Description
			}
			items = append(items, VoiceCatalogItem{
				CatalogKey:  EngineMiniMaxCloud + ":" + ref,
				EngineKind:  EngineMiniMaxCloud,
				SpeakerRef:  ref,
				Name:        firstNonEmptyCloud(v.VoiceName, v.Name, ref),
				Gender:      "neutral",
				Lang:        "zh-CN",
				Tags:        tags,
				SampleText:  defaultCloudPreviewText,
				TargetModel: targetModel,
				EngineReady: true,
			})
		}
	}
	appendEntries(resp.VoiceGeneration, "云端捏声")
	appendEntries(resp.VoiceCloning, "云端定制")
	appendEntries(resp.SystemVoice, "云端预置")
	appendEntries(resp.Voices, "云端音色")
	appendEntries(resp.Data, "云端音色")
	return items, nil
}

// DesignCloudVoice invokes the target cloud provider's natural-language voice design API.
// It immediately returns ErrCloudBlockedOnPrem with zero HTTP calls on onprem editions.
func (c *CloudVoiceClient) DesignCloudVoice(ctx context.Context, engineKind string, cred CloudVoiceCred, req CloudDesignRequest) ([]DesignCandidate, error) {
	if c.isOnPrem() {
		return nil, ErrCloudBlockedOnPrem
	}
	if ctx == nil {
		ctx = context.Background()
	}
	prompt := strings.TrimSpace(req.VoicePrompt)
	if prompt == "" {
		return nil, errors.New("speech: voice_prompt required for cloud voice design")
	}
	previewText := strings.TrimSpace(req.PreviewText)
	if previewText == "" {
		previewText = defaultCloudPreviewText
	}
	n := req.Candidates
	if n <= 0 {
		n = 1
	} else if n > 3 {
		n = 3
	}

	switch strings.ToLower(strings.TrimSpace(engineKind)) {
	case cloudEngineBailian:
		return c.designBailianVoice(ctx, cred, req, prompt, previewText)
	case cloudEngineDoubao:
		return c.designDoubaoVoice(ctx, cred, req, prompt, previewText)
	case cloudEngineMOSS:
		return c.designMOSSCloudVoice(ctx, cred, req, prompt, previewText, n)
	case EngineMiniMaxCloud:
		return c.designMiniMaxVoice(ctx, cred, req, prompt, previewText)
	default:
		return nil, fmt.Errorf("speech: unsupported cloud voice engine %q", engineKind)
	}
}

func (c *CloudVoiceClient) designBailianVoice(ctx context.Context, cred CloudVoiceCred, req CloudDesignRequest, prompt, previewText string) ([]DesignCandidate, error) {
	if strings.TrimSpace(cred.APIKey) == "" {
		return nil, errors.New("speech: bailian api key required")
	}
	endpoint := resolveBailianCustomURL(cred.BaseURL)
	targetModel := firstNonEmptyCloud(req.TargetModel, cred.TargetModel, defaultBailianTargetModel)
	prefix := sanitizeBailianPrefix(req.Prefix)
	langHints := req.LanguageHints
	if len(langHints) == 0 {
		langHints = deriveLanguageHints(req.Lang)
	}

	payload := map[string]any{
		"model": "voice-enrollment",
		"input": map[string]any{
			"action":         "create_voice",
			"target_model":   targetModel,
			"voice_prompt":   prompt,
			"preview_text":   previewText,
			"prefix":         prefix,
			"language_hints": langHints,
		},
		"parameters": map[string]any{
			"sample_rate":     defaultCloudSampleRate,
			"response_format": "wav",
		},
	}

	body, status, err := c.doJSONRequest(ctx, http.MethodPost, endpoint, map[string]string{
		"Authorization": "Bearer " + strings.TrimSpace(cred.APIKey),
	}, payload)
	if err != nil {
		return nil, fmt.Errorf("speech: bailian voice design request: %w", err)
	}
	if status < 200 || status >= 300 {
		return nil, fmt.Errorf("speech: bailian voice design status %d: %s", status, truncateCloudBody(body))
	}

	var resp struct {
		Output struct {
			VoiceID      string `json:"voice_id"`
			TargetModel  string `json:"target_model"`
			PreviewAudio struct {
				Data       string `json:"data"`
				SampleRate int    `json:"sample_rate"`
			} `json:"preview_audio"`
		} `json:"output"`
		Code    string `json:"code"`
		Message string `json:"message"`
	}
	if jErr := json.Unmarshal(body, &resp); jErr != nil {
		return nil, fmt.Errorf("speech: bailian voice design decode: %w", jErr)
	}
	if resp.Code != "" && resp.Output.VoiceID == "" {
		return nil, fmt.Errorf("speech: bailian voice design error %s: %s", resp.Code, resp.Message)
	}
	voiceID := strings.TrimSpace(resp.Output.VoiceID)
	if voiceID == "" {
		return nil, errors.New("speech: bailian voice design returned empty voice_id")
	}

	audioBytes, err := decodeBase64Audio(resp.Output.PreviewAudio.Data)
	if err != nil {
		return nil, fmt.Errorf("speech: bailian preview audio decode: %w", err)
	}
	sr := resp.Output.PreviewAudio.SampleRate
	if sr <= 0 {
		sr = defaultCloudSampleRate
	}
	cand := buildCloudDesignCandidate(0, audioBytes, sr, voiceID, firstNonEmptyCloud(resp.Output.TargetModel, targetModel))
	return []DesignCandidate{cand}, nil
}

func (c *CloudVoiceClient) designDoubaoVoice(ctx context.Context, cred CloudVoiceCred, req CloudDesignRequest, prompt, previewText string) ([]DesignCandidate, error) {
	accessKey := firstNonEmptyCloud(cred.AccessKey, cred.APIKey)
	if strings.TrimSpace(cred.AppID) == "" || accessKey == "" {
		return nil, errors.New("speech: doubao app_id and access_key required")
	}
	resourceID := firstNonEmptyCloud(cred.ResourceID, defaultDoubaoResourceID)
	endpoint := resolveDoubaoDesignURL(cred.BaseURL)
	targetModel := firstNonEmptyCloud(req.TargetModel, cred.TargetModel, defaultDoubaoTargetModel)

	payload := map[string]any{
		"voice_prompt": prompt,
		"preview_text": previewText,
		"audio_params": map[string]any{
			"format":      "wav",
			"sample_rate": defaultCloudSampleRate,
		},
	}

	body, status, err := c.doJSONRequest(ctx, http.MethodPost, endpoint, map[string]string{
		"X-Api-App-Id":      strings.TrimSpace(cred.AppID),
		"X-Api-Access-Key":  accessKey,
		"X-Api-Resource-Id": resourceID,
	}, payload)
	if err != nil {
		return nil, fmt.Errorf("speech: doubao voice design request: %w", err)
	}
	if status < 200 || status >= 300 {
		return nil, fmt.Errorf("speech: doubao voice design status %d: %s", status, truncateCloudBody(body))
	}

	var resp struct {
		SpeakerID    string `json:"speaker_id"`
		VoiceType    string `json:"voice_type"`
		Audio        string `json:"audio"`
		AudioB64     string `json:"audio_b64"`
		WAVB64       string `json:"wav_b64"`
		PreviewAudio string `json:"preview_audio"`
		Data         struct {
			SpeakerID    string `json:"speaker_id"`
			VoiceType    string `json:"voice_type"`
			Audio        string `json:"audio"`
			AudioB64     string `json:"audio_b64"`
			WAVB64       string `json:"wav_b64"`
			PreviewAudio string `json:"preview_audio"`
		} `json:"data"`
	}
	if jErr := json.Unmarshal(body, &resp); jErr != nil {
		return nil, fmt.Errorf("speech: doubao voice design decode: %w", jErr)
	}

	speakerRef := firstNonEmptyCloud(resp.SpeakerID, resp.VoiceType, resp.Data.SpeakerID, resp.Data.VoiceType)
	audioB64 := firstNonEmptyCloud(
		resp.Audio, resp.AudioB64, resp.WAVB64, resp.PreviewAudio,
		resp.Data.Audio, resp.Data.AudioB64, resp.Data.WAVB64, resp.Data.PreviewAudio,
	)
	if speakerRef == "" {
		return nil, errors.New("speech: doubao voice design returned empty speaker_id")
	}
	audioBytes, err := decodeBase64Audio(audioB64)
	if err != nil {
		return nil, fmt.Errorf("speech: doubao preview audio decode: %w", err)
	}
	cand := buildCloudDesignCandidate(0, audioBytes, defaultCloudSampleRate, speakerRef, targetModel)
	return []DesignCandidate{cand}, nil
}

func (c *CloudVoiceClient) designMOSSCloudVoice(ctx context.Context, cred CloudVoiceCred, req CloudDesignRequest, prompt, previewText string, n int) ([]DesignCandidate, error) {
	if strings.TrimSpace(cred.APIKey) == "" {
		return nil, errors.New("speech: moss cloud api key required")
	}
	httpBase := deriveMOSSHTTPBase(cred.BaseURL)
	endpoint := httpBase + "/v1/audio/voice/generations"
	model := firstNonEmptyCloud(req.TargetModel, cred.TargetModel, defaultMOSSDesignModel)

	payload := map[string]any{
		"model":           model,
		"prompt":          prompt,
		"text":            previewText,
		"n":               n,
		"response_format": "wav",
	}

	body, status, err := c.doJSONRequest(ctx, http.MethodPost, endpoint, map[string]string{
		"Authorization": "Bearer " + strings.TrimSpace(cred.APIKey),
	}, payload)
	if err != nil {
		return nil, fmt.Errorf("speech: moss cloud voice design request: %w", err)
	}
	if status < 200 || status >= 300 {
		return nil, fmt.Errorf("speech: moss cloud voice design status %d: %s", status, truncateCloudBody(body))
	}

	var resp struct {
		Data []struct {
			Index      int    `json:"index"`
			B64JSON    string `json:"b64_json"`
			WAVB64     string `json:"wav_b64"`
			Audio      string `json:"audio"`
			VoiceID    string `json:"voice_id"`
			DurationMS int    `json:"duration_ms"`
		} `json:"data"`
	}
	if jErr := json.Unmarshal(body, &resp); jErr != nil {
		return nil, fmt.Errorf("speech: moss cloud voice design decode: %w", jErr)
	}
	if len(resp.Data) == 0 {
		return nil, errors.New("speech: moss cloud voice design returned no candidates")
	}

	limit := len(resp.Data)
	if limit > n {
		limit = n
	}
	out := make([]DesignCandidate, 0, limit)
	for i := 0; i < limit; i++ {
		item := resp.Data[i]
		b64 := firstNonEmptyCloud(item.B64JSON, item.WAVB64, item.Audio)
		audioBytes, decErr := decodeBase64Audio(b64)
		if decErr != nil {
			return nil, fmt.Errorf("speech: moss cloud candidate %d decode: %w", i, decErr)
		}
		cand := buildCloudDesignCandidate(i, audioBytes, defaultCloudSampleRate, strings.TrimSpace(item.VoiceID), model)
		if cand.DurationMS == 0 && item.DurationMS > 0 {
			cand.DurationMS = item.DurationMS
		}
		out = append(out, cand)
	}
	return out, nil
}

func (c *CloudVoiceClient) designMiniMaxVoice(ctx context.Context, cred CloudVoiceCred, req CloudDesignRequest, prompt, previewText string) ([]DesignCandidate, error) {
	if strings.TrimSpace(cred.APIKey) == "" {
		return nil, errors.New("speech: minimax api key required")
	}
	endpoint := resolveMiniMaxURL(cred.BaseURL, "/v1/voice_design", miniMaxGroupID(&cred))
	targetModel := firstNonEmptyCloud(req.TargetModel, cred.TargetModel, defaultMiniMaxModel)

	payload := map[string]any{
		"prompt":       prompt,
		"preview_text": previewText,
	}

	body, status, err := c.doJSONRequest(ctx, http.MethodPost, endpoint, map[string]string{
		"Authorization": "Bearer " + strings.TrimSpace(cred.APIKey),
	}, payload)
	if err != nil {
		return nil, fmt.Errorf("speech: minimax voice design request: %w", err)
	}
	if status < 200 || status >= 300 {
		return nil, fmt.Errorf("speech: minimax voice design status %d: %s", status, truncateCloudBody(body))
	}

	var resp struct {
		VoiceID    string `json:"voice_id"`
		TrialAudio string `json:"trial_audio"`
		Data       struct {
			VoiceID    string `json:"voice_id"`
			TrialAudio string `json:"trial_audio"`
		} `json:"data"`
		BaseResp struct {
			StatusCode int    `json:"status_code"`
			StatusMsg  string `json:"status_msg"`
		} `json:"base_resp"`
	}
	if jErr := json.Unmarshal(body, &resp); jErr != nil {
		return nil, fmt.Errorf("speech: minimax voice design decode: %w", jErr)
	}
	if resp.BaseResp.StatusCode != 0 {
		return nil, fmt.Errorf("speech: minimax voice design error %d: %s", resp.BaseResp.StatusCode, resp.BaseResp.StatusMsg)
	}

	voiceID := firstNonEmptyCloud(resp.VoiceID, resp.Data.VoiceID)
	if voiceID == "" {
		return nil, errors.New("speech: minimax voice design returned empty voice_id")
	}
	trialStr := firstNonEmptyCloud(resp.TrialAudio, resp.Data.TrialAudio)
	rawAudio, decErr := decodeHexOrBase64Audio(trialStr)
	if decErr != nil {
		return nil, fmt.Errorf("speech: minimax trial_audio decode: %w", decErr)
	}

	pcm24k, wav24k, snrDB, rErr := Resample24K(rawAudio, defaultMiniMaxSampleRate)
	if rErr != nil {
		return nil, fmt.Errorf("speech: minimax voice design resample: %w", rErr)
	}
	durMS := (len(pcm24k) / 2) * 1000 / defaultCloudSampleRate
	cand := DesignCandidate{
		Index:       0,
		WAV24k:      wav24k,
		SampleRate:  defaultCloudSampleRate,
		DurationMS:  durMS,
		SNRdB:       snrDB,
		SpeakerRef:  voiceID,
		TargetModel: targetModel,
	}
	return []DesignCandidate{cand}, nil
}

// RegisterMOSSCloudVoice persists a designed WAV candidate to MOSS Cloud as a permanent voice_id.
// It immediately returns ErrCloudBlockedOnPrem with zero HTTP calls on onprem editions.
func (c *CloudVoiceClient) RegisterMOSSCloudVoice(ctx context.Context, cred CloudVoiceCred, name string, wavBytes []byte) (string, error) {
	if c.isOnPrem() {
		return "", ErrCloudBlockedOnPrem
	}
	if ctx == nil {
		ctx = context.Background()
	}
	if strings.TrimSpace(cred.APIKey) == "" {
		return "", errors.New("speech: moss cloud api key required")
	}
	cleanName := strings.TrimSpace(name)
	if cleanName == "" {
		return "", errors.New("speech: voice name required for moss cloud registration")
	}
	if len(wavBytes) == 0 {
		return "", errors.New("speech: wav audio required for moss cloud registration")
	}

	httpBase := deriveMOSSHTTPBase(cred.BaseURL)
	endpoint := httpBase + "/v1/audio/voices"
	payload := map[string]any{
		"name":      cleanName,
		"audio_b64": base64.StdEncoding.EncodeToString(wavBytes),
		"format":    "wav",
	}

	body, status, err := c.doJSONRequest(ctx, http.MethodPost, endpoint, map[string]string{
		"Authorization": "Bearer " + strings.TrimSpace(cred.APIKey),
	}, payload)
	if err != nil {
		return "", fmt.Errorf("speech: moss cloud register voice request: %w", err)
	}
	if status < 200 || status >= 300 {
		return "", fmt.Errorf("speech: moss cloud register voice status %d: %s", status, truncateCloudBody(body))
	}

	var resp struct {
		VoiceID string `json:"voice_id"`
		ID      string `json:"id"`
		Data    struct {
			VoiceID string `json:"voice_id"`
			ID      string `json:"id"`
		} `json:"data"`
	}
	if jErr := json.Unmarshal(body, &resp); jErr != nil {
		return "", fmt.Errorf("speech: moss cloud register voice decode: %w", jErr)
	}
	voiceID := firstNonEmptyCloud(resp.VoiceID, resp.ID, resp.Data.VoiceID, resp.Data.ID)
	if voiceID == "" {
		return "", errors.New("speech: moss cloud register voice returned empty voice_id")
	}
	return voiceID, nil
}

// PreviewCloudVoice synthesizes a 24kHz WAV preview via the target cloud TTS endpoint.
// It immediately returns ErrCloudBlockedOnPrem with zero HTTP calls on onprem editions.
func (c *CloudVoiceClient) PreviewCloudVoice(ctx context.Context, engineKind string, cred CloudVoiceCred, speakerRef, targetModel, text string) ([]byte, error) {
	if c.isOnPrem() {
		return nil, ErrCloudBlockedOnPrem
	}
	if ctx == nil {
		ctx = context.Background()
	}
	ref := strings.TrimSpace(speakerRef)
	if ref == "" {
		return nil, errors.New("speech: speaker_ref required for cloud preview")
	}
	sampleText := strings.TrimSpace(text)
	if sampleText == "" {
		sampleText = defaultCloudPreviewText
	}

	switch strings.ToLower(strings.TrimSpace(engineKind)) {
	case cloudEngineBailian:
		return c.previewBailianVoice(ctx, cred, ref, targetModel, sampleText)
	case cloudEngineDoubao:
		return c.previewDoubaoVoice(ctx, cred, ref, targetModel, sampleText)
	case cloudEngineMOSS:
		return c.previewMOSSCloudVoice(ctx, cred, ref, targetModel, sampleText)
	case EngineMiniMaxCloud:
		return c.previewMiniMaxVoice(ctx, cred, ref, targetModel, sampleText)
	default:
		return nil, fmt.Errorf("speech: unsupported cloud voice engine %q", engineKind)
	}
}

func (c *CloudVoiceClient) previewBailianVoice(ctx context.Context, cred CloudVoiceCred, speakerRef, targetModel, text string) ([]byte, error) {
	if strings.TrimSpace(cred.APIKey) == "" {
		return nil, errors.New("speech: bailian api key required")
	}
	endpoint := resolveBailianPreviewURL(cred.BaseURL)
	model := firstNonEmptyCloud(targetModel, cred.TargetModel, defaultBailianPreviewMod)
	payload := map[string]any{
		"model": model,
		"input": map[string]any{
			"text":  text,
			"voice": speakerRef,
		},
		"parameters": map[string]any{
			"sample_rate": defaultCloudSampleRate,
			"format":      "wav",
		},
	}

	body, status, err := c.doJSONRequest(ctx, http.MethodPost, endpoint, map[string]string{
		"Authorization": "Bearer " + strings.TrimSpace(cred.APIKey),
	}, payload)
	if err != nil {
		return nil, fmt.Errorf("speech: bailian preview request: %w", err)
	}
	if status < 200 || status >= 300 {
		return nil, fmt.Errorf("speech: bailian preview status %d: %s", status, truncateCloudBody(body))
	}
	return extractPreviewWAV(body, defaultCloudSampleRate)
}

func (c *CloudVoiceClient) previewDoubaoVoice(ctx context.Context, cred CloudVoiceCred, speakerRef, targetModel, text string) ([]byte, error) {
	accessKey := firstNonEmptyCloud(cred.AccessKey, cred.APIKey)
	if strings.TrimSpace(cred.AppID) == "" || accessKey == "" {
		return nil, errors.New("speech: doubao app_id and access_key required")
	}
	resourceID := firstNonEmptyCloud(cred.ResourceID, defaultDoubaoResourceID)
	endpoint := resolveDoubaoPreviewURL(cred.BaseURL)
	reqParams := map[string]any{
		"text":    text,
		"speaker": speakerRef,
		"audio_params": map[string]any{
			"format":      "wav",
			"sample_rate": defaultCloudSampleRate,
		},
	}
	if model := firstNonEmptyCloud(targetModel, cred.TargetModel); model != "" {
		reqParams["model"] = model
	}
	payload := map[string]any{
		"req_params": reqParams,
	}

	body, status, err := c.doJSONRequest(ctx, http.MethodPost, endpoint, map[string]string{
		"X-Api-App-Id":      strings.TrimSpace(cred.AppID),
		"X-Api-Access-Key":  accessKey,
		"X-Api-Resource-Id": resourceID,
	}, payload)
	if err != nil {
		return nil, fmt.Errorf("speech: doubao preview request: %w", err)
	}
	if status < 200 || status >= 300 {
		return nil, fmt.Errorf("speech: doubao preview status %d: %s", status, truncateCloudBody(body))
	}
	return extractPreviewWAV(body, defaultCloudSampleRate)
}

func (c *CloudVoiceClient) previewMOSSCloudVoice(ctx context.Context, cred CloudVoiceCred, speakerRef, targetModel, text string) ([]byte, error) {
	if strings.TrimSpace(cred.APIKey) == "" {
		return nil, errors.New("speech: moss cloud api key required")
	}
	httpBase := deriveMOSSHTTPBase(cred.BaseURL)
	endpoint := httpBase + "/v1/audio/speech"
	model := firstNonEmptyCloud(targetModel, cred.TargetModel, defaultMOSSPreviewModel)
	payload := map[string]any{
		"model":           model,
		"voice":           speakerRef,
		"input":           text,
		"response_format": "wav",
		"sample_rate":     defaultCloudSampleRate,
	}

	body, status, err := c.doJSONRequest(ctx, http.MethodPost, endpoint, map[string]string{
		"Authorization": "Bearer " + strings.TrimSpace(cred.APIKey),
	}, payload)
	if err != nil {
		return nil, fmt.Errorf("speech: moss cloud preview request: %w", err)
	}
	if status < 200 || status >= 300 {
		return nil, fmt.Errorf("speech: moss cloud preview status %d: %s", status, truncateCloudBody(body))
	}
	return extractPreviewWAV(body, defaultCloudSampleRate)
}

func (c *CloudVoiceClient) previewMiniMaxVoice(ctx context.Context, cred CloudVoiceCred, speakerRef, targetModel, text string) ([]byte, error) {
	if strings.TrimSpace(cred.APIKey) == "" {
		return nil, errors.New("speech: minimax api key required")
	}
	endpoint := resolveMiniMaxURL(cred.BaseURL, "/v1/t2a_v2", miniMaxGroupID(&cred))
	model := firstNonEmptyCloud(targetModel, cred.TargetModel, defaultMiniMaxModel)
	payload := map[string]any{
		"model":  model,
		"text":   text,
		"stream": false,
		"voice_setting": map[string]any{
			"voice_id": speakerRef,
			"speed":    1.0,
			"vol":      1.0,
			"pitch":    0,
		},
		"audio_setting": map[string]any{
			"sample_rate": defaultMiniMaxSampleRate,
			"format":      "wav",
			"channel":     1,
		},
	}

	body, status, err := c.doJSONRequest(ctx, http.MethodPost, endpoint, map[string]string{
		"Authorization": "Bearer " + strings.TrimSpace(cred.APIKey),
	}, payload)
	if err != nil {
		return nil, fmt.Errorf("speech: minimax preview request: %w", err)
	}
	if status < 200 || status >= 300 {
		return nil, fmt.Errorf("speech: minimax preview status %d: %s", status, truncateCloudBody(body))
	}

	trimmed := bytes.TrimSpace(body)
	if len(trimmed) == 0 {
		return nil, errors.New("speech: empty minimax preview response")
	}
	if len(body) >= 4 && string(body[:4]) == "RIFF" {
		_, wav24k, _, rErr := Resample24K(body, defaultMiniMaxSampleRate)
		if rErr != nil {
			return nil, fmt.Errorf("speech: minimax preview resample: %w", rErr)
		}
		return wav24k, nil
	}

	if trimmed[0] == '{' {
		var resp struct {
			Audio      string `json:"audio"`
			TrialAudio string `json:"trial_audio"`
			Data       struct {
				Audio      string `json:"audio"`
				SampleRate int    `json:"sample_rate"`
			} `json:"data"`
			ExtraInfo struct {
				AudioSampleRate int `json:"audio_sample_rate"`
			} `json:"extra_info"`
			BaseResp struct {
				StatusCode int    `json:"status_code"`
				StatusMsg  string `json:"status_msg"`
			} `json:"base_resp"`
		}
		if jErr := json.Unmarshal(trimmed, &resp); jErr != nil {
			return nil, fmt.Errorf("speech: minimax preview decode: %w", jErr)
		}
		if resp.BaseResp.StatusCode != 0 {
			return nil, fmt.Errorf("speech: minimax preview error %d: %s", resp.BaseResp.StatusCode, resp.BaseResp.StatusMsg)
		}
		encoded := firstNonEmptyCloud(resp.Data.Audio, resp.Audio, resp.TrialAudio)
		rawAudio, decErr := decodeHexOrBase64Audio(encoded)
		if decErr != nil {
			return nil, fmt.Errorf("speech: minimax preview audio decode: %w", decErr)
		}
		hintSR := resp.ExtraInfo.AudioSampleRate
		if hintSR <= 0 {
			hintSR = resp.Data.SampleRate
		}
		if hintSR <= 0 {
			hintSR = defaultMiniMaxSampleRate
		}
		_, wav24k, _, rErr := Resample24K(rawAudio, hintSR)
		if rErr != nil {
			return nil, fmt.Errorf("speech: minimax preview resample: %w", rErr)
		}
		return wav24k, nil
	}

	_, wav24k, _, rErr := Resample24K(body, defaultMiniMaxSampleRate)
	if rErr != nil {
		return nil, fmt.Errorf("speech: minimax preview resample: %w", rErr)
	}
	return wav24k, nil
}

func (c *CloudVoiceClient) doJSONRequest(ctx context.Context, method, endpoint string, headers map[string]string, payload any) ([]byte, int, error) {
	raw, err := json.Marshal(payload)
	if err != nil {
		return nil, 0, err
	}
	req, err := http.NewRequestWithContext(ctx, method, endpoint, bytes.NewReader(raw))
	if err != nil {
		return nil, 0, err
	}
	req.Header.Set("Content-Type", "application/json")
	for k, v := range headers {
		if strings.TrimSpace(v) != "" {
			req.Header.Set(k, v)
		}
	}
	resp, err := c.httpClient.Do(req)
	if err != nil {
		return nil, 0, err
	}
	defer func() { _ = resp.Body.Close() }()
	body, rErr := io.ReadAll(io.LimitReader(resp.Body, maxCloudResponseBytes))
	if rErr != nil {
		return nil, resp.StatusCode, rErr
	}
	return body, resp.StatusCode, nil
}

func resolveBailianCustomURL(baseURL string) string {
	u := strings.TrimRight(strings.TrimSpace(baseURL), "/")
	if u == "" {
		return defaultBailianCustomURL
	}
	if strings.HasSuffix(u, "/customization") {
		return u
	}
	parsed, err := url.Parse(u)
	if err == nil && (parsed.Path == "" || parsed.Path == "/") {
		return u + "/api/v1/services/audio/tts/customization"
	}
	return u
}

func resolveBailianPreviewURL(baseURL string) string {
	u := strings.TrimRight(strings.TrimSpace(baseURL), "/")
	if u == "" {
		return defaultBailianPreviewURL
	}
	if strings.Contains(u, "/services/audio/tts/customization") {
		return strings.Replace(u, "/services/audio/tts/customization", "/services/aigc/multimodal-generation/generation", 1)
	}
	parsed, err := url.Parse(u)
	if err == nil && (parsed.Path == "" || parsed.Path == "/") {
		return u + "/api/v1/services/aigc/multimodal-generation/generation"
	}
	return u
}

func resolveDoubaoDesignURL(baseURL string) string {
	u := strings.TrimRight(strings.TrimSpace(baseURL), "/")
	if u == "" {
		return defaultDoubaoDesignURL
	}
	if strings.HasSuffix(u, "/voice_design") {
		return u
	}
	parsed, err := url.Parse(u)
	if err == nil && (parsed.Path == "" || parsed.Path == "/") {
		return u + "/api/v3/tts/voice_design"
	}
	return u
}

func resolveDoubaoPreviewURL(baseURL string) string {
	u := strings.TrimRight(strings.TrimSpace(baseURL), "/")
	if u == "" {
		return defaultDoubaoPreviewURL
	}
	if strings.HasSuffix(u, "/voice_design") {
		return strings.TrimSuffix(u, "/voice_design") + "/unidirectional"
	}
	parsed, err := url.Parse(u)
	if err == nil && (parsed.Path == "" || parsed.Path == "/") {
		return u + "/api/v3/tts/unidirectional"
	}
	return u
}

func deriveMOSSHTTPBase(baseURL string) string {
	u := strings.TrimRight(strings.TrimSpace(baseURL), "/")
	if u == "" {
		return defaultMOSSHTTPBase
	}
	switch {
	case strings.HasPrefix(u, "wss://"):
		u = "https://" + strings.TrimPrefix(u, "wss://")
	case strings.HasPrefix(u, "ws://"):
		u = "http://" + strings.TrimPrefix(u, "ws://")
	}
	for _, suffix := range []string{"/v1/realtime", "/realtime", "/ws"} {
		if strings.HasSuffix(u, suffix) {
			u = strings.TrimSuffix(u, suffix)
			break
		}
	}
	return strings.TrimRight(u, "/")
}

func miniMaxGroupID(cred *CloudVoiceCred) string {
	if cred == nil {
		return ""
	}
	if cred.Extra != nil {
		if gid := strings.TrimSpace(cred.Extra["group_id"]); gid != "" {
			return gid
		}
	}
	return strings.TrimSpace(cred.AppID)
}

func resolveMiniMaxURL(baseURL, path, groupID string) string {
	u := strings.TrimRight(strings.TrimSpace(baseURL), "/")
	if u == "" {
		u = defaultMiniMaxBaseURL
	}
	if !strings.HasSuffix(u, path) {
		u += path
	}
	if gid := strings.TrimSpace(groupID); gid != "" {
		sep := "?"
		if strings.Contains(u, "?") {
			sep = "&"
		}
		u += sep + "GroupId=" + url.QueryEscape(gid)
	}
	return u
}

func isHexAudioString(s string) bool {
	if len(s) < 2 || len(s)%2 != 0 {
		return false
	}
	for i := 0; i < len(s); i++ {
		ch := s[i]
		if !((ch >= '0' && ch <= '9') || (ch >= 'a' && ch <= 'f') || (ch >= 'A' && ch <= 'F')) {
			return false
		}
	}
	return true
}

func decodeHexOrBase64Audio(encoded string) ([]byte, error) {
	clean := strings.TrimSpace(encoded)
	if clean == "" {
		return nil, errors.New("empty audio payload")
	}
	if strings.HasPrefix(clean, "data:") {
		return decodeBase64Audio(clean)
	}
	if isHexAudioString(clean) {
		if raw, err := hex.DecodeString(clean); err == nil && len(raw) > 0 {
			return raw, nil
		}
	}
	return decodeBase64Audio(clean)
}

func sanitizeBailianPrefix(prefix string) string {
	var b strings.Builder
	for _, r := range strings.ToLower(strings.TrimSpace(prefix)) {
		if (r >= 'a' && r <= 'z') || (r >= '0' && r <= '9') {
			b.WriteRune(r)
			if b.Len() >= 10 {
				break
			}
		}
	}
	if b.Len() == 0 {
		return "tone"
	}
	return b.String()
}

func deriveLanguageHints(lang string) []string {
	l := strings.ToLower(strings.TrimSpace(lang))
	switch {
	case strings.HasPrefix(l, "en"):
		return []string{"en"}
	case strings.HasPrefix(l, "ja"):
		return []string{"ja"}
	case strings.HasPrefix(l, "ko"):
		return []string{"ko"}
	default:
		return []string{"zh"}
	}
}

func decodeBase64Audio(b64 string) ([]byte, error) {
	clean := strings.TrimSpace(b64)
	if clean == "" {
		return nil, errors.New("empty base64 audio payload")
	}
	if idx := strings.Index(clean, ","); idx > 0 && strings.HasPrefix(clean[:idx], "data:") {
		clean = clean[idx+1:]
	}
	if raw, err := base64.StdEncoding.DecodeString(clean); err == nil {
		return raw, nil
	}
	return base64.RawStdEncoding.DecodeString(clean)
}

func extractPreviewWAV(body []byte, defaultSR int) ([]byte, error) {
	trimmed := bytes.TrimSpace(body)
	if len(trimmed) == 0 {
		return nil, errors.New("speech: empty cloud preview audio response")
	}
	if len(body) >= 4 && string(body[:4]) == "RIFF" {
		return normalizeToWAV(body, defaultSR), nil
	}
	if trimmed[0] == '{' {
		var envelope struct {
			Audio   string `json:"audio"`
			B64JSON string `json:"b64_json"`
			Data    string `json:"data"`
			Output  struct {
				Audio struct {
					Data string `json:"data"`
				} `json:"audio"`
			} `json:"output"`
		}
		if err := json.Unmarshal(trimmed, &envelope); err == nil {
			b64 := firstNonEmptyCloud(envelope.Output.Audio.Data, envelope.Audio, envelope.B64JSON, envelope.Data)
			if b64 != "" {
				decoded, decErr := decodeBase64Audio(b64)
				if decErr != nil {
					return nil, fmt.Errorf("speech: preview audio base64 decode: %w", decErr)
				}
				return normalizeToWAV(decoded, defaultSR), nil
			}
		}
		return nil, errors.New("speech: cloud preview json missing audio payload")
	}
	return normalizeToWAV(body, defaultSR), nil
}

func normalizeToWAV(raw []byte, defaultSR int) []byte {
	if defaultSR <= 0 {
		defaultSR = defaultCloudSampleRate
	}
	if len(raw) >= 44 && string(raw[:4]) == "RIFF" {
		return raw
	}
	n := len(raw) / 2
	pcm := make([]int16, n)
	for i := 0; i < n; i++ {
		pcm[i] = int16(binary.LittleEndian.Uint16(raw[i*2 : i*2+2]))
	}
	return EncodeMonoWAV(pcm, defaultSR)
}

func buildCloudDesignCandidate(index int, rawAudio []byte, defaultSR int, speakerRef, targetModel string) DesignCandidate {
	wav := normalizeToWAV(rawAudio, defaultSR)
	pcm, sr, err := DecodeMonoWAV(wav)
	if err != nil || sr <= 0 {
		sr = defaultSR
		if sr <= 0 {
			sr = defaultCloudSampleRate
		}
	}
	durMS := 0
	snr := 0.0
	if len(pcm) > 0 && sr > 0 {
		durMS = len(pcm) * 1000 / sr
		snr = ComputePCM16SNRdB(pcm)
	}
	return DesignCandidate{
		Index:       index,
		WAV24k:      wav,
		SampleRate:  sr,
		DurationMS:  durMS,
		SNRdB:       snr,
		SpeakerRef:  speakerRef,
		TargetModel: targetModel,
	}
}

func firstNonEmptyCloud(vals ...string) string {
	for _, v := range vals {
		if t := strings.TrimSpace(v); t != "" {
			return t
		}
	}
	return ""
}

func truncateCloudBody(body []byte) string {
	s := strings.TrimSpace(string(body))
	if len(s) > 200 {
		return s[:200] + "..."
	}
	return s
}
