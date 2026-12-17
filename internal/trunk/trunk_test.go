package trunk

import (
	"bufio"
	"context"
	"fmt"
	"math"
	"net"
	"sort"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"
)

func TestOfflineTimezoneLookupAndEmergencyOverride(t *testing.T) {
	// Ensure embedded time/tzdata works even when TZDIR points nowhere.
	t.Setenv("TZDIR", "/nonexistent-zoneinfo-dir")

	cases := []struct {
		phone    string
		wantIANA string
	}{
		{"+86 13800138000", "Asia/Shanghai"},
		{"0991-1234567", "Asia/Urumqi"},
		{"+1 415 555 0199", "America/Los_Angeles"},
		{"+1 212 555 0100", "America/New_York"},
		{"+44 20 7946 0958", "Europe/London"},
		{"+81 3 1234 5678", "Asia/Tokyo"},
		{"+852 2123 4567", "Asia/Hong_Kong"},
	}

	for _, tc := range cases {
		iana, loc := LookupTimezone(tc.phone)
		if iana != tc.wantIANA || loc == nil {
			t.Fatalf("LookupTimezone(%q) = (%q, %v), want %q", tc.phone, iana, loc, tc.wantIANA)
		}
	}

	gate := NewGate(DefaultPolicy(nil))
	// 18:00 UTC is 02:00 next day in Asia/Shanghai (curfew!), and 10:00 in America/Los_Angeles (open!).
	utc1800 := time.Date(2026, 12, 15, 18, 0, 0, 0, time.UTC)

	decLA := gate.EvaluateCallee(DialRequest{Phone: "+1 415 555 0199", Now: utc1800})
	if !decLA.Allowed || decLA.Timezone != "America/Los_Angeles" {
		t.Fatalf("expected LA open at 18:00 UTC (10:00 PST), got %+v", decLA)
	}

	decCN := gate.EvaluateCallee(DialRequest{Phone: "+86 13800138000", Now: utc1800})
	if decCN.Allowed || decCN.Code != DenyCurfewWindow || decCN.Timezone != "Asia/Shanghai" {
		t.Fatalf("expected CN curfew at 18:00 UTC (02:00 CST), got %+v", decCN)
	}

	// Single-call supervisor+ emergency_override penetrates curfew!
	decOvr := gate.EvaluateCallee(DialRequest{
		Phone:             "+86 13800138000",
		Now:               utc1800,
		EmergencyOverride: true,
		OverrideBy:        "usr_supervisor_01",
	})
	if !decOvr.Allowed || !decOvr.EmergencyOverride {
		t.Fatalf("expected emergency_override to penetrate curfew, got %+v", decOvr)
	}

	// Inbound is NEVER blocked.
	if decIn := gate.EvaluateInbound("+86 13800138000"); !decIn.Allowed {
		t.Fatalf("inbound must never be blocked: %+v", decIn)
	}
}

// localRESPServer executes the {trunk:<id>} ZSET/CPS/24h/cooldown semantics over real TCP RESP2.
type localRESPServer struct {
	ln   net.Listener
	mu   sync.Mutex
	zset map[string]map[string]float64
	hash map[string]map[string]string
	kv   map[string]string
	quit chan struct{}
}

func startLocalRESPServer(t *testing.T) *localRESPServer {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("net.Listen: %v", err)
	}
	s := &localRESPServer{
		ln:   ln,
		zset: make(map[string]map[string]float64),
		hash: make(map[string]map[string]string),
		kv:   make(map[string]string),
		quit: make(chan struct{}),
	}
	go s.serve()
	t.Cleanup(func() {
		close(s.quit)
		_ = ln.Close()
	})
	return s
}

func (s *localRESPServer) addr() string { return s.ln.Addr().String() }

func (s *localRESPServer) serve() {
	for {
		conn, err := s.ln.Accept()
		if err != nil {
			return
		}
		go s.handleConn(conn)
	}
}

