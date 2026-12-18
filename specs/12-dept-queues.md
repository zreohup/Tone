# 12-dept-queues：组织部门四层人设、双向多队列并发调度、环境声学装载、零自曝护栏与外部 IM 无人值守闭环契约

> **所属总纲**：根目录 `SPEC.md` · `GEMINI.md` · `specs/00-index.md` ～ `specs/11-call-loop.md`
> **代码基线**：`main @ e163d8f`（已合入 Wave 13 与 Wave 13.1 全部 9 项生产收口及 Gate 19 硬化，10 个迁移 `001`～`010`，23 张强制 RLS 业务表，`VITE_TARGET=web` 未登录首屏 JS `243,355 B / 245,000 B`，只读上游 `./ds-bot` 锁定 `f45bf59`）
> **核心使命**：在不破坏既有 19 道安全、声学、水印、离线气隙、首屏体积与白标门禁的前提下，一次性焊通 **「组织 → 部门四层拟真人角色与业务设定 + 呼入保底预留与多队列并发接听及加权公平外呼 + 接通瞬时认知提示与 20ms 环境底噪双路装载 + 三档可控方言应答与三层零自曝 AI 身份铁律 + Web 与桌面双端可见的多队列并发在途实况监控墙 + 无人值守下 `ds-bot` 经外部 IM 推送人工介入卡片并支持手机直接回复反控自动回访」** 全产品周期自闭环，使系统具备彻底替代人工坐席班组的 7×24 多部门并发值守能力。

## 1. 全产品周期反功能孤岛闭环（七环全通，零断头路）

严禁将部门表、多队列池、背景混音、方言开关、身份净词或外部 IM 推送写成互不咬合的孤立模块。本次交付必须完整跑通以下 **7 个真实产品生命周期环节**：

1. **环节一 · 组织与多部门岗位建制期（开箱配置闭环）**：
   - 租户管理员在管理台「部门与岗位」（`/admin/depts`）按机构真实建制创建多个部门（如「总台接待部」「客户回访部」「售后保障部」），为每个部门独立配置：**岗位专员姓名（`seat_name`）、岗位职责与人设边界（`persona`）、默认音色（`voice_id`）、三档方言应答策略（`dialect_mode`）与本地俚语热词（`hotwords`）、环境背景音模板（`ambient_kind`）与混音电平（`ambient_db`）、部门专属知识库（`kb_id`）、呼入与外呼独立并发上限（`max_inbound` / `max_outbound`）与队列调度优先级（`priority`），以及绑定的 `ds-bot` 协同群（`group_id`）与外部 IM 升级推送级别（`im_policy`）**；
   - 号码路由（`public.routes`）关联 `dept_id`，既有未绑定具体部门的存量路由平滑回退至租户自动预置的 `default` 默认总台部门，确保升级零断流。
2. **环节二 · 多呼入队列与多外呼队列双向并发运行期（规模承载闭环）**：
   - **双向同跑物理防饿死（`trunks.inbound_resv` 呼入保底预留线）**：外线中继在总并发线数 `max_lines` 内划定 `inbound_resv` 呼入保底通道（如 30 线中预留 6 线给呼入）；所有外呼队列合计最多占用 `max_lines - inbound_resv`（24 线），哪怕后台同时发起数千通批量外呼，外部客户呼入依然拥有保底绿灯通道，呼入空闲时则可弹性使用全部 `max_lines`；
   - **多呼入队列同时接听**：不同被叫 `DID` 命中各自归属部门（`dept_id`）形成并行呼入队列，受 `depts.max_inbound` 独立门控；多路外线同时打入同一或多个部门时并发建立独立媒体会话，互不阻塞；
   - **多外呼队列加权公平并发拨打**：`DialPool` 由单一全局先进先出队列升级为按 `queue_key`（`dept_id` + 队列通道）分桶的 **多队列加权亏空轮转（Weighted DRR）+ 高优快车道调度器**。负责人手机 IM 触发的即时回访（`urgent`）与到期自动回拨（`high`）优先出队零队头阻塞；多个部门同时运行的大批量外呼批次按各自 `depts.max_outbound` 配额与权重交替并发出号，绝不出现“A 部门 2000 通名单卡死 B 部门 20 通核实电话”，且支持按单个部门队列独立暂停、恢复与急停。
3. **环节三 · 接通瞬时四层合并与「认知 + 声学」双路装载期（实时对话闭环）**：
   - 无论呼入接通还是外呼应答回连，`toned` 在建立媒体会话的 15 毫秒内执行四层优先级瀑布合并（`L1 组织底座 -> L2 部门岗位设定 -> L3 号码路由开场白 -> L4 当通客户档案与具体事由`），并分两路同步注入：
     - **认知提示路（全双工与 ASR 级联同源共用）**：编译生成统一角色 `SystemPrompt` 与首句渲染 `Greeting`（完整载入“我是哪个机构哪个部门的谁、对方是谁及历史未结事项、本通电话要沟通什么具体事情、方言回复口径、严禁暴露机器身份规则”），同步喂给原生全双工会话（`LiveConfig.SystemPrompt`）与级联多轮会话（顶层 `system` 消息 + 部门 `kb_id` 检索范围）；
     - **声学与护栏路（物理媒体层直装）**：将部门 `ambient_kind` 与 `ambient_db` 装入 `Pacer` 20ms 下行定速混音器，全程铺设真实自然空间微底噪（说话时人声叠底噪，聆听与思考空窗期持续输出环境呼吸底噪，彻底消除纯零静音的数字断音破绽），同时装入部门声纹音色、身份净词拦截器与红线规则。
4. **环节四 · 三档可控方言对答与三层零自曝身份铁律（拟真交互闭环）**：
   - **方言听得懂、回得稳**：入向依靠全双工原生音频或本地多语种方言 ASR + 部门 `hotwords` 听懂主流方言；出向按部门 `dialect_mode` 执行：`mandarin_clear`（默认：听懂方言，用 `0.92x` 亲切清晰普通话回复，杜绝生硬塑料方言翻车）、`match_dialect`（绑定粤语/川渝等认证方言音色时原方言回复，自动传递 `Dialect` / `ReplyLanguage`）、`escalate_heavy`（连续两轮低置信度未听清时自然话术收口登记，挂断立即推 IM 附录音交人工回电）；
   - **绝不允许自称 AI 或智能助理**：① 提示词层植入拟真工位自称与被盘问“是不是机器人/AI”时的自然接话办实事范式；② `llm.Scrubber` 扩展实时流式身份净词改写，任何模型偶发吐出的“我是AI”“人工智能”“智能助理”“智能助手”“语音机器人”“智能客服”“大语言模型”在进入 TTS 合成前毫秒级擦除改写为当前部门 `seat_name`；③ 全仓清理残余内部回环测试语与简报标题中的“AI/智能语音”字眼。
5. **环节五 · Web 与桌面双端多队列水位与并发在途通话实况墙（可视化监看闭环）**：
   - 修复前端全局状态将多通并发实时字幕混入单一列表的问题，按 `call_id` 严格分桶隔离多路并发会话；
   - 因 `VITE_TARGET=web` 须坚守「Web 产物零软电话代码」铁律（Web 端隐藏 `/workspace/phone`），必须抽离零软电话依赖的共享懒加载组件 `ui/src/components/live-wall.tsx`，**同时挂载于管理台 `/admin/calls`（Web 网页管理端与桌面端均可见）与桌面工作台 `/workspace/phone`**：同屏展示中继总并发（含呼入保底线实时占用）、各部门呼入与外呼队列实时计数胶囊（支持单队列暂停与恢复）、以及全部并发在途呼入与外呼卡片（实时显示方向、部门与当班角色、客户姓名号码、本通事由、通话秒数、滚动最新两句对话、异常/需介入状态灯）；点击任一卡片即可单路展开完整双轨字幕、发送实时话术指引或触发转接（桌面端额外保留软电话旁听与本机耳麦抢单接管）。
