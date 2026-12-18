# 04-api-dsbot：四端口路由契约、`/api/bot` 双向裁剪网关、`:18080` 瞬时注入与 `dsbot.patch` 手术单

> **所属总纲**：根目录 `SPEC.md` · 调度宪章：`specs/00-index.md` · 鉴权契约：`specs/02-auth-rea.md`  
> **独占写入责任方**：**Wave 1 `Lane C`**（写 `internal/{api,mcp,outbox,kb}/*.go`）与 **Wave 1 `Lane E`**（写 `deploy/{dsbot.lock,dsbot.patch,dsbot.Dockerfile}`）。  
> **门禁铁律**：`./ds-bot` 宿主目录必须保持 `f45bf59` 100% 只读零修改；`deploy/dsbot.patch` 严格 `<= 400` 行（目标 `< 250` 行），在独立构建层执行零偏移 `git apply --index`，且 `esbuild` 打包产物必须 100% 通过 `scripts/lint.sh` Gate-5 白标无泄漏扫描！

---

## 一、`toned` 四端口 + `runner.sock` 监听拓扑与物理网络隔离

| 监听端点 | 进程角色 | 绑定网卡与可见域 | 鉴权协议栈 | 核心承载路由与职责 |
| :--- | :---: | :--- | :--- | :--- |
| **`:8080`** | `daemon` | 业务接入网（首层中间件硬拒租户 `/29` 沙盒容器源 IP！） | `Bearer EdDSA JWT` + `X-Tone-PoP`（登录前接口限流） | `/api/v1/*` 认证、设备、VDI 换绑、软电话凭证、M3/M4 全部业务 REST、`384KB` 加密音频流、`/api/v1/ws` 独占主控 WSS、`/api/bot` 双向裁剪网关；`cloud` 独立运维域名兼挂 `/api/v1/ops/*` M2 总控台 |
| **`:8081`** | `daemon` | 仅 `EDITION=onprem` 启用，默认绑 `127.0.0.1:8081` 或 `TONE_MGMT_CIDRS` | 硬拒 `agent/supervisor`；强制 `org_admin/auditor` + MFA + 写操作实时 `X-Tone-StepUp`（`15m` 硬超时无 RT） | 托管 `VITE_TARGET=web`（物理无软电话摘机代码）+ `/api/v1/{auth,license,devices,trunks,audits}`，供机房 Linux 跳板机免装客户端应急导入 `.lic` 与审批排障 |
| **`:8090`** | `daemon` | 仅容器内部控制网可达（**严禁映射至宿主机公网/办公网**） | `Bearer vst_<tid>_<nonce>` + **TCP 源容器 IP 双因子硬匹配** | `POST /mcp`（固定 10 个零 `tenant_id` 参数无状态 MCP 工具）+ `GET /healthz` |
| **`:18080`** | `daemon` | 仅租户 `/29` 沙盒容器网可达 | `Bearer vst_<tid>_<nonce>` + **TCP 源容器 IP 双因子硬匹配** | `POST /v1/chat/completions`（`<0.2ms` 瞬时前置注入 `.tonepack` 行业 Prompt + 模型代签微元计量 + `scrub` 品牌擦除）、`POST /weknora/*`（锁死 `tenants.kb_space_id` 检索反代） |
| **`runner.sock`** | `runner` | `/run/tone-runner/runner.sock`（权限 `0600`） | Unix Domain Socket UID 属主核验 | 全平台**唯一挂载 `/var/run/docker.sock`** 的零网络监听边车进程：暴露 `Wake(tid)`、`Sleep(tid)`、`Status(tid)` 按需启停租户 `/29` 只读 `ds-bot` 沙盒（空闲 `30m` 自动休眠，访问时 `singleflight` `2~4s` 无 `502` 唤醒） |

---

## 二、全栈统一错误码冻结注册表（REST / WSS / `/api/bot` 唯一权威枚举）

所有 HTTP 错误响应统一返回 JSON：`{"error":{"code":"<canonical_code>","message":"...","request_id":"req_..."}}`。前后端严禁私自发明同义错误码：

