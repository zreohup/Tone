# HANDOFF.md — Vox 工程交付状态与 Wave 4 生产硬化闭环基线

> **绑定根目录**：`/Users/onames/Projects/vox`（独立 Go 1.25 仓库，`module vox`）
> **内嵌上游只读源码**：`./ds-bot`（`Fei-Craft/DS-Bot v0.4.12`，`prod` 分支 `HEAD f45bf59`，`git -C ds-bot status --porcelain` 恒为空）
> **权威规格契约**：根目录 `SPEC.md`、`GEMINI.md` 与 `specs/00-index.md` ～ `specs/05-ui-wails.md`

---

## 1. 当前交付状态（Wave 0 ～ Wave 4 全部闭环，10 道发布门禁全绿）

### 1.1 Wave 4 生产硬化交付摘要
1. **实时全双工媒体、ESL 自动重连、真 `libonnxruntime` C ABI 与可观测性（`cmd/voxd`, `internal/{sip,speech,seal,auth}`, `deploy/onprem/freeswitch.xml`）**：
   - `internal/sip/supervise.go` 落地自动重连 ESL `Supervisor`（订阅 `CHANNEL_PARK`/`CHANNEL_ANSWER`/`CHANNEL_HANGUP_COMPLETE`/`DTMF`，指数退避基于 `time.NewTimer` 零 `time.Sleep`）；`cmd/voxd/main.go` 接线外呼队列消费（`CheckDiskLowSpace` -> `TrunkGate.ReserveOutbound` -> `ESL.Originate`）与挂机释放/空号统计/云端租约结算。
   - `cmd/voxd/media_ws.go` 落地全双工 RFC 6455 `/internal/media/ws`（同时挂载于 `:8090/internal/media/ws` 与 `api.Config.MediaWSHandler` `:8080/internal/media/ws`），并更新 `deploy/onprem/freeswitch.xml` 通过 `uuid_audio_stream` 推流至 `voxd`：上行 `Ch1` 经回声感知打断守卫 + 红线急停（`<35ms` `UUIDBreak` + WSS `guard.alert`），下行 `Ch0` 经 51-bit BCH `EmbedLeftQIM` + `audio.Pacer` 20ms 节拍回传，挂机自动落盘双声道 WAV 与 `vox.seal.v2` `.seal.json` 证据清单。
   - `internal/speech/echo.go` & `internal/seal/onnx.go` 落地回声感知打断守卫（AI `Ch0` 播音及 200ms 拖尾期间要求 `Ch1` 同时满足 VAD 概率与近端 RMS 能量高出衰减回声基线 `>= +6 dB`）。
   - `internal/seal/ort.go` 对齐官方 ONNX Runtime v1.19.2 `onnxruntime_c_api.h`（`ORT_API_VERSION = 14`）全部 101 个具名 C 字段并修复 CGo 张量指针固定；实测加载真实 `libonnxruntime.1.19.2.dylib` 解密运行多输入/多输出 Silero VAD v5 拓扑图（`input`/`state`/`sr` -> `output`/`stateN`），断言 `UsingNativeORT() == true` 且零 `SIGSEGV`。
   - `internal/auth/entangle.go` & `cmd/voxd/{main.go,metrics.go}` 落地 `VOX_LICENSE_PUBKEY_HEX`/`VOX_SIP_SECRET` 逗号分隔双密钥平滑轮换、零依赖 Prometheus `:8090/metrics` 与 `<5%` 磁盘低空间守卫（拒新批量外呼，保呼入与红线人工接管）。
2. **沙盒注册鉴权、双密钥验证与云端网络隔离（`internal/api/*`, `cmd/voxd/runner.go`, `deploy/cloud/compose.yaml`）**：
   - `:18080` `/internal/sandbox/register` 与 `/internal/sandbox/revoke` 强制 fail-closed `VOX_RUNNER_SECRET`（`X-Vox-Runner-Token` + `subtle.ConstantTimeCompare`，缺省或错误返回 `401`），`RunnerService` 自动附带该令牌。
   - `internal/api` 新增 `X-Request-ID` RFC 4122 UUIDv4 透传/生成中间件、`Config.MediaWSHandler` 挂载钩子与双密钥验签支持。
   - `deploy/cloud/compose.yaml` 为 `sandbox_net` 显式配置 `10.240.0.0/16` IPAM 子网、透传 `VOX_RUNNER_SECRET` 并将 `nginx` 切换为 `deploy/voxd.Dockerfile` `target: web`。
3. **容器硬化、一体机 TLS 自动签发与桌面端双 CA Pin 轮换（`cmd/voxapp/*`, `deploy/voxd.Dockerfile`, `deploy/onprem/{install.sh,compose.yaml}`）**：
   - `deploy/voxd.Dockerfile` 升级为 `golang:1.25-bookworm` (`CGO_ENABLED=1` + `garble` 硬化编译) + `debian:bookworm-slim`（内置架构匹配 `libonnxruntime.so` 与 `VOX_ORT_LIB=/usr/local/lib/libonnxruntime.so`），同时保留 `target: web` 零 `*.map` Nginx 镜像。
   - `deploy/onprem/install.sh` 自动生成 `runner_secret`/`sip_secret`/`seal_secret`、自动签发带本地 IP/主机名 SAN 的 TLS 1.3 P-256 证书并写出带 CA SHA-256 指纹的 `endpoint.json`；`deploy/onprem/compose.yaml` 修复 `vox_var` 命名卷绑定为 `${VOX_STATE_DIR:-/var/lib/vox}:/var/lib/vox` 并补齐 `voxd` 全部环境变量。
   - `cmd/voxapp/{discover.go,bind.go,ws.go}` 支持 `ca_sha256` 逗号分隔与 `ca_sha256_pins` 数组双 CA 指纹轮换。