6. **环节六 · 无人值守外部 IM 精准推送与手机回复反控回访（去人工坐席闭环）**：
   - 依托 `./ds-bot` 原生内置的 **8 大双向外部 IM 通道（企业微信 `wecom`、个人微信 `weixin`、飞书 `feishu`、钉钉 `dingtalk`、QQ、Telegram、Slack、Discord）**，常规已办妥通话静默归档零打扰；
   - 一旦通话命中 **5 类需人工介入条件**（客户要求转负责人或触发红线、产生权限外待拍板诉求、方言/噪音连续未听清、关键外呼重拨耗尽仍未接通、命中高价值业务表单），`toned` 自动向该部门绑定的 `group_id` 投递 `call.escalation` 事件，`ds-bot` 整理成 **5 行极简行动卡** 推送到负责人手机 IM；
   - 负责人在微信/企微/飞书/钉钉直接文字回复批示（如“同意改期到明早九点，马上回电告知带原件”），`ds-bot` 通过 `call-ops` 技能调用 `:8090/mcp` 的 `update_brief` 与 `queue_callback`（`priority = 90`），瞬间驱动对应部门专员角色带着最新批示自动回拨闭环。
7. **环节七 · 总后台穿透观测、单队列熔断急停与崩溃恢复（运维演进闭环）**：
   - 总后台单租户穿透页（`/ops/tenants` 与 `/api/v1/ops/tenants/{id}`）新增多部门建制数、队列并发利用率与外部 IM 升级闭环统计；
   - 所有部门人设变更、单队列暂停/恢复、实时递话与 IM 触发的紧急回拨均写入哈希链 `public.audits`；`toned` 重启后按原 `dept_id`、`queue_key` 与 `priority` 无损恢复待拨队列与中继租约。

## 2. 全栈五维「去 AI 拼接与去工程黑话」铁律

1. **UI 界面与文案维**：
   - 严禁在任何页面或电话语音中出现 `AI 专员`、`智能助理`、`智能客服`、`语音机器人`、`DRR`、`inbound_resv`、`ambient_db`、`dialect_mode`、`call.escalation` 等字眼；统一使用克制自然的政企中文（「当班专员」「部门与岗位」「呼入保底线数」「环境背景底噪」「方言应答方式」「人工介入推送」）；
   - 严禁斜杠 `/` 拼接标题，所有输入框与下拉框一律采用显式 `<Field><FieldLabel>` 中文标签（严禁使用原生输入提示属性），所有报错统一经 `formatUserError` 转为「中文原因 + 下一步动作」。
2. **Go 与 TypeScript 代码标识符维**：
   - 严禁翻译腔长拼接函数名与架构门禁封禁词（严禁出现被 `scripts/lint.sh` Gate-1 拦截的双轨/双模英文词及三个冗余工程后缀词）；
   - 统一采用短促正交命名：`Dept`、`QueueSlot`、`QueueStat`、`QueueHub`、`CallPipe`、`LoadSessionSpec`、`AmbientLoop`、`MixAmbient`、`NewIdentityScrubber`、`EscalationEvent`。
3. **文件夹与文件名维**：
   - 严守 14 个一级扁平 `internal/` 包（零二级子包），所有新增文件去扩展名长度严格 `<= 20` 字符（带 `*_test.go` 的源文件基名 `<= 15` 字符），严禁 `*_v2`、`*_new`、`*_patch`、`*_fix` 补丁式命名；
   - **严守 Gate-2 核心代码行业中性红线**：`./cmd`、`./internal`、`./migrations`、`./ui` 中严禁出现任何特定垂直医疗行业词条，内核统一抽象为「组织（Tenant） -> 部门（Dept） -> 岗位专员（Seat）」，垂直行业预置岗位模板仅允许存放于 `packs/<name>/` 或运行时数据库记录中。
4. **HTTP 请求路径与 MCP 工具名维**：
   - REST 路径保持简洁名词层级：`/api/v1/depts`、`/api/v1/queues/live`、`/api/v1/queues/{key}/pause`、`/api/v1/queues/{key}/resume`；
   - `:8090/mcp` 通过独立 `SetQueueHub(h QueueHub)`（`internal/mcp/queues.go`）正交挂载双词工具 **`list_queues`** 与 **`queue_callback`**，确保 `All10Tools()` 保持 10 项不变且 `SetCallHub` 单独挂载时保持精确 15 项（100% 兼容 `gate19_call_loop.sh` 中 `TestAll10ToolsUnchangedAndCallHubAdds5Tools` 既有回归断言！）。
5. **变量名、JSON 载荷与 SQL 列名维**：
   - 局部变量干净克制（`ctx`, `tid`, `did`, `dpt`, `qkey`, `pcm`），数据库列名与 JSON 字段名严格一一对应。

## 3. 本地主控智能体实证裁决权

不预设机械阶段标签；本规格书定义的表字段、混音采样环参数与多队列调度细节并非僵化教条——本地主控智能体（Agent-00）及各专职智能体在核对仓库实时 AST、PostgreSQL RLS 锁序与首屏打包体积实测后，若确认存在更简洁、更低延迟或并发更稳健的实现方案，**拥有完全实证覆盖裁决权**，在严守安全红线与 `./scripts/lint.sh` 门禁的前提下直接采用更优实现并附实测证据。

## 4. 数据库无损演进契约 (`migrations/011_dept_queues.sql`)

文件名去扩展名 `011_dept_queues`（15 字符 `<= 20`）。新增第 **24 张强制 RLS 业务表** `public.depts`，并为 `trunks`、`routes`、`calls`、`briefs` 无损扩充部门归属、呼入保底线数与多队列优先级字段（**注意同步更新 `internal/store/db.go` 的 `EnsureAppRole` 授权表清单及存量测试中的强制 RLS 表数断言 `23 -> 24`**）：

