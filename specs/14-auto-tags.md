# 14-auto-tags：客户全周期自动打标、两级字典与变更轴、`ds-bot` 双向联动及官方 Tone 酸绿徽标正式换装规格书（Wave 16）

> **所属总纲**：根目录 `SPEC.md` · `specs/00-index.md` · 前序基线 `specs/13-omni-tone.md`（`main @ b834389`）  
> **适用范围**：Wave 16 `1 + 12` 自治研发与审计车队（`migrations/013_auto_tags.sql`、`internal/{store,speech,outbox,mcp,api}`、`cmd/{toned,toneapp}`、`packs/default/skills/call-ops/SKILL.md`、`ui/**`、`scripts/gate22_tags.sh`）  
> **架构铁律**：只读锁定 `./ds-bot`（`f45bf59`）；数据库由 12 迁移 / 24 张强制 RLS 表无损演进至 **13 迁移 / `26/26/26` 强制行级隔离表**；严守 `cmd/{toned,toneapp}` 双二进制与 `internal/` 14 个单层包拓扑；所有新增目录名与去扩展名文件名 `<= 20` 字符（带 `*_test.go` 的源文件去扩展名 `<= 15` 字符）；`VITE_TARGET=web` 未登录首屏静态总 JS 硬顶 `<= 236,000 B`，单屏常驻 WebGL2 `<= 7`、峰值 `<= 10`。

## 一、根本目标与现存代码断层重述

在 Wave 15（`main @ b834389`）落地免独立 ASR 本地全模态驱动与 `Tone` 声学框架后，围绕政企客户精细化运营与 `Tone` 正式品牌视觉定版，当前代码库仍存在 **4 处关键业务与视觉断层**：

1. **挂机结算仅提取单通表单与真名，缺少面向「每个客户」的自动打标、互斥演进与变更时间轴**：
   - `public.entries` 虽已有 `tags TEXT` 字段且 `internal/speech/call_ctx.go:159` 已在接通第 0 秒将 `客户标签` 注入四层人设提示词，但 `cmd/toned/media_ws.go:3284`（`finalizeCallAndExtract`）与 `cmd/toned/call_loop.go`（未接通/重拨耗尽结算）均未向 `entries.tags` 自动回写任何标签；
   - 缺少**「全局通用标签 + 部门业务专属标签」**两级受控字典、**「预设优先匹配 + AI 自动提炼候选新标签并支持一键转正/合并」**双态治理、**同组互斥状态自动新替旧**（如 `考虑中` -> `高意向`）、**人工锁标防误覆盖**以及可追溯到具体 `call_id` 与客户右声道原话 `utterance_seq` 的**客户标签变更时间轴**。
2. **标签与业务硬动作、`ds-bot` 协同群及按标圈人外呼尚未闭环**：
   - 命中 `要求免打扰` 等拒访标签时未自动联动置位 `entries.opt_out = true`；命中重点大单或高敏投诉标签时未联动触发 `outbox.TopicCallEscalate` 推送负责人外部 IM；
   - `outbox` 推送给 `ds-bot` 的 `CallCompletedEvent` 与 `EscalationEvent` 尚未携带本通标签增量；`:8090/mcp` 尚无按标签检索客群、在 IM 内批示改标/锁标/转正新标以及按标签组合（包含标签 + 排除标签）一键圈人排入部门 `DialPool` 外呼队列的工具能力。
3. **`ToneMark` 仍为 Wave 15 临时白线几何音叉，尚未换装 Google 云盘取回的官方 `Tone` 酸绿声波徽标与横版组合标**：
   - 16 枚官方品牌资产已完整取回本地 `cmd/toneapp/assets/tone-logo/` 与 `.cache/tone-logo/`：主图形为 **深炭底 `#141518`（`256x256`, `rx="48"`）+ 酸绿 `#C4F82A` 的 11 多边形斜切 7 柱声波阵列（中央负空间横梁构成隐藏字母 `t`）**，横版组合标（`540x160`）为斜切声波图形配几何斜体小写 `tone`（其中 `t` 横笔为 `#C4F82A` 酸绿）；
   - 当前 `ui/src/components/tone-mark.tsx` 仍渲染白线音叉临时图形，`ui/index.html` 缺少官方矢量 Favicon（`/tone-mark.svg`），`cmd/toneapp` 尚未接入 `2048x2048` 官方高清抗锯齿桌面图标。
