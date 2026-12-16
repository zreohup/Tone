# 11-call-loop：呼入外呼全双工贯通、令牌桶并发调度、千人千面背景注入与协同自动回访接管闭环契约

> **所属总纲**：根目录 `SPEC.md` · `GEMINI.md` · `specs/00-index.md` ～ `specs/10-voice-hub.md`
> **代码基线**：`main @ 69c02a2`（已落地 10 引擎音色与加密金库底座，9 个迁移 `001`～`009`，23 张强制 RLS 业务表，只读上游 `./ds-bot` 锁定 `f45bf59`）
> **核心使命**：在不破坏既有 18 道安全、声学、水印、离线气隙与白标门禁的前提下，彻底焊通 **「真实外线呼入号码透传 + 令牌桶并发批量外呼与媒体自动回连 + 千人千面客户档案与外呼目的动态注入 + 挂机 9 要素自动养成（客户真名回写与口头回访排期）+ 结构化挂机事件回流唤醒 `ds-bot` + `ds-bot` 自动化回访编排与在途通话主动话术干预及一键切入真人接管」** 的五环全产品周期自闭环，让协同工作台从独立聊天面板升级为 24 小时驱动电话收发、盯单回访与人机交接的业务中枢。

## 1. 全产品周期反功能孤岛闭环（七环全通，零断头路）

严禁把外呼批次、客户变量、挂机归档或协同工具写成各自为政的单点接口。本次交付的每一项能力必须完整跑通以下 **7 个产品生命周期环节**：

1. **环节一 · 外线信令与网关参数就绪（基础设施接入期）**：
   - 呼入拨号计划（`deploy/onprem/freeswitch.xml`）与外呼应答回连串完整透传 `call_id`、`tenant_id`（缺省安全落入 `local`）、`direction`（`inbound` 或 `outbound`）、`caller`（主叫号码）、`callee`（被叫号码）及业务上下文标识（`route_id`、`trunk_id`、`entry_id`、`batch_id`）；
   - 外线中继（`public.trunks`）配置的并发线数上限 `max_lines`、每秒发起呼叫速率 `cps_limit`、24 小时单号重呼上限 `retry_cap_24h` 与静默禁呼时段 `quiet_hours` 实时约束所有外呼通道。
2. **环节二 · 客户名录导入与唯一身份自动建档（开箱建档期）**：
   - 无论通过 CSV 批量导入（`POST /api/v1/entries/import`）、单条建档、单通直拨（`POST /api/v1/calls/dial`）、新建外呼批次（`POST /api/v1/batches`）还是陌生手机号首次呼入，系统一律通过 `EnsureEntryByPhone` 按归一化纯数字号码匹配或自动创建 `ent_` 前缀 UUIDv7 唯一客户档案，将 `entry_id` 关联至 `calls`、`records` 与 `briefs`，杜绝无客户 UID 的孤儿话单；
   - 已标记 `opt_out = true`（退订禁呼）的客户在批次筛选与拨号池出队前双重自动拦截，绝不误拨骚扰。
3. **环节三 · 令牌桶并发外呼与媒体自动回连（规模投产期）**：
   - 管理台新建外呼批次（`POST /api/v1/batches`）与协同台调用 `queue_calls` 在同一数据库事务内完成 `public.calls` 建单与 `public.outbox`（`topic = 'call_queue'`）投递；
   - `DialPool` 并发拨号池按中继 `MaxLines` 与 `CPSLimit` 令牌桶平滑并发发起 ESL `Originate`：瞬时突发的超速目标按毫秒级退避自动重排续拨（严禁静默丢弃第 11 个及以后的号码）；接通瞬间自动触发 `uuid_audio_stream` 回连 `/internal/media/ws` 开启实时双向语音对话，未接通、忙音或空号精确回写 `status = 'failed'`、`resolution = 'unanswered'` 并按路由重呼策略排期或回流通知。
