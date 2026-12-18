# 05-ui-wails：`cmd/toneapp` Wails v2 原生壳、`./ui` 11 屏 WebGL2 压降接线与 `F-001`～`F-036` 全量深化规格

> **所属总纲**：根目录 `SPEC.md` · 调度宪章：`specs/00-index.md` · 后端 API 契约：`specs/04-api-dsbot.md`  
> **独占写入责任方**：**Wave 1 `Lane D`**（独占写 `./ui/**`）与 **Wave 1 `Lane E`**（独占写 `cmd/toneapp/*`）。  
> **门禁铁律**：`./ui` 与 `cmd/toneapp` 受 Gate-1、Gate-2、Gate-4 联合严管——严禁出现任何医疗专属中英文词汇（医疗术语仅由运行时行业包数据动态渲染，组件源码与标签采用通用机构/专席/服务对象术语）；**严禁在任何表单输入元素上使用原生提示词属性**（统一采用 `@ui-sdk/react/field` `<Field><FieldLabel>` 或 `aria-label`）；**严禁在任何标题、页签、抽屉头使用斜杠 `/` 拼接文案**；原厂 `ui/src/components/liquid-glass/` 代码 100% 只读零魔改！

---

## 一、`cmd/toneapp` 纯 Go `Wails v2` 原生桌面壳深化架构（`Lane E`）

彻底废弃 `./ds-bot/app` Electron 外壳，采用纯 Go `Wails v2` 构建 `~10 MB` 级原生桌面端（macOS `WKWebView` + Windows `WebView2`）：

### 1.1 单层文件划分与 Go <-> WebView IPC 窄桥（`cmd/toneapp/*.go`，全部 `<= 20` 字符）
1. **`main.go`**：配置无边框毛玻璃窗口（macOS `TitleBarHiddenInset` + `WebviewIsTransparent: true`，Windows `BackdropType: Acrylic/Mica`）、系统托盘常驻（点击关闭按钮最小化至托盘保活主控 WSS 与 WebRTC 软电话，仅托盘菜单「退出并下线」触发销毁会话），生产构建强制关闭 `Debug` 与 `Inspector/DevTools` 及默认右键菜单。
2. **`bind.go`（唯一导出给 `Wails Bind` 的 IPC 结构体 `Bridge`，`garble` 编译期保留其导出方法名）**：
   - `DiscoverAndMeta(manualInput string) (MetaView, error)`：执行四级跨三层 VLAN 端点发现与私有 Root CA 指纹固定（Cert Pinning）；
   - `SignIn(req LoginInput) (SessionView, error)`：Go 侧调用硬件密钥完成登录挑战签名，**将 `access_token` 与 `refresh_token` 严格封存于 Go 进程私有内存**（前端仅拿到不含裸 Token 的 `SessionView` 角色与配额视图！）；
   - `CallAPI(method, path, bodyJSON string, needPoP bool) (APIResp, error)`：前端一切 REST 与 `/api/bot` 请求经 Go 宿主统一代发，在 Go 内存自动附加 `Authorization: Bearer <jwt>` 及绑定当前 `conn_id` 的实时 `X-Tone-PoP` 硬件签名；
   - `FetchAudioChunk(callID string, chunkIdx int) ([]byte, error)`：Go 侧代拉 `64KB` `AES-256-GCM` 密文片并在内存解密为裸立体声 PCM 字节流直接通过 IPC 喂给前端 WebAudio `384KB` 环形滑窗（磁盘与浏览器缓存 `0` 字节残留）；
   - `StashLockDraft(briefID, text string) error` & `PopLockDraft(briefID string) (string, error)`：切入 `away_locked` 前将 `< 2048` 字节未保存跟进备注用单次随机密钥 `AES-256-GCM` 密封进 Go 进程内存（绑定当前 `user_id`；凡切换账号、收到 `session.superseded` 或连续 3 次解锁失败，Go 侧立即 `clear(cipherBuf)` 物理覆写归零！）；
   - `PopEmergencyTop(enable bool)`：收到 WSS `guard.alert` 瞬间在 `< 35ms` 内执行 `runtime.WindowUnminimise(ctx)` -> `runtime.WindowShow(ctx)` -> `runtime.WindowSetAlwaysOnTop(ctx, true)` 穿透全屏外部业务软件强置顶弹屏，接管完成或弹窗关闭后恢复 `WindowSetAlwaysOnTop(ctx, false)`。
3. **`keychain_darwin.go` & `cng_windows.go`**：封装 OS 非导出 `ECDSA P-256` 硬件密钥生成与签名（固定物理终端走 Secure Enclave / Keychain 或 TPM / CNG-DPAPI `NCRYPT_ALLOW_EXPORT_FLAG=0`；`onprem` 还原型 VDI 云桌面读取 `0600` `vdi_pool.seal` 后在 `mlock / VirtualLock` 锁页内存生成瞬态 P-256 密钥对并调 `/api/v1/devices/vdi-bind`）。
4. **`idle.go`**：每 `5s` 轮询原生系统键鼠空闲时长（macOS `CGEventSourceSecondsSinceLastEventType`、Windows `GetLastInputInfo`）并订阅系统锁屏/休眠通知；仅当 `callState == "IDLE"` 且连续空闲 `>= 180s`（机构可在 `60s~600s` 配置）时触发 `away_locked`（`RINGING / IN_CALL` 通话中计时器强制冻结归零，100% 杜绝口头通话中误锁屏断线！）。

---

## 二、`./ui` 双构建隔离、`ds-bot` 同源净身与 11 屏 WebGL2 压降核算（复议 E 终裁）

### 2.1 `VITE_TARGET=desktop | web` 编译隔离与 Vite `resolveId` 六项劫持
在 `./ui/vite.config.ts` 中强制固化 `build.sourcemap = false`、`resolve: { dedupe: ['react', 'react-dom'] }`（锁定单一 `./ui/node_modules/react@19.3.1` 实例），并按 `enforce: 'pre'` 注册以下劫持：
1. **浏览器端物理剥离软电话（防后台节流漏接急单）**：当 `VITE_TARGET === 'web'` 时，将 `./src/rtc/softphone.ts` 与 M4 摘机模块解析为空导出模块，Tree-shake 彻底剔除 WebRTC SIP 注册代码；当 `VITE_TARGET === 'desktop'` 时，Tree-shake 物理剔除 `src/pages/ops/*`（M2 平台运营总控台）。
2. **物理短路 `ds-bot` 三大隐藏 WebGL 源（`0` 额外上下文）**：
   - `ds-bot/ds-bot/src/client/avatar/live.js` & `avatar/engine.js` -> `./src/dsbot-bridge/static-avatar.tsx`（纯静态 `<svg>` 双环几何头像，`0` WebGL）；
   - `maplibre-gl` -> `./src/dsbot-bridge/empty-map.ts`（空壳坐标静态文本展示，Tree-shake 剔除地图引擎）；
   - `ds-bot/ds-bot/src/client/widget-cell.js` -> 静态沙盒卡片渲染器（禁用动态 WebGL 画布）。
3. **收编 `ds-bot` RPC 与输入舱原语**：
   - `ds-bot/ds-bot/src/client/api.js` -> `./src/dsbot-bridge/api.ts`（将所有 `POST api/bot` 路由至 Wails `Bridge.CallAPI("POST", "/api/bot", ...)`）；
   - `ds-bot/ds-bot/src/client/dsh-primitives.js` & `ui/controls.js` -> `./src/dsbot-bridge/primitives.tsx`（仅底部 `composer` 槽位挂载 `<GlassInput clearable>` 与唯一 `<GlassActionButton size="lg">`，消息列表流式气泡全部走纯 CSS 弹簧与暗曜石扁平面板）。

### 2.2 零侵入根治原厂 `bilalgursen/liquid-glass#112` VDI 隐形缺陷（`controls-gate.tsx`）
依据 `AUDIT.md` 4.4 实证，原厂 `Liquid Glass v3.0.19+` 已移除 `three` 依赖，令同屏所有 `RangeSlider`、`Switch`、`Checkbox` 共享 `controls/glass/useGlassCanvas.ts` 的 **同 1 张原生 WebGL2 画布（合计恒占 `1` 个 WebGL2 Context）**，但该管线无任何 CSS 回退——在无 GPU 的瘦终端/VDI 云桌面或上下文丢失时会**渲染为空白隐形**！
- **门控方案**：在不修改 `components/liquid-glass/` 只读文件的前提下，所有业务视图统一从 `./src/components/controls-gate.tsx` 导入 `<ToneSwitch>`、`<ToneCheckbox>`、`<ToneSlider>`：
  - 启动首帧执行 `probeWebGL2Hardware()`（检测是否支持 `webgl2`、渲染器是否为 `SwiftShader / Basic Render Driver / llvmpipe` 软件光栅化、以及用户是否开启 `F-036` `lite` 轻量视图），并监听全局 `webglcontextlost` 与前台 `3s` `< 24 FPS` 探针；
  - `webglReady === true && !liteMode` 时：渲染原厂 WebGL2 `Switch / Checkbox / RangeSlider`（共享 `1` Context）；
  - `webglReady === false || liteMode` 时：`0ms` 无缝切换为同尺寸、高对比暗曜石青色选中态原生无障碍 HTML `<button role="switch">` / `<input type="checkbox">` / `<input type="range">`（在途通话与表单状态 0 丢失！）。

### 2.3 全站 11 屏 + 锁屏幕布压降后真实 WebGL2 Context 精确核算表（峰值 `<= 10 < 16`）

**四条刚性削峰准则**：① 全局唯一 `<GlassToaster maxVisible={1} gather={false} />` 平时 `0` 画布，弹出单条通知时封顶 **`+1`**（禁用堆叠展开与头部双按钮）；② 全站清退按项倍增的 `<GlassAccordion>`（改用纯 CSS 扁平折叠区，`0` Context）与行级浮动 `<GlassMenu>`；③ 遵循原厂 `/docs/layout` 规范，密集表单常规输入字段与 P2 `F-029` 排队检索框统一采用高对比纯 CSS 暗曜石输入框（`border border-white/10 bg-white/[0.04]`，`0` Context）；④ 全站共用单顶层模态槽（跨屏 `F-030` 红线急单到达时自动压栈替换普通弹窗，严格封顶 `<GlassDialog alert>` + `<GlassSlideToConfirm>` = **`+2`**）。

