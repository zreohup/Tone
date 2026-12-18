# HANDOFF.md — Tone / Tone 工程交付状态与 22 道发布门禁闭环基线

> **绑定根目录**：`/Users/onames/Projects/tone`（独立 Go 1.25 仓库，`module tone`，Wave 0 ～ Wave 16 全量闭环）
> **内嵌上游只读源码**：`./ds-bot`（`Fei-Craft/DS-Bot v0.4.13`，`main` 分支 `HEAD 9f5c1ee`，`git -C ds-bot status --porcelain` 恒为空）
> **权威规格契约**：根目录 `SPEC.md`、`GEMINI.md` 与 `specs/00-index.md` ～ `specs/14-auto-tags.md`

---

## 1. 当前交付状态（Wave 0 ～ Wave 16 全部闭环，22 道发布门禁全绿，13/13 记名全票通过）

### 1.0 Wave 16 客户全周期自动打标、`ds-bot` 按标双向外呼与官方 `Tone` 酸绿声波徽标正式换装（`specs/14-auto-tags.md` + Gate 22 10/10 终审）
1. **第 25、26 张强制 RLS 表与两级标签字典存储底座（`migrations/013_auto_tags.sql`, `internal/store/{tags,tags_test,db,models,biz}.go`）**：
   - 新增 `migrations/013_auto_tags.sql`（13 个迁移，26/26/26 张强制 RLS 业务表，同步更新 `GEMINI.md` 与 `EnsureAppRole` 显式授权）：落地 `public.tag_defs`（支持全局 `dept_id=''` 与部门专属两级标签字典、`kind`、`exclusive_group`、`auto_opt_out`、`escalate_im`、`status` `active/candidate/merged`）与 `public.tag_events`（完整变更时间轴，含 `actor_kind`、`call_id`、`utterance_seq`、`evidence_quote`、`reason`），并在 `public.entries` 增加 `locked_tags TEXT[] NOT NULL DEFAULT '{}'`。
   - `internal/store/tags.go` 实现 `UpsertTagDef`、`ListTagDefs`、`DeleteTagDef`、`ApplyCallTags`（同互斥组自动新替旧 + `locked_tags` 锁标防覆写 + `auto_opt_out` 自动联动 `entries.opt_out=true` + 候选新标自动登记）、`ManualPatchEntryTags`（人工增删改锁标）、`PromoteCandidateTag`、`MergeTagDefs`（迁移所有客户标签与 `locked_tags` 并标旧字典 `merged`）、`ListEntryTagEvents`、`FindEntriesByTags` 与 `CreateBatch(source="tags")`（支持 `include_tags` / `exclude_tags` 且物理跳过 `opt_out=true`）。
2. **双阶段证据链打标引擎与挂机/未接全链路闭环（`internal/speech/tag_extract.go`, `cmd/toned/{media_ws,call_loop,main}.go`）**：
   - `internal/speech/tag_extract.go` 实现 `ExtractCallTags`（3s 有界 LLM 结构化提炼 + 否定前缀豁免确定性回退 + 强制绑定右声道 `Channel=1` 真实 `utterance_seq` 原话证据 + 单通最多 2 个净化候选新标）与零算力 `ExtractSignalTags`（未接通/秒挂信号标签）。
   - `cmd/toned/media_ws.go` 在 `finalizeCallAndExtract` 自动执行打标并落库，自动注入下一通电话第 0 秒 `cc.Tags` 记忆、命中 `escalate_im` 自动触发 `TopicCallEscalate`（`TagEscalated=true`）并实时广播 `WSHub.EmitCallTagged`；`cmd/toned/call_loop.go` 在未接通/重拨耗尽结算路径零算力补打信号标签；`cmd/toned/main.go` 装配 `toneTagHub`。
3. **`ds-bot` 出入双向联动、正交 `SetTagHub` 与 REST/WS 闭环（`internal/outbox/{call_ev,im_push}.go`, `internal/mcp/{tags,server}.go`, `packs/default/skills/call-ops/SKILL.md`, `internal/api/{tags_api,entries,admin,router,ws}.go`）**：
   - `CallCompletedEvent` 附带本次新增/变更与当前标签摘要（安全隔离于随机盐 `<untrusted_transcript>` 信封），`EscalationEvent` 新增 `TagEscalated -> "tag_escalated"`（`"命中重点关注标签"`，尊重 `im_notify_mode="off"`）。
   - `:8090/mcp` 经正交 `Gateway.SetTagHub` 挂载 `list_tags`、`tag_customer`、`queue_by_tags` 3 工具（全挂载 23 工具，10/15/18/20/23 零回归，零 `tenant_id` 入参，不可信语音轮次 100% 物理拦截），同步升级 `packs/default/skills/call-ops/SKILL.md`。
   - REST 层开放 `/api/v1/tags` CRUD/转正/合并、`/api/v1/entries/{id}/tags` 时间轴与人工锁标、`GET /api/v1/entries` 按标筛选、`POST /api/v1/batches` (`source="tags"`) 及 `WSHub.EmitCallTagged`（首轮审计查实并补齐 `ui/src/lib/ws.ts` 对 `call.tagged` 的 Web/Desktop 双端转发）。
4. **官方 `Tone` `#141518` 深炭底 + `#C4F82A` 酸绿 11 多边形声波徽标全站换装与前端闭环（`ui/public/tone-mark.svg`, `cmd/toneapp/*`, `ui/src/**`, `scripts/gate22_tags.sh`）**：
   - 基于 `cmd/toneapp/assets/tone-logo/` 官方矢量与 2048px 图标，统一换装 `ToneMark`、`ToneLockup`、Web Favicon（`ui/public/tone-mark.svg`）、桌面图标（`cmd/toneapp/build/appicon.png`）及登录/连接/初始化/锁屏/导航栏，完整保留 `data-tone-mark`/`data-tone-led` 契约与 0 WebGL2。
   - 新增懒加载 `ui/src/lib/tags-api.ts`、部门页两级标签字典与候选转正/合并管理（`depts.tsx`）、实况墙/通话记录/坐席台「客户标签与变更记录」时间轴抽屉（`live-wall.tsx`、`calls.tsx`、`phone.tsx`）及按标签筛选建外呼批次（`calls.tsx`）。
   - **终验铁证**：`./scripts/gate22_tags.sh` **`[GATE 22 PASS] ALL 10 CHECKS PASSED.`**（实时 PG17 零跳过，完整级联 Gate 21 -> 20 -> 19 -> 18 -> 17），Vitest **13 文件 / 86/86 PASS**，`VITE_TARGET=web` 入口 `index-DEDRBywh.js = 11,067 B`（`<= 81,920 B`）、未登录首屏静态总 JS **`234,161 B`**（`<= 236,000 B`、`tags-api` 零静态渗入、`0 *.map`、`0` 软电话符号），终审 **13/13 APPROVE**。

### 1.0.0 Wave 15 本地原生全模态语音引擎（`DriverLocalOmni`）与 `Tone` 工业声学界面（`specs/13-omni-tone.md` + Gate 21 10/10 终审）
1. **数据约束演进与私有化内网出网边界（`migrations/012_omni_tone.sql`, `internal/store/*`, `internal/seal/netguard.go`, `internal/llm/{source,sniff}.go`）**：
   - 新增 `migrations/012_omni_tone.sql`（12 个迁移，严守 `24/24/24` 强制 RLS 表零新增）：将 `provider_creds_protocol_chk` 扩至 15 种合法协议纳入 `'local_omni'`；`NetPolicy.CheckLocalOmniURL` 与 `LocalOmniDialControl`/`SafeLocalOmniClient` 在 `onprem` 下仅放行回环与私网网段（防 DNS 重绑定），硬阻断公网 IP 及内部受保护端口（`8081/18080/5432/6379/17830`）。
   - `internal/llm/sniff.go` 扩展 `:8007` 全模态端口及 `:8000` 全模态音频模型（`Qwen3-Omni`、`Ming-flash-omni` 等）自动发现并附带 `ws_realtime` / `http_audio` 传输提示。
2. **共享流式多引擎合成器、`DriverLocalOmni` 双传输驱动与无感降级（`internal/speech/{tts_emit,rt_omni,rt,router,probe}.go`, `cmd/toned/{media_ws,main}.go`, `deploy/onprem/{compose.yaml,.env.example}`）**：
   - `internal/speech/tts_emit.go` 抽离共享流式分句多引擎合成器（串联 `llm.NewIdentityScrubber(seatName)` + 6 类本地 TTS 引擎 + 24k->8k 降采样），供 `rt_cascade.go` 与 `rt_omni.go` 零重复复用。
   - `internal/speech/rt_omni.go` 落地 `DriverLocalOmni`：支持 `ws_realtime`（OpenAI-Realtime 双工流）与 `http_audio`（本地 VAD 切段内存 16kHz WAV 直喂 `/v1/chat/completions` 流式 SSE，免独立 ASR）双传输、`native_audio` 与 `hybrid_tts` 双发声、`<15ms` `BargeIn(playedMS)` 截断冲刷、工具调用及强制每轮客户语音产出 `LiveEventTranscript{Channel: 1, Final: true}`（100% 满足 PG17 `check_record_evidence()` 与左声道 51-bit BCH 盲水印）。
   - `rt.go`/`router.go`/`media_ws.go` 解锁 `EDITION=onprem && !StrictCascade` 下的免独立 ASR `local_omni` 路由（仍封锁公有云实时协议），补齐话中故障无感降级至 `DriverLocalCascade` 并落库 `voice.engine.failover` 审计，`ActiveCallsSnapshot` 与 `call.active` 端到端透传 `engine_mode`。
3. **网关免 ASR 就绪度、`Tone` 工业声学品牌与人民币 `¥` 全站统一（`internal/api/{deps,vault,onboard,diag,admin,depts}.go`, `cmd/toneapp/{wails.json,shell_wails.go}`, `ui/src/**`, `scripts/gate21_omni.sh`）**：
   - 默认品牌名升级为 `"Tone"`（`toneapp` 窗口/托盘名 `"Tone"` / `"Tone Desktop"`，二进制 `toneapp`/`toned`、钥匙串 `com.tone.desktop.pop.p256`、`TONE_*` 与 `X-Tone-*` 零破坏）；`/api/v1/onboarding/readiness` 免独立 ASR 就绪判定；`/api/v1/diag/*` 与 `/api/v1/ops/tenants` 输出 `voice_engine_mode`。
   - 新增三大纯 CSS/SVG 零 WebGL2 懒加载原语：`ToneMark`（音叉 `T` 徽标）、`DotMatrixCheck`（6 卡 3D 点阵自检阵列，支持 VDI `liteMode` 静态降级）与 `ToneAura`（边缘声学呼吸光晕），接入 `connect.tsx`、`shell.tsx`、`diag.tsx`、`live-wall.tsx`、`phone.tsx`；`/settings/speech` 与 `quick-init.tsx` 落地免 ASR 全模态配置与探活，全站金额统一人民币 `¥`。
   - **终验铁证**：`./scripts/gate21_omni.sh` **`[GATE 21 PASS] ALL 10 CHECKS PASSED.`**（实时 PG17 零跳过，完整级联 Gate 20 -> 19 -> 18 -> 17），Vitest **12 文件 / 77/77 PASS**，`VITE_TARGET=web` 入口 `index-C_Mx1PR8.js = 11,067 B`、未登录首屏静态总 JS **`234,161 B`**（`<= 236,000 B`、`0 *.map`、`0` 软电话符号），终审 **13/13 APPROVE**。

