# Vox 双模智能外呼与多智能体协同底座 — 终审技术架构规范 (Spec v3.0)

> **状态（已取代）**：本文档为早期 Spec v3.0 草案，**已被根目录 `SPEC.md` 与 `specs/00-index.md` ～ `specs/05-ui-wails.md` 正式取代**；10 个固定 MCP 工具名唯一锚定 `internal/mcp/server.go:58-72`。
> **代码库根路径**：`/Users/onames/Projects/vox`（100% 独立项目，无任何外部特定平台代码耦合）。

## 1. 两套商业交付方案全景对照与共享内核边界

`vox` 在单一代码库中共享 **85% 底层实时语音、密码学取证与确定性业务核验内核**，通过启动环境变量 `EDITION=onprem | cloud` 与两套独立部署栈（`deploy/onprem/` 与 `deploy/cloud/`）输出两套商业交付形态：

| 核心维度 | 方案一：政企 / 医院内网专享版 (`EDITION=onprem`) | 方案二：企业多租户上云 SaaS 版 (`EDITION=cloud`) |
| :--- | :--- | :--- |
| **目标客户与交付** | 公立/大型私立医院、政务 12345、金融机构机房私有化/一体机 | 全国中小企业在线购买套餐，导名单外呼或开通智能总机 |
| **租户与数据隔离** | 单租户独占（`tenant_id` 固定锁定为 `'local'`） | PostgreSQL 17 四角色 `FORCE RLS` + 100% 复合外键 + `vox_parts` 分区隔离 |
| **DS-Bot 运行形态** | 常驻 1 个白标 `ds-bot` 容器（`:3080` 工作台 + 内网 `:17830` 网关） | **标准版**：0 个 Node 容器，纯走共享 `voxd` 集群；**协同旗舰版**：每租户独立 `/29` 内网 `ds-bot` 沙盒（30m 空闲休眠，`singleflight` 零 502 唤醒） |
| **LLM 配置与算力源** | 归 `ds-bot Settings → Models` 唯一管理；`voxd` 走 `dsbot:17830/compat/openai/v1` 纯推理透传（本地 `Strata` `Qwen4-35B-A3B` 支持直连快路径） | 统一指向独立 `/v1` 模型网关；沙盒内零真密钥，由 `voxd:18080/v1` 按 `vst_` 动态令牌 + 源 IP 双因子代签组织级 `Scoped API Key` 并计量 Token |
| **账号鉴权与计费** | 院内独立账号 / 对接院内企微或 OIDC；`UnlimitedDriver` 零扣费逻辑 | 厂商中立 `BillingProvider`（内置 `EmbeddedLedgerDriver` PG17 微元账本 + 可选 `RemoteHTTPDriver` 外部控制面）：起呼预冻结、45s 续租强拆、挂断 Outbox 幂等结算 |
| **电话线路供给** | 机房现成 IP-PBX（华为/Avaya/思科）内网 SIP Trunk 或千元级 FXO/E1 物理语音网关 | **双轨并行**：① 企业自带物理网关 BYOC `TCP 5061` SIP-TLS 动态注册上云（零电信牌照风险）；② 平台对接持牌运营商 `:5060` IP 白名单 SIP 号码池 |
| **防封号频控引擎** | 启用院内午休/夜间静默时间窗保护与排班状态变更冲突锁 | 完整 `trunk` 运营商风控锁：Redis 单 Lua `{trunk:<id>}` ZSET 并发租约、归属地选线、CPS 令牌桶、E.164 24h 同被叫上限、三信号空号自动熔断冷却 |

### 1.1 单一主二进制双角色隔离（`cmd/voxd`）
严格维持 `cmd/voxd` 单一编译产物，通过 `VOX_ROLE` 实现最小特权分离：
- `VOX_ROLE=daemon`（默认，`onprem` 与 `cloud` 共用）：运行 SIP/ESL 控制、20ms 音频管道、CGO `seal` 微批推理、LLM/Speech/KB 调度、`:8080` Portal REST、`:8090/mcp`、`:18080` 沙盒出向代签及 `outbox` 投递。**严禁挂载 `/var/run/docker.sock`**。
- `VOX_ROLE=runner`（仅 `deploy/cloud/compose.yaml` 部署 1 个无任何 TCP/UDP 端口的极简 sidecar）：运行同一镜像，独占挂载 `/var/run/docker.sock`，仅监听共享卷 Unix Socket `/run/vox-runner/runner.sock`，只暴露 `Wake(tenant_id)`、`Sleep(tenant_id)`、`Status(tenant_id)` 三个强校验 RPC。创建沙盒容器时硬编码强制：`^vox-dsbot-[a-z0-9]{6,24}$` 命名校验、`CapDrop: ["ALL"]`、`no-new-privileges:true`、`ReadonlyRootfs: true`（仅 `/tmp` tmpfs 与独立命名卷 `vox_dsbot_<tid>:/data`）、`PidsLimit: 256`、`Memory: 1024m`、禁止挂载任何宿主机路径。

## 2. ISP 线路接入、双网物理断网拓扑与 SBC 边界规范

### 2.1 方案一（`EDITION=onprem`）：双网隔离 + `network_mode: host` 三 Profile 媒体矩阵
为同时满足“物理断网核心区 `internal: true`”、“避免 Docker 桥接映射 `16384-24000/udp` 派生数千 `docker-proxy` 进程”以及“跨三层 VLAN 导诊台浏览器 Web-SIP 零单通”，`deploy/onprem/` 采用以下确定性网络拓扑：

1. **双 Docker 网桥划分**：
   - `airgap_core`（`driver: bridge`, `internal: true`, 桥名 `br-voxcore`, 子网 `172.30.10.0/24`, 宿主机网关 `172.30.10.1`）：挂载 `paradedb`、`redis`、`weknora`、`docreader`、`dsbot`、`voxd (172.30.10.10)` 及可选本地推理栈 `strata`、`asrserve`、`cosyvoice`，**零默认路由、零外网转发**。
   - `lan_edge`（`driver: bridge`, `internal: false`, 子网 `172.30.20.0/24`）：仅用于承载对外 HTTPS 入口。`nginx` 双网卡同时接入 `lan_edge (172.30.20.2)` 与 `airgap_core (172.30.10.2)`，宿主机仅发布 `${HOST_LAN_IP}:443:443`。
