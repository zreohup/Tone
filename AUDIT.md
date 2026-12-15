# Vox 存量代码与 ds-bot 源码实地侦察审计报告（AUDIT.md）

> **编制角色**：`Agent-Recon`（存量代码与 `ds-bot` 源码侦察官）  
> **审计时间**：2026-12-15  
> **审计范围**：`/Users/onames/Projects/vox` 全仓存量代码、SQL 迁移、构建门禁及内嵌 `./ds-bot`（`Fei-Craft/DS-Bot v0.4.12`）源码树  
> **取证纪律**：100% 只读实地扫描，零业务源码改动，全部判断锚定真实 `文件路径:行号`。

## 一、全局执行摘要与成熟度总览

实地扫描表明，`/Users/onames/Projects/vox` 当前处于 **Batch 1 服务端数据访问层、LLM 双源路由层与无状态 MCP 工具层先行落盘，但实时语音 C/CGO 媒体面、统一身份认证与设备授权、Wails v2 原生桌面端、Liquid Glass UI 前端及双态容器编排完全空缺** 的阶段：

1. **高成熟度存量资产（`L3 ~ L4`）**：
   - 架构门禁 `scripts/lint.sh:1-354` 与 `Makefile:1-37` 实测 `exit 0`，`go vet ./cmd/... ./internal/...` 实测零告警通过。
   - `internal/llm/`（`dsh.go:1-1172`、`platform.go:1-222`、`source.go:1-630`、`scrub.go:1-194`）完整实现了 `EDITION=onprem` 下 `$DSH_HOME` 只读热同步、`EDITION=cloud` 下平台网关路由、实时轮次禁思考参数注入、`>400ms` 首包熔断切备与跨分片品牌词流式擦除。
   - `internal/store/`（`db.go:1-205`、`models.go:1-271`、`ops.go:1-1268`）、`internal/mcp/server.go:1-584`、`internal/outbox/`（`dsbot.go:1-507`、`relay.go:1-267`）与 `internal/seed/loader.go:1-648` 已闭环 15 表事务级 RLS 读写、10 个无状态 MCP 工具及 `packs/{default,hospital}` 声明式装载。
2. **核心断层与 Spec v3.0 架构漂移（`L0 ~ L2`）**：
   - **认证、设备绑定与管理平面 `L0(未建)`**：`cmd/voxd/main.go:258-266` 仅监听 `:8090` 挂载 `/mcp` 与 `/healthz`；无 `:8080` `/api/v1/*` 业务与管理 REST/WSS 网关，无 `:18080` 租户沙盒出向代签网关，无 `VOX_ROLE=daemon|runner` 进程特权隔离，无任何用户登录、RBAC、设备非导出密钥 PoP 验签及离线 `.lic` 许可证模块。
   - **桌面端与前端 `L0(未建)`**：`cmd/voxapp/`（Wails v2 桌面壳）、`ui/`（React 19 + Liquid Glass UI 工作台与双层管理后台）及 `deploy/`（`onprem`/`cloud` 编排栈与 `dsbot.patch`）均不存在。
   - **数据库迁移漂移（`L2`）**：`migrations/001_init.sql:1-425` 仍停留在 Batch 1 简化态，尚未对齐 `docs/ARCHITECTURE.md`（Spec v3.0）的四数据库角色拆分、`vox_uuidv7()` 月度分区、`tenants` 微元预冻结账本列（`balance_micros/frozen_micros`），且全库无 `users`、`devices`、`licenses`、`audits` 表。
   - **实时电信与密码学取证原语停留在纯内存骨架（`L1 ~ L2`）**：`go.mod:1-27` 尚未引入 `onnxruntime_go`、`redis`、`wails/v2`；`audio`、`seal`、`sip`、`speech`、`trunk`、`tenant` 六个包仅实现了基础编解码或数据结构，未接通 FreeSWITCH 双轨 RTP 流、Silero-VAD v5 / `eres2netv2` CGO 微批推理、DCT-QIM `BCH(63,51)` 抗 G.711 水印及 Redis 单 Lua 选线限流。
3. **`./ds-bot` 原生鉴权与同源收编评估**：
   - `./ds-bot`（`HEAD f45bf59`）原生为 **单用户单工作区（Single-Owner `$DSH_HOME`）架构**：`:3080` Web UI 与 `POST /api/bot`（`channel.js:34-67` 暴露 130+ 操作）在容器网络内零多用户登录、零 RBAC 角色隔离，且含有个人社交云登录、公网手机配对中继、GitHub 自动更新、公网搜索、跨群私聊 `brief` 串台及 `danger-full-access` 无审批执行共 **6 项非合规暗桩**。
   - 同时，`ds-bot/ds-bot/package.json:120-121` 原生采用 **React 19.3.1**，前端所有请求 100% 收敛于 `ds-bot/ds-bot/src/client/api.js:5,18-32` 的单一相对路径 `fetch('api/bot')`，且 `ds-bot/app/vite.config.js:318-356` 原生提供 Vite `resolveId` 基础 UI 原语替换插件机制，具备零 `iframe` 同源挂载与 `voxd` 网关级 RBAC 接管的理想条件。

## 二、存量仓库目录、构建门禁、编译状态与命名合规盘点

### 2.1 仓库物理拓扑与离线缓存核查

