# 13-omni-tone：本地大参数原生音频直入全模态引擎与 Tone 工业声学界面规格书（Wave 15）

> **所属总纲**：根目录 `SPEC.md` · `specs/00-index.md` · 前序基线 `specs/12-dept-queues.md`（`main @ 3f07f38`）  
> **适用范围**：Wave 15 `1 + 12` 自治研发与审计车队（`migrations/012_omni_tone.sql`、`internal/{seal,store,llm,speech,api}`、`cmd/{toned,toneapp}`、`deploy/onprem`、`ui/**`、`scripts/gate21_omni.sh`）  
> **架构铁律**：只读锁定 `./ds-bot`（`f45bf59`）；严守 `24/24/24` 强制行级隔离表、`cmd/{toned,toneapp}` 双二进制与 `internal/` 14 个单层包拓扑；所有新增目录名与去扩展名文件名 `<= 20` 字符；未登录首屏静态总 JS 硬顶 `<= 236,000 B`，单屏常驻 WebGL2 `<= 7`、峰值 `<= 10`。

## 一、根本目标与现存代码断层重述

在 Wave 14.1（`main @ 3f07f38`）完成后，组织部门四层人设装载、租户级多队列公平调度、20ms 自然环境底噪混音、左声道 51-bit BCH 数字水印与全路径零自曝护栏已全部闭环。面向 2026 大参数商用开源原生全模态模型（如 `Qwen3-Omni-30B-A3B` Apache-2.0、`Ming-flash-omni-2.0` MIT）的私有化与混合云落地，当前代码库仍存在 **4 处物理阻断断层** 与 **1 处品牌视觉代差**：

1. **`EDITION=onprem` 硬编码锁死级联驱动，物理阻断本地原生音频直入**：
   - `internal/speech/rt.go:158` 在 `LiveRouter.Open` 中写死 `forceCascade := r.edition == "onprem"`；
   - `internal/speech/router.go:196` 在 `TenantSpeechRouter.OpenLive` 中写死 `if r.isOnPrem() || base.StrictCascade { return r.openCascade(...) }`；
   - `migrations/009_voice_hub.sql:38` 的 `provider_creds_protocol_chk` 与 `internal/api/vault.go:35` 的 `isValidProviderProtocol` 尚未收录 `local_omni`，导致内网私有化租户无法注册或启用免独立语音识别（免 ASR）的本地原生全模态引擎。
2. **`cmd/toned/media_ws.go` 接通前置门禁强依赖独立 ASR 凭据**：
   - `cmd/toned/media_ws.go:1470-1495` 在 `isOnPrem && !strictCascade` 分支仅检查 `CategoryASR` 与 `CategoryTTS` 凭据链；当租户采用「PCM 原生音频直入、彻底砍掉前置独立 ASR」部署方案时，`asrBlocked` 判定会误阻断正常通话或错误落入缺凭据分支。
3. **免 ASR 直入下的「自定义克隆音色联动」与「右声道证据链触发器」必须同构闭环**：
   - 原生全模态引擎既要支持模型端到端音频直出（`native_audio`，零 ASR + 零外部 TTS），也必须支持政企客户最常用的混合输出（`hybrid_tts`：上行 PCM 原生音频直入大模型听辨情绪与方言口音，下行流式文本经 `IdentityScrubber` 零自曝净化后交由 `VoxCPM2`、`Ming-3.0`、`Qwen3` 等本地自定义音色引擎合成）；
   - 不论采用哪种传输与发声方式，客户每一轮原话都必须产出 `LiveEventTranscript{Channel: 1, Final: true}` 并写入 `public.utterances (channel = 1)`，否则 PostgreSQL `check_record_evidence()` 触发器将拒绝业务工单结构化落库。
4. **`Tone` 工业声学品牌界面与 `236,000 B` 首屏静态包预算的紧耦合约束**：
   - 当前 `ui/src/components/shell.tsx:136` 仍渲染旧版 `V` 字方块徽标，`internal/api/deps.go:388` 与 `cmd/toneapp` 窗口标题仍默认输出 `"Tone"`，连接页与诊断页缺少直观的声学硬件级自检反馈，通话态缺少柔和无干扰的边缘声学呼吸光晕；
   - 当前 `VITE_TARGET=web` 未登录首屏静态总 JS 为 `234,156 B`（硬上限 `<= 236,000 B`，仅剩 `1,844 B` 余量），且 `ui/src/tests/depts.test.tsx:651,717` 断言未登录态默认品牌文案包含 `'企业语音协同工作台'`。因此所有新增 `Tone` 视觉组件必须 100% 挂载在懒加载路由分包内（零打入 `App.tsx` / `store.tsx` 静态首屏链），且离线默认 `brandName` 设为 `'Tone 企业语音协同工作台'`（仅增 5 字节，同时满足品牌焕新与历史门禁零回归）。