4. **环节四 · 千人千面客户背景与本通目的动态注入（实时通话期）**：
   - 通话接通组装 `callSpeechProfile` 时，自动聚合三层上下文：① 路由与话术配置的业务目标 `objective` 及绑定的混合知识库；② 客户档案库 `entries` 中的真实姓名（自动过滤 `来电客户-xxxx` 与 `外呼客户-xxxx` 临时系统编号）、分组标签与历史档案备注；③ 当通外呼携带的 `calls.meta`、`queue_calls` 单通 `variables`（如回访事由、关联单号）及历史待办 `latest_note`；
   - 支持在开场白 `greeting` 与 `system_prompt` 中安全渲染 `{{name}}`、`{{callback_reason}}` 等双花括号模板槽位（客户尚无真实姓名时自动平滑退化为自然尊称，绝不吐出裸括号或临时尾号标签），并对所有源自历史外部对话的文本做控制字符清洗与长度限幅，严防跨通提示词污染。
5. **环节五 · 挂机 9 要素自动养成、口头回访排期与事件回流（事后沉淀期）**：
   - 挂机归档完整落盘客户 UID、姓名、手机号、毫秒级时间、时长、双轨逐句转写、右声道防篡改业务字段、跟进待办、双声道盲水印封存录音及含打断截断还原的己方回复；
   - **客户真名自动养成**：右声道证据核验提取出真实姓名后，若关联 `entries.name` 仍为系统自动生成的临时名（`来电客户-*` 或 `外呼客户-*`），自动升级更新为客户真实姓名（人工已录入的真实姓名严格保护不覆盖）；
   - **口头约定回访自动排期**：从客户右声道原话识别“下午三点再打”“明天上午十点回电”“一小时后联系”等改约表达，按租户时区换算为精确时间戳（若落入 `quiet_hours` 静默窗则自动顺延至首个合规外呼窗口），直接写入跟进单 `status = 'scheduled'`、`remind_at` 与 `auto_callback = true`；
   - **挂机事件全量回流 `ds-bot`**：每通电话结束（含呼入完成、外呼完成、未接通、红线或人工接管）均向 `public.outbox` 投递幂等 `call_completed` 事件，唤醒租户 `ds-bot` 业务协同群自动验收结果。
6. **环节六 · `ds-bot` 自动回访编排与在途通话主动接管（人机协同期）**：
   - 在保持 `All10Tools()` 精确 10 工具名零改动的前提下，`:8090/mcp` 通过 `SetCallHub` 受控开放 5 个双词协同工具（`list_briefs`、`update_brief`、`get_call`、`steer_call`、`transfer_call`），并配套内置 `call-ops` 协同技能；
   - `ds-bot` 既可定时或响应事件自动查待办、带专属背景发起回访、未接改发短信、办妥自动核销待办，也可在实时通话进行中调用 `steer_call` 往语音会话递话调整策略，或调用 `transfer_call` 在 35 毫秒内切断合成语音并通过 FreeSWITCH `uuid_bridge` 切入在线专席软电话（同步推送交接摘要卡）或外溢拨通值班负责人手机（按 `1` 确认接听）。
7. **环节七 · 批次急停、总后台穿透观测、审计封存与崩溃续跑（运维演进期）**：
   - 点击「全批次急停」（`POST /api/v1/batches/{id}/abort`）立即在 Redis 置位急停标志并将该批次未拨出的 `queued` 话单原子更新为 `canceled`，界面计数即时归零待拨队列；
   - 所有批次创建与急停、在途话术干预 `steer_call`、主动转人工 `transfer_call` 均记入哈希链审计表 `public.audits`，总后台单组织穿透页可观测外呼接通率与接管分布；`voxd` 进程重启后自动扫描恢复未完成的 `queued` 话单与 `scheduled` 到期回拨，零丢单、零重复轰炸。

## 2. 全栈五维「去 AI 拼接与去工程黑话」铁律

全栈实现必须严守五维命名与表达洁癖，杜绝 AI 翻译腔拼接词、补丁式后缀与底层实现词汇外露：

1. **UI 界面与文案维**：
   - 界面严禁裸露 `call_queue`、`auto_callback`、`steer_call`、`transfer_call`、`entry_id`、`unanswered`、`vars`、`{{callback_reason}}` 等代码字段与协议名；统一使用自然克制的政企中文（如「待拨队列」「到点自动回拨」「实时话术指引」「转接人工专席」「客户编号」「未接通」「回访事由」）；
   - 严禁斜杠 `/` 拼接标题（统一用「与」「及」「·」），所有表单控件一律采用显式 `<Field><FieldLabel>` 标签（严禁原生提示属性），错误提示统一经 `formatUserError` 输出「中文原因 + 下一步可执行动作」，底层堆栈仅写诊断环。