2. **宿主机内核与防火墙预置（`deploy/onprem/install.sh`）**：
   - 写入 `net.ipv4.ip_nonlocal_bind = 1`，防止宿主机冷重启瞬间网桥微秒级延迟引发绑定失败。
   - 自动检测 `firewalld` / `ufw` / `iptables`，将 `br-voxcore`（`172.30.10.0/24 -> 172.30.10.1`）显式加入宿主机 `INPUT` 信任白名单；宿主机物理网卡仅对院内 PBX/网关开放 `UDP 5060`，对院内 PBX 与导诊台 VLAN 开放 `UDP 16384-24000` 及 `TCP 443`。
3. **FreeSWITCH (`network_mode: host`) 启动门控与三 Sofia Profile 矩阵**：
   - `freeswitch` 声明 `depends_on: { redis: { condition: service_healthy } }` 确保 `br-voxcore` Carrier 已激活，由 `wait-iface.sh` 确认 `172.30.10.1` 与 `$HOST_LAN_IP` 就绪后再拉起进程，并以 `fs_cli -H 172.30.10.1 -P 8021 -x "sofia xmlstatus profile loopback_voxd" | grep -q RUNNING` 作为容器健康检查。
   - `switch.conf.xml` 全局 RTP 端口池设为 `16384-24000`，ESL 仅监听 `172.30.10.1:8021`：
     - `lan_pstn` Profile：`sip-ip=$HOST_LAN_IP:5060`，`rtp-ip=$HOST_LAN_IP`（对接院内华为/Avaya/思科 IP-PBX 或迅时/鼎信通达 FXO/E1 语音网关）。
     - `lan_wss` Profile：`ws-binding=172.30.10.1:5066`（由 Nginx `TCP 443 /wss` 同源卸载 TLS 后反代，根除自签证书后台 `wss://` 被 Chrome 静默阻断的故障），**`rtp-ip=$HOST_LAN_IP`、`ext-rtp-ip=$HOST_LAN_IP`**，开启 `ice-lite=true`（对称锚定导诊台 STUN 请求源地址，无需跨 VLAN 解析 `.local` mDNS）并配置 `apply-candidate-acl=lan_no_docker` 剥离 `172.16.0.0/12` 容器网桥候选地址；`deploy/onprem/certs/` 提供含 `IP:$HOST_LAN_IP` SAN 的院内私有 Root CA 生成与 Windows 导诊台一键导入脚本（跨分院对称 NAT 场景可通过 `ONPREM_TURN=1` 开启宿主机内网 `coturn`）。
     - `loopback_voxd` Profile：`sip-ip=172.30.10.1:5088`，`rtp-ip=172.30.10.1`，与 `voxd (172.30.10.10:5090)` 在 `br-voxcore` 内零 NAT 直通 20ms G.711 RTP 裸流。

### 2.2 方案二（`EDITION=cloud`）：Kamailio + rtpengine + coturn 零信任公网边界

| 边界组件 | 协议与公网端口 | 开放范围与零信任安全配置契约 |
| :--- | :--- | :--- |
| `nginx` | `TCP 443` (HTTPS/WSS) | 公网开放 SaaS 控制台、控制面 SSO/Webhook；`proxy_read_timeout 3600s` 支持长连接；**硬拦截 `:8090/mcp`、`:17830` 与 `:18080`** |
| `kamailio` (运营商中继口) | `UDP/TCP 5060` (可配高位 `5080`) | **仅对上游持牌线路商 SBC 固定 IP 段开放白名单（`permissions` 模块）**，禁止 `0.0.0.0/0`；入口首行执行 `remove_hf_re("^X-Vox-")` |
| `kamailio` (企业 BYOC 口) | `TCP 5061` (SIP-TLS 1.3/1.2) | 公网开放强 TLS + 租户前缀鉴权账号（`byoc_<short_tid>_<ext>` + 32 位随机密钥）：强制校验 `$au == $fU`，通过 `vox_sys` `sys_resolve_sip_trunk($au)` 缓存注入真实 `X-Vox-Tenant-ID`；`save("location", "0x04", "sip:"+$au+"@byoc.internal")` 防跨租户覆盖；启用 `set_contact_alias()` + `handle_ruri_alias()`、`tcp_accept_aliases=no`、`handle_lost_tcp=1`、25s TCP Keepalive 与 SIP `OPTIONS` 心跳复用企业 NAT 后存量 TLS 连接；配合 `pike` + `fail2ban` 秒封爆破 IP |
| `kamailio + coturn` | `TCP 7443` (WSS)<br>`UDP 3478` & `UDP 49152-55000` | 企业客服浏览器软电话跨对称 NAT 接管急单；`turn.conf` 强制启用 `use-auth-secret` 动态限时 HMAC 凭证、`no-loopback-peers`、`no-multicast-peers` 及全段 RFC1918 + `100.64.0.0/10` + `169.254.0.0/16` + IPv6 本地地址 `denied-peer-ip`，仅 `allowed-peer-ip` 放行 `rtpengine` 内网 IP（彻底封死 TURN SSRF） |
| `rtpengine` | `UDP 20000 - 32768` | 绑定云主机弹性公网 IP（`--interface=internal/PRIV_IP!PUBLIC_EIP`），执行公私网 RTP 桥接与 WebRTC DTLS-SRTP <-> 内网 RTP 卸载，消除公网单通 |

## 3. 20ms 硬实时音频管道、0.1s 熔断、右声道证据锁与 G.711 存活水印