## 二、全产品生命周期七环反孤岛闭环（Anti-Silo Lifecycle）

1. **环 1 · 内网算力嗅探与凭据入库**：`POST /api/v1/providers/scan`（`internal/llm/sniff.go`）新增 `:8007`（`category = "realtime"`, `protocol = "local_omni"`）及 `:8000` 全模态模型（含 `Omni` / `audio` 能力标签）自动发现；`public.provider_creds` 与 `/api/v1/creds` 支持 `local_omni` 协议的双层信封加密存储与内网地址安全校验。
2. **环 2 · 首次引导与免 ASR 就绪判定**：`quick-init.tsx`、`/settings/speech` 与 `GET /api/v1/onboarding/readiness` 识别 `local_omni` 为完整听辨主引擎——在 `native_audio` 模式下无需配置任何 ASR 或外部 TTS 即可判定语音链路就绪；在 `hybrid_tts` 模式下仅需绑定本地或租户音色库（免独立 ASR）即可一键试拨。
3. **环 3 · 部门岗位与音色策略自动协同**：通话接通时 `LoadSessionSpec` 四层装载（租户底座 -> 部门岗位人设与方言策略 -> 路由覆盖 -> 单通外呼任务画像）原样注入 `CompileRolePrompt(spec)`；当部门或路由绑定了自定义音色（`vc_*`）且未显式强制 `native_audio` 时，`DriverLocalOmni` 自动启用 `hybrid_tts` 下行联动，确保岗位专属音色与方言回复策略无缝生效。
4. **环 4 · 双传输协议原生音频直入与 `<15ms` 打断冲刷**：
   - `ws_realtime`（本地 OpenAI-Realtime 兼容双工流，如 `ws://10.x.x.x:8007/v1/realtime`）：上行实时推送 16kHz/24kHz PCM16 帧，客户插话 `<15ms` 触发 `response.cancel` + `conversation.item.truncate`（携带精确 `played_audio_ms`）并清空下行队列；
   - `http_audio`（本地多模态 `POST /v1/chat/completions` 流式 SSE `input_audio` 直入）：由 `toned` 本地 VAD 端点切分客户语音段并以内存 WAV 直喂大模型（彻底省去独立 ASR），维护 24 轮滑动上下文与 `run_task` / `task_status` 工具调用，打断时瞬时取消上下文并冲刷 `Pacer`。
5. **环 5 · 右声道证据落库、零自曝净化与左声道水印混音**：上行输出客户原话 `Channel = 1` 转写落库，满足 `check_record_evidence()`；下行无论 `native_audio` 转写或 `hybrid_tts` 合成前文本均强制通过 `NewIdentityScrubber(seatName)` 跨分片清洗；8kHz 下行音频帧送入 `audio.Pacer` 完成 20ms 环境底噪连续混音与左声道 51-bit BCH 数字水印嵌入。
6. **环 6 · 话中无感降级自愈（Failover）**：当 `local_omni` 引擎在建连或话中发生超时/断连，且租户允许降级并备有本地或受管 `ASR + TTS` 凭据时，会话自动切换至 `DriverLocalCascade` 并广播 `LiveEventFallback` 与审计事件，通话不断线。
7. **环 7 · 总子后台可观测诊断与 `Tone` 工业声学体验**：`/admin/diag` 与 `connect.tsx` 通过 6 卡 3D 点阵自检阵列直观呈现证书、通道、密钥、全模态引擎、中继线路与席位状态；`/ops/tenants` 穿透展示各租户当前生效引擎模式；软电话与实况墙在活跃对话时呈现 `Tone` 边缘声学光晕，全站金额统一采用人民币 `¥` 显示。

## 三、本地大参数原生全模态引擎契约（`DriverLocalOmni`）

### 3.1 数据库与网络隔离契约（`migrations/012_omni_tone.sql` & `internal/seal/netguard.go`）

1. **协议约束演进（零新增表，严守 `24/24/24` 强制 RLS）**：
   在 `migrations/012_omni_tone.sql` 中幂等替换 `public.provider_creds` 的 `provider_creds_protocol_chk` 约束，在既有 14 种协议基础上新增 `'local_omni'`（共 15 种合法协议）：
   ```sql
   ALTER TABLE public.provider_creds DROP CONSTRAINT IF EXISTS provider_creds_protocol_chk;
   ALTER TABLE public.provider_creds ADD CONSTRAINT provider_creds_protocol_chk
     CHECK (protocol IN (
       'openai_compat', 'anthropic_compat', 'strata_local',
       'doubao_rt', 'bailian_rt', 'moss_live', 'minimax_tts',
       'local_asr', 'local_tts', 'local_qwen3', 'local_moss',
       'local_ming', 'local_voxcpm', 'openai_tts', 'local_omni'
     ));
   ```