func (s *localRESPServer) handleConn(conn net.Conn) {
	defer conn.Close()
	br := bufio.NewReader(conn)
	for {
		val, err := readRESP(br)
		if err != nil {
			return
		}
		if val.kind != '*' || len(val.arr) == 0 {
			_, _ = conn.Write([]byte("-ERR protocol\r\n"))
			continue
		}
		args := make([]string, len(val.arr))
		for i, a := range val.arr {
			args[i] = a.str
		}
		cmd := strings.ToUpper(args[0])
		switch cmd {
		case "EVALSHA":
			_, _ = conn.Write([]byte("-NOSCRIPT No matching script\r\n"))
		case "PSETEX":
			s.mu.Lock()
			s.kv[args[1]] = args[3]
			s.mu.Unlock()
			_, _ = conn.Write([]byte("+OK\r\n"))
		case "EVAL":
			resp := s.execLua(args[1], args[2:])
			_, _ = conn.Write([]byte(resp))
		default:
			_, _ = conn.Write([]byte("+OK\r\n"))
		}
	}
}

func (s *localRESPServer) zremByScore(key string, maxScore float64) {
	m := s.zset[key]
	for k, sc := range m {
		if sc <= maxScore {
			delete(m, k)
		}
	}
}

func (s *localRESPServer) execLua(script string, rest []string) string {
	numKeys, _ := strconv.Atoi(rest[0])
	keys := rest[1 : 1+numKeys]
	argv := rest[1+numKeys:]

	// Verify all keys share identical {trunk:<id>} hash tag.
	var tag string
	for _, k := range keys {
		start := strings.IndexByte(k, '{')
		end := strings.IndexByte(k, '}')
		if start < 0 || end <= start {
			return "-ERR CROSSSLOT missing hash tag\r\n"
		}
		cur := k[start : end+1]
		if tag == "" {
			tag = cur
		} else if tag != cur {
			return "-ERR CROSSSLOT Keys in request don't hash to the same slot\r\n"
		}
	}

	s.mu.Lock()
	defer s.mu.Unlock()

	switch {
	case strings.Contains(script, "DEPT_INBOUND_LIMIT"):
		nowMs, _ := strconv.ParseFloat(argv[0], 64)
		expMs, _ := strconv.ParseFloat(argv[1], 64)
		callID := argv[2]
		maxLines, _ := strconv.Atoi(argv[3])
		deptMax, _ := strconv.Atoi(argv[4])
		deptID := argv[5]

		for _, idx := range []int{0, 1, 3} {
			if s.zset[keys[idx]] == nil {
				s.zset[keys[idx]] = make(map[string]float64)
			}
		}
		if s.hash[keys[2]] == nil {
			s.hash[keys[2]] = make(map[string]string)
		}

		s.zremByScore(keys[0], nowMs)
		activeLines := len(s.zset[keys[0]])
		if maxLines > 0 && activeLines >= maxLines {
			return fmt.Sprintf("*4\r\n:0\r\n$15\r\nMAX_LINES_LIMIT\r\n:%d\r\n:0\r\n", activeLines)
		}
		s.zremByScore(keys[1], nowMs)
		s.zremByScore(keys[3], nowMs)
		deptActive := len(s.zset[keys[3]])
		if deptMax > 0 && deptActive >= deptMax {
			return fmt.Sprintf("*4\r\n:0\r\n$18\r\nDEPT_INBOUND_LIMIT\r\n:%d\r\n:%d\r\n", activeLines, deptActive)
		}
		s.zset[keys[0]][callID] = expMs
		s.zset[keys[1]][callID] = expMs
		s.zset[keys[3]][callID] = expMs
		s.hash[keys[2]][callID] = deptID
		return fmt.Sprintf("*4\r\n:1\r\n$2\r\nOK\r\n:%d\r\n:%d\r\n", activeLines+1, deptActive+1)

	case strings.Contains(script, "ROUTE_COOLDOWN"):
		nowMs, _ := strconv.ParseFloat(argv[0], 64)
		expMs, _ := strconv.ParseFloat(argv[1], 64)
		callID := argv[2]
		maxLines, _ := strconv.Atoi(argv[3])
		maxTCPS, _ := strconv.Atoi(argv[4])
		maxNCPS, _ := strconv.Atoi(argv[5])
		max24h, _ := strconv.Atoi(argv[6])
		minGapMs, _ := strconv.ParseFloat(argv[7], 64)
		inboundResv := 0
		if len(argv) > 8 {
			inboundResv, _ = strconv.Atoi(argv[8])
		}

		effectiveMax := maxLines
		if maxLines > 0 {
			resv := inboundResv
			if resv < 0 {
				resv = 0
			}
			if resv >= maxLines {
				resv = maxLines - 1
			}
			effectiveMax = maxLines - resv
		}

		for _, k := range keys[:4] {
			if s.zset[k] == nil {
				s.zset[k] = make(map[string]float64)
			}
		}

		s.zremByScore(keys[0], nowMs)
		activeLines := len(s.zset[keys[0]])
		if effectiveMax > 0 && activeLines >= effectiveMax {
			return fmt.Sprintf("*4\r\n:0\r\n$15\r\nMAX_LINES_LIMIT\r\n:%d\r\n:0\r\n", activeLines)
		}
		if raw, ok := s.kv[keys[4]]; ok {
			if coolUntil, err := strconv.ParseFloat(raw, 64); err == nil && coolUntil > nowMs {
				rem := int64(coolUntil - nowMs)
				return fmt.Sprintf("*4\r\n:0\r\n$14\r\nROUTE_COOLDOWN\r\n:%d\r\n:%d\r\n", activeLines, rem)
			}
		}
		s.zremByScore(keys[2], nowMs-1000)
		if maxNCPS > 0 && len(s.zset[keys[2]]) >= maxNCPS {
			return fmt.Sprintf("*4\r\n:0\r\n$16\r\nNUMBER_CPS_LIMIT\r\n:%d\r\n:1000\r\n", activeLines)
		}
		s.zremByScore(keys[3], nowMs-86400000)
		n24 := len(s.zset[keys[3]])
		if max24h > 0 && n24 >= max24h {
			return fmt.Sprintf("*4\r\n:0\r\n$14\r\nNUMBER_24H_CAP\r\n:%d\r\n:%d\r\n", activeLines, n24)
		}
		if minGapMs > 0 && n24 > 0 {
			var maxSc float64
			for _, sc := range s.zset[keys[3]] {
				if sc > maxSc {
					maxSc = sc
				}
			}
			if nowMs-maxSc < minGapMs {
				rem := int64(minGapMs - (nowMs - maxSc))
				return fmt.Sprintf("*4\r\n:0\r\n$15\r\nNUMBER_COOLDOWN\r\n:%d\r\n:%d\r\n", activeLines, rem)
			}
		}
		s.zremByScore(keys[1], nowMs-1000)
		if maxTCPS > 0 && len(s.zset[keys[1]]) >= maxTCPS {
			return fmt.Sprintf("*4\r\n:0\r\n$15\r\nTRUNK_CPS_LIMIT\r\n:%d\r\n:1000\r\n", activeLines)
		}

		seqMem := fmt.Sprintf("%.0f:%s", nowMs, callID)
		s.zset[keys[0]][callID] = expMs
		s.zset[keys[1]][seqMem] = nowMs
		s.zset[keys[2]][seqMem] = nowMs
		s.zset[keys[3]][seqMem] = nowMs
		return fmt.Sprintf("*4\r\n:1\r\n$2\r\nOK\r\n:%d\r\n:%d\r\n", activeLines+1, n24+1)

	case strings.Contains(script, "redis.call('ZREM',"):
		callID := argv[0]
		removed := 0
		if m, ok := s.zset[keys[0]]; ok {
			if _, ex := m[callID]; ex {
				delete(m, callID)
				removed = 1
			}
		}
		if len(keys) > 1 {
			if m, ok := s.zset[keys[1]]; ok {
				delete(m, callID)
			}
		}
		if len(keys) > 2 && len(argv) > 1 {
			if hm, ok := s.hash[keys[2]]; ok {
				if deptID, ex := hm[callID]; ex && deptID != "" {
					if dm, dok := s.zset[argv[1]+deptID]; dok {
						delete(dm, callID)
					}
					delete(hm, callID)
				}
			}
		}
		return fmt.Sprintf(":%d\r\n", removed)

	case strings.Contains(script, "total - inbound"):
		nowMs, _ := strconv.ParseFloat(argv[0], 64)
		s.zremByScore(keys[0], nowMs)
		s.zremByScore(keys[1], nowMs)
		total := len(s.zset[keys[0]])
		inbound := len(s.zset[keys[1]])
		if inbound > total {
			inbound = total
		}
		return fmt.Sprintf("*3\r\n:%d\r\n:%d\r\n:%d\r\n", total, inbound, total-inbound)

	case strings.Contains(script, "added"):
		nowMs, _ := strconv.ParseFloat(argv[0], 64)
		if s.zset[keys[0]] == nil {
			s.zset[keys[0]] = make(map[string]float64)
		}
		s.zremByScore(keys[0], nowMs)
		added := 0
		for i := 1; i+1 < len(argv); i += 2 {
			cid := argv[i]
			expMs, _ := strconv.ParseFloat(argv[i+1], 64)
			if expMs > nowMs {
				s.zset[keys[0]][cid] = expMs
				added++
			}
		}
		return fmt.Sprintf(":%d\r\n", added)
	}
	return "+OK\r\n"
}

