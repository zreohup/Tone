package sip

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"net"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

type fakeESLConn struct {
	conn net.Conn
	wMu  sync.Mutex
}

func (f *fakeESLConn) sendFrame(headers, body string) {
	f.wMu.Lock()
	defer f.wMu.Unlock()
	_, _ = fmt.Fprintf(f.conn, "%s\n\n%s", headers, body)
}

func (f *fakeESLConn) sendEventPlain(kv map[string]string) {
	var b strings.Builder
	for k, v := range kv {
		b.WriteString(k)
		b.WriteString(": ")
		b.WriteString(v)
		b.WriteByte('\n')
	}
	b.WriteByte('\n')
	inner := b.String()
	f.sendFrame(fmt.Sprintf("Content-Type: text/event-plain\nContent-Length: %d", len(inner)), inner)
}

func TestCustomerStereoRecordVarsHasAll8Vars(t *testing.T) {
	vars, err := CustomerStereoRecordVars("0193c9a0-1111-7000-8000-000000000001", "/var/lib/tone/rec/test.wav")
	if err != nil {
		t.Fatalf("CustomerStereoRecordVars: %v", err)
	}
	want := map[string]string{
		"RECORD_STEREO":             "true",
		"RECORD_STEREO_SWAP":        "true",
		"RECORD_READ_ONLY":          "false",
		"RECORD_WRITE_ONLY":         "false",
		"media_bug_answer_req":      "true",
		"recording_follow_transfer": "true",
		"RECORD_MIN_SEC":            "0",
		"tone_call_id":               "0193c9a0-1111-7000-8000-000000000001",
	}
	for k, v := range want {
		if vars[k] != v {
			t.Fatalf("var %s = %q, want %q", k, vars[k], v)
		}
	}
}

func TestOverflowBridgeRejectsVoicemailAndBridgesOnDTMF1(t *testing.T) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("net.Listen: %v", err)
	}
	defer ln.Close()

	var (
		cmdMu     sync.Mutex
		cmds      []string
		attemptNo int
	)

	srvDone := make(chan struct{})
	go func() {
		defer close(srvDone)
		conn, aErr := ln.Accept()
		if aErr != nil {
			return
		}
		defer conn.Close()
		fc := &fakeESLConn{conn: conn}
		fc.sendFrame("Content-Type: auth/request", "")

		br := bufio.NewReader(conn)
		for {
			var lines []string
			for {
				line, rErr := br.ReadString('\n')
				if rErr != nil {
					return
				}
				trimmed := strings.TrimRight(line, "\r\n")
				if trimmed == "" {
					break
				}
				lines = append(lines, trimmed)
			}
			if len(lines) == 0 {
				continue
			}
			cmd := lines[0]
			cmdMu.Lock()
			cmds = append(cmds, cmd)
			cmdMu.Unlock()

			switch {
			case strings.HasPrefix(cmd, "auth "):
				fc.sendFrame("Content-Type: command/reply\nReply-Text: +OK accepted", "")
			case strings.HasPrefix(cmd, "event plain "):
				fc.sendFrame("Content-Type: command/reply\nReply-Text: +OK event listener enabled", "")
			case strings.HasPrefix(cmd, "api originate "):
				if !strings.Contains(cmd, "emergency_redline_overflow=true") {
					t.Errorf("originate missing emergency_redline_overflow=true: %s", cmd)
				}
				idx := strings.Index(cmd, "origination_uuid=")
				uuid := ""
				if idx >= 0 {
					rest := cmd[idx+len("origination_uuid="):]
					end := strings.IndexAny(rest, ",}")
					if end > 0 {
						uuid = rest[:end]
					}
				}
				fc.sendFrame("Content-Type: api/response\nContent-Length: "+fmt.Sprintf("%d", len("+OK "+uuid)), "+OK "+uuid)

				attemptNo++
				curAttempt := attemptNo
				go func(u string, att int) {
					fc.sendEventPlain(map[string]string{
						"Event-Name": "CHANNEL_ANSWER",
						"Unique-ID":  u,
					})
					if att == 2 {
						// Duty phone #2 presses DTMF '1' after hearing prompt!
						time.Sleep(30 * time.Millisecond)
						fc.sendEventPlain(map[string]string{
							"Event-Name": "DTMF",
							"Unique-ID":  u,
							"DTMF-Digit": "1",
						})
					}
					// Duty phone #1 simulates voicemail (200 OK answer, NO DTMF '1').
				}(uuid, curAttempt)
			case strings.HasPrefix(cmd, "api uuid_"):
				fc.sendFrame("Content-Type: api/response\nContent-Length: 3", "+OK")
			default:
				fc.sendFrame("Content-Type: api/response\nContent-Length: 3", "+OK")
			}
		}
	}()

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	client, err := DialESL(ctx, ln.Addr().String(), "ClueCon")
	if err != nil {
		t.Fatalf("DialESL: %v", err)
	}
	defer client.Close()

	var alerts []OverflowAlert
	var alertMu sync.Mutex
	bridge := &OverflowBridge{
		ESL: client,
		OnAlert: func(_ context.Context, al OverflowAlert) {
			alertMu.Lock()
			alerts = append(alerts, al)
			alertMu.Unlock()
		},
	}

	res, err := bridge.BridgeToDutyPhone(ctx, OverflowRequest{
		TenantID:       "t-1",
		CallID:         "0193c9a0-1111-7000-8000-000000000001",
		LegAUUID:       "leg-a-uuid-1111",
		DutyPhones:     []string{"13800000001", "13800000002"},
		PromptMedia:    "/var/lib/tone/prompts/confirm.wav",
		PromptDuration: 20 * time.Millisecond,
		DTMFWait:       60 * time.Millisecond,
		AnswerTimeout:  500 * time.Millisecond,
	})
	if err != nil {
		t.Fatalf("BridgeToDutyPhone: %v", err)
	}
	if !res.Bridged || res.DutyPhone != "13800000002" || res.Attempts != 2 {
		t.Fatalf("unexpected OverflowResult: %+v", res)
	}

	alertMu.Lock()
	if len(alerts) != 1 || alerts[0].Level != "critical" || alerts[0].DutyPhone != "13800000001" {
		t.Fatalf("expected 1 critical alert on voicemail phone #1, got %+v", alerts)
	}
	alertMu.Unlock()

	// Verify ESLClient.UUIDBreak command formatting before inspecting recorded commands.
	if err := client.UUIDBreak(ctx, "leg-a-uuid-1111"); err != nil {
		t.Fatalf("UUIDBreak: %v", err)
	}

	cmdMu.Lock()
	var sawKillPhone1, sawBridgePhone2, sawBreak bool
	for _, c := range cmds {
		if strings.HasPrefix(c, "api uuid_kill ") && strings.Contains(c, "NO_USER_RESPONSE") {
			sawKillPhone1 = true
		}
		if strings.HasPrefix(c, "api uuid_bridge leg-a-uuid-1111 ") {
			sawBridgePhone2 = true
		}
		if c == "api uuid_break leg-a-uuid-1111 all" {
			sawBreak = true
		}
	}
	cmdMu.Unlock()
	if !sawKillPhone1 || !sawBridgePhone2 || !sawBreak {
		t.Fatalf("expected uuid_kill, uuid_bridge, and uuid_break; cmds=%v", cmds)
	}
	_ = client.Close()
	<-srvDone

	// Calling Command after Close must return ErrESLClosed.
	if _, err := client.Command(ctx, "api status"); !errors.Is(err, ErrESLClosed) {
		t.Fatalf("expected ErrESLClosed, got %v", err)
	}
}

