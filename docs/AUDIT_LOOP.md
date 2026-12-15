# Vox 多智能体架构审计、重构与二轮复审闭环台账 (Audit & Optimization Loop)

> **审计对象**：`/Users/onames/Projects/vox`（独立双模智能外呼与多智能体协同底座，`EDITION=onprem | cloud`）
> **闭环路径**：`上游真实源码拉取实证 -> Draft v1 基线 -> Round 1 四域独立审计 (4/4 VETO) -> Spec v2 全面重构 -> Round 2 跨领域二阶回归复审 (2/2 APPROVE WITH MINOR FIXES) -> Final Spec v3.0 冻结落盘`

## 1. 上游开源仓库实证基线（已拉取至本地）

为彻底杜绝凭空捏造第三方接口字段与容器拓扑，审计启动前已在仓库内构建只读上游源码实证基线：

| 本地路径 | 上游仓库 | 锁定版本 / Commit | 实测提取的关键物理约束（直接推翻了初版假设） |
| :--- | :--- | :--- | :--- |
| `ds-bot/` | `Fei-Craft/DS-Bot` | `v0.4.12` (`prod` `f45bf59`) | 焊死 `@deepseek-ai/dsh@0.2.2-rc.5`；`api/index.js` `:17830` 默认 `enabled: false` 且绑 `127.0.0.1`；`engine-settings.js` 凭据存于加密 `credentials` 服务及 OAuth 会话而非明文 YAML；`client.js` 为 `6.9MB` 编译产物；`home-lock.js` 排他锁 `/data/state.lock` |
| `.cache/repos/weknora` | `Tencent/WeKnora` | `e094815` (`v0.9.1+`) | 并非单容器：强依赖 `paradedb/paradedb:v0.25.11-pg17`、`redis:7.0-alpine`、`weknora-docreader (:50051)` 与 `docreader-auth-init` 共享卷，且 `SYSTEM_AES_KEY` 必须精确 32 字节；空间 ID 为正整数（`X-Tenant-ID: <int>`）；内置 `@wxg-prc-cpg/dsh-weknora` 插件 |
| `.cache/repos/dsh-model-failover` | `Letter2025/dsh-model-failover` | `HEAD` (shallow) | 基于 `agent/request` 与 `agent/request-error` 双瀑布流实现模型与平台两级熔断故障转移 |
| `.cache/repos/mcp-go-sdk` | `modelcontextprotocol/go-sdk` | `60f099d` | `main` 主干要求 `go 1.26.0`（需在 `go.mod` 锁定兼容 `Go 1.25.6` 的稳定 tag）；`Stateless: false` 在连接非正常断开时存在已知 goroutine 泄漏（`#499`），必须启用 `Stateless: true` |
| `.cache/repos/onnxruntime-go` | `yalue/onnxruntime_go` | `7599380` | 适配 ONNX Runtime C API `v1.31.0`，需通过 `SetSharedLibraryPath` 显式绑定并锁死 `IntraOpNumThreads=1` |
| `.cache/repos/strata` | `Niko1221/Strata` | `HEAD` (`0.2.20+`) | 跑 `Qwen4-35B-A3B` 监听 `:8080/v1`，强制要求 `ulimits.memlock=-1`、`shm_size: 2g`、`stop_grace_period: 2m` 且严禁设 Docker `mem_limit`，离线须挂载只读 `MODEL_PATH` |
| `.cache/repos/asrserve` & `qwen3-asr` | `Quantatirsk/qwen3-asr` (`AsrServe`) & `QwenLM/Qwen3-ASR` | `v1.0.5` | 已移除旧 `/stream/v1/asr*`，现监听 `ws://:17003/v1/stream` 接收 **16kHz 单声道 int16 PCM**；默认 `R2T2_CHUNK_SECONDS=0.64`（须调至 `0.08`），默认 GPU 仅 4 并发流；离线须设 `HF_HUB_OFFLINE=1` 防拉取 `ct-punc` 挂死 |
| `.cache/repos/cosyvoice` | `QwenAudio/CosyVoice` | `Fun-CosyVoice3-0.5B-2512` | FastAPI 监听 `:50000` (`/inference_zero_shot`)，流式返回 **24kHz int16 PCM**（直接喂入 8kHz RTP 会产生 3 倍慢放失真，必须 3:1 抗混叠降采样）；离线禁止传 `iic/...` ModelScope ID |

## 2. 第一轮四域独立审计（Round 1：`4/4 VETO`）与 Spec v2 重构映射

第一轮派发 4 位独立首席审计官并发审查 Draft v1，全票否决（`4/4 VETO`），共捕获 **23 项 P0 致命缺陷** 与 **19 项 P1 隐患**：

