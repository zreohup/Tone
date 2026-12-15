package auth

import (
	"bufio"
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"
)

// ErrKeyMissing indicates a key or field is absent in KV.
var ErrKeyMissing = errors.New("auth: kv key not found")

// SeatEvalResult captures the atomic Lua outcome from Redis/MemKV seat acquisition.
type SeatEvalResult struct {
	Status  string
	Evicted []string
}

// KV abstracts Redis primitives required by JWT cache, PoP nonces, seats, and stream guard.
type KV interface {
	Get(ctx context.Context, key string) (string, error)
	SetPX(ctx context.Context, key, val string, ttl time.Duration) error
	SetNX(ctx context.Context, key, val string, ttl time.Duration) (bool, error)
	Del(ctx context.Context, keys ...string) error
	IncrByWindow(ctx context.Context, key string, delta int64, ttl time.Duration) (int64, error)
	ZAdd(ctx context.Context, key string, score float64, member string) error
	ZRem(ctx context.Context, key string, members ...string) error
	ZRemRangeByScore(ctx context.Context, key string, minScore, maxScore float64) error
	ZCount(ctx context.Context, key string, minScore, maxScore float64) (int64, error)
	ZCard(ctx context.Context, key string) (int64, error)
	SAddTTL(ctx context.Context, key, member string, ttl time.Duration) (bool, error)
	SeatAcquireAtomic(ctx context.Context, seatsKey, waitKey, uid, did, connID string, nowMS, ttlMS int64, maxSeats int) (SeatEvalResult, error)
	SeatReleaseAtomic(ctx context.Context, seatsKey, waitKey, member string, nowMS, ttlMS int64, maxSeats int) (string, error)
	RingPush(ctx context.Context, key, member string, capSize int, ttl time.Duration) (evicted []string, err error)
	RingHas(ctx context.Context, key, member string) (bool, error)
}

// RedisClient provides a pure-stdlib RESP2 TCP pool implementing KV.
type RedisClient struct {
	addr     string
	password string
	db       int
	timeout  time.Duration
	pool     sync.Pool
}

// NewRedisClient constructs a RESP2 client targeting addr (e.g. 127.0.0.1:6379).
func NewRedisClient(addr, password string, db int) *RedisClient {
	return &RedisClient{
		addr:     strings.TrimSpace(addr),
		password: password,
		db:       db,
		timeout:  2 * time.Second,
	}
}

// Ping verifies Redis connectivity.
func (r *RedisClient) Ping(ctx context.Context) error {
	val, err := r.do(ctx, "PING")
	if err != nil {
		return err
	}
	if s, ok := val.(string); ok && strings.EqualFold(s, "PONG") {
		return nil
	}
	return fmt.Errorf("unexpected ping reply: %v", val)
}

type redisConn struct {
	netConn net.Conn
	br      *bufio.Reader
}

func (r *RedisClient) borrow(ctx context.Context) (*redisConn, error) {
	if v := r.pool.Get(); v != nil {
		if rc, ok := v.(*redisConn); ok {
			return rc, nil
		}
	}
	dialer := net.Dialer{Timeout: r.timeout}
	c, err := dialer.DialContext(ctx, "tcp", r.addr)
	if err != nil {
		return nil, fmt.Errorf("dial redis %s: %w", r.addr, err)
	}
	rc := &redisConn{netConn: c, br: bufio.NewReaderSize(c, 8192)}
	if r.password != "" {
		if _, err := r.execOnConn(ctx, rc, "AUTH", r.password); err != nil {
			_ = c.Close()
			return nil, err
		}
	}
	if r.db > 0 {
		if _, err := r.execOnConn(ctx, rc, "SELECT", strconv.Itoa(r.db)); err != nil {
			_ = c.Close()
			return nil, err
		}
	}
	return rc, nil
}

func (r *RedisClient) release(rc *redisConn, healthy bool) {
	if rc == nil {
		return
	}
	if !healthy {
		_ = rc.netConn.Close()
		return
	}
	r.pool.Put(rc)
}

