# 01-db-store：PG17 19 表精确 DDL 蓝图、分区无损升级与 `internal/store` 接口契约

> **所属总纲**：根目录 `SPEC.md` · 调度宪章：`specs/00-index.md`  
> **独占写入责任方**：**Wave 0 `Lead`**（写 `migrations/002_auth.sql` 与 `internal/store/*`）；Wave 1 `Lane A / B / C` 只读调用本契约冻结的 Go 方法签名。  
> **门禁铁律**：`migrations/` 与 `internal/store/` 属 `scripts/lint.sh` **Gate-1 + Gate-2 + Gate-4** 严管区——所有文件名 `<= 20` 字符（故迁移文件精确命名为 `migrations/002_auth.sql`），SQL 与 Go 注释中 **100% 严禁出现任何医疗专属中英文词汇**，且必须 100% 保持 `internal/store/store_test.go` 既有 3 组集成测试原样零修改全绿通过！

---

## 一、PG17 四角色最小权限分离与连接池防串租户铁律

单实例 `paradedb/paradedb:v0.25.11-pg17` 承载 `tone` 与 `weknora` 两个逻辑隔离数据库。在 `tone` 库内通过四角色分权彻底根治“连接池带 `BYPASSRLS` 串库”与“全表 `FORCE RLS` 登录前自锁死”两大悖论：

| 数据库角色 | 登录与 RLS 属性 | 权限边界与强制约束 |
| :--- | :--- | :--- |
| `tone_migrator` | `NOLOGIN NOSUPERUSER NOBYPASSRLS` | `public` 下全部 19 张表与分区 Schema `tone_parts` 下全部月度/默认子表的唯一 DDL 属主（配 `FORCE ROW LEVEL SECURITY` 连属主亦受 RLS 约束） |
| `tone_definer` | `NOLOGIN NOSUPERUSER NOBYPASSRLS` | 受 RLS 约束的普通辅助存储过程属主 |
| `tone_sys` | **`NOLOGIN NOSUPERUSER BYPASSRLS`** | **严禁 `LOGIN`（外部 TCP 物理不可登录）**！仅作为第 四 节定义的 **9 个窄口 `SECURITY DEFINER` 受控函数**属主（全部锁定 `SET search_path = pg_catalog, public`），仅向 `tone_app` 授予 `EXECUTE` 权限 |
| `tone_app` | **`LOGIN NOSUPERUSER NOBYPASSRLS`** | `toned` 运行时业务连接池唯一登录角色：拥有 `public` 19 张表 `SELECT, INSERT, UPDATE, DELETE`（`audits` 表由内核触发器物理封死 `UPDATE/DELETE`）与 `outbox_id_seq` 权限；**显式执行 `REVOKE ALL ON SCHEMA tone_parts FROM PUBLIC, tone_app`**，物理阻断绕过分区父表直查子分区的越权通道 |

### `internal/store/db.go` 连接池强制生命周期钩子
1. **`AfterConnect` 自检硬断言**：每条物理连接建立后立即查询 `pg_catalog.pg_roles WHERE rolname = current_user`，若 `rolsuper == true` 或 `rolbypassrls == true`，立即关闭连接并返回致命配置错误拒绝启动 `toned`！
2. **`AfterRelease` 租户上下文擦除**：连接归还 `pgxpool.Pool` 前强制执行 `RESET app.tenant_id`，确保任何未走 `WithTx` 的裸读看到的行数恒为 `0`（已被 `store_test.go:171-177` 断言覆盖）。
3. **`WithTx(ctx, tenantID, fn)` 唯一事务入口**：首句执行 `SELECT set_config('app.tenant_id', $1, true)`（事务本地作用域 `is_local = true`）。

---

## 二、`migrations/002_auth.sql` 共址分区无损影子置换算法（复议 A 终裁）

