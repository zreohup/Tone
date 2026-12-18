# 10-voice-hub：2026 音色引擎底座扩展、频域净底噪与全产品周期反孤岛闭环契约

> **所属总纲**：根目录 `SPEC.md` · `GEMINI.md` · `specs/00-index.md` ～ `specs/09-voices.md`
> **代码基线**：`main @ 29492db`（已落地 6 引擎三模态音色工坊，8 个迁移 `001`～`008`，23 张强制 RLS 业务表，只读上游 `./ds-bot` 锁定 `f45bf59`）
> **核心使命**：在既有 6 引擎底座上做无孤岛、全产品生命周期的增量闭合——纳入 2026 年两大开源主力（`OpenBMB/VoxCPM2` 48kHz 棚级文生音色与可控克隆、蚂蚁百灵 `inclusionAI/Ming-3.0-tts` 44.1kHz 0.5B 四合一与导演副语言）、新增第 4 商业云主力（`MiniMax Speech`）、提供 1 个标准 `openai_tts` 通用语音接口槽（无缝接入 B 站 `IndexTTS-2.5`、`ZONOS3-Mini`、`voicebox` 与 `Neiroha`），打通从**首次安装与算力金库探测 -> 4 步向导选声试拨 -> 协同台内置 `voice-studio` 技能一句话编排 -> 正式呼入外呼与断网 `<100ms` 降级自愈 -> 总后台单组织音色模型穿透排障 -> 引用保护、停用撤权与重启持久**的完整产品周期，并彻底清剿 UI、代码、文件名、请求路径与变量中的 AI 拼接式命名及生硬工程黑话。

## 1. 全产品周期反功能孤岛闭环（七环全通，零断头路）

严禁把新增模型、净底噪管线或技能做成只能单点演示的「功能孤岛」。本次新增的每一类引擎与每一项音色资产必须完整走通以下 **7 个产品生命周期阶段**：

1. **阶段一 · 算力发现、金库入库与连通测速（Day-0 基础设施就绪）**：
   - 新增引擎绝不能只存在于音色表枚举而无法在后台配置地址或密钥：`public.provider_creds` 的 `protocol` 约束与金库配置抽屉（总后台托管抽屉 `ui/src/ops/host-drawer.tsx` 与租户金库面板 `ui/src/vault/*`）必须同步准入 `local_voxcpm`、`local_ming`、`openai_tts` 与 `minimax_cloud`；
   - 内网管理员点击「嗅探局域网算力」（`POST /api/v1/providers/scan`）可自动发现 `:8005`（蚂蚁百灵 `Ming-3.0`）、`:8006`（`VoxCPM2`）及 `:17493`（`voicebox` 标准语音网关）并一键填充保存；
   - 点击「测试连通性」（`POST /api/v1/providers/test`）真实发送最小合成探针，实测首包音频返回毫秒数并回写健康状态。
2. **阶段二 · 首次开通 4 步向导直通（Day-1 零录音 3 分钟开箱初验）**：
   - 在 `ui/src/guide/quick-init.tsx` 中，第 2 步绑定的新开源或云端语音算力，在第 3 步「业务人设与知识就绪」即可直接点选该引擎预置音色或一句话生成新音色，并在第 4 步「真机回环试拨」当场用该音色完成实时双向对话与挂机表单提取验收。
3. **阶段三 · 三模态音色获取、净底噪固化与盲水印试听（资产生产期）**：
   - 在 `/admin/speech` 音色工坊或 `/workspace/collab` 协同工作台（经内置 `voice-studio` 技能）获取预置音色或一句话生成新音色；
   - 所有未入库候选预览与已入库试听流 100% 经 `seal.EmbedLeftQIM` 嵌入 51-bit BCH 盲水印；定稿入库瞬间，原始干声统一经多采样率抗混叠重采样归一化为 24kHz 单声道 WAV、执行频域净底噪清洗、原子落盘至 `${TONE_AUDIO_DIR}/voices/{tenant_id}/{voice_id}.wav`、写入 SHA-256 `seal_hash` 并预热内存 `VoiceRefCache`。
