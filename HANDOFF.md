# HANDOFF.md — Vox 工程交付状态与 13 道发布门禁闭环基线

> **绑定根目录**：`/Users/onames/Projects/vox`（独立 Go 1.25 仓库，`module vox`，Wave 0 ～ Wave 7.1 全量闭环）
> **内嵌上游只读源码**：`./ds-bot`（`Fei-Craft/DS-Bot v0.4.12`，`prod` 分支 `HEAD f45bf59`，`git -C ds-bot status --porcelain` 恒为空）
> **权威规格契约**：根目录 `SPEC.md`、`GEMINI.md` 与 `specs/00-index.md` ～ `specs/05-ui-wails.md`

---

## 1. 当前交付状态（Wave 0 ～ Wave 7.1 全部闭环，13 道发布门禁全绿）

### 1.1 Wave 7.1 闭环交付摘要（上线前 P0/P1/P2 收口加固）
1. **统一幂等迁移器、`voxd migrate` 与冷启动部署修复（`internal/store/db.go`, `cmd/voxd/cli.go`, `deploy/onprem/install.sh`, `migrations/004_diag_ack.sql`, `GEMINI.md`）**：
   - `store.Migrate` 加事务级咨询锁 `pg_advisory_xact_lock(769002026)`，预先确保 `vox_migrator` 角色与 `vox_parts` Schema（`OWNER TO vox_migrator`）及 `vox_parts.schema_migrations(version, sha256, applied_at)`，按字典序应用 `001`～`004` 并强制校验已应用版本的 SHA-256，全量覆盖全新空库冷启动与二次幂等重入。
   - 新增 `./bin/voxd migrate [--dsn <admin_dsn>]` 运维子命令；`deploy/onprem/install.sh` 改用 `migrations/[0-9][0-9][0-9]_*.sql` 字典序循环并落账 `vox_parts.schema_migrations`，彻底消除漏跑 `003`/`004` 风险；`GEMINI.md` 第 4 章同步更新为固定 20 张表（含 `diag_incidents`）。
2. **预鉴权 `POST /api/v1/diag/report` 公网防滥用与防提示词注入（`internal/api/{diag.go,deps.go,router.go,diag_test.go}`, `packs/default/diag_bot.md`）**：
   - 未鉴权通道硬上限 `32 KiB`（超限返回 `413`）与最多 `10` 条日志；新增进程内有界按 IP（`20/min`）+ 全局（`200/min`）滑动窗口限流器与 Redis 协同，Redis 宕机时严格 fail-closed。
   - 预鉴权通道强制校验 `component` 白名单，并将未知/随机 `error_code` 归一化为 `preauth_client_error`，封堵随机码绕过 15 分钟指纹去重；预鉴权事件只入库与推送管理看板，绝不自动派单给 `ds-bot` LLM。
   - 所有流向 `ds-bot` `grp_sys_diag` 的外部/终端文本（`summary`、`detail`、`logs`）统一剥离伪造标签并用随机 8 字节十六进制盐 `<untrusted_diag salt="...">...</untrusted_diag>` 包裹，配合 `packs/default/diag_bot.md` 防提示词注入指令。
3. **`diag_incidents` 30 天分批清理、维护静默窗与人工确认/关闭（`migrations/004_diag_ack.sql`, `internal/store/{diag.go,models.go}`, `cmd/voxd/main.go`, `internal/api/diag.go`, `ui/src/pages/admin/diag.tsx`）**：
   - `migrations/004_diag_ack.sql` 将 `diag_incidents.status` 扩展为 `('open', 'acked', 'resolved')` 并增加 `acked_at`/`acked_by` 及 `status IN ('open', 'acked')` 活跃唯一索引。
   - 新增 `store.PruneDiagIncidents`（RLS `WithTx` 内按批 `LIMIT` 清理 `status <> 'open'` 且超 30 天历史），并在 `cmd/voxd/main.go` 巡检循环中每小时非阻塞触发。
   - 新增管理端 `POST /api/v1/diag/silence`（`15`/`60`/`240` 分钟或 `0` 解除静默，持久化至租户元信息与 Redis TTL；静默期间照常入库但抑制 `WSHub` 告警与 `ds-bot` 派单）与 `POST /api/v1/diag/ack`（`ack`/`resolve`），前端 `/admin/diag` 同步落地静默横幅与单条确认/关闭按钮。
