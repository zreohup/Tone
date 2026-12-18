# Tone 企业级通用智能语音与多智能体协同平台 — 全局总纲与跨模块冻结契约（SPEC.md）

> **文档定位**：本文件为全仓最高层级**《全局总纲与跨模块冻结契约》**（经产研与安全决策委员会一轮六议题 + 二轮五复议全票终裁定稿）。为彻底消除多智能体并行编码时的上下文稀释与跨泳道契约漂移，所有接口级 DDL、字节公式、路由参数及 36 项功能逐屏接线已按职责正交拆解至 **`specs/00-index.md` ～ `specs/05-ui-wails.md`** 六份深水区执行切片。  
> **适用代码仓**：`/Users/onames/Projects/tone`（独立单仓双态交付：`EDITION=onprem | cloud`）  
> **配套基准文档**：实地源码审计报告 `AUDIT.md`（含二轮穿刺附录） · 委员会辩论表决纪要 `COUNCIL.md` · 工程门禁宪章 `GEMINI.md`  
> **技术栈铁律**：全栈纯 Go 1.25（`cmd/toned` 双角色服务端 + `cmd/toneapp` `Wails v2` ~10MB 原生桌面壳，零 Electron · 零 Rust/Tauri · 零 `iframe`）+ PostgreSQL 17（四角色 + 19 表 `ENABLE & FORCE RLS` + 月度共址分区）+ 统一 `./ui`（Vite + React 19.3.1 + Tailwind CSS v4 + 原厂只读 `Liquid Glass UI v3.4`）。

---

## 第一章：产品全景、模块物理边界与五角色权限矩阵（RBAC）

### 1.1 一码双态商业交付全景对照

`tone` 核心代码（`cmd/`、`internal/`、`migrations/`、`ui/`）**100% 严禁硬编码任何单一行业术语**（由 `scripts/lint.sh` Gate-2 机械拦截）；垂直领域话术、采集表单、红线词表与排期规则 100% 物理隔离于加密行业包 `packs/<name>/`（首期交付 `packs/default` 与 `packs/hospital`，构建期编译为带 `tenant_tag16` 双模水印的 `.tonepack` 密文包）。

| 核心维度 | 私有化专享版（`EDITION=onprem`） | 多租户公有云版（`EDITION=cloud`） |
| :--- | :--- | :--- |
| **部署拓扑与租户模型** | 客户内网物理裸金属或虚拟化集群；单租户锁定 `tenant_id = 'local'`，双网桥隔离（`airgap_core` 零外网 + `lan_edge`） | 多租户 SaaS 集群；PG17 四角色 `FORCE RLS` + 全库 `(tenant_id, ...)` 复合外键 + 36 位小写 UUIDv7 `TEXT` 月度共址分区 |
| **电信接入与边界网关** | 直连内网 IP-PBX SIP Trunk 或 FXO/E1 物理语音网关；FreeSWITCH `network_mode: host` 三 Profile 矩阵 | 公网前置 `Kamailio + rtpengine + coturn`：`:5060` 运营商 IP 白名单分池中继 + `:5061` 企业 BYOC SIP-TLS（强验 `$au == $fU`） |
| **大模型与语音算力** | 对话模型唯一归口白标 `ds-bot` `Settings -> Models`（支持云端或本地 `Strata >= v0.2.26` 驱动 `Qwen4-35B-A3B`）；语音支持云端或本地 `Qwen3-ASR` + `Fun-CosyVoice3` | 统一走平台网关；租户 `/29` 沙盒零真密钥，由 `toned:18080/v1` 凭动态 `vst_` 令牌 + 容器源 IP 双因子代签并按微元计量 |
| **账号开通、设备与 VDI** | 零开放注册、**PG 内核物理禁绝 `super_admin`**；首启凭 `0600` `/var/lib/tone/bootstrap.token` 单事务激活 `.lic` + `org_admin` + TOTP；由 `.lic` 管控设备池 $M$、专网还原型 VDI 槽 `vdi_slots`、并发席位 $N$ 与外线并发 | 零开放注册；主平台企业实名签约 HMAC 幂等开通租户与 `org_admin`；**硬禁 VDI 浮动池**，由固定硬件 `X-Tone-PoP` 设备池 $M$、并发席位 $N$ 与微元预冻结账本管控 |
| **工作台与管理台载体** | `cmd/toneapp` 桌面端承载坐席台 M4 + 机构后台 M3；`:8081` 独立绑运维网段仅向 `org_admin / auditor` 开放**无摘机应急 Web 台**（写操作强制 `X-Tone-StepUp`） | `cmd/toneapp` 桌面端承载坐席台 M4 + 机构后台 M3；独立运维域名 Web 端承载 **M2 平台运营总控台** |