| HTTP 状态码 | 标准错误码 `code` | 触发条件与客户端确定性处置动作 |
| :---: | :--- | :--- |
| `202` | `device_enrollment_required` | 账密与 MFA 核验通过，但当前物理机公钥未入 `devices` `active` 池 -> 跳转 P1 设备三通道准入框（`F-004`） |
| `401` | `invalid_credentials` | 工号不存在或口令/TOTP 校验失败（同一 `user_id` 满 5 次转 `account_temp_locked`，绝不封共享 NAT IP） |
| `401` | `session_revoked` | `users.auth_ver` 或 `devices.sess_ver` 已递增（改密/离职冻结/异机抢登） -> 清空内存凭据退回 P1 冷登录页 |
| `401` | `pop_signature_invalid` | `X-Tone-PoP` 缺失、公钥不匹配或 `conn_id` 已失效（且超出 `5s` 网络闪断重连宽限窗） |
| `401` | `pop_replay_detected` | `nonce` 在 `90s` 内重复出现或 `|now - ts| > 60s`（时钟超差细分为 `pop_clock_skew`） |
| `402` | `insufficient_funds` | `cloud` 租户可用微元不足以完成首分钟 `AcquireCallLease` 预冻结（应急红线溢出 B-leg 豁免） |
| `403` | `desktop_client_required` | `agent` 或 `supervisor` 尝试在浏览器 Web 端登录 -> 硬阻断提示使用 `toneapp` 桌面端 |
| `403` | `password_change_required` | 持 `scope = "pwd_reset_only"` 临时令牌访问非改密接口 -> 强制锁死在 `F-003` 首登改密视图 |
| `403` | `device_quota_exceeded` | 机构 `active` 设备已满上限 $M$ -> `org_admin` 界面弹出超 30 天闲置旧机单事务置换列表 |
| `403` | `device_revoked` | 当前终端硬件公钥已被管理员吊销 -> 必须由 `org_admin` 显式重新批准方可复活 |
| `403` | `vdi_pool_disabled_on_cloud` | `EDITION=cloud` 或未授权网段尝试调用还原型 VDI 槽位换绑接口 |
| `403` | `managed_by_cloud_gateway` | `EDITION=cloud` 下调用 `/api/bot` `provider-*` 模型源修改端点 |
| `403` | `room_access_denied` | 访问未在 `users.allowed_rooms` 授权列表内的 `ds-bot` 协同房间或附件 |
| `403` | `tenant_privacy_protected` | `cloud` `super_admin` 未持租户 `org_admin` 签发的 4h 一次性排障码尝试调阅通话录音或表单明文 |
| `403` | `compliance_approval_required` | `cloud` 公网 `:5060` 线路外呼路由或 `schemas` 缺少平台合规终审 SHA-256 签名（`F-011`） |
| `403` | `license_outbound_restricted` | `onprem` 许可证处于 `L3` 逾期保护态或检出时钟倒拨 -> 仅拒新建批量主动外呼，呼入与红线转人工 100% 放行 |
| `403` | `mcp_approval_required` | 外部事件自动推理轮次尝试直接执行 `queue_calls / send_sms / put_schedule` -> 挂起转为待主管硬件签名审批单 |
| `403` | `stream_key_evicted` | 单席并发录音播放流超过 `MaxStreams = 2`，旧流密钥已被服务端自动销毁 |
| `409` | `already_bootstrapped` | `bootstrap.token` 已被并发消费完成首启初始化 |
| `409` | `vdi_slot_busy` | 目标还原型 VDI `slot_key` 当前存在存活 WSS / 在途 SIP 通话或 `<90s` 心跳 -> 硬拒覆写防踢线 DoS 并记高危审计 |
| `409` | `schedule_rank_locked` | 外部同步（`source_rank=2`）试图覆盖人工锁死（`source_rank=3`）的排期记录（映射 `store.ErrRankLocked`） |
| `409` | `last_org_admin_protected` | 试图删除、禁用或降级本机构最后一个 `active` 的 `org_admin` |
| `422` | `right_channel_evidence_required` | `save_record` 或表单保存引用的 `utterance_seq` 不存在或属于左声道 `channel=0` AI 语音 |
| `429` | `seat_limit_reached` | 机构活跃并发话务席位已满 $N/N$ -> 示闲请求转入候补队列（`standby_queued`） |
| `429` | `audio_rate_frozen` | 触发四维录音防拖库硬阈值或连续 3 次拒验 Step-up MFA -> 冻结当前设备会话并实时告警 `org_admin` |

---

## 三、核心 REST 与主控 WSS `/api/v1/ws` 报文契约（`internal/api`）

