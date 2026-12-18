# 11-call-loop：呼入外呼全双工贯通、令牌桶并发调度、千人千面背景注入与协同自动回访接管闭环契约

> **所属总纲**：根目录 `SPEC.md` · `GEMINI.md` · `specs/00-index.md` ～ `specs/10-voice-hub.md`
> **代码基线**：`main @ 565ccc3`（基于 `69c02a2` 已合入 Wave 13 主体闭环，10 个迁移 `001`～`010`，23 张强制 RLS 业务表，只读上游 `./ds-bot` 锁定 `f45bf59`；Wave 13.1 增补 9 项生产真机边界与防孤岛收口契约）
> **核心使命**：在不破坏既有 18 道安全、声学、水印、离线气隙与白标门禁的前提下，彻底焊通 **「真实外线呼入号码透传与应答驻留 + 令牌桶并发批量外呼与媒体自动回连 + 千人千面客户档案与外呼目的动态注入 + 本地级联多轮记忆与在途递话真实生效 + 挂机 9 要素自动养成（客户真名回写、口头回访排期与未接通按路由策略自动重排）+ 结构化挂机事件回流唤醒 `ds-bot` + `ds-bot` 自动化回访编排与跨通道 ID 精确映射的一键真人接管」** 全产品周期自闭环，让协同工作台从独立聊天面板升级为 24 小时驱动电话收发、盯单回访与人机交接的业务中枢。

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
   - 所有批次创建与急停、在途话术干预 `steer_call`、主动转人工 `transfer_call` 均记入哈希链审计表 `public.audits`，总后台单组织穿透页可观测外呼接通率与接管分布；`toned` 进程重启后自动扫描恢复未完成的 `queued` 话单与 `scheduled` 到期回拨，零丢单、零重复轰炸。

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

文件名去扩展名 `010_call_loop`（13 字符 `<= 20`），维持 **23 张强制 RLS 业务表**数量不变，以无损 `ADD COLUMN IF NOT EXISTS` 与只读 `tone_sys` 窄函数补齐外呼重试计数、状态索引与跨重启恢复能力：

```sql
-- 010_call_loop.sql: Outbound attempt tracking, route retry policy, queued call recovery index & tone_sys narrow finder.
ALTER TABLE public.calls
    ADD COLUMN IF NOT EXISTS attempt_no INT NOT NULL DEFAULT 1;

ALTER TABLE public.routes
    ADD COLUMN IF NOT EXISTS max_retries INT NOT NULL DEFAULT 2,
    ADD COLUMN IF NOT EXISTS retry_delay_sec INT NOT NULL DEFAULT 900;

CREATE INDEX IF NOT EXISTS idx_calls_tenant_status
    ON public.calls (tenant_id, status, created_at ASC);

CREATE OR REPLACE FUNCTION tone_sys.sys_queued_call_tenants()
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

ALTER FUNCTION tone_sys.sys_queued_call_tenants() OWNER TO tone_sys;
GRANT EXECUTE ON FUNCTION tone_sys.sys_queued_call_tenants() TO tone_app;
```