4. **跨门禁回归衔接硬约束**：
   - `internal/store/{depts_test.go,call_loop_test.go,vault_test.go,voices_test.go,store_test.go}` 当前硬编码断言 `12` 个迁移与 `24/24/24` 强制 RLS 表，升级 `013_auto_tags.sql` 时必须同步更新为 `13` 个迁移与 `26/26/26` 强制 RLS 表（保留既有测试函数名不变，确保 `gate21_omni.sh` 与 `gate20_depts.sh` 级联零回归）；
   - `ui/src/tests/omni-tone.test.tsx:166-181` 断言 `ToneMark` 保留 `data-tone-mark="true"`、`data-status` 与右上角 4px 状态指示灯 `[data-tone-led]` 三态颜色（`ready` `#10B981`、`active` `#FF5A1F`、`offline` `#64748B`），换装官方 11 多边形酸绿声波图形时必须 100% 保留该 DOM 契约与状态灯属性；且 `tags-api.ts` 与所有新组件严禁进入 `App.tsx` / `store.tsx` 首屏静态导入链，确保首屏静态总 JS 严格 `<= 236,000 B`。

## 二、全产品生命周期七环反孤岛闭环（Anti-Silo Lifecycle）

1. **环 1 · 官方酸绿品牌全端一致呈现**：从网页标签页 Favicon、`cmd/toneapp` 原生桌面图标，到连接页/登录页/初始化页的官方横版 `ToneLockup` 与工作台顶栏 `ToneMark`，统一呈现 `#141518` 深炭底 + `#C4F82A` 酸绿 11 多边形声波品牌识别。
2. **环 2 · 全局与部门两级标签字典配置**：管理员与部门主管可在「部门与岗位」页维护**全局通用标签**（`dept_id = ''`）及**各部门专属业务标签**（`dept_id = 'dpt_...'`），支持设置互斥组编码、打标判定口径、自动免打扰联动（`auto_opt_out`）与即时消息升级联动（`escalate_im`）；租户首次初始化时幂等预置通用基础标签组（如意向度互斥组 `高意向 / 考虑中 / 暂不需要` 与触达特征组 `要求免打扰 / 需人工回电`）。
3. **环 3 · 接打电话挂机自动打标（预设匹配 + AI 提炼新标 + 未接规则打标）**：
   - 呼入或外呼接通挂机后，`media_ws.go` 自动装载 `全局通用标签 ∪ 本通所属部门标签`，基于客户右声道（`Channel = 1`）原话先匹配预设标签（强制绑定 `utterance_seq` 原话证据），再允许模型提炼最多 `2` 个库外高价值特征词作为 `candidate`（`新提炼`）标签自动入库并贴标；陌生号码呼入自动建档并落标；
   - 外呼未接通、重拨耗尽或接通 `< 4` 秒秒挂时，不消耗大模型算力，由确定性信号规则直接更新 `未接通`、`连续未接`、`重拨耗尽`、`接通秒挂` 等触达状态标签。
4. **环 4 · 同组互斥演进、人工锁标保护与硬动作联动**：新命中互斥组标签时自动替换该客户身上同组的旧标签（若旧标签已被人工或主管通过 `ds-bot` 锁定在 `locked_tags` 中则受保护不被覆盖）；命中 `auto_opt_out` 标签立即置位 `entries.opt_out = true` 阻断后续外呼；每步变更原子写入 `public.tag_events` 变更时间轴。
5. **环 5 · AI 新提炼标签频次聚合与一键转正/合并**：系统自动累计每条 `candidate` 标签的命中次数（`hit_count`）；主管在界面或通过 `ds-bot` 可一键将其**转正入库**（升级为全局或指定部门正式 `preset` 标签），或**合并至已有正式标签**（自动把存量客户身上的该候选标洗平替换为目标正式标，并在 `tag_events` 留存合并轨迹）。
6. **环 6 · `ds-bot` 出入双向深度协同**：
   - 出向：`call.completed` 与 `call.escalation` 事件卡片原生携带本通新增、互斥替换与新提炼标签摘要；命中 `escalate_im = true` 的标签直接触发 `TopicCallEscalate` 推送 5 行行动卡至负责人外部 IM；
   - 入向：`:8090/mcp` 挂载可选 `SetTagHub`（`list_tags`、`tag_customer`、`queue_by_tags`），配合升级后的 `packs/default/skills/call-ops/SKILL.md`，负责人可在 IM 用自然语言查标签客群、看客户标签变更轴、锁标/转正新标、或按标签组合一键排入部门外呼队列。
