package sip

import (
	"bufio"
	"bytes"
	"context"
	"crypto/rand"
	"crypto/tls"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"net"
	"strconv"
	"strings"
	"syscall"
	"time"
)

const (
	// DefaultProbeTimeout is the default RFC 3261 SIP OPTIONS probe timeout.
	DefaultProbeTimeout = 3 * time.Second

	maxSIPProbeBytes = 8192
)

var (
	ErrMalformedSIPMessage = errors.New("sip: malformed sip message")
	ErrUnsupportedTransport = errors.New("sip: unsupported transport")
)

// ProbeTarget configures a single RFC 3261 SIP OPTIONS probe.
type ProbeTarget struct {
	Host        string
	Port        int
	Transport   string // "udp" | "tcp" | "tls"
	Timeout     time.Duration
	TLSConfig   *tls.Config
	DialControl func(network, address string, c syscall.RawConn) error
}

// ProbeResult captures the outcome, latency, SIP status, and peer UA fingerprint of a SIP OPTIONS probe.
type ProbeResult struct {
	Host       string `json:"host"`
	Port       int    `json:"port"`
	Transport  string `json:"transport"`
	Reachable  bool   `json:"reachable"`
	Status     string `json:"status"` // "ok" | "auth_required" | "forbidden" | "unreachable" | "timeout" | "error"
	SIPCode    int    `json:"sip_code"`
	Reason     string `json:"reason,omitempty"`
	RTTMS      int    `json:"rtt_ms"`
	UserAgent  string `json:"user_agent,omitempty"`
	VendorHint string `json:"vendor_hint,omitempty"`
	Detail     string `json:"detail,omitempty"`
}

// ProbeOptions sends a standards-compliant RFC 3261 SIP OPTIONS request (Max-Forwards: 0)
// over udp, tcp, or tls, measuring real RTT and extracting peer Server/User-Agent fingerprints.
func ProbeOptions(ctx context.Context, target ProbeTarget) ProbeResult {
	host := strings.TrimSpace(target.Host)
	transport := strings.ToLower(strings.TrimSpace(target.Transport))
	if transport == "" {
		transport = "udp"
	}
	port := target.Port
	if port <= 0 {
		if transport == "tls" {
			port = 5061
		} else {
			port = 5060
		}
	}

	res := ProbeResult{
		Host:      host,
		Port:      port,
		Transport: transport,
		Status:    "error",
	}
	if host == "" || port < 1 || port > 65535 {
		res.Detail = "invalid host or port"
		return res
	}
	if transport != "udp" && transport != "tcp" && transport != "tls" {
		res.Detail = ErrUnsupportedTransport.Error()
		return res
	}

	timeout := target.Timeout
	if timeout <= 0 {
		timeout = DefaultProbeTimeout
	}
	probeCtx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()

	addr := net.JoinHostPort(host, strconv.Itoa(port))
	dialer := &net.Dialer{
		Timeout: timeout,
		Control: target.DialControl,
	}

	start := time.Now()
	var conn net.Conn
	var err error

	switch transport {
	case "udp":
		conn, err = dialer.DialContext(probeCtx, "udp", addr)
	case "tcp":
		conn, err = dialer.DialContext(probeCtx, "tcp", addr)
	case "tls":
		rawConn, dErr := dialer.DialContext(probeCtx, "tcp", addr)
		if dErr != nil {
			err = dErr
		} else {
			var tlsCfg *tls.Config
			if target.TLSConfig != nil {
				tlsCfg = target.TLSConfig.Clone()
			} else {
				tlsCfg = &tls.Config{
					ServerName: host,
					MinVersion: tls.VersionTLS12,
				}
			}
			tlsConn := tls.Client(rawConn, tlsCfg)
			if hsErr := tlsConn.HandshakeContext(probeCtx); hsErr != nil {
				_ = rawConn.Close()
				err = hsErr
			} else {
				conn = tlsConn
			}
		}
	}
	if err != nil {
		res.RTTMS = int(time.Since(start).Milliseconds())
		res.Status = classifyProbeErr(err)
		res.Detail = err.Error()
		return res
	}
	defer func() {
		_ = conn.Close()
	}()

	if deadline, ok := probeCtx.Deadline(); ok {
		if dlErr := conn.SetDeadline(deadline); dlErr != nil {
			res.Status = "error"
			res.Detail = dlErr.Error()
			return res
		}
	}

	localHost, localPort := extractLocalHostPort(conn.LocalAddr())
	reqBytes := buildOptionsRequest(host, port, transport, localHost, localPort)

	if _, wErr := conn.Write(reqBytes); wErr != nil {
		res.RTTMS = int(time.Since(start).Milliseconds())
		res.Status = classifyProbeErr(wErr)
		res.Detail = wErr.Error()
		return res
	}

	rawResp, rErr := readSIPMessage(conn, transport == "udp")
	res.RTTMS = int(time.Since(start).Milliseconds())
	if rErr != nil {
		res.Status = classifyProbeErr(rErr)
		res.Detail = rErr.Error()
		return res
	}

	code, reason, headers, pErr := ParseSIPResponse(rawResp)
	if pErr != nil {
		res.Status = "error"
		res.Detail = pErr.Error()
		return res
	}

	res.SIPCode = code
	res.Reason = reason
	ua := headers["user-agent"]
	if ua == "" {
		ua = headers["server"]
	}
	res.UserAgent = ua
	res.VendorHint = IdentifySIPVendor(ua)

	switch code {
	case 200, 404:
		res.Reachable = true
		res.Status = "ok"
		res.Detail = fmt.Sprintf("SIP %d %s", code, reason)
	case 401, 407:
		res.Reachable = true
		res.Status = "auth_required"
		res.Detail = fmt.Sprintf("SIP %d %s", code, reason)
	case 403:
		res.Reachable = true
		res.Status = "forbidden"
		res.Detail = fmt.Sprintf("SIP %d %s", code, reason)
	default:
		res.Reachable = false
		res.Status = "error"
		res.Detail = fmt.Sprintf("SIP %d %s", code, reason)
	}
	return res
}

