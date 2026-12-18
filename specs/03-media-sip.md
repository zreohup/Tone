# 03-media-sip：`<600ms` 实时语音热路径、双轨录音、声纹门锁、51-bit 水印与选线防封规格

> **所属总纲**：根目录 `SPEC.md` · 调度宪章：`specs/00-index.md` · 存储契约：`specs/01-db-store.md`  
> **独占写入责任方**：**Wave 1 `Lane B`**（独占写 `internal/{audio,seal,sip,speech,trunk}/*.go`）；微元预冻结账本数据库接口对接 `Lane A`（`internal/tenant/billing.go`）与 `internal/store/auth.go`。  
> **门禁铁律**：本切片覆盖的 5 个包均位于 Gate-2 核心严管区，代码、常量与注释中 **100% 严禁出现医疗专属中英文词汇**（如危急值场景在代码层统一抽象为通用领域词 `protected_meta`、`gate_mode='voiceprint'`、`emergency_override`、`emergency_redline_overflow`）；20ms 实时音频帧循环严禁堆内存分配与硬睡眠调用！

---

## 一、双态 SIP 边界拓扑、客户腿双轨物理分轨锁与动态软电话对接

### 1.1 `EDITION=onprem` vs `EDITION=cloud` 信令媒体接入矩阵
1. **`onprem` 内网直连架构**：FreeSWITCH 采用 `network_mode: host` 运行三套隔离 Profile：
   - `trunk_lan`（`:5060` UDP/TCP）：对接机构内网 IP-PBX SIP Trunk 或 FXO/E1 物理语音网关；
   - `agent_wss`（仅绑 `127.0.0.1:7443`，由前置 Nginx `:443/wss` 同源 TLS 反代）：承载 `cmd/toneapp` WebRTC 坐席软电话注册与 DTLS-SRTP 媒体；
   - `toned_loop`（`127.0.0.1` 本地 RTP/ESL 媒体桥）：与 `toned` 交换 `8kHz` 20ms 线性 PCM / G.711 帧。
2. **`cloud` 公网零信任 SBC 边缘架构（`Kamailio + rtpengine + coturn`）**：
   - **`:5060` 运营商专线口**：Kamailio `permissions` 模块强校验持牌运营商 SBC 白名单源 IP，主叫 DID 号池按行业信誉等级物理分池（公共服务通知池与商业营销池 100% 物理隔离防投诉连坐），`dispatcher` 每 `10s` 发送 `OPTIONS` 探针，连续 3 次超时 `<3s` 自动摘除切备；
   - **`:5061` 企业 BYOC 语音网关口**：强制 `SIP-TLS 1.3 + SDES/DTLS-SRTP`，鉴权用户名格式 `byoc_<short_tid>_<ext>`；Kamailio 路由脚本硬校验 **`$au == $fU`（认证 ID 必须严格等于 From 用户部）** 并绑定租户域写入 `location`，物理封死租户 A 伪造 `From` 头劫持租户 B 网关来电；同一账号 `60s` 内跨 2 个不同 ASN 公网 IP 交替高频 `REGISTER` 立即冻结告警（`F-010`）；
   - **坐席 WebRTC 动态凭证**：`cmd/toneapp` 零静态分机密码，示闲时凭 `X-Tone-PoP` 换取 `90s` TTL Kamailio `auth_ephemeral` HMAC 临时凭证（每 `60s` 静默续期）与 `1h` `coturn` TURN REST HMAC 凭证。