2. **私有化内网出网边界（`NetPolicy.CheckLocalOmniURL`）**：
   - 保留 `defaultBlockedPorts = {8081, 18080, 5432, 6379, 17830}` 严禁任何凭据探测或推理请求触碰内部管理与数据库端口；
   - 当 `EDITION=onprem` 时，`DriverLocalOmni` 仅允许连接回环地址（`127.0.0.0/8`, `::1`）、RFC 1918 私网网段（`10.0.0.0/8`, `172.16.0.0/12`, `192.168.0.0/16`）、RFC 6598 内网专网段（`100.64.0.0/10`）、IPv6 ULA（`fc00::/7`）或解析至上述私网地址的内网主机名（通过 `DialControl` 在套接字连接期二次校验解析后 IP），严防 `onprem` 模式下借 `local_omni` 偷跑公网云端地址；同时继续在 `onprem` 下拦截 `doubao_rt`、`bailian_rt`、`moss_live`、`minimax_tts` 四类公有云协议。
   - 当 `EDITION=cloud` 时，`local_omni` 遵循云端 `NetPolicy`（要求 `https://` 或 `wss://` 且阻断云元数据与宿主机私网 SSRF）。

### 3.2 `extra_cfg` 归一化配置结构（单一命名，零冗余别名）

`public.provider_creds` 中 `category = 'realtime'` 且 `protocol = 'local_omni'` 的 `extra_cfg` JSONB 统一采用以下简洁字段：

| 字段名 | 允许值与默认值 | 语义契约 |
| :--- | :--- | :--- |
| `transport` | `"auto"`（默认）、`"ws_realtime"`、`"http_audio"` | `"auto"` 按 `base_url` 自动判定：`ws://`、`wss://` 或路径含 `/v1/realtime` 走双工流；`http://`、`https://` 走多模态音频分段流式补全 |
| `voice_out` | `"auto"`（默认）、`"native_audio"`、`"hybrid_tts"` | `"auto"` 下：若当前部门或路由显式绑定了自定义音色资产或租户启用了默认 TTS 引擎则走 `"hybrid_tts"`，否则走 `"native_audio"` |
| `sample_rate` | `16000`（默认）或 `24000` | 上行送入本地全模态模型的 PCM 采样率（由 `toned` 从 8kHz G.711 解码帧经多相上采样生成） |
| `omni_voice` | 字符串（默认 `"Chelsie"` 或模型默认说话人） | `native_audio` 模式下传给全模态 Talker 的原生说话人标识 |

### 3.3 双传输模式与右声道证据链保障（`internal/speech/rt_omni.go` & `tts_emit.go`）

1. **共享多引擎下行合成器抽离（`internal/speech/tts_emit.go`）**：
   - 将 `rt_cascade.go` 中业已验证的多引擎流式分句合成逻辑提炼为同包共享组件（覆盖 `VoxCPM2`、`Ming-3.0` 含方言提示、`Qwen3`、`OpenMOSS`、`CosyVoice3`、`OpenAITTS`）；
   - 输入流式文本分片 -> 经 `llm.NewIdentityScrubber(seatName)` 实时抹除任何自曝词 -> 按句界低延迟切分合成 -> 经 `audio.DownResampler24to8` / `DownResampler16to8` 转为 8kHz `LiveEventAudio` 帧并同步发出净化后的 `LiveEventTranscript{Channel: 0}`；
   - `rt_cascade.go` 与 `rt_omni.go`（`hybrid_tts` 模式）共用该组件，彻底消除双份维护。
2. **`ws_realtime` 全双工流模式**：
   - 建连后发送 `session.update`：装载 `CompileRolePrompt(spec)`、`modalities`（`native_audio` 为 `["text","audio"]`，`hybrid_tts` 为 `["text"]`）、`input_audio_format: "pcm16"`、`input_audio_transcription: {"model": modelName}` 及 `run_task` / `task_status` 工具定义；
   - `PushAudio(pcm8k)`：上采样为 `16kHz`（或 `24kHz`）小端 PCM16，编码发送 `input_audio_buffer.append`；
   - 事件消费：
     - `conversation.item.input_audio_transcription.completed`（或 `input_transcript`）-> 立即产出 `LiveEventTranscript{Channel: 1, Final: true}`；
     - `native_audio` 下消费 `response.audio.delta`（降采样至 8kHz 推入音频通道）与 `response.audio_transcript.done`（经 `IdentityScrubber` 净化后产出 `Channel: 0` 转写）；
     - `hybrid_tts` 下消费 `response.text.delta` / `response.audio_transcript.delta` 流式喂入 `tts_emit.go`；
     - `response.function_call_arguments.done` -> 触发 `LiveEventToolCall`（播放经 `IdentityScrubber` 净化的部门安抚语 `SoothingText`，异步回注 `SubmitToolOutput`）；
   - `BargeIn(playedMS)`：`15ms` 红线内立即发出 `response.cancel` 与 `conversation.item.truncate`（`audio_end_ms = playedMS`），同步排空本地待发音频缓冲并中止在途 `hybrid_tts` 合成上下文。