2. **Go 与 TypeScript 代码标识符维**：
   - 严禁翻译腔超长拼接标识符（如 `ProcessOutboundBatchAndInjectVariables`、`*_and_*`）及任何被架构门禁封禁的冗余后缀；
   - 统一采用短促精准的领域名词与动词：`DialPool`、`CallContext`、`RenderGreeting`、`ParseCallbackTime`、`UpgradeEntryName`、`SteerCall`、`TransferCall`、`CallHub`。
3. **文件夹与文件名维**：
   - 严守 14 个一级扁平领域包（零二级子包），所有目录名与文件去扩展名长度严格 `<= 20` 字符（带 `*_test.go` 的源文件基名 `<= 15` 字符），严禁出现 `*_v2`、`*_new`、`*_patch`、`*_fix` 文件名。
4. **HTTP 请求路径与 MCP 工具名维**：
   - REST 路径复用纯正名词层级（`/api/v1/batches`、`/api/v1/calls`、`/api/v1/briefs`）；
   - `:8090/mcp` 新增工具名严格采用极简双词 `动词_名词`：**`list_briefs`**、**`update_brief`**、**`get_call`**、**`steer_call`**、**`transfer_call`**。
5. **变量名、JSON 载荷与 SQL 列名维**：
   - 局部变量简明地道（`ctx`, `tid`, `cid`, `tgt`, `brf`），前后端 JSON 与 SQL 字段保持单一正交命名。去 AI 化仅剥离浮夸辞藻与胶水冗余，**100% 保留并深化高并发流控、防注入隔离、自动重呼与人机热交接的全部工程深度**。

## 3. 本地主控智能体实证裁决权

不预设机械的阶段标签；本规格给出的内部结构拆分与方法签名并非僵化教条——本地主控智能体（Agent-00）及各专职智能体在核对仓库实时 AST、PostgreSQL 分区约束与并发竞态实况后，若验证存在更简洁、更正交、吞吐或安全性更优的方案，**拥有完全实证覆盖裁决权**，在严守安全红线与 `./scripts/lint.sh` 门禁的前提下直接采用更优实现并附实测证据。

## 4. 数据库无损演进契约 (`migrations/010_call_loop.sql`)

文件名去扩展名 `010_call_loop`（13 字符 `<= 20`），维持 **23 张强制 RLS 业务表**数量不变，以无损 `ADD COLUMN IF NOT EXISTS` 与只读 `vox_sys` 窄函数补齐外呼重试计数、状态索引与跨重启恢复能力：

```sql
-- 010_call_loop.sql: Outbound attempt tracking, route retry policy, queued call recovery index & vox_sys narrow finder.
ALTER TABLE public.calls
    ADD COLUMN IF NOT EXISTS attempt_no INT NOT NULL DEFAULT 1;

ALTER TABLE public.routes
    ADD COLUMN IF NOT EXISTS max_retries INT NOT NULL DEFAULT 2,
    ADD COLUMN IF NOT EXISTS retry_delay_sec INT NOT NULL DEFAULT 900;

CREATE INDEX IF NOT EXISTS idx_calls_tenant_status
    ON public.calls (tenant_id, status, created_at ASC);

CREATE OR REPLACE FUNCTION vox_sys.sys_queued_call_tenants()
RETURNS TABLE (tenant_id TEXT)
LANGUAGE sql
SECURITY DEFINER
SET search_path = pg_catalog, public
AS $$
    SELECT DISTINCT c.tenant_id
    FROM public.calls c
    JOIN public.tenants t ON t.tenant_id = c.tenant_id
    WHERE t.status = 'active'
      AND c.direction = 'outbound'
      AND c.status = 'queued'
    ORDER BY c.tenant_id ASC;
$$;

ALTER FUNCTION vox_sys.sys_queued_call_tenants() OWNER TO vox_sys;
GRANT EXECUTE ON FUNCTION vox_sys.sys_queued_call_tenants() TO vox_app;
```

