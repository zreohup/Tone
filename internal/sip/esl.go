package sip

import (
	"bufio"
	"bytes"
	"errors"
	"fmt"
	"io"
	"net/url"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
)

const (
	ContentTypeEventPlain = "text/event-plain"
	CustomerRightChannel  = "1"
	DefaultRecordRateHz   = "8000"
)

var (
	ErrMalformedESLFrame  = errors.New("sip: malformed FreeSWITCH ESL frame")
	ErrInvalidIdentifier  = errors.New("sip: identifier contains unsafe or empty characters")
	ErrInvalidRecordPath  = errors.New("sip: record path must be an absolute clean .wav file path")
)

// Frame represents a raw FreeSWITCH ESL wire frame (outer headers + payload).
type Frame struct {
	Headers map[string]string
	Payload []byte
}

// ContentType returns the outer ESL Content-Type header.
func (f *Frame) ContentType() string {
	return f.Headers["Content-Type"]
}

// Event represents a parsed FreeSWITCH text/event-plain event.
type Event struct {
	Headers map[string]string
	Body    string
}

// Name returns Event-Name (e.g. CHANNEL_ANSWER, CHANNEL_HANGUP_COMPLETE, CUSTOM).
func (e *Event) Name() string {
	return e.Headers["Event-Name"]
}

// UUID returns the channel Unique-ID.
func (e *Event) UUID() string {
	return e.Headers["Unique-ID"]
}

// Header returns a decoded header value by exact key.
func (e *Event) Header(key string) string {
	return e.Headers[key]
}

// ReadFrame reads a single ESL frame from r, honoring outer Content-Length if present.
func ReadFrame(r *bufio.Reader) (*Frame, error) {
	headers, err := readMIMEHeaders(r)
	if err != nil {
		return nil, err
	}
	var payload []byte
	if clStr, ok := headers["Content-Length"]; ok {
		n, parseErr := strconv.Atoi(strings.TrimSpace(clStr))
		if parseErr != nil || n < 0 || n > (16<<20) {
			return nil, ErrMalformedESLFrame
		}
		payload = make([]byte, n)
		if _, readErr := io.ReadFull(r, payload); readErr != nil {
			return nil, fmt.Errorf("sip: read frame payload: %w", readErr)
		}
	}
	return &Frame{
		Headers: headers,
		Payload: payload,
	}, nil
}

// ParseEventPlain parses a FreeSWITCH text/event-plain payload (or full ESL frame wrapping text/event-plain),
// URL-percent-decoding header values and extracting any inner Content-Length event body.
func ParseEventPlain(raw []byte) (*Event, error) {
	trimmed := bytes.TrimLeft(raw, "\r\n")
	if len(trimmed) == 0 {
		return nil, ErrMalformedESLFrame
	}

	br := bufio.NewReader(bytes.NewReader(trimmed))
	firstHeaders, err := readMIMEHeaders(br)
	if err != nil {
		return nil, err
	}

	// If caller passed an outer ESL envelope with Content-Type: text/event-plain, unwrap inner payload.
	if strings.EqualFold(strings.TrimSpace(firstHeaders["Content-Type"]), ContentTypeEventPlain) {
		var innerBytes []byte
		if clStr, ok := firstHeaders["Content-Length"]; ok {
			n, parseErr := strconv.Atoi(strings.TrimSpace(clStr))
			if parseErr != nil || n < 0 {
				return nil, ErrMalformedESLFrame
			}
			innerBytes = make([]byte, n)
			if _, readErr := io.ReadFull(br, innerBytes); readErr != nil {
				return nil, ErrMalformedESLFrame
			}
		} else {
			rest, readErr := io.ReadAll(br)
			if readErr != nil {
				return nil, ErrMalformedESLFrame
			}
			innerBytes = rest
		}
		br = bufio.NewReader(bytes.NewReader(bytes.TrimLeft(innerBytes, "\r\n")))
		firstHeaders, err = readMIMEHeaders(br)
		if err != nil {
			return nil, err
		}
	}

	decoded := make(map[string]string, len(firstHeaders))
	for k, v := range firstHeaders {
		decoded[k] = decodeESLValue(v)
	}
	if decoded["Event-Name"] == "" {
		return nil, ErrMalformedESLFrame
	}

	var body string
	if clStr, ok := decoded["Content-Length"]; ok {
		n, parseErr := strconv.Atoi(strings.TrimSpace(clStr))
		if parseErr != nil || n < 0 || n > (16<<20) {
			return nil, ErrMalformedESLFrame
		}
		if n > 0 {
			bodyBuf := make([]byte, n)
			if _, readErr := io.ReadFull(br, bodyBuf); readErr != nil {
				return nil, ErrMalformedESLFrame
			}
			body = string(bodyBuf)
		}
	}
	return &Event{
		Headers: decoded,
		Body:    body,
	}, nil
}

