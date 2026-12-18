package sip

import (
	"context"
	"crypto/md5"
	"encoding/hex"
	"fmt"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

func TestGenerateReverseCredsFormatAndEntropy(t *testing.T) {
	u1, s1, err := GenerateReverseCreds("Acme-Corp_01")
	if err != nil {
		t.Fatalf("GenerateReverseCreds: %v", err)
	}
	u2, s2, err := GenerateReverseCreds("Acme-Corp_01")
	if err != nil {
		t.Fatalf("GenerateReverseCreds #2: %v", err)
	}
	if !strings.HasPrefix(u1, "gw_acmecorp_") || len(u1) != len("gw_acmecorp_")+8 {
		t.Fatalf("unexpected auth_user format: %q", u1)
	}
	if len(s1) != 32 || len(s2) != 32 {
		t.Fatalf("unexpected secret lengths: %d, %d", len(s1), len(s2))
	}
	if u1 == u2 || s1 == s2 {
		t.Fatalf("expected unique generated credentials")
	}
	if strings.ContainsAny(s1, ",[]{};:@/?&=+ ") {
		t.Fatalf("secret contains unsafe delimiter chars: %q", s1)
	}
}

func TestRegistrarDigestAuthSymmetricNATLockAndKeepalive(t *testing.T) {
	const (
		authUser = "gw_org1_a1b2c3d4"
		secret   = "AbCdEfGh12345678IjKlMnOp90123456"
		realm    = "tone"
		uri      = "sip:tone.local"
	)

	now := time.Date(2026, 12, 16, 10, 0, 0, 0, time.UTC)
	var touched RegBinding
	var keepaliveCount atomic.Int32

	reg := NewRegistrar(RegistrarConfig{
		Realm:             realm,
		KeepaliveInterval: 30 * time.Millisecond,
		NowFn:             func() time.Time { return now },
		ResolveTrunk: func(ctx context.Context, user string) (*TrunkAuthRecord, error) {
			if user != authUser {
				return nil, ErrTrunkNotFound
			}
			return &TrunkAuthRecord{
				TenantID:  "org_a",
				TrunkID:   "trk_rev1",
				ManagedBy: "tenant",
				AuthUser:  authUser,
				Enabled:   true,
			}, nil
		},
		VerifySecret: func(ctx context.Context, rec *TrunkAuthRecord, verify func(plain []byte) bool) error {
			buf := []byte(secret)
			defer clear(buf)
			verify(buf)
			return nil
		},
		TouchRegistration: func(ctx context.Context, b RegBinding, expiresSec int) error {
			touched = b
			return nil
		},
		SendKeepalive: func(ctx context.Context, b RegBinding) error {
			keepaliveCount.Add(1)
			return nil
		},
	})

	// 1. Unauthenticated REGISTER -> 401 challenge with nonce.
	unauth := "REGISTER sip:tone.local SIP/2.0\r\n" +
		"Via: SIP/2.0/UDP 192.168.1.9:5060;branch=z9hG4bK111;rport\r\n" +
		"From: <sip:" + authUser + "@tone.local>;tag=1a2b\r\n" +
		"To: <sip:" + authUser + "@tone.local>\r\n" +
		"Call-ID: reg-call-1@gw\r\n" +
		"CSeq: 1 REGISTER\r\n" +
		"Contact: <sip:" + authUser + "@192.168.1.9:5060>\r\n" +
		"Expires: 120\r\n" +
		"User-Agent: Grandstream HT813\r\n" +
		"Content-Length: 0\r\n\r\n"

	reply1, bind1, err := reg.HandleRegister(context.Background(), "203.0.113.55:49152", []byte(unauth))
	if err != nil {
		t.Fatalf("HandleRegister step 1: %v", err)
	}
	if bind1 != nil {
		t.Fatalf("expected nil binding on 401 challenge")
	}
	code1, _, hdrs1, err := ParseSIPResponse(reply1)
	if err != nil || code1 != 401 {
		t.Fatalf("want 401, got code=%d err=%v", code1, err)
	}
	challengeParams := parseDigestParams(hdrs1["www-authenticate"])
	nonce := challengeParams["nonce"]
	if nonce == "" {
		t.Fatalf("missing nonce in WWW-Authenticate: %q", hdrs1["www-authenticate"])
	}

	// 2. Valid Digest REGISTER -> 200 OK & symmetric NAT source locked to 203.0.113.55:49152.
	cnonce := "0a4f113b"
	nc := "00000001"
	respHex := computeTestMD5Digest("REGISTER", uri, authUser, realm, nonce, nc, cnonce, "auth", secret)
	authed := fmt.Sprintf(
		"REGISTER %s SIP/2.0\r\n"+
			"Via: SIP/2.0/UDP 192.168.1.9:5060;branch=z9hG4bK222;rport\r\n"+
			"From: <sip:%s@tone.local>;tag=1a2b\r\n"+
			"To: <sip:%s@tone.local>\r\n"+
			"Call-ID: reg-call-1@gw\r\n"+
			"CSeq: 2 REGISTER\r\n"+
			"Contact: <sip:%s@192.168.1.9:5060>\r\n"+
			"Expires: 120\r\n"+
			"User-Agent: Grandstream HT813\r\n"+
			"Authorization: Digest username=\"%s\", realm=\"%s\", nonce=\"%s\", uri=\"%s\", qop=auth, nc=%s, cnonce=\"%s\", response=\"%s\", algorithm=MD5\r\n"+
			"Content-Length: 0\r\n\r\n",
		uri, authUser, authUser, authUser, authUser, realm, nonce, uri, nc, cnonce, respHex,
	)

	reply2, bind2, err := reg.HandleRegister(context.Background(), "203.0.113.55:49152", []byte(authed))
	if err != nil {
		t.Fatalf("HandleRegister step 2: %v", err)
	}
	code2, _, _, err := ParseSIPResponse(reply2)
	if err != nil || code2 != 200 {
		t.Fatalf("want 200, got code=%d err=%v", code2, err)
	}
	if bind2 == nil || bind2.SourceAddr != "203.0.113.55:49152" {
		t.Fatalf("symmetric NAT lock failed: %+v", bind2)
	}
	if touched.SourceAddr != "203.0.113.55:49152" || touched.TrunkID != "trk_rev1" {
		t.Fatalf("TouchRegistration mismatch: %+v", touched)
	}

	// 3. Wrong digest response -> 403 Forbidden.
	badAuth := strings.Replace(authed, respHex, strings.Repeat("0", 32), 1)
	reply3, bind3, err := reg.HandleRegister(context.Background(), "203.0.113.55:49152", []byte(badAuth))
	if err != nil {
		t.Fatalf("HandleRegister step 3: %v", err)
	}
	code3, _, _, _ := ParseSIPResponse(reply3)
	if code3 != 403 || bind3 != nil {
		t.Fatalf("want 403 on bad digest, got code=%d bind=%+v", code3, bind3)
	}

	// 4. Keepalive loop ticks and sends pinhole frames.
	kaCtx, kaCancel := context.WithTimeout(context.Background(), 120*time.Millisecond)
	defer kaCancel()
	_ = reg.RunKeepalive(kaCtx)
	if keepaliveCount.Load() < 1 {
		t.Fatalf("expected keepalive ticks >= 1, got %d", keepaliveCount.Load())
	}
}

func computeTestMD5Digest(method, uri, user, realm, nonce, nc, cnonce, qop, secret string) string {
	h := func(s string) string {
		sum := md5.Sum([]byte(s))
		return hex.EncodeToString(sum[:])
	}
	ha1 := h(user + ":" + realm + ":" + secret)
	ha2 := h(method + ":" + uri)
	return h(ha1 + ":" + nonce + ":" + nc + ":" + cnonce + ":" + qop + ":" + ha2)
}
