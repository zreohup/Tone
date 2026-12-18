package sip

import (
	"context"
	"encoding/json"
	"errors"
	"net"
	"net/netip"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"time"
)

var (
	ErrTrunkNotFound        = errors.New("sip: trunk not found")
	ErrTrunkDisabled        = errors.New("sip: trunk disabled")
	ErrReverseRegOffline    = errors.New("sip: reverse_reg gateway offline")
	ErrCallerNotWhitelisted = errors.New("sip: caller id not in trunk whitelist")
	ErrInvalidDialNumber    = errors.New("sip: invalid dial number")

	eslSecretVarRe = regexp.MustCompile(`(?i)\b(sip_auth_password|sip_auth_secret|auth_password|password|secret)=([^,}\];\s]+)`)
	eslAuthCmdRe   = regexp.MustCompile(`(?i)^(\s*auth\s+)(\S+)`)
)

// TrunkSnapshot is an in-memory, zero-XML routing view of a tenant SIP trunk.
type TrunkSnapshot struct {
	TenantID      string    `json:"tenant_id"`
	TrunkID       string    `json:"trunk_id"`
	Mode          string    `json:"mode"` // "static" | "byoc_tls" | "platform_pool" | "reverse_reg"
	Host          string    `json:"host"`
	Port          int       `json:"port"`
	Transport     string    `json:"transport"`
	AuthUser      string    `json:"auth_user"`
	Callers       []string  `json:"callers"`
	RegSourceAddr string    `json:"reg_source_addr"`
	RegExpiresAt  time.Time `json:"reg_expires_at"`
	ConfigRev     int64     `json:"config_rev"`
	Enabled       bool      `json:"enabled"`
}

// TrunkTable maintains live per-tenant trunk snapshots refreshed by PG LISTEN tone_trunk_changed
// without writing static plaintext XML files or restarting FreeSWITCH.
type TrunkTable struct {
	loader func(ctx context.Context, tenantID string) ([]TrunkSnapshot, error)
	nowFn  func() time.Time

	mu       sync.RWMutex
	byTenant map[string]map[string]TrunkSnapshot
}

// NewTrunkTable initializes a live in-memory TrunkTable backed by loader.
func NewTrunkTable(loader func(ctx context.Context, tenantID string) ([]TrunkSnapshot, error)) *TrunkTable {
	return &TrunkTable{
		loader:   loader,
		nowFn:    func() time.Time { return time.Now().UTC() },
		byTenant: make(map[string]map[string]TrunkSnapshot),
	}
}

// ReplaceTenant atomically replaces the in-memory trunk snapshot set for tenantID.
func (t *TrunkTable) ReplaceTenant(tenantID string, snaps []TrunkSnapshot) {
	if t == nil {
		return
	}
	tid := strings.TrimSpace(tenantID)
	if tid == "" {
		return
	}
	next := make(map[string]TrunkSnapshot, len(snaps))
	for _, s := range snaps {
		if strings.TrimSpace(s.TrunkID) == "" {
			continue
		}
		if s.TenantID == "" {
			s.TenantID = tid
		}
		// Copy caller slice so callers cannot mutate table state after insert.
		if len(s.Callers) > 0 {
			cp := make([]string, len(s.Callers))
			copy(cp, s.Callers)
			s.Callers = cp
		}
		next[s.TrunkID] = s
	}
	t.mu.Lock()
	t.byTenant[tid] = next
	t.mu.Unlock()
}

// HandleNotify processes a PostgreSQL NOTIFY tone_trunk_changed payload and hot-reloads
// the affected tenant's trunk snapshots in memory.
func (t *TrunkTable) HandleNotify(ctx context.Context, payload string) error {
	if t == nil || t.loader == nil {
		return nil
	}
	tid := extractNotifyTenantID(payload)
	if tid == "" {
		return ErrInvalidIdentifier
	}
	snaps, err := t.loader(ctx, tid)
	if err != nil {
		return err
	}
	t.ReplaceTenant(tid, snaps)
	return nil
}

// Resolve returns the latest in-memory TrunkSnapshot for (tenantID, trunkID).
func (t *TrunkTable) Resolve(tenantID, trunkID string) (TrunkSnapshot, bool) {
	if t == nil {
		return TrunkSnapshot{}, false
	}
	tid := strings.TrimSpace(tenantID)
	kid := strings.TrimSpace(trunkID)
	t.mu.RLock()
	m := t.byTenant[tid]
	snap, ok := m[kid]
	t.mu.RUnlock()
	if !ok {
		return TrunkSnapshot{}, false
	}
	if len(snap.Callers) > 0 {
		cp := make([]string, len(snap.Callers))
		copy(cp, snap.Callers)
		snap.Callers = cp
	}
	return snap, true
}

