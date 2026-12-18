package trunk

import (
	"bufio"
	"context"
	"crypto/sha1"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"math"
	"net"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/jackc/pgx/v5"

	"tone/internal/store"
)

const (
	DenyMaxLines       DenyCode = "MAX_LINES_LIMIT"
	DenyRouteCooldown  DenyCode = "ROUTE_COOLDOWN"
	DenyDeptInboundCap DenyCode = "DEPT_INBOUND_LIMIT"

	defaultLeaseTTL   = 30 * time.Minute
	defaultWindowSize = 30
	defaultCooldown   = 30 * time.Minute
)

var (
	ErrRedisClosed   = errors.New("trunk: redis client closed")
	ErrRedisProtocol = errors.New("trunk: invalid resp2 frame")
)

// Single atomic Lua script keyed under {trunk:<id>} Hash Tag.
// KEYS: [1] lines ZSET, [2] trunk 1s CPS ZSET, [3] number 1s CPS ZSET, [4] number 24h ZSET, [5] route cooldown STRING
// ARGV: [1] nowMs, [2] leaseExpireMs, [3] callID, [4] maxLines, [5] maxTrunkCPS, [6] maxNumberCPS, [7] max24h, [8] minGapMs, [9] inboundResv
const luaAcquireTrunkSlot = `
local nowMs = tonumber(ARGV[1])
local expMs = tonumber(ARGV[2])
local callID = ARGV[3]
local maxLines = tonumber(ARGV[4])
local maxTCPS = tonumber(ARGV[5])
local maxNCPS = tonumber(ARGV[6])
local max24h = tonumber(ARGV[7])
local minGapMs = tonumber(ARGV[8])
local inboundResv = tonumber(ARGV[9]) or 0

local effectiveMax = maxLines
if maxLines > 0 then
	local resv = inboundResv
	if resv < 0 then
		resv = 0
	end
	if resv >= maxLines then
		resv = maxLines - 1
	end
	effectiveMax = maxLines - resv
end

redis.call('ZREMRANGEBYSCORE', KEYS[1], '-inf', nowMs)
local activeLines = redis.call('ZCARD', KEYS[1])
if effectiveMax > 0 and activeLines >= effectiveMax then
	return {0, 'MAX_LINES_LIMIT', activeLines, 0}
end

local coolRaw = redis.call('GET', KEYS[5])
if coolRaw then
	local coolUntil = tonumber(coolRaw)
	if coolUntil and coolUntil > nowMs then
		return {0, 'ROUTE_COOLDOWN', activeLines, coolUntil - nowMs}
	end
end

redis.call('ZREMRANGEBYSCORE', KEYS[3], '-inf', nowMs - 1000)
local n1s = redis.call('ZCARD', KEYS[3])
if maxNCPS > 0 and n1s >= maxNCPS then
	return {0, 'NUMBER_CPS_LIMIT', activeLines, 1000}
end

redis.call('ZREMRANGEBYSCORE', KEYS[4], '-inf', nowMs - 86400000)
local n24 = redis.call('ZCARD', KEYS[4])
if max24h > 0 and n24 >= max24h then
	return {0, 'NUMBER_24H_CAP', activeLines, n24}
end

if minGapMs > 0 and n24 > 0 then
	local last = redis.call('ZRANGE', KEYS[4], -1, -1, 'WITHSCORES')
	if #last >= 2 then
		local lastMs = tonumber(last[2])
		if lastMs and (nowMs - lastMs) < minGapMs then
			return {0, 'NUMBER_COOLDOWN', activeLines, minGapMs - (nowMs - lastMs)}
		end
	end
end

redis.call('ZREMRANGEBYSCORE', KEYS[2], '-inf', nowMs - 1000)
local t1s = redis.call('ZCARD', KEYS[2])
if maxTCPS > 0 and t1s >= maxTCPS then
	return {0, 'TRUNK_CPS_LIMIT', activeLines, 1000}
end

local seqMember = tostring(nowMs) .. ':' .. callID
redis.call('ZADD', KEYS[1], expMs, callID)
redis.call('ZADD', KEYS[2], nowMs, seqMember)
redis.call('ZADD', KEYS[3], nowMs, seqMember)
redis.call('ZADD', KEYS[4], nowMs, seqMember)
redis.call('PEXPIRE', KEYS[1], 7200000)
redis.call('PEXPIRE', KEYS[2], 5000)
redis.call('PEXPIRE', KEYS[3], 5000)
redis.call('PEXPIRE', KEYS[4], 86460000)

return {1, 'OK', activeLines + 1, n24 + 1}
`