由于 `internal/store/db.go:108-138` 的 `Migrate()` 在同一事务内依次执行 `001_init.sql` 与 `002_auth.sql`，而 `001_init.sql` 已建出普通堆表 `calls` 与 `utterances` 并挂载了 `utterances(:219)`、`records(:232)`、`briefs(:247)` 三条双列复合外键，`002_auth.sql` 必须严格按以下 **7 步单事务无损影子置换序** 执行：

1. **创建分区 Schema 与纯 SQL `tone_id7()` 函数**：
   - `CREATE SCHEMA IF NOT EXISTS tone_parts AUTHORIZATION tone_migrator;`
   - `REVOKE ALL ON SCHEMA tone_parts FROM PUBLIC;`（并在 `EnsureAppRole` 中显式 `REVOKE ALL ON SCHEMA tone_parts FROM <app_role>`）。
   - `tone_id7() RETURNS TEXT`：纯 SQL/PLpgSQL 生成**标准 36 位小写 RFC 9562 UUIDv7 文本**（格式 `'xxxxxxxx-xxxx-7xxx-yxxx-xxxxxxxxxxxx'`，前 48 bit 为大端 Unix 毫秒时间戳，使用 `pg_catalog.gen_random_bytes` 或 `gen_random_uuid` 随机熵源）。其 ASCII 字典序在 `[ '00000000-...', 'ffffffff-...' )` 区间内严格等价于毫秒时间先后序；而 `store_test.go:230,267` 写入的 `'call_iso_01'`、`'call_ev_01'` 首字符 `'c' > '0'`，与近百年 UUIDv7 前缀 `'01...'` 物理不相交，自动落入 `*_default` 兜底分区！
2. **原地扩展存量非分区表增量列（`ADD COLUMN IF NOT EXISTS`，100% 保持原默认值兼容性）**：
   - `tenants`：新增 `code TEXT UNIQUE`、`balance_micros BIGINT NOT NULL DEFAULT 0`、`frozen_micros BIGINT NOT NULL DEFAULT 0`、`credit_micros BIGINT NOT NULL DEFAULT 0`、`monthly_used_micros BIGINT NOT NULL DEFAULT 0`、`monthly_cap_micros BIGINT NOT NULL DEFAULT 0`、`kb_space_id BIGINT NOT NULL DEFAULT 0`、`dek_wrap BYTEA`、`auth_ver INT NOT NULL DEFAULT 1`、`auth_cfg JSONB NOT NULL DEFAULT '{}'::jsonb`，加约束 `CHECK (frozen_micros >= 0 AND balance_micros + credit_micros >= frozen_micros)`；
   - `trunks`：新增 `auth_user TEXT UNIQUE`、`secret_enc BYTEA`；
   - `voices`：新增 `role TEXT NOT NULL DEFAULT 'tts_clone' CHECK (role IN ('tts_clone', 'verify_subject'))`、`embedding BYTEA`、`cosine_min REAL NOT NULL DEFAULT 0.78`、`auth_doc_hash TEXT NOT NULL DEFAULT ''`；
   - `schemas`：新增 `review_sig TEXT NOT NULL DEFAULT ''`；
   - `guards`：新增 `phase TEXT NOT NULL DEFAULT 'partial_asr' CHECK (phase IN ('partial_asr', 'final_asr', 'llm_out'))`、`aliases JSONB NOT NULL DEFAULT '[]'::jsonb`；
   - `routes`：新增 `did_verified BOOLEAN NOT NULL DEFAULT false`、`daily_limit INT NOT NULL DEFAULT 0`、`cooldown_until TIMESTAMPTZ`，加全局防抢注部分唯一索引 `CREATE UNIQUE INDEX IF NOT EXISTS idx_routes_verified_inbound_did ON routes (did) WHERE direction = 'inbound' AND did_verified = true AND enabled = true`；
   - `entries`：新增 `timezone TEXT NOT NULL DEFAULT 'Asia/Shanghai'`、`gate_mode TEXT NOT NULL DEFAULT 'open' CHECK (gate_mode IN ('open', 'voiceprint'))`、`voice_id TEXT`；
   - `briefs`：新增 `entry_id TEXT`、`kind TEXT NOT NULL DEFAULT 'postcall' CHECK (kind IN ('precall', 'postcall'))`、`claimed_by TEXT`、`claimed_until TIMESTAMPTZ`、`resolved_at TIMESTAMPTZ`；
   - `outbox`：放宽 `status` 检查约束支持 `'leased'`（`CHECK (status IN ('pending', 'leased', 'sent', 'failed'))`），新增 `leased_until TIMESTAMPTZ`。
