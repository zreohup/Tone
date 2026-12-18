# 07-pro-vault：主动式极简交付、多租户双层加密金库与全生命周期反孤岛闭环契约

> **所属总纲**：根目录 `SPEC.md` · `specs/00-index.md` · `specs/06-biz-loop.md` · `GEMINI.md`  
> **代码基线**：`main @ 2055acc`（Wave 8 已闭环提交：5 个迁移文件、22 张强制 RLS 表、11 个 `tone_sys` 窄函数、首屏 JS `250,529 B` web / `250,526 B` desktop）  
> **覆盖波次**：Wave 9（主动式内网与云端交付、政企多租户独立 SIP 与模型加密凭据金库、总后台与子后台防冲突治理锁、22 项跨页孤岛清零、三维立体去 AI 化治理）  
> **架构门禁红线**：严格遵守既有 14 个 `internal/*` 单层包边界、文件名去扩展名 `<= 20` 字符（带 `*_test.go` 的 Go 源文件 `<= 15` 字符）、`migrations/001_init.sql` 与 `migrations/embed.go` 及 `./ds-bot` 零改动、未登录首屏同步 JS `<= 255,000 B`（硬红线 `<= 260,000 B`）、全路由峰值 WebGL2 上下文 `<= 5`。

## 一、设计哲学与核心安全不变量

### 1.1 面向常规政企与商业机构的「全链路被动转主动」原则
在不触及军工涉密特种物理隔离流程的前提下，面向常规政企、公共服务热线与商业呼叫中心交付，必须在不降级任何底层密码学基线（TLS 1.3 证书指纹锚定、Ed25519 离线许可验签、ECDSA P-256 持有证明 PoP、PostgreSQL 17 `FORCE ROW LEVEL SECURITY`）的基础上，把所有「人工上服务器抄令牌、手工分发客户端配置、手敲 Linux 配置文件、跨四个菜单猜顺序拼装、靠盲猜排查错误」的被动断点，全面重构为**自动探测、单链接引导、五秒短码配对、主动扫描嗅探、四步成套编排与自然中文可执行指引**。

### 1.2 坐席桌面端 `IssueRTCCreds` 90 秒动态 HMAC 凭证窗口的工程依据
坐席办公电脑上的 `toneapp` 原生客户端永不直连物理语音网关管理口，本地磁盘与内存中亦永不落盘任何运营商 SIP 网关密码或大模型密钥。当坐席登录并处于可接听就绪态时，`toned`（`internal/api/auth.go`）通过 `IssueRTCCreds(ctx, tid, uid, did, 90*time.Second)` 签发仅对内网媒体桥接通道生效的 90 秒动态 HMAC 分机凭证，其 90 秒有效期由三项实时话务安全约束共同锁定：
1. **覆盖 60 秒标准心跳周期与 30 秒网络抖动裕量**：WebRTC 与 SIP 信令保活心跳基准周期为 `60s`；客户端在 `60s` 节点静默预续期，预留 `30s` 容忍企业无线漫游、交换机生成树收敛或内核瞬时负载尖峰，避免正常办公坐席频繁掉线重注册。
2. **离席锁屏、席位抢占与撤权秒级收敛且不误断在途通话**：当坐席触发 `180s` 空闲锁屏（`away_locked`）、管理员递增 `auth_ver` 吊销权限或吊销终端设备时，服务端一方面主动下发 `KickSIPUser`，另一方面即便遇极端内网分区丢包，旧分机注册凭证亦在最长 `90s` 内物理失效，无法再发起新呼叫或接听新分配队列；而对于正在通话中的已桥接媒体流（RTP/SRTP），`90s` 注册凭证过期不会掐断已建立的媒体会话，确保客户通话自然收尾。
3. **阻断抓包重放与公用工位串号**：呼叫中心早晚班共用电脑或企业内网镜像抓包场景下，截获的瞬时 HMAC 凭证在 90 秒后即刻作废，彻底消除传统软电话将静态分机密码明文保存在本地配置文件带来的盗打与录音窃听风险。

## 二、多租户两级信封加密金库与双后台防冲突治理锁

### 2.1 数据库增量迁移契约（`migrations/006_tenant_vault.sql`）
严格对齐 `001_init.sql`（`public.tenants` 主键为 `tenant_id TEXT PRIMARY KEY`，所有租户业务表均为 `PRIMARY KEY (tenant_id, id)`）与 `002_auth.sql`（`tone_sys` 角色具备 `NOLOGIN BYPASSRLS`，`tone_migrator` 与 `tone_app` 为 `NOBYPASSRLS`）：

1. **`public.tenants` 治理锁与缓存纪元扩展**：
   - `sip_mode TEXT NOT NULL DEFAULT 'tenant_self' CHECK (sip_mode IN ('ops_managed', 'tenant_self'))`
   - `model_mode TEXT NOT NULL DEFAULT 'tenant_self' CHECK (model_mode IN ('ops_managed', 'tenant_self'))`
   - `allow_global_fallback BOOLEAN NOT NULL DEFAULT true`
   - `cred_epoch BIGINT NOT NULL DEFAULT 1`（每次变更凭据或切换托管锁自增，配合 `pg_notify('tone_cred_epoch', tenant_id)` 驱动各节点毫秒级热刷新）
   - **总控租户自锁硬防线**：新增 `BEFORE UPDATE OR DELETE ON public.tenants` 触发器 `trg_protect_ops_tenant`，物理拦截将 `tenant_id = 'ops'` 删除或改为非 `'active'` 状态；同步修正 `tone_sys.sys_ops_list_tenants()` 与 `tone_sys.sys_due_brief_tenants(TIMESTAMPTZ)` 追加 `WHERE t.tenant_id <> 'ops'`，并在返回列中带出 `sip_mode`、`model_mode`、`allow_global_fallback` 与 `cred_epoch`。