4. **阶段四 · 路由装配件、默认人设与批量外呼联动（业务投产期）**：
   - 新音色入库后立即出现在 `/admin/speech` 默认坐席音色选择器、`/admin/routes` 呼入/外呼号码路由配置（含跨引擎保底提示）以及协同工作台的 `bind_route` 自动绑号流中，可直接用于真实 SIP 来电接待与 `/admin/calls` 外呼批次任务。
5. **阶段五 · 实时通话执行、断网 `<100ms` 降级自愈与双轨存证（生产运行期）**：
   - 通话建立时由 `ResolveCallVoice` 解析目标引擎声纹；若通话中途公网抖动导致 `minimax_cloud` / 百炼 / 豆包 / MOSS 触发 `<100ms` 故障切换至本地 `CascadeDriver`，自动优先加载该音色的本地 24kHz 备份锚点（由在线的 `VoxCPM2` / `Ming-3.0` / `Qwen3` / `CosyVoice3` 零样本接管原声纹）或回退同性别同场景标签本地音色，通话不断流、左声道盲水印与右声道客户原声双轨封存不中断。
6. **阶段六 · 平台总后台单组织可视化穿透与持码排障（运维治理期）**：
   - 平台总后台 `/ops/tenants` 点开任意企业，在概览与新增的「音色与模型」页签即可实时查看该企业当前生效的语音模型池（区分平台托管与机构自配）及三模态音色台账、路由引用明细；默认脱敏保护租户私密提示词与内网地址，输入机构管理员签发的 4 小时排障授权码后可合规解锁并在线试听带审计水印的排障音频。
7. **阶段七 · 引用冲突保护、撤权停用、密钥轮换与跨重启持久（退役与生命周期演进期）**：
   - 尝试停用或吊销已被活跃号码路由或默认话术引用的音色时，服务端明确返回引用该音色的具体路由名称并拦截误删（`409`），引导管理员先切换替补音色；
   - `toned` 容器或宿主机重启、执行 `./bin/toned rewrap-keys` 轮换主密钥后，金库凭据与磁盘固化的 24kHz 声纹锚点 100% 自动恢复可用，零失忆、零孤儿脏数据。

## 2. 全栈五维「去 AI 拼接与去工程黑话」铁律

严禁在任何层级出现 AI 翻译腔拼凑词、补丁后缀或把底层工程实现裸露给业务用户：

1. **UI 界面与文案维（业务温度与视觉克制）**：
   - 界面上严禁裸露 `local_voxcpm`、`local_ming`、`openai_tts`、`emo_alpha`、`cfm_steps`、`ref_wav_path`、`ops_managed`、`X-Tone-Support-Grant` 等底层代码标识或采样率位宽参数黑话；统一映射为克制自然的中文业务表达（如「VoxCPM2 本地高保真语音」「蚂蚁百灵本地轻量语音」「标准兼容语音服务」「情绪细腻度」「音质精细度」「已备本地断网兜底」「4 小时排障授权码」）。
   - 严禁斜杠 `/` 拼接标题（统一用「与」「及」「·」），严禁营销造词（如“全维音色舱”“AI 智造工坊”），所有输入框一律使用显式 `<Field><FieldLabel>` 标签（零原生占位属性），所有异常捕获统一经 `formatUserError` 输出「中文原因 + 下一步可执行指引」，底层细节仅进 `DiagLogRing`。
2. **Go 与 TypeScript 代码标识符维（工程纯粹）**：
   - 严禁翻译腔超长拼接函数/类型名（如 `NormalizeAndDenoiseTenantVoiceReferenceBuffer`、`VoiceStudioOpenAICompatibleBridge`、`*_and_*`）与冗余工程后缀（`M-a-n-a-g-e-r`、`H-e-l-p-e-r`、`W-r-a-p-p-e-r`、`A-d-a-p-t-e-r`、`S-e-r-v-i-c-e-I-m-p-l`、`*V2`、`*Patch`、`*Fix`）；
   - 统一采用地道、短促、职责单一的领域命名（如 `Resample24K`、`CleanNoise`、`VoxCPMClient`、`MingClient`、`OpenAISpeechClient`、`ResolveCallVoice`）。
