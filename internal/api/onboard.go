package api

import (
	"encoding/json"
	"fmt"
	"net/http"
	"strings"

	"github.com/jackc/pgx/v5"

	"tone/internal/store"
)

type onboardTemplate struct {
	Key          string
	Name         string
	VoiceName    string
	Greeting     string
	SystemPrompt string
	SoothingText string
	Objective    string
	DefaultDID   string
	SchemaTitle  string
	SchemaSpec   string
	FAQs         []string
}

var onboardTemplates = map[string]onboardTemplate{
	"gov_hotline": {
		Key:          "gov_hotline",
		Name:         "政务便民热线",
		VoiceName:    "政务标准女声",
		Greeting:     "您好，欢迎致电政务便民服务热线，请问有什么可以帮您？",
		SystemPrompt: "你是政务便民服务热线语音专员，语气庄重亲切，准确记录市民诉求、所属区域、联系电话与办理紧迫程度。",
		SoothingText: "好的，请稍候，我正在为您核实办事流程。",
		Objective:    "核实市民办事或咨询诉求并登记工单要素",
		DefaultDID:   "12345",
		SchemaTitle:  "便民诉求登记表",
		SchemaSpec: `{"fields":[` +
			`{"key":"caller_name","label":"联系人姓名","type":"string","required":true},` +
			`{"key":"service_type","label":"事项类别","type":"enum","options":["咨询","投诉","建议","求助","表扬"],"required":true},` +
			`{"key":"district","label":"所属片区","type":"string"},` +
			`{"key":"summary","label":"诉求摘要","type":"string","required":true},` +
			`{"key":"urgency","label":"紧急程度","type":"enum","options":["普通","加急","特急"]}` +
			`]}`,
		FAQs: []string{
			"问：工作时间是几点？答：政务大厅工作日 9:00 至 17:00 正常对外办公，便民热线 7x24 小时受理登记。",
			"问：如何查询已提交工单的办理进度？答：您可以报出受理编号或预留手机号，系统将为您查询最新流转节点。",
			"问：居住证办理需要哪些材料？答：需携带本人身份证、合法稳定住所证明及近期一寸照片，线上线下均可申办。",
			"问：社保卡遗失如何补办？答：可通过政务服务网或合作银行网点申请挂失补卡，即时制卡网点当天可取。",
			"问：公积金提取需要多久到账？答：材料齐全审核通过后，一般 1 至 3 个工作日内划转至绑定银行卡。",
			"问：营业执照变更登记怎么办理？答：登录企业登记全程电子化平台在线提交变更申请，审核通过后领取新照。",
			"问：不动产权证办理进度去哪查？答：可在市政务服务小程序输入业务受理号实时查看登簿和发证进度。",
			"问：医保异地就医如何备案？答：在国家医保服务平台或本地政务小程序在线提交异地就医备案，即时生效。",
			"问：市政路灯或井盖损坏怎么报修？答：请提供具体道路名称及附近地标，我们将第一时间派单市政抢修队。",
			"问：对办理结果不满意如何复核？答：可在收到办结通知后 7 个工作日内致电热线申请二次复核回访。",
		},
	},
	"cs_callback": {
		Key:          "cs_callback",
		Name:         "客户服务回访",
		VoiceName:    "客服温和女声",
		Greeting:     "您好，这里是客户服务中心，占用您一分钟时间对近期服务进行满意度回访，请问方便接听吗？",
		SystemPrompt: "你是企业客户服务回访专员，语气温和礼貌，确认客户对本次服务的满意度、具体改进建议以及是否需要专员再次联系。",
		SoothingText: "明白，我正在为您记录您的宝贵意见，请稍等。",
		Objective:    "完成服务满意度评分采集与潜在问题升级登记",
		DefaultDID:   "400001",
		SchemaTitle:  "客户回访记录表",
		SchemaSpec: `{"fields":[` +
			`{"key":"satisfaction","label":"满意度评价","type":"enum","options":["非常满意","满意","一般","不满意"],"required":true},` +
			`{"key":"issue_resolved","label":"问题是否解决","type":"enum","options":["已解决","部分解决","未解决"],"required":true},` +
			`{"key":"feedback","label":"改进建议","type":"string"},` +
			`{"key":"need_followup","label":"是否需人工回电","type":"enum","options":["需要","不需要"]}` +
			`]}`,
		FAQs: []string{
			"问：你们是从哪里来电的？答：这里是官方客户服务回访专线，仅用于了解您近期服务体验并持续改进。",
			"问：这次回访会收取费用吗？答：完全免费，也不会向您索要任何密码或验证码，请放心接听。",
			"问：如果现在不方便接听怎么办？答：没关系，您可以告诉我您方便的时间，我们再为您安排回电。",
			"问：之前反馈的问题还没解决怎么办？答：非常抱歉给您带来不便，我将立即为您标记加急并转交专员跟进。",
			"问：服务保修期是多长时间？答：标准服务质保期为 12 个月，保修期内非人为损坏均享免费上门维护。",
			"问：如何开具电子发票？答：在官方客户端订单详情页填写抬头与邮箱，系统将在 24 小时内自动发送。",
			"问：怎么联系专属客户经理？答：您留下需要跟进的事项，我们会推送提醒给您的专属客户经理尽快回电。",
			"问：套餐升级后多久生效？答：套餐变更确认后次日零点自动生效，期间原有服务不会中断。",
			"问：如何退订回访或营销通知？答：您只需告知拒绝外呼，我们将立即为您登记免打扰状态。",
			"问：投诉建议多久会有反馈？答：所有不满意工单均会在 24 小时内由主管专员致电核实并给出处理方案。",
		},
	},
	"park_repair": {
		Key:          "park_repair",
		Name:         "园区报修受理",
		VoiceName:    "园区干练男声",
		Greeting:     "您好，园区综合运维服务中心为您服务，请问您要报修哪栋楼宇的什么设施？",
		SystemPrompt: "你是园区物业与设施运维报修专员，快速确认楼栋房号、故障类型、现场安全风险与方便上门时段。",
		SoothingText: "收到，我正在核对工程班组排班，马上为您确认上门时间。",
		Objective:    "采集报修位置、故障类别与预约上门时段",
		DefaultDID:   "400002",
		SchemaTitle:  "园区报修工单表",
		SchemaSpec: `{"fields":[` +
			`{"key":"building_room","label":"楼栋与房号","type":"string","required":true},` +
			`{"key":"fault_type","label":"故障类别","type":"enum","options":["水电","空调","电梯","门禁","网络","其他"],"required":true},` +
			`{"key":"fault_desc","label":"故障描述","type":"string","required":true},` +
			`{"key":"preferred_slot","label":"预约上门时段","type":"string"},` +
			`{"key":"safety_risk","label":"是否存在漏水漏电风险","type":"enum","options":["有风险","无风险"]}` +
			`]}`,
		FAQs: []string{
			"问：报修后师傅多久能上门？答：紧急水电故障 15 分钟内响应，常规设施维护 2 小时内安排工程人员上门。",
			"问：夜间发生停电或漏水有人处理吗？答：园区工程部实行 24 小时值班制，紧急报修会立即派发夜班抢修单。",
			"问：公共区域照明损坏需要收费吗？答：公共区域设施维护全部免费，户内更换耗材按园区公示标准结算。",
			"问：门禁卡失效怎么重新授权？答：请提供工号或企业名称与卡号，物业前台核验后 10 分钟内完成远程重刷。",
			"问：中央空调温度不制冷怎么处理？答：工程人员将先核查楼层风阀与滤网状态，必要时入户检测风机盘管。",
			"问：电梯困人如何应急？答：请保持冷静并立即按轿厢紧急通话键，我们将同步通知维保单位与安保 5 分钟到场。",
			"问：会议室投影仪或网络故障找谁？答：请告知会议室编号，园区弱电运维专员将携带备用设备尽快到场支持。",
			"问：装修垃圾清运怎么预约？答：需提前一天向园区客服登记清运时间与车辆信息，走指定货运通道进出。",
			"问：地下车库充电桩无法启动怎么办？答：请报出车位编号与桩体编码，运维人员将远程复位或现场检修。",
			"问：维修完成后怎么验收签字？答：师傅完工后将在工单系统发起确认，您核验正常即可完成闭环评价。",
		},
	},
	"notice_confirm": {
		Key:          "notice_confirm",
		Name:         "通知确认",
		VoiceName:    "播报清晰女声",
		Greeting:     "您好，这里是活动与日程通知中心，致电向您确认即将开始的重要安排，请问您现在方便确认吗？",
		SystemPrompt: "你是通知确认语音专员，清晰传达通知事项并明确核实对方是否如期参加、是否需要改期或短信补发地址。",
		SoothingText: "好的，正在为您登记确认结果，请稍候。",
		Objective:    "确认收件人出席意向及改期或补发需求",
		DefaultDID:   "400003",
		SchemaTitle:  "通知回执确认表",
		SchemaSpec: `{"fields":[` +
			`{"key":"attendance","label":"出席确认","type":"enum","options":["准时参加","需改期","无法参加","待定"],"required":true},` +
			`{"key":"attendee_count","label":"参与人数","type":"string"},` +
			`{"key":"need_sms","label":"是否补发短信指引","type":"enum","options":["需要","不需要"]},` +
			`{"key":"remark","label":"备注说明","type":"string"}` +
			`]}`,
		FAQs: []string{
			"问：具体时间和地点在哪里？答：确认后系统可为您补发包含准确时间、楼层与导航定位的短信指引。",
			"问：可以临时更改预约时间吗？答：可以，请告知您期望的备选日期，工作人员核对名额后将为您调整。",
			"问：如果当天不能到场可以委托他人吗？答：一般活动支持同行代签，重要签署事项需本人携带有效证件到场。",
			"问：现场有停车位吗？答：园区地下车库提供访客临停车位，凭通知短信可享 2 小时免费停车。",
			"问：需要提前准备什么材料？答：建议携带本人有效身份证件及预约短信，具体清单以短信通知为准。",
			"问：预计需要多长时间？答：常规日程预计 30 至 60 分钟，建议您提前 10 分钟到达签到。",
			"问：能否改成线上视频参会？答：部分议程支持线上接入，您说明需求后我们将为您登记并发送会议链接。",
			"问：如何取消本次预约？答：您直接告知无法参加，我们将立即释放名额且不产生任何违约费用。",
			"问：没收到确认短信怎么办？答：请核对您的手机号码是否拦截了通知类短信，我们可以为您立即重发。",
			"问：有其他问题联系谁？答：您可随时回拨本通知专线，或告知我们安排人工专员与您对接。",
		},
	},
}