// KEYS: [1] lines ZSET, [2] inbound lines ZSET, [3] inbound call->dept HASH, [4] per-dept inbound ZSET
// ARGV: [1] nowMs, [2] leaseExpireMs, [3] callID, [4] maxLines, [5] deptMaxInbound, [6] deptID
const luaAcquireInboundSlot = `
local nowMs = tonumber(ARGV[1])
local expMs = tonumber(ARGV[2])
local callID = ARGV[3]
local maxLines = tonumber(ARGV[4])
local deptMax = tonumber(ARGV[5])
local deptID = ARGV[6]

redis.call('ZREMRANGEBYSCORE', KEYS[1], '-inf', nowMs)
local activeLines = redis.call('ZCARD', KEYS[1])
if maxLines > 0 and activeLines >= maxLines then
	return {0, 'MAX_LINES_LIMIT', activeLines, 0}
end

redis.call('ZREMRANGEBYSCORE', KEYS[2], '-inf', nowMs)
redis.call('ZREMRANGEBYSCORE', KEYS[4], '-inf', nowMs)
local deptActive = redis.call('ZCARD', KEYS[4])
if deptMax > 0 and deptActive >= deptMax then
	return {0, 'DEPT_INBOUND_LIMIT', activeLines, deptActive}
end

redis.call('ZADD', KEYS[1], expMs, callID)
redis.call('ZADD', KEYS[2], expMs, callID)
redis.call('ZADD', KEYS[4], expMs, callID)
redis.call('HSET', KEYS[3], callID, deptID)
redis.call('PEXPIRE', KEYS[1], 7200000)
redis.call('PEXPIRE', KEYS[2], 7200000)
redis.call('PEXPIRE', KEYS[3], 7200000)
redis.call('PEXPIRE', KEYS[4], 7200000)

return {1, 'OK', activeLines + 1, deptActive + 1}
`

// KEYS: [1] lines ZSET, [2] inbound lines ZSET, [3] inbound call->dept HASH
// ARGV: [1] callID, [2] deptInPrefix ({trunk:<id>}:dept_in:)
const luaReleaseTrunkSlot = `
local callID = ARGV[1]
local deptPrefix = ARGV[2]
local removed = redis.call('ZREM', KEYS[1], callID)
redis.call('ZREM', KEYS[2], callID)
local deptID = redis.call('HGET', KEYS[3], callID)
if deptID and deptID ~= '' then
	redis.call('ZREM', deptPrefix .. deptID, callID)
	redis.call('HDEL', KEYS[3], callID)
end
return removed
`

// KEYS: [1] lines ZSET, [2] inbound lines ZSET
// ARGV: [1] nowMs
const luaTrunkActiveCounts = `
local nowMs = tonumber(ARGV[1])
redis.call('ZREMRANGEBYSCORE', KEYS[1], '-inf', nowMs)
redis.call('ZREMRANGEBYSCORE', KEYS[2], '-inf', nowMs)
local total = redis.call('ZCARD', KEYS[1])
local inbound = redis.call('ZCARD', KEYS[2])
if inbound > total then
	inbound = total
end
return {total, inbound, total - inbound}
`

const luaHealTrunkLines = `
local nowMs = tonumber(ARGV[1])
redis.call('ZREMRANGEBYSCORE', KEYS[1], '-inf', nowMs)
local added = 0
for i = 2, #ARGV, 2 do
	local callID = ARGV[i]
	local expMs = tonumber(ARGV[i + 1])
	if callID and expMs and expMs > nowMs then
		redis.call('ZADD', KEYS[1], expMs, callID)
		added = added + 1
	end
end
redis.call('PEXPIRE', KEYS[1], 7200000)
return added
`

func sha1Hex(s string) string {
	sum := sha1.Sum([]byte(s))
	return hex.EncodeToString(sum[:])
}