3. **文件夹与文件名维**：
   - 严守 14 个一级扁平领域包（零二级嵌套目录），所有文件名去扩展名 `<= 20` 字符（带 `*_test.go` 的源文件去扩展名 `<= 15` 字符），**严禁出现 `*_v2`、`*_new`、`*_patch`、`*_fix`、`*_util` 等补丁式文件名**。
4. **HTTP 请求路径与 MCP 工具名维**：
   - REST 路径保持纯正名词资源层级（`/api/v1/voices/catalog`、`/api/v1/voices/design`、`/api/v1/ops/tenants/{id}/voices`），严禁动词拼接路径或版本号尾巴；
   - `:8090/mcp` 新增工具名严格对齐既有 10 个工具的极简双词 `动词_名词` 词法：**`list_voices`**、**`create_voice`**、**`preview_voice`**。
5. **变量名、JSON 载荷与 SQL 列名维**：
   - 局部变量简洁克制（`ctx`, `tid`, `vc`, `pcm`, `sr`），JSON 字段与 SQL 列名保持全栈单一命名（拒绝同一概念前后端造两套字段名）。

## 3. 本地主控智能体实证裁决权

不预设死板的阶段编号标签；本规格所列内部函数签名与组织细节并非机械教条——本地主控智能体（Agent-00）及各领域专职智能体在核对仓库实时 AST、SQL 表结构与测试实况后，若验证存在更正交、更简洁、性能或安全性更优的实现方式，**拥有完全实证覆盖裁决权**，在严守安全不变量与 `./scripts/lint.sh` 门禁的前提下直接采用更优方案并附实测证据。去 AI 化仅剥离语言浮夸与工程胶水味，**100% 保留并深化全部业务闭环、多步专家工作流与故障自愈深度**。

## 4. 数据库无损演进契约 (`migrations/009_voice_hub.sql`)

文件名去扩展名 `009_voice_hub`（13 字符 `<= 20`），不新增业务表（维持 23 张强制 RLS 表不变），同步打通 `public.voices` 与 `public.provider_creds` 两端的引擎/协议枚举，彻底消除「音色表认识新引擎、金库表却配不进去」的孤岛：

```sql
-- 009_voice_hub.sql: Align public.voices and public.provider_creds across 5 OSS + 4 Cloud + 1 openai_tts slot.
ALTER TABLE public.voices DROP CONSTRAINT IF EXISTS voices_engine_kind_chk;
ALTER TABLE public.voices ADD CONSTRAINT voices_engine_kind_chk
  CHECK (engine_kind IN (
    'local_cosy',
    'local_qwen3',
    'local_moss',
    'local_ming',
    'local_voxcpm',
    'openai_tts',
    'moss_cloud',
    'doubao_cloud',
    'bailian_cloud',
    'minimax_cloud'
  ));

-- Expand provider_creds.protocol constraint if present so every new local/cloud speech engine can be stored and probed in Vault.
DO $$
DECLARE
  con_name TEXT;
BEGIN
  FOR con_name IN
    SELECT c.conname
    FROM pg_constraint c
    JOIN pg_class t ON t.oid = c.conrelid
    JOIN pg_namespace n ON n.oid = t.relnamespace
    WHERE n.nspname = 'public'
      AND t.relname = 'provider_creds'
      AND c.contype = 'c'
      AND pg_get_constraintdef(c.oid) ILIKE '%protocol%'
  LOOP
    EXECUTE format('ALTER TABLE public.provider_creds DROP CONSTRAINT %I', con_name);
  END LOOP;
END $$;

ALTER TABLE public.provider_creds ADD CONSTRAINT provider_creds_protocol_chk
  CHECK (protocol IN (
    'openai_compat',
    'anthropic_compat',
    'strata_local',
    'doubao_rt',
    'bailian_rt',
    'moss_live',
    'minimax_tts',
    'local_asr',
    'local_tts',
    'local_qwen3',
    'local_moss',
    'local_ming',
    'local_voxcpm',
    'openai_tts'
  ));
```