3. **暂卸指向 `calls` 的 3 条双列复合外键与证据触发器，重命名旧堆表**：
   - `ALTER TABLE utterances DROP CONSTRAINT IF EXISTS utterances_tenant_id_call_id_fkey;`
   - `ALTER TABLE records DROP CONSTRAINT IF EXISTS records_tenant_id_call_id_fkey;`
   - `ALTER TABLE briefs DROP CONSTRAINT IF EXISTS briefs_tenant_id_call_id_fkey;`
   - `DROP TRIGGER IF EXISTS trg_records_evidence ON records;`
   - 将旧表及旧主键/普通索引重命名退位：`ALTER TABLE calls RENAME TO calls_heap;`、`ALTER TABLE utterances RENAME TO utterances_heap;`（同步 `ALTER INDEX IF EXISTS calls_pkey RENAME TO calls_heap_pkey;`、`utterances_pkey -> utterances_heap_pkey`、`idx_calls_tenant_created -> idx_calls_heap_created`、`idx_utterances_text_trgm -> idx_utterances_heap_trgm`）。
4. **重建共址范围分区父表 `calls` 与 `utterances`（100% 保持双列/三列 `TEXT` 复合主键）**：
   - `calls`：`PRIMARY KEY (tenant_id, id)`，**`PARTITION BY RANGE (id)`**（保留 `001_init.sql:183-204` 全量既有列，并新增 `wm_tag32 INT NOT NULL DEFAULT 0`、`gate_state TEXT NOT NULL DEFAULT 'open' CHECK (gate_state IN ('open', 'locked', 'verified'))`、`protected_meta JSONB NOT NULL DEFAULT '{}'::jsonb`、`lease_id TEXT NOT NULL DEFAULT ''`、`reserved_micros BIGINT NOT NULL DEFAULT 0`、`cost_micros BIGINT NOT NULL DEFAULT 0`、`seal_bits BIGINT NOT NULL DEFAULT 0`、`seal_manifest JSONB NOT NULL DEFAULT '{}'::jsonb`；加复合外键引用 `routes / trunks / entries`）；
   - `utterances`：**严格保持 `PRIMARY KEY (tenant_id, call_id, seq)`（零新增 `id` 列！）**，**`PARTITION BY RANGE (call_id)`**（保留 `001_init.sql:207-220` 全量既有列，新增 `speaker TEXT NOT NULL DEFAULT ''`、`interrupted BOOLEAN NOT NULL DEFAULT false`）。
5. **新建 4 张正交单字表 `users`、`devices`、`licenses`、`audits`（`audits` 按 `RANGE (id)` 分区）**。
6. **调用子分区工厂预建 `t-1 .. t+3` 共 5 个月度共址子分区 + `*_default` 默认分区（逐子表独立开 `ENABLE + FORCE RLS`）**，随后执行 `INSERT INTO calls SELECT ... FROM calls_heap;`、`INSERT INTO utterances SELECT ... FROM utterances_heap;`，再 `DROP TABLE utterances_heap, calls_heap;`。
7. **恢复 `DEFERRABLE INITIALLY IMMEDIATE` 双列外键与 `check_record_evidence()` 内核触发器**：
   - 在 `utterances`（`ON DELETE CASCADE`）、`records`（`ON DELETE RESTRICT`）、`briefs`（`ON DELETE CASCADE`）上重新绑回 `FOREIGN KEY (tenant_id, call_id) REFERENCES calls(tenant_id, id) DEFERRABLE INITIALLY IMMEDIATE`（声明为可延迟约束，专供跨月默认分区抽离回插事务无损执行！）；
   - 在 `records` 上重新挂载 `trg_records_evidence BEFORE INSERT OR UPDATE FOR EACH ROW EXECUTE FUNCTION check_record_evidence()`。

