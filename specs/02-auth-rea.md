# 02-auth-rea：统一认证、设备 PoP、还原型 VDI、离线 `.lic` 与反 REA 密码学耦合规格

> **所属总纲**：根目录 `SPEC.md` · 调度宪章：`specs/00-index.md` · 存储契约：`specs/01-db-store.md`  
> **独占写入责任方**：**Wave 1 `Lane A`**（独占写 `internal/auth/*.go` 与 `internal/tenant/*.go`）；`Lane C`（网关中间件）与 `Lane E`（`cmd/toneapp` 硬件密钥桥）按本契约精确对接报文头与二进制格式。  
> **门禁铁律**：`internal/auth/` 与 `internal/tenant/` 严禁建立任何二级子目录（全部压平为单层 `.go` 文件，文件名去扩展名 `<= 20` 字符），且注释与标识符严禁出现任何医疗专属词汇或冗余后缀词。

---

## 一、B2B 零自注册认证、四级跨 VLAN 端点发现与 Ed25519 JWT 契约

### 1.1 四级跨三层 VLAN 零配置端点发现链（`F-001`）
`cmd/toneapp` 冷启动按严格优先级探测服务端接入地址：
1. **`P0` 系统只读部署预置文件（首选，跨三层 VLAN 零组播）**：读取企业 MSI/PKG 安装期写入系统只读目录的 `endpoint.json`（macOS `/Library/Application Support/Tone/endpoint.json`，Windows `%ProgramData%\Tone\endpoint.json`），结构为 `{"url":"https://tone.internal:8443","tenant_code":"local","ca_sha256":"<64-hex>"}`。若 `ca_sha256` 非空，Go `tls.Config.VerifyConnection` 执行硬证书指纹固定（Cert Pinning），失配直接阻断并报错 `tls_pin_mismatch`。
2. **`P1` DHCP 搜索域 DNS SRV 探测**：读取网卡 DHCP 下发的 DNS Search Suffix `<domain>`，并发查询 `_toned._tcp.<domain>` SRV 与 TXT 记录（超时 `1200ms`）。
3. **`P2` 机构空间短码解析**：
   - `EDITION=cloud`：输入 `6~8` 位企业短码（如 `ALPHA-01`），调用平台发现接口解析专属接入域名；
   - `EDITION=onprem`：支持信息科生成的 **8 位 Base32 离线算术短码**（高 32 bit 编码内网 IPv4，中 8 bit 编码端口偏移或标准端口索引，低 8 bit 为 `CRC-8/MAXIM` 校验位），纯离线还原 `https://<ip>:<port>`。
4. **`P3` 同子网 mDNS 末位兜底**：仅当前三级均未命中时，执行 `1500ms` `_toned._tcp.local.` 探测。

### 1.2 Ed25519 `Access Token` 载荷与内存驻留铁律（`F-002`、`F-003`）
- **签发算法**：`EdDSA`（Ed25519），服务端启动期加载/轮换密钥对（`kid` 标识）。
- **固定 Claims JSON 结构**：
  ```json
  {
    "iss": "toned",
    "uid": "usr_0193c9a0-...",
    "tid": "local",
    "role": "agent",
    "did": "dev_0193c9a0-...",
    "uver": 1,
    "dver": 1,
    "scope": "full",
    "cnf": { "jkt": "<Base64URL(SHA256(SPKI_DER_PubKey))>" },
    "iat": 1797292800,
    "exp": 1797293700
  }
  ```
- **生命周期与强制改密门禁**：
  - 常规会话 `exp - iat = 900s`（`15m`），仅驻留 `cmd/toneapp` Go 宿主进程内存，**严禁写入 WebView `localStorage / sessionStorage / IndexedDB / Cookie`**；
  - 当 `users.must_change_pwd == true` 时，登录仅签发 `300s`（`5m`）且 `scope = "pwd_reset_only"` 的受限令牌；除 `POST /api/v1/auth/password/change` 外，所有 REST/WSS/`/api/bot` 中间件一律硬拒返回 `403 password_change_required`；
  - 每次鉴权通过 Redis 内存热缓存（TTL `30s`，失效回源 `tone_sys`）核对 `uver == users.auth_ver` 且 `dver == devices.sess_ver` 且 `tenants.status == 'active'`，任一递增在 `< 50ms` 内全局瞬时吊销。