3. **`http_audio` 多模态音频直入模式（免独立 ASR）**：
   - 复用本地能量/静音端点检测（继承 `SilenceMS` 与 `BargeMS` 参数，无需任何外部 ASR 服务），将客户单轮有效语音封装为内存 `16kHz 16-bit mono WAV`；
   - 直接请求本地全模态服务 `POST <base_url>/v1/chat/completions`（`stream: true`），当前轮用户消息携带 `input_audio: {data: base64WAV, format: "wav"}`；
   - **客户原话右声道转写双保险**：系统提示尾部注入结构化听辨锚点指令（要求首行输出 `【听辨】<客户原话逐字稿>\n【回复】` 或读取服务端扩展的 `x_input_transcript` / `audio.transcript` 字段）；解析器在首行剥离 `【听辨】` 内容立即发出 `LiveEventTranscript{Channel: 1, Final: true}`（绝不将 `【听辨】` 标签读出到语音流！），若模型未返回原话文本则以非空语音段保底标记 `[客户语音已原轨留存]` 写入右声道记录，确保多轮历史与 `check_record_evidence()` 100% 闭环；
   - `【回复】` 后的流式文本（或 `delta.audio` 数据块）按 `hybrid_tts` / `native_audio` 实时发声，客户插话时立即调用 `turnCancel()` 在 `<15ms` 内切断下行流。

### 3.4 路由解锁与 `toned` 媒体桥接契约（`router.go` & `cmd/toned/media_ws.go`）

1. **`TenantSpeechRouter.OpenLive` 优先级与安全回退**：
   - 当 `base.StrictCascade == true` 时，仍强制走 `openCascade`；
   - 当 `r.isOnPrem() && !base.StrictCascade` 时：先查询租户 `CategoryRealtime` 凭据链，仅放行 `Protocol == ProtocolLocalOmni` 且通过 `CheckLocalOmniURL` 校验的凭据（遇到云端实时协议直接跳过并记录阻断原因）；
   - 若命中 `local_omni`：当解析出的 `voice_out == "hybrid_tts"` 时，同时加载租户 `CategoryTTS` 凭据（或部门/路由绑定的 `VoiceHub` 音色凭据）填入下行合成配置，**全程无需 `CategoryASR` 凭据**；若 `local_omni` 建连失败且租户 `allowFallback` 为真、同时具备可用 `ASR + TTS` 凭据，则无缝回退至 `openCascade` 并发出 `LiveEventFallback`；
   - 若租户未配置任何 `local_omni` 凭据，则与 Wave 14.1 完全一致，原样走 `openCascade`。
2. **`cmd/toned/media_ws.go` 接通前置校验修正**：
   - 在 `openAndBind` 的 `isOnPrem && !strictCascade` 分支中，先解析 `CategoryRealtime` 是否存在可用 `local_omni` 凭据：
     - 存在 `local_omni` 且处于 `native_audio` 模式 -> 即使 `CategoryASR` 与 `CategoryTTS` 均为空，直接放行进入 `OpenLive`；
     - 存在 `local_omni` 且处于 `hybrid_tts` 模式 -> 仅校验 `CategoryTTS`（或部门/路由 `VoiceHub` 音色）可用即放行，彻底解除对 `CategoryASR` 的硬依赖。
3. **探活与诊断契约（`internal/speech/probe.go` & `internal/api/diag.go`）**：
   - `ProbeSpeech` 针对 `category == "realtime" && protocol == "local_omni"`：按 `transport` 探测 `ws_realtime`（WebSocket 握手 + `session.update` 往返耗时）或 `http_audio`（`GET /v1/models` 校验模型列表及音频能力响应耗时），返回真实 `latency_ms` 与传输模式摘要；
   - `/api/v1/admin/diag` 与 `/api/v1/ops/tenants` 返回明确的语音引擎工作形态（`local_omni_native`、`local_omni_hybrid`、`local_cascade` 或 `cloud_realtime`），零裸露底层协议枚举给业务界面。