type respVal struct {
	kind  byte // '+', '-', ':', '$', '*'
	str   string
	num   int64
	isNil bool
	arr   []respVal
}

// RESPClient is a pooled stdlib TCP RESP2 Redis client supporting AUTH, EVALSHA, EVAL, and PSETEX.
type RESPClient struct {
	addr     string
	password string
	db       int
	mu       sync.Mutex
	conns    []net.Conn
	closed   bool
}

// NewRESPClient initializes a lightweight RESP2 Redis connection pool targeting addr.
func NewRESPClient(addr, password string, db int) *RESPClient {
	return &RESPClient{
		addr:     strings.TrimSpace(addr),
		password: password,
		db:       db,
	}
}

func (c *RESPClient) acquireConn(ctx context.Context) (net.Conn, error) {
	c.mu.Lock()
	if c.closed {
		c.mu.Unlock()
		return nil, ErrRedisClosed
	}
	if n := len(c.conns); n > 0 {
		conn := c.conns[n-1]
		c.conns = c.conns[:n-1]
		c.mu.Unlock()
		return conn, nil
	}
	c.mu.Unlock()

	dialer := &net.Dialer{Timeout: 3 * time.Second}
	conn, err := dialer.DialContext(ctx, "tcp", c.addr)
	if err != nil {
		return nil, err
	}
	if c.password != "" {
		if _, err := execConn(ctx, conn, "AUTH", c.password); err != nil {
			_ = conn.Close()
			return nil, err
		}
	}
	if c.db > 0 {
		if _, err := execConn(ctx, conn, "SELECT", strconv.Itoa(c.db)); err != nil {
			_ = conn.Close()
			return nil, err
		}
	}
	return conn, nil
}

func (c *RESPClient) releaseConn(conn net.Conn, broken bool) {
	if conn == nil {
		return
	}
	if broken {
		_ = conn.Close()
		return
	}
	c.mu.Lock()
	if c.closed || len(c.conns) >= 16 {
		c.mu.Unlock()
		_ = conn.Close()
		return
	}
	c.conns = append(c.conns, conn)
	c.mu.Unlock()
}

// Close shuts down all pooled Redis connections.
func (c *RESPClient) Close() error {
	if c == nil {
		return nil
	}
	c.mu.Lock()
	c.closed = true
	conns := c.conns
	c.conns = nil
	c.mu.Unlock()
	for _, conn := range conns {
		_ = conn.Close()
	}
	return nil
}

// Do executes an arbitrary Redis command using RESP2 arrays.
func (c *RESPClient) Do(ctx context.Context, args ...string) (respVal, error) {
	conn, err := c.acquireConn(ctx)
	if err != nil {
		return respVal{}, err
	}
	val, err := execConn(ctx, conn, args...)
	broken := err != nil && !strings.HasPrefix(err.Error(), "redis:")
	c.releaseConn(conn, broken)
	return val, err
}

// EvalSHA executes a cached Lua script by SHA1 and falls back transparently to EVAL on NOSCRIPT.
func (c *RESPClient) EvalSHA(ctx context.Context, sha, script string, keys, args []string) (respVal, error) {
	callArgs := make([]string, 0, 3+len(keys)+len(args))
	callArgs = append(callArgs, "EVALSHA", sha, strconv.Itoa(len(keys)))
	callArgs = append(callArgs, keys...)
	callArgs = append(callArgs, args...)

	val, err := c.Do(ctx, callArgs...)
	if err != nil && strings.Contains(err.Error(), "NOSCRIPT") {
		evalArgs := make([]string, 0, 3+len(keys)+len(args))
		evalArgs = append(evalArgs, "EVAL", script, strconv.Itoa(len(keys)))
		evalArgs = append(evalArgs, keys...)
		evalArgs = append(evalArgs, args...)
		return c.Do(ctx, evalArgs...)
	}
	return val, err
}