---

## 二、非导出硬件密钥 `X-Tone-PoP` 与还原型 VDI 存活栅栏（复议 B 终裁）

### 2.1 `X-Tone-PoP` 请求级信道绑定签名字节规范（`internal/auth/pop.go`）
1. **私钥物理驻留**：
   - **固定物理终端（`devices.kind = 'physical'`）**：macOS 调用 Security.framework 生成 `ECDSA P-256`（优先 `kSecAttrTokenIDSecureEnclave`，无 SE 机型回退系统 Keychain `kSecAttrIsExtractable = kCFBooleanFalse`）；Windows 调用 NCrypt（优先 `MS_PLATFORM_CRYPTO_PROVIDER` TPM 2.0，无 TPM 终端回退 `MS_KEY_STORAGE_PROVIDER` DPAPI `NCRYPT_ALLOW_EXPORT_FLAG = 0`）。
   - **还原型云桌面（`devices.kind = 'vdi_ephemeral'`）**：每次开机在 `cmd/toneapp` Go 进程 `mlock` / `VirtualLock` 锁页匿名内存生成零落盘瞬态 `ECDSA P-256` 密钥对，会话存活期内签名强度与物理机 100% 同构。
2. **规范待签名字节串（UTF-8 精确拼接）**：
   ```text
   <UPPERCASE_HTTP_METHOD> + "\n" +
   <REQUEST_PATH_WITH_RAW_QUERY> + "\n" +
   <UNIX_MILLIS_DECIMAL_STRING> + "\n" +
   <BASE64URL_16B_RANDOM_NONCE> + "\n" +
   <ACTIVE_WSS_CONN_ID_OR_BOOT> + "\n" +
   <LOWERCASE_HEX_SHA256_OF_RAW_BODY>
   ```
   - 登录/刷新/首次建连尚未取得 WSS `conn_id` 时，第 5 行固定填 `"BOOTSTRAP"`；一旦主控 WebSocket `/api/v1/ws` 建立并下发单连接唯一 `conn_id`（如 `ws_0193...`），一切业务写请求、SIP 凭证申请、录音流拉取及 `/api/bot` 写操作必须填入当前存活 `conn_id`。
   - 请求头格式：`X-Tone-PoP: v1;ts=<ms>;nonce=<b64url>;cid=<conn_id>;sig=<b64url_asn1_der_ecdsa>`。
3. **服务端五重校验与网络闪断平滑过渡窗**：
   - ① 时间窗：`|now_ms - ts| <= 60000`（否则返 `401 pop_clock_skew`）；
   - ② 一次性防重放：Redis `SET tone:nonce:{did}:{nonce} 1 PX 90000 NX`（已存在返 `401 pop_replay_detected`）；
   - ③ **信道绑定与 `5s` 闪断重连宽限**：核验 `cid` 等于该 `(uid, did)` 当前存活主控 WSS `conn_id`——若属于**主动踢除**（`auth_ver++`、设备吊销、异机抢登、主动锁屏），旧 `conn_id` 在 `50ms` 内立即物理作废并联动 `ul.rm`；若属于**被动 TCP 网络抖动断连**，Redis 为同 `(uid, did, client_ip)` 保留旧 `conn_id` **`5000ms` 重连平滑宽限期**，确保在途通话中点击保存表单或解锁声纹零误报 `401`；
   - ④ 公钥指纹对齐：校验 `SHA256(devices.pub_key) == jwt.cnf.jkt` 并验证 ECDSA P-256 签名（失败返 `401 pop_signature_invalid`）；
   - ⑤ **`:8081` 私有化应急运维 Web 特例**：`EDITION=onprem` 下独立绑定运维网段的 `:8081` 仅允许 `org_admin / auditor` 登录；对 `org_admin` 在 `:8081` 发起的导入 `.lic`、吊销设备或高危审批写请求，因纯浏览器无硬件私钥，强制要求请求头携带 `X-Tone-StepUp: totp;<6digit>`（或 WebAuthn Assertion）实时二次挑战验签，并在 `audits.auth_factor` 强制标记 `'web_emergency_mfa'`。