### 3.1 呼入/呼出统一右声道（`channel=1`）客户原声证据锁
FreeSWITCH 默认 `RECORD_STEREO=true` 会将挂载腿 `READ` 流写入左声道 `Ch0`、`WRITE` 流写入右声道 `Ch1`。为保证无论呼入还是呼出、无论是否转接人工，**右声道 `channel=1` 100% 物理锁定为零篡改客户原声**，`internal/sip` 严格执行以下 ESL 铁律：
1. **唯一录音挂载点**：严禁在 `voxd` 环回腿或人工坐席腿启动录音，必须且只能在 **外部客户物理腿（Customer Leg UUID）** 上执行 `uuid_record`。
2. **强制锁定 8 项通道变量**：
   ```text
   uuid_setvar_multi <customer_uuid> RECORD_STEREO=true;RECORD_STEREO_SWAP=true;media_bug_answer_req=true;park_after_bridge=true;hangup_after_bridge=false;recording_follow_transfer=true;RECORD_HANGUP_ON_ERROR=false;send_silence_when_idle=400;record_sample_rate=8000;inherit_codec=false
   uuid_record <customer_uuid> start /var/lib/vox/recordings/<tenant_id>/<call_id>.wav
   ```
   - `RECORD_STEREO_SWAP=true` 将客户腿上行 `READ` 原声固定映射至 **`Ch1` (`channel=1`)**，将 AI 及转人工后的坐席下行 `WRITE` 流固定映射至 **`Ch0` (`channel=0`)**。
   - `media_bug_answer_req=true` 确保收到对端真实 `200 OK` 摘机后才落盘采样，避免 `183` 早媒彩铃污染证据时间轴。
   - `park_after_bridge=true;hangup_after_bridge=false;send_silence_when_idle=400;inherit_codec=false` 确保 `uuid_bridge` 剥离 `voxd` 腿切入 48kHz Opus WebRTC 坐席腿时，客户腿不断线、不重协商采样率、静音过渡期填充确定性零帧不漂移时钟；同时监听客户腿 `CHANNEL_HANGUP` 对未完成桥接的关联 `agent_uuid` 执行 `uuid_kill` 兜底（防御 FreeSWITCH `#3253` 半挂死竞态）。

### 3.2 双阶段 `<20ms` 红线词熔断与转人工矩阵
1. **阶段一（本地媒体硬闸门 `<= 15ms`）**：`internal/speech` 在流式 Partial-ASR（`80ms` 粒度）及同音词/拼音归一化文本上运行内存热加载 Aho-Corasick 自动机；一旦命中 `guards` 红线词，不等待任何网络 RPC，在当前 `20ms` Pacer 周期立即原位清空下行 TTS 环形缓冲 `txRing.ResetHard()`，切入预热转接提示音，并发下发 ESL `uuid_break <customer_uuid> all` 与写 `outbox` 急单，确保残余 AI 语音在 `<= 20ms`（远快于 `0.1s` 红线）内彻底归零。
2. **阶段二（信令转接）**：
   - `cloud` 全场景（WebRTC 坐席 / 手机外线 / BYOC 分机）及 `onprem` Web-SIP 导诊台：**强制使用 FreeSWITCH B2BUA `uuid_bridge`**（规避公网运营商拒收 `SIP REFER` 及 WebRTC/PSTN 媒体协议异构问题，保持双轨证据录音直至人工挂机）。
   - `onprem` 院内物理 PBX 分机：默认 `uuid_bridge`；支持按路由可选开启受控 `SIP REFER`（`uuid_deflect`），若 `500ms` 内未获 `202 Accepted` 或返回 `4xx/5xx` 自动无感回退 `uuid_bridge`。

### 3.3 `Seal Envelope v2`：G.711 存活型 `BCH(63,51)` 扩频水印与 WAV 增量哈希链
针对 G.711 A-law/μ-law 非均匀对数量化在大振幅段步长高达 `64~256` LSB（会 100% 抹除脆弱时域 LSB 水印）及转人工后 `voxd` 脱离 RTP 媒体面的物理约束，`internal/seal` 采用双层取证设计：
1. **左声道（`Ch0` AI 合成音）带内扩频 QIM 水印**：
   - 以 `40ms (320 samples @ 8kHz)` 为符号帧（`RMS < -42 dBFS` 静音帧跳过），经 320 点 DCT-II 选取电话核心通带 **`600~2600 Hz`（$k \in [48, 208]$）** 伪随机正交子带对，采用**幅度自适应步长抖动量化索引调制（Adaptive-Step Dithered QIM，$\Delta(E) \ge 3.0 \times \Delta_{\text{G711\_max}}(E)$）**。
   - 码字采用窄义本原 **`BCH(63, 51, t=2)`**（生成多项式八进制 `015347`）：`51-bit` 信息位 = `48-bit 业务载荷 (tenant_tag16 || call_id_low32)` + `3-bit CRC-3`（压低自然语音假阳性 87.5%），外加 `1-bit` 同步头构成 `64 bits`（每 `2.56s` 有效语音循环嵌入一轮）。
   - 每帧嵌入后执行 **`EncodeG711 -> DecodeG711` 闭环幂等预投影自检**，未过自检当场微调增益补偿 `$+0.5\Delta$`，确保经 PSTN G.711 传输后仍高可靠提取。
2. **右声道（`Ch1` 客户原声）零篡改 + 落盘 WAV 单一真相分段 HMAC 链**：
   - 严禁修改右声道任何比特。`voxd` 直接增量 `tail` 共享录音卷上的立体声 `.wav` 文件（每 `1s` = `8000` 立体声采样 = `32,000 bytes`），直至收到 `RECORD_STOP` 封口，并将当前 1s 块的模式字节 $\text{mode}_k \in \{\texttt{0x01: AI\_SYNTH}, \texttt{0x02: AI\_SILENCE}, \texttt{0x03: HUMAN\_AGENT}\}$（由 ESL `CHANNEL_BRIDGE` 采样点偏移精确界定）签入链中：
     $$H_k = \text{HMAC-SHA256}_{K_{\text{seal}}}\bigl(H_{k-1} \parallel \text{uint32}(k) \parallel \text{mode}_k \parallel \text{PCM}_{\text{Ch0},k} \parallel \text{PCM}_{\text{Ch1},k}\bigr), \quad \text{seal\_root} = H_N$$
   - 离线验真器同时校验：① `0..EOF` 全时长哈希链等于 `calls.seal_root`（任何剪辑、右声道篡改或模式伪造即刻暴露并定位到精确 1s/100ms 块）；② `AI_SYNTH` 有声段必须检出匹配 48-bit 水印；③ `HUMAN_AGENT` 人工接管段免报水印缺失，但若检出 AI 水印则告警 `SYNTHETIC_IN_HUMAN_EPOCH`。