### 1.2 客户腿（Customer-Leg）双轨立体声证据锁（`internal/sip/esl.go`）
任何呼入 A-leg 或外呼接通的客户侧呼叫腿，在应答瞬间由 `internal/sip` 通过 ESL 下发 **8 项不可篡改通道变量** 再启动 `record_session` 写入双声道 `8kHz 16-bit PCM` `.wav`：
```text
RECORD_STEREO=true
RECORD_STEREO_SWAP=true
RECORD_READ_ONLY=false
RECORD_WRITE_ONLY=false
media_bug_answer_req=true
recording_follow_transfer=true
RECORD_MIN_SEC=0
tone_call_id=<36-char-uuidv7>
```
- **声道物理铁律（全栈唯一权威定义，严禁搞反！）**：
  - **左声道（`Channel 0` / `Ch0`）**：系统下行输出轨——在 AI 对话期承载嵌入了 51-bit `BCH(63,51)` 扩频水印的 TTS 合成音（`ModeAISynth`）或静音帧（`ModeAISilence`）；在人工接管后承载人类坐席麦克风上行语音（`ModeHumanAgent`）。
  - **右声道（`Channel 1` / `Ch1`）**：**100% 纯净原始客户上行物理原声轨**——严禁混入任何回声消除合成音、提示音或水印信号；`recording_follow_transfer=true` 保证 B2BUA `uuid_bridge` 秒转人工坐席前后，同一个立体声 WAV 文件连续不断帧！

---

## 二、`20ms` 零分配音频管道、多相 FIR 重采样与 `< 600ms` 端到端时延预算

### 2.1 保留存量 `internal/audio/g711.go` 并扩展零分配 DSP 管线
- **存量保留符号**：`SampleRate8k (8000)`, `FrameDurationMS (20)`, `FrameSamples20ms (160)`, `LinearToULaw/ALaw`, `ULawToLinear/ALawToLinear`, `FrameRMSdBFS` 原样保留。
- **新增多相抗混叠 FIR 重采样器（`internal/audio/resample.go`）**：
  - 采用预计算汉明窗（Hamming-windowed sinc，截止频率 `3.8kHz`，阻带衰减 `>= 65dB`）定点/SIMD `float32` 多相滤波器状态机，每个活跃通话独占固定结构体（零每帧 `make([]int16)`）：
  - **上行 `8kHz -> 16kHz`（1:2 插值，160 -> 320 samples/20ms）**：喂给 Silero-VAD v5 与流式 `Qwen3-ASR`（`AsrServe:17003`，配置 `R2T2_CHUNK_SECONDS=0.08` 80ms 极速分片）；
  - **下行 `24kHz -> 8kHz`（3:1 抽取，480 -> 160 samples/20ms）**：将 `Fun-CosyVoice3-0.5B`（`:50000`）流式输出的 24kHz PCM 抗混叠降采样至 8kHz 电信轨，送入 `internal/seal` 左声道水印器后再经 `EncodeULaw/EncodeALaw` 发往 RTP Pacer。
- **单调时钟 `20ms` Pacer（`internal/audio/pacer.go`）**：基于 `time.NewTicker(20 * time.Millisecond)` + 绝对单调时钟漂移补偿（严禁 `time.Sleep`！），配合 `sync.Pool` 复用固定大小帧缓冲（`[160]int16`、`[320]int16`、`[640]byte`），收到打断或红线冲刷信号时在 **`<= 1 个 tick（< 15ms）`** 内原子排空环形发送队列并向 FreeSWITCH 下发 `uuid_break`。

### 2.2 端到端语音交互 `< 600ms` P95 硬预算拆解
`VAD 尾音确认 (160~220ms) + AsrServe 尾片收敛 (60ms) + WeKnora 快路径检索硬超时熔断 (<=60ms, 超时立即走缓存/Fail-Open) + LLM 禁思考首 Token (<=160ms, >400ms 自动切备) + CosyVoice3 首帧流式出音与 QIM 水印 (<=90ms) = 530~590ms < 600ms`。

---

## 三、CGO 内存直载加密 ONNX、10s 随机活体音色与声纹门锁（`internal/seal/onnx.go`）