### 存储层核心闭环方法 (`internal/store/call_loop.go` & `internal/store/biz.go`)
1. **`CreateBatch` 与单通/到期回访单事务全闭环**：无论批量建单（`CreateBatch`）、协同入队（`QueueCalls`）还是到期自动回拨（`RunDueBriefPatrolOnce`），均须在同一数据库事务内完成号码建档（`ensureEntryTx` 确保 `entry_id` 非空，已 `opt_out` 客户自动跳过）、写入携带合法 RFC 9562 UUIDv7 `call_id` 及 `route_id`/`trunk_id`/`attempt_no` 的 `public.calls`（`status = 'queued'`）、向 `public.outbox` 插入 `topic = 'call_queue'` 消息并触发 `pg_notify('tone_outbox', tid)`，严禁向 `call_queue` 投递无 `call_id` 裸载荷或产生非事务孤儿话单。
2. **`ClaimCallForDial(ctx, tenantID, callID) (bool, error)` 单话单原子 CAS 抢占**：`outbox.Relay` 消费 `call_queue` 送入 `DialPool` 前，必须通过 `WHERE tenant_id = $1 AND id = $2 AND status = 'queued'` 原子推进为 `status = 'dialing'`；若已被启动恢复协程 `ClaimQueuedCalls` 或批次急停 `AbortBatchCalls` 先行改写状态，则幂等返回 `false` 跳过入池，100% 根除重启竞态双拨并实时点亮管理台批次 `dialing_count`（「正在呼叫」计数）。
3. **`UpgradeEntryName(ctx, tenantID, entryID, realName)`**：当挂机核验出客户真实姓名（2～12 个合法汉字或字母）时，仅在 `entries.name` 为空、等于号码本身、或以 `来电客户-` / `外呼客户-` 开头时原地更新为真实姓名，绝不覆盖人工已维护的客户姓名。
4. **`AbortBatchCalls(ctx, tenantID, batchID)`**：将指定批次下所有 `status = 'queued'` 的话单原子更新为 `status = 'canceled'`、`resolution = 'failed'`、`ended_at = NOW()`，同步在 `tenants.meta['batches']` 标记批次 `aborted`。
5. **`ClaimQueuedCalls(ctx, tenantID, limit)` & `QueuedCallTenants(ctx)`**：采用 `FOR UPDATE SKIP LOCKED` 供 `toned` 启动恢复滞留的 `queued` 话单，并将状态原子推进至 `dialing` 防多副本或与 `outbox.Relay` 并发重拨。
6. **路由重呼策略全链路读写与 `GetCallStats` 单次 SQL 聚合**：`GetRoute`、`ListRoutes`、`ListRoutesRich` 与 `BindRoute` 完整读写 `routes.max_retries`（`0..5`）与 `routes.retry_delay_sec`（`60..86400`）；`queued_calls`、`dialing_calls`、`canceled_calls`、`unanswered_calls` 全部下沉至 `GetCallStats` 单条 SQL `COUNT(*) FILTER (...)` 精确聚合，严禁拉取 `Limit: 1000` 全行数据在 Go 内存中循环统计。

## 5. 五环核心技术契约

### 5.1 第一环与第二环：SIP 主被叫全透传、媒体自动回连与 `DialPool` 令牌桶并发调度
1. **呼入拨号计划应答驻留与容器媒体流鉴权 (`deploy/onprem/freeswitch.xml` & `deploy/onprem/compose.yaml`)**：
   - 入局拨号计划 `tone_ai_inbound` 必须依次执行缺省 `tone_tenant_id=local` 赋值、`<action application="answer"/>`、`uuid_audio_stream` 挂载及 `<action application="park"/>` 通道驻留（去掉会导致拨号计划穿透退出的悬空配置），WebSocket 地址完整携带 `call_id=${uuid}`、`tenant_id=${tone_tenant_id}`、`direction=inbound`、`caller=${caller_id_number}`、`callee=${destination_number}` 及可选 `media_token=${tone_media_token}`（XML 属性内严格转义 `&amp;`）；
   - `deploy/onprem/compose.yaml` 为 `toned` 绑定宿主机回环媒体端口 `127.0.0.1:8090:8090` 并透传 `TONE_MEDIA_TOKEN`，确保 `network_mode: host` 下的 FreeSWITCH 与容器桥接网络之间双向连通且零 `403` 拒连。
2. **外呼媒体流自动挂载 (`internal/sip/stream.go`)**：
   - 提供 `BuildMediaStreamURL(baseWSURL string, params MediaStreamParams) string` 与外呼应答执行串构造器：外呼 B-leg 应答后立即通过 FreeSWITCH `api_on_answer=uuid_audio_stream ${uuid} start <ws_url> mono 8k`（或等价 ESL 接通事件挂载）连回 `toned` `/internal/media/ws`，携带 `call_id`、`tenant_id`、`direction=outbound`、`caller`（本机构外显 DID）、`callee`（目标客户手机号）、`route_id`、`trunk_id`、`entry_id`、`batch_id`。
