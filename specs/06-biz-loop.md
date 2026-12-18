# 06-biz-loop：双态总控与子后台穿透、AI 双向对话全落库、自包含知识库及业务防孤岛契约（Wave 8）

> **所属总纲**：根目录 `SPEC.md` · `GEMINI.md` · `specs/00-index.md`  
> **适用基线**：`main @ 3ca38b7`（Wave 0 ～ Wave 7.1 已闭环，20 张 RLS 表 + `tone_parts.schema_migrations`）  
> **核心目标**：在不破坏任何既有安全、声学、防逆向与离线气隙门禁的前提下，彻底打通 **「云端 SaaS + 内网单机构 + 内网多分支集团」双层后台治理**、**AI 呼入与外呼双向对话 100% 落库**、**零外部依赖知识库上传切片自训练** 以及 **统计大盘 -> 客户档案 -> 右声道证据线索 -> 多轮跟进时间轴 -> 到点提醒 -> 协同群联动** 的商业级无孤岛闭环。

## 一、三种部署形态下的「总后台 + 子后台」统一治理模型

同一套二进制与前端构建产物（`EDITION=cloud | onprem`）无缝覆盖公有云多租户运营、内网单体机构私有化、以及内网多分支集团（如总部信息中心统管多个独立院区或下属分部）三种真实交付场景：

| 部署形态 | 运行参数与网络特征 | 总后台（`ops` 租户 `super_admin`）职责 | 组织子后台（业务租户 `org_admin` / `supervisor`）职责 |
| :--- | :--- | :--- | :--- |
| **1. 公有云多租户 SaaS** | `EDITION=cloud`（公网 TLS 接入，多企业共池隔离） | **平台运营总控台**：企业开户、微元余额充值与预冻结账本、公网 SIP 中继与 DID 号池分配、外呼表单合规双审签发 `review_sig`、**按组织穿透查看组织资源与业务运营数据**。 | **签约企业专属子后台**：与他方物理级 RLS 隔离；隐藏平台底层 SIP 网关密钥，直接使用分配的 DID 号码配置本企业成员、终端、AI 人设与开场白、上传训练知识库、配置线索表单、查看统计与导出线索，可签发 4 小时排障授权码。 |
| **2. 内网私有化单机构** | `EDITION=onprem`（物理气隙断网或局域专网，默认单租户 `local`） | **默认无需启用**（单机构即主人，`toned bootstrap` 直接激活 `local` 机构的 `org_admin`，界面零冗余计费菜单；同时保留 `127.0.0.1:8081` 应急运维网关）。 | **本机构全权主管理后台**：在子后台全部业务能力之上，**自动解锁内网基础设施控制权**——直连单位内网 IP-PBX / SIP 交换机、热导入离线 `.lic` 授权文件、管理 VDI 瘦终端池（`vdi_pool.seal`）、只读直连本地 `$DSH_HOME` / `Strata` 内网大模型与本地语音级联，语音与知识库 100% 不出内网。 |
| **3. 内网私有化多分支集团** | `EDITION=onprem`（同一专网内含集团总部 + 多个独立分部，通过 `toned init-ops` 启用内网 `ops` 总管） | **专网集团信息中心总后台**：解除原 `handleCloudOpsSubroute` 仅限 `cloud` 的限制；**自动隐藏商业余额充值入口**，改为按集团总 `.lic` 授权池统管并开设下属分支机构租户、分配内网号段与并发配额，并**按分支机构下钻巡检各分部的组织终端状态与业务通话线索统计**。 | **各分支机构独立子后台**：各分部拥有独立 `tenant_id`、独立 `org_admin`、独立知识库与话术、独立坐席与协同群，在同一套内网 PostgreSQL 内受 `ENABLE + FORCE RLS` 强制隔离，分部之间互不可见。 |

