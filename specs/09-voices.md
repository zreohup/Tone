# 09-voices：云端三商与开源四引擎三模态音色工坊、总后台音色穿透与通话闭环

> **所属总纲**：根目录 `SPEC.md` · `GEMINI.md` · `specs/00-index.md` ～ `specs/08-closeout.md`
> **基线锚点**：`main @ 9bb859d`（Wave 10 提交基线，7 个存量迁移 `001`～`007`，23 张强制 RLS 业务表，15 个 `tone_sys` 受控窄函数，只读上游 `./ds-bot` 锁定 `f45bf59`）
> **核心使命**：在不破坏现有 10 秒活体授权声纹克隆防线的前提下，打通**开源本地四引擎**（蚂蚁百灵 `local_ming`、通义千问 `local_qwen3`、模思开源 `local_moss`、通义语音 `local_cosy`）与**商业云端三引擎**（`moss_cloud`、`doubao_cloud`、`bailian_cloud`）共 **7 大引擎**的三模态音色获取（`preset` 官方预置 / `designed` 一句话设计 / `cloned` 真人授权克隆）、51-bit BCH 盲水印试听、固化入库、平台总后台第 10 维「音色与模型资产台账」穿透治理，以及通话期 `< 100ms` 跨引擎降级自愈全链路闭环（可选 -> 可得 -> 可用 -> 可治理）。

## 1. 设计目标与生产痛点根治

政企与商业机构生产交付中，一线员工与业务负责人往往因隐私顾虑或合规制度拒绝录制个人 10 秒活体声纹（`cloned`）。同时，存量代码在 `public.voices`、`routes.voice_id`、实时通话驱动（`CascadeDriver`、`MOSSDriver`、`DoubaoDriver`、`BailianDriver`）与平台总后台 `org-detail.tsx` 之间存在四处断层：

1. **缺乏零生物特征采集的音色获取路径与轻量全能开源底座**：此前仅支持 10 秒活体录音克隆，既未覆盖「直接选用开源或云端官方预置音色」，也未覆盖「一句话文本描述生成全新合成音色」，更缺少像蚂蚁百灵 `inclusionAI/Ming-3.0-tts-0.5B` 这样单卡超小显存即可单模型包揽「内置音色 + 一句话音色设计 + 零样本克隆 + 导演副语言与方言控制」的开源方案。
2. **库表主键与上游引擎声纹标识未解耦**：路由表 `routes.voice_id` 与话术表 `speech_cfg.voice_id` 存放库表主键 `vc_xxx`，而上游实时驱动与本地 TTS 需要的是引擎专属 `speaker_ref` 或 24kHz 参考音频锚点字节（且不同开源模型原生采样率存在 `44.1 kHz` 与 `24 kHz` 差异）。
3. **跨引擎故障切换音色断层**：当绑定云端定制音色的会话在 `< 100ms` 内降级至本地 `CascadeDriver` 时，若将云端专属 `voice_id` 原样传给本地 TTS 会触发 `HTTP 400` 或静音。
4. **总后台缺少组织级音色与模型台账穿透**：平台总后台单组织结构化穿透面板（`ui/src/ops/org-detail.tsx`）此前仅覆盖概览、通话线索、成员终端、路由知识库 4 个页签，尚未直观呈现该企业生效了哪些本地或云端音色模型，以及预置、一句话设计、真人克隆三类音色资产分别是什么。

本规格一次性补齐上述四环，且严守 `scripts/lint.sh` 全部五道静态门禁（文件名去扩展名 `<= 20` 字符、14 个一级扁平 `internal/` 包边界、零违禁词、零斜杠拼接标题、未登录首屏 JS `<= 245,000 B` 且入口 `index-*.js <= 80 KB`）。

## 2. 本地主控智能体实证裁决权

仓库实时源码、SQL 迁移基线与上游接口实测响应为最高权威事实源：

1. 若工作区已存在部分 Wave 11 先行落盘代码，主控智能体（Agent-00）拥有完整实证盘点与无损接管裁决权：对已满足本规格契约的实现直接纳管复用，对新增或增量部分（如蚂蚁百灵 `local_ming` 第 7 引擎、`44.1kHz -> 24kHz` 自动重采样、`:8005` 嗅探、总后台 `biz.go` 与 `org-detail.tsx` 第 10 维音色穿透等）精准增量合入，杜绝推倒重来式无效覆写。
2. 所有新增文件名与目录名去扩展名长度必须严格 `<= 20` 字符，所有 Go 代码严格落在既有 14 个 `internal/` 一级包内（禁止新建任何二级代码目录）。

## 3. 数据库无损演进契约 (`migrations/008_voice_studio.sql`)