7. **环 7 · 按标签圈人批量外呼与下通电话第 0 秒记忆闭环**：在「外呼与质检」创建外呼批次时支持「包含标签 + 排除标签」实时测算命中人数并一键发起外呼；回写至 `entries.tags` 的最新标签在该客户下次呼入或外呼接通第 0 秒自动经 `CallContext` 注入当班专员提示词。

## 三、数据模型、自动打标引擎与 `ds-bot` 契约

### 3.1 数据库演进契约（`migrations/013_auto_tags.sql` · `26/26/26` 强制 RLS）

1. **第 25 张强制 RLS 表 `public.tag_defs`（两级受控与候选标签字典）**：
   - 核心列：`tenant_id TEXT NOT NULL DEFAULT 'local'`、`id TEXT NOT NULL DEFAULT ('tag_' || public.tone_id7())`、`dept_id TEXT NOT NULL DEFAULT ''`（空串代表全局通用，非空代表部门专属）、`code TEXT NOT NULL`、`name TEXT NOT NULL`、`group_code TEXT NOT NULL DEFAULT ''`、`exclusive BOOLEAN NOT NULL DEFAULT false`、`kind TEXT NOT NULL DEFAULT 'preset' CHECK (kind IN ('preset', 'candidate'))`、`color TEXT NOT NULL DEFAULT 'lime'`、`criteria TEXT NOT NULL DEFAULT ''`、`auto_opt_out BOOLEAN NOT NULL DEFAULT false`、`escalate_im BOOLEAN NOT NULL DEFAULT false`、`hit_count BIGINT NOT NULL DEFAULT 0`、`enabled BOOLEAN NOT NULL DEFAULT true`、`created_at TIMESTAMPTZ`、`updated_at TIMESTAMPTZ`；
   - 约束与索引：`PRIMARY KEY (tenant_id, id)`、`UNIQUE (tenant_id, dept_id, name)`、`INDEX idx_tag_defs_scope (tenant_id, dept_id, kind, enabled, hit_count DESC)`；开启 `ENABLE + FORCE ROW LEVEL SECURITY` 并授权 `tone_app`、`tone_sys`。
2. **第 26 张强制 RLS 表 `public.tag_events`（客户标签变更时间轴）**：
   - 核心列：`tenant_id TEXT NOT NULL DEFAULT 'local'`、`id TEXT NOT NULL DEFAULT ('tev_' || public.tone_id7())`、`entry_id TEXT NOT NULL`、`call_id TEXT NOT NULL DEFAULT ''`、`dept_id TEXT NOT NULL DEFAULT ''`、`actor_kind TEXT NOT NULL CHECK (actor_kind IN ('postcall_auto', 'rule_signal', 'dsbot_im', 'manual', 'tag_merge'))`、`actor_name TEXT NOT NULL DEFAULT ''`、`added_tags JSONB NOT NULL DEFAULT '[]'::jsonb`、`replaced_tags JSONB NOT NULL DEFAULT '[]'::jsonb`（元素结构 `{"old":"考虑中","new":"高意向","group_code":"intent"}`）、`removed_tags JSONB NOT NULL DEFAULT '[]'::jsonb`、`after_tags JSONB NOT NULL DEFAULT '[]'::jsonb`、`utterance_seq INT`、`quote TEXT NOT NULL DEFAULT ''`、`reason TEXT NOT NULL DEFAULT ''`、`created_at TIMESTAMPTZ NOT NULL DEFAULT NOW()`；
   - 约束与索引：`PRIMARY KEY (tenant_id, id)`、`INDEX idx_tag_events_entry (tenant_id, entry_id, created_at DESC, id DESC)`；开启 `ENABLE + FORCE ROW LEVEL SECURITY` 并授权 `tone_app`、`tone_sys`。
3. **客户档案锁标扩展（`public.entries`）**：
   - `ALTER TABLE public.entries ADD COLUMN IF NOT EXISTS locked_tags JSONB NOT NULL DEFAULT '[]'::jsonb;`
   - 同步在 `internal/store/db.go` 的 `EnsureAppRole` 显式纳入 `tag_defs`、`tag_events` 权限，并将存量迁移测试对齐至 `13` 迁移与 `26/26/26` 强制 RLS。

