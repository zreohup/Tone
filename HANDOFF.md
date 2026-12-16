# HANDOFF.md — Vox 工程交付状态与 13 道发布门禁闭环基线

> **绑定根目录**：`/Users/onames/Projects/vox`（独立 Go 1.25 仓库，`module vox`，Wave 0 ～ Wave 7 全量闭环）
> **内嵌上游只读源码**：`./ds-bot`（`Fei-Craft/DS-Bot v0.4.12`，`prod` 分支 `HEAD f45bf59`，`git -C ds-bot status --porcelain` 恒为空）
> **权威规格契约**：根目录 `SPEC.md`、`GEMINI.md` 与 `specs/00-index.md` ～ `specs/05-ui-wails.md`

---

## 1. 当前交付状态（Wave 0 ～ Wave 7 全部闭环，13 道发布门禁全绿）

### 1.1 Wave 7 闭环交付摘要（自检 `diag`、专属运维群、终端故障上报与 Wave 6 微调）
1. **Wave 6 两处收尾微调（`internal/speech/{guard,rt_cascade}.go`, `cmd/voxd/{main,media_ws}.go`）**：
   - `GuardEngine.Rules()` 暴露深拷贝只读快照；`cmd/voxd/main.go` 启动预热默认 `Guards`，`mergeDynamicGuardRules` 保留基础规则并叠加动态 `GuardRules`（`prof == nil` 或空规则时同样热载租户护栏）。
   - `enqueuePacerFrame` 在 `audio.ErrPacerBackpressure` 时通过 `time.NewTimer(20ms)` 等待回落并响应 `ctx.Done()`、断连与 `pacer.Epoch()` 打断清空，实现下行音频零丢帧；同步修复 `cascadeSession` `downMu`/`emitMu` 并发竞态。
2. **`packs/default/pack.yaml` 专属运维群与 `ds-bot` 全自动幂等建真群（`packs/default/{pack.yaml,diag_bot.md}`, `internal/seed/loader.go`, `internal/outbox/dsbot.go`, `cmd/voxd/{main,store}.go`, `internal/api/{admin,bot,diag}.go`）**：
   - 新增 `grp_sys_diag`（`role: sys_diag`、`系统自检与故障运维群`、`系统运维专员` + `diag_bot.md` 只读排障指令）；`pgStore.UpsertGroup` 改用原子 `MergeTenantMeta` 不再覆盖 `grp_general_ops`。
   - `DSBotClient.ListBots`/`ListGroups`/`EnsureGroup` 与云端沙盒 `/api/bot` 满足 `ds-bot` 至少 2 个非私密 Bot 约束实现真群幂等建群；`pruneBotOutbound` 同时解包 `value`/`data` 封套，确保 `agent` 访问该群严格返回 `403` 而 `org_admin` 可见。
3. **服务端脱敏环形日志匣、8 项探针、`voxd diag` CLI 与 15 分钟防风暴自愈闭环（`migrations/003_diag.sql`, `internal/store/{db,models,diag}.go`, `cmd/voxd/{log,diag,cli,main}.go`, `internal/api/{diag,ws,router,deps,voice_pool,proxy}.go`）**：
   - `DiagLogRing`（`<= 50` 条 / `< 64 KB`）与 `store.RedactText` 全路径强脱敏（含 `Bearer`、`sk-`、`dsb_live_`、`vst_`/`vct_`/`vrt_`、嵌套转义 JSON、引号内凭据、`&` 边界及国内外手机号）。
   - 8 项探针（`pg`、`redis`、`esl`、`ort`、`disk`、`outbox`、`dsbot`、`cloud_gw`）+ 启动自检 + 60s 周期巡检 + `./bin/voxd diag [--json]`（存在 `critical` 项退出非 `0`）。
   - 新增受 `ENABLE + FORCE ROW LEVEL SECURITY` 保护的 `public.diag_incidents`，按 `SHA256(tenant_id|node|component|error_code)` 在 15 分钟窗内原子去重递增 `occurrences`；`ds-bot` 不可达时置 `dsbot_pending=true` 零递归并在恢复后补推；组件恢复后自动 `resolved` 并追发 `[已自愈恢复]` 事件；`WSHub` 按角色过滤仅向 `org_admin`/`super_admin` 扇出 `diag.alert`/`diag.resolved`。
