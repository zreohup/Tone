# 00-index：Tone 多智能体分波次调度总表与零冲突边界宪章

> **所属总纲**：根目录 `SPEC.md`（《全局总纲与跨模块冻结契约》）  
> **配套基准**：`AUDIT.md`（含第四章二轮穿刺取证附录）· `COUNCIL.md`（一轮六议题 + 二轮五复议终裁）· `GEMINI.md`  
> **适用对象**：后续进入编码阶段的 **主控架构智能体（Wave 0 / Wave 2）** 与 **5 条并行研发泳道智能体（Wave 1 Lane A～E）**。  
> **核心使命**：将单体巨型规格拆解为按职责正交隔离的 6 份高密度执行切片，确保任意单个编码智能体仅需加载 `SPEC.md` + `00-index.md` + **本泳道专属 1 份子规格**（总上下文 `< 65 KB`），从物理上杜绝上下文稀释、跨泳道改同一文件冲突以及触碰 `scripts/lint.sh` 机械门禁死刑。

---

## 一、子规格切片导航与按泳道最小阅读清单

| 切片文件（均 `<= 12` 字符） | 核心覆盖架构域 | 强制必读智能体 | 关联代码写边界 |
| :--- | :--- | :--- | :--- |
| `SPEC.md`（根目录总纲） | 双态产品边界、五角色 RBAC、`F-001`～`F-036` 索引、全局错误码与跨模块状态机契约 | **全体智能体** | 架构冻结基准（编码期只读） |
| `specs/00-index.md` | 波次调度顺序、Git 基线与回滚、读写目录白名单矩阵、门禁红线速查、全仓文件处置台账 | **全体智能体** | 调度宪章（编码期只读） |
| `specs/01-db-store.md` | PG17 四角色、19 表完整 DDL、`002_auth.sql` 共址分区影子置换、`tone_sys` 9 函数、Go `Store` 签名 | **Wave 0 Lead**（写）；Lane A/B/C（只读调接口） | `migrations/002_auth.sql`, `internal/store/*` |
| `specs/02-auth-rea.md` | JWT、`X-Tone-PoP`、还原型 VDI 槽位、`180s` 锁屏状态机、`.lic` + `HKDF` 密码学耦合、四维防拖库、`garble` | **Lane A**（主写）；Lane C/E（联调只读） | `internal/auth/*`, `internal/tenant/*` |
| `specs/03-media-sip.md` | FreeSWITCH 双轨录音、20ms FIR 重采样、CGO ONNX 声纹与 VAD、51-bit BCH 水印、`<15ms` 红线冲刷与选线防封 | **Lane B**（主写） | `internal/{audio,seal,sip,speech,trunk}/*` |
| `specs/04-api-dsbot.md` | 四端口 REST/WSS 契约、`/api/bot` 130+ 端点进出双向裁剪、`:8090/mcp` 高危审批、`:18080` 瞬时注入、`dsbot.patch` | **Lane C**（写 API/MCP）；**Lane E**（写 `dsbot.patch`） | `internal/{api,mcp,outbox,kb}/*`, `deploy/dsbot.*` |
| `specs/05-ui-wails.md` | `cmd/toneapp` Wails v2 原生壳、11 屏压降后 WebGL2 核算、`#112` VDI 回退、`F-001`～`F-036` 完整八维深化规格 | **Lane D**（写 `./ui`）；**Lane E**（写 `cmd/toneapp`） | `./ui/**`, `cmd/toneapp/*` |
| `specs/06-biz-loop.md` | Wave 8 云端与内网双态总控及子后台穿透、AI 双向对话全落库、自包含知识库训练、统计线索与跟进提醒全闭环契约 | **Wave 8 全体智能体** | `migrations/005_biz_loop.sql`, `cmd/toned/*`, `internal/{store,kb,api,speech}/*`, `ui/src/**` |
| `specs/07-pro-vault.md` | Wave 9 主动式极简交付、政企多租户双层信封加密金库、总子后台防冲突锁、22 项孤岛清零与三维去 AI 化契约 | **Wave 9 全体 1+12 智能体** | `migrations/006_tenant_vault.sql`, `deploy/onprem/*`, `cmd/{toned,toneapp}/*`, `internal/{seal,sip,llm,speech,store,auth,api}/*`, `ui/src/**` |
| `specs/08-closeout.md` | Wave 10 守护进程总装合流、Caddy 全面替代、根密钥重启持久化、跨栈字段契约对齐与第 16 道门禁契约 | **Wave 10 全体 1+12 智能体** | `migrations/007_vault_close.sql`, `deploy/**`, `cmd/{toned,toneapp}/*`, `internal/{seal,sip,llm,speech,store,auth,api}/*`, `ui/**` |
| `specs/09-voices.md` | Wave 11 云端三商与开源四引擎（含蚂蚁百灵 `Ming-3.0-tts`）三模态音色工坊、总后台音色与模型台账穿透、51-bit 水印瞬态池、跨引擎自愈与 Gate 17 契约 | **Wave 11 全体 1+12 智能体** | `migrations/008_voice_studio.sql`, `internal/{store,seed,speech,llm,api}/*`, `cmd/toned/media_ws.go`, `ui/src/**`, `deploy/onprem/*`, `scripts/gate17_voices.sh` |
| `specs/10-voice-hub.md` | 2026 五开源（`VoxCPM2` + `Ming-3.0`）四云（`MiniMax`）一标准语音槽、净底噪归一化、总后台穿透、`voice-studio` 受控技能与七环全产品周期闭环 | **全体 1+12 智能体** | `migrations/009_voice_hub.sql`, `internal/{store,seed,speech,llm,api,mcp}/*`, `cmd/toned/main.go`, `packs/default/skills/voice-studio/*`, `ui/src/**`, `deploy/onprem/*`, `scripts/gate18_voice_hub.sh` |
| `specs/11-call-loop.md` | 呼入应答驻留与主被叫透传、令牌桶外呼池与 CAS 防双拨、千人千面注入与级联多轮记忆、真名养成与未接自动重排、双通道 ID 真人桥接及三源批次闭环 | **全体 1+12 智能体** | `migrations/010_call_loop.sql`, `deploy/**`, `internal/{store,trunk,sip,speech,mcp,outbox,api}/*`, `cmd/toned/*`, `packs/**`, `ui/src/**`, `scripts/gate19_call_loop.sh` |
| `specs/12-dept-queues.md` | 组织部门四层人设、呼入保底与租户级多队列公平调度、接通瞬时认知与 20ms 环境声学装载、全路径零自曝护栏、并发实况墙、重拨耗尽 IM 升级及首屏静态包瘦身闭环 | **全体 1+12 智能体** | `migrations/011_dept_queues.sql`, `internal/{store,trunk,sip,audio,llm,speech,outbox,mcp,api}/*`, `cmd/toned/*`, `packs/**`, `ui/src/**`, `scripts/gate20_depts.sh` |
| `specs/13-omni-tone.md` | 本地大参数原生音频直入免独立 ASR 引擎（双传输 + 原生直出与自定义音色联动 + 右声道证据链与降级自愈）、`Tone` 工业声学品牌界面（音叉徽标、6 卡 3D 点阵自检、边缘声学光晕、人民币 `¥` 统一）与 Gate 21 契约 | **全体 1+12 智能体** | `migrations/012_omni_tone.sql`, `internal/{seal,store,llm,speech,api}/*`, `cmd/{toned,toneapp}/*`, `deploy/onprem/*`, `ui/**`, `scripts/gate21_omni.sh` |
| `specs/14-auto-tags.md` | 客户挂机自动打标（预设优先匹配 + AI 新标提炼转正合并 + 全局与部门两级互斥字典 + 变更时间轴 + 免打扰与 IM 硬联动）、`ds-bot` 双向按标操控外呼及官方 `Tone` 酸绿声波徽标全站换装与 Gate 22 契约 | **全体 1+12 智能体** | `migrations/013_auto_tags.sql`, `internal/{store,speech,outbox,mcp,api}/*`, `cmd/{toned,toneapp}/*`, `packs/**`, `ui/**`, `scripts/gate22_tags.sh` |

