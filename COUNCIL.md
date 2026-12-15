# Vox 产研与安全决策委员会攻防辩论与量化表决纪要（COUNCIL.md）

> **会议主持与终裁**：`Coordinator`（产研与安全决策委员会主席）  
> **参会委员**：`Agent-Recon`（源码取证列席）、`Agent-PM`、`Agent-Auth`、`Agent-Sec`、`Agent-UX`、`Agent-Arch`、`Agent-RedTeam`（6 席实名表决委员）  
> **表决时间**：2026-12-15  
> **事实依据**：《Vox 存量代码与 ds-bot 源码实地侦察审计报告（`AUDIT.md`）》及 `Liquid Glass UI` 官方引擎规范。

## 一、委员会运作机制与前置事实共识

本次委员会严格遵循「先实地取证、再多方案提案、经红队实战狙击修正、最后 6 席实名量化投票并由主席终裁」的四阶议事规程。全员确认以下由 `Agent-Recon` 查实的不可违背前置基线：
1. **存量基线**：`migrations/001_init.sql:1-425` 已有 15 张启用 `ENABLE + FORCE ROW LEVEL SECURITY` 的业务表（主键租户列均为 `tenant_id TEXT NOT NULL DEFAULT 'local'`）；`cmd/voxd/main.go:258-266` 仅挂载 `:8090` `/mcp` 与 `/healthz`；`scripts/lint.sh:93-139` 锁死单层 `internal/*` 包拓扑且禁止任何二级子包。
2. **`./ds-bot` 现状**：内嵌 `Fei-Craft/DS-Bot v0.4.12`（`HEAD f45bf59`）为单用户单工作区架构，`:3080` 与 `POST /api/bot`（`ds-bot/ds-bot/src/host/channel.js:34-67`）零多用户 RBAC，存在遥测（`telemetry.js:19`）、公网中继与个人社交登录（`phone.js:72`、`cloud-auth.js:17`）、GitHub 自动更新（`dsh-update.js:1-70`）、公网搜索（`cordis.patch.yml:11`）、跨群私聊 `brief` 串台（`chat-index.js:1750`、`groups.js:8834`）及 `danger-full-access` 无审批执行（`docker.patch.yml:7`）共 6 项非合规隐患；但其前端基于 `React 19.3.1`（`package.json:120`），请求 100% 收敛于 `src/client/api.js:5,18-32` 的 `fetch('api/bot')`，原生支持 Vite `resolveId` 原语接管（`app/vite.config.js:318-356`）。
3. **技术栈硬红线**：全栈纯 Go（`cmd/voxd` + `cmd/voxapp` 基于 **Wails v2** 原生桌面壳，零 Electron、零 Rust/Tauri、零 `iframe`），统一前端 `./ui` 采用 React 19 + Tailwind CSS v4 + 原厂只读 `Liquid Glass UI`（单屏活跃玻璃控件硬上限 `<= 12`）。

## 二、六大必决议题多方案比选、红队实战狙击与二轮修正全记录

### 议题 1：自研模块边界与管理后台载体形态

#### 1. 候选方案对比
- **Option A（胖桌面 + 独立超管 Web 双前端工程）**：按登录角色在 `voxapp` 桌面端动态解锁 M3 机构管理后台，另起一套独立前端工程开发 M2 平台运营总控台。*缺陷*：维护两套 UI 代码库导致契约易漂移；`onprem` 医院信息科在 Linux 运维跳板机上无法免安装客户端应急导入 `.lic`。
- **Option B（管理后台全独立 Web + 桌面端纯坐席）**：M2 与 M3 全部做成 Web 端，`voxapp` 仅保留 M4 一线坐席与协同台。*缺陷*：门诊护士长与呼叫中心主管兼具 M3 排期质检与高峰期 M4 红线兜底接听双重职责，被迫双端来回切换并占用双份连接。
- **Option C（单一 `./ui` 同源双构建 Target 自适应交付）**：同一套 `./ui` React 19 代码库通过 `VITE_TARGET=desktop | web` 同时构建输出：① `voxapp` 桌面端（内置 M1 认证 + M4 坐席协同台 + 按 RBAC 动态懒加载 M3 机构后台，编译期物理 Tree-shake 剔除 M2 平台超管代码）；② Web 管理端（`cloud` 承载 M2 平台运营总控台，`onprem` 提供免安装应急运维台）。

#### 2. `Agent-RedTeam` 实战狙击与提案方修正
- **红队狙击（残血浏览器漏接 `0.1s` 急诊单风险）**：若 `onprem` 下 `voxd:8080` 直接托管完整 Web 页面，科室护士贪图方便用 Chrome 打开 `:8080` 登录接单，将直接绕过 Wails 原生 OS 硬件密钥库 `X-Vox-PoP` 证明与 `WindowSetAlwaysOnTop` 强制置顶弹屏；一旦 Chrome 切后台写电子病历，Chromium 后台标签节流（Background Tab Throttling）会冻结定时器并挂起 WebAudio，导致胸痛 `0.1s` 红线急单静音漏接！
- **`Agent-PM` / `Agent-UX` / `Agent-Arch` 修正回应（全盘采纳）**：
  1. `VITE_TARGET=web` 编译期物理 Tree-shake 剔除全部 M4 坐席软电话摘机、WebRTC 注册与弹屏代码，浏览器物理不具备摘机接单能力；
  2. `onprem` 应急 Web 口严禁混挂 `:8080` 业务端口，独立绑定至 `127.0.0.1:8081`（或显式配置的 `VOX_MGMT_CIDRS` 信息科运维网段）；
  3. `voxd` 鉴权层对 Web 会话硬拦截 `agent` 与 `supervisor` 角色（返回 `403 desktop_client_required`），仅放行 `cloud` 的 `super_admin` 与 `onprem` 的 `org_admin / auditor`（强制 TOTP/WebAuthn MFA，`15m` 硬超时无 Refresh Token），且服务端拒绝向任何无硬件 `X-Vox-PoP` 签名的会话签发 SIP 凭证。

### 议题 2：`voxapp` 账号生命周期与首次连接旅程