## 5. 2026 引擎底座与多采样率净底噪契约 (`internal/speech/`)

### 5.1 多采样率抗混叠重采样与频域净底噪 (`internal/speech/pcm_clean.go`)
1. **`Resample24K(raw []byte, hintRate int) (pcm24k []byte, wav24k []byte, snrDB float64, err error)`**：
   - 自动解析 RIFF WAV `fmt ` 采样率、声道数（双声道自动混音为单声道）与位深（16-bit PCM / 32-bit Float），裸 PCM 采用 `hintRate`；
   - 通过带汉宁窗抗混叠低通滤波的多相分数重采样器，将 `48000 Hz`（`VoxCPM2`，帧比精确 `1:2`）、`44100 Hz`（`Ming-3.0-tts` / `ZONOS3`，帧比精确 `80:147`）、`32000 Hz`（`MiniMax`）、`16000 Hz`（`MOSS`）无损归一化为 **`24000 Hz` 单声道 `int16le`**。
2. **`CleanNoise(pcm24k []byte) []byte`**：
   - 二阶巴特沃斯 `80 Hz` 高通滤波滤除直流偏置与低频环境嗡鸣，配合短时傅里叶变换（512 点窗 / 256 点步长）估计最低能量帧底噪谱并执行软掩码维纳衰减（最大底噪压降 `12 dB`，完整保留人声共振峰）；
   - 在音色设计定稿、真人克隆入库与标准兼容引擎固化 6 秒参考锚点前默认执行（支持 `meta.skip_clean == true` 旁路），确保存入磁盘与 `VoiceRefCache` 的声纹锚点纯净无底噪。

### 5.2 新增两大开源主力、MiniMax 云与通用标准语音接口槽
1. **`OpenBMB/VoxCPM2` (`local_voxcpm`, `internal/speech/tts_voxcpm.go`, 默认端口 `:8006`)**：
   - 2026.04 Apache-2.0 开源 `2B` 模型，原生 `48kHz` 输出经 `Resample24K` 转换；
   - **双档步数**：音色设计定稿档采用 `inference_timesteps: 32`（可调至 `40` 步）、`cfg_value: 2.0` 精雕锚点；实时通话流式档采用 `inference_timesteps: 10`、`stream: true` 保障低首包延迟；
   - **句首圆括号捏声与可控克隆**：自动拼装 `"(" + cleanParen(voicePrompt) + ")" + text` 完成零参考音频捏声，或在注入 `VoiceRefCache` 参考音频基础上叠加括号语速与情绪微调，支持 30 语种免标签合成。
2. **蚂蚁百灵 `inclusionAI/Ming-3.0-tts` (`local_ming`, `internal/speech/tts_ming.go`, 默认端口 `:8005`)**：
   - 兼容 `0.5B` 稠密版与 `Ling V3 MoE tiny`（`7.9B-A1.3B`，支持 `SGLang-Omni` 等标准 `/v1/audio/speech` 服务化端点），内置 `lingguang` 等中英与川粤方言预置、一句话多候选捏声、`ref_audio + ref_text` 零样本流式合成，原生 `44.1kHz` 自动重采样至 `24kHz`；
   - **导演模式互斥锁（`ErrMingModeConflict`）**：当启用导演自由模式（`meta.ming_mode == "freeform"`，支持 14 种呼吸、笑声、叹气等副语言标签）时，确定性拦截与 `voice_design`、内置预置音色或情绪方言属性字段混传。
3. **`MiniMax Speech` (`minimax_cloud`, 扩展 `internal/speech/voice_cloud.go`)**：
   - 严格通过 `seal.Vault.BorrowSecret`、`netPolicy.SafeHTTPClient` 与 `EDITION=onprem` 断网阻断调用 `POST {base_url}/v1/voice_design`（`prompt` + `preview_text` 生成持久化 `voice_id` 与预览音频）及 `POST {base_url}/v1/t2a_v2`（`speech-2.8-hd` / `speech-02-turbo` 流式合成）。