### 3.4 4 线程绑核微批 CGO（Silero-VAD v5）与 8k/16k/24k 多采样率管道
1. **消除 90,000 次/秒 CGO 风暴**：
   - RTP 接收协程纯 Go 零堆分配将 `20ms (160 samples @ 8kHz)` 重组为 Silero-VAD v5 要求的 **`32ms (256 samples) + 前帧尾部 32 samples = 288 float32`** 滑窗。
   - **防断句死锁的 `-50 dBFS` 能量门控**：每帧无条件滑动更新 `ctx32 = pcm256[224:256]`；仅当 `!inSpeech && quietFrames >= 10`（断句后连续静默满 `320ms` hangover，并在进入门控瞬间清零 `[2,1,128]` LSTM 状态）才跳过 ONNX；处于说话态或尾音 hangover 期内一律送检，确保 `speech_end` 100% 正常触发。
   - 全局固定启动 **4 个 `runtime.LockOSThread()` 微批 CGO Worker**（共享 `onnxruntime_go` v1.31.0 Session 锁死 `IntraOpNumThreads=1, InterOpNumThreads=1`），每 `8ms` 或凑满 `Batch=64` 执行 1 次批量 `[B, 288]` 推理，将 1800 路并发下的 CGO 频率压缩 180 倍至 `< 500 次/秒`。
2. **多采样率重采样与 VAD 门控 ASR 会话租赁**：
   - **上行**：`8kHz G.711` -> `8kHz int16`（供 VAD 与 8kHz 10s 口令声纹模型 `eres2netv2.onnx` 使用）-> 多相 FIR `2x` 升采样至 `16kHz int16` -> 仅在 VAD Speech Onset（回溯附带 `160ms` Pre-roll 环形缓冲防吞字头）时从 `AsrServe`（`ws://asrserve:17003/v1/stream`，锁死 `R2T2_CHUNK_SECONDS=0.08`）热连接池租用流，Speech Offset `280ms` 发 `end` 拿回终态文本后立即归还连接，并受 `ASR_MAX_STREAMS` 信号量保护。
   - **下行**：云端 TTS 或本地 `CosyVoice3`（`:50000/inference_zero_shot`）流式返回 `24kHz int16` -> 抗混叠 FIR `3:1` 降采样至 `8kHz int16` -> `seal` DCT-QIM 水印与 G.711 预投影 -> `sync.Pool` 20ms 帧环由单调时钟 Pacer 平滑发送；VAD 检出客户打断 `>120ms` 立即清空下行缓冲并按已播毫秒数截断 AI `utterances`。

## 4. PostgreSQL 17 15 张正交单一名词表与四角色 `FORCE RLS` 规范

### 4.1 四角色最小权限矩阵与分区表 RLS 封堵
统一基于单实例 `paradedb/paradedb:v0.25.11-pg17` 创建双逻辑数据库 `vox` 与 `weknora`。在 `vox` 库内严禁任何业务连接具备 `BYPASSRLS`：
- `vox_migrator`（`NOLOGIN NOBYPASSRLS`）：DDL 建表与迁移属主。
- `vox_app`（`LOGIN NOBYPASSRLS`）：业务请求、MCP 与 `outbox` 子事务唯一角色；授权 `public` 下 15 张表读写，**撤销对分区子表 Schema `vox_parts` 的 `USAGE` 权限**（物理封死绕过父表直查分区子表，且建分区函数同步对每个月度子表开启 `ENABLE + FORCE RLS`）。
- `vox_definer`（`NOLOGIN BYPASSRLS`）：禁止登录，仅作为下列 7 个窄口审计 `SECURITY DEFINER` 函数（强制 `SET search_path = pg_catalog, public`）的属主。
- `vox_sys`（`LOGIN NOBYPASSRLS`）：对 15 张表**零直接表权限**，仅授予 `EXECUTE` 7 个系统函数：`sys_provision_tenant`、`sys_update_tenant_kb`、`sys_resolve_sip_trunk`、`sys_resolve_inbound_did`、`sys_lease_outbox_batch`、`sys_billing_lease_op`（含 `acquire/renew/settle`）、`sys_billing_reap_expired_leases`（定时回收崩溃 `voxd` 遗留的 90s 超时孤儿预冻租约，防止租户资金永久冻结）。
- **`internal/store` 连接池铁律**：`Store` 私有化 `appPool` 与 `sysPool`；`AfterConnect` 断言 `NOT (rolsuper OR rolbypassrls)`；`AfterRelease` 执行 `RESET app.tenant_id`（失败即销毁连接）；一切业务读写必须通过 `WithTenantTx(ctx, tenantID, readOnly, fn)` 在显式事务首句绑定 `SELECT set_config('app.tenant_id', $1, true)`。

### 4.2 PG17 原生 `vox_uuidv7()` 与同月共址分区约束
由于内置 `uuidv7()` 属于 PG18+ 特性，`migrations/001_init.sql` 头部内置零扩展纯 SQL `vox_uuidv7()`（48-bit 毫秒时间戳大端序 + `ver=7` + 74-bit 密码学随机数）与时间范围裁剪辅助函数 `vox_uuidv7_bound(timestamptz)`：
- `calls` 采用 `PARTITION BY RANGE (id)`，`PRIMARY KEY (tenant_id, id)`（满足 PG17 分区键为唯一键子集的内核硬约束，按每月起止毫秒对应的 UUIDv7 边界切分子表 `vox_parts.calls_YYYY_MM`）。
- `utterances` 采用 **`PARTITION BY RANGE (call_id)`**（注意绝不按 `utterances.id` 分区！），`PRIMARY KEY (tenant_id, call_id, id)`，`UNIQUE (tenant_id, call_id, id, channel)`，`FOREIGN KEY (tenant_id, call_id) REFERENCES calls(tenant_id, id)`。由此保证同一通跨零点通话的全部语句与父表 `calls` 100% 落在同一月份分区，单通查询单分区命中，历史月份 `DROP TABLE` 归档零跨分区外键阻塞。

### 4.3 15 张单一名词表完整结构契约（100% 复合外键 + `ENABLE & FORCE RLS` + `trg_immutable_tenant`）