### 内网专网环境（`EDITION=onprem`）四项强制适配保障
1. **100% 离线气隙自包含**：知识库文档切片与检索全部由内网 PostgreSQL 原生索引（`tsvector` + `pg_trgm` + 短词 `ILIKE`）完成，**严禁依赖任何公网向量 API 或外部 CDN 静态资源**；实时通话走本地 `CascadeDriver`（本地 ASR -> 本地混合知识库 + `$DSH_HOME` 模型 -> 本地 TTS），零 `LLM_*` 环境变量冲突。
2. **内网自签 HTTPS 与非安全上下文引导**：内网浏览器管理入口统一走 `deploy/onprem/nginx.conf` 的 `:8443` TLS 1.3（`window.isSecureContext === true`，原生 `crypto.subtle` P-256 PoP 正常可用）；若内网管理员误通过明文 `http://<内网IP>:8080` 打开浏览器导致 `crypto.subtle` 被浏览器屏蔽，前端连接页必须显式检测并提示跳转 `https://<内网IP>:8443` 或使用 `toneapp` 原生桌面客户端（桌面端由 Go 原生层完成 P-256 PoP 签名与 `endpoint.json` 自签 CA 指纹固定，不受浏览器限制）。
3. **桌面端与 Web 端双后台互通**：既支持浏览器访问 `/ops/*` 与 `/admin/*`，也允许 `toneapp` 桌面端在 `super_admin` 或 `org_admin` 登录时直接渲染对应的 `/ops/*` 总后台与 `/admin/*` 子后台（`App.tsx` 不再将桌面端的 `/ops/*` 强制跳回 `/admin/users`，仅保留「话务工作台 `/workspace/phone` 仅桌面端可用」的硬约束）。
4. **行业词物理隔离交付**：核心代码与通用 UI 严守行业无关红线；针对特定行业专网客户的专属角色提示词、高危红线词、采集表单与分类标签，全部通过 `packs/<name>/`（或离线加密 `.tonepack`）及子后台动态配置注入。

## 二、数据库增量契约（`migrations/005_biz_loop.sql`，20 表升级至 22 表）

严禁改动只读锁定的 `migrations/001_init.sql` 与 `migrations/embed.go`。所有结构演进统一写入 `migrations/005_biz_loop.sql`（文件名去扩展名 12 字符 `<= 20`），同步更新 `internal/store/db.go`（`EnsureAppRole` 授权表清单）与 `GEMINI.md` 第 4 章（固定 22 张 RLS 业务表）：