### 2.1 电信信令与 20ms 实时音频内核域（Auditor 1：6 项 P0 + 5 项 P1）

| 编号 | 检出的致命工程缺陷 | Spec v2 / v3 根因级修复契约 |
| :--- | :--- | :--- |
| `T-P0-1` | 医院跨 VLAN 导诊台 Web-SIP 自签证书后台 `:7443` `wss://` 被 Chrome 静默阻断、`.local` mDNS 组播不过三层交换机、容器网桥 IP 污染 SDP ICE 候选导致 100% 单通 | Nginx `TCP 443 /wss` 同源卸载 TLS 反代内部 `:5066`；交付含机房 `IP SAN` 私有 Root CA 授信脚本；FreeSWITCH 开启 `ice-lite=true` 对称锚定 STUN 源地址并配置 `lan_no_docker` 候选清洗 |
| `T-P0-2` | 云端 BYOC 物理网关在企业 NAT 后注册 `:5061` SIP-TLS 60s 后回呼报 `477 Send Failed`，且攻击者可伪造 `X-Vox-Tenant-ID` 跨租户盗打 | `kamailio.cfg` 首行无条件 `remove_hf_re("^X-Vox-")`；强制 `$au == $fU` 并绑定租户前缀 AoR；开启 `set_contact_alias()/handle_ruri_alias()`、`handle_lost_tcp=1` 与 25s TCP + `OPTIONS` 双保活复用存量 TLS Socket |
| `T-P0-3` | 公网运营商 SBC 99% 拒收 `SIP REFER`（`403/501`），且 PSTN RTP 无法 `REFER` 直连浏览器 WebRTC SRTP，转接耗时远超 `0.1s` | 拆为双阶段：阶段一 `<=15ms` Go 本地 `txRing.ResetHard()` + `uuid_break` 硬切断 AI 残余音；阶段二 `cloud` 全场景与 `onprem` Web-SIP 强制走 B2BUA `uuid_bridge`（`onprem` 分机可选 500ms 受控 `REFER` 超时自动回退 `uuid_bridge`） |
| `T-P0-4` | FreeSWITCH `RECORD_STEREO=true` 默认将挂载腿 `READ` 录进左声道 `Ch0`，且呼入/呼出挂载腿不同会导致左右声道颠倒，污染右声道 `channel=1` 证据锁 | 唯一挂载在外部客户物理腿（Customer Leg UUID），强制注入 `RECORD_STEREO=true;RECORD_STEREO_SWAP=true;media_bug_answer_req=true`，将客户真实上行原声 100% 焊死在右声道 `Ch1` (`channel=1`) |
| `T-P0-5` | G.711 对数量化步长在大振幅区达 `64~256` LSB，瞬间抹平 8kHz `int16` 低比特脆弱水印（误码率退化至 50%） | 左声道改用 `600~2600 Hz` DCT-II 自适应步长抖动 QIM（$\Delta \ge 3\Delta_{\text{G711}}$）+ `BCH(63,51,t=2)` + G.711 闭环预投影；右声道零篡改，改走双轨 1s 增量 HMAC-SHA256 哈希链 |
| `T-P0-6` | 1800 路并发每 20ms 独立调 CGO（90,000 次/秒 `cgocall`）引发 OS 线程雪崩爆音；Silero-VAD v5 要求 `256+32=288` 张量与 20ms `160` 采样冲突；`asrserve` 默认 4 并发阻塞 | 纯 Go 重组 `32ms (256)+32` 滑窗 + `-50 dBFS` 静音门控 + 4 个 `LockOSThread` 微批 CGO Worker（`Batch<=64`, `8ms`，CGO 降至 `<500 次/秒`）；`asrserve` 锁死 `R2T2_CHUNK_SECONDS=0.08` 并按 VAD 发言期动态租赁连接 |

### 2.2 多租户安全、PG17 RLS 与计费风控域（Auditor 2：5 项 P0 + 5 项 P1）