type fakeESLServer struct {
	addr  string
	ln    net.Listener
	done  chan struct{}
	cmdMu sync.Mutex
	cmds  []string
}

func startFakeESLServer(t *testing.T, sendDTMF1 bool) *fakeESLServer {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("net.Listen: %v", err)
	}
	srv := &fakeESLServer{
		addr: ln.Addr().String(),
		ln:   ln,
		done: make(chan struct{}),
	}
	go func() {
		defer close(srv.done)
		conn, aErr := ln.Accept()
		if aErr != nil {
			return
		}
		defer conn.Close()
		fc := &fakeESLConn{conn: conn}
		fc.sendFrame("Content-Type: auth/request", "")

		br := bufio.NewReader(conn)
		for {
			var lines []string
			for {
				line, rErr := br.ReadString('\n')
				if rErr != nil {
					return
				}
				trimmed := strings.TrimRight(line, "\r\n")
				if trimmed == "" {
					break
				}
				lines = append(lines, trimmed)
			}
			if len(lines) == 0 {
				continue
			}
			cmd := lines[0]
			srv.cmdMu.Lock()
			srv.cmds = append(srv.cmds, cmd)
			srv.cmdMu.Unlock()

			switch {
			case strings.HasPrefix(cmd, "auth "):
				fc.sendFrame("Content-Type: command/reply\nReply-Text: +OK accepted", "")
			case strings.HasPrefix(cmd, "event plain "):
				fc.sendFrame("Content-Type: command/reply\nReply-Text: +OK event listener enabled", "")
			case strings.HasPrefix(cmd, "api originate "):
				idx := strings.Index(cmd, "origination_uuid=")
				uuid := ""
				if idx >= 0 {
					rest := cmd[idx+len("origination_uuid="):]
					end := strings.IndexAny(rest, ",}")
					if end > 0 {
						uuid = rest[:end]
					}
				}
				fc.sendFrame("Content-Type: api/response\nContent-Length: "+fmt.Sprintf("%d", len("+OK "+uuid)), "+OK "+uuid)
				go func(u string) {
					fc.sendEventPlain(map[string]string{
						"Event-Name": "CHANNEL_ANSWER",
						"Unique-ID":  u,
					})
					if sendDTMF1 {
						time.Sleep(25 * time.Millisecond)
						fc.sendEventPlain(map[string]string{
							"Event-Name": "DTMF",
							"Unique-ID":  u,
							"DTMF-Digit": "1",
						})
					}
				}(uuid)
			default:
				fc.sendFrame("Content-Type: api/response\nContent-Length: 3", "+OK")
			}
		}
	}()
	t.Cleanup(func() {
		_ = ln.Close()
		<-srv.done
	})
	return srv
}