func execConn(ctx context.Context, conn net.Conn, args ...string) (respVal, error) {
	if deadline, ok := ctx.Deadline(); ok {
		_ = conn.SetDeadline(deadline)
	} else {
		_ = conn.SetDeadline(time.Now().Add(3 * time.Second))
	}
	defer func() {
		_ = conn.SetDeadline(time.Time{})
	}()

	var buf strings.Builder
	buf.WriteByte('*')
	buf.WriteString(strconv.Itoa(len(args)))
	buf.WriteString("\r\n")
	for _, a := range args {
		buf.WriteByte('$')
		buf.WriteString(strconv.Itoa(len(a)))
		buf.WriteString("\r\n")
		buf.WriteString(a)
		buf.WriteString("\r\n")
	}
	if _, err := io.WriteString(conn, buf.String()); err != nil {
		return respVal{}, err
	}

	br := bufio.NewReader(conn)
	val, err := readRESP(br)
	if err != nil {
		return respVal{}, err
	}
	if val.kind == '-' {
		return val, fmt.Errorf("redis: %s", val.str)
	}
	return val, nil
}

func readRESP(br *bufio.Reader) (respVal, error) {
	line, err := br.ReadString('\n')
	if err != nil {
		return respVal{}, err
	}
	if len(line) < 3 || line[len(line)-2] != '\r' {
		return respVal{}, ErrRedisProtocol
	}
	body := line[1 : len(line)-2]
	switch line[0] {
	case '+', '-':
		return respVal{kind: line[0], str: body}, nil
	case ':':
		n, pErr := strconv.ParseInt(body, 10, 64)
		if pErr != nil {
			return respVal{}, ErrRedisProtocol
		}
		return respVal{kind: ':', num: n}, nil
	case '$':
		n, pErr := strconv.Atoi(body)
		if pErr != nil {
			return respVal{}, ErrRedisProtocol
		}
		if n < 0 {
			return respVal{kind: '$', isNil: true}, nil
		}
		raw := make([]byte, n+2)
		if _, rErr := io.ReadFull(br, raw); rErr != nil {
			return respVal{}, rErr
		}
		return respVal{kind: '$', str: string(raw[:n])}, nil
	case '*':
		n, pErr := strconv.Atoi(body)
		if pErr != nil {
			return respVal{}, ErrRedisProtocol
		}
		if n < 0 {
			return respVal{kind: '*', isNil: true}, nil
		}
		arr := make([]respVal, n)
		for i := 0; i < n; i++ {
			el, eErr := readRESP(br)
			if eErr != nil {
				return respVal{}, eErr
			}
			arr[i] = el
		}
		return respVal{kind: '*', arr: arr}, nil
	default:
		return respVal{}, ErrRedisProtocol
	}
}

// TrunkQuota configures Redis single-Lua {trunk:<id>} rate & concurrency limits.
type TrunkQuota struct {
	MaxLines       int
	InboundResv    int
	MaxTrunkCPS    int
	MaxNumberCPS   int
	MaxAttempts24h int
	MinRedialGap   time.Duration
	LeaseTTL       time.Duration
}

func clampInboundResv(maxLines, inboundResv int) int {
	if maxLines <= 0 || inboundResv <= 0 {
		return 0
	}
	if inboundResv >= maxLines {
		return maxLines - 1
	}
	return inboundResv
}

// ActiveCallLease represents a dialing/active PG call record used to self-heal Redis ZSET leases after restart.
type ActiveCallLease struct {
	CallID    string
	ExpiresAt time.Time
}

// RedisGate enforces atomic multi-instance trunk line leases, dual-layer 1s CPS buckets, 24h retry cap,
// and route cooldowns via a single {trunk:<id>} Hash-Tag Lua script.
type RedisGate struct {
	client       *RESPClient
	acquireSHA   string
	acquireInSHA string
	releaseSHA   string
	healSHA      string
	countsSHA    string
}

// NewRedisGate constructs a RedisGate backed by client.
func NewRedisGate(client *RESPClient) *RedisGate {
	return &RedisGate{
		client:       client,
		acquireSHA:   sha1Hex(luaAcquireTrunkSlot),
		acquireInSHA: sha1Hex(luaAcquireInboundSlot),
		releaseSHA:   sha1Hex(luaReleaseTrunkSlot),
		healSHA:      sha1Hex(luaHealTrunkLines),
		countsSHA:    sha1Hex(luaTrunkActiveCounts),
	}
}

func trunkHashTag(trunkID string) string {
	return "{trunk:" + strings.TrimSpace(trunkID) + "}"
}