// BuildOutboundLeg constructs single-leg FreeSWITCH dynamic originate channel variables and
// sofia/external dial target for snap, enforcing DID whitelist and reverse_reg NAT liveness.
// Caller must zero secret after this call; logs must pass commands through RedactESLCommand.
func (t *TrunkTable) BuildOutboundLeg(snap TrunkSnapshot, callee, callerID string, secret []byte) (vars map[string]string, target string, err error) {
	if !snap.Enabled {
		return nil, "", ErrTrunkDisabled
	}
	cleanCallee := strings.TrimSpace(callee)
	if !isSafeDialNumber(cleanCallee) {
		return nil, "", ErrInvalidDialNumber
	}
	cleanCaller := strings.TrimSpace(callerID)
	if !ValidateCallerID(snap.Callers, cleanCaller) {
		return nil, "", ErrCallerNotWhitelisted
	}

	now := time.Now().UTC()
	if t != nil && t.nowFn != nil {
		now = t.nowFn()
	}

	transport := strings.ToLower(strings.TrimSpace(snap.Transport))
	if transport == "" {
		transport = "udp"
	}

	var dest string
	if strings.EqualFold(strings.TrimSpace(snap.Mode), "reverse_reg") {
		src := strings.TrimSpace(snap.RegSourceAddr)
		if src == "" || !snap.RegExpiresAt.After(now) {
			return nil, "", ErrReverseRegOffline
		}
		ap, pErr := netip.ParseAddrPort(src)
		if pErr != nil {
			return nil, "", ErrReverseRegOffline
		}
		dest = netip.AddrPortFrom(ap.Addr().Unmap(), ap.Port()).String()
	} else {
		host := strings.TrimSpace(snap.Host)
		if host == "" || strings.ContainsAny(host, ",[]{}\r\n; @") {
			return nil, "", ErrInvalidIdentifier
		}
		port := snap.Port
		if port <= 0 {
			if transport == "tls" {
				port = 5061
			} else {
				port = 5060
			}
		}
		dest = net.JoinHostPort(host, strconv.Itoa(port))
	}

	target = "sofia/external/" + cleanCallee + "@" + dest

	vars = map[string]string{
		"tone_tenant_id":      snap.TenantID,
		"tone_trunk_id":       snap.TrunkID,
		"sip_h_X-Tone-Tenant": snap.TenantID,
	}
	if transport == "tcp" || transport == "tls" {
		vars["sip_transport"] = transport
	}
	if cleanCaller != "" {
		if !isSafeDialNumber(cleanCaller) {
			return nil, "", ErrCallerNotWhitelisted
		}
		vars["origination_caller_id_number"] = cleanCaller
	}
	if user := strings.TrimSpace(snap.AuthUser); user != "" {
		if strings.ContainsAny(user, ",[]{}\r\n; ") {
			return nil, "", ErrInvalidIdentifier
		}
		vars["sip_auth_username"] = user
	}
	if len(secret) > 0 {
		if bytesContainUnsafeESL(secret) {
			return nil, "", ErrInvalidIdentifier
		}
		vars["sip_auth_password"] = string(secret)
	}
	return vars, target, nil
}

// ValidateCallerID enforces the trunk DID whitelist. When allowed is empty, any callerID is permitted.
func ValidateCallerID(allowed []string, callerID string) bool {
	if len(allowed) == 0 {
		return true
	}
	want := normalizeDID(callerID)
	if want == "" {
		return false
	}
	for _, entry := range allowed {
		if normalizeDID(entry) == want {
			return true
		}
	}
	return false
}

// RedactESLCommand scrubs sip_auth_password, auth credentials, and secret channel vars from ESL command strings.
func RedactESLCommand(cmd string) string {
	out := eslSecretVarRe.ReplaceAllString(cmd, "$1=[REDACTED]")
	out = eslAuthCmdRe.ReplaceAllString(out, "${1}[REDACTED]")
	return out
}

// RedactDialVars returns a log-safe copy of channel variables with secret/password/token values masked.
func RedactDialVars(vars map[string]string) map[string]string {
	if len(vars) == 0 {
		return nil
	}
	out := make(map[string]string, len(vars))
	for k, v := range vars {
		lower := strings.ToLower(k)
		if strings.Contains(lower, "password") || strings.Contains(lower, "secret") || strings.Contains(lower, "token") {
			out[k] = "[REDACTED]"
		} else {
			out[k] = RedactESLCommand(v)
		}
	}
	return out
}

func extractNotifyTenantID(payload string) string {
	trimmed := strings.TrimSpace(payload)
	if trimmed == "" {
		return ""
	}
	if strings.HasPrefix(trimmed, "{") {
		var obj struct {
			TenantID string `json:"tenant_id"`
		}
		if err := json.Unmarshal([]byte(trimmed), &obj); err == nil {
			return strings.TrimSpace(obj.TenantID)
		}
		return ""
	}
	if idx := strings.IndexAny(trimmed, ":|"); idx > 0 {
		return strings.TrimSpace(trimmed[:idx])
	}
	return trimmed
}

func normalizeDID(raw string) string {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return ""
	}
	var digits strings.Builder
	for i := 0; i < len(trimmed); i++ {
		c := trimmed[i]
		if c >= '0' && c <= '9' {
			digits.WriteByte(c)
		}
	}
	d := digits.String()
	if strings.HasPrefix(d, "00") && len(d) > 4 {
		d = d[2:]
	}
	return d
}

func isSafeDialNumber(s string) bool {
	if s == "" || len(s) > 32 {
		return false
	}
	for i := 0; i < len(s); i++ {
		c := s[i]
		ok := (c >= '0' && c <= '9') || (i == 0 && c == '+') || c == '*' || c == '#'
		if !ok {
			return false
		}
	}
	return true
}

func bytesContainUnsafeESL(b []byte) bool {
	for _, c := range b {
		switch c {
		case ',', '[', ']', '{', '}', '\r', '\n', ';', ' ':
			return true
		}
	}
	return false
}