1. **存量业务表无损列扩展（`ALTER TABLE ... ADD COLUMN IF NOT EXISTS`）**：
   - `public.speech_cfg`：
     - `voice_id TEXT NOT NULL DEFAULT ''`
     - `system_prompt TEXT NOT NULL DEFAULT ''`
     - `greeting TEXT NOT NULL DEFAULT ''`
     - `soothing_text TEXT NOT NULL DEFAULT ''`
     - `objective TEXT NOT NULL DEFAULT ''`
     - `strict_cascade BOOLEAN NOT NULL DEFAULT false`
   - `public.routes`：
     - `system_prompt TEXT NOT NULL DEFAULT ''`
     - `soothing_text TEXT NOT NULL DEFAULT ''`
     - `auto_extract BOOLEAN NOT NULL DEFAULT true`
   - `public.calls`（自动级联至 `tone_parts` 月度分区与默认分区）：
     - `ext_call_id TEXT NOT NULL DEFAULT ''`
     - `batch_id TEXT NOT NULL DEFAULT ''`
     - `resolution TEXT NOT NULL DEFAULT 'ai_auto'`（取值：`ai_auto`、`human_takeover`、`guard_intercepted`、`unanswered`、`failed`）
     - `guard_hits INT NOT NULL DEFAULT 0`
     - `ai_turns INT NOT NULL DEFAULT 0`
     - `cust_turns INT NOT NULL DEFAULT 0`
     - `summary TEXT NOT NULL DEFAULT ''`
     - 索引：`idx_calls_tenant_ext_id ON public.calls (tenant_id, ext_call_id)`、`idx_calls_tenant_batch ON public.calls (tenant_id, batch_id)`
   - `public.utterances`（自动级联至共址分区）：
     - `kind TEXT NOT NULL DEFAULT 'speech'`（取值：`greeting`、`speech`、`barge_truncated`、`soothing`、`tool_reply`、`guard_cutoff`）
   - `public.records`：
     - `status TEXT NOT NULL DEFAULT 'new'`（取值：`new`、`contacted`、`qualified`、`converted`、`invalid`）
     - `intent TEXT NOT NULL DEFAULT 'medium'`（取值：`high`、`medium`、`low`、`rejected`）
     - `updated_at TIMESTAMPTZ NOT NULL DEFAULT NOW()`
   - `public.briefs`：
     - `record_id TEXT NOT NULL DEFAULT ''`
     - `status TEXT NOT NULL DEFAULT 'open'`（取值：`open`、`in_progress`、`scheduled`、`resolved`、`closed`）
     - `outcome_tag TEXT NOT NULL DEFAULT ''`
     - `latest_note TEXT NOT NULL DEFAULT ''`
     - `notes_log JSONB NOT NULL DEFAULT '[]'::jsonb`（追加式多轮跟进时间轴数组，禁止覆盖历史跟进记录）
     - `remind_at TIMESTAMPTZ`
     - `remind_fired_at TIMESTAMPTZ`
     - `auto_callback BOOLEAN NOT NULL DEFAULT false`
     - `updated_at TIMESTAMPTZ NOT NULL DEFAULT NOW()`
     - 索引：`idx_briefs_tenant_sched ON public.briefs (tenant_id, status, remind_at)`

2. **新增 2 张自包含知识库 RLS 表（与客户通讯录表 `public.entries` 物理分离）**：
   - `public.kb_docs`：
     - 字段：`tenant_id TEXT NOT NULL DEFAULT 'local'`、`id TEXT NOT NULL DEFAULT ('kbd_' || public.tone_id7())`、`title TEXT NOT NULL`、`kind TEXT NOT NULL DEFAULT 'markdown'`（`markdown`、`txt`、`csv`、`faq`）、`raw_text TEXT NOT NULL DEFAULT ''`、`chunk_cfg JSONB NOT NULL DEFAULT '{}'::jsonb`、`chunk_cnt INT NOT NULL DEFAULT 0`、`idx_state TEXT NOT NULL DEFAULT 'ready'`、`created_at TIMESTAMPTZ NOT NULL DEFAULT NOW()`、`updated_at TIMESTAMPTZ NOT NULL DEFAULT NOW()`，主键 `(tenant_id, id)`。
   - `public.kb_chunks`：
     - 字段：`tenant_id TEXT NOT NULL DEFAULT 'local'`、`id TEXT NOT NULL DEFAULT ('kbc_' || public.tone_id7())`、`doc_id TEXT NOT NULL`、`seq INT NOT NULL`、`heading TEXT NOT NULL DEFAULT ''`、`faq_q TEXT NOT NULL DEFAULT ''`、`content TEXT NOT NULL`、`fts tsvector`、`created_at TIMESTAMPTZ NOT NULL DEFAULT NOW()`，主键 `(tenant_id, id)`，外键 `(tenant_id, doc_id) REFERENCES public.kb_docs(tenant_id, id) ON DELETE CASCADE`。
     - 索引：`GIN (fts)` 与 `GIN ((heading || ' ' || faq_q || ' ' || content) gin_trgm_ops)`。
   - 两张新表均须执行 `ENABLE ROW LEVEL SECURITY`、`FORCE ROW LEVEL SECURITY`、绑定 `tenant_id = current_setting('app.tenant_id', true)` 策略、`OWNER TO tone_migrator`，并向 `tone_app` 与 `tone_sys` 授予 `SELECT, INSERT, UPDATE, DELETE`。

