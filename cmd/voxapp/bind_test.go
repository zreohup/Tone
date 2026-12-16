package main

import (
	"bytes"
	"encoding/base64"
	"io"
	"net/http"
	"net/http/httptest"
	"testing"
)

func TestCallAPIBinaryLosslessWAVAndZIP(t *testing.T) {
	signer, err := NewLockedMemKey("physical")
	if err != nil {
		t.Fatalf("NewLockedMemKey: %v", err)
	}
	defer signer.Destroy()

	wantPubDER, err := signer.PublicDER()
	if err != nil {
		t.Fatalf("PublicDER: %v", err)
	}

	// Build a non-UTF-8 WAV payload containing RIFF/WAVE header + 0xFF, 0xFE, 0x80, 0x00 and all 256 byte values.
	wavPayload := make([]byte, 0, 320)
	wavPayload = append(wavPayload, []byte("RIFF")...)
	wavPayload = append(wavPayload, 0x24, 0x01, 0x00, 0x00) // chunk size
	wavPayload = append(wavPayload, []byte("WAVEfmt ")...)
	wavPayload = append(wavPayload, 0x10, 0x00, 0x00, 0x00, 0x01, 0x00, 0x01, 0x00)
	wavPayload = append(wavPayload, 0x40, 0x1F, 0x00, 0x00, 0x80, 0x3E, 0x00, 0x00)
	wavPayload = append(wavPayload, 0x02, 0x00, 0x10, 0x00)
	wavPayload = append(wavPayload, []byte("data")...)
	wavPayload = append(wavPayload, 0x00, 0x01, 0x00, 0x00)
	wavPayload = append(wavPayload, 0xFF, 0xFE, 0x80, 0x00, 0xC0, 0x81, 0xF5, 0xED, 0xA0, 0x80)
	for i := 0; i < 256; i++ {
		wavPayload = append(wavPayload, byte(i))
	}

	// Build a non-UTF-8 ZIP payload starting with PK\x03\x04 local file header + high-bit bytes.
	zipPayload := []byte{
		0x50, 0x4B, 0x03, 0x04, 0x14, 0x00, 0x00, 0x00,
		0x08, 0x00, 0xFF, 0xFE, 0x80, 0x00, 0xDE, 0xAD,
		0xBE, 0xEF, 0x00, 0xFF, 0xFE, 0xFD, 0x80, 0x81,
		0x50, 0x4B, 0x05, 0x06, 0x00, 0x00, 0x00, 0x00,
	}

	const wantToken = "tok_bin_bridge_01"
	const wantConnID = "conn_bin_01"

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if gotAuth := r.Header.Get("Authorization"); gotAuth != "Bearer "+wantToken {
			t.Errorf("Authorization = %q, want Bearer %s", gotAuth, wantToken)
			http.Error(w, "unauthorized", http.StatusUnauthorized)
			return
		}
		reqBody, rErr := io.ReadAll(r.Body)
		if rErr != nil {
			t.Errorf("read request body: %v", rErr)
			http.Error(w, "read error", http.StatusBadRequest)
			return
		}
		verifyPoPHeader(t, wantPubDER, r, reqBody, wantConnID)

		switch r.URL.Path {
		case "/api/v1/voices/preview":
			w.Header().Set("Content-Type", "audio/wav")
			w.Header().Set("Content-Disposition", `attachment; filename="preview.wav"`)
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write(wavPayload)
		case "/api/v1/calls/call-01/evidence.zip":
			w.Header().Set("Content-Type", "application/zip")
			w.Header().Set("Content-Disposition", `attachment; filename="evidence-call-01.zip"`)
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write(zipPayload)
		case "/api/v1/calls/missing/evidence.zip":
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusNotFound)
			_, _ = w.Write([]byte(`{"code":"not_found","message":"evidence missing"}`))
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	bridge, err := NewBridge(BridgeConfig{
		Signer:     signer,
		HTTPClient: srv.Client(),
		BaseURL:    srv.URL,
	})
	if err != nil {
		t.Fatalf("NewBridge: %v", err)
	}
	defer bridge.Close()

	bridge.mu.Lock()
	bridge.accessToken = wantToken
	bridge.activeConnID = wantConnID
	bridge.mu.Unlock()

	// 1. WAV preview binary response must decode byte-for-byte identically.
	wavResp, err := bridge.CallAPIBinary(http.MethodPost, "/api/v1/voices/preview", `{"voice_id":"v1","text":"测试"}`, true)
	if err != nil {
		t.Fatalf("CallAPIBinary WAV: %v", err)
	}
	if wavResp.Status != http.StatusOK {
		t.Fatalf("WAV status = %d, want 200", wavResp.Status)
	}
	if wavResp.ContentType != "audio/wav" {
		t.Fatalf("WAV content_type = %q, want audio/wav", wavResp.ContentType)
	}
	if wavResp.Err != "" {
		t.Fatalf("WAV unexpected err = %q", wavResp.Err)
	}
	gotWAV, err := base64.StdEncoding.DecodeString(wavResp.BodyB64)
	if err != nil {
		t.Fatalf("decode WAV body_b64: %v", err)
	}
	if !bytes.Equal(gotWAV, wavPayload) {
		t.Fatalf("WAV binary mismatch: got %d bytes, want %d bytes", len(gotWAV), len(wavPayload))
	}

	// 2. ZIP evidence binary response must decode byte-for-byte identically.
	zipResp, err := bridge.CallAPIBinary(http.MethodGet, "/api/v1/calls/call-01/evidence.zip", "", true)
	if err != nil {
		t.Fatalf("CallAPIBinary ZIP: %v", err)
	}
	if zipResp.Status != http.StatusOK {
		t.Fatalf("ZIP status = %d, want 200", zipResp.Status)
	}
	if zipResp.ContentType != "application/zip" {
		t.Fatalf("ZIP content_type = %q, want application/zip", zipResp.ContentType)
	}
	gotZIP, err := base64.StdEncoding.DecodeString(zipResp.BodyB64)
	if err != nil {
		t.Fatalf("decode ZIP body_b64: %v", err)
	}
	if !bytes.Equal(gotZIP, zipPayload) {
		t.Fatalf("ZIP binary mismatch: got %d bytes, want %d bytes", len(gotZIP), len(zipPayload))
	}

	// 3. Error status populates Err and preserves BodyB64.
	errResp, err := bridge.CallAPIBinary(http.MethodGet, "/api/v1/calls/missing/evidence.zip", "", true)
	if err != nil {
		t.Fatalf("CallAPIBinary 404 transport err: %v", err)
	}
	if errResp.Status != http.StatusNotFound {
		t.Fatalf("404 status = %d, want 404", errResp.Status)
	}
	if errResp.Err == "" {
		t.Fatalf("expected non-empty Err on HTTP 404")
	}
}