2. **`public.trunks` 写入零回显、主动拨测与反向注册扩展**：
   - `mode` 枚举扩展支持 `'static'`、`'byoc_tls'`、`'platform_pool'`、`'reverse_reg'`（当 `mode = 'reverse_reg'` 时允许初始 `host = ''`，由网关首次注册自动学习源地址）。
   - 新增 `secret_hint TEXT NOT NULL DEFAULT ''`、`managed_by TEXT NOT NULL DEFAULT 'tenant' CHECK (managed_by IN ('ops', 'tenant'))`、`probe_status TEXT NOT NULL DEFAULT 'unknown'`、`probe_rtt_ms INT`、`probe_detail TEXT NOT NULL DEFAULT ''`、`probe_at TIMESTAMPTZ`、`reg_source_addr TEXT NOT NULL DEFAULT ''`、`reg_contact_uri TEXT NOT NULL DEFAULT ''`、`reg_user_agent TEXT NOT NULL DEFAULT ''`、`last_reg_at TIMESTAMPTZ`、`reg_expires_at TIMESTAMPTZ`、`config_rev BIGINT NOT NULL DEFAULT 1`。
   - 对存量 `secret_enc IS NOT NULL AND octet_length(secret_enc) > 0 AND secret_hint = ''` 的记录自动回填掩码 `'••••••••'`。

3. **新建第 23 张 RLS 表 `public.provider_creds`**：
   - 主键与外键：`tenant_id TEXT NOT NULL DEFAULT 'local' REFERENCES public.tenants(tenant_id) ON DELETE CASCADE`，`id TEXT NOT NULL DEFAULT ('prc_' || public.tone_id7())`，`PRIMARY KEY (tenant_id, id)`。
   - 核心字段：
     - `category TEXT NOT NULL CHECK (category IN ('chat', 'realtime', 'asr', 'tts'))`
     - `protocol TEXT NOT NULL CHECK (protocol IN ('openai_compat', 'anthropic_compat', 'strata_local', 'doubao_rt', 'bailian_rt', 'moss_live', 'local_asr', 'local_tts'))`
     - `name TEXT NOT NULL`、`base_url TEXT NOT NULL`、`model_name TEXT NOT NULL DEFAULT ''`
     - `auth_scheme TEXT NOT NULL DEFAULT 'bearer' CHECK (auth_scheme IN ('none', 'bearer', 'header', 'aksk_json'))`
     - `auth_header TEXT NOT NULL DEFAULT 'Authorization'`
     - `extra_cfg JSONB NOT NULL DEFAULT '{}'::jsonb CHECK (jsonb_typeof(extra_cfg) = 'object')`
     - `secret_enc BYTEA`、`secret_hint TEXT NOT NULL DEFAULT ''`、`enc_ver SMALLINT NOT NULL DEFAULT 1`
     - `managed_by TEXT NOT NULL DEFAULT 'tenant' CHECK (managed_by IN ('ops', 'tenant'))`
     - `priority SMALLINT NOT NULL DEFAULT 1 CHECK (priority BETWEEN 1 AND 20)`
     - `is_default BOOLEAN NOT NULL DEFAULT false`、`enabled BOOLEAN NOT NULL DEFAULT true`
     - `probe_status TEXT NOT NULL DEFAULT 'unknown'`、`probe_rtt_ms INT`、`probe_detail TEXT NOT NULL DEFAULT ''`、`probe_at TIMESTAMPTZ`
     - `created_at TIMESTAMPTZ NOT NULL DEFAULT NOW()`、`updated_at TIMESTAMPTZ NOT NULL DEFAULT NOW()`
   - **内网免密与密文完整性联合约束**：
     `CHECK ((auth_scheme = 'none' AND secret_enc IS NULL) OR (auth_scheme <> 'none' AND secret_enc IS NOT NULL AND octet_length(secret_enc) >= 29))`（既支持内网免密 `Strata :8000` / `:8001` / `:8002` 一键绑定，又杜绝需鉴权通道写入空密文）。
   - **唯一索引与 RLS 隔离**：
     - 局部唯一索引 `UNIQUE (tenant_id, category, managed_by) WHERE is_default = true AND enabled = true`（支持每个租户在每类通道同时保留 `ops` 槽位与 `tenant` 槽位各一套默认凭据，切换治理锁时挂起而不误删）。
     - `ALTER TABLE public.provider_creds OWNER TO tone_migrator;`
     - `ENABLE ROW LEVEL SECURITY` + `FORCE ROW LEVEL SECURITY`，策略条件为 `tenant_id = NULLIF(current_setting('app.tenant_id', true), '')`；子后台写操作在 Go Store 层与策略层双重拦截对 `managed_by = 'ops'` 行的篡改。
     - `GRANT SELECT, INSERT, UPDATE, DELETE ON public.provider_creds TO tone_app, tone_sys;`

