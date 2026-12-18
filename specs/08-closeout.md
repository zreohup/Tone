# 08-closeout：Wave 10 运行时总装合流、Caddy 全面替代、跨栈契约对齐与第 16 道门禁规格书

> **所属总纲**：根目录 `SPEC.md` · `GEMINI.md` · `specs/00-index.md` ～ `specs/07-pro-vault.md`
> **基线锚点**：`main @ 3cfd31f`（Wave 9 提交基线，6 个迁移 `001`～`006`，23 张强制 RLS 表，只读上游 `./ds-bot` 锁定 `f45bf59`）
> **核心使命**：一次性彻底焊死 Wave 9 后跨车道源码深扫查实的全部 21 项仓内运行时未总装、重启密钥失忆、前后端字段失配、回环音频失真与桌面二进制损坏缺陷，**全面清退 Nginx 并切换至 Caddy v2 双态安全边缘网关**，补齐第 16 道跨进程重启与前后端真实往返发布门禁，达成开箱即跑、重启不丢、全按钮零报错的生产级终态。

---

## 一、架构红线与无损演进准则

1. **已应用迁移不可变铁律**：`migrations/001_init.sql` ～ `migrations/006_tenant_vault.sql` 与 `migrations/embed.go` 保持只读零改动（防止已有库 `tone_parts.schema_migrations` SHA-256 校验冲突）；所有 SQL 函数升级统一落入新增增量迁移 **`migrations/007_vault_close.sql`**（总表数仍保持 **23 张强制 RLS 业务表**）。
2. **包拓扑与门禁零退化**：严格维持 `cmd/{toned,toneapp}` 与 `./internal/` 14 个单层包拓扑、所有文件名去扩展名 `<= 20` 字符、`./ds-bot` `f45bf59` 零改动、`internal/llm/dsh.go` 只读零改动。
3. **全面拥抱 Caddy、彻底清退 Nginx**：物理删除 `deploy/onprem/nginx.conf` 与 `deploy/cloud/nginx.conf`，`deploy/toned.Dockerfile`、`deploy/onprem/compose.yaml`、`deploy/cloud/compose.yaml` 与 `deploy/onprem/install.sh` 全面切换至 `caddy:2-alpine` 与 `Caddyfile`。

---

## 二、全面拥抱 Caddy 双态边缘网关与单二进制静态兜底

### 2.1 容器构建阶段切换（`deploy/toned.Dockerfile`）
- 移除 `FROM nginx:1.27-alpine AS web`，替换为：
  ```dockerfile
  FROM caddy:2-alpine AS web
  COPY --from=ui-builder /src/ui/dist /srv/tone/web
  ```
- `runtime` 阶段继续保留 `/usr/share/tone/web` 静态产物，供无容器单二进制直跑场景直接托管前端。

### 2.2 私有化内网边缘网关（`deploy/onprem/Caddyfile` + `deploy/onprem/compose.yaml` + `deploy/onprem/install.sh`）
1. **删除 `deploy/onprem/nginx.conf`**，新增 `deploy/onprem/Caddyfile`：
   - 全局块在默认内网 IP-SAN 模式下启用 `auto_https off` 与 `admin off`（杜绝离线机房向公网发起 ACME 阻塞启动；同时支持设置 `TONE_PUBLIC_DOMAIN` 时切换至企业域名自动签发模式）。
   - `:8443` 站点加载 `/etc/caddy/tls/server.crt` 与 `/etc/caddy/tls/server.key`（`protocols tls1.2 tls1.3`），限制 `request_body { max_size 16MB }`。
   - 拦截一切源码映射请求：`@sourcemap path *.map` -> `respond @sourcemap 404`。
   - 统一反代 API 与全部 WebSocket（含 `/api/v1/ws`、`/api/v1/calls/loopback/ws` 等）：
     ```caddyfile
     handle /api/* {
       reverse_proxy toned:8080 {
         flush_interval -1
       }
     }
     ```
     利用 Caddy v2 原生 HTTP/1.1 `Upgrade: websocket` 零配置透传与无缓冲流式刷新能力，彻底根除传统网关漏配升级头导致回环试拨 WebSocket 握手断路的隐患。
   - 静态资源与 SPA 路由回退：`root * /srv/tone/web`，`/assets/*` 注入 `Cache-Control "public, max-age=31536000, immutable"`，`/index.html` 注入 `Cache-Control "no-cache, no-store, must-revalidate"`，其余路径执行 `try_files {path} /index.html` + `file_server`。
