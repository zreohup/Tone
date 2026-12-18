package api

import (
	"bufio"
	"context"
	"crypto/rand"
	"crypto/sha1"
	"encoding/base64"
	"encoding/binary"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"net"
	"net/http"
	"strings"
	"sync"
	"time"
)

const (
	wsGUID          = "258EAFA5-E914-47DA-95CA-C5AB0DC85B11"
	wsFanoutChannel = "tone:ws:fanout"
)

type wsFanoutMsg struct {
	Origin   string         `json:"origin"`
	Kind     string         `json:"kind"` // "broadcast" | "broadcast_roles" | "evict"
	TenantID string         `json:"tenant_id,omitempty"`
	Roles    []string       `json:"roles,omitempty"`
	UserID   string         `json:"user_id,omitempty"`
	DeviceID string         `json:"device_id,omitempty"`
	Reason   string         `json:"reason,omitempty"`
	Payload  map[string]any `json:"payload,omitempty"`
}

// GuardAlertPayload carries the <35ms red-line alert payload for WSS broadcast.
type GuardAlertPayload struct {
	CallID                string   `json:"call_id"`
	MatchedCode           string   `json:"matched_code"`
	MatchedPhrase         string   `json:"matched_phrase"`
	Brief                 string   `json:"brief"`
	RecentRightUtterances []string `json:"recent_right_utterances"`
}

type wsClient struct {
	connID   string
	tenantID string
	userID   string
	deviceID string
	role     string
	ip       string
	conn     net.Conn
	writeMu  sync.Mutex
	sendCh   chan []byte
	doneCh   chan struct{}
	once     sync.Once
}

func (c *wsClient) writeFrameLocked(opcode byte, payload []byte) error {
	c.writeMu.Lock()
	defer c.writeMu.Unlock()
	return writeWSFrame(c.conn, opcode, payload)
}

func (c *wsClient) closeWithJSON(v any) {
	if raw, err := json.Marshal(v); err == nil {
		_ = c.conn.SetWriteDeadline(time.Now().Add(20 * time.Millisecond))
		_ = c.writeFrameLocked(0x1, raw)
		_ = c.writeFrameLocked(0x8, nil)
	}
	c.close()
}

func (c *wsClient) close() {
	c.once.Do(func() {
		close(c.doneCh)
		_ = c.conn.Close()
	})
}

// WSHub manages active :8080/api/v1/ws connections, <35ms alert fanout, and <50ms session eviction.
type WSHub struct {
	kv         KVStore
	pubsub     PubSubBroker
	instanceID string
	nowFn      func() time.Time
	cancel     context.CancelFunc
	closeOnce  sync.Once

	mu     sync.RWMutex
	byConn map[string]*wsClient
	byDev  map[string]string              // uid|did -> connID
	byTen  map[string]map[string]struct{} // tid -> set of connID
}

// NewWSHub constructs a WebSocket hub backed by KVStore for 5s passive reconnect grace
// and Redis Pub/Sub cross-instance fanout when kv implements PubSubBroker.
func NewWSHub(kv KVStore, nowFn func() time.Time) *WSHub {
	if nowFn == nil {
		nowFn = time.Now
	}
	ctx, cancel := context.WithCancel(context.Background())
	h := &WSHub{
		kv:         kv,
		instanceID: newConnID(),
		nowFn:      nowFn,
		cancel:     cancel,
		byConn:     make(map[string]*wsClient),
		byDev:      make(map[string]string),
		byTen:      make(map[string]map[string]struct{}),
	}
	if broker, ok := kv.(PubSubBroker); ok && broker != nil {
		h.pubsub = broker
		go h.runPubSub(ctx, broker)
	}
	return h
}

// Close stops background Pub/Sub fanout subscriptions cleanly.
func (h *WSHub) Close() {
	h.closeOnce.Do(func() {
		if h.cancel != nil {
			h.cancel()
		}
	})
}