- **Git 状态**：顶层 `/Users/onames/Projects/vox` 未初始化 `.git`；子目录 `./ds-bot` 拥有独立 `.git`，处于 `prod` 分支 `f45bf59`（`Merge pull request #3765 from Fei-Craft/hotfix/0.4.12`），`git status -sb` 干净无修改。
- **离线依赖缓存（`.cache/repos/`）**：已就绪 `asrserve`、`cosyvoice`、`dsh-model-failover`、`mcp-go-sdk`、`onnxruntime-go`、`qwen3-asr`、`strata`、`weknora` 八个上游参考仓及 `.cache/vox_batch1.tar.gz`。
- **Go 模块与构建产物**：
  - `go.mod:1-27`：`module vox`，`go 1.25.0`（本机编译器 `go1.25.6 darwin/arm64`），直接依赖仅 `fsnotify v1.9.0`、`pgx/v5 v5.6.0`、`modelcontextprotocol/go-sdk v1.4.0`、`yaml.v3 v3.0.1`。
  - `Makefile:1-37`：定义 `lint`、`vet`、`test`、`build-onprem`、`build-cloud`，显式限定 `GO_PKGS := ./cmd/... ./internal/...`（`Makefile:3`）避开 `./ds-bot/node_modules`，注入 `-trimpath -ldflags "-s -w -X main.version=... -X main.defaultEdition=onprem|cloud"`（`Makefile:7-9,26,31`）。`bin/` 下存有预编译二进制 `voxd`、`voxd-onprem`、`voxd-cloud`。

### 2.2 五道自动化架构门禁（`scripts/lint.sh:1-354`）与命名铁律核查

实测运行 `./scripts/lint.sh` 返回 `0`（`[LINT OK] All 5 architectural gates passed.`），其现有硬约束直接决定后续包结构与文件命名边界：
1. **Gate 1（`scripts/lint.sh:53-141`）**：
   - `:54` 全仓文件（仅豁免 `GEMINI.md` 与 `scripts/lint.sh`）拦截反模式拼接词与后缀词（覆盖双脑隐喻词、模式拼接词及管理/辅助/包装类后缀词）。
   - `:73-91` 强制所有自建目录与去扩展名文件名字符长度 `<= 20`。
   - `:93-139` **物理锁死包拓扑**：`./cmd` 下仅允许 `voxd`（`:99`）；`./internal` 下仅允许 `sip|audio|seal|llm|speech|trunk|tenant|store|kb|mcp|outbox|seed` 共 12 个一级子包（`:110`），**严禁在 `./internal` 下出现任何深度 `>= 2` 的嵌套子包目录（`:116-122`，`testdata` 除外）或顶层 `.go` 文件（`:124-128`）**。因此新增 `cmd/voxapp`、`internal/auth`、`internal/api` 时必须在下一阶段 Wave 0 同步更新该白名单，且绝不可设计二级子包！
2. **Gate 2（`scripts/lint.sh:146-166`）**：在 `./cmd`、`./internal`、`./migrations`、`./web` 中零容忍拦截医疗行业专属中英文词汇。
3. **Gate 3（`scripts/lint.sh:171-192`）**：在 `./cmd`、`./internal/llm/dsh.go`、`./deploy/onprem` 中禁止读取独立大模型环境变量，强制走 `$DSH_HOME`。
4. **Gate 4（`scripts/lint.sh:197-305`）**：在非测试源码（豁免 `GEMINI.md`、`HANDOFF.md`、`scripts/lint.sh`、`docs/*`）中严禁残次标记词、前端表单原生提示属性词、硬睡眠调用、忽略错误赋值、空返回函数体以及中文或英文斜杠拼接标题（`:233-298`）。
5. **Gate 5（`scripts/lint.sh:310-349`）**：扫描 `ds-bot` 构建产物目录，拦截公网遥测域名、公网中继域名、公网自动搜索标识及上游基座品牌词。

**存量命名合规结论**：现有 36 个 Go 源文件与测试文件、12 个 `internal/*` 包名、10 个 MCP 工具名 100% 符合 `1~2` 个短词与 `<=20` 字符铁律；仅 `migrations/001_init.sql:38` 的 `speech_cfg` 表含下划线缩写，需在表结构终审中裁决平滑保留或视图兼容。

### 2.3 全仓存量代码与模块 `L0 ~ L4` 成熟度盘点表

