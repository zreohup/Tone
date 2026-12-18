package sip

import (
	"bufio"
	"bytes"
	"context"
	"crypto/md5"
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"net"
	"net/netip"
	"strconv"
	"strings"
	"sync"
	"time"
)

const (
	// DefaultKeepaliveInterval is the 25s symmetric-NAT pinhole keepalive cadence for reverse_reg gateways.
	DefaultKeepaliveInterval = 25 * time.Second
	defaultNonceTTL          = 60 * time.Second
	defaultRegExpiresSec     = 120
	minRegExpiresSec         = 30
	maxRegExpiresSec         = 3600
	reverseSecretLen         = 32
	base62Alphabet           = "0123456789ABCDEFGHIJKLMNOPQRSTUVWXYZabcdefghijklmnopqrstuvwxyz"
)

var (
	ErrInvalidSourceAddr = errors.New("sip: invalid peer source address")
	ErrNotRegisterMethod = errors.New("sip: expected SIP REGISTER request")
)

// TrunkAuthRecord carries the encrypted trunk credential envelope resolved for a reverse_reg auth_user.
type TrunkAuthRecord struct {
	TenantID  string
	TrunkID   string
	ManagedBy string
	AuthUser  string
	SecretEnc []byte
	DEKWrap   []byte
	Enabled   bool
}

// RegBinding records an authenticated reverse_reg gateway locked to its symmetric NAT socket source.
type RegBinding struct {
	TenantID   string    `json:"tenant_id"`
	TrunkID    string    `json:"trunk_id"`
	AuthUser   string    `json:"auth_user"`
	SourceAddr string    `json:"reg_source_addr"`
	ContactURI string    `json:"reg_contact_uri"`
	UserAgent  string    `json:"reg_user_agent"`
	ExpiresAt  time.Time `json:"reg_expires_at"`
	LastSeenAt time.Time `json:"last_reg_at"`
}

// RegistrarConfig wires storage, ephemeral secret verification, and keepalive transport for Registrar.
type RegistrarConfig struct {
	Realm             string
	KeepaliveInterval time.Duration
	NonceTTL          time.Duration
	NowFn             func() time.Time
	ResolveTrunk      func(ctx context.Context, authUser string) (*TrunkAuthRecord, error)
	VerifySecret      func(ctx context.Context, rec *TrunkAuthRecord, verify func(plain []byte) bool) error
	TouchRegistration func(ctx context.Context, b RegBinding, expiresSec int) error
	SendKeepalive     func(ctx context.Context, b RegBinding) error
}

// Registrar authenticates reverse_reg SIP REGISTER requests with constant-time Digest verification,
// locks symmetric NAT source addresses, and maintains 25s NAT pinhole keepalives.
type Registrar struct {
	cfg      RegistrarConfig
	mu       sync.RWMutex
	nonces   map[string]time.Time
	bindings map[string]RegBinding // key: tenantID + "|" + trunkID
}

// NewRegistrar initializes a reverse_reg SIP Registrar.
func NewRegistrar(cfg RegistrarConfig) *Registrar {
	if strings.TrimSpace(cfg.Realm) == "" {
		cfg.Realm = "tone"
	}
	if cfg.KeepaliveInterval <= 0 {
		cfg.KeepaliveInterval = DefaultKeepaliveInterval
	}
	if cfg.NonceTTL <= 0 {
		cfg.NonceTTL = defaultNonceTTL
	}
	if cfg.NowFn == nil {
		cfg.NowFn = func() time.Time { return time.Now().UTC() }
	}
	return &Registrar{
		cfg:      cfg,
		nonces:   make(map[string]time.Time),
		bindings: make(map[string]RegBinding),
	}
}

// GenerateReverseCreds generates a globally unique reverse_reg auth_user (gw_<short>_<rand8>)
// and a 32-character alphanumeric high-entropy secret free of SIP/dial-string delimiter characters.
func GenerateReverseCreds(tenantCode string) (authUser string, secret string, err error) {
	short := sanitizeShortCode(tenantCode)
	var suffixBytes [4]byte
	if _, err = rand.Read(suffixBytes[:]); err != nil {
		return "", "", fmt.Errorf("sip: generate auth_user entropy: %w", err)
	}
	authUser = fmt.Sprintf("gw_%s_%s", short, hex.EncodeToString(suffixBytes[:]))

	secret, err = randomBase62(reverseSecretLen)
	if err != nil {
		return "", "", fmt.Errorf("sip: generate secret entropy: %w", err)
	}
	return authUser, secret, nil
}