### 1.0.0 Wave 14.1 五项跨泳道断层收口与首屏静态包瘦身（`specs/12-dept-queues.md` §8 + 硬化 Gate 20 10/10 终审）
1. **共享 `DialPool` 多租户物理分桶与 `QueueLiveProvider` 租户作用域锁定（`internal/trunk/dial_pool.go`, `internal/api/depts.go`, `cmd/toned/call_loop.go`）**：
   - `QueueStat` 新增 `TenantID`，`DialPool` 内部 `queues`、`ring` 与 `deptInFlight` 全面升级为租户作用域复合键 `scopedQueueKey`/`scopedDeptKey`（空租户归一化为 `"local"`，对外 `QueueStat.QueueKey` 保持纯业务键 `dept:dpt_default`）；新增 `PauseTenantQueue`/`ResumeTenantQueue`/`TenantQueueSnapshots`。
   - `api.QueueLiveProvider`、`toneQueueLive`、`toneQueueHub.ListQueues`、`handleQueuesLive`、`handleQueuesSubroute`、`queueKeyBelongsToTenant` 与 `computeOpsTenantQueueMetrics` 全部显式传入 `tenantID`，双租户同 `dept:dpt_default` 暂停/配额/快照/穿透 0 交叉污染。
2. **未接通重拨耗尽高信噪比 IM 行动卡 & SIP `DeptID` 透传（`internal/sip/stream.go`, `internal/outbox/im_push.go`, `cmd/toned/call_loop.go`）**：
   - `sip.MediaStreamParams` 新增 `DeptID`，`BuildMediaStreamURL` 透传 `dept_id`，`BuildOutboundDialVars` 写入 `tone_dept_id`，`originateWithMedia` 全路径透传。
   - `outbox.ShouldFlagRetriesExhausted` 实现高信噪比分级过滤（`actionable` 下冷名单批量未接通不刷屏，关联简报/带回访事由/单通专项外呼触发 `RetriesExhausted = true`）；`OnSettled` 与 `settleUnansweredOutboundLeg` 统一调用 `escalateExhaustedUnanswered` 自动补建/复用 `open` 简报并幂等投递 `outbox.TopicCallEscalate` 5 行行动卡（`dedup_key = "im_esc:" + callID`）。
3. **到期自动回拨继承部门与 `Priority = 60` 快车道 & 全路径零自曝净词（`cmd/toned/{main,media_ws}.go`, `ui/src/lib/store.tsx`）**：
   - `RunDueBriefPatrolOnce` 按 `marked.DeptID -> prevCall.DeptID -> route.DeptID` 继承部门并写入 `QueueKey: "dept:" + deptID`、`Priority: 60` 与 `Variables["dept_id"]`。
   - `cmd/toned/media_ws.go` 中 Turn-0 `Greeting`、`LiveEventToolCall` `SoothingText`、离线回环与工具等待语 100% 强制经 `scrubIdentityText(seatName, ...)`（`0` 处绕过调用）；`ui/src/lib/store.tsx` 离线默认 `brandName` 净化为 `'企业语音协同工作台'`。
4. **Web 未登录首屏静态总 JS 从 `244,168 B` 压降至 `234,156 B`（`ui/src/{App.tsx,components/auth-routes.tsx,lib/store.tsx,lib/ws.ts,tests/budget.test.tsx,tests/depts.test.tsx}`, `scripts/gate20_depts.sh`）**：
   - 抽离已登录路由壳 `ui/src/components/auth-routes.tsx`（仅 `session != null` 懒加载 `LockScreen`/`AppShell`/14 后台路由），移除 `store.tsx` 顶层静态 `./diag` 与 `./bridge` 导入，将控制面 WS 多分支分发下沉至异步 `ui/src/lib/ws.ts`，并补齐 `P4-2b Depts` WebGL2 预算断言（常驻 `<= 7`、峰值 `<= 10`）。
   - **终验铁证**：硬化后的 `./scripts/gate20_depts.sh` **10/10 PASS**（`4m34s`，实时 PG17 零跳过，级联 Gate 19/18/17 全绿，保持 11 迁移 / `24/24/24` RLS 与 `./ds-bot @ f45bf59` 零改动），Vitest `69/69` PASS，`VITE_TARGET=web` 入口 `index-W6cWLCF-.js = 11,062 B`（较 `21,074 B` 压降 `-10,012 B`）、`vendor-react = 223,094 B`、未登录首屏静态总 JS **`234,156 B`**（`<= 236,000 B` 新硬上限、`0 *.map`、`0` 软电话符号），终审 **13/13 APPROVE**。

### 1.0.0 Wave 14 组织部门四层人设、双向多队列并发调度、环境声学与外部 IM 无人值守闭环（`specs/12-dept-queues.md` + Gate 20 10/10 终审）
1. **第 24 张强制 RLS 表 `public.depts` 与多队列存储底座（`migrations/011_dept_queues.sql`, `internal/store/{depts,db,models,biz,ops,auth,vault,call_loop}.go`）**：
   - 新增 `migrations/011_dept_queues.sql`（11 个迁移，24/24/24 张强制 RLS 业务表）：落地 `public.depts`、`trunks.inbound_resv`、`routes.dept_id`、`calls.{dept_id,queue_key,priority}`、`briefs.dept_id`，同步纳入 `db.go` `EnsureAppRole` 授权清单；提供 `UpsertDept`/`GetDept`/`ListDepts`/`DeleteDept`（活跃路由占用返 `409 ErrDeptInUse` 中文详情）/`EnsureDefaultDept` 及按 `priority DESC, created_at ASC` 排序的 `ClaimQueuedCalls`。
2. **中继呼入保底防饿死与多队列加权公平并发调度（`internal/trunk/{redis_gate,dial_pool}.go`）**：
   - `RedisGate` 扩展 `InboundResv` 呼入保底预留线（外呼硬顶 `MaxLines - InboundResv`，呼入空闲弹性用满 `MaxLines`）及 `ReserveInbound` 部门级呼入并发门控与 `TrunkActiveCounts`。
   - `DialPool` 升级为按 `QueueKey` 分桶的多队列加权 DRR + `Priority >= 50` 高优快车道调度器，支持部门级 `DeptMaxOutbound`、`PauseQueue`/`ResumeQueue` 零丢号热控与 `QueueSnapshots()`。
3. **20ms 自然空间底噪混音、四层角色管道、三档方言与零自曝护栏（`internal/audio/{ambient,pacer}.go`, `internal/llm/scrub.go`, `internal/speech/call_pipe.go`, `cmd/toned/media_ws.go`）**：
   - `internal/audio/ambient.go` 预构建 `hall_soft`/`office_desk`/`room_warm` 3 套 4.0s 电话频带自然空间循环底噪环（零单频正弦波、零咔哒过零衔接），`Pacer` 在说话时饱和混音、聆听空窗期持续输出环境底噪并在打断冲刷时不断相，左声道 51-bit BCH 水印原声 100% 零污染。
   - `internal/speech/call_pipe.go` 实现 `LoadSessionSpec`（`Tenant -> Dept -> Route -> PerCall`）与 `CompileRolePrompt`（全双工与级联同源共享），支持 `mandarin_clear`/`match_dialect`/`escalate_heavy` 三档方言策略；`llm.NewIdentityScrubber` 流式跨分片擦除改写 16 种自曝变体，清零 `media_ws.go` 残余内部测试自曝文案。
4. **无人值守外部 IM 精准升级、正交 `SetQueueHub` 与双端并发实况监控墙（`internal/outbox/im_push.go`, `internal/mcp/queues.go`, `cmd/toned/{main,call_loop}.go`, `internal/api/depts.go`, `ui/src/**`, `scripts/gate20_depts.sh`）**：
   - `ShouldEscalateToIM` 与 `TopicCallEscalate` 命中 5 类人工介入条件时向 `ds-bot` 投递含随机盐信封的 5 行 `call.escalation` 行动卡；`:8090/mcp` 经正交 `SetQueueHub` 挂载 `list_queues` 与 `queue_callback`（`priority = 90`，外部不可信语音轮次 100% 拒绝，`All10Tools()`/`SetCallHub` 10/15/18/20 工具零回归），并升级 `packs/default/skills/call-ops/SKILL.md`。
   - 前端新增独立懒加载 `ui/src/lib/depts-api.ts`、`/admin/depts` 配置页与零软电话依赖的 `ui/src/components/live-wall.tsx`（同时挂载于 `/admin/calls` 与 `/workspace/phone`），`store.tsx` 与 `ws.ts` 按 `call_id` 隔离多路并发字幕并贯通浏览器与 Wails 双端 `call.active`/`call.ended` 事件；首轮红队查杀并原地修复 3 项 P0/P1 缺陷（跨租户队列暂停/恢复越权、MCP `ListQueues` 跨租户泄漏、Wails 桌面事件漏接）。
   - **终验铁证**：`./scripts/gate20_depts.sh` **10/10 PASS**（实时 PG17 零跳过，级联 Gate 19/18/17 全绿），Vitest `66/66` PASS，`VITE_TARGET=web` 入口 `21,074 B` / 未登录首屏总 JS `244,168 B`（`<= 245,000 B`、`0 *.map`、`0` 软电话符号），终审 **13/13 APPROVE**。