---

## 二、顶层 Git 基线初始化、构建隔离与零污染回滚规程

针对 `AUDIT.md` 4.3 节查实的**「顶层尚无 `.git` 而 `./ds-bot` 拥有独立 `.git`（`prod` `HEAD f45bf59`），盲目 `git init && git add .` 会产生无 `.gitmodules` 登记的悬空 `160000 gitlink`」**雷区，后续编码启动前（**Wave 0 第 0 步**）必须严格按以下 5 步建立不可污染的版本控制基线：

1. **前置补齐 `.gitignore` 隔离墙（严禁先 `git add` 后补忽略）**：
   在根目录 `.gitignore` 追加以下 4 条物理隔离路径，确保内嵌只读上游仓与新前端/桌面构建产物永不混入顶层 Git 树：
   ```gitignore
   /ds-bot/
   ui/dist/
   cmd/toneapp/build/
   deploy/.work/
   ```
2. **钉死 `deploy/dsbot.lock` 上游供应链锁文件**：
   记录 `./ds-bot` 只读基线的确定性指纹：
   - `DSBOT_COMMIT=f45bf59`（`git -C ds-bot rev-parse --short=7 HEAD`）
   - `DSBOT_TREE_HASH`（`git -C ds-bot rev-parse HEAD^{tree}`）
   - `PATCH_MAX_LINES=400`（实盘目标 `< 250` 行）
   - 任何构建脚本（`deploy/dsbot.Dockerfile` 与 `./ui` Vite 构建）**严禁在宿主 `./ds-bot` 原地执行 `git apply`**，一律先拷贝至 Docker 独立 `builder` 层或 `deploy/.work/` 临时隔离副本后再执行零容错 `git apply --index`（禁用 `--3way` 与 `--fuzz`），确保 `git -C ds-bot status --porcelain` 永久为空！