3. **新增 2 个 `tone_sys` 受控 `SECURITY DEFINER` 只读窄函数**：
   - `tone_sys.sys_ops_list_tenants()`：在 `BYPASSRLS` 的 `tone_sys` 属主下返回全部租户的基础档案与实时业务汇总计数（成员数、活跃设备数、路由数、知识库文档与切片数、总呼入数、总外呼数、今日通话数、已接通数、线索 `records` 数、待处理与待回访 `briefs` 数），供 `super_admin` 总后台大盘渲染。
   - `tone_sys.sys_due_brief_tenants(p_now TIMESTAMPTZ)`：仅返回当前存在到期未触发提醒（`status = 'scheduled' AND remind_at <= p_now AND remind_fired_at IS NULL`）的 `DISTINCT tenant_id`，随后由 Go 巡检协程逐个进入 `store.WithTx(ctx, tid, ...)` 消费。

## 三、AI 通话全生命周期与双向对话 100% 落库契约

在 `cmd/toned/media_ws.go` 及配套存储层消除“仅推瞬时 WebSocket 与内存 `warmMemory`、不落 PostgreSQL”的断头路：

1. **UUIDv7 分区主键与外部会话 ID 双轨映射**：
   - 若来电或外呼传入的 `call_id` 已是合法 36 位小写 UUIDv7，直接作为 `calls.id`；若为 FreeSWITCH UUIDv4 或任意自定义字符串，则自动生成 `tone_id7()` 作为 `calls.id`，并将原始传入标识存入 `calls.ext_call_id`（详情、流试听、存证验真接口均兼容按 `id` 或 `ext_call_id` 检索）。
   - 建单前在租户事务内核验 `route_id`、`trunk_id`、`entry_id` 是否存在（对呼入未知主叫号码，自动按规范化号码匹配或创建 `public.entries` 客户档案并回填 `entry_id`；不存在的外键列一律置 SQL `NULL`，杜绝复合外键异常导致丢单）。
2. **单通话独立异步落库队列（零阻塞媒体流 + 挂机排空）**：
   - 每通会话维护原子序号计数器与容量 128 的缓冲队列 `persistCh`，由独立写库协程顺序落入 `public.utterances`：
     - **开场白（`channel=0, kind='greeting'`）**：会话就绪后自动读取路由或租户 `speech_cfg` 的 `greeting`，触发首轮合成或实时会话首句播报，同时写入 `utterances`（`seq=1`）与 `warmMemory`；
     - **客户语音识别（`channel=1, kind='speech'`）**：每轮 `Final` 转写携带相对通话起点的真实 `start_ms`、`end_ms` 落库；
     - **AI 回复全集（`channel=0`）**：涵盖正常完整回复（`kind='speech'`）、客户打断时按 `PlayedAudioMS / QueuedTurnMS` 比例裁剪后的实际已播文本（`kind='barge_truncated', interrupted=true`）、后台任务等待安抚语（`kind='soothing'`）、`TaskRelay` 回收 MCP 或 `ds-bot` 结果后的插播回复（`kind='tool_reply'`）、以及命中红线强切前的截断记录（`kind='guard_cutoff'`）。
   - **挂机防取消排空**：会话退出时必须使用 `context.WithoutCancel`（10 秒超时上限）先等待 `persistCh` 完全排空，再把 `wavWriter.Finalize()` 生成的 `wav_path`、`duration_sec`、`seal_hash`、`seal_manifest`、`resolution`、`ai_turns`、`cust_turns`、`guard_hits` 与自动通话摘要 `summary` 更新回 `public.calls`。