---

## 三、全量 19 张表精确字段契约总表（`tenant_id TEXT NOT NULL DEFAULT 'local'`）

### 3.1 新增 4 张核心安全与治理表完整 DDL 规格

#### 表 16：`users`（机构成员与平台运维账号表）
```sql
CREATE TABLE IF NOT EXISTS users (
    tenant_id       TEXT NOT NULL DEFAULT 'local' REFERENCES tenants(tenant_id) ON DELETE CASCADE,
    id              TEXT NOT NULL DEFAULT ('usr_' || tone_id7()),
    login           TEXT NOT NULL,
    email           TEXT NOT NULL DEFAULT '',
    name            TEXT NOT NULL,
    pwd_hash        TEXT NOT NULL DEFAULT '', -- Argon2id (m=65536, t=3, p=4); 空串仅限纯外部 SSO 账号
    role            TEXT NOT NULL CHECK (role IN ('super_admin', 'org_admin', 'supervisor', 'agent', 'auditor')),
    totp_enc        BYTEA,                    -- DEK_db 信封加密 TOTP 种子 (AAD = 'users|'||tenant_id||'|'||id)
    must_change_pwd BOOLEAN NOT NULL DEFAULT true,
    allowed_rooms   TEXT[] NOT NULL DEFAULT ARRAY[]::TEXT[],
    status          TEXT NOT NULL DEFAULT 'active' CHECK (status IN ('active', 'locked', 'disabled')),
    auth_ver        INT NOT NULL DEFAULT 1,
    failed_cnt      SMALLINT NOT NULL DEFAULT 0,
    locked_until    TIMESTAMPTZ,
    last_login_at   TIMESTAMPTZ,
    created_at      TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    updated_at      TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    PRIMARY KEY (tenant_id, id),
    UNIQUE (tenant_id, login),
    -- 私有化 local 租户在数据库内核层物理禁绝 super_admin 角色
    CONSTRAINT chk_no_local_super_admin CHECK (NOT (tenant_id = 'local' AND role = 'super_admin'))
);
```

#### 表 17：`devices`（共享工位物理终端与还原型 VDI 槽位表 —— 复议 B & C 终裁）
```sql
CREATE TABLE IF NOT EXISTS devices (
    tenant_id       TEXT NOT NULL DEFAULT 'local' REFERENCES tenants(tenant_id) ON DELETE CASCADE,
    id              TEXT NOT NULL DEFAULT ('dev_' || tone_id7()),
    kind            TEXT NOT NULL DEFAULT 'physical' CHECK (kind IN ('physical', 'vdi_ephemeral')),
    slot_key        TEXT NOT NULL,            -- 物理机为 hex(pub_key_sha256)；VDI 为 hex(sha256(pool_id||client_hw_id))
    active_user_id  TEXT,                     -- 可空！支持多班倒在同台受信主机交接班切号，无 1:1 绑死约束
    label           TEXT NOT NULL DEFAULT '',
    os_info         TEXT NOT NULL DEFAULT '',
    pub_key         BYTEA NOT NULL,           -- ECDSA P-256 SPKI DER 公钥 (65B uncompressed / 91B DER)
    fp_sha256       BYTEA NOT NULL,           -- 32B 硬件稳定锚点摘要
    rt_sha256       BYTEA,                    -- 当前当班会话 Refresh Token SHA-256 (锁屏/切号/吊销立清)
    last_ip         TEXT NOT NULL DEFAULT '',
    sess_ver        INT NOT NULL DEFAULT 1,
    status          TEXT NOT NULL DEFAULT 'pending' CHECK (status IN ('pending', 'active', 'revoked')),
    approved_by     TEXT NOT NULL DEFAULT '',
    last_seen_at    TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    revoked_at      TIMESTAMPTZ,
    created_at      TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    updated_at      TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    PRIMARY KEY (tenant_id, id),
    UNIQUE (tenant_id, slot_key),
    UNIQUE (tenant_id, pub_key),
    FOREIGN KEY (tenant_id, active_user_id) REFERENCES users(tenant_id, id) ON DELETE SET NULL
);
```