| 屏幕编号与无斜杠规范标题 | `GlassLayer` 独立表面常驻明细 | 原生共享控件画布 (`useGlassCanvas.ts`) | 常驻 Context | 极端并发峰值 (`+1` Toast + `+2` 滑轨模态框) | 单屏 `GlassActionButton` | 行高对齐核验 |
| :--- | :--- | :---: | :---: | :---: | :---: | :--- |
| **P1** 机构连接与身份核验 | `1` Badge(`TLS`) + `1` 焦点核验码 GlassInput + `1` GlassActionButton(`sweep`) = **3** | `Checkbox`(信任本机) = **1** | **4** | **6** (`+1` Toast + `+1` `sweepPage` 或准入 Dialog) | **1** | 提交行 `40px` (`md`) |
| **P2** 一线坐席话务工作台 | `1` GlassTabs + `1` Badge + `1` GlassSelect + `1` GlassButtonGroup(4键共1体) + `1` GlassCard(`live`声波窗) + `1` GlassActionButton = **6** | `RangeSlider`(增益) + `Switch`(轻量) = **1** | **7** | **10** (`+1` Toast + `+2` 红线急单或声纹滑轨弹窗) | **1** | 状态栏 `48px` (`lg`)；控制栏 `40px` (`md`) |
| **P3** 多智能体协同工作台 | `1` GlassTabs + `1` Badge + `1` GlassSearch + `1` 单焦点 GlassCard(`live`) + `1` GlassInput(`clearable`) + `1` GlassActionButton = **6** | 无 = **0** | **6** | **9** (`+1` Toast + `+2` MCP 审批或跨屏红线弹窗) | **1** | 顶部检索与底部输入舱全员 `48px` (`lg`) |
| **P4-1** 部门成员与终端台账 | `1` GlassTabs + `1` Badge + `1` GlassSearch + `1` GlassSelect + `1` GlassActionButton(`lg`) = **5** | `Switch`(自动同步) = **1** | **6** | **9** (`+1` Toast + `+2` 离职冻结或吊销滑轨弹窗) | **1** | 顶栏检索工具行全员 `48px` (`lg`) |
| **P4-2** 线路向导与路由编排 | `1` GlassTabs + `1` Badge + `1` GlassSelect + `1` GlassButtonGroup(向导/拨测/导证) + `1` GlassActionButton = **5** | `RangeSlider`(CPS) + `Switch`(冷却) = **1** | **6** | **9** (`+1` Toast + `+2` 跨屏红线急单弹窗) | **1** | 底栏操作组统一 `40px` (`md`) |
| **P4-3** 活体音色与红线词库 | `1` GlassTabs + `1` Badge + `1` GlassCard(`live` 10s采样) + `1` GlassButtonGroup + `1` GlassSearch + `1` GlassActionButton = **6** | `Checkbox`(书面授权) = **1** | **7** | **10** (`+1` Toast + `+2` 删词确认或跨屏红线弹窗) | **1** | 检索行 `48px`；发布底栏 `40px` (`md`) |
| **P4-4** 动态表单与排期锁矩阵 | `1` GlassTabs + `1` Badge + `1` GlassSelect + `1` GlassDateReel + `1` GlassButtonGroup + `1` GlassActionButton = **6** | `Switch` + `Checkbox` + `RangeSlider` = **1** | **7** | **10** (`+1` Toast + `+2` 停诊扇出或跨屏红线弹窗) | **1** | 底栏操作组统一 `40px` (`md`) |
| **P4-5** 批次外呼与双轨质检 | `1` GlassTabs + `1` Badge + `1` GlassSearch + `1` GlassSelect + `1` GlassButtonGroup(双轨独奏传输) + `1` GlassActionButton(`lg`) = **6** | `RangeSlider`(20ms波形轴/并发) = **1** | **7** | **10** (`+1` Toast + `+2` 批次急停/验真导出/Step-up弹窗) | **1** | 顶栏 `48px` (`lg`)；传输底栏 `40px` (`md`) |
| **P5-1** 多租户账本与合规总控 | `1` GlassTabs + `1` Badge + `1` GlassSearch + `1` GlassSelect + `1` GlassActionButton(`lg`) = **5** | `Switch`(到期自动限呼) = **1** | **6** | **9** (`+1` Toast + `+2` 涉诈秒级封停滑轨弹窗) | **1** | 顶部工具栏全员 `48px` (`lg`) |
| **P5-2** 号池健康与防封控大盘 | `1` GlassTabs + `1` Badge + `1` GlassSearch + `1` GlassSelect + `1` GlassActionButton(`lg`) = **5** | `RangeSlider`(阈值) + `Switch`(总熔断) = **1** | **6** | **9** (`+1` Toast + `+2` 批量隔离解封滑轨弹窗) | **1** | 顶部工具栏全员 `48px` (`lg`) |
| **P5-3** 私有化离线许可证签发 | `1` GlassTabs + `1` GlassButton(传指纹包) + `1` GlassSelect + `1` GlassDateReel + `1` GlassActionButton = **5** | `Checkbox`(行业包组) = **1** | **6** | **9** (`+1` Toast + `+2` 签发复核滑轨弹窗) | **1** | 提交行统一 `40px` (`md`) |
| **L-Lock** 共享工位离席锁屏幕布 | `1` 口令或当班码 GlassInput + `1` 解锁 GlassActionButton = **2** | 无 = **0** | **2** | **3** (`+1` Toast) | **1** | 解锁行 `40px` (`md`) |

---

## 三、`F-001` ～ `F-036` 全量自研功能八维深化规格总表（零删减完整执行版）

### 3.1 【M1 认证激活与设备安全】（`F-001` ～ `F-007`）

#### `F-001` 四级跨网段端点发现与机构空间连接
- **适用版本**：`both`
- **操作角色**：未登录态全角色（终端首次启动或切换接入环境）
- **路由与压降后界面载体**：`/connect`（P1 首屏暗曜石扁平卡片，禁外层 `GlassCard`）：右上链路状态 `<GlassBadge>`（`直连` / `TLS`）；服务端地址采用纯 CSS 暗曜石输入框，焦点短码框采用 `<Field><FieldLabel>机构空间短码</FieldLabel><GlassInput clearable /></Field>` + 连通核验触发键。
- **正常交互流与核心业务规则**：
  1. `cmd/toneapp` 冷启动按四级跨三层 VLAN 瀑布链自动定位服务端：`P0` 读取系统只读目录 `endpoint.json`（macOS `/Library/Application Support/Tone/endpoint.json`、Windows `%ProgramData%\Tone\endpoint.json`）并执行私有 Root CA SHA-256 指纹固定（Cert Pinning），命中即零输入直达登录态；`P1` 提取网卡 DHCP DNS Search Suffix 查询 `_toned._tcp.<suffix>` SRV 记录；`P2` 输入 `cloud` 6~8 位机构短码或 `onprem` 8 位带 `CRC8` 校验离线算术短码还原内网 `IPv4:Port`；`P3` 局域网 `_toned._tcp.local.` mDNS `1.5s` 兜底。
  2. 命中端点后请求 `GET /api/v1/meta` 校验 TLS 证书链、服务端 `edition`、最低兼容客户端版本号及企业白标品牌名与图标。
- **异常与边界处理**：
  - **跨网段不可达或证书劫持**：`3s` 超时后浮起 `<GlassInputError>` 明确区分「DNS 解析失败」「TCP 端口不通」「私有 CA 证书指纹失配（疑似中间人劫持，硬阻断禁跳过）」。
  - **短码防暴力枚举**：同一公钥或源 IP 连续 5 次输错短码返回 `429` 冷却 `60s`。
  - **主版本不兼容**：`client_major < server_min_ver` 时阻断登录并提供内网离线安装包下载指引。
- **关联 API 与数据表**：`GET /api/v1/meta`、`POST /api/v1/auth/discover`；读取 `tenants`、`licenses`。
- **自动化验收标准**：预置 `endpoint.json` 后跨三层 VLAN（禁一切组播）冷启动直达白标登录框耗时 `<= 800ms`；篡改服务端 TLS 证书触发 Pinning 硬拦截，零明文凭据发出。

#### `F-002` B2B 统一账号登录、企业 SSO 与场景化分级 MFA
- **适用版本**：`both`
- **操作角色**：`super_admin`（仅 `cloud` Web）、`org_admin`、`supervisor`、`agent`、`auditor`
- **路由与压降后界面载体**：`/login`（P1）：工号与口令采用高对比纯 CSS 暗曜石输入框（`0` Context），六位动态核验码采用 `<GlassInput inputMode="numeric" clearable={false}>`，信任本机 `<ToneCheckbox>`（共享画布 `1` Context），SSO 按钮采用扁平次级键，唯一主提交键 `<GlassActionButton size="md" material="tinted" className="bg-sky-600 text-white" sweep={{ change: enterWorkspace, from: 'center' }}>`（P1 常驻严控 `4` Context）。
- **正常交互流与核心业务规则**：
  1. **物理零自注册**：全端无任何“注册新账号”或“短信验证码登录”入口。支持「机构工号 + Argon2id 强口令」及企业 SSO（OIDC + PKCE `S256`、LDAPS/AD、私有化或云端企微扫码）；纯 SSO 员工首次登录时可同屏自设 4~6 位当班内存解锁码供离席快速解锁。
  2. **分级 MFA 策略**：`super_admin / org_admin / supervisor / auditor` 全环境强制二次核验（离线 TOTP 或 WebAuthn）；`cloud` 公网下 `agent` 亦强制 TOTP；`onprem` 纯内网已准入受信终端（含合法 `vdi_ephemeral` 槽位）上的 `agent` 允许由 `org_admin` 开启「本机 `X-Tone-PoP` + 工号口令」双因子等价豁免，保障一线窗口 5 秒极速交接班。
  3. 登录成功签发 `15m` Ed25519 `Access Token`（封存于 `cmd/toneapp` Go 进程内存，零 Web 存储）并将 `Refresh Token` SHA-256 原子写入 `devices.rt_sha256` 与 `devices.active_user_id`。
- **异常与边界处理**：
  - **防共享 NAT 误封锁**：同一账号连续输错 5 次口令或 TOTP，仅锁定该 `user_id` `15m`（写 `users.locked_until` 并抖动表单浮起 `<GlassInputError>`），**严禁封锁出口 IP**，杜绝全机构共用单一 NAT IP 时一人输错全院断联。
  - **上游 IdP 宕机逃生**：企业 OIDC/AD 超时不可用时，`org_admin` 可凭预置本地应急管理号 + TOTP 登录应急口切换认证降级开关。
  - **Web 端坐席越权登录硬拦截**：`agent` 或 `supervisor` 尝试在 Web 端登录时，`POST /api/v1/auth/login` 直接返回 `403 desktop_client_required`。
- **关联 API 与数据表**：`POST /api/v1/auth/login`、`GET /api/v1/auth/sso/:provider`、`POST /api/v1/auth/mfa/verify`；读写 `users`、`devices`、`audits`。
- **自动化验收标准**：`onprem` 受信工位 `agent` 登录全链路 P99 `<= 300ms` 并触发 `sweepPage` 波浪入场；未绑 MFA 的 `org_admin` 无法换取正式令牌；Web 端用 `agent` 登录 100% 返回 `403 desktop_client_required`。

#### `F-003` 首启零默认口令引导（Bootstrap）与首次登录强制改密门禁
- **适用版本**：`both`
- **操作角色**：首任 `org_admin`（首启引导）及全体新建本地账号员工
- **路由与压降后界面载体**：`/bootstrap` 与 `/force-password`（P1 内联扁平暗曜石面板）：引导令牌、旧口令与新口令确认组采用纯 CSS 暗曜石密码框，离线 TOTP 二维码纯 `<svg>` 矢量框 + 6 位核验码 `<GlassInput>` + 唯一激活提交键 `<GlassActionButton size="md" material="tinted" className="bg-emerald-600 text-white">`。
- **正常交互流与核心业务规则**：
  1. **`onprem` 零默认密码首启**：镜像与 SQL 绝不预置默认管理口令。当 `users` 表行数为 `0` 时，`toned` 启动在宿主机数据卷生成权限 `0600` 的 `/var/lib/tone/bootstrap.token`（32B 随机串）。实施人员提交该令牌，必须在**同一数据库原子事务**内完成「导入有效 `.lic` + 创建首任 `org_admin` Argon2id 强口令 + 绑定 TOTP」，提交成功后服务端立即 `os.Remove` 物理销毁 `bootstrap.token`。
  2. **员工首登强制改密**：管理员新建或批量导入的账号初始置 `users.must_change_pwd = true`（初始随机口令 `24h` 有效）。首次验密仅下发 `5m` 且 `scope = "pwd_reset_only"` 受限令牌，强制设置 `>= 10` 位（大写、小写、数字、符号至少含三类，禁含工号且不与近 3 次历史哈希重复）的新口令后方可换发 `scope = "full"` 正式令牌。
- **异常与边界处理**：
  - **并发抢激活冲突**：双人同时提交 `bootstrap.token` 时仅首事务成功，后者返回 `409 already_bootstrapped`。
  - **改密绕过拦截**：持 `scope = "pwd_reset_only"` 令牌调用任何业务 API、WSS 或 `/api/bot` 均在网关层被 `403 password_change_required` 硬拦截。
  - **初始口令逾期**：超 `24h` 未激活自动失效，需 `org_admin` 重新签发临时码。
- **关联 API 与数据表**：`POST /api/v1/auth/bootstrap`、`POST /api/v1/auth/password/change`；读写 `users`、`licenses`、`audits`。
- **自动化验收标准**：全仓代码与 SQL 零硬编码默认口令；`bootstrap.token` 激活后物理文件消失且重放返 `409`；未改密令牌请求 `/api/v1/calls` 100% 返 `403 password_change_required`。