// ParseSIPResponse parses a raw RFC 3261 SIP response message into status code, reason phrase,
// and lowercase-keyed headers.
func ParseSIPResponse(raw []byte) (code int, reason string, headers map[string]string, err error) {
	trimmed := bytes.TrimLeft(raw, "\r\n")
	if len(trimmed) == 0 {
		return 0, "", nil, ErrMalformedSIPMessage
	}

	br := bufio.NewReader(bytes.NewReader(trimmed))
	statusLine, rErr := br.ReadString('\n')
	if rErr != nil && !errors.Is(rErr, io.EOF) {
		return 0, "", nil, ErrMalformedSIPMessage
	}
	statusLine = strings.TrimRight(statusLine, "\r\n")
	parts := strings.SplitN(statusLine, " ", 3)
	if len(parts) < 2 || !strings.HasPrefix(strings.ToUpper(parts[0]), "SIP/2.0") {
		return 0, "", nil, ErrMalformedSIPMessage
	}
	parsedCode, cErr := strconv.Atoi(strings.TrimSpace(parts[1]))
	if cErr != nil || parsedCode < 100 || parsedCode > 699 {
		return 0, "", nil, ErrMalformedSIPMessage
	}
	if len(parts) == 3 {
		reason = strings.TrimSpace(parts[2])
	}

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
			k := strings.ToLower(strings.TrimSpace(clean[:colon]))
			v := strings.TrimSpace(clean[colon+1:])
			if _, exists := headers[k]; !exists {
				headers[k] = v
			}
		}
		if errors.Is(lErr, io.EOF) {
			break
		}
	}
	return parsedCode, reason, headers, nil
}

// IdentifySIPVendor maps common peer Server / User-Agent strings to a human-readable gateway vendor hint.
func IdentifySIPVendor(ua string) string {
	lower := strings.ToLower(strings.TrimSpace(ua))
	if lower == "" {
		return ""
	}
	vendors := []struct {
		needle string
		label  string
	}{
		{"yeastar", "Yeastar"},
		{"dinstar", "Dinstar"},
		{"synway", "Synway"},
		{"grandstream", "Grandstream"},
		{"newrock", "NewRock"},
		{"huawei", "Huawei"},
		{"cisco", "Cisco"},
		{"sangoma", "Sangoma"},
		{"audiocodes", "AudioCodes"},
		{"avaya", "Avaya"},
		{"freeswitch", "FreeSWITCH"},
		{"asterisk", "Asterisk"},
		{"kamailio", "Kamailio"},
		{"opensips", "OpenSIPS"},
		{"openser", "OpenSER"},
		{"3cx", "3CX"},
		{"vos", "VOS"},
	}
	for _, v := range vendors {
		if strings.Contains(lower, v.needle) {
			return v.label
		}
	}
	return ""
}