#### 表 18：`licenses`（离线 `.lic` 硬件耦合证书与 `ClampClock` 水位表）
```sql
CREATE TABLE IF NOT EXISTS licenses (
    tenant_id       TEXT NOT NULL DEFAULT 'local' REFERENCES tenants(tenant_id) ON DELETE CASCADE,
    id              TEXT NOT NULL DEFAULT ('lic_' || tone_id7()),
    serial_no       TEXT NOT NULL UNIQUE,
    profile         TEXT NOT NULL DEFAULT 'baremetal' CHECK (profile IN ('baremetal', 'virtualized', 'cloud')),
    tag16           INT NOT NULL DEFAULT 0 CHECK (tag16 BETWEEN 0 AND 65535),
    max_devices     INT NOT NULL DEFAULT 10 CHECK (max_devices >= 1),
    vdi_slots       INT NOT NULL DEFAULT 0 CHECK (vdi_slots >= 0 AND vdi_slots <= max_devices),
    max_seats       INT NOT NULL DEFAULT 5 CHECK (max_seats >= 1 AND max_seats <= max_devices),
    max_lines       INT NOT NULL DEFAULT 30 CHECK (max_lines >= 1),
    packs           TEXT[] NOT NULL DEFAULT ARRAY['default']::TEXT[],
    raw_blob        BYTEA NOT NULL,
    sig_ed25519     BYTEA NOT NULL,
    issued_at       TIMESTAMPTZ NOT NULL,
    expires_at      TIMESTAMPTZ NOT NULL,
    grace_until     TIMESTAMPTZ,              -- 虚拟化迁移 72h 漂移宽限到期时刻
    max_seen_at     TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    clock_skew      BOOLEAN NOT NULL DEFAULT false,
    status          TEXT NOT NULL DEFAULT 'active' CHECK (status IN ('active', 'grace', 'restricted', 'revoked')),
    created_at      TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    updated_at      TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    PRIMARY KEY (tenant_id, id)
);
```

#### 表 19：`audits`（按月范围分区、链式哈希追加写防删改审计表）
```sql
CREATE TABLE IF NOT EXISTS audits (
    tenant_id       TEXT NOT NULL DEFAULT 'local',
    id              TEXT NOT NULL DEFAULT tone_id7(), -- 36 位小写 UUIDv7 TEXT，直接支持月度范围分区
    actor_id        TEXT NOT NULL,
    actor_role      TEXT NOT NULL,
    device_id       TEXT NOT NULL DEFAULT '',
    auth_factor     TEXT NOT NULL DEFAULT 'pop',     -- 'pop' | 'web_emergency_mfa' | 'system_definer'
    action          TEXT NOT NULL,
    target_kind     TEXT NOT NULL,
    target_id       TEXT NOT NULL DEFAULT '',
    ip_addr         TEXT NOT NULL DEFAULT '',
    detail          JSONB NOT NULL DEFAULT '{}'::jsonb,
    prev_hash       BYTEA NOT NULL DEFAULT '\x'::bytea,
    row_hash        BYTEA NOT NULL DEFAULT '\x'::bytea,
    created_at      TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    PRIMARY KEY (tenant_id, id)
) PARTITION BY RANGE (id);

-- 内核级不可变铁锁：连 org_admin 与 super_admin 亦物理禁止 UPDATE 或 DELETE 任何 1 行审计记录
CREATE OR REPLACE FUNCTION deny_audit_mutation() RETURNS TRIGGER LANGUAGE plpgsql AS $$
BEGIN
    RAISE EXCEPTION 'audit_immutable_violation: UPDATE and DELETE on audits are physically forbidden';
END;
$$;
CREATE TRIGGER trg_audits_immutable
    BEFORE UPDATE OR DELETE ON audits
    FOR EACH ROW EXECUTE FUNCTION deny_audit_mutation();
```