// ReserveOutbound atomically checks line lease capacity, route cooldown, per-number 1s CPS/24h/cooldown,
// and trunk 1s CPS via a single {trunk:<id>} Lua execution.
func (rg *RedisGate) ReserveOutbound(ctx context.Context, trunkID, routeID, callID, rawPhone string, q TrunkQuota, now time.Time) (Decision, error) {
	if rg == nil || rg.client == nil {
		return Decision{}, ErrRedisClosed
	}
	phone := normalizePhoneKey(rawPhone)
	if phone == "" {
		return Decision{Allowed: false, Code: DenyInvalidNumber}, nil
	}
	if now.IsZero() {
		now = time.Now()
	}
	ttl := q.LeaseTTL
	if ttl <= 0 {
		ttl = defaultLeaseTTL
	}

	tag := trunkHashTag(trunkID)
	keys := []string{
		tag + ":lines",
		tag + ":tcps",
		tag + ":ncps:" + phone,
		tag + ":n24h:" + phone,
		tag + ":cool:" + strings.TrimSpace(routeID),
	}
	nowMs := now.UnixMilli()
	expMs := now.Add(ttl).UnixMilli()
	resv := clampInboundResv(q.MaxLines, q.InboundResv)
	args := []string{
		strconv.FormatInt(nowMs, 10),
		strconv.FormatInt(expMs, 10),
		strings.TrimSpace(callID),
		strconv.Itoa(q.MaxLines),
		strconv.Itoa(q.MaxTrunkCPS),
		strconv.Itoa(q.MaxNumberCPS),
		strconv.Itoa(q.MaxAttempts24h),
		strconv.FormatInt(q.MinRedialGap.Milliseconds(), 10),
		strconv.Itoa(resv),
	}

	val, err := rg.client.EvalSHA(ctx, rg.acquireSHA, luaAcquireTrunkSlot, keys, args)
	if err != nil {
		return Decision{}, err
	}
	if val.kind != '*' || len(val.arr) < 4 {
		return Decision{}, ErrRedisProtocol
	}

	allowed := val.arr[0].num == 1
	code := DenyCode(val.arr[1].str)
	if allowed {
		code = DenyNone
	}
	extra := val.arr[3].num
	var retryAfter time.Duration
	attempts := 0
	if allowed {
		attempts = int(extra)
	} else if code == DenyRouteCooldown || code == DenyNumberCPS || code == DenyTrunkCPS || code == DenyNumberCooldown {
		retryAfter = time.Duration(extra) * time.Millisecond
	} else if code == DenyNumber24hCap {
		attempts = int(extra)
	}

	return Decision{
		Allowed:        allowed,
		Code:           code,
		RetryAfter:     retryAfter,
		AttemptsLast24: attempts,
	}, nil
}

// ReserveInbound atomically checks total trunk line capacity and per-dept inbound cap,
// registering the inbound lease so ReleaseCall frees both the trunk slot and dept inbound slot.
func (rg *RedisGate) ReserveInbound(ctx context.Context, trunkID, deptID, callID string, maxLines, deptMaxInbound int, now time.Time) (Decision, error) {
	if rg == nil || rg.client == nil {
		return Decision{}, ErrRedisClosed
	}
	if now.IsZero() {
		now = time.Now()
	}
	cid := strings.TrimSpace(callID)
	deptKey := strings.TrimSpace(deptID)
	if deptKey == "" {
		deptKey = "default"
	}
	tag := trunkHashTag(trunkID)
	keys := []string{
		tag + ":lines",
		tag + ":in_lines",
		tag + ":in_dept",
		tag + ":dept_in:" + deptKey,
	}
	nowMs := now.UnixMilli()
	expMs := now.Add(defaultLeaseTTL).UnixMilli()
	args := []string{
		strconv.FormatInt(nowMs, 10),
		strconv.FormatInt(expMs, 10),
		cid,
		strconv.Itoa(maxLines),
		strconv.Itoa(deptMaxInbound),
		deptKey,
	}

	val, err := rg.client.EvalSHA(ctx, rg.acquireInSHA, luaAcquireInboundSlot, keys, args)
	if err != nil {
		return Decision{}, err
	}
	if val.kind != '*' || len(val.arr) < 4 {
		return Decision{}, ErrRedisProtocol
	}
	allowed := val.arr[0].num == 1
	code := DenyCode(val.arr[1].str)
	if allowed {
		code = DenyNone
	}
	return Decision{
		Allowed: allowed,
		Code:    code,
	}, nil
}