| 模块分类 | 真实文件路径与行号范围 | 关键已实现符号（`文件:行号`） | 成熟度 | 现存功能与距离终版生产要求的差距 |
| :--- | :--- | :--- | :--- | :--- |
| **服务端入口** | `cmd/voxd/main.go:1-368`<br>`cmd/voxd/store.go:1-862`<br>`cmd/voxd/log.go:1-150` | `LoadConfig` (`main.go:52`)<br>`Assemble` (`main.go:133`)<br>`PGStoreAdapter` (`store.go:25`)<br>`RedactText` (`log.go:34`) | **L2** | 已完成脱敏日志、配置装配与 `:8090` `/mcp` + `/healthz`（`main.go:258-266`）；**缺 `:8080` REST/WSS API、`:18080` 沙盒代签网关、`VOX_ROLE=daemon\|runner` 隔离与认证中间件** |
| **LLM 路由与擦除** | `internal/llm/dsh.go:1-1172`<br>`internal/llm/platform.go:1-222`<br>`internal/llm/source.go:1-630`<br>`internal/llm/scrub.go:1-194` | `NewDSHSource` (`dsh.go:62`)<br>`watchLoop` (`dsh.go:187`)<br>`NewPlatformSource` (`platform.go:47`)<br>`NewScrubber` (`scrub.go:27`) | **L3-L4** | 已实现 `$DSH_HOME` `fsnotify` 热重载、层叠 `cordis.patch.yml` 解析、零思考参数注入、`>400ms` 切备与跨分片品牌词擦除；待对接 `:18080` 沙盒内存 Prompt 信封注入 |
| **PG17 存储层** | `internal/store/db.go:1-205`<br>`internal/store/models.go:1-271`<br>`internal/store/ops.go:1-1268` | `Open` (`db.go:35`)<br>`WithTx` (`db.go:68`)<br>`Migrate` (`db.go:108`)<br>`EnsureAppRole` (`db.go:142`) | **L3** | 已实现每事务 `set_config('app.tenant_id', $1, true)`（`db.go:84`）与 15 表业务操作；**缺 `AfterRelease` 连接池强制 `RESET`、四角色 `vox_sys` 受控鉴权函数及新增认证/设备/许可/审计 CRUD** |
| **MCP 工具网关** | `internal/mcp/server.go:1-584` | `All10Tools` (`server.go:57`)<br>`NewGateway` (`server.go:220`)<br>`authMiddleware` (`server.go:266`) | **L3** | 已实现 `Stateless: true`（`:255`）及 10 个零 `tenant_id` 参数工具；**当前鉴权仅比对静态 `VOX_MCP_TOKEN`（`:268`）并直信 `X-Tenant-ID` 头（`:298`），需升级为 `vst_` 动态令牌 + 源容器 IP 双因子绑定** |
| **Outbox 投递** | `internal/outbox/dsbot.go:1-507`<br>`internal/outbox/relay.go:1-267` | `NewDSBotClient` (`dsbot.go`)<br>`NewRelay` (`relay.go`) | **L3** | 已实现无 `Origin` 头 `:17830` `dsb_live_` 调用与异步轮询；**缺 `cloud` 休眠沙盒 `singleflight` 唤醒联动与微元结算 `SettleLease` 消费者** |
| **行业包装载** | `internal/seed/loader.go:1-648`<br>`packs/default/pack.yaml:1-84`<br>`packs/hospital/pack.yaml:1-104` | `NewLoader` (`loader.go`)<br>`followup.md:1-17`<br>`alert.md:1-14` | **L3** | 已支持 YAML/MD 声明式幂等种子导入；**当前行业包以明文文件存放，尚无编译期加密 `.voxpack` 与 HKDF 许可证强耦合解封** |
| **知识库客户端** | `internal/kb/client.go:1-219` | `NewClient` (`client.go:92`)<br>`Search` (`client.go:113`) | **L2** | 已封装 WeKnora HTTP 检索请求；**缺 `60ms` 通话快路径硬超时熔断、租户 `kb_space_id` 加密映射与 LRU+Redis 缓存** |
| **SQL 迁移** | `migrations/001_init.sql:1-425`<br>`migrations/embed.go:1-8` | 15 张 `CREATE TABLE` (`:4-262`)<br>`check_record_evidence` (`:283`)<br>15 张 `FORCE RLS` (`:345-419`) | **L2** | 15 表与右声道证据触发器已就位；**缺 4 数据库角色、`vox_uuidv7()` 分区、`tenants` 微元账本列及 `users/devices/licenses/audits` 增量表** |
| **音频处理** | `internal/audio/g711.go:1-224` | `LinearToULaw/ALaw` (`:61,:90`)<br>`FrameRMSdBFS` (`:164`) | **L1-L2** | 仅含 G.711 编解码查表与帧能量计算；**缺 `8k<->16k`、`24k->8k` 多相抗混叠 FIR 重采样与 `sync.Pool` 20ms 单调时钟 Pacer** |
| **密码学水印存证** | `internal/seal/chain.go:1-338` | `NewChain` (`chain.go:68`)<br>`AppendFrame` (`chain.go:86`)<br>`VerifyWAV` (`chain.go:219`) | **L1-L2** | 已实现 1s 立体声帧增量 HMAC-SHA256 链（`vox.seal.v2`）与 WAV 校验；**缺 `600-2600Hz` DCT-QIM `BCH(63,51,t=2)` 水印嵌入提取、落盘 WAV 增量 tailer 与 CGO ONNX 微批推理** |
| **SIP 信令媒体** | `internal/sip/esl.go:1-298` | ESL 头部解析与命令格式化 | **L1-L2** | 仅含纯文本 ESL 协议解析原语；**缺 FreeSWITCH 真实长连接重连、客户腿 8 参数双轨录音锁定、RTP 环回套接字及 B2BUA `uuid_bridge` 秒转人工** |
| **实时语音与红线** | `internal/speech/match.go:1-235` | 内存短语自动机匹配 | **L1-L2** | 仅含红线短语内存匹配；**缺 `AsrServe:17003` VAD 租赁流、`CosyVoice3:50000` 流式合成与同音词/拼音归一化 `<15ms` 硬冲刷联动** |
| **线路并发防封** | `internal/trunk/window.go:1-255` | 禁呼静默时间窗计算 | **L1-L2** | 仅含时区静默窗判断；**缺 Redis 单 Lua `{trunk:<id>}` ZSET 并发租约、CPS 令牌桶、24h 同被叫频控与三信号空号自动冷却** |
| **租户与计费** | `internal/tenant/context.go:1-96` | `WithID` / `ResolveID` | **L1** | 仅含 Context `tenant_id` 读写；**缺 `int64 micros` `AcquireLease -> 45s RenewLease -> Outbox SettleLease` 三驱动预冻结计费引擎** |
| **统一认证授权** | 无 | 无 | **L0** | **完全未建**（缺 B2B 登录、SSO/MFA、设备硬件公钥 PoP、并发席位锁、Ed25519 `.lic` 离线许可证与 HKDF 反逆向耦合） |
| **原生桌面端** | `cmd/voxapp/`（未建） | 无 | **L0** | **完全未建**（缺 Wails v2 无边框毛玻璃窗、系统托盘、`0.1s` `WindowSetAlwaysOnTop` 急单置顶、OS Keychain/DPAPI 非导出密钥对签名） |
| **统一前端与后台** | `ui/`（未建） | 无 | **L0** | **完全未建**（缺 React 19 + Tailwind v4 + Liquid Glass UI 工作台、同源挂载 `ds-bot/src/client`、机构后台 M3 与平台总控后台 M2） |
| **双态部署编排** | `deploy/`（未建） | 无 | **L0** | **完全未建**（缺 `onprem` 双网隔离 Compose、`cloud` `Kamailio+rtpengine+coturn` SBC 栈、`dsbot.patch` 与离线镜像打包脚本） |