### 1.0.0 Wave 13.1 生产真机九项跨泳道断链收口（`specs/11-call-loop.md` + 硬化 Gate 19 9/9 终审）
1. **单事务原子入队与 CAS 防双拨（`internal/store/{call_loop,models,biz,ops,auth}.go`, `cmd/toned/{main,store,call_loop}.go`）**：
   - 新增 `store.EnqueueOutboundCall` 单 RLS 事务完成 `ensureEntryTx`（拦截 `opt_out`）、补齐默认外呼路由/线路/主叫、插入带合法 UUIDv7 `call_id` 与 `attempt_no` 的 `calls(queued)` 与 `outbox(call_queue)` + `pg_notify`；`RunDueBriefPatrolOnce` 与 `pgStore.QueueCalls` 全部切换至该单事务路径，彻底根除到期自动回拨无 `call_id` 拒拨与非事务孤儿单。
   - 新增 `store.ClaimCallForDial` 原子 CAS（`queued -> dialing`），`enqueueCallQueueIntoDialPool` 入池前先抢占，彻底消除 `outbox.Relay` 与 `recoverQueuedCalls` 重启并发双拨并实时点亮管理台 `dialing_count`。
2. **本地级联多轮记忆、`ESLSupervisor` 动态外溢与双通道 ID 精确映射（`internal/speech/rt_cascade.go`, `internal/sip/bridge.go`, `cmd/toned/{media_ws,main,call_loop}.go`, `internal/api/calls.go`）**：
   - `internal/speech/rt_cascade.go` 导出 `WithMemoryTurns`/`MemoryTurnsFromContext`，`cascadeSession` 维护并发安全的有界多轮历史（保留最新 `system` 指令），`defaultCascadeResponder` 完整拼装多轮 `llm.Message`，彻底打通离线级联多轮上下文与 `steer_call(speak_now=false)`。
   - `sip.OverflowBridge` 新增 `ESLProvider func() *ESLClient`，`newToneMediaBridge` 无条件绑定 `b.activeESL`，确保生产 `ESLSupervisor` 模式下值班手机外溢随时可用。
   - 新增 `mediaWSServer.ResolveSwitchUUID` 与 `toneMediaBridge.resolveSwitchLegUUID`，在 `DisconnectAI`、`HandleRedlineBrake`、`BridgeCall`、`OverflowCall`、`TransferCall` 与 `POST /api/v1/calls/{id}/claim` 向 FreeSWITCH 发送 ESL 指令前统一将 `UUIDv7` 还原为真实 `UUIDv4` 通道标识。
3. **SIP 呼入驻留、重呼策略贯通、不可信语音全锁、三源批次与 SQL 聚合统计（`deploy/onprem/{freeswitch.xml,compose.yaml}`, `internal/mcp/call_loop.go`, `internal/api/{admin,biz}.go`, `ui/src/pages/admin/{calls,routes}.tsx`, `ui/src/tests/call-loop.test.tsx`, `scripts/gate19_call_loop.sh`）**：
   - `freeswitch.xml` 补齐 `tone_ai_inbound` 的 `answer` + `uuid_audio_stream`（含 `media_token`）+ `park` 驻留；`compose.yaml` 绑定 `127.0.0.1:8090:8090` 并透传 `TONE_MEDIA_TOKEN`。
   - `routes.{max_retries,retry_delay_sec}` 贯通 SQL -> Store -> REST -> `routes.tsx` -> 未接通自动按 `quiet_hours` 顺延排期重呼（首轮红队查杀并修复 `isBatchAbortedInDB` 解析 `tenants.meta["batches"]` 数组格式的缺陷，补齐 `kv == nil` 急停批次零重呼回归测试）。
   - `execTransferCall` 在 `UntrustedTurnFromContext == true` 下物理拦截全部 `seat` 与 `duty_phone` 模式；`calls.tsx` 与 `handleBatches` 精准分流 `manual`（`targets`）、`entries`（`entry_tag`）、`briefs`（`brief_ids`）；`GetCallStats` 单条 SQL `COUNT(*) FILTER (...)` 替代 `Limit: 1000` 内存遍历。
   - **终验铁证**：硬化后的 `./scripts/gate19_call_loop.sh` 9/9 全绿（实时 PG17 零跳过，级联 Gate 18 8/8 与 Gate 17 6/6），Vitest 61/61 PASS，`VITE_TARGET=web` 入口 `20,261 B` / 未登录首屏总 JS `243,355 B` / `0 *.map`，终审 **13/13 APPROVE**。

### 1.0.0 Wave 13 呼入外呼全双工贯通与协同闭环（`specs/11-call-loop.md` + Gate 19 9/9 终审）
1. **外线信令透传与外呼应答媒体回连（`deploy/onprem/freeswitch.xml`, `internal/sip/{stream,stream_test,dynroute}.go`）**：
   - `deploy/onprem/freeswitch.xml` 补齐 `tone_tenant_id` 默认回落 `local`，并在呼入 `uuid_audio_stream` WebSocket 参数完整透传 `call_id`、`tenant_id`、`direction=inbound`、`caller`、`callee`（规范 `&amp;` 转义）。
   - `internal/sip/stream.go` 落地 `BuildMediaStreamURL`、`BuildOutboundAnswerExec`、`BuildOutboundDialVars`（经 `api_on_answer` 触发 `uuid_audio_stream` 携带全量业务参数与 `media_token` 回连 `/internal/media/ws`）及 `BuildStreamStartCmd`；`RedactDialVars` 对 `api_on_answer` 等非凭据键的值统一执行 `RedactESLCommand` 彻底脱敏 `media_token`。
2. **原子批次入队、`DialPool` 零丢号并发池与崩溃恢复（`migrations/010_call_loop.sql`, `internal/store/{call_loop,biz,models}.go`, `internal/trunk/dial_pool.go`, `cmd/toned/{call_loop,main,store}.go`）**：
   - 新增增量迁移 `migrations/010_call_loop.sql`（共 10 个迁移，保持 23 张表 100% `ENABLE + FORCE ROW LEVEL SECURITY`）：扩展 `calls.attempt_no`、`routes.{max_retries,retry_delay_sec}`、`idx_calls_tenant_status` 部分索引，新增 `tone_sys.sys_queued_call_tenants()`（#19，`OWNER TO tone_sys`）。
   - `CreateBatch` 在单事务内统一完成 `EnsureEntryByPhone` 客户建档（自动跳过 `opt_out=true` 退订客户）、`calls(status='queued')` 与 `outbox(topic='call_queue')` 写入并触发 `pg_notify`；新增 `UpgradeEntryName`、`AbortBatchCalls`、`ClaimQueuedCalls`（`FOR UPDATE SKIP LOCKED`）、`IsDutyPhoneAllowed`、`EnqueueCallCompleted`。
   - `internal/trunk/dial_pool.go` 实现令牌桶并发外呼池（受 `MaxLines`、`CPSLimit`、`quiet_hours`、退订检查、批次急停键 `tone:batch_abort:{tid}:{batch_id}`、磁盘余量保护调控，瞬时限流通过绑定 `context` 的 `time.NewTimer` 退避续拨实现 20/20 零丢号，零 `time.Sleep`）；`cmd/toned/call_loop.go` 修复空 `task.TrunkID` 在拨号失败时 `Reserve`/`Release` 租约一致性，并按 `routes.{max_retries,retry_delay_sec}` 动态驱动复呼策略，启动自动执行 `recoverQueuedCalls` 恢复未完批次。
3. **千人千面上下文注入、挂机真名养成、口头回访排期与 `call.completed` 事件回流（`internal/speech/{call_ctx,cb_parse}.go`, `cmd/toned/media_ws.go`, `internal/outbox/{call_ev,relay}.go`）**：
   - `internal/speech/call_ctx.go` 聚合客户档案（自动剥离临时编号）、`calls.meta` 与 `variables`、历史 `briefs.latest_note`，安全渲染 `greeting` 与 `system_prompt` 模板并过滤注入字符与控制字符；`internal/speech/cb_parse.go` 确定性解析自然语言口头回访时间并按 `quiet_hours` 自动顺延至次日可呼时段。
   - `cmd/toned/media_ws.go` 挂机提炼自动升级客户真名（`UpgradeEntryName`）、按解析时间生成回访单与提醒、写入 `TopicCallCompleted`（`call.completed`）；`internal/outbox/call_ev.go` 将客户转写、摘要与提取字段全部封装进随机盐 `<untrusted_transcript salt="...">` 边界后投递至 `ds-bot` 业务协同群。
4. **受控 5 项通话 MCP 工具、`call-ops` 技能与前后台闭环（`internal/mcp/{call_loop,server}.go`, `packs/default/skills/call-ops/SKILL.md`, `packs/embed.go`, `deploy/dsbot.Dockerfile`, `internal/api/{ws,calls,admin,biz}.go`, `ui/src/**`, `scripts/gate19_call_loop.sh`）**：
   - `:8090/mcp` 保持 `All10Tools()` 零破坏，新增 `SetCallHub` 暴露 `list_briefs`、`update_brief`、`get_call`、`steer_call`、`transfer_call` 5 个受控工具（外部来电 `UntrustedTurnFromContext` 物理拦截；`transfer_call(duty_phone)` 在切断 AI 前强制校验租户白名单 `IsDutyPhoneAllowed` 防盗打；写入 `public.audits` 并经 `WSHub` 实时广播 `call.steered` / `call.transfer`）。
   - `packs/embed.go` 内嵌 `call-ops` 技能，`deploy/dsbot.Dockerfile`（`init-caps.js`）与 `toned` 启动同步至 `$DSH_HOME/skills/call-ops/SKILL.md` 及 `state.json`（`./ds-bot` 保持 `f45bf59` 零改动）。
   - 前端补齐纯浏览器模式 `/api/v1/ws` `call.steered` / `call.transfer` 事件转发（`ui/src/lib/{ws.ts,store.tsx}`）与坐席转接卡片提示（`phone.tsx`）、外呼批次变量与急停展示（`calls.tsx` 兼容 `done`/`completed`）；**Gate 19 实测全绿**：`./scripts/gate19_call_loop.sh` 全部 9 项检查 PASS（级联 Gate 18 8/8 与 Gate 17 6/6，实时 PG17 零跳过零波动），未登录首屏入口 **`20,261 B`**（`<= 80 KB`）、总 JS **`243,355 B (web)`**（`<= 245,000 B`、`0 *.map`），两轮盲审共查杀 7 处真实缺陷（含浏览器 WS 断链、批次状态枚举错配、`api_on_answer` `media_token` 日志泄漏、`DialPool` 空线路租约泄漏、`call.completed` 摘要越界包裹、批次急停错误处理及 UUIDv7 测试前缀 65.5s 碰撞），终审 **13/13 APPROVE**。