#### `F-004` 终端硬件密钥生成（PoP）、还原型 VDI 存活栅栏换绑与三通道准入
- **适用版本**：`both`（还原型 VDI 浮动池仅限 `onprem`）
- **操作角色**：全体桌面端登录用户自动触发，`org_admin` 后台签发激活码/VDI 密封包或在线审批
- **路由与压降后界面载体**：P1 单实例准入模态窗 `<GlassDialog modal="trap-focus">`：展示本机脱敏指纹前缀与主机标签，6 位一次性激活码 `<GlassInput>`（工位备注用纯 CSS 输入框）+ 提交键 `<GlassActionButton size="md" material="tinted" className="bg-amber-600 text-white">`。
- **正常交互流与核心业务规则**：
  1. **固定物理终端（`kind='physical'`）**：`toneapp` 首次运行在 OS 安全芯片或系统密钥库（macOS Secure Enclave / Keychain `kSecAttrIsExtractable=false`；Windows TPM 2.0 / CNG-DPAPI `NCRYPT_ALLOW_EXPORT_FLAG=0`）生成不可导出 `ECDSA P-256` 密钥对，并锚定主板/系统卷 UUID 计算 `fp_sha256`（剔除外接 USB 网卡 MAC 与显示器序列号，插拔扩展坞 `0%` 误触发重绑）。未入池终端走三通道准入：① MSI/PKG 预置限次 `Enrollment Token` 自动入池；② 输入 `org_admin` 签发的 `15m` 6 位激活码；③ 提交工位号挂起低频 WSS，管理员点批准即秒速唤醒入场。
  2. **非持久化还原型 VDI 云桌面（`kind='vdi_ephemeral'`，复议 B 终裁）**：仅在 `EDITION=onprem`、`.lic` 授权 `vdi_slots > 0` 且源 IP 命中 `vdi_cidrs` 专网时生效。每日凌晨云桌面还原重启后，`toneapp` 读取母盘只读 `vdi_pool.seal`，在 `mlock / VirtualLock` 锁页内存生成零落盘瞬态 P-256 密钥对，以瘦终端硬件摘要或虚机 BIOS UUID 计算 `slot_key` 调 `POST /api/v1/devices/vdi-bind` 原地换绑昨日离线槽位（`devices` 表新增行数恒为 `0`，早高峰百台云桌面零人工审批、永不刷爆 $M$）。
- **异常与边界处理**：
  - **`409 vdi_slot_busy` 存活栅栏防伪造踢线 DoS**：若内网异常终端拷走 `vdi_pool.seal` 伪造他人 `slot_key` 请求换绑，只要目标槽位当前仍有存活主控 WSS、在途 SIP 通话或 `< 90s` 心跳租约，服务端硬拒覆写并返回 `409 vdi_slot_busy` 写入高危 `audits`，在途通话真坐席 100% 零闪断！
  - **设备池满 $M$ 台原子置换**：物理机准入达上限 $M$ 时返 `403 device_quota_exceeded`，`org_admin` 审批窗按 `last_seen_at ASC` 列出超 30 天闲置旧机，支持勾选「吊销旧机并批准新机」单事务置换。
  - **异机盗拷 Token 重放**：窃取 JWT 至他机因无法导出硬件私钥生成绑存活 `conn_id` 的 `X-Tone-PoP` 签名，请求 100% 返回 `401 pop_signature_invalid`。
- **关联 API 与数据表**：`POST /api/v1/devices/enroll`、`POST /api/v1/devices/vdi-bind`、`GET /api/v1/devices/status`；读写 `devices`、`licenses`、`audits`。
- **自动化验收标准**：异机重放 JWT 100% `401`；对在线通话中的 VDI `slot_key` 并发重发 `vdi-bind` 100% 返回 `409 vdi_slot_busy` 且原 WSS 不断连；离线超时 `>90s` 后模拟凌晨还原重绑 `<200ms` 原地更新公钥且 `COUNT(devices)` 不增加。

#### `F-005` 私有化离线许可证（`.lic`）导入、虚拟化 `72h` 宽限与 4 级永不锁死降级
- **适用版本**：`onprem`
- **操作角色**：`org_admin`（导入与换证），`supervisor / auditor`（只读查看状态）
- **路由与压降后界面载体**：P4-2 设置区及 `:8081` 应急运维台（操作归入 `<GlassButtonGroup>` 导指纹包 + 唯一 `<GlassActionButton size="md">` 上传热加载 `.lic` + 状态 `<GlassBadge>`；临期提醒采用顶栏扁平琥珀色静态提示条，`0` 弹窗，**一线 `agent` 视图物理隐藏一切许可证提醒**）。
- **正常交互流与核心业务规则**：
  1. `org_admin` 导出宿主机锚点请求包 `.tonereq`（区分 `baremetal` 4 物理锚点与 `virtualized` 虚拟机稳态 3 锚点），由总部 M2 签发台生成 Ed25519 签名 + `HKDF-SHA256` 耦合封装的 `.lic`。
  2. 导入 `.lic`（在 `:8081` Web 端操作须附 `X-Tone-StepUp` 实时 TOTP/WebAuthn 验签）后，`toned` 内存验签解封并通过 `atomic.Pointer` 热更新配额（$M$、`vdi_slots`、$N$、`max_lines`、`packs`、`expires_at`），**在途通话零闪断、进程零重启**。
  3. **四级优雅降级铁律**：`L0 正常态` -> `L1 临期 30d 预警态`（管理员顶栏静态黄条） -> `L2 宽限态`（过期后 `30d` 内或虚拟化跨宿主机冷迁移命中槽 3 触发 `72h` 漂移宽限：**全功能仍 100% 满血运行**） -> `L3 逾期保护态`（超期 `> 30d` 或确认时钟回拨：**仅冻结新建批量主动外呼，100% 永久无条件放行所有外部呼入总机、单通危急回呼、`0.1s` 红线秒转人工软电话、双轨录音回放与司法验真导出**）。
- **异常与边界处理**：
  - **完全断绝外网多年**：纯离线根公钥验签与 `CLOCK_MONOTONIC` 校时，零公网 NTP 或授权外联。
  - **2036 年未来时钟毒丸**：宿主机墙上时间单次正向暴冲超单调增量 `+10m` 时，`ClampClock` 拒绝写入 `licenses.max_seen_at` 并告警校准时钟，绝不污染高水位锁死系统。
  - **损坏或他机构 `.lic`**：AEAD 解封失败当场报错回滚，原内存生效许可证不受影响。
- **关联 API 与数据表**：`GET /api/v1/license/fingerprint`、`POST /api/v1/license/import`、`GET /api/v1/license/status`；读写 `licenses`、`audits`。
- **自动化验收标准**：全断网导入合法 `.lic` `< 150ms` 热生效；模拟过期 60 天进入 `L3` 后外部来电说红线词，`<= 15ms` 冲刷并成功桥接人工坐席软电话，零阻断。

#### `F-006` Wails 原生 `180s` 离席锁屏、宿主密存草稿与满席候补闭环（复议 C 终裁）
- **适用版本**：`both`（`cmd/toneapp` 全角色会话）
- **操作角色**：`agent`、`supervisor`、`org_admin`、`auditor`
- **路由与压降后界面载体**：`L-Lock` 全窗不透明暗曜石隐私幕布（`bg-[#080C14]`，100% 卸载底层业务 React 视图树，整屏仅挂载 **2** 个 WebGL2 Context）：解锁口令或当班解锁码 `<GlassInput type="password">` + 解锁键 `<GlassActionButton size="md" material="tinted" className="bg-sky-600 text-white">` + 扁平次级按钮「接班切换账号」（可选扁平「企业 SSO 快捷重验」）。
- **正常交互流与核心业务规则**：
  1. `cmd/toneapp/idle.go` 在 **`callState == "IDLE"`（非振铃且非通话中）** 且键鼠连续无操作满 `180s` 或系统锁屏时自动触发锁屏：
     - 前端先将未提交的 `< 2KB` `briefs` 跟进备注通过 `Bridge.StashLockDraft` 经单次密钥 `AES-256-GCM` 封存入 Go 宿主内存，随后 **100% 卸载全部业务 DOM** 并将 `384KB` WebAudio 音频缓冲 `.fill(0)` 清零；
     - Go 侧调用 `POST /api/v1/rtc/presence (state='away_locked')`，立即停止 `60s` SIP 续期、主动 `ZREM` 归还 Redis 活跃并发席位 $N$ 并在 `50ms` 内联动 `ul.rm` 摘除软电话注册（**既严防 `0.1s` 红线急单派入空工位，又避免锁屏空机白占并发席位 $N$**）。
  2. **零悬空凭据解锁**：本地密码账号直验 `users.pwd_hash`；纯 SSO/企微账号校验员工首登自设的 4~6 位当班内存解锁码（Redis Argon2id 会话态）或走 SSO 快捷重验；同 `user_id` 解锁成功后从 Go 内存恢复暂存备注并重新申请席位 $N$。
  3. **多班倒交接班切号**：下一班专席直接点击「接班切换账号」，Go 宿主立即物理清零前任加密草稿缓冲、清空 `devices.active_user_id` 会话并退回 P1 冷登录框供接班人登录同一受信工位机。
- **异常与边界处理**：
  - **通话中防误锁铁律**：处于 `RINGING` 或 `IN_CALL` 期间（如持续口头沟通 15 分钟未动键鼠），空闲计时器强制冻结归零，绝不在通话中途锁屏断线！
  - **解锁瞬间满 $N$ 席防死锁（`standby_queued`）**：若员工回来解锁时机构并发席位 $N$ 恰好已被他人占满，服务端仍返回 `200 OK (seat_state='standby_queued')` 揭开锁屏幕布进入**「已解锁·席位候补只读暂存态」**——员工可立即将恢复的跟进草稿提交归档并查看协同群，软电话显示候补排队禁摘机，前序坐席释放名额瞬间通过 WSS `seat.promoted` 自动转正示闲，彻底消除黑屏死锁！
  - **异机抢登与 3 次输错零残留**：锁屏期间该员工去工位 B 登录触发 `session.superseded`，或锁屏页连续输错 3 次凭据，Go 宿主立即物理清零加密草稿并退回 P1 冷登录页。
- **关联 API 与数据表**：`POST /api/v1/rtc/presence`、`POST /api/v1/auth/unlock`、`POST /api/v1/auth/logout`；读写 Redis 席位 ZSET、`devices`、`audits`。
- **自动化验收标准**：空闲 `180s` 触发锁屏后 DOM 中业务节点数为 `0`、Redis `tone:seats:{tid}` 名额立即减 `1`；满 $N$ 席时解锁成功揭开幕布进入 `standby_queued` 且草稿完好恢复；点切号后异工号登录 `PopLockDraft` 返回空串；`IN_CALL` 静置 `600s` 零误锁。

#### `F-007` 内网闭环受控口令重置与 MFA 应急恢复
- **适用版本**：`both`
- **操作角色**：求助员工发起，`org_admin`（或宿主机本地 CLI）审批执行
- **路由与压降后界面载体**：P1 「申请协助重置」唤起单实例 `<GlassDialog modal="trap-focus">`（内含工号纯 CSS 输入框与确认键）；M3 P4-1 待办提醒走 `<GlassToaster maxVisible={1} gather={false} />`。
- **正常交互流与核心业务规则**：
  1. 适配无公网短信/邮件的内网环境：员工遗忘口令或换手机丢失 TOTP 时，在已准入办公终端点击申请重置，附本机 `X-Tone-PoP` 签名推送至本机构 `org_admin`。
  2. `org_admin` 当面或内线核实身份后，在 P4-1 抽屉点击签发 `15m` 一次性临时口令（自动置 `must_change_pwd = true`）或重置 TOTP 绑定，同事务执行 `auth_ver = auth_ver + 1` 并清空该用户全部 `devices.rt_sha256`，`<1s` 全局踢除旧会话。
- **异常与边界处理**：
  - **唯一 `org_admin` 自锁死逃生**：`cloud` 凭企业盖章工单由平台双人复核重置；`onprem` 由机房管理员登录宿主机执行本地受控命令 `toned reset-admin --user <login>` 恢复，零远程后门。
  - **防刷屏限流**：同一账号或设备每小时最多发起 3 次申请。
- **关联 API 与数据表**：`POST /api/v1/auth/reset-request`、`POST /api/v1/users/:id/reset-credentials`；读写 `users`、`devices`、`audits`。
- **自动化验收标准**：重置提交后 `<1s` 原在线端收到 `401 session_revoked` 退回 P1，用临时码登录后强制进入 `F-003` 改密流程。

---

### 3.2 【M2 平台运营总后台（Super Admin / Ops）】（`F-008` ～ `F-015`）