4. **`tone_sys` 受控 `SECURITY DEFINER` 运行时函数（属主统一为 `tone_sys`）与 `EnsureAppRole` / `GEMINI.md` 同步**：
   - `tone_sys.sys_resolve_provider_cred(p_tenant_id TEXT, p_category TEXT, p_cred_id TEXT DEFAULT NULL)`：根据该租户当前的 `model_mode` 治理锁返回有序候选加密信封 `(cred_id, category, protocol, base_url, model_name, auth_scheme, auth_header, extra_cfg, secret_enc, managed_by, dek_wrap, allow_global_fallback)`；`OWNER TO tone_sys`，`SET search_path = pg_catalog, public`，`REVOKE ALL FROM PUBLIC`，`GRANT EXECUTE TO tone_app`。
   - `tone_sys.sys_touch_sip_registration(p_tenant_id TEXT, p_trunk_id TEXT, p_source_addr TEXT, p_contact_uri TEXT, p_user_agent TEXT, p_expires_sec INT)`：供 SIP 注册鉴权通过后原子刷新反向注册网关的公网/内网 NAT 源地址与心跳到期时间，仅在首次上线或源地址漂移时触发 `pg_notify('tone_trunk_changed', ...)`。
   - **必须同步更新 `internal/store/db.go` 的 `EnsureAppRole` 与 `GEMINI.md` 第 4 章**：将 `provider_creds` 加入 `EnsureAppRole` 的 `GRANT SELECT, INSERT, UPDATE, DELETE` 表清单（从 22 张表升级为 **23 张强制 RLS 表**，`MIGRATIONS=6`、`PUBLIC_TABLES=23,RLS_ENABLED=23,RLS_FORCED=23`），并将 `GEMINI.md` 第 4 章更新为 23 张数据表与 13 个 `tone_sys` 受控窄函数。

### 2.2 两级信封加密与零回显防泄漏协议（`internal/seal/envelope.go`）
1. **根密钥 `KEK` 派生**：优先从环境变量 `TONE_SEAL_KEY`（32 字节 Hex 或 Base64，兼容 `TONE_SEAL_KEY_PREV` 平滑轮换）或宿主机 `0400/0600` 权限文件 `/var/lib/tone/secrets/seal_secret` 读取原始熵，经 `HKDF-SHA256(ikm, salt="tone-kek-salt-v1", info="tone:envelope:kek:v1")` 派生 32 字节 `KEK`，原始字节切片立即 `clear()`，绝不落库。
2. **Tier-1 租户数据密钥封装（`tenants.dek_wrap`）**：每个租户惰性生成独立 32 字节随机 `DEK_tenant`（采用 `UPDATE public.tenants SET dek_wrap = $2 WHERE tenant_id = $1 AND (dek_wrap IS NULL OR octet_length(dek_wrap) = 0)` 并发安全抢占，防止并发初始化覆盖死密文），以 `AES-256-GCM(KEK, 12B_nonce, DEK_tenant, AAD="tone:dek:v1|" + tenant_id)` 封装为定长 62 字节二进制帧。
3. **Tier-2 凭据密文与跨表防移植 AAD**：`trunks.secret_enc` 与 `provider_creds.secret_enc` 统一采用 `AES-256-GCM(DEK_tenant, 12B_nonce, plain, AAD=tenant_id + "|" + kind + "|" + managed_by + "|" + record_id)`（其中 `kind` 取 `"trunk"` 或 `"cred:" + category`，且严格校验各段不含 `'|'`）。即便数据库全量物理备份外泄无 `KEK` 亦无法解封；即便攻击者跨租户或同租户将 SIP 密文拷贝至模型凭据列企图借 HTTP 头外带，均因 AAD 失配触发 GCM 鉴权失败。
4. **瞬时借用与内存清零**：解密接口 `BorrowSecret` 仅在闭包内向 SIP 摘要计算器或模型请求构造器提供临时 `plain []byte`，函数栈退出时通过 `defer clear(dek[:])` 与 `defer clear(plain)` 立即覆写为零字节，严禁在全局字典中常驻明文密钥或明文 `DEK`。
5. **只写不读（Write-Only）零回显与防改址套密铁律**：
   - 修复 `internal/store/models.go` 中 `Tenant.DEKWrap` 与 `Trunk.SecretEnc` 缺失 `json:"-"` 的漏洞，`ProviderCred.SecretEnc` 同步标记 `json:"-"` 并实现 `slog.LogValuer` 输出 `"[REDACTED]"`。
   - 所有 `GET / LIST` 查询在 SQL 投影层仅返回 `has_secret` 布尔值与分级抗熵掩码 `secret_hint`（长度 `< 8` 固定返回 `'••••••••'`，`8..11` 返回末 2 位，`>= 12` 返回末 4 位）。**任何角色——包括携带 4 小时 `X-Tone-Support-Grant` 的 `super_admin`——在任何 HTTP 接口均绝不返回明文或密文字节**。
   - 编辑既有记录且未传新 `secret` 时保留原密文；但若请求修改了目标端点 Origin（`base_url` 的协议/主机/端口、`auth_header` 或 SIP `host:port`）而未同步重传完整 `secret`，服务端立即拒绝并返回 `422 secret_required_on_host_change`，彻底封堵通过篡改目标地址窃取已存密钥的攻击路径；同时扫描 `extra_cfg` 拒绝写入任何含 `key`、`secret`、`token`、`password`、`authorization` 的敏感键名。

