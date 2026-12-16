# HANDOFF.md — Vox 工程交付状态与 Wave 3 闭环基线

> **绑定根目录**：`/Users/onames/Projects/vox`（独立 Go 1.25 仓库，`module vox`）
> **内嵌上游只读源码**：`./ds-bot`（`Fei-Craft/DS-Bot v0.4.12`，`prod` 分支 `HEAD f45bf59`，`git -C ds-bot status --porcelain` 恒为空）
> **权威规格契约**：根目录 `SPEC.md`、`GEMINI.md` 与 `specs/00-index.md` ～ `specs/05-ui-wails.md`

---

## 1. 当前交付状态（Wave 0 ～ Wave 3 全部闭环，9 道发布门禁全绿）

### 1.1 Wave 3 闭环交付摘要
1. **`voxd` 真实媒体面、解封启动链与 ORT 升级（`cmd/voxd`, `internal/seal`, `internal/outbox`, `internal/store`）**：
   - `cmd/voxd/main.go` 真实装配 `internal/sip`（`ESLClient` + `OverflowBridge`）、`internal/speech`（流式 `Pipeline` + `<35ms` 红线急停触发 ESL `uuid_break` 与 WSS `guard.alert`）、`internal/audio`（双声道录音与 dBFS 电平）与 `internal/trunk`（`RedisGate` + `NullMonitor` + 启动 `HealFromStore`），并将真实 `voxMediaBridge` 注入 `api.NewPortal`。
   - `EDITION=onprem` 启动真实执行 `auth.UnsealBootstrap` 解封 `.lic` 派生内存态 `KPack`/`KQIM`/`KONNX`（即时清零 `M_asset`），驱动 `.voxpack` 内存解密、`seal.NewInferencePool`、`wavVerifier`（QIM 盲提 `TenantTag16`/`WMTag32`）与 `60s` 单调时钟 `ClampClock` 巡检。
   - `cmd/voxd/cli.go` 新增 `lic-issue` 与 `onnx-seal` 离线签发/加密子命令；`cmd/voxd/main.go` 启动及周期性调用 `sys_ensure_monthly_partitions`；`internal/store` + `internal/outbox/relay.go` 落地 PG `LISTEN/NOTIFY`（`vox_outbox`）即时唤醒与兜底轮询。
   - `internal/seal/ort.go` 改用标准具名 C `struct OrtApi` 字段（零硬编码 vtable 索引）支持 Silero VAD v5 多输入/多输出张量，并在 ORT 不可用时显式输出结构化告警与 `ORTHealth()` 状态。
   - 清理 `cmd/voxd/store.go` 内存演示存储（移入 `*_test.go`）并完成 `RuntimeStore`/`pgStore`/`billingHook`/`wavVerifier` 命名收敛。
2. **云端多副本 Redis Pub/Sub、原子 Lua 与动态沙盒代理（`internal/api`, `cmd/voxd/runner.go`, `deploy/cloud/*`）**：
   - `internal/api/ws.go` 接入 Redis Pub/Sub（`vox:ws:fanout`）跨副本扇出 `guard.alert`、`seat.promoted`、`guard.claimed`、`device.approved` 与强制踢线。
   - 坐席抢占/释放（含 `vox:seat_wait` 候补自动晋升）与 4D 防爬 `MaxStreams=2` 全量迁入原子 Redis Lua 脚本。
   - `cmd/voxd/runner.go` + `internal/api/proxy.go` 实现 `:18080` 动态 `vst_<tid>_<nonce>` + 容器源 IP 注册/吊销闭环；`deploy/cloud/kamailio.cfg` 对齐两段式 `exp:uid_did` 临时凭据与 `auth_ephemeral` `secret`；`deploy/cloud/compose.yaml` 移除 `8090`/`17830`/`18080` 公网映射。
   - 完成 `TokenAuth`/`SeatStore`/`StreamLimiter`/`SandboxAuth` 去 AI 化命名收敛。
3. **`voxapp` 桌面壳嵌入式前端、Go WSS 重连与部署闭环（`cmd/voxapp`, `Makefile`, `deploy/*`）**：
   - `cmd/voxapp/shell_wails.go` 切换为 `//go:embed all:assets`，`Makefile` 新增 `ui-desktop`/`ui-web` 与默认 `-tags wails` 的 `build-desktop`，修复桌面壳白屏。
   - `cmd/voxapp/ws.go` 落地带私有 CA 指纹固定的 RFC 6455 WSS 自动重连循环，`ws.ready` 即时落盘 `activeConnID` 解除 PoP 死锁，`guard.alert` 即时触发 `SetUrgentTop(true)` 与 Wails `EventsEmit`；新增 `GetDevicePubKey()` 返回真实 P-256 SPKI DER 公钥与 SHA-256 指纹；重命名 `Discover` / `SetUrgentTop`。
   - `deploy/{onprem,cloud}/nginx.conf` 切换为 SPA 静态托管（禁止 `*.map`）；新增多阶段 `deploy/voxd.Dockerfile`；升级 `deploy/onprem/install.sh` 自动初始化 PG17 四角色密码并幂等执行 `migrations/001_init.sql` + `002_auth.sql`。
