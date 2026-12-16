# HANDOFF.md — Vox 工程交付状态与 Wave 5 闭环基线

> **绑定根目录**：`/Users/onames/Projects/vox`（独立 Go 1.25 仓库，`module vox`）
> **内嵌上游只读源码**：`./ds-bot`（`Fei-Craft/DS-Bot v0.4.12`，`prod` 分支 `HEAD f45bf59`，`git -C ds-bot status --porcelain` 恒为空）
> **权威规格契约**：根目录 `SPEC.md`、`GEMINI.md` 与 `specs/00-index.md` ～ `specs/05-ui-wails.md`

---

## 1. 当前交付状态（Wave 0 ～ Wave 5 全部闭环，11 道发布门禁全绿）

### 1.1 Wave 5 实时全双工语音、零逆向资产与双态协同闭环摘要
1. **零本地资产服务端动态调度与防重放凭证（`internal/api/{voice_pool.go,calls.go,deps.go}`, `cmd/voxapp/bind.go`, `deploy/{cloud,onprem}/compose.yaml`）**：
   - `internal/api/voice_pool.go` 落地 Redis 原子 Lua `VoicePool`（支持无 Redis 内存回退）：按序多档并发租约（`moss_live` 默认上限 `3` -> `doubao_rt` `64` -> `bailian_rt` `64` -> `local_cascade`）毫秒级溢出切换与续租/释放；单次消费防重放通话票据 `IssueCallTicket`/`ConsumeCallTicket`（`vct_<32B hex>`，Redis `SET NX PX` 存 `SHA-256` 摘要，Lua 原子 `GET+DEL` 对重放、过期、跨租户与 `call_id` 不匹配一律 fail-closed `401`）。
   - `VoiceDispatchClient` 仅对接自有控制面 `PLATFORM_GATEWAY_URL` `POST /v1/voice/dispatch` 动态下发临时 `LiveProfile`（`EphemeralAuth`/`SystemPrompt` 挂机、急停、接管、锁屏与登出时 `clear()` 物理清零）；`POST /api/v1/calls/:id/voice-ticket` 仅在鉴权且租户隔离下签发；`handleCallClaim` 在 `BridgeCall` 之前强制调用 `DisconnectAI(callID)`。
   - `cmd/voxapp/bind.go` 新增 `RequestVoiceTicket`/`ClearVoiceTicket`/`LockWorkspace`，原始票据仅驻留 Go 进程可变 `[]byte`（绝不落盘或暴露至 WebView/localStorage），挂机（`IDLE`）、锁屏、登出与切换账号立即 `clear()` + `runtime.KeepAlive` 擦除。
   - `deploy/onprem/compose.yaml` 保持 100% 物理断网零 `LLM_*` 与零第三方语音域名；`deploy/cloud/compose.yaml` 仅透传 `PLATFORM_GATEWAY_URL`。
2. **原生 Go 多协议实时语音驱动、双水位节拍器与双脑非阻塞协同（`internal/audio/{pacer.go,resample.go}`, `internal/speech/rt*.go`, `internal/llm/scrub.go`, `cmd/voxd/{media_ws.go,main.go}`）**：
   - `internal/audio/pacer.go` & `resample.go` 升级双水位流控（`TargetBufMS`/`MaxPipeMS`）、按 `(runID, turnID, chunkID)` 单调累计 `playedAudioMS` 进度回执（`OnChunkCompleted`）与 `<=15ms` `ResetHardReceipt()` 毫秒级打断排空；补齐 16kHz -> 8kHz (`DownResampler16to8`) 与 24kHz -> 8kHz (`DownResampler24to8`) 抗混叠降采样。
   - `internal/speech/{rt.go,rt_moss.go,rt_doubao.go,rt_bailian.go,rt_cascade.go}` 基于 stdlib RFC 6455 `wsClient` 零外部依赖实现 4 套原生驱动（`moss_live` `tagged-v1` 40ms/16kHz + Standby 20% 降费 + `playback.stopped(played_audio_ms)`、`doubao_rt` V3 4 字节二进制帧 + `ASRInfo`/`ChatTTSText`、`bailian_rt` OpenAI-Realtime 事件 + `conversation.item.truncate`、`local_cascade` 断网本地级联），所有端点与凭据均由运行时 `LiveConfig` 注入，二进制零硬编码第三方域名或密钥；`LiveRouter` 支持断线/满池溢出时热重放短期对话上下文（`MemoryTurn`），`EDITION=onprem` 强制断网级联。
   - `internal/speech/rt_tasks.go` 落地 `TaskRelay`：仅向实时语音模型暴露 `run_task` 与 `task_status` 两个非阻塞工具，内置同目标合并去重、`>2500ms` 单次安抚话术、快路径 `internal/mcp`（保留 `mcp.WithUntrustedTurn` 审批拦截）与后台 `ds-bot`（强制 `outbox.WrapUntrustedTranscript` 隔离）分流、播音感知主动回注与挂机/急停 `CancelAll()` 清理。
   - `cmd/voxd/media_ws.go` 完整接入回声感知 + Silero VAD 上行静音门控、`<=15ms` `+10 dB` 人工打断精确截断、100% 本地 `0.1s` `GuardEngine` 红线急停、`<35ms` `DisconnectAI` 物理断连云端语音 WS 与挂机双声道 WAV 51-bit BCH `EmbedLeftQIM` + `vox.seal.v2` 封存；`internal/llm/scrub.go` 扩展流式品牌词擦除。