| 序号 | 表名 (`^[a-z]+$`) | 主键与分区策略 | 核心字段、复合外键与内核级约束契约 |
| :--- | :--- | :--- | :--- |
| 1 | `tenants` | `PRIMARY KEY (id)` | `id TEXT` (`onprem` 为 `'local'`), `name`, `edition`, `plan` (`standard\|flagship`), `status` (`active\|suspended`), `balance_micros BIGINT`, `frozen_micros BIGINT`, `credit_limit_micros BIGINT`, `monthly_used_micros BIGINT`, `monthly_cap_micros BIGINT`, `billing_ym TEXT`, `kb_space_id BIGINT UNIQUE CHECK (kb_space_id > 0)`, `kb_key_enc BYTEA`, `settings JSONB`；RLS `vox_app` 仅可读/改自身 `name, settings` |
| 2 | `trunks` | `PRIMARY KEY (tenant_id, id)` | `kind` (`pbx\|byoc\|carrier`), `host`, `port`, `transport` (`udp\|tcp\|tls`), `auth_user TEXT UNIQUE`, `secret_enc BYTEA`, `cps_limit INT`, `concurrency_limit INT`, `enabled BOOL` |
| 3 | `routes` | `PRIMARY KEY (tenant_id, id)` | 复合 FK `(tenant_id, trunk_id) -> trunks`, 可选复合 FK `(tenant_id, preset_id) -> presets`；`direction` (`inbound\|outbound`), `did_e164 TEXT`, `did_verified BOOL`, `area_codes TEXT[]`, `daily_limit INT`, `cooldown_until TIMESTAMPTZ`, `priority INT`, `enabled BOOL`；**全局唯一部分索引 `UNIQUE (did_e164) WHERE direction='inbound' AND did_verified=true AND enabled=true` 防公网呼入号被他租户抢注劫持** |
| 4 | `presets` | `PRIMARY KEY (tenant_id, id)` | 多场景语音与轮次预设（替代原单例 `speech_cfg`）：`code TEXT`, `is_default BOOL`, `asr_provider`, `asr_endpoint`, `tts_provider`, `tts_endpoint`, `tts_voice`, `tts_rate REAL`, `vad_silence_ms INT`, `barge_in_ms INT`, `hotwords TEXT[]`；`UNIQUE (tenant_id, code)` |
| 5 | `entries` | `PRIMARY KEY (tenant_id, id)` | 复合 FK `(tenant_id, preset_id) -> presets`, `(tenant_id, voice_id) -> voices`；`name`, `phone_e164 TEXT`, `timezone TEXT`, `region TEXT`, `tags TEXT[]`, `opt_out BOOL`, `gate_mode` (`open\|voiceprint`), `meta JSONB`；配 `pg_trgm` + `btree_gin` `(tenant_id, name)` 与 `UNIQUE (tenant_id, phone_e164)` |
| 6 | `resources` | `PRIMARY KEY (tenant_id, id)` | 通用业务/排班资源实体：`kind TEXT`, `code TEXT`, `name TEXT`, `source_rank INT NOT NULL DEFAULT 0`（高优源锁，低 `source_rank` 同步更新自动拒绝除非锁过期）, `lock_until TIMESTAMPTZ`, `attrs JSONB`；`UNIQUE (tenant_id, kind, code)` |
| 7 | `schedules` | `PRIMARY KEY (tenant_id, id)` | 复合 FK `(tenant_id, resource_id) -> resources`, 自引用复合 FK `(tenant_id, parent_id) -> schedules`, 可选复合 FK `(tenant_id, entry_id) -> entries`；`slot_start TIMESTAMPTZ`, `slot_end TIMESTAMPTZ`, `capacity INT`, `booked INT CHECK (booked >= 0 AND booked <= capacity)`, `status` (`active\|halted\|cancelled\|done`), `quiet_windows JSONB`, `transitions JSONB`, `version INT` |
| 8 | `guards` | `PRIMARY KEY (tenant_id, id)` | `code TEXT`, `phase` (`partial_asr\|final_asr\|llm_out`), `phrases TEXT[]`, `aliases TEXT[]`（同音词/拼音）, `severity` (`warn\|transfer\|abort`), `transfer_mode` (`bridge\|refer_fallback`), `transfer_target TEXT`, `actions JSONB`, `active BOOL` |
| 9 | `schemas` | `PRIMARY KEY (tenant_id, id)` | `code TEXT`, `version INT`, `json_schema JSONB NOT NULL`, `require_right_evidence BOOL NOT NULL DEFAULT true`, `prompt_guide TEXT`, `active BOOL`；`UNIQUE (tenant_id, code, version)` |
| 10 | `records` | `PRIMARY KEY (tenant_id, id)` | 复合 FK `(tenant_id, call_id) -> calls`, `(tenant_id, entry_id) -> entries`, `(tenant_id, schema_id) -> schemas`；`status` (`draft\|confirmed\|verified`), `payload JSONB NOT NULL`, `evidence_ids UUID[] NOT NULL`, `evidence_spans JSONB NOT NULL`（`{field, utterance_id, channel:1, start_ms, end_ms, pcm_sha256}`）；**挂载 `BEFORE INSERT OR UPDATE` 触发器 `verify_right_channel_evidence()` 内核强校验全部 `evidence_ids` 属于同 `tenant_id` + 同 `call_id` + `channel=1`** |
| 11 | `briefs` | `PRIMARY KEY (tenant_id, id)` | 复合 FK `(tenant_id, entry_id) -> entries`, 可选复合 FK `(tenant_id, call_id) -> calls`；`kind` (`precall\|postcall`), `goal TEXT`, `facts JSONB` (`<=1200 runes` 供实时通话零延迟内存读取), `summary TEXT`, `risk_level TEXT`, `follow_at TIMESTAMPTZ`, `expires_at TIMESTAMPTZ` |
| 12 | `voices` | `PRIMARY KEY (tenant_id, id)` | 10s 动态口令双端声纹与零样本克隆音色：`code TEXT`, `role` (`tts_clone\|verify_subject`), `passphrase TEXT`, `embedding BYTEA` (`eres2netv2` 特征向量), `cosine_threshold REAL DEFAULT 0.78`, `prompt_wav TEXT`, `verified_at TIMESTAMPTZ` |
| 13 | `calls` | `PRIMARY KEY (tenant_id, id)`<br>`PARTITION BY RANGE (id)` | `id UUID DEFAULT vox_uuidv7()`；复合 FK `(tenant_id, trunk_id) -> trunks`, `(tenant_id, route_id) -> routes`, `(tenant_id, entry_id) -> entries`, `(tenant_id, preset_id) -> presets`；`caller_e164`, `callee_e164`, `direction`, `status`, `gate_state` (`open\|locked\|verified`), `protected_meta JSONB`（未 `verified` 前对 LLM/MCP 物理屏蔽）, `lease_id TEXT`, `reserved_micros BIGINT`, `cost_micros BIGINT`, `started_at`, `answered_at`, `ended_at`, `bill_sec INT`, `stereo_wav TEXT`, `seal_bits BIGINT`, `seal_root BYTEA`, `seal_manifest JSONB`, `hangup_cause TEXT` |
| 14 | `utterances` | `PRIMARY KEY (tenant_id, call_id, id)`<br>`PARTITION BY RANGE (call_id)` | `id UUID DEFAULT vox_uuidv7()`；复合 FK `(tenant_id, call_id) -> calls(tenant_id, id)`；`seq INT`, `channel SMALLINT NOT NULL CHECK (channel IN (0, 1))` (`0`=左声道 AI/坐席, `1`=右声道真实客户), `speaker` (`ai\|customer\|human_agent`), `CHECK ((channel = 1 AND speaker = 'customer') OR (channel = 0 AND speaker IN ('ai', 'human_agent')))`, `start_ms INT`, `end_ms INT`, `text TEXT`, `interrupted BOOL`, `confidence REAL` |
| 15 | `outbox` | `PRIMARY KEY (tenant_id, id)` | `topic TEXT` (`call.post\|billing.settle\|schedule.fanout\|guard.alert\|bot.task`), `idempotency_key TEXT`, `payload JSONB`, `status` (`pending\|leased\|retry\|done\|dead`), `leased_by TEXT`, `lease_until TIMESTAMPTZ`, `attempts INT`, `next_at TIMESTAMPTZ`, `last_err TEXT`；`UNIQUE (tenant_id, idempotency_key)` + 部分索引 ` idx_outbox_ready ON outbox (next_at) WHERE status IN ('pending', 'retry')` 防死信毒丸阻塞轮询 |