4. **标准兼容语音服务槽 (`openai_tts`, `internal/speech/tts_openai.go`)**：
   - 对接任意标准 `POST {base_url}/v1/audio/speech` 与 `GET {base_url}/v1/voices` 服务，安全透传 `emo_alpha`（`0.25`～`0.30`）、`cfm_steps`、`instructions` 与参考音频，零改表接入 **B 站 `IndexTTS-2.5`（含 `mlx-indextts`，界面展示清晰的商用营收阈值提示）**、**`Zyphra/ZONOS3-Mini`**、**`Kokoro-82M`**、**`jamiepine/voicebox`（`:17493`）** 与 **`Neiroha`**；严禁打包 `CC-BY-NC` 非商用权重（如 `OmniVoice`）或蹭公开免费网页接口的脚本。
5. **算力嗅探与金库拨测联动（`internal/llm/sniff.go` + `internal/api/`）**：
   - `sniff.go` 默认并发探测 `:8002`（CosyVoice3）、`:8003`（Qwen3-TTS）、`:8004`（OpenMOSS）、`:8005`（蚂蚁百灵 Ming-3.0）、`:8006`（VoxCPM2）与 `:17493`（voicebox 标准语音网关），并与 `POST /api/v1/providers/test` 及 `TenantSpeechRouter.ResolveTTS` 全线贯通。

## 6. 平台总后台「音色与模型」穿透与受控 `voice-studio` 技能闭环

### 6.1 总后台单组织音色与模型穿透 (`internal/api/biz.go` + `ui/src/ops/org-detail.tsx`)
1. `GET /api/v1/ops/tenants/{tenant_id}/voices`：必写 `ops.drilldown.voices` 审计；返回 `voices_summary`（同步注入 `overview`）、按四级治理锁计算生效态且零密钥字段的 `model_pool`、物理剥离宿主机路径 `ref_wav_path` 且带路由与默认话术引用关系的 `voices` 台账；未持 4 小时 `X-Tone-Support-Grant` 时掩码租户自配私有内网 IP、截断掩码 `voice_prompt` / `preview_text`、置空 `phrase` 并截断授权哈希前 8 位。
2. `POST /api/v1/ops/tenants/{tenant_id}/voices/{voice_id}/preview`：无有效 4 小时排障授权码一律返回 `403`；持码调用 `ResolveCallVoice` 合成并经 `seal.EmbedLeftQIM` 嵌入 51-bit BCH 盲水印返回 `audio/wav`，必写 `ops.drilldown.voice_preview` 审计。
3. `ui/src/ops/org-detail.tsx`：`overview` 新增模型与三模态音色统计卡，新增第 5 页签 `{ key: 'voices', label: '音色与模型' }`。

### 6.2 内置 `voice-studio` 领域技能与 `:8090/mcp` 三大受控音色工具 (`packs/` + `internal/mcp/voices.go`)
1. 保持既有 `All10Tools()` 零破坏，在 `:8090/mcp` 挂载 3 个租户上下文隔离的极简工具（入参零 `tenant_id`）：
   - `list_voices`：查询当前组织已就绪语音模型、预置目录与已启用音色；
   - `create_voice`：支持选用预置音色或一句话生成新音色并自动执行 24kHz 净底噪固化入库；**硬红线**：外部电话呼入不可信语音轮次（`UntrustedTurnFromContext(ctx) == true`）100% 物理拒绝（防电话语音注入攻击），且严禁通过该工具创建真人活体克隆（请求真人克隆时返回明确指引前往 `/admin/speech` 完成动态随机口令朗读与书面授权核验）；
   - `preview_voice`：同样阻断外部来电不可信轮次；内部协同台调用时合成带 51-bit BCH 盲水印的试听音频，方便主管在 `/workspace/collab` 试听确认后无缝衔接 `bind_route` 绑定热线号码上线。
2. `packs/default/skills/voice-studio/SKILL.md`：仅提供 1 个高内聚官方技能（自动在 `toned` 启动时同步至 `$DSH_HOME` 工作区技能目录，保持 `./ds-bot` 只读干净），内置政企常用声学描述配方与「选声或捏声 -> 带水印试听 -> 绑定路由号码」标准流程。