### 存储层核心闭环方法 (`internal/store/call_loop.go` & `internal/store/biz.go`)
1. **`CreateBatch` 同事务全闭环**：对每个有效目标号码自动调用事务内号码建档逻辑确保 `entry_id` 非空（已 `opt_out` 客户自动跳过），支持写入 `BatchTarget.Variables` 至 `calls.meta`，并在同一事务内向 `public.outbox` 插入 `topic = 'call_queue'` 消息（`dedup_key = "batch_q:" + batchID`）且触发 `pg_notify('vox_outbox', tid)`。
2. **`UpgradeEntryName(ctx, tenantID, entryID, realName)`**：当挂机核验出客户真实姓名（2～12 个合法汉字或字母）时，仅在 `entries.name` 为空、等于号码本身、或以 `来电客户-` / `外呼客户-` 开头时原地更新为真实姓名，绝不覆盖人工已维护的客户姓名。
3. **`AbortBatchCalls(ctx, tenantID, batchID)`**：将指定批次下所有 `status = 'queued'` 的话单原子更新为 `status = 'canceled'`、`resolution = 'failed'`、`ended_at = NOW()`，同步在 `tenants.meta['batches']` 标记批次 `aborted`。
4. **`ClaimQueuedCalls(ctx, tenantID, limit)` & `QueuedCallTenants(ctx)`**：采用 `FOR UPDATE SKIP LOCKED` 供 `voxd` 启动恢复或巡检续跑滞留的 `queued` 话单，并将状态推进至 `dialing` 防多副本重拨。

## 5. 五环核心技术契约

### 5.1 第一环与第二环：SIP 主被叫全透传、媒体自动回连与 `DialPool` 令牌桶并发调度
1. **呼入拨号计划补齐 (`deploy/onprem/freeswitch.xml`)**：
   - 入局拨号计划在执行 `answer` 与 `uuid_audio_stream` 前，确保缺省 `vox_tenant_id` 回落至 `local`，并将 WebSocket 地址完整拼接为：
     `ws://voxd:8090/internal/media/ws?call_id=${uuid}&amp;tenant_id=${vox_tenant_id}&amp;direction=inbound&amp;caller=${caller_id_number}&amp;callee=${destination_number}`（XML 属性与 `data` 内严格转义 `&amp;`）。
2. **外呼媒体流自动挂载 (`internal/sip/stream.go`)**：
   - 提供 `BuildMediaStreamURL(baseWSURL string, params MediaStreamParams) string` 与外呼应答执行串构造器：外呼 B-leg 应答后立即通过 FreeSWITCH `api_on_answer=uuid_audio_stream ${uuid} start <ws_url> mono 8k`（或等价 ESL 接通事件挂载）连回 `voxd` `/internal/media/ws`，携带 `call_id`、`tenant_id`、`direction=outbound`、`caller`（本机构外显 DID）、`callee`（目标客户手机号）、`route_id`、`trunk_id`、`entry_id`、`batch_id`。
3. **有界并发与令牌桶退避拨号池 (`internal/trunk/dial_pool.go`)**：
   - `DialPool` 管理租户与中继维度的并发拨号协程（默认全局工作池上限可配，单中继严格服从 `TrunkQuota.MaxLines` 与 `MaxTrunkCPS`）：
     - 出队前依次检查：① 磁盘低余量保护；② Redis 批次急停键 `vox:batch_abort:{tid}:{batch_id}`（命中则标 `canceled`）；③ 客户 `opt_out` 状态（命中则标 `canceled`）；④ `RedisGate.ReserveOutbound`；
     - 当 `ReserveOutbound` 因瞬时 `CPS` 速率或 `MaxLines` 满线返回暂缓（非永久拒绝）时，使用绑定 `ctx` 的 `time.NewTimer` 按 `120ms`～`1000ms` 抖动退避重排入池（**严禁使用阻塞硬睡眠，严禁直接 `continue` 丢弃超速号码**）；
     - 当因 `quiet_hours` 静默时段、24 小时单号重呼超限或外线不可达导致永久拒绝或 `Originate` 失败时，立即调用 `ReleaseCall` 并将 `calls` 行更新为 `status = 'failed'`、`resolution = 'unanswered'`（或 `'failed'`），若 `attempt_no <= routes.max_retries` 且属可重试未接原因，自动生成延时回拨计划或交由挂机回流事件通知 `ds-bot`。