---

## 四、`tone_sys` 九大受控 `SECURITY DEFINER` 窄函数精确契约

全部 9 个函数均由 `tone_sys`（`NOLOGIN BYPASSRLS`）拥有，强制声明 `SECURITY DEFINER SET search_path = pg_catalog, public`，且凡涉及跨租户状态变更者必须在函数体同一 SQL 事务内强制 `INSERT INTO public.audits`，使“无审计特权操作”在物理上不可达：

1. **`sys_auth_lookup(p_tenant_code TEXT, p_login TEXT)`**：登录前置根据租户 `tenant_id` 或短码 `code` + 工号 `login` 单行定位 `(tenant_id, user_id, pwd_hash, role, status, auth_ver, must_change_pwd, totp_enc, locked_until, edition, tenant_status)`；若输错口令由配套 `sys_auth_record_failure(p_tenant_id, p_user_id)` 递增 `failed_cnt`（满 5 次仅锁该 `user_id` `15m`，严禁封锁医院共享 NAT IP）。
2. **`sys_device_verify(p_tenant_id TEXT, p_device_id TEXT)`**：握手、刷新与 `X-Tone-PoP` 验签前置核查 `(kind, slot_key, active_user_id, pub_key, rt_sha256, sess_ver, status)`。
3. **`sys_vdi_rebind_slot(p_tenant_id TEXT, p_slot_key TEXT, p_new_pub BYTEA, p_fp BYTEA, p_ip TEXT, p_is_slot_live BOOLEAN)`**：还原型 VDI 原子换绑函数——加 `FOR UPDATE` 行锁检查：① 该租户当前 `COUNT(*) WHERE kind='vdi_ephemeral' AND status='active'` 未超 `licenses.vdi_slots` 且总 `active` 设备未超 `max_devices`；② **若 `p_is_slot_live == true`（Go 层核实 Redis/WSS 该槽仍有存活会话或 `<90s` 心跳），函数立即写入高危越权 `audits` 并抛错 `vdi_slot_busy`（HTTP `409`）**；③ 仅当槽位确已离线超时，原地更新 `pub_key = p_new_pub, rt_sha256 = NULL, active_user_id = NULL, sess_ver = sess_ver + 1, last_ip = p_ip` 并记 `audits`。
4. **`sys_sync_license(p_tenant_id TEXT, p_wall_now TIMESTAMPTZ, p_mono_delta_ms BIGINT)`**：执行 `ClampClock`——若 `p_wall_now > max_seen_at + (p_mono_delta_ms || ' milliseconds')::interval + INTERVAL '10 minutes'`，拒更 `max_seen_at` 并返回 `clock_poison_rejected = true`；若 `p_wall_now + INTERVAL '10 minutes' < max_seen_at`，置 `clock_skew = true` 进入 `L3` 仅限呼出保护态；否则平滑推进 `max_seen_at`。
5. **`sys_provision_tenant(...)` & `sys_ops_suspend_tenant(p_actor_id TEXT, p_target_tid TEXT, p_reason TEXT)`**：M2 平台超管实名开户与涉诈秒级封停（同事务置 `tenants.status='suspended', auth_ver = auth_ver + 1` 并内联写平台与目标租户双份 `audits`）。
6. **`sys_resolve_sip_trunk(p_auth_user TEXT)` & `sys_resolve_inbound_did(p_did TEXT)`**：供 Kamailio / FreeSWITCH ESL 呼入尚未携带 `tenant_id` 时反查归属 `(tenant_id, route_id, trunk_id)`。
7. **`sys_lease_outbox_batch(p_limit INT, p_lease_ms BIGINT)`**：后台 `outbox` 轮询器按 `FOR UPDATE SKIP LOCKED` 跨活跃租户批量认领待发事件。
8. **`sys_billing_reap_expired_leases(p_stale_sec INT)`**：每 `30s` 扫描超过 `90s` 未续租的崩溃节点孤儿通话预冻结款，原子退回 `tenants.frozen_micros` 并记 `audits`。
9. **`sys_ensure_monthly_partitions(p_months_ahead INT DEFAULT 3)`（复议 A 防死锁核心函数）**：
   - 计算 `[date_trunc('month', NOW()) - 1 month .. + p_months_ahead months]` 每个自然月起止毫秒时间戳对应的 36 位最小/最大小写 UUIDv7 边界 `[$low, $high)`（例如 `2026-12-01T00:00:00Z` -> `'01938076-8000-7000-8000-000000000000'`）；
   - 对 `calls`、`utterances`、`audits` 每个缺失的月份子表 `tone_parts.<tbl>_YYYY_MM`，在同一事务内依次执行：
     1. `SET CONSTRAINTS ALL DEFERRED;`（使 `utterances/records/briefs` 指向 `calls` 的外键推迟到事务末尾校验）；
     2. `CREATE TEMP TABLE _moved_<tbl> ON COMMIT DROP AS WITH d AS (DELETE FROM tone_parts.<tbl>_default WHERE <part_key> >= $low AND <part_key> < $high RETURNING *) SELECT * FROM d;`（先清空默认分区内任何可能冲突的滞留行）；
     3. `CREATE TABLE tone_parts.<tbl>_YYYY_MM PARTITION OF public.<tbl> FOR VALUES FROM ($low) TO ($high);`
     4. **`ALTER TABLE tone_parts.<tbl>_YYYY_MM OWNER TO tone_migrator; ALTER TABLE tone_parts.<tbl>_YYYY_MM ENABLE ROW LEVEL SECURITY; ALTER TABLE tone_parts.<tbl>_YYYY_MM FORCE ROW LEVEL SECURITY; CREATE POLICY <tbl>_YYYY_MM_rls ON tone_parts.<tbl>_YYYY_MM USING (tenant_id = current_setting('app.tenant_id', true)) WITH CHECK (tenant_id = current_setting('app.tenant_id', true));`**
     5. `INSERT INTO public.<tbl> SELECT * FROM _moved_<tbl>;`（自动路由回新建月度子表，提交时延迟外键校验 100% 闭合！）。