func TestRedisSingleLuaGateAndColdHealAndNullMonitor(t *testing.T) {
	srv := startLocalRESPServer(t)
	client := NewRESPClient(srv.addr(), "", 0)
	defer client.Close()

	rg := NewRedisGate(client)
	ctx := context.Background()
	now := time.Date(2026, 12, 15, 10, 0, 0, 0, time.UTC)

	quota := TrunkQuota{
		MaxLines:       2,
		MaxTrunkCPS:    5,
		MaxNumberCPS:   1,
		MaxAttempts24h: 2,
		MinRedialGap:   2 * time.Hour,
		LeaseTTL:       10 * time.Minute,
	}

	// Reserve 2 concurrent lines -> 3rd must hit MAX_LINES_LIMIT.
	d1, err := rg.ReserveOutbound(ctx, "trk-1", "rte-1", "c1", "13800001111", quota, now)
	if err != nil || !d1.Allowed {
		t.Fatalf("d1 failed: dec=%+v err=%v", d1, err)
	}
	d2, err := rg.ReserveOutbound(ctx, "trk-1", "rte-1", "c2", "13800002222", quota, now.Add(10*time.Millisecond))
	if err != nil || !d2.Allowed {
		t.Fatalf("d2 failed: dec=%+v err=%v", d2, err)
	}
	d3, err := rg.ReserveOutbound(ctx, "trk-1", "rte-1", "c3", "13800003333", quota, now.Add(20*time.Millisecond))
	if err != nil || d3.Allowed || d3.Code != DenyMaxLines {
		t.Fatalf("expected DenyMaxLines on 3rd line, got dec=%+v err=%v", d3, err)
	}

	// Release c1 -> slot opens for c3.
	if err := rg.ReleaseCall(ctx, "trk-1", "c1"); err != nil {
		t.Fatalf("ReleaseCall: %v", err)
	}
	d3ok, err := rg.ReserveOutbound(ctx, "trk-1", "rte-1", "c3", "13800003333", quota, now.Add(30*time.Millisecond))
	if err != nil || !d3ok.Allowed {
		t.Fatalf("d3 after release failed: dec=%+v err=%v", d3ok, err)
	}

	// Cold-restart self-heal: wipe server ZSET, heal 2 active PG leases, verify MaxLines=2 immediately blocks new dial!
	srv.mu.Lock()
	srv.zset = make(map[string]map[string]float64)
	srv.mu.Unlock()

	healed, err := rg.HealFromCalls(ctx, "trk-2", []ActiveCallLease{
		{CallID: "pg-1", ExpiresAt: now.Add(5 * time.Minute)},
		{CallID: "pg-2", ExpiresAt: now.Add(5 * time.Minute)},
	}, now)
	if err != nil || healed != 2 {
		t.Fatalf("HealFromCalls = (%d, %v), want 2", healed, err)
	}
	dHealed, err := rg.ReserveOutbound(ctx, "trk-2", "rte-2", "c4", "13800004444", quota, now.Add(40*time.Millisecond))
	if err != nil || dHealed.Allowed || dHealed.Code != DenyMaxLines {
		t.Fatalf("expected DenyMaxLines after PG cold-restart self-heal, got dec=%+v err=%v", dHealed, err)
	}

	// Test 183 early-media null tone spectral detection vs broadband speech.
	sitTone := make([]int16, 4000)
	broadbandSpeech := make([]int16, 4000)
	for i := 0; i < 4000; i++ {
		tm := float64(i) / 8000.0
		sitTone[i] = int16(12000.0 * math.Sin(2*math.Pi*950.0*tm))
		broadbandSpeech[i] = int16(8000.0 * (0.25*math.Sin(2*math.Pi*220*tm) + 0.25*math.Sin(2*math.Pi*610*tm) + 0.25*math.Sin(2*math.Pi*1250*tm) + 0.25*math.Sin(2*math.Pi*2450*tm)))
	}
	if !DetectEarlyMediaNullTone(sitTone) {
		t.Fatalf("expected SIT 950Hz early-media null tone detected")
	}
	if DetectEarlyMediaNullTone(broadbandSpeech) {
		t.Fatalf("broadband speech falsely flagged as early-media null tone")
	}

	// Test 3-signal outbound NullMonitor triggering route cooldown in Redis (while inbound stays 100% exempt).
	var cooledRoute string
	mon := NewNullMonitor(NullMonitorConfig{
		WindowSize:     10,
		MinSamples:     10,
		SIPNullMax:     0.35,
		EarlyToneMax:   0.35,
		ShortHangupMax: 0.40,
		CooldownDur:    15 * time.Minute,
		RedisGate:      rg,
		OnCooldown: func(_ context.Context, tid, rid string, until time.Time) error {
			cooledRoute = tid + ":" + rid
			return nil
		},
	})

	// Inbound SIP 404 storm must NEVER trigger cooldown.
	for i := 0; i < 12; i++ {
		inRep, err := mon.RecordOutcome(ctx, CallOutcome{
			TenantID: "t-1", TrunkID: "trk-1", RouteID: "rte-1", Direction: "inbound", SIPCode: 404, At: now,
		})
		if err != nil || inRep.Triggered {
			t.Fatalf("inbound call triggered cooldown: rep=%+v err=%v", inRep, err)
		}
	}

	// Outbound: 6 clean calls + 4 SIP 480/183-tone/short-hangup triggers cooldown on 10th sample.
	var triggered bool
	for i := 0; i < 10; i++ {
		out := CallOutcome{
			TenantID: "t-1", TrunkID: "trk-1", RouteID: "rte-1", Direction: "outbound",
			SIPCode: 200, Answered: true, TalkDuration: 20 * time.Second, At: now,
		}
		if i >= 6 {
			out.SIPCode = 480
			out.Answered = false
		}
		rep, err := mon.RecordOutcome(ctx, out)
		if err != nil {
			t.Fatalf("RecordOutcome %d: %v", i, err)
		}
		if rep.Triggered {
			triggered = true
		}
	}
	if !triggered || cooledRoute != "t-1:rte-1" {
		t.Fatalf("expected outbound cooldown triggered, triggered=%v cooledRoute=%q", triggered, cooledRoute)
	}

	// Subsequent outbound attempt on cooled route must be denied with DenyRouteCooldown by Redis Lua!
	dCool, err := rg.ReserveOutbound(ctx, "trk-1", "rte-1", "c5", "13800005555", quota, now.Add(1*time.Second))
	if err != nil || dCool.Allowed || dCool.Code != DenyRouteCooldown {
		t.Fatalf("expected DenyRouteCooldown on cooled route, got dec=%+v err=%v", dCool, err)
	}
	_ = sort.StringsAreSorted
}