3. **挂机自动线索提取与 `check_record_evidence()` 三层安全门**：
   - 第一层：仅当 `public.utterances` 中已落库至少 1 条 `channel=1` 客户语句且路由绑定了 `schema_id`（`auto_extract=true`）时才运行提取；若无客户有效发言，仅更新 `calls` 状态（必要时建未接通/无声跟进单），绝不写 `records`。
   - 第二层：提取出的结构化字段证据在进入数据库前必须经 Go 侧白名单校验（或子串重叠对齐），确保每个 `evidence` 元素的整型 `utterance_seq` 100% 指向本通电话已提交的 `channel=1` 语句；若无有效右声道锚点则放弃写 `records`。
   - 第三层：`FinalizeCall`、`SaveBrief`、`SaveRecord` 采用独立事务隔离提交，确保任意提取校验未通过时绝不回滚通话主记录与跟进简报。

## 四、Web 会话 PoP 登录与「总后台 <-> 租户子后台」穿透契约

1. **零退化 Web 浏览器会话 PoP（`client_mode: "web_session"`）**：
   - `POST /api/v1/auth/login` 新增可选字段 `client_mode`：缺省或 `"desktop"` 时 100% 维持既有物理终端/VDI 准入校验（未入池设备照常返回 `202 device_enrollment_required`，确保既有安全单测零破坏）。
   - 当 `client_mode == "web_session"` 时：仅放行 `super_admin`、`org_admin`、`auditor` 三类管理与审计角色（`agent` 与 `supervisor` 仍强制返回 `403 desktop_client_required`）；前端 `ui/src/lib/bridge.ts` 使用浏览器原生 `crypto.subtle` 生成不可导出的 ECDSA P-256 会话密钥对（含 64 字节 IEEE P1363 至 ASN.1 DER 签名编码转换），在登录时完成挑战签名并在服务端绑定短期 Web 会话公钥（8 小时有效期），在 JS 内存闭包持有 `accessToken` 并为后续全部 REST 与 WebSocket 请求自动附加 `Authorization: Bearer` 与 `X-Tone-PoP`。
   - 新增 `./bin/toned init-ops --user <login> --password <pwd> [--dsn <dsn>]` CLI 子命令：支持云端与专网多分支集团幂等初始化 `tenant_id = 'ops'` 的 `super_admin` 总管账号。
2. **总后台（`/ops/tenants`）多组织列表与单组织双维下钻**：
   - `GET /api/v1/ops/tenants`：返回全量租户档案及实时聚合指标数组；`POST /api/v1/ops/tenants`：原子开通新组织、初始 `org_admin`、默认 `speech_cfg` 并异步建立 `ds-bot` 群；`PATCH /api/v1/ops/tenants/{tid}`：启停状态、配额与等级调整。
   - 穿透接口组 `/api/v1/ops/tenants/{tid}/{overview,stats,calls,records,briefs,users,devices,routes,kb}`：仅限 `super_admin`，在 `store.WithTx(ctx, targetTID, ...)` 内执行查询并向审计表写入跨租户查阅记录；默认展示完整统计大盘、组织配额、知识库规模、AI 回复文本及客户号码中间四位脱敏后的话单与线索跟进状态；当携带目标组织 `org_admin` 签发的 4 小时 `X-Tone-Support-Grant` 时，解锁未脱敏客户字段与原始录音流试听。

## 五、租户话术配置、自包含知识库训练与零孤岛 CRM 联动契约

1. **租户 AI 人设、开场白与安抚话术全链路注入**：
   - 新增 `GET/POST /api/v1/speech-configs`，在 `/admin/speech` 提供系统人设、默认开场白、业务目标、查单安抚语、默认音色及高合规本地级联开关的可视化编辑，并在 `/admin/routes` 支持按号码路由绑定或覆盖开场白、话术、采集表单与知识库。
   - `:18080/v1/voice/dispatch` 与 `cmd/toned/media_ws.go` 在每通电话启动时实时读取该租户与路由对应的 `speech_cfg` + `routes` + 知识库高频规则摘要，动态生成当通 `SystemPrompt`、`VoiceID`、`Greeting` 与 `SoothingText`，对本地级联与云端三大实时语音驱动统一生效。