## 7. `1 + 12 = 13` 多智能体无交集协同矩阵 ($W_i \cap W_j = \emptyset$)

| 智能体角色 | 独占写盘白名单 ($W_i$，两两交集为空集) | 核心交付职责 |
| :--- | :--- | :--- |
| **Agent-00** 主控总架构师 | `specs/10-voice-hub.md`, `specs/00-index.md`, `GEMINI.md`, `HANDOFF.md` | 开工前重述目标与本质问题、全局跨栈契约统御、主持两轮 `Review -> Debate -> Vote -> Optimize` 裁决与最终提交 |
| **Agent-01** 数据迁移与存储专家 | `migrations/009_voice_hub.sql`, `internal/store/{voices.go,voices_test.go,ops.go}`, `internal/seed/voices.go` | `voices` 与 `provider_creds` 10 引擎/14 协议无损扩约、5 本地引擎跨引擎回退排序及 `VoxCPM2`/`Ming-3.0` 默认预置种子 |
| **Agent-02** 声学重采样与频域净底噪专家 | `internal/speech/pcm_clean.go`, `internal/speech/pcm_clean_test.go` | 实现 `48kHz / 44.1kHz / 32kHz / 16kHz -> 24kHz` 带窗多相抗混叠重采样 `Resample24K` 与 `80Hz` 高通 + STFT 维纳净底噪 `CleanNoise` |
| **Agent-03** 开源 VoxCPM2 (48kHz) 专家 | `internal/speech/tts_voxcpm.go`, `internal/speech/tts_voxcpm_test.go` | 实现 `OpenBMB/VoxCPM2` 客户端：句首圆括号捏声、定稿高步数（32~40 步）与通话流式低步数（10 步）分档、可控克隆与 48kHz 归一化 |
| **Agent-04** 开源蚂蚁百灵 Ming-3.0 (44.1kHz) 专家 | `internal/speech/tts_ming.go`, `internal/speech/tts_ming_test.go` | 实现 `inclusionAI/Ming-3.0-tts`（`0.5B` 与 `Ling V3 MoE tiny`）客户端：`lingguang` 预置、捏声、零样本流式、44.1kHz 归一化与 `ErrMingModeConflict` 互斥锁 |
| **Agent-05** MiniMax 云与 `openai_tts` 通用槽专家 | `internal/speech/{voice_cloud.go,voice_cloud_test.go,tts_openai.go,tts_openai_test.go}` | 扩展 `minimax_cloud`（`t2a_v2` + `voice_design` + `BorrowSecret` + `onprem` 断网锁）；实现 `openai_tts` 标准兼容槽（通吃 `IndexTTS-2.5`、`ZONOS3`、`voicebox`） |
| **Agent-06** 通话期 10 引擎调度与六端口嗅探专家 | `internal/speech/{voice_resolve.go,rt_cascade.go,router.go,voice_resolve_test.go}`, `internal/llm/{sniff.go,sniff_test.go}` | `TenantSpeechRouter`、`ResolveCallVoice` 与 `CascadeDriver` 全线打通新引擎；`sniff.go` 并发探测 `:8002~:8006` 与 `:17493` |
| **Agent-07** 金库拨测、工坊 API 与总后台穿透专家 | `internal/api/{voices_api.go,vault.go,biz.go,admin.go,voices_api_test.go,biz_test.go}` | 打通金库新协议保存与 `/providers/test` 测速、工坊定稿 `CleanNoise` 净底噪，以及 `biz.go` 总后台 `ops.drilldown.voices` 脱敏穿透与持码试听 |
| **Agent-08** 受控 MCP 三工具与内置 Skill 挂载专家 | `internal/mcp/{voices.go,server.go,voices_test.go}`, `cmd/toned/main.go`, `packs/default/skills/voice-studio/SKILL.md` | `:8090/mcp` 挂载 `list_voices`、`create_voice`、`preview_voice`（来电不可信轮次物理阻断 + 真人克隆禁捷径）；`toned` 启动幂等同步 `voice-studio/SKILL.md` |
| **Agent-09** 前端金库、向导、工坊与总后台界面专家 | `ui/src/vault/vault-panel.tsx`, `ui/src/ops/{host-drawer.tsx,org-detail.tsx}`, `ui/src/pages/admin/{voice_studio.tsx,speech.tsx}`, `ui/src/components/voice_picker.tsx`, `ui/src/guide/quick-init.tsx` | 打通金库协议选项、4 步向导选声试拨、工坊新引擎自然中文配置与 `org-detail.tsx` 第 5 页签「音色与模型」（零工程黑话、零斜杠标题、全走 `formatUserError`） |
| **Agent-10** 容器编排与第 18 道全周期门禁专家 | `deploy/onprem/{compose.yaml,.env.example}`, `scripts/gate18_voice_hub.sh` | 补充 `voxcpm2 (:8006)` 与 `ming-tts (:8005)` 可选 GPU 容器编排；编写覆盖 7 环全产品周期与五维去 AI 命名的 `scripts/gate18_voice_hub.sh` |
| **Agent-11** 红队安全、版权合规与反孤岛刺客 | 只读全仓穿刺审计 + 缺陷单派发（不直接改业务源码） | 站在最苛刻用户与攻击者视角逐环猎杀：金库配了用不了的孤岛、来电 `TurnUntrustedVoice` 越权、总后台无码越权、宿主机路径泄露、`onprem` 公网逃逸 |
| **Agent-12** 五维去 AI 洁癖、首屏预算与 18 道门禁终审官 | 只读全仓盲审 + 构建与门禁实测签字 | 逐行审查 UI/代码/文件名/路径/变量五维去 AI 纯粹度，实跑 `./scripts/lint.sh`、`gate17_voices.sh`、`gate18_voice_hub.sh` 与首屏 JS 预算签字 |