### 1.0.0 Wave 12.1 八大反孤岛收口闭环（2026 音色底座真金库直连、零伪音频与 Gate 18 8 项终审）
1. **真金库逐通多引擎直连与 `minimax_cloud` 云级联保真（`internal/speech/{router,rt_cascade,voice_resolve,cascade_hub_test}.go`, `cmd/toned/media_ws.go`）**：
   - `TenantSpeechRouter.ResolveTTS` 严格限定仅封装 `local_tts`，不再误包非 Cosy 协议；`openCascade` 与 `cmd/toned/media_ws.go` 逐通调用 `ResolveTTSClients` 并经 `WithTTSClients` 将租户加密金库解析的 `VoxCPM`/`Ming`/`Qwen3`/`MOSS`/`OpenAITTS`/`Cosy`/`MiniMax` 注入 `CascadeDriver.Dial`（自动跟随 `tone_cred_epoch` 热失效）。
   - `VoiceResolveInput` 增加 `CloudTTSReady` 与 `OnPrem` 门控：云端级联下保留 `minimax_cloud` 并经 `BorrowSecret` 实时调用 `/v1/t2a_v2` 输出 8kHz 下行；`onprem` 或 `TONE_NET_MODE=onprem` 下 `0` 次公网请求并 `<100ms` 切换本地 `VoxCPM2`/`Ming`。
   - 新增 `internal/speech/cascade_hub_test.go`（`TestCascadeHub`）：零静态环境变量 + 真实 `seal.Vault` 加密凭据，实测 `vault_voxcpm_live_call`（48kHz）、`vault_ming_live_call`（44.1kHz）、`vault_minimax_cloud_cascade_call`（32kHz `t2a_v2`）与 `onprem_minimax_zero_http_fallback`（`minimaxHits == 0`），4 组均输出非静音 8kHz PCM16 且毒丸 `local_cosy` 命中恒为 `0`。
2. **清零静默正弦波回退、沙盒技能内嵌与五维去 AI 收口（`internal/api/{voices_api,biz,admin}.go`, `cmd/toned/{main,runner}.go`, `packs/embed.go`, `deploy/{toned,dsbot}.Dockerfile`, `ui/src/**`, `scripts/gate18_voice_hub.sh`）**：
   - 彻底清零 `voices_api.go`/`biz.go`/`toneVoiceHub` 的离线正弦波伪音频与旧 `TTSPreviewFn` 劫持；未配置引擎统一返 `422 voice_engine_not_configured`，上游异常返 `502 voice_preview_failed`；`handleVoiceRevoke` 409 返自然中文引用明细并由 `ui/src/err/{biz-err,auth-err}.ts` 安全透传。
   - 新增 `packs/embed.go`（`VoiceStudioSkillMD`/`SkillsFS`），`deploy/toned.Dockerfile` 打包 `packs/`，`deploy/dsbot.Dockerfile` 预置 `/opt/dsh-template/skills/voice-studio/SKILL.md` 与 `/opt/tone/init-caps.js`，`cmd/toned/runner.go` 注入 `TONE_MCP_URL`，`syncVoiceStudioSkill` 幂等合并 `$DSH_HOME/bot/state.json` `capabilities.items`。
   - 全站清零 `实时语音通道一/二/三/A/B/C`、`AI 设计`、`AI 定制音色`、`选择 AI 坐席声音` 与可见英文音色代号，补齐未配置引擎直达金库引导；`scripts/gate18_voice_hub.sh` 升级为 8 项检查（新增 UI 五维去 AI 零命中扫描、技能内嵌与 Docker 校验及 `TestCascadeHub` 必跑门禁），未登录首屏入口维持 `20,128 B`、总 JS `243,222 B (web)`（`<= 245,000 B`、`0 *.map`）。

### 1.0.1 Wave 12 闭环交付摘要（2026 音色引擎底座扩展、频域净底噪、总后台音色模型穿透与受控 `voice-studio` 技能）
1. **双表无损扩约与 5+4+1 全引擎底座（`migrations/009_voice_hub.sql`, `internal/store/{voices,voices_test,vault_test,store_test}.go`, `internal/seed/voices.go`, `internal/speech/{pcm_clean,tts_voxcpm,tts_ming,tts_openai,voice_cloud,voice_resolve,rt_cascade,router}.go`）**：
   - 新增 `migrations/009_voice_hub.sql`（共 9 个迁移，保持 23 张强制 RLS 表不变），同步扩展 `public.voices`（10 引擎：`local_cosy`/`local_qwen3`/`local_moss`/`local_ming`/`local_voxcpm`/`openai_tts`/`moss_cloud`/`doubao_cloud`/`bailian_cloud`/`minimax_cloud`）与 `public.provider_creds`（14 协议，补入 `minimax_tts`/`local_qwen3`/`local_moss`/`local_ming`/`local_voxcpm`/`openai_tts`）；新增 `ListVoicesWithRouteRefs` 与 `FindVoiceRefs`。
   - 落地纯 Go 多采样率抗混叠重采样 `Resample24K`（48kHz 精确 1:2、44.1kHz 精确 80:147，主频漂移 `<0.04 Hz`）与 `CleanNoise`（80Hz 巴特沃斯高通 + 512 点 STFT 维纳软掩码，静音底噪压降 `11.95–14.53 dB`，语音 SNR 提升 `>11 dB`）。
   - 落地 `VoxCPMClient`（48kHz、句首圆括号捏声、定稿 32 步 / 通话流式 10 步双档与可控克隆）、`MingClient`（44.1kHz、0.5B 与 Ling V3 MoE tiny、`lingguang` 等预置及 `ErrMingModeConflict` 导演自由模式互斥锁）、`minimax_cloud`（`voice_design` + `t2a_v2`，`onprem`/`TONE_NET_MODE=onprem` 0 出网阻断）与 `OpenAISpeechClient`（通吃 IndexTTS-2.5 / ZONOS3-Mini / Kokoro-82M / voicebox `:17493` / Neiroha）；`internal/llm/sniff.go` 扩展至 6 语音端口并发探测（`:8002~:8006` + `:17493`）。
2. **总后台第 10 维「音色与模型」穿透、受控 MCP 三工具与全生命周期反孤岛（`internal/api/{vault,voices_api,biz,admin}.go`, `internal/mcp/{voices,server}.go`, `cmd/toned/main.go`, `packs/default/skills/voice-studio/SKILL.md`, `ui/src/{vault/vault-panel,ops/host-drawer,ops/org-detail,pages/admin/voice_studio,pages/admin/speech,components/voice_picker,guide/quick-init}.tsx`, `deploy/onprem/{compose.yaml,.env.example}`, `scripts/gate18_voice_hub.sh`）**：
   - `biz.go` 新增 `GET /api/v1/ops/tenants/{tid}/voices`（写 `ops.drilldown.voices` 审计，注入 `overview.voices_summary`，零密钥、物理剥离 `ref_wav_path`，无 4 小时排障码掩码内网 IP 与提示词/哈希）与 `POST /api/v1/ops/tenants/{tid}/voices/{vid}/preview`（无码 `403`，持码返回 51-bit BCH 盲水印 WAV 并写 `ops.drilldown.voice_preview` 审计）；`handleVoiceRevoke` 遇活跃路由或默认话术引用返 `409` 并指明具体名称。
   - `:8090/mcp` 保持 `All10Tools()` 零破坏，接入 `VoiceHub` 暴露 `list_voices`/`create_voice`/`preview_voice`（外部来电 `UntrustedTurnFromContext` 100% 物理阻断写/试听，禁绕过活体口令创建 `cloned`）；`toned` 启动幂等同步 `packs/default/skills/voice-studio/SKILL.md` 至 `$DSH_HOME/skills/voice-studio/SKILL.md`（`./ds-bot` 洁净锁定 `f45bf59`）。
   - 前端全线严格执行五维去 AI 化（零底层枚举/列名裸露、零斜杠标题、零 `placeholder`、全走 `formatUserError`），总后台新增第 5 页签「音色与模型」；**Gate 18 与 Gate 17 实测全绿**：`./scripts/gate18_voice_hub.sh` 全部 6 项 + `./scripts/gate17_voices.sh` 全部 6 项 PASS，16/16 包 `-race` + Wails `-race` PASS，未登录首屏入口 **`20,128 B`**（`<= 80 KB`）、总 JS **`243,222 B (web)` / `243,219 B (desktop)`**（`<= 245,000 B`、`0 *.map`），两轮审辩共查杀 5 处真实缺陷（含 `org-detail.tsx` 字段对齐、`router.go`/`toneVoiceHub` `TONE_NET_MODE=onprem` 断网锁、`local_ming` freeform 设计死锁及 `vault_test.go` `NewUUIDv7()[:8]` 65.5s 碰撞），终审 **13/13 APPROVE**。

### 1.1 Wave 11 闭环交付摘要（云端与开源双栈三模态音色工坊、51-bit 水印瞬态池、通话期跨引擎自愈与 Gate 17）
1. **数据库无损扩列与默认种子（`migrations/008_voice_studio.sql`, `internal/store/{models,ops,auth,voices,voices_test}.go`, `internal/seed/voices.go`）**：
   - 不新增业务表（保持 23 张强制 RLS 表基线），为 `public.voices` 无损扩展 `source_kind`（`preset`/`designed`/`cloned`）、`engine_kind`（6 引擎）、`target_model`、`voice_prompt`、`preview_text`、`ref_wav_path`、`ref_transcript`、`gender`、`lang`、`tags`、`fallback_id`、`meta` 与 `voices_source_integrity_chk`（放行无授权书的 `preset`/`designed`，强验 `cloned` `auth_doc_hash` + `snr_db >= 15.0`）。
   - 落地 `store.GetVoice`、`store.AdoptPresetVoice`（按租户+引擎+音色标识幂等纳管）、`store.FindLocalFallbackVoice`（同性别+标签交集排序）与 `seed.DefaultPresetVoices()`。
2. **开源与商业云双栈 6 引擎客户端及零磁盘 `VoiceRefCache`（`internal/speech/{tts_qwen3,tts_moss_oss,voice_cache,voice_cloud,voice_resolve,pipeline,rt_cascade}.go`）**：
   - 落地 `Qwen3TTSClient`（9 款官方预置、`VoiceDesign` 多候选 + OpenAI `instruct` 回退、24kHz 流式合成）、`MOSSLocalClient`（`MOSS-VoiceGenerator` + `MOSS-TTS-Realtime`）、`CosyVoiceClient`（`sft`/`instruct`/`zero_shot` + 7 款预置目录）与 `VoiceRefCache`（128 条 / 32 MB LRU、SHA-256 `seal_hash` 校验、租户目录与符号链接隔离）。
   - 落地 `CloudVoiceClient`（阿里百炼 `voice-enrollment`、火山豆包 `voice_design`、MOSS 云端 `MOSS-Voice-Design 2.0` + 持久化注册），在 `EDITION=onprem` 或 `TONE_NET_MODE=onprem` 下硬件级阻断公网调用（0 出网请求）。
   - 落地 `VoiceResolver.ResolveCallVoice`（`routes.voice_id > task > speech_cfg > 首个启用音色 > 同性别本地预置`）与 `<100ms` 云降本四级自愈（本地备份 `ref_wav_path` `zero_shot` -> `fallback_id` -> `FindLocalFallbackVoice` -> 本地同性别预置），绝不把云端 `speaker_ref`/`target_model` 裸传给本地引擎；接入 `cmd/toned/media_ws.go` 与 `internal/api/proxy.go`，同时扩展 `internal/llm/sniff.go` 探测 `:8002/:8003/:8004` 能力位。