// ReleaseCall removes callID from {trunk:<id>}:lines and any inbound/dept tracking sets on hangup.
func (rg *RedisGate) ReleaseCall(ctx context.Context, trunkID, callID string) error {
	if rg == nil || rg.client == nil {
		return ErrRedisClosed
	}
	tag := trunkHashTag(trunkID)
	keys := []string{
		tag + ":lines",
		tag + ":in_lines",
		tag + ":in_dept",
	}
	args := []string{
		strings.TrimSpace(callID),
		tag + ":dept_in:",
	}
	_, err := rg.client.EvalSHA(ctx, rg.releaseSHA, luaReleaseTrunkSlot, keys, args)
	return err
}

// TrunkActiveCounts returns real-time active line occupancy (total, inbound, outbound) for trunkID.
func (rg *RedisGate) TrunkActiveCounts(ctx context.Context, trunkID string) (totalActive int, inboundActive int, outboundActive int) {
	if rg == nil || rg.client == nil {
		return 0, 0, 0
	}
	tag := trunkHashTag(trunkID)
	keys := []string{
		tag + ":lines",
		tag + ":in_lines",
	}
	nowMs := time.Now().UnixMilli()
	val, err := rg.client.EvalSHA(ctx, rg.countsSHA, luaTrunkActiveCounts, keys, []string{strconv.FormatInt(nowMs, 10)})
	if err != nil || val.kind != '*' || len(val.arr) < 3 {
		return 0, 0, 0
	}
	return int(val.arr[0].num), int(val.arr[1].num), int(val.arr[2].num)
}

// SetRouteCooldown sets the route cooldown key in Redis so all instances stop routing to routeID until until.
func (rg *RedisGate) SetRouteCooldown(ctx context.Context, trunkID, routeID string, until time.Time, now time.Time) error {
	if rg == nil || rg.client == nil {
		return ErrRedisClosed
	}
	ttlMs := until.Sub(now).Milliseconds()
	if ttlMs <= 0 {
		return nil
	}
	key := trunkHashTag(trunkID) + ":cool:" + strings.TrimSpace(routeID)
	_, err := rg.client.Do(ctx, "PSETEX", key, strconv.FormatInt(ttlMs, 10), strconv.FormatInt(until.UnixMilli(), 10))
	return err
}

// HealFromCalls rebuilds {trunk:<id>}:lines ZSET from live call leases (used on Redis cold restart).
func (rg *RedisGate) HealFromCalls(ctx context.Context, trunkID string, leases []ActiveCallLease, now time.Time) (int, error) {
	if rg == nil || rg.client == nil {
		return 0, ErrRedisClosed
	}
	if now.IsZero() {
		now = time.Now()
	}
	keys := []string{trunkHashTag(trunkID) + ":lines"}
	args := make([]string, 0, 1+len(leases)*2)
	args = append(args, strconv.FormatInt(now.UnixMilli(), 10))
	for _, l := range leases {
		if strings.TrimSpace(l.CallID) == "" {
			continue
		}
		exp := l.ExpiresAt
		if exp.IsZero() {
			exp = now.Add(defaultLeaseTTL)
		}
		args = append(args, strings.TrimSpace(l.CallID), strconv.FormatInt(exp.UnixMilli(), 10))
	}
	val, err := rg.client.EvalSHA(ctx, rg.healSHA, luaHealTrunkLines, keys, args)
	if err != nil {
		return 0, err
	}
	return int(val.num), nil
}