文件名去扩展名 `008_voice_studio`（16 字符 `<= 20`），不新增任何 `public` 业务表（维持 23 张强制 RLS 业务表基线），对 `public.voices` 执行幂等扩列、历史数据平滑归类与 7 引擎约束升级（对 `voices_engine_kind_chk` 采用 `DROP CONSTRAINT IF EXISTS` 后重建，确保从 6 引擎草稿或存量库均可 100% 幂等升级至 7 引擎）：

```sql
ALTER TABLE public.voices ADD COLUMN IF NOT EXISTS source_kind    TEXT NOT NULL DEFAULT 'cloned';
ALTER TABLE public.voices ADD COLUMN IF NOT EXISTS engine_kind    TEXT NOT NULL DEFAULT 'local_cosy';
ALTER TABLE public.voices ADD COLUMN IF NOT EXISTS target_model   TEXT NOT NULL DEFAULT '';
ALTER TABLE public.voices ADD COLUMN IF NOT EXISTS voice_prompt   TEXT NOT NULL DEFAULT '';
ALTER TABLE public.voices ADD COLUMN IF NOT EXISTS preview_text   TEXT NOT NULL DEFAULT '';
ALTER TABLE public.voices ADD COLUMN IF NOT EXISTS ref_wav_path   TEXT NOT NULL DEFAULT '';
ALTER TABLE public.voices ADD COLUMN IF NOT EXISTS ref_transcript TEXT NOT NULL DEFAULT '';
ALTER TABLE public.voices ADD COLUMN IF NOT EXISTS gender         TEXT NOT NULL DEFAULT 'female';
ALTER TABLE public.voices ADD COLUMN IF NOT EXISTS lang           TEXT NOT NULL DEFAULT 'zh-CN';
ALTER TABLE public.voices ADD COLUMN IF NOT EXISTS tags           TEXT[] NOT NULL DEFAULT '{}';
ALTER TABLE public.voices ADD COLUMN IF NOT EXISTS fallback_id    TEXT NOT NULL DEFAULT '';
ALTER TABLE public.voices ADD COLUMN IF NOT EXISTS meta           JSONB NOT NULL DEFAULT '{}'::jsonb;

-- 添加完整性约束前，先对历史无授权哈希或低信噪比的旧种子记录无损归类为 preset，确保空库与存量库 100% 幂等升级
UPDATE public.voices
SET
  source_kind = 'preset',
  speaker_ref = CASE WHEN length(trim(speaker_ref)) = 0 THEN id ELSE speaker_ref END
WHERE source_kind = 'cloned'
  AND (length(trim(auth_doc_hash)) = 0 OR snr_db < 15.0);

ALTER TABLE public.voices DROP CONSTRAINT IF EXISTS voices_source_kind_chk;
ALTER TABLE public.voices ADD CONSTRAINT voices_source_kind_chk
  CHECK (source_kind IN ('preset', 'designed', 'cloned'));

ALTER TABLE public.voices DROP CONSTRAINT IF EXISTS voices_engine_kind_chk;
ALTER TABLE public.voices ADD CONSTRAINT voices_engine_kind_chk
  CHECK (engine_kind IN (
    'local_cosy',
    'local_qwen3',
    'local_moss',
    'local_ming',
    'moss_cloud',
    'doubao_cloud',
    'bailian_cloud'
  ));

ALTER TABLE public.voices DROP CONSTRAINT IF EXISTS voices_gender_chk;
ALTER TABLE public.voices ADD CONSTRAINT voices_gender_chk
  CHECK (gender IN ('female', 'male', 'neutral'));

ALTER TABLE public.voices DROP CONSTRAINT IF EXISTS voices_source_integrity_chk;
ALTER TABLE public.voices ADD CONSTRAINT voices_source_integrity_chk CHECK (
  (source_kind = 'cloned'   AND length(trim(auth_doc_hash)) > 0 AND snr_db >= 15.0)
  OR (source_kind = 'preset'   AND length(trim(speaker_ref)) > 0)
  OR (source_kind = 'designed' AND length(trim(voice_prompt)) > 0
      AND (length(trim(speaker_ref)) > 0 OR length(trim(ref_wav_path)) > 0))
);

CREATE INDEX IF NOT EXISTS idx_voices_tenant_source_engine
  ON public.voices (tenant_id, enabled, source_kind, engine_kind);
```

## 4. 开源本地四引擎协议契约 (`internal/speech/`)

针对内网离线部署（`EDITION=onprem` / `TONE_NET_MODE=onprem`）与分离式内网 GPU 算力机拓扑，统一采用 **「Design-then-Freeze（设计即拉回固化 24kHz 音频锚点）」** 无状态架构：
- 设计定稿入库时，`toned` 将选中的纯净参考干声（5~8 秒，统一归一化为 **24kHz 单声道 16-bit LE PCM WAV**，不含试听盲水印）拉回 `toned` 所在主机的持久化卷 `${TONE_AUDIO_DIR}/voices/{tenant_id}/{voice_id}.wav` 原子落盘，计算 SHA-256 写入 `seal_hash`，并记录 `ref_transcript`。
- 远端 GPU 推理节点保持 100% 无状态（无需挂载共享 NFS 卷）；通话期既可由原生成引擎流式合成，也可跨开源引擎由 `Ming-3.0-tts`、`Qwen3-TTS-Base`、`MOSS-TTS-Realtime` 或 `Fun-CosyVoice3` `zero_shot` 直接消费该 24kHz 参考音频锚点。