1. **零落盘加密模型内存直载**：
   - 磁盘仅存放经 `XChaCha20-Poly1305` 加密的 `silero_vad_v5.onnx.enc` 与 `eres2netv2_8k.onnx.enc`；
   - `toned` 启动期由 `internal/auth` 用 `.lic` 耦合派生的 `K_onnx` 在 `mlock` 缓冲内解密字节流，直接通过 CGO 调用 ONNX Runtime C API `OrtApi->CreateSessionFromArray(env, decrypted_ptr, len, session_options, &session)` 构建原生 C++ 推理图，建图完成立即 `clear(decrypted_buf)` 物理清零——全生命周期 `/tmp` 与磁盘 **0 字节明文 `.onnx`**！
2. **4 线程 `LockOSThread` 微批推理池**：
   - 固定启动 4 个调用 `runtime.LockOSThread()` 的常驻 CGO Worker：
     - **Silero-VAD v5**：`16kHz` 输入采用 `32` 采样历史上下文拼接 `256` 新采样 = `288` 采样微帧，语音结束挂起窗 `320ms`（用户开口 `>= 160ms` 立即触发 `barge-in` 打断 AI 播音）；
     - **8kHz `eres2netv2` 声纹提取与门锁（`F-019`、`F-032`）**：
       - **10s 随机活体口令防重放建档（`F-019`）**：服务端签发 `120s` 有效的 10 秒一次性动态词组口令；上传音频必须同时通过 ① `SNR >= 18.0 dB`、② ASR 转写与动态随机口令字准率 `>= 90%`（物理杜绝拿他人历史录音偷克隆音色！）、③ 提取 L2 归一化 192 维 `float32` 声纹向量存入 `voices.embedding` 并核验 `auth_doc_hash`；
       - **通话中受保护信息门锁（`F-032`）**：`entries.gate_mode == 'voiceprint'` 时，`calls` 初始 `gate_state = 'locked'`（服务端 API 与 LLM 上下文物理剥离 `protected_meta`）；接通后采集右声道客户朗读音频计算与目标 `voices.embedding` 的余弦相似度——`>= voices.cosine_min (0.78)` 自动置 `gate_state = 'verified'`；连续 2 次未达标自动转接人工坐席，由人工核对辅助身份要素（核身回答必须落入右声道 `channel=1` 存证）并绑定对应 `utterance_seq` 滑动解锁写入 `audits`。

---

## 四、`600-2600Hz` 抗 G.711 扩频水印与 `tone.seal.v2` 增量存证链（`internal/seal`）

### 4.1 51-bit `BCH(63,51,t=2)` 大端位序冻结契约（QA-04 跨泳道铁律）
为确保 `Lane B` 在线水印嵌入器与 `Lane C / D` 离线司法验真器（`F-027`）100% 比特级对齐，全栈锁死本原多项式 $x^6 + x + 1$ 下的 **`BCH(63, 51, t=2)`** 63-bit 码字结构（每 `1.0s` = `8000` 个左声道 `Ch0` 采样嵌入 1 个完整 63-bit 帧，支持纠正任意 2 bit 突发误码）：

| 大端位区间（Bit `0` 为最高位 MSB） | 位宽 | 字段标识符 | 精确取值与生成算法 |
| :--- | :---: | :--- | :--- |
| **Bit `0 .. 2`** | `3 bits` | `ver3` | 固定常量 **`0b010`**（标识 `Seal Envelope v2` 水印协议版本） |
| **Bit `3 .. 18`** | `16 bits` | `tenant_tag16` | 无符号大端 `uint16`：来自 `licenses.tag16`（`cloud` 由 `tenants` 唯一分配），用于跨机构叛徒追踪 |
| **Bit `19 .. 50`** | `32 bits` | `wm_tag32` | 无符号大端 `uint32`：**`binary.BigEndian.Uint32(SHA256(tenant_id + "|" + call_id)[0:4])`**，同步持久化于 `calls.wm_tag32`（PG `INT4` 有符号存储，Go 侧拼装/提取 51-bit 位流时强制经 `uint64(uint32(wmTag32))` 转换严禁负号位扩展污染高 19 位；建 `(tenant_id, wm_tag32)` 索引实现 $O(\log N)$ 秒级反查！） |
| **Bit `51 .. 62`** | `12 bits` | `bch_parity12` | `BCH(63,51)` 系统码校验位（覆盖前 51 bits 信息位） |

