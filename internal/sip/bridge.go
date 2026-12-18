package sip

import (
	"bufio"
	"context"
	"crypto/rand"
	"errors"
	"fmt"
	"net"
	"strings"
	"sync"
	"sync/atomic"
	"time"
)

const (
	DefaultPromptDuration = 1500 * time.Millisecond
	DefaultDTMFWait       = 5 * time.Second
	DefaultAnswerTimeout  = 25 * time.Second
)

var (
	ErrESLClosed         = errors.New("sip: esl client closed")
	ErrESLAuthFailed     = errors.New("sip: esl authentication rejected")
	ErrESLCommandFailed  = errors.New("sip: esl command failed")
	ErrOverflowExhausted = errors.New("sip: all duty phone overflow targets failed DTMF-1 confirmation")
)

type cmdResp struct {
	text string
	err  error
}

type pendingCmd struct {
	ch chan cmdResp
}

// ESLClient is a persistent, thread-safe FreeSWITCH Event Socket (inbound) TCP client.
type ESLClient struct {
	conn      net.Conn
	reader    *bufio.Reader
	writeMu   sync.Mutex
	pendMu    sync.Mutex
	pending   []pendingCmd
	subMu     sync.RWMutex
	subs      map[string]map[uint64]chan *Event
	nextSubID atomic.Uint64
	closed    atomic.Bool
	done      chan struct{}
	closeOnce sync.Once
}

// DialESL connects to a FreeSWITCH ESL server, authenticates, and subscribes to call & DTMF events.
func DialESL(ctx context.Context, addr, password string) (*ESLClient, error) {
	if strings.TrimSpace(addr) == "" {
		return nil, errors.New("sip: empty esl address")
	}
	if password == "" {
		password = "ClueCon"
	}
	dialer := &net.Dialer{Timeout: 5 * time.Second}
	conn, err := dialer.DialContext(ctx, "tcp", addr)
	if err != nil {
		return nil, fmt.Errorf("sip: dial esl %s: %w", addr, err)
	}

	c := &ESLClient{
		conn:   conn,
		reader: bufio.NewReaderSize(conn, 64*1024),
		subs:   make(map[string]map[uint64]chan *Event),
		done:   make(chan struct{}),
	}

	// Read initial auth/request frame.
	if deadline, ok := ctx.Deadline(); ok {
		_ = conn.SetReadDeadline(deadline)
	} else {
		_ = conn.SetReadDeadline(time.Now().Add(5 * time.Second))
	}
	frame, err := ReadFrame(c.reader)
	if err != nil {
		_ = conn.Close()
		return nil, fmt.Errorf("sip: read esl greeting: %w", err)
	}
	if frame.ContentType() != "auth/request" {
		_ = conn.Close()
		return nil, fmt.Errorf("%w: unexpected greeting %q", ErrMalformedESLFrame, frame.ContentType())
	}
	_ = conn.SetReadDeadline(time.Time{})

	go c.readLoop()

	if _, err := c.Command(ctx, "auth "+password); err != nil {
		_ = c.Close()
		return nil, fmt.Errorf("%w: %v", ErrESLAuthFailed, err)
	}
	if _, err := c.Command(ctx, "event plain CHANNEL_PARK CHANNEL_ANSWER CHANNEL_HANGUP CHANNEL_HANGUP_COMPLETE DTMF PLAYBACK_STOP"); err != nil {
		_ = c.Close()
		return nil, fmt.Errorf("sip: subscribe events: %w", err)
	}
	return c, nil
}

func (c *ESLClient) readLoop() {
	defer func() {
		c.failAllPending(ErrESLClosed)
		close(c.done)
	}()
	for {
		frame, err := ReadFrame(c.reader)
		if err != nil {
			return
		}
		ct := strings.ToLower(strings.TrimSpace(frame.ContentType()))
		switch ct {
		case "command/reply":
			reply := strings.TrimSpace(frame.Headers["Reply-Text"])
			c.resolveNextPending(reply, parseReplyErr(reply))
		case "api/response":
			body := strings.TrimSpace(string(frame.Payload))
			c.resolveNextPending(body, parseReplyErr(body))
		case ContentTypeEventPlain:
			ev, parseErr := ParseEventPlain(frame.Payload)
			if parseErr == nil {
				c.dispatchEvent(ev)
			}
		case "text/disconnect-notice":
			return
		}
	}
}

