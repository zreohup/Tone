# HANDOFF.md — Vox 单仓双方案工程进度与批次接力手册

> **绑定根目录**：`/Users/onames/Projects/vox`（独立 Go 1.25 仓库，`module vox`，与外部仓库零耦合）
> **内嵌上游只读源码**：`./ds-bot`（`Fei-Craft/DS-Bot v0.4.12`，`prod` 分支 `HEAD f45bf59`，严禁直接修改其源码树）

## 1. Batch 1 已完成交付清单（100% 实测绿灯）

### 1.1 `./ds-bot` 与 `@deepseek-ai/dsh@0.2.2-rc.5` 真源码契约（零臆造）
- **配置根目录解析**：`$DSH_HOME`（Docker 默认 `/data`，CLI 默认 `~/.dsh`；桌面端 `$DS_BOT_HOME` 或 `~/.ds-bot`）。
- **分层模型配置**：`$DSH_HOME/profiles/<profile>/cordis.patch.yml`（`web`、`desktop`、`ds-bot`）叠加顶层 `$DSH_HOME/cordis.patch.yml`（顶层优先级最高），解析 `llm-deepseek`、`llm-deepseek-account`、`llm-pi-ai`、`agent-default-model`、`agent-preset-registry`。
- **密钥与状态存储**：
  - `$DSH_HOME/.credentials.yaml`（兼容 v1 `{ version: 1, refs: { "<KEY_REF>": "<secret>" }, records: {...} }` 与扁平键值结构）及 `$DSH_HOME/.env`（`UPPER_SNAKE(provider)_API_KEY`）。
  - `$DSH_HOME/bot/secrets.json`（`${DSH_SECRET_<NAME>}` 占位解析）。
  - `$DSH_HOME/bot/state.json`：`prefs.defaultBotModel`、`mainBotIds[0] -> bots[id].{appliedModel, model}`、`capabilities.items.<name>`（`kind: "mcp"`, `transport: "streamable-http"`, `url: "http://127.0.0.1:8090/mcp"`, `approved: true`）以及 `bots[id].capabilities` / `bots[id].packs`。
- **本地网关 `127.0.0.1:17830` 精确契约**：
  - 开关与发现：`$DSH_HOME/bot/api-config.json`、`$DSH_HOME/bot/api-endpoint.json`、`$DSH_HOME/bot/api-tokens.json`。
  - 鉴权格式：`Authorization: Bearer dsb_live_<8hexKeyId>_<32byteBase64UrlSecret>`（秘钥本身可含 `_`，解析必须 `SplitN(token, "_", 4)`；Go 客户端禁带 `Origin` 头；落盘存 `sha256` hex、`prefix`、`scopes` 与可选 `targetScope`）。
  - 核心路由：`POST /v1/bots`（`201`）、`POST /v1/groups`（`201`，请求 `members: string[]`，响应 `members: [{id, name}]` + `adminId`）、`POST /v1/groups/:id/messages`（`202`/`200` 返回 `runId`）、`POST /v1/events`（`202`/`200`，`target: {kind: "group", id}`，幂等返回 `ledgerEventId`）。

### 1.2 架构宪法、门禁与包拓扑
- **核心宪法与门禁**：`GEMINI.md`、`.gitignore`、`Makefile`（Go 目标显式限定 `./cmd/... ./internal/...` 避开 `./ds-bot/node_modules`）、`scripts/lint.sh`（五大机械门禁：短词命名与 `<= 20` 字符文件名、核心代码零医疗行业词、`onprem` 零独立 `LLM_*` 配置、非测试代码零桩点/吞错/`time.Sleep`、`./ds-bot` 构建产物遥测与基座品牌词拦截）。
- **固定 13 个 Go 包（`cmd/voxd` + 12 个 `internal/*`）**：
  `cmd/voxd`、`internal/sip`、`internal/audio`、`internal/seal`、`internal/llm`、`internal/speech`、`internal/trunk`、`internal/tenant`、`internal/store`、`internal/kb`、`internal/mcp`、`internal/outbox`、`internal/seed`。