```sql
-- 011_dept_queues.sql: Department persona & ambient config, inbound line reservation, and multi-queue scheduling metadata.

CREATE TABLE IF NOT EXISTS public.depts (
    tenant_id     TEXT NOT NULL DEFAULT 'local',
    id            TEXT NOT NULL,
    code          TEXT NOT NULL,
    name          TEXT NOT NULL,
    seat_name     TEXT NOT NULL DEFAULT '值班专员',
    seat_role     TEXT NOT NULL DEFAULT '接待专员',
    persona       TEXT NOT NULL DEFAULT '',
    greeting      TEXT NOT NULL DEFAULT '',
    dialect_mode  TEXT NOT NULL DEFAULT 'mandarin_clear'
                  CHECK (dialect_mode IN ('mandarin_clear', 'match_dialect', 'escalate_heavy')),
    hotwords      JSONB NOT NULL DEFAULT '[]'::jsonb,
    voice_id      TEXT NOT NULL DEFAULT '',
    ambient_kind  TEXT NOT NULL DEFAULT 'office_desk'
                  CHECK (ambient_kind IN ('none', 'hall_soft', 'office_desk', 'room_warm')),
    ambient_db    INT NOT NULL DEFAULT -40 CHECK (ambient_db BETWEEN -56 AND -24),
    kb_id         TEXT NOT NULL DEFAULT '',
    group_id      TEXT NOT NULL DEFAULT '',
    im_policy     TEXT NOT NULL DEFAULT 'actionable'
                  CHECK (im_policy IN ('off', 'urgent_only', 'actionable', 'all')),
    max_inbound   INT NOT NULL DEFAULT 0 CHECK (max_inbound >= 0),
    max_outbound  INT NOT NULL DEFAULT 8 CHECK (max_outbound >= 0),
    priority      INT NOT NULL DEFAULT 10 CHECK (priority BETWEEN 1 AND 100),
    enabled       BOOLEAN NOT NULL DEFAULT true,
    created_at    TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    updated_at    TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    PRIMARY KEY (tenant_id, id),
    UNIQUE (tenant_id, code),
    FOREIGN KEY (tenant_id) REFERENCES public.tenants(tenant_id) ON DELETE CASCADE
);

ALTER TABLE public.depts ENABLE ROW LEVEL SECURITY;
ALTER TABLE public.depts FORCE ROW LEVEL SECURITY;
DROP POLICY IF EXISTS depts_rls ON public.depts;
CREATE POLICY depts_rls ON public.depts
    USING (tenant_id = current_setting('app.tenant_id', true))
    WITH CHECK (tenant_id = current_setting('app.tenant_id', true));

DO $$
BEGIN
    IF EXISTS (SELECT 1 FROM pg_catalog.pg_roles WHERE rolname = 'tone_migrator') THEN
        ALTER TABLE public.depts OWNER TO tone_migrator;
    END IF;
    IF EXISTS (SELECT 1 FROM pg_catalog.pg_roles WHERE rolname = 'tone_app') THEN
        GRANT SELECT, INSERT, UPDATE, DELETE ON TABLE public.depts TO tone_app;
    END IF;
END
$$;

ALTER TABLE public.trunks
    ADD COLUMN IF NOT EXISTS inbound_resv INT NOT NULL DEFAULT 4 CHECK (inbound_resv >= 0);

ALTER TABLE public.routes
    ADD COLUMN IF NOT EXISTS dept_id TEXT NOT NULL DEFAULT '';

ALTER TABLE public.calls
    ADD COLUMN IF NOT EXISTS dept_id   TEXT NOT NULL DEFAULT '',
    ADD COLUMN IF NOT EXISTS queue_key TEXT NOT NULL DEFAULT '',
    ADD COLUMN IF NOT EXISTS priority  INT  NOT NULL DEFAULT 10;

ALTER TABLE public.briefs
    ADD COLUMN IF NOT EXISTS dept_id TEXT NOT NULL DEFAULT '';

CREATE INDEX IF NOT EXISTS idx_depts_tenant_enabled
    ON public.depts (tenant_id, enabled, priority DESC);

CREATE INDEX IF NOT EXISTS idx_calls_tenant_queue
    ON public.calls (tenant_id, status, priority DESC, queue_key, created_at ASC);
```

### 存储层核心方法 (`internal/store/depts.go` & `internal/store/db.go`)
1. **授权与 RLS 24/24 对齐**：在 `internal/store/db.go` 的 `EnsureAppRole` `GRANT SELECT, INSERT, UPDATE, DELETE ON TABLE ...` 列表中加入 `depts`，并将存量迁移单测（`store_test.go`、`vault_test.go`、`call_loop_test.go`）中的强制 RLS 表数校验统一升级为 `24/24/24`。
2. **部门 CRUD 与默认总台自愈**：提供 `UpsertDept`、`GetDept`、`ListDepts`、`DeleteDept`（若仍有启用中的 `routes` 绑定该部门则返回 `409` 中文占用详情防悬空）及 `EnsureDefaultDept(ctx, tenantID)`（懒创建或读取 `code = 'default'` 的默认总台部门）。
3. **多队列入队与恢复增强**：`CreateBatch`、`EnqueueOutboundCall`、`ClaimQueuedCalls`、`BindRoute`、`GetRoute`、`ListRoutes` 完整写入与读取 `dept_id`、`queue_key`（缺省取 `dept:<dept_id>` 或 `batch:<batch_id>`）与 `priority`（IM 紧急回访 `90`、到期自动回拨 `60`、常规单通 `30`、批量批次取部门 `priority` 默认 `10`），出队查询按 `priority DESC, created_at ASC` 排序。

## 5. 六大核心技术契约

### 5.1 双向车道物理隔离与多队列加权公平并发调度 (`internal/trunk/redis_gate.go` & `internal/trunk/dial_pool.go`)
1. **中继呼入保底预留与双向并发租约 (`RedisGate`)**：
   - 扩充 `TrunkQuota` 增加 `InboundResv int`（呼入保底预留线数，自动钳制于 `0 <= InboundResv < MaxLines`）；
   - **`ReserveOutbound`**：单 Lua 脚本校验当前中继总活跃租约 `activeLines < (MaxLines - InboundResv)`，达上限时返回 `DenyMaxLines` 触发 `DialPool` 抖动退避重排，**绝不侵占呼入保底通道**；
   - **`ReserveInbound(ctx, trunkID, deptID, callID string, maxLines, deptMaxInbound int, now time.Time)`**：校验中继总活跃租约 `activeLines < MaxLines` 且（当 `deptMaxInbound > 0` 时）该部门当前活跃呼入数 `< deptMaxInbound`，原子登记呼入租约并在挂机时统一调用 `ReleaseCall` 释放，使中继并发统计同时覆盖呼入与外呼真实占用。
2. **多队列并发加权亏空轮转拨号池 (`DialPool` Multi-Queue Upgrade)**：
   - `DialTask` 新增 `DeptID string`、`QueueKey string`、`Priority int`、`DeptMaxOutbound int`；
   - `DialPool` 内部将单一队列重构为多队列桶 `queues map[string]*dialQueue`（每个桶维护独立队列、权重配额 `quantum`、当前该队列在途外呼数 `activeCount` 与暂停标志 `paused`）：
     - **高优快车道**：`Priority >= 50`（负责人 IM 紧急指令回访、到期准点回拨）在不超中继外呼上限时优先抢占出队，实现秒级响应；
     - **多部门公平轮转**：多个普通/批量队列（`Priority < 50`）按权重执行 Deficit Round-Robin 交替弹出任务，且单个部门在途外呼数受 `DeptMaxOutbound`（`> 0` 时）约束，防止单一部门 5000 通大批次阻塞其他部门并发外呼；
     - **单队列运行时控制与快照**：提供 `PauseQueue(queueKey)`、`ResumeQueue(queueKey)`（暂停中的队列保留待拨项不丢单，恢复后立即续拨）以及 `QueueSnapshots() []QueueStat`（实时输出每个队列的 `queue_key`、`dept_id`、`paused`、`queued`、`in_flight`、`originated`、`failed`）。

### 5.2 四层继承与「认知 + 声学」接通瞬时装载管道 (`internal/speech/call_pipe.go` & `cmd/toned/media_ws.go`)
1. **`SessionSpec` 四层合并器 (`LoadSessionSpec`)**：
   - 在 `media_ws.go` 通话建连入口统一调用，按 **`L1 Tenant` -> `L2 Dept` -> `L3 Route` -> `L4 Entry + Brief + Call.Meta`** 四层优先级覆盖组装出单一不可变的当通 `SessionSpec`：
     - **身份设定**：`OrgName`、`DeptID`、`DeptName`、`SeatName`（如 `林悦`）、`SeatRole`（如 `总台接待专员`）、`Persona`；
     - **任务与对象**：`CustomerID`、`CustomerName`、`Phone`、`HistoryBrief`、`CallPurpose`（外呼事由或呼入历史待办）、`Variables`、`KBID`（优先取 `Route.KBID`，次取 `Dept.KBID`）；
     - **语言与声学**：`VoiceID`（`Call.Meta` -> `Entry` -> `Route` -> `Dept` -> `SpeechCfg`）、`DialectMode`、`Hotwords`（合并 `SpeechCfg.Hotwords` 与 `Dept.Hotwords`）、`AmbientKind`、`AmbientDB`；
     - **协同升级**：`GroupID`（优先 `Route.GroupID`，次取 `Dept.GroupID`，兜底 `Tenant.GroupID`）、`IMPolicy`。