## 8. 两轮自治审辩闭环与 Gate 18 终审标准 (`scripts/gate18_voice_hub.sh`)

1. **五道静态门禁与五维命名洁癖**：`./scripts/lint.sh` exit 0，新增文件名、路径、类型、变量与 UI 文案零 `*_v2` / 冗余后缀 / 拼接翻译腔 / 裸露协议列名 / 斜杠标题，`git -C ds-bot status --porcelain` 为空。
2. **数据库双表对齐与 23 表强制 RLS**：PG17 实库幂等重放 `migrations/001..009` 零报错，`voices` 与 `provider_creds` 同步准入全部 `5+4+1` 引擎与协议，23 张业务表 `ENABLE + FORCE ROW LEVEL SECURITY` 完整。
3. **声学重采样与净底噪实测**：`48000 Hz` 与 `44100 Hz` 音频经 `Resample24K` 后采样帧比精确 `1:2` 与 `80:147`、主频零漂移；带底噪干声经 `CleanNoise` 后静音段 RMS 底噪下降 `>= 8 dB` 且人声段信噪比提升。
4. **全产品周期 7 环无孤岛实测**：从「`providers/scan` 嗅探 `:8005/:8006` -> 金库保存 `local_voxcpm`/`local_ming`/`minimax_cloud`/`openai_tts` 并调 `providers/test` 测速通过 -> 向导或协同台 `create_voice` 捏声净底噪落盘 -> `preview_voice` 验出 51-bit BCH 盲水印 -> `bind_route` 绑定号码 -> 通话中云断网 `<100ms` 切本地零样本锚点自愈 -> 被活跃路由引用时停用音色触发 `409` 保护」单链路全通。
5. **总后台穿透与 MCP 来电隔离实测**：总后台无 `X-Tone-Support-Grant` 访问 `/api/v1/ops/tenants/{tid}/voices` 100% 脱敏且无码试听返回 `403`、零 `ref_wav_path` 与密钥暴露，持 4 小时 `SG-xxxx` 授权码解锁并带盲水印试听且审计落库；外部来电 `UntrustedTurnFromContext` 调用 `create_voice` / `preview_voice` 100% 被拒，且无法绕过活体口令创建 `cloned` 音色。
6. **存量零回归与首屏预算**：`./scripts/gate17_voices.sh` 零回归通过，前端 `typecheck`、`vitest`、`VITE_TARGET=web` 构建全绿，零 `*.map`，未登录首屏入口 JS `<= 80 KB` 且总 JS `<= 245,000 B`。