3. **有界并发与令牌桶退避拨号池 (`internal/trunk/dial_pool.go`)**：
   - `DialPool` 管理租户与中继维度的并发拨号协程（默认全局工作池上限可配，单中继严格服从 `TrunkQuota.MaxLines` 与 `MaxTrunkCPS`）：
     - 出队前依次检查：① 磁盘低余量保护；② Redis 批次急停键 `tone:batch_abort:{tid}:{batch_id}`（命中则标 `canceled`）；③ 客户 `opt_out` 状态（命中则标 `canceled`）；④ `RedisGate.ReserveOutbound`；
     - 当 `ReserveOutbound` 因瞬时 `CPS` 速率或 `MaxLines` 满线返回暂缓（非永久拒绝）时，使用绑定 `ctx` 的 `time.NewTimer` 按 `120ms`～`1000ms` 抖动退避重排入池（**严禁使用阻塞硬睡眠，严禁直接 `continue` 丢弃超速号码**）；
     - 当外呼因未接听、忙音或外线瞬断在 `OnSettled` 或 `settleUnansweredOutboundLeg` 结算为未接通时，立即调用 `ReleaseCall` 更新当前 `calls` 行为 `status = 'failed'`、`resolution = 'unanswered'`；若非客户退订、非批次急停且当前 `attempt_no <= routes.max_retries`（`max_retries > 0`），自动按租户 `quiet_hours` 顺延后的 `now + retry_delay_sec` 创建或更新 `status = 'scheduled'`、`auto_callback = true` 的重呼跟进单（携带 `attempt_no + 1`），并将预约时间填入 `call_completed.auto_scheduled_at` 回流通知 `ds-bot`。

### 5.2 第三环：千人千面客户背景、级联多轮记忆与在途递话生效 (`internal/speech/call_ctx.go` & `internal/speech/rt_cascade.go`)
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
3. **本地级联会话多轮记忆与 `steer_call(speak_now=false)` 真实透传**：
   - `CascadeDriver`（`internal/speech/rt_cascade.go`）中的 `cascadeSession.history` 严禁只写不读：每轮客户终态原话与己方回复均须记入有界 `history`（自动裁剪最旧轮次防止长通话上下文溢出），并在调用 `Responder` 时通过上下文（如 `WithMemoryTurns` / `MemoryTurnsFromContext`）完整传递 `history`（含 `InjectMemory` 注入的 `steer_call(speak_now=false)` 系统级策略指引）；
   - `cmd/toned/media_ws.go` 的 `defaultCascadeResponder` 必须消费该历史轮次列表拼装多轮 `llm.Message`，确保本地离线级联模式下既具备连贯多轮对话记忆，又能让 `steer_call(speak_now=false)` 在下一轮大模型回复中 100% 真实生效。

### 5.3 第四环：口头约定回访自动排期与挂机事件全量回流 (`internal/speech/cb_parse.go` & `internal/outbox/call_ev.go`)
1. **`ParseCallbackTime(now time.Time, loc *time.Location, quietHours []byte, utterances []string) (remindAt time.Time, reason string, matched bool)`**：
   - 纯确定性解析客户右声道原话中的回访请求（必须同时命中“再打/回电/回拨/联系我/晚点打/改天打/在忙/开会/开车”等回访意图词与时间表达，防止把普通业务咨询日期误判为回拨预约）；
   - 支持相对时长（“半小时后”“一小时后”“两小时后”）、当日时段（“下午三点”“晚上七点半”）、跨日锚点（“明天上午九点”“后天下午两点”“周四上午”）自动换算；若目标时刻落入租户 `quiet_hours` 静默时段，则自动顺延至静默窗结束后的首个合规整刻钟；
   - 命中时，`finalizeCallAndExtract` 创建的 `public.briefs` 直接置为 `status = 'scheduled'`、`remind_at = &remindAt`、`auto_callback = true`，由 15 秒巡检器 `RunDueBriefPatrolOnce` 到点在同一事务内创建带合法 UUIDv7 `call_id` 与有效路由中继的 `calls(queued)` 记录并投递 `call_queue` 触发真实回拨。