3. **统一音色工坊 REST API、51-bit BCH 盲水印与前端三模态工坊（`internal/api/{voices_api,admin,onboard,proxy}.go`, `ui/src/pages/admin/{voice_studio,speech,routes}.tsx`, `ui/src/components/voice_picker.tsx`, `ui/src/guide/quick-init.tsx`, `deploy/onprem/{compose.yaml,.env.example}`, `scripts/gate17_voices.sh`）**：
   - 新增 `/api/v1/voices/{catalog,catalog/preview,adopt-preset,design,design/commit}` 并升级 `/{id}/preview`：预览音频强制通过 `seal.EmbedLeftQIM` 嵌入 51-bit BCH 租户盲水印；未定稿原始干声仅存服务端 15 分钟租户隔离瞬态池；拦截路径穿越、名人仿冒与客户端伪造 `ref_wav_path`；`onboard.go` 兼容 `source_kind='preset'` 与第 3 步选定 `voice_id`。
   - 前端懒加载三模态音色工坊（官方预置库、一句话设计三候选对比、真人授权克隆）、路由内联 `VoicePicker` 与 4 步向导免录音选音色/一句话定制直通第 4 步回环试拨；首屏入口 JS 维持 **`20,128 B`**（`<= 80 KB`），未登录首屏总 JS **`243,222 B (web)` / `243,219 B (desktop)`**（`<= 245,000 B`）。
   - **Gate 17 实测全绿**：`./scripts/gate17_voices.sh` 全部 6 项检查一次通过，全仓 16 包 `-race` + Wails `-race` + Vitest 56/56 + `./scripts/lint.sh` 全绿，两轮红队审计共查出并清零 6 项真实安全/契约缺陷，终审 **13/13 APPROVE**。

### 1.1 Wave 10 闭环交付摘要（运行时总装合流、Caddy 全面替代、跨栈契约对齐与第 16 道门禁）
1. **全面拥抱 Caddy v2、彻底清退 Nginx 与单二进制 SPA 静态托管（`deploy/toned.Dockerfile`, `deploy/onprem/{Caddyfile,compose.yaml,install.sh,trust-ca.sh}`, `deploy/cloud/{Caddyfile,compose.yaml}`, `internal/api/router.go`, `ui/vite.config.ts`）**：
   - 物理移除 `deploy/onprem/nginx.conf` 与 `deploy/cloud/nginx.conf`（`deploy/` 下 `nginx` 检索 `0` 命中），切换至 `caddy:2-alpine` + `Caddyfile`（内网 `:8443` `auto_https off` + `admin off` + TLS 1.2/1.3 + `flush_interval -1` 原生 WebSocket 透传 + `*.map` 404；云端 `{$TONE_PUBLIC_DOMAIN:localhost}` 自动 ACME + 封堵 `:8090`/`:17830`/`:18080` 与 `/mcp*`/`/v1/events*`/`/v1/groups*`/`/v1/bots*`/`*.map`）。
   - `deploy/onprem/compose.yaml` 与 `deploy/cloud/compose.yaml` 补齐 `TONE_SEAL_KEY`/`TONE_SEAL_KEY_PREV`、`TONE_CA_CERT_PATH`、`TONE_TLS_CERT_SHA256`、`TONE_SIP_REG_ADDR` 与持久化 `/var/lib/tone` 状态卷；`install.sh` 落盘 `0600` `tone.env`、签发 825 天叶证书并在 `<30` 天临期自动双指纹过渡（`[NEW_LEAF_PIN, PREV_LEAF_PIN, CA_PIN]`），新增 `deploy/onprem/trust-ca.sh` 客户端根证书一键信任脚本。
   - `internal/api/router.go` 支持单二进制直跑 SPA 静态托管（`TONE_WEB_DIR` -> `/usr/share/tone/web` -> `./ui/dist`，`*.map` 返回 `404`）；`ui/vite.config.ts` 增加 `/api`（含 `ws: true`）本地开发代理。
2. **根密钥持久化确定性派生、`rewrap-keys` 轮换与增量迁移 `007_vault_close.sql`（`migrations/007_vault_close.sql`, `internal/seal/envelope.go`, `internal/auth/eval_lic.go`, `internal/store/*`, `cmd/toned/{main,cli,store}.go`）**：
   - 保持 `migrations/001`～`006` 与 `embed.go`、`internal/llm/dsh.go`、`./ds-bot`（`f45bf59`）只读零改动；新增 `migrations/007_vault_close.sql`（共 7 个迁移，维持 23 张强制 RLS 业务表），补齐 `tone_sys.sys_resolve_cred_chain`（#14，`LEFT JOIN` 封堵 0 凭据 `allow_global_fallback=false` 回退盲区）与 `tone_sys.sys_resolve_sip_reg`（#15，补齐 `managed_by`/`dek_wrap` 信封元数据）。
   - 新增 `seal.EnsureOrLoadVault`（`0700` 目录 + `0600` 原子生成，拒绝静默退化内存随机密钥）与 `Vault.DeriveSubkey`（HKDF-SHA256 确定性派生 TOTP AES-256、JWT Ed25519、License Ed25519 与 WAV 存证子密钥，跨重启会话/双因素/许可永不失忆），落地 `./bin/toned rewrap-keys [--dsn ...] [--json]` 全租户 CAS 重封装运维子命令。
   - `cmd/toned/main.go` 完成四大运行时核心模块总装：`llm.NewTenantRouter`、`speech.NewTenantSpeechRouter`（接 `WithHybridKB` 与 `TTSPreviewFn`）、`sip.NewTrunkTable`（动态无盘外呼选路）+ `sip.NewRegistrar`（UDP/TCP `REGISTER` + 25s 保活）及 PG `LISTEN tone_cred_epoch`/`tone_trunk_changed` 断线重连热失效协程；`:18080` `ForwardChat` 注入租户上下文、`/v1/voice/{dispatch,ws}` 接入租户金库与 `SafeDialer`。
3. **4 步向导 8kHz 真实回环试拨、外线试拨、桌面无损二进制桥接与全站前后端契约对齐（`cmd/toned/media_ws.go`, `cmd/toneapp/bind.go`, `internal/api/*`, `ui/src/**`）**：
   - 新增单次即焚票据 `POST /api/v1/calls/loopback/ticket` + `/api/v1/calls/loopback/ws?loopback_ticket=...&sample_rate=8000`（8kHz 单声道 PCM16 上行对齐、`Int16Array` -> `AudioBufferSourceNode` 无缝下行播放、实时双轨 `utterance`、`barge_in`/`vad.barge_in` 即时打断、`hangup` 同步 `FinalizeCall` + 右声道提取 + `VerifyWAV` `summary` 回包）与外线试拨 `POST /api/v1/calls/dial`。
   - `cmd/toneapp/bind.go` 新增 `CallAPIBinary`（标准 Base64 无损传输），`ui/src/lib/net-ops.ts` 优先解码二进制流根除桌面端 WAV 试听与 ZIP 存证包损坏。
   - 全栈对齐开通就绪（`has_cred`/`has_provider`）、`quick-route` 单事务 5 步创建、网关扫描（`gateways`/`hits` + `vendor_hint`）、算力嗅探与测速（`endpoints`/`items`, `{cred_id}`）、真评估 `.lic` 与总后台签发/导入闭环、数组/对象双形态 `Schema.Spec` 归一化与 UTF-8 BOM CSV 导出、客户档案 `tags` 数组/字符串与 `{csv_text}` 导入、无密码建员工 `temp_password`、声纹活体挑战与排班资源默认字段。
   - 动态拆分 `alert-modal.tsx` 对 `offhook` 的静态引用，未登录首屏 JS 压降至 **`243,222 B (web)` / `243,219 B (desktop)`**（`<= 245,000 B`，距 `255,000 B` 红线留足 `> 11.7 kB` 裕度）。
4. **16 道发布门禁实测证据（Gate 1 ～ Gate 16 全绿）**：
   - **Gate 1（架构门禁）**：`./scripts/lint.sh` -> `[LINT OK] All 5 architectural gates passed.`
   - **Gate 2（只读基线）**：`git -C ds-bot status --porcelain` 空（`f45bf59`）；`migrations/001`～`006`、`migrations/embed.go`、`internal/llm/dsh.go` 相对 `3cfd31f` 零改动。
   - **Gate 3（Caddy 清退 Nginx）**：`grep -rn -i nginx deploy/` `0` 命中，`deploy/{onprem,cloud}/nginx.conf` 已物理移除。
   - **Gate 4（空库幂等迁移与 23 表强 RLS）**：PG17 全新空库执行 `./bin/toned-onprem migrate` 两次均返回 `migrations applied cleanly`，`tone_parts.schema_migrations = 7`，`public` 表 `23/23` 开启 `ENABLE + FORCE ROW LEVEL SECURITY`，`tone_sys` 窄函数完整落库。
   - **Gate 5（五目标产物构建）**：`ui-web`、`build-onprem`（`15M`）、`build-cloud`（`15M`）、`build-hardened`（`garble`，`16M`/`16M`）、`build-desktop`（`toneapp` `7.4M`）全绿，`ui/dist` 与 `cmd/toneapp/assets` 均 `0` 个 `*.map`。
   - **Gate 6（免登录首屏 JS 体积）**：`243,222 B (web)` / `243,219 B (desktop)`（均 `<= 245,000 B`）。
   - **Gate 7（全仓静态检查与竞争检测单测）**：`go vet ./cmd/... ./internal/...`、`go vet -tags wails ./cmd/toneapp/...` 0 告警；实时 PG17 下 `go test -race -count=1 ./cmd/... ./internal/...` 全仓 **16/16 包 PASS**；`go test -tags wails -race -count=1 ./cmd/toneapp/...` PASS；`tsc --noEmit` 0 错误；Vitest **9 文件 / 56 用例全绿**。
   - **Gate 8（无头浏览器全路由实测）**：Headless Chrome 遍历 13 条核心路由，`maxWebGL2 = 2 <= 5`，`pageErrors = []`。
   - **Gate 9（原生 ONNX Runtime ABI）**：`TONE_ORT_LIB=/tmp/ort-test/lib/libonnxruntime.1.19.2.dylib` 实跑 `TestRealLibONNXRuntimeMultiTensorSileroVADABI` PASS（`0.07s`）。
   - **Gate 10（静态 REA 零泄漏扫描）**：`ui/dist`、`cmd/toneapp/assets` 及全部 5 个编译二进制对遥测/品牌/禁用模型关键词扫描 `0` 命中。
   - **Gate 11–16（安全治理、跨进程重启持久性、密钥轮换与零替身跨栈契约往返）**：`TestGate16CrossProcessRestartAndRotation`（3 次独立 `toned` 实例重启 + TOTP 登录 + `providers/test` 解密探测 + 真实 UDP `SIP REGISTER` Digest `200 OK` 与对称 NAT 绑定 + 总后台 `.lic` 签发导入 + `rewrap-keys` 轮换后无旧密钥续解）、`TestGate16EmptyCredsNoFallback`（0 凭据 `allow_global_fallback=false` 严格拦截）与 `TestGate16ContractsAndLoopback`（SPA 回退、`*.map` 404、4 步向导、8kHz 回环 PCM + `barge_in` + `hangup` `VerifyWAV`、无密码建员工、活体声纹、标签/CSV 导入导出与双形态 `Schema.Spec`）全量 `-race` 实测 PASS（`ok tone/cmd/toned 4.472s`）；12 席两轮记名终审 **12/12 APPROVE**。