func TestInboundReservationPreventsStarvationAndElasticBurst(t *testing.T) {
	srv := startLocalRESPServer(t)
	client := NewRESPClient(srv.addr(), "", 0)
	defer client.Close()

	rg := NewRedisGate(client)
	ctx := context.Background()
	now := time.Now()

	quota := TrunkQuota{
		MaxLines:       10,
		InboundResv:    3,
		MaxTrunkCPS:    100,
		MaxNumberCPS:   10,
		MaxAttempts24h: 10,
		LeaseTTL:       10 * time.Minute,
	}

	// Gate 20 Check 3: press 20 concurrent outbound reservations with MaxLines=10, InboundResv=3.
	// At most 7 outbound lines may be granted; 13 must be denied with DenyMaxLines.
	var (
		wg         sync.WaitGroup
		mu         sync.Mutex
		outAllowed []string
		outDenied  int
	)
	for i := 0; i < 20; i++ {
		wg.Add(1)
		go func(idx int) {
			defer wg.Done()
			cid := fmt.Sprintf("out-%02d", idx)
			phone := fmt.Sprintf("1380001%04d", idx)
			dec, err := rg.ReserveOutbound(ctx, "trk-q", "rte-q", cid, phone, quota, now)
			if err != nil {
				t.Errorf("ReserveOutbound(%s): %v", cid, err)
				return
			}
			mu.Lock()
			defer mu.Unlock()
			if dec.Allowed {
				outAllowed = append(outAllowed, cid)
			} else if dec.Code == DenyMaxLines {
				outDenied++
			} else {
				t.Errorf("unexpected deny code for %s: %+v", cid, dec)
			}
		}(i)
	}
	wg.Wait()

	if len(outAllowed) != 7 || outDenied != 13 {
		t.Fatalf("outbound flood: allowed=%d denied=%d, want 7/13", len(outAllowed), outDenied)
	}

	tot, inCnt, outCnt := rg.TrunkActiveCounts(ctx, "trk-q")
	if tot != 7 || inCnt != 0 || outCnt != 7 {
		t.Fatalf("TrunkActiveCounts after outbound flood = (%d,%d,%d), want (7,0,7)", tot, inCnt, outCnt)
	}

	// All 3 reserved inbound channels must succeed concurrently with zero starvation.
	var inAllowed []string
	for i := 0; i < 3; i++ {
		wg.Add(1)
		go func(idx int) {
			defer wg.Done()
			cid := fmt.Sprintf("in-resv-%02d", idx)
			dec, err := rg.ReserveInbound(ctx, "trk-q", "dept-front", cid, quota.MaxLines, 0, now)
			if err != nil {
				t.Errorf("ReserveInbound(%s): %v", cid, err)
				return
			}
			if !dec.Allowed {
				t.Errorf("expected reserved inbound %s allowed, got %+v", cid, dec)
				return
			}
			mu.Lock()
			inAllowed = append(inAllowed, cid)
			mu.Unlock()
		}(i)
	}
	wg.Wait()
	if len(inAllowed) != 3 {
		t.Fatalf("reserved inbound allowed = %d, want 3", len(inAllowed))
	}

	tot, inCnt, outCnt = rg.TrunkActiveCounts(ctx, "trk-q")
	if tot != 10 || inCnt != 3 || outCnt != 7 {
		t.Fatalf("TrunkActiveCounts at full capacity = (%d,%d,%d), want (10,3,7)", tot, inCnt, outCnt)
	}

	// 4th inbound at full 10/10 trunk capacity must be denied with DenyMaxLines.
	dOver, err := rg.ReserveInbound(ctx, "trk-q", "dept-front", "in-over", quota.MaxLines, 0, now)
	if err != nil || dOver.Allowed || dOver.Code != DenyMaxLines {
		t.Fatalf("expected DenyMaxLines at 10/10, got dec=%+v err=%v", dOver, err)
	}

	// Release all 7 outbound calls -> inbound can elastically claim all 10 trunk lines.
	for _, cid := range outAllowed {
		if err := rg.ReleaseCall(ctx, "trk-q", cid); err != nil {
			t.Fatalf("ReleaseCall(%s): %v", cid, err)
		}
	}
	tot, inCnt, outCnt = rg.TrunkActiveCounts(ctx, "trk-q")
	if tot != 3 || inCnt != 3 || outCnt != 0 {
		t.Fatalf("TrunkActiveCounts after outbound release = (%d,%d,%d), want (3,3,0)", tot, inCnt, outCnt)
	}

	for i := 0; i < 7; i++ {
		wg.Add(1)
		go func(idx int) {
			defer wg.Done()
			cid := fmt.Sprintf("in-burst-%02d", idx)
			dec, err := rg.ReserveInbound(ctx, "trk-q", "dept-front", cid, quota.MaxLines, 0, now)
			if err != nil || !dec.Allowed {
				t.Errorf("elastic inbound %s failed: dec=%+v err=%v", cid, dec, err)
				return
			}
			mu.Lock()
			inAllowed = append(inAllowed, cid)
			mu.Unlock()
		}(i)
	}
	wg.Wait()
	if len(inAllowed) != 10 {
		t.Fatalf("elastic inbound total = %d, want 10", len(inAllowed))
	}

	tot, inCnt, outCnt = rg.TrunkActiveCounts(ctx, "trk-q")
	if tot != 10 || inCnt != 10 || outCnt != 0 {
		t.Fatalf("TrunkActiveCounts at full elastic inbound = (%d,%d,%d), want (10,10,0)", tot, inCnt, outCnt)
	}

	// 11th inbound denied with DenyMaxLines.
	d11, err := rg.ReserveInbound(ctx, "trk-q", "dept-front", "in-11", quota.MaxLines, 0, now)
	if err != nil || d11.Allowed || d11.Code != DenyMaxLines {
		t.Fatalf("expected DenyMaxLines on 11th inbound, got dec=%+v err=%v", d11, err)
	}

	// Release all 10 inbound calls -> counts return to (0,0,0).
	for _, cid := range inAllowed {
		if err := rg.ReleaseCall(ctx, "trk-q", cid); err != nil {
			t.Fatalf("ReleaseCall(%s): %v", cid, err)
		}
	}
	tot, inCnt, outCnt = rg.TrunkActiveCounts(ctx, "trk-q")
	if tot != 0 || inCnt != 0 || outCnt != 0 {
		t.Fatalf("TrunkActiveCounts after full release = (%d,%d,%d), want (0,0,0)", tot, inCnt, outCnt)
	}
}