// VerifyDigestResponse validates an RFC 2617 / RFC 3261 / RFC 7616 SIP Digest response
// using constant-time comparison and zeroes intermediate secret-bearing buffers before returning.
func VerifyDigestResponse(method, uri, username, realm, nonce, nc, cnonce, qop, algo string, secret []byte, clientResp string) bool {
	got := strings.ToLower(strings.TrimSpace(clientResp))
	if got == "" || username == "" || realm == "" || nonce == "" || len(secret) == 0 {
		return false
	}

	alg := strings.ToUpper(strings.TrimSpace(algo))
	if alg == "" {
		alg = "MD5"
	}
	if alg != "MD5" && alg != "SHA-256" && alg != "SHA256" {
		return false
	}

	hashHex := func(data []byte) string {
		if alg == "SHA-256" || alg == "SHA256" {
			sum := sha256.Sum256(data)
			return hex.EncodeToString(sum[:])
		}
		sum := md5.Sum(data)
		return hex.EncodeToString(sum[:])
	}

	ha1Buf := make([]byte, 0, len(username)+1+len(realm)+1+len(secret))
	ha1Buf = append(ha1Buf, username...)
	ha1Buf = append(ha1Buf, ':')
	ha1Buf = append(ha1Buf, realm...)
	ha1Buf = append(ha1Buf, ':')
	ha1Buf = append(ha1Buf, secret...)
	defer clear(ha1Buf)

	ha1 := hashHex(ha1Buf)
	ha2 := hashHex([]byte(strings.ToUpper(strings.TrimSpace(method)) + ":" + uri))

	var expected string
	qopClean := strings.ToLower(strings.TrimSpace(qop))
	if qopClean == "auth" || qopClean == "auth-int" {
		if nc == "" || cnonce == "" {
			return false
		}
		expected = hashHex([]byte(ha1 + ":" + nonce + ":" + nc + ":" + cnonce + ":" + qopClean + ":" + ha2))
	} else {
		expected = hashHex([]byte(ha1 + ":" + nonce + ":" + ha2))
	}

	if len(expected) != len(got) {
		return false
	}
	return subtle.ConstantTimeCompare([]byte(expected), []byte(got)) == 1
}

// HandleRegister processes a raw SIP REGISTER packet from sourceAddr (the real transport socket peer),
// enforcing Digest authentication and locking the symmetric NAT source address.
func (r *Registrar) HandleRegister(ctx context.Context, sourceAddr string, rawSIP []byte) (reply []byte, binding *RegBinding, err error) {
	peerAddr, pErr := netip.ParseAddrPort(strings.TrimSpace(sourceAddr))
	if pErr != nil {
		return nil, nil, ErrInvalidSourceAddr
	}
	normSource := netip.AddrPortFrom(peerAddr.Addr().Unmap(), peerAddr.Port()).String()

	method, reqURI, headers, parseErr := parseSIPRequest(rawSIP)
	if parseErr != nil {
		return nil, nil, parseErr
	}
	if !strings.EqualFold(method, "REGISTER") {
		return nil, nil, ErrNotRegisterMethod
	}

	now := r.cfg.NowFn()
	authHdr := headers["authorization"]
	if authHdr == "" {
		nonce := r.issueNonce(now)
		return buildRegisterChallenge(headers, peerAddr, r.cfg.Realm, nonce, false), nil, nil
	}

	params := parseDigestParams(authHdr)
	username := params["username"]
	nonce := params["nonce"]
	if username == "" || nonce == "" || params["response"] == "" {
		fresh := r.issueNonce(now)
		return buildRegisterChallenge(headers, peerAddr, r.cfg.Realm, fresh, false), nil, nil
	}

	if !r.validateNonce(nonce, now) {
		fresh := r.issueNonce(now)
		return buildRegisterChallenge(headers, peerAddr, r.cfg.Realm, fresh, true), nil, nil
	}

	if r.cfg.ResolveTrunk == nil || r.cfg.VerifySecret == nil {
		return buildRegisterSimpleReply(headers, peerAddr, 503, "Service Unavailable"), nil, errors.New("sip: registrar callbacks not configured")
	}

	rec, resErr := r.cfg.ResolveTrunk(ctx, username)
	if resErr != nil || rec == nil || !rec.Enabled {
		return buildRegisterSimpleReply(headers, peerAddr, 403, "Forbidden"), nil, nil
	}

	digestURI := params["uri"]
	if digestURI == "" {
		digestURI = reqURI
	}
	realm := params["realm"]
	if realm == "" {
		realm = r.cfg.Realm
	}

	var matched bool
	vErr := r.cfg.VerifySecret(ctx, rec, func(plain []byte) bool {
		matched = VerifyDigestResponse(
			"REGISTER",
			digestURI,
			username,
			realm,
			nonce,
			params["nc"],
			params["cnonce"],
			params["qop"],
			params["algorithm"],
			plain,
			params["response"],
		)
		return matched
	})
	if vErr != nil || !matched {
		return buildRegisterSimpleReply(headers, peerAddr, 403, "Forbidden"), nil, nil
	}

	expiresSec := parseRegisterExpires(headers)
	key := rec.TenantID + "|" + rec.TrunkID
	b := RegBinding{
		TenantID:   rec.TenantID,
		TrunkID:    rec.TrunkID,
		AuthUser:   rec.AuthUser,
		SourceAddr: normSource,
		ContactURI: headers["contact"],
		UserAgent:  headers["user-agent"],
		LastSeenAt: now,
		ExpiresAt:  now.Add(time.Duration(expiresSec) * time.Second),
	}

	r.mu.Lock()
	if expiresSec == 0 {
		delete(r.bindings, key)
	} else {
		r.bindings[key] = b
	}
	r.mu.Unlock()

	if r.cfg.TouchRegistration != nil {
		if tErr := r.cfg.TouchRegistration(ctx, b, expiresSec); tErr != nil {
			return buildRegisterSimpleReply(headers, peerAddr, 500, "Server Internal Error"), nil, tErr
		}
	}

	return buildRegisterOK(headers, peerAddr, expiresSec), &b, nil
}