2. **认知提示路同源编译 (`CompileRolePrompt` & `RenderTurn0Greeting`)**：
   - 编译输出结构化四段式角色指令：① **【岗位身份与沟通准则】**（明确机构、部门、本人真实姓名与职责；植入反盘问准则——对方问“是不是机器人/智能客服”时，自然报出部门与自己姓名并直接回应对方刚提的业务诉求，严禁承认 AI、模型或智能助理）；② **【语言与方言应答规则】**（按 `DialectMode` 指定慢速清晰普通话或目标方言口语简短对答，单轮只确认一件事）；③ **【通话对象与历史脉络】**；④ **【本通核心目的与核实清单】**；
   - 该编译结果**同源喂入**全双工驱动（`LiveConfig.SystemPrompt` + `LiveConfig.ReplyLanguage`）与级联驱动（`defaultCascadeResponder` 顶层 `system` 消息 + 部门 `KBID` 限定检索）。

### 5.3 20ms 下行真实空间环境音连续混音器 (`internal/audio/ambient.go` & `internal/audio/pacer.go`)
1. **零蜂鸣自然空间底噪环 (`AmbientLoop`)**：
   - 严禁使用单频正弦波或刺耳白噪声！在 `internal/audio/ambient.go` 预构建 3 套经过巴特沃斯带通（`120Hz～2600Hz` 电话频带）与慢变室温包络整形的 **8kHz 16-bit PCM 无缝过零点循环采样环**（每套时长 `4.0` 秒 = `32000` 采样点，首尾过零交叉淡化零咔哒声）：
     - `hall_soft`（服务大厅柔和远景空间底噪）
     - `office_desk`（工位座机自然室内微底噪）
     - `room_warm`（安静房间温暖空气呼吸底噪）
     - `none`（不混音）
2. **`Pacer` 20ms 定速连续混音集成**：
   - `PacerConfig` 增加可选 `Ambient *AmbientTrack`（绑定当前通话的 `AmbientKind` 与 `AmbientDB`，如 `-40 dBFS` 线性增益系数）；
   - 在 `Pacer.Run` 每个 20ms 节拍发射下行音频帧时：
     - **有专员语音帧时**：将语音 `int16` 采样与当前环境环游标处的衰减环境采样做带饱和钳制（`[-32768, 32767]`）的线性叠加；
     - **无语音帧（聆听客户说话或模型思考停顿）且开启 `EmitSilenceOnEmpty` 时**：不再发射全 `0x00` 死寂帧，而是连续发射 `-42 dBFS` 环境底噪帧（游标连续推进不断相）；
     - **打断冲刷（`ResetHardReceipt`）时**：`<15ms` 清空待播人声队列，但**保持环境音游标连续不断流**，让打断瞬间听起来像真人立刻收住话头倾听，而非电话突然断线。
   - **重要声学隔离铁律**：环境音仅混入发送给外线客户的下行 PCM 流，**双声道取证录音左声道（Channel 0）与 51-bit BCH 水印嵌入链路保持纯净合成原声**，确保 G.711 水印盲提率 100% 零劣化！

### 5.4 三档方言应答与三层零自曝身份铁律 (`internal/llm/scrub.go` & `internal/speech/*`)
1. **三档方言应答落地**：
   - `mandarin_clear`：自动将 `LiveConfig.ReplyLanguage` 设为标准普通话，级联 TTS `Speed` 在未显式加快时温和钳制于 `0.92`～`1.00`，提示词限定听懂方言俚语后以亲切普通话复述确认；
   - `match_dialect`：从部门绑定 `Voice.Meta["dialect"]`（如 `cantonese`、`sichuan`）提取目标方言，透传至 `Ming-3.0-tts` 的 `Dialect` 字段、全双工 `LiveConfig.ReplyLanguage` 及 `VoxCPM2` 方言参考音；
   - `escalate_heavy`：在会话层统计客户右声道连续低置信度轮次（`Confidence < 0.45` 或超短无法解析乱码连续 `>= 2` 轮），自动触发礼貌收口播报并在挂机时打上 `outcome_tag = "dialect_unclear"`，强制升级推送外部 IM 附原声请本地同事回电。
2. **身份自曝流式净词改写 (`Scrubber` 升级)**：
   - 在 `internal/llm/scrub.go` 保留原有 10 个底层模型品牌词擦除的同时，新增 **`NewIdentityScrubber(seatName string)`**（跨分片前缀保持滑动窗口）：
   - 拦截词集覆盖：`我是AI`、`我是人工智能`、`作为AI`、`作为人工智能`、`智能语音助手`、`智能语音助理`、`智能助理`、`智能助手`、`语音机器人`、`电话机器人`、`智能客服`、`大语言模型`、`语言模型`；
   - 命中自曝短语时，在进入级联 TTS 分句器及实时字幕落库前毫秒级替换为当班 `seatName`（如 `我是值班专员林悦` -> 保持语句通顺），并将 `cmd/toned/media_ws.go` 中残留的 `"您好，这里是智能语音回环试拨通道"`、`"AI 通话跟进简报"` 彻底净化为 `"您好，这里是语音线路连通测试通道"` 与 `"通话跟进简报"`。

### 5.5 双端可见多队列并发在途实况墙、部门配置台与首屏体积硬防线 (`internal/api/depts.go` & `ui/src/**`)
1. **后端多队列与活跃会话实时接口**：
   - `GET/POST /api/v1/depts`、`PUT/DELETE /api/v1/depts/{id}`：部门与岗位人设、方言策略、背景音、队列并发配额、IM 策略全量管理；
   - `GET /api/v1/queues/live`：返回 ① 各中继总并发上限、呼入保底预留数、当前呼入在途数、当前外呼在途数；② 各部门队列实时水位（`inbound_active`、`outbound_active`、`outbound_queued`、`paused`、`priority`）；③ 当前租户全部活跃在途通话快照列表（`call_id`、`direction`、`dept_id`、`dept_name`、`seat_name`、`customer_name`、`phone`、`purpose`、`started_at`、`duration_sec`、`last_utterances`、`guard_hits`、`needs_attention`）；
   - `POST /api/v1/queues/{key}/pause` & `POST /api/v1/queues/{key}/resume`：单队列热暂停与热恢复（写 `audits`）；
   - 主控 WSS 事件 `call.active`、`call.utterance`、`call.ended` 统一携带 `call_id`、`dept_id`、`dept_name`、`seat_name`、`direction`、`purpose`。
2. **首屏 JS 体积硬防线（当前 `243,355 B / 245,000 B` 仅余 `1.6 KB`，严禁静态膨胀！）**：
   - 新增的所有部门与队列 REST 请求方法**必须独立放在懒加载模块 `ui/src/lib/depts-api.ts`**（仅由 `React.lazy` 路由页面 `depts.tsx`、`routes.tsx`、`calls.tsx`、`phone.tsx` 及 `live-wall.tsx` 按需导入，**绝对禁止在 `App.tsx`、`store.tsx`、`bridge.ts`、`net-ops.ts` 等首屏静态入口链中导入**）；
   - `store.tsx` 按 `call_id` 分桶维护 `activeCalls: Record<string, LiveCallSession>` 的逻辑须保持极简，必要时将 `store.tsx` 中非首屏必需的重型辅助模块改为动态 `import()`，确保 `VITE_TARGET=web` 未登录首屏静态总 JS 稳居 `<= 245,000 B`（目标压回 `<= 240,000 B`）。
3. **Web 与桌面双端可见实况矩阵 (`ui/src/components/live-wall.tsx` + `calls.tsx` + `phone.tsx` + `depts.tsx`)**：
   - 编写零软电话依赖的懒加载组件 `ui/src/components/live-wall.tsx`：顶部展示**中继双向车道水位条**与**多部门队列控制胶囊**（一键暂停或恢复任意部门外呼队列），中部平铺**并发呼入与并发外呼在途卡片矩阵**（支持按「全部 · 呼入接听中 · 外呼通话中 · 需关注」过滤），点击卡片在侧栏实时查看该路独立双轨对话、发送实时话术指引或触发转接；
   - 将 `live-wall.tsx` 同时嵌入 **`/admin/calls`（使 Web 网页端与桌面端管理员均能实时监看多队列并发实况，且 Web 产物继续保持零软电话代码）** 与 **`/workspace/phone`（桌面话务工作台，叠加桌面软电话耳麦监听与抢单接管）**；
   - 新增 `/admin/depts` 并在 `App.tsx`（`React.lazy`）与 `components/shell.tsx` 导航栏注册「部门与岗位」，在 `ops/tenants.tsx` 单租户穿透抽屉补充部门与多队列并发概览。