2. **`deploy/onprem/compose.yaml` 环境变量与卷挂载补齐**：
   - 将原 `nginx` 服务替换为 `caddy`（构建 `target: web`，映射 `"8443:8443"`，挂载 `./Caddyfile:/etc/caddy/Caddyfile:ro`、`caddy_data:/data`、`caddy_config:/config` 与 `${TONE_STATE_DIR:-/var/lib/tone}/tls:/etc/caddy/tls:ro`，双接入 `lan_edge` 与 `airgap_core`）。
   - 修复 `toned` 环境变量错名与漏传：
     - 将 `TONE_SEAL_SECRET` 修正为 **`TONE_SEAL_KEY: ${TONE_SEAL_KEY:-}`**（同时 `toned` 默认自动读取挂载卷 `/var/lib/tone/secrets/seal_secret`）；
     - 显式传入 **`TONE_CA_CERT_PATH: /var/lib/tone/tls/ca.crt`** 与 **`TONE_TLS_CERT_SHA256: ${TONE_TLS_CERT_SHA256:-}`**，确保 `/api/v1/public/ca.crt` 下载与 `/api/v1/meta` 的 `tls_cert_sha256` 桌面端 TOFU 指纹钉扎 100% 生效。
3. **`deploy/onprem/install.sh` 证书临期平滑续签与客户端信任导入脚本**：
   - 导出 `TONE_SEAL_KEY` 与 `TONE_TLS_CERT_SHA256="${LEAF_PIN}"` 并写入 `${TONE_STATE_DIR}/tone.env`（供后续 `docker compose --env-file` 重启持久复用，绝不因 Shell 会话退出丢失环境变量）。
   - **825 天合规有效期与 `<30` 天自动续签双指纹过渡**：新签发服务端叶证书有效期设为 `825` 天（符合现代操作系统与浏览器 TLS 叶证书上限要求）；当检测到已有 `server.crt` 剩余有效期不足 30 天（`! openssl x509 -checkend 2592000 -noout -in server.crt`）时，自动保留旧指纹 `PREV_LEAF_PIN`、用同一 `ca.crt` 续签新叶证书，并将 `["<NEW_LEAF_PIN>", "<PREV_LEAF_PIN>", "<CA_PIN>"]` 写入 `endpoint.json` 的 `ca_sha256_pins` 数组，实现 `toneapp` 桌面端双指纹零中断平滑切换。
   - 新增 `deploy/onprem/trust-ca.sh` 客户端根证书一键导入脚本（自动识别 macOS `security add-trusted-cert` 与 Debian/Ubuntu/RHEL `update-ca-certificates` / `update-ca-trust`）。

### 2.3 云端公网边缘网关（`deploy/cloud/Caddyfile` + `deploy/cloud/compose.yaml`）
- **删除 `deploy/cloud/nginx.conf`**，新增 `deploy/cloud/Caddyfile`，将 `deploy/cloud/compose.yaml` 中的 `nginx` 服务替换为 `caddy`（开放 `80:80`、`443:443`、`443:443/udp` HTTP/3，持久化 `caddy_data` 与 `caddy_config` 卷）。
- 站点地址采用 `{$TONE_PUBLIC_DOMAIN:localhost}` 原生自动 ACME HTTPS（同时支持通过环境变量指定现有边缘证书），硬性拦截内部高敏路径 `@blocked path /mcp* /v1/events* /v1/groups* /v1/bots* *.map`（直接返回 `403`/`404`），并对 `:8090`、`:17830`、`:18080` 监听返回 `403`，API 与 WebSocket 统一 `reverse_proxy toned:8080 { flush_interval -1 }`。

### 2.4 单二进制直跑 SPA 静态托管与本地开发代理（`internal/api/router.go` + `ui/vite.config.ts`）
- `Portal.buildMainHandler` 支持静态前端目录自动挂载（优先读 `Config.WebDistDir` / `TONE_WEB_DIR`，未设置时自动探测 `/usr/share/tone/web` 与 `./ui/dist`）：当目录存在时，对非 `/api/` 且非 `/internal/` 的 `GET`/`HEAD` 请求提供静态文件与 SPA `index.html` 回退，并对 `*.map` 严格返回 `404`。
- `ui/vite.config.ts` 增加 `server.proxy` 将 `/api`（含 `ws: true`）代理至 `process.env.TONE_DEV_API_ORIGIN || 'http://127.0.0.1:8080'`。