### 3.2 挂机自动打标与信号规则引擎（`internal/speech/tag_extract.go` & `internal/store/tags.go`）

1. **双阶挂机打标提取器（`speech.ExtractCallTags`）**：
   - 输入：本通右声道客户发言切片（`[seq=N] 原话`）、通话方向/时长/结局、客户当前标签与 `locked_tags`、当前生效标签字典（`dept_id == '' || dept_id == callDeptID`）；
   - **第一阶（受控 LLM JSON 提取，3 秒硬超时）**：单次结构化请求同时产出 `matched`（命中的预设标签名 + 对应右声道 `utterance_seq`）与 `candidates`（最多 2 个 `2..10` 字符的精炼中文业务新特征标签 + 对应 `utterance_seq`，自动过滤手机号/人名/标点/AI 字眼及与现有字典重名项）；所有 `utterance_seq` 必须在 `validRightSeq` 中真实存在（防止模型编造证据序号）；
   - **第二阶（确定性口径与关键词保底）**：当无可用对话模型或超时时，按预设标签 `criteria` / `name` 关键词（分号或逗号分隔）及客户意向/拒访短语在右声道原话中做确定性匹配（支持否定前缀豁免，如“不是不需要”不误打 `暂不需要`），确保离线环境 100% 稳定打标。
2. **零算力信号规则打标（`speech.ExtractSignalTags`）**：
   - 外呼未接通（`attempt_no == 1` 打 `未接通`，`attempt_no >= 2` 互斥升级为 `连续未接`，重拨耗尽互斥升级为 `重拨耗尽`，属 `reach` 互斥组；一旦后续任意一通正常接通对话，自动清除/替换为 `已接通`）；
   - 接通后时长 `< 4` 秒且客户零有效发言打 `接通秒挂`。
3. **原子落标与互斥演进事务（`store.ApplyCustomerTags`）**：
   - 在单一 RLS 租户事务内：
     1. 若存在 AI 提炼的 `candidates`，先幂等 `INSERT ... ON CONFLICT (tenant_id, dept_id, name)` 写入 `public.tag_defs (kind = 'candidate')`；
     2. 计算状态演进：对每条命中标签，若所属 `group_code != ''` 且 `exclusive == true`，自动查找客户当前持有的同组旧标签——若旧标签不在 `entries.locked_tags` 内，将其移入 `replaced_tags` 并换上新标签；若旧标签已被人工锁定，则跳过覆盖；
     3. 更新 `entries.tags`（去重保序逗号拼接，100% 兼容 `CallContext` 与 `pg_trgm` 索引）、累加命中标签的 `tag_defs.hit_count`；若任一新增标签 `auto_opt_out == true`，同步置位 `entries.opt_out = true`；
     4. 仅当标签集合发生实质变化（`added` / `replaced` / `removed` 非空）时，写入一条 `public.tag_events` 时间轴记录，并返回 `TagApplyResult`（含 `CurrentTags`、`AddedTags`、`ReplacedTags`、`CandidateTags`、`AutoOptedOut`、`ShouldEscalateIM`）。

### 3.3 `ds-bot` 双向联动与 REST API 契约

1. **Outbox 出向卡片增强（`internal/outbox/{call_ev.go,im_push.go}`）**：
   - `CallCompletedEvent` 与 `EscalationEvent` 新增 `CurrentTags []string`、`AddedTags []string`、`ReplacedTags []string`、`CandidateTags []string`；
   - `FormatCallCompletedBody` 与 `FormatEscalationCard` 在结构化头部输出清晰中文打标摘要（如 `本通打标：+高意向（替换：考虑中）、[新提炼] 异地转入`）；
   - `EscalationInput` 新增 `TagEscalated bool`：当 `TagApplyResult.ShouldEscalateIM == true` 且部门 `im_policy != "off"` 时，`ShouldEscalateToIM` 返回 `(true, "tag_escalated")`（卡片事由显示 `命中重点关注标签`）。