### 3.1 关键端点请求与响应契约精要
1. **认证、发现与离席锁屏**：
   - `GET /api/v1/meta` -> `{"edition":"onprem","min_client_ver":"3.0.0","brand":{"name":"...","logo_url":"..."},"vdi_enabled":true}`
   - `POST /api/v1/auth/bootstrap`（仅 `users` 表为 0 行时开放）：提交 `{bootstrap_token, lic_base64, admin_login, admin_name, admin_pwd, totp_secret, totp_code}` -> 单事务落库后 `os.Remove("/var/lib/tone/bootstrap.token")`。
   - `POST /api/v1/auth/login`：提交 `{tenant_code, login, password_or_sso_code, totp_code, device_pub_der_b64, fp_sha256_hex, challenge_sig_b64, shift_pin_optional}` -> 已准入设备返回 `{access_token, refresh_token, expires_in:900, user:{...}, device:{id,kind}}`；未准入返回 `202 device_enrollment_required`。
   - `POST /api/v1/auth/unlock`（`F-006` 复议 C 终裁）：提交 `{credential_kind:"password"|"shift_pin"|"sso_ticket", secret}` + `X-Tone-PoP` -> 验密成功同步尝试占 Redis 席位 $N$，返回 `{"unlocked":true, "seat_state":"active_ready"|"standby_queued", "sip_ephemeral":{...}}`（即使 $N$ 已满亦返回 `200 OK` + `"standby_queued"` 揭开锁屏幕布允许保存草稿，绝不卡死在锁屏页！）。
2. **设备三通道准入与还原型 VDI 换绑**：
   - `POST /api/v1/devices/enroll`：支持 `mode: "token" | "code6" | "approval"`（满 $M$ 台时管理员可传 `replace_device_id` 单事务吊销闲置旧机并激活新机）。
   - `POST /api/v1/devices/vdi-bind`（仅 `EDITION=onprem`）：提交 `{vdi_pool_seal_b64, slot_key_hex, new_pub_der_b64, fp_sha256_hex, host_label}` -> 校验源 IP $\in$ `vdi_cidrs` + 存活栅栏（活态返 `409 vdi_slot_busy`）后原地更新公钥。
3. **软电话动态授信、急单抢单与 `384KB` 加密录音流**：
   - `POST /api/v1/rtc/credentials`（强验 `X-Tone-PoP` 绑存活 `conn_id`）：占/续 Redis 席位 $N$，返回 `{"sip_uri":"...","sip_ws_url":"...","ephemeral_user":"<exp_ts>:<uid>:<did>","ephemeral_pass":"<hmac_b64>","ttl_sec":90,"turn_servers":[...]}`。
   - `POST /api/v1/calls/:id/claim`（`F-030` 滑轨确认后调用，强验 `X-Tone-PoP`）：Redis `SET tone:claim:{call_id} {uid} PX 30000 NX` 原子抢单锁，获锁者立即触发 FreeSWITCH `uuid_bridge` 并向同组其余坐席 WSS 广播 `guard.claimed` 自动收起弹窗。
   - `GET /api/v1/calls/:id/stream?chunk=<idx>`（强验 `X-Tone-PoP` + 四维防拖库守卫 `internal/auth/guard_stream.go`）：每片固定返回 `64KB`（`2.0s` `8kHz` 立体声 PCM）经单会话流密钥 `AES-256-GCM` 加密的密文块（客户端内存最多保留最近 6 片 = `384KB` 环形缓冲）。
4. **主控独占 WebSocket `GET /api/v1/ws` 帧格式**：
   - 建连首帧服务端下发 `{"type":"ws.ready","conn_id":"ws_0193...","server_ts":...}`；
   - 实时业务推送帧：`guard.alert`（`<35ms` 红线急单，含 `call_id, matched_code, matched_phrase, brief, recent_right_utterances`）、`guard.claimed`、`call.utterance`、`call.level`、`seat.promoted`（候补席位转正）、`device.approved`、`session.superseded`（异机抢登驱逐，客户端收到立即清零 Go 内存草稿并退回 P1）。

---

## 四、`toned:8080/api/bot` 双向零信任网关与 `:8090/mcp` 高危审批流