### 4.1 `local_ming`（蚂蚁百灵 `inclusionAI/Ming-3.0-tts` 家族，`internal/speech/tts_ming.go`）
同时适配稠密超轻量版 **`Ming-3.0-tts-0.5B`**（单卡极小显存四合一首选）与基于 **`Ling V3` MoE 架构的 `Ming-3.0-tts-tiny`（`7.9B-A1.3B` 激活参数，支持 `SGLang-Omni` 等标准 OpenAI `/v1/audio/speech` 服务化部署）**：
1. **官方内置中英预置音色目录（`preset`）**：
   - 内置 `lingguang`（灵光，蚂蚁百灵官方中英自然亲和预置）等内置中英及川粤方言预置发音人清单，并支持与 `GET {ming_tts_url}/v1/voices` 动态合并。
2. **一句话自然语言音色设计（`designed`）**：
   - 支持 `POST {ming_tts_url}/v1/voice-design` 及 OpenAI 兼容 `POST {ming_tts_url}/v1/audio/speech`（任务模式 `task: "voice_design"` + `instructions: voice_prompt`），单次循环采样产出 `1..3` 组候选切片。
3. **零样本克隆与实时流式合成（`cloned` / `zero_shot`）**：
   - 调用 `POST {ming_tts_url}/v1/audio/speech`（`response_format: "pcm"` 或 `"wav"`），`preset` 模式传 `voice: speaker_ref`；`designed` 与 `cloned` 模式从 `VoiceRefCache` 读取内存参考音频编码为 `data:audio/wav;base64,...` 注入 `ref_audio` 并附带 `ref_text` 流式返回音频帧。
4. **导演模式参数互斥硬校验（`ErrMingTaskConflict`）**：
   - 严格遵循 `Ming-3.0-tts` 官方约束：当 `meta.ming_mode == "freeform"`（启用导演自由风格控制及呼吸、轻咳、叹气、笑声、犹豫、确认等 14 种副语言内联标签）时，**严禁在请求载荷中混传 `voice_design`、内置预置 `voice`、显式情绪/语速/音高属性或川渝/粤语方言字段**；Go 客户端必须在序列化请求前执行确定性互斥校验与冲突字段隔离（无参考音频时允许导演指令选声，有参考音频时跟随 `ref_audio` 声纹）。
5. **44.1 kHz 原生采样率自动抗混叠重采样对齐**：
   - `Ming-3.0-tts` 默认输出 **44.1 kHz（`44100 Hz`）** 单声道音频。`tts_ming.go` 必须自动解析 WAV `fmt ` 块采样率或 HTTP 响应头 `X-Sample-Rate`（未声明 raw PCM 时默认按客户端协商采样率或 `44100 Hz` 处理），在固化锚点与送入 `CascadeDriver` 24kHz 流水线前无损重采样至 **`24000 Hz` 16-bit LE PCM**（再由电话网关多相 FIR 下采样至 `8000 Hz` G.711），彻底杜绝跨采样率导致的语速变慢与音高失真。

### 4.2 `local_qwen3`（通义千问 `Qwen3-TTS-12Hz` 开源家族，`internal/speech/tts_qwen3.go`）
1. **官方预置音色目录（`CustomVoice`）**：内置 9 款官方预置音色并与 `GET {qwen_tts_url}/v1/voices` 动态合并：`Serena`、`Vivian`、`Uncle_Fu`、`Dylan`、`Eric`、`Ryan`、`Aiden`、`Ono_Anna`、`Sohee`。
2. **一句话音色设计（`1.7B-VoiceDesign`）**：`POST {qwen_tts_url}/v1/voice-design`（兼容带 `instruct` 的 `/v1/audio/speech`），传入 `voice_prompt`、`preview_text`、`language`、`candidates: 1..3`、`sample_rate: 24000`。
3. **实时流式合成（`Base` / `CustomVoice`）**：`preset` 走 `/v1/audio/speech`（`voice: speaker_ref`）；`designed` 与 `cloned` 携带内存预热的参考音频与 `ref_text` 调用 `/v1/audio/speech/clone` 流式输出 24kHz `pcm_s16le`。