## 四、`Tone` 工业声学品牌与界面设计契约（Braun / Teenage Engineering 克制美学）

### 4.1 品牌基调、首屏包体积防线与零回归原则

1. **命名与身份统一**：
   - 产品显示品牌升级为 **`Tone`**（寓意精准定音、克制工业声学与专业坐席协同）；
   - `internal/api/deps.go` 默认 `cfg.BrandName` 设为 `"Tone"`；`cmd/toned/main.go` 默认品牌名设为 `"Tone"`；`ui/index.html` `<title>` 设为 `Tone 企业语音协同工作台`；
   - `cmd/toneapp/wails.json` 的 `info.productName` 设为 `"Tone Desktop"`、`companyName` 设为 `"Tone"`，`cmd/toneapp/shell_wails.go` 窗口标题与托盘菜单标题设为 `"Tone"`；**严格保持二进制名 `toneapp`、`toned`、钥匙串标签 `com.tone.desktop.pop.p256`、环境变量 `TONE_*` 与 HTTP 头 `X-Tone-*` 一字不改**，确保本机硬件签名与历史集成 100% 兼容；
   - `ui/src/lib/store.tsx` 离线初始 `meta.brandName` 设为 **`'Tone 企业语音协同工作台'`**（UTF-8 仅增 5 字节，既展示 `Tone` 品牌，又使 `depts.test.tsx` 既有断言 `toContain('企业语音协同工作台')` 原生通过）。
2. **`236,000 B` 首屏静态包与 `<= 10` WebGL2 硬防线**：
   - 严禁向 `ui/src/main.tsx`、`ui/src/App.tsx`、`ui/src/lib/store.tsx`、`ui/src/lib/bridge.ts` 增加任何新组件静态导入；
   - 新增的 3 个 `Tone` 视觉原语组件（`tone-mark.tsx`、`dot-check.tsx`、`tone-aura.tsx`）仅由懒加载页面/壳组件按需导入，确保 `VITE_TARGET=web` 未登录首屏静态总 JS 稳定保持在 `<= 235,000 B`（低于 `gate20_depts.sh` 的 `236,000 B` 红线）；
   - 3 个 `Tone` 组件 **严禁调用 `getContext('webgl2')` 或挂载新的 `GlassSurface`**，全部采用 GPU 合成层 CSS（`transform` / `opacity`）与高精度矢量 SVG 点阵实现，确保全站单屏 WebGL2 上下文峰值严格维持 `<= 10`，并在 VDI 瘦终端 `liteMode` / `fallbackActive` 或 `prefers-reduced-motion` 下自动切换为静态高对比工业指示态。

### 4.2 三大 `Tone` 工业声学视觉原语（`ui/src/components/`）

1. **`ToneMark`（`ui/src/components/tone-mark.tsx`，音叉 `T` 工业徽标）**：
   - 替代 `shell.tsx:136` 旧版蓝色 `V` 字方块及 `connect.tsx` / `login.tsx` / `bootstrap.tsx` / `lock-screen.tsx` 页头无徽标状态；
   - 造型参考 Braun 拉丝暗金属与 Teenage Engineering 精密声学仪器：圆角阳极氧化暗石墨底座（`#121722`，细微金属内高光边线），中央嵌几何音叉 `T` 矢量符号（双股对称音叉谐振臂汇入垂直基准柱），右上角配 `4px` 工业状态指示灯（就绪为克制翡翠绿 `#10B981`，通话活跃为暖琥珀橙 `#FF5A1F`，离线为冷灰）。
2. **`DotMatrixCheck`（`ui/src/components/dot-check.tsx`，6 卡 3D 点阵连接与启动自检阵列）**：
   - 用于 `connect.tsx`（节点连接自检）与 `/admin/diag`（站点声学链路诊断顶栏），提供 `compact`（连接页 3x2 紧凑网格）与 `full`（诊断页 6 列展开网格）两种尺寸；
   - 6 张固定职责工业点阵卡（严禁出现斜杠 `/` 标题或工程黑话）：
     1. `节点证书`（TLS 指纹固定与加密上下文状态）
     2. `信令通道`（服务端连通性与往返时延毫秒数）
     3. `本机密钥`（终端硬件签名密钥或网页会话保护态）
     4. `语音引擎`（全模态直通、音色联动或级联保底就绪态）
     5. `中继线路`（外线网关探活与呼入保底槽位状态）
     6. `当班席位`（工作台席位状态与实时并发队列就绪度）
   - 每张卡片左侧或顶栏渲染 `5x5` 等轴微倾 3D 感点阵（纯 SVG/CSS `perspective(240px) rotateX(18deg)` 点阵发光态：`checking` 逐列扫描亮起、`ok` 稳定几何音叉/勾选点阵、`warn` 琥珀双点脉冲、`err` 交叉警示点阵），在 `fallbackActive` 下退化为平面高对比点阵，零性能负担。