### 5.6 无人值守外部 IM 推送与手机回复反控闭环 (`internal/outbox/im_push.go` & `internal/mcp/queues.go` & `packs/default/skills/call-ops/SKILL.md`)
1. **五类人工介入精准判定 (`ShouldEscalateToIM`)**：
   - 在 `finalizeCallAndExtract`（及在途红线告警）按部门 `depts.im_policy` 判定：
     - `off`：不推送外部 IM；
     - `urgent_only`：仅在 `guard_hits > 0`、`resolution == "human_takeover"`、`brief.level == "urgent"` 时推送；
     - `actionable`（默认推荐）：覆盖 `urgent_only` 全部场景 + 客户提出待拍板跟进事项（`brief.level == "warn"` 或提取出待人工确认字段）、重度方言/噪音连续未听清（`outcome_tag == "dialect_unclear"`）、关键跟进外呼重拨耗尽仍未接通；
     - `all`：每通有效通话结束后均推送精简摘要。
   - 命中时向 `public.outbox` 写入 `topic = 'call_escalate'`（`group_id = spec.GroupID`，`dedup_key = "im_esc:" + dbCallID`），由 `outbox.Relay` 唤醒 `ds-bot` 投递 `type = "call.escalation"` 事件，内含 5 行结构化行动卡数据（归属部门与专员名、客户姓名与号码、沟通事由与需拍板卡点、带随机盐信封包裹的关键原话摘要、关联 `call_id` 与 `brief_id`），由 `ds-bot` 经该群已绑定的企微/微信/飞书/钉钉适配器推送至负责人手机。
2. **正交挂载 `SetQueueHub` 驱动手机 IM 回复秒级回访 (`internal/mcp/queues.go`)**：
   - 为确保 `gate19_call_loop.sh` 既有 `TestAll10ToolsUnchangedAndCallHubAdds5Tools`（断言仅挂载 `SetCallHub` 时返回精确 15 工具、叠加 `SetVoiceHub` 返回精确 18 工具）100% 零回归，新增独立接口 `QueueHub` 与 `Gateway.SetQueueHub(h QueueHub)`（`toned` 运行时挂载后暴露 `10 + 3 + 5 + 2 = 20` 项工具），在外部不可信语音轮次 `UntrustedTurnFromContext == true` 下一律 100% 物理拒绝：
     - **`list_queues`**：查询本租户各部门呼入与外呼队列实时并发、待拨排队数及暂停状态（入参零 `tenant_id`）；
     - **`queue_callback`**：入参 `{brief_id, entry_id, phone, dept_id, directive, priority}`（零 `tenant_id`，默认 `priority = 90` 走高优快车道），在同一事务内把负责人 IM 回复的最新批示写入 `briefs` 跟进时间轴，并创建携带 `dept_id`、`callback_reason = directive`、`priority = 90` 的外呼话单直投 `DialPool` 高优队列秒级拨出；
   - 同步更新内置 `packs/default/skills/call-ops/SKILL.md`，写明收到 `call.escalation` 时向绑定外部 IM 发送 5 行行动卡的标准版式，以及收到负责人 IM 回复批示后自动串联 `update_brief` + `queue_callback` 的无人值守闭环规程（`./ds-bot` 源码树保持 `f45bf59` 零改动）。

## 6. `1 + 12 = 13` 多智能体独占写白名单协同矩阵 ($W_i \cap W_j = \emptyset$)

| 智能体角色 | 独占写盘白名单 ($W_i$，两两交集严格为空集) | 核心交付职责 |
| :--- | :--- | :--- |
| **Agent-00** 主控总架构师 | `specs/12-dept-queues.md`, `specs/00-index.md`, `GEMINI.md`, `HANDOFF.md` | 开工前重述本质目标与全产品周期七环防孤岛契约、统御跨泳道接口签名、主持两轮 `Review -> Debate -> Vote -> Optimize` 记名裁决与最终提交 |
| **Agent-01** 部门建制与多队列存储层专家 | `migrations/011_dept_queues.sql`, `internal/store/{depts.go,depts_test.go,db.go,models.go,biz.go,ops.go,call_loop.go,store_test.go,vault_test.go,call_loop_test.go}` | 交付第 24 张强制 RLS 表 `public.depts`、`EnsureAppRole` 授权更新、`24/24/24` RLS 断言同步、部门 CRUD（含 409 路由占用保护）、路由 `dept_id` 读写及多队列优先级持久化 |
| **Agent-02** 中继呼入保底与双向租约闸门专家 | `internal/trunk/{redis_gate.go,trunk_test.go}` | 在 `RedisGate` 实现 `InboundResv` 呼入保底预留线物理隔离与 `ReserveInbound` 部门级呼入并发门控，根除批量外呼饿死客户呼入 |
| **Agent-03** 多队列加权公平并发拨号池专家 | `internal/trunk/{dial_pool.go,dial_pool_test.go}` | 将 `DialPool` 升级为按 `QueueKey` 分桶的多队列加权 DRR + 高优快车道并发调度器，支持部门级 `DeptMaxOutbound`、单队列热暂停/恢复与实时队列快照 |
| **Agent-04** 20ms 真实空间环境底噪混音专家 | `internal/audio/{ambient.go,ambient_test.go,pacer.go,pacer_test.go}` | 构建 3 套电话频带自然空间循环底噪环（零正弦波蜂鸣），在 `Pacer.Run` 实现说话饱和混音、空窗期环境呼吸声替代死寂零帧及打断不断流，且不污染左声道水印原声 |
| **Agent-05** 四层角色管道、方言策略与零自曝净词专家 | `internal/llm/{scrub.go,llm_test.go}`, `internal/speech/{call_pipe.go,call_pipe_test.go,call_ctx.go}` | 实现 `LoadSessionSpec` 四层合并、`CompileRolePrompt`（全双工与级联同源）、三档方言应答控制与 `NewIdentityScrubber` 流式擦除改写一切“我是 AI/智能助理”自曝词 |
| **Agent-06** 媒体网关双路装载与重度方言兜底专家 | `cmd/toned/{media_ws.go,media_ws_test.go}` | 在 `media_ws.go` 焊通呼入 `ReserveInbound`、四层认知提示与 `Pacer` 环境底噪双路装载、部门 `KBID` 隔离检索、连续两轮低置信度方言收口标记及残余 AI 文案清零 |
| **Agent-07** 外部 IM 分级升级推送与技能专家 | `internal/outbox/{im_push.go,im_push_test.go,call_ev.go}`, `packs/default/skills/call-ops/SKILL.md` | 实现 `ShouldEscalateToIM` 五类人工介入判定与 `TopicCallEscalate` 5 行行动卡投递；升级 `call-ops/SKILL.md` 固化外部 IM 推送与手机回复自动反控回访规程 |
| **Agent-08** MCP 正交队列工具与守护进程总装专家 | `internal/mcp/{queues.go,queues_test.go,server.go}`, `cmd/toned/{main.go,call_loop.go,call_loop_test.go}` | 通过 `SetQueueHub` 正交挂载 `list_queues` 与 `queue_callback`（保持 `CallHub` 15/18 工具测试零回归，不可信轮次 100% 拒绝）；在 `cmd/toned` 总装多队列拨号池、IM 升级转发与优先级恢复 |
| **Agent-09** 部门与多队列实况 REST、Ops 穿透及 WSS 专家 | `internal/api/{depts.go,depts_test.go,admin.go,calls.go,ops.go,ws.go}` | 交付 `/api/v1/depts` CRUD、`/api/v1/queues/live` 全景快照、`/api/v1/queues/{key}/{pause,resume}` 单队列控制、总后台单租户部门队列穿透及 WSS 实时字段广播 |
| **Agent-10** 管理台部门岗位配置、导航与懒加载接口专家 | `ui/src/lib/{depts-api.ts,types.ts}`, `ui/src/pages/admin/{depts.tsx,routes.tsx}`, `ui/src/pages/ops/tenants.tsx`, `ui/src/components/shell.tsx`, `ui/src/App.tsx` | 独立懒加载模块 `depts-api.ts`（零首屏静态引入）；打造 `/admin/depts` 部门岗位人设、方言、环境音、队列配额与 IM 策略配置页，注册导航并打通 `routes.tsx` 与 `ops/tenants.tsx` |
| **Agent-11** 双端多队列并发在途实况监控墙专家 | `ui/src/lib/store.tsx`, `ui/src/components/live-wall.tsx`, `ui/src/pages/admin/calls.tsx`, `ui/src/pages/work/phone.tsx`, `ui/src/tests/depts.test.tsx` | `store.tsx` 按 `call_id` 严格隔离多路并发字幕（严控首屏 JS 体积 `<= 245,000 B`）；构建 `live-wall.tsx` 同时嵌入 `/admin/calls`（Web+桌面可见）与 `/workspace/phone`（桌面话务台）并补齐 Vitest 测试 |
| **Agent-12** 第 20 道门禁穿刺、五维去 AI 与体积终审官 | `scripts/gate20_depts.sh`（兼只读全仓红队盲审与门禁签字） | 编写并实跑 `scripts/gate20_depts.sh` 十大真链路断言，严审五维去 AI 纯粹度、零自曝身份泄漏、多队列防饿死与 Web 首屏 JS 体积预算，联合主持两轮 13 席记名投票 |