func (h *WSHub) runPubSub(ctx context.Context, broker PubSubBroker) {
	backoff := 50 * time.Millisecond
	for {
		if ctx.Err() != nil {
			return
		}
		err := broker.Subscribe(ctx, wsFanoutChannel, h.handlePubSubMessage)
		if ctx.Err() != nil {
			return
		}
		if err != nil {
			timer := time.NewTimer(backoff)
			select {
			case <-ctx.Done():
				timer.Stop()
				return
			case <-timer.C:
			}
			if backoff < 2*time.Second {
				backoff *= 2
			}
		} else {
			backoff = 50 * time.Millisecond
		}
	}
}

func (h *WSHub) handlePubSubMessage(raw string) {
	var msg wsFanoutMsg
	if err := json.Unmarshal([]byte(raw), &msg); err != nil {
		return
	}
	if msg.Origin == "" || msg.Origin == h.instanceID {
		return
	}
	switch msg.Kind {
	case "broadcast":
		if msg.TenantID != "" && msg.Payload != nil {
			h.broadcastTenant(msg.TenantID, msg.Payload)
		}
	case "broadcast_roles":
		if msg.Payload != nil {
			if msg.TenantID != "" {
				h.broadcastTenantRoles(msg.TenantID, msg.Roles, msg.Payload)
			} else {
				h.broadcastRoles(msg.Roles, msg.Payload)
			}
		}
	case "evict":
		if msg.TenantID != "" {
			h.evictLocal(context.Background(), msg.TenantID, msg.UserID, msg.DeviceID, msg.Reason)
		}
	}
}

func (h *WSHub) publishFanout(msg wsFanoutMsg) {
	if h.pubsub == nil {
		return
	}
	msg.Origin = h.instanceID
	raw, err := json.Marshal(msg)
	if err != nil {
		return
	}
	go func(payload string) {
		ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		defer cancel()
		_ = h.pubsub.Publish(ctx, wsFanoutChannel, payload)
	}(string(raw))
}

// ActiveConnID returns the currently active WSS conn_id for (userID, deviceID), if any.
func (h *WSHub) ActiveConnID(userID, deviceID string) string {
	h.mu.RLock()
	cid := h.byDev[userID+"|"+deviceID]
	h.mu.RUnlock()
	return cid
}

func newConnID() string {
	var b [8]byte
	if _, err := rand.Read(b[:]); err != nil {
		return "ws_0000000000000000"
	}
	return "ws_" + hex.EncodeToString(b[:])
}

func (h *WSHub) register(c *wsClient) {
	h.mu.Lock()
	oldID := h.byDev[c.userID+"|"+c.deviceID]
	var oldCli *wsClient
	if oldID != "" {
		oldCli = h.byConn[oldID]
		delete(h.byConn, oldID)
		if set := h.byTen[c.tenantID]; set != nil {
			delete(set, oldID)
		}
	}
	h.byConn[c.connID] = c
	h.byDev[c.userID+"|"+c.deviceID] = c.connID
	if h.byTen[c.tenantID] == nil {
		h.byTen[c.tenantID] = make(map[string]struct{})
	}
	h.byTen[c.tenantID][c.connID] = struct{}{}
	h.mu.Unlock()

	if oldCli != nil {
		if h.kv != nil {
			_ = h.kv.Set(context.Background(), "tone:wss_revoked:"+oldCli.connID, "1", 60*time.Second)
		}
		oldCli.closeWithJSON(map[string]any{
			"type":   "session.superseded",
			"reason": "reconnected",
		})
	}
	if h.kv != nil {
		_ = h.kv.Set(context.Background(), "tone:wss:"+c.tenantID+":"+c.userID+":"+c.deviceID, c.connID, 24*time.Hour)
		_ = h.kv.Del(context.Background(), "tone:wss_grace:"+c.tenantID+":"+c.userID+":"+c.deviceID)
	}
}