func (r *RedisClient) do(ctx context.Context, args ...string) (any, error) {
	rc, err := r.borrow(ctx)
	if err != nil {
		return nil, err
	}
	res, err := r.execOnConn(ctx, rc, args...)
	if err != nil {
		// Retry once on stale pooled socket.
		r.release(rc, false)
		rc2, dErr := r.borrow(ctx)
		if dErr != nil {
			return nil, err
		}
		res2, err2 := r.execOnConn(ctx, rc2, args...)
		r.release(rc2, err2 == nil)
		return res2, err2
	}
	r.release(rc, true)
	return res, nil
}

func (r *RedisClient) execOnConn(ctx context.Context, rc *redisConn, args ...string) (any, error) {
	deadline := time.Now().Add(r.timeout)
	if d, ok := ctx.Deadline(); ok && d.Before(deadline) {
		deadline = d
	}
	if err := rc.netConn.SetDeadline(deadline); err != nil {
		return nil, err
	}
	var buf bytes.Buffer
	fmt.Fprintf(&buf, "*%d\r\n", len(args))
	for _, a := range args {
		fmt.Fprintf(&buf, "$%d\r\n%s\r\n", len(a), a)
	}
	if _, err := rc.netConn.Write(buf.Bytes()); err != nil {
		return nil, err
	}
	return readRESP(rc.br)
}

func readRESP(br *bufio.Reader) (any, error) {
	line, err := br.ReadString('\n')
	if err != nil {
		return nil, err
	}
	if len(line) < 3 {
		return nil, fmt.Errorf("malformed resp line")
	}
	line = strings.TrimSuffix(line, "\r\n")
	prefix := line[0]
	payload := line[1:]
	switch prefix {
	case '+':
		return payload, nil
	case '-':
		return nil, fmt.Errorf("redis: %s", payload)
	case ':':
		n, pErr := strconv.ParseInt(payload, 10, 64)
		if pErr != nil {
			return nil, pErr
		}
		return n, nil
	case '$':
		n, pErr := strconv.Atoi(payload)
		if pErr != nil {
			return nil, pErr
		}
		if n < 0 {
			return nil, ErrKeyMissing
		}
		buf := make([]byte, n+2)
		if _, rErr := io.ReadFull(br, buf); rErr != nil {
			return nil, rErr
		}
		return string(buf[:n]), nil
	case '*':
		n, pErr := strconv.Atoi(payload)
		if pErr != nil {
			return nil, pErr
		}
		if n < 0 {
			return nil, ErrKeyMissing
		}
		items := make([]any, 0, n)
		for i := 0; i < n; i++ {
			item, rErr := readRESP(br)
			if rErr != nil && !errors.Is(rErr, ErrKeyMissing) {
				return nil, rErr
			}
			if errors.Is(rErr, ErrKeyMissing) {
				items = append(items, nil)
			} else {
				items = append(items, item)
			}
		}
		return items, nil
	default:
		return nil, fmt.Errorf("unknown resp prefix %q", prefix)
	}
}

func (r *RedisClient) Get(ctx context.Context, key string) (string, error) {
	val, err := r.do(ctx, "GET", key)
	if err != nil {
		return "", err
	}
	s, ok := val.(string)
	if !ok {
		return "", ErrKeyMissing
	}
	return s, nil
}

func (r *RedisClient) SetPX(ctx context.Context, key, val string, ttl time.Duration) error {
	ms := ttl.Milliseconds()
	if ms <= 0 {
		ms = 1
	}
	_, err := r.do(ctx, "SET", key, val, "PX", strconv.FormatInt(ms, 10))
	return err
}

func (r *RedisClient) SetNX(ctx context.Context, key, val string, ttl time.Duration) (bool, error) {
	ms := ttl.Milliseconds()
	if ms <= 0 {
		ms = 1
	}
	res, err := r.do(ctx, "SET", key, val, "PX", strconv.FormatInt(ms, 10), "NX")
	if errors.Is(err, ErrKeyMissing) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	s, ok := res.(string)
	return ok && strings.EqualFold(s, "OK"), nil
}

func (r *RedisClient) Del(ctx context.Context, keys ...string) error {
	if len(keys) == 0 {
		return nil
	}
	args := append([]string{"DEL"}, keys...)
	_, err := r.do(ctx, args...)
	return err
}

const incrWindowLua = `
local v = redis.call('INCRBY', KEYS[1], tonumber(ARGV[1]))
if v == tonumber(ARGV[1]) then
  redis.call('PEXPIRE', KEYS[1], tonumber(ARGV[2]))
end
return v
`