#### 1. 候选方案对比
- **Option A（受限开放自注册 + 管理员审批）**：客户端保留注册入口，员工自填手机号/工号后待管理员审核。*缺陷*：暴露公网账号枚举与刷单攻击面，且医院内网无公网短信网关，违反电信实名反诈合规。
- **Option B（彻底取消自注册 · 纯 B2B 机构集中授权开通制）**：界面物理移除一切自注册与短信找回入口；`cloud` 由主平台企业实名签约联动开通机构与初始 `org_admin`，再由机构批量导入或对接 SSO/SCIM 分配坐席；`onprem` 首启零默认密码，凭宿主机 `0600` `/var/lib/vox/bootstrap.token` 一次性激活首任 `org_admin`，再导入或同步院内 LDAPS/AD/企微账号。
- **Option C（公开邀请链接员工自填激活）**：管理员生成通用邀请链接发至微信群由员工自填开通。*缺陷*：群链接外泄即导致非本院人员冒领坐席工号。

#### 2. `Agent-RedTeam` 实战狙击与提案方修正
- **红队狙击（跨三层 VLAN mDNS 100% 哑火 + 公用工位离席裸奔）**：
  1. `Agent-PM` 初稿 `F-001` 依赖 `_voxd._tcp.local.` mDNS 广播发现服务器，但三甲医院护士站（接入层 VLAN 20）与中心机房（核心层 VLAN 100）跨三层核心交换机与东西向防火墙，`224.0.0.251:5353` 组播包 100% 被丢弃！
  2. `onprem` 内网白名单工位机豁免手机 TOTP 后，三班倒公用电脑在护士抢救离席忘锁屏时，闲杂人员可直接翻看患者通话隐私，且工位保持“在线示闲”导致急诊电话派入空工位！
- **`Agent-PM` / `Agent-Auth` 修正回应**：
  1. 重构 `F-001` 为**跨三层 VLAN 四级瀑布发现链**：`P0` MSI/PKG 安装包静默注入系统只读 `endpoint.json`（含院内 Root CA 指纹固定，双击零输入直达登录） -> `P1` 读取网卡 DHCP DNS Search Suffix 探测 `_voxd._tcp.<domain>` SRV 记录 -> `P2` 8 位带 CRC8 校验的离线算术短码 / `cloud` 机构短码 -> `P3` 同子网 mDNS 末位兜底；
  2. 新增 **Wails 原生键鼠无操作 `180s` 自动锁屏遮罩 + 离席自动示忙**：通过 macOS `CGEventSourceSecondsSinceLastEventType` / Windows `GetLastInputInfo` 监测空闲；**非通话态（`!IN_CALL`）无操作满 `180s` 或系统锁屏瞬间**（通话进行中自动冻结计时器防误锁），立即拉起遮罩清空敏感 DOM、同步上报 `presence=away_locked` 切软电话示忙，支持原工号 PIN 秒解或接班人一键切号；Access Token 仅驻留 Go 内存，零 `localStorage` 落盘。

### 议题 3：`ds-bot` 原生鉴权收编与 `voxd` 单一身份权威架构

#### 1. 候选方案对比
- **Option A（侵入改造 `ds-bot` Node 内部多用户表与 RBAC）**：在 Node 侧重写登录、会话与权限表。*缺陷*：改动超数千行，破坏 `./ds-bot` 上游干净只读基线且与 PG `vox` 产生双身份源脑裂。
- **Option B（物理封闭 `:3080/:17830` + 同源挂载 UI + `voxd:8080/api/bot` 双向零信任网关 + `dsbot.patch` 净身）**：容器不向宿主机暴露 `:3080/:17830`；`./ui` 同源编译 `ds-bot/src/client` 并劫持 `src/client/api.js:5` 将全部 `POST /api/bot` 发往 `voxd` 鉴权网关；后端机器调用走内网 `:17830` `dsb_live_` 令牌（剥离 `Origin` 头契合 `api/auth.js:831`）。
- **Option C（`iframe` 嵌套 `:3080` + Launch Token 透传）**：*一票否决*——直接违背“零 `iframe`”架构基线且 `:3080` 暴露给客户端可被直调越权。

#### 2. `Agent-RedTeam` 实战狙击与提案方修正
- **红队狙击（`case 'state'` 全院群名泄密 + 附件直取 + 电话语音 ASR 越狱击穿 `danger-full-access`）**：
  1. `channel.js:1081` 的 `case 'state'` 默认把 `$DSH_HOME/bot/state.json` 全工作区所有群聊标题、成员与最新摘要一次性返回前端，普通坐席抓包即可偷窥院领导群与其他科室专案群；`file-download` / `image` 未校验房间归属；
  2. `docker/docker.patch.yml:7-12` 默认 `danger-full-access` + `approval: never`，外部来电者口述越狱指令经 ASR 转写喂入群聊 Bot 后可无审批读取容器敏感文件并外发！
- **`Agent-Auth` / `Agent-Sec` 修正回应**：
  1. **进出双向网关裁剪**：`voxd:8080/api/bot` 入向按 `Default-Deny` 五角色矩阵拦截 130+ `endpoint` 并注入权威 `[Actor: 姓名 (uid) | Role]`；**出向拦截 `state` 与事件流 JSON，按当前坐席 `allowed_room_ids` 物理裁剪无权访问的 Room 节点**；拦截 `file-download / image / stage-file` 校验房间级 HMAC 签名与成员关系；
  2. **彻底拔除高危执行权与不可信转写隔离**：`deploy/dsbot.patch`（`<=400` 行）一次性切净 6 处隐患，并将 `docker.patch.yml` 锁死为无 Shell、无任意路径读写的只读受控沙箱；客户通话转写强制包裹带会话随机盐的 `<untrusted_transcript>` 标签，凡外部语音事件触发的自动推理轮次在 `:8090/mcp` 侧硬禁高危写/外呼操作（须生成前端确认卡由坐席实时点击签发 `X-Vox-PoP` 放行）。

### 议题 4：机构授权（Licensing）、设备绑定（PoP）与断网容灾（含实战模拟 ② & ③）

#### 1. 候选方案对比
- **Option A（固定硬件强绑 Pinned Devices）**：买 $N$ 席仅允许固定绑死 $N$ 台电脑。*缺陷*：医院三班倒或设备送修换机即卡死业务。
- **Option B（纯浮动并发席位 Floating Seats）**：不限安装电脑台数，仅限同时在线 $N$ 人。*缺陷*：SaaS 客户买 3 席装 50 台员工家里私机轮流拉录音，离职无法物理封锁终端。
- **Option C（受信设备白名单池上限 $M$ + 活跃并发席位租约 $N$ 双层混合模型）**：机构最多准入 $M$ 台硬件公私钥绑定终端（非导出 ECDSA P-256 私钥请求级 `X-Vox-PoP`），同一时刻最多允许 $N$ 个并发在线话务席位（Redis ZSET 租约锁），叠加 `onprem` 离线 `.lic` Ed25519 验签与 4 级优雅降级。