func (p *Portal) handleOnboardingSubroute(w http.ResponseWriter, r *http.Request, ac *authCtx) {
	if p.store == nil {
		writeError(w, r, http.StatusInternalServerError, ErrCodeInternalError, "store unavailable")
		return
	}
	rest := strings.Trim(strings.TrimPrefix(r.URL.Path, "/api/v1/onboarding/"), "/")
	switch {
	case rest == "readiness" && r.Method == http.MethodGet:
		p.handleOnboardingReadiness(w, r, ac)
	case (rest == "pack" || rest == "quick-route") && r.Method == http.MethodPost:
		p.handleOnboardingPack(w, r, ac)
	default:
		writeError(w, r, http.StatusNotFound, ErrCodeNotFound, "unknown onboarding route")
	}
}

func (p *Portal) handleOnboardingReadiness(w http.ResponseWriter, r *http.Request, ac *authCtx) {
	tid := ac.Claims.TID
	trunks, _ := p.store.ListTrunks(r.Context(), tid)
	routes, _ := p.store.ListRoutes(r.Context(), tid)
	calls, _ := p.store.ListCalls(r.Context(), tid, store.CallFilter{Limit: 20})
	creds, _ := p.store.ListProviderCreds(r.Context(), tid, "")

	hasTrunk := false
	for _, tr := range trunks {
		if tr.Enabled {
			hasTrunk = true
			break
		}
	}
	hasCred := false
	for _, c := range creds {
		if c.Enabled {
			hasCred = true
			break
		}
	}
	hasRoute := false
	defaultRouteID := ""
	for _, rt := range routes {
		if rt.Enabled {
			hasRoute = true
			if defaultRouteID == "" {
				defaultRouteID = rt.ID
			}
		}
	}
	hasTestCall := len(calls) > 0
	voiceState := p.inspectTenantVoiceEngine(r.Context(), tid)
	if voiceState.VoiceReady {
		hasCred = true
	}
	ready := hasRoute && (hasCred || p.edition == EditionOnPrem)
	if voiceState.HasLocalOmni {
		ready = hasRoute && voiceState.VoiceReady
	}

	writeJSON(w, http.StatusOK, map[string]any{
		"ready":                     ready,
		"voice_ready":               voiceState.VoiceReady,
		"voice_engine_mode":         voiceState.Mode,
		"has_trunk":                 hasTrunk,
		"has_cred":                  hasCred,
		"has_provider":              hasCred,
		"has_local_omni":            voiceState.HasLocalOmni,
		"has_realtime":              voiceState.HasRealtime,
		"has_asr":                   voiceState.HasASR,
		"has_tts":                   voiceState.HasTTS,
		"has_voice":                 voiceState.HasTTS || voiceState.HasCustomVoice,
		"has_route":                 hasRoute,
		"has_test_call":             hasTestCall,
		"default_route_id":          defaultRouteID,
		"edition":                   p.edition,
		"global_fallback_available": p.edition == EditionOnPrem || p.cfg.LLM != nil,
		"templates": []map[string]string{
			{"key": "gov_hotline", "name": "政务便民热线"},
			{"key": "cs_callback", "name": "客户服务回访"},
			{"key": "park_repair", "name": "园区报修受理"},
			{"key": "notice_confirm", "name": "通知确认"},
		},
	})
}