### 1.1 Wave 9 闭环交付摘要（主动式极简交付、两级加密金库、全生命周期反孤岛与三维去 AI 化）
1. **第 23 张强制 RLS 表、两级信封密码学与连接期 SSRF 防护墙（`migrations/006_tenant_vault.sql`, `internal/store/*`, `internal/seal/{envelope,netguard}.go`, `internal/auth/eval_lic.go`, `GEMINI.md`）**：
   - 新增 `public.provider_creds`（第 23 张 `ENABLE + FORCE ROW LEVEL SECURITY` 表，`auth_scheme='none'` / `>=29B` 联合校验）、`tenants` 治理锁（`sip_mode`/`model_mode`/`allow_global_fallback`/`cred_epoch`）、`trg_protect_ops_tenant` 触发器、`trunks` 拨测与 `reverse_reg` NAT 扩展列，及 `tone_sys.sys_resolve_provider_cred` 与 `tone_sys.sys_touch_sip_registration`（共 13 个 `tone_sys` 受控窄函数），同步更新 `EnsureAppRole`（23 表）与 `GEMINI.md`。
   - `internal/seal/envelope.go` 实现 `TONE_SEAL_KEY`/`TONE_SEAL_KEY_PREV` HKDF-SHA256 -> `tenants.dek_wrap`（62B 并发安全 CAS）-> AES-256-GCM 双层 AAD（`tenant_id|kind|managed_by|id`）两级信封加解密与 `BorrowSecret` 即时 `defer clear`；Write-Only 零回显（`json:"-"` + `slog.LogValuer`，持 `X-Tone-Support-Grant` 亦零明密文回传），改址未重传密钥立返 `422 secret_required_on_host_change`。
   - `internal/seal/netguard.go` 落地 `netip.Addr.Unmap()` + `net.Dialer.Control` 连接期双态 SSRF 防护墙；`internal/auth/eval_lic.go` 实现绑定硬件指纹与 `ClampClock` 的 30 天标准评估许可。
2. **主动 SIP 真拨测、四通道动态路由与免外线真机回环试拨（`internal/sip/*`, `internal/llm/{router,sniff,probe}.go`, `internal/speech/{router,probe}.go`, `internal/api/*`, `cmd/toned/*`, `cmd/toneapp/*`, `deploy/onprem/install.sh`）**：
   - 落地真实 RFC 3261 `SIP OPTIONS`（udp/tcp/tls 3s RTT + UA 指纹）、管理员按需 `/24` 网关扫描（`<2.8s`）、`reverse_reg` 恒定时间 Digest + 对称 NAT 锁定 + 25s 保活，及 `tone_trunk_changed` 无静态明文 XML 动态选路。
   - 保持 `internal/llm/dsh.go` 100% 只读零改动，实现 `chat`/`realtime`/`asr`/`tts` 四级锁门控动态路由（`tone_cred_epoch` 毫秒热失效）、内网算力端口嗅探（`:8000`/`:11434`/`:8001`/`:8002`）与四通道最小流式 TTFT 测速。
   - `install.sh` 自动签发带内网私网 IP-SAN 的 CA/服务端 HTTPS 证书并输出 `#/bootstrap?setup_code=...` 激活链接；`bootstrap` 可选 TOTP + 烧毁令牌（`410`）+ 一键 30 天评估许可；`202 enroll_ticket` -> `POST /api/v1/devices/enroll-by-code`（5 次错误按租户锁定）实现 5 秒直通登录；`toneapp` 新增 `lan_probe.go` 局域网主动发现 + TOFU 钉扎 + 通话防误关窗 + 锁屏草稿 AES-256-GCM 加密。
   - 打通 4 步快速开通向导 `/api/v1/onboarding/*` 与免外线回环试拨 `/api/v1/calls/loopback/ws`；加固 `cmd/toned/media_ws.go`（`StreamWAVWriter` 绑定 `dbCallID`、主被叫自动反查路由、按 `schemas.spec` 右声道三层安全门提取、`wsSafeConn` 写锁与 `ClaimDueBriefs` `SKIP LOCKED`）。
3. **全生命周期反孤岛与三维去 AI 化治理（`ui/src/**`）**：
   - 双轨报错墙 `ui/src/err/{auth-err,biz-err}.ts`（87+ 规范错误码 + SQLSTATE/堆栈拦截）+ 200 条脱敏 `DiagLogRing`、纯 TS ISO 18004 真二维码 `qr-svg.ts`、`formatRoleLabel` 全中文角色、PoP 二进制导出 `downloadWithPoP`、真实 WAV 音色试听与持久化撤权、租户金库面板 `VaultPanel`、4 步向导 `QuickInitWizard`、总后台四分区结构化穿透/托管抽屉/真实审批与审计表格；全站清零硬编码假 ID、`<pre>JSON.stringify`、裸 `err.message`、`placeholder` 与斜杠标题。
   - **Gate 1–15 实测基线**：`./scripts/lint.sh` 绿灯，`ds-bot` 洁净（`f45bf59`），空库 `MIGRATIONS=6` / `PUBLIC_TABLES=23,RLS_ENABLED=23,RLS_FORCED=23`，5 目标构建 `0 *.map`，未登录首屏 `253,700 B (web)` / `253,691 B (desktop)`（`<= 255,000 B`），16 包 `-race` + `-tags wails` + 45/45 Vitest 全绿，Chromium `maxWebGL2=0 <= 5`、`pageErrors=[]`，真 `libonnxruntime` ABI PASS，163 产物静态 REA 扫描 `0` 命中，编译态 `./bin/toned-onprem` Gate 10–14 全通，12 席记名终审 **12/12 APPROVE（100%，0 否决）**。

### 1.1 Wave 8 闭环交付摘要（双态总控穿透、AI 双向对话全落库、自包含知识库及业务防孤岛）
1. **数据库无损演进与 22 张 RLS 表（`migrations/005_biz_loop.sql`, `internal/store/{db,models,ops,biz}.go`, `GEMINI.md`）**：
   - 无损扩展 `speech_cfg`、`routes`、`calls`、`utterances`、`records`、`briefs` 列及索引，不改动锁定的 `migrations/001_init.sql` 与 `migrations/embed.go`。
   - 新增自包含知识库表 `public.kb_docs` 与 `public.kb_chunks`（`ENABLE + FORCE ROW LEVEL SECURITY`、`tone_migrator` 属主、`tsvector` + `pg_trgm` GIN 索引），数据库升级为固定 **22 张 RLS 业务表**；新增 `tone_sys.sys_ops_list_tenants()` 与 `tone_sys.sys_due_brief_tenants(TIMESTAMPTZ)` 受控 `SECURITY DEFINER` 窄函数（共 11 个）。
2. **零外部依赖知识库上传切片与混合检索（`internal/kb/{chunk,hybrid}.go`, `internal/api/biz.go`, `internal/speech/rt_cascade.go`, `internal/mcp/server.go`, `ui/src/pages/admin/schemas.tsx`）**：
   - 支持 Markdown/TXT/CSV/FAQ 上传粘贴滑窗切片与原子 FAQ 切片，100% 离线原生 PG 融合 `ts_rank_cd` + `pg_trgm` + 中文 `<=3` 字短词 `ILIKE` 检索（WeKnora 可选并行 RRF 融合），统一接入 `/api/v1/kb/{docs,search}`、`/admin/schemas` 知识库测试台、`CascadeDriver.WithHybridKB` 与 MCP `find_entry`。
3. **AI 双向对话 100% 异步落库与挂机自动线索提取（`cmd/toned/{cli,main,media_ws,store}.go`）**：
   - 落地 `./bin/toned init-ops` 幂等初始化 `ops` 总管子命令；`media_ws.go` 实现 UUIDv7 + `ext_call_id` 双轨映射、呼入未知号码自动建档 `entries`、动态每租户/每路由 `speech_cfg` 开场白（Turn-0 `greeting`）、独立 `persistCh`（`context.WithoutCancel` 挂机排空）完整落库 `channel=1` 客户语与全部 5 类 `channel=0` AI 回复（`speech`/`barge_truncated`/`soothing`/`tool_reply`/`guard_cutoff`）。
   - 挂机三事务隔离执行 `FinalizeCall`（含摘要 `summary` 与存证）、三层 `check_record_evidence()` 门禁右声道 `records` 自动提取及 `briefs` 生成；新增 15 秒级到期提醒巡检（`RunDueBriefPatrolOnce`），原子标记 `remind_fired_at` 并三路触发 `brief.reminder_due` WebSocket 强提醒、可选 `auto_callback` 入队及 `ds-bot` `grp_general_ops` 协同群卡片。
