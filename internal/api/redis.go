package api

import (
	"bufio"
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

// KVStore abstracts atomic Redis operations (SET NX PX, ZSET seats, rate counters, Eval Lua)
// with both a pure-Go RESP2 TCP client and an in-memory implementation for unit tests.
type KVStore interface {
	SetNX(ctx context.Context, key, val string, ttl time.Duration) (bool, error)
	Set(ctx context.Context, key, val string, ttl time.Duration) error
	Get(ctx context.Context, key string) (string, bool, error)
	Del(ctx context.Context, keys ...string) error
	IncrWithWindow(ctx context.Context, key string, ttl time.Duration) (int64, error)
	IncrByWithWindow(ctx context.Context, key string, delta int64, ttl time.Duration) (int64, error)
	SAddWithWindow(ctx context.Context, key, member string, ttl time.Duration) (int64, error)
	ZAdd(ctx context.Context, key, member string, score float64) error
	ZRem(ctx context.Context, key string, members ...string) error
	ZRemRangeByScore(ctx context.Context, key string, min, max float64) error
	ZCard(ctx context.Context, key string) (int64, error)
	ZRangeWithScores(ctx context.Context, key string) ([]ZMember, error)
	RPush(ctx context.Context, key, val string) error
	LPop(ctx context.Context, key string) (string, bool, error)
	Eval(ctx context.Context, script string, keys []string, args ...any) (any, error)
}

// PubSubBroker provides cross-instance Redis Pub/Sub fanout for multi-replica pods.
type PubSubBroker interface {
	Publish(ctx context.Context, channel, payload string) error
	Subscribe(ctx context.Context, channel string, onMessage func(payload string)) error
}

// ZMember holds a sorted-set member and score.
type ZMember struct {
	Member string
	Score  float64
}

type memItem struct {
	val       string
	num       int64
	expiresAt time.Time
	hasTTL    bool
}

// MemKV is a thread-safe in-memory KVStore for deterministic unit testing.
type MemKV struct {
	mu    sync.Mutex
	nowFn func() time.Time
	kv    map[string]memItem
	sets  map[string]map[string]time.Time
	zsets map[string]map[string]float64
	lists map[string][]string
	subs  map[string]map[int]chan string
	subID int
}

// NewMemKV constructs an in-memory KVStore.
func NewMemKV(nowFn func() time.Time) *MemKV {
	if nowFn == nil {
		nowFn = time.Now
	}
	return &MemKV{
		nowFn: nowFn,
		kv:    make(map[string]memItem),
		sets:  make(map[string]map[string]time.Time),
		zsets: make(map[string]map[string]float64),
		lists: make(map[string][]string),
		subs:  make(map[string]map[int]chan string),
	}
}

func (m *MemKV) pruneKeyLocked(key string, now time.Time) {
	if it, ok := m.kv[key]; ok && it.hasTTL && !now.Before(it.expiresAt) {
		delete(m.kv, key)
	}
}

func (m *MemKV) SetNX(_ context.Context, key, val string, ttl time.Duration) (bool, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	now := m.nowFn()
	m.pruneKeyLocked(key, now)
	if _, exists := m.kv[key]; exists {
		return false, nil
	}
	it := memItem{val: val}
	if ttl > 0 {
		it.hasTTL = true
		it.expiresAt = now.Add(ttl)
	}
	m.kv[key] = it
	return true, nil
}

func (m *MemKV) Set(_ context.Context, key, val string, ttl time.Duration) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	now := m.nowFn()
	it := memItem{val: val}
	if ttl > 0 {
		it.hasTTL = true
		it.expiresAt = now.Add(ttl)
	}
	m.kv[key] = it
	return nil
}

func (m *MemKV) Get(_ context.Context, key string) (string, bool, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	now := m.nowFn()
	m.pruneKeyLocked(key, now)
	it, ok := m.kv[key]
	if !ok {
		return "", false, nil
	}
	return it.val, true, nil
}

func (m *MemKV) Del(_ context.Context, keys ...string) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	for _, k := range keys {
		delete(m.kv, k)
		delete(m.sets, k)
		delete(m.zsets, k)
		delete(m.lists, k)
	}
	return nil
}