### 4.3 `local_moss`（模思 `OpenMOSS` 开源家族，`internal/speech/tts_moss_oss.go`）
1. **一句话音色设计（`OpenMOSS/MOSS-VoiceGenerator`）**：`POST {moss_oss_url}/v1/voice/generations`，传入 `instruction`、`text`、`n: 1..3`、`response_format: "wav"`、`sample_rate: 24000`，定稿后固化 24kHz WAV 锚点。
2. **预置发现与实时流式合成（`MOSS-TTS-Realtime` / `MOSS-TTS-v1.5`）**：`GET {moss_oss_url}/v1/voices`（兼容 `/speakers`）发现预置音色；`POST {moss_oss_url}/v1/audio/speech` 流式输出 24kHz PCM，`designed` 传入内存缓存的 `reference_audio` + `reference_text`。

### 4.4 `local_cosy` 与零磁盘阻塞内存缓存（`internal/speech/pipeline.go` + `voice_cache.go`）
1. **预置与指令合成**：`FunAudioLLM/Fun-CosyVoice3` 支持 `GET {cosy_url}/v1/voices`、`/inference_sft`、`/inference_instruct` 与 `/inference_zero_shot`。
2. **`VoiceRefCache`（`internal/speech/voice_cache.go`）**：并发安全 LRU 参考音频字节缓存（上限 128 条 / 32 MB，键 `(tenant_id, voice_id, seal_hash)`）。首次命中加载归一化后的 24kHz WAV 并校验 SHA-256 `seal_hash`，后续通话每句 TTS 切片直接从内存读取字节送入 `local_ming` / `local_qwen3` / `local_moss` / `local_cosy`，热路径磁盘 I/O 为 **0**。

## 5. 商业云端三引擎协议契约 (`internal/speech/voice_cloud.go`)

所有云端调用强制遵守：
- `EDITION=onprem` 或 `TONE_NET_MODE=onprem` 时硬件级阻断一切公网音色目录查询与公网音色设计请求；
- 凭据统一经 `TenantSpeechRouter` 四级治理锁决策并通过 `seal.Vault.BorrowSecret` 在闭包内瞬时解封，用毕清零；
- 出网客户端统一经 `netPolicy.SafeHTTPClient` 防 SSRF。

1. **阿里云百炼 (`bailian_cloud`)**：内置 `longxiaochun_v2`、`longwan_v2`、`longcheng_v2`、`longhua_v2`、`longshu_v2`、`Cherry`、`Serena`、`Ethan`、`Chelsie` 等精选音色并支持 `list_voice` 同步定制音色；音色设计调用 `POST https://dashscope.aliyuncs.com/api/v1/services/audio/tts/customization`（`model: "voice-enrollment"`, `input.action: "create_voice"`），解析 `output.voice_id` 与 `output.preview_audio.data`，直通 `BailianDriver`。
2. **火山引擎豆包语音 (`doubao_cloud`)**：内置多场景客服、亲和回访、商务男声及方言预置 `speaker` 清单；音色设计调用 `POST https://openspeech.bytedance.com/api/v3/tts/voice_design`（支持 `extra.voice_design_url` 覆盖），从 `BorrowSecret` 自动装配 `X-Api-App-Id`、`X-Api-Access-Key`、`X-Api-Resource-Id`，返回持久化 `speaker_id` 与预览 WAV，直通 `DoubaoDriver` V3 `StartSession(100)`。
3. **MOSS 开放平台 (`moss_cloud`)**：`GET {moss_http_base}/v1/audio/voices` 动态拉取并合并官方精选清单；音色设计调用 `POST {moss_http_base}/v1/audio/voice/generations`（`MOSS-Voice-Design 2.0`）产出多候选音频，确认入库时调用 `POST {moss_http_base}/v1/audio/voices` 注册持久化 `voice_id` 并同步落盘本地 24kHz WAV 备份锚点供断网接管，直通 `MOSSDriver`。

## 6. 统一音色工坊 REST API 与总后台第 10 维穿透契约 (`internal/api/`)