### 2.3 双版本连接期 SSRF 防护墙（`internal/seal/netguard.go`）
为彻底阻断 DNS Rebinding（保存时指向公网 IP、实际拨测或通话时切换 DNS A/AAAA 记录指向内网元数据）与跨域 302 跳转携密泄露，在 `net.Dialer.Control` 套接字握手前对 `parsedAddr.Unmap()` 执行内核建连前强校验，并禁止跨域重定向携带认证头：
- **`EDITION=cloud`（公有云多租户）**：强制 `https://` / `wss://`（SIP BYOC 强制白名单或公网单播），拦截环回（`127.0.0.0/8`、`::1`）、云元数据链路本地（`169.254.0.0/16`、`fe80::/10`）、全部 RFC 1918 私网（`10.0.0.0/8`、`172.16.0.0/12`、`192.168.0.0/16`、`fc00::/7`）、CGNAT（`100.64.0.0/10`）及内部控制端口（`:8081`、`:18080`、`:5432`、`:6379`、`:17830`）。
- **`EDITION=onprem`（政企私有化内网）**：允许连接内网 RFC 1918 / `100.64.0.0/10` 局域网算力节点与内网语音网关，但仍全局封禁 `169.254.0.0/16` 云元数据段以及任何指向内部敏感控制端口（`:8081`、`:18080`、`:5432`、`:6379`、`:17830`）的连接。

### 2.4 分域托管锁（`ops_managed` vs `tenant_self`）与四级动态路由瀑布
1. **双域正交控制**：总后台在 `/ops/tenants` 可为任意业务租户独立设定 `sip_mode` 与 `model_mode`：
   - 当处于 `ops_managed`（平台强托管）时：子后台（`/admin/*`）顶部展示清晰的托管提示横幅并将写控件置为只读，子后台任何尝试增删改对应域凭据或绑定私配线路的请求统一返回 `409 sip_locked_by_ops` / `cred_locked_by_ops`；同时子后台对 `managed_by = 'ops'` 的上级托管资产仅可见名称与连通健康态，隐藏服务器地址、账号与掩码后缀。
   - 当处于 `tenant_self`（机构自主配置）时：租户管理员可在子后台自由配置 `managed_by = 'tenant'` 的线路与四类模型凭据（`chat`、`realtime`、`asr`、`tts`）；总后台预置的 `managed_by = 'ops'` 资产自动退居为该租户专属托底备选。
   - 防断网校验：总后台将租户切换为 `ops_managed` 且关闭 `allow_global_fallback` 时，若该租户名下尚无任何有效 `managed_by = 'ops'` 凭据/线路，后端拒绝锁定并返回 `422 lock_without_effective_resource`。
2. **四级无冲突解析瀑布（含锁门控）**：
   - **第 1 级**：当前通话命中路由上显式绑定的资产（若当前域为 `ops_managed` 且路由历史绑定的资产属于 `managed_by = 'tenant'`，锁门控自动跳过该私配绑定进入第 3 级）；
   - **第 2 级**：仅当域模式为 `tenant_self` 时，取该租户 `managed_by = 'tenant'` 且已启用的主备资产（按 `priority ASC`）；
   - **第 3 级**：取总后台为该租户分配的 `managed_by = 'ops'` 专属资产（按 `priority ASC`）；
   - **第 4 级**：当 `allow_global_fallback = true`（或未配置租户专属表的存量单测环境）时，无缝回退至平台全局池（`cloud` 走 `PLATFORM_GATEWAY_URL` 与 `VoiceVault`；`onprem` 走宿主机只读 `$DSH_HOME` 与本机 `:8001/:8002`），确保既有单测与开箱默认行为 100% 零破坏兼容。
3. **实时通话低延迟契约保持**：`internal/llm` 租户路由器对实时语音对话固定注入 `"reasoning_effort": "none"` 与 `"chat_template_kwargs": {"enable_thinking": false}`，维持 `400ms` 首字超时自动切备与跨流式分片的 `llm.ScrubText` 品牌词擦除。

## 三、主动式极简交付体系（彻底消灭被动运维断点）