3. **`ToneAura`（`ui/src/components/tone-aura.tsx`，`omher` 式边缘声学呼吸光晕）**：
   - 挂载于 `shell.tsx` 主工作区视口边缘、`phone.tsx` 桌面软电话接管区及 `live-wall.tsx` 焦点实况抽屉；
   - 交互状态机：
     - `idle`（无活跃通话）：完全透明隐藏，`pointer-events: none`，零渲染干扰；
     - `listening`（全模态/通话聆听客户发言中）：视口四周边框 `2px~14px` 极细内敛冷青色声学微光（`rgba(56, 189, 248, 0.22)`）柔和慢呼吸；
     - `speaking`（专员发声或软电话通话中）：转为 Braun 标志性暖琥珀声学微光（`rgba(255, 90, 31, 0.24)`）随发声节律轻柔脉动；
     - `attention`（待人工接管或重拨耗尽急单提醒）：顶部与右侧边缘克制珊瑚橙双脉冲提醒；
   - `liteMode` / `prefers-reduced-motion` 下关闭连续动画，仅保留 `1.5px` 静态状态色细边线。

### 4.3 全站人民币 `¥` 与五维去 AI 化界面卫生核查

1. **统一人民币 `¥` 计量**：对 `/ops/tenants`、`/ops/licenses`、`/admin/calls`、`/settings/speech` 等所有涉及余额、信用额度、月度封顶、单通费用或资费预估的展示位进行全量核查，统一格式化为人民币 `¥`（如 `¥1,280.00`，底层 `micros` 换算 `1 元 = 1,000,000 micros`），严禁残留 `$`、`USD` 或“可用微元/冻结微元”等内部计量词。
2. **五维去 AI 化界面文案**：
   - 语音设置页与首次引导向导中，`local_omni` 显示名称统一为 **`本地原生全模态语音`**，传输方式显示为 **`实时双向流`** 与 **`音频分段直入`**，发声方式显示为 **`原生音频直出`** 与 **`自定义音色联动`**；
   - 实况墙与通话详情抽屉展示当前通话声学链路标签时，统一使用 **`全模态直通`**、**`音色联动`**、**`级联保底`**、**`云端实时`** 四组自然中文词，严禁向界面直接输出 `local_omni`、`ws_realtime`、`http_audio`、`hybrid_tts`、`native_audio` 等底层协议字面量；
   - 所有输入框严禁使用原生占位提示属性，统一使用 `<Field><FieldLabel>` 显式标签与 `aria-label`；所有标题与导航文案零斜杠 `/` 拼接。

## 五、Wave 15 `1 + 12` 泳道物理零交集写边界矩阵（$W_i \cap W_j = \emptyset$）