2. **`TopicCallCompleted` (`call_completed`) 挂机回流事件**：
   - 无论呼入挂断、外呼通话挂断还是外呼未接通挂断，均向 `public.outbox` 写入 `topic = 'call_completed'`（`dedup_key = "call_done:" + dbCallID`）；
   - `outbox.Relay` 注册 `TopicCallCompleted` 处理器，自动唤醒租户沙盒并调用 `DSBotClient.IngestEvent`（`source: "tone.call"`, `type: "call.completed"`）推送至业务协同群，其中客户原话摘要统一经 `WrapUntrustedTranscript` 包裹随机盐隔离信封，结构化字段含 `call_id`、`entry_id`、`brief_id`、`record_id`、`batch_id`、`direction`、`phone`、`customer_name`、`duration_sec`、`resolution`、`fields`、`auto_scheduled_at`。

### 5.4 第五环：`:8090/mcp` 五大受控协同工具、双通道 ID 真人桥接与管理台三源批次闭环
1. **零回归正交挂载与不可信语音轮次全锁**：`All10Tools()` 保持原 10 个工具名一字不改；`mcp.Gateway` 通过 `SetCallHub(h CallHub)` 按租户上下文暴露以下 5 个零 `tenant_id` 参数工具，且 **5 个工具在外部不可信语音轮次（`UntrustedTurnFromContext == true`）下一律 100% 物理拒绝**（与 `call-ops/SKILL.md` 红线严格一致，严防来电语音注入套取台账或跨 `call_id` 切断同租户其他在途通话）：
   - **`list_briefs`**：入参 `{status, level, entry_id, due_only, query, limit}`，返回待办列表（含关联客户姓名、手机号、上次通话结局、预约时间与跟进摘要）。
   - **`update_brief`**：入参 `{brief_id, status, outcome_tag, intent, note, remind_at, auto_callback, resolve}`，底层复用 `Store.UpdateBriefFollowup` 追加不可覆盖时间轴。
   - **`get_call`**：入参 `{call_id, limit}`（传 `call_id` 返回单通 9 要素详情、双轨转写与提取字段；不传 `call_id` 返回最近 `limit` 通话单摘要）。
   - **`steer_call`**：入参 `{call_id, directive, speak_now}`，向本租户当前在线的活跃通话注入实时策略指引（`speak_now=false` 时作为系统级补充指令写入实时会话与级联 `history` 供下一轮大模型回复真实生效；`speak_now=true` 时在静音窗口直接播报提示语），同步向坐席工作台推送 `call.steered` 事件并写 `audits`（`action = "call.steer"`）。
   - **`transfer_call`**：入参 `{call_id, mode, target, reason}`（`mode` 取 `"seat"` 转在线人工专席或 `"duty_phone"` 外溢拨打值班手机按 `1` 确认）：
     - **双通道 ID 精确映射与动态 `ESLProvider`**：外线呼入通话由 FreeSWITCH 生成原生 `UUIDv4`（落于 `calls.ext_call_id`）并由 `UpsertCallTrack` 映射为规范 `UUIDv7`（`calls.id`）。`DisconnectAI`、`BridgeCall`、`OverflowCall` 及 REST 坐席抢单 `POST /api/v1/calls/{id}/claim` 在向 FreeSWITCH 发送 ESL `uuid_break` / `uuid_bridge` 前，必须统一通过 `mediaWS.ResolveSwitchUUID`（兜底读取 `calls.ext_call_id`）还原真实 FreeSWITCH 通道 UUID；同时 `sip.OverflowBridge` 必须支持 `ESLProvider func() *ESLClient` 动态绑定 `ESLSupervisor.Client()`，确保生产重连架构下 `mode == "duty_phone"` 随时可用；
     - `mode == "seat"` 时若指定具体工号则直调 `BridgeCall`，未指定工号则广播全组在线专席抢单；`mode == "duty_phone"` 目标号码仅限本机构已登记的管理员、主管手机号或路由预设值班号（严禁桥接任意外部陌生号码防盗拨），并写 `audits`（`action = "call.transfer"`）。