## 5. 预冻结计费控制面与多副本 Redis Lua 选线防封控引擎

### 5.1 零透支预冻结租约协议（`internal/tenant`）
1. **全链路 `int64 micros` 微元运算**（`1 CNY = 1,000,000 micros`）。
2. **三步生命周期**：
   - `AcquireLease(call_id, reserve_micros, ttl=90s)`：起呼前对租户账本加行锁（或调远程控制面 `POST /v1/billing/leases/acquire`），原子校验 `status == 'active'`、`(balance_micros + credit_limit_micros - frozen_micros) >= reserve_micros` 且未超 `monthly_cap_micros`，扣增 `frozen_micros` 并写入租约记录。账户仅剩 1 元并发发起 500 路外呼时，仅前 2 路获批，第 3~500 路毫秒级返回 `402 Insufficient Funds`。
   - `RenewLease(lease_id, delta_micros, ttl=90s)`：接通后每 `45s` 续租下一分钟额度并拉取最新 `tenant.status`。若返回 `TENANT_SUSPENDED`（涉诈紧急封停）立即零播报下发 `uuid_kill` + `rtpengine delete` 强拆；若返回 `INSUFFICIENT_FUNDS` 播报 3 秒余额不足提示音后强拆。
   - `SettleLease(call_id, lease_id, actual_telecom_micros, actual_ai_micros)`：收到 `BYE` 后在**更新 `calls` 的同一 PG 事务内**插入 `outbox(topic='billing.settle', idempotency_key='settle:'||call_id)`，按实耗解冻并多退少补；后台每 `30s` 执行 `sys_billing_reap_expired_leases()` 自动回收任何因 `voxd` 节点断电崩溃超过 `90s` 未续租的孤儿冻结额度。

### 5.2 Redis 单 Lua 原子选线与防封号引擎（`internal/trunk`）
为防止多副本 `voxd` 并发击穿 CPS 或崩溃泄漏线路槽位，选线全部封装在 **1 个基于 `{trunk:<trunk_id>}` Hash-Tag 的原子 Redis Lua 脚本**内完成（Redis 重启冷启动时从 PG `calls WHERE status IN ('dialing','active')` 自动回源重建活跃 ZSET）：
1. **前置校验**：严格剥离 `+86/0086/86/前导0` 归一化为 E.164；按被叫归属地 IANA 时区校验静默时间窗（原生支持跨零点窗口如 `22:00-08:00` 及午休 `12:30-14:00`）；校验同租户同被叫 `24h` 呼叫次数未达上限。
2. **单 Lua 原子动作**：① `ZREMRANGEBYSCORE {trunk:id}:leases -inf now_ms` 清理过期崩溃槽位；② 校验 `ZCARD < concurrency_limit`；③ 校验毫秒级滑动令牌桶 `{trunk:id}:cps` 余量 `>= 1`；④ 按归属地优先 + 最久未使用轮询挑选未处于 `cooldown_until` 且未超 `daily_limit` 的 `route` 主叫号码；⑤ `ZADD {trunk:id}:leases (now_ms + 90000) call_id` 并扣减 CPS 令牌（通话中随 45s 计费心跳同步续期，挂断时 `ZREM` 立即释放）。
3. **三信号空号自动熔断**：实时滑动统计每个主叫 `route` 最近 20 通外呼的 ① `SIP 404/480/604` 比例、② `183 Session Progress` 前 `1.5s` 早媒空号/停机音频指纹命中率、③ `200 OK` 后 `<=1.5s` 极短挂断率；超阈值立即更新 `routes.cooldown_until` 自动隔离冷却并告警。

## 6. AI 编排底座、零信任每租户沙盒、WeKnora 快路径与 10 工具 MCP