### 3.1 `install.sh` 内网 IP-SAN HTTPS 自签发与单链接首启激活
1. **消除浏览器非安全上下文死锁**：`deploy/onprem/install.sh` 与 `toned` 首启检测到未挂载外部企业证书时，自动采集宿主机排除 `lo/docker*/br-*/veth*/cni*` 后的真实内网 IPv4 地址，生成包含 `IP:127.0.0.1`、`IP:<LAN_IP>`、`DNS:tone.local` SAN 扩展的自签名根 CA 与服务端 TLS 证书监听 `:8443`，并提供 `/api/v1/public/ca.crt` 一键下载，确保内网办公电脑通过 Chrome/Edge 打开管理端时 `window.crypto.subtle`（Web 端 P-256 PoP 签名）与 `navigator.mediaDevices.getUserMedia`（浏览器真机试拨麦克风）100% 可用。
2. **URL Fragment 一次性激活直达**：`install.sh` 收尾时直接打印结构化交付面板，包含本机 64 位硬件指纹、证书指纹以及带 `#/bootstrap?setup_code=<64HEX>` 的一键首启激活链接（利用 `#` 锚点确保一次性引导码永不进入 HTTP 访问日志与 `Referer` 头）。`bootstrap.tsx` 首帧提取 `setup_code` 自动填入内存并立即执行 `history.replaceState` 清洗地址栏；激活事务提交瞬间，服务端覆写并 `os.Remove` 物理销毁 `bootstrap.token`，后续重复访问返回 `410`。
3. **可选双因素认证、纯前端真二维码与一键 30 天评估许可**：
   - `bootstrap.tsx` 将「启用手机动态验证码（TOTP）」改为**可选开关（默认关闭）**，彻底消除内网无手机验证器导致的首启卡死；勾选开启前先对比服务端返回的 `server_unix_ms`，若本机与服务器时钟偏差 `> 30s` 立即提示校准时间；开启后由零外部依赖的纯 TypeScript ISO 18004 编码模块（`ui/src/lib/qr-svg.ts`）动态生成真实可扫码矢量 `<svg>`，彻底删除硬编码测试密钥与 5 方块静态假图。
   - `EDITION=onprem` 首启未导入商业 `.lic` 时，支持一键签发绑定本机硬件指纹与 `ClampClock` 单调防回拨水位线的 **30 天标准评估许可**（或随时粘贴导入正式商业 `.lic`）。

### 3.2 权威 `edition` 水合、局域网主动发现与 6 位配对码 5 秒入池
1. **根治 `normalizeSession` 瞎猜 `edition` 漏洞**：`/api/v1/meta`、`/api/v1/auth/login`、`/api/v1/auth/refresh` 与 `/api/v1/devices/enroll-by-code` 统一在响应顶层输出权威 `edition`（`"cloud" | "onprem"`）、`ops_enabled`（布尔值）与 `tls_cert_sha256`。`ui/src/lib/bridge.ts` 严格依据服务端权威字段水合会话，彻底废除按 `isDesktopTarget()` 猜测 `cloud/onprem` 的错误逻辑，确保内网管理员用浏览器登录 `:8443` 时完整显示内网网关、算力嗅探与许可证模块。
2. **桌面端 `toneapp` 局域网主动节点发现与 TOFU 锚定（`cmd/toneapp/lan_probe.go`）**：当本地无预置 `endpoint.json` 时，`toneapp` 支持一键嗅探本机与默认网关所在 `/24` 网段的 `:8443` / `:8080` `/api/v1/meta`（64 并发，`2.5s` 超时，校验传输层叶子证书 SHA-256 与元数据声明一致以拦截透明劫持代理），在 `connect.tsx` 主动呈现「检测到内网服务节点：{机构名称} —— 点击一键连接」，确认后以 `0600` 权限原子写入用户配置目录并启用严格证书指纹固定。
3. **打通 `202` 未入池终端 6 位装机码 5 秒直通闭环**：
   - 修复原 `alert-modal.tsx` 在未拿到 JWT 前调用 `requireAuth` 接口必报 `401` 的死锁：当 `POST /api/v1/auth/login` 验证账号密码通过但终端未入池时，在 `202 device_enrollment_required` 响应中同步签发有效期 5 分钟、最多允许尝试 3 次的一次性 `enroll_ticket`（绑定 `tenant_id`、`user_id`、`fp_sha256_hex`）。
   - 新增免 Bearer 但强制校验 `enroll_ticket + 本机 ECDSA P-256 私钥签名 + 6 位装机码 code6`（单个激活码累计失败 5 次自动作废）的 `POST /api/v1/devices/enroll-by-code`：坐席在登录弹窗输入管理员生成的 6 位装机码后，服务端单事务完成设备激活入池并**当场签发正式登录会话令牌**，无需重输密码直接进入工作台。

### 3.3 主动 SIP 拨测、按需局域网网关扫描、反向注册与算力端口嗅探
1. **真实 RFC 3261 `SIP OPTIONS` 拨测器（`internal/sip/prober.go`）**：彻底替换 `internal/api/admin.go` 的假成功返回，按中继 `transport`（`udp/tcp/tls`）发送 `Max-Forwards: 0` 的标准 `OPTIONS` 探针（`3s` 超时），实测真实往返毫秒 `probe_rtt_ms`、解析 SIP 响应码（`200/401/403/404/407` 判定信令栈可达并区分鉴权态）与对端 `Server / User-Agent` 设备型号指纹，持久化回写 `public.trunks`。
2. **防蜜罐安全的按需局域网语音网关扫描（`POST /api/v1/trunks/scan`）**：仅限 `EDITION=onprem` 管理员在界面显式点击触发（绝不开机后台静默全网扫端口以免触碰政企专网 NDR 蜜罐），对宿主机或指定私有 `/24` 网段执行有界并发 `5060/5061` `SIP OPTIONS` 嗅探（总耗时 `< 2.8s`），自动识别主流模拟网关、数字中继网关与内网交换机品牌型号供一键纳管。
3. **弱电井动态 IP 网关反向注册（`mode = 'reverse_reg'`）**：后台一键为租户生成全局唯一 `auth_user`（`gw_<short>_<rand8>`）与 32 位无特殊截断符的高熵随机密钥（创建当次仅展示一次，服务端以租户 `DEK` 加密落盘 `trunks.secret_enc`）。网关发起 `SIP REGISTER` 时通过 `tone_sys.sys_resolve_sip_trunk` 恒定时间校验 Digest，调用 `sys_touch_sip_registration` 锁定真实传输层对称 NAT 源地址 `reg_source_addr` 并每 `25s` 发送保活帧；`internal/sip/bridge.go` 与 `esl.go` 监听 `tone_trunk_changed` 实时更新内存快照并通过单腿通道变量动态下发外呼（日志强制脱敏 `sip_auth_password`），零静态明文 XML 落盘、零重启不断线。
4. **内网算力与语音引擎主动嗅探及首字测速（`POST /api/v1/providers/scan` & `/test`）**：
   - `/scan`（仅限 `EDITION=onprem` 管理员）：自动探测本机 `127.0.0.1`、容器宿主机网关及管理员指定内网节点常见推理与语音端口（`:8000` Strata、`:11434` 本地推理、`:8001` 本地语音识别、`:8002` 本地语音合成），抓取 `/v1/models` 与可用音色清单供一键点选绑定，告别 SSH 手改配置文件。
   - `/test`：支持对已存加密凭据（内存瞬时解封即擦）或新填草稿凭据发送真实最小流式探针（`chat` 测首字 `first_token_ms` 并自动检测上游对扩展字段的兼容性，`asr` 测内置 `200ms` 静音帧，`tts` 测首包音频块，`realtime` 测握手就绪耗时），回写健康徽标。