4. **Web 会话 PoP 登录、双态总后台穿透与无孤岛 CRM 闭环（`internal/api/{auth,mw,deps,biz,admin,calls,proxy,router,ws}.go`, `ui/src/{lib/web-pop.ts,lib/bridge.ts,lib/ws.ts,pages/ops/tenants.tsx,pages/admin/*,pages/work/phone.tsx}`）**：
   - 新增 `client_mode: "web_session"` 原生 WebCrypto ECDSA P-256（IEEE P1363 <-> ASN.1 DER）内存态会话 PoP 登录（含浏览器 `/api/v1/ws?token=...&pop=...` 升级与 `ws.ready` `conn_id` 绑定、`!window.isSecureContext` 明文内网 HTTP 引导横幅，物理桌面端 `202` 准入零退化），支持 `toneapp` 桌面端直达 `/ops/*` 与 `/admin/*`。
   - 打通 `EDITION=cloud` 与 `EDITION=onprem` 多分支集团双态总控台：`/api/v1/ops/tenants` 全量列表/开户/配额调整、9 维单租户穿透 `/api/v1/ops/tenants/{tid}/{overview,stats,calls,records,briefs,users,devices,routes,kb}`（写跨租户审计日志，默认脱敏，4h `X-Tone-Support-Grant` 解锁明文与原声）。
   - 落地 `GET/POST /api/v1/speech-configs` 动态注入 `:18080/v1/voice/dispatch`、`/api/v1/calls/stats` 统计大盘、真实外呼批次 `POST /api/v1/batches`、`/api/v1/records/export?format=csv|json` 与多轮跟进 `notes_log` 时间轴及 `/workspace/phone` 实时到期提醒横幅。

### 1.1 Wave 7.1 闭环交付摘要（上线前 P0/P1/P2 收口加固）
1. **统一幂等迁移器、`toned migrate` 与冷启动部署修复（`internal/store/db.go`, `cmd/toned/cli.go`, `deploy/onprem/install.sh`, `migrations/004_diag_ack.sql`, `GEMINI.md`）**：
   - `store.Migrate` 加事务级咨询锁 `pg_advisory_xact_lock(769002026)`，预先确保 `tone_migrator` 角色与 `tone_parts` Schema（`OWNER TO tone_migrator`）及 `tone_parts.schema_migrations(version, sha256, applied_at)`，按字典序应用 `001`～`004` 并强制校验已应用版本的 SHA-256，全量覆盖全新空库冷启动与二次幂等重入。
   - 新增 `./bin/toned migrate [--dsn <admin_dsn>]` 运维子命令；`deploy/onprem/install.sh` 改用 `migrations/[0-9][0-9][0-9]_*.sql` 字典序循环并落账 `tone_parts.schema_migrations`，彻底消除漏跑 `003`/`004` 风险；`GEMINI.md` 第 4 章同步更新为固定 20 张表（含 `diag_incidents`）。
2. **预鉴权 `POST /api/v1/diag/report` 公网防滥用与防提示词注入（`internal/api/{diag.go,deps.go,router.go,diag_test.go}`, `packs/default/diag_bot.md`）**：
   - 未鉴权通道硬上限 `32 KiB`（超限返回 `413`）与最多 `10` 条日志；新增进程内有界按 IP（`20/min`）+ 全局（`200/min`）滑动窗口限流器与 Redis 协同，Redis 宕机时严格 fail-closed。
   - 预鉴权通道强制校验 `component` 白名单，并将未知/随机 `error_code` 归一化为 `preauth_client_error`，封堵随机码绕过 15 分钟指纹去重；预鉴权事件只入库与推送管理看板，绝不自动派单给 `ds-bot` LLM。
   - 所有流向 `ds-bot` `grp_sys_diag` 的外部/终端文本（`summary`、`detail`、`logs`）统一剥离伪造标签并用随机 8 字节十六进制盐 `<untrusted_diag salt="...">...</untrusted_diag>` 包裹，配合 `packs/default/diag_bot.md` 防提示词注入指令。
3. **`diag_incidents` 30 天分批清理、维护静默窗与人工确认/关闭（`migrations/004_diag_ack.sql`, `internal/store/{diag.go,models.go}`, `cmd/toned/main.go`, `internal/api/diag.go`, `ui/src/pages/admin/diag.tsx`）**：
   - `migrations/004_diag_ack.sql` 将 `diag_incidents.status` 扩展为 `('open', 'acked', 'resolved')` 并增加 `acked_at`/`acked_by` 及 `status IN ('open', 'acked')` 活跃唯一索引。
   - 新增 `store.PruneDiagIncidents`（RLS `WithTx` 内按批 `LIMIT` 清理 `status <> 'open'` 且超 30 天历史），并在 `cmd/toned/main.go` 巡检循环中每小时非阻塞触发。
   - 新增管理端 `POST /api/v1/diag/silence`（`15`/`60`/`240` 分钟或 `0` 解除静默，持久化至租户元信息与 Redis TTL；静默期间照常入库但抑制 `WSHub` 告警与 `ds-bot` 派单）与 `POST /api/v1/diag/ack`（`ack`/`resolve`），前端 `/admin/diag` 同步落地静默横幅与单条确认/关闭按钮。
4. **未登录首屏 JS 压降至 `<= 250 kB` 与 WebGL2 峰值压降至 `<= 5`（`ui/src/lib/{diag.ts,diag-send.ts,store.tsx,ws.ts,bridge.ts}`, `ui/vite.config.ts`, `ui/src/pages/admin/diag.tsx`）**：
   - 将 `diag.ts` 中的脱敏正则与网络上报拆分至动态导入模块 `diag-send.ts`，延后加载 `ws.ts` 与 `audio-player.ts`，未登录首屏 JS 降至 **`249,297 B` (web)** / **`248,812 B` (desktop)**（距 `260 kB` 红线留足 `> 10 kB` 裕度）。
   - `/admin/diag` 改用零 WebGL2 原生 `<select>` 与轻 CSS 按钮，Chromium 无头实测 `normal-gpu` 峰值 WebGL2 画布 **`1`**（`/admin/diag` 为 **`0`**）、`--disable-gpu` 为 **`0`**，全部路由 `clickable=true`、`pageErrors=[]`。

### 1.2 Wave 7 闭环交付摘要（自检 `diag`、专属运维群、终端故障上报与 Wave 6 微调）
1. **Wave 6 两处收尾微调（`internal/speech/{guard,rt_cascade}.go`, `cmd/toned/{main,media_ws}.go`）**：
   - `GuardEngine.Rules()` 暴露深拷贝只读快照；`cmd/toned/main.go` 启动预热默认 `Guards`，`mergeDynamicGuardRules` 保留基础规则并叠加动态 `GuardRules`（`prof == nil` 或空规则时同样热载租户护栏）。
   - `enqueuePacerFrame` 在 `audio.ErrPacerBackpressure` 时通过 `time.NewTimer(20ms)` 等待回落并响应 `ctx.Done()`、断连与 `pacer.Epoch()` 打断清空，实现下行音频零丢帧；同步修复 `cascadeSession` `downMu`/`emitMu` 并发竞态。
2. **`packs/default/pack.yaml` 专属运维群与 `ds-bot` 全自动幂等建真群（`packs/default/{pack.yaml,diag_bot.md}`, `internal/seed/loader.go`, `internal/outbox/dsbot.go`, `cmd/toned/{main,store}.go`, `internal/api/{admin,bot,diag}.go`）**：
   - 新增 `grp_sys_diag`（`role: sys_diag`、`系统自检与故障运维群`、`系统运维专员` + `diag_bot.md` 只读排障指令）；`pgStore.UpsertGroup` 改用原子 `MergeTenantMeta` 不再覆盖 `grp_general_ops`。
   - `DSBotClient.ListBots`/`ListGroups`/`EnsureGroup` 与云端沙盒 `/api/bot` 满足 `ds-bot` 至少 2 个非私密 Bot 约束实现真群幂等建群；`pruneBotOutbound` 同时解包 `value`/`data` 封套，确保 `agent` 访问该群严格返回 `403` 而 `org_admin` 可见。
3. **服务端脱敏环形日志匣、8 项探针、`toned diag` CLI 与 15 分钟防风暴自愈闭环（`migrations/003_diag.sql`, `internal/store/{db,models,diag}.go`, `cmd/toned/{log,diag,cli,main}.go`, `internal/api/{diag,ws,router,deps,voice_pool,proxy}.go`）**：
   - `DiagLogRing`（`<= 50` 条 / `< 64 KB`）与 `store.RedactText` 全路径强脱敏（含 `Bearer`、`sk-`、`dsb_live_`、`vst_`/`vct_`/`vrt_`、嵌套转义 JSON、引号内凭据、`&` 边界及国内外手机号）。
   - 8 项探针（`pg`、`redis`、`esl`、`ort`、`disk`、`outbox`、`dsbot`、`cloud_gw`）+ 启动自检 + 60s 周期巡检 + `./bin/toned diag [--json]`（存在 `critical` 项退出非 `0`）。
   - 新增受 `ENABLE + FORCE ROW LEVEL SECURITY` 保护的 `public.diag_incidents`，按 `SHA256(tenant_id|node|component|error_code)` 在 15 分钟窗内原子去重递增 `occurrences`；`ds-bot` 不可达时置 `dsbot_pending=true` 零递归并在恢复后补推；组件恢复后自动 `resolved` 并追发 `[已自愈恢复]` 事件；`WSHub` 按角色过滤仅向 `org_admin`/`super_admin` 扇出 `diag.alert`/`diag.resolved`。
4. **桌面端/前端静默上报与懒加载故障看板（`cmd/toneapp/{bind,ws}.go`, `ui/src/{lib/diag.ts,lib/bridge.ts,lib/ws.ts,lib/store.tsx,rtc/softphone.ts,dsbot-bridge/collab-host.tsx,components/shell.tsx,pages/admin/diag.tsx,App.tsx}`）**：
   - `cmd/toneapp` 与 Web UI 挂载 40 条有界脱敏日志环、10s 防抖及 `/api/v1/diag/report` 防循环保护（捕获 5xx、WSS 断连、SIP/麦克风失败及全局异常），支持认证（含 `BOOTSTRAP` PoP）与限流预鉴权通道。
   - `/admin/diag` 懒加载分包，保持未登录首屏 JS `259.70 kB (web)` / `259.23 kB (desktop)`（`<= 260 kB`）且 Chromium 峰值 WebGL2 画布 `<= 9`（`/admin/diag` 仅 `5` 个）。