func (m *MemKV) IncrWithWindow(ctx context.Context, key string, ttl time.Duration) (int64, error) {
	return m.IncrByWithWindow(ctx, key, 1, ttl)
}

func (m *MemKV) IncrByWithWindow(_ context.Context, key string, delta int64, ttl time.Duration) (int64, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	now := m.nowFn()
	m.pruneKeyLocked(key, now)
	it, ok := m.kv[key]
	if !ok {
		it = memItem{}
		if ttl > 0 {
			it.hasTTL = true
			it.expiresAt = now.Add(ttl)
		}
	}
	it.num += delta
	it.val = strconv.FormatInt(it.num, 10)
	m.kv[key] = it
	return it.num, nil
}

func (m *MemKV) SAddWithWindow(_ context.Context, key, member string, ttl time.Duration) (int64, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	now := m.nowFn()
	s := m.sets[key]
	if s == nil {
		s = make(map[string]time.Time)
		m.sets[key] = s
	}
	for k, exp := range s {
		if !exp.IsZero() && !now.Before(exp) {
			delete(s, k)
		}
	}
	var exp time.Time
	if ttl > 0 {
		exp = now.Add(ttl)
	}
	s[member] = exp
	return int64(len(s)), nil
}

func (m *MemKV) ZAdd(_ context.Context, key, member string, score float64) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	z := m.zsets[key]
	if z == nil {
		z = make(map[string]float64)
		m.zsets[key] = z
	}
	z[member] = score
	return nil
}

func (m *MemKV) ZRem(_ context.Context, key string, members ...string) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	z := m.zsets[key]
	if z == nil {
		return nil
	}
	for _, mem := range members {
		delete(z, mem)
	}
	return nil
}

func (m *MemKV) ZRemRangeByScore(_ context.Context, key string, min, max float64) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	z := m.zsets[key]
	if z == nil {
		return nil
	}
	for mem, sc := range z {
		if sc >= min && sc <= max {
			delete(z, mem)
		}
	}
	return nil
}

func (m *MemKV) ZCard(_ context.Context, key string) (int64, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	return int64(len(m.zsets[key])), nil
}

func (m *MemKV) ZRangeWithScores(_ context.Context, key string) ([]ZMember, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	z := m.zsets[key]
	out := make([]ZMember, 0, len(z))
	for mem, sc := range z {
		out = append(out, ZMember{Member: mem, Score: sc})
	}
	sort.Slice(out, func(i, j int) bool {
		if out[i].Score != out[j].Score {
			return out[i].Score < out[j].Score
		}
		return out[i].Member < out[j].Member
	})
	return out, nil
}

func (m *MemKV) RPush(_ context.Context, key, val string) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.lists[key] = append(m.lists[key], val)
	return nil
}

func (m *MemKV) LPop(_ context.Context, key string) (string, bool, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	list := m.lists[key]
	if len(list) == 0 {
		return "", false, nil
	}
	first := list[0]
	m.lists[key] = list[1:]
	return first, true, nil
}

func (m *MemKV) Eval(_ context.Context, _ string, _ []string, _ ...any) (any, error) {
	return nil, errors.New("memkv: lua eval requires real redis")
}

// Publish fans out payload to all in-memory subscribers on channel.
func (m *MemKV) Publish(_ context.Context, channel, payload string) error {
	m.mu.Lock()
	chans := make([]chan string, 0, len(m.subs[channel]))
	for _, ch := range m.subs[channel] {
		chans = append(chans, ch)
	}
	m.mu.Unlock()
	for _, ch := range chans {
		select {
		case ch <- payload:
		default:
		}
	}
	return nil
}

// Subscribe delivers messages published to channel until ctx is canceled.
func (m *MemKV) Subscribe(ctx context.Context, channel string, onMessage func(payload string)) error {
	ch := make(chan string, 128)
	m.mu.Lock()
	if m.subs[channel] == nil {
		m.subs[channel] = make(map[int]chan string)
	}
	m.subID++
	id := m.subID
	m.subs[channel][id] = ch
	m.mu.Unlock()

	defer func() {
		m.mu.Lock()
		delete(m.subs[channel], id)
		m.mu.Unlock()
	}()

	for {
		select {
		case <-ctx.Done():
			return ctx.Err()
		case msg := <-ch:
			if onMessage != nil {
				onMessage(msg)
			}
		}
	}
}