---

## 三、根密钥持久化确定性派生与 `toned rewrap-keys` 轮换

### 3.1 根绝重启随机密钥退化（`cmd/toned/main.go` + `internal/seal/envelope.go` + `internal/api/deps.go`）
1. **生产守护进程严禁静默随机 KEK**：
   - 新增 `seal.EnsureOrLoadVault(secretFilePath string) (*Vault, error)`：若 `TONE_SEAL_KEY` 已配置则直接加载；否则读取 `secretFilePath`（默认 `/var/lib/tone/secrets/seal_secret`，支持 `TONE_SEAL_KEY_FILE` 覆盖）；若该文件不存在且父目录可写（或可创建 `0700` 目录），则以 `0600` 权限原子生成 32 字节密码学随机密钥落盘后再加载；若既无环境变量又无法持久化落盘，**`toned` 守护进程必须直接启动失败报错退出**，绝不允许退化为重启即丢的内存随机密钥（仅无 `Store` 的纯内存单元测试允许显式传入测试 `Vault`）。
2. **TOTP / JWT / 离线许可签发密钥的确定性 HKDF 派生**：
   - 在 `seal.Vault` 上提供受控子密钥派生方法 `DeriveSubkey(purpose string, length int) ([]byte, error)`（基于主 IKM/KEK 与独立 `info` 标签执行 HKDF-SHA256，绝不暴露主 KEK 本体）：
     - 当未显式传入 `TOTPEncKey`（或 `TONE_TOTP_KEY`）时，派生 32 字节 `tone:subkey:totp-aes256:v1` 作为 `TOTPEncKey`，确保管理员与员工绑定的手机 TOTP 跨任意次 `toned` 重启永久可解；
     - 当未显式传入 `JWTSigningPriv`（或 `TONE_JWT_SEED_HEX`）时，派生 32 字节种子 `tone:subkey:jwt-ed25519:v1` 生成确定性 `ed25519.NewKeyFromSeed`，滚动重启不踢在线会话；
     - 当未显式传入 `LicenseSignPriv`（或 `TONE_LICENSE_PRIVKEY_HEX`）时，派生 32 字节种子 `tone:subkey:license-ed25519:v1` 生成确定性 `LicenseSignPriv`，并将其对应的 `ed25519.PublicKey` 自动加入 `Portal` 的 `licensePubKeys` 验签公钥环（与 `TONE_LICENSE_PUBKEY_HEX` 并存），确保总后台签发的 `.lic` 与一体机验签端密钥对 100% 闭环匹配。

### 3.2 主密钥离线重封装运维子命令（`./bin/toned rewrap-keys`）
- 在 `cmd/toned/cli.go` 新增 `./bin/toned rewrap-keys [--dsn <db_url>] [--json]`：
  - 加载同时配置了新 `TONE_SEAL_KEY` 与旧 `TONE_SEAL_KEY_PREV` 的 `seal.Vault`；
  - 遍历全库所有含非空 `dek_wrap` 的租户（含 `'local'`、`'ops'` 及全部业务租户），调用 `vault.RewrapDEK(tenantID, oldWrap)`；
  - 若该租户 `dek_wrap` 由旧 KEK 封装，则在事务内通过 CAS（`WHERE tenant_id = $1 AND dek_wrap = $2`）原子更新为新 KEK 封装帧，无需触碰底层 `provider_creds` 与 `trunks` 密文；
  - 输出结构化统计 `{"scanned":N,"rewrapped":M,"unchanged":K}`，任一租户解封失败返回非 `0` 退出码。

---

## 四、`cmd/toned` 四大运行时核心模块总装与 SQL 窄函数闭合