### 6.1 租户子后台音色工坊 API (`internal/api/voices_api.go` + `admin.go`)
保留既有 `GET /api/v1/voices`、`POST /api/v1/voices/challenge`、`POST /api/v1/voices`（活体克隆）、`POST /api/v1/voices/{id}/revoke` 零回归，新增并升级以下端点（`engine` 参数全量支持 `all|local_ming|local_qwen3|local_moss|local_cosy|moss_cloud|doubao_cloud|bailian_cloud`）：
1. `GET /api/v1/voices/catalog?engine=&lang=&gender=`：聚合当前环境下 7 大引擎的预置音色目录（含 `engine_ready` 与 `adopted_voice_id`）。
2. `POST /api/v1/voices/catalog/preview`：调用目标引擎合成试听音频（`local_ming` 自动重采样至 24kHz），经 `seal.EmbedLeftQIM` **强制嵌入 51-bit BCH 租户盲水印**后返回 `audio/wav`（单租户限流 15 次/分钟，文本上限 120 字）。
3. `POST /api/v1/voices/adopt-preset`：幂等将选中的预置音色写入 `public.voices`（`source_kind = 'preset'`，无需 `auth_doc_hash`）。
4. `POST /api/v1/voices/design`：校验 `voice_prompt`（`8..400` 字符，拦截公众人物姓名仿冒与路径穿越）与 `preview_text`（`6..180` 字符），生成 `1..3` 组候选；原始纯净 24kHz 归一化干声仅存入 15 分钟瞬态池（`tone:vdesign:{tenant_id}:{design_token}`，TTL 900s），返回给前端的 `preview_wav_b64` **必须先经 `seal.EmbedLeftQIM` 嵌入 51-bit BCH 盲水印**。
5. `POST /api/v1/voices/design/commit`：从瞬态池取出选中候选的原始纯净 24kHz 干声与 `speaker_ref`，原子落盘 `${TONE_AUDIO_DIR}/voices/{tenant_id}/{voice_id}.wav`、计算 `seal_hash`、预热 `VoiceRefCache`、写入 `public.voices`（`source_kind = 'designed'`）、销毁 `design_token` 并记录审计事件 `voice.designed.committed`。
6. `POST /api/v1/voices/{id}/preview`：统一走与真实电话一致的 `ResolveCallVoice` 解析链路合成试听音频，嵌入 51-bit BCH 盲水印返回 `audio/wav`。

### 6.2 平台总后台第 10 维「音色与模型资产台账」穿透契约 (`internal/api/biz.go` + `admin.go`)
扩展 `handleOpsTenantDrilldown`（同时覆盖云端 `super_admin` 与内网 `:8081` 多分支总控）：
1. **`GET /api/v1/ops/tenants/{tenant_id}/voices`**：
   - **强制跨租户审计**：每次请求均追加 `Action: "ops.drilldown.voices"` 审计日志（记录操作人、角色、设备、IP 与 `grant_active`）。
   - **`voices_summary`（同步注入 `case "overview"` 响应）**：统计 `effective_model_count`、`total_voice_count`、`enabled_voice_count`、`preset_count`、`designed_count`、`cloned_count`、`local_anchor_count`、`bound_route_count`。
   - **`model_pool`（组织生效语音与音色模型池）**：聚合该组织在 `speech_creds` 下的模型条目（覆盖全部 7 大引擎类型）并按 `TenantSpeechRouter` 四级治理锁计算 `effective` 生效态与 `capabilities`（如 `local_ming` 标注 `["preset","designed","cloned","director_mode"]`）。**安全红线**：`SecretEnc` 与 `DEKWrap` 物理不进响应结构体；未持 4 小时 `X-Tone-Support-Grant` 排障授权码（`masked == true`）且 `managed_by == "tenant"` 时，将私有内网主机段掩码为 `http://***.***.x.x:8005`。
   - **`voices`（三模态音色资产逐条台账）**：返回每条音色的 `id`、`name`、`source_kind`、`engine_kind`、`target_model`、`speaker_ref`、`gender`、`lang`、`tags`、`enabled`、`snr_db`、`has_local_anchor`（由 `ref_wav_path != ""` 推导，**严禁在任何 API 响应中暴露宿主机物理路径 `ref_wav_path`**）、`fallback_id`、`is_default_speech`、`bound_routes`。当 `masked == true` 时，`designed` 音色的 `voice_prompt` 与 `preview_text` 仅保留前 6 个字符加 `***` 掩码，`cloned` 音色的 `phrase` 置空且 `auth_doc_hash` / `seal_hash` 仅保留前 8 位十六进制摘要；持合法 4 小时排障授权码时解锁完整提示词与合规哈希。
2. **`POST /api/v1/ops/tenants/{tenant_id}/voices/{voice_id}/preview`（排障授权门控试听）**：
   - 仅当请求头携带有效 `X-Tone-Support-Grant`（`checkTenantSupportGrant == true`）时放行；无授权码一律返回 `403 Forbidden`。
   - 放行时调用 `ResolveCallVoice` 合成并经 `seal.EmbedLeftQIM` 嵌入 51-bit BCH 审计盲水印返回 `audio/wav`，同时写入 `Action: "ops.drilldown.voice_preview"` 审计日志。

## 7. 通话期全链路音色解析与 `< 100ms` 跨引擎降级自愈 (`internal/speech/voice_resolve.go`)