// RedisClient is a minimal zero-dependency RESP2 client for Redis TCP connections.
type RedisClient struct {
	addr     string
	password string
	db       int
	timeout  time.Duration
	mu       sync.Mutex
	conn     net.Conn
	r        *bufio.Reader
}

// NewRedisClient constructs a RESP2 Redis client targeting addr (e.g., "127.0.0.1:6379").
func NewRedisClient(addr, password string, db int) *RedisClient {
	return &RedisClient{
		addr:     strings.TrimSpace(addr),
		password: password,
		db:       db,
		timeout:  3 * time.Second,
	}
}

func (c *RedisClient) Close() error {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.conn != nil {
		err := c.conn.Close()
		c.conn = nil
		c.r = nil
		return err
	}
	return nil
}

func (c *RedisClient) ensureConn(ctx context.Context) error {
	if c.conn != nil {
		return nil
	}
	dialer := &net.Dialer{Timeout: c.timeout}
	conn, err := dialer.DialContext(ctx, "tcp", c.addr)
	if err != nil {
		return err
	}
	c.conn = conn
	c.r = bufio.NewReaderSize(conn, 16*1024)
	if c.password != "" {
		if _, authErr := c.execLocked("AUTH", c.password); authErr != nil {
			_ = conn.Close()
			c.conn = nil
			c.r = nil
			return authErr
		}
	}
	if c.db > 0 {
		if _, selErr := c.execLocked("SELECT", strconv.Itoa(c.db)); selErr != nil {
			_ = conn.Close()
			c.conn = nil
			c.r = nil
			return selErr
		}
	}
	return nil
}

func (c *RedisClient) do(ctx context.Context, args ...string) (any, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if err := c.ensureConn(ctx); err != nil {
		return nil, err
	}
	if dl, ok := ctx.Deadline(); ok {
		_ = c.conn.SetDeadline(dl)
	} else {
		_ = c.conn.SetDeadline(time.Now().Add(c.timeout))
	}
	val, err := c.execLocked(args...)
	if err != nil {
		var netErr net.Error
		if errors.Is(err, io.EOF) || errors.As(err, &netErr) {
			_ = c.conn.Close()
			c.conn = nil
			c.r = nil
			if rErr := c.ensureConn(ctx); rErr == nil {
				return c.execLocked(args...)
			}
		}
		return nil, err
	}
	return val, nil
}

func (c *RedisClient) execLocked(args ...string) (any, error) {
	var sb strings.Builder
	sb.WriteByte('*')
	sb.WriteString(strconv.Itoa(len(args)))
	sb.WriteString("\r\n")
	for _, a := range args {
		sb.WriteByte('$')
		sb.WriteString(strconv.Itoa(len(a)))
		sb.WriteString("\r\n")
		sb.WriteString(a)
		sb.WriteString("\r\n")
	}
	if _, err := io.WriteString(c.conn, sb.String()); err != nil {
		return nil, err
	}
	return readRESP(c.r)
}

func readRESP(r *bufio.Reader) (any, error) {
	line, err := r.ReadString('\n')
	if err != nil {
		return nil, err
	}
	if len(line) < 3 {
		return nil, errors.New("redis: malformed resp line")
	}
	prefix := line[0]
	body := strings.TrimSuffix(line[1:], "\r\n")
	switch prefix {
	case '+':
		return body, nil
	case '-':
		return nil, errors.New("redis: " + body)
	case ':':
		n, pErr := strconv.ParseInt(body, 10, 64)
		return n, pErr
	case '$':
		n, pErr := strconv.Atoi(body)
		if pErr != nil {
			return nil, pErr
		}
		if n < 0 {
			return nil, nil
		}
		buf := make([]byte, n+2)
		if _, rErr := io.ReadFull(r, buf); rErr != nil {
			return nil, rErr
		}
		return string(buf[:n]), nil
	case '*':
		n, pErr := strconv.Atoi(body)
		if pErr != nil {
			return nil, pErr
		}
		if n < 0 {
			return nil, nil
		}
		arr := make([]any, n)
		for i := 0; i < n; i++ {
			v, vErr := readRESP(r)
			if vErr != nil {
				return nil, vErr
			}
			arr[i] = v
		}
		return arr, nil
	default:
		return nil, fmt.Errorf("redis: unknown prefix %q", prefix)
	}
}