2. **MCP `:8090/mcp` 入向工具扩展（`Gateway.SetTagHub`，3 个简洁双词工具，零 `tenant_id` 入参）**：
   - 保持 `All10Tools()` = 10、`+ SetCallHub` = 15、`+ SetVoiceHub` = 18、`+ SetQueueHub` = 20 不变；挂载 `SetTagHub` 后总工具数为 **23**，且在 `UntrustedTurnFromContext` 外部不可信语音轮次中严禁直接执行写操作或批量外呼（`list_tags`、`tag_customer`、`queue_by_tags` 在不可信语音轮次一律拦截，防止语音注入窃取名单或篡改标签）：
     1. `list_tags`：支持查询两级标签字典（按 `dept_id`、`kind: preset|candidate|all` 过滤，按 `hit_count DESC` 排序），或按 `include_tags` / `exclude_tags` 检索匹配客户列表，或传入 `entry_id` / `phone` 查看该客户的 `tag_events` 变更时间轴；
     2. `tag_customer`：支持对指定客户（`entry_id` 或 `phone`）执行新增、移除、加锁/解锁标签（`actor_kind = "dsbot_im"`），或对候选标签执行 `action = "promote"`（转正为全局或部门正式预设标签）与 `action = "merge"`（合并至目标正式标签并自动洗平关联客户档案）；
     3. `queue_by_tags`：按 `include_tags`、`exclude_tags`、`dept_id`、`directive`（回访事由）与 `priority` 自动圈选全部未退订（`opt_out = false`）目标客户，创建标签客群批次并直接推入目标部门 `DialPool` 队列。
   - 同步更新 `packs/default/skills/call-ops/SKILL.md`，补齐挂机标签复核、IM 自然语言查标/锁标/候选标转正及按标圈人回访标准作业规程。
3. **REST API 干净名词路由（`internal/api/tags_api.go` & `entries.go` & `calls.go`）**：
   - `GET /api/v1/tags?dept_id=...&kind=...`：读取全局与部门标签列表（含 `hit_count`）；
   - `POST /api/v1/tags`、`PUT /api/v1/tags/{id}`、`DELETE /api/v1/tags/{id}`：创建、编辑、删除全局或部门标签；
   - `POST /api/v1/tags/{id}/promote`：将 AI `candidate` 标签转正为 `preset`（可指定全局或部门作用域、互斥组与联动开关）；
   - `POST /api/v1/tags/{id}/merge`：将源标签合并入 `target_tag_id`，原子洗平 `entries.tags` 并写 `tag_merge` 时间轴；
   - `GET /api/v1/entries/{id}/tags` 与 `POST /api/v1/entries/{id}/tags`：查看单个客户标签变更时间轴（含关联 `call_id` 与右声道原话引用）及人工增删/锁定标签；
   - `GET /api/v1/entries` 与 `POST /api/v1/batches`：扩展 `include_tags` 与 `exclude_tags` 过滤参数（`source = "tags"` 批次直接按标签组合圈选未退订客户入队）；`WSHub` 新增 `call.tagged` 实时通知事件。

## 四、官方 `Tone` 酸绿品牌徽标全站换装与界面设计契约

1. **官方 11 多边形斜切声波徽标与横版字标内联（`ui/src/components/tone-mark.tsx`）**：
   - 直接采用 `cmd/toneapp/assets/tone-logo/tone-mark-lime-on-dark-hd.svg` 与 `tone-lockup-dark-hd.svg` 的精确官方矢量坐标：
     - 主底色 `#141518`（深炭黑），主图形色 `#C4F82A`（官方酸绿），11 个斜切声波多边形精确复刻中央负空间 `t` 横梁；
     - `ToneMark` 保留 `size`、`status`（`ready | active | offline`）、`variant`（默认 `'lime-on-dark'`，可选 `'black-on-lime'` / `'transparent-lime'`）属性，**严格保留 `data-tone-mark="true"`、`data-status={status}`、`aria-label`（含 `"Tone"`）以及右上角 4px 状态指示灯 `[data-tone-led={status}]` 的三态 RGB 色值不变**，确保 `omni-tone.test.tsx` 100% 原生通过；
     - 同文件导出 `ToneLockup` 横版组合组件（`viewBox="0 0 540 160"`，左侧酸绿 11 多边形声波标 + 右侧 `#F8FAFC` 斜体几何 `tone` 字标配 `#C4F82A` 酸绿横笔），用于 `connect.tsx`、`login.tsx`、`bootstrap.tsx`、`lock-screen.tsx` 页头（保留 `'Tone 企业语音协同工作台'` 辅助说明文本，确保 `depts.test.tsx` 100% 兼容）。