### 3.4 管理员首次登录「4 步 3 分钟主动开通向导（含免外线真机回环试拨）」
后台壳层通过 `GET /api/v1/onboarding/readiness` 检测到当前租户尚无就绪路由或模型通道时，主动承载可随时断点续接的 4 步向导（懒加载分包 `ui/src/guide/quick-init.tsx`）：
- **第 1 步（连接语音线路）**：支持内网网关一键扫描点选、生成反向注册账号密码实时监听网关上线，或暂选「仅开启内网真机回环试拨（稍后接入运营商外线）」先不卡流程；
- **第 2 步（绑定模型与语音算力）**：一键嗅探本机/局域网算力服务或粘贴云端模型密钥，当场执行首字延迟测速加密入库；
- **第 3 步（灌装开箱业务模板）**：提供政务便民热线、客户服务回访、园区报修受理、通知确认 4 套通用企业模板，点击后在单个数据库事务内幂等生成默认音色、服务人设、首句问候语、4~6 项标准采集表单、10 条高频 FAQ 知识库分块索引及串联路由；
- **第 4 步（真机语音对话验收）**：同时支持**「拨打外部手机号或内网分机」**与**「内网麦克风真机回环试拨（免外线）」**。回环试拨通过浏览器或桌面端麦克风直连 `/api/v1/calls/loopback/ws`，100% 复用 `cmd/toned/media_ws.go` 正式会话主管线（记为 `direction = 'loopback_test'` 或试拨标记，生产统计报表默认过滤不污染正式 KPI），当场完成首句问候播报、实时双向语音打断对话、双轨 WAV 封存签名与挂机后表单字段自动提取回放，彻底解决「运营商外线未到位无法初验软件」的交付痛点。

## 四、全生命周期反功能孤岛闭环（22 项断头路与后端隐患根治）

### 4.1 总后台（`/ops/*`）四大视图与配号许可全真闭环
1. **`/ops/tenants` 全景与穿透**：前端字段严格对齐 `OpsTenantSummary` 权威 JSON（`user_count`、`active_device_count`、`route_count`、`kb_doc_count`、`inbound_call_count`、`outbound_call_count`、`record_count`、`open_brief_count`、`sip_mode`、`model_mode`）；彻底删除 `drilldown` 子视图中的 `<pre>JSON.stringify</pre>`，升级为懒加载四分区结构化穿透抽屉与「线路及模型托管配置抽屉」（调用 `/api/v1/ops/tenants/{tid}/creds` 与 `/api/v1/ops/tenants/{tid}/trunks`）；`reviews` 子视图对接真实跨租户待审队列 `/api/v1/ops/reviews`（支持结构化字段差异比对与必填理由驳回）；`audits` 子视图对接真实 `/api/v1/ops/audits` 脱敏审计表格。
2. **`/ops/licenses` 与 `/ops/trunks`**：修复 `fingerprint_sha256` 字段读取，支持选择任意目标租户签发并当场展示/下载签名 `.lic` 证书或一键推送激活同集群分支，时钟偏移豁免按钮真实调用 `/api/v1/ops/licenses/clock-grant`；主叫号池分配页彻底移除硬编码号码与干线 ID，改为选择目标租户、真实干线与未分配号码调用 `POST /api/v1/ops/dids/assign`。

### 4.2 租户子后台（`/admin/*`）与坐席工作台（`/work/phone`）零假 ID 闭环
1. **认证与成员开户（`login.tsx` / `users.tsx`）**：登录页挂载时探测 `GET /api/v1/auth/providers`，未配置单点登录时完全隐藏「企业单点登录」按钮（零假提示框）；`users.tsx` 重置凭证按钮真实调用 `POST /api/v1/users/{id}/reset-credentials`，后端补齐一次性返回 `temp_password` 供管理员弹窗复制下发，员工首次登录强制改密后激活正式会话。
2. **音色试听撤权、排班资源与知识库导入（`speech.tsx` / `schemas.tsx`）**：
   - `speech.tsx`「带水印试听」通过带 PoP 签名的二进制流请求 `POST /api/v1/voices/{id}/preview` 合成并真实播放 WAV 音频；「撤权」真实调用 `POST /api/v1/voices/{id}/revoke` 持久化停用并拦截已被活跃路由绑定的冲突。
   - `schemas.tsx` 补齐「新建排班资源（`POST /api/v1/resources`）」与「新建/批量生成排班时段（`POST /api/v1/schedules`）」交互；静默窗保存解耦为租户级 `PUT /api/v1/settings/quiet-hours` 或指定真实干线的局部更新，彻底删除硬编码 `{id: 'trk_01'}` 报错请求；知识库新增本地 `.md / .txt / .csv` 文件选择器直接读取填充导入。