#### `F-008` 多租户企业实名开户、行业包装配与席位配额中心
- **适用版本**：`cloud`（独立运维域名 Web 端 P5-1）
- **操作角色**：`super_admin`
- **路由与压降后界面载体**：`/ops/tenants`（P5-1 常驻 `6` Context）：扁平租户宽表（`36px` 行高，`0` 玻璃行）+ `48px` 顶栏（`<GlassSearch aria-label="检索企业名称或机构短码">` + `<GlassSelect>` + 唯一 `<GlassActionButton size="lg" material="tinted" className="bg-sky-600 text-white">` 新建租户）+ 右侧扁平抽屉（企业资质/配额输入用纯 CSS 暗曜石框，含到期自动限呼 `<ToneSwitch>`）。
- **正常交互流与核心业务规则**：
  1. 支持主平台签约 Webhook（`POST /internal/v1/tenants/provision` HMAC 验签幂等）与总台手动开户双通道：核验企业实名执业资质，分配唯一 `tenant_id` 与 6~8 位短码，选定行业包与版本（`standard` 无沙盒版 / `flagship` 独立 `/29` `ds-bot` 协同旗舰版）。
  2. 设定设备池上限 $M$、并发话务席位 $N$、外呼总并发路数与 CPS 上限，单事务调 `tone_sys.sys_provision_tenant` 初始化独立 WeKnora `kb_space_id`、`DEK_db` 包装密钥与首任 `org_admin` 待激活账号。
- **异常与边界处理**：
  - **资质到期自动限权**：资质逾期未续审自动冻结新建主动外呼批次，保留呼入接待与数据导出。
  - **幂等防重开**：相同统一社会信用代码或 `Idempotency-Key` 重复请求直接返回既有租户摘要。
- **关联 API 与数据表**：`POST /internal/v1/tenants/provision`、`GET/POST/PATCH /api/v1/ops/tenants`；读写 `tenants`、`licenses`、`users`、`audits`。
- **自动化验收标准**：开户后以 `tone_app` 角色在租户 A 事务内查租户 B 全部 19 张表（含月度子表）返回 `0` 行，伪造跨租户写入被 PG17 `FORCE RLS` 100% 拒绝。

#### `F-009` 运营商 `:5060` SIP 中继与主叫显号池分池治理
- **适用版本**：`cloud`（P5-2）
- **操作角色**：`super_admin`
- **路由与压降后界面载体**：`/ops/trunks`（P5-2 常驻 `6` Context）：扁平线路与号池表 + `<GlassSearch aria-label="检索E164主叫号或SBC网关">` + 行业分池 `<GlassSelect>` + CPS `<ToneSlider>` + 分配提交 `<GlassActionButton size="lg" material="tinted" className="bg-emerald-600 text-white">`。
- **正常交互流与核心业务规则**：
  1. 纳管平台对接持牌运营商 SBC 的 `:5060` IP 白名单中继（热刷 Kamailio `permissions` 表），按**行业信誉物理分池**（公共服务通知池与普通商业营销外呼池 100% 物理隔离防投诉连坐）。
  2. 将实名 E.164 DID 分配至租户 `routes`：呼入 DID 受全局部分唯一索引 `idx_routes_verified_inbound_did` 锁死防跨租户抢注；呼出支持被叫归属地优先匹配与单号日呼出上限。
- **异常与边界处理**：
  - **SBC 故障秒摘除**：Kamailio `dispatcher` 连续 3 次 `OPTIONS` 超时 `<3s` 自动摘除切同区备线，顶栏 `<GlassBadge>` 切 `降级`。
  - **越权显号双层拒单**：租户请求未分配给自身的 `caller` 时在 Go 选线层与 Kamailio 出口双层拦截并记审计。
- **关联 API 与数据表**：`GET/POST/PATCH /api/v1/ops/trunks`、`POST /api/v1/ops/dids/assign`；读写 `trunks`、`routes`、`audits`。
- **自动化验收标准**：租户 A 抢注租户 B 已核验呼入 DID 被 PG 唯一索引直接拒绝；主线断联后新起呼 `<=3s` 自动切备线。

#### `F-010` 全局 `:5061` 企业 BYOC 语音网关接入监控与信令阶梯诊断
- **适用版本**：`cloud`（P5-2，租户 `org_admin` 可在 M3 P4-2 查看本机构网关）
- **操作角色**：`super_admin`、`org_admin`（限本租户）
- **路由与压降后界面载体**：P5-2 网关状态切页 + 右侧扁平诊断抽屉（纯内联 `<svg>` 矢量渲染最近 20 条脱敏 SIP 信令梯形图与 RTT 曲线，`0` WebGL）+ 复用顶栏唯一 `<GlassActionButton>` 触发拨测。
- **正常交互流与核心业务规则**：
  1. 实时监控经 `TCP 5061` SIP-TLS 1.3 + SRTP 注册上云的企业物理语音网关盒子：展示 `byoc_<short_tid>_<ext>` 在线态、25s Keepalive / `OPTIONS` RTT、TLS 证书余期及 `rtpengine` 媒体丢包率。
  2. 一键抓取脱敏信令诊断快照（自动掩码被叫手机号中间 4 位，不含音频 RTP），快速定位防火墙 SIP ALG 篡改 SDP 问题。
- **异常与边界处理**：
  - **异地 ASN 抢注熔断**：同一 `byoc_` 账号 `60s` 内跨 2 个不同 ASN 公网 IP 交替 `REGISTER` 时自动冻结并告警。
  - **跨租户 AoR 劫持防护**：Kamailio 强验 `$au == $fU` 并绑租户域存 `location`，杜绝伪造 `From` 头劫持他企来电。
- **关联 API 与数据表**：`GET /api/v1/ops/byoc/status`、`POST /api/v1/ops/byoc/:id/probe`；只读关联 `trunks`、`audits`。
- **自动化验收标准**：模拟租户 A 网关携带租户 B `From` 头发起 `:5061` 注册，Kamailio 100% 返回 `403 Forbidden Auth ID Mismatch`。

#### `F-011` 公网外呼话术与动态采集 `schemas` 合规双审工作台
- **适用版本**：`cloud`（P5-1 子页）
- **操作角色**：租户 `supervisor` 提审，`super_admin` 终审
- **路由与压降后界面载体**：P5-1 双栏扁平差异比对视图（左栏纯文本 Diff，右栏敏感词扫描清单；驳回动作采用扁平按钮，唯一批准键复用 `<GlassActionButton size="lg" material="tinted" className="bg-emerald-600 text-white">`）。
- **正常交互流与核心业务规则**：
  1. 凡走平台 `:5060` 公网运营商线路主动外呼的路由与批次，其欢迎语、提示词与 `schemas` 须经违禁词引擎初筛 + 合规员复核签发 SHA-256 准入签名写入 `schemas.review_sig`。
  2. 修改已过审模板自动派生 `version + 1` 草稿，不影响在线运行的旧版本；审批通过热切生效。
- **异常与边界处理**：
  - **运行时防篡改校验**：`queue_calls` 起呼前实时核算摘要与 `review_sig`，失配当场阻断返回 `403 compliance_approval_required`。
  - **标准改期通知绿色通道**：命中官方只读行业包标准结构化改期模板且未改引导框的申请支持白名单自动秒批并留事后抽检单。
- **关联 API 与数据表**：`GET /api/v1/ops/reviews`、`POST /api/v1/ops/reviews/:id/decide`；读写 `schemas`、`routes`、`audits`。
- **自动化验收标准**：无有效 `review_sig` 的外呼路由在 `cloud` `:5060` 调 `queue_calls` 100% 返回 `403 compliance_approval_required`。

#### `F-012` 全局防封号风控大盘与三信号空号熔断治理
- **适用版本**：`cloud`（P5-2）
- **操作角色**：`super_admin`
- **路由与压降后界面载体**：P5-2 顶部 4 枚扁平高对比风控指标砖（`0` 玻璃卡）+ 扁平冷却池宽表 + 冷却阈值 `<ToneSlider>` + 自动熔断总开关 `<ToneSwitch>`（共享 `1` Context）+ 批量隔离/恢复确认 `<GlassDialog alert>` 嵌 `<GlassSlideToConfirm size="md">`。
- **正常交互流与核心业务规则**：
  1. 实时呈现 `internal/trunk` Redis 单 Lua 指标：滑动统计最近 20~100 通外呼的**三信号异常率**（① `SIP 404/480/604` 率、② `183` 早媒 `1.5s` 空号提示音指纹率、③ `200 OK` 后 `<=1.5s` 秒挂率）及投诉红线命中率。
  2. 超阈值 `route` 自动写入 `cooldown_until` 冷却切备；单租户短时高频触发投诉红线执行三级熔断（CPS 减半 -> 暂停批次 -> 冻结主动外呼）。
- **异常与边界处理**：
  - **熔断不伤呼入铁律**：自动熔断仅限 `direction='outbound'` 批量任务，**呼入总机与红线转人工 100% 畅通**。
  - **Redis 冷重启自愈**：Redis 重启瞬间自动扫描 PG `calls WHERE status IN ('dialing','active')` 重建并发 ZSET。
- **关联 API 与数据表**：`GET /api/v1/ops/risk/overview`、`POST /api/v1/ops/routes/:id/recover`；读写 Redis `{trunk:<id>}` 与 PG `routes`、`trunks`、`audits`。
- **自动化验收标准**：注入连续 15 通 `<=1.2s` 秒挂与 `SIP 480` 流量后，目标 `route` 在 `<=5s` 内自动进入 `cooldown_until` 冷却态。

#### `F-013` 微元预冻结账本、月度预算硬顶、CDR 对账与涉诈秒级封停
- **适用版本**：`cloud`（P5-1）
- **操作角色**：`super_admin`
- **路由与压降后界面载体**：P5-1 扁平账本明细表（`tabular-nums` 等宽微元展示）+ 右侧充值调额扁平抽屉（纯 CSS 数值输入框）+ 最高危「涉诈紧急封停租户」唤起 `<GlassDialog alert modal="trap-focus">` 嵌红色 `<GlassSlideToConfirm size="md" fillClassName="bg-rose-600 text-white">`。
- **正常交互流与核心业务规则**：
  1. 全链路 `int64 micros` 微元整数运算（`1 CNY = 1,000,000 micros`）：`AcquireCallLease` 起呼前加锁预冻首分钟微元 -> 通话中 `45s` `RenewCallLease` 增量续冻 -> `BYE` 同事务 `outbox` `SettleCallLease` 多退少补，支持导出 CSV 对账单。
  2. `30s` 巡检 `sys_billing_reap_expired_leases` 自动回收超 `90s` 未续租的崩溃节点孤儿冻结款。
- **异常与边界处理**：
  - **1 元余额 500 并发零击穿**：行锁保证仅前 1~2 路获批，余者 `10ms` 内返 `402 insufficient_funds`。
  - **呼入与红线急单免拆保护**：商业主动外呼中途欠费播音拆线；但**外部呼入咨询、已触发红线急单及 `emergency_redline_overflow` 值班外线溢出 B-leg 豁免欠费阻断与强拆**。
  - **涉诈一键封停（Kill-Switch）**：滑动确认后调 `sys_ops_suspend_tenant` 置 `status='suspended'`、`auth_ver++`，`1s` 内全租户下发 `uuid_kill + rtpengine delete + ul.rm` 并休眠销毁 `/29` 沙盒。
- **关联 API 与数据表**：`POST /api/v1/ops/tenants/:id/topup`、`POST /api/v1/ops/tenants/:id/suspend`、`GET /api/v1/ops/billing/cdr`；读写 `tenants`、`calls`、`outbox`、`audits`。
- **自动化验收标准**：200 协程并发起呼仅够 2 通余额账户，成功数严格 `<=2` 且 `frozen_micros >= 0`；触发涉诈封停 `<=1.5s` 在途通话与在线席位 100% 归零。

#### `F-014` 私有化离线许可证（`.lic`）硬件耦合签发与应急纠偏台
- **适用版本**：厂商总部独立签发台（P5-3，服务 `onprem` 交付）
- **操作角色**：厂商授权签发员（`super_admin` + 离线 HSM 签名密钥持有人）
- **路由与压降后界面载体**：`/ops/licenses`（P5-3 常驻 `6` Context）：上传 `.tonereq` `<GlassButton size="md">`、部署档位 `<GlassSelect>`（`物理裸金属` / `虚拟化集群`）、配额 $M$ / `vdi_slots` / $N$ 纯 CSS 暗曜石数字输入框、到期日 `<GlassDateReel>`、授权行业包勾选 `<ToneCheckbox>`（共享 `1` Context）、唯一签发键 `<GlassActionButton size="md" material="tinted" className="bg-indigo-600 text-white">`（高配额签发弹 `<GlassDialog alert>` + `<GlassSlideToConfirm>`）。
- **正常交互流与核心业务规则**：
  1. 解析客户 `.tonereq` 锚点哈希，分配全局唯一 `lic_id` 与 **16-bit 叛徒追踪标识 `tenant_tag16`**。
  2. 生成 RFC 8785 `C_canon`（含 `max_devices`, `vdi_slots`, `max_seats`, `max_lines`, `tag16`），经 `HKDF-SHA256` + `XChaCha20-Poly1305(AAD=C_canon)` 封装 32B 资产主种子 $M_{\text{asset}}$，加盖离线 Ed25519 根私钥签名，输出 `.lic` 及嵌入了 `tenant_tag16` 相角/句法水印的 `.tonepack`；同时支持签发绑定 `lic_id + boot_id` 的一次性 `clock_reset_grant` 时钟纠偏码。