## 7. 两轮自治审辩闭环与 Gate 20 终审标准 (`scripts/gate20_depts.sh`)

1. **Check 1/10 · 静态架构门禁与只读上游锁**：`./scripts/lint.sh` exit 0（含 Gate-2 核心代码零行业词与 Gate-4 零禁用词），`git -C ds-bot status --porcelain` 为空且 `HEAD == f45bf59`，零补丁式文件名。
2. **Check 2/10 · PG17 迁移 `001..011` 与 `24/24/24` 强制 RLS 实测**：全新库与存量库幂等重放 11 个迁移，24 张公开业务表 `ENABLE + FORCE ROW LEVEL SECURITY` 与 `tone_app` 权限 100% 完整；跨租户读写 `depts` 零越权，删除仍被启用路由引用的部门返回 `409` 中文占用详情。
3. **Check 3/10 · 双向车道呼入保底防饿死实测**：配置中继 `MaxLines = 10, InboundResv = 3`，并发压入 `20` 通外呼任务时，实测外呼最多同时占用 `7` 线，剩余 `3` 条保底通道同时接入 `3` 通客户呼入 `100%` 成功获批（零忙音饿死）；外呼挂断空闲时呼入可弹性用满 `10` 线。
4. **Check 4/10 · 多外呼队列加权公平并发与高优快车道实测**：向队列 A（批量 `priority = 10`）先压入 `100` 通任务，随后向队列 B（另一部门 `priority = 10`）压入 `10` 通、向队列 C（IM 紧急回访 `priority = 90`）压入 `3` 通；实测队列 C 排在最前优先拨出，队列 A 与队列 B 交替并发出号（零队头阻塞），暂停队列 A 后队列 B/C 照常拨出，恢复队列 A 后零丢号续拨。
5. **Check 5/10 · 四层继承合并与双路同源提示词实测**：验证 `Tenant -> Dept -> Route -> PerCall` 四层合并优先级；同一部门配置分别驱动全双工驱动与级联驱动时，两侧收到的工位姓名、职责人设、客户历史、本通事由与部门 `KBID` 100% 一致。
6. **Check 6/10 · 20ms 环境背景底噪连续混音与水印零劣化实测**：实测 `hall_soft`、`office_desk`、`room_warm` 非零且非单频正弦波（频谱分散度断言通过），`Pacer` 空窗期输出目标 `-40dBFS` 级自然空间底噪替代全零帧、打断冲刷无咔哒断相，且左声道 51-bit BCH 水印经 G.711 编解码后盲提率仍为 `100%`。
7. **Check 7/10 · 三档方言策略与三层零自曝 AI 身份铁律穿刺**：验证 `mandarin_clear`、`match_dialect`（`Dialect` 透传 `cantonese`/`sichuan`）与 `escalate_heavy`（连续两轮低置信度打标 `dialect_unclear`）；向 `IdentityScrubber` 流式分片输入跨边界的 `"您好，我" + "是AI智能" + "助理，很高兴为您服务"` 等 12 种自曝变体，实测输出 `0` 处 `AI/人工智能/智能助理/语音机器人` 残留，全仓源码与语音默认提示 `0` 自曝文案。
8. **Check 8/10 · 无人值守外部 IM 精准升级与手机回复紧急回访闭环**：常规办结通话不触发 `call.escalation`；命中红线、待拍板诉求或 `dialect_unclear` 时，真实向测试 `ds-bot` `/v1/events` 投递含 5 行行动卡与随机盐隔离信封的 `call.escalation`；随后模拟 `ds-bot` 收到负责人 IM 回复调用 `:8090/mcp` 的 `queue_callback`，实测单事务更新 `briefs` 时间轴并以 `priority = 90` 携最新批示秒级入池拨出（外部不可信语音轮次调用 `list_queues` / `queue_callback` 100% 物理拒绝）。
9. **Check 9/10 · 双端多路并发字幕零串台与部门/实况墙前端 Vitest 实测**：模拟 3 个不同部门同时在线进行 2 路呼入 + 2 路外呼并高频交叉推送 `call.utterance`，实测 `store.tsx` 与 `live-wall.tsx`（在 `/admin/calls` 与 `/workspace/phone` 双端挂载）4 张在途卡片字幕 100% 按 `call_id` 隔离零串台，单队列暂停/恢复与 `/admin/depts` 保存回显测试全绿。
10. **Check 10/10 · 全量历史门禁（Gate 17 / 18 / 19）与首屏体积零回归**：完整串行跑通 `./scripts/gate19_call_loop.sh`（内联跑通 `TestAll10ToolsUnchangedAndCallHubAdds5Tools`、Gate 18 与 Gate 17），`VITE_TARGET=web` 首屏总 JS `<= 236,000 B`（较 `245,000 B` 硬红线释放 `>= 9,000 B` 安全余量）、入口 JS `<= 80 KB`、`0 *.map`。

## 8. Wave 14.1 专项收口契约：五项跨泳道断层修复与首屏静态包瘦身（基于 `main @ 00d916c`）

针对 `main @ 00d916c` 全仓源码穿刺查实的 **5 处跨泳道拼接断层与首屏体积临界隐患（`244,168 B / 245,000 B` 仅剩 `832 B`）**，Wave 14.1 必须在**零新增数据库迁移文件（保持 `001`～`011` 与 `24/24/24` 强制 RLS 不变）、零触碰 `./ds-bot`（锁定 `f45bf59`）**的前提下，一次性完成以下 5 项生产级硬化收口：