3. **动态路由装配（`routes.tsx`）**：解除云端获批自持专线（BYOC）租户的表单隐藏限制，修复保存时漏传 `secret` 的缺陷；移除全部 `'trk_01'`、`'sp_default'`、`'vc_std'`、`'sch_01'`、`'room-ops'` 硬编码常量，并发拉取真实中继、人设、激活音色、采集表单、已就绪知识库与排班技能组供下拉绑定；可选的采集表单与转人工组允许留空（后端通过 `NULLIF(trim($x), '')` 写入 `NULL`，根除复合外键空串 `SQLSTATE 23503` 崩溃）。
4. **客户档案库、外呼批次、二进制流导出与工作台采集（`calls.tsx` / `phone.tsx`）**：
   - 在 `/admin/calls` 补齐**客户档案库（`entries`）可视化增删改查与 CSV 批量导入**入口；新建外呼批次必选真实激活路由，对齐 `Batch` 统计字段（`total_count`、`queued_count`、`dialing_count`、`answered_count`、`failed_count`、`record_count`），并在服务端真实物化 `source = 'entries'` 与 `source = 'briefs'` 的目标号码。
   - 废除 `window.open('/api/v1/records/export...')` 裸窗口下载（必报 `401`），统一封装 `downloadWithPoP`（携带内存 Bearer 与 `X-Tone-PoP` 头拉取 `Blob` 触发下载，后端输出带 UTF-8 BOM 与按表单字段展开的中文业务列）；台账表格按 `Schema` 字段字典将 `r.data` 渲染为中文语义标签胶囊，彻底清除 `JSON.stringify(r.data)`。
   - `work/phone.tsx` 保存人工采集补证时动态绑定当前通话路由关联的真实 `schema_id`（无路由直拨时由真实下拉框选择），移除 `'sch_01'` 硬编码；桌面端软电话组件外置保活，离席锁屏草稿使用本机派生密钥 AES-256-GCM 加密隔离存储。

### 4.3 Wave 8 后端存储与实时媒体管线深度加固（`store` & `media_ws.go`）
1. **`internal/store/auth.go` 全列对齐与分区裁剪双键查询**：`GetCall`、`ListCalls`、`ListRoutes`、`ListUtterances`、`ListBriefs` 完整读取 `005_biz_loop.sql` 全部扩展列；`GetCall` 先判定入参是否为合法 UUID，若是则直接走 `WHERE tenant_id = $1 AND id = $2` 命中单一 UUIDv7 月度分区裁剪，仅在未命中或非 UUID 格式时走 `(tenant_id, ext_call_id, id DESC)` 索引反查。
2. **`cmd/toned/media_ws.go` 五项确定性加固**：
   - `NewStreamWAVWriter` 的 `CallID` 与 `FileStem` 统一绑定内部 UUIDv7 `dbCallID`，确保 `/api/v1/calls/{id}/stream` 读盘与 `/api/v1/seal/verify` 封存哈希验真 100% 一致；
   - `resolveCallSpeechProfile` 在 `routeID == ""` 时自动按归一化后的 `Callee`（呼入）或 `Caller`（外呼）号码反查租户激活路由并回填 `calls.route_id`，确保 SIP 呼入来电完整加载路由绑定的 `SchemaID`、`KBID`、`Greeting` 与 `SystemPrompt`；
   - `buildRightChannelRecord` 彻底废除写死字段，改为解析路由绑定 `schemas.spec` 的自定义字段定义，通过三层安全门（① 证据 `utterance_seq` 必须真实存在于右声道 `channel = 1` 客户发言表且原样回填原文与时间戳；② 仅允许 `schemas.spec` 白名单键名与合法类型；③ LLM 超时自动退化至基于枚举/正则的确定性规则提取，零有效字段时不写空壳记录）；
   - 挂机收尾管线统一使用 `context.WithoutCancel` 派生 `15s` 有界上下文，防止对端挂断瞬间 WebSocket 连接关闭取消 `r.Context()` 导致封存与线索提取静默丢失；
   - 封装带互斥锁的 `wsSafeConn` 串行化 TTS 推流、慢检索安抚语、打断控制帧与心跳写操作，杜绝 WebSocket 并发写崩溃；到期回访调度采用 `FOR UPDATE SKIP LOCKED` 防止多副本重复外呼。

## 五、三维立体去 AI 化治理与前端体积渲染预算