func parseReplyErr(txt string) error {
	if strings.HasPrefix(txt, "-ERR") {
		return fmt.Errorf("%w: %s", ErrESLCommandFailed, RedactESLCommand(txt))
	}
	return nil
}

func (c *ESLClient) resolveNextPending(text string, err error) {
	c.pendMu.Lock()
	if len(c.pending) == 0 {
		c.pendMu.Unlock()
		return
	}
	head := c.pending[0]
	c.pending = c.pending[1:]
	c.pendMu.Unlock()

	head.ch <- cmdResp{text: text, err: err}
}

func (c *ESLClient) failAllPending(err error) {
	c.pendMu.Lock()
	list := c.pending
	c.pending = nil
	c.pendMu.Unlock()
	for _, p := range list {
		p.ch <- cmdResp{err: err}
	}
}

func (c *ESLClient) dispatchEvent(ev *Event) {
	uuid := ev.UUID()
	c.subMu.RLock()
	defer c.subMu.RUnlock()

	for _, key := range []string{uuid, "*"} {
		if key == "" {
			continue
		}
		for _, ch := range c.subs[key] {
			select {
			case ch <- ev:
			default:
			}
		}
	}
}

// Subscribe registers a buffered event stream for a specific channel UUID (or "*" for all events).
func (c *ESLClient) Subscribe(uuid string) (<-chan *Event, func()) {
	if uuid == "" {
		uuid = "*"
	}
	id := c.nextSubID.Add(1)
	ch := make(chan *Event, 32)

	c.subMu.Lock()
	if c.subs[uuid] == nil {
		c.subs[uuid] = make(map[uint64]chan *Event)
	}
	c.subs[uuid][id] = ch
	c.subMu.Unlock()

	cancel := func() {
		c.subMu.Lock()
		if m, ok := c.subs[uuid]; ok {
			delete(m, id)
			if len(m) == 0 {
				delete(c.subs, uuid)
			}
		}
		c.subMu.Unlock()
	}
	return ch, cancel
}

// Command sends a single raw ESL command (ending with \n\n) and waits for its reply.
func (c *ESLClient) Command(ctx context.Context, cmd string) (string, error) {
	if c == nil || c.closed.Load() {
		return "", ErrESLClosed
	}
	if strings.ContainsAny(cmd, "\r\n") {
		return "", ErrInvalidIdentifier
	}

	p := pendingCmd{ch: make(chan cmdResp, 1)}

	c.writeMu.Lock()
	c.pendMu.Lock()
	c.pending = append(c.pending, p)
	c.pendMu.Unlock()

	if deadline, ok := ctx.Deadline(); ok {
		_ = c.conn.SetWriteDeadline(deadline)
	}
	_, wErr := fmt.Fprintf(c.conn, "%s\n\n", cmd)
	_ = c.conn.SetWriteDeadline(time.Time{})
	c.writeMu.Unlock()

	if wErr != nil {
		c.pendMu.Lock()
		for i := len(c.pending) - 1; i >= 0; i-- {
			if c.pending[i].ch == p.ch {
				c.pending = append(c.pending[:i], c.pending[i+1:]...)
				break
			}
		}
		c.pendMu.Unlock()
		return "", fmt.Errorf("sip: write esl command: %w", wErr)
	}

	select {
	case <-ctx.Done():
		return "", ctx.Err()
	case <-c.done:
		return "", ErrESLClosed
	case r := <-p.ch:
		return r.text, r.err
	}
}

// UUIDBreak immediately stops active media playback/TTS on channel uuid (<=15ms red-line flush).
func (c *ESLClient) UUIDBreak(ctx context.Context, uuid string) error {
	u := strings.TrimSpace(uuid)
	if !isSafeToken(u) {
		return ErrInvalidIdentifier
	}
	_, err := c.Command(ctx, "api uuid_break "+u+" all")
	return err
}