#### 2. `Agent-RedTeam` 实战模拟 ② & ③ 狙击与提案方修正
- **实战模拟 ②（医院断外网 72h + ESXi vMotion 热迁移 + NTP 跳变 2036 年未来时间毒丸）**：
  - *攻击*：医院虚拟机凌晨 vMotion 跨代迁移改变 CPUID 与虚拟 MAC 会击穿纯物理机 `4-choose-3` 锚点导致停服；NTP 故障短暂跳到 `2036 年` 若直接写入 `licenses.max_seen_at`，调回 `2026 年` 后会永久误判“恶意时钟回拨”锁死系统！
  - *修正*：① `.lic` 支持 `profile: baremetal | virtualized`，虚拟化模式绑定 **SMBIOS System UUID + 数据卷 FS UUID + PG `system_identifier`** 稳态锚点，并设 **72 小时迁移漂移宽限槽**（仅命中 2 锚点时维持全功能运行 72h 并置顶橙色告警供信息科换证，绝不停服）；② 引入 **`ClampClock` 单调时钟限速门**：推进 `max_seen_at` 前比对 `CLOCK_MONOTONIC` 单调流逝毫秒数，墙上时钟单次正向暴冲超单调增量 `+10min` 一律拒写高水位并告警校准 NTP，辅以厂商一次性 Ed25519 `clock_reset_grant` 应急纠偏码。
- **实战模拟 ③（SaaS 租户局域网 PoP 代签反向代理 + SIP `900s` 挤号双路并发白嫖）**：
  - *攻击*：1 台已绑电脑架设反向代理替内网 50 台浏览器代签 `X-Vox-PoP`；同账号在电脑 B 挤掉电脑 A 后，电脑 A 已拿到的 `900s` SIP 短期凭证仍可在 Kamailio 接打电话白嫖双并发！
  - *修正*：① `X-Vox-PoP` 签名强制绑定当前独占主控 WSS 连接 `conn_id`（每席位租约硬锁单条存活 WSS 连接与单一 WebRTC DTLS 指纹，并发多路重放即熔断）；② SIP 动态凭证 TTL 压至 **`90s`**，且互挤、锁屏或吊销时 `voxd` 在 **`50ms` 内**同步调 Kamailio RPC `ul.rm` + `dlg.end_dlg` 抹除旧注册绑定，双开白嫖窗口归零。

### 议题 5：对抗 AI 逆向智能体（REA）纵深防御架构（含实战模拟 ①）

#### 1. 候选方案对比
- **Option A（剥离符号 + UPX 压缩壳 + 布尔分支检查）**：REA 自动脱壳 + `GoReSym` 恢复符号 + 单条 `NOP` 补丁 3 分钟告破。
- **Option B（全量指令虚拟化 VM 壳 + 实时音频流全程内存加解密）**：指令膨胀数十倍，引发 CGO 栈扫描异常与 20ms RTP 抖动断音。
- **Option C（客户端零核心资产 + 单层分治 `garble` + HKDF-SHA256 密码学强耦合 + 瞬时流式解封 + 16-bit 叛徒追踪水印）**：客户端 100% 不驻留模型、水印矩阵、Prompt 与中继密钥；服务端用宿主机锚点与规范化授权声明 $C_{\text{canon}}$ 经 `HKDF-SHA256` + `XChaCha20-Poly1305(AAD=C_canon)` 解封资产主种子 $M_{\text{asset}}$，启动 `<15ms` 一次性派生工作密钥，20ms 实时语音热路径开销严格为 `0.00ms`。

#### 2. `Agent-RedTeam` 实战模拟 ① 狙击与提案方修正
- **实战模拟 ①（门禁死刑拦截 + 已授权甲医院宿主机 `root` 抠内存跨院倒卖 + 客户端伪哈希自检）**：
  - *攻击*：`Agent-Sec` 初稿提议的 `internal/seal/keying` 等二级子包直接违反 `scripts/lint.sh:116` `Gate-1` 禁令；不良集成商握有正规授权甲医院宿主机 `root`（`CAP_SYS_PTRACE` 无视 `PR_SET_DUMPABLE=0`），在启动后直接 `gcore` 读 `/proc/<pid>/mem` 抠出全量明文 `.voxpack` Prompt 与矩阵去乙医院 Patch 加载器白嫖十家医院；客户端自算二进制 SHA256 回传可被 REA 5 秒伪造！
  - *修正*：
    1. **100% 压平为单层包分治混淆**：零二级子目录，Wails 绑定门面置于 `cmd/voxapp/bind.go`；`GOGARBLE` 对 `vox/internal/auth,vox/internal/seed` 开启 `-literals -seed=...`，对 `vox/internal/seal` 仅开符号混淆（**禁开 `-literals`** 保 20ms DSP 零分配），排除 `mcp / store / audio` 确保反射与 CGO 100% 稳健；
    2. **瞬时流式解封 + 16-bit 声学与句法双模叛徒追踪（Traitor Tracing）**：废除启动期全量明文 Prompt 常驻 Go GC 堆，密文驻留 `mlock + MADV_DONTDUMP` 匿名页，仅在 `voxd:18080` 构造上游 LLM 请求的 `<0.2ms` 窗口内按需瞬时解封单轮 Prompt 写入 TLS 缓冲后立即清零（`ds-bot` 磁盘零明文）；签发期将甲院唯一 `tenant_tag16` 不可逆编入 `600-2600Hz` QIM 正交子带微相角与 Prompt 同义句法指纹，乙院盗版运行任意外呼一经录音采样即可密码学盲提取锁定甲院泄密源头；
    3. **诚实客户端边界**：撤除客户端伪哈希自检，安全根锚定于非导出硬件密钥 `X-Vox-PoP`、WebAudio `384KB` 内存滑窗零落盘解密播放（失焦/登出立即 `fill(0)`）及服务端异常拉取速率熔断。