### 4.1 增量迁移 `migrations/007_vault_close.sql`
1. **修复无凭据租户的治理锁与禁回退盲区**：
   - 新增受控窄函数 `tone_sys.sys_resolve_cred_chain(p_tenant_id TEXT, p_category TEXT, p_cred_id TEXT DEFAULT NULL)`（属主 `tone_sys`，仅授权 `tone_app` `EXECUTE`）：
   - 以 `public.tenants t` 为主表 **`LEFT JOIN public.provider_creds c`**（过滤 `c.category = p_category AND c.enabled = true AND (t.model_mode = 'tenant_self' OR c.managed_by = 'ops')`），始终返回租户治理头字段 `(model_mode, allow_global_fallback, cred_epoch, dek_wrap)` 以及可空的凭据列；
   - 当某租户没有任何可用 `provider_creds` 行（`c.id IS NULL`）且 `allow_global_fallback = false` 时，`store.ResolveProviderCreds` 仍准确返回 `allowFallback = false` 与 `0` 条凭据，`TenantRouter` 与 `TenantSpeechRouter` 立即拒绝回退至全局默认源并返回明确错误码，彻底堵死空表击穿。
2. **补齐反向注册 SIP 鉴权所需的信封元数据**：
   - 新增受控窄函数 `tone_sys.sys_resolve_sip_reg(p_auth_user TEXT)`（属主 `tone_sys`，仅授权 `tone_app` `EXECUTE`）：
   - 关联 `public.trunks tr JOIN public.tenants t ON t.tenant_id = tr.tenant_id`，限定 `tr.auth_user = p_auth_user AND tr.mode = 'reverse_reg' AND t.status = 'active' AND (t.sip_mode = 'tenant_self' OR tr.managed_by = 'ops')`，返回 `(tenant_id, trunk_id, managed_by, auth_user, secret_enc, dek_wrap, enabled)`，使 `sip.Registrar` 能够构造完整 `seal.CredAAD{TenantID, Kind: "trunk", ManagedBy, RecordID: trunkID}` 执行瞬时借用验密。

### 4.2 `cmd/toned/main.go` 与 `cmd/toned/media_ws.go` 守护进程总装清单
1. **四通道模型与语音动态路由总装**：
   - 在 `cmd/toned/main.go` 初始化持久 `vault` 与 `netPolicy := seal.DefaultNetPolicy(edition)`、`safeHTTP := netPolicy.SafeHTTPClient(15 * time.Second)`；
   - 将原有全局 `llmSrc`（`DSHSource` / `PlatformSource`）作为 `Fallback` 注入 `llm.NewTenantRouter`，并将 `TenantRouter` 统一赋值给 `api.Config.LLM` 与 `mediaServer`（同时在 `SandboxAuth.ForwardChat` 中调用 `tenant.WithID(ctx, tenantID)` 注入租户上下文，使 `:18080/v1/chat/completions` 100% 走租户四级治理锁路由）；
   - 初始化 `speech.NewTenantSpeechRouter(edition, credBridge, secretBridge, safeHTTP, fallbackASR, fallbackTTS)`，注册离线混合知识库 `WithHybridKB`，接入 `media_ws.go` 的实时会话建立与级联 `ASR`/`TTS` 解析，同时将 `:18080/v1/voice/dispatch` 与 `/v1/voice/ws` 接入租户 `realtime` 金库凭据与 `netPolicy.SafeDialer`，并将 `api.Config.TTSPreviewFn` 绑定至 `TenantSpeechRouter.ResolveTTS`（在线合成带水印真实语音，离线优雅回退带水印试听音频）。
2. **动态 SIP 选路与反向注册监听总装**：
   - 初始化 `sip.NewTrunkTable`（按租户懒加载 + `tone_trunk_changed` 热刷新），改造 `cmd/toned/main.go` 外呼队列消费逻辑：优先解析路由绑定的 `trunk_id`（或租户可用干线），通过 `vault.BorrowSecret` 瞬时借用密钥调用 `trunkTable.BuildOutboundLeg` 生成无落盘动态拨号串（日志全路径经 `sip.RedactESLCommand` 脱敏），仅在未配置任何租户干线且允许全局回退时才使用默认网关。
   - 初始化 `sip.NewRegistrar`，当 `TONE_SIP_REG_ADDR`（默认 `0.0.0.0:5062`，设为 `off` 可关闭）启用时，在独立协程拉起 UDP + TCP SIP `REGISTER` 监听循环与 `Registrar.RunKeepalive(ctx)` 25 秒对称 NAT 保活循环。