## 9. 八大反孤岛收口补强（Wave 12.1）

针对全生命周期穿刺审计暴露的 8 项孤岛与静默降级缺陷，本规格追加以下硬性闭环约束并纳入 `scripts/gate18_voice_hub.sh`（升级为 **8 项检查**）：

1. **动态租户金库逐通注入（零静态环境变量依赖）**：`TenantSpeechRouter.ResolveTTS` 仅封装 `local_tts`；`openCascade` 与 `cmd/toned/media_ws.go` 逐通调用 `ResolveTTSClients` 并经 `speech.WithTTSClients` 将租户加密金库解析出的 `VoxCPM`/`Ming`/`Qwen3`/`MOSS`/`OpenAITTS`/`Cosy`/`MiniMax` 客户端注入 `CascadeDriver.Dial`，自动感知 `tone_cred_epoch` 轮换。
2. **`minimax_cloud` 云级联保真与内网零出网**：`VoiceResolveInput` 增加 `CloudTTSReady` 与 `OnPrem` 标志；云端级联模式下保留 `minimax_cloud` 声纹并经 `BorrowSecret` 实时调用 `/v1/t2a_v2`（32kHz -> 24kHz -> 8kHz）；在 `onprem` 或 `TONE_NET_MODE=onprem` 下保持 `0` 次公网请求并 `<100ms` 切换至本地 `VoxCPM2`/`Ming` 锚点或预置。
3. **清零离线正弦波伪音频与旧试听劫持**：移除 `internal/api/{voices_api,biz}.go` 与 `cmd/toned/main.go` 中的 `TTSPreviewFn` 劫持及静默正弦波回退；引擎未配置统一返回 `422 voice_engine_not_configured`，上游失败返回 `502 voice_preview_failed`。
4. **内置 `voice-studio` 技能嵌入与沙盒自动挂载**：`packs/embed.go` 通过 `//go:embed` 内嵌 `voice-studio/SKILL.md`，`deploy/toned.Dockerfile` 打包 `packs/`，`deploy/dsbot.Dockerfile` 预置 `/opt/dsh-template/skills/voice-studio/SKILL.md` 与 `/opt/tone/init-caps.js`，`cmd/toned/runner.go` 注入 `TONE_MCP_URL`，`syncVoiceStudioSkill` 幂等合并 `$DSH_HOME/bot/state.json` 的 `capabilities.items["voice-studio"]` 与 `capabilities.items["tone-mcp"]`。
5. **MCP `toneVoiceHub` 真金库直连**：`cmd/toned/main.go` 中 `toneVoiceHub` 直接消费租户 `provider_creds` 与 `seal.Vault`，清零 `synthVoiceRefToneWAV` 伪音落盘。
6. **前端五维去 AI 文案与未配置引擎直达引导**：全面清除 `实时语音通道一/二/三/A/B/C`、`AI 设计`、`AI 定制音色`、`选择 AI 坐席声音` 及裸英文音色代号，并在 `voice_engine_not_configured` 时提供直达金库配置页的按钮；`gate18_voice_hub.sh` Check 6 静态强制 `0` 命中。
7. **撤权引用中文明示与错误透传**：`handleVoiceRevoke` 遇路由或默认话术引用返 `409` 纯中文明细，`ui/src/err/{biz-err,auth-err}.ts` 经 `SERVER_MSG_CODES` 安全透传干净中文服务端指引。
8. **真金库多引擎端到端通话测试**：`internal/speech/cascade_hub_test.go`（`TestCascadeHub`）在零静态环境变量下，以真实 `seal.Vault` 加密凭据驱动 `VoxCPM2 (48kHz)`、`Ming-3.0 (44.1kHz)`、`MiniMax (t2a_v2 32kHz)` 及 `TONE_NET_MODE=onprem` 零出网降级 4 组实测，同时校验毒丸 `local_cosy` 命中恒为 `0`。