---

## 五、`internal/store` 冻结 Go 接口签名清单（Wave 1 跨泳道契约）

1. **存量 15 表方法签名 100% 保持不变（严禁改动入参出参破坏存量调用方与 `store_test.go`）**：
   - `New(pool *pgxpool.Pool) (*Store, error)` / `Open(ctx context.Context, dsn string) (*Store, error)` / `WithTx(ctx context.Context, tenantID string, fn func(pgx.Tx) error) error` / `Migrate(ctx context.Context, adminPool *pgxpool.Pool) error` / `EnsureAppRole(ctx context.Context, adminPool *pgxpool.Pool, roleName, password string) error`
   - `UpsertTenant`, `UpsertTrunk`, `UpsertSpeechCfg`, `UpsertVoice`, `PutSchema`, `PutGuard`, `BindRoute`, `UpsertEntry`, `FindEntries`, `UpsertResource`, `GetSchedules`, `PutSchedule`, `CreateCall`（当 `in.ID` 为非空 UUIDv7 时自动计算填充 `wm_tag32 = int32(binary.BigEndian.Uint32(sha256(tid+"|"+id)[:4]))`）, `ListCalls`, `AppendUtterance`, `SaveRecord`, `SaveBrief`, `EnqueueOutbox`, `ClaimOutbox`, `MarkOutboxSent`, `MarkOutboxFailed`。
