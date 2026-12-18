# Tone 架构宪章与工程门禁规范（GEMINI.md）

> 本文档为 Tone 仓库最高工程准则。所有本地编排器与并行子代理在编写或修改任何代码、迁移脚本、前端页面与部署配置前，必须严格遵守本契约，并以 `./scripts/lint.sh` 返回 `0` 作为合并前置门禁。

## 1. 行业无关红线（100% Vertical-Agnostic Core）

- **核心层零行业耦合**：`cmd/**`、`internal/**`、`migrations/**`、`ui/**` 四个核心目录树中，严禁在路径名、标识符、SQL 注释、UI 文案或默认常量中出现以下任何行业专属词（大小写不敏感）：
  `hospital`、`clinic`、`doctor`、`nurse`、`patient`、`triage`、`waihu`、`医院`、`科室`、`医生`、`护士`、`患者`。
- **行业包物理隔离**：一切垂直行业人设提示词、结构化提取 Schema、合规护栏词表、排班策略与知识库种子数据，必须 100% 隔离在 `packs/<name>/` 目录下，通过通用抽象实体（`entries`、`resources`、`schedules`、`guards`、`schemas`、`records`、`briefs`）装载运行。

## 2. 一码双态模型路由权责（`EDITION=onprem` | `EDITION=cloud`）

单一代码库同时编译并支持私有化一体机态（`EDITION=onprem`）与云托管多租户态（`EDITION=cloud`），严禁使用互斥编译标签隐藏任一源码文件导致 `go vet ./cmd/... ./internal/...` 漏检。

### 2.1 `EDITION=onprem`（私有化部署态）
- **Go 侧零独立 `LLM_*` 配置**：`cmd/`、`internal/llm/dsh.go`、`deploy/onprem/` 中严禁声明或读取任何独立 `LLM_*` 环境变量（如 `Getenv("LLM_...")`、`LLM_API_KEY`、`LLM_BASE_URL`、`LLM_MODEL`）。
- **`$DSH_HOME` 只读热监听直连**：`internal/llm/dsh.go` 必须 100% 通过 `fsnotify` 监听 `$DSH_HOME` 父目录（捕获 `temp + rename` 原子替换写入；目录解析顺序：`$DSH_HOME` -> `$DS_BOT_HOME` -> `~/.ds-bot` -> `~/.dsh`，Docker 容器固定为 `/data`），只读解析并直连当前生效模型端点：
  1. **层叠模型配置**：按 `$DSH_HOME/profiles/<profile>/cordis.patch.yml`（基础层）-> `$DSH_HOME/cordis.patch.yml`（顶层覆盖层）合并 `MODEL_ROWS`（`llm-deepseek`、`llm-deepseek-account`、`llm-pi-ai`、`agent-default-model`、`agent-preset-registry`）。
  2. **密钥解析链路**：进程环境变量 > `$DSH_HOME/.env` > `$DSH_HOME/.credentials.yaml`（兼容 DSH v1 `{ version: 1, refs, records }` 与扁平键值结构；缺省 `apiKeyEnv` 按 `UPPER_SNAKE(provider) + "_API_KEY"` 推导）及 `$DSH_HOME/bot/secrets.json`（解析 `${DSH_SECRET_<NAME>}` 引用）。
  3. **激活模型决策**：只读解析 `$DSH_HOME/bot/state.json`（`version: 1`），按 `prefs.defaultBotModel`（`"<provider>/<model>"`）、主 Bot（`mainBotIds[0]` -> `bots[id].appliedModel` 或 `bots[id].model`）、`cordis.patch.yml` 中 `agent-default-model` 收敛生效模型。切分 `"<provider>/<model>"` 时须先匹配已注册 `providers.<providerId>` 前缀，防止含 `/` 的模型 ID（如 `Qwen/Qwen4-35B-A3B`）被误切分。
- **本地私有推理扩展标准**：本地大模型推理统一采用 `Strata`（`Niko1221/Strata >= v0.2.26`），通过 `strata launch --access lan --port 8000` 启动 `Qwen4-35B-A3B` 并在 `llm-pi-ai` 注册为 `openai-completions` 端点；全仓严禁出现 `vLLM` 或 `Qwen3.5`。