// CustomerStereoRecordVars constructs the FreeSWITCH channel variables that lock
// customer-leg raw RX audio onto the stereo RIGHT channel (Ch1 / channel=1)
// and system/AI TX audio onto the stereo LEFT channel (Ch0 / channel=0).
func CustomerStereoRecordVars(callID string, recordPath string) (map[string]string, error) {
	cid := strings.TrimSpace(callID)
	if !isSafeToken(cid) {
		return nil, ErrInvalidIdentifier
	}
	cleanPath, err := validateWAVRecordPath(recordPath)
	if err != nil {
		return nil, err
	}
	return map[string]string{
		"RECORD_STEREO":               "true",
		"RECORD_STEREO_SWAP":          "true",
		"RECORD_READ_ONLY":            "false",
		"RECORD_WRITE_ONLY":           "false",
		"media_bug_answer_req":        "true",
		"recording_follow_transfer":   "true",
		"RECORD_MIN_SEC":              "0",
		"record_sample_rate":          DefaultRecordRateHz,
		"enable_file_write_buffering": "true",
		"tone_call_id":                 cid,
		"tone_customer_channel":        CustomerRightChannel,
		"tone_record_path":             cleanPath,
	}, nil
}

// FormatDialVars renders channel variables deterministically as a FreeSWITCH {k1=v1,k2=v2} dial-string prefix.
func FormatDialVars(vars map[string]string) (string, error) {
	if len(vars) == 0 {
		return "", nil
	}
	keys := make([]string, 0, len(vars))
	for k := range vars {
		keys = append(keys, k)
	}
	sort.Strings(keys)

	parts := make([]string, 0, len(keys))
	for _, k := range keys {
		v := vars[k]
		if !isSafeVarName(k) || strings.ContainsAny(v, ",[]{}\r\n;") {
			return "", ErrInvalidIdentifier
		}
		parts = append(parts, k+"="+v)
	}
	return "{" + strings.Join(parts, ",") + "}", nil
}

// BuildUUIDStereoRecordCommands generates deterministic ESL api commands (uuid_setvar_multi + uuid_record)
// to start stereo right-channel customer recording on an answered customer channel UUID.
func BuildUUIDStereoRecordCommands(channelUUID string, callID string, recordPath string) (setVarCmd string, recordCmd string, err error) {
	uuid := strings.TrimSpace(channelUUID)
	if !isSafeToken(uuid) {
		return "", "", ErrInvalidIdentifier
	}
	vars, err := CustomerStereoRecordVars(callID, recordPath)
	if err != nil {
		return "", "", err
	}

	keys := make([]string, 0, len(vars))
	for k := range vars {
		keys = append(keys, k)
	}
	sort.Strings(keys)

	assigns := make([]string, 0, len(keys))
	for _, k := range keys {
		assigns = append(assigns, k+"="+vars[k])
	}
	setVarCmd = fmt.Sprintf("api uuid_setvar_multi %s %s", uuid, strings.Join(assigns, ";"))
	recordCmd = fmt.Sprintf("api uuid_record %s start %s", uuid, vars["tone_record_path"])
	return setVarCmd, recordCmd, nil
}

func readMIMEHeaders(r *bufio.Reader) (map[string]string, error) {
	headers := make(map[string]string)
	for {
		line, err := r.ReadString('\n')
		if err != nil && !errors.Is(err, io.EOF) {
			return nil, err
		}
		trimmed := strings.TrimRight(line, "\r\n")
		if trimmed == "" {
			if len(headers) == 0 && errors.Is(err, io.EOF) {
				return nil, io.EOF
			}
			break
		}
		colon := strings.IndexByte(trimmed, ':')
		if colon <= 0 {
			return nil, ErrMalformedESLFrame
		}
		key := strings.TrimSpace(trimmed[:colon])
		val := strings.TrimSpace(trimmed[colon+1:])
		headers[key] = val
		if errors.Is(err, io.EOF) {
			break
		}
	}
	if len(headers) == 0 {
		return nil, ErrMalformedESLFrame
	}
	return headers, nil
}

func decodeESLValue(v string) string {
	if !strings.Contains(v, "%") {
		return v
	}
	// QueryUnescape converts '+' to space, whereas FreeSWITCH switch_url_decode only decodes %XX.
	escapedPlus := strings.ReplaceAll(v, "+", "%2B")
	if unescaped, err := url.QueryUnescape(escapedPlus); err == nil {
		return unescaped
	}
	return v
}

func validateWAVRecordPath(p string) (string, error) {
	trimmed := strings.TrimSpace(p)
	if trimmed == "" || strings.ContainsAny(trimmed, ",[]{}\r\n; \t'\"") {
		return "", ErrInvalidRecordPath
	}
	if !strings.HasPrefix(trimmed, "/") || !strings.HasSuffix(strings.ToLower(trimmed), ".wav") {
		return "", ErrInvalidRecordPath
	}
	cleaned := filepath.Clean(trimmed)
	if cleaned != trimmed {
		return "", ErrInvalidRecordPath
	}
	return cleaned, nil
}

func isSafeToken(s string) bool {
	if s == "" {
		return false
	}
	for i := 0; i < len(s); i++ {
		c := s[i]
		ok := (c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z') || (c >= '0' && c <= '9') || c == '-' || c == '_'
		if !ok {
			return false
		}
	}
	return true
}

func isSafeVarName(s string) bool {
	return isSafeToken(s)
}