// LookupBinding returns the current non-expired reverse_reg binding for (tenantID, trunkID).
func (r *Registrar) LookupBinding(tenantID, trunkID string) (RegBinding, bool) {
	if r == nil {
		return RegBinding{}, false
	}
	now := r.cfg.NowFn()
	key := strings.TrimSpace(tenantID) + "|" + strings.TrimSpace(trunkID)
	r.mu.RLock()
	b, ok := r.bindings[key]
	r.mu.RUnlock()
	if !ok || !b.ExpiresAt.After(now) {
		return RegBinding{}, false
	}
	return b, true
}

// RunKeepalive ticks every KeepaliveInterval (default 25s) to maintain symmetric NAT pinholes
// for all active reverse_reg gateways until ctx is canceled.
func (r *Registrar) RunKeepalive(ctx context.Context) error {
	ticker := time.NewTicker(r.cfg.KeepaliveInterval)
	defer ticker.Stop()

	for {
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-ticker.C:
			r.sendKeepaliveCycle(ctx)
		}
	}
}

func (r *Registrar) sendKeepaliveCycle(ctx context.Context) {
	now := r.cfg.NowFn()
	var active []RegBinding

	r.mu.Lock()
	for k, b := range r.bindings {
		if !b.ExpiresAt.After(now) {
			delete(r.bindings, k)
			continue
		}
		active = append(active, b)
	}
	r.mu.Unlock()

	sendFn := r.cfg.SendKeepalive
	if sendFn == nil {
		sendFn = sendDefaultUDPKeepalive
	}
	for _, b := range active {
		if ctx.Err() != nil {
			return
		}
		_ = sendFn(ctx, b)
	}
}

func sendDefaultUDPKeepalive(ctx context.Context, b RegBinding) error {
	dialer := &net.Dialer{Timeout: 500 * time.Millisecond}
	conn, err := dialer.DialContext(ctx, "udp", b.SourceAddr)
	if err != nil {
		return err
	}
	defer func() {
		_ = conn.Close()
	}()
	_ = conn.SetWriteDeadline(time.Now().Add(500 * time.Millisecond))
	_, err = conn.Write([]byte("\r\n\r\n"))
	return err
}

func (r *Registrar) issueNonce(now time.Time) string {
	nonce := randomHex(16)
	r.mu.Lock()
	for k, exp := range r.nonces {
		if !exp.After(now) {
			delete(r.nonces, k)
		}
	}
	r.nonces[nonce] = now.Add(r.cfg.NonceTTL)
	r.mu.Unlock()
	return nonce
}

func (r *Registrar) validateNonce(nonce string, now time.Time) bool {
	r.mu.RLock()
	exp, ok := r.nonces[nonce]
	r.mu.RUnlock()
	return ok && exp.After(now)
}

