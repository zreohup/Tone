package sip

import (
	"math/rand"
	"net/url"
	"strings"
	"testing"
)

// TestPropRedactDialVarsZeroTokenLeak proves I-2:
// For any random media_token (including base64url chars '-', '_', '=', '+', '/'),
// RedactDialVars(BuildOutboundDialVars(...)) never leaks the raw or URL-encoded token
// while preserving tone_dept_id.
func TestPropRedactDialVarsZeroTokenLeak(t *testing.T) {
	rng := rand.New(rand.NewSource(2026121705))
	tokenAlphabet := "ABCDEFGHIJKLMNOPQRSTUVWXYZabcdefghijklmnopqrstuvwxyz0123456789-_+/="
	for i := 0; i < 300; i++ {
		n := 12 + rng.Intn(28)
		var tb strings.Builder
		for j := 0; j < n; j++ {
			tb.WriteByte(tokenAlphabet[rng.Intn(len(tokenAlphabet))])
		}
		tok := "mt_" + tb.String()
		deptID := "dpt_" + string(rune('a'+rng.Intn(26)))

		vars := BuildOutboundDialVars(nil, "ws://127.0.0.1:8090/internal/media/ws", MediaStreamParams{
			CallID:    "01950000-0000-7000-8000-000000000001",
			TenantID:  "t_prop",
			Direction: "outbound",
			Caller:    "01088880000",
			Callee:    "13800138000",
			DeptID:    deptID,
			Token:     tok,
		})
		redacted := RedactDialVars(vars)
		encTok := url.QueryEscape(tok)
		for k, v := range redacted {
			if strings.Contains(v, tok) || (len(encTok) >= 8 && strings.Contains(v, encTok)) {
				t.Fatalf("iter %d: token leaked in var %q = %q (tok=%q)", i, k, v, tok)
			}
		}
		if redacted["tone_dept_id"] != deptID {
			t.Fatalf("iter %d: tone_dept_id lost: got=%q want=%q", i, redacted["tone_dept_id"], deptID)
		}
	}
}
