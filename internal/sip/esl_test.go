package sip

import (
	"bufio"
	"errors"
	"fmt"
	"strings"
	"testing"
)

func TestParseEventPlainWithOuterFrameAndEncodedHeaders(t *testing.T) {
	innerBody := "v=0\r\no=FreeSWITCH 1700000000 1700000001 IN IP4 127.0.0.1\r\n"
	innerEvent := fmt.Sprintf(
		"Event-Name: CHANNEL_ANSWER\nUnique-ID: 0193c5c0-2222-7000-8000-000000000123\nCaller-Destination-Number: %%2B8613800138000\nvariable_tone_customer_channel: 1\n variable_sip_full_from: <sip%%3A1001%%40127.0.0.1>\nContent-Length: %d\n\n%s",
		len(innerBody), innerBody,
	)
	outerFrame := fmt.Sprintf("Content-Type: text/event-plain\nContent-Length: %d\n\n%s", len(innerEvent), innerEvent)

	frame, err := ReadFrame(bufio.NewReader(strings.NewReader(outerFrame)))
	if err != nil {
		t.Fatalf("ReadFrame: %v", err)
	}
	if frame.ContentType() != ContentTypeEventPlain {
		t.Fatalf("ContentType = %q, want text/event-plain", frame.ContentType())
	}

	ev, err := ParseEventPlain([]byte(outerFrame))
	if err != nil {
		t.Fatalf("ParseEventPlain(outer): %v", err)
	}
	if ev.Name() != "CHANNEL_ANSWER" {
		t.Fatalf("Name = %q, want CHANNEL_ANSWER", ev.Name())
	}
	if ev.UUID() != "0193c5c0-2222-7000-8000-000000000123" {
		t.Fatalf("UUID = %q", ev.UUID())
	}
	if got := ev.Header("Caller-Destination-Number"); got != "+8613800138000" {
		t.Fatalf("Caller-Destination-Number = %q, want +8613800138000", got)
	}
	if got := ev.Header("variable_sip_full_from"); got != "<sip:1001@127.0.0.1>" {
		t.Fatalf("variable_sip_full_from = %q, want <sip:1001@127.0.0.1>", got)
	}
	if ev.Body != innerBody {
		t.Fatalf("Body = %q, want %q", ev.Body, innerBody)
	}
}

func TestCustomerStereoRecordVarsAndInjectionGuards(t *testing.T) {
	vars, err := CustomerStereoRecordVars("0193c5c0-3333-7000-8000-000000000555", "/var/lib/tone/recordings/call_555.wav")
	if err != nil {
		t.Fatalf("CustomerStereoRecordVars: %v", err)
	}
	if vars["RECORD_STEREO"] != "true" || vars["RECORD_STEREO_SWAP"] != "true" {
		t.Fatalf("missing stereo swap enforcement for customer Ch1: %+v", vars)
	}
	if vars["tone_customer_channel"] != "1" || vars["record_sample_rate"] != "8000" {
		t.Fatalf("unexpected channel or sample rate metadata: %+v", vars)
	}

	dialPrefix, err := FormatDialVars(vars)
	if err != nil {
		t.Fatalf("FormatDialVars: %v", err)
	}
	if !strings.HasPrefix(dialPrefix, "{") || !strings.HasSuffix(dialPrefix, "}") ||
		!strings.Contains(dialPrefix, "RECORD_STEREO=true") || !strings.Contains(dialPrefix, "RECORD_STEREO_SWAP=true") {
		t.Fatalf("unexpected dial string prefix: %s", dialPrefix)
	}

	setCmd, recCmd, err := BuildUUIDStereoRecordCommands(
		"a1b2c3d4-0000-4000-8000-123456789abc",
		"0193c5c0-3333-7000-8000-000000000555",
		"/var/lib/tone/recordings/call_555.wav",
	)
	if err != nil {
		t.Fatalf("BuildUUIDStereoRecordCommands: %v", err)
	}
	if !strings.HasPrefix(setCmd, "api uuid_setvar_multi a1b2c3d4-0000-4000-8000-123456789abc ") ||
		!strings.Contains(setCmd, "RECORD_STEREO=true;RECORD_STEREO_SWAP=true") {
		t.Fatalf("unexpected setVarCmd: %s", setCmd)
	}
	if recCmd != "api uuid_record a1b2c3d4-0000-4000-8000-123456789abc start /var/lib/tone/recordings/call_555.wav" {
		t.Fatalf("unexpected recordCmd: %s", recCmd)
	}

	if _, err := CustomerStereoRecordVars("bad;id", "/var/lib/tone/a.wav"); !errors.Is(err, ErrInvalidIdentifier) {
		t.Fatalf("expected ErrInvalidIdentifier, got %v", err)
	}
	if _, err := CustomerStereoRecordVars("call_1", "/var/lib/tone/../etc/passwd.wav"); !errors.Is(err, ErrInvalidRecordPath) {
		t.Fatalf("expected ErrInvalidRecordPath on traversal, got %v", err)
	}
}