// UUIDBridge seamlessly bridges customer legA and agent/duty legB.
func (c *ESLClient) UUIDBridge(ctx context.Context, legAUUID, legBUUID string) error {
	a := strings.TrimSpace(legAUUID)
	b := strings.TrimSpace(legBUUID)
	if !isSafeToken(a) || !isSafeToken(b) {
		return ErrInvalidIdentifier
	}
	_, err := c.Command(ctx, "api uuid_bridge "+a+" "+b)
	return err
}

// UUIDKill terminates channel uuid with a SIP/FreeSWITCH hangup cause.
func (c *ESLClient) UUIDKill(ctx context.Context, uuid, cause string) error {
	u := strings.TrimSpace(uuid)
	if !isSafeToken(u) {
		return ErrInvalidIdentifier
	}
	cs := strings.TrimSpace(cause)
	if cs == "" {
		cs = "NORMAL_CLEARING"
	}
	if !isSafeToken(cs) {
		return ErrInvalidIdentifier
	}
	_, err := c.Command(ctx, "api uuid_kill "+u+" "+cs)
	return err
}

// UUIDPlayback plays a local prompt file on the specified channel leg.
func (c *ESLClient) UUIDPlayback(ctx context.Context, uuid, mediaPath string) error {
	u := strings.TrimSpace(uuid)
	if !isSafeToken(u) || strings.TrimSpace(mediaPath) == "" || strings.ContainsAny(mediaPath, "\r\n;{}[]") {
		return ErrInvalidIdentifier
	}
	_, err := c.Command(ctx, "api uuid_broadcast "+u+" "+strings.TrimSpace(mediaPath)+" aleg")
	return err
}

// Originate initiates a new call leg with vars and returns the originated channel UUID.
func (c *ESLClient) Originate(ctx context.Context, vars map[string]string, dialTarget, app string) (string, error) {
	target := strings.TrimSpace(dialTarget)
	if target == "" || strings.ContainsAny(target, "\r\n;{}[] ") {
		return "", ErrInvalidIdentifier
	}
	if app == "" {
		app = "&park()"
	}
	if strings.ContainsAny(app, "\r\n;") {
		return "", ErrInvalidIdentifier
	}
	varStr, err := FormatDialVars(vars)
	if err != nil {
		return "", err
	}
	resp, err := c.Command(ctx, "api originate "+varStr+target+" "+app)
	if err != nil {
		return "", err
	}
	if strings.HasPrefix(resp, "+OK ") {
		return strings.TrimSpace(strings.TrimPrefix(resp, "+OK ")), nil
	}
	return resp, nil
}

// OriginateDynamic originates a single-leg call using a live in-memory TrunkTable snapshot
// without static plaintext XML, enforcing DID whitelist and redacting secret channel vars on error.
func (c *ESLClient) OriginateDynamic(
	ctx context.Context,
	table *TrunkTable,
	tenantID, trunkID, callee, callerID string,
	secret []byte,
	extraVars map[string]string,
	app string,
) (string, error) {
	if table == nil {
		return "", ErrTrunkNotFound
	}
	snap, ok := table.Resolve(tenantID, trunkID)
	if !ok {
		return "", ErrTrunkNotFound
	}
	vars, target, err := table.BuildOutboundLeg(snap, callee, callerID, secret)
	if err != nil {
		return "", err
	}
	for k, v := range extraVars {
		if _, exists := vars[k]; !exists {
			vars[k] = v
		}
	}
	return c.Originate(ctx, vars, target, app)
}

// Done returns a channel closed when the ESL TCP read loop exits.
func (c *ESLClient) Done() <-chan struct{} {
	return c.done
}

// Close closes the underlying ESL TCP connection.
func (c *ESLClient) Close() error {
	if c == nil {
		return nil
	}
	var err error
	c.closeOnce.Do(func() {
		c.closed.Store(true)
		err = c.conn.Close()
		<-c.done
	})
	return err
}