- **异常与边界处理**：
  - **离线签名机隔离**：支持导出待签摘要至物理断网签名机/YubiHSM 签名回填，Web 台不落盘裸根私钥。
  - **配额防呆拦截**：若输入 $M < N$ 或 `vdi_slots > M`，前端校验报错拦截并建议 $M \ge 2N$。
- **关联 API 与数据表**：`POST /api/v1/ops/licenses/issue`、`POST /api/v1/ops/licenses/clock-grant`；写入总部签发台账 `licenses`、`audits`。
- **自动化验收标准**：篡改签发出的 `.lic` `C_canon` 任意 1 bit（即使跳过 Ed25519 验签）在目标机解封 100% AEAD 失败；`tenant_tag16` 唯一无碰撞。

#### `F-015` 平台级跨租户脱敏运维审计与录音双人受控调阅门禁
- **适用版本**：`cloud`（P5-1 审计切页）
- **操作角色**：`super_admin`、`auditor`
- **路由与压降后界面载体**：P5-1 扁平分区审计宽表 + `<GlassSearch aria-label="检索审计事件ID或操作员">` + 级别 `<GlassSelect>` + 扁平导出按钮。
- **正常交互流与核心业务规则**：
  1. 汇总平台开户、调额、封停、号池分配、合规双审及 `tone_sys` 特权函数的不可篡改审计流（`audits` 表挂载 `trg_audits_immutable` 物理禁绝 `UPDATE/DELETE`）。
  2. **零窥探隐私红线**：`super_admin` 默认仅见脱敏 CDR 信令与计费元数据，**物理无权听取租户通话录音或读 `records` 明文**；仅当租户 `org_admin` 在本机构后台主动签发「4 小时一次性排障授权码」后，平台排障工程师方可凭码调阅指定 `call_id` 并在租户自己的 `audits` 表同步留下访问铁证。
- **异常与边界处理**：
  - **越权调阅硬阻断**：无租户有效授权码请求 `/api/v1/calls/:id/stream` 或 `/detail` 返回 `403 tenant_privacy_protected` 并记高危越权告警。
- **关联 API 与数据表**：`GET /api/v1/ops/audits`、`POST /api/v1/calls/:id/grant-support`；只读查询 `audits`。
- **自动化验收标准**：对 `audits` 执行 `DELETE/UPDATE` 100% 触发 PG `audit_immutable_violation`；无授权码时 `super_admin` 获取租户音频字节数恒为 `0`。

---

### 3.3 【M3 机构企业管理后台（Org Admin & Supervisor）】（`F-016` ～ `F-028`）

#### `F-016` 机构部门与成员账号生命周期管理（批量导入 · 目录同步 · 离职秒冻）
- **适用版本**：`both`（`toneapp` M3 P4-1 及 `onprem` `:8081` 应急台）
- **操作角色**：`org_admin`（全权读写），`supervisor`（只读本组在线态与代示忙），`auditor`（只读）
- **路由与压降后界面载体**：`/admin/users`（P4-1 常驻 `6` Context）：左栏扁平部门树 + 中央扁平成员宽表（`0` 玻璃行）+ `48px` 顶栏（`<GlassSearch aria-label="检索成员姓名或工号">` + `<GlassSelect>` + 唯一 `<GlassActionButton size="lg" material="tinted" className="bg-sky-600 text-white">` 新建或同步成员）+ 右侧扁平抽屉（含目录自动同步 `<ToneSwitch>` 与纯 CSS 表单框）+ 离职冻结 `<GlassDialog alert>` 嵌 `<GlassSlideToConfirm size="md">`。
- **正常交互流与核心业务规则**：
  1. 支持手动新建、CSV 批量导入员工账号，以及对接外部组织源（`onprem` LDAPS/AD `memberOf` 与私有化企微；`cloud` SCIM 2.0 与企微/飞书同步），分配角色与授权协同群 `allowed_rooms`。
  2. **离职一键 `<50ms` 清退**：滑动确认冻结（或收到 AD/SCIM 禁用事件）时，单事务置 `users.status='disabled'`、`users.auth_ver = auth_ver + 1`、清空其关联 `devices` 的 `active_user_id` 与 `rt_sha256`，并在 **`50ms` 内**下发 WSS 断连、Redis 席位释放与 Kamailio `ul.rm` 抹除软电话注册。
- **异常与边界处理**：
  - **末位 `org_admin` 自锁防护**：删除、禁用或降级本机构最后一个 `active` 的 `org_admin` 时返回 `409 last_org_admin_protected`。
  - **在途通话人性化冻结**：目标坐席正在接听呼入通话时，提供「当前通话挂机后立即踢出」与「涉密违纪立即强拆踢出」二选一。
- **关联 API 与数据表**：`GET/POST/PATCH /api/v1/users`、`POST /api/v1/users/import`、`POST /api/v1/users/sync-idp`；读写 `users`、`devices`、`audits`。
- **自动化验收标准**：冻结在线坐席后 `<100ms` 桌面端退回 P1、Kamailio `location` 注册抹除、持原内存 JWT 请求任何接口 100% 返 `401 session_revoked`。

#### `F-017` 授权硬件设备与还原型 VDI 台账、激活码签发及远程一键吊销
- **适用版本**：`both`（P4-1 设备切页）
- **操作角色**：`org_admin`（操作），`auditor`（只读）
- **路由与压降后界面载体**：`/admin/devices`（复用 P4-1 `6` Context 配额）：顶部扁平配额水位条（展示 `物理机 m1 + VDI槽 m2 / 总额 M` 与 `当前并发在线 n / 席位 N`）+ 扁平设备宽表（区分 `physical` 与 `vdi_ephemeral`、公钥指纹前缀、当前当班 `active_user_id`、最近 IP/时间）+ 右侧扁平详情抽屉（清退浮动 `GlassMenu`）+ 唯一 `<GlassActionButton size="lg">` 签发 6 位激活码或导出 `vdi_pool.seal` + 吊销确认 `<GlassDialog alert>` 嵌 `<GlassSlideToConfirm size="md" fillClassName="bg-rose-600 text-white">`。
- **正常交互流与核心业务规则**：
  1. 集中纳管全部 `pending / active / revoked` 物理机与 VDI 逻辑槽位；支持生成 `15m` 6 位一次性装机激活码、限次 MSI/PKG `Enrollment Token` 及 `onprem` VDI 母盘密封包。
  2. 电脑报废、遗失或需强踢卡死 VDI 槽位时，`org_admin` 滑动执行「一键吊销终端」：置 `devices.status='revoked'`、清零 `active_user_id / rt_sha256`、`sess_ver++`，`<50ms` 踢断 WSS 与 SIP 并回收 1 个 $M$ 名额。
- **异常与边界处理**：
  - **满池原子换机**：池满 $M$ 时支持在待审行勾选闲置旧机单事务原子吊销换新。
  - **禁自动复活**：已 `revoked` 公钥再次请求准入必须经 `org_admin` 显式二次批准。
- **关联 API 与数据表**：`GET /api/v1/devices`、`POST /api/v1/devices/activation-code`、`POST /api/v1/devices/:id/revoke`；读写 `devices`、`licenses`、`audits`。
- **自动化验收标准**：设备吊销后 `<=100ms` 活跃 WSS 断开，再次调 `/api/v1/auth/refresh` 100% 返 `403 device_revoked`。

#### `F-018` 机构电话线路接入（4 步 BYOC `:5061` 向导 · 内网 PBX）与呼入呼出路由编排
- **适用版本**：`both`（P4-2：`cloud` 展示 4 步 BYOC SIP-TLS 向导，`onprem` 展示内网 IP-PBX/FXO 直连向导）
- **操作角色**：`org_admin`（配置 `trunks` 与 `routes`），`supervisor`（绑定业务预设至已就绪路由）
- **路由与压降后界面载体**：`/admin/routes`（P4-2 常驻 `6` Context）：扁平四步进度条 + 左栏中继列表 + 右侧配置舱（协议/方向 `<GlassSelect>`，**网关地址、主叫号段、鉴权名、SIP 密钥全部采用高对比纯 CSS 暗曜石输入框 `0` Context**，CPS 滑杆 `<ToneSlider>` + 空号自动冷却 `<ToneSwitch>` 共享 `1` Context，`40px` 底栏 `<GlassButtonGroup size="md">`［上一步 / 保存草稿 / `OPTIONS` 拨测］+ 唯一 `<GlassActionButton size="md" material="tinted" className="bg-emerald-600 text-white">` 激活上线）。
- **正常交互流与核心业务规则**：
  1. **`cloud` 4 步 BYOC 零门槛向导**：① 生成 `byoc_<short_tid>_<ext>` 强随机凭据与主流语音网关一键导入模板；② 校验 `:5061` TLS 1.3 握手；③ 实测 Kamailio `OPTIONS` 信令 RTT；④ 实测 `3s` `rtpengine` SRTP 媒体环回，四步全绿方可上线。
  2. **多维路由绑定（对齐 MCP `bind_route`）**：将呼入 DID 或呼出号段绑定至语音预设 `speech_cfg`、音色 `voices`、采集表单 `schemas`、红线组 `guards`、知识库及协同告警群 `group_id`。
- **异常与边界处理**：
  - **单通/NAT 故障前置拦截**：步骤 ④ 未收到上行 SRTP 包时阻断上线并给出防火墙 UDP 端口放行指引。
  - **在途引用保护**：删除被活跃批次引用的 `route/trunk` 时由 PG `ON DELETE RESTRICT` 拦截。
- **关联 API 与数据表**：`GET/POST/PATCH /api/v1/trunks`、`POST /api/v1/trunks/:id/test`、`GET/POST/PATCH /api/v1/routes`；读写 `trunks`、`routes`、`audits`。
- **自动化验收标准**：绑定路由后呼入对应 DID 精确加载目标 `speech_cfg`、`guards` 与 `schemas`。

#### `F-019` 10s 随机活体口令音色建档、声纹门锁样本注册与使用授权
- **适用版本**：`both`（P4-3 左舱）
- **操作角色**：`org_admin`（授权与撤权），`supervisor`（组织录制），受邀对象（录制活体音频）
- **路由与压降后界面载体**：`/admin/speech`（P4-3 左舱，整屏常驻 `7` Context）：状态 `<GlassBadge>`（`就绪`/`采样`）、10s 麦克风实时 SNR 频谱折射窗 `<GlassCard live={isRecording10s}>`（仅采样 10s 内开 `live`）、`40px` `<GlassButtonGroup size="md">`（10s 采样 / 原声复听 / 带水印试听）、书面声音授权声明 `<ToneCheckbox>`。
- **正常交互流与核心业务规则**：
  1. **防录音重放的 10s 一次性随机活体口令**：服务端签发 `120s` 有效的随机动态词组口令；上传音频须同时通过 ① `SNR >= 18 dB`、② ASR 转写与动态口令字准率 `>= 90%`（彻底杜绝拿他人历史录音偷克隆音色！）、③ 8kHz `eres2netv2` 提取 192 维归一化声纹向量存入 `voices.embedding`。
  2. **双角色纳管**：`role='tts_clone'` 供零样本克隆合成（左声道 `Ch0` 强制嵌入 51-bit BCH 水印且须 `org_admin` 绑定书面授权书哈希 `auth_doc_hash`）；`role='verify_subject'` 供高敏外呼实时声纹门锁比对。
- **异常与边界处理**：
  - **低信噪比或重放拦截**：`SNR < 18 dB` 或口令字准率 `< 90%` 当场退回重录并提示原因。
  - **离职一键撤权无感回退**：停用某 `voice_id` 后，所有引用路由自动无感回退至机构默认标准音色，零外呼中断。
- **关联 API 与数据表**：`POST /api/v1/voices/challenge`、`POST /api/v1/voices/enroll`、`PATCH /api/v1/voices/:id`；读写 `voices`、`routes`、`audits`。
- **自动化验收标准**：拿预录静态 WAV 闯关随机口令 `100%` 被文本比对拦截；停用克隆音色后新起呼立即回退标准音色且 `Ch0` 100% 检出 51-bit 水印。