3. **清理手工遗留二进制并打 Wave 0 创世快照**：
   执行 `make clean` 清除 `./bin/{toned,toned-onprem,toned-cloud}` 三个历史手工编译产物 -> 执行 `git init -b main` -> `git add .` -> 验证 `git status` 不含任何 `160000` 子仓条目 -> 提交 `chore(baseline): freeze pre-wave0 verified batch1 baseline` 并打标签 `tag: v0.0-baseline`。
4. **多智能体 Worktree 物理隔离与原子合流规程**：
   - Wave 0 完成后提交并打标签 `tag: v0.1-wave0-frozen`；
   - Wave 1 启动时，为 `Lane A` ～ `Lane E` 从 `v0.1-wave0-frozen` 派生 5 个独立分支（`lane/a-auth`、`lane/b-media`、`lane/c-api`、`lane/d-ui`、`lane/e-shell`）或独立 `git worktree`；
   - 每个泳道提交前必须在本分支本地跑通 `./scripts/lint.sh` 与本泳道专属 `go test -race` / `tsc --noEmit`；
   - 因 5 条泳道允许写入的文件集合**两两交集严格为空集（$\emptyset$）**，Wave 2 合流至 `main` 时 100% 零 Merge Conflict；任一泳道若验收失败，可按分支独立 `git reset` 重跑，零波及兄弟泳道。

---

## 三、分波次多智能体读写目录白名单矩阵（物理零交集铁律）

**最高调度纪律**：任何泳道智能体试图创建或修改其「独占写白名单」之外的任何 1 个文件（包括顺手改 `go.mod`、`scripts/lint.sh` 或 `internal/store`），在 Wave 2 合流门禁前通过 `git diff --name-only v0.1-wave0-frozen...HEAD` 自动校验直接判 `FAIL` 打回！