### 议题 6：增量数据库表结构、包拓扑与 WebGL2 画布预算终审（含实战模拟 ④）

#### 1. 候选方案对比
- **Option A（`TEXT` 租户键同构 + 新增 `users, devices, licenses, audits` 4 张单字表共 19 表 + 14 单层 `internal/*` 包 + 5 标准角色）**：零破坏兼容 `001_init.sql` 存量 15 表；`devices` 行级内聚 `rt_sha256` 与 `sess_ver` 免建高频写膨胀的独立会话表；`vox_sys NOLOGIN BYPASSRLS` 窄口 `SECURITY DEFINER` 函数闭环登录前预检与强制留痕跨租户管理。
- **Option B（新增 8+ 细碎关联表或改用 `UUID` 租户键）**：跨多层 JOIN 拖慢 RLS，且 `UUID` 与存量 `TEXT` 主键不兼容。
- **Option C（不建新表全塞 `tenants.meta JSONB`）**：更新登录态争抢 `tenants` 行锁阻塞微元计费事务，无法实施防篡改追加审计。

#### 2. `Agent-RedTeam` 实战模拟 ④ 与 SQL 炸库狙击及提案方修正
- **红队狙击**：
  1. **外键类型炸库**：抓获 `Agent-Arch` 初稿 DDL 误写 `tenant_id UUID REFERENCES tenants(id)`，与存量 `001_init.sql:5` `tenants(tenant_id TEXT)` 冲突必致迁移崩溃，且各专家角色枚举不一；
  2. **实战模拟 ④（`ds-bot` 隐藏 WebGL 上下文 + 千行表切换引爆 16 上下文白板崩溃）**：`Agent-UX` 漏算了 `ds-bot/ds-bot/src/client/avatar/live.js`（动态 WebGL 头像）、`maplibre-gl`（`package.json:118`）与 `widget-cell.js`，6 个 Bot 群聊叠加玻璃控件即突破 `WKWebView` 16 上下文上限触发 `webglcontextlost` 导致顶栏急诊按钮变白块！
- **`Agent-Arch` / `Agent-Auth` / `Agent-UX` 修正回应**：
  1. 全库 19 张表统一 `tenant_id TEXT NOT NULL DEFAULT 'local'` 与复合外键 `(tenant_id, ...)`；统一全栈 5 角色枚举 `'super_admin' | 'org_admin' | 'supervisor' | 'agent' | 'auditor'`（PG 约束硬禁 `tenant_id='local'` 出现 `super_admin`）；
  2. 在 `./ui/vite.config.ts` 的 `resolveId` 中**物理短路 `avatar/live.js`、`maplibre-gl`、`widget-cell.js` 为 `0` WebGL 静态矢量垫片**，将 P3 协同台玻璃控件峰值进一步压至 `9` 个（全站 11 屏峰值均 `<= 11`）；前端入口挂钩 `HTMLCanvasElement.prototype.getContext` 硬计数器（开发/E2E 超限即红屏阻断 CI，生产遇 `webglcontextlost` 或前台 `FPS < 24` 满 `3s` 即时无感热切 `lite` 轻量视图）。

## 三、六席专家实名量化投票汇总矩阵与主席终裁拍板

> **主席程序性纠偏记录**：`Agent-Auth` 在二轮选票附注中出现两处术语笔误（① 在议题 1 备注误写 `Tauri` 字样，违背“纯 Go `Wails v2` · 零 Rust/Tauri”冻结基线；② 将议题 5/6 选项字母错位标为 `Option B` 但实质内容完全对应密码学强耦合+SBC 边缘隔离及 `TEXT` 复合外键 19 表收敛方案）。经主席核对各委员提交的技术正文，现将 6 席真实选票与评分（满分 10 分，红队打分为修正前基准警示分并附强制放行条件）客观汇总如下：