4. **前端真实媒体栈、路由分包与去 AI 化清理（`ui/**`, `scripts/lint.sh`）**：
   - `ui/src/rtc/softphone.ts` 重写为真实 RFC 7118 SIP-over-WSS（`REGISTER`/`INVITE`/`ACK`/`BYE`/Digest 鉴权/60s 无感续期）+ 原生 `RTCPeerConnection`/`getUserMedia`/`RTCDTMFSender`/WebAudio `GainNode`；`SpeechPage` 10s 声纹录入接入真实麦克风 16kHz PCM 采样与上传。
   - `ui/src/lib/audio-player.ts` 修复 64KB 分片连续预取与无卡顿拼接（384KB 环形缓冲，锁屏即时 `.fill(0)` 清零）；`alert-modal.tsx` 移除硬编码公钥改为调用 `GetDevicePubKey()`。
   - 全 11 屏移除所有 `INITIAL_*` 静态假数组与 `apr-demo-1` 演示按钮，改为挂载拉取真实 `/api/v1/*` 与 `/api/bot`；落地全 11 屏 `React.lazy` + `Suspense` 路由分包，主入口 JS 体积从 `~1,073 kB` 压降至 **`43.05 kB`（web） / `42.29 kB`（desktop）**（降幅 `-96.0%`）。
   - 完成 `SwitchField`/`CheckboxField`/`SliderField`/`useAppStore`/`apiFetch`/`ModalHost` 命名与中文化业务文案收敛，并在 `scripts/lint.sh` 固化机械门禁拦截规则。

---

## 2. 九道发布门禁实测摘要（Wave 3 验收全绿）

1. **Gate 1（增强版工程红线）**：`./scripts/lint.sh` 退出码 `0`；`git -C ds-bot status --porcelain` 为空；非测试源码零 `Default*Gate`/`UnifiedStore`/`Adapter`/`INITIAL_*`/违禁文案。
2. **Gate 2（Go 静态检查）**：`go vet ./cmd/... ./internal/...` 与 `go vet -tags wails ./cmd/voxapp/...` 零告警。
3. **Gate 3（全目标构建与硬化）**：`make build-onprem build-cloud build-hardened build-desktop` 全绿，`ui/dist` 与 `cmd/voxapp/assets` 均含 `0` 个 `*.map`。
4. **Gate 4（真实 PG17 + Redis 全仓 `-race`）**：16 个 Go 包 `go test -race -count=1 ./cmd/... ./internal/...` 与 `go test -tags wails -race -count=1 ./cmd/voxapp/...` 100% 通过。
5. **Gate 5（前端类型与单测）**：`tsc --noEmit` 退出码 `0`；Vitest `3 files / 22 tests` 全绿。
6. **Gate 6 & 7（双目标构建与分包体积）**：`VITE_TARGET=web` 主包 `43.05 kB`（gzip `14.64 kB`），`VITE_TARGET=desktop` 主包 `42.29 kB`（gzip `14.33 kB`），零 `>500 kB` 告警。
7. **Gate 8（真实 Chromium 11+ 屏遍历与 VDI 降级）**：`web`（`org_admin` 8 屏 + `super_admin` 5 屏）与 `desktop`（`org_admin` 9 屏）全覆盖，正常 GPU 模式峰值活跃 WebGL2 上下文 `1 <= 10`，`--disable-gpu` 模式下 `maxWebGL2=0` 且 `SwitchField`/`SliderField`/`CheckboxField` 均可正常点击/调节，零 `pageerror`。
8. **Gate 9（全栈真实二进制端到端冒烟）**：编译态 `bin/voxd` 执行 `fingerprint` -> `lic-issue` -> `pack` -> `onnx-seal` -> `bootstrap`（实测拒绝 superuser 并以 `NOSUPERUSER NOBYPASSRLS` 角色 `vox_e2e_app` 写入 PG17）-> 真实启动 `voxd`（解封 `.lic`/`.voxpack`/`.onnx.enc` + Redis + ESL 环回）-> 真实 `voxapp.Bridge`（P-256 硬件键 + P0 CA 指纹固定 `Discover` + 零信任设备入网审批 + `SignIn` + Go WSS 拿到实况 `conn_id` + 非 bootstrap PoP 调用 `/api/v1/rtc/credentials` 获取两段式 `exp:uid_did` + RFC 7118 SIP-over-WSS `REGISTER`/`INVITE` `200 OK` + `:18080` 动态 `vst_` 注册/代理/吊销 + 抢占呼叫触发真实 ESL `uuid_break` + `originate` + `uuid_bridge` + Wails 嵌入式 `AssetServer` `/` 返回 `200` `index.html`）全链路通过。

---

## 3. 上线前待拍板的运维与发行事项（P3）

- **密钥与证书生命周期**：`VOX_LICENSE_PUBKEY_HEX` 轮换、`vox_app` 密码轮换、一体机 TLS 证书自动续期与 `voxapp` 证书 Pin 平滑更新机制。
- **数据留存与归档**：`calls`/`utterances`/`audits` 月度分区 `DETACH`/`ARCHIVE` 策略、录音 WAV 归档与磁盘满阈值降级策略。
- **运营商实网互通与财务对账**：SIP Trunk 运营商早媒体 `183`/传真/彩铃/DTMF RFC2833 实测互通，及云端异常中断预冻结补偿对账。
- **客户端发行签名与自动化**：macOS Notarization / Windows Authenticode 签名、Git 远端托管与 CI/CD 流水线。