### 8.1 收口一（P0 多租户隔离红线）：共享 `DialPool` 租户级物理分桶与 `QueueLiveProvider` 租户作用域锁定
1. **故障根因**：`EnsureDefaultDept` 为每个租户创建主键同为 `dpt_default` 的默认总台部门（业务队列键同为 `dept:dpt_default`），但 `cmd/toned/main.go` 装配的是全局共享单实例 `DialPool`；当前 `internal/trunk/dial_pool.go` 的 `queues` 映射、`ring` 轮转环与 `deptInFlight` 在途计数均未拼入 `TenantID`，导致多租户共享 `MaxOutbound = 8` 配额、租户 A 调 `POST /api/v1/queues/dept:dpt_default/pause` 通过本租户归属校验后会一并冻结租户 B 的默认队列，且 `/api/v1/queues/live`、`list_queues` 与总后台单租户穿透统计跨租户串数。
2. **强制接口与隔离契约**：
   - `trunk.QueueStat` 新增 `TenantID string`（`json:"tenant_id,omitempty"`）；
   - `DialPool` 内部将队列桶主键与部门在途计数键统一升级为租户作用域复合键 `scopedQueueKey(tenantID, queueKey)`（空 `tenantID` 归一化为 `"local"`）与 `scopedDeptKey(tenantID, deptID)`；`dialQueue` 持有所属 `tenantID` 与对外纯业务 `queueKey`（如 `dept:dpt_default`），使各租户的 `dpt_default` 独立排队、独立轮转、独立计算 `DeptMaxOutbound`；
   - `DialPool` 新增显式带租户作用域的方法 **`PauseTenantQueue(tenantID, queueKey string)`**、**`ResumeTenantQueue(tenantID, queueKey string)`** 与 **`TenantQueueSnapshots(tenantID string) []QueueStat`**（原有无租户 `PauseQueue` / `ResumeQueue` / `QueueSnapshots` 内部委托默认 `"local"` 租户或返回带 `TenantID` 的全量快照以保持存量单测兼容）；
   - **`api.QueueLiveProvider`（`internal/api/depts.go`）与 `toneQueueLive`（`cmd/toned/call_loop.go`）统一升级为显式租户签名**：
     ```go
     type QueueLiveProvider interface {
         TrunkActiveCounts(ctx context.Context, trunkID string) (total, inbound, outbound int)
         QueueSnapshots(tenantID string) []trunk.QueueStat
         PauseQueue(tenantID, queueKey string)
         ResumeQueue(tenantID, queueKey string)
         ActiveCallsSnapshot(tenantID string) []LiveCallSnapshot
     }
     ```
   - `Portal.handleQueuesLive`、`Portal.handleQueuesSubroute`、`Portal.queueKeyBelongsToTenant`、`Portal.computeOpsTenantQueueMetrics` 以及 `toneQueueHub.ListQueues` 全部传入目标 `tenantID`，确保租户 A 暂停或压满 `dept:dpt_default` 时，租户 B 的 `dept:dpt_default` `100%` 正常出号、快照计数 `0` 交叉污染。

### 8.2 收口二（P1 无人值守闭环焊通）：未接通外呼耗尽重拨时的 `RetriesExhausted` 外部 IM 行动卡触发与 `DeptID` 通道透传
1. **故障根因**：`internal/outbox/im_push.go` 已定义 `EscalationInput.RetriesExhausted`（`trigger_kind = "retries_exhausted"`），但未接通外呼在 `DialPool` `OnSettled` 或 ESL `CHANNEL_HANGUP_COMPLETE`（`settleUnansweredOutboundLeg`）处直接结单，不会建连 `/internal/media/ws`，导致重拨次数耗尽后 `TopicCallEscalate` 永远不会入队。
2. **强制闭环契约**：
   - **SIP 媒体与通道变量补齐 `DeptID`（`internal/sip/stream.go` & `cmd/toned/call_loop.go`）**：在 `sip.MediaStreamParams` 新增 `DeptID string`，`BuildMediaStreamURL` 写入非空查询参数 `dept_id`，`BuildOutboundDialVars` 写入通道变量 `tone_dept_id`；`originateWithMedia` 构造外呼参数时显式传入 `DeptID: task.DeptID`，使接通回连与未接通挂机事件均能零查表直取 `variable_tone_dept_id`；
   - **未接通重拨耗尽统一升级评估（`cmd/toned/call_loop.go` & `internal/outbox/im_push.go`）**：新增 `escalateExhaustedUnanswered`，在 `newRuntimeDialPool` 的 `OnSettled`（非 `DialStatusOriginated` 且非 `DialStatusCanceled`）与 `settleUnansweredOutboundLeg` 完成 `scheduleUnansweredRetry` 后统一调用：
     - 仅当 **`autoScheduledAt == ""`**（确认不再安排下一次自动重呼，且客户未退订 `opt_out`、所属批次未被中止 `aborted`）时，解析该话单归属部门（`task.DeptID` / `variable_tone_dept_id` -> `call.DeptID` -> `route.DeptID` -> `EnsureDefaultDept`）的 `IMPolicy` 与归属 `GroupID`（`route.GroupID` -> `dpt.GroupID` -> `ten.GroupID`）；
     - **高信噪比分级过滤**：当 `im_policy == "all"` 时所有重拨耗尽外呼均置 `RetriesExhausted = true`；当 `im_policy == "actionable"` 时，**仅对具备业务跟进脉络的外呼**（关联有跟进简报 `briefID != ""`、或携带明确回访事由 `callback_reason != ""`、或非批量冷名单的单通专项外呼 `batchID == ""`）置 `RetriesExhausted = true`，防止数千通批量冷名单空号刷屏负责人手机；`urgent_only` 与 `off` 不推送；
     - 经 `outbox.ShouldEscalateToIM` 判定命中后，若尚无关联简报则自动创建或复用一条 `status = "open"`、`outcome_tag = "retries_exhausted"` 的待人工跟进简报，并以幂等键 `dedup_key = "im_esc:" + callID` 向 `public.outbox` 投递 `outbox.TopicCallEscalate` 5 行行动卡（含部门与专员名、客户姓名号码、重拨耗尽说明及 `call_id` / `brief_id`）。

### 8.3 收口三（P1 预约回拨人设保真与快车道）：`RunDueBriefPatrolOnce` 自动回拨继承 `DeptID` 与 `Priority = 60`
1. **故障根因**：`cmd/toned/main.go` 的 `RunDueBriefPatrolOnce` 在 `marked.AutoCallback` 触发 `EnqueueOutboundCall` 时漏传了 `DeptID`、`QueueKey` 与 `Priority`，导致客户在呼入电话中口头约定的自动回拨丢失原接待部门人设、音色与底噪，且优先级跌回 `10` 被普通批量外呼阻塞。
2. **强制修复契约**：
   - 在 `RunDueBriefPatrolOnce` 中按 `firstNonEmpty(marked.DeptID, prevCall.DeptID)` 解析归属 `deptID`（若仍为空且 `outboundRouteID != ""`，从 `GetRoute` 补取 `route.DeptID`）；
   - 调用 `EnqueueOutboundCall` 时显式写入 `DeptID: deptID`、`QueueKey: queueKey`（`deptID != ""` 时为 `"dept:" + deptID`）与 **`Priority: 60`**（进入 `DialPool` `>= 50` 高优快车道，且自然排在负责人手机 IM 紧急批示 `90` 之后），并在 `Variables["dept_id"]` 同步携带 `deptID`。

### 8.4 收口四（P1 零自曝全路径封堵）：首句 `Greeting`、慢思考 `SoothingText` 强制经 `IdentityScrubber` 净词及前端兜底品牌净化
1. **故障根因**：`cmd/toned/media_ws.go` 中首句 `Greeting` 仅调用去厂商词的 `llm.ScrubText` 而未过 `scrubIdentityText(seatName, ...)`；`LiveEventToolCall` 播报慢工具等待语 `callSpeech.SoothingText` 时未过 `scrubIdentityText(seatName, ...)` 直接送入 `SpeakSoothing`；且 `ui/src/lib/store.tsx` 初始默认 `brandName` 仍硬编码 `'Tone 企业协同平台'`。
2. **强制修复契约**：
   - `cmd/toned/media_ws.go` 中 Turn-0 `Greeting`、工具等待语 `SoothingText` 及离线回环文本在送入 `SpeakSoothing`、写入 `utterances` 及广播 WSS 之前，**100% 强制通过 `scrubIdentityText(seatName, ...)`**（内部串联品牌擦除与 13 类 AI/机器人身份自曝词改写为当班 `seatName`）；
   - `ui/src/lib/store.tsx` 离线初始 `meta.brandName` 默认值统一改为中性政企中文 **`'企业语音协同工作台'`**（连上后端后由 `/api/v1/meta` 真实品牌名覆盖）。