### 6.1 `ds-bot` 极简白标补丁与双模式 LLM 路由
1. **极简可审计 `deploy/dsbot.patch`（`<= 400` 行）**：`ds-bot/` 子目录保持上游 `v0.4.12` (`f45bf59`) 100% 干净只读态；`dsbot.patch` 严禁包含 `6.9MB client.js` 构建产物，仅修改 `src/` 与 `cordis.patch.yml`（默认写死 `telemetry: false`、`branding.js` 白标替换、以及 `VOX_MANAGED_MODELS=1` 时隐藏/锁死 `Settings → Models` 写接口返回 `403`），在 `deploy/dsbot.Dockerfile` 多阶段构建期执行 `git apply` + `npm run build` 生成白标 `client.js`，并离线预装 `@deepseek-ai/dsh@0.2.2-rc.5`、`@wxg-prc-cpg/dsh-weknora`、`dsh-model-failover` 至 `/opt/dsh-template`（运行期锁定 `NPM_CONFIG_OFFLINE=true`、`DS_BOT_TELEMETRY_DISABLED=1`）。
2. **`EDITION=onprem` 非破坏性深合并与双路推理（`internal/llm/dsh.go`）**：
   - `deploy/dsbot_entry.sh` 在 `dsh` 获取 `/data/state.lock` 前（并自动清理容器重启遗留的无进程陈旧 `state.lock`），对 `/data` 配置执行**非破坏性 JSON 深合并**——100% 保留管理员在 Web UI 配好的模型与 OAuth 凭据，仅幂等注入内网网关 `api: { enabled: true, host: "0.0.0.0", port: 17830, openaiCompat: true, token: DSBOT_API_TOKEN }`（`compose.yaml` 严禁将 `17830` 映射至宿主机）。
   - `voxd` 默认请求 `http://dsbot:17830/compat/openai/v1/chat/completions`（强制标记纯模型流式推理，不触发 Chief 工具循环防递归外呼）；若启用 `compose.local.yaml` 并配置 `STRATA_DIRECT_URL=http://strata:8080/v1`，实时语音直连本地 `Qwen4-35B-A3B` 快路径。
3. **`EDITION=cloud` 每租户 `/29` 零信任沙盒与 `singleflight` 零 502 唤醒**：
   - **L2/L3 东西向彻底隔离**：`runner` 在 `Wake(tenant_id)` 时动态创建独立内部网络 `vox_sbx_<short_tid>`（`Internal: true`, `/29` 子网，仅挂该租户 `ds-bot` 容器与 `voxd`），`Sleep` 时销毁容器与该网络，杜绝租户沙盒间横向扫描；`weknora` 物理隔离在 `vox_core_net` 之外，绝不接入任何沙盒网。
   - **动态双因子令牌与双端口收敛**：每次 `Wake` 生成 256-bit 随机令牌 `vst_<tid>_<nonce>`（仅存 SHA-256 摘要与分配的容器 IP）。沙盒网方向 `voxd` 仅放行 `:18080`（`/v1/*` 内存态置换租户组织级 `Scoped API Key` 代签计量 + `/weknora/*` 强制锁死 `tenants.kb_space_id` 只读检索反代）与 `:8090/mcp`，`:8080` 管理口首层中间件无条件 `403` 拒绝一切沙盒 CIDR 请求；`:18080` 与 `:8090` 均强制校验 **`SHA256(token) 匹配 && RemoteAddr == 注册容器 IP`**。
   - **零 502 唤醒与两阶段通话解耦**：实时通话 100% 在 `voxd` 内闭环（零 `ds-bot` 依赖）；浏览器或 `outbox` 访问休眠沙盒时，`voxd` 反代层经 `singleflight` 合并唤醒，API/WS/Outbox 连接内存挂起探活（`80ms` 轮询，上限 `12s`）后无缝透传，HTML 首屏超 `350ms` 即返 `200 OK` 轻量 SSE 唤醒页自动切入；仅当 `active_ws == 0 && leased_outbox == 0` 持续满 `30m` 才发 `SIGTERM`（15s 优雅排空）。

### 6.2 WeKnora `60ms` 通话快路径（`internal/kb`）
- 实时通话循环**绝对禁用 `weknora_ask`**（服务端 ReAct 耗时数秒至 300s），仅调 `POST /api/v1/knowledge-search?resource_urls=handle`，携带空间级密钥或 `X-Tenant-ID: <tenants.kb_space_id>`，施加 `60ms` 硬超时、`top_k: 3`、`score_threshold: 0.45`、`900 runes` 截断及 `LRU + Redis (300s)` 租户隔离缓存；超时立即 Fail-Open 降级，确保端到端首字语音响应稳态 `< 600ms`。

### 6.3 `:8090/mcp` 10 个无状态安全工具终版契约（`internal/mcp`）
锁定 Go 1.25 兼容版本的 `github.com/modelcontextprotocol/go-sdk/mcp`，强制 `&mcp.StreamableHTTPOptions{Stateless: true}`（根除连接断开协程泄漏），**全部 10 个工具 Input Struct 物理剔除 `tenant_id` 字段**并启用 JSON `DisallowUnknownFields`：

| 序号 | 工具名 | 核心入参（均禁含 `tenant_id`） | 确定性行为与安全门禁 |
| :--- | :--- | :--- | :--- |
| 1 | `entry_find` | `query`, `phone`, `tags[]`, `opt_out?`, `limit` | RLS 租户内检索名录（支持 `pg_trgm` 模糊匹配） |
| 2 | `entry_save` | `entry_id?`, `name`, `phone`, `tags[]`, `meta`, `opt_out?` | E.164 归一化幂等 Upsert `entries` |
| 3 | `call_dial` | `entry_id`, `purpose`, `schema_code?`, `schedule_id?`, `preset_code?`, `idempotency_key` | 硬串联静默窗、`opt_out`、24h 频控、单轮回拨配额与 `AcquireLease` 余额预冻 -> 写 `calls` + `outbox` |
| 4 | `call_get` | `call_id?`, `entry_id?`, `status?`, `include_utterances?` | 未过声纹门锁屏蔽 `protected_meta`；客户转写强制包裹 `<untrusted_transcript>` 防提示词注入 |
| 5 | `record_find` | `entry_id?`, `call_id?`, `schema_code?`, `include_schemas?` | 查询结构化归档记录，支持一次性返回当前激活的 `schemas` 定义目录 |
| 6 | `record_save` | `call_id`, `entry_id`, `schema_code`, `payload`, `evidence_ids[]`, `evidence_spans` | 强校验 `schemas` JSON Schema + PG 触发器强校验 `channel=1` 右声道原声证据锁 |
| 7 | `brief_save` | `entry_id`, `call_id?`, `kind`, `goal`, `facts[]`, `summary?`, `risk_level?`, `escalate?` | 写入 `<=1200 runes` 通前简报或通后纪要；`escalate=true` 同事务写 `outbox` 告警 |
| 8 | `schedule_set` | `op` (`query\|book\|release\|halt\|resume`), `resource_code?`, `schedule_id?`, `entry_id?`, `date_range?`, `source_rank?`, `reason?` | 联查余号、行锁订退号、`source_rank` 冲突校验；**`halt` 时原子更新状态并写 `outbox` 扇出子预约通知，`resume` 自动撤回未拨 `pending` 任务** |
| 9 | `guard_check` | `entry_id?`, `phone?`, `text_draft?`, `intent?` | 纯只读预检静默期、24h 频控、退订状态与红线词命中诊断 |
| 10 | `kb_search` | `query`, `top_k?` (`<=8`), `score_threshold?` | 绑定当前租户 `tenants.kb_space_id` 检索 WeKnora 知识切片（1500ms 超时） |