// HealFromStore queries PostgreSQL calls WHERE status IN ('dialing','active') under tenant RLS and
// rebuilds {trunk:<id>}:lines in Redis after a Redis cold restart.
func (rg *RedisGate) HealFromStore(ctx context.Context, st *store.Store, tenantID, trunkID string, now time.Time) (int, error) {
	if st == nil {
		return 0, fmt.Errorf("trunk: nil store for redis self-heal")
	}
	if now.IsZero() {
		now = time.Now()
	}
	var leases []ActiveCallLease
	err := st.WithTx(ctx, tenantID, func(tx pgx.Tx) error {
		rows, qErr := tx.Query(ctx, `
			SELECT id, COALESCE(started_at, created_at)
			FROM calls
			WHERE tenant_id = $1 AND trunk_id = $2 AND status IN ('dialing', 'active')
		`, strings.TrimSpace(tenantID), strings.TrimSpace(trunkID))
		if qErr != nil {
			return qErr
		}
		defer rows.Close()
		for rows.Next() {
			var cid string
			var started time.Time
			if sErr := rows.Scan(&cid, &started); sErr != nil {
				return sErr
			}
			leases = append(leases, ActiveCallLease{
				CallID:    cid,
				ExpiresAt: started.Add(defaultLeaseTTL),
			})
		}
		return rows.Err()
	})
	if err != nil {
		return 0, err
	}
	return rg.HealFromCalls(ctx, trunkID, leases, now)
}

// CallOutcome captures one completed or failed call's 3-signal telemetry for null-rate detection.
type CallOutcome struct {
	TenantID          string
	TrunkID           string
	RouteID           string
	Direction         string // "outbound" or "inbound"
	SIPCode           int
	EarlyMedia183PCM  []int16
	EarlyMediaToneHit bool
	Answered          bool
	TalkDuration      time.Duration
	At                time.Time
}

// NullMonitorConfig sets sliding-window thresholds for 3-signal outbound null-rate auto-cooldown.
type NullMonitorConfig struct {
	WindowSize     int
	MinSamples     int
	SIPNullMax     float64       // e.g. 0.35
	EarlyToneMax   float64       // e.g. 0.35
	ShortHangupMax float64       // e.g. 0.40
	CooldownDur    time.Duration // e.g. 30m
	RedisGate      *RedisGate
	OnCooldown     func(ctx context.Context, tenantID, routeID string, until time.Time) error
}

type outcomeSample struct {
	sipNull     bool
	earlyTone   bool
	shortHangup bool
}

// CooldownReport summarizes the 3-signal null-rate sliding-window metrics after recording an outcome.
type CooldownReport struct {
	Triggered       bool
	Direction       string
	Samples         int
	SIPNullRatio    float64
	EarlyToneRatio  float64
	ShortHangupRate float64
	Reason          string
	CooldownUntil   time.Time
}

// NullMonitor tracks outbound 3-signal null rates (SIP 404/480/604, 183 early-media tone energy, <=1.5s short hangup)
// and triggers automatic route cooldown exclusively on outbound routes (never affecting inbound calls).
type NullMonitor struct {
	cfg     NullMonitorConfig
	mu      sync.Mutex
	windows map[string][]outcomeSample
}

// NewNullMonitor creates a 3-signal outbound null-rate monitor.
func NewNullMonitor(cfg NullMonitorConfig) *NullMonitor {
	if cfg.WindowSize <= 0 {
		cfg.WindowSize = defaultWindowSize
	}
	if cfg.MinSamples <= 0 {
		cfg.MinSamples = 10
	}
	if cfg.SIPNullMax <= 0 {
		cfg.SIPNullMax = 0.35
	}
	if cfg.EarlyToneMax <= 0 {
		cfg.EarlyToneMax = 0.35
	}
	if cfg.ShortHangupMax <= 0 {
		cfg.ShortHangupMax = 0.40
	}
	if cfg.CooldownDur <= 0 {
		cfg.CooldownDur = defaultCooldown
	}
	return &NullMonitor{
		cfg:     cfg,
		windows: make(map[string][]outcomeSample),
	}
}