### 2.2 非持久化还原型 Pooled VDI 防刷爆 $M$ 与防踢线 DoS 协议（复议 B 终裁）
1. **双态硬边界**：`EDITION=cloud` 在编译与运行时硬禁 `vdi_ephemeral` 模式（请求直接返 `403 vdi_pool_disabled_on_cloud`）；仅 `EDITION=onprem` 在 `.lic` 显式签发 `vdi_slots > 0`（且 `vdi_slots <= max_devices`）并配置内网专属 `tenants.auth_cfg.vdi_cidrs` 时开启。
2. **母盘密封凭据与稳定逻辑槽位键**：
   - `org_admin` 在 M3 导出绑定 `pool_id + vdi_cidrs + exp` 的 Ed25519 签名池密封文件 `vdi_pool.seal`，由信息科预置入云桌面黄金母盘系统只读目录（权限 `0600` / Windows `SYSTEM+Admins` 只读，`cmd/toneapp` Go 宿主读取）。
   - 每次凌晨还原重启后，`cmd/toneapp` 采集瘦客户机穿透硬件标识或虚机 BIOS/SMBIOS UUID 计算确定性 `slot_key = Hex(SHA256(pool_id + "|" + stable_thin_or_vm_id))`，携带 `vdi_pool.seal` 与新生成的 `mlock` 内存公钥请求 `POST /api/v1/devices/vdi-bind`。
3. **`409 vdi_slot_busy` 存活栅栏（彻底粉碎伪造同名槽位踢真坐席下线 DoS）**：
   - `toned` 首先校验请求 TCP 源 IP 属于 `vdi_cidrs`，且验签 `vdi_pool.seal`；
   - 随后查询 Redis 与 WSS Hub 核实该 `(tenant_id, slot_key)` 是否存在**存活主控 WSS 连接、在途 SIP/RTP 通话或 `< 90s` 内的有效心跳租约**（`isSlotLive`）；
   - 若 `isSlotLive == true`：**严禁覆盖公钥！** 立即由 `sys_vdi_rebind_slot` 写入高危越权 `audits`（记录攻击源 IP 与目标槽位）并返回 `409 vdi_slot_busy`，正在接听急单的真坐席 100% 零感知、零闪断；
   - 仅当旧槽位已正常登出、凌晨还原断电失联超过 `90s` 或经 `org_admin` 显式强踢后，方可原地 `UPSERT` 覆写该行 `pub_key`（`devices` 表总行数零增长，早高峰百台云桌面开机零人工审批、永不刷爆 $M$），另配 `24h` 闲置 VDI 槽位自动回收。

---

## 三、共享工位 `180s` 离席锁屏、抢登与 $M+N$ 席位状态机（复议 C 终裁）

### 3.1 `away_locked` 离席锁屏与满席位候补闭环状态机（`F-006`）
```mermaid
stateDiagram-v2
    [*] --> ActiveReady: "登录 + 占 Redis 席位 N (< N) + 90s SIP 注册"
    [*] --> StandbyQueued: "登录或解锁成功但当前并发席位已满 (N/N)"
    ActiveReady --> InCall: "呼入振铃 RINGING / 通话接通 IN_CALL\n(空闲锁屏计时器强制冻结归零!)"
    InCall --> ActiveReady: "通话挂机 IDLE (重新开始 180s 空闲计时)"
    ActiveReady --> AwayLocked: "IDLE 态键鼠空闲 >=180s 或 OS 系统锁屏:\n1. 100% 卸载业务 DOM + WebAudio fill(0)\n2. <2KB 跟进草稿 AES-GCM 存 Go 内存\n3. ZREM 归还席位 N + 50ms ul.rm 摘除 SIP"
    StandbyQueued --> AwayLocked: "候补态键鼠空闲 >=180s 或 OS 系统锁屏"
    AwayLocked --> ActiveReady: "同 user_id 验密通过 && 当前在线席位 < N:\n恢复 Go 内存草稿 + 重新占席注册 SIP"
    AwayLocked --> StandbyQueued: "同 user_id 验密通过 && 当前在线席位 == N:\n揭开锁屏幕布恢复草稿允许保存归档, 软电话置候补禁摘机"
    StandbyQueued --> ActiveReady: "前序坐席下线/锁屏释放名额, Redis 候补队列自动递补获锁"
    AwayLocked --> ColdLoginP1: "1. 点击[接班切换账号] / 2. 异机抢登 SESSION_SUPERSEDED / 3. 连续3次输错:\nGo 内存草稿立即物理清零 + 清空 devices.active_user_id"
```