func (h *WSHub) unregisterPassive(c *wsClient) {
	h.mu.Lock()
	cur, ok := h.byConn[c.connID]
	if ok && cur == c {
		delete(h.byConn, c.connID)
		if h.byDev[c.userID+"|"+c.deviceID] == c.connID {
			delete(h.byDev, c.userID+"|"+c.deviceID)
		}
		if set := h.byTen[c.tenantID]; set != nil {
			delete(set, c.connID)
		}
	}
	h.mu.Unlock()

	if ok && h.kv != nil {
		_ = h.kv.Del(context.Background(), "tone:wss:"+c.tenantID+":"+c.userID+":"+c.deviceID)
		graceKey := "tone:wss_grace:" + c.tenantID + ":" + c.userID + ":" + c.deviceID
		_ = h.kv.Set(context.Background(), graceKey, c.connID+"|"+c.ip, 5000*time.Millisecond)
	}
	c.close()
}

// EvictDevice immediately invalidates any active WSS and 5s grace window (<50ms),
// sends session.superseded locally, and fans out the eviction command across replicas via Pub/Sub.
func (h *WSHub) EvictDevice(ctx context.Context, tenantID, userID, deviceID, reason string) {
	h.evictLocal(ctx, tenantID, userID, deviceID, reason)
	h.publishFanout(wsFanoutMsg{
		Kind:     "evict",
		TenantID: tenantID,
		UserID:   userID,
		DeviceID: deviceID,
		Reason:   reason,
	})
}

func (h *WSHub) evictLocal(ctx context.Context, tenantID, userID, deviceID, reason string) {
	h.mu.Lock()
	var targets []*wsClient
	for _, c := range h.byConn {
		if c.tenantID != tenantID {
			continue
		}
		if (userID != "" && c.userID == userID) || (deviceID != "" && c.deviceID == deviceID) || (userID == "" && deviceID == "") {
			targets = append(targets, c)
		}
	}
	for _, c := range targets {
		delete(h.byConn, c.connID)
		if h.byDev[c.userID+"|"+c.deviceID] == c.connID {
			delete(h.byDev, c.userID+"|"+c.deviceID)
		}
		if set := h.byTen[c.tenantID]; set != nil {
			delete(set, c.connID)
		}
	}
	h.mu.Unlock()

	if h.kv != nil && userID != "" && deviceID != "" {
		_ = h.kv.Del(ctx,
			"tone:wss:"+tenantID+":"+userID+":"+deviceID,
			"tone:wss_grace:"+tenantID+":"+userID+":"+deviceID,
		)
	}
	for _, c := range targets {
		if h.kv != nil {
			_ = h.kv.Del(ctx,
				"tone:wss:"+c.tenantID+":"+c.userID+":"+c.deviceID,
				"tone:wss_grace:"+c.tenantID+":"+c.userID+":"+c.deviceID,
			)
			_ = h.kv.Set(ctx, "tone:wss_revoked:"+c.connID, "1", 60*time.Second)
		}
		c.closeWithJSON(map[string]any{
			"type":   "session.superseded",
			"reason": reason,
		})
	}
}

func (c *wsClient) trySend(v any) {
	raw, err := json.Marshal(v)
	if err != nil {
		return
	}
	select {
	case <-c.doneCh:
	case c.sendCh <- raw:
	default:
	}
}

func (h *WSHub) broadcastTenant(tenantID string, v any) {
	h.mu.RLock()
	set := h.byTen[tenantID]
	clients := make([]*wsClient, 0, len(set))
	for cid := range set {
		if c := h.byConn[cid]; c != nil {
			clients = append(clients, c)
		}
	}
	h.mu.RUnlock()

	for _, c := range clients {
		c.trySend(v)
	}
}