### 5.2 第三环：千人千面客户背景与本通回访目的注入 (`internal/speech/call_ctx.go`)
1. **`CallContext` 聚合模型**：
   ```go
   type CallContext struct {
       Direction      string
       CustomerID     string
       CustomerName   string // 已剔除 来电客户-* / 外呼客户-* 临时前缀，未知时为空
       Phone          string
       Tags           string
       EntryNote      string
       LatestBrief    string
       CallbackReason string
       Variables      map[string]string
   }
   ```
2. **模板渲染与提示词组装**：
   - `RenderTemplate(tpl string, cc CallContext) string`：安全替换 `{{name}}`、`{{customer_name}}`、`{{phone}}`、`{{callback_reason}}` 及 `cc.Variables` 中的自定义键；若 `CustomerName` 为空，自动将句首 `{{name}}您好` / `{{customer_name}}，您好` 折叠为自然的 `您好`，残留未赋值槽位一律清空，绝不向语音合成器输出花括号或变量名；
   - `FormatContextBlock(cc CallContext) string`：清洗换行控制符与尖括号后（单字段上限 200 字，总块上限 800 字），生成结构化「当通客户与任务背景」段落拼入 `composeCallSystemPrompt`，使外呼接通第一秒即明确知晓客户身份、历史沟通进展与本次拨打的具体目的。

### 5.3 第四环：口头约定回访自动排期与挂机事件全量回流 (`internal/speech/cb_parse.go` & `internal/outbox/call_ev.go`)
1. **`ParseCallbackTime(now time.Time, loc *time.Location, quietHours []byte, utterances []string) (remindAt time.Time, reason string, matched bool)`**：
   - 纯确定性解析客户右声道原话中的回访请求（必须同时命中“再打/回电/回拨/联系我/晚点打/改天打/在忙/开会/开车”等回访意图词与时间表达，防止把普通业务咨询日期误判为回拨预约）；
   - 支持相对时长（“半小时后”“一小时后”“两小时后”）、当日时段（“下午三点”“晚上七点半”）、跨日锚点（“明天上午九点”“后天下午两点”“周四上午”）自动换算；若目标时刻落入租户 `quiet_hours` 静默时段，则自动顺延至静默窗结束后的首个合规整刻钟；
   - 命中时，`finalizeCallAndExtract` 创建的 `public.briefs` 直接置为 `status = 'scheduled'`、`remind_at = &remindAt`、`auto_callback = true`，由既有 15 秒巡检器 `RunDueBriefPatrolOnce` 到点自动携带最新摘要触发回拨。
2. **`TopicCallCompleted` (`call_completed`) 挂机回流事件**：
   - 无论呼入挂断、外呼通话挂断还是外呼未接通挂断，均向 `public.outbox` 写入 `topic = 'call_completed'`（`dedup_key = "call_done:" + dbCallID`）；
   - `outbox.Relay` 注册 `TopicCallCompleted` 处理器，自动唤醒租户沙盒并调用 `DSBotClient.IngestEvent`（`source: "vox.call"`, `type: "call.completed"`）推送至业务协同群，其中客户原话摘要统一经 `WrapUntrustedTranscript` 包裹随机盐隔离信封，结构化字段含 `call_id`、`entry_id`、`brief_id`、`record_id`、`batch_id`、`direction`、`phone`、`customer_name`、`duration_sec`、`resolution`、`fields`、`auto_scheduled_at`。