### 1.2 四大模块物理职责边界与对应深水区子规格

| 模块域 | 物理路径与运行态 | 核心架构职责与不可逾越红线 | 权威深水区子规格 |
| :--- | :--- | :--- | :--- |
| **存储与多租户内核** | `migrations/{001_init,002_auth}.sql`, `internal/store/*` | 零改动保留 `001_init.sql`；`002_auth.sql` 同事务影子置换升级 `calls / utterances / audits` 共址范围分区（配 `*_default` 原子抽离回插与子分区独立 `FORCE RLS`）、4 数据库角色、`tone_sys` 9 个窄函数与 `check_record_evidence()` 右声道 `channel=1` 证据铁锁。 | [`specs/01-db-store.md`](specs/01-db-store.md) |
| **认证、设备 PoP、`.lic` 与反 REA** | `internal/auth/*`, `internal/tenant/*` | 四级跨 VLAN 发现、`15m` Ed25519 内存态 JWT、绑定主控 WSS `conn_id` 的非导出 P-256 `X-Tone-PoP`（含 `5s` 闪断宽限 vs `<50ms` `ul.rm` 主动踢旧）、`onprem` 还原型 VDI `409 vdi_slot_busy` 存活栅栏、`180s` 离席锁屏与 `standby_queued` 满席候补、`.lic` 虚拟化 `72h` 宽限与 `ClampClock`、`HKDF+XChaCha20` 防 `NOP` 解封、四维录音防拖库、微元三驱动预冻结账本。 | [`specs/02-auth-rea.md`](specs/02-auth-rea.md) |
| **实时语音、水印与选线媒体面** | `internal/{audio,seal,sip,speech,trunk}/*` | FreeSWITCH 客户腿 8 变量双轨锁（`Ch0` AI/坐席，`Ch1` 客户物理原声）、`sync.Pool` 20ms 单调时钟 Pacer 与多相 FIR、4 线程绑核 CGO `CreateSessionFromArray` 零落盘加密 ONNX（Silero-VAD v5 + 8kHz `eres2netv2` 声纹）、`600-2600Hz` DCT-QIM 51-bit `BCH(63,51)` 水印、`<=15ms` 红线冲刷 + `uuid_bridge` + 值班手机 `DTMF 1` 防语音信箱吞单、离线 `time/tzdata` 静默窗与 Redis 单 Lua 选线防封。 | [`specs/03-media-sip.md`](specs/03-media-sip.md) |
| **四端口网关、`ds-bot` 双向收编与知识库** | `internal/{api,mcp,outbox,kb}/*`, `deploy/dsbot.*` | 容器内网封死 `:3080/:17830`；`deploy/dsbot.patch`（`<250` 行）+ `dsbot.lock` 三明治哈希锁零偏移切净 6 暗桩与 `danger-full-access` RCE；`:8080/api/bot` 入向 5 角色 Default-Deny + 实名盖戳与出向 `state`/附件按 Room ACL 物理裁剪；`:8090/mcp` 10 个固定工具 `vst_`+源 IP 鉴权与高危主管硬件签名审批；`:18080` `<0.2ms` 瞬时前置注入 `.tonepack` Prompt 立擦与 WeKnora `60ms` Fail-Open 反代；`runner.sock` 独占隔离 `docker.sock`。 | [`specs/04-api-dsbot.md`](specs/04-api-dsbot.md) |
| **Wails v2 原生壳与 11 屏 Liquid Glass** | `cmd/toneapp/*`, `./ui/**` | `cmd/toneapp` 纯 Go 原生壳承载硬件密钥桥、`<35ms` `WindowSetAlwaysOnTop` 强置顶、`180s` 空闲监测与 `<2KB` Go 内存加密草稿仓、`384KB` WebAudio 滑窗零落盘播音；`./ui` 同源挂载 `ds-bot/src/client` 并短路 3 处隐藏 WebGL 源，压降 11 屏真实 WebGL2 Context 至常驻 `4~7` / 峰值 `6~10 <= 12`，`controls-gate.tsx` 根治 `#112` VDI 开关隐形缺陷。 | [`specs/05-ui-wails.md`](specs/05-ui-wails.md) |