#### `F-020` 禁呼静默时段日历与离线内嵌时区防扰民门禁
- **适用版本**：`both`（P4-4 静默窗区）
- **操作角色**：`org_admin`、`supervisor`
- **路由与压降后界面载体**：P4-4 扁平静默时间网格 + 起止时刻 `<GlassDateReel mode="time" minuteStep={15}>` + 法定节假日联动 `<ToneSwitch>`。
- **正常交互流与核心业务规则**：
  1. 配置全局与线路级跨零点禁呼静默时间窗（默认夜间 `21:30 - 08:30` 及可选午休窗 `12:30 - 14:00`）。
  2. `toned` 静态内嵌 Go `time/tzdata` 与离线号段归属地字典（全断网零外部依赖），起呼前按被叫当地 IANA 时区换算，落入静默窗的普通批量外呼自动顺延至下一开放窗起呼。
- **异常与边界处理**：
  - **单通紧急事件特权穿透**：仅带 `supervisor+` 显式签发 `emergency_override = true` 的单通紧急通报允许穿透静默窗并单独记特权 `audits`；批量任务物理不可开启该豁免。
- **关联 API 与数据表**：`GET/PUT /api/v1/trunks/:id/quiet-hours`；读写 `trunks`、`schedules`、`audits`。
- **自动化验收标准**：全断网环境下在被叫当地 `23:00` 发起 100 通普通批量外呼，100% 被拦截顺延至次日开放窗，零夜间误拨。

#### `F-021` `0.1s` 动态红线词库、否定前缀防误杀与值班外线 `DTMF 1` 溢出兜底
- **适用版本**：`both`（P4-3 右舱）
- **操作角色**：`org_admin`、`supervisor`（兼容 MCP `put_guard`）
- **路由与压降后界面载体**：P4-3 右舱：扁平 `guards` 规则表 + `48px` `<GlassSearch aria-label="检索红线拦截词条">` + 纯 CSS 暗曜石新增词条与口音沙盒测试输入框（`0` Context）+ 唯一发布键 `<GlassActionButton size="md" material="tinted" className="bg-rose-600 text-white">` + 删词确认 `<GlassDialog alert>`。
- **正常交互流与核心业务规则**：
  1. 管理监控客户右声道 `80ms` Partial-ASR 的红线词组与近音字 `aliases`，编译为双数组 Aho-Corasick 自动机无锁热更新；内置延迟拨测沙盒实时返回命中 `code` 与微秒级耗时。
  2. **否定前缀防误杀**：内置前 `4` 字否定前缀状态机（如“不难受 / 没有异常”豁免秒转人工），录入单字高频虚词时自动告警碰撞率。
- **异常与边界处理**：
  - **全员满线溢出值班手机防假摘机（QA-03 终裁）**：命中 `flush_transfer` 但在线坐席 `10s` 未接或全员离线满线时，自动发起带 `emergency_redline_overflow=true`（豁免零余额拦截）的值班外线固话/手机 B-leg；接通后播放 `1.5s` 急单提示音并**强制等待值班人员按数字键 `1`（`DTMF 1`）确认**后方执行 `uuid_bridge`（彻底杜绝手机关机转运营商语音信箱/秘书台假摘机吞单！超时未按 `1` 自动轮询下一值班号并触发 `push_alert`）。
- **关联 API 与数据表**：`GET/POST/PATCH/DELETE /api/v1/guards`、`POST /api/v1/guards/test`；读写 `guards`、`audits`。
- **自动化验收标准**：热更新词条 `<=100ms` 生效；命中词后下行 TTS 清空耗时 `<=15ms`；模拟值班手机转语音信箱未按 `DTMF 1` 时绝不误桥接并 `5s` 后自动轮询第二值班号。

#### `F-022` 动态结构化采集表单（`schemas`）可视化编排与右声道证据锁强制审计
- **适用版本**：`both`（P4-4 下区）
- **操作角色**：`org_admin`、`supervisor`（兼容 MCP `put_schema`）
- **路由与压降后界面载体**：`/admin/schemas`（P4-4 常驻 `7` Context）：扁平字段表 + 右侧扁平精调抽屉（字段键名用纯 CSS 暗曜石框 `0` Context，数据类型 `<GlassSelect>`，必填与强制右声道证据 `<ToneCheckbox>`，`40px` 底栏 `<GlassButtonGroup size="md">` + 唯一发布键 `<GlassActionButton size="md" material="tinted" className="bg-sky-600 text-white">`）。
- **正常交互流与核心业务规则**：
  1. 零代码定义采集字段契约（编译为标准 JSON Schema 存入 `schemas.spec` 并递增 `version`），默认 `need_evidence = true`。
  2. **双层防幻觉右声道证据锁**：任何写入 `records` 的操作均受 Go 预检与 PG17 内核触发器 `check_record_evidence()`（`001_init.sql:283-343`）双重锁死——引用的每条 `utterance_seq` 必须真实存在于当通 `utterances` 且 **`channel == 1`（100% 客户右声道亲口原声，物理禁止拿 `channel == 0` AI 自己的提问充当客户确认证据！）**。
- **异常与边界处理**：
  - **历史版本不可变**：修改已有 `records` 引用的 `schema` 自动新建 `version + 1`，历史归档永远绑定当通 `schema_id` 版本。
  - **客户未明确回答防胡编**：缺少 `channel=1` 证据锚点时自动转为待人工跟进 `briefs`，数据库内核硬阻断无据伪造入库。
- **关联 API 与数据表**：`GET/POST /api/v1/schemas`；读写 `schemas`、`records`、`utterances`、`audits`。
- **自动化验收标准**：构造 `channel=0` 或不存在的 `utterance_seq` 写入 `records`，100% 返回 `422 right_channel_evidence_required`。

#### `F-023` 空间规则目录（WeKnora 知识库面板）与 `60ms` 召回分调试台
- **适用版本**：`both`（P4-4 知识切页）
- **操作角色**：`org_admin`、`supervisor`
- **路由与压降后界面载体**：P4-4 扁平文档解析进度列表 + 纯 CSS 模拟提问调试框 + `<GlassButtonGroup>` 触发 `60ms` 快路径召回实测 + `<ToneSlider>` 相似度阈值 + 唯一 `<GlassActionButton>` 上传文档。
- **正常交互流与核心业务规则**：
  1. 彻底隐藏 WeKnora 原生复杂控制台：拖拽上传规范文档后由 `toned` 强注服务端认证的 `tenants.kb_space_id` 转发至内网 WeKnora `docreader` 完成切片与 `BAAI/bge-m3` 1024 维向量 + BM25 混合索引，同步维护本地 `entries` 快捷词条。
  2. 内置 `60ms` 通话快路径调试器，实测展示预算内命中的 Top-3 切片、混合得分与耗时。
- **异常与边界处理**：
  - **检索超时通话零卡顿（Fail-Open）**：WeKnora 响应超 `60ms` 时立即命中租户级缓存或优雅跳过扩展背景，确保电话端到端首包 `< 600ms`，并约束大模型（LLM）仅基于确定性已知事实礼貌应答、绝不编造。
  - **跨租户零串库**：客户端禁传空间 ID，100% 由服务端从 `tenants` 行注入 `kb_space_id`。
- **关联 API 与数据表**：`GET/POST/DELETE /api/v1/kb/docs`、`POST /api/v1/kb/search-test`、`GET/POST /api/v1/entries`；读写 `entries`、`tenants`。
- **自动化验收标准**：向 WeKnora 注入 `500ms` 延迟时，通话检索在 `60ms` 准时熔断返回不阻塞 TTS；跨租户检索对方专有文档命中率恒为 `0%`。

#### `F-024` 资源排班矩阵、三级 `source_rank` 优先级锁、扇出预览与 3 分钟防抖撤回
- **适用版本**：`both`（P4-4 上区）
- **操作角色**：`org_admin`、`supervisor`（兼容外部同步接口与 MCP `put_schedule`）
- **路由与压降后界面载体**：P4-4 纯扁平 CSS Grid 排期热力表 + 持锁等级 `<GlassBadge>`（`人工`/`同步`/`默认`）+ 资源 `<GlassSelect>` + 日期 `<GlassDateReel mode="date">` + 锁定期禁改 `<ToneSwitch>` + 状态扇出确认 `<GlassDialog alert>` 嵌 `<GlassSlideToConfirm size="md">`。
- **正常交互流与核心业务规则**：
  1. **三级 `source_rank` 防外部同步回刷锁**（`001_init.sql:169` & `ops.go:748`）：`rank=1` 默认模板 < `rank=2` 外部业务系统定时同步 < `rank=3` 主管人工紧急关闭锁死；凡 `new_rank < existing_rank` 直接拒绝返回 `409 schedule_rank_locked`，彻底杜绝主管手动紧急停用后被外部系统 5 分钟定时全量同步脚本又刷回 `OPEN` 的事故！
  2. **影响面预览与 3 分钟防抖撤回**：`OPEN -> CLOSED` 前弹窗预列受影响名单数；滑动确认后同事务更新 `schedules` 并写 `outbox` `schedule.closed` 事件通知协同群准备改期方案；3 分钟内点撤回恢复 `OPEN` 可原子取消全部未拨 `queued` 任务。
- **异常与边界处理**：
  - **并发抢最后 1 个余号防超卖**：多路通话同时改约同一时段时，PG `FOR UPDATE` 行锁确保 `quota_used <= quota_total` 零超卖，落选路即时顺滑推荐次优时段。
- **关联 API 与数据表**：`GET/POST/PATCH /api/v1/resources`、`GET/PUT /api/v1/schedules`、`POST /api/v1/schedules/:id/revert`；读写 `resources`、`schedules`、`outbox`、`audits`。
- **自动化验收标准**：对 `source_rank=3` `CLOSED` 排期发 `source_rank=2` `OPEN` 请求 100% 返 `409 schedule_rank_locked`；撤回后未起呼队列 100% 清零。

#### `F-025` 批次外呼任务创建、五重名单预检、并发调速与六阶转化漏斗
- **适用版本**：`both`（P4-5 上区）
- **操作角色**：`org_admin`、`supervisor`（兼容主管审批后的 MCP `queue_calls`）
- **路由与压降后界面载体**：`/admin/calls`（P4-5 常驻 `7` Context）：`48px` 顶栏（`<GlassSearch aria-label="检索批次名称或被叫号码">` + `<GlassSelect>` + 唯一 `<GlassActionButton size="lg" material="tinted" className="bg-emerald-600 text-white">` 新建外呼批次）+ **纯 CSS 扁平漏斗折叠面板（清退 `GlassAccordion` 消除按项倍增 WebGL 开销！）** + 并发调速 `<ToneSlider>` + 全批次急停 `<GlassDialog alert>` 嵌 `<GlassSlideToConfirm size="md">`。
- **正常交互流与核心业务规则**：
  1. 导入 CSV 或按 `entries` 标签筛选目标，**入队前执行五重确定性门禁清洗**：① E.164 归一化与批次内去重；② 过滤 `entries.opt_out == true` 退订黑名单；③ 校验 24h 同被叫呼叫频次上限；④ 校验归属地离线 IANA 静默窗；⑤ `cloud` 校验 `review_sig` 合规签名与微元余额评估。
  2. 实时展示六阶漏斗（总数 -> 待呼 -> 1.5s 早媒振铃探测 -> 接通对话 -> 达成右声道证据确认 -> 红线转人工或待回拨），支持动态调速与一键急停。
- **异常与边界处理**：
  - **口头退订即时焊死**：客户口述“不要再打”通后自动置 `entries.opt_out = true`，后续任何批次预检自动剔除。
  - **幂等防重拨**：映射 `outbox.dedup_key` 唯一索引，网络重试零重复拨打。
- **关联 API 与数据表**：`POST /api/v1/batches`、`POST /api/v1/batches/:id/pause`、`POST /api/v1/batches/:id/abort`、`GET /api/v1/calls`；读写 `calls`、`entries`、`outbox`、`audits`。
- **自动化验收标准**：混入 `opt_out=true`、重复号与超频号的名单在起呼前 100% 被精确剔除并输出明细；点击急停 `<500ms` 停止新出局 `INVITE`。