### 5.4 第五环：`:8090/mcp` 五大受控协同工具与内置 `call-ops` 技能 (`internal/mcp/call_loop.go` & `packs/`)
1. **零回归正交挂载**：`All10Tools()` 保持原 10 个工具名一字不改；`mcp.Gateway` 新增 `SetCallHub(h CallHub)`，按租户上下文动态暴露以下 5 个零 `tenant_id` 参数工具：
   - **`list_briefs`**：入参 `{status, level, entry_id, due_only, query, limit}`，返回待办列表（含关联客户姓名、手机号、上次通话结局、预约时间与跟进摘要）；**安全锁**：外部不可信语音轮次（`UntrustedTurnFromContext == true`）直接拒绝，防电话侧套取机构待办台账。
   - **`update_brief`**：入参 `{brief_id, status, outcome_tag, intent, note, remind_at, auto_callback, resolve}`，底层复用 `Store.UpdateBriefFollowup` 追加不可覆盖时间轴；**安全锁**：外部不可信语音轮次直接拒绝。
   - **`get_call`**：入参 `{call_id, limit}`（传 `call_id` 返回单通 9 要素详情、双轨转写与提取字段；不传 `call_id` 返回最近 `limit` 通话单摘要）；**安全锁**：外部不可信语音轮次直接拒绝。
   - **`steer_call`**：入参 `{call_id, directive, speak_now}`，向本租户当前在线的活跃通话注入实时策略指引（`speak_now=false` 时作为系统级补充指令注入会话上下文供下一轮回复生效；`speak_now=true` 时在静音窗口直接播报提示语），同步向坐席工作台推送 `call.steered` 事件并写 `audits`（`action = "call.steer"`）；**安全锁**：外部不可信语音轮次 100% 物理拒绝。
   - **`transfer_call`**：入参 `{call_id, mode, target, reason}`（`mode` 取 `"seat"` 转在线人工专席或 `"duty_phone"` 外溢拨打值班手机按 `1` 确认）：
     - 校验 `call_id` 归属当前 `tenantID` 且处于活跃通话态；
     - 35 毫秒内调用 `DisconnectAI(callID)` 切断合成语音并将通话结局标记为 `human_takeover`，将 `reason` 写入通话交接摘要并通过 `WSHub` 向工作台推送强提醒交接卡；
     - `mode == "seat"` 时若指定具体工号则直调 `BridgeCall`，未指定工号则广播全组在线专席滑轨抢单；`mode == "duty_phone"` 时调用 `OverflowCall`（目标号码仅限本机构已登记的管理员/主管手机号或路由预设值班号，严禁向任意外部陌生号码自由桥接防盗拨！）；在外部不可信语音轮次下触发 `duty_phone` 外溢时转入 `apr_*` 审批或仅允许转内部预设值班组，并写 `audits`（`action = "call.transfer"`）。
2. **内置 `call-ops` 官方协同技能 (`packs/default/skills/call-ops/SKILL.md`)**：
   - 在 `packs/embed.go` 内嵌 `CallOpsSkillMD`，同步在 `deploy/voxd.Dockerfile`、`deploy/dsbot.Dockerfile`（`init-caps.js`）与 `cmd/voxd` `syncDSBotStateCapabilities` 中幂等合并注册 `capabilities.items["call-ops"]`（`./ds-bot` 源码树保持 `f45bf59` 零修改）；
   - 技能内明确定义三套标准自治作业流：① **挂机回流自动处置流**（接通已办妥 -> `update_brief(resolve=true)`；未接通且未达上限 -> 排延后重呼或调 `send_sms` 发送通知；高风险或复杂异议 -> `@业务主管` 附通话摘要）；② **批量与定时回访发起流**（`list_briefs` -> 为每名客户生成带真实称呼与具体回访事由的 `variables` -> `queue_calls`）；③ **在途通话监看与升级接管流**（何时用 `steer_call` 微调口径、何时用 `transfer_call` 切真人接管并附一句话交接摘要）。

## 6. `1 + 12 = 13` 多智能体无交集协同矩阵 ($W_i \cap W_j = \emptyset$)