- **频带与 QIM 调制参数**：每帧取 `1s` 左声道 `8000` 采样做分块 DCT，严格仅在 **ITU-T G.711 通带核心区 `600 Hz ~ 2600 Hz`** 内由 `K_qim` 与私有相角 $\theta_k(\text{tag}_{16})$ 选定 63 对正交中频子带执行抖动量化索引调制（QIM，量化步长自适应局部掩蔽阈值，信噪比劣化 `< 0.4 dB`，人耳不可闻，经 G.711 A-law/$\mu$-law 压缩解压后盲提取帧正确率 `>= 99.6%`）。
- **与存量 `internal/seal/chain.go` 无缝衔接**：保留 `chain.go:1-338` 全部既有签名（`EnvelopeVersion = "tone.seal.v2"`, `ModeAISynth / ModeAISilence / ModeHumanAgent`, `NewChain`, `AppendFrame`, `Finalize`, `VerifyWAV`）；新增 `internal/seal/tailer.go` 以 `1s`（`32000` 字节立体声 PCM）步进增量尾随 FreeSWITCH 正在写入的 `.wav` 文件实时推进 `AppendFrame`，通话挂机 `Finalize()` 生成 `.seal.json` 并写入 `calls.seal_hash / seal_manifest`。离线验真器同时校验 `VerifyWAV`（精确定位任意 `1s` 右声道客户原声篡改或剪辑）与左声道 `HUMAN_AGENT` 段零 AI 水印断言（检出 `SYNTHETIC_IN_HUMAN_EPOCH` 伪造混音）。

---

## 五、`<= 15ms` 红线冲刷、B2BUA 秒转人工与溢出外线 `DTMF 1` 防吞单状态机

### 5.1 双数组 Aho-Corasick + 否定前缀豁免状态机（`internal/speech/guard.go` · `F-021`）
- 将租户激活的 `guards` 短语与全拼/常见近音字 `aliases` 编译为不可变双数组 Aho-Corasick 自动机，通过 `atomic.Pointer` 无锁热更新（`< 100ms` 生效，单次 `80ms` Partial-ASR 分片扫描 `< 30 µs`）。
- **防误杀否定前缀窗**：扫描命中关键词前 `4` 个汉字窗口，若紧邻明确否定前缀（如 `没有 / 并无 / 不 / 未出现`）且非双重否定，则豁免 `flush_transfer` 仅记低优观察标签，杜绝“没有不舒服”误触发急单弹屏。

### 5.2 `< 0.1s` 硬冲刷 + B2BUA 桥接 + 值班手机 `DTMF 1` 防假摘机（`F-030` & QA-03 终裁）
1. **阶段一（`0 ~ 15ms` 媒体硬截断）**：右声道 Partial-ASR 命中 `action == 'flush_transfer'` 瞬间，`toned` 原子清空下行 TTS 发送环、下发 ESL `uuid_break <call_uuid> all` 立即切断 AI 合成音并切入本地预载安抚提示音（终结 AI 抢话）。
2. **阶段二（`15 ~ 50ms` 桌面强置顶扇出）**：`toned` 通过内存分片 Hub 向目标技能组所有 `ActiveReady` 坐席的主控 WSS `/api/v1/ws` 广播 `guard.alert` 急单帧（含命中红线词、`briefs` 摘要与最近 `30s` `channel=1` 客户原话字幕）；`cmd/toneapp` Go 宿主收到帧立即执行 `WindowUnminimise` + **`WindowSetAlwaysOnTop(true)`** 跨桌面破窗置顶（端到端 `< 80ms`）；首位拉满 `<GlassSlideToConfirm>` 的坐席调用 `POST /api/v1/calls/:id/claim` 获原子锁，FreeSWITCH 执行 `uuid_bridge` 无缝接管通话，`seal` 纪元由 `ModeAISynth` 切为 `ModeHumanAgent`。
3. **阶段三（`10s` 无人接管或全员满线 -> 外部值班固话/手机防吞单溢出）**：
   - 若首选坐席组 `10s` 未接或全员离线/满线，自动升级扇出至主管兜底席位并发起外部值班应急号码 B-leg 外呼；
   - **零余额免死金牌**：该应急溢出 B-leg 强制携带内核标记 `emergency_redline_overflow = true`，`AcquireCallLease` 豁免零余额与月度硬顶拦截（计入应急授信待补缴）；
   - **按 `1` 键（`DTMF 1`）防运营商语音信箱/秘书台假摘机铁律**：外部手机关机或拒接转入运营商秘书台/语音信箱时也会返回 `SIP 200 OK`！因此应急外线 B-leg `200 OK` 接通后**严禁立即盲目 `uuid_bridge`**，必须先向 B-leg 播放 `1.5s` 极短语音提示（*“紧急转接单，接听请按 1”*）并等待 `5s` 接收 `DTMF '1'`——收到 `'1'` 方才执行 `uuid_bridge` 接通客户；若超时未按键或挂断，立即拆掉该假摘机 B-leg 自动轮询下一顺位值班号码，同时通过 `outbox` 向协同群发送 `critical` 级告警（`push_alert`）！