func TestDeptInboundCapReleaseAndResvClamping(t *testing.T) {
	srv := startLocalRESPServer(t)
	client := NewRESPClient(srv.addr(), "", 0)
	defer client.Close()

	rg := NewRedisGate(client)
	ctx := context.Background()
	now := time.Now()

	// dept-a capped at 2 inbound; dept-b capped at 3 inbound on same 10-line trunk.
	for i := 0; i < 2; i++ {
		dec, err := rg.ReserveInbound(ctx, "trk-d", "dept-a", fmt.Sprintf("da-%d", i), 10, 2, now)
		if err != nil || !dec.Allowed {
			t.Fatalf("dept-a call %d failed: dec=%+v err=%v", i, dec, err)
		}
	}
	dAOver, err := rg.ReserveInbound(ctx, "trk-d", "dept-a", "da-over", 10, 2, now)
	if err != nil || dAOver.Allowed || dAOver.Code != DenyDeptInboundCap {
		t.Fatalf("expected DenyDeptInboundCap for dept-a 3rd call, got dec=%+v err=%v", dAOver, err)
	}

	// dept-b is independent and can still reserve 3 inbound lines.
	for i := 0; i < 3; i++ {
		dec, err := rg.ReserveInbound(ctx, "trk-d", "dept-b", fmt.Sprintf("db-%d", i), 10, 3, now)
		if err != nil || !dec.Allowed {
			t.Fatalf("dept-b call %d failed: dec=%+v err=%v", i, dec, err)
		}
	}
	dBOver, err := rg.ReserveInbound(ctx, "trk-d", "dept-b", "db-over", 10, 3, now)
	if err != nil || dBOver.Allowed || dBOver.Code != DenyDeptInboundCap {
		t.Fatalf("expected DenyDeptInboundCap for dept-b 4th call, got dec=%+v err=%v", dBOver, err)
	}

	tot, inCnt, outCnt := rg.TrunkActiveCounts(ctx, "trk-d")
	if tot != 5 || inCnt != 5 || outCnt != 0 {
		t.Fatalf("TrunkActiveCounts = (%d,%d,%d), want (5,5,0)", tot, inCnt, outCnt)
	}

	// Release one dept-a call -> frees both trunk slot and dept-a inbound slot.
	if err := rg.ReleaseCall(ctx, "trk-d", "da-0"); err != nil {
		t.Fatalf("ReleaseCall(da-0): %v", err)
	}
	tot, inCnt, outCnt = rg.TrunkActiveCounts(ctx, "trk-d")
	if tot != 4 || inCnt != 4 || outCnt != 0 {
		t.Fatalf("TrunkActiveCounts after da-0 release = (%d,%d,%d), want (4,4,0)", tot, inCnt, outCnt)
	}
	dAReplace, err := rg.ReserveInbound(ctx, "trk-d", "dept-a", "da-2", 10, 2, now)
	if err != nil || !dAReplace.Allowed {
		t.Fatalf("expected dept-a replacement call allowed after ReleaseCall, got dec=%+v err=%v", dAReplace, err)
	}

	// Verify InboundResv clamping: InboundResv >= MaxLines clamps to MaxLines-1 (allowing 1 outbound).
	clampQuota := TrunkQuota{
		MaxLines:    3,
		InboundResv: 10,
		MaxTrunkCPS: 50,
	}
	dc1, err := rg.ReserveOutbound(ctx, "trk-c", "rte-c", "cl-1", "13900001111", clampQuota, now)
	if err != nil || !dc1.Allowed {
		t.Fatalf("clamped first outbound failed: dec=%+v err=%v", dc1, err)
	}
	dc2, err := rg.ReserveOutbound(ctx, "trk-c", "rte-c", "cl-2", "13900002222", clampQuota, now)
	if err != nil || dc2.Allowed || dc2.Code != DenyMaxLines {
		t.Fatalf("expected DenyMaxLines on 2nd clamped outbound, got dec=%+v err=%v", dc2, err)
	}

	// Negative InboundResv clamps to 0 (allowing full MaxLines for outbound).
	negQuota := TrunkQuota{
		MaxLines:    2,
		InboundResv: -5,
		MaxTrunkCPS: 50,
	}
	for i := 0; i < 2; i++ {
		dn, err := rg.ReserveOutbound(ctx, "trk-n", "rte-n", fmt.Sprintf("neg-%d", i), fmt.Sprintf("13900003%03d", i), negQuota, now)
		if err != nil || !dn.Allowed {
			t.Fatalf("neg-clamped outbound %d failed: dec=%+v err=%v", i, dn, err)
		}
	}
}