func parseSIPRequest(raw []byte) (method, reqURI string, headers map[string]string, err error) {
	trimmed := bytes.TrimLeft(raw, "\r\n")
	if len(trimmed) == 0 {
		return "", "", nil, ErrMalformedSIPMessage
	}
	br := bufio.NewReader(bytes.NewReader(trimmed))
	reqLine, rErr := br.ReadString('\n')
	if rErr != nil && !errors.Is(rErr, io.EOF) {
		return "", "", nil, ErrMalformedSIPMessage
	}
	parts := strings.SplitN(strings.TrimRight(reqLine, "\r\n"), " ", 3)
	if len(parts) < 3 || !strings.HasPrefix(strings.ToUpper(parts[2]), "SIP/2.0") {
		return "", "", nil, ErrMalformedSIPMessage
	}
	method = strings.TrimSpace(parts[0])
	reqURI = strings.TrimSpace(parts[1])

	headers = make(map[string]string)
	for {
		line, lErr := br.ReadString('\n')
		if lErr != nil && !errors.Is(lErr, io.EOF) {
			break
		}
		clean := strings.TrimRight(line, "\r\n")
		if clean == "" {
			break
		}
		colon := strings.IndexByte(clean, ':')
		if colon > 0 {
			k := normalizeSIPHeaderKey(clean[:colon])
			v := strings.TrimSpace(clean[colon+1:])
			if _, exists := headers[k]; !exists {
				headers[k] = v
			}
		}
		if errors.Is(lErr, io.EOF) {
			break
		}
	}
	return method, reqURI, headers, nil
}

func normalizeSIPHeaderKey(raw string) string {
	k := strings.ToLower(strings.TrimSpace(raw))
	switch k {
	case "v":
		return "via"
	case "f":
		return "from"
	case "t":
		return "to"
	case "i":
		return "call-id"
	case "m":
		return "contact"
	default:
		return k
	}
}

func parseDigestParams(header string) map[string]string {
	out := make(map[string]string)
	trimmed := strings.TrimSpace(header)
	if len(trimmed) >= 6 && strings.EqualFold(trimmed[:6], "Digest") {
		trimmed = strings.TrimSpace(trimmed[6:])
	}
	for len(trimmed) > 0 {
		trimmed = strings.TrimLeft(trimmed, " ,\t")
		if trimmed == "" {
			break
		}
		eq := strings.IndexByte(trimmed, '=')
		if eq <= 0 {
			break
		}
		key := strings.ToLower(strings.TrimSpace(trimmed[:eq]))
		rest := strings.TrimSpace(trimmed[eq+1:])
		var val string
		if strings.HasPrefix(rest, "\"") {
			rest = rest[1:]
			end := strings.IndexByte(rest, '"')
			if end < 0 {
				val = rest
				trimmed = ""
			} else {
				val = rest[:end]
				trimmed = rest[end+1:]
			}
		} else {
			comma := strings.IndexByte(rest, ',')
			if comma < 0 {
				val = strings.TrimSpace(rest)
				trimmed = ""
			} else {
				val = strings.TrimSpace(rest[:comma])
				trimmed = rest[comma+1:]
			}
		}
		out[key] = val
	}
	return out
}

func parseRegisterExpires(headers map[string]string) int {
	if raw := strings.TrimSpace(headers["expires"]); raw != "" {
		if n, err := strconv.Atoi(raw); err == nil {
			if n == 0 {
				return 0
			}
			return clampRegExpires(n)
		}
	}
	if contact := headers["contact"]; contact != "" {
		lower := strings.ToLower(contact)
		if idx := strings.Index(lower, "expires="); idx >= 0 {
			rest := lower[idx+len("expires="):]
			if semi := strings.IndexAny(rest, ";,> \t"); semi >= 0 {
				rest = rest[:semi]
			}
			if n, err := strconv.Atoi(strings.TrimSpace(rest)); err == nil {
				if n == 0 {
					return 0
				}
				return clampRegExpires(n)
			}
		}
	}
	return defaultRegExpiresSec
}

func clampRegExpires(n int) int {
	if n < minRegExpiresSec {
		return minRegExpiresSec
	}
	if n > maxRegExpiresSec {
		return maxRegExpiresSec
	}
	return n
}