---

## 六、离线内嵌时区静默窗、Redis 单 Lua 选线防封与微元预冻结账本

1. **断网零依赖归属地时区静默窗（`internal/trunk/window.go` + `_ "time/tzdata"` · `F-020`）**：
   - 在 `internal/trunk` 显式导入 Go 标准库 `_ "time/tzdata"` 并内嵌离线号段前缀->IANA 时区紧凑字典（确保全断网机房无宿主机 `/usr/share/zoneinfo` 亦 100% 精准换算被叫当地时间）；
   - 保留存量 `window.go:1-255` 跨零点 `MinuteRange` 逻辑，仅当单通任务带有 `supervisor+` 显式签发的 `emergency_override = true` 特权审计标时允许穿透静默窗。
2. **Redis 单 Lua 选线并发、频控与三信号空号自动冷却（`internal/trunk/redis_gate.go` · `F-012`）**：
   - 以 `{trunk:<id>}` Hash Tag 单 Lua 脚本原子完成：① `max_lines` ZSET 并发通话租约（Redis 冷重启时从 PG `calls WHERE status IN ('dialing','active')` 自动自愈重建）；② 主叫与中继双层 `1s` CPS 令牌桶；③ 同被叫 `24h` 呼叫频次与最小重拨间隔检查；④ 过滤 `cooldown_until > now` 的冷却路由；
   - 通话结束回写滑窗统计**三信号异常率**（① `SIP 404/480/604` 比例、② `183` 早媒前 `1.5s` 空号提示音能量频谱指纹率、③ `200 OK` 后 `<= 1.5s` 秒挂率），突破阈值自动置 `routes.cooldown_until` 切换备号；风控熔断仅限主动外呼，**100% 不影响呼入总机**。
3. **`int64 micros` 微元三步预冻结账本（`internal/tenant/billing.go` · `F-013`）**：
   - 全程使用 `int64` 微元（`1 CNY = 1,000,000 micros`，零浮点数）：① 起呼前 `AcquireCallLease` 行锁校验 `balance_micros + credit_micros - frozen_micros >= first_min_micros`（1 元余额并发 500 路严格仅放行前 1~2 路，零透支）；② 通话中每 `45s` `RenewCallLease` 续冻下一分钟（商业主动外呼欠费优雅播音拆线，**外部呼入咨询与已触发红线急单豁免中途欠费强拆**）；③ `SIP BYE` 挂机同事务写 `outbox` `SettleCallLease` 多退少补，配 `30s` 巡检自动回收 `> 90s` 崩溃孤儿冻结款；涉诈封停触发 `1s` 内全租户 `uuid_kill + rtpengine delete + ul.rm`。