2. **零外部依赖知识库上传切片与混合检索**：
   - `GET /api/v1/kb/docs`、`POST /api/v1/kb/docs`、`DELETE /api/v1/kb/docs/{id}`、`POST /api/v1/kb/docs/{id}/reindex`：支持直接上传或粘贴 Markdown、TXT、CSV、FAQ 问答对，自动按标题层级与句读滑窗切片（约 360 字/片，64 字重叠；FAQ 保持单问答原子切片）写入 `kb_docs` 与 `kb_chunks`。
   - `POST /api/v1/kb/search` 与进程内检索器：融合 `ts_rank_cd` 全文相关性、`pg_trgm` `word_similarity` 以及针对 `<=3` 字中文短词（如“退费”、“报价”、“排期”）的 `ILIKE` 加权得分（外部 WeKnora 已配置时并行 RRF 合并，未配置时原生 PG `<10ms` 独立工作），同时接入 `/admin/schemas` 知识库训练测试台、`CascadeDriver` 对话前检索注入与 MCP `find_entry` 工具（联合检索通讯录 `entries` 与知识切片 `kb_chunks`）。
3. **统计大盘、跨通话线索导出、多轮跟进时间轴与到期提醒联动**：
   - 路由挂载：同时注册 `/api/v1/calls`（话单筛选分页列表）、`/api/v1/calls/stats`（呼入量、外呼量、接通率、平均时长、AI 独立解决率、转人工率、红线拦截率、线索产出数、按日与按小时趋势序列）、`GET/POST /api/v1/batches`（支持从客户库标签、待回访单或粘贴号码列表创建真实外呼批次并追踪进度）、`GET /api/v1/records` 与 `GET /api/v1/records/export?format=csv|json`（跨通话线索筛选、点线索跳右声道原声证据回放及一键导出）。
   - 跟进与提醒闭环：升级 `POST /api/v1/briefs/{id}/resolve` 并新增 `POST /api/v1/briefs/{id}/followup`，将每次跟进填写的 `note`、`outcome_tag`、`remind_at`、`auto_callback` 追加记入 `notes_log` 时间轴并同步更新关联 `records.status`；后台 15 秒级到期巡检发现 `remind_at <= NOW()` 时，原子标记 `remind_fired_at` 并三路联动：① 向在线坐席与管理员推送 `brief.reminder_due` 强提醒卡片（支持一键直拨、排入 AI 回拨队列、延后 15 分钟）；② 若开启 `auto_callback` 且非静默时段，自动携带历史跟进上下文入队 `call_queue`；③ 通过 `outbox` 推送至租户 `ds-bot` 业务协同群（`grp_general_ops`）。

## 六、发布门禁验收标准（Gate 1 ～ Gate 14）

除既有 Gate 1 ～ Gate 13 零退化外，新增 **Gate 14 端到端全业务闭环实测**：在真实 PG17 + Redis + `ds-bot` + `toned` 下，完整实测「`toned init-ops` 与 Web 会话 PoP 登录总后台开设双组织 -> 子后台配置专属开场白/人设并上传中文 FAQ 文档自动切片命中 -> 跑通实时双向语音通话验证客户原声与 AI 全部回复（含开场白、打断裁剪文本、工具回注）100% 落库 -> 统计大盘计数与自动右声道证据线索提取及 CSV 导出 -> 多轮跟进备注零丢失与 `remind_at` 到点触发 WebSocket 提醒及 `ds-bot` 业务群通知 -> 总后台按组织穿透查看（无授权码脱敏 + 4h 授权码解锁原声）」，且未登录首屏 JS `<= 255,000 B`、`maxWebGL2Canvases <= 8`、`./scripts/lint.sh` 全绿。