### 2.2 `EDITION=cloud`（云托管多租户态）
- `internal/llm/platform.go` 读取主平台下发的组织级受限上下文（租户级短期受限凭据与配额策略），直连主平台 `/v1` 模型网关。

### 2.3 实时通话低延迟与流式净荷门禁（双态强制）
- **零思考推理注入**：实时通话每轮请求体固定注入 `"reasoning_effort": "none"` 与 `"chat_template_kwargs": {"enable_thinking": false}`。
- **毫秒级熔断切备**：实时通话首包响应 `>400ms` 自动无感切换至备用模型端点。
- **品牌词流式擦除**：流式文本出口（进入 TTS 合成与实时字幕推送前）强制擦除 `DeepSeek`、`Qwen`、`通义千问`、`DS-Bot`、`DS Bot`、`DSH`。

## 3. `./ds-bot` 本地网关与 MCP 双向集成契约

嵌入上游 `./ds-bot`（`Fei-Craft/DS-Bot v0.4.13`, `main` `9f5c1ee`, `@deepseek-ai/dsh@0.2.2-rc.5`）源码目录保持洁净只读；白标构建产物严禁残留 `telemetry.dsbot.app`、`relay.dsbot.app`、`web-search-auto` 及前端可见的 `DeepSeek`、`DS Bot`、`DSH`。

### 3.1 本地网关（`127.0.0.1:17830`）调用规范
- 配置文件位于 `$DSH_HOME/bot/api-config.json`（须确保开启服务）、`api-endpoint.json`、`api-tokens.json`。
- 鉴权请求头：`Authorization: Bearer dsb_live_<8位hex keyId>_<32字节base64url secret>`（因 base64url 含 `_`，解析明文令牌必须使用 `strings.SplitN(token, "_", 4)`）；**严禁携带 `Origin` 头**，loopback 绑定时 `Host` 须为 `127.0.0.1:17830` 或 `localhost:17830`。
- 标准端点：
  - `POST /v1/bots`（`team:manage`）：创建业务协同 Bot（`201`）。
  - `POST /v1/groups`（`team:manage`）：创建群聊工作台（`201`；注意请求 `members` 为 `string[]`，响应 `members` 为 `[{ id, name }]`，请求 `admin` 对应响应 `adminId`）。
  - `POST /v1/groups/:id/messages`（`message`，支持 `Idempotency-Key`）：投递群聊消息并触发协同 `Run`（`202`/`200`）。
  - `POST /v1/events`（`event:ingest`，支持 `Idempotency-Key`）：向指定 `group` 投递外部客观事件（账本标记 `external_untrusted`，不携带用户指令权限）。

### 3.2 固定 10 个 MCP 工具（`internal/mcp`）
Tone 通过 `streamable-http`（如 `http://127.0.0.1:8090/mcp`）写入 `$DSH_HOME/bot/state.json` 的 `capabilities.items`（`approved: true`），向 Bot 暴露且仅暴露以下 **10 个** MCP 工具：
1. `bind_route`
2. `put_schema`
3. `put_guard`
4. `find_entry`
5. `get_schedule`
6. `put_schedule`
7. `save_record`
8. `send_sms`
9. `push_alert`
10. `queue_calls`

## 4. PostgreSQL 17 原生 RLS 多租户隔离与分区契约

- **固定 26 张数据表**：
  `tenants`、`trunks`、`routes`、`entries`、`resources`、`schedules`、`guards`、`schemas`、`records`、`briefs`、`speech_cfg`、`voices`、`calls`、`utterances`、`outbox`、`users`、`devices`、`licenses`、`audits`、`diag_incidents`、`kb_docs`、`kb_chunks`、`provider_creds`、`depts`、`tag_defs`、`tag_events`。