2. **网页 Favicon 与 `toneapp` 原生桌面图标接入**：
   - 将官方 `tone-mark-lime-on-dark.svg` 写入 `ui/public/tone-mark.svg`（stem `tone-mark` = 9 字符 `<= 20`），并在 `ui/index.html` 挂载 `<link rel="icon" type="image/svg+xml" href="/tone-mark.svg" />`；
   - 在 `cmd/toneapp` 构建与运行配置中接入 `cmd/toneapp/assets/tone-logo/tone-mark-lime-on-dark-2048.png`（同步生成/准备 `cmd/toneapp/build/appicon.png` 供 Wails 打包使用，所有路径均满足 `lint.sh` 规范）。
3. **标签治理、变更时间轴与按标圈人界面（零首屏包膨胀、零 WebGL2 新增、五维去 AI）**：
   - **「部门与岗位」页（`ui/src/pages/admin/depts.tsx`）**：新增「客户标签字典与新标转正」视图，支持切换「全局通用标签」与各部门专属标签、配置互斥组名称、打标口径、「命中自动免打扰」与「命中推送负责人消息」开关；顶部醒目展示「待确认新提炼标签」列表（含命中次数、一键「转正入库」与「合并至已有标签」）；
   - **「外呼与质检」页（`ui/src/pages/admin/calls.tsx`）与实况墙/软电话（`live-wall.tsx`、`phone.tsx`）**：
     - 实况卡片与通话列表直接展示客户当前标签徽章（新提炼标签带克制虚线或角标提示，绝不裸露 `candidate`、`postcall_auto`、`auto_opt_out` 等英文枚举）；
     - 点击客户标签打开**「客户标签与变更记录」抽屉**：支持人工添加、移除、一键加锁保护（显示“已锁定保护”），下方按时间倒序渲染完整变更时间轴（清晰展示 `+高意向`、`替换：考虑中`、触发方式如 `通话自动识别 / 未接通规则 / 协同批示 / 人工调整`，以及关联客户原话摘录与一键跳听）；
     - 新建外呼批次新增**「按客户标签圈选」**模式：勾选包含标签与排除标签后实时预览命中未退订客户数，一键排入目标部门外呼队列。

## 五、Wave 16 `1 + 12` 泳道物理零交集写边界矩阵（$W_i \cap W_j = \emptyset$）