| 阶段与执行主体 | 独占写白名单（$W_i$，跨并行泳道 $W_i \cap W_j = \emptyset$） | 允许只读依赖路径 | 阶段准出硬门禁 |
| :--- | :--- | :--- | :--- |
| **Wave 0：底座冻结**<br>（单主控 `Lead`） | `.gitignore`, `GEMINI.md`, `Makefile`, `go.mod`, `go.sum`, `scripts/lint.sh`, `migrations/002_auth.sql`, `internal/store/{db.go,models.go,ops.go,auth.go,store_test.go}` | `SPEC.md`, `specs/00-index.md`, `specs/01-db-store.md`, `migrations/001_init.sql` | `./scripts/lint.sh` 过关；PG17 实测 `001+002` 同事务迁移成功；存量 + 新增 19 表 RLS 与分区单测 100% 全绿；打标 `v0.1-wave0-frozen` |
| **Wave 1 · Lane A**<br>（认证/许可/计费智能体） | `internal/auth/*.go`（`<= 10` 个单层文件 + `*_test.go`）, `internal/tenant/*.go` | `SPEC.md`, `specs/02-auth-rea.md`, `internal/store/*` | `go test -race ./internal/auth/... ./internal/tenant/...` 全绿（含 HKDF 篡改 1-bit 解封失败、VDI `409` 防踢线、1 元 200 并发零透支） |
| **Wave 1 · Lane B**<br>（语音/声纹/水印/SIP 智能体） | `internal/audio/*.go`, `internal/seal/*.go`, `internal/sip/*.go`, `internal/speech/*.go`, `internal/trunk/*.go` | `SPEC.md`, `specs/03-media-sip.md`, `internal/store/*`, `.cache/repos/*` | `go test -race ./internal/{audio,seal,sip,speech,trunk}/...` 全绿（含 G.711 后 51-bit BCH 水印盲提率 `100%`、`<15ms` 红线冲刷、离线时区静默窗） |
| **Wave 1 · Lane C**<br>（网关/MCP/反代智能体） | `internal/api/*.go`, `internal/mcp/*.go`, `internal/outbox/*.go`, `internal/kb/*.go` | `SPEC.md`, `specs/04-api-dsbot.md`, `internal/{store,auth,tenant,llm,seed}/*`, `ds-bot/ds-bot/src/host/channel.js` | `go test -race ./internal/{api,mcp,outbox,kb}/...` 全绿（含 `/api/bot` 入向 5 角色拦截 + 出向 `state` Room 物理裁剪、四维录音防拖库、`:18080` `<0.2ms` 瞬时注入擦除） |
| **Wave 1 · Lane D**<br>（统一前端 Liquid Glass 智能体） | `ui/**`（含 `package.json`, `vite.config.ts`, `src/components/liquid-glass/*` 原厂只读拷贝, `src/**`） | `SPEC.md`, `specs/05-ui-wails.md`, `ds-bot/ds-bot/src/client/**` | `VITE_TARGET=desktop` 与 `web` 双构建零 `.map` 产物；Web 产物零软电话代码；11 屏 `getContext` 计数峰值 `<= 10`；`webglReady=false` 下 `#112` 控件零隐形 |
| **Wave 1 · Lane E**<br>（Wails 原生壳与部署补丁智能体） | `cmd/toneapp/*`, `deploy/{dsbot.lock,dsbot.patch,dsbot.Dockerfile}`, `deploy/onprem/*`, `deploy/cloud/*` | `SPEC.md`, `specs/{02-auth-rea,04-api-dsbot,05-ui-wails}.md`, `ds-bot/**` | `cmd/toneapp` 编译通过且生产态禁 DevTools；`dsbot.patch <= 400` 行在隔离层 `git apply --index` 零偏移；`esbuild` 产物通过 Gate-5 负向哨兵零泄漏 |
| **Wave 2：总装与攻防终验**<br>（单主控 `Lead`） | `cmd/toned/{main.go,store.go,runner.go,cli.go}`, `internal/seed/pack.go`（离线 `.tonepack` 打包集成） | 全仓 5 泳道合流产物 | 跑通 `garble -literals -seed` 硬化构建与 `SPEC.md` 全部 8 项自动化发布门禁 |