// OverflowAlert is emitted whenever a duty phone fails answer or DTMF '1' confirmation.
type OverflowAlert struct {
	TenantID  string    `json:"tenant_id"`
	CallID    string    `json:"call_id"`
	LegAUUID  string    `json:"leg_a_uuid"`
	LegBUUID  string    `json:"leg_b_uuid"`
	DutyPhone string    `json:"duty_phone"`
	Level     string    `json:"level"`
	Reason    string    `json:"reason"`
	CreatedAt time.Time `json:"created_at"`
}

// OverflowRequest configures emergency red-line overflow to external duty phone numbers.
type OverflowRequest struct {
	TenantID       string
	CallID         string
	LegAUUID       string
	DutyPhones     []string
	DialBuilder    func(phone string) string
	PromptMedia    string
	PromptDuration time.Duration
	DTMFWait       time.Duration
	AnswerTimeout  time.Duration
}

// OverflowResult reports the outcome of a duty-phone overflow attempt.
type OverflowResult struct {
	Bridged   bool
	DutyPhone string
	LegBUUID  string
	Attempts  int
}

// OverflowBridge orchestrates duty-phone B-leg origination with mandatory 1.5s prompt + 5s DTMF '1'
// confirmation guard so carrier voicemail / assistants on 200 OK never silently swallow emergency calls.
type OverflowBridge struct {
	ESL         *ESLClient
	ESLProvider func() *ESLClient
	OnAlert     func(ctx context.Context, alert OverflowAlert)
}

func (ob *OverflowBridge) resolveESL() *ESLClient {
	if ob == nil {
		return nil
	}
	if ob.ESLProvider != nil {
		if c := ob.ESLProvider(); c != nil {
			return c
		}
	}
	return ob.ESL
}

func newRandomUUIDv4() string {
	var b [16]byte
	_, _ = rand.Read(b[:])
	b[6] = (b[6] & 0x0f) | 0x40
	b[8] = (b[8] & 0x3f) | 0x80
	return fmt.Sprintf("%08x-%04x-%04x-%04x-%012x", b[0:4], b[4:6], b[6:8], b[8:10], b[10:16])
}

// BridgeToDutyPhone sequentially dials DutyPhones with emergency_redline_overflow=true,
// plays the 1.5s prompt upon 200 OK, and requires DTMF '1' within 5s before calling uuid_bridge.
func (ob *OverflowBridge) BridgeToDutyPhone(ctx context.Context, req OverflowRequest) (OverflowResult, error) {
	if ob == nil || ob.resolveESL() == nil {
		return OverflowResult{}, errors.New("sip: esl client required")
	}
	if !isSafeToken(strings.TrimSpace(req.CallID)) || !isSafeToken(strings.TrimSpace(req.LegAUUID)) {
		return OverflowResult{}, ErrInvalidIdentifier
	}
	if len(req.DutyPhones) == 0 {
		return OverflowResult{}, ErrOverflowExhausted
	}
	if req.PromptMedia == "" {
		req.PromptMedia = "/var/lib/tone/prompts/emergency_confirm.wav"
	}
	if req.PromptDuration <= 0 {
		req.PromptDuration = DefaultPromptDuration
	}
	if req.DTMFWait <= 0 {
		req.DTMFWait = DefaultDTMFWait
	}
	if req.AnswerTimeout <= 0 {
		req.AnswerTimeout = DefaultAnswerTimeout
	}

	attempts := 0
	for _, rawPhone := range req.DutyPhones {
		phone := strings.TrimSpace(rawPhone)
		if phone == "" {
			continue
		}
		attempts++
		esl := ob.resolveESL()
		if esl == nil {
			ob.emitAlert(ctx, req, "", phone, "esl_client_unavailable")
			continue
		}
		legBUUID := newRandomUUIDv4()
		evCh, cancelSub := esl.Subscribe(legBUUID)

		target := "sofia/gateway/default/" + phone
		if req.DialBuilder != nil {
			target = req.DialBuilder(phone)
		}
		vars := map[string]string{
			"origination_uuid":           legBUUID,
			"emergency_redline_overflow": "true",
			"tone_call_id":                req.CallID,
			"ignore_early_media":         "true",
		}
		if req.TenantID != "" && isSafeToken(req.TenantID) {
			vars["tone_tenant_id"] = req.TenantID
		}

		origUUID, oErr := esl.Originate(ctx, vars, target, "&park()")
		if oErr != nil {
			cancelSub()
			ob.emitAlert(ctx, req, legBUUID, phone, "originate_failed: "+oErr.Error())
			continue
		}
		if origUUID != "" && origUUID != legBUUID && isSafeToken(origUUID) {
			cancelSub()
			legBUUID = origUUID
			evCh, cancelSub = esl.Subscribe(legBUUID)
		}

		confirmed, reason := ob.awaitAnswerAndDTMF1(ctx, esl, evCh, legBUUID, req)
		cancelSub()

		curESL := ob.resolveESL()
		if curESL == nil {
			curESL = esl
		}
		if confirmed {
			if bErr := curESL.UUIDBridge(ctx, req.LegAUUID, legBUUID); bErr != nil {
				_ = curESL.UUIDKill(ctx, legBUUID, "DESTINATION_OUT_OF_ORDER")
				ob.emitAlert(ctx, req, legBUUID, phone, "uuid_bridge_failed: "+bErr.Error())
				continue
			}
			return OverflowResult{
				Bridged:   true,
				DutyPhone: phone,
				LegBUUID:  legBUUID,
				Attempts:  attempts,
			}, nil
		}

		_ = curESL.UUIDKill(ctx, legBUUID, "NO_USER_RESPONSE")
		ob.emitAlert(ctx, req, legBUUID, phone, reason)
	}

	ob.emitAlert(ctx, req, "", "", "all_duty_phones_exhausted")
	return OverflowResult{Bridged: false, Attempts: attempts}, ErrOverflowExhausted
}