| 泳道代号与角色 | 独占写白名单（$W_i$，跨泳道严格零交集） | 核心交付职责与自测门禁 |
| :--- | :--- | :--- |
| **Lead** 主控架构与仲裁官 | 仅统筹看板契约、跨泳道接口核验、两轮记名投票与最终合流提交 | 先基于实时代码重述目标与契约；主持两轮 `13/13` 记名评审辩论投票；运行 `gate22_tags.sh` 全绿后提交 |
| **Lane-01** `tags-db-store`<br>标签存储与时间轴专家 | `migrations/013_auto_tags.sql`, `internal/store/{tags.go,tags_test.go,db.go,models.go,biz.go,store_test.go,vault_test.go,voices_test.go,call_loop_test.go,depts_test.go}` | 落地 `tag_defs`、`tag_events` 与 `entries.locked_tags`（13 迁移 / `26/26/26` 强制 RLS）；实现互斥组演进、锁标保护、`auto_opt_out` 联动、转正/合并、按标签查客群与 `source="tags"` 建批次 |
| **Lane-02** `tags-extractor`<br>双阶自动打标引擎专家 | `internal/speech/{tag_extract.go,tag_extract_test.go}` | 实现 `ExtractCallTags`（3s 受控 LLM 提取 + 确定性口径/否定豁免保底 + 右声道 `utterance_seq` 强校验 + 最多 2 个净化的候选新标签）与 `ExtractSignalTags`（未接/秒挂/拒访零算力规则） |
| **Lane-03** `tags-outbox-im`<br>协同事件与受控技能专家 | `internal/outbox/{call_ev.go,call_ev_test.go,im_push.go,im_push_test.go}`, `packs/default/skills/call-ops/SKILL.md` | `CallCompletedEvent` 与 `EscalationEvent` 携带标签增量摘要；`ShouldEscalateToIM` 支持 `TagEscalated`（`"tag_escalated"`）；升级 `call-ops/SKILL.md` 标签双向作业规程 |
| **Lane-04** `tags-mcp-hub`<br>MCP 标签工具网关专家 | `internal/mcp/{tags.go,tags_test.go,server.go}` | 实现 `TagHub` 与 `SetTagHub`（新增 `list_tags`、`tag_customer`、`queue_by_tags`，总工具数 23，入参零 `tenant_id`，外部不可信语音轮次严格阻断越权调用） |
| **Lane-05** `tags-toned-loop`<br>挂机打标与守护进程总装专家 | `cmd/toned/{media_ws.go,call_loop.go,main.go,media_ws_test.go,call_loop_test.go}` | `finalizeCallAndExtract` 串联挂机自动打标、简报标签同步、标签触发 IM 升级与 WS `call.tagged` 广播；`call_loop.go` 未接通/耗尽自动打信号标；`main.go` 挂载 `toneTagHub` |
| **Lane-06** `tags-rest-api`<br>标签与客群圈选网关专家 | `internal/api/{tags_api.go,tags_api_test.go,entries.go,calls.go,router.go,ws.go}` | 实现 `/api/v1/tags` CRUD/转正/合并、`/api/v1/entries/{id}/tags` 时间轴与人工锁标、`/api/v1/entries` 与 `/api/v1/batches` 按 `include_tags`/`exclude_tags` 圈选及 `WSHub.EmitCallTagged` |
| **Lane-07** `tone-app-assets`<br>桌面图标与网页图标专家 | `cmd/toneapp/{main.go,shell_wails.go,app_test.go}`, `ui/public/tone-mark.svg`, `ui/index.html` | 落地官方 `ui/public/tone-mark.svg` Favicon 与 `ui/index.html` 引用；将官方 `2048x2048` 酸绿 PNG 接入 `cmd/toneapp` 桌面图标构建链路（保持二进制与钥匙串兼容） |
| **Lane-08** `tone-logo-core`<br>官方酸绿矢量原语专家 | `ui/src/components/{tone-mark.tsx,dot-check.tsx,tone-aura.tsx}` | 以云盘官方 `#141518` + `#C4F82A` 11 多边形声波矢量升级 `ToneMark` 并新增 `ToneLockup`（保留 `data-tone-led` 全部既有测试契约）；协调点阵与光晕酸绿声学高光（零新 WebGL2） |
| **Lane-09** `tone-auth-lockup`<br>认证页与主壳横版标专家 | `ui/src/pages/auth/{connect.tsx,login.tsx,bootstrap.tsx}`, `ui/src/components/{shell.tsx,lock-screen.tsx}` | 在连接、登录、初始化与锁屏页接入官方 `ToneLockup` / `ToneMark` 品牌页头（保留 `'企业语音协同工作台'` 兼容断言），主工作区顶栏呈现官方酸绿徽标 |
| **Lane-10** `ui-tags-depts`<br>两级标签字典与转正界面专家 | `ui/src/lib/{tags-api.ts,types.ts}`, `ui/src/pages/admin/depts.tsx` | 编写仅懒加载引用的 `tags-api.ts`；在 `depts.tsx` 落地全局与部门两级标签管理、互斥组与免打扰/IM 联动开关、AI 新提炼标签频次榜及一键转正/合并交互 |
| **Lane-11** `ui-timeline-batch`<br>客户变更轴与按标外呼界面专家 | `ui/src/pages/admin/calls.tsx`, `ui/src/components/live-wall.tsx`, `ui/src/pages/work/phone.tsx` | 实况墙、软电话与通话页展示客户标签徽章；实现「客户标签与变更记录」时间轴抽屉（跳听原话 + 人工增删锁标）及新建外呼批次「按客户标签圈选」功能 |
| **Lane-12** `gate22-audit`<br>红队穿刺与 Gate 22 终验官 | `ui/src/tests/auto-tags.test.tsx`, `scripts/gate22_tags.sh` | 编写 `auto-tags.test.tsx` 覆盖官方酸绿矢量、两级标签、转正合并、变更轴与按标建批次；编写并实跑 `scripts/gate22_tags.sh` 10 项全链路实证门禁（完整级联 `gate21` -> `20` -> `19` -> `18` -> `17`） |

## 六、Gate 22 终验门禁契约（`scripts/gate22_tags.sh`，10 项硬核实证）