> **关键前置依赖提醒**：因 `go.mod` 归属 Wave 0 独占写白名单，**Wave 0 `Lead` 必须在冻结底座时一次性将 Wave 1 所需的直接依赖（`github.com/redis/go-redis/v9`、`golang.org/x/crypto`、`github.com/yalue/onnxruntime_go`、`github.com/wailsapp/wails/v2`、`github.com/gorilla/websocket` 或 `nhooyr.io/websocket`）写入 `go.mod` 并锁死 `go.sum`**，严禁 Wave 1 各泳道并发改 `go.mod`！

---

## 四、`scripts/lint.sh` 架构门禁红线速查卡（编码必背，触碰即挂！）

以下规则由 `scripts/lint.sh` 对全仓代码、配置与 Markdown 文档做机械正则扫描，**编码智能体在起包名、文件名、结构体名、函数名、注释与 JSX 属性时必须 100% 避让**：

1. **Gate-1 文件名与目录名长度硬顶（`<= 20` 字符）**：
   - 所有目录名以及去除最后一个扩展名后的文件名（stem）字符数必须 **`<= 20`**（例如 `keychain_darwin.go` stem 为 15 字符合法；若起名超过 20 字符直接阻断 CI）。
2. **Gate-1 单层包拓扑铁律（零二级子包）**：
   - `./cmd/` 下仅允许 `cmd/toned` 与 `cmd/toneapp`；
   - `./internal/` 下仅允许 **14 个一级单层包**：`sip, audio, seal, llm, speech, trunk, tenant, store, kb, mcp, outbox, seed, auth, api`；**严禁创建任何二级嵌套目录**（如 `internal/auth/jwt/` 属死刑违规，一律压平为 `internal/auth/jwt.go`，仅 `testdata` 目录例外），亦严禁在 `internal/` 根目录直接放 `.go` 文件。
3. **Gate-1 全局禁用反模式词与冗余后缀（大小写不敏感，连注释与文档均禁写！）**：
   - 严禁使用双脑/双模/防幻觉/零抖动/熔断器/48位水印等营销造词标识符；
   - **严禁在任何类型名、变量名、文件名、注释甚至英文短语中出现以下三个冗余工程后缀英文单词**：`M-a-n-a-g-e-r`（改用 `Pool / Gate / Hub / Store / Registry`，中文写“包管理器”安全，勿写英文）、`H-e-l-p-e-r`（改用具体动词或 `util`）、`W-r-a-p-p-e-r`（改用 `Adapter / Bridge / Envelope`）以及 `S-e-r-v-i-c-e-I-m-p-l`；
   - 严禁出现旧配置词 `d-s-h-c-o-n-f`、旧项目拼音 `A-I-w-a-i-h-u`、弃用推理引擎词 `v-L-L-M` 与旧模型号 `Q-w-e-n-3.5`（本地推理统一使用 `Strata >= v0.2.26` 与 `Qwen4-35B-A3B`）。
4. **Gate-2 核心代码零行业词汇铁律**：
   - 在 `./cmd`、`./internal`、`./migrations`、`./ui`（原 `./web`）的所有路径、代码、SQL 与注释中，**100% 严禁出现医疗垂直领域中英文词汇**（如医、院、科、室、护、士、患、者、诊所、分诊等中英文词）；所有行业专有词条与提示词仅允许存在于 `packs/<name>/` 内！
5. **Gate-3 私有化零独立大模型环境变量**：
   - `cmd/`、`internal/llm/dsh.go`、`deploy/onprem/` 中严禁读取 `LLM_*` 环境变量，对话模型源在 `onprem` 下唯一归口 `$DSH_HOME`（白标 `ds-bot` `Settings -> Models`）。
