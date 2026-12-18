package sip

import (
	"fmt"
	"net/url"
	"regexp"
	"strings"
)

const (
	DefaultMediaStreamWSURL = "ws://toned:8090/internal/media/ws"
	DefaultMediaTenantID    = "local"
	DefaultMediaDirection   = "outbound"
)

func init() {
	eslSecretVarRe = regexp.MustCompile(`(?i)\b(sip_auth_password|sip_auth_secret|auth_password|password|secret|media_token|token)=([^,&}\];'\s]+)`)
}

// MediaStreamParams holds call identity and routing metadata attached to a FreeSWITCH
// uuid_audio_stream WebSocket connection back to toned /internal/media/ws.
type MediaStreamParams struct {
	CallID    string
	TenantID  string
	Direction string
	Caller    string
	Callee    string
	RouteID   string
	TrunkID   string
	EntryID   string
	BatchID   string
	DeptID    string
	Token     string
}

// BuildMediaStreamURL builds a URL-encoded WebSocket URL for FreeSWITCH uuid_audio_stream.
// Empty baseWSURL defaults to DefaultMediaStreamWSURL, empty TenantID defaults to "local",
// empty Direction defaults to "outbound", and empty optional fields are omitted.
func BuildMediaStreamURL(baseWSURL string, p MediaStreamParams) string {
	rawBase := strings.TrimSpace(baseWSURL)
	if rawBase == "" {
		rawBase = DefaultMediaStreamWSURL
	}
	u, err := url.Parse(rawBase)
	if err != nil || u.Scheme == "" || u.Host == "" {
		u, _ = url.Parse(DefaultMediaStreamWSURL)
	}

	q := u.Query()
	tid := strings.TrimSpace(p.TenantID)
	if tid == "" {
		tid = DefaultMediaTenantID
	}
	dir := strings.TrimSpace(p.Direction)
	if dir == "" {
		dir = DefaultMediaDirection
	}

	cid := strings.TrimSpace(p.CallID)
	preserveUUIDVar := cid == "${uuid}"
	if cid != "" {
		q.Set("call_id", cid)
	}
	q.Set("tenant_id", tid)
	q.Set("direction", dir)

	setIfNonEmpty(q, "caller", p.Caller)
	setIfNonEmpty(q, "callee", p.Callee)
	setIfNonEmpty(q, "route_id", p.RouteID)
	setIfNonEmpty(q, "trunk_id", p.TrunkID)
	setIfNonEmpty(q, "entry_id", p.EntryID)
	setIfNonEmpty(q, "batch_id", p.BatchID)
	setIfNonEmpty(q, "dept_id", p.DeptID)
	setIfNonEmpty(q, "media_token", p.Token)

	encoded := q.Encode()
	if preserveUUIDVar {
		encoded = strings.Replace(encoded, "call_id=%24%7Buuid%7D", "call_id=${uuid}", 1)
	}
	u.RawQuery = encoded
	return u.String()
}

// BuildOutboundAnswerExec builds the FreeSWITCH api_on_answer command string
// ("uuid_audio_stream <uuid> start <ws_url> mono 8k") for outbound call media attachment.
// When p.CallID is empty, ${uuid} is used so FreeSWITCH expands the channel UUID at answer time.
func BuildOutboundAnswerExec(baseWSURL string, p MediaStreamParams) string {
	cid := strings.TrimSpace(p.CallID)
	if cid == "" {
		cid = "${uuid}"
		p.CallID = cid
	}
	wsURL := BuildMediaStreamURL(baseWSURL, p)
	return fmt.Sprintf("uuid_audio_stream %s start %s mono 8k", cid, wsURL)
}

// BuildOutboundDialVars merges outbound call metadata and api_on_answer media stream attachment
// into a fresh channel variable map without mutating baseVars.
func BuildOutboundDialVars(baseVars map[string]string, baseWSURL string, p MediaStreamParams) map[string]string {
	out := make(map[string]string, len(baseVars)+11)
	for k, v := range baseVars {
		out[k] = v
	}

	cid := strings.TrimSpace(p.CallID)
	if cid == "" {
		if v := strings.TrimSpace(out["origination_uuid"]); v != "" {
			cid = v
		} else if v := strings.TrimSpace(out["tone_call_id"]); v != "" {
			cid = v
		}
		p.CallID = cid
	}

	tid := strings.TrimSpace(p.TenantID)
	if tid == "" {
		if v := strings.TrimSpace(out["tone_tenant_id"]); v != "" {
			tid = v
		} else {
			tid = DefaultMediaTenantID
		}
	}
	p.TenantID = tid

	dir := strings.TrimSpace(p.Direction)
	if dir == "" {
		dir = DefaultMediaDirection
	}
	p.Direction = dir

	if cid != "" {
		out["origination_uuid"] = cid
		out["tone_call_id"] = cid
	}
	out["tone_tenant_id"] = tid
	out["tone_direction"] = dir

	if v := strings.TrimSpace(p.RouteID); v != "" {
		out["tone_route_id"] = v
	}
	if v := strings.TrimSpace(p.TrunkID); v != "" {
		out["tone_trunk_id"] = v
	}
	if v := strings.TrimSpace(p.EntryID); v != "" {
		out["tone_entry_id"] = v
	}
	if v := strings.TrimSpace(p.BatchID); v != "" {
		out["tone_batch_id"] = v
	}
	if v := strings.TrimSpace(p.DeptID); v != "" {
		out["tone_dept_id"] = v
	}

	execCmd := BuildOutboundAnswerExec(baseWSURL, p)
	out["api_on_answer"] = "'" + execCmd + "'"
	return out
}

// BuildStreamStartCmd builds a direct ESL bgapi uuid_audio_stream command for
// CHANNEL_ANSWER fallback attachment.
func BuildStreamStartCmd(callID, baseWSURL string, p MediaStreamParams) string {
	cid := strings.TrimSpace(callID)
	if cid == "" {
		cid = strings.TrimSpace(p.CallID)
	}
	if cid == "" || strings.ContainsAny(cid, "\r\n\t ") {
		return ""
	}
	if strings.TrimSpace(p.CallID) == "" {
		p.CallID = cid
	}
	wsURL := BuildMediaStreamURL(baseWSURL, p)
	return fmt.Sprintf("bgapi uuid_audio_stream %s start %s mono 8k", cid, wsURL)
}

func setIfNonEmpty(q url.Values, key, val string) {
	if v := strings.TrimSpace(val); v != "" {
		q.Set(key, v)
	}
}