func (c *RedisClient) Ping(ctx context.Context) error {
	_, err := c.do(ctx, "PING")
	return err
}

func (c *RedisClient) SetNX(ctx context.Context, key, val string, ttl time.Duration) (bool, error) {
	ms := ttl.Milliseconds()
	if ms <= 0 {
		ms = 1000
	}
	res, err := c.do(ctx, "SET", key, val, "PX", strconv.FormatInt(ms, 10), "NX")
	if err != nil {
		return false, err
	}
	return res == "OK", nil
}

func (c *RedisClient) Set(ctx context.Context, key, val string, ttl time.Duration) error {
	if ttl > 0 {
		ms := ttl.Milliseconds()
		if ms <= 0 {
			ms = 1000
		}
		_, err := c.do(ctx, "SET", key, val, "PX", strconv.FormatInt(ms, 10))
		return err
	}
	_, err := c.do(ctx, "SET", key, val)
	return err
}

func (c *RedisClient) Get(ctx context.Context, key string) (string, bool, error) {
	res, err := c.do(ctx, "GET", key)
	if err != nil {
		return "", false, err
	}
	if res == nil {
		return "", false, nil
	}
	s, ok := res.(string)
	return s, ok, nil
}

func (c *RedisClient) Del(ctx context.Context, keys ...string) error {
	if len(keys) == 0 {
		return nil
	}
	args := append([]string{"DEL"}, keys...)
	_, err := c.do(ctx, args...)
	return err
}

func (c *RedisClient) IncrWithWindow(ctx context.Context, key string, ttl time.Duration) (int64, error) {
	return c.IncrByWithWindow(ctx, key, 1, ttl)
}

func (c *RedisClient) IncrByWithWindow(ctx context.Context, key string, delta int64, ttl time.Duration) (int64, error) {
	ms := ttl.Milliseconds()
	if ms <= 0 {
		ms = 60000
	}
	res, err := c.Eval(ctx, `
		local v = redis.call('INCRBY', KEYS[1], tonumber(ARGV[1]))
		if redis.call('PTTL', KEYS[1]) < 0 then
			redis.call('PEXPIRE', KEYS[1], tonumber(ARGV[2]))
		end
		return v
	`, []string{key}, delta, ms)
	if err != nil {
		return 0, err
	}
	n, _ := res.(int64)
	return n, nil
}

func (c *RedisClient) SAddWithWindow(ctx context.Context, key, member string, ttl time.Duration) (int64, error) {
	ms := ttl.Milliseconds()
	if ms <= 0 {
		ms = 3600000
	}
	res, err := c.Eval(ctx, `
		redis.call('SADD', KEYS[1], ARGV[1])
		if redis.call('PTTL', KEYS[1]) < 0 then
			redis.call('PEXPIRE', KEYS[1], tonumber(ARGV[2]))
		end
		return redis.call('SCARD', KEYS[1])
	`, []string{key}, member, ms)
	if err != nil {
		return 0, err
	}
	n, _ := res.(int64)
	return n, nil
}

func (c *RedisClient) ZAdd(ctx context.Context, key, member string, score float64) error {
	_, err := c.do(ctx, "ZADD", key, strconv.FormatFloat(score, 'f', -1, 64), member)
	return err
}

func (c *RedisClient) ZRem(ctx context.Context, key string, members ...string) error {
	if len(members) == 0 {
		return nil
	}
	args := append([]string{"ZREM", key}, members...)
	_, err := c.do(ctx, args...)
	return err
}

func (c *RedisClient) ZRemRangeByScore(ctx context.Context, key string, min, max float64) error {
	minStr := strconv.FormatFloat(min, 'f', -1, 64)
	if min < -1e15 {
		minStr = "-inf"
	}
	maxStr := strconv.FormatFloat(max, 'f', -1, 64)
	if max > 1e15 {
		maxStr = "+inf"
	}
	_, err := c.do(ctx, "ZREMRANGEBYSCORE", key, minStr, maxStr)
	return err
}