func (r *RedisClient) IncrByWindow(ctx context.Context, key string, delta int64, ttl time.Duration) (int64, error) {
	ms := ttl.Milliseconds()
	if ms <= 0 {
		ms = 1000
	}
	res, err := r.do(ctx, "EVAL", incrWindowLua, "1", key, strconv.FormatInt(delta, 10), strconv.FormatInt(ms, 10))
	if err != nil {
		return 0, err
	}
	n, ok := res.(int64)
	if !ok {
		return 0, fmt.Errorf("unexpected incr reply: %T", res)
	}
	return n, nil
}

func (r *RedisClient) ZAdd(ctx context.Context, key string, score float64, member string) error {
	_, err := r.do(ctx, "ZADD", key, strconv.FormatFloat(score, 'f', -1, 64), member)
	return err
}

func (r *RedisClient) ZRem(ctx context.Context, key string, members ...string) error {
	if len(members) == 0 {
		return nil
	}
	args := append([]string{"ZREM", key}, members...)
	_, err := r.do(ctx, args...)
	return err
}

func (r *RedisClient) ZRemRangeByScore(ctx context.Context, key string, minScore, maxScore float64) error {
	_, err := r.do(ctx, "ZREMRANGEBYSCORE", key,
		strconv.FormatFloat(minScore, 'f', -1, 64),
		strconv.FormatFloat(maxScore, 'f', -1, 64))
	return err
}

func (r *RedisClient) ZCount(ctx context.Context, key string, minScore, maxScore float64) (int64, error) {
	res, err := r.do(ctx, "ZCOUNT", key,
		strconv.FormatFloat(minScore, 'f', -1, 64),
		strconv.FormatFloat(maxScore, 'f', -1, 64))
	if err != nil {
		return 0, err
	}
	n, ok := res.(int64)
	if !ok {
		return 0, fmt.Errorf("unexpected zcount reply: %T", res)
	}
	return n, nil
}

func (r *RedisClient) ZCard(ctx context.Context, key string) (int64, error) {
	res, err := r.do(ctx, "ZCARD", key)
	if err != nil {
		return 0, err
	}
	n, ok := res.(int64)
	if !ok {
		return 0, fmt.Errorf("unexpected zcard reply: %T", res)
	}
	return n, nil
}

const sAddTTLLua = `
local added = redis.call('SADD', KEYS[1], ARGV[1])
if redis.call('PTTL', KEYS[1]) < 0 then
  redis.call('PEXPIRE', KEYS[1], tonumber(ARGV[2]))
end
return added
`

func (r *RedisClient) SAddTTL(ctx context.Context, key, member string, ttl time.Duration) (bool, error) {
	ms := ttl.Milliseconds()
	if ms <= 0 {
		ms = 1000
	}
	res, err := r.do(ctx, "EVAL", sAddTTLLua, "1", key, member, strconv.FormatInt(ms, 10))
	if err != nil {
		return false, err
	}
	n, ok := res.(int64)
	return ok && n == 1, nil
}

const seatAcquireLua = `
local seatsKey = KEYS[1]
local waitKey  = KEYS[2]
local uidPrefix = ARGV[1] .. ":"
local curMember = ARGV[2]
local nowMS = tonumber(ARGV[3])
local ttlMS = tonumber(ARGV[4])
local maxSeats = tonumber(ARGV[5])
local expireAt = nowMS + ttlMS

redis.call('ZREMRANGEBYSCORE', seatsKey, '-inf', nowMS)
redis.call('ZREMRANGEBYSCORE', waitKey, '-inf', nowMS - 3600000)

local evicted = {}
local members = redis.call('ZRANGE', seatsKey, 0, -1)
for _, m in ipairs(members) do
  if string.sub(m, 1, #uidPrefix) == uidPrefix and m ~= curMember then
    redis.call('ZREM', seatsKey, m)
    table.insert(evicted, string.sub(m, #uidPrefix + 1))
  end
end

if redis.call('ZSCORE', seatsKey, curMember) then
  redis.call('ZADD', seatsKey, expireAt, curMember)
  local out = {'renewed'}
  for _, e in ipairs(evicted) do table.insert(out, e) end
  return out
end

local activeCount = redis.call('ZCARD', seatsKey)
if activeCount < maxSeats then
  redis.call('ZADD', seatsKey, expireAt, curMember)
  redis.call('ZREM', waitKey, curMember)
  local out = {'acquired'}
  for _, e in ipairs(evicted) do table.insert(out, e) end
  return out
end

redis.call('ZADD', waitKey, 'NX', nowMS, curMember)
local out = {'standby_queued'}
for _, e in ipairs(evicted) do table.insert(out, e) end
return out
`