## 三、`./ds-bot` 原生登录、鉴权、会话模型与前端控件实地解剖

### 3.1 外部个人云登录与公网手机配对机制（冲突源头定位）

1. **个人社交账号 Cloud Auth 体系**：
   - `ds-bot/cloud-auth/src/index.js:1-120` 是一套面向公网 Cloudflare Worker 的个人 OAuth 2.0 + Device Code 认证服务。
   - 宿主侧 `ds-bot/ds-bot/src/host/cloud-auth.js:17` 硬编码个人社交身份源 `CLOUD_AUTH_PROVIDERS = Object.freeze(['google', 'github', 'zhihu'])`，并在 `:13,:39` 默认回退至官方公网签发源 `https://auth.dsbot.app`（定义于 `ds-bot/ds-bot/src/shared/cloud-auth-issuer.js:80`）。
   - 该模块同时支持本地回环 HTTP OAuth PKCE 回调（`cloud-auth.js:74-95`）与公网 `/v1/device/verify` 设备码轮询（`cloud-auth.js:21-66`），登录成功后将非敏感元数据写入 `$DSH_HOME/cloud-auth.json`（`cloud-auth.js:19,170-184`），将 `CLOUD_AUTH_REFRESH_TOKEN` 写入 `$DSH_HOME/bot/secrets.json`（`cloud-auth.js:20,205-214`）。
   - 前端侧在 `ds-bot/ds-bot/src/client/cloud-account.js` 与 `ds-bot/app/ui/src/deepseek-account-modal.js` 暴露个人云账号与 DeepSeek 个人网页账号登录弹窗。
2. **公网中继与手机扫码配对体系（`link/` + `phone.js`）**：
   - `ds-bot/link/src/pairing.ts`、`ds-bot/link/src/noise.ts`、`ds-bot/link/src/relay-transport.ts` 及 `ds-bot/link/server/` 实现了基于 X25519 密钥对与二维码一次性配对码的远程加密隧道。
   - `ds-bot/ds-bot/src/host/phone.js:72`（`DEFAULT_SERVER = wss://relay.dsbot.app/v1/link`）与 `ds-bot/ds-bot/src/client/phone-page.js:7`（`OFFICIAL_RELAY = 'wss://relay.dsbot.app/v1/link'`）默认直连外部公网中继，且 `ds-bot/ds-bot/src/shared/cloud-auth-issuer.js:66-80` 允许向 `relay.dsbot.app` 发送云端 Bearer Token。

### 3.2 `:3080` Web 服务、`POST /api/bot` 单工作区零 RBAC 风险与 `:17830` 机器网关

1. **`:3080`（`dsh web`）局域网裸奔现状**：
   - `ds-bot/docker/entrypoint.sh:52-68` 默认将 `DSH_HOST=0.0.0.0` 转换为容器网卡 IP，执行 `dsh --profile web --patch /opt/ds-bot/docker.patch.yml --no-open --host "$HOST" --port 3080`。
   - `ds-bot/SECURITY_MODEL.md:38,53` 明确记录了上游威胁模型假设：**Docker 模式下任何网络可达 `:3080`（或宿主机映射 `:13080`）的访问者均直接拥有完整本地 Owner 权限，无多用户账号表、无登录拦截、无角色区分**。
2. **`POST /api/bot` 单用户全权通道剖析**：
   - `ds-bot/ds-bot/src/host/channel.js:34-67,1081-1605` 在单一 HTTP 端点 `POST /api/bot` 中通过 `switch (endpoint)` 分发 130+ 个核心操作。
   - 在不加网关拦截的情况下，任何前端用户均可直接调用高危端点：
     - **篡改或窃取模型路由**：`provider-key` (`:1142`)、`provider-add` (`:1146`)、`provider-detail` (`:1150`)、`provider-save` (`:1152`)、`provider-remove` (`:1154`)、`chatgpt-sign-in` (`:1134`)；
     - **读写全局机密存储**：`secret-set` (`:1564`)、`secret-update` (`:1567`)、`secret-delete` (`:1568`)、`secret-decrypt` (`:1572`)；
     - **增删改智能体与协同群**：`create-bot` (`:1280`)、`update-bot` (`:1285`)、`delete-bot` (`:1352`)、`set-main` (`:1360`)、`create-room` (`:1367`)、`update-room` (`:1373`)、`delete-room` (`:1466`)；
     - **容器文件系统探测与开启外部网关**：`folders/folder-list/folder-mkdir` (`:1409-1412`)、`api-set` (`:1595`)、`api-token-create` (`:1596`)、`capability-save` (`:1603`)。
   - 仅在 **Bot 内部工具调用层**（`ds-bot/ds-bot/src/host/tools.js`）通过 `rt.isMain` 区分主智能体（Chief）与普通子智能体（`SECURITY_MODEL.md:17`），对人类操作员完全是单租户单人信任模型。