在 `cmd/toned/media_ws.go`（SIP 呼入/呼出与浏览器 Web 回环试拨）与 `:18080/v1/voice/dispatch`（`internal/api/proxy.go`）统一接入 `ResolveCallVoice`：
1. **解析优先级链**：呼入/外呼路由 `routes.voice_id` > 外呼任务指定 `voice_id` > 租户默认 `speech_cfg.voice_id` > 租户首个启用音色 > 本地内置预置锚点（`lingguang` / `Serena` / `default`）。
2. **同引擎精确投递**：激活驱动与 `voice.EngineKind` 一致时，云端驱动与本地 `preset` 注入 `voice.SpeakerRef`（及 `TargetModel`）；本地四引擎（`local_ming`、`local_qwen3`、`local_moss`、`local_cosy`）的 `designed` 与 `cloned` 从 `VoiceRefCache` 零磁盘阻塞读取 24kHz `PromptWAV` + `RefTranscript` 流式合成。
3. **跨引擎失配与 `< 100ms` 降级音色自愈**：当云端会话中途故障切换至本地 `CascadeDriver`（或管理员切换了本地引擎，例如在 `Ming-3.0-tts` 与 `CosyVoice3` 之间切换）时：
   - 若该音色拥有本地固化 24kHz 备份锚点 `ref_wav_path`，当前在线的任意本地零样本引擎（`local_ming` / `local_qwen3` / `local_moss` / `local_cosy`）直接从 `VoiceRefCache` 加载该锚点完成零样本合成，**跨引擎切换仍保持同一声纹**；
   - 若无本地备份锚点，依次回退至 `voice.FallbackID` -> 同租户已启用且 `engine_kind IN ('local_ming','local_qwen3','local_moss','local_cosy')`、同 `gender` 且 `tags` 交集最大的本地音色 -> 同性别本地内置预置音色，并记录结构化日志 `voice_cross_engine_fallback`。

## 8. 前端三模态音色工坊、向导直通、算力嗅探与总后台穿透 (`ui/src/` & `internal/llm/`)

严守未登录首屏 JS 预算（`entry <= 80 KB`，未登录静态导入总计 `<= 245,000 B`），所有新增模块均在登录后路由懒加载；严禁使用原生 `p-l-a-c-e-h-o-l-d-e-r` 属性与斜杠拼接标题：

1. **子后台三模态音色工坊（`ui/src/pages/admin/voice_studio.tsx` + `speech.tsx`）**：
   - 分设「官方预置音色库」「一句话音色设计」「真人授权声纹克隆」三大工作区，完整支持 **4 套本地开源引擎**（蚂蚁百灵 `Ming-3.0-tts`、通义千问 `Qwen3-TTS`、模思 `OpenMOSS`、通义 `CosyVoice3`）与 **3 家商业云端引擎**（阿里百炼、火山豆包、MOSS 云端）；选中蚂蚁百灵 `local_ming` 时直观提示支持单卡轻量 `0.5B` 与川粤方言控制，并严格保持导演自由模式与音色设计选项前端互斥。
2. **路由选择器与 4 步极简开通向导（`ui/src/components/voice_picker.tsx` + `routes.tsx` + `guide/quick-init.tsx`）**：
   - `/admin/routes` 展示全部 7 引擎三模态已启用音色与跨引擎兜底提示；
   - 4 步开通向导第 3 步支持免麦克风直接选用官方预置音色或当场一句话生成专属音色，第 4 步「真机回环试拨」立即使用刚选定或设计出的音色完成首通实时对话验收。
3. **平台总后台单组织第 5 页签「音色与模型」（`ui/src/ops/org-detail.tsx`）**：
   - `overview` 页签新增「生效语音模型数」与「启用音色资产（预置 · 设计 · 克隆）」概览指标卡；
   - 新增 `{ key: 'voices', label: '音色与模型' }` 页签：上栏展示该组织「生效语音与音色模型池」（准确识别全部 7 大引擎中文名、托管归属徽标、能力胶囊与端点）；下栏展示「三模态音色资产台账」及持 4 小时排障授权码解锁的带水印排障试听按钮。
4. **本地算力探针四端口扩展与容器编排（`internal/llm/sniff.go` + `deploy/onprem/`）**：
   - `sniff.go` 默认并发嗅探本地及内网指定 GPU 主机的四大开源语音端口：`:8002`（`Fun-CosyVoice3`）、`:8003`（`Qwen3-TTS`）、`:8004`（`OpenMOSS`）、**`:8005`（蚂蚁百灵 `Ming-3.0-tts`）**，自动提取在线状态、延迟、预置音色清单与 `voice_design` / `zero_shot` / `director_mode` 能力位；
   - `deploy/onprem/compose.yaml` 与 `.env.example` 提供可选 `profiles: ["gpu-voice-design"]` 的开源语音服务容器编排契约（含 `ming-tts` `:8005`、`qwen3-tts` `:8003`、`openmoss-tts` `:8004`）。

## 9. `1 + 12 = 13` 多智能体无交集协同矩阵 ($W_i \cap W_j = \emptyset$)