func (r *RedisClient) SeatAcquireAtomic(ctx context.Context, seatsKey, waitKey, uid, did, connID string, nowMS, ttlMS int64, maxSeats int) (SeatEvalResult, error) {
	member := uid + ":" + did + ":" + connID
	res, err := r.do(ctx, "EVAL", seatAcquireLua, "2", seatsKey, waitKey,
		uid, member, strconv.FormatInt(nowMS, 10), strconv.FormatInt(ttlMS, 10), strconv.Itoa(maxSeats))
	if err != nil {
		return SeatEvalResult{}, err
	}
	arr, ok := res.([]any)
	if !ok || len(arr) == 0 {
		return SeatEvalResult{}, fmt.Errorf("unexpected seat lua reply: %T", res)
	}
	status, _ := arr[0].(string)
	evicted := make([]string, 0, len(arr)-1)
	for _, raw := range arr[1:] {
		if s, ok := raw.(string); ok && s != "" {
			evicted = append(evicted, s)
		}
	}
	return SeatEvalResult{Status: status, Evicted: evicted}, nil
}

const seatReleaseLua = `
local seatsKey = KEYS[1]
local waitKey  = KEYS[2]
local curMember = ARGV[1]
local nowMS = tonumber(ARGV[2])
local ttlMS = tonumber(ARGV[3])
local maxSeats = tonumber(ARGV[4])

redis.call('ZREMRANGEBYSCORE', seatsKey, '-inf', nowMS)
redis.call('ZREM', seatsKey, curMember)
redis.call('ZREM', waitKey, curMember)

local activeCount = redis.call('ZCARD', seatsKey)
if activeCount < maxSeats then
  local popped = redis.call('ZPOPMIN', waitKey, 1)
  if popped and #popped >= 1 then
    local nextMember = popped[1]
    redis.call('ZADD', seatsKey, nowMS + ttlMS, nextMember)
    return nextMember
  end
end
return ''
`

func (r *RedisClient) SeatReleaseAtomic(ctx context.Context, seatsKey, waitKey, member string, nowMS, ttlMS int64, maxSeats int) (string, error) {
	res, err := r.do(ctx, "EVAL", seatReleaseLua, "2", seatsKey, waitKey,
		member, strconv.FormatInt(nowMS, 10), strconv.FormatInt(ttlMS, 10), strconv.Itoa(maxSeats))
	if err != nil {
		return "", err
	}
	s, _ := res.(string)
	return s, nil
}

const ringPushLua = `
local key = KEYS[1]
local member = ARGV[1]
local cap = tonumber(ARGV[2])
local ttlMS = tonumber(ARGV[3])

redis.call('LREM', key, 0, member)
redis.call('RPUSH', key, member)
redis.call('PEXPIRE', key, ttlMS)

local evicted = {}
while redis.call('LLEN', key) > cap do
  local old = redis.call('LPOP', key)
  if old then
    table.insert(evicted, old)
  end
end
return evicted
`

func (r *RedisClient) RingPush(ctx context.Context, key, member string, capSize int, ttl time.Duration) ([]string, error) {
	ms := ttl.Milliseconds()
	if ms <= 0 {
		ms = 60000
	}
	res, err := r.do(ctx, "EVAL", ringPushLua, "1", key, member, strconv.Itoa(capSize), strconv.FormatInt(ms, 10))
	if err != nil {
		return nil, err
	}
	arr, ok := res.([]any)
	if !ok {
		return nil, fmt.Errorf("unexpected ring push reply: %T", res)
	}
	out := make([]string, 0, len(arr))
	for _, raw := range arr {
		if s, ok := raw.(string); ok && s != "" {
			out = append(out, s)
		}
	}
	return out, nil
}

func (r *RedisClient) RingHas(ctx context.Context, key, member string) (bool, error) {
	res, err := r.do(ctx, "LRANGE", key, "0", "-1")
	if err != nil {
		return false, err
	}
	arr, ok := res.([]any)
	if !ok {
		return false, nil
	}
	for _, raw := range arr {
		if s, ok := raw.(string); ok && s == member {
			return true, nil
		}
	}
	return false, nil
}