4. **前端完整入呼 SIP `INVITE`、`re-INVITE` 保持与首屏瘦身（`ui/**`）**：
   - `ui/src/rtc/softphone.ts` + `ui/src/pages/work/phone.tsx` 完整落地入呼 `INVITE`（解析 `Record-Route` 反转为 `Route`、立即回 `180 Ringing`、红线抢占 `<100ms` 自动接听或常规手动接听/拒接、`200 OK` SDP Answer + `ACK`）、`re-INVITE` 保持（`a=sendonly`/`a=sendrecv`）、`<=150ms` 快速 ICE 收敛与 WSS 指数退避重连 + 25s CRLF NAT 保活。
   - 拆分 `controls-env.tsx` 并懒加载 `AppShell`/`ModalHost`/`LockScreen`/`GlassToaster`，未登录首屏同步加载 + 预加载体积从 `1,045.46 kB` 压缩至 **`251.45 kB`（`index` `28.36 kB` + `vendor-react` `223.09 kB`，降幅 `-76.0%`）**；清除 `"红线急单强置顶"` 为 `"紧急来电待接管"`。

---

## 2. 十道发布门禁实测摘要（Wave 4 验收全绿）

1. **Gate 1（工程红线与洁净检查）**：`./scripts/lint.sh` 退出码 `0`；`git -C ds-bot status --porcelain` 为空；非测试源码零残次/违禁词。
2. **Gate 2（Go 静态检查）**：`go vet ./cmd/... ./internal/...` 与 `go vet -tags wails ./cmd/voxapp/...` 零告警。
3. **Gate 3（全目标构建与硬化）**：`make build-onprem build-cloud build-hardened build-desktop` 全绿，`ui/dist` 与 `cmd/voxapp/assets` 含 `0` 个 `*.map`。
4. **Gate 4（真实 PG17 + Redis 全仓 `-race`）**：16 个 Go 包 + `-tags wails` 100% 通过。
5. **Gate 5（前端类型与单测）**：`tsc --noEmit` 退出码 `0`；Vitest `4 files / 26 tests`（含 `softphone.test.ts` 4/4）全绿。
6. **Gate 6 & 7（双目标构建与首屏瘦身）**：`ui/dist/index.html` 仅同步加载 `index` (`28.36 kB`) 与 `vendor-react` (`223.09 kB`)，零登录后业务分包预加载。
7. **Gate 8（真实 Chromium 11+ 屏遍历与 `--disable-gpu` VDI 降级）**：`web`（8+5 屏）与 `desktop`（9 屏）正常 GPU 峰值 WebGL2 `1 <= 10`，`--disable-gpu` 模式下 `maxWebGL2=0` 且 `SwitchField`/`SliderField`/`CheckboxField` 均可交互，零 `pageerror`。
8. **Gate 9（全栈编译态二进制端到端冒烟）**：编译态 `bin/voxd` + 真实 PG17 (`vox_e2e_app`) + Redis + `voxapp.Bridge`（P-256 + P0 CA Pin + Go WSS `conn_id` + SIP-over-WSS `REGISTER`/`INVITE` + ESL `uuid_break`/`originate`/`uuid_bridge` + Wails 嵌入式 `AssetServer` `/` `200`）全链路通过。
9. **Gate 10.1（真实 `libonnxruntime` C ABI 实测）**：`TestRealLibONNXRuntimeMultiTensorSileroVADABI` 加载真实 `/tmp/ort-test/lib/libonnxruntime.dylib` (`1.19.2`) 运行多张量 Silero VAD v5 图，断言 `UsingNativeORT() == true` 且零 `SIGSEGV`。
10. **Gate 10.2 & 10.3（全双工音频/回声守卫/沙盒鉴权/指标与编排验证）**：`TestEchoBargeGuardRejectsLowEchoAndAllowsLoudHumanBargeIn`、`TestSupervisorAutoReconnectAndEventDispatch`、`TestWave4DualKeyMetricsDiskGuardAndMediaWSE2E`、`softphone.test.ts` 全绿；编译态 `bin/voxd` 实测 `:8090/metrics` 输出 Prometheus 指标、`:18080/internal/sandbox/register` 无令牌 `401` / 有效 `X-Vox-Runner-Token` `200`；`deploy/{onprem,cloud}/compose.yaml` `config` 与 `sh -n deploy/onprem/install.sh` 均通过。

---

## 3. 生产发布前外部依赖事项（需企业运维侧对接）

- 运营商真实 SIP Trunk 实网互通（早媒体 `183`/传真/彩铃/DTMF RFC2833 实测）与云端计费对账平台对接。
- macOS Notarization / Windows Authenticode 客户端代码签名、企业 Git 远端仓库托管与 CI/CD 流水线。