3. **PG `LISTEN` 毫秒级缓存热失效协程**：
   - 在 `cmd/toned` 启动专用断线重连 `LISTEN tone_cred_epoch` 与 `LISTEN tone_trunk_changed` 守护循环：收到 `tone_cred_epoch` 立即触发 `llmRouter.InvalidateTenant(payload)` 与 `speechRouter.InvalidateTenant(payload)`；收到 `tone_trunk_changed` 立即触发 `trunkTable.HandleNotify(ctx, payload)`。

---

## 五、4 步开通向导、免外线回环试拨与外线试拨全链路贯通

### 5.1 回环试拨单次票据与双端（桌面 Wails + 浏览器）无感鉴权
- 新增 `POST /api/v1/calls/loopback/ticket`（走标准 `requireAuth` + `X-Tone-PoP` 鉴权，兼容浏览器与桌面端 `Bridge.CallAPI`）：签发有效期 60 秒、绑定 `(tenant_id, user_id, route_id)` 且单次消费即焚的 `lbt_<48hex>` 票据存入 `KV`，返回 `{"ticket": "lbt_...", "expires_in": 60}`。
- `/api/v1/calls/loopback/ws` 同时支持 `?loopback_ticket=lbt_...`（单次原子核销，URL 零长效 JWT 暴露）与 `?token=...` 兼容回退。

### 5.2 回环试拨双向音频采样率与控制帧契约（`quick-init.tsx` ↔ `media_ws.go`）
1. **上行 8kHz PCM16 严格对齐**：`ui/src/guide/quick-init.tsx` 麦克风采集统一降采样至 **8000 Hz 单声道 16-bit 小端裸 PCM**（每帧 20ms = 160 采样 = 320 字节，或在 `start` 握手帧携带 `sample_rate` 由服务端按实际采样率处理），与 `media_ws.go` 的 `StreamWAVWriter` 右声道（8kHz）及 `up8to16` 多相重采样器完全同频，彻底消除 2 倍速变调失真。
2. **下行 8kHz 裸 PCM 实时无缝排程播放**：废除前端对裸 PCM 二进制帧调用 `audioCtx.decodeAudioData` 的错误实现，改为将收到的二进制 `Int16Array` 帧直接转换为 `Float32Array`（`sample / 32768`），写入 `audioCtx.createBuffer(1, samples.length, 8000)` 并通过单调递增 `nextPlayTimeRef` 队列经 `AudioBufferSourceNode` 无缝排程播放。
3. **实时双轨字幕、打断、挂机提取与存证回包**：
   - 通话进行中，`media_ws.go` 将每一句 Turn-0 开场白、客户识别文本与 AI 回复同步向当前回环 WebSocket 推送文本帧：`{"type":"utterance","seq":1,"channel":0,"role":"ai","text":"..."}`（`channel=1` 对应 `"role":"caller"`）；
   - 当前端发送 `{"type":"barge_in"}` 时，前端立即停止本地排程音频源，服务端立即清空 `Pacer` 缓冲并取消当前回答；
   - 当前端发送 `{"type":"hangup"}` 时，服务端优雅收敛录音、同步完成 `FinalizeCall`、右声道证据字段提取与 `VerifyWAV` 校验，并在关闭连接前向回环 WebSocket 发送终态帧：`{"type":"summary","call_id":"...","fields":{...},"seal_status":"verified"}`。
   - **离线零外网兜底体验**：若当前节点尚未接入外部推理算力，`media_ws.go` 在回环试拨模式下仍正常播报路由开场白（经本地 TTS 或内置清晰语音合成帧）并基于客户发言完成关键词回复与右声道正则/规则字段提取，确保纯内网首启 3 分钟验收永不哑火。

### 5.3 外线真机试拨端点（`POST /api/v1/calls/dial`）
- 在 `internal/api/router.go` 与 `internal/api/calls.go` 新增 `POST /api/v1/calls/dial`（`org_admin` / `supervisor` 可调，校验 `X-Tone-PoP` 与 L3 许可外呼限制）：
  - 请求体：`{"callee": "13800138000", "route_id": "...", "trunk_id": "..."}`；
  - 校验号码格式、关联路由与可用语音中继（若无可用已启用中继则返回 `422 trunk_not_ready` 清晰提示），创建 `outbound` `calls` 记录并推入外呼调度队列立即发起单通试拨，返回 `{"call_id": "...", "status": "queued"}`。

---

## 六、全站前后端接口字段契约与桌面二进制桥接对齐表