2. **Wave 0 在 `internal/store/auth.go` 新增并冻结的方法签名（供 Lane A/B/C 直接调用）**：
   - **认证与用户管理**：
     - `AuthLookup(ctx context.Context, tenantCodeOrID, login string) (AuthCandidate, error)`（底层调 `tone_sys.sys_auth_lookup`）
     - `RecordAuthFailure(ctx context.Context, tenantID, userID string, lockDur time.Duration) (int, error)`
     - `BootstrapFirstAdmin(ctx context.Context, tenantID string, admin User, lic License) error`（单事务创建首任 `org_admin` + 写入 `licenses` + 写 `audits`）
     - `CreateUser(ctx context.Context, tenantID string, in User) (User, error)`
     - `UpdateUser(ctx context.Context, tenantID string, in UserPatch) (User, error)`（冻结/改密自动执行 `auth_ver = auth_ver + 1` 并清空该用户所有 `devices.rt_sha256`）
     - `ListUsers(ctx context.Context, tenantID string, filter UserFilter) ([]User, error)`
   - **硬件设备、还原型 VDI 槽位与会话旋转**：
     - `VerifyDevice(ctx context.Context, tenantID, deviceID string) (Device, error)`
     - `EnrollPhysicalDevice(ctx context.Context, tenantID string, in DeviceEnroll) (Device, error)`（受 `max_devices` 总额度约束，支持可选 `replace_device_id` 单事务原子置换闲置旧机）
     - `RebindVDISlot(ctx context.Context, tenantID string, in VDIRebind, isSlotLive bool) (Device, error)`（底层调 `tone_sys.sys_vdi_rebind_slot`，活态冲突返 `ErrVDISlotBusy`）
     - `BindDeviceSession(ctx context.Context, tenantID, deviceID, userID string, rtSHA256 []byte, ip string) (int, error)`（登录、轮换 RT 或同机接班切号原子覆写 `active_user_id, rt_sha256, sess_ver`）
     - `ClearDeviceSession(ctx context.Context, tenantID, deviceID string) error`（登出、异机抢登驱逐或吊销清零 `active_user_id, rt_sha256`）
     - `RevokeDevice(ctx context.Context, tenantID, deviceID, actorID string) error`
     - `ListDevices(ctx context.Context, tenantID string) ([]Device, error)`
   - **许可证、微元预冻结账本与追加写审计**：
     - `UpsertLicense(ctx context.Context, tenantID string, in License) (License, error)`
     - `SyncLicenseClock(ctx context.Context, tenantID string, wallNow time.Time, monoDeltaMS int64) (ClockSyncResult, error)`
     - `AcquireCallLease(ctx context.Context, tenantID, callID string, reserveMicros int64, emergencyExemption bool) (LeaseReceipt, error)`
     - `RenewCallLease(ctx context.Context, tenantID, callID string, addMicros int64, emergencyExemption bool) error`
     - `SettleCallLease(ctx context.Context, tenantID, callID string, actualMicros int64) error`
     - `AppendAudit(ctx context.Context, tenantID string, in AuditEntry) error`（自动链接前序 `row_hash` 并调用 `RedactText` 脱敏 `detail`）
     - `ListAudits(ctx context.Context, tenantID string, filter AuditFilter) ([]AuditEntry, error)`
     - `EnsureMonthlyPartitions(ctx context.Context, monthsAhead int) error`