func (s *fakeESLServer) snapshotCmds() []string {
	s.cmdMu.Lock()
	defer s.cmdMu.Unlock()
	out := make([]string, len(s.cmds))
	copy(out, s.cmds)
	return out
}

func TestOverflowBridgeDynamicESLProviderReconnect(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	// 1. Nil ESL and nil-returning ESLProvider must reject with "esl client required".
	emptyBridge := &OverflowBridge{
		ESLProvider: func() *ESLClient { return nil },
	}
	if _, err := emptyBridge.BridgeToDutyPhone(ctx, OverflowRequest{
		TenantID:   "local",
		CallID:     "0193c9a0-1111-7000-8000-000000000002",
		LegAUUID:   "leg-a-uuid-2222",
		DutyPhones: []string{"13800000010"},
	}); err == nil || !strings.Contains(err.Error(), "esl client required") {
		t.Fatalf("expected esl client required error, got %v", err)
	}

	// 2. Dynamic ESLProvider with ESL: nil simulates supervisor reconnect from closed srv1 to fresh srv2.
	srv1 := startFakeESLServer(t, false)
	srv2 := startFakeESLServer(t, true)

	client1, err := DialESL(ctx, srv1.addr, "ClueCon")
	if err != nil {
		t.Fatalf("DialESL srv1: %v", err)
	}
	// Close client1 to simulate a dropped ESL TCP connection before reconnect.
	_ = client1.Close()

	client2, err := DialESL(ctx, srv2.addr, "ClueCon")
	if err != nil {
		t.Fatalf("DialESL srv2: %v", err)
	}
	defer client2.Close()

	var activeClient atomic.Pointer[ESLClient]
	activeClient.Store(client1)

	var alertCount atomic.Int32
	bridge := &OverflowBridge{
		ESL:         nil,
		ESLProvider: func() *ESLClient { return activeClient.Load() },
		OnAlert: func(_ context.Context, al OverflowAlert) {
			alertCount.Add(1)
			if strings.HasPrefix(al.Reason, "originate_failed:") {
				// Simulate ESLSupervisor reconnecting to fresh srv2 between attempts.
				activeClient.Store(client2)
			}
		},
	}

	res, err := bridge.BridgeToDutyPhone(ctx, OverflowRequest{
		TenantID:       "local",
		CallID:         "0193c9a0-1111-7000-8000-000000000003",
		LegAUUID:       "leg-a-uuid-3333",
		DutyPhones:     []string{"13800000011", "13800000012"},
		PromptMedia:    "/var/lib/tone/prompts/confirm.wav",
		PromptDuration: 20 * time.Millisecond,
		DTMFWait:       80 * time.Millisecond,
		AnswerTimeout:  500 * time.Millisecond,
	})
	if err != nil {
		t.Fatalf("BridgeToDutyPhone via dynamic ESLProvider: %v", err)
	}
	if !res.Bridged || res.DutyPhone != "13800000012" || res.Attempts != 2 {
		t.Fatalf("unexpected OverflowResult: %+v", res)
	}
	if alertCount.Load() != 1 {
		t.Fatalf("expected 1 alert on disconnected client1 attempt, got %d", alertCount.Load())
	}

	cmds2 := srv2.snapshotCmds()
	var sawPlayback, sawBridge bool
	for _, c := range cmds2 {
		if strings.HasPrefix(c, "api uuid_broadcast ") && strings.Contains(c, "/var/lib/tone/prompts/confirm.wav") {
			sawPlayback = true
		}
		if strings.HasPrefix(c, "api uuid_bridge leg-a-uuid-3333 ") {
			sawBridge = true
		}
	}
	if !sawPlayback || !sawBridge {
		t.Fatalf("expected uuid_broadcast and uuid_bridge on reconnected srv2, got cmds=%v", cmds2)
	}
}