func (h *WSHub) broadcastTenantRoles(tenantID string, roles []string, v any) {
	if tenantID == "" || len(roles) == 0 {
		return
	}
	h.mu.RLock()
	set := h.byTen[tenantID]
	clients := make([]*wsClient, 0, len(set))
	for cid := range set {
		if c := h.byConn[cid]; c != nil && roleAllowed(c.role, roles) {
			clients = append(clients, c)
		}
	}
	h.mu.RUnlock()

	for _, c := range clients {
		c.trySend(v)
	}
}

func (h *WSHub) broadcastRoles(roles []string, v any) {
	if len(roles) == 0 {
		return
	}
	h.mu.RLock()
	clients := make([]*wsClient, 0, len(h.byConn))
	for _, c := range h.byConn {
		if c != nil && roleAllowed(c.role, roles) {
			clients = append(clients, c)
		}
	}
	h.mu.RUnlock()

	for _, c := range clients {
		c.trySend(v)
	}
}

func cloneWSPayload(typ string, payload map[string]any, ts int64) map[string]any {
	out := make(map[string]any, len(payload)+2)
	for k, v := range payload {
		out[k] = v
	}
	out["type"] = typ
	out["server_ts"] = ts
	return out
}

// EmitDiagAlert pushes diag.alert only to org_admin and super_admin WSS sessions in tenantID.
func (h *WSHub) EmitDiagAlert(tenantID string, payload map[string]any) {
	if h == nil || strings.TrimSpace(tenantID) == "" {
		return
	}
	roles := []string{"org_admin", "super_admin"}
	msg := cloneWSPayload("diag.alert", payload, h.nowFn().UTC().UnixMilli())
	h.broadcastTenantRoles(tenantID, roles, msg)
	h.publishFanout(wsFanoutMsg{
		Kind:     "broadcast_roles",
		TenantID: tenantID,
		Roles:    roles,
		Payload:  msg,
	})
}

// EmitDiagResolved pushes diag.resolved only to org_admin and super_admin WSS sessions in tenantID.
func (h *WSHub) EmitDiagResolved(tenantID string, payload map[string]any) {
	if h == nil || strings.TrimSpace(tenantID) == "" {
		return
	}
	roles := []string{"org_admin", "super_admin"}
	msg := cloneWSPayload("diag.resolved", payload, h.nowFn().UTC().UnixMilli())
	h.broadcastTenantRoles(tenantID, roles, msg)
	h.publishFanout(wsFanoutMsg{
		Kind:     "broadcast_roles",
		TenantID: tenantID,
		Roles:    roles,
		Payload:  msg,
	})
}

// EmitInfraDiagAlert pushes cloud host/infra diag.alert strictly to super_admin WSS sessions.
func (h *WSHub) EmitInfraDiagAlert(payload map[string]any) {
	if h == nil {
		return
	}
	roles := []string{"super_admin"}
	msg := cloneWSPayload("diag.alert", payload, h.nowFn().UTC().UnixMilli())
	h.broadcastRoles(roles, msg)
	h.publishFanout(wsFanoutMsg{
		Kind:    "broadcast_roles",
		Roles:   roles,
		Payload: msg,
	})
}

// EmitInfraDiagResolved pushes cloud host/infra diag.resolved strictly to super_admin WSS sessions.
func (h *WSHub) EmitInfraDiagResolved(payload map[string]any) {
	if h == nil {
		return
	}
	roles := []string{"super_admin"}
	msg := cloneWSPayload("diag.resolved", payload, h.nowFn().UTC().UnixMilli())
	h.broadcastRoles(roles, msg)
	h.publishFanout(wsFanoutMsg{
		Kind:    "broadcast_roles",
		Roles:   roles,
		Payload: msg,
	})
}