### 4.1 `/api/bot` 入向 5 角色 `Default-Deny` 矩阵与出向物理裁剪（`internal/api/bot.go`）
1. **防 JSON 重复键走私解析**：禁止透传原始字节流！`toned` 必须将请求解析为强类型结构体 `struct { Endpoint string; Payload map[string]any }`（用 `json.Decoder` 逐 Token 校验顶层无重复 `"endpoint"` 键），裁决通过后由 Go 重新 `json.Marshal` 转发至容器内网 `http://<dsbot_ip>:3080/api/bot`。
2. **入向 130+ `endpoint`（对应 `ds-bot/ds-bot/src/host/channel.js:1081-1605`）五角色精确准入表**：
   - **`auditor`（纯只读白名单）**：仅放行 `state`、`hello`、`earlier`、`room-chat`、`group-rows`、`group-search`；其余全部 `403`。
   - **`agent`（一线坐席增量放行）**：在 `auditor` 基础上放行 `notices`、`chat`、`room-progress`、`send`（**强制校验 `payload.roomId` 属于 `users.allowed_rooms`，且在 `payload.text` 头部硬前置注入不可伪造实名戳 `[姓名 (login) · 一线专席] `**）、`stop-chat`、`file-download`、`image`（须验房间 HMAC）。
   - **`supervisor`（业务主管增量放行）**：在 `agent` 基础上放行 `create-room` (`:1367`)、`update-room` (`:1373`)、`delete-room` (`:1466`，同步写 `audits`)、`goal-draft`、`goal-control`、`approval-answer`、`stop-room-work`。
   - **`org_admin`（机构管理员增量放行）**：在 `supervisor` 基础上放行 `create-bot` (`:1280`)、`update-bot` (`:1285`)、`delete-bot` (`:1352`)、`set-main` (`:1360`)、`set-prefs`；**模型源端点 `models / providers / provider-key / provider-add / provider-detail / provider-save / provider-remove`（`:1109-1154`）仅当 `EDITION == "onprem"` 时对 `org_admin` 放行，`EDITION == "cloud"` 下返回 `403 managed_by_cloud_gateway`**！
   - **全角色永久 `403` 焊死黑名单**：`api-set / api-token-*` (`:1595-1600`)、`secret-*` (`:1564-1573`，除 `onprem` `org_admin` 模型密钥写入外)、`folders / folder-*` (`:1409-1412`，防路径遍历偷读容器机密)、`local-agent-*`、`connector-*`、`mail-*`、`im-*`、`cloud-auth-*`、`chatgpt-sign-in` (`:1134`)、`phone-*`、`update-* / dsh-update-*`、`capability-save / capability-delete` (`:1603-1604`，MCP 地址由 `toned` 唯一锁定为 `:8090/mcp`)。
3. **出向 `state` 响应与附件流房间级 ACL 物理裁剪**：
   - 拦截 `endpoint == "state"`（`channel.js:1081`）及增量事件响应：在服务端内存按调用者 `users.allowed_rooms`（`org_admin` 可见全机构公共协同房间，但他人私有单聊仍隔离）原地删除未授权 `rooms` 条目、`inbox` 未读摘要与关联会话树后再序列化回传前端，抓包 `0` 字节跨科室泄漏；
   - 改写响应中所有附件/图片引用为 `/api/bot/file/<attachment_id>?rid=<room_id>&exp=<ts>&sig=<hmac_sha256>`，下载时强验签名与调用者对该 `room_id` 的读权限。

### 4.2 `:8090/mcp` 10 个固定工具双因子鉴权与防语音越狱审批锁（`internal/mcp/server.go`）
- **100% 保留存量 `All10Tools()` 精确工具名**：`bind_route, put_schema, put_guard, find_entry, get_schedule, put_schedule, save_record, send_sms, push_alert, queue_calls`。
- **鉴权升级**：废除静态 `TONE_MCP_TOKEN` 与客户端自报 `X-Tenant-ID` 头；`toned` 为每个租户沙盒分配绑定其 `/29` 容器固定 IP 的内存动态令牌 `vst_<tid>_<24B_random>`，`authMiddleware` 同时核对 `ConstantTimeCompare(Bearer, vst)` **且 `RemoteAddr.IP == expected_sandbox_ip`**，由服务端硬注入 `tenantID`。
- **防电话语音 ASR 间接提示词注入**：所有送入 `outbox -> ds-bot :17830` 的通话转写文本统一包裹带单通随机盐的隔离信封 `<untrusted_transcript salt="8f2a...">...</untrusted_transcript>`；当推理轮次由外部通话事件自动触发（无人类实时 `X-Tone-PoP` 上下文）且试图调用 **`queue_calls`、`put_schedule` 或批量 `send_sms`** 时，`:8090/mcp` 自动将其拦截转化为有效期 `30m` 的待审批单（推入协同群渲染 `F-034` 审批卡），必须由 `supervisor / org_admin` 拉动 `<GlassSlideToConfirm>` 附上本机实时 `X-Tone-PoP`（或 `:8081` `X-Tone-StepUp`）调用 `POST /api/v1/mcp/approvals/:id/confirm` 后方才真正落入 `outbox` 执行！