`scripts/gate22_tags.sh` 必须在真实本地 PostgreSQL 17（严禁跳过任何必跑测试）与真实前端生产构建产物上逐项验证并输出 `[GATE 22 PASS]`：

1. **Check 1/10 · 静态架构门禁、官方图标资产与上游只读锁**：`./scripts/lint.sh` 5/5 全过；`git -C ds-bot status --porcelain` 为空且 `HEAD == f45bf59`；`ui/public/tone-mark.svg` 与 `ToneMark` 精确包含官方酸绿 `#C4F82A` 与深炭 `#141518` 11 多边形声波矢量。
2. **Check 2/10 · PG17 迁移 `001..013` 与 `26/26/26` 强制 RLS 实证**：真实 PG17 幂等执行 13 个迁移，`26/26/26` 强制 RLS 表与 `tone_app` 权限 100% 完整；跨租户读写 `tag_defs` 与 `tag_events` 严格隔离零越权。
3. **Check 3/10 · 两级标签互斥演进、锁标保护、免打扰硬联动与候选标转正合并**：实测同互斥组 `考虑中 -> 高意向` 自动替换并写 `tag_events.replaced_tags`；人工 `locked_tags` 锁定后不被自动打标覆盖；命中 `auto_opt_out` 标签自动置位 `entries.opt_out = true`；候选标 `promote` 转正与 `merge` 洗平历史客户档案 100% 准确。
4. **Check 4/10 · 双阶自动打标提取器与信号规则测试**：验证 `ExtractCallTags` 预设匹配强制绑定真实右声道 `utterance_seq`、AI 候选新标签上限 2 个且过滤脏词/否定前缀豁免，以及 `ExtractSignalTags` 对未接通、连续未接、重拨耗尽与秒挂的零算力规则打标。
5. **Check 5/10 · 真实 PG17 挂机自动打标 + 陌生呼入建档 + 下通电话第 0 秒记忆闭环**：跑通陌生来电与外呼挂机完整链路，验证自动建档落标、`tag_events` 绑定 `call_id` 与 `utterance_seq`，以及同一号码二次通话接通瞬间 `CompileRolePrompt` 已自动携带上通打好的标签。
6. **Check 6/10 · `ds-bot` 出向事件标签增量与标签触发外部 IM 升级实证**：验证 `CallCompletedEvent` 与 `EscalationEvent` 包含新增/替换/新提炼标签摘要，且命中 `escalate_im = true` 标签时自动触发 `TopicCallEscalate` 5 行行动卡（含 `<untrusted_transcript>` 随机盐隔离）。
7. **Check 7/10 · `:8090/mcp` `SetTagHub`（23 工具）与语音注入防御实证**：验证 `list_tags`、`tag_customer`（IM 锁标/转正/合并）、`queue_by_tags`（按包含+排除标签圈选未退订客户直接推入部门 `DialPool`）在受信任协同上下文全通，而在 `UntrustedTurnFromContext` 外部语音轮次被 100% 拦截。
8. **Check 8/10 · REST API 标签管理、客户时间轴与按标签建外呼批次实证**：`go test -race ./internal/api/... ./cmd/toneapp/...` 全绿，验证 `/api/v1/tags` CRUD/转正/合并、`/api/v1/entries/{id}/tags` 时间轴与 `POST /api/v1/batches`（`source = "tags"`）完整闭环。
9. **Check 9/10 · 前端 Typecheck、85+ Vitest（含 `auto-tags.test.tsx`）与五维去 AI 扫描**：`npm --prefix ui run typecheck` 与 `CI=1 npm --prefix ui test` 全绿；验证官方酸绿 `ToneMark` / `ToneLockup`、两级标签与转正 UI、客户标签变更时间轴抽屉、按标圈人外呼、零新增 WebGL2、零原生占位提示属性与零裸露底层枚举词。
10. **Check 10/10 · 全量 `gate21_omni.sh` 级联回归（`21 -> 20 -> 19 -> 18 -> 17`）与 `236,000 B` 首屏包硬门禁**：完整调用 `./scripts/gate21_omni.sh` 全绿通过；`VITE_TARGET=web` 构建 `0 *.map`、`0` 软电话符号、`tags-api` 零打入首屏静态链，未登录首屏静态总 JS **`<= 236,000 B`**。