- **解锁凭据零悬空字段契约**：
  1. `users` 表**不设任何静态 `pin_hash` 列**；
  2. 本地密码用户（`users.pwd_hash != ''`）调用 `POST /api/v1/auth/unlock` 直接校验 `Argon2id(password, users.pwd_hash)`；
  3. 纯外部 SSO/企微用户（`users.pwd_hash == ''`）支持双路径解锁：① 当班首次登录成功时由员工**自主设置** `4~6` 位当班解锁码（仅以 `Argon2id` 摘要写入 Redis `tone:unlock:{tid}:{did}:{uid}`，随当前 `rt_sha256` 同生共死，零数据库落盘）；② 点击「企业 SSO 快捷重验」走 OIDC/企微轻量复核。

### 3.2 Redis 活跃并发席位 $N$ 原子 Lua 状态机（`internal/auth/seat.go`）
- 键名：`tone:seats:{tenant_id}`（ZSET：Member 为 `uid:did:conn_id`，Score 为 `now_ms + 45000` 租约过期时间戳）及候补队列 `tone:seat_wait:{tenant_id}`。
- 每次申请/续期在单 Lua 脚本内原子执行：
  1. `ZREMRANGEBYSCORE tone:seats:{tid} -inf now_ms` 清理断网死连接；
  2. 若当前 `uid` 在同一租户下存在不同 `did` 或旧 `conn_id` 的残余条目（异机抢登），立即 `ZREM` 旧条目并返回旧 `did:conn_id` 供 Go 层在 **`50ms` 内并发触发旧 WSS 推送 `SESSION_SUPERSEDED` 断连 + Kamailio JSONRPC `ul.rm` & `dlg.end_dlg`**；
  3. 若当前 Member 已在集合内，更新 Score `now_ms + 45000` 放行；否则检查 `ZCARD < max_seats N`——未满则 `ZADD` 占席并签发 `90s` Kamailio `auth_ephemeral` SIP HMAC 凭证与 `1h` `coturn` TURN HMAC 凭证；已满则写入 `tone:seat_wait:{tid}` 返回 `standby_queued`。

---

## 四、`onprem` 离线 `.lic`、`ClampClock` 与反 REA 密码学强耦合（`internal/auth/entangle.go`）

### 4.1 `.lic` RFC 8785 JCS 规范化结构与双形态宿主机锚点
1. **规范化授权声明 $C_{\text{canon}}$（RFC 8785 JCS UTF-8 字节）**：
   ```json
   {"edition":"onprem","expires_at":1828828800,"grace_days":30,"issued_at":1797292800,"lic_id":"lic_0193...","max_devices":60,"max_lines":30,"max_seats":20,"org_name":"...","packs":["default"],"profile":"virtualized","tag16":41925,"tenant_id":"local","vdi_slots":40,"ver":3}
   ```
2. **双形态锚点提取与 `72h` 虚拟化热迁移宽限槽**：
   - `baremetal`（物理裸金属 4 锚点 $\binom{4}{3} = 4$ 槽）：① SMBIOS 主板 UUID+序列号、② CPUID 微架构签名、③ 根分区 FS UUID、④ 物理 PCIe 网卡永久烧录 MAC（严格校验 `/sys/class/net/<iface>/device` 存在且 `type == 1`，100% 剔除 `docker* / br-* / veth* / tun*`）。单网卡故障更换零影响解封。
   - `virtualized`（虚拟化集群稳态 3 锚点 + `72h` 迁移槽）：弃用易漂移的 CPUID 与虚拟 MAC，采集 ① SMBIOS System UUID $a_1$、② `/var/lib/tone` 数据卷 FS UUID $a_2$、③ PG17 创世 `system_identifier` $a_3$。槽 0~2 绑定 $(a_1,a_2,a_3)$ 稳态组合；**槽 3 仅绑定 $(a_2, a_3)$ 数据卷与数据库创世标识**——当跨异构宿主机冷迁移导致 $a_1$ 改变而命中槽 3 解封时，`toned` 自动在 `licenses.grace_until` 写入 `NOW() + 72h`，维持 **100% 全功能满血运行 72 小时** 并在管理员顶栏亮起换证提醒，彻底消除早高峰迁移炸机风险！