### 5.1 三维去 AI 化强制标准（代码 · 界面展示 · 双轨报错）
1. **代码维**：严禁拼接式翻译腔超长标识符、严禁冗余工程后缀与未完成标记词；所有延时控制使用 `context.Context` 配合 `time.NewTimer` / `time.NewTicker`，所有错误显式包装处理；全仓零大模型厂商前缀大写环境变量。
2. **界面与后台内容维**：
   - 全局角色枚举统一通过 `formatRoleLabel` 渲染为标准中文职务（`super_admin` -> `平台总管`、`org_admin` -> `机构管理员`、`supervisor` -> `业务主管`、`agent` -> `坐席专员`、`auditor` -> `合规审计`），严禁在顶栏、表格或下拉框裸露英文/下划线代码。
   - 全面清退 15 个页面中的 AI 炫技工程词、文件权限八进制码、数据库事务/表名/列名、声道编号与算法位宽黑话；所有页面标题、卡片头、导航项与状态文案**零斜杠连接**（统一用「与」「及」「·」），空值统一展示为 `—` 或 `未配置`；所有输入控件一律采用显式 `<Field><FieldLabel>` 搭配底部格式说明，**零原生输入占位属性**。
3. **双轨错误分层维（底层 `DiagLogRing` + 用户轨 `formatUserError`）**：
   - **底层诊断轨**：原始 HTTP 状态码、机器错误码、`request_id` 与脱敏技术摘要（自动擦除 Bearer 令牌、密钥与口令参数）静默推入容量 200 条的环形诊断缓冲区 `DiagLogRing`，仅对管理员在 `/admin/diag` 诊断页开放检索与复制参考编号。
   - **用户展示轨**：全仓所有页面 `catch` 分支严禁直接读取展示 `err.message`。统一通过 `formatUserError(err, fallback)` 将 37+ 项业务/认证/治理锁/网络错误码及底层 `SQLSTATE 23503/23505` 特征映射为「自然中文原因 + 下一步可执行解决建议」；内置终极脱敏正则防火墙，凡未命中字典且含英文堆栈、下划线代码或协议头的异常文本一律回退至业务语义 `fallback` 并附带 `request_id` 参考编号。

### 5.2 首屏同步 JS 预算（`<= 255,000 B`）与零新增 WebGL2 约束
1. **双层按需分包拓扑**（基于 `main @ 2055acc` 基线 `250,529 B` web / `250,526 B` desktop，严禁建桶文件重导出异步模块）：
   - 未登录首屏仅同步打入 `ui/src/err/auth-err.ts` 鉴权微字典（约 `+620 B`）与路由懒加载指针，确保 `size(index-*.js) + size(vendor-react-*.js)` 增量 `< 2 KB`，双端总体积稳守 **`<= 255,000 B`**（硬门禁 `<= 260,000 B`），`ui/dist` 与 `cmd/toneapp/assets` 产物 `0` 个 `*.map`。
   - 全量业务错误字典 `ui/src/err/biz-err.ts`、主动式开通向导 `ui/src/guide/quick-init.tsx`、租户与总后台凭据金库抽屉 `ui/src/vault/*`、单组织结构化穿透视图 `ui/src/ops/org-detail.tsx`、纯 TS 二维码矢量编码器 `ui/src/lib/qr-svg.ts` 全部通过 `React.lazy` 或动态 `import()` 按需加载。
2. **WebGL2 零增量**：所有新增向导、托管抽屉、穿透面板与配对弹窗一律采用纯 CSS `backdrop-filter` 毛玻璃、原生表单控件、原生 `<details>` 折叠面板与内联 `<svg>` 矢量路径，**零新增 `<canvas>` 或 WebGL2 上下文**，关闭时条件卸载 DOM，确保 Headless Chromium（`normal-gpu` 与 `--disable-gpu`）全路由巡检峰值 `maxWebGL2Canvases <= 5`、`allClickable=true`、`pageErrors = []`。

## 六、单条原子命令与 15 道门禁全栈验收标准

所有自动化验证命令均须在仓库根目录以单条原子命令独立运行（显式限定 `./cmd/... ./internal/...`，禁止在根目录裸跑 `./...` 穿透 `./ds-bot`）：
1. `./scripts/lint.sh` —— 5 道架构门禁全绿通过（`exit 0`）。
2. `git -C ds-bot status --porcelain` —— 输出恒为空（只读锁定 `f45bf59`），`migrations/001_init.sql` 与 `migrations/embed.go` 零改动。
3. `go vet ./cmd/... ./internal/...` 与 `go vet -tags wails ./cmd/toneapp/...` —— 零告警；全新空库二次幂等迁移满足 `MIGRATIONS=6` 与 `PUBLIC_TABLES=23,RLS_ENABLED=23,RLS_FORCED=23`。
4. `make ui-web`、`make build-onprem`、`make build-cloud`、`make build-hardened`、`make build-desktop` —— 全目标构建通过，`MAPS_UI_DIST=0`、`MAPS_TONEAPP_ASSETS=0`，`WEB_FIRST_SCREEN_BYTES <= 255000`、`DESKTOP_FIRST_SCREEN_BYTES <= 255000`，全部二进制与前端产物静态 REA 扫描 `hits=0`。
5. 真实 PG17 + Redis 全仓 16 包 `-race` + `-tags wails`、`TestRealLibONNXRuntimeMultiTensorSileroVADABI`、`npm --prefix ui run typecheck`、Vitest 全绿，以及编译态 `./bin/toned-onprem` 端到端实测通过后同步更新 `HANDOFF.md` 提交至本地 `main`。