| 必决议题 | `Agent-PM` | `Agent-Auth` | `Agent-Sec` | `Agent-UX` | `Agent-Arch` | `Agent-RedTeam` | 平均得分与票型 | **主席（`Coordinator`）最终拍板裁决** |
| :--- | :--- | :--- | :--- | :--- | :--- | :--- | :--- | :--- |
| **议题 1：模块边界与后台载体** | **Option C**<br>`9.5` | *桌面轻壳+同源 `./ui`*<br>`9.0` (纠偏锁死 Wails) | **Option C**<br>`9.5` | **Option C**<br>`9.5` | **Option B/C**<br>`9.6` (同源 `./ui`) | **Option C (修正)**<br>`6.5` (附隔离令) | **8.93 / 10**<br>`6/6` 共识同源 `./ui` | **拍板 Option C（红队加固版）**：纯 Go `Wails v2` `cmd/voxapp` + 单一 `./ui` 双 Target 构建；`VITE_TARGET=web` 物理剥离 M4 软电话摘机，`onprem` 应急 Web 独立绑 `:8081`/`mgmt_cidrs` 并硬拒坐席 Web 登录。 |
| **议题 2：账号周期与首连旅程** | **Option B**<br>`10.0` | **Option B+C 会话**<br>`10.0` | **Option B**<br>`10.0` | **Option B**<br>`9.5` | **Option B**<br>`9.3` | **Option B (去mDNS)**<br>`5.5` (附锁屏令) | **9.05 / 10**<br>`6/6` 全票取消自注册 | **拍板 Option B（B2B 集中开通 + 四级跨 VLAN 发现 + 离席锁屏）**：零开放注册；`15m` EdDSA JWT + 硬件 PoP 刷新 + `auth_ver` 秒踢；MSI/PKG `endpoint.json` -> DNS SRV -> 8 位短码 -> mDNS 兜底；非通话态 `180s` 自动锁屏联动示忙。 |
| **议题 3：`ds-bot` 鉴权与防串台** | **Option B**<br>`9.5` | **Option B**<br>`10.0` | **Option B**<br>`9.5` | **Option B**<br>`10.0` | **Option B**<br>`9.5` | **Option B (全收编)**<br>`5.0` (附出向裁剪) | **8.92 / 10**<br>`6/6` 全票网关收编 | **拍板 Option B（双向零信任网关 + 6 刀源码净身）**：封闭 `:3080/:17830`；同源挂载 `src/client`；`voxd:8080/api/bot` 入向 5 角色 RBAC + 出向 `state`/附件按 Room ACL 物理裁剪；`dsbot.patch` 切净 6 暗桩与高危执行工具。 |
| **议题 4：授权、PoP 与断网容灾** | **Option C**<br>`10.0` | **Option C**<br>`10.0` | **Option C**<br>`9.5` | **Option C**<br>`9.5` | **Option C (ZSET)**<br>`9.8` | **Option C (容灾版)**<br>`6.0` (附宽限与踢线) | **9.13 / 10**<br>`6/6` 全票双层混合锁 | **拍板 Option C（$M$ 受信硬件池 + $N$ 并发席位 + 虚拟化宽限 + 4 级不锁死急诊降级）**：OS 非导出密钥绑定 `conn_id` 签发 `X-Vox-PoP`；`90s` SIP 凭证 + `50ms` Kamailio `ul.rm` 同步踢旧；支持虚拟化 72h 迁移宽限与 `ClampClock` 防 2036 毒丸，过期永不阻断呼入与红线转人工。 |
| **议题 5：对抗 AI 逆向（REA）** | **Option C**<br>`9.0` | *边缘隔离+强验签*<br>`9.0` | **Option C**<br>`9.5` | **Option C**<br>`9.0` | **Option C (零热耗)**<br>`9.6` | **Option C (压平版)**<br>`4.5` (附追踪水印) | **8.43 / 10**<br>`6/6` 全票密码学耦合 | **拍板 Option C（零客户端资产 + 单层分治 `garble` + HKDF 耦合 + 瞬时解封 + 16-bit 叛徒追踪）**：零二级子包；`XChaCha20-Poly1305(AAD=C_canon)` 解封资产种子防 `NOP`；`:18080` `<0.2ms` 瞬时注入 Prompt；每院 `tenant_tag16` 声学/句法水印锁死跨院倒卖；20ms 热路径 `0.00ms` 损耗。 |
| **议题 6：增量表、包拓扑与画布** | **Option A**<br>`9.5` | **Option A (19 表)**<br>`10.0` | **Option A**<br>`9.5` | **Option A**<br>`9.5` | **Option A**<br>`9.7` | **Option A (修正版)**<br>`4.0` (附 TEXT 与禁头像) | **8.70 / 10**<br>`6/6` 全票 19 表 + 14 包 | **拍板 Option A（19 张 `TEXT` 同构 RLS 表 + 14 单层包 + `<=12` 玻璃硬闸门）**：保留存量 15 表并升级微元与分区，新增 `users, devices, licenses, audits`；受控新增 `cmd/voxapp` 与 `internal/{auth,api}`；短路 `ds-bot` 隐藏 WebGL 源并加 `getContext` 计数熔断。 |

## 四、红队 15 项强制放行条件合入 `SPEC.md` 闭环核验单

主席确认，`Agent-RedTeam` 提出的全部 15 项一票否决级强制整改令已 100% 转化为《终版权威开发规格书（`SPEC.md`）》的刚性契约：
1. `VITE_TARGET=web` 物理剥离 M4 软电话摘机模块，`onprem` 应急 Web 独立绑定 `:8081` / `mgmt_cidrs` 并硬拒坐席登录；
2. 废除 mDNS 首选幻想，落地 `endpoint.json` 静默预置 -> DNS SRV -> 8 位离线短码 -> mDNS 四级发现链；
3. Wails 原生监测非通话态 `180s` 键鼠空闲自动锁屏并同步切 `away_locked` 示忙（通话中自动冻结计时器）；
4. `voxd:8080/api/bot` 对 `channel.js:1081` `state` 出向响应按 `allowed_room_ids` 物理裁剪；
5. `file-download / image / stage-file` 强制校验房间级 HMAC 与成员 ACL；
6. `deploy/dsbot.patch` 彻底拔除 `danger-full-access`、Shell/任意文件工具与 `computer/index.js`，通话转写包裹 `<untrusted_transcript>` 且自动轮次禁写操作；
7. `.lic` 区分 `baremetal` 与 `virtualized` 稳态锚点并内置 72 小时迁移宽限槽，免疫医院虚拟机热迁移炸机；
8. `licenses.max_seen_at` 接入 `CLOCK_MONOTONIC` 正向暴冲限速门 `ClampClock`，免疫 2036 年 NTP 抽风毒丸；
9. `X-Vox-PoP` 强绑定独占 WSS `conn_id`，粉碎局域网 1 机代签 50 浏览器反向代理；
10. Kamailio SIP 动态凭证压至 `90s`，互挤/锁屏/吊销 `50ms` 内同步 RPC `ul.rm` 抹除旧注册；
11. 全仓严禁二级 `internal/*` 子目录，压平为 14 个单字包，分治配置 `GOGARBLE` 保 20ms DSP 零分配；
12. `voxd:18080` 按需 `<0.2ms` 瞬时解封单轮 Prompt 立擦，叠加 `tenant_tag16` 声学与句法双模叛徒追踪水印反制 `root` 抠内存倒卖；
13. 撤除客户端伪哈希自检，安全根锚定 OS 非导出硬件私钥 PoP + WebAudio `384KB` 滑窗零落盘播放 + 服务端拉取速率熔断；
14. 全库 19 表 100% 统一 `tenant_id TEXT NOT NULL DEFAULT 'local'` 复合外键与 5 标准角色枚举；
15. Vite `resolveId` 物理短路 `ds-bot` 的 `avatar/live.js`、`maplibre-gl`、`widget-cell.js` 隐藏 WebGL 源，入口挂载 `getContext` 活跃上下文硬计数与自动 `lite` 降级。

## 五、二轮五项深层隐患攻防复议、红队狙击与量化终裁

基于外部交叉审计质询与 `Agent-Recon` 二轮补充只读取证（见 `AUDIT.md` 第四章），委员会重新召集全部 6 席表决委员（`Agent-PM`、`Agent-Auth`、`Agent-Sec`、`Agent-UX`、`Agent-Arch`、`Agent-RedTeam`）对五项跨模块深层隐患展开第二轮多方案比选、红队二阶穿刺与实名量化投票。

### 5.1 复议 A：PG17 存量 15 表向 19 表 + 月度共址分区的零损演进路径