3. **`ClampClock` 单调时钟限速门与 4 级永不锁死降级（`F-005`）**：
   - 进程启动锚定 `(boot_wall_ts, CLOCK_MONOTONIC)`，每 `60s` 调 `sys_sync_license`：墙上时钟单次正向跳变超单调流逝时长 `+10m` 判定为 **2036 年 NTP 授时毒丸**，拒写 `max_seen_at` 并置告警；墙上时钟倒退超 `max_seen_at - 10m` 或过期超 `expires_at + 30d` 进入 **`L3` 逾期保护态**——**仅冻结新建批量主动外呼（`queue_calls` / `POST /api/v1/batches`），100% 永久无条件放行外部呼入总机、单通危急回呼、`0.1s` 红线秒转人工软电话、双轨录音回放与司法验真导出**！

### 4.2 防 `NOP` 密码学强耦合、瞬时解封与 16-bit 叛徒追踪
1. **香农信息论级防 `NOP` 派生公式（20ms 语音热路径额外开销 = `0.00 ms`）**：
   - 签发期生成 32B 随机资产主种子 $M_{\text{asset}}$，对每个锚点槽 $i \in \{0..3\}$ 计算包装密钥：
     $$K_{\text{wrap}}^{(i)} = \text{HKDF-SHA256}\big(\text{IKM} = H_{\text{slot}}^{(i)} \parallel \text{SHA256}(C_{\text{canon}}),\ \text{Salt} = S_{\text{lic\_16B}},\ \text{Info} = \texttt{"tone.lic.wrap.v3"}\big)$$
   - 使用 `XChaCha20-Poly1305.Seal(key = K_wrap[i], nonce = N_24B, plaintext = M_asset, aad = C_canon)` 写入 `.lic`。
   - **反 `NOP` 数学保证**：`time.Now()` 严禁进入 HKDF（自然过期绝不损毁密钥）；数据库 `trunks.secret_enc / users.totp_enc` 采用独立 `DEK_db` 两级信封加密（`DEK_db` 由不含 `expires_at` 的租户锚点封装，跨年续签零重刷库）。若 REA 将二进制中所有 `ed25519.Verify` 与错误分支全部打满 `NOP`，在未授权机器或篡改了 `max_seats / expires_at` 1 个比特后强行异或出的伪种子 $M_{\text{asset}}'$ 仅为随机白噪声——`.tonepack` 密文块、加密 `.onnx.enc` 模型（C++ `OrtApi->CreateSessionFromArray`）与 DCT-QIM 水印正交基全部无法还原！
2. **防宿主机 `root` 抠内存倒卖双防线**：
   - **进程内存密封 + `:18080` `< 0.2ms` 单轮瞬时解封立擦**：`toned` 启动首行执行 `unix.Prctl(unix.PR_SET_DUMPABLE, 0, 0, 0, 0)`；工作密钥 `K_pack / K_qim / K_onnx` 与 `.tonepack` 密文驻留于 `mmap(MAP_PRIVATE|MAP_ANONYMOUS)` + `mlock` + `madvise(MADV_DONTDUMP)` 页；启动 `<15ms` 建完 ONNX Session 与 QIM 矩阵后立即 `clear(mAsset)`；**行业包系统提示词不在内存常驻明文**，仅在 `:18080/v1/chat/completions` 转发瞬间于栈/池化缓冲内解封单条 Prompt 写入上游 TLS 流后立即 `clear(buf)` 清零！
   - **16-bit `tenant_tag16` 声学 + 句法双模叛徒追踪**：签发期将机构唯一 `tag16` 编入 ① `600-2600Hz` QIM 子带私有微旋转角 $\theta_k(\text{tag}_{16})$ 及 51-bit `BCH(63,51)` 水印高位；② `.tonepack` 提示词同义句式指纹。甲机构内存若被提取倒卖给乙机构，乙机构任意 1 通外呼 G.711 电话录音即可被盲检锁定甲机构 `tag16` 追责。