// MemKV is an in-memory KV implementation matching Redis semantics for isolated tests.
type MemKV struct {
	mu     sync.Mutex
	nowFn  func() time.Time
	str    map[string]memEntry
	zsets  map[string]map[string]float64
	sets   map[string]memSet
	lists  map[string]memList
	counters map[string]memCounter
}

type memEntry struct {
	val       string
	expiresAt time.Time
}

type memSet struct {
	items     map[string]struct{}
	expiresAt time.Time
}

type memList struct {
	items     []string
	expiresAt time.Time
}

type memCounter struct {
	val       int64
	expiresAt time.Time
}

// NewMemKV constructs an in-memory KV store.
func NewMemKV(nowFn func() time.Time) *MemKV {
	if nowFn == nil {
		nowFn = time.Now
	}
	return &MemKV{
		nowFn:    nowFn,
		str:      make(map[string]memEntry),
		zsets:    make(map[string]map[string]float64),
		sets:     make(map[string]memSet),
		lists:    make(map[string]memList),
		counters: make(map[string]memCounter),
	}
}

func (m *MemKV) now() time.Time {
	return m.nowFn()
}

func (m *MemKV) Get(_ context.Context, key string) (string, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	ent, ok := m.str[key]
	if !ok || (!ent.expiresAt.IsZero() && !m.now().Before(ent.expiresAt)) {
		delete(m.str, key)
		return "", ErrKeyMissing
	}
	return ent.val, nil
}

func (m *MemKV) SetPX(_ context.Context, key, val string, ttl time.Duration) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	var exp time.Time
	if ttl > 0 {
		exp = m.now().Add(ttl)
	}
	m.str[key] = memEntry{val: val, expiresAt: exp}
	return nil
}

func (m *MemKV) SetNX(_ context.Context, key, val string, ttl time.Duration) (bool, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	now := m.now()
	if ent, ok := m.str[key]; ok && (ent.expiresAt.IsZero() || now.Before(ent.expiresAt)) {
		return false, nil
	}
	var exp time.Time
	if ttl > 0 {
		exp = now.Add(ttl)
	}
	m.str[key] = memEntry{val: val, expiresAt: exp}
	return true, nil
}

func (m *MemKV) Del(_ context.Context, keys ...string) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	for _, k := range keys {
		delete(m.str, k)
		delete(m.zsets, k)
		delete(m.sets, k)
		delete(m.lists, k)
		delete(m.counters, k)
	}
	return nil
}

func (m *MemKV) IncrByWindow(_ context.Context, key string, delta int64, ttl time.Duration) (int64, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	now := m.now()
	c, ok := m.counters[key]
	if !ok || (!c.expiresAt.IsZero() && !now.Before(c.expiresAt)) {
		c = memCounter{val: 0, expiresAt: now.Add(ttl)}
	}
	c.val += delta
	m.counters[key] = c
	return c.val, nil
}

func (m *MemKV) ZAdd(_ context.Context, key string, score float64, member string) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	zs, ok := m.zsets[key]
	if !ok {
		zs = make(map[string]float64)
		m.zsets[key] = zs
	}
	zs[member] = score
	return nil
}

func (m *MemKV) ZRem(_ context.Context, key string, members ...string) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	zs := m.zsets[key]
	for _, mem := range members {
		delete(zs, mem)
	}
	return nil
}

func (m *MemKV) ZRemRangeByScore(_ context.Context, key string, minScore, maxScore float64) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	zs := m.zsets[key]
	for mem, sc := range zs {
		if sc >= minScore && sc <= maxScore {
			delete(zs, mem)
		}
	}
	return nil
}

func (m *MemKV) ZCount(_ context.Context, key string, minScore, maxScore float64) (int64, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	var cnt int64
	for _, sc := range m.zsets[key] {
		if sc >= minScore && sc <= maxScore {
			cnt++
		}
	}
	return cnt, nil
}

func (m *MemKV) ZCard(_ context.Context, key string) (int64, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	return int64(len(m.zsets[key])), nil
}