| 泳道代号与角色 | 独占写白名单（$W_i$，跨泳道严格零交集） | 核心交付职责与自测门禁 |
| :--- | :--- | :--- |
| **Lead** 主控架构与仲裁官 | 仅统筹看板契约、跨泳道接口核验、两轮记名投票与最终合流提交（不与子泳道争抢业务文件） | 先基于实时代码重述目标与契约；主持两轮 `13/13` 记名评审辩论投票；运行 `gate21_omni.sh` 实证全绿后提交 |
| **Lane-01** `omni-db-seal`<br>数据约束与内网边界专家 | `migrations/012_omni_tone.sql`, `internal/store/{models.go,ops.go,store_test.go}`, `internal/seal/{netguard.go,netguard_test.go}` | `012_omni_tone.sql` 扩充 `local_omni` 协议约束（保持 24 表强制 RLS）；`NetPolicy.CheckLocalOmniURL` 在 `onprem` 强制私网/回环校验并拦截内部高危端口 |
| **Lane-02** `omni-sniff`<br>内网全模态算力发现专家 | `internal/llm/{source.go,sniff.go,sniff_test.go}` | 新增 `ProtocolLocalOmni = "local_omni"`；`SniffLocal` 扩展 `:8007` 全模态端口及 `:8000` 全模态模型（`Omni` / `audio` 能力）自动探测 |
| **Lane-03** `omni-tts-emit`<br>共享多引擎下行合成专家 | `internal/speech/{tts_emit.go,tts_emit_test.go,rt_cascade.go}` | 从 `rt_cascade.go` 提炼多引擎流式分句合成器（内置 `IdentityScrubber` + 6 类 TTS 引擎 + 8kHz 降采样），供级联与全模态 `hybrid_tts` 共用 |
| **Lane-04** `omni-driver`<br>原生音频直入驱动专家 | `internal/speech/{rt_omni.go,rt_omni_test.go}` | 实现 `DriverLocalOmni`：`ws_realtime` 与 `http_audio` 双传输、`native_audio` 与 `hybrid_tts` 双发声、`<15ms` 打断截断、工具调用及 `Channel=1` 客户原话强制产出 |
| **Lane-05** `omni-router`<br>语音路由解锁与探活专家 | `internal/speech/{rt.go,router.go,probe.go,router_test.go,probe_test.go}` | `NewLiveRouter` 注册 `DriverLocalOmni`；`onprem` 解锁 `local_omni`（仍封锁云端实时协议）并免除独立 ASR 依赖；失败平滑回退 `local_cascade`；补齐双传输 `ProbeSpeech` |
| **Lane-06** `omni-media-toned`<br>媒体桥接与编排总装专家 | `cmd/toned/{media_ws.go,main.go,media_ws_test.go}`, `deploy/onprem/{docker-compose.yml,.env.example}` | 修复 `media_ws.go` `openAndBind` 在 `onprem` 免 ASR 下的放行与音色联动注入、话中回退 `local_cascade`；`main.go` 默认品牌 `"Tone"`；`deploy/onprem` 补充可选 `local-omni` 服务模板 |
| **Lane-07** `omni-api-brand`<br>网关探活与桌面壳品牌专家 | `internal/api/{deps.go,vault.go,onboard.go,diag.go,admin.go,vault_test.go,diag_test.go}`, `cmd/toneapp/{wails.json,shell_wails.go}` | `vault.go` 准入 `local_omni`；`onboard.go` 免 ASR 就绪判定；`diag.go` 与 `admin.go` 暴露全模态链路状态；默认 `BrandName = "Tone"`；`toneapp` 窗口与托盘名升级 `Tone`（保留二进制与钥匙串标识） |
| **Lane-08** `tone-primitives`<br>Tone 工业声学视觉原语专家 | `ui/index.html`, `ui/src/lib/store.tsx`, `ui/src/components/{tone-mark.tsx,dot-check.tsx,tone-aura.tsx}` | 更新 `index.html` 标题与 `store.tsx` `'Tone 企业语音协同工作台'`（首屏仅 +5B）；实现零 WebGL2 消耗的 `ToneMark` 音叉徽标、6 卡 3D `DotMatrixCheck` 与 `ToneAura` 边缘声学光晕 |
| **Lane-09** `tone-auth-shell`<br>连接自检与主壳品牌焕新专家 | `ui/src/pages/auth/{connect.tsx,login.tsx,bootstrap.tsx}`, `ui/src/components/{shell.tsx,lock-screen.tsx}` | `connect.tsx` 接入真实探活驱动的 6 卡 `DotMatrixCheck`；`shell.tsx` 替换旧 `V` 标为 `ToneMark` 并挂载实时通话驱动的 `ToneAura`；`login/bootstrap/lock-screen` 统一 `Tone` 工业页头 |
| **Lane-10** `tone-omni-admin`<br>语音配置向导与诊断页专家 | `ui/src/pages/admin/{speech.tsx,diag.tsx}`, `ui/src/guide/quick-init.tsx`, `ui/src/pages/ops/tenants.tsx` | `/settings/speech` 与 `quick-init.tsx` 支持免 ASR 本地全模态一键嗅探、传输/发声模式切换与探活；`/admin/diag` 接入 6 卡 `DotMatrixCheck`；`/ops/tenants` 展示引擎形态并核查 `¥` 金额 |
| **Lane-11** `tone-live-work`<br>软电话与实况墙声学反馈专家 | `ui/src/components/live-wall.tsx`, `ui/src/pages/work/phone.tsx`, `ui/src/pages/admin/calls.tsx` | `phone.tsx` 耳麦接管与 `live-wall.tsx` / `calls.tsx` 焦点通话联动 `ToneAura` 聆听/发声/急单状态及中文链路徽标（`全模态直通`/`音色联动`/`级联保底`），核查通话资费 `¥` 格式化 |
| **Lane-12** `gate21-audit`<br>红队穿刺与 Gate 21 终验官 | `ui/src/tests/omni-tone.test.tsx`, `scripts/gate21_omni.sh` | 编写 `omni-tone.test.tsx` 全覆盖组件、无障碍、零新 WebGL2 与免 ASR 配置流；编写并实跑 `scripts/gate21_omni.sh` 10 项全链路实证门禁（级联 `gate20` -> `gate19` -> `gate18` -> `gate17`） |