| 智能体角色 | 独占写盘白名单 ($W_i$，两两交集为空集) | 核心交付职责 |
| :--- | :--- | :--- |
| **Agent-00** 主控总架构师 | `specs/09-voices.md`, `specs/00-index.md`, `GEMINI.md`, `HANDOFF.md` | 实证盘点工作区既有进度、全局 7 引擎契约冻结、主持两轮 `Review -> Debate -> Vote -> Optimize` 裁决与总验收 |
| **Agent-01** 数据迁移与存储专家 | `migrations/008_voice_studio.sql`, `internal/store/{models.go,ops.go,auth.go,voices.go,store_test.go,vault_test.go,voices_test.go}`, `internal/seed/voices.go` | `public.voices` 三模态无损扩列与 7 引擎 `voices_engine_kind_chk` 幂等升级、预置纳管、4 本地引擎跨引擎回退查询与含 `lingguang`/`Serena` 的默认种子 |
| **Agent-02** 开源千问 Qwen3-TTS 专家 | `internal/speech/tts_qwen3.go`, `internal/speech/tts_qwen3_test.go` | `Qwen3-TTS-CustomVoice` 9 款预置目录、`1.7B-VoiceDesign` 多候选生成与 `Base` 24kHz 流式合成客户端 |
| **Agent-03** 开源蚂蚁百灵 Ming-3.0、OpenMOSS 与缓存专家 | `internal/speech/{tts_ming.go,tts_ming_test.go,tts_moss_oss.go,voice_cache.go,voice_cache_test.go}` | 蚂蚁百灵 `Ming-3.0-tts`（`0.5B` 与 `Ling V3 MoE tiny`、`44.1kHz -> 24kHz` 自动重采样、导演模式 `ErrMingTaskConflict` 互斥校验）、`OpenMOSS` 客户端及零磁盘 `VoiceRefCache` |
| **Agent-04** 三大商业云音色设计专家 | `internal/speech/voice_cloud.go`, `internal/speech/voice_cloud_test.go` | 百炼 `voice-enrollment`、豆包 `voice_design`、MOSS 云端 `MOSS-Voice-Design 2.0` 与预置枚举（严守 `BorrowSecret` 与 `onprem` 断网锁） |
| **Agent-05** 通话期解析与跨引擎自愈专家 | `internal/speech/voice_resolve.go`, `internal/speech/rt_cascade.go`, `internal/speech/pipeline.go`, `internal/speech/voice_resolve_test.go` | `ResolveCallVoice` 7 引擎优先级解析、`CascadeDriver` 动态调度 `local_ming/local_qwen3/local_moss/local_cosy`、`< 100ms` 跨引擎声纹锚点自愈 |
| **Agent-06** 守护进程媒体流与四端口嗅探专家 | `cmd/toned/media_ws.go`, `internal/llm/sniff.go`, `internal/llm/sniff_test.go` | 呼入/呼出/Web 回环试拨接入 `ResolveCallVoice`；`sniff.go` 并发探测 `:8002`（CosyVoice3）、`:8003`（Qwen3-TTS）、`:8004`（OpenMOSS）、`:8005`（Ming-3.0-tts） |
| **Agent-07** 音色工坊 API 与总后台穿透专家 | `internal/api/{voices_api.go,admin.go,biz.go,onboard.go,proxy.go,voices_api_test.go,biz_test.go}` | `/api/v1/voices/*` 7 引擎工坊端点、15 分钟瞬态池、51-bit BCH 盲水印试听、`:18080` 动态透传，以及 `biz.go` 总后台第 10 维 `ops.drilldown.voices` 脱敏穿透与持码排障试听 |
| **Agent-08** 前端子后台三模态音色工坊专家 | `ui/src/pages/admin/voice_studio.tsx`, `ui/src/pages/admin/speech.tsx` | 懒加载 7 引擎三模态音色工坊（含蚂蚁百灵 `Ming-3.0-tts` 选项与互斥交互、预置库、一句话设计三候选对比、真人克隆）及默认坐席音色绑定 |
| **Agent-09** 前端路由、向导与总后台穿透专家 | `ui/src/components/voice_picker.tsx`, `ui/src/pages/admin/routes.tsx`, `ui/src/guide/quick-init.tsx`, `ui/src/ops/org-detail.tsx` | 7 引擎通用音色选择器、路由绑定、4 步向导免录音选/设音色直通回环试拨，以及 `org-detail.tsx` 第 5 页签「音色与模型」台账视图 |
| **Agent-10** 离线容器编排与门禁脚本专家 | `deploy/onprem/compose.yaml`, `deploy/onprem/.env.example`, `scripts/gate17_voices.sh` | 含 `ming-tts (:8005)` 的可选 GPU 容器编排、`TONE_AUDIO_DIR/voices` 持久化卷与 Gate 17 全量 7 项自动化验收脚本 |
| **Agent-11** 红队安全与声纹合规混沌刺客 | 只读全仓穿刺审计 + 缺陷单派发（不直接改业务源码） | 专项猎杀：`onprem` 公网泄露、`Ming-3.0-tts` `44.1kHz` 未重采样失真或导演模式混传漏洞、未定稿干声无水印裸奔、总后台无码越权读提示词或试听、`ref_wav_path` 物理路径泄露 |
| **Agent-12** De-AI 审美、构建体积与 17 道门禁终审官 | 只读全仓盲审 + 构建与门禁实测签字 | 执行 `./scripts/lint.sh`、`go test -race ./...`、`VITE_TARGET=web` 首屏 JS 预算核算、三维去 AI 味终审与 `./scripts/gate17_voices.sh` 签字放行 |