| 编号 | 检出的致命安全与资损缺陷 | Spec v2 / v3 根因级修复契约 |
| :--- | :--- | :--- |
| `S-P0-1` | 全表盲套 RLS 导致开户、Kamailio 呼前反查中继与 `outbox` 全局轮询返回空集自锁死；且 PG17 分区子表默认不继承父表 RLS，直查子表可全量越权 | 建立四角色矩阵（`vox_migrator`、`vox_definer`、`vox_app NOBYPASSRLS`、`vox_sys` 零表权限仅调 7 个 `SECURITY DEFINER` 窄口函数）；分区子表移入 `vox_parts` 并撤销 `vox_app` 的 `USAGE` 权限 + 子表同步开启 `ENABLE & FORCE RLS` |
| `S-P0-2` | `pgxpool` 非事务 `set_config(..., true)` 瞬间失效，而 `false` 在 panic 归还连接后造成严重的跨租户会话串读（Session Bleed） | `internal/store` 彻底私有化连接池，`AfterConnect` 断言无 `BYPASSRLS/SUPERUSER`，`AfterRelease` 强制 `RESET app.tenant_id`（失败销毁连接），所有读写强制走 `WithTenantTx` 显式事务 |
| `S-P0-3` | 单列外键 `REFERENCES calls(id)` 在内核绕过 RLS 产生跨租户挂载与 UUID 探测侧信道；公网呼入 DID 可被他租户抢注劫持；JSONB 证据锁可填入 `channel=0` AI 声音伪造客户确认 | 全库 100% 强制 `(tenant_id, <ref>_id)` 复合外键；公网已核验呼入 DID 建全局唯一部分索引；挂载内核触发器 `verify_right_channel_evidence()` 强校验全部证据语句属于同租户、同通话且 `channel=1` |
| `S-P0-4` | 只读 `precheck` 存在 TOCTOU 并发余额击穿（1 元余额并发 500 路全部打通透支平台），且长通话中途封停/欠费无法强拆，独立部署缺乏内置账本 | 全链路 `int64 micros` 微元；落地 `AcquireLease` 起呼预冻结 -> `45s` `RenewLease` 心跳续租（封停/欠费立即下发 `SIP BYE` 强拆）-> 挂断同事务 `outbox` 幂等 `SettleLease`；提供 `Unlimited` / `EmbeddedLedger` / `RemoteHTTP` 三驱动 |
| `S-P0-5` | `INCR/DECR` 并发计数在单个 `voxd` 崩溃后永久泄漏死锁线路槽位；未归一化号码前缀可绕过 24h 频控 | 单 Redis Lua 脚本维护 `{trunk:<id>}` ZSET 带 TTL 并发租约（每次选线先 `ZREMRANGEBYSCORE` 清理过期槽位）+ CPS 滑动令牌桶 + 严格 E.164 归一化 + 被叫归属地时区跨零点静默窗 |

### 2.3 AI 编排、DS-Bot 沙盒与知识库域（Auditor 3：5 项 P0 + 5 项 P1）

| 编号 | 检出的致命架构与源码冲突缺陷 | Spec v2 / v3 根因级修复契约 |
| :--- | :--- | :--- |
| `A-P0-1` | `onprem` 下 `dsh.go` 用 `fsnotify` 裸读 `$DSH_HOME` 读不到加密凭据与 OAuth 动态刷新令牌，而 `:17830` 默认关闭且仅绑 `127.0.0.1` | 废除 Go 侧逆向解析 `$DSH_HOME`；`dsbot_entry.sh` 在获锁前非破坏性深合并开启内网 `:17830` `openaiCompat: true`，`dsh.go` 走 `:17830` 纯模型流式透传（本地 `Strata` 支持直连快路径） |
| `A-P0-2` | `cloud` 旗舰版 `ds-bot:3080` 容器内落盘真实模型网关地址与密钥，租户可通过 `Settings → Models` 或容器 Shell 窃取密钥盗刷并篡改合规模型源 | 沙盒内零真密钥（仅配 `http://voxd:18080/v1` 与每次唤醒动态生成的 `vst_` 令牌），`VOX_MANAGED_MODELS=1` 锁死前端与后端模型写接口返回 `403`；由 `voxd:18080` 在内存态代签并实时计量 Token |
| `A-P0-3` | `voxd` 直挂 `docker.sock` 等同宿主机 `root` 逃逸；`ds-bot` 冷启动 2~6s 导致 Nginx 直连报 `502` 且拖垮实时通话 | 同二进制拆 `VOX_ROLE=runner` 无端口 sidecar 隔离 `docker.sock`；实时通话 100% 在 `voxd` 闭环零 `ds-bot` 依赖；访问休眠沙盒经 `voxd` `singleflight` 内存挂起探活实现零 `502` 唤醒 |
| `A-P0-4` | `mcp-go-sdk` `main` 要求 `go 1.26` 阻断编译、有状态模式泄漏协程；MCP 工具若含 `tenant_id` 参数可被语音提示词注入跨租户偷名录与盗打 | `go.mod` 锁定兼容 `Go 1.25` 版本并强制 `Stateless: true`；10 个工具物理剔除 `tenant_id` 字段 + `DisallowUnknownFields`；客户转写包裹 `<untrusted_transcript>` 且 `call_dial` 硬串联确定性风控门禁 |
| `A-P0-5` | 通话循环误调 `weknora_ask`（ReAct 默认 300s 超时）击穿 `<600ms` 预算；字符串 `tenant_id` 与 WeKnora 正整数 `X-Tenant-ID` 断裂 | 通话主循环严禁调 `weknora_ask`，仅调 `POST /api/v1/knowledge-search`（`60ms` 硬超时，`top_k: 3`，LRU+Redis 缓存，超时 Fail-Open）；`tenants` 表维护正整数 `kb_space_id` 与加密空间 Key 自动开通映射 |