func (ob *OverflowBridge) awaitAnswerAndDTMF1(ctx context.Context, esl *ESLClient, evCh <-chan *Event, legBUUID string, req OverflowRequest) (bool, string) {
	ansTimer := time.NewTimer(req.AnswerTimeout)
	defer ansTimer.Stop()

	answered := false
	for !answered {
		select {
		case <-ctx.Done():
			return false, "context_cancelled"
		case <-ansTimer.C:
			return false, "answer_timeout"
		case ev := <-evCh:
			if ev == nil {
				continue
			}
			switch ev.Name() {
			case "CHANNEL_ANSWER":
				answered = true
			case "CHANNEL_HANGUP", "CHANNEL_HANGUP_COMPLETE":
				return false, "hangup_before_answer"
			}
		}
	}

	playESL := ob.resolveESL()
	if playESL == nil {
		playESL = esl
	}
	if pErr := playESL.UUIDPlayback(ctx, legBUUID, req.PromptMedia); pErr != nil {
		return false, "prompt_playback_failed"
	}

	// Wait through prompt duration + 5s DTMF '1' confirmation window without ever bridging early.
	dtmfTimer := time.NewTimer(req.PromptDuration + req.DTMFWait)
	defer dtmfTimer.Stop()

	for {
		select {
		case <-ctx.Done():
			return false, "context_cancelled"
		case <-dtmfTimer.C:
			return false, "dtmf_1_timeout_possible_voicemail"
		case ev := <-evCh:
			if ev == nil {
				continue
			}
			switch ev.Name() {
			case "DTMF":
				digit := strings.TrimSpace(ev.Header("DTMF-Digit"))
				if digit == "1" {
					return true, ""
				}
				return false, "dtmf_rejected_digit_" + digit
			case "CHANNEL_HANGUP", "CHANNEL_HANGUP_COMPLETE":
				return false, "hangup_before_dtmf_1"
			}
		}
	}
}

func (ob *OverflowBridge) emitAlert(ctx context.Context, req OverflowRequest, legBUUID, phone, reason string) {
	if ob.OnAlert == nil {
		return
	}
	ob.OnAlert(ctx, OverflowAlert{
		TenantID:  req.TenantID,
		CallID:    req.CallID,
		LegAUUID:  req.LegAUUID,
		LegBUUID:  legBUUID,
		DutyPhone: phone,
		Level:     "critical",
		Reason:    reason,
		CreatedAt: time.Now().UTC(),
	})
}