func decorateViaNAT(via string, peer netip.AddrPort) string {
	if via == "" {
		return ""
	}
	out := via
	if !strings.Contains(strings.ToLower(out), "received=") {
		out += ";received=" + peer.Addr().Unmap().String()
	}
	if strings.Contains(strings.ToLower(out), ";rport") && !strings.Contains(strings.ToLower(out), ";rport=") {
		out = strings.Replace(out, ";rport", ";rport="+strconv.Itoa(int(peer.Port())), 1)
	}
	return out
}

func ensureToTag(to string) string {
	if to == "" || strings.Contains(strings.ToLower(to), ";tag=") {
		return to
	}
	return to + ";tag=" + randomHex(4)
}

func buildRegisterChallenge(headers map[string]string, peer netip.AddrPort, realm, nonce string, stale bool) []byte {
	var sb strings.Builder
	sb.WriteString("SIP/2.0 401 Unauthorized\r\n")
	writeCommonReplyHeaders(&sb, headers, peer)
	sb.WriteString("WWW-Authenticate: Digest realm=\"")
	sb.WriteString(realm)
	sb.WriteString("\", nonce=\"")
	sb.WriteString(nonce)
	sb.WriteString("\", algorithm=MD5, qop=\"auth\"")
	if stale {
		sb.WriteString(", stale=true")
	}
	sb.WriteString("\r\nContent-Length: 0\r\n\r\n")
	return []byte(sb.String())
}

func buildRegisterOK(headers map[string]string, peer netip.AddrPort, expiresSec int) []byte {
	var sb strings.Builder
	sb.WriteString("SIP/2.0 200 OK\r\n")
	writeCommonReplyHeaders(&sb, headers, peer)
	if contact := headers["contact"]; contact != "" {
		sb.WriteString("Contact: ")
		sb.WriteString(contact)
		sb.WriteString("\r\n")
	}
	sb.WriteString("Expires: ")
	sb.WriteString(strconv.Itoa(expiresSec))
	sb.WriteString("\r\nContent-Length: 0\r\n\r\n")
	return []byte(sb.String())
}

func buildRegisterSimpleReply(headers map[string]string, peer netip.AddrPort, code int, reason string) []byte {
	var sb strings.Builder
	sb.WriteString("SIP/2.0 ")
	sb.WriteString(strconv.Itoa(code))
	sb.WriteString(" ")
	sb.WriteString(reason)
	sb.WriteString("\r\n")
	writeCommonReplyHeaders(&sb, headers, peer)
	sb.WriteString("Content-Length: 0\r\n\r\n")
	return []byte(sb.String())
}

func writeCommonReplyHeaders(sb *strings.Builder, headers map[string]string, peer netip.AddrPort) {
	if via := decorateViaNAT(headers["via"], peer); via != "" {
		sb.WriteString("Via: ")
		sb.WriteString(via)
		sb.WriteString("\r\n")
	}
	if from := headers["from"]; from != "" {
		sb.WriteString("From: ")
		sb.WriteString(from)
		sb.WriteString("\r\n")
	}
	if to := ensureToTag(headers["to"]); to != "" {
		sb.WriteString("To: ")
		sb.WriteString(to)
		sb.WriteString("\r\n")
	}
	if cid := headers["call-id"]; cid != "" {
		sb.WriteString("Call-ID: ")
		sb.WriteString(cid)
		sb.WriteString("\r\n")
	}
	if cseq := headers["cseq"]; cseq != "" {
		sb.WriteString("CSeq: ")
		sb.WriteString(cseq)
		sb.WriteString("\r\n")
	}
	sb.WriteString("Server: Tone/1.0\r\n")
}

func sanitizeShortCode(raw string) string {
	var b strings.Builder
	for _, r := range strings.ToLower(strings.TrimSpace(raw)) {
		if (r >= 'a' && r <= 'z') || (r >= '0' && r <= '9') {
			b.WriteRune(r)
			if b.Len() >= 8 {
				break
			}
		}
	}
	if b.Len() == 0 {
		return "org"
	}
	return b.String()
}

func randomBase62(length int) (string, error) {
	const maxUnbiased = 248 // 248 = 62 * 4
	out := make([]byte, 0, length)
	var buf [64]byte
	for len(out) < length {
		if _, err := rand.Read(buf[:]); err != nil {
			return "", err
		}
		for _, b := range buf {
			if b < maxUnbiased {
				out = append(out, base62Alphabet[int(b)%len(base62Alphabet)])
				if len(out) == length {
					break
				}
			}
		}
	}
	return string(out), nil
}