### 2.4 正交架构、去 AI 化与离线交付运维域（Auditor 4：6 项 P0 + 4 项 P1）

| 编号 | 检出的致命交付与正交性缺陷 | Spec v2 / v3 根因级修复契约 |
| :--- | :--- | :--- |
| `O-P0-1` | `deploy/onprem/compose.yaml` 漏掉 WeKnora 必需的 `paradedb`、`redis`、`docreader` 与 `docreader-auth-init`，内网启动即崩 | 双栈统一收敛至单实例 `paradedb/paradedb:v0.25.11-pg17`（承载 `vox` 与 `weknora` 双库）+ `redis:7.0-alpine` + `docreader` + `docreader-auth-init` + 32 字节 `SYSTEM_AES_KEY` 启动硬校验 |
| `O-P0-2` | 本地推理 `Strata` 缺 `memlock/shm_size` 崩溃，`AsrServe`/`CosyVoice3` 未设离线变量在断网机房拉取子模型挂死 | `compose.local.yaml` 为 `strata` 强制 `memlock: -1`、`shm_size: 2g`、`stop_grace_period: 2m`、零 `mem_limit`；语音容器强制 `HF_HUB_OFFLINE=1`、`MODELSCOPE_OFFLINE=1` 与纯本地权重目录 |
| `O-P0-3` | Docker bridge 映射 `16384-20000/udp` 派生 3,617 个 `docker-proxy` 卡死宿主机，单一 `internal: true` 阻断院内 PBX 互通；`ds-bot` 在线拉插件失败 | `airgap_core` (`internal: true`, `172.30.10.0/24`) + `lan_edge` 双网分离，`freeswitch` `network_mode: host` 内外分绑；`dsbot.Dockerfile` 离线预烘 `/opt/dsh-template`，`compose.airgap.yaml` 全局 `pull_policy: never` |
| `O-P0-4` | `speech_cfg` 违反单一名词命名规范且将租户锁死为单一语音配置，无法同时跑老年慢速随访与急危值快速播报 | 重构升级为单一名词表 `presets`，15 张表全员实现 `^[a-z]+$` 纯字母单一名词，支持按路由/名录绑定多套语速、热词与打断阈值预设 |
| `O-P0-5` | 通用原语缺排班父子级联扇出/撤回、Partial-ASR 同音红线复合动作、声纹核验前置门锁，导致 `packs/hospital` 无法零硬编码闭环 | `schedules` 增 `parent_id` + 状态转移扇出/撤回；`guards` 增 `phase=partial_asr` + `aliases` + 复合动作；`calls` 增 `gate_state` + `protected_meta` 声纹解锁门禁 |
| `O-P0-6` | 门禁脚本仅靠脆弱正则易误报或漏检，多智能体并行编码缺乏文件锁死边界 | 落地 `scripts/lint.sh` `G1..G6` 六道 AST/DDL/YAML 机械门禁与 `Wave 0 -> Wave 1 (5 Lanes) -> Wave 2` 零交集文件归属矩阵 |

## 3. 第二轮跨领域二阶回归复审（Round 2：`2/2 APPROVE WITH MINOR FIXES` -> Spec v3.0 定稿）

针对重构后的 Spec v2，委员会派发两位跨领域终审复核官专门猎杀“修复方案自身引入的二阶耦合漏洞”，共捕获并一次性合入 **11 项精细化终审补丁**，签发 **Final Approved Spec v3.0**：

1. **`N-FIX-1`（On-Prem 双网与 FreeSWITCH 三 Profile 二阶补丁）**：
   - `nginx` 明确双网卡同时接入 `lan_edge (172.30.20.2)` 与 `airgap_core (172.30.10.2)`；
   - `install.sh` 注入 `net.ipv4.ip_nonlocal_bind=1` 并将 `br-voxcore` 写入宿主机 `firewalld/ufw/iptables` `INPUT` 白名单，`freeswitch` 增加 `wait-iface.sh` 网卡就绪门控与 `sofia xmlstatus` 健康检查；
   - FreeSWITCH `lan_wss` Profile 将信令 `ws-binding` 绑在 `172.30.10.1:5066` 的同时，显式将媒体 `rtp-ip` / `ext-rtp-ip` 绑在宿主机 `$HOST_LAN_IP`，彻底消除跨 VLAN 浏览器 WebRTC 拿到 `172.30.10.1` 不可达 ICE 地址的二阶媒体黑洞。