4. **未登录首屏 JS 压降至 `<= 250 kB` 与 WebGL2 峰值压降至 `<= 5`（`ui/src/lib/{diag.ts,diag-send.ts,store.tsx,ws.ts,bridge.ts}`, `ui/vite.config.ts`, `ui/src/pages/admin/diag.tsx`）**：
   - 将 `diag.ts` 中的脱敏正则与网络上报拆分至动态导入模块 `diag-send.ts`，延后加载 `ws.ts` 与 `audio-player.ts`，未登录首屏 JS 降至 **`249,297 B` (web)** / **`248,812 B` (desktop)**（距 `260 kB` 红线留足 `> 10 kB` 裕度）。
   - `/admin/diag` 改用零 WebGL2 原生 `<select>` 与轻 CSS 按钮，Chromium 无头实测 `normal-gpu` 峰值 WebGL2 画布 **`1`**（`/admin/diag` 为 **`0`**）、`--disable-gpu` 为 **`0`**，全部路由 `clickable=true`、`pageErrors=[]`。

### 1.2 Wave 7 闭环交付摘要（自检 `diag`、专属运维群、终端故障上报与 Wave 6 微调）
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

### 1.3 Wave 6 闭环交付摘要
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

### 1.4 十三道发布门禁实测摘要（Wave 7.1 全绿）
- **Gate 1–8**：`./scripts/lint.sh`（0 违规）、`git -C ds-bot status --porcelain` 空（`f45bf59`）、`go vet`（含 `-tags wails`）、`sh -n deploy/onprem/install.sh`、`make ui-web` + `make build-onprem build-cloud build-hardened build-desktop`（`0` 个 `*.map`）、PG17 全新空库 `./bin/voxd migrate` 二次幂等（`vox_parts.schema_migrations` 属主 `vox_migrator`，20 张 `public` 表 100% `ENABLE+FORCE RLS`）+ Redis 全仓 16 包 `-race` + `-tags wails`、Vitest 35/35、Chromium 15+ 路由（`normal-gpu` 峰值 `maxWebGL2=1 <= 5`、`--disable-gpu` `0`、`/admin/diag` 为 `0`、`allClickable=true`、`pageErrors=[]`）、未登录首屏 JS **`249,297 B` (web)** / **`248,812 B` (desktop)**（`<= 250,000 B`）。
- **Gate 9–12**：编译态 `bin/voxd` 实跑、真库 `libonnxruntime.1.19.2.dylib` Silero VAD v5 ABI（`UsingNativeORT() == true`，零 `SIGSEGV`）、全二进制（`bin/voxapp`、`bin/voxd*`）与 `ui/dist`/`cmd/voxapp/assets` 静态 REA 扫描 `0` 命中、Wave 6 闭环测试全通。
- **Gate 13（Wave 7 / 7.1 黑盒与对抗实证）**：全新空库 `./bin/voxd migrate` 幂等与 SHA-256 校验、预鉴权 `POST /api/v1/diag/report`（`>32 KiB` 返 `413`、随机 `error_code` 归一化 `preauth_client_error`、Redis 断连本地限流 `429`、零 `ds-bot` 派单、`<untrusted_diag salt="...">` 伪造闭合标签中和）、`PruneDiagIncidents` 30 天分批清理、`POST /api/v1/diag/silence` 静默抑制 `WSHub`+`ds-bot`、`POST /api/v1/diag/ack` 人工确认/关闭，以及 `./bin/voxd diag --json` 8 探针结构化输出全绿。

---

## 2. 剩余外部环境与发行前置条件（仓内工程零遗留）

1. **真实第三方语音沙盒实网联调**：使用正式凭据对 `MOSS-Live 1.1`、火山豆包 V3、阿里百炼实时语音沙盒执行 3.2 节联调测试。
2. **运营商真实 SIP Trunk 互通**：在目标机房/专线环境完成早媒体 `183`、传真、彩铃与 RFC2833 DTMF 实网拨测。
3. **桌面端代码签名与公证**：接入 Apple Developer ID Notarization（macOS）与 Authenticode（Windows）证书完成发行签名。
4. **企业 Git 远端仓库与 CI/CD 流水线**：对接企业私有 Git 远端与自动化构建发布流水线。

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