2. **管理台三源外呼批次与路由重呼配置闭环 (`ui/src/pages/admin/{calls.tsx,routes.tsx}` & `internal/api/admin.go`)**：
   - `calls.tsx` 新建外呼批次在切换 `manual`（粘贴号码列表）、`entries`（客户档案库标签或关键词筛选，向后端传递 `entry_tag`）、`briefs`（待回访简报队列筛选，向后端传递 `brief_ids`）三种名单来源时，必须展示对应的显式中文 `<Field><FieldLabel>` 控件并分流提交字段，后端 `handleBatches` 按 `source` 精准解析目标客户，严禁把档案标签误作手机号入参；
   - `routes.tsx` 与 `/api/v1/routes` 完整开放外呼路由「未接通自动重拨次数」与「重拨间隔」配置并回显。
3. **内置 `call-ops` 官方协同技能 (`packs/default/skills/call-ops/SKILL.md`)**：
   - 在 `packs/embed.go` 内嵌 `CallOpsSkillMD`，同步在 `deploy/toned.Dockerfile`、`deploy/dsbot.Dockerfile`（`init-caps.js`）与 `cmd/toned` `syncDSBotStateCapabilities` 中幂等合并注册 `capabilities.items["call-ops"]`（`./ds-bot` 源码树保持 `f45bf59` 零修改）。

## 6. Wave 13.1 `1 + 12 = 13` 生产收口无交集协同矩阵 ($W_i \cap W_j = \emptyset$)