---

## 五、四维分级录音流防拖库风控模型（复议 D 终裁 · `internal/auth/guard_stream.go`）

彻底废除“60s 请求超 20 通一刀切冻结踢线”的粗糙规则，在 `/api/v1/calls/:id/stream` 实施**零误伤人工秒挂快筛、精准绞杀慢速截头爬虫**的四维状态机：

| 风控维度 | Redis 滑窗键与计量口径 | 正常人工质检表现（零打扰放行） | 爬虫脚本异常阈值与阶梯处置动作 |
| :--- | :--- | :--- | :--- |
| **1. 单席并发流硬锁** | 内存/Redis `tone:astrm:{cid}` 环形槽（容量 `MaxStreams = 2`） | 质检员快速按上下键切单，新单自动顶替前第 2 通流密钥 | 签发第 $K$ 通临时 `AES-256-GCM` 流密钥时物理销毁第 $K-2$ 通密钥，多线程并发拖库直接 `403 stream_key_evicted` |
| **2. 解密音频物理时长桶** | `tone:adur60:{uid}` / `tone:adur1h:{uid}`（按实际下发 `64KB = 2s` 分片累加音频秒数） | 1 分钟连切 40 通 `2.5s` 空号秒挂单仅耗 `100s`；3 倍速听长单耗 `180s/min` | 滑窗上限 **`<= 300s / 60s`** 且 **`<= 3600s / 1h`**；超限触发 Step-up 挑战 |
| **3. 真秒挂豁免 vs 长单截头嗅探检测** | 关联 `calls.duration_sec` 判定完播率 `fetched_sec / duration_sec` | **`duration_sec <= 6` 的真秒挂/空号单播完 100% 豁免截头计数**，且单量权重按 **`0.15`** 折算 | **`duration_sec >= 20` 的实质通话在拉取 `< 10s`（且完播率 `< 30%`）即断流切单**，`15m` 内满 **`15` 通**立即判定「慢速截头嗅探爬虫」，弹 Step-up MFA + Wails 前台焦点校验 |
| **4. 实质独立话单配额与批次令** | `tone:acalls1h:{uid}` / `tone:acalls24h:{uid}`（仅全权重计 `duration_sec > 6` 去重 `call_id`） | 日常抽检远低于每小时 120 通实质长对话 | 默认 **`<= 120 通 / 1h`**、**`<= 300 通 / 24h`**（专项全量复盘由 `org_admin` 签发限时 `qa_batch_grant` 审计提额）；无焦点重放或连续 3 次拒验 Step-up 立即冻结会话（`429 audio_rate_frozen`）并告警 `org_admin` |

---

## 六、单层包分治 `garble` 编译矩阵与桌面生产五道门禁

1. **`GOGARBLE` 精确作用域（100% 遵守单层包铁律）**：
   - `GOGARBLE="tone/internal/auth,tone/internal/seed"` 开启 `garble -literals -seed=$(RELEASE_SEED)`（CI 由 `HMAC-SHA256(CI_KEY, GIT_TAG)` 派生确定性 16B Base64 种子，支持 `garble reverse` 离线还原现场堆栈）；
   - `tone/internal/seal` 仅做符号混淆，**严禁对 20ms DSP 内循环开启 `-literals`**；
   - 显式排除 `tone/internal/{mcp,store,audio,api}` 与 `cmd/toneapp` 导出 `Bind` 方法签名，确保 JSON Schema 反射、`pgx/v5`、CGO `onnxruntime_go` 与 `Wails v2` 前端 IPC 桥 100% 零故障。
2. **`cmd/toneapp` 生产交付五道硬门禁**：① Vite `build.sourcemap = false`（产物检出 `*.map` 直接阻断 CI）；② 物理锁死 `WKWebView` `isInspectable=false` 与 `WebView2` `AreDevToolsEnabled=FALSE` / 禁默认右键菜单；③ Apple Hardened Runtime（禁 `DYLD_*` 注入）与 Windows EV 代码签名；④ `Access Token` 仅存 Go 宿主内存（Web 存储零凭据）；⑤ `384KB`（12 秒立体声）WebAudio 环形滑窗零落盘解密播放，游标滑过、锁屏或登出立即 `.fill(0)` 擦除。