// EmitGuardAlert pushes guard.alert across tenant sessions in <35ms and fans out via Pub/Sub.
func (h *WSHub) EmitGuardAlert(tenantID string, alert GuardAlertPayload) {
	if alert.RecentRightUtterances == nil {
		alert.RecentRightUtterances = []string{}
	}
	payload := map[string]any{
		"type":                    "guard.alert",
		"call_id":                 alert.CallID,
		"matched_code":            alert.MatchedCode,
		"matched_phrase":          alert.MatchedPhrase,
		"brief":                   alert.Brief,
		"recent_right_utterances": alert.RecentRightUtterances,
		"server_ts":               h.nowFn().UTC().UnixMilli(),
	}
	h.broadcastTenant(tenantID, payload)
	h.publishFanout(wsFanoutMsg{
		Kind:     "broadcast",
		TenantID: tenantID,
		Payload:  payload,
	})
}

func (h *WSHub) EmitGuardClaimed(tenantID, callID, claimedBy string) {
	payload := map[string]any{
		"type":       "guard.claimed",
		"call_id":    callID,
		"claimed_by": claimedBy,
		"server_ts":  h.nowFn().UTC().UnixMilli(),
	}
	h.broadcastTenant(tenantID, payload)
	h.publishFanout(wsFanoutMsg{
		Kind:     "broadcast",
		TenantID: tenantID,
		Payload:  payload,
	})
}

// CallUtteranceMeta carries optional department, seat, and direction metadata for call.utterance frames.
type CallUtteranceMeta struct {
	DeptID    string
	DeptName  string
	SeatName  string
	Direction string
}

func (h *WSHub) EmitCallUtterance(tenantID, callID string, seq int, channel int16, text string) {
	h.EmitCallUtteranceWithMeta(tenantID, callID, seq, channel, text, CallUtteranceMeta{})
}

// EmitCallUtteranceWithMeta broadcasts call.utterance with optional department, seat, and direction metadata.
func (h *WSHub) EmitCallUtteranceWithMeta(tenantID, callID string, seq int, channel int16, text string, meta CallUtteranceMeta) {
	if h == nil || strings.TrimSpace(tenantID) == "" || strings.TrimSpace(callID) == "" {
		return
	}
	payload := map[string]any{
		"type":      "call.utterance",
		"call_id":   callID,
		"seq":       seq,
		"channel":   channel,
		"text":      text,
		"server_ts": h.nowFn().UTC().UnixMilli(),
	}
	if v := strings.TrimSpace(meta.DeptID); v != "" {
		payload["dept_id"] = v
	}
	if v := strings.TrimSpace(meta.DeptName); v != "" {
		payload["dept_name"] = v
	}
	if v := strings.TrimSpace(meta.SeatName); v != "" {
		payload["seat_name"] = v
	}
	if v := strings.TrimSpace(meta.Direction); v != "" {
		payload["direction"] = v
	}
	h.broadcastTenant(tenantID, payload)
}

// EmitCallActive broadcasts an in-flight call snapshot (call.active) to tenant seats and fans out via Pub/Sub.
func (h *WSHub) EmitCallActive(tenantID string, snap LiveCallSnapshot) {
	if h == nil || strings.TrimSpace(tenantID) == "" || strings.TrimSpace(snap.CallID) == "" {
		return
	}
	payload := map[string]any{
		"type":            "call.active",
		"call_id":         snap.CallID,
		"direction":       snap.Direction,
		"dept_id":         snap.DeptID,
		"dept_name":       snap.DeptName,
		"seat_name":       snap.SeatName,
		"customer_name":   snap.CustomerName,
		"phone":           snap.Phone,
		"purpose":         snap.Purpose,
		"duration_sec":    snap.DurationSec,
		"guard_hits":      snap.GuardHits,
		"needs_attention": snap.NeedsAttention,
		"server_ts":       h.nowFn().UTC().UnixMilli(),
	}
	if !snap.StartedAt.IsZero() {
		payload["started_at"] = snap.StartedAt.UTC().Format(time.RFC3339)
	}
	if len(snap.LastUtterances) > 0 {
		payload["last_utterances"] = snap.LastUtterances
	}
	h.broadcastTenant(tenantID, payload)
	h.publishFanout(wsFanoutMsg{
		Kind:     "broadcast",
		TenantID: tenantID,
		Payload:  payload,
	})
}