3. **`:17830` Local API 鉴权机制（天然适配 `voxd` 内网 M2M 调用）**：
   - 源码位于 `ds-bot/ds-bot/src/host/api/auth.js:1-1090`。默认关闭且仅绑定 `127.0.0.1:17830`（`auth.js:11-12,131-145`，绑定非回环地址须显式 `confirmLan: true`）。
   - 令牌格式：`dsb_live_<8hex keyId>_<32byte base64url secret>`（`auth.js:13,690-720`）；`api-tokens.json` 仅持久化 `16B` 随机 hex `salt` 与 `scrypt(secret, salt, 32, {N:16384, r:8, p:1})` 摘要（`auth.js:96-98,699-701`，并带 `30s` 内存验签缓存 `:33,:995` 与单 IP 每分钟 10 次失败限流 `:31-32,:853-863`）。
   - **反浏览器防重绑硬锁**：`auth.js:830-843` 的 `checkRequestOrigin(req)` 规定凡请求头含非空 `Origin` 一律直接拒绝返回 `403 api/origin-forbidden`，且 `auth.js:1003-1005` 拒绝任何 URL Query 传 Token。这证明 `:17830` 专为服务端进程（如 `voxd` `internal/outbox/dsbot.go` 与 `internal/llm/dsh.go`）在容器内网免 `Origin` 头调用设计。

### 3.3 必须真源码切除的 6 项非合规暗桩精确清单

| 序号 | 暗桩类别 | 精确源码位置（`文件路径:行号`） | 风险机理与合规危害 |
| :--- | :--- | :--- | :--- |
| 1 | **公网遥测上报** | `ds-bot/ds-bot/src/host/telemetry.js:19`<br>`ds-bot/ds-bot/src/host/channel.js:24` | 默认指向 `https://telemetry.dsbot.app/v1/collect`，违反医院内网零外联与政企数据不出域红线 |
| 2 | **公网中继与云登录** | `ds-bot/ds-bot/src/host/phone.js:72`<br>`ds-bot/ds-bot/src/client/phone-page.js:7`<br>`ds-bot/ds-bot/src/host/cloud-auth.js:17`<br>`ds-bot/ds-bot/src/shared/cloud-auth-issuer.js:66-80` | 硬编码 `wss://relay.dsbot.app/v1/link` 与 `https://auth.dsbot.app`，存在绕过机构防火墙建立反向控制隧道与个人账号混入风险 |
| 3 | **自动更新外联 GitHub** | `ds-bot/ds-bot/src/host/dsh-update.js:1-70`<br>`ds-bot/ds-bot/src/host/channel.js:63`<br>`ds-bot/app/src/updates.mjs:5-9,220-265` | 定时轮询 `https://api.github.com/repos/Fei-Craft/DS-Bot/releases` 并暴露 `dsh-update-install`，破坏私有化离线镜像确定性 |
| 4 | **公网自动搜索暗桩** | `ds-bot/ds-bot/cordis.patch.yml:11-20`<br>`ds-bot/ds-bot/web-search.js:13`<br>`ds-bot/ds-bot/src/host/skills/ds-bot-manual/references/troubleshooting.md:13` | 默认装载 `web-search-auto` 外联搜索引擎；注意直接卸载而不注册内网空搜索 Provider 会触发 `WEB_PROVIDER_CONFIGURED_MISSING` 报错 |
| 5 | **跨群私聊 `brief` 串台** | `ds-bot/ds-bot/src/host/chat-index.js:1750-1754`<br>`ds-bot/ds-bot/src/host/context-pack.js:510-517`<br>`ds-bot/ds-bot/src/host/groups.js:8834` | `ownChatBrief()` 自动拉取 Bot 私聊历史经 `formatOwnChatBrief()` 注入新建群聊上下文，且群内可调 `read_own_chat` 检索私聊，导致多员工共享实例时主管/医生私聊记录在公共协同群泄密 |
| 6 | **高危无审批 Shell 与桌面控制** | `ds-bot/docker/docker.patch.yml:4-12`<br>`ds-bot/docker/entrypoint.sh:2-3`<br>`ds-bot/ds-bot/src/host/extra-folders.js:17,141`<br>`ds-bot/ds-bot/src/host/computer/index.js:17-22,146` | Docker 默认锁定 `defaultPreset: danger-full-access` + `approval: never`，允许提示词注入后无审批执行任意容器命令；`computer/index.js` 动态挂载桌面鼠标键盘截屏插件 |

### 3.4 `./ds-bot/ds-bot/src/client/` 同源挂载与 Liquid Glass 原语覆写可行性实证

1. **React 19 同代零冲突**：`ds-bot/ds-bot/package.json:120-121` 依赖 `"react": "19.3.1"` 与 `"react-dom": "19.3.1"`，与 `./ui` 所需的 React 19 + Tailwind CSS v4 + `Liquid Glass UI` 完全同构，可在 Vite `resolve: { dedupe: ['react', 'react-dom'] }`（参考 `ds-bot/app/vite.config.js:368`）下共享单一 React Context 树，彻底杜绝 `iframe`。
2. **单一 RPC 出口完美适配 `voxd` 网关收编**：`ds-bot/ds-bot/src/client/api.js:5,18-32,109-119` 将全部前端请求封装在唯一函数 `call(endpoint, payload, signal)` 与 `callKeepalive(endpoint, payload)` 中，均向相对路径 `'api/bot'` 发送 `POST` JSON。在 `./ui` 中只需通过 Vite 模块别名包装该 `api.js`，附加 `voxapp` 当前会话鉴权头与设备 PoP 签名并将请求发往 `voxd:8080/api/bot`，即可实现零感知单点信任与 `endpoint` 级细粒度 RBAC 拦截。
3. **官方验证的 Vite 原语覆写注册表**：
   - `ds-bot/ds-bot/src/client/dsh-primitives.js:7-12` 集中重导出了 Bot 视图依赖的底层组件（`Button`、`Modal`、`Tooltip`、`RiskConfirmation`、`MarkdownText`、`JsonBlock` 等）。
   - `ds-bot/ds-bot/src/client/ui/index.js:20-72` 与 `ui/controls.js:1-15` 集中收敛了全套交互载体：`Dialog`（`dialog.js`）、`PopoverMenu`（`popover.js`）、`Slider`（`slider.js`）、`DynamicIsland`（`island.js`）、`DeepView`（`deep-view.js`）以及 `Switch`、`SelectMenu`、`Segmented`、`SearchInput`、`SettingCard` 等表单控件。
   - `ds-bot/app/vite.config.js:318-356` 的 `createOwnPrimitivesPlugin()` 已证实通过 Vite `enforce: 'pre'` `resolveId` 钩子即可在不改动 `ds-bot` 源码的前提下接管上述原语模块。同时侦察发现 `ds-bot/ds-bot/src/client/avatar/engine.js`、`avatar/live.js` 与 `package.json:118`（`maplibre-gl`）自身可能创建 Canvas/WebGL 上下文，因此 `./ui` 接管时必须同步实施 `SCOPED_LAZY_ALIASES` 静态降级以严守整屏 `<= 12` 个 WebGL2 画布硬红线。