6. **Gate-4 反残次品、零原生提示属性与零斜杠标题铁律**：
   - 非测试文件中严禁出现未完成标记词（`T-O-D-O`、`F-I-X-M-E`、`H-A-C-K`）、假数据词（`m-o-c-k`、`s-t-u-b`、`d-u-m-m-y`）；
   - **前端特别警报**：`Gate-4` 全词拦截英文属性词 `p-l-a-c-e-h-o-l-d-e-r`！在 `./ui` 编写任何 `<input>`、`<GlassInput>` 或 `<GlassSearch>` 时，**一律不得使用原生 `p-l-a-c-e-h-o-l-d-e-r` 属性**，必须统一使用 `<Field><FieldLabel>字段名</FieldLabel><GlassInput aria-label="..." /></Field>` 显式标签与无障碍名称！
   - 非测试 Go 代码严禁调用硬睡眠函数（改用 `context` 定时器或 Ticker）、严禁空白符丢弃错误赋值、严禁空返回 `nil` 函数体；
   - `./ui` 所有页面标题、卡片头、抽屉头、导航项与 `<h1>`～`<h6>`/`<title>` **严禁出现斜杠 `/` 拼接标题**（如写“部门成员与终端台账”，禁写带 `/` 标题）。
7. **Gate-5 白标产物零基座品牌与遥测泄漏**：
   - `ds-bot` 构建产物中严禁残留公网遥测域名、公网配对中继域名、自动公网搜索插件名及上游基座英文品牌词。

---

## 五、全仓存量与新增文件处置总台账（`[KEEP]` / `[CLEANUP]` / `[MIGRATE]` / `[BUILD]`）