func buildOptionsRequest(host string, port int, transport, localHost, localPort string) []byte {
	branch := "z9hG4bK" + randomHex(8)
	tag := randomHex(4)
	callID := randomHex(8) + "@" + localHost
	proto := strings.ToUpper(transport)
	targetAddr := net.JoinHostPort(host, strconv.Itoa(port))
	localAddr := net.JoinHostPort(localHost, localPort)

	var sb strings.Builder
	sb.Grow(384)
	sb.WriteString("OPTIONS sip:")
	sb.WriteString(targetAddr)
	sb.WriteString(" SIP/2.0\r\n")
	sb.WriteString("Via: SIP/2.0/")
	sb.WriteString(proto)
	sb.WriteString(" ")
	sb.WriteString(localAddr)
	sb.WriteString(";branch=")
	sb.WriteString(branch)
	sb.WriteString(";rport\r\n")
	sb.WriteString("Max-Forwards: 0\r\n")
	sb.WriteString("From: <sip:tone-probe@")
	sb.WriteString(formatSIPHost(localHost))
	sb.WriteString(">;tag=")
	sb.WriteString(tag)
	sb.WriteString("\r\n")
	sb.WriteString("To: <sip:")
	sb.WriteString(targetAddr)
	sb.WriteString(">\r\n")
	sb.WriteString("Call-ID: ")
	sb.WriteString(callID)
	sb.WriteString("\r\n")
	sb.WriteString("CSeq: 1 OPTIONS\r\n")
	sb.WriteString("Contact: <sip:tone-probe@")
	sb.WriteString(localAddr)
	sb.WriteString(";transport=")
	sb.WriteString(transport)
	sb.WriteString(">\r\n")
	sb.WriteString("Accept: application/sdp\r\n")
	sb.WriteString("User-Agent: Tone/1.0\r\n")
	sb.WriteString("Content-Length: 0\r\n\r\n")
	return []byte(sb.String())
}

func readSIPMessage(conn net.Conn, datagram bool) ([]byte, error) {
	if datagram {
		buf := make([]byte, maxSIPProbeBytes)
		n, err := conn.Read(buf)
		if err != nil {
			return nil, err
		}
		return buf[:n], nil
	}

	var out bytes.Buffer
	tmp := make([]byte, 2048)
	for out.Len() < maxSIPProbeBytes {
		n, err := conn.Read(tmp)
		if n > 0 {
			out.Write(tmp[:n])
			if bytes.Contains(out.Bytes(), []byte("\r\n\r\n")) || bytes.Contains(out.Bytes(), []byte("\n\n")) {
				return out.Bytes(), nil
			}
		}
		if err != nil {
			if out.Len() > 0 && errors.Is(err, io.EOF) {
				return out.Bytes(), nil
			}
			return nil, err
		}
	}
	return out.Bytes(), nil
}

func classifyProbeErr(err error) string {
	if err == nil {
		return "ok"
	}
	if errors.Is(err, context.DeadlineExceeded) {
		return "timeout"
	}
	var netErr net.Error
	if errors.As(err, &netErr) && netErr.Timeout() {
		return "timeout"
	}
	return "unreachable"
}

func extractLocalHostPort(addr net.Addr) (string, string) {
	if addr == nil {
		return "127.0.0.1", "5060"
	}
	host, port, err := net.SplitHostPort(addr.String())
	if err != nil || host == "" {
		return "127.0.0.1", "5060"
	}
	if port == "" {
		port = "5060"
	}
	return host, port
}

func formatSIPHost(host string) string {
	if strings.Contains(host, ":") && !strings.HasPrefix(host, "[") {
		return "[" + host + "]"
	}
	return host
}

func randomHex(numBytes int) string {
	buf := make([]byte, numBytes)
	_, err := rand.Read(buf)
	if err != nil {
		return "00000000"
	}
	return hex.EncodeToString(buf)
}