| 智能体角色 | 独占写盘白名单 ($W_i$，两两交集严格为空集) | 核心交付职责 |
| :--- | :--- | :--- |
| **Agent-00** 主控总架构师 | `specs/11-call-loop.md`, `specs/00-index.md`, `GEMINI.md`, `HANDOFF.md` | 开工前重述目标与 9 项本质断链、跨泳道契约统御、主持两轮 `Review -> Debate -> Vote -> Optimize` 记名裁决与最终提交 |
| **Agent-01** 原子入队、CAS 抢占与 SQL 统计存储专家 | `internal/store/{call_loop.go,call_loop_test.go,biz.go,models.go}` | 实现单事务单通与到期回拨入队、`ClaimCallForDial`（`queued -> dialing` 原子 CAS 防双拨）、`routes.{max_retries,retry_delay_sec}` 全链路读写与 `GetCallStats` 单次 SQL 聚合 |
| **Agent-02** SIP 呼入驻留、容器回连与动态外溢专家 | `deploy/onprem/{freeswitch.xml,compose.yaml}`, `internal/sip/{bridge.go,bridge_test.go}` | 补齐 `freeswitch.xml` 呼入 `answer` + `park` 驻留与 `media_token` 透传；打通 `compose.yaml` `127.0.0.1:8090` 与 `TONE_MEDIA_TOKEN`；为 `OverflowBridge` 增加 `ESLProvider` 动态绑定 |
| **Agent-03** 级联多轮记忆与在途策略指引生效专家 | `internal/speech/{rt_cascade.go,rt_test.go,cascade_hub_test.go}` | 焊通 `cascadeSession.history` 有界多轮上下文读写与 `InjectMemory` 透传，使本地离线级联通话具备连贯多轮记忆且 `steer_call(speak_now=false)` 下一轮真实生效 |
| **Agent-04** 活跃通话双 ID 映射与级联上下文组装专家 | `cmd/toned/{media_ws.go,media_ws_test.go}` | 提供 `ResolveSwitchUUID`（`calls.id` `UUIDv7` ↔ FreeSWITCH `UUIDv4` 双向还原）；在 `defaultCascadeResponder` 消费级联历史轮次与在途策略指引拼装大模型请求 |
| **Agent-05** 守护进程外溢总装与到期自动回拨专家 | `cmd/toned/{main.go,store.go}` | `newToneMediaBridge` 无条件初始化 `b.overflow` 绑定 `b.activeESL`；`DisconnectAI`/`BridgeCall` 还原真实通道 UUID；重构 `RunDueBriefPatrolOnce` 与 `QueueCalls` 走单事务带 `call_id` 入队 |
| **Agent-06** 拨号池 CAS 出队、未接重呼与转接对齐专家 | `cmd/toned/{call_loop.go,call_loop_test.go}` | `enqueueCallQueueIntoDialPool` 走 `ClaimCallForDial` 防重启双拨并更新 `dialing_count`；未接通按 `attempt_no <= max_retries` 自动排定 `retry_delay_sec` 重呼；`TransferCall` 还原真实通道 UUID |
| **Agent-07** MCP 不可信语音轮次全锁闭环专家 | `internal/mcp/{call_loop.go,call_loop_test.go}` | `execTransferCall` 在 `UntrustedTurnFromContext == true` 下对 `mode="seat"` 与 `mode="duty_phone"` 一律物理拦截，阻断跨 `call_id` 切断通话与伪造坐席弹窗 |
| **Agent-08** REST 路由重呼配置、三源批次与抢单对齐专家 | `internal/api/{admin.go,biz.go,calls.go,calls_test.go}` | `handleBatches` 按 `manual`/`entries`(`entry_tag`)/`briefs`(`brief_ids`) 精准分流；`/api/v1/routes` 透传重呼次数与间隔；`buildEnrichedCallStats` 移除 1000 条内存遍历；`handleCallClaim` 兼容双 ID |
| **Agent-09** 管理台三源批次与路由重呼策略界面专家 | `ui/src/pages/admin/{calls.tsx,routes.tsx}`, `ui/src/lib/types.ts` | 修复 `calls.tsx` 三种名单来源显式中文控件与分流载荷提交；在 `routes.tsx` 补齐外呼未接通自动重拨次数与间隔配置（严守五维去 AI 与零斜杠标题） |
| **Agent-10** 前端三源批次与路由重呼组件测试专家 | `ui/src/tests/call-loop.test.tsx` | 编写 Vitest 组件测试验证 `manual`/`entries`/`briefs` 三种批次请求载荷、路由重呼配置保存回显与五维去 AI 文案合规 |
| **Agent-11** 第 19 道门禁硬化与真链路红队穿刺专家 | `scripts/gate19_call_loop.sh`（兼只读全仓红队穿刺） | 将 9 项生产真链路硬断言全部写入 `scripts/gate19_call_loop.sh`，以攻击者与真实坐席视角穿刺双拨、通道错位、级联失忆与越狱转接 |
| **Agent-12** 五维去 AI 洁癖、首屏预算与全门禁终审官 | 只读全仓盲审 + 构建与门禁实测签字（不直接改业务源码） | 逐行审查五维去 AI 纯粹度，实跑 `lint.sh`、`gate17`、`gate18`、`gate19` 与前端首屏体积预算，联合主持两轮 13 席记名投票 |

## 7. 两轮自治审辩闭环与 Gate 19 终审标准 (`scripts/gate19_call_loop.sh`)