### 1.3 Wave 6 闭环交付摘要
1. **鉴权控制面 `:18080/v1/voice/dispatch` 与 `WSS /v1/voice/ws` 中继及 `WSHub` 状态扇出（`internal/api/{proxy.go,voice_pool.go,ws.go,deps.go}`）**：
   - 新增服务端内存密钥库 `VoiceVault`（仅从环境变量/配置加载，全仓零硬编码第三方域名或密钥），`LiveProfile` 扩展 `StrictCascade`、`DeliveryLeadMS`、`GuardRules`、`Tools`。
   - `:18080/v1/voice/dispatch` 强制校验 `X-Tone-Runner-Token` / `vst_*`+源 IP / 租户 `ScopedKey`（缺失或错误严格 `401`），校验云端余额预冻、`VoicePool` 并发租约与 `StrictCascade` 策略，签发单次消费 `vct_*` 票据并返回自有 `/v1/voice/ws` 中继地址；`:18080/v1/voice/ws` 原子核销 `vct_*`（防重放 `401`），在服务端内存注入上游密钥双向转发并在关闭时物理清零缓冲。
   - `WSHub` 新增 `EmitVoiceState`（`call.voice_state`）与 `EmitTaskStatus`（`call.task_status`），支持 Redis Pub/Sub 跨实例扇出。
2. **`CascadeDriver` 真流式闭环与三大云端实时协议 1:1 对齐（`internal/speech/rt*.go`）**：
   - `CascadeDriver.SendPCM16k` 完整打通 16kHz PCM -> `AsrServeClient` -> `Responder`（`kb.Client.SearchFailOpen` + `llm.Source.Stream` + `llm.ScrubText`）-> `CosyVoiceClient.SynthesizeStream`（24k->8k）及毫秒级 `CancelResponse`，并支持 `StrictCascade` 强制锁定本地可控级联。
   - `MOSSDriver` 实现真实 `MOSS-Live 1.1` 握手（`attach_session` -> `session_attached` -> `session.update` -> `media.mode(tagged-v1)` + `media.configure` -> `mic_state` -> 独立 `media.output.configure` 帧 + 15s `ping`/`pong` 保活）；`DoubaoDriver` 支持 V3 `gzip` 解压、无 `sessionID` 连接帧（`50/51/52`）、客户端打断帧（绝不上行发送 `ASRInfo(450)`）、工具调用解析与 `ChatTextQuery(501)` 记忆注入；`BailianDriver` 校准 `session.update` 与有界 `conversation.item.truncate` 及 `function_call_arguments.done`。
3. **通话中途热切流、55 分钟静音交接、流式 1s 存证与全量 10 MCP 工具（`cmd/toned/{media_ws.go,main.go}`, `internal/seal/stream_wav.go`, `internal/audio/pacer.go`, `internal/mcp/server.go`, `internal/outbox/dsbot.go`）**：
   - `media_ws.go` 落地会话守护循环：主 WS 异常断开 `<100ms` 自动切换下一档并携带 `warmMemory`（20 条流式 delta 聚合为 1 条整句 `MemoryTurn`，打断时按 `PlayedAudioMS / QueuedTurnMS` 等比截断）；支持 55 分钟（可配）双端静音窗口无感 `Session Handoff`。
   - 彻底移除 `ch0All`/`ch1All` 无界切片，接入 `<256 KB` 有界内存 `seal.StreamWAVWriter` 每秒落盘双声道 WAV + 51-bit BCH `EmbedLeftQIM` + `tone.seal.v2` 哈希链（挂机原子回写 RIFF 头并 `VerifyWAV` 100% 通过）；`Pacer` 启用 `TargetBufMS: 2800 / MaxPipeMS: 6400 / RingCapacity: 400 (8.0s)` 真高/低水位背压。
   - `mcp.Gateway.InvokeTool` 将全部 10 个 MCP 工具统一路由至 `execFastMCP`（高危写/外呼动作在 `TurnUntrustedVoice` 下严格执行 `403 mcp_approval_required`）；`DSBotClient.RunVoiceTask` 使用唯一幂等键 `callID + ":" + taskID` 支持同通电话连续派发多任务并回收擦除后的真实回复注入语音；`:8080/internal/media/ws` 强制 `vct_*` 单次票据校验，`:8090/metrics` 导出。

### 1.4 十四道发布门禁实测摘要（Wave 8 全绿）
- **Gate 1–8**：`./scripts/lint.sh`（0 违规）、`git -C ds-bot status --porcelain` 空（`f45bf59`）、`migrations/001_init.sql` 与 `migrations/embed.go` 零改动、`go vet`（含 `-tags wails`）、`make ui-web` + `make build-onprem build-cloud build-hardened build-desktop`（`0` 个 `*.map`）、PG17 全新空库 `./bin/toned migrate` 二次幂等（`tone_parts.schema_migrations` `001`～`005`，22/22 张 `public` 表 `ENABLE+FORCE RLS`）+ Redis 全仓 16 包 `-race` + `-tags wails`、Vitest 38/38、Chromium 无头遍历（`normal-gpu` 峰值 `maxWebGL2=1 <= 8`、`--disable-gpu` `0`、`allClickable=true`、`pageErrors=[]`）、未登录首屏 JS **`250,529 B` (web)** / **`250,526 B` (desktop)**（`<= 255,000 B`）。
- **Gate 9–13**：编译态 `bin/toned-onprem` 实跑、真库 `libonnxruntime.1.19.2.dylib` Silero VAD v5 ABI（`UsingNativeORT() == true`，零 `SIGSEGV`）、全二进制（`bin/toneapp`、`bin/toned*`）与 `ui/dist`/`cmd/toneapp/assets` 静态 REA 扫描 `0` 命中、`./bin/toned diag --json` 8 探针结构化输出全绿。
- **Gate 14（Wave 8 端到端全业务闭环实证）**：真实编译态 `./bin/toned-onprem` + PG17 + Redis 全链路实测通过：`./bin/toned init-ops` 幂等建总管 -> WebCrypto ECDSA P-256 `web_session` PoP 登录与 `/api/v1/ws?token=...&pop=...` 实时绑定（桌面 `202` 准入零退化）-> 双分支开户/配额调整 -> `speech-configs` 动态注入 `:18080/v1/voice/dispatch` -> 零外部依赖中文短词 FAQ 切片检索命中 -> 全双向 `persistCh` + Turn-0 开场白 + 挂机摘要/右声道证据线索/`briefs` + 15s 到期提醒巡检（`brief.reminder_due` + `grp_general_ops`）-> `/api/v1/calls/stats` + `batches` + CSV/JSON 导出 -> 总后台单租户穿透（无授权码默认脱敏 + 4h `X-Tone-Support-Grant` 解锁 + 跨租户审计落账）。

---

## 2. 剩余权衡说明与外部发行前置条件（仓内 P0/P1/P2 缺口已清零）

> Wave 11.1 收口已一次性补齐以下仓内缺口并通过 `./scripts/gate17_voices.sh` 全部 6 项实测：① `cmd/toned/main.go` 正式读取 `TONE_QWEN3_TTS_URL`/`TONE_MOSS_LOCAL_TTS_URL` 并将共享 `VoiceRefCache`、`VoiceResolver`、`Qwen3TTSClient`、`MOSSLocalClient` 注入 `CascadeDriver`、`mediaWSServer` 与 `api.Portal`；② `internal/speech/voice_cloud.go` 修正 MOSS 默认域名为 `https://api.mosi.cn`；③ 新增 `deploy/qwen3.Dockerfile` 与 `deploy/moss.Dockerfile` 并接入 `deploy/onprem/compose.yaml`；④ `/api/v1/voices/design` 补齐单租户每分钟限流（`10/min`）与在途设计会话上限（`12`），`design/commit` 落盘后立即预热共享 `VoiceRefCache`；⑤ `handleVoiceRevoke` 撤销音色时同步失效缓存并安全删除租户目录内孤儿 `.wav`。

1. **音色工坊试听水印与音质权衡**：预览接口统一经 8kHz 嵌入 51-bit BCH 盲水印以保证与电话存证提取链 100% 一致；如后续需要 24kHz 宽带试听体验，可在保持 8kHz 存证提取不变的前提下引入独立宽带水印方案。
2. **真实第三方语音沙盒实网联调**：使用正式凭据对 `MOSS-Live 1.1` / `MOSS-Voice-Design 2.0`、火山豆包 V3、阿里百炼 `voice-enrollment` 执行 3.2 节联调测试。
3. **运营商真实 SIP Trunk 互通**：在目标机房/专线环境完成早媒体 `183`、传真、彩铃与 RFC2833 DTMF 实网拨测。
4. **桌面端代码签名与公证**：接入 Apple Developer ID Notarization（macOS）与 Authenticode（Windows）证书完成发行签名。
5. **企业 Git 远端仓库与 CI/CD 流水线**：对接企业私有 Git 远端与自动化构建发布流水线。

---

## 3. 快速验证与第三方沙盒联调命令

### 3.1 本地全量回归门禁
```bash
cd /Users/onames/Projects/tone
./scripts/lint.sh && git -C ds-bot status --porcelain
go vet ./cmd/... ./internal/... && go vet -tags wails ./cmd/toneapp/...
TONE_TEST_PG_DSN="postgres://$(whoami)@127.0.0.1:5432/tone_test?sslmode=disable" \
  go test -race -count=1 ./cmd/... ./internal/...
go test -tags wails -race -count=1 ./cmd/toneapp/...
TONE_ORT_LIB=/tmp/ort-test/lib/libonnxruntime.1.19.2.dylib \
  go test -v -race -count=1 -run TestRealLibONNXRuntimeMultiTensorSileroVADABI ./internal/seal/...
npm --prefix ui run typecheck && CI=1 npm --prefix ui test
PATH="$PATH:$(go env GOPATH)/bin" make build-onprem build-cloud build-hardened build-desktop
```

### 3.2 真实第三方语音沙盒实网联调（默认安全跳过，配置凭据即激活）
```bash
# MOSS-Live 1.1 沙盒
TONE_SANDBOX_MOSS_URL="wss://<your-moss-endpoint>" \
TONE_SANDBOX_MOSS_AUTH="<your-moss-token>" \
  go test -v -count=1 -run TestLiveRealtimeProviderSandboxes/moss_live ./internal/speech/...

# 火山豆包 V3 沙盒
TONE_SANDBOX_DOUBAO_URL="wss://<your-doubao-endpoint>" \
TONE_SANDBOX_DOUBAO_AUTH="<your-doubao-token>" \
  go test -v -count=1 -run TestLiveRealtimeProviderSandboxes/doubao_rt ./internal/speech/...

# 阿里百炼实时语音沙盒
TONE_SANDBOX_BAILIAN_URL="wss://<your-bailian-endpoint>" \
TONE_SANDBOX_BAILIAN_AUTH="<your-bailian-token>" \
  go test -v -count=1 -run TestLiveRealtimeProviderSandboxes/bailian_rt ./internal/speech/...
```