## 10. 两轮 `Review -> Debate -> Vote -> Optimize` 协议与 Gate 17 终审标准

### 10.1 两轮强制自治闭环（全程零人工确认）
- **第一轮（7 引擎契约对齐与红队盲审）**：各写盘智能体基于工作区实况完成实现与单测后，Agent-11 与 Agent-12 独立盲审（Review），重点核查 `local_ming` `44.1kHz -> 24kHz` 重采样精度与导演模式互斥锁、51-bit BCH 盲水印提取率、总后台未授权脱敏完整性及三维去 AI 味（视觉克制、工程纯粹、业务温度），经交叉辩论（Debate）与 13 人记名投票（Vote，须 `>= 11/13` 赞成且 Agent-11/12 具一票否决权）后原地优化（Optimize）。
- **第二轮（全链路故障演练与全仓回归）**：端到端实测「蚂蚁百灵 `Ming-3.0-tts` 与 `Qwen3-TTS` 离线选预置 + 一句话设计 -> 云端三引擎设计入库 -> 云断网 `< 100ms` 降级本地零样本声纹自愈 -> 开通向导免录音回环试拨 -> 总后台无码脱敏与持 4 小时 `SG-xxxx` 授权码解锁排障试听」，全票通过后收口提交。

### 10.2 Gate 17 自动化验收标准 (`scripts/gate17_voices.sh` 七项全绿)
1. `./scripts/lint.sh` 五道静态架构门禁一次通过（exit 0，所有文件名去扩展名 `<= 20` 字符，零违禁词，零斜杠标题）。
2. PostgreSQL 17 实库幂等重放 `migrations/001..008` 零报错，23 张业务表 `ENABLE + FORCE ROW LEVEL SECURITY` 完整，`voices_engine_kind_chk` 准入全部 **7 大引擎**（含 `local_ming`），`voices_source_integrity_chk` 准确拦截无授权哈希的 `cloned` 并放行 `preset` 与 `designed`。
3. 本地 `httptest.Server` 契约仿真端全覆盖 **7 大引擎**（`local_ming`、`local_qwen3`、`local_moss`、`local_cosy`、`moss_cloud`、`doubao_cloud`、`bailian_cloud`）的预置目录、一句话多候选设计、固化落盘与 `VoiceRefCache` 零磁盘热命中；其中 `local_ming` 专项断言：① `44.1 kHz` 输入 WAV/PCM 自动无损重采样为 `24.0 kHz` 标准时长帧（采样点数比例精确 `240:441`）；② `freeform` 导演模式与 `voice_design` / 内置音色混传时确定性触发 `ErrMingTaskConflict` 保护。
4. 试听与候选预览音频 100% 经 `seal.EmbedLeftQIM` 嵌入 51-bit BCH 盲水印且 `seal.ExtractLeftQIM` 可无损验出；`EDITION=onprem` 下 100% 物理阻断一切云端音色请求；`sniff.go` 准确嗅探 `:8002/:8003/:8004/:8005` 四个开源语音端口。
5. 云端定制音色通话中途降级至本地 `CascadeDriver` 时，`ResolveCallVoice` 100% 自动切换至本地固化 24kHz 声纹锚点（含由 `local_ming` 或 `local_cosy` 零样本接管）或同性别同标签本地音色，零 HTTP 400、零静音断流。
6. **总后台第 10 维「音色与模型台账」穿透门禁实测**：无 `X-Tone-Support-Grant` 访问 `GET /api/v1/ops/tenants/{tid}/voices` 返回 `masked: true`、`model_pool` 零密钥字段、`voice_prompt` 掩码、`ref_wav_path` 零暴露，无码调用 `POST .../voices/{vid}/preview` 返回 `403`；携带合法 4 小时 `SG-xxxx` 授权码访问时解锁完整提示词与 `200 audio/wav` 带水印排障试听，且 `audits` 表准确新增 `ops.drilldown.voices` 与 `ops.drilldown.voice_preview`。
7. `npm --prefix ui run typecheck`、`CI=1 npm --prefix ui test` 与 `VITE_TARGET=web npm --prefix ui run build` 全绿，零 `*.map` 泄漏，入口 JS `<= 80 KB` 且未登录首屏总 JS `<= 245,000 B`。