func (m *MemKV) SAddTTL(_ context.Context, key, member string, ttl time.Duration) (bool, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	now := m.now()
	st, ok := m.sets[key]
	if !ok || (!st.expiresAt.IsZero() && !now.Before(st.expiresAt)) {
		st = memSet{items: make(map[string]struct{}), expiresAt: now.Add(ttl)}
	}
	_, exists := st.items[member]
	st.items[member] = struct{}{}
	m.sets[key] = st
	return !exists, nil
}

func (m *MemKV) SeatAcquireAtomic(_ context.Context, seatsKey, waitKey, uid, did, connID string, nowMS, ttlMS int64, maxSeats int) (SeatEvalResult, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	seats := m.zsets[seatsKey]
	if seats == nil {
		seats = make(map[string]float64)
		m.zsets[seatsKey] = seats
	}
	wait := m.zsets[waitKey]
	if wait == nil {
		wait = make(map[string]float64)
		m.zsets[waitKey] = wait
	}
	for mem, sc := range seats {
		if sc <= float64(nowMS) {
			delete(seats, mem)
		}
	}
	for mem, sc := range wait {
		if sc <= float64(nowMS-3600000) {
			delete(wait, mem)
		}
	}
	curMember := uid + ":" + did + ":" + connID
	uidPrefix := uid + ":"
	var evicted []string
	for mem := range seats {
		if strings.HasPrefix(mem, uidPrefix) && mem != curMember {
			delete(seats, mem)
			evicted = append(evicted, strings.TrimPrefix(mem, uidPrefix))
		}
	}
	expireAt := float64(nowMS + ttlMS)
	if _, exists := seats[curMember]; exists {
		seats[curMember] = expireAt
		return SeatEvalResult{Status: "renewed", Evicted: evicted}, nil
	}
	if len(seats) < maxSeats {
		seats[curMember] = expireAt
		delete(wait, curMember)
		return SeatEvalResult{Status: "acquired", Evicted: evicted}, nil
	}
	if _, waiting := wait[curMember]; !waiting {
		wait[curMember] = float64(nowMS)
	}
	return SeatEvalResult{Status: "standby_queued", Evicted: evicted}, nil
}

func (m *MemKV) SeatReleaseAtomic(_ context.Context, seatsKey, waitKey, member string, nowMS, ttlMS int64, maxSeats int) (string, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	seats := m.zsets[seatsKey]
	if seats == nil {
		seats = make(map[string]float64)
		m.zsets[seatsKey] = seats
	}
	wait := m.zsets[waitKey]
	for mem, sc := range seats {
		if sc <= float64(nowMS) {
			delete(seats, mem)
		}
	}
	delete(seats, member)
	delete(wait, member)
	if len(seats) < maxSeats && len(wait) > 0 {
		type pair struct {
			mem string
			sc  float64
		}
		var cand []pair
		for mem, sc := range wait {
			cand = append(cand, pair{mem: mem, sc: sc})
		}
		sort.Slice(cand, func(i, j int) bool {
			if cand[i].sc == cand[j].sc {
				return cand[i].mem < cand[j].mem
			}
			return cand[i].sc < cand[j].sc
		})
		promoted := cand[0].mem
		delete(wait, promoted)
		seats[promoted] = float64(nowMS + ttlMS)
		return promoted, nil
	}
	return "", nil
}

func (m *MemKV) RingPush(_ context.Context, key, member string, capSize int, ttl time.Duration) ([]string, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	now := m.now()
	lst, ok := m.lists[key]
	if !ok || (!lst.expiresAt.IsZero() && !now.Before(lst.expiresAt)) {
		lst = memList{}
	}
	filtered := make([]string, 0, len(lst.items)+1)
	for _, it := range lst.items {
		if it != member {
			filtered = append(filtered, it)
		}
	}
	filtered = append(filtered, member)
	var evicted []string
	for len(filtered) > capSize {
		evicted = append(evicted, filtered[0])
		filtered = filtered[1:]
	}
	lst.items = filtered
	lst.expiresAt = now.Add(ttl)
	m.lists[key] = lst
	return evicted, nil
}

func (m *MemKV) RingHas(_ context.Context, key, member string) (bool, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	lst, ok := m.lists[key]
	if !ok || (!lst.expiresAt.IsZero() && !m.now().Before(lst.expiresAt)) {
		delete(m.lists, key)
		return false, nil
	}
	for _, it := range lst.items {
		if it == member {
			return true, nil
		}
	}
	return false, nil
}