func (c *RedisClient) ZCard(ctx context.Context, key string) (int64, error) {
	res, err := c.do(ctx, "ZCARD", key)
	if err != nil {
		return 0, err
	}
	n, _ := res.(int64)
	return n, nil
}

func (c *RedisClient) ZRangeWithScores(ctx context.Context, key string) ([]ZMember, error) {
	res, err := c.do(ctx, "ZRANGE", key, "0", "-1", "WITHSCORES")
	if err != nil {
		return nil, err
	}
	arr, ok := res.([]any)
	if !ok {
		return nil, nil
	}
	out := make([]ZMember, 0, len(arr)/2)
	for i := 0; i+1 < len(arr); i += 2 {
		mem, _ := arr[i].(string)
		scStr, _ := arr[i+1].(string)
		sc, _ := strconv.ParseFloat(scStr, 64)
		out = append(out, ZMember{Member: mem, Score: sc})
	}
	return out, nil
}

func (c *RedisClient) RPush(ctx context.Context, key, val string) error {
	_, err := c.do(ctx, "RPUSH", key, val)
	return err
}

func (c *RedisClient) LPop(ctx context.Context, key string) (string, bool, error) {
	res, err := c.do(ctx, "LPOP", key)
	if err != nil {
		return "", false, err
	}
	if res == nil {
		return "", false, nil
	}
	s, ok := res.(string)
	return s, ok, nil
}

func (c *RedisClient) Eval(ctx context.Context, script string, keys []string, args ...any) (any, error) {
	cmd := make([]string, 0, 3+len(keys)+len(args))
	cmd = append(cmd, "EVAL", script, strconv.Itoa(len(keys)))
	cmd = append(cmd, keys...)
	for _, a := range args {
		cmd = append(cmd, fmt.Sprint(a))
	}
	return c.do(ctx, cmd...)
}

// Publish sends payload to a Redis Pub/Sub channel.
func (c *RedisClient) Publish(ctx context.Context, channel, payload string) error {
	_, err := c.do(ctx, "PUBLISH", channel, payload)
	return err
}

// Subscribe opens a dedicated RESP2 connection, subscribes to channel, and invokes onMessage
// for each published message until ctx is canceled.
func (c *RedisClient) Subscribe(ctx context.Context, channel string, onMessage func(payload string)) error {
	dialer := &net.Dialer{Timeout: c.timeout}
	conn, err := dialer.DialContext(ctx, "tcp", c.addr)
	if err != nil {
		return err
	}
	stopClose := context.AfterFunc(ctx, func() {
		_ = conn.Close()
	})
	defer func() {
		stopClose()
		_ = conn.Close()
	}()

	br := bufio.NewReaderSize(conn, 16*1024)
	writeCmd := func(args ...string) error {
		var sb strings.Builder
		sb.WriteByte('*')
		sb.WriteString(strconv.Itoa(len(args)))
		sb.WriteString("\r\n")
		for _, a := range args {
			sb.WriteByte('$')
			sb.WriteString(strconv.Itoa(len(a)))
			sb.WriteString("\r\n")
			sb.WriteString(a)
			sb.WriteString("\r\n")
		}
		_, wErr := io.WriteString(conn, sb.String())
		return wErr
	}

	if c.password != "" {
		if wErr := writeCmd("AUTH", c.password); wErr != nil {
			return wErr
		}
		if _, rErr := readRESP(br); rErr != nil {
			return rErr
		}
	}
	if c.db > 0 {
		if wErr := writeCmd("SELECT", strconv.Itoa(c.db)); wErr != nil {
			return wErr
		}
		if _, rErr := readRESP(br); rErr != nil {
			return rErr
		}
	}
	if wErr := writeCmd("SUBSCRIBE", channel); wErr != nil {
		return wErr
	}

	for {
		val, rErr := readRESP(br)
		if rErr != nil {
			if ctx.Err() != nil {
				return ctx.Err()
			}
			return rErr
		}
		arr, ok := val.([]any)
		if !ok || len(arr) < 3 {
			continue
		}
		kind, _ := arr[0].(string)
		if kind != "message" {
			continue
		}
		payload, _ := arr[2].(string)
		if onMessage != nil {
			onMessage(payload)
		}
	}
}