func resolveOnboardTemplateKey(raw string) string {
	key := strings.ToLower(strings.TrimSpace(raw))
	switch key {
	case "", "cs_callback", "service_followup":
		return "cs_callback"
	case "park_repair", "campus_repair":
		return "park_repair"
	case "gov_hotline":
		return "gov_hotline"
	case "notice_confirm":
		return "notice_confirm"
	default:
		return key
	}
}

func nullableText(s string) any {
	if strings.TrimSpace(s) == "" {
		return nil
	}
	return strings.TrimSpace(s)
}

func (p *Portal) handleOnboardingPack(w http.ResponseWriter, r *http.Request, ac *authCtx) {
	if ac.Claims.Role != "org_admin" && ac.Claims.Role != "supervisor" {
		writeError(w, r, http.StatusForbidden, ErrCodeForbidden, "org_admin or supervisor required")
		return
	}
	var req struct {
		PackID   string `json:"pack_id"`
		Template string `json:"template"`
		DID      string `json:"did"`
		TrunkID  string `json:"trunk_id"`
		VoiceID  string `json:"voice_id"`
	}
	if err := json.Unmarshal(ac.RawBody, &req); err != nil {
		writeError(w, r, http.StatusBadRequest, ErrCodeBadRequest, "invalid onboarding pack json")
		return
	}
	rawKey := nonEmptyOr(req.Template, req.PackID)
	tplKey := resolveOnboardTemplateKey(rawKey)
	tpl, ok := onboardTemplates[tplKey]
	if !ok {
		writeError(w, r, http.StatusBadRequest, ErrCodeBadRequest, "unsupported onboarding template")
		return
	}

	tid := strings.TrimSpace(ac.Claims.TID)
	trunkID := strings.TrimSpace(req.TrunkID)
	if trunkID == "" {
		if trunks, tErr := p.store.ListTrunks(r.Context(), tid); tErr == nil {
			for _, tr := range trunks {
				if tr.Enabled {
					trunkID = tr.ID
					break
				}
			}
		}
	}

	reqVoiceID := strings.TrimSpace(req.VoiceID)
	scID := "sc_tpl_" + tpl.Key
	schID := "sch_tpl_" + tpl.Key
	kbID := "kb_tpl_" + tpl.Key
	rtID := "rt_tpl_" + tpl.Key
	did := nonEmptyOr(req.DID, tpl.DefaultDID)
	normSpec, schemaFields := store.NormalizeSchemaSpec(json.RawMessage(tpl.SchemaSpec))

	chunks := make([]store.KBChunk, 0, len(tpl.FAQs))
	for i, faq := range tpl.FAQs {
		chunks = append(chunks, store.KBChunk{
			ID:      fmt.Sprintf("%s_c%02d", kbID, i+1),
			DocID:   kbID,
			Seq:     i + 1,
			Heading: tpl.Name,
			Content: faq,
		})
	}

	var voice store.Voice
	var speechCfg store.SpeechCfg
	var schema store.Schema
	var kbDoc store.KBDoc
	var route store.Route

	tplGender := "female"
	tplSpeaker := "Serena"
	if tpl.Key == "park_repair" {
		tplGender = "male"
		tplSpeaker = "Uncle_Fu"
	}

	err := p.store.WithTx(r.Context(), tid, func(tx pgx.Tx) error {
		// 1. Honor optional voice_id from Step 3, or upsert preset template voice.
		useExisting := false
		if reqVoiceID != "" {
			if qErr := tx.QueryRow(r.Context(), `
				SELECT tenant_id, id, name, speaker_ref, phrase, seal_hash, snr_db::float8, enabled,
				       role, embedding, cosine_min, auth_doc_hash, source_kind, engine_kind,
				       target_model, gender, lang, created_at
				FROM voices
				WHERE tenant_id = $1 AND id = $2
			`, tid, reqVoiceID).Scan(
				&voice.TenantID, &voice.ID, &voice.Name, &voice.SpeakerRef, &voice.Phrase,
				&voice.SealHash, &voice.SNRdB, &voice.Enabled,
				&voice.Role, &voice.Embedding, &voice.CosineMin, &voice.AuthDocHash,
				&voice.SourceKind, &voice.EngineKind, &voice.TargetModel, &voice.Gender, &voice.Lang,
				&voice.CreatedAt,
			); qErr == nil {
				useExisting = true
			}
		}
		if !useExisting {
			if qErr := tx.QueryRow(r.Context(), `
				INSERT INTO voices (
					tenant_id, id, name, speaker_ref, phrase, seal_hash, snr_db, enabled,
					role, embedding, cosine_min, auth_doc_hash,
					source_kind, engine_kind, gender, lang
				) VALUES (
					$1, $2, $3, $4, $5, '', 0::float8, true,
					'tts_clone', NULL, 0.78, '',
					'preset', 'local_qwen3', $6, 'zh-CN'
				)
				ON CONFLICT (tenant_id, id) DO UPDATE SET
					name = EXCLUDED.name,
					speaker_ref = EXCLUDED.speaker_ref,
					phrase = EXCLUDED.phrase,
					enabled = EXCLUDED.enabled,
					role = EXCLUDED.role,
					source_kind = 'preset',
					engine_kind = EXCLUDED.engine_kind
				RETURNING tenant_id, id, name, speaker_ref, phrase, seal_hash, snr_db::float8, enabled,
				          role, embedding, cosine_min, auth_doc_hash, source_kind, engine_kind,
				          target_model, gender, lang, created_at
			`, tid, "vc_tpl_"+tpl.Key, tpl.VoiceName, tplSpeaker, tpl.Greeting, tplGender).Scan(
				&voice.TenantID, &voice.ID, &voice.Name, &voice.SpeakerRef, &voice.Phrase,
				&voice.SealHash, &voice.SNRdB, &voice.Enabled,
				&voice.Role, &voice.Embedding, &voice.CosineMin, &voice.AuthDocHash,
				&voice.SourceKind, &voice.EngineKind, &voice.TargetModel, &voice.Gender, &voice.Lang,
				&voice.CreatedAt,
			); qErr != nil {
				return fmt.Errorf("upsert voice: %w", qErr)
			}
		}

		// 2. Upsert speech_cfg (clearing previous default)
		if _, cErr := tx.Exec(r.Context(), `
			UPDATE speech_cfg
			SET is_default = false, updated_at = NOW()
			WHERE tenant_id = $1 AND id <> $2 AND is_default = true
		`, tid, scID); cErr != nil {
			return fmt.Errorf("clear previous default speech_cfg: %w", cErr)
		}
		var hotwordsRaw string
		if qErr := tx.QueryRow(r.Context(), `
			INSERT INTO speech_cfg (
				tenant_id, id, code, name, is_default, asr_kind, asr_url,
				tts_kind, tts_url, speed, silence_ms, barge_ms, hotwords,
				voice_id, system_prompt, greeting, soothing_text, objective, strict_cascade
			) VALUES (
				$1, $2, $3, $4, true, 'local', 'http://127.0.0.1:8001',
				'local', 'http://127.0.0.1:8002', 1.00::float8, 600, 160, '[]'::jsonb,
				$5, $6, $7, $8, $9, false
			)
			ON CONFLICT (tenant_id, id) DO UPDATE SET
				code = EXCLUDED.code,
				name = EXCLUDED.name,
				is_default = EXCLUDED.is_default,
				voice_id = EXCLUDED.voice_id,
				system_prompt = EXCLUDED.system_prompt,
				greeting = EXCLUDED.greeting,
				soothing_text = EXCLUDED.soothing_text,
				objective = EXCLUDED.objective,
				updated_at = NOW()
			RETURNING tenant_id, id, code, name, is_default, asr_kind, asr_url,
			          tts_kind, tts_url, speed::float8, silence_ms, barge_ms, hotwords::text,
			          voice_id, system_prompt, greeting, soothing_text, objective, strict_cascade,
			          created_at, updated_at
		`, tid, scID, tpl.Key, tpl.Name+"话术配置",
			voice.ID, tpl.SystemPrompt, tpl.Greeting, tpl.SoothingText, tpl.Objective,
		).Scan(
			&speechCfg.TenantID, &speechCfg.ID, &speechCfg.Code, &speechCfg.Name, &speechCfg.IsDefault,
			&speechCfg.ASRKind, &speechCfg.ASRURL, &speechCfg.TTSKind, &speechCfg.TTSURL,
			&speechCfg.Speed, &speechCfg.SilenceMS, &speechCfg.BargeMS, &hotwordsRaw,
			&speechCfg.VoiceID, &speechCfg.SystemPrompt, &speechCfg.Greeting, &speechCfg.SoothingText,
			&speechCfg.Objective, &speechCfg.StrictCascade, &speechCfg.CreatedAt, &speechCfg.UpdatedAt,
		); qErr != nil {
			return fmt.Errorf("upsert speech_cfg: %w", qErr)
		}
		_ = json.Unmarshal([]byte(hotwordsRaw), &speechCfg.Hotwords)

		// 3. Upsert schema
		var specRaw string
		if qErr := tx.QueryRow(r.Context(), `
			INSERT INTO schemas (
				tenant_id, id, code, title, version, spec, need_evidence
			) VALUES (
				$1, $2, $3, $4, 1, $5::text::jsonb, true
			)
			ON CONFLICT (tenant_id, code, version) DO UPDATE SET
				title = EXCLUDED.title,
				spec = EXCLUDED.spec,
				need_evidence = EXCLUDED.need_evidence,
				updated_at = NOW()
			RETURNING tenant_id, id, code, title, version, spec::text, need_evidence, created_at, updated_at
		`, tid, schID, tpl.Key, tpl.SchemaTitle, string(normSpec)).Scan(
			&schema.TenantID, &schema.ID, &schema.Code, &schema.Title, &schema.Version,
			&specRaw, &schema.NeedEvidence, &schema.CreatedAt, &schema.UpdatedAt,
		); qErr != nil {
			return fmt.Errorf("put schema: %w", qErr)
		}
		schema.Spec = json.RawMessage(specRaw)

		// 4. Upsert kb_doc + kb_chunks
		var cfgRaw string
		if qErr := tx.QueryRow(r.Context(), `
			INSERT INTO kb_docs (
				tenant_id, id, title, kind, raw_text, chunk_cfg, chunk_cnt, idx_state
			) VALUES (
				$1, $2, $3, 'faq', $4, '{}'::jsonb, $5, 'ready'
			)
			ON CONFLICT (tenant_id, id) DO UPDATE SET
				title = EXCLUDED.title,
				kind = EXCLUDED.kind,
				raw_text = EXCLUDED.raw_text,
				chunk_cnt = EXCLUDED.chunk_cnt,
				idx_state = EXCLUDED.idx_state,
				updated_at = NOW()
			RETURNING tenant_id, id, title, kind, raw_text, chunk_cfg::text, chunk_cnt, idx_state, created_at, updated_at
		`, tid, kbID, tpl.Name+"高频问答库", strings.Join(tpl.FAQs, "\n"), len(chunks)).Scan(
			&kbDoc.TenantID, &kbDoc.ID, &kbDoc.Title, &kbDoc.Kind, &kbDoc.RawText,
			&cfgRaw, &kbDoc.ChunkCnt, &kbDoc.IdxState, &kbDoc.CreatedAt, &kbDoc.UpdatedAt,
		); qErr != nil {
			return fmt.Errorf("upsert kb_doc: %w", qErr)
		}
		kbDoc.ChunkCfg = json.RawMessage(cfgRaw)
		if _, dErr := tx.Exec(r.Context(), `DELETE FROM kb_chunks WHERE tenant_id = $1 AND doc_id = $2`, tid, kbDoc.ID); dErr != nil {
			return fmt.Errorf("clear kb_chunks: %w", dErr)
		}
		for _, ch := range chunks {
			ftsSource := strings.TrimSpace(ch.Heading + " " + ch.Content)
			if _, iErr := tx.Exec(r.Context(), `
				INSERT INTO kb_chunks (
					tenant_id, id, doc_id, seq, heading, faq_q, content, fts
				) VALUES (
					$1, $2, $3, $4, $5, $6, $7, to_tsvector('simple', $8)
				)
			`, tid, ch.ID, kbDoc.ID, ch.Seq, ch.Heading, ch.FAQQ, ch.Content, ftsSource); iErr != nil {
				return fmt.Errorf("insert kb_chunk seq=%d: %w", ch.Seq, iErr)
			}
		}

		// 5. Bind route
		if qErr := tx.QueryRow(r.Context(), `
			INSERT INTO routes (
				tenant_id, id, code, name, direction, did,
				trunk_id, speech_id, schema_id, voice_id,
				kb_id, group_id, greeting, system_prompt, soothing_text, auto_extract, enabled
			) VALUES (
				$1, $2, $3, $4, 'inbound', $5,
				$6, $7, $8, $9,
				$10, '', $11, $12, $13, true, true
			)
			ON CONFLICT (tenant_id, code) DO UPDATE SET
				name = EXCLUDED.name,
				direction = EXCLUDED.direction,
				did = EXCLUDED.did,
				trunk_id = EXCLUDED.trunk_id,
				speech_id = EXCLUDED.speech_id,
				schema_id = EXCLUDED.schema_id,
				voice_id = EXCLUDED.voice_id,
				kb_id = EXCLUDED.kb_id,
				greeting = EXCLUDED.greeting,
				system_prompt = EXCLUDED.system_prompt,
				soothing_text = EXCLUDED.soothing_text,
				auto_extract = EXCLUDED.auto_extract,
				enabled = EXCLUDED.enabled,
				updated_at = NOW()
			RETURNING tenant_id, id, code, name, direction, did,
			          COALESCE(trunk_id, ''), COALESCE(speech_id, ''), COALESCE(schema_id, ''), COALESCE(voice_id, ''),
			          kb_id, group_id, greeting, system_prompt, soothing_text, auto_extract, enabled, created_at, updated_at
		`, tid, rtID, tpl.Key, tpl.Name+"默认路由", did,
			nullableText(trunkID), nullableText(speechCfg.ID), nullableText(schema.ID), nullableText(voice.ID),
			kbDoc.ID, tpl.Greeting, tpl.SystemPrompt, tpl.SoothingText,
		).Scan(
			&route.TenantID, &route.ID, &route.Code, &route.Name, &route.Direction, &route.DID,
			&route.TrunkID, &route.SpeechID, &route.SchemaID, &route.VoiceID,
			&route.KBID, &route.GroupID, &route.Greeting, &route.SystemPrompt, &route.SoothingText,
			&route.AutoExtract, &route.Enabled, &route.CreatedAt, &route.UpdatedAt,
		); qErr != nil {
			return fmt.Errorf("bind route: %w", qErr)
		}
		return nil
	})
	if err != nil {
		writeError(w, r, http.StatusInternalServerError, ErrCodeInternalError, err.Error())
		return
	}

	_ = p.store.AppendAudit(r.Context(), tid, store.AuditEntry{
		ActorID:    ac.Claims.UID,
		ActorRole:  ac.Claims.Role,
		DeviceID:   ac.Claims.DID,
		AuthFactor: ac.AuthFactor,
		Action:     "onboarding.apply_pack",
		TargetKind: "route",
		TargetID:   route.ID,
		IPAddr:     clientIPFromRequest(r),
		Detail:     json.RawMessage(fmt.Sprintf(`{"template":%q,"kb_chunks":%d}`, tpl.Key, len(chunks))),
	})

	if schemaFields == nil {
		schemaFields = []store.SchemaFieldSpec{}
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"applied":       true,
		"template":      tpl.Key,
		"pack_id":       nonEmptyOr(req.PackID, tpl.Key),
		"name":          tpl.Name,
		"voice":         voice,
		"speech_cfg":    speechCfg,
		"schema":        schema,
		"schema_id":     schema.ID,
		"schema_fields": schemaFields,
		"kb_doc":        kbDoc,
		"kb_chunks":     len(chunks),
		"route":         route,
		"route_id":      route.ID,
	})
}