3. **品牌中性实时通话状态栏与前端防泄漏闭环（`ui/src/**`）**：
   - `ui/src/pages/work/phone.tsx` 与 `ui/src/lib/{store.tsx,types.ts,ws.ts}` 新增品牌中性状态胶囊（`待机休眠` / `实时对话中` / `后台处理中` / `已转人工接管`），订阅既有 `/api/v1/ws` 事件（`call.voice_state` / `call.task_status` / `guard.alert`），零第三方厂商词、零硬编码提示词与词表、零 `*.map`，未登录首屏同步+预加载保持 `<= 260 kB`（`web` `252.84 kB` / `desktop` `252.36 kB`）。

### 1.2 Wave 0 ～ Wave 4 已闭环基线
- 涵盖核心 14 个单层 `internal/*` 包、PG17 19 表四角色强制 RLS 与月度共址分区、真实 `libonnxruntime` 多张量 Silero VAD v5 C ABI、FreeSWITCH ESL 自动重连与 `uuid_audio_stream`、`:18080` 沙盒注册 `VOX_RUNNER_SECRET` 鉴权、`:8090/metrics` Prometheus 指标、Wails 双 CA Pin 轮换、前端完整入呼 SIP `INVITE`/`re-INVITE` 与 VDI `--disable-gpu` 降级。

---

## 2. 十一道发布门禁实测摘要（Wave 5 验收全绿）

1. **Gate 1（工程红线与洁净检查）**：`./scripts/lint.sh` 退出码 `0`；`git -C ds-bot status --porcelain` 为空（`HEAD=f45bf59`）；零跨通道越界修改。
2. **Gate 2（Go 静态检查）**：`go vet ./cmd/... ./internal/...` 与 `go vet -tags wails ./cmd/voxapp/...` 零告警。
3. **Gate 3（全目标构建与硬化）**：`make build-onprem build-cloud build-hardened build-desktop` 全绿，`ui/dist` 与 `bin/` 含 `0` 个 `*.map`。
4. **Gate 4（真实 PG17 + Redis 全仓 `-race`）**：16 个 Go 包 + `-tags wails` 100% 通过。
5. **Gate 5（前端类型与单测）**：`tsc --noEmit` 退出码 `0`；Vitest `4 files / 26 tests` 全绿。
6. **Gate 6 & 7（双目标构建与首屏预算）**：`web` `252.84 kB`、`desktop` `252.36 kB`（均 `<= 260 kB`），`0` 个 `*.map`。
7. **Gate 8（真实 Chromium 11+ 屏遍历与 `--disable-gpu` 降级）**：`desktop`（11 屏）与 `web`（13 屏）正常 GPU `maxWebGL2=2 <= 10`，`--disable-gpu` `maxWebGL2=0` 且控件可交互，零 `pageerror`。
8. **Gate 9（编译态 `bin/voxd` + `voxapp.Bridge` 全栈冒烟）**：真实 PG17 (`vox_e2e_app`) + Redis 实测通过。
9. **Gate 10（真实 `libonnxruntime` ABI、沙盒鉴权、指标与编排）**：`TestRealLibONNXRuntimeMultiTensorSileroVADABI` 加载真实 `libonnxruntime.1.26.0.dylib` 通过（`UsingNativeORT() == true`，零 `SIGSEGV`）；编译态 `bin/voxd` 实测 `:18090/metrics` 输出 Prometheus 指标、`:18080/internal/sandbox/register` 无令牌 `401` / 有效令牌 `200`；`deploy/{onprem,cloud}/compose.yaml` `config` 与 `sh -n deploy/onprem/install.sh` 通过。
10. **Gate 11.1（Anti-REA 静态零泄漏与内存清零审计）**：`strings`/正则扫描 `bin/voxapp`、`bin/voxd-{onprem,cloud}`、`bin/voxd-{onprem,cloud}-hardened`、`ui/dist`（`web` + `desktop`）与 `deploy/{onprem,cloud}/compose.yaml`，第三方语音域名/API 密钥/硬编码业务提示词均为 `0` 命中；单次票据重放/过期/跨租户 `401` 与挂机/锁屏/登出 `clear()` 内存清零全绿。
11. **Gate 11.2（全双工多云驱动、毫秒级打断与双脑协同 E2E）**：`TestPacerResetHardReceiptAndDownResampler16to8`、`TestMOSSDoubaoBailianDriversAndWarmMemoryFailover`、`TestTaskRelaySoothingCoalescingInjectionAndCleanup`、`TestVoicePoolRedisLuaSpilloverAndTicketReplay`、`TestVoiceDispatchProfileClearAndDisconnectAIBeforeBridge`、`TestWave4DualKeyMetricsDiskGuardAndMediaWSE2E`、`TestWave5CallTicketReplayAndDisconnectAI` 全部通过 `-race`。

---

## 3. 生产发布前外部依赖事项（需企业运维侧对接）

- 运营商真实 SIP Trunk 实网互通（早媒体 `183`/传真/彩铃/DTMF RFC2833 实测）与云端主平台 `/v1/voice/dispatch` 真实多云账号池对接。
- macOS Notarization / Windows Authenticode 客户端代码签名、企业 Git 远端仓库托管与 CI/CD 流水线。