| 处置定性 | 精确路径（对齐 `AUDIT.md`） | 执行波次与责任方 | 精确处置动作与验收边界 |
| :--- | :--- | :--- | :--- |
| **`[KEEP]`** | `migrations/001_init.sql`, `migrations/embed.go` | 全波次只读锁定 | 15 张初始表与 `check_record_evidence()` 原文 1 字不改，由 `002_auth.sql` 在同事务内平滑升级 |
| **`[KEEP]`** | `internal/llm/{dsh.go,platform.go,source.go,scrub.go,llm_test.go}` | 全波次保留 | L3-L4 双源路由、禁思考注入、`>400ms` 熔断与跨分片品牌擦除原样保留，由 `internal/api/proxy.go` 调用 |
| **`[KEEP]`** | `cmd/toned/{log.go,log_test.go}`, `.cache/repos/*` | 全波次保留 | `RedactText` 脱敏日志器与 8 个离线参考仓原样保留 |
| **`[KEEP]`** | `./ds-bot/**` | 全波次只读锁定 | 锁死 `f45bf59` 干净状态（`git -C ds-bot status --porcelain` 恒为空）；逻辑废弃 `./ds-bot/app/**` Electron 壳不参与任何构建 |
| **`[CLEANUP]`** | `./bin/{toned,toned-onprem,toned-cloud}` | Wave 0 (`Lead`) | 建 Git 基线前执行 `make clean` 清除历史手工二进制 |
| **`[CLEANUP]`** | `docs/ARCHITECTURE.md` 旧草案工具别名引用 | Wave 0 (`Lead`) | 头部标注已被根目录 `SPEC.md` 与 `specs/00..05.md` 正式取代，10 个 MCP 工具名唯一锚定 `internal/mcp/server.go:57-70` |
| **`[MIGRATE]`** | `.gitignore`, `GEMINI.md`, `Makefile`, `go.mod`, `scripts/lint.sh` | Wave 0 (`Lead`) | `.gitignore` 屏蔽 `/ds-bot/` 与 `ui/dist/`；`lint.sh` 准入 `cmd/toneapp`、`internal/{auth,api}`、扫描 `./ui`、加 `.map`/WebGL/`dsbot.lock` 校验；`Makefile` 加 `garble` 硬化构建目标 |
| **`[MIGRATE]`** | `internal/store/{db.go,models.go,ops.go,store_test.go}` + 新增 `migrations/002_auth.sql`, `internal/store/auth.go` | Wave 0 (`Lead`) | 保留全部存量方法签名零破坏；补齐 `AfterConnect` 无 `BYPASSRLS` 断言、`AfterRelease RESET app.tenant_id`、4 数据库角色、共址分区置换与新增 4 表/计费/VDI/审计接口 |
| **`[MIGRATE]`** | `internal/audio/*`, `internal/seal/*`, `internal/sip/*`, `internal/speech/*`, `internal/trunk/*` | Wave 1 (`Lane B`) | 在存量 G.711/HMAC 链/ESL 解析/短语匹配/静默窗原语基础上，补齐多相 FIR、20ms Pacer、CGO 内存直载加密 ONNX、51-bit BCH 水印与 WAV tailer、FreeSWITCH 双轨锁 + `uuid_bridge` + PSTN `DTMF 1` 溢出、内嵌 `time/tzdata` 与 Redis 单 Lua 选线防封 |
| **`[MIGRATE]`** | `internal/mcp/server.go`, `internal/outbox/*`, `internal/kb/client.go` | Wave 1 (`Lane C`) | `mcp` 升级 `vst_` 动态令牌 + 源容器 IP 双因子鉴权与高危工具主管 `X-Tone-PoP` 审批锁；`outbox` 补 `SettleLease` 与沙盒 `singleflight` 唤醒；`kb` 补 `60ms` 硬超时与缓存 |
| **`[MIGRATE]`** | `cmd/toned/{main.go,store.go}` + `internal/seed/*` | Wave 2 (`Lead`) | 扩展 `TONE_ROLE=daemon \| runner` 与 CLI（`bootstrap`, `fingerprint`, `reset-admin`, `pack`），总装 `:8080/:8081/:8090/:18080` 与 `.tonepack` 离线加密打包 |
| **`[BUILD]`** | `internal/auth/*`, `internal/tenant/billing.go` | Wave 1 (`Lane A`) | 全新实现 JWT、五角色 RBAC、`X-Tone-PoP`、还原型 VDI 存活栅栏、`180s` 锁屏与满席候补、`.lic` + `HKDF` 密码学强耦合、`ClampClock`、四维录音防拖库、微元三驱动预冻结账本 |
| **`[BUILD]`** | `internal/api/*` | Wave 1 (`Lane C`) | 全新实现 `:8080` `/api/v1/*` 全量 REST、主控 WSS `<35ms` 急单扇出、`/api/bot` 双向零信任裁剪网关、`:8081` 应急运维台网关、`:18080` `<0.2ms` 瞬时 Prompt 注入代签网关、`384KB` 加密音频流 |
| **`[BUILD]`** | `./ui/**` | Wave 1 (`Lane D`) | 全新实现 `VITE_TARGET=desktop\|web`、P1～P5 全量 11 屏（常驻 `4~7` / 峰值 `<=10` WebGL2）、`ds-bot/src/client` 同源挂载与隐藏 WebGL 物理短路、`controls-gate.tsx` `#112` VDI 原生 CSS 门控、2D 双轨点字段跳右声道播放器 |
| **`[BUILD]`** | `cmd/toneapp/*`, `deploy/{dsbot.lock,dsbot.patch,dsbot.Dockerfile,onprem/*,cloud/*}` | Wave 1 (`Lane E`) | 全新实现 `Wails v2` 原生桌面壳（OS 硬件密钥签名、`WindowSetAlwaysOnTop`、`180s` 空闲检测与 `<2KB` Go 内存加密草稿仓、禁生产 DevTools）、`<250` 行 7 点净身补丁及双态容器编排栈 |