// EmitCallEnded broadcasts call.ended for a finished call to tenant seats and fans out via Pub/Sub.
func (h *WSHub) EmitCallEnded(tenantID, callID string) {
	if h == nil || strings.TrimSpace(tenantID) == "" || strings.TrimSpace(callID) == "" {
		return
	}
	payload := map[string]any{
		"type":      "call.ended",
		"call_id":   callID,
		"server_ts": h.nowFn().UTC().UnixMilli(),
	}
	h.broadcastTenant(tenantID, payload)
	h.publishFanout(wsFanoutMsg{
		Kind:     "broadcast",
		TenantID: tenantID,
		Payload:  payload,
	})
}

func (h *WSHub) EmitCallLevel(tenantID, callID string, level float64) {
	h.broadcastTenant(tenantID, map[string]any{
		"type":      "call.level",
		"call_id":   callID,
		"level":     level,
		"server_ts": h.nowFn().UTC().UnixMilli(),
	})
}

func (h *WSHub) EmitSeatPromoted(tenantID, userID, deviceID string) {
	payload := map[string]any{
		"type":      "seat.promoted",
		"user_id":   userID,
		"device_id": deviceID,
		"server_ts": h.nowFn().UTC().UnixMilli(),
	}
	h.broadcastTenant(tenantID, payload)
	h.publishFanout(wsFanoutMsg{
		Kind:     "broadcast",
		TenantID: tenantID,
		Payload:  payload,
	})
}

func (h *WSHub) EmitDeviceApproved(tenantID, deviceID string) {
	payload := map[string]any{
		"type":      "device.approved",
		"device_id": deviceID,
		"server_ts": h.nowFn().UTC().UnixMilli(),
	}
	h.broadcastTenant(tenantID, payload)
	h.publishFanout(wsFanoutMsg{
		Kind:     "broadcast",
		TenantID: tenantID,
		Payload:  payload,
	})
}

// EmitVoiceState pushes call.voice_state locally and fans out across replicas via Pub/Sub.
func (h *WSHub) EmitVoiceState(tenantID, callID, state string) {
	payload := map[string]any{
		"type":      "call.voice_state",
		"call_id":   callID,
		"state":     state,
		"server_ts": h.nowFn().UTC().UnixMilli(),
	}
	h.broadcastTenant(tenantID, payload)
	h.publishFanout(wsFanoutMsg{
		Kind:     "broadcast",
		TenantID: tenantID,
		Payload:  payload,
	})
}

// EmitTaskStatus pushes call.task_status locally and fans out across replicas via Pub/Sub.
func (h *WSHub) EmitTaskStatus(tenantID, callID, taskID, status string) {
	payload := map[string]any{
		"type":      "call.task_status",
		"call_id":   callID,
		"task_id":   taskID,
		"status":    status,
		"server_ts": h.nowFn().UTC().UnixMilli(),
	}
	h.broadcastTenant(tenantID, payload)
	h.publishFanout(wsFanoutMsg{
		Kind:     "broadcast",
		TenantID: tenantID,
		Payload:  payload,
	})
}

// EmitBriefReminder pushes brief.reminder_due locally and fans out across replicas via Pub/Sub.
func (h *WSHub) EmitBriefReminder(tenantID string, brief map[string]any) {
	payload := map[string]any{
		"type":      "brief.reminder_due",
		"server_ts": h.nowFn().UTC().UnixMilli(),
	}
	for k, v := range brief {
		payload[k] = v
	}
	h.broadcastTenant(tenantID, payload)
	h.publishFanout(wsFanoutMsg{
		Kind:     "broadcast",
		TenantID: tenantID,
		Payload:  payload,
	})
}