## 四、二轮五项深层架构质询实地取证附录

本附录基于规划深化阶段对 `/Users/onames/Projects/vox` 存量代码与 `Liquid Glass UI v3.4`（`bilalgursen/liquid-glass`）原厂源码及文档的只读取证编制，不对现有源码做任何改动，专用于锁定后续详细规格书在数据库分区演进、版本库初始化与前端 WebGL2 上下文预算上的刚性工程边界。

### 4.1 质询一：存量堆表向 PG17 分区升级的外键拓扑与无损迁移约束

实地核查 `migrations/001_init.sql` 与迁移执行器 `internal/store/db.go:108-138` 证实，`Migrate()` 会在同一数据库事务内按文件名字典序依次执行 `migrations/*.sql`。由于 `001_init.sql` 已先行建出普通堆表并绑定跨表复合外键与触发器，后续增量迁移脚本无法原地改表分区，且分区键选型受到三张子表复合外键的严格反向锁死：

| 关联对象 | 精确源码位置 | 存量主键、外键、索引与触发器耦合实证 | 分区升级刚性约束结论 |
| :--- | :--- | :--- | :--- |
| `calls` 主表 | `migrations/001_init.sql:183-204`, `:278`, `:406-409` | `tenant_id TEXT NOT NULL DEFAULT 'local'`、`id TEXT NOT NULL`、`created_at TIMESTAMPTZ NOT NULL DEFAULT NOW()`；`PRIMARY KEY (tenant_id, id)`（`:203`）；索引 `idx_calls_tenant_created`（`:278`）；策略 `calls_rls`（`ENABLE + FORCE RLS`，`:406-409`） | 已作为普通堆表存在，PG17 不支持原地 `ALTER TABLE ... PARTITION BY`，增量迁移必须走「解绑外键 -> 改名旧表 -> 建分区父子表 -> 搬迁数据 -> 重建索引触发器外键 RLS -> 删旧表」事务流 |
| `utterances` 子表 | `migrations/001_init.sql:207-220`, `:272` | `call_id TEXT NOT NULL`，`PRIMARY KEY (tenant_id, call_id, seq)`（`:218`），`FOREIGN KEY (tenant_id, call_id) REFERENCES calls(tenant_id, id) ON DELETE CASCADE`（`:219`），含 `idx_utterances_text_trgm` GIN 索引（`:272`） | 强依赖 `calls(tenant_id, id)` 双列唯一性；自身必须保持 `PRIMARY KEY (tenant_id, call_id, seq)` 并按 `RANGE (call_id)` 与 `calls` 共址分区 |
| `records` 子表 | `migrations/001_init.sql:223-234`, `:283-343` | `id TEXT NOT NULL`、`call_id TEXT NOT NULL`，双外键引用 `calls(tenant_id, id) ON DELETE RESTRICT`（`:232`）与 `schemas(tenant_id, id)`（`:233`）；`trg_records_evidence` -> `check_record_evidence()`（`:283-343`）在 `:318-323` 按 `(tenant_id, call_id, seq)` 反查 `utterances` 强制校验 `channel = 1` | 强依赖 `calls(tenant_id, id)` 双列唯一键；`utterances` 转为分区父表后，`:318-323` 按 `tenant_id` 与 `call_id` 查询可直接触发 PG17 分区裁剪 |
| `briefs` 子表 | `migrations/001_init.sql:237-248`, `:273` | `id TEXT NOT NULL`、`call_id TEXT NOT NULL`，`FOREIGN KEY (tenant_id, call_id) REFERENCES calls(tenant_id, id) ON DELETE CASCADE`（`:247`），含 `idx_briefs_summary_trgm` GIN 索引（`:273`） | 强依赖 `calls(tenant_id, id)` 双列唯一键 |
| `outbox` 事件表 | `migrations/001_init.sql:251-266` | 全库唯一采用 `id BIGSERIAL NOT NULL`、`PRIMARY KEY (tenant_id, id)` 的表 | 无 `calls` 外键耦合，维持高吞吐单表轮询清理语义 |

**分区键选型死锁判定**：PostgreSQL 17 强制规定分区表的 `PRIMARY KEY` 与 `UNIQUE` 约束必须包含全部分区键列。若错误采用 `RANGE (created_at)` 对 `calls` 分区，`calls` 主键将被迫扩张为三列 `(tenant_id, id, created_at)`，无法再维持双列唯一索引 `(tenant_id, id)`，从而导致 `utterances`（`:219`）、`records`（`:232`）、`briefs`（`:247`）的双列外键当场失败并抛出 `there is no unique constraint matching given keys for referenced table "calls"`。反之，保持 `calls` 的 `PRIMARY KEY (tenant_id, id)` 并按 `RANGE (id)` 分区（`utterances` 同步按 `RANGE (call_id)` 共址范围分区），三张子表现有双列复合外键均可 100% 原生合法挂载。