1. **Check 1/9 · 静态架构门禁与只读上游锁**：`./scripts/lint.sh` exit 0，`git -C ds-bot status --porcelain` 为空且 `HEAD == f45bf59`，全仓零 `*_v2 / *_new / *_patch / *_fix` 补丁式文件名。
2. **Check 2/9 · PG17 迁移 `001..010`、23 表强制 RLS、CAS 防双拨与 SQL 聚合统计**：实库幂等重放全部 10 个迁移，23 张业务表 `ENABLE + FORCE ROW LEVEL SECURITY` 完整；单事务入队、`ClaimCallForDial` 并发抢占（仅一次获胜推进至 `dialing`，模拟 `Relay` 与 `recoverQueuedCalls` 并发重放零双拨）、`routes.{max_retries,retry_delay_sec}` 读写及超过 1,000 通话单下的 `GetCallStats` SQL 精确聚合全部实测通过。
3. **Check 3/9 · 令牌桶突发并发外呼零丢号与未接通自动重呼排期实测**：在 `CPSLimit = 5, MaxLines = 4` 下一次性投递 `20` 通外呼目标，实测 `20/20` 平滑拨出（`0` 丢号），`opt_out` 客户 `100%` 跳过；外呼未接通且 `attempt_no <= max_retries` 时自动按 `retry_delay_sec` 与 `quiet_hours` 生成 `scheduled + auto_callback=true` 重呼计划并回填 `auto_scheduled_at`。
4. **Check 4/9 · SIP 呼入应答驻留、容器媒体流鉴权与外呼自动回连校验**：静态与单测双重校验 `deploy/onprem/freeswitch.xml` 含 `<action application="answer"/>`、`<action application="park"/>`、`caller=${caller_id_number}`、`callee=${destination_number}`、`direction=inbound`，`compose.yaml` 暴露 `127.0.0.1:8090:8090` 与 `TONE_MEDIA_TOKEN`，且外呼 `Originate` 携带完整 `api_on_answer` 媒体流回连参数。
5. **Check 5/9 · 千人千面开场白渲染、本地级联多轮记忆与客户真名养成**：携带 `variables: {"callback_reason": "核实周四下午设备巡检时间"}` 及客户档案接入会话，实测开场白与提示词准确渲染；在 `CascadeDriver` 本地级联会话中连续两轮对话及调用 `steer_call(speak_now=false)` 后，下一轮大模型请求真实收到历史上文与策略指引；陌生客户说出“我叫李明”挂机后 `entries.name` 自动升级为 `李明`。
6. **Check 6/9 · 口头约定回访排期与 `RunDueBriefPatrolOnce` 真机拨出闭环**：客户右声道说出“明天上午十点再打给我”，挂机自动生成合规外呼窗口内的 `scheduled + auto_callback=true` 跟进单；推进时钟触发 `RunDueBriefPatrolOnce` -> `outbox.Relay` -> `DialPool.Originate`，实测生成合法 `UUIDv7 call_id` 并真实完成 ESL 外呼（零 `call_id is required` 报错）。
7. **Check 7/9 · 挂机事件回流 `ds-bot` 与防注入隔离信封**：呼入完成、外呼完成与外呼未接通挂机后，`outbox.Relay` 真实向本地测试 `ds-bot` `/v1/events` 投递 `type == "call.completed"` 事件，包含完整 9 要素结构化字段且客户转写文本 100% 包裹于带随机盐的 `<untrusted_transcript salt="...">` 信封内。
8. **Check 8/9 · MCP 五工具、双通道 ID 真人转接、`ESLSupervisor` 动态外溢与不可信轮次全锁**：`All10Tools()` 保持 10 项不变；在不传静态 `deps.ESLClient`、仅挂载 `ESLSupervisor` 的生产总装模式下，外线呼入（原生 `UUIDv4` 通道映射至数据库 `UUIDv7`）调用 `transfer_call(mode="seat")`、坐席 `/claim` 与 `transfer_call(mode="duty_phone")` 均精确拿原始 FreeSWITCH `UUIDv4` 完成 ESL `uuid_break` + `uuid_bridge`；外部不可信语音轮次调用全部 5 个工具（含 `transfer_call(mode="seat")`）或桥接未登记外部陌生号 100% 被物理拒绝。
9. **Check 9/9 · 管理台三源批次与路由重呼 Vitest、五维去 AI 扫描及 Gate 17 / Gate 18 全量零回归**：前端 `manual`/`entries`(`entry_tag`)/`briefs`(`brief_ids`) 三源批次与路由重呼配置测试全绿，`ui/src` 五维禁词扫描 `0` 命中，完整串行跑通 `./scripts/gate18_voice_hub.sh`（内含 `./scripts/gate17_voices.sh`、`VITE_TARGET=web` 首屏总 JS `<= 245,000 B`、入口 `<= 80 KB`、`0 *.map`）。
