# HANDOFF.md — Vox 工程交付状态与 12 道发布门禁闭环基线

> **绑定根目录**：`/Users/onames/Projects/vox`（独立 Go 1.25 仓库，`module vox`，Wave 0 ～ Wave 6 全量闭环）
> **内嵌上游只读源码**：`./ds-bot`（`Fei-Craft/DS-Bot v0.4.12`，`prod` 分支 `HEAD f45bf59`，`git -C ds-bot status --porcelain` 恒为空）
> **权威规格契约**：根目录 `SPEC.md`、`GEMINI.md` 与 `specs/00-index.md` ～ `specs/05-ui-wails.md`

---

## 1. 当前交付状态（Wave 0 ～ Wave 6 全部闭环，12 道发布门禁全绿）

### 1.1 Wave 6 闭环交付摘要
1. **鉴权控制面 `:18080/v1/voice/dispatch` 与 `WSS /v1/voice/ws` 中继及 `WSHub` 状态扇出（`internal/api/{proxy.go,voice_pool.go,ws.go,deps.go}`）**：
   - 新增服务端内存密钥库 `VoiceVault`（仅从环境变量/配置加载，全仓零硬编码第三方域名或密钥），`LiveProfile` 扩展 `StrictCascade`、`DeliveryLeadMS`、`GuardRules`、`Tools`。
   - `:18080/v1/voice/dispatch` 强制校验 `X-Vox-Runner-Token` / `vst_*`+源 IP / 租户 `ScopedKey`（缺失或错误严格 `401`），校验云端余额预冻、`VoicePool` 并发租约与 `StrictCascade` 策略，签发单次消费 `vct_*` 票据并返回自有 `/v1/voice/ws` 中继地址；`:18080/v1/voice/ws` 原子核销 `vct_*`（防重放 `401`），在服务端内存注入上游密钥双向转发并在关闭时物理清零缓冲。
   - `WSHub` 新增 `EmitVoiceState`（`call.voice_state`）与 `EmitTaskStatus`（`call.task_status`），支持 Redis Pub/Sub 跨实例扇出。
2. **`CascadeDriver` 真流式闭环与三大云端实时协议 1:1 对齐（`internal/speech/rt*.go`）**：
   - `CascadeDriver.SendPCM16k` 完整打通 16kHz PCM -> `AsrServeClient` -> `Responder`（`kb.Client.SearchFailOpen` + `llm.Source.Stream` + `llm.ScrubText`）-> `CosyVoiceClient.SynthesizeStream`（24k->8k）及毫秒级 `CancelResponse`，并支持 `StrictCascade` 强制锁定本地可控级联。
   - `MOSSDriver` 实现真实 `MOSS-Live 1.1` 握手（`attach_session` -> `session_attached` -> `session.update` -> `media.mode(tagged-v1)` + `media.configure` -> `mic_state` -> 独立 `media.output.configure` 帧 + 15s `ping`/`pong` 保活）；`DoubaoDriver` 支持 V3 `gzip` 解压、无 `sessionID` 连接帧（`50/51/52`）、客户端打断帧（绝不上行发送 `ASRInfo(450)`）、工具调用解析与 `ChatTextQuery(501)` 记忆注入；`BailianDriver` 校准 `session.update` 与有界 `conversation.item.truncate` 及 `function_call_arguments.done`。
3. **通话中途热切流、55 分钟静音交接、流式 1s 存证与全量 10 MCP 工具（`cmd/voxd/{media_ws.go,main.go}`, `internal/seal/stream_wav.go`, `internal/audio/pacer.go`, `internal/mcp/server.go`, `internal/outbox/dsbot.go`）**：
   - `media_ws.go` 落地会话守护循环：主 WS 异常断开 `<100ms` 自动切换下一档并携带 `warmMemory`（20 条流式 delta 聚合为 1 条整句 `MemoryTurn`，打断时按 `PlayedAudioMS / QueuedTurnMS` 等比截断）；支持 55 分钟（可配）双端静音窗口无感 `Session Handoff`。
   - 彻底移除 `ch0All`/`ch1All` 无界切片，接入 `<256 KB` 有界内存 `seal.StreamWAVWriter` 每秒落盘双声道 WAV + 51-bit BCH `EmbedLeftQIM` + `vox.seal.v2` 哈希链（挂机原子回写 RIFF 头并 `VerifyWAV` 100% 通过）；`Pacer` 启用 `TargetBufMS: 2800 / MaxPipeMS: 6400 / RingCapacity: 400 (8.0s)` 真高/低水位背压。
   - `mcp.Gateway.InvokeTool` 将全部 10 个 MCP 工具统一路由至 `execFastMCP`（高危写/外呼动作在 `TurnUntrustedVoice` 下严格执行 `403 mcp_approval_required`）；`DSBotClient.RunVoiceTask` 使用唯一幂等键 `callID + ":" + taskID` 支持同通电话连续派发多任务并回收擦除后的真实回复注入语音；`:8080/internal/media/ws` 强制 `vct_*` 单次票据校验，`:8090/internal/media/ws` 校验 `VOX_MEDIA_TOKEN`/loopback。

