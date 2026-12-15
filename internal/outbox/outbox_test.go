package outbox

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"
)

func TestBuildTokenEntryAndEndpointDiscovery(t *testing.T) {
	entry, err := BuildTokenEntry("vox-relay", []string{"team:manage", "message", "event:ingest", "team:manage"})
	if err != nil {
		t.Fatalf("BuildTokenEntry error: %v", err)
	}
	if len(entry.KeyID) != 8 {
		t.Fatalf("entry.KeyID len = %d, want 8", len(entry.KeyID))
	}
	if entry.Prefix != "dsb_live_"+entry.KeyID {
		t.Fatalf("entry.Prefix = %q, want dsb_live_%s", entry.Prefix, entry.KeyID)
	}
	if entry.HashAlgo != "sha256" || entry.TargetScope != "all_public" {
		t.Fatalf("unexpected hashAlgo=%q targetScope=%q", entry.HashAlgo, entry.TargetScope)
	}
	if !strings.HasPrefix(entry.Token(), "dsb_live_"+entry.KeyID+"_") {
		t.Fatalf("unexpected token format: %q", entry.Token())
	}
	if len(entry.Scopes) != 3 {
		t.Fatalf("deduplicated scopes = %v, want 3 unique scopes", entry.Scopes)
	}

	parts := strings.SplitN(entry.Token(), "_", 4)
	if len(parts) != 4 {
		t.Fatalf("token parts = %d, want 4", len(parts))
	}
	secret := parts[3]
	wantSum := sha256.Sum256([]byte(entry.Salt + ":" + secret))
	if entry.Hash != hex.EncodeToString(wantSum[:]) {
		t.Fatalf("sha256 mismatch: got %s, want %s", entry.Hash, hex.EncodeToString(wantSum[:]))
	}
	if !VerifyTokenEntry(entry.Token(), entry) {
		t.Fatal("VerifyTokenEntry returned false for valid token")
	}
	if VerifyTokenEntry(entry.Token()+"x", entry) {
		t.Fatal("VerifyTokenEntry returned true for tampered secret")
	}

	// Verify base64url secrets containing '_' parse properly via SplitN(_, 4).
	underscoreSecret := "abc_def_ghi_1234567890123456789012345678901"
	if err := ValidateBearerToken("dsb_live_a1b2c3d4_" + underscoreSecret); err != nil {
		t.Fatalf("ValidateBearerToken rejected valid base64url secret containing underscore: %v", err)
	}

	serialized, err := json.Marshal(entry)
	if err != nil {
		t.Fatalf("marshal TokenEntry: %v", err)
	}
	if strings.Contains(string(serialized), secret) {
		t.Fatal("serialized api-tokens.json entry leaked raw secret")
	}

	dshHome := t.TempDir()
	botDir := filepath.Join(dshHome, "bot")
	if err := os.MkdirAll(botDir, 0o755); err != nil {
		t.Fatalf("mkdir bot dir: %v", err)
	}
	if err := os.WriteFile(filepath.Join(botDir, "api-endpoint.json"), []byte(`{"version":1,"baseUrl":"http://127.0.0.1:17830/"}`), 0o600); err != nil {
		t.Fatalf("write api-endpoint.json: %v", err)
	}
	resolved, err := ResolveEndpoint("", dshHome)
	if err != nil {
		t.Fatalf("ResolveEndpoint error: %v", err)
	}
	if resolved != "http://127.0.0.1:17830" {
		t.Fatalf("resolved = %q, want http://127.0.0.1:17830", resolved)
	}

	if _, err := ResolveEndpoint("http://10.0.0.8:17830", ""); !errors.Is(err, ErrNonLoopbackEndpoint) {
		t.Fatalf("expected ErrNonLoopbackEndpoint for non-loopback address, got %v", err)
	}
}

type injectOriginTransport struct {
	next http.RoundTripper
}

func (t *injectOriginTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	cloned := req.Clone(req.Context())
	cloned.Header.Set("Origin", "http://evil.example")
	rt := t.next
	if rt == nil {
		rt = http.DefaultTransport
	}
	return rt.RoundTrip(cloned)
}