- **固定 15 张 PostgreSQL 17 RLS 表（`migrations/001_init.sql`）**：
  `tenants`、`trunks`、`routes`、`entries`、`resources`、`schedules`、`guards`、`schemas`、`records`、`briefs`、`speech_cfg`、`voices`、`calls`、`utterances`、`outbox`（全表内置 `tenant_id TEXT NOT NULL DEFAULT 'local'`、`ENABLE ROW LEVEL SECURITY` + `FORCE ROW LEVEL SECURITY`、`pg_trgm` GIN 索引、`check_record_evidence()` 右声道内核触发器与默认 `'local'` 租户种子）。
- **固定 10 个 MCP 工具（`:8090/mcp`，官方 `modelcontextprotocol/go-sdk`）**：
  `bind_route`、`put_schema`、`put_guard`、`find_entry`、`get_schedule`、`put_schedule`、`save_record`、`send_sms`、`push_alert`、`queue_calls`。
- **行业包隔离交付**：`packs/default/pack.yaml` 与 `packs/hospital/{pack.yaml,followup.md,alert.md}`。

### 1.3 Batch 1 实测验收基线
已在真实 PostgreSQL 17（`17.12`）实例与 `-race` 竞态检测下 100% 通过：
1. `./scripts/lint.sh` -> `[LINT OK] All 5 architectural gates passed.`
2. `go vet ./cmd/... ./internal/...` -> `exit 0`
3. `make build-onprem build-cloud` -> 双态二进制编译通过
4. `VOX_TEST_PG_DSN=... go test -race -count=1 -v ./cmd/... ./internal/...` -> 13 个包全绿：
   - **多租户 RLS 物理隔离铁测**：非超管 `NOBYPASSRLS` 角色下租户 A 与租户 B 目录及通话 100% 物理不可互见，跨租户伪造写入被 `WITH CHECK` 直接拦截。
   - **`save_record` 右声道证据锁**：引用 `channel=0`（AI 左轨）或伪造 `utterance_seq` 在 Go 层与 PG `check_record_evidence()` 触发器双层拒绝，仅真实 `channel=1`（客户右轨）放行。
   - **`put_schedule` 优先级锁与自动入队**：`source_rank=3` 急停锁死拒绝 `rank=2` 外部同步冲刷，`OPEN -> CLOSED` 同事务原子入队 `outbox` 并支持 `FOR UPDATE SKIP LOCKED` 消费。
   - **双源 LLM 实测**：`EDITION=onprem` 通过 `fsnotify` 零重启热切 `Strata :8000 Qwen4-35B-A3B`；`EDITION=cloud` 走主平台 `/v1` 组织级上下文路由；实时轮次固定注入 `"reasoning_effort": "none"` 与 `"chat_template_kwargs": {"enable_thinking": false}`，主路首字 `>400ms` 自动切备，流式出口跨分片擦除基座自曝词。

## 2. 权威规格接力边界（已由 `SPEC.md` 与 `specs/00..05.md` 正式取代）

> **注意**：原 Batch 2 草案边界及 `docs/ARCHITECTURE.md` 已被根目录 `SPEC.md` 与 `specs/00-index.md` ～ `specs/05-ui-wails.md` 正式取代。后续 Wave 0 ～ Wave 2 全部执行以 `SPEC.md` 为唯一权威契约：
> - **Wave 0（`v0.1-wave0-frozen`）**：冻结 `migrations/002_auth.sql`（PG17 四角色、19 表、共址分区）与 `internal/store/*`、`go.mod`、`scripts/lint.sh`（14 单层包 + `cmd/{voxd,voxapp}` + `./ui`）。
> - **Wave 1（Lane A～E 五泳道物理零交集并行）**：分别按 `specs/02-auth-rea.md`、`specs/03-media-sip.md`、`specs/04-api-dsbot.md`、`specs/05-ui-wails.md` 实现认证/PoP/VDI/计费、实时语音/ONNX/51-bit BCH 水印/选线防封、四端口网关/双向裁剪/MCP 审批、11 屏 Liquid Glass 前端、Wails v2 原生壳与 `dsbot.patch` 容器编排。
> - **Wave 2（总装与 8 项自动化发布门禁终验）**：合流 `cmd/voxd` 与 `.voxpack` 离线打包，完成 `garble -literals -seed` 硬化构建与 `SPEC.md` 第三章 8 大门禁端到端实测。