| 智能体角色 | 独占写盘白名单 ($W_i$，两两交集严格为空集) | 核心交付职责 |
| :--- | :--- | :--- |
| **Agent-00** 主控总架构师 | `specs/11-call-loop.md`, `specs/00-index.md`, `GEMINI.md`, `HANDOFF.md` | 开工前重述目标与本质问题、跨泳道接口契约统御、主持两轮 `Review -> Debate -> Vote -> Optimize` 记名裁决与最终提交 |
| **Agent-01** 数据迁移与存储闭环专家 | `migrations/010_call_loop.sql`, `internal/store/{call_loop.go,call_loop_test.go,biz.go}` | `010_call_loop.sql` 无损扩列与 `sys_queued_call_tenants`；`CreateBatch` 同事务自动建 `entry_id` + 写 `outbox`；`UpgradeEntryName` 真名养成；`AbortBatchCalls` 与 `ClaimQueuedCalls` |
| **Agent-02** 令牌桶并发外呼池专家 | `internal/trunk/{dial_pool.go,dial_pool_test.go}` | 实现受 `RedisGate`（`MaxLines` + `CPSLimit` + `quiet_hours` + 急停键 + 退订拦截）约束的有界并发 `DialPool`，突发超速平滑退避重排零丢号 |
| **Agent-03** SIP 信令与媒体双向回连专家 | `deploy/onprem/freeswitch.xml`, `internal/sip/{stream.go,stream_test.go}` | 修复 `freeswitch.xml` 呼入主被叫与租户参数透传；实现外呼应答 `uuid_audio_stream` 媒体流回连 URL 与 ESL 指令构造器 |
| **Agent-04** 千人千面背景与回访时间解析专家 | `internal/speech/{call_ctx.go,call_ctx_test.go,cb_parse.go,cb_parse_test.go}` | 实现 `CallContext` 客户档案与外呼 `variables` 安全模板渲染及防注入清洗；实现客户右声道口头约定回访时间确定性解析与静默窗顺延 |
| **Agent-05** 受控 MCP 五工具闭环专家 | `internal/mcp/{call_loop.go,call_loop_test.go,server.go}` | 零破坏 `All10Tools()`，新增 `SetCallHub` 暴露 `list_briefs`、`update_brief`、`get_call`、`steer_call`、`transfer_call` 及不可信语音轮次安全锁 |
| **Agent-06** 挂机事件回流与 `call-ops` 技能专家 | `internal/outbox/{call_ev.go,call_ev_test.go,relay.go}`, `packs/default/skills/call-ops/SKILL.md`, `packs/embed.go`, `deploy/{voxd.Dockerfile,dsbot.Dockerfile}` | 实现 `TopicCallCompleted` 带盐防注入回流 `ds-bot` 事件；编写并内嵌 `call-ops` 技能，打通容器 `init-caps.js` 幂等预置（`./ds-bot` 零修改） |
| **Agent-07** 实时会话注入、干预与挂机归档专家 | `cmd/voxd/{media_ws.go,media_ws_test.go}` | 通话启动注入 `CallContext` 千人千面开场白与提示词；实现在途活跃通话 `SteerCall` 静音窗口递话；挂机自动升级客户真名、排定口头回访并投递 `TopicCallCompleted` |
| **Agent-08** 守护进程总装、接管桥接与崩溃续跑专家 | `cmd/voxd/{main.go,call_loop.go,call_loop_test.go,store.go}` | 总装 `DialPool`、启动恢复滞留 `queued` 话单、ESL 未接通结算与回流、实现 `voxCallHub`（含 35ms `DisconnectAI` + `BridgeCall`/`OverflowCall` 白名单防盗拨）及 `call-ops` 状态同步 |
| **Agent-09** REST 批次、单拨、急停与穿透接口专家 | `internal/api/{calls.go,admin.go,biz.go,ws.go,calls_test.go}` | 对齐单通外呼 `variables`、批次创建/急停 `AbortBatchCalls`、`WSHub` 协同干预与人工交接卡片广播及总后台批次接管统计观测 |
| **Agent-10** 前端外呼批次、回访变量与接管工作台专家 | `ui/src/pages/admin/calls.tsx`, `ui/src/pages/work/phone.tsx`, `ui/src/lib/types.ts`, `ui/src/err/biz-err.ts` | 管理台批次实时状态与外呼事由输入、客户真名与自动预约标识展示；坐席工作台呈现协同转人工交接摘要卡与在途话术指引（严守五维去 AI 与零斜杠标题） |
| **Agent-11** 第 19 道全周期门禁与红队穿刺专家 | `scripts/gate19_call_loop.sh`（兼只读全仓红队攻防穿刺） | 编写 9 项硬核实测的 `scripts/gate19_call_loop.sh`；以攻击者与最苛刻用户视角猎杀超速丢号、模板越狱、陌生号盗拨转接、跨租户越权与重启丢单 |
| **Agent-12** 五维去 AI 洁癖、首屏预算与全门禁终审官 | 只读全仓盲审 + 构建与门禁实测签字（不直接改业务源码） | 逐行审查五维去 AI 纯粹度，实跑 `lint.sh`、`gate17`、`gate18`、`gate19` 与前端首屏体积预算，联合主持两轮 13 席记名投票 |