func TestDSBotClientEndpointsAndNoOriginHeader(t *testing.T) {
	entry, err := BuildTokenEntry("vox-gateway", []string{"event:ingest", "message", "team:manage"})
	if err != nil {
		t.Fatalf("BuildTokenEntry: %v", err)
	}

	type capturedReq struct {
		Method         string
		Path           string
		Auth           string
		Origin         string
		HasOriginKey   bool
		IdempotencyKey string
		Body           map[string]any
	}
	var mu sync.Mutex
	var captured []capturedReq

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		raw, readErr := io.ReadAll(r.Body)
		if readErr != nil {
			w.WriteHeader(http.StatusInternalServerError)
			return
		}
		var body map[string]any
		if err := json.Unmarshal(raw, &body); err != nil {
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		_, hasOrigin := r.Header["Origin"]
		mu.Lock()
		captured = append(captured, capturedReq{
			Method:         r.Method,
			Path:           r.URL.Path,
			Auth:           r.Header.Get("Authorization"),
			Origin:         r.Header.Get("Origin"),
			HasOriginKey:   hasOrigin,
			IdempotencyKey: r.Header.Get("Idempotency-Key"),
			Body:           body,
		})
		mu.Unlock()

		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/v1/bots":
			w.WriteHeader(http.StatusCreated)
			_, writeErr := w.Write([]byte(`{"id":"bot-1","name":"coord-bot","engine":"model"}`))
			if writeErr != nil {
				t.Errorf("write bot response: %v", writeErr)
			}
		case "/v1/groups":
			w.WriteHeader(http.StatusCreated)
			_, writeErr := w.Write([]byte(`{"id":"grp-9","name":"ops-room","members":[{"id":"bot-1","name":"coord-bot"}],"adminId":"bot-1","mode":"everyone"}`))
			if writeErr != nil {
				t.Errorf("write group response: %v", writeErr)
			}
		case "/v1/groups/grp-9/messages":
			w.WriteHeader(http.StatusAccepted)
			_, writeErr := w.Write([]byte(`{"runId":"run_a1b2c3d4e5f6","mode":"chat","status":"queued"}`))
			if writeErr != nil {
				t.Errorf("write message response: %v", writeErr)
			}
		default:
			w.WriteHeader(http.StatusAccepted)
			_, writeErr := w.Write([]byte(`{"ledgerEventId":"ev_112233445566","status":"accepted","matchedSubscriptions":[]}`))
			if writeErr != nil {
				t.Errorf("write event response: %v", writeErr)
			}
		}
	}))
	defer srv.Close()

	baseCli := &http.Client{Transport: &injectOriginTransport{next: http.DefaultTransport}}
	cli, err := NewDSBotClient(DSBotConfig{
		BaseURL:    srv.URL,
		Token:      entry.Token(),
		HTTPClient: baseCli,
	})
	if err != nil {
		t.Fatalf("NewDSBotClient: %v", err)
	}
	// Wrap stripOriginTransport AROUND injectOriginTransport to verify Origin stripping even if caller sets it on request:
	cli.httpClient.Transport = &stripOriginTransport{base: &injectOriginTransport{next: http.DefaultTransport}}
	// Wait: stripOriginTransport strips Origin BEFORE delegating to base, so base should be http.DefaultTransport while request has Origin!
	cli.httpClient.Transport = &stripOriginTransport{base: http.DefaultTransport}

	ctx := context.Background()
	botInfo, err := cli.CreateBot(ctx, CreateBotRequest{Name: "coord-bot", Instructions: "handle dispatch"}, "idem-bot-1")
	if err != nil || botInfo.ID != "bot-1" {
		t.Fatalf("CreateBot: info=%+v err=%v", botInfo, err)
	}
	grpInfo, err := cli.CreateGroup(ctx, CreateGroupRequest{Name: "ops-room", Members: []string{"bot-1"}, Admin: "bot-1"}, "idem-grp-1")
	if err != nil || grpInfo.ID != "grp-9" || len(grpInfo.Members) != 1 || grpInfo.AdminID != "bot-1" {
		t.Fatalf("CreateGroup: info=%+v err=%v", grpInfo, err)
	}
	msgRec, err := cli.SendGroupMessage(ctx, "grp-9", GroupMessageRequest{Text: "shift update", Mentions: []string{"coord-bot"}}, "idem-msg-1")
	if err != nil || msgRec.RunID != "run_a1b2c3d4e5f6" {
		t.Fatalf("SendGroupMessage: rec=%+v err=%v", msgRec, err)
	}
	evRec, err := cli.IngestEvent(ctx, EventRequest{
		Source:  "vox",
		Type:    "schedule.closed",
		Target:  EventTarget{Kind: "group", ID: "grp-9"},
		Summary: "slot closed",
		Payload: map[string]any{"slot": "2026-12-15-AM"},
	}, "idem-evt-1")
	if err != nil || evRec.LedgerEventID != "ev_112233445566" {
		t.Fatalf("IngestEvent: rec=%+v err=%v", evRec, err)
	}

	mu.Lock()
	defer mu.Unlock()
	if len(captured) != 4 {
		t.Fatalf("captured %d requests, want 4", len(captured))
	}
	wantPaths := []string{"/v1/bots", "/v1/groups", "/v1/groups/grp-9/messages", "/v1/events"}
	wantIdem := []string{"idem-bot-1", "idem-grp-1", "idem-msg-1", "idem-evt-1"}
	for i, c := range captured {
		if c.Method != http.MethodPost || c.Path != wantPaths[i] {
			t.Fatalf("req[%d] = %s %s, want POST %s", i, c.Method, c.Path, wantPaths[i])
		}
		if c.Auth != "Bearer "+entry.Token() {
			t.Fatalf("req[%d] Authorization mismatch", i)
		}
		if c.HasOriginKey || c.Origin != "" {
			t.Fatalf("req[%d] must never carry Origin header, got %q", i, c.Origin)
		}
		if c.IdempotencyKey != wantIdem[i] {
			t.Fatalf("req[%d] Idempotency-Key = %q, want %q", i, c.IdempotencyKey, wantIdem[i])
		}
	}

	targetMap, ok := captured[3].Body["target"].(map[string]any)
	if !ok || targetMap["kind"] != "group" || targetMap["id"] != "grp-9" {
		t.Fatalf("event target = %v, want {kind:group, id:grp-9}", captured[3].Body["target"])
	}
}