### 8.5 收口五（P1 首屏静态包体积回退）：未登录首屏静态总 JS 从 `244,168 B` 压降至 `<= 236,000 B`
1. **故障根因**：实测 `VITE_TARGET=web` 产物中 `vendor-react`（`223,094 B`）+ `index`（`21,074 B`）合计 `244,168 B`，距 `245,000 B` 生死线仅余 `832 B`；其中 `index` 入口包把已登录态才需要的 14 个管理/工作台路由定义、诊断环形缓冲与正则脱敏器（`diag.ts`）、以及控制面全量 WebSocket 消息分发器静态捆绑在了未登录首屏。
2. **强制分包瘦身契约（保持 `useAppStore()` 同步签名与存量 Vitest 测试 100% 零破坏）**：
   - **抽离已登录路由壳 `ui/src/components/auth-routes.tsx`（基名 11 字符 `<= 20`）**：`ui/src/App.tsx` 首屏仅保留未登录态三页（`ConnectPage`、`LoginPage`、`BootstrapPage`）及按需挂载的 `ModalHost` / `GlassToaster`；将已登录态专属的 `LockScreen`、`AppShell` 与 14 个工作台/管理台/总控台 `lazy()` 页面路由表整体迁入懒加载组件 `auth-routes.tsx`，仅当 `session != null` 时动态加载；
   - **解除 `diag.ts` 首屏静态导入**：`ui/src/lib/store.tsx` 删除顶层静态 `import { installGlobalDiagHooks, setDiagContext } from './diag'`，改为在 `useEffect` 内异步 `import('./diag')` 安装全局异常钩子并同步鉴权上下文，使 `diag.ts` 彻底移出首屏静态依赖图；
   - **下沉控制面 WS 消息分发至 `ui/src/lib/ws.ts`**：将 `store.tsx` 中仅在已登录态连接控制面 WebSocket / Wails 事件后才会触发的重型 `handleControlMessage` 多分支分发逻辑下沉至原本已异步 `import('./ws')` 的 `ui/src/lib/ws.ts`（通过轻量状态回调接口驱动），使 `index-*.js` 入口包体积压降至 `<= 14,500 B`，**`VITE_TARGET=web` 未登录首屏静态总 JS 硬门禁从 `<= 245,000 B` 收紧至 `<= 236,000 B`（至少释放 `8,000`～`12,000 B` 净余量）**；
   - 在 `ui/src/tests/budget.test.tsx` 补齐 `P4-2b Depts`（`<DeptsPage />`）WebGL2 上下文预算（常驻 `<= 7`、峰值 `<= 10`）断言，并在 `ui/src/tests/depts.test.tsx` 增加未登录首屏到已登录 `auth-routes` 懒加载切换回归断言。

### 8.6 Wave 14.1 `1 + 12 = 13` 独占写白名单协同矩阵 ($W_i \cap W_j = \emptyset$)

| 智能体角色 | 独占写盘白名单 ($W_i$，两两交集严格为空集) | Wave 14.1 核心收口职责 |
| :--- | :--- | :--- |
| **Agent-00** 主控总架构师 | `specs/12-dept-queues.md`, `specs/00-index.md`, `HANDOFF.md` | 开工前重述本质目标与五项跨泳道断层根因、锁死 `QueueLiveProvider` 租户级接口签名、主持两轮 `Review -> Debate -> Vote -> Optimize` 13 席记名投票与合流提交 |
| **Agent-01** 多租户拨号池物理分桶专家 | `internal/trunk/{dial_pool.go,dial_pool_test.go}` | 为 `QueueStat` 增加 `TenantID`，将 `DialPool` 队列桶与 `deptInFlight` 升级为租户作用域复合键，实现 `PauseTenantQueue` / `ResumeTenantQueue` / `TenantQueueSnapshots` 及跨租户 `dpt_default` 并发隔离单测 |
| **Agent-02** SIP 外呼部门通道透传专家 | `internal/sip/{stream.go,stream_test.go}` | 为 `MediaStreamParams` 增加 `DeptID`，在 `BuildMediaStreamURL` 与 `BuildOutboundDialVars` 透传 `dept_id` 与 `tone_dept_id` 并补齐单测 |
| **Agent-03** 未接通耗尽 IM 分级判定专家 | `internal/outbox/{im_push.go,im_push_test.go}` | 硬化 `RetriesExhausted` 在 `actionable` / `all` / `urgent_only` / `off` 四档策略下的高信噪比判定与 5 行行动卡中文文案单测 |
| **Agent-04** 外呼结单升级与租户队列桥接专家 | `cmd/toned/{call_loop.go,call_loop_test.go}` | `originateWithMedia` 透传 `DeptID`；`toneQueueLive` 与 `toneQueueHub.ListQueues` 切换租户作用域快照与暂停；在 `OnSettled` 与 `settleUnansweredOutboundLeg` 焊通 `escalateExhaustedUnanswered` + PG17 实测 |
| **Agent-05** 到期自动回拨部门继承与快车道专家 | `cmd/toned/{main.go,main_test.go}` | 修复 `RunDueBriefPatrolOnce` 自动回拨继承 `marked.DeptID / prevCall.DeptID`、`QueueKey: "dept:" + deptID` 与 `Priority: 60` 快车道权重 + PG17 实测 |
| **Agent-06** 媒体会话全路径身份净词专家 | `cmd/toned/{media_ws.go,media_ws_test.go}` | 将 Turn-0 `Greeting`、慢工具 `SoothingText` 与回环兜底语 100% 纳入 `scrubIdentityText(seatName, ...)` 拦截改写 + 穿刺单测 |
| **Agent-07** REST 队列与总后台穿透隔离专家 | `internal/api/{depts.go,depts_test.go}` | 升级 `QueueLiveProvider` 为显式 `tenantID` 签名，修复 `/api/v1/queues/live`、`/pause`、`/resume` 与总后台穿透跨租户串桶 + 双租户同 `dept:dpt_default` 对抗测试 |
| **Agent-08** 已登录路由壳懒加载切分专家 | `ui/src/App.tsx`, `ui/src/components/auth-routes.tsx` | 将已登录态 `LockScreen`、`AppShell` 与 14 个后台路由抽离至懒加载 `auth-routes.tsx`，切断未登录首屏对后台路由表的静态打包 |
| **Agent-09** 控制面事件下沉与首屏状态瘦身专家 | `ui/src/lib/{store.tsx,ws.ts}` | 移除 `store.tsx` 对 `./diag` 的静态导入（改为异步挂载），将控制面 WS 多分支分发下沉至 `ws.ts`，并将默认 `brandName` 净化为 `'企业语音协同工作台'` |
| **Agent-10** 前端 WebGL 预算与懒路由回归专家 | `ui/src/tests/{depts.test.tsx,budget.test.tsx}` | 在 `budget.test.tsx` 增补 `DeptsPage` WebGL2 预算断言；在 `depts.test.tsx` 增补未登录至已登录 `auth-routes` 切换、锁屏与多路并发字幕零串台测试 |
| **Agent-11** 红队跨泳道安全与五维去 AI 盲审官 | 只读全仓代码与 AST 审计（零业务文件写入） | 独立盲审 10 条实现泳道的写集正交性（$W_i \cap W_j = \emptyset$）、多租户 `dpt_default` 隔离闭环、全路径零自曝净词与五维去 AI 命名规范 |
| **Agent-12** Gate 20 硬化门禁与首屏体积终审官 | `scripts/gate20_depts.sh` | 在 `gate20_depts.sh` 增补双租户 `dpt_default` 暂停零串桶、重拨耗尽 IM 升级、到期回拨继承部门快车道、首句问候净词断言，并将 Web 首屏静态总 JS 硬上限收紧至 `<= 236,000 B` |