1. **候选方案对比**：
   - **Option A（直接改写 `001_init.sql` 为 `UUID` 主键或按 `created_at` 范围分区）**：*否决*——`store_test.go:230,267` 已硬编码写入 `"call_iso_01"` 等非 UUID `TEXT` 主键，改 `UUID` 当场炸单测；若按 `RANGE (created_at)` 分区，PG17 强制 `calls` 主键扩为三列 `(tenant_id, id, created_at)`，导致 `utterances(:219)`、`records(:232)`、`briefs(:247)` 的双列复合外键 `REFERENCES calls(tenant_id, id)` 因缺少双列唯一约束直接迁移报错。
   - **Option B（`002_auth.sql` 同事务影子置换 + 36 位小写 UUIDv7 `TEXT` `RANGE(id/call_id)` 共址分区 + `*_default` 原子抽离回插 + 子分区独立 `FORCE RLS`）**：保留 `001_init.sql` 零改动，在 `002_auth.sql` 同一迁移事务内暂卸 3 条关联外键、重命名旧表 `*_heap`、重建 `TEXT` 范围分区父表及当月/未来 3 个月子分区与 `*_default` 兜底分区、逐个子表独立开启 `ENABLE + FORCE RLS`、回灌数据并恢复双列外键与 `check_record_evidence()`。
   - **Option C（放弃原生分区，维持普通堆表 + 定时 `DELETE` 清理）**：*否决*——海量 `utterances` 与 `audits` 批量 `DELETE` 引发严重 MVCC 表膨胀与实时通话期 I/O 抖动。
2. **`Agent-RedTeam` 二阶狙击与强制修正**：
   - **狙击 ①（`utterances` 主键列名漂移）**：抓获 `Agent-Arch` 一轮草案笔误将 `utterances` 主键写成 `(tenant_id, call_id, id)`，而存量 `001_init.sql:218` 与 `store_test.go:281` 实为 `(tenant_id, call_id, seq)`！
   - **狙击 ②（`DEFAULT` 分区滞留行锁死跨月建表）**：若跨月建分区稍有延迟或宿主机停机跨月重启，一旦新月度 UUIDv7 行先落入 `calls_default`，PG17 执行 `CREATE TABLE ... PARTITION OF` 会直接抛出 `updated partition constraint for default partition would be violated` 死锁！
   - **委员会采纳加固**：① 严格锁定 `utterances` 主键为 `(tenant_id, call_id, seq)`（零新增 `id` 列）；② `vox_id7()` 统一生成标准 36 位小写 RFC 9562 UUIDv7 `TEXT`（如 `'0193c9a0-...'`，ASCII 字典序严格等于毫秒时间序，单测 `'call_iso_01'` 因 `'c' > '0'` 自然落入 `*_default`）；③ 3 条引用 `calls` 的双列外键声明为 `DEFERRABLE INITIALLY IMMEDIATE`，`vox_sys.sys_ensure_monthly_partitions()` 预建未来 3 个月分区时，在单事务内执行 `SET CONSTRAINTS ALL DEFERRED` -> `WITH moved AS (DELETE FROM vox_parts.*_default WHERE key >= $low AND key < $high RETURNING *)` 抽离滞留行 -> 建月度子表并显式执行 `OWNER TO vox_migrator` + `ENABLE & FORCE RLS` + `CREATE POLICY` -> 回插 `moved` 行。

### 5.2 复议 B：医院非持久化还原型 Pooled VDI 云桌面下的设备池 $M$ 防耗尽机制

1. **候选方案对比**：
   - **Option A（缩短离线设备 TTL 如 `24h` 自动清退）**：*否决*——误杀周末/节假日停诊的正常物理工位，节后开诊全院重走审批造成拥堵，且个人漫游盘软私钥可被拷出违背不可导出原则。
   - **Option B（识别虚拟化特征后豁免 `devices` 准入，退化为纯并发 $N$）**：*否决*——客户端自报 VDI 特征可被 REA 轻易伪造，院外私机可无限接入洞穿设备白名单池 $M$。
   - **Option C（专网池化密封凭据 + 进程锁页内存瞬态 P-256 `X-Vox-PoP` + 逻辑槽位 `slot_key` 存活栅栏原地换绑）**：母盘注入受控 VDI 池密封凭据，每次凌晨还原开机在 `mlock`/`VirtualLock` 锁页内存实时生成零落盘 ECDSA P-256 密钥对执行全强度 `X-Vox-PoP` 签名，并以 `(tenant_id, slot_key)`（`kind='vdi_ephemeral'`）原地幂等换绑昨日失效公钥（新增行数恒为 `0`）。
2. **`Agent-RedTeam` 二阶狙击与强制修正**：
   - **狙击（无 AD 域工作组云桌面伪造 `CLIENTNAME` 踢真护士下线 DoS + 公网 SaaS 滥用）**：国内医院大量深信服/Citrix 云桌面无 AD PKI 机器证书；若内网中毒终端提取母盘池凭据并伪造 `CLIENTNAME=NURSE-01` 发起 `UPSERT`，将把正在接听急诊电话的真护士原地覆盖踢断线！且公网 `EDITION=cloud` 若开放 `vdi_cidrs` 极易被伪造。
   - **委员会采纳加固**：① **版本与网段硬隔离**：`EDITION=cloud` 编译与运行期硬禁 VDI 浮动池；仅 `EDITION=onprem` 凭离线 `.lic` 签发的 `vdi_slots`（`<= M`）配额且服务端观测 TCP 源 IP 命中 `vdi_cidrs` 专网白名单时启用；② **存活栅栏防踢线 DoS**：重绑 `(tenant_id, slot_key)` 前强制核查槽位存活态——凡存在活跃主控 WSS、在途 SIP 通话或 `90s` 内有效心跳租约，一律硬拒覆写并返回 `409 vdi_slot_busy` 写入高危 `audits` 告警；仅当旧会话已正常登出、凌晨还原断连超时 `> 90s` 或 `org_admin` 显式强踢后方可原地覆写新公钥。

### 5.3 复议 C：多班倒共享工位 `180s` 离席锁屏、解锁凭据与异机抢登状态机闭环

