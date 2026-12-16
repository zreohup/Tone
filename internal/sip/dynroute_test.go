package sip

import (
	"bufio"
	"context"
	"errors"
	"net"
	"strconv"
	"strings"
	"testing"
	"time"
)

func TestTrunkTableNotifyAndBuildOutboundLeg(t *testing.T) {
	now := time.Date(2026, 12, 16, 12, 0, 0, 0, time.UTC)
	var loadedTenant string
	tbl := NewTrunkTable(func(ctx context.Context, tenantID string) ([]TrunkSnapshot, error) {
		loadedTenant = tenantID
		return []TrunkSnapshot{
			{
				TenantID:      tenantID,
				TrunkID:       "trk_rev",
				Mode:          "reverse_reg",
				Transport:     "udp",
				AuthUser:      "gw_org_11223344",
				Callers:       []string{"010-88886666"},
				RegSourceAddr: "198.51.100.22:5088",
				RegExpiresAt:  now.Add(2 * time.Minute),
				Enabled:       true,
			},
			{
				TenantID:      tenantID,
				TrunkID:       "trk_offline",
				Mode:          "reverse_reg",
				RegSourceAddr: "198.51.100.22:5088",
				RegExpiresAt:  now.Add(-1 * time.Minute),
				Enabled:       true,
			},
		}, nil
	})
	tbl.nowFn = func() time.Time { return now }

	if err := tbl.HandleNotify(context.Background(), `{"tenant_id":"org_a"}`); err != nil {
		t.Fatalf("HandleNotify: %v", err)
	}
	if loadedTenant != "org_a" {
		t.Fatalf("loadedTenant = %q, want org_a", loadedTenant)
	}

	snap, ok := tbl.Resolve("org_a", "trk_rev")
	if !ok {
		t.Fatalf("expected trk_rev in TrunkTable")
	}

	// DID whitelist enforced.
	_, _, err := tbl.BuildOutboundLeg(snap, "13800138000", "010-99990000", []byte("SecretPass123"))
	if !errors.Is(err, ErrCallerNotWhitelisted) {
		t.Fatalf("want ErrCallerNotWhitelisted, got %v", err)
	}

	// Valid caller routes directly to symmetric NAT source address with ephemeral auth vars.
	vars, target, err := tbl.BuildOutboundLeg(snap, "13800138000", "01088886666", []byte("SecretPass123"))
	if err != nil {
		t.Fatalf("BuildOutboundLeg: %v", err)
	}
	if target != "sofia/external/13800138000@198.51.100.22:5088" {
		t.Fatalf("unexpected target: %q", target)
	}
	if vars["sip_auth_username"] != "gw_org_11223344" || vars["sip_auth_password"] != "SecretPass123" {
		t.Fatalf("missing auth vars: %+v", RedactDialVars(vars))
	}

	// Expired reverse_reg trunk rejected.
	offSnap, _ := tbl.Resolve("org_a", "trk_offline")
	_, _, err = tbl.BuildOutboundLeg(offSnap, "13800138000", "", nil)
	if !errors.Is(err, ErrReverseRegOffline) {
		t.Fatalf("want ErrReverseRegOffline, got %v", err)
	}
}

func TestRedactESLCommandAndOriginateDynamic(t *testing.T) {
	rawCmd := "api originate {sip_auth_password=TopSecret99,sip_auth_username=gw_1}sofia/external/13800138000@1.2.3.4:5060 &park()"
	redacted := RedactESLCommand(rawCmd)
	if strings.Contains(redacted, "TopSecret99") || !strings.Contains(redacted, "sip_auth_password=[REDACTED]") {
		t.Fatalf("RedactESLCommand failed: %q", redacted)
	}

	authRedacted := RedactESLCommand("auth ClueConSecret")
	if strings.Contains(authRedacted, "ClueConSecret") || authRedacted != "auth [REDACTED]" {
		t.Fatalf("RedactESLCommand auth failed: %q", authRedacted)
	}

	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("net.Listen: %v", err)
	}
	defer ln.Close()

	go func() {
		conn, aErr := ln.Accept()
		if aErr != nil {
			return
		}
		defer conn.Close()
		fc := &fakeESLConn{conn: conn}
		fc.sendFrame("Content-Type: auth/request", "")
		br := bufio.NewReader(conn)
		for {
			line, rErr := br.ReadString('\n')
			if rErr != nil {
				return
			}
			cmd := strings.TrimRight(line, "\r\n")
			if cmd == "" {
				continue
			}
			switch {
			case strings.HasPrefix(cmd, "auth "):
				fc.sendFrame("Content-Type: command/reply\nReply-Text: +OK accepted", "")
			case strings.HasPrefix(cmd, "event plain "):
				fc.sendFrame("Content-Type: command/reply\nReply-Text: +OK event listener enabled", "")
			case strings.HasPrefix(cmd, "api originate "):
				// Simulate FreeSWITCH echoing failing dial string with password.
				body := "-ERR NORMAL_TEMPORARY_FAILURE " + cmd
				fc.sendFrame("Content-Type: api/response\nContent-Length: "+strconv.Itoa(len(body)), body)
			}
		}
	}()

	cli, err := DialESL(context.Background(), ln.Addr().String(), "ClueCon")
	if err != nil {
		t.Fatalf("DialESL: %v", err)
	}
	defer cli.Close()

	tbl := NewTrunkTable(nil)
	tbl.ReplaceTenant("org_a", []TrunkSnapshot{
		{
			TenantID:  "org_a",
			TrunkID:   "trk_1",
			Mode:      "static",
			Host:      "10.0.0.5",
			Port:      5060,
			Transport: "tcp",
			AuthUser:  "gw_user",
			Callers:   []string{"01012345678"},
			Enabled:   true,
		},
	})

	_, oErr := cli.OriginateDynamic(context.Background(), tbl, "org_a", "trk_1", "13800138000", "01012345678", []byte("SuperSecret99"), nil, "&park()")
	if oErr == nil {
		t.Fatalf("expected originate error")
	}
	if strings.Contains(oErr.Error(), "SuperSecret99") {
		t.Fatalf("password leaked into error message: %v", oErr)
	}
	if !strings.Contains(oErr.Error(), "sip_auth_password=[REDACTED]") {
		t.Fatalf("expected redacted password in error: %v", oErr)
	}
}