// EmitCallSteered broadcasts a real-time steering directive to tenant seats and fans out via Pub/Sub.
func (h *WSHub) EmitCallSteered(tenantID, callID, directive string, speakNow bool) {
	if h == nil || strings.TrimSpace(tenantID) == "" {
		return
	}
	payload := map[string]any{
		"type":      "call.steered",
		"call_id":   callID,
		"directive": directive,
		"speak_now": speakNow,
		"server_ts": h.nowFn().UTC().UnixMilli(),
	}
	h.broadcastTenant(tenantID, payload)
	h.publishFanout(wsFanoutMsg{
		Kind:     "broadcast",
		TenantID: tenantID,
		Payload:  payload,
	})
}

// EmitCallTransfer broadcasts an immediate human-handoff card to tenant seats and fans out via Pub/Sub.
func (h *WSHub) EmitCallTransfer(tenantID, callID, mode, target, reason, summary string) {
	if h == nil || strings.TrimSpace(tenantID) == "" {
		return
	}
	payload := map[string]any{
		"type":      "call.transfer",
		"call_id":   callID,
		"mode":      mode,
		"target":    target,
		"reason":    reason,
		"summary":   summary,
		"server_ts": h.nowFn().UTC().UnixMilli(),
	}
	h.broadcastTenant(tenantID, payload)
	h.publishFanout(wsFanoutMsg{
		Kind:     "broadcast",
		TenantID: tenantID,
		Payload:  payload,
	})
}

// EmitCallTagged broadcasts a call.tagged event to tenant seats and fans out via Pub/Sub.
func (h *WSHub) EmitCallTagged(tenantID, callID, entryID string, added, replaced, candidates []string) {
	if h == nil || strings.TrimSpace(tenantID) == "" {
		return
	}
	if added == nil {
		added = []string{}
	}
	if replaced == nil {
		replaced = []string{}
	}
	if candidates == nil {
		candidates = []string{}
	}
	payload := map[string]any{
		"type":           "call.tagged",
		"call_id":        callID,
		"entry_id":       entryID,
		"added_tags":     added,
		"replaced_tags":  replaced,
		"candidate_tags": candidates,
		"server_ts":      h.nowFn().UTC().UnixMilli(),
	}
	h.broadcastTenant(tenantID, payload)
	h.publishFanout(wsFanoutMsg{
		Kind:     "broadcast",
		TenantID: tenantID,
		Payload:  payload,
	})
}

func (p *Portal) handleWS(w http.ResponseWriter, r *http.Request, ac *authCtx) {
	if !strings.EqualFold(r.Header.Get("Upgrade"), "websocket") {
		writeError(w, r, http.StatusBadRequest, ErrCodeBadRequest, "websocket upgrade required")
		return
	}
	wsKey := strings.TrimSpace(r.Header.Get("Sec-WebSocket-Key"))
	if wsKey == "" {
		writeError(w, r, http.StatusBadRequest, ErrCodeBadRequest, "missing Sec-WebSocket-Key")
		return
	}
	hijacker, ok := w.(http.Hijacker)
	if !ok {
		writeError(w, r, http.StatusInternalServerError, ErrCodeInternalError, "websocket hijack unsupported")
		return
	}

	accept := computeWSAccept(wsKey)
	conn, rw, err := hijacker.Hijack()
	if err != nil {
		return
	}

	resp := "HTTP/1.1 101 Switching Protocols\r\n" +
		"Upgrade: websocket\r\n" +
		"Connection: Upgrade\r\n" +
		"Sec-WebSocket-Accept: " + accept + "\r\n\r\n"
	if _, wErr := rw.WriteString(resp); wErr != nil {
		_ = conn.Close()
		return
	}
	if fErr := rw.Flush(); fErr != nil {
		_ = conn.Close()
		return
	}

	cid := newConnID()
	cli := &wsClient{
		connID:   cid,
		tenantID: ac.Claims.TID,
		userID:   ac.Claims.UID,
		deviceID: ac.Claims.DID,
		role:     ac.Claims.Role,
		ip:       clientIPFromRequest(r),
		conn:     conn,
		sendCh:   make(chan []byte, 64),
		doneCh:   make(chan struct{}),
	}
	p.hub.register(cli)

	cli.trySend(map[string]any{
		"type":      "ws.ready",
		"conn_id":   cid,
		"server_ts": p.nowFn().UTC().UnixMilli(),
	})

	go wsWriteLoop(cli)
	wsReadLoop(p.hub, cli, rw.Reader)
}