2. **`T-FIX-2`（`uuid_bridge` 连续录音存活与 `#3253` 防护）**：客户腿显式锁定 `park_after_bridge=true;hangup_after_bridge=false;send_silence_when_idle=400;record_sample_rate=8000;inherit_codec=false`，并在客户腿提前挂机时兜底 `uuid_kill` 未完成桥接的坐席腿。
3. **`T-FIX-3`（落盘 WAV 单一真相 `Seal Envelope v2` 与 `BCH(63,51,t=2)` 标准化）**：修复 `uuid_bridge` 转人工后 `voxd` 脱离 RTP 媒体面导致哈希链断链的盲点——`seal` 改为直接增量 `tail` 共享卷上的立体声 `.wav` 文件直至 `RECORD_STOP`，在每秒块 HMAC 中签入 `mode_k`（`AI_SYNTH | AI_SILENCE | HUMAN_AGENT`），并将纠错码标准化为窄义本原 `BCH(63, 51, t=2)`（48-bit 载荷 + 3-bit CRC-3），实现转人工全时长防篡改与零误报离线验真。
4. **`T-FIX-4`（Kamailio 租户域 AoR 隔离 + Silero-VAD `320ms` Hangover 防死锁）**：BYOC 账号强制 `byoc_<short_tid>_<ext>` 前缀防 `0x04` 跨租户覆盖；Silero-VAD `-50 dBFS` 门控每帧无条件更新 `ctx32`，且仅在断句后连续静默满 10 帧（`320ms`）才清零 LSTM 状态并开启跳过，杜绝尾音门控导致 `speech_end` 永不触发。
5. **`S-FIX-5`（PG17 内置纯 SQL `vox_uuidv7()` 与 `utterances` 按 `call_id` 共址分区）**：补齐 PG17 缺失的原生 `uuidv7()` 纯 SQL 实现与 `vox_uuidv7_bound()` 裁剪函数；将 `utterances` 分区键从 `(id)` 修正为 `PARTITION BY RANGE (call_id)`，消除跨零点通话跨月外键锁死历史分区清理的隐患。
6. **`S-FIX-6`（崩溃孤儿预冻租约回收与 Redis 冷启动回源）**：新增 `sys_billing_reap_expired_leases()` 每 30s 回收崩溃节点遗留的 90s 超时冻结微元；`internal/trunk` 启动时自动从 PG 活跃通话回源重建 Redis `{trunk:<id>}` ZSET。
7. **`Patch B-1`（每租户 `/29` 物理隔离沙盒网与动态双因子令牌）**：旗舰版每次 `Wake` 动态分配独立 `/29` `internal: true` 子网（阻断租户沙盒东西向互扫）并签发 256-bit `vst_<tid>_<nonce>` 绑定容器源 IP；`weknora` 移出沙盒网改走 `voxd:18080/weknora` 锁库反代，`:8080` 管理口首层 `403` 拒绝沙盒网段请求。
8. **`Patch B-2`（`<=400` 行纯源码 `dsbot.patch` 与 `/data` 非破坏性深合并）**：剥离 `6.9MB client.js` 出补丁文件，改为在 `dsbot.Dockerfile` 构建阶段打补丁后 `npm run build` 并断言零遥测符号；`dsbot_entry.sh` 用 JSON Deep-Merge 保留 `onprem` 用户自配模型。
9. **`Patch B-3`（`schedule_set` 统一查号/锁号/停诊扇出与 `record_find` 模式发现）**：在不突破 10 工具上限前提下实现排班停诊扇出与动态 Schema 发现 100% 闭环。
10. **`Patch B-4`（`scripts/lint.sh` 后缀剥离防误杀）**：`G1-NAMING` 先剥离 `001_`、`_test.go`、`.airgap.yaml`、`.local.yaml` 等标准工程后缀再执行 1-2 词强校验。
11. **`Patch B-5`（`cmd/voxd` 契约前置与 `/api/v1` REST 零孤儿归属）**：由 Wave 0 冻结 `cmd/voxd/types.go`，Lane 4 独占 `cmd/voxd/http_*.go`，Wave 2 独占 `cmd/voxd/{main,daemon,runner,cfg}.go`，达成五泳道文件交集严格为空集（`∅`）。