### 1.3 全栈五角色权限矩阵（RBAC 唯一权威枚举）

全栈（PG17 `CHECK` 约束、Go `internal/auth` 常量、前端 TypeScript 联合类型）严格锁定 5 个角色枚举：**`super_admin`**、**`org_admin`**、**`supervisor`**、**`agent`**、**`auditor`**。`EDITION=onprem` 通过 `users` 表 `chk_no_local_super_admin` 约束物理禁绝 `super_admin`。

| 权限域 | `super_admin` (`cloud` 运营 / 总部签发台) | `org_admin` (机构 IT 管理员) | `supervisor` (业务主管) | `agent` (一线专席) | `auditor` (合规质控审计员) |
| :--- | :---: | :---: | :---: | :---: | :---: |
| **允许登录载体** | 仅限独立运维域名 Web (`M2`) | `toneapp` (`M1+M3+M4`) + `:8081` 应急 Web | **仅限 `toneapp` (`M1+M3+M4`)**，硬拒 Web | **仅限 `toneapp` (`M1+M4`)**，硬拒 Web | `toneapp` (`M1+M3只读`) + `:8081` 只读 |
| **租户开户、号池分配与涉诈封停** | 全权读写 (`F-008~F-013`) | 查看本机构配额与账单 | 只读查看并发余量 | 不可见 | 只读核验配额 |
| **离线 `.lic` 签发 vs 导入热更** | 总部签发 `.lic` (`F-014`) | `onprem` 导指纹、导入 `.lic` (`F-005`) | 只读查看临期黄条 | **物理隐藏（零干扰）** | 只读核验 `.lic` 状态 |
| **成员管理、设备吊销与 VDI 密封包** | 跨租户风控告警 | 全权读写、签发码、一键吊销 (`F-016, F-017`) | 查看本组在线态与代示忙 | 仅改本人密码、提交准入 | 只读审计变更台账 |
| **白标 `ds-bot` 模型源 `provider-*`** | 管控平台 `/v1` 网关 | **`onprem` 可读写**；**`cloud` 永久 `403`** | `403` 隐藏 | `403` 隐藏 | `403` 隐藏 |
| **线路路由、活体音色、红线、表单、知识库、排期锁与批次外呼** | `cloud` 公网话术合规终审 (`F-011`) | 全权读写 + `rank=3` 强锁 (`F-018~F-025`) | 全权编排、提审、`rank=3` 急停与高危 MCP 滑轨审批 (`F-020~F-025, F-034`) | 通中自动检索与伴随核对补证 (`F-031`) | 只读查阅历史版本与命中率 |
| **双轨质检回放、司法验真与审计台账** | **默认 `403` 禁听录音**（须租户 4h 一次性排障码双人留痕 `F-015`） | 管控策略、按需授权验真与签发 `qa_batch_grant` | 本辖区双轨质检与存证导出 (`F-026, F-027`) | 仅回放本人当班未归档单（禁导出） | **全量只读双轨质检、离线验真与审计导出 (`F-026~F-028`)** |
| **WebRTC 软电话摘机与 `0.1s` 红线接管** | 物理无软电话代码 | 桌面端拨测可用（`:8081` 物理剥离） | `toneapp` 内可示闲兜底接管溢出急单 (`F-029, F-030`) | **核心主责：常驻示闲秒接急单 (`F-029~F-035`)** | 物理禁用摘机与外呼 |

---

## 第二章：`F-001` ～ `F-036` 全量功能总索引与跨模块冻结契约

### 2.1 四大业务模块 36 项自研功能主索引表（完整八维深化规格见 `specs/05-ui-wails.md` 第三节）