type memOutboxStore struct {
	mu       sync.Mutex
	pending  []Record
	sent     []string
	failures map[string]time.Time
	doneCh   chan struct{}
}

func (s *memOutboxStore) ClaimPendingOutbox(_ context.Context, limit int) ([]Record, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if len(s.pending) == 0 {
		return nil, nil
	}
	n := limit
	if n > len(s.pending) {
		n = len(s.pending)
	}
	batch := make([]Record, n)
	copy(batch, s.pending[:n])
	s.pending = s.pending[n:]
	return batch, nil
}

func (s *memOutboxStore) MarkOutboxSent(_ context.Context, tenantID, outboxID string) error {
	s.mu.Lock()
	s.sent = append(s.sent, tenantID+":"+outboxID)
	total := len(s.sent) + len(s.failures)
	s.mu.Unlock()
	if total >= 2 {
		select {
		case <-s.doneCh:
		default:
			close(s.doneCh)
		}
	}
	return nil
}

func (s *memOutboxStore) MarkOutboxFailed(_ context.Context, tenantID, outboxID, _ string, nextAttemptAt time.Time) error {
	s.mu.Lock()
	s.failures[tenantID+":"+outboxID] = nextAttemptAt
	total := len(s.sent) + len(s.failures)
	s.mu.Unlock()
	if total >= 2 {
		select {
		case <-s.doneCh:
		default:
			close(s.doneCh)
		}
	}
	return nil
}

func TestRelayTickerDeliveryAndFailureCallback(t *testing.T) {
	entry, err := BuildTokenEntry("relay-worker", []string{"event:ingest"})
	if err != nil {
		t.Fatalf("BuildTokenEntry: %v", err)
	}

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Idempotency-Key") == "ob-fail" {
			w.WriteHeader(http.StatusBadGateway)
			_, writeErr := w.Write([]byte(`{"error":"upstream unavailable"}`))
			if writeErr != nil {
				t.Errorf("write error body: %v", writeErr)
			}
			return
		}
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusAccepted)
		_, writeErr := w.Write([]byte(`{"ledgerEventId":"ev_ok","status":"accepted"}`))
		if writeErr != nil {
			t.Errorf("write ok body: %v", writeErr)
		}
	}))
	defer srv.Close()

	botCli, err := NewDSBotClient(DSBotConfig{
		BaseURL: srv.URL,
		Token:   entry.Token(),
	})
	if err != nil {
		t.Fatalf("NewDSBotClient: %v", err)
	}

	fixedNow := time.Date(2026, 12, 14, 10, 0, 0, 0, time.UTC)
	st := &memOutboxStore{
		pending: []Record{
			{
				ID:             "ob-1",
				TenantID:       "local",
				Topic:          TopicAlertEvent,
				IdempotencyKey: "ob-ok",
				Payload:        json.RawMessage(`{"group_id":"grp-1","summary":"urgent callback requested"}`),
				Attempts:       0,
			},
			{
				ID:             "ob-2",
				TenantID:       "local",
				Topic:          TopicScheduleClosed,
				IdempotencyKey: "ob-fail",
				Payload:        json.RawMessage(`{"group_id":"grp-1","summary":"slot suspended"}`),
				Attempts:       2,
			},
		},
		failures: make(map[string]time.Time),
		doneCh:   make(chan struct{}),
	}

	relay, err := NewRelay(RelayConfig{
		Store:        st,
		BotClient:    botCli,
		PollInterval: 15 * time.Millisecond,
		BaseBackoff:  3 * time.Second,
		Now:          func() time.Time { return fixedNow },
	})
	if err != nil {
		t.Fatalf("NewRelay: %v", err)
	}

	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()

	errCh := make(chan error, 1)
	go func() {
		errCh <- relay.Run(ctx)
	}()

	select {
	case <-st.doneCh:
		cancel()
	case <-ctx.Done():
		t.Fatal("timed out waiting for Relay ticker to process outbox records")
	}
	<-errCh

	st.mu.Lock()
	defer st.mu.Unlock()
	if len(st.sent) != 1 || st.sent[0] != "local:ob-1" {
		t.Fatalf("sent = %v, want [local:ob-1]", st.sent)
	}
	nextAt, ok := st.failures["local:ob-2"]
	if !ok {
		t.Fatalf("failures = %v, expected local:ob-2", st.failures)
	}
	wantNext := fixedNow.Add(3 * time.Second * (1 << 2))
	if !nextAt.Equal(wantNext) {
		t.Fatalf("nextAttemptAt = %v, want %v", nextAt, wantNext)
	}
}