## 六、Gate 21 终验门禁契约（`scripts/gate21_omni.sh`，10 项硬核实证）

`scripts/gate21_omni.sh` 必须在真实本地 PostgreSQL 17（严禁 `--skip`）与真实构建产物上逐项验证并输出明确 `[GATE 21 PASS]`：

1. **Check 1/10 · 静态架构门禁与上游只读锁**：`./scripts/lint.sh` 5/5 全过；`git -C ds-bot status --porcelain` 为空且 `HEAD == f45bf59`；所有新增文件去扩展名长度 `<= 20` 且零 `*_v2 / *_new / *_patch / *_fix` 命名。
2. **Check 2/10 · PG17 迁移 `001..012` 与内网安全策略**：真实 PG17 执行 `001..012` 迁移成功，`24/24/24` 强制 RLS 表完整无缺，`public.provider_creds` 成功写入并读取 `protocol = 'local_omni'`；`NetPolicy.CheckLocalOmniURL` 在 `onprem` 下放行私网/回环并精准阻断公网 IP 与内部受保护端口（`8081/18080/5432/6379/17830`）。
3. **Check 3/10 · 内网全模态算力自动嗅探与探活**：`SniffLocal` 准确发现本地 `:8007` `local_omni` 服务与 `:8000` 多模态音频模型；`ProbeSpeech` 对 `ws_realtime` 与 `http_audio` 两类本地服务端均返回 `ok = true` 与真实毫秒级时延。
4. **Check 4/10 · `DriverLocalOmni` `ws_realtime` 双工音频直入与 `<15ms` 打断**：在 `EDITION=onprem` 且 **零 ASR 凭据** 下，验证 8kHz -> 16kHz PCM 直入、`native_audio` 8kHz 音频直出、`BargeIn(playedMS)` `<15ms` 发出 `response.cancel` + `conversation.item.truncate` 并清空下行缓冲。
5. **Check 5/10 · `DriverLocalOmni` `http_audio` 免 ASR 分段直入与 `hybrid_tts` 自定义音色联动**：验证内存 WAV 直喂多模态流式补全、部门自定义音色（如 `VoxCPM2` / `Ming-3.0` 方言策略）流式合成，且跨分片自曝语句（如 `"我是AI智能助手"`）在进入 TTS 前被 `IdentityScrubber` 100% 替换为部门专员真名。
6. **Check 6/10 · 右声道 `Channel = 1` 原话落库与 `check_record_evidence()` 实证**：在真实 PG17 上跑通 `EDITION=onprem` 免 ASR 的 `media_ws` 完整通话闭环，证明 `public.utterances` 同时落库 `channel = 1`（客户原话）与 `channel = 0`（净化后专员回复），且绑定 `evidence_seq` 的 `public.records` 经 `check_record_evidence()` 触发器校验成功入库，同时左声道 51-bit BCH 数字水印盲提 100% 通过。
7. **Check 7/10 · 话中故障无感降级（`local_omni` -> `local_cascade`）**：当主用 `local_omni` 服务异常中断且备有本地 `ASR + TTS` 凭据时，自动触发 `LiveEventFallback` 切换至 `DriverLocalCascade` 完成后续对话并写入审计记录。
8. **Check 8/10 · 网关免 ASR 就绪度、诊断穿透与 `Tone` 品牌元数据**：验证 `/api/v1/meta` 默认返回 `brand.name == "Tone"`，仅配置 `local_omni`（无独立 ASR）时 `/api/v1/onboarding/readiness` 返回 `ready: true`、`/api/v1/admin/diag` 与 `/api/v1/ops/tenants` 准确反映全模态引擎状态。
9. **Check 9/10 · 前端 Typecheck、`omni-tone.test.tsx`（全量 75+ Vitest）与五维去 AI 扫描**：`npm --prefix ui run typecheck` 与 `CI=1 npm --prefix ui test` 全绿；验证 `ToneMark`、6 卡 `DotMatrixCheck`、`ToneAura`（含 `liteMode` 降级与零新增 WebGL2）、免 ASR 配置界面、人民币 `¥` 显示及零禁用黑话/零原生占位提示属性。
10. **Check 10/10 · 全量 `gate20_depts.sh` 级联回归（含 `19/18/17`）与 `236,000 B` 首屏包硬门禁**：完整调用 `./scripts/gate20_depts.sh` 全绿通过；`VITE_TARGET=web` 构建产物 `0` 个 `*.map`、`0` 软电话符号泄漏、入口 `index-*.js <= 81,920 B`、未登录首屏静态总 JS **`<= 236,000 B`**。