| 编号范围 | 所属模块 | 逐项功能清单与核心冻结机制 | 界面与后端权威切片 |
| :--- | :--- | :--- | :--- |
| **`F-001` ～ `F-007`** | **M1 认证激活与设备安全** | `F-001` 四级跨 VLAN 发现与 Root CA Pinning · `F-002` B2B 登录/SSO/分级 MFA（禁封共享 NAT IP） · `F-003` `0600` `bootstrap.token` 零默认口令首启与 `pwd_reset_only` 强制改密 · `F-004` OS 非导出 P-256 `X-Tone-PoP` 与 `onprem` 还原型 VDI `409 vdi_slot_busy` 存活栅栏 · `F-005` `.lic` 热更、虚拟化 `72h` 宽限、`ClampClock` 与 `L0~L3` 永不锁死呼入降级 · `F-006` `180s` 非通话空闲锁屏（卸载全量 DOM + Go `<2KB` 密存草稿 + 退席位 $N$ + 满席 `standby_queued` 解锁） · `F-007` 内网闭环口令/MFA 应急重置 | `specs/05-ui-wails.md` §3.1<br>`specs/02-auth-rea.md` §1~§4 |
| **`F-008` ～ `F-015`** | **M2 平台运营总后台** | `F-008` 实名开户与配额中心 · `F-009` `:5060` 运营商 SIP 中继行业信誉物理分池 · `F-010` `:5061` BYOC 网关监控（强验 `$au==$fU`）与 `<svg>` 信令诊断 · `F-011` 公网话术与 `schemas` `review_sig` 合规双审 · `F-012` 三信号空号自动冷却防封大盘 · `F-013` `int64 micros` 三步预冻结账本与 `1s` 涉诈 Kill-Switch · `F-014` 总部离线 `.lic` 签发（含 `tenant_tag16` 与 `vdi_slots`） · `F-015` 跨租户脱敏审计与 4h 一次性排障码录音门禁 | `specs/05-ui-wails.md` §3.2<br>`specs/03-media-sip.md` §1, §6<br>`specs/04-api-dsbot.md` §2~§3 |
| **`F-016` ～ `F-028`** | **M3 机构企业管理后台** | `F-016` 部门成员同步与 `<50ms` 离职秒冻 · `F-017` 物理机/VDI 设备台账与一键吊销 · `F-018` 4 步 BYOC `:5061`/PBX 接入与路由编排 · `F-019` 10s 随机动态口令（`SNR>=18dB` & 字准率 `>=90%`）活体音色与声纹建档 · `F-020` 内嵌离线 `time/tzdata` 归属地静默日历 · `F-021` `<=15ms` 红线自动机、否定前缀防误杀与值班手机 `DTMF 1` 防假摘机溢出 · `F-022` 动态 `schemas` 与 `check_record_evidence()` 右声道 `channel=1` 证据锁 · `F-023` WeKnora `60ms` Fail-Open 知识库面板 · `F-024` 三级 `source_rank` 排期防回刷锁与 3 分钟撤回 · `F-025` 五重名单清洗批次外呼与扁平六阶漏斗 · `F-026` 2D 双轨波形点字段跳右声道复盘与四维分级防拖库 · `F-027` 51-bit `BCH(63,51)` 水印与 `tone.seal.v2` 离线 `1s` 级司法验真 · `F-028` 不可删改脱敏审计台账 | `specs/05-ui-wails.md` §3.3<br>`specs/01-db-store.md` §2~§4<br>`specs/02-auth-rea.md` §5<br>`specs/03-media-sip.md` §3~§6 |
| **`F-029` ～ `F-036`** | **M4 一线坐席桌面工作台** | `F-029` 仅限 `toneapp` 的 `90s` 动态 SIP 软电话舱与满席候补 · `F-030` `<80ms` `WindowSetAlwaysOnTop` 跨桌面红线强置顶弹屏与 `GlassSlideToConfirm` 秒接 `uuid_bridge` · `F-031` 通中双轨 `<svg>` `<GlassCard live>` 折射与点选 `channel=1` 实时补证 · `F-032` 声纹门锁实时核验与 `protected_meta` 物理剥离解锁 · `F-033` 同源 React 19 挂载白标 `ds-bot/src/client`（零 `iframe`、零二次登录、实名盖戳） · `F-034` 协同群高危 MCP 主管滑轨 + `X-Tone-PoP` 审批锁 · `F-035` 通后分级 `briefs` `5m` 乐观锁回拨闭环 · `F-036` 瘦终端/VDI 轻量视图自动熔断与 `#112` 原生 CSS 双态门控 | `specs/05-ui-wails.md` §1~§2, §3.4<br>`specs/04-api-dsbot.md` §4~§5 |