1. **候选方案对比**：
   - **Option A（`users` 表增设 `pin_hash` 列 + 纯前端 CSS 遮罩）**：*否决*——增加表维护与重置成本，短静态 PIN 易被肩窥，且前端 DOM 未卸载存在内存窥探与纯 SSO 账号无密码冲突。
   - **Option B（非通话空闲 `180s` 直接销毁全部会话强制重走冷登录）**：*否决*——医生/护士查体 3 分钟即丢失未提交跟进备注并被迫重走完整 OIDC/扫码，高频打断临床作业。
   - **Option C（废除悬空 PIN 直验 `users.pwd_hash`／SSO 首登自设当班内存码 + 视图全卸载与 Wails Go 内存 `<2KB` 加密暂存 + 满席位候补只读解锁态）**：零数据库扩列，锁屏即卸载业务 DOM 并释放并发席位 $N$，闭环处理同人解锁、同机接班切号、异机抢登与满席位解锁四大分支。
2. **`Agent-RedTeam` 二阶狙击与强制修正**：
   - **狙击（随机码不可记忆 + 草稿存毁打架 + 解锁遇满 $N$ 席黑屏死锁）**：否决 `Agent-Auth` 初稿“系统随机生成 6 位解锁码”（员工未自设无法记住）；统一 `PM` 与 `UX` 草稿分歧；补齐解锁瞬间机构并发席位 $N$ 已满时的出路。
   - **委员会采纳加固**：① **凭据零悬空**：本地密码用户直验 `users.pwd_hash`；纯 SSO/企微用户采用**首登自设 4～6 位当班内存解锁码**（Argon2id 摘要仅存 Redis 当班会话态，随 `rt_sha256` 销毁）或企微/OIDC 快捷重验；② **DOM 零残留 + 宿主密存短草稿**：切入 `away_locked` 时 100% 卸载 React 业务路由树、`.fill(0)` 清零 `384KB` WebAudio 滑窗、主动 `ZREM` 归还 Redis 席位 $N$ 并在 `50ms` 内调 `ul.rm` 摘除 SIP；仅将 `<2KB` 未提交 `briefs` 跟进备注用临时密钥 AES-256-GCM 加密封存于 `cmd/voxapp` Go 宿主内存（**仅同 `user_id` 解锁恢复；一旦同机点击「接班切换账号」、收到异机抢登 `SESSION_SUPERSEDED` 或连续 3 次输错口令，Go 内存立即物理覆写归零并退回 P1 冷登录页**）；③ **满 $N$ 席防死锁**：解锁验密成功但并发席位 $N$ 已满时，返回 `200 OK (seat_state='standby_queued')` 揭开锁屏幕布进入**「已解锁·席位候补只读暂存态」**（允许先保存归档恢复的草稿、查阅协同群，软电话置候补排队禁摘机）。

### 5.4 复议 D：呼叫中心高频秒挂抽检场景下的录音流防拖库分级风控模型

1. **候选方案对比**：
   - **Option A（单纯将阈值从 `20 通/60s` 粗放上调至 `100 通/60s`）**：*否决*——慢速爬虫按 `18 通/min` 持续拉取 10 分钟长录音，单夜仍可零告警盗走 `8,000+` 通完整病历音频。
   - **Option B（每满 20 通强制弹出图形验证码）**：*否决*——严重打断质检员键盘上下键连续快筛空号/秒挂批次的作业心流。
   - **Option C（四维分级风控：解密音频时长预算桶 + 单席双并发流硬锁 + 按 `calls.duration_sec` 剥离真秒挂与长单截头嗅探 + 实质 `call_id` 滑窗配额与 Step-up 柔性熔断）**：从音频物理时长、并发流密钥吊销、完播率截头特征与去重实质单量四维精准区分人工快筛与脚本拖库。
2. **`Agent-RedTeam` 二阶狙击与强制修正**：
   - **狙击（8 小时高斯随机停顿「截头嗅探」慢速爬虫）**：拟人脚本特意加入高斯随机间隔（伪造 $CV > 0.25$），对每通长对话仅拉取前 `6s`（患者开场自报姓名与病情主诉）即断流切单，按 15 通/分连跑 8 小时夜班，完全不超 `300s/min` 时长桶却能偷走 `7,200` 名患者实名病情录音！同时若一刀切封杀“拉取 `<10s`”又会误杀本来总长就 `<=6s` 的真秒挂单！
   - **委员会采纳加固**：① **并发与时长桶**：单 `conn_id` `MaxStreams = 2`（签发第 $K$ 通流密钥时服务端自动销毁第 $K-2$ 通密钥），解密音频累计时长上限 `<= 300s / 60s`、`<= 3600s / 1h`；② **真秒挂豁免 vs 长单截头嗅探熔断**：凡 `calls.duration_sec <= 6` 的真秒挂/空号单播完豁免截头计数且去重单号权重按 **`0.15`** 折算（人工每分钟快切 60 通秒挂单 0% 误伤）；凡 `calls.duration_sec >= 20` 的实质长通话在拉取 `< 10s`（且完播率 `< 30%`）即断流切单，`15m` 滑窗内累计达 `15` 通立即判定「截头嗅探异常」触发 Step-up MFA + Wails 前台焦点核验；③ **实质单量硬顶**：`duration_sec > 6` 的独立去重 `call_id` 滑窗默认 `<= 120 通/h`、`<= 300 通/24h`（专项全量盘点须凭 `org_admin` 签发限时 `qa_batch_grant` 审计提额）。

### 5.5 复议 E：后台重表单页 WebGL2 安全余量压降、`#112` VDI 根治与 `dsbot.patch` 防腐烂机制

1. **候选方案对比**：
   - **Option A（后台全面弃用 Liquid Glass / 吞并 `ds-bot` 源码删 `.git`）**：*否决*——割裂全站视觉交互体验，且破坏 `./ds-bot` `f45bf59` 原厂干净可审计基线。
   - **Option B（维持重表单 `11` 表面靠超限被动强切 `lite` / `.gitmodules` 原地 `git apply --3way`）**：*否决*——叠加默认 Toaster 展开（`+6`）与跨屏红线弹窗（`+2`）冲至 `18 > 16` 会先闪白板再降级，且无法解决 `#112` VDI 开关隐形；`--3way` 模糊打补丁存在行号偏移漏切暗桩风险。
   - **Option C（重表单脱玻压降至常驻 `4~7` 峰值 `<=10` + `useGlassCanvas.ts` 原生共享画布核算 + `#112` `webglReady` 探针原生 CSS 门控 + `.gitignore` `/ds-bot/` 隔离与三明治哈希锁）**：从架构根源留足 `>=37.5%` WebGL2 安全裕度并锁死补丁零偏移与产物零残留。