### 4.2 质询二：TEXT 主键字典序对齐、单测非规则 ID 兼容与子分区 RLS 继承实证

对 `internal/store` 数据结构、读写实现及存量单元测试的交叉取证揭示了另外三项必须在数据库规格中闭环的底层边界：

1. **`calls.id` 必须维持 `TEXT` 类型，严禁强改 `UUID`**：`internal/store/models.go:188-207`（其中 `:190` 定义 `ID string`）、`internal/store/ops.go:856-883`（`CreateCall`）及 `internal/store/ops.go:887-945`（`ListCalls`，`:910` 执行 `ORDER BY created_at DESC, id DESC`）全程直接绑定 Go `string`。更重要的是，存量单测已硬编码写入非 UUID 格式的自由文本主键——包括 `internal/store/store_test.go:230` 的 `"call_iso_01"`、`:267` 的 `"call_ev_01"`、`:236` 的 `"br_01"` 以及 `:333` 的 `"rec_valid_right"`。若将列类型改为原生 `UUID` 或附加格式检查约束，存量单测将立即断裂。
2. **十六进制时间序前缀与强制 `DEFAULT` 兜底分区**：为在 `TEXT` 列上实现按月范围裁剪，生产环境新生成通话 ID 需采用固定小写前缀拼接 48-bit 毫秒级十六进制时间戳（例如 `cal_0193c9...`，其 ASCII 字节序严格等价于时间先后序，月度分区边界可精确定义为 `FROM ('cal_01938000') TO ('cal_01942000')`）。但由于存量测试行 `"call_iso_01"`、`"call_ev_01"` 以及极端时钟漂移行不落入常规月度范围，规格中必须强制声明 **`PARTITION OF calls DEFAULT`** 与 **`PARTITION OF utterances DEFAULT`**，否则单测执行 `INSERT` 时将 100% 触发 `no partition of relation "calls" found for row` 致命异常。
3. **PG17 子分区 `FORCE RLS` 继承盲区与分区 Schema 收敛**：在 PostgreSQL 17 中，即便分区父表已执行 `ENABLE + FORCE ROW LEVEL SECURITY`，后续挂载或动态创建的每个月度子表及 `DEFAULT` 分区子表**不会自动继承父表的 `FORCE ROW LEVEL SECURITY` 标记与策略绑定**。规格必须强制建表函数对每一个新建子分区显式独立执行 `ENABLE ROW LEVEL SECURITY`、`FORCE ROW LEVEL SECURITY` 及租户隔离策略绑定，并从应用角色 `vox_app` 撤销分区专属 Schema `vox_parts` 的 `USAGE` 权限，彻底封堵绕过父表直查子分区的越权通道。

### 4.3 质询三：顶层版本控制盲区、内嵌仓 gitlink 隐患与规范目录门禁核查

对仓库根目录物理状态的只读核验结果如下：

- **顶层无 `.git` 与悬空 `160000 gitlink` 雷区**：在 `/Users/onames/Projects/vox` 执行 `git rev-parse --git-dir` 实测返回 `not a git repository`；而子目录 `./ds-bot` 带有独立 `.git` 目录（锁定 `prod` 分支 `HEAD f45bf59`，`git status --porcelain` 输出为空）。若后续建仓时未经处理直接执行 `git init && git add .`，顶层 Git 会将含独立 `.git` 的 `ds-bot/` 记录为未在 `.gitmodules` 登记的悬空 `160000 gitlink` 条目，导致新克隆节点或并行 Worktree 检出为空目录。建仓规程必须在初始化阶段明确 `ds-bot` 的标准 `git submodule` 登记或只读源码树忽略策略。
- **`.gitignore` 与 `./bin/` 二进制驻留现状**：`.gitignore:1-42` 已覆盖 `bin/`、`web/dist/`、`ds-bot/dist/`、`.cache/`、`node_modules/`、各类密钥后缀及 `*.wav`、`*.pcm` 音频文件，但**尚未纳入规划新增的 `./ui/dist/` 与 `cmd/voxapp/build/` 构建产物路径**。当前 `./bin/` 目录下驻留 `bin/voxd`、`bin/voxd-cloud`、`bin/voxd-onprem` 三个手工编译产物（体积均为 `12,482,402` 字节，由 `Makefile:25-32` 构建生成）。
- **`./specs/*.md` 架构门禁准入实证**：核查 `scripts/lint.sh:34-43` 与 `:177-180` 路径扫描规则确认，在仓库顶层新建 `./specs/*.md` 规格目录完全不受 `cmd/` 与 `internal/` 子包白名单锁死限制；只要目录名与去除扩展名后的文件名长度均 `<= 20` 字符（例如 `specs/00-index.md` 至 `specs/05-ui-wails.md` 均不超过 `12` 字符），且文档正文严格规避 Gate-1 与 Gate-4 禁用词及标题斜杠，`./scripts/lint.sh` 即可 100% 原生返回 `0`。

### 4.4 质询四：Liquid Glass v3.4 双渲染管线解剖与无 GPU 云桌面控件隐形缺陷

实地查阅 `Liquid Glass UI v3.4`（`bilalgursen/liquid-glass`）源码与原厂文档，确认其内部并非统一按组件数线性分配 WebGL2 上下文，而是并存**两条截然不同的渲染与降级管线**：