| 业务链路 | 统一请求与响应硬契约（前后端双向兼容并锁定标准字段） |
| :--- | :--- |
| **桌面端二进制传输**<br>`cmd/toneapp/bind.go`<br>`ui/src/lib/net-ops.ts` | `Bridge` 新增 `CallAPIBinary(method, path, bodyJSON string, needPoP bool) (APIBinResp, error)`，将原始字节编码为 `BodyB64`（标准 Base64）传输；前端 `fetchBlobWithPoPImpl` 在桌面端优先调用 `CallAPIBinary` 解码还原 `Uint8Array` -> `Blob`，根除 UTF-8 `U+FFFD` 损坏 WAV 试听音频与 ZIP 存证包 |
| **开通就绪与模板落库**<br>`onboard.go` ↔ `quick-init.tsx` | ① `GET /api/v1/onboarding/readiness` 同时返回 `has_cred` 与 `has_provider`（同值布尔）、`has_trunk`、`has_route`、`ready`；② `POST /api/v1/onboarding/quick-route` 在单一数据库事务内完成 5 步创建，同时接受 `pack_id` 与 `template`（完整映射 `gov_hotline`、`service_followup`/`cs_callback`、`campus_repair`/`park_repair`、`notice_confirm`），返回 `{route, route_id, schema_id, schema_fields}` |
| **网关扫描与反向注册**<br>`vault.go` ↔ `quick-init.tsx` | ① `POST /api/v1/trunks/scan` 返回 `{gateways, hits}` 双键同源切片，元素统一包含 `vendor_hint`；② `POST /api/v1/trunks` 返回 `{trunk, id: trunk.ID, auth_user, auth_secret}`，前端同时兼容 `res.trunk?.id ?? res.id` |
| **算力嗅探与凭据测速**<br>`vault.go` ↔ `vault-panel.tsx` | ① `POST /api/v1/providers/scan` 返回 `{endpoints, items}`，前端读取 `res.endpoints ?? res.items ?? []`；② `POST /api/v1/providers/test` 后端同时接受 `cred_id` 与 `id`，前端统一发送 `{cred_id}` |
| **离线与评估许可证闭环**<br>`auth.go` / `admin.go` / `deps.go` / `licenses.tsx` | ① `handleBootstrap` 在 `onprem` 且 `eval_license=true` 时调用 `auth.IssueEvalLicense`（或使用持久 `LicenseSignPriv` 签发含硬件指纹的真实 30 天评估 `.lic` 落库），未传许可且未勾评估时返回 `400`；② `encodeSignedLicenseBlob` 统一签发整数 Unix 秒级 `issued_at`/`expires_at`，`licenseVerifier.Parse` 同时兼容 Unix `int64` 与 RFC3339 字符串并校验非空 `fingerprint_sha256`；③ `POST /api/v1/ops/licenses/issue` 同时接受 `fingerprint_sha256`/`req_hash` 与 `expires_at`/`valid_days`，返回 `{license, lic_base64, pushed, activated}`，`licenses.tsx` 仅取字符串 `res.lic_base64` |
| **采集表单 `Spec` 归一化**<br>`schemas.tsx` / `calls.tsx` / `phone.tsx` / `media_ws.go` / `biz.go` / `admin.go` | 全栈统一标准落库结构为 `{"fields":[{"key":"...","label":"...","data_type":"text","required":true,"need_evidence":true}]}`；Go 端（`PutSchema`、`extractRightChannelRecord`、`handleRecordsExport`、`handleOpsReviewsList`）与前端（`schemas.tsx`、`calls.tsx`、`phone.tsx`）读写解析均无损兼容顶层数组 `[...]` 与对象 `{"fields":[...]}`，且列表页统一读取 `res.schemas ?? res.items` 与 `res.resources ?? res.items` |
| **客户档案 `tags` 与 CSV 导入**<br>`entries.go` ↔ `calls.tsx` | ① `POST/PATCH /api/v1/entries` 同时接受 `tags` 为逗号分隔 `string` 或 `[]string`（并支持 `note` 写入 `attrs.note`）；前端渲染与回填统一经标签数组归一化函数处理，杜绝 `.join` 崩溃；② `POST /api/v1/entries/import` 同时接受 `{csv}`、`{csv_text}` 与纯文本请求体 |
| **成员创建、声纹建档与排班资源**<br>`admin.go` ↔ `users.tsx` / `speech.tsx` / `schemas.tsx` | ① `POST /api/v1/users` 未传 `password` 时自动生成高熵一次性临时口令并 Argon2id 哈希落库（置 `must_change_pwd=true`），响应附带 `temp_password` 供前端横幅一键复制；② `POST /api/v1/voices/challenge` 同时返回 `{challenge, phrase, expires_in}`，`POST /api/v1/voices/enroll` 缺省自动生成 `id`、`speaker_ref` 与采样摘要；③ `POST /api/v1/resources` 缺省自动生成 `id` 与 `code`，并兼容 `active` / `enabled` |