### 2.2 跨泳道绝对一致的五大核心二进制与标识符契约

1. **全库 19 张表主键类型与分区键格式（`specs/01-db-store.md`）**：
   - 除 `outbox.id` 保持存量 `BIGSERIAL` 外，其余 **18 张表主键 `id` 与 `tenant_id` 100% 统一为 `TEXT NOT NULL`**（`tenant_id DEFAULT 'local'`）；
   - 三张范围分区表 `calls`（`RANGE (id)`）、`utterances`（`RANGE (call_id)`，**主键严格为 `(tenant_id, call_id, seq)`，零新增 `id` 列**）、`audits`（`RANGE (id)`）的生产主键统一由 `tone_id7()` 生成 **裸 36 位小写 RFC 9562 UUIDv7 `TEXT`**（如 `'0193c9a0-...'`），存量单测自由文本 ID（如 `'call_iso_01'`）自动落入 `tone_parts.*_default` 兜底分区；非分区新增表主键带语义短前缀（`usr_` / `dev_` / `lic_` + 36 位 UUIDv7）。
2. **51-bit `BCH(63,51,t=2)` 抗 G.711 水印大端位序（`specs/03-media-sip.md` §4.1）**：
   - `63-bit` 码字 = **`[3b ver=0b010 | 16b tenant_tag16 | 32b wm_tag32]`（51 bits 信息位，其中 48 bits 为机构+通话联合身份载荷）+ `12b bch_parity`**，其中 `calls.wm_tag32 = int32(BigEndian.Uint32(SHA256(tenant_id + "|" + call_id)[0:4]))`。
3. **`X-Tone-PoP` 6 行规范串与 `5s` 闪断宽限（`specs/02-auth-rea.md` §2.1）**：
   - `METHOD\nPATH_QUERY\nTS_MS\nNONCE_16B\nCONN_ID\nHEX_SHA256_BODY`；主动吊销/抢登/锁屏 `<50ms` 作废 `conn_id` 并 `ul.rm`；被动网络闪断给同 `(uid, did, ip)` `5000ms` 重连宽限；`:8081` 应急 Web 写操作以 `X-Tone-StepUp` 替代并记 `auth_factor='web_emergency_mfa'`。
4. **全仓极简正交包拓扑与固定工具名（`specs/00-index.md` §3~§4）**：
   - `cmd/{toned,toneapp}`（2 个可执行包）；
   - `internal/{sip,audio,seal,llm,speech,trunk,tenant,store,kb,mcp,outbox,seed,auth,api}`（**14 个单层包，严禁任何二级子目录**）；
   - `./ui`（统一前端工程，原厂只读 `src/components/liquid-glass/`）；
   - 10 个固定无状态 MCP 工具名：`bind_route, put_schema, put_guard, find_entry, get_schedule, put_schedule, save_record, send_sms, push_alert, queue_calls`；
   - 25 个标准 HTTP/领域错误码：唯一锚定 [`specs/04-api-dsbot.md` 第二节](specs/04-api-dsbot.md)。
5. **11 屏 + 锁屏幕布 WebGL2 安全预算硬顶（`specs/05-ui-wails.md` §2.3）**：
   - 依托重表单脱玻、清退 `GlassAccordion`、固定 `<GlassToaster maxVisible={1} gather={false} />`（`+1`）、`useGlassCanvas.ts` 原生共享控件画布（`1` Context，零 `three` 依赖）与 `ds-bot` 3 处隐藏 WebGL 物理短路，**全站 11 屏常驻 Context 压降至 `4 ~ 7` 个，极端叠加跨屏红线急单弹窗峰值锁死 `6 ~ 10 <= 12` 个**（距 `WKWebView` `16` 硬顶留足 `>= 37.5%` 安全裕度），配 `controls-gate.tsx` 根治 `#112` VDI 控件隐形。

---

## 第三章：Wave 2 总装终验八大自动化发布硬门禁