#### `F-026` 双声道 2D 独立波形质检台、点字段秒跳右声道原声与四维防拖库（复议 D 终裁）
- **适用版本**：`both`（P4-5 下区常驻取证复盘仪）
- **操作角色**：`supervisor`、`auditor`、`org_admin`
- **路由与压降后界面载体**：P4-5 扁平话单宽表 + 底部双轨独立 2D `<canvas>` 波形仪（**轻量 2D 绘图，`0` WebGL Context**！上轨青色 `Ch0` AI/坐席，下轨琥珀色 `Ch1` 客户原声，标注红线锚点）+ `40px` 传输控制 `<GlassButtonGroup size="md">`（播放暂停 / 独奏左轨 Ch0 / 独奏右轨 Ch1 / 跳至红线帧）+ `20ms` 帧级拖拽轴 `<ToneSlider>`。
- **正常交互流与核心业务规则**：
  1. **WebAudio `384KB` 滑窗零落盘播放**：`Bridge.FetchAudioChunk` 拉取 `64KB`（`2s`）`AES-256-GCM` 分片在内存解密送入 WebAudio `ChannelSplitterNode`，支持一键关闭左轨 AI 音、**单独独奏听取右声道 `Ch1` 纯净客户原声**，全程在 `%TEMP%` 与浏览器缓存 `0` 临时文件落盘。
  2. **点结构化字段秒跳客户亲口原声**：点击右侧 `records` 任意字段值，波形游标立即精准跳转至 `records.evidence` 记录的 **`[start_ms, end_ms]` 右声道毫秒区间** 并高亮复听客户亲口确认原话！
- **异常与边界处理**：
  - **四维分级防拖库风控（零误伤人工秒挂快筛、绞杀慢速截头爬虫）**：① 单席并发流 `MaxStreams = 2`（新开第 3 流自动销毁第 1 流密钥）；② 解密音频时长桶 `<= 300s/60s`、`<= 3600s/1h`；③ **真秒挂豁免 vs 长单截头嗅探**：`calls.duration_sec <= 6` 的真秒挂/空号单播完豁免截头计数且单量权重按 **`0.15`** 折算（质检员用键盘每分钟快切 50 通秒挂单 `0%` 误伤），而对 `duration_sec >= 20` 的实质长对话若拉取 `< 10s`（且完播率 `< 30%`）即断流，`15m` 内满 `15` 通立即判定「慢速截头嗅探」弹出 Step-up MFA + 前台焦点核验；④ `duration_sec > 6` 实质独立 `call_id` 默认 `<= 120 通/h`、`<= 300 通/24h`（全量专项复盘可由 `org_admin` 签发限时 `qa_batch_grant` 提额），3 次拒验冻结会话（`429 audio_rate_frozen`）并告警 `org_admin`。
  - **锁屏与登出内存擦除**：触发 `F-006` 锁屏或登出瞬间，内存 PCM `ArrayBuffer` 立即 `.fill(0)` 归零。
- **关联 API 与数据表**：`GET /api/v1/calls/:id/detail`、`GET /api/v1/calls/:id/stream`；只读查询 `calls`、`utterances`、`records`、`audits`。
- **自动化验收标准**：点 `records` 字段 `100%` 精准跳至对应 `channel=1` `[start_ms, end_ms]`；人工 1 分钟连续快筛 40 通 `3s` 秒挂单全程 `0` 拦截；脚本对 `60s` 长通话连续 15 通只拉前 `6s` 即断流 100% 触发 Step-up MFA 拦截；磁盘零音频残留。

#### `F-027` 51-bit `BCH(63,51)` 扩频水印与 `tone.seal.v2` 哈希链离线司法验真与导出
- **适用版本**：`both`（P4-5 验真抽屉）
- **操作角色**：`auditor`、`org_admin`、`supervisor`
- **路由与压降后界面载体**：P4-5 验真徽标 `<GlassBadge>`（`验真`/`篡改`）+ `<GlassButtonGroup>` 内离线文件核验触发 + 导出司法存证包（须二次复核）`<GlassDialog alert>` 嵌 `<GlassSlideToConfirm size="md">`。
- **正常交互流与核心业务规则**：
  1. 发生服务争议时经复核导出标准司法存证包（原始双声道 `8kHz` `.wav` + `.seal.json` + PDF 验真报告，强制记入 `audits` 高敏导出台账并走独立导出低配额）。
  2. 内置离线篡改定位验真器（对接 `internal/seal/chain.go:219` `VerifyWAV` + DCT-QIM 水印解码器）：逐秒校验双轨 `HMAC-SHA256` 哈希链、`RightSHA` 右声道摘要、`mode` 纪元标签以及 `AI_SYNTH` 段左声道 `600-2600Hz` `BCH(63,51,t=2)` **51-bit 大端载荷 `[3b ver=0b010 | 16b tenant_tag16 | 32b wm_tag32]`**（通过 `(tenant_id, wm_tag32)` 索引秒级反查原通话记录）。
- **异常与边界处理**：
  - **`1s` 级精准篡改定位**：删减 200ms 片段、翻转右声道第 17 秒任意 1 bit LSB 或在 `HUMAN_AGENT` 人工段混入 AI 合成音，验真器立即标红输出精确到 `seq=17 (17000ms)` 的篡改定性（`right channel hash mismatch / frame boundary mismatch / SYNTHETIC_IN_HUMAN_EPOCH`）。
- **关联 API 与数据表**：`POST /api/v1/seal/verify`、`POST /api/v1/calls/:id/export-evidence`；读写 `calls`、`audits`。
- **自动化验收标准**：篡改立体声 WAV 右声道第 17 秒 1 bit 或裁剪片段送检，`100%` 检出并精确定位至 `seq=17`；G.711 转码音频 100% 解出正确 `ver=2, tenant_tag16, wm_tag32`。

#### `F-028` 机构全链路脱敏操作审计台账（月度分区追加写防删改）
- **适用版本**：`both`（P4-5 审计切页）
- **操作角色**：`auditor`、`org_admin`
- **路由与压降后界面载体**：原生扁平虚拟滚动日志宽表（千行 `60fps` 零玻璃行）+ 复用 P4-5 `48px` `<GlassSearch>` + `<GlassSelect>` + 扁平 CSV 导出按钮。
- **正常交互流与核心业务规则**：
  1. 记录本机构全部登录/锁屏/VDI 换绑冲突、设备吊销、口令重置、路由/红线/表单/排期锁变更、`/api/bot` 写操作、录音播放及存证导出，自动经 `RedactText` 抹除密钥与隐私字段并串接 `prev_hash -> row_hash` 哈希链。
  2. `audits` 按 36 位小写 UUIDv7 `TEXT` 月度分区并挂载 `trg_audits_immutable` 触发器，满足三级等保 `>= 180 天` 不可抵赖留存要求。
- **异常与边界处理**：
  - **`org_admin` 亦物理禁删改**：即便通过 `org_admin` 权限或 `tone_app` 连接池尝试删除修改审计行，PG17 内核 `100%` 抛错拦截。
- **关联 API 与数据表**：`GET /api/v1/audits`、`GET /api/v1/audits/export`；追加写与只读查询 `audits`。
- **自动化验收标准**：敏感管理动作 `<=50ms` 产生脱敏 `audits` 行；执行 `DELETE/UPDATE` SQL 100% 触发 `audit_immutable_violation`。

---

### 3.4 【M4 一线坐席桌面工作台（Agent Desktop）】（`F-029` ～ `F-036`）

#### `F-029` WebRTC 软电话常驻状态舱、耳麦热插拔自检与 `90s` 无感动态续期
- **适用版本**：`both`（**仅限 `cmd/toneapp` P2 左舱，`VITE_TARGET=web` 编译期物理剥离**）
- **操作角色**：`agent`、`supervisor`（应急兜底接单时）
- **路由与压降后界面载体**：`/workspace/phone`（P2 常驻严控 `7` Context）：顶栏 `<GlassTabs>` + 状态 `<GlassBadge>`（`示闲`/`候补`/`示忙`/`通话`）+ 左舱状态外显组 `<GlassSelect>`（`48px`）+ **纯 CSS 高对比暗曜石排队检索直拨框（`0` Context，对齐复议 E 红队校准！）** + `40px` 话务联排 `<GlassButtonGroup size="md">`（静音 / 保持 / 拨号盘 / 挂断，4 键共享 `1` 玻璃体）+ 耳麦增益 `<ToneSlider>`。
- **正常交互流与核心业务规则**：
  1. **零静态分机密码 + 并发席位锁联动**：切「示闲」时由 Go 宿主附 `X-Tone-PoP`（绑当前 `conn_id`）请求 `POST /api/v1/rtc/credentials`，服务端原子占 1 个 Redis 席位 $N$ 并签发 `90s` Kamailio SIP HMAC 凭证与 `1h` TURN HMAC 凭证，后台每 `60s` 静默续期重注册，在途 SRTP 通话 `0` 断流。
  2. 内置麦克风/扬声器回路检测与 USB 耳麦热插拔监听，拔出耳麦瞬间 `<GlassToaster maxVisible={1} gather={false} />` 提示切换音频设备。
- **异常与边界处理**：
  - **满 $N$ 席优雅候补排队**：同时在线示闲已达上限 $N$ 时，第 $N+1$ 名坐席返回 `429 seat_limit_reached` 自动转入 `standby_queued` 候补队列（可正常使用 P3 协同群与归档草稿，前序坐席下线或 `180s` 锁屏瞬间自动递补获锁示闲）。
  - **同工号异机抢登 `<50ms` 踢旧**：员工在工位 B 登录确认抢占后，`toned` `<50ms` 下发 `ul.rm` 抹除工位 A SIP 注册并推 `session.superseded` 清空工位 A 内存态。
- **关联 API 与数据表**：`POST /api/v1/rtc/credentials`、`POST /api/v1/rtc/presence`；读写 Redis `tone:seats:{tid}`、`devices`、`audits`。
- **自动化验收标准**：客户端零静态 SIP 密码；$N=3$ 时第 4 台请求凭证 100% 返 `429` 入候补；异机抢登后旧机 `<=50ms` 无法呼入呼出。

#### `F-030` `0.1s` 红线急单 `WindowSetAlwaysOnTop` 跨桌面强置顶弹屏与防误触滑轨秒接
- **适用版本**：`both`（`cmd/toneapp` 全视图跨屏最高优拦截能力）
- **操作角色**：`agent`、`supervisor`
- **路由与压降后界面载体**：全局单顶层模态槽 `<GlassDialog alert modal="trap-focus">`（内嵌扁平红线触发词胶囊与前 `30s` 客户右声道原话实时滚动摘要）+ 底部 `48px` 防误触接管滑轨 `<GlassSlideToConfirm size="md" fillClassName="bg-rose-600 text-white" onConfirm={claimBridge}>`（跨屏弹出时压栈替换任何普通弹窗，增量严格封顶 `+2` Context，全站任意页叠加后总峰值 `<= 10 < 16`！）。
- **正常交互流与核心业务规则**：
  1. 客户右声道命中 `flush_transfer` 红线词瞬间，`toned` `<=15ms` 清空下行 AI 缓冲切安抚音，并向在线示闲坐席 WSS 推送 `guard.alert` 帧。
  2. `cmd/toneapp` Go 宿主收到帧在 `<35ms` 内执行 `WindowUnminimise` + `WindowShow` + **`WindowSetAlwaysOnTop(true)`** 穿透一切全屏外部软件强置顶弹屏并响起提示音。
  3. 坐席快速浏览前 `30s` 客户右声道原话并拉满 `<GlassSlideToConfirm>`（彻底杜绝正在打字时空格/回车误接或误拒），获锁执行 FreeSWITCH B2BUA `uuid_bridge` 无缝接管通话，接管后自动释放窗口强制置顶恢复正常层级。
- **异常与边界处理**：
  - **同组并发抢单原子锁**：扇出至同组多名坐席时仅首位拉满滑轨者获锁桥接，其余坐席弹窗 `<50ms` 收到 `guard.claimed` 自动收起。
  - **10s 未接自动溢出升级**：`10s` 无人接管自动升级扇出至 `supervisor` 及带 `DTMF 1` 防语音信箱校验的值班应急外线（见 `F-021`）。
- **关联 API 与数据表**：WSS `/api/v1/ws` (`guard.alert` / `guard.claimed`)、`POST /api/v1/calls/:id/claim`；读写 `calls`、`utterances`、`outbox`、`audits`。
- **自动化验收标准**：从 ASR 吐出红线分片到最小化在托盘的 `toneapp` 置顶弹出前 `30s` 原话，端到端实测延迟 `<= 80ms`（`< 0.1s`）；接管前后立体声 WAV 连续不断帧且 `seal` `mode` 由 `AI_SYNTH` 精准切为 `HUMAN_AGENT`。