2. **`Agent-RedTeam` 二阶狙击与强制修正**：
   - **狙击**：纠偏 `Agent-UX` 初稿误将 `Liquid Glass v3.0.19+` 原生 WebGL2 共享控件画布写成旧版 `Three 共享画布`（严禁引回 `three` 依赖），并抓获 P2 坐席台漏算 `F-029` 排队检索框。
   - **委员会采纳加固**：① 明确 `RangeSlider / Switch / Checkbox` 走原厂 `useGlassCanvas.ts` 纯原生 WebGL2 共享单画布（同屏合计恒占 `1` Context），P2 `F-029` 排队检索框与后台密集表单常规字段统一采用高对比纯 CSS 暗曜石输入框（`0` Context），清退按项倍增的 `GlassAccordion`，全局焊死 `<GlassToaster maxVisible={1} gather={false} />`（`+1`），全站 11 屏常驻压至 **`4 ~ 7`**、极端叠加跨屏红线急单弹窗峰值锁死 **`6 ~ 10 <= 12`**；② 不改原厂只读文件，在 `./ui/src/components/controls-gate.tsx` 绑定 `webglReady` 探针，无 WebGL2 或 `lite` 态毫秒级回退为高对比实色原生 `<input>` 开关滑杆，根治 `bilalgursen/liquid-glass#112` VDI 隐形缺陷；③ 顶层 `.gitignore` 补齐 `/ds-bot/`、`ui/dist/`、`cmd/voxapp/build/` 杜绝悬空 `160000 gitlink`，`deploy/dsbot.lock` 钉死 `COMMIT=f45bf59` 与树/补丁 SHA-256，在 Docker 隔离构建层执行零偏移 `git apply --index` 并对 `esbuild` 产物运行负向 AST/字节哨兵断言。

### 5.6 二轮五项专项复议六席实名量化表决汇总与主席终裁

> **主席计票核验说明**：`Agent-Auth` 在复议 A 选票标签栏笔误标为 `Option C`，但其括号内技术正文明确写为 `(裸 36 位 UUIDv7 TEXT + seq + *_default 回插)`，实质投选与其余 5 席完全一致的 **Option B（加固版）**。红队得分为二阶修正前风险警示基准分，其开出的全部放行硬条件已 100% 合入终裁契约。

| 专项复议议题 | `Agent-PM` | `Agent-Auth` | `Agent-Sec` | `Agent-UX` | `Agent-Arch` | `Agent-RedTeam` | 平均得分与共识度 | **主席（`Coordinator`）二轮最终拍板裁决** |
| :--- | :---: | :---: | :---: | :---: | :---: | :---: | :---: | :--- |
| **复议 A：PG17 19 表与共址分区无损升级** | **Option B**<br>`9.5` | **Option B***<br>`10.0` | **Option B**<br>`9.5` | **Option B**<br>`9.5` | **Option B**<br>`9.8` | **Option B (修正)**<br>`5.5` | **8.97 / 10**<br>`6/6` 全票通过 | **拍板 Option B（加固版）**：`002_auth.sql` 同事务影子置换；保持 `utterances(..., seq)` 与 `TEXT` 复合主键；36 位小写 UUIDv7 `RANGE` 共址分区；延迟约束下先抽离 `*_default` 后建表并逐子分区强制 `ENABLE + FORCE RLS`。 |
| **复议 B：还原型 Pooled VDI 防刷爆 $M$** | **Option C**<br>`10.0` | **Option C**<br>`10.0` | **Option C**<br>`9.5` | **Option C**<br>`9.5` | **Option C**<br>`9.6` | **Option C (修正)**<br>`5.0` | **8.93 / 10**<br>`6/6` 全票通过 | **拍板 Option C（加固版）**：`cloud` 硬禁，仅 `onprem` 凭 `.lic` `vdi_slots` + `vdi_cidrs` 开放；每次开机 `mlock` 内存生成瞬态 P-256 跑全量 `X-Vox-PoP`；存在存活 WSS/SIP/`90s` 心跳时硬拒覆写返 `409 vdi_slot_busy` 防踢线 DoS。 |
| **复议 C：`180s` 锁屏凭据与抢登状态机** | **Option C**<br>`10.0` | **Option C**<br>`10.0` | **Option C**<br>`9.5` | **Option C**<br>`10.0` | **Option C**<br>`9.5` | **Option C (修正)**<br>`6.0` | **9.17 / 10**<br>`6/6` 全票通过 | **拍板 Option C（加固版）**：零 `pin_hash` 扩列（密码直验 `pwd_hash`，SSO 首登自设当班内存码或 OIDC 重验）；锁屏卸载全量 DOM 并释放席位 $N$，`<2KB` 备注加密驻留 Go 内存（异人切号/抢登立擦）；满 $N$ 席解锁入「候补只读暂存态」。 |
| **复议 D：高频秒挂质检 vs 录音防拖库** | **Option C**<br>`10.0` | **Option C**<br>`10.0` | **Option C**<br>`10.0` | **Option C**<br>`9.5` | **Option C**<br>`9.6` | **Option C (修正)**<br>`5.0` | **9.02 / 10**<br>`6/6` 全票通过 | **拍板 Option C（加固版）**：`MaxStreams=2` + `300s/min` 时长桶；`duration_sec<=6s` 真秒挂播完豁免截头并按 `0.15` 折算；`>=20s` 长单 `<10s` 截头 `15m` 满 `15` 通弹 Step-up MFA；实质话单 `<=120/h`、`<=300/24h` 硬顶配 `qa_batch_grant`。 |
| **复议 E：WebGL2 压降、`#112` 与补丁锁** | **Option C**<br>`9.5` | **Option C**<br>`9.0` | **Option C**<br>`10.0` | **Option C**<br>`10.0` | **Option C**<br>`9.7` | **Option C (修正)**<br>`6.5` | **9.12 / 10**<br>`6/6` 全票通过 | **拍板 Option C（加固版）**：重表单脱玻 + 清退 `GlassAccordion` + 单栈 Toaster + `useGlassCanvas.ts` 原生共享画布，11 屏常驻 `4~7` / 峰值 `6~10 <= 12`；`webglReady` 门控根治 `#112` VDI 隐形；`.gitignore` `/ds-bot/` + `dsbot.lock` `f45bf59` 零偏移补丁 + `esbuild` 负向哨兵。 |