## 7. 两轮自治审辩闭环与 Gate 19 终审标准 (`scripts/gate19_call_loop.sh`)

1. **Check 1/9 · 静态架构门禁与只读上游锁**：`./scripts/lint.sh` exit 0，`git -C ds-bot status --porcelain` 为空且 `HEAD == f45bf59`，全仓零 `*_v2 / *_new / *_patch / *_fix` 补丁式文件名。
2. **Check 2/9 · PG17 迁移 `001..010` 与 23 表强制 RLS**：实库幂等重放全部 10 个迁移，23 张业务表 `ENABLE + FORCE ROW LEVEL SECURITY` 完整，`CreateBatch` 同事务同时生成 `ent_*` 客户档案、`queued` 话单与 `outbox` `call_queue` 记录，`AbortBatchCalls` 立即将待拨清零为 `canceled`。
3. **Check 3/9 · 令牌桶突发并发外呼零丢号实测**：在 `CPSLimit = 5, MaxLines = 4` 下一次性投递 `20` 通外呼目标，实测 `20/20` 全部按速率平滑拨出（`0` 静默丢弃），`opt_out` 客户 `100%` 跳过且 `0` ESL 呼叫，批次急停后剩余未拨目标立即停止。
4. **Check 4/9 · SIP 呼入主被叫透传与外呼媒体回连校验**：静态与单测双重校验 `deploy/onprem/freeswitch.xml` 包含 `caller=${caller_id_number}`、`callee=${destination_number}`、`direction=inbound`，且外呼 `Originate` 携带完整 `direction=outbound` 媒体流回连参数。
5. **Check 5/9 · 千人千面开场白渲染与客户真名自动养成**：携带 `variables: {"callback_reason": "核实周四下午设备巡检时间"}` 及客户档案“张先生”接入会话，实测首句开场白与对话模型系统提示词准确包含“张先生”与回访事由（未知姓名客户绝不露出 `来电客户-xxxx` 或裸花括号）；陌生来电客户在右声道说出“我叫李明”挂机后，`entries.name` 自动从临时名升级为 `李明`，而人工已录入姓名不被覆盖。
6. **Check 6/9 · 口头约定回访自动排期与静默窗顺延**：客户右声道说出“我现在在开会，明天上午十点再打给我”（以及夜间静默时段边界用例），挂机自动生成 `status = 'scheduled'`、`auto_callback = true` 且时间戳精确落在合规外呼窗口内的跟进单，并由 `RunDueBriefPatrolOnce` 到点自动触发回拨入队。
7. **Check 7/9 · 挂机事件回流 `ds-bot` 与防注入隔离信封**：呼入完成、外呼完成与外呼未接通挂机后，`outbox.Relay` 真实向本地测试 `ds-bot` `/v1/events` 投递 `type == "call.completed"` 事件，包含完整 9 要素结构化字段且客户转写文本 100% 包裹于带随机盐的 `<untrusted_transcript salt="...">` 信封内。
8. **Check 8/9 · MCP 五工具、在途干预接管与防越狱安全锁**：`All10Tools()` 保持 10 项不变；可信协同轮次调用 `list_briefs`、`update_brief`、`get_call`、`steer_call`（活跃通话实时收到指引）、`transfer_call`（35ms 内切断 AI 并触发 `ESL` `uuid_bridge` + 工作台 WSS 交接卡 + `audits` 记录）全部跑通；外部不可信语音轮次（`TurnUntrustedVoice`）调用上述敏感工具或尝试转接未登记外部陌生号码 100% 被拒；`packs/embed.go` 与 `dsbot.Dockerfile` `init-caps.js` 均包含 `call-ops` 技能。
9. **Check 9/9 · UI 五维去 AI 扫描与 Gate 17 / Gate 18 全量零回归**：`ui/src` 五维禁词与裸字段扫描 `0` 命中，完整串行跑通 `./scripts/gate18_voice_hub.sh`（内含 `./scripts/gate17_voices.sh`、前端 `typecheck`、Vitest、`VITE_TARGET=web` 首屏总 JS `<= 245,000 B`、入口 `<= 80 KB`、`0 *.map`）。