#### `F-031` 通话中实时双轨 `<svg>` 声波折射与动态采集表单伴随补证
- **适用版本**：`both`（`cmd/toneapp` P2 中央与右舱）
- **操作角色**：`agent`、`supervisor`
- **路由与压降后界面载体**：P2 中央顶部 `128px` 声波折射视窗 `<GlassCard live={isCallActive} blur={2} tint={0.45}>`（底层衬双声道实时 `<svg>` 矢量声波包络）+ 下方纯扁平 `utterances` 双轨滚动字幕流（`0` 玻璃行）+ 右舱纯 CSS 暗曜石表单核对区 + 标记提交唯一动作 `<GlassActionButton size="md" material="tinted" className="bg-emerald-600 text-white">`。
- **正常交互流与核心业务规则**：
  1. 通话中 `<GlassCard live>` 实时折射 `Ch0`（青色）与 `Ch1`（琥珀色）分轨声波，下方实时追加双轨流式字幕。
  2. 右舱同步展示 AI 已提取的 `records` 草稿字段；人工坐席口头补充核实后，点选修正字段值并点击客户刚刚说出的那句右声道 `channel=1` 字幕行完成证据锚点绑定保存。
- **异常与边界处理**：
  - **挂机零 GPU 休眠**：收到 `CHANNEL_HANGUP` 瞬间置 `live={false}`，弹簧静止后 WebGL2 帧循环完全停摆（`0%` 空闲 GPU）。
  - **人工保存同守右声道铁锁**：未绑定当通 `channel=1` 客户确认原话行提交必填证据字段时，前端高亮引导点选客户语句，后端触发器双重兜底。
- **关联 API 与数据表**：WSS `/api/v1/ws` (`call.utterance` / `call.level`)、`PUT /api/v1/calls/:id/record`；读写 `calls`、`utterances`、`records`。
- **自动化验收标准**：通话态帧率 `>= 55fps`；挂机 `1s` 后 `requestAnimationFrame` 重绘次数降为 `0`。

#### `F-032` 声纹门锁实时核验状态指示与受保护信息（`protected_meta`）安全解锁
- **适用版本**：`both`（`cmd/toneapp` P2 右舱）
- **操作角色**：`agent`、`supervisor`
- **路由与压降后界面载体**：P2 右舱顶部扁平门锁状态横条（`锁定待10s声纹核验` / `声纹已核验 0.86` / `未通过请人工核身`）+ 人工核身解锁复用单顶层 `<GlassDialog alert>` 嵌 `<GlassSlideToConfirm size="md">`。
- **正常交互流与核心业务规则**：
  1. `entries.gate_mode == 'voiceprint'` 的高敏外呼起呼时 `calls.gate_state = 'locked'`，敏感详情 `protected_meta` 在服务端对 LLM、MCP 与前端 JSON **100% 物理剔除**。
  2. 8kHz `eres2netv2` 实时声纹余弦相似度 `>= 0.78` 自动置 `verified` 推送解锁详情；若接听人声音沙哑连续 2 次未过自动转接人工坐席，人工口头核对预设辅助身份要素（核身回答已落入右声道 `channel=1` 存证）后，绑定该 `utterance_seq` 拉动 `<GlassSlideToConfirm>` 解锁调阅并记入 `audits`。
- **异常与边界处理**：
  - **防抓包偷窥**：`gate_state == 'locked'` 期间抓包响应中 `protected_meta` 字节数恒为 `0`（绝非前端 CSS 遮罩）。
- **关联 API 与数据表**：`POST /api/v1/calls/:id/unlock-gate`；读写 `calls`、`voices`、`audits`。
- **自动化验收标准**：`locked` 态调 `/detail` 响应 `protected_meta` 为空；人工解锁请求若未传合法的当通 `channel=1` `utterance_seq` 100% 返回 `422 right_channel_evidence_required`。

#### `F-033` 同源挂载企业白标多智能体协同工作台（零二次登录 · 零 `iframe`）
- **适用版本**：`both`（`cmd/toneapp` P3 视图，顶栏 `<GlassTabs>` 透镜滑行秒切）
- **操作角色**：`agent`、`supervisor`、`org_admin`、`auditor`（只读）
- **路由与压降后界面载体**：`/workspace/collab`（P3 常驻严控 `6` Context）：同源 React 19.3.1 挂载白标 `ds-bot/src/client`（物理短路 `avatar/live.js`、`maplibre-gl`、`widget-cell.js` 为 `0` WebGL）；左栏 `48px` `<GlassSearch aria-label="检索历史协同会话">`；中央消息流**仅最新 1 张处于思考或调工具态的焦点卡挂载 `<GlassCard live>`**（其余气泡 100% 扁平渲染）；底部 `48px` 输入舱采用扁平策略胶囊 + `<GlassInput clearable clearLabel="清空指令" aria-label="输入多智能体协同指令">` + 全屏唯一 `<GlassActionButton size="lg" material="tinted" className="bg-indigo-600 text-white">`（水滴箭头吸收动效）。
- **正常交互流与核心业务规则**：
  1. 100% 复用 `toneapp` Go 内存会话与硬件 `X-Tone-PoP` 签名，**彻底消灭二次登录框、个人社交云账号入口与手机扫码配对页**。
  2. 房间列表经 `toned:8080/api/bot` 出向按 `users.allowed_rooms` 物理裁剪；群内发言由网关自动硬前置实名身份戳 `[姓名 (login) · 角色]`；`outbox` 投递的排期紧急关闭或通后高风险简报自动触发群内智能体汇总处置建议。
- **异常与边界处理**：
  - **无沙盒标准版与休眠平滑唤醒**：`cloud` `standard` 版自动隐藏协同页签；旗舰版沙盒空闲 `30m` 休眠后切入 P3 由 `toned` `singleflight` `2~4s` 无 `502` 平滑唤醒（焦点 `<GlassCard live>` 展示唤醒呼吸光斑）。
  - **跨科室抓包硬阻断**：手动构造未授权 `roomId` 请求 `POST /api/bot` 100% 返回 `403 room_access_denied`。
- **关联 API 与数据表**：`POST /api/bot`、`GET /api/bot/file/:id`；关联 `tenants`、`users`、`outbox`、`audits`。
- **自动化验收标准**：切入 P3 零登录弹窗、DOM 零 `<iframe>`、产物过 Gate-5 零基座品牌/遥测残留、10 个 Bot 同群活跃时整窗 WebGL2 Context 恒定 `<= 9`。

#### `F-034` 协同群高危 MCP 动作（批量外呼 · 排期关闭 · 群发短信）主管滑轨审批门禁
- **适用版本**：`both`（`cmd/toneapp` P3 及 `onprem` `:8081` 应急台）
- **操作角色**：`supervisor`、`org_admin`（一线 `agent` 呈只读禁用态）
- **路由与压降后界面载体**：P3 单顶层模态槽 `<GlassDialog alert modal="trap-focus">`（展示拟执行的 MCP 工具名、目标人数、外显路由及预计微元）+ `<GlassSlideToConfirm size="md" onConfirm={approveMcp}>`。
- **正常交互流与核心业务规则**：
  1. 彻底阻断“大模型幻觉或来电者语音越狱导致系统擅自给数百名服务对象拨电话/发短信/锁排期”：凡外部事件自动推理轮次触发 `queue_calls`、`put_schedule` 或批量 `send_sms`，均挂起为 `30m` 有效待审批单并在协同群渲染审批卡。
  2. `supervisor / org_admin` 核对无误后拉动 `<GlassSlideToConfirm>`，由桌面端附加实时 `X-Tone-PoP`（或 `:8081` 应急台附加实时 `X-Tone-StepUp` TOTP/WebAuthn，`audits` 标 `'web_emergency_mfa'`）验签放行落入 `outbox` 执行。
- **异常与边界处理**：
  - **越权点批拦截**：`agent` 尝试调用审批确认接口 100% 返回 `403`。
  - **超时自动作废**：待批单超 `30m` 未确认自动置 `expired`，防数小时后误滑发出陈旧通知。
- **关联 API 与数据表**：`POST /api/v1/mcp/approvals/:id/confirm`；读写 `outbox`、`schedules`、`calls`、`audits`。
- **自动化验收标准**：外部通话转写触发的自动轮次直调 `queue_calls` 100% 返回挂起审批态，未经主管硬件/Step-up 验签无法产生任何出局呼叫。

#### `F-035` 通后风险分级简报（`briefs`）待办箱与乐观锁一键回拨闭环
- **适用版本**：`both`（`cmd/toneapp` P2 右舱切页）
- **操作角色**：`agent`、`supervisor`
- **路由与压降后界面载体**：P2 右舱扁平待跟进简报列表（按 `critical / high / normal` 左侧色条分级，过滤采用纯 CSS 扁平胶囊 `0` Context）+ 复用 P2 唯一 `<GlassActionButton size="md">` 执行领单回拨或归档办结。
- **正常交互流与核心业务规则**：
  1. 汇聚需人工二次回访的 `briefs`（展示 `<= 1200` 字核心事实摘要与关联右声道原声锚点）。
  2. 点击领单回拨通过乐观锁写入 `claimed_by` 与 `claimed_until (NOW()+5m)`，直接驱动本机软电话经合规路由呼出，回拨通话串联至同一 `entry_id` 时间轴，办结填写结论（锁屏时支持 `<2KB` Go 内存加密暂存）。
- **异常与边界处理**：
  - **防双人重复拨打**：坐席 A 持有未过期 `claimed_until` 期间，坐席 B 点击同单即时提示已被认领。
  - **超时升级催办**：`critical` 简报超 `5m` 无人认领自动高亮提醒 `supervisor` 并向协同群重发催办通知。
- **关联 API 与数据表**：`GET /api/v1/briefs`、`POST /api/v1/briefs/:id/claim`、`POST /api/v1/briefs/:id/resolve`；读写 `briefs`、`calls`、`audits`。
- **自动化验收标准**：两坐席并发点击同一 `brief` 领单，严格仅 1 人成功获锁，零撞单重拨。

#### `F-036` 瘦终端与 VDI 云桌面「轻量视图」无感自动熔断、`#112` 原生回退与手动热切
- **适用版本**：`both`（`toneapp` 与 Web 端全局生效）
- **操作角色**：全角色终端本地即时生效
- **路由与压降后界面载体**：P2 顶栏/全局设置区 `<ToneSwitch label="轻量视图" />`（通过 `controls-gate.tsx` 双态门控渲染：有硬件 WebGL2 时共享 1 张原生控件画布；无 WebGL2 或开启轻量态时自动切换为高对比暗曜石青色实色原生 `<button role="switch">`，100% 免疫原厂 `#112` 空白隐形缺陷！）。
- **正常交互流与核心业务规则**：
  1. 面向无独立显卡的老旧办公瘦终端、Citrix / 深信服 VDI 云桌面及 RDP 远程桌面软件光栅化环境。
  2. **自动探测 + 手动热切双闭环**：① 用户随时可手动拨动「轻量视图」开关并持久化本地配置；② 运行时 `probeWebGL2Hardware()` 首帧检出软件模拟渲染器（`SwiftShader / Basic Render Driver / llvmpipe`）、捕获 `webglcontextlost`、或前台可见态连续 `3s` `< 24 FPS` 时，**`0ms` 自动切入 `lite` 轻量视图**——所有 `GlassLayer` 组件走原厂内置静态 CSS `fallback`，所有 `ToneSwitch / ToneCheckbox / ToneSlider` 切高对比原生控件，停止全部弹簧与 `live` 折射循环，并通过 `<GlassToaster>` 提示流畅保护已生效。
- **异常与边界处理**：
  - **热切零业务中断铁律**：切换轻量视图仅替换底层视觉材质层，**绝不卸载或重挂载 React 业务状态树，正在进行的 WebRTC 通话、双轨波形播放与未保存输入内容 100% 零断音、零丢失**！
- **关联 API 与数据表**：纯前端 `controls-gate.tsx` 与 Wails 本地偏好配置（零网络阻塞）。
- **自动化验收标准**：在禁用 GPU（`--disable-gpu` / 软件渲染）或注入 `WEBGL_lose_context.loseContext()` 故障时，`<= 50ms` 内全屏按钮、开关、勾选框与滑杆 100% 清晰可见可点击（零 `#112` 空白黑块），在途软电话 RTP 音频流 `0` 丢包。