---

## 七、免登录首屏 JS 体积优化与第 16 道发布门禁

### 7.1 免登录首屏 JS 压降至 `<= 245,000 B`（安全裕度 `>= 10 kB`）
- 剥离未登录首屏（`/connect`、`/login`、`/bootstrap`）静态引用链中的登录后模块：将 `ui/src/components/alert-modal.tsx` 对 `../rtc/offhook`（`claimRedlineCall`）及重型业务弹窗分支改为按需动态 `import()`，确保 `VITE_TARGET=web` 与 `VITE_TARGET=desktop` 未登录首屏加载 JS 总字节数均 **`<= 245,000 B`**（距 `255,000 B` 门禁留出至少 `10 kB` 长期演进空间）。

### 7.2 第 16 道发布门禁（Gate 16：Caddy 校验 + 跨进程重启持久性 + 前后端真实契约往返）
在保持 Gate 1 ～ Gate 15 100% 绿灯的基础上，新增 **Gate 16** 自动化实证门禁：
1. **零 Nginx 残留与 Caddy 配置校验**：全仓 `deploy/` 与 `Dockerfile` 对 `nginx` 检索为 `0` 命中，`deploy/onprem/nginx.conf` 与 `deploy/cloud/nginx.conf` 已物理移除；若宿主机或容器具备 `caddy` 二进制则执行 `caddy validate` 通过（并由单测/脚本校验 `Caddyfile` 路由、`.map` 404、`flush_interval -1` 与内部端口封堵规则）。
2. **编译态 `./bin/toned-onprem` 跨进程重启持久性实测**：
   - 启动 `toned` 实例 #1（仅指定空状态目录 `TONE_STATE_DIR`，不手工喂随机密钥） -> 完成 `bootstrap`（启用 TOTP + 签发 30 天真评估 `.lic`） -> 登录创建加密 `provider_creds` 与 `reverse_reg` 中继 -> 发送 `SIGTERM` 彻底终止实例 #1；
   - 在同一 `TONE_STATE_DIR` 拉起全新 `toned` 实例 #2 -> 验证管理员使用原密码 + 手机 TOTP 6 位码直接登录成功 -> 验证 `POST /api/v1/providers/test` 传入已存 `{id}`/`{cred_id}` 成功解密探测本地测试上游 -> 验证真实 UDP `SIP REGISTER` 报文经 `Registrar` Digest 鉴权返回 `200 OK` 并锁定对称 NAT 源地址 -> 验证总后台 `POST /api/v1/ops/licenses/issue` 签发的 `lic_base64` 调 `POST /api/v1/license/import` 一次激活成功 -> 验证 `./bin/toned rewrap-keys` 在 `TONE_SEAL_KEY_PREV` + 新 `TONE_SEAL_KEY` 下完成全租户 `dek_wrap` 无损重封装且密文继续可解。
3. **前后端零替身真实负载契约往返实测**：
   - 针对本规格第六章全部修复端点（4 步向导 `readiness`/`trunks/scan`/`reverse_reg`/`providers/scan`/`providers/test`/`quick-route`/`loopback/ticket` + `loopback/ws` 8kHz PCM 收发 + `barge_in` + `hangup` `summary` + `VerifyWAV` + `calls/dial`、新建无密码员工返回 `temp_password` 登录改密、活体声纹 `challenge` + `enroll` + `CallAPIBinary` WAV 无损试听、数组与对象双形态 `Schema.Spec` 挂机右声道提取与 CSV 扩展列导出、客户档案 `tags` 数组/字符串读写与 `{csv_text}` 导入），使用与前端完全一致的原始 JSON 载荷直打真实 Go 服务并校验响应字段类型 100% 吻合。