### 1.2 十二道发布门禁实测摘要（全绿）
- **Gate 1–8**：`./scripts/lint.sh`（0 违规）、`go vet`（含 `-tags wails`）、`make build-onprem build-cloud build-hardened build-desktop`（`0` 个 `*.map`）、PG17+Redis 全仓 16 包 `-race` + `-tags wails`、Vitest 26/26、Chromium 14 路由（`normal-gpu` 与 `--disable-gpu` 均 `maxWebGL2=1 <= 10`、`clickable=true`、`pageErrors=0`）、未登录首屏 JS `246.92 kB (web)` / `246.44 kB (desktop)`（`<= 260 kB`）。
- **Gate 9–11**：编译态 `bin/voxd` 实跑（`:18080/v1/voice/dispatch` 未鉴权 `401`、`:8080/internal/media/ws` 无票据 `401`、`:8090/metrics` 10 项指标）、真库 `libonnxruntime.1.19.2.dylib` Silero VAD v5 ABI（`UsingNativeORT() == true`，零 `SIGSEGV`）、全二进制与 `ui/dist` 静态 REA 扫描 `0` 命中。
- **Gate 12（Wave 6 真实闭环 7 项子门禁全通）**：
  - `12.1` `EDITION=onprem` `/internal/media/ws` 8kHz PCM 二进制推流 -> `CascadeDriver` ASR -> LLM(`ScrubText`) -> TTS 音频回流 + `StrictCascade` 强制锁定。
  - `12.2` `:18080/v1/voice/dispatch` & `/v1/voice/ws` 鉴权与单次票据防重放、`:8080/internal/media/ws` 缺失/重放 `vct_*` -> `401`。
  - `12.3` `MOSS-Live 1.1` 握手、`Doubao V3` `gzip`+无 `sessionID` 帧+工具调用、`Bailian` `truncate`+`function_call_arguments.done`。
  - `12.4` 通话中途断链 `<100ms` 热切流（20 条 delta 聚合为 1 条 `MemoryTurn` + `PlayedAudioMS` 截断）与静音窗口 `Session Handoff`。
  - `12.5` 零 `ch0All`/`ch1All` 无界内存 + 5s 流式双声道 WAV 100% 通过 `VerifyWAV` 与 51-bit BCH 水印提取。
  - `12.6` 同通电话连续两次 `ds-bot` 异步任务（唯一 `Idempotency-Key` + 擦除回复注入）、全部 10 个 MCP 工具 `execFastMCP` 审批锁与 `WSHub` `call.voice_state`/`call.task_status` 扇出。
  - `12.7` 全产物静态 REA `0` 命中、首屏 `<= 260 kB`、Chromium + 真 `libonnxruntime` 全绿。

---

## 2. 外部运维与发行依赖（代码仓外环境条件）
1. 运营商真实 SIP Trunk（早媒体 `183` / 传真 / 彩铃 / DTMF RFC2833）实网互通与压力演练。
2. macOS Notarization / Windows Authenticode 桌面端发行签名。
3. 企业内部 Git 远端仓库与 CI/CD 自动化发布流水线。

---

## 3. 快速验证与第三方沙盒联调命令

### 3.1 本地全量回归门禁
```bash
cd /Users/onames/Projects/vox
./scripts/lint.sh && git -C ds-bot status --porcelain
go vet ./cmd/... ./internal/... && go vet -tags wails ./cmd/voxapp/...
VOX_TEST_PG_DSN="postgres://$(whoami)@127.0.0.1:5432/vox_test?sslmode=disable" \
  go test -race -count=1 ./cmd/... ./internal/...
go test -tags wails -race -count=1 ./cmd/voxapp/...
VOX_ORT_LIB=/tmp/ort-test/lib/libonnxruntime.1.19.2.dylib \
  go test -v -race -count=1 -run TestRealLibONNXRuntimeMultiTensorSileroVADABI ./internal/seal/...
npm --prefix ui run typecheck && CI=1 npm --prefix ui test
PATH="$PATH:$(go env GOPATH)/bin" make build-onprem build-cloud build-hardened build-desktop
```

### 3.2 真实第三方语音沙盒实网联调（默认安全跳过，配置凭据即激活）
```bash
# MOSS-Live 1.1 沙盒
VOX_SANDBOX_MOSS_URL="wss://<your-moss-endpoint>" \
VOX_SANDBOX_MOSS_AUTH="<your-moss-token>" \
  go test -v -count=1 -run TestLiveRealtimeProviderSandboxes/moss_live ./internal/speech/...

# 火山豆包 V3 沙盒
VOX_SANDBOX_DOUBAO_URL="wss://<your-doubao-endpoint>" \
VOX_SANDBOX_DOUBAO_AUTH="<your-doubao-token>" \
  go test -v -count=1 -run TestLiveRealtimeProviderSandboxes/doubao_rt ./internal/speech/...

# 阿里百炼实时语音沙盒
VOX_SANDBOX_BAILIAN_URL="wss://<your-bailian-endpoint>" \
VOX_SANDBOX_BAILIAN_AUTH="<your-bailian-token>" \
  go test -v -count=1 -run TestLiveRealtimeProviderSandboxes/bailian_rt ./internal/speech/...
```