func computeWSAccept(key string) string {
	h := sha1.New()
	h.Write([]byte(key + wsGUID))
	return base64.StdEncoding.EncodeToString(h.Sum(nil))
}

func wsWriteLoop(c *wsClient) {
	ticker := time.NewTicker(25 * time.Second)
	defer ticker.Stop()
	for {
		select {
		case <-c.doneCh:
			return
		case msg := <-c.sendCh:
			if err := c.writeFrameLocked(0x1, msg); err != nil {
				c.close()
				return
			}
		case <-ticker.C:
			if err := c.writeFrameLocked(0x9, []byte("ping")); err != nil {
				c.close()
				return
			}
		}
	}
}

func wsReadLoop(hub *WSHub, c *wsClient, br *bufio.Reader) {
	defer hub.unregisterPassive(c)
	for {
		op, payload, err := readWSFrame(br)
		if err != nil {
			return
		}
		switch op {
		case 0x8: // close
			_ = c.writeFrameLocked(0x8, nil)
			return
		case 0x9: // ping
			if wErr := c.writeFrameLocked(0xA, payload); wErr != nil {
				return
			}
		case 0xA: // pong
		case 0x1, 0x2:
			// Client heartbeat or ack frame; no action needed.
		}
	}
}

func writeWSFrame(w io.Writer, opcode byte, payload []byte) error {
	var hdr [10]byte
	hdr[0] = 0x80 | (opcode & 0x0F)
	n := len(payload)
	hdrLen := 2
	switch {
	case n <= 125:
		hdr[1] = byte(n)
	case n <= 65535:
		hdr[1] = 126
		binary.BigEndian.PutUint16(hdr[2:4], uint16(n))
		hdrLen = 4
	default:
		hdr[1] = 127
		binary.BigEndian.PutUint64(hdr[2:10], uint64(n))
		hdrLen = 10
	}
	if _, err := w.Write(hdr[:hdrLen]); err != nil {
		return err
	}
	if n > 0 {
		if _, err := w.Write(payload); err != nil {
			return err
		}
	}
	return nil
}

func readWSFrame(r *bufio.Reader) (byte, []byte, error) {
	var b [2]byte
	if _, err := io.ReadFull(r, b[:]); err != nil {
		return 0, nil, err
	}
	opcode := b[0] & 0x0F
	masked := (b[1] & 0x80) != 0
	length := uint64(b[1] & 0x7F)
	switch length {
	case 126:
		var ext [2]byte
		if _, err := io.ReadFull(r, ext[:]); err != nil {
			return 0, nil, err
		}
		length = uint64(binary.BigEndian.Uint16(ext[:]))
	case 127:
		var ext [8]byte
		if _, err := io.ReadFull(r, ext[:]); err != nil {
			return 0, nil, err
		}
		length = binary.BigEndian.Uint64(ext[:])
	}
	if length > 4<<20 {
		return 0, nil, errors.New("ws frame too large")
	}
	var mask [4]byte
	if masked {
		if _, err := io.ReadFull(r, mask[:]); err != nil {
			return 0, nil, err
		}
	}
	payload := make([]byte, length)
	if length > 0 {
		if _, err := io.ReadFull(r, payload); err != nil {
			return 0, nil, err
		}
		if masked {
			for i := range payload {
				payload[i] ^= mask[i%4]
			}
		}
	}
	return opcode, payload, nil
}