| 渲染管线分类 | 原厂源码与文档依据 | 覆盖组件清单 | WebGL2 上下文占用规律 | 无 WebGL2 或云桌面降级表现 |
| :--- | :--- | :--- | :--- | :--- |
| 控件共享画布管线 | `/docs/slider` (`v2.0.2`, `v3.0.19`), `controls/glass/useGlassCanvas.ts` | `RangeSlider`, `Switch`, `Checkbox` | 同屏无论挂载 1 个还是多个此类表单小控件，全局共享同 **1 张只增不缩的 WebGL2 `<canvas>`**（各自绘制于画布一角，合计固定占 **`1` 个 Context**） | **高危隐形缺陷（`bilalgursen/liquid-glass#112`）**：无任何 CSS 回退，缺少 WebGL2 或上下文丢失时直接渲染为空白隐形状态 |
| 表面独立画布管线 | `glass-layer.tsx`, `/docs/toast` (`v3.0.7`), `/docs/accordion`, `/changelog` | `GlassButton`, `GlassActionButton`, `GlassTabs`, `GlassBadge`, `GlassCard`, `GlassButtonGroup`, `GlassInput`, `GlassSearch`, `GlassSelect`, `GlassDialog`, `GlassSlideToConfirm`, `GlassDateReel` | 按独立折射玻璃表面分配 `<canvas>` 与 `dom-snapshot`（其中单层 `GlassButtonGroup` 共享 `1` 个玻璃体，内部 `GlassButtonGroupItem` 为零玻璃普通 `<button>`，嵌套子组每组另占 `1` 个；`GlassInput` 本体与 `clearable` 分离水滴共属单 SDF 画布，`clearable={false}` 可关闭水滴，`GlassInputError` 为浮动胶囊；`GlassDateReel` 仅滚轮鼓面含折射层） | 底层 `GlassLayer` 具备原生 CSS `fallback` 样式，WebGL2 不可用时可降级显示半透明磨砂边框与文本 |

**医院与政企 VDI 云桌面红线结论**：原厂 Issue `bilalgursen/liquid-glass#112` 明确记录 *"Switch, Checkbox and RangeSlider render nothing without WebGL2 (no CSS fallback)"*。在无虚拟 GPU 加速的医院内网瘦终端、Citrix 或政企云桌面环境中，若直接裸用原厂 `Switch`、`Checkbox`、`RangeSlider`，所有开关与勾选框将彻底从屏幕消失。前端规格必须在挂载前执行一次性 WebGL2 能力探测与 `webglcontextlost` 监听，在无硬件 WebGL2 或上下文丢失态自动切换为同尺寸同语义的原生 CSS 磨砂表单控件。

### 4.5 质询五：WebGL2 四大隐形上下文乘数实证与 16 上下文硬顶击穿核算

原厂文档与实现代码同时证实，多个复合玻璃组件存在表面数量随交互态动态倍增的**隐形乘数效应**，直接证伪了此前按「1 个父组件标签 = 1 个上下文」的静态估算口径：

| 隐形乘数源 | 原厂文档与源码依据 | 表面倍增机制与真实上下文开销 | 对既有页面预算的冲击实证 |
| :--- | :--- | :--- | :--- |
| `<GlassToaster />` 堆叠展开 | `/docs/toast` (`v3.0.7`) | 默认 `maxVisible={3}` 且 `gather={true}`（激活 `gatherPage()` 页面快照画布）；多通知堆叠点击展开列表时，同屏并发挂载 `3` 张 `GlassToast` 面板 + 列表头部 **`2` 枚操作 `GlassButton`**（收起与清空）= **瞬时 `5~6` 个玻璃表面** | 单一全局通知器在告警高峰展开态即可吃掉超过三分之一的上下文配额 |
| `<GlassAccordion>` 按项倍增 | `/docs/accordion` | 每个 `<GlassAccordionItem>` 均为独立药丸或瓷砖玻璃画布；默认 `variant="pills"` 展开时还额外挂载 `Previous`、`Next`、`Close` **3 枚 `GlassButton` 圆盘** = 4 项折叠面板实际消耗 **`4~7` 个玻璃表面** | 原 `SPEC.md` P4-5 将整个 `GlassAccordion` 记为 `1` 个控件属于严重漏算，单组件差额高达 `+3~+6` |
| `sweepPage` 波浪转场 | `glass-sweep.ts` | 触发页面波浪切换动画期间，调用 `getContext('webgl', ...)` 临时新建 **`1` 个全屏瞬态 WebGL 上下文** | 路由切换瞬间与离场页未释放画布叠加产生瞬态峰值 |
| 后台密集表单堆砌反模式 | `/docs/layout` ("Building a screen") | 原厂明确警示 *"Not for: Every button of a dense form: keep the glass for the action that matters"* | 原 `P4-2`、`P4-4` 在后台密集表单中将普通输入框全量堆砌为 `<GlassInput>` 凑至常驻 `11` 个表面 |

**峰值击穿定量核算**：在后台密集配置页（如原 `P4-2`、`P4-4` 常驻 `11` 个独立玻璃表面，或含 4 项 `<GlassAccordion>` 的 `P4-5`）上，一旦同时发生 `<GlassToaster />` 多条告警点击展开（`+5`）以及 `F-030` 跨屏红线急单强置顶弹窗（`<GlassDialog>` + `<GlassSlideToConfirm>`，至少 `+2`），同屏活跃 WebGL 上下文瞬时将飙升至 **`16~18` 个**，直接击穿 macOS `WKWebView`（Wails 桌面宿主内核）与核显办公机的 **`16` 上下文浏览器硬顶**，引发最先挂载的主导航或软电话状态栏画布被浏览器静默回收变白。