4. **桌面端/前端静默上报与懒加载故障看板（`cmd/voxapp/{bind,ws}.go`, `ui/src/{lib/diag.ts,lib/bridge.ts,lib/ws.ts,lib/store.tsx,rtc/softphone.ts,dsbot-bridge/collab-host.tsx,components/shell.tsx,pages/admin/diag.tsx,App.tsx}`）**：
   - `cmd/voxapp` 与 Web UI 挂载 40 条有界脱敏日志环、10s 防抖及 `/api/v1/diag/report` 防循环保护（捕获 5xx、WSS 断连、SIP/麦克风失败及全局异常），支持认证（含 `BOOTSTRAP` PoP）与限流预鉴权通道。
   - `/admin/diag` 懒加载分包，保持未登录首屏 JS `259.70 kB (web)` / `259.23 kB (desktop)`（`<= 260 kB`）且 Chromium 峰值 WebGL2 画布 `<= 9`（`/admin/diag` 仅 `5` 个）。

### 1.2 Wave 6 闭环交付摘要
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
   - `mcp.Gateway.InvokeTool` 将全部 10 个 MCP 工具统一路由至 `execFastMCP`（高危写/外呼动作在 `TurnUntrustedVoice` 下严格执行 `403 mcp_approval_required`）；`DSBotClient.RunVoiceTask` 使用唯一幂等键 `callID + ":" + taskID` 支持同通电话连续派发多任务并回收擦除后的真实回复注入语音；`:8080/internal/media/ws` 强制 `vct_*` 单次票据校验，`:8090/metrics` 导出。

### 1.3 十三道发布门禁实测摘要（全绿）
- **Gate 1–8**：`./scripts/lint.sh`（0 违规）、`go vet`（含 `-tags wails`）、`make build-onprem build-cloud build-hardened build-desktop`（`0` 个 `*.map`）、PG17（含 `diag_incidents` `ENABLE+FORCE RLS`）+ Redis 全仓 16 包 `-race` + `-tags wails`、Vitest 32/32、Chromium 16 路由（`normal-gpu` 与 `--disable-gpu` 均 `maxWebGL2=9 <= 10`、`/admin/diag` 为 `5`、`clickable=true`、`pageErrors=0`）、未登录首屏 JS `259,699 B (web)` / `259,234 B (desktop)`（`<= 260,000 B`）。
- **Gate 9–12**：编译态 `bin/voxd` 实跑（`:18082/v1/voice/dispatch` 未鉴权 `401`、`:18088/internal/media/ws` 无票据 `401`、`:18090/metrics` `200`）、真库 `libonnxruntime.1.19.2.dylib` Silero VAD v5 ABI（`UsingNativeORT() == true`，零 `SIGSEGV`）、全二进制与 `ui/dist` 静态 REA 扫描 `0` 命中、Wave 6 闭环测试全通。
- **Gate 13（Wave 7 黑盒端到端实证）**：实跑 `./bin/voxd` 对接 `ds-bot` HTTP 服务与 PG17 `vox_gate13`，验证 `grp_sys_diag`（「系统自检与故障运维群」）与「系统运维专员」幂等建群（重启零重复）、`agent` `403` vs `org_admin` `200`、`POST /api/v1/diag/report` 5 连发防风暴去重（`occurrences=5`、1 次派单、`[REDACTED]`/`138****5678`、权威 UTC/IP/设备码/`fp_prefix`）、`ds-bot` 断连落库待补推与恢复后自动补发 + `[已自愈恢复]` 闭环及 `./bin/voxd diag --json` 结构化退出码。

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