- **四角色最小权限与分区表**：
  1. 数据库四角色：`tone_migrator`（DDL 属主）、`tone_definer`（辅助过程属主）、`tone_sys`（`NOLOGIN BYPASSRLS`，仅持有 19 个受控 `SECURITY DEFINER` 窄函数，含 `sys_resolve_cred_chain`、`sys_resolve_sip_reg` 与 `sys_queued_call_tenants`）、`tone_app`（`LOGIN NOSUPERUSER NOBYPASSRLS`，`REVOKE ALL ON SCHEMA tone_parts`）。
  2. 全部 26 张表（含 `tone_parts` 下月度子分区与 `*_default` 默认分区）必须包含 `tenant_id TEXT NOT NULL DEFAULT 'local'`，且显式开启 `ENABLE ROW LEVEL SECURITY` 与 `FORCE ROW LEVEL SECURITY`，策略统一校验 `tenant_id = current_setting('app.tenant_id', true)`（或 `NULLIF(current_setting('app.tenant_id', true), '')`）。
  3. `calls`（`RANGE (id)`）、`utterances`（`RANGE (call_id)`，主键 `(tenant_id, call_id, seq)`）与 `audits`（`RANGE (id)`，不可变触发器禁 `UPDATE/DELETE`）按 36 位小写 RFC 9562 UUIDv7 `TEXT` 月度共址分区。
  4. `internal/store` 连接池在 `AfterConnect` 强验非 `SUPERUSER/BYPASSRLS`，在 `AfterRelease` 执行 `RESET app.tenant_id`，所有业务读写必须在 `WithTx` 显式事务内执行 `SELECT set_config('app.tenant_id', $1, true)`。

## 5. 极简 UNIX/Go 包拓扑、命名红线与反残次门禁

- **固定 Go 包拓扑**：全仓仅允许 `cmd/{toned,toneapp}` 与以下 **14 个** `internal/*` 单层子包目录：
  `sip`、`audio`、`seal`、`llm`、`speech`、`trunk`、`tenant`、`store`、`kb`、`mcp`、`outbox`、`seed`、`auth`、`api`。`internal/` 下严禁新增第 15 个子包目录、二级嵌套包或顶层 `.go` 文件。
- **20 字符文件与目录命名上限**：所有自建目录名及去掉扩展名（如 `.go`、`.sql`、`.yaml`、`.md`、`.sh`）后的基础文件名长度必须 `<= 20` 字符（排除 `.git/`、`.cache/`、`ds-bot/`、`*/node_modules/*`、`ui/dist/`、`cmd/toneapp/build/`、`deploy/.work/`）。
- **全局禁用词（全仓零容忍，`GEMINI.md` 与 `scripts/lint.sh` 除外）**：
  `FastBrain`、`SlowBrain`、`DualMode`、`DualBackup`、`DualTrack`、`AntiHallucination`、`HardDict`、`SpatialDict`、`DynamicMirror`、`ZeroJitter`、`CircuitBreaker`、`Watermark48Bit`、`NoSlop`、`ZeroLeak`、`Manager`、`ServiceImpl`、`Helper`、`Wrapper`、`dshconf`、`AIwaihu`、`vLLM`、`Qwen3.5`。
- **生产代码反残次门禁**：
  - 非测试源码中严禁出现 `TODO`、`FIXME`、`HACK`、`mock`、`stub`、`dummy`、`placeholder`（前端 `ui/` 表单输入统一使用 `<Field><FieldLabel>` 与 `aria-label`，禁用 `placeholder` 属性）、`time.Sleep`、空 `{ return nil }`（含单行与多行空函数体）及 `_ = err`。
  - 前端 `ui/` 中严禁出现斜杠拼接标题（如 `<h1>线路 / 路由</h1>`、`title="呼入 / 呼出"` 或中文斜杠并列短语）以及 `xxx/xxx` 占位符，且构建产物严禁残留 `*.map` 或未净身 `ds-bot` WebGL/遥测/品牌泄漏。
- **构建作用域隔离**：所有 Go 工具链命令必须显式限定 `./cmd/... ./internal/...`（统一通过 `Makefile` 的 `lint`、`vet`、`test`、`build`、`build-onprem`、`build-cloud` 执行），严禁在仓库根目录执行 `go test ./...` 或 `go build ./...` 穿透 `./ds-bot/node_modules`。