## 7. 行业包原语映射、高密度自适应门户与离线部署门禁

### 7.1 `packs/hospital` 三大深水区业务零硬编码映射
1. **慢病/出院随访（`followup.md`）**：加载老年友好 `presets`（`0.88x` 语速 + `900ms` 停顿容忍 + 医学热词）-> 通中流式对话 + `60ms` WeKnora 宣教知识检索 -> 挂断后异步按 `schemas` 提取结构化指标并强制绑定右声道 `channel=1` 客户亲口确认的 `[start_ms, end_ms]` 证据跨度落库 `records`。
2. **专家临时停诊自动改期通知（`pack.yaml` transitions）**：HIS 同步或 Chief 调用 `schedule_set(op="halt", source_rank=100)` -> 高 `source_rank` 锁定排班资源防止低优覆盖，同事务向 `outbox` 扇出子预约改期外呼（若 3 分钟内复诊 `op="resume"` 自动批量撤回尚未起呼任务）。
3. **危急值通报与胸痛/自杀倾向 `0.1s` 急转（`alert.md`）**：起呼置 `calls.gate_state='locked'`（物理隐藏 `protected_meta` 检验数值）-> 接通后引导目标朗读 10s 动态口令，经 `voices` 文本匹配 + 8kHz `eres2netv2` 声纹余弦相似度双达标后解锁播报；全程 Partial-ASR 受 `guards` Aho-Corasick 监控，一旦出现胸痛/轻生等红线词，`<20ms` 切断 TTS 并 `uuid_bridge` 直通导诊台 Web-SIP 软电话。

### 7.2 高密度自适应门户（`web/`，100% 本地静态资源零外部 CDN）
由 `/api/v1/meta` 下发 `edition` 驱动单套前端代码渲染 **On-Prem 5 标签 / Cloud 7 标签**（术语由激活的 `pack.yaml` 词典注入）：
1. **总控与双轨取证台**：内置 Web-SIP 软电话接管条；WebAudio 左右声道独立波形（支持单轨独奏、`guards` 命中锚点）+ **点击 `records` 任意字段直接跳转高亮播放右声道 `[start_ms, end_ms]` 客户原声**。
2. **名录与排班锁**：`entries` 声纹门锁管理、`resources/schedules` 的 `source_rank` 持锁透视抽屉、状态变更扇出影响面预览与一键撤回、静默窗日历。
3. **表单与简报**：JSON Schema 可视化编排、右声道证据覆盖率审计、`briefs` 通前上下文与通后风险分级跟进。
4. **音色、红线与离线验真**：`presets` 浏览器实时试拨沙盒、10s 口令声纹注册与 SNR 仪、`guards` 同音词延迟测试、**`.wav + .seal.json` 拖拽式离线验真器（定位 `100ms/1s` 级剪辑篡改与 `BCH(63,51)` 水印核验）**。
5. **知识与协同工作台**：WeKnora 混合检索召回分调试台、内嵌白标 `ds-bot` 多智能体协同视图。
6. **线路与号池治理（`cloud` 专属 / `onprem` 简化为内网网关连通诊断）**：**4 步 BYOC `:5061` SIP-TLS 接入向导**（证书链 -> Kamailio `OPTIONS` RTT -> `rtpengine` SRTP 环回 -> 信令阶梯诊断）+ **防封号号池健康矩阵**（CPS 仪表、24h 频控拦截、三信号空号熔断冷却池一键恢复、归属地命中率）。
7. **用量、预算与沙盒（`cloud` 专属）**：微元账本实时余额/预冻结监控、月度预算软告警与硬熔断、单通 CDR + 算力账单明细、旗舰版 `ds-bot` 沙盒状态与唤醒耗时监控。

### 7.3 真离线部署栈硬约束与 `scripts/lint.sh` 六道门禁
- `deploy/onprem/compose.local.yaml`：`strata` 锁死 `memlock: -1`、`shm_size: 2g`、`stop_grace_period: 2m`、禁止设 `mem_limit` 并挂载只读 `MODEL_PATH`；`asrserve` 与 `cosyvoice` 锁死 `HF_HUB_OFFLINE=1`、`MODELSCOPE_OFFLINE=1`、`TRANSFORMERS_OFFLINE=1` 与纯本地模型目录路径；启动预检强制校验 `octet_length(SYSTEM_AES_KEY) == 32`。
- `deploy/onprem/compose.airgap.yaml`：全局强制 `pull_policy: never`、零 `build:` 字段，配合 `scripts/pack_airgap.sh` 离线镜像与 `SHA256SUMS` 归档包实现拔网线一键交付。
- `scripts/lint.sh` 集成 `G1-NAMING`（后缀剥离后 1-2 词 + 12 包 + 15 单字表 + 10 工具 + 坏味道 AST 拦截）、`G2-SINGLE-BIN`（单 `cmd/voxd` + `docker.sock` 仅限无端口 `runner`）、`G3-RLS-TENANT`（15 表 `ENABLE+FORCE RLS` + 复合外键 + MCP 零 `tenant_id` 入参）、`G4-SANDBOX-NET`（`weknora` 隔离出沙盒网、`:17830` 零宿主机暴露、`turn.conf` 私网封禁）、`G5-OFFLINE-DSBOT`（`ds-bot` `f45bf59` 干净度、`dsbot.patch <= 400` 行禁含 `client.js`、离线环境变量与 `web/` 零外部 URL）、`G6-INDEPENDENCE`（零外部特定平台耦合、零假桩 `TODO/FIXME`、`go vet` 与 `go test -race`）。