// DetectEarlyMediaNullTone inspects the first <=1.5s of 183 early media (8kHz PCM16) for
// narrowband carrier SIT / unobtainable / busy tone spectral concentration.
func DetectEarlyMediaNullTone(pcm8k []int16) bool {
	const maxSamples = 12000 // 1.5s @ 8kHz
	if len(pcm8k) < 320 {
		return false
	}
	if len(pcm8k) > maxSamples {
		pcm8k = pcm8k[:maxSamples]
	}

	var totalE float64
	for _, s := range pcm8k {
		v := float64(s)
		totalE += v * v
	}
	if totalE <= 1e6 {
		return false
	}

	// Standard SIT / busy / null-prompt tone frequencies in Hz.
	toneFreqs := []float64{450.0, 913.8, 950.0, 1370.6, 1400.0, 1776.7, 1800.0}
	nF := float64(len(pcm8k))
	var maxToneRatio float64
	var sumTop2 float64
	var best1, best2 float64

	for _, freq := range toneFreqs {
		omega := 2.0 * math.Pi * freq / 8000.0
		coeff := 2.0 * math.Cos(omega)
		var q1, q2 float64
		for _, s := range pcm8k {
			q0 := coeff*q1 - q2 + float64(s)
			q2 = q1
			q1 = q0
		}
		mag2 := q1*q1 + q2*q2 - q1*q2*coeff
		toneE := (2.0 * mag2) / nF
		ratio := toneE / totalE
		if ratio > best1 {
			best2 = best1
			best1 = ratio
		} else if ratio > best2 {
			best2 = ratio
		}
		if ratio > maxToneRatio {
			maxToneRatio = ratio
		}
	}
	sumTop2 = best1 + best2
	return maxToneRatio >= 0.55 || sumTop2 >= 0.68
}

// RecordOutcome records one call outcome. Inbound calls are 100% exempt and never trigger cooldown.
func (m *NullMonitor) RecordOutcome(ctx context.Context, out CallOutcome) (CooldownReport, error) {
	if strings.EqualFold(strings.TrimSpace(out.Direction), "inbound") {
		return CooldownReport{Triggered: false, Direction: "inbound"}, nil
	}
	now := out.At
	if now.IsZero() {
		now = time.Now()
	}

	earlyTone := out.EarlyMediaToneHit
	if !earlyTone && len(out.EarlyMedia183PCM) > 0 {
		earlyTone = DetectEarlyMediaNullTone(out.EarlyMedia183PCM)
	}
	sipNull := out.SIPCode == 404 || out.SIPCode == 480 || out.SIPCode == 604
	shortHangup := out.Answered && out.TalkDuration >= 0 && out.TalkDuration <= 1500*time.Millisecond

	key := out.TenantID + "|" + out.RouteID
	m.mu.Lock()
	win := append(m.windows[key], outcomeSample{
		sipNull:     sipNull,
		earlyTone:   earlyTone,
		shortHangup: shortHangup,
	})
	if len(win) > m.cfg.WindowSize {
		win = win[len(win)-m.cfg.WindowSize:]
	}
	m.windows[key] = win

	n := len(win)
	var cntSIP, cntEarly, cntShort int
	for _, s := range win {
		if s.sipNull {
			cntSIP++
		}
		if s.earlyTone {
			cntEarly++
		}
		if s.shortHangup {
			cntShort++
		}
	}
	m.mu.Unlock()

	rep := CooldownReport{
		Direction:       "outbound",
		Samples:         n,
		SIPNullRatio:    float64(cntSIP) / float64(n),
		EarlyToneRatio:  float64(cntEarly) / float64(n),
		ShortHangupRate: float64(cntShort) / float64(n),
	}
	if n < m.cfg.MinSamples {
		return rep, nil
	}

	var reason string
	switch {
	case rep.SIPNullRatio >= m.cfg.SIPNullMax:
		reason = "sip_404_480_604_ratio"
	case rep.EarlyToneRatio >= m.cfg.EarlyToneMax:
		reason = "early_media_183_null_tone"
	case rep.ShortHangupRate >= m.cfg.ShortHangupMax:
		reason = "short_hangup_le_1500ms"
	}
	if reason == "" {
		return rep, nil
	}

	until := now.Add(m.cfg.CooldownDur)
	rep.Triggered = true
	rep.Reason = reason
	rep.CooldownUntil = until

	if m.cfg.RedisGate != nil && out.TrunkID != "" && out.RouteID != "" {
		if err := m.cfg.RedisGate.SetRouteCooldown(ctx, out.TrunkID, out.RouteID, until, now); err != nil {
			return rep, err
		}
	}
	if m.cfg.OnCooldown != nil && out.TenantID != "" && out.RouteID != "" {
		if err := m.cfg.OnCooldown(ctx, out.TenantID, out.RouteID, until); err != nil {
			return rep, err
		}
	}
	return rep, nil
}