后续编码阶段须严格按 [`specs/00-index.md`](specs/00-index.md) 的 **`Wave 0（底座与 19 表冻结） -> Wave 1（Lane A～E 五泳道物理零交集并行研发） -> Wave 2（总装硬化与攻防实测）`** 推进，全部通过以下 **8 项自动化发布门禁** 方可签发生产交付：

1. **架构与供应链静态门禁全绿**：`./scripts/lint.sh` `exit 0`（零违禁词、零 `>20` 字符文件名、零二级子包、零核心医疗词、零原生表单提示属性词、零斜杠标题、零 `*.map` 泄漏、宿主 `ds-bot` `f45bf59` 零脏改、`dsbot.patch <= 400` 行零偏移应用、`esbuild` 产物过 Gate-5 负向哨兵零残留）。
2. **PG17 内核隔离与无损分区迁移测**：`go test -race -count=1 ./cmd/... ./internal/...` 在真实 PG17 + Redis 下 100% 通过——验证 `001_init.sql + 002_auth.sql` 同事务平滑升级、存量 `store_test.go` 自由文本 ID 落入 `*_default` 原样全绿、`tone_app` 跨租户读写 19 表（含月度子分区）`0` 穿透、`check_record_evidence()` 硬拒 `channel=0` 伪证据、`audits` 硬拒 `UPDATE/DELETE`、1 元余额 200 并发起呼零透支。
3. **反 REA 实战 `NOP` 爆破与叛徒追踪测**：模拟跳过 Ed25519 验签或篡改 `.lic` 任意 1 bit / 换非授权机器特征，断言 `UnsealBootstrap` 100% 无法解出任何有效 `.tonepack` Prompt 与内存 ONNX 会话；G.711 外呼音频 100% 盲提取出正确的 51-bit `[ver=2 | tenant_tag16 | wm_tag32]` 水印。
4. **断外网、虚拟化热迁移与时钟毒丸容灾测**：全断网校验虚拟化冷迁移命中槽 3 自动开启 `72h` 满血宽限不炸机；注入 `2036` 年未来时钟被 `ClampClock` 拦截不锁库；模拟过期 60 天进入 `L3` 后外部呼入总机与 `0.1s` 红线转人工 100% 畅通。
5. **硬件 PoP、还原型 VDI 防踢线与 `<50ms` 踢旧测**：异机重放 JWT 100% `401`；对通话中在线 VDI `slot_key` 伪造重发 `vdi-bind` 100% 返 `409 vdi_slot_busy` 零闪断；离席满 `180s` 100% 卸载 DOM 并释放席位 $N$（`IN_CALL` 通话中静置 `600s` 零误锁，满席解锁顺滑入 `standby_queued`）；异机抢登或吊销 `<= 50ms` Kamailio `ul.rm` 抹除旧注册。
6. **`ds-bot` 双向裁剪与防语音越狱测**：普通 `agent` 请求 `/api/bot` `state` 响应中未授权 Room 字节数为 `0`；请求 `provider-save / folder-list / api-set` 100% `403`；注入来电语音转写越狱指令无法执行任何容器 Shell 或绕过主管硬件签名触发 `queue_calls`。
7. **四维录音防拖库与 `<80ms` 红线强置顶性能测**：质检员 1 分钟连续快筛 40 通 `<=6s` 真秒挂单 `0` 误拦，而模拟慢速脚本对 `>=20s` 长通话连续 15 通截头拉 `<10s` 100% 触发 Step-up MFA 拦截；并发通话端到端语音首包 P95 `< 600ms`，命中红线词至托盘最小化 `toneapp` 强置顶弹屏展示前 `30s` 原话耗时 `<= 80ms`，溢出值班手机未按 `DTMF 1` 绝不误桥接语音信箱。
8. **Liquid Glass WebGL2 压降与 `#112` VDI 回退压力测**：Playwright 遍历 P1～P5 全部 11 屏（叠加通知与跨屏红线急单弹窗 + 10 Bot 协同群），断言活跃 WebGL2 Context 恒定 `<= 10`；在 `--disable-gpu` 软件渲染或注入 `loseContext()` 下 `< 50ms` 切入 `lite` 轻量视图，全部 `ToneSwitch / ToneCheckbox / ToneSlider` 100% 清晰可见零隐形、在途通话 `0` 丢包。