---

## 五、`deploy/dsbot.patch` 七刀外科手术单与三明治哈希防腐锁（复议 E 终裁）

### 5.1 `deploy/dsbot.patch`（净行数 `< 250` 行，硬上限 `<= 400` 行）精确目标清单

| 手术刀序号 | 上游精确文件与行号（基于 `f45bf59`） | 确定性补丁动作 | 根除隐患 |
| :---: | :--- | :--- | :--- |
| **1** | `ds-bot/ds-bot/src/host/telemetry.js:19`<br>`ds-bot/ds-bot/src/host/channel.js:24` | 置 `DEFAULT_ENDPOINT = ''`，上报函数首行直接 `return`，注销 `telemetryRoutes` | 公网遥测外发归零 |
| **2** | `ds-bot/ds-bot/src/host/cloud-auth.js:17-66,119`<br>`ds-bot/ds-bot/src/client/cloud-account.js` | `CLOUD_AUTH_PROVIDERS = Object.freeze([])`，短路设备码轮询与个人云账号组件渲染为空 | 消除个人社交云登录弹窗 |
| **3** | `ds-bot/ds-bot/src/host/phone.js:72`<br>`ds-bot/ds-bot/src/client/phone-page.js:7`<br>`ds-bot/ds-bot/src/shared/cloud-auth-issuer.js:66-80` | 清空公网中继默认地址，注销 `phoneRoutes` 扫码隧道服务 | 封死绕过防火墙反向隧道 |
| **4** | `ds-bot/ds-bot/src/host/dsh-update.js:1-70`<br>`ds-bot/ds-bot/src/host/channel.js:63` | 禁用 GitHub Releases 轮询定时器，拦截全部在线自更新指令返回禁用态 | 保证离线镜像不可变 |
| **5** | `ds-bot/ds-bot/cordis.patch.yml:11-20`<br>`ds-bot/ds-bot/web-search.js:13` | 移除公网自动搜索源，原位注册零外联内网空搜索源（引导调 `:8090/mcp` `find_entry`） | 阻断公网搜索且防启动缺源崩溃 |
| **6** | `ds-bot/ds-bot/src/host/chat-index.js:1750-1754`<br>`ds-bot/ds-bot/src/host/context-pack.js:510-517`<br>`ds-bot/ds-bot/src/host/groups.js:8834` | `ownChatBrief()` 恒返 `''`，跳过 `formatOwnChatBrief`，从群聊工具表删除 `read_own_chat` | 根治多员工共享实例私聊串入公共群 |
| **7** | `ds-bot/docker/docker.patch.yml:4-12`<br>`ds-bot/ds-bot/src/host/computer/index.js:146`<br>`ds-bot/ds-bot/src/host/branding.js` | 将 `danger-full-access` 改为无 Shell 只读沙箱 preset，短路 `computerUse` 桌面控制插件，品牌名改为读取环境变量/运行时 `/api/v1/meta` 注入（免大面积硬改文案省补丁行数） | 彻底拔除容器 RCE 并过 Gate-5 白标门禁 |

### 5.2 三明治哈希防腐锁（`deploy/dsbot.lock` + `deploy/dsbot.Dockerfile`）
1. **前锁（基线钉死）**：`scripts/lint.sh` 与 `dsbot.Dockerfile` 首步核验 `git -C ds-bot rev-parse --short=7 HEAD == f45bf59`、`git -C ds-bot rev-parse HEAD^{tree}` 等于 `deploy/dsbot.lock` 中的 `TREE_SHA`、宿主 `git -C ds-bot status --porcelain` 为空，且 `wc -l < deploy/dsbot.patch <= 400`。
2. **中锁（隔离层零偏移应用）**：`dsbot.Dockerfile` 在独立 `builder` 阶段复制源码后执行 **`git apply --index --check` + `git apply --index`**（严禁 `--3way` 或 `--fuzz` 模糊容错，1 行偏移立即中断构建）。
3. **后锁（`esbuild` 产物负向哨兵 + 只读瘦容器）**：以 `esbuild` 打包压缩 ESM 宿主并删除容器内 `src/` 源码树与 `*.map`，运行 Gate-5 负向字节断言确认公网遥测/中继域名、`danger-full-access`、`read_own_chat` 与上游品牌词 `0` 命中；最终运行镜像基于无编译链 `node:22-slim`，开启 `read_only: true`、`cap_drop: ["ALL"]`、`no-new-privileges: true`、`/tmp: noexec`。
