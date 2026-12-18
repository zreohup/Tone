package outbox

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"sync"
	"time"
)

const (
	TopicGroupMessage   = "group_message"
	TopicAlertEvent     = "alert_event"
	TopicScheduleClosed = "schedule_closed"
	TopicSMS            = "sms"
	TopicCallQueue      = "call_queue"
	TopicCallTranscript = "call_transcript"
	TopicSettleLease    = "settle_lease"
	TopicSettleLeaseDot = "lease.settle"

	defaultPollInterval = 500 * time.Millisecond
	defaultBatchSize    = 32
	defaultBaseBackoff  = 2 * time.Second
	maxBackoffShift     = 6
)

// Record represents a transactional outbox entry pending delivery.
type Record struct {
	ID             string          `json:"id"`
	TenantID       string          `json:"tenant_id"`
	Topic          string          `json:"topic"`
	IdempotencyKey string          `json:"idempotency_key"`
	Payload        json.RawMessage `json:"payload"`
	Attempts       int             `json:"attempts"`
}

// Store defines the persistence contract consumed by Relay.
type Store interface {
	ClaimPendingOutbox(ctx context.Context, limit int) ([]Record, error)
	MarkOutboxSent(ctx context.Context, tenantID, outboxID string) error
	MarkOutboxFailed(ctx context.Context, tenantID, outboxID, reason string, nextAttemptAt time.Time) error
}

// TopicFunc handles delivery for a specific outbox topic.
type TopicFunc func(ctx context.Context, rec Record) error

// TopicHandler is an alias for TopicFunc used by topic-specific handler constructors.
type TopicHandler = TopicFunc

// LeaseSettler settles an active call lease against actual usage micros.
type LeaseSettler func(ctx context.Context, tenantID, callID string, actualMicros int64) error

// SandboxWaker wakes a tenant's sandbox container before dispatching events.
type SandboxWaker interface {
	Wake(ctx context.Context, tenantID string) (SandboxStatus, error)
}

// NotifyListener subscribes to PostgreSQL LISTEN/NOTIFY wakeups for immediate outbox draining.
type NotifyListener interface {
	ListenOutbox(ctx context.Context, onNotify func(payload string)) error
}

// RelayConfig configures the asynchronous LISTEN/NOTIFY + fallback ticker outbox Relay.
type RelayConfig struct {
	Store            Store
	Listener         NotifyListener
	BotClient        *DSBotClient
	Runner           SandboxWaker
	LeaseSettler     LeaseSettler
	SMSHandler           TopicFunc
	CallQueueHandler     TopicFunc
	CallCompletedHandler TopicFunc
	GroupResolver        func(ctx context.Context, tenantID string) string
	PollInterval         time.Duration
	BatchSize        int
	BaseBackoff      time.Duration
	Now              func() time.Time
	OnCycleError     func(err error)
}

// Relay asynchronously drains pending outbox records via PG LISTEN/NOTIFY and a fallback time.Ticker.
type Relay struct {
	store        Store
	listener     NotifyListener
	botClient    *DSBotClient
	runner       SandboxWaker
	leaseSettler LeaseSettler
	pollInterval time.Duration
	batchSize    int
	baseBackoff  time.Duration
	nowFn        func() time.Time
	onCycleErr   func(err error)
	wakeCh       chan struct{}

	mu       sync.RWMutex
	handlers map[string]TopicFunc
}

// NewRelay builds an outbox Relay wired with default ds-bot topic routes.
func NewRelay(cfg RelayConfig) (*Relay, error) {
	if cfg.Store == nil {
		return nil, errors.New("outbox: relay store required")
	}
	interval := cfg.PollInterval
	if interval <= 0 {
		interval = defaultPollInterval
	}
	batch := cfg.BatchSize
	if batch <= 0 {
		batch = defaultBatchSize
	}
	backoff := cfg.BaseBackoff
	if backoff <= 0 {
		backoff = defaultBaseBackoff
	}
	nowFn := cfg.Now
	if nowFn == nil {
		nowFn = time.Now
	}

	r := &Relay{
		store:        cfg.Store,
		listener:     cfg.Listener,
		botClient:    cfg.BotClient,
		runner:       cfg.Runner,
		leaseSettler: cfg.LeaseSettler,
		pollInterval: interval,
		batchSize:    batch,
		baseBackoff:  backoff,
		nowFn:        nowFn,
		onCycleErr:   cfg.OnCycleError,
		wakeCh:       make(chan struct{}, 1),
		handlers:     make(map[string]TopicFunc),
	}
	if cfg.BotClient != nil {
		r.RegisterTopic(TopicGroupMessage, r.deliverGroupMessage)
		r.RegisterTopic(TopicAlertEvent, r.deliverGroupEvent)
		r.RegisterTopic(TopicScheduleClosed, r.deliverGroupEvent)
		r.RegisterTopic("schedule.closed", r.deliverGroupEvent)
		r.RegisterTopic(TopicCallTranscript, r.deliverTranscriptEvent)
		r.RegisterTopic(TopicCallCompleted, newCallCompletedHandler(cfg.BotClient, cfg.Runner, cfg.GroupResolver))
	}
	if cfg.LeaseSettler != nil {
		r.RegisterTopic(TopicSettleLease, r.deliverSettleLease)
		r.RegisterTopic(TopicSettleLeaseDot, r.deliverSettleLease)
	}
	if cfg.SMSHandler != nil {
		r.RegisterTopic(TopicSMS, cfg.SMSHandler)
	}
	if cfg.CallQueueHandler != nil {
		r.RegisterTopic(TopicCallQueue, cfg.CallQueueHandler)
	}
	if cfg.CallCompletedHandler != nil {
		r.RegisterTopic(TopicCallCompleted, cfg.CallCompletedHandler)
	}
	return r, nil
}

// RegisterTopic binds or overrides a topic delivery function.
func (r *Relay) RegisterTopic(topic string, fn TopicFunc) {
	trimmed := strings.TrimSpace(topic)
	if trimmed == "" || fn == nil {
		return
	}
	r.mu.Lock()
	r.handlers[trimmed] = fn
	r.mu.Unlock()
}

// Notify triggers an immediate non-blocking drain cycle on a running Relay.
func (r *Relay) Notify() {
	select {
	case r.wakeCh <- struct{}{}:
	default:
	}
}

// Run executes PG LISTEN/NOTIFY (when configured) alongside the fallback ticker loop until ctx is canceled.
func (r *Relay) Run(ctx context.Context) error {
	if r.listener != nil {
		go r.runListenLoop(ctx)
	}
	ticker := time.NewTicker(r.pollInterval)
	defer ticker.Stop()

	if err := r.DrainOnce(ctx); err != nil && r.onCycleErr != nil && ctx.Err() == nil {
		r.onCycleErr(err)
	}

	for {
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-r.wakeCh:
			if err := r.DrainOnce(ctx); err != nil && r.onCycleErr != nil && ctx.Err() == nil {
				r.onCycleErr(err)
			}
		case <-ticker.C:
			if err := r.DrainOnce(ctx); err != nil && r.onCycleErr != nil && ctx.Err() == nil {
				r.onCycleErr(err)
			}
		}
	}
}

func (r *Relay) runListenLoop(ctx context.Context) {
	backoff := r.baseBackoff
	if backoff <= 0 {
		backoff = defaultBaseBackoff
	}
	for {
		if ctx.Err() != nil {
			return
		}
		err := r.listener.ListenOutbox(ctx, func(_ string) {
			r.Notify()
		})
		if ctx.Err() != nil {
			return
		}
		if err != nil && r.onCycleErr != nil {
			r.onCycleErr(err)
		}
		retry := time.NewTimer(backoff)
		select {
		case <-ctx.Done():
			retry.Stop()
			return
		case <-retry.C:
		}
	}
}

// DrainOnce claims up to BatchSize pending outbox rows and dispatches each one,
// invoking MarkOutboxSent on success or MarkOutboxFailed with exponential backoff on failure.
func (r *Relay) DrainOnce(ctx context.Context) error {
	records, err := r.store.ClaimPendingOutbox(ctx, r.batchSize)
	if err != nil {
		return fmt.Errorf("outbox: claim pending: %w", err)
	}
	var firstErr error
	for _, rec := range records {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		idem := strings.TrimSpace(rec.IdempotencyKey)
		if idem == "" {
			idem = rec.ID
		}
		rec.IdempotencyKey = idem

		deliverErr := r.dispatchRecord(ctx, rec)
		if deliverErr == nil {
			if markErr := r.store.MarkOutboxSent(ctx, rec.TenantID, rec.ID); markErr != nil && firstErr == nil {
				firstErr = fmt.Errorf("outbox: mark sent %s: %w", rec.ID, markErr)
			}
			continue
		}

		nextAt := r.nextRetryTime(rec.Attempts)
		if markErr := r.store.MarkOutboxFailed(ctx, rec.TenantID, rec.ID, deliverErr.Error(), nextAt); markErr != nil && firstErr == nil {
			firstErr = fmt.Errorf("outbox: mark failed %s: %w", rec.ID, markErr)
		}
	}
	return firstErr
}

func (r *Relay) dispatchRecord(ctx context.Context, rec Record) error {
	r.mu.RLock()
	fn, ok := r.handlers[rec.Topic]
	r.mu.RUnlock()
	if !ok {
		return fmt.Errorf("outbox: unsupported topic %q", rec.Topic)
	}
	return fn(ctx, rec)
}

func (r *Relay) nextRetryTime(attempts int) time.Time {
	shift := attempts
	if shift < 0 {
		shift = 0
	}
	if shift > maxBackoffShift {
		shift = maxBackoffShift
	}
	delay := r.baseBackoff * time.Duration(1<<shift)
	return r.nowFn().Add(delay)
}

type groupMessageEnvelope struct {
	GroupID     string   `json:"group_id"`
	Text        string   `json:"text"`
	Mentions    []string `json:"mentions,omitempty"`
	WaitSeconds int      `json:"wait_seconds,omitempty"`
}

func (r *Relay) wakeSandboxIfNeeded(ctx context.Context, tenantID string) error {
	if r.runner == nil {
		return nil
	}
	tid := strings.TrimSpace(tenantID)
	if tid == "" || tid == "local" {
		return nil
	}
	_, err := r.runner.Wake(ctx, tid)
	return err
}

func (r *Relay) deliverGroupMessage(ctx context.Context, rec Record) error {
	if err := r.wakeSandboxIfNeeded(ctx, rec.TenantID); err != nil {
		return fmt.Errorf("wake sandbox for group_message: %w", err)
	}
	var env groupMessageEnvelope
	if err := json.Unmarshal(rec.Payload, &env); err != nil {
		return fmt.Errorf("decode group_message payload: %w", err)
	}
	_, err := r.botClient.SendGroupMessage(ctx, env.GroupID, GroupMessageRequest{
		Text:        env.Text,
		Mentions:    env.Mentions,
		WaitSeconds: env.WaitSeconds,
	}, rec.IdempotencyKey)
	return err
}

type groupEventEnvelope struct {
	GroupID string         `json:"group_id"`
	Source  string         `json:"source,omitempty"`
	Type    string         `json:"type,omitempty"`
	Title   string         `json:"title,omitempty"`
	Summary string         `json:"summary,omitempty"`
	Body    string         `json:"body,omitempty"`
	Payload map[string]any `json:"payload,omitempty"`
}

func (r *Relay) deliverGroupEvent(ctx context.Context, rec Record) error {
	if err := r.wakeSandboxIfNeeded(ctx, rec.TenantID); err != nil {
		return fmt.Errorf("wake sandbox for group_event: %w", err)
	}
	var env groupEventEnvelope
	if err := json.Unmarshal(rec.Payload, &env); err != nil {
		return fmt.Errorf("decode event payload: %w", err)
	}
	evType := strings.TrimSpace(env.Type)
	if evType == "" {
		evType = rec.Topic
	}
	src := strings.TrimSpace(env.Source)
	if src == "" {
		src = "tone.outbox"
	}
	_, err := r.botClient.IngestEvent(ctx, EventRequest{
		Source:  src,
		Type:    evType,
		Target:  EventTarget{Kind: "group", ID: env.GroupID},
		Title:   env.Title,
		Summary: env.Summary,
		Body:    env.Body,
		Payload: env.Payload,
	}, rec.IdempotencyKey)
	return err
}

type transcriptEventEnvelope struct {
	GroupID    string `json:"group_id"`
	CallID     string `json:"call_id"`
	Transcript string `json:"transcript"`
}

func (r *Relay) deliverTranscriptEvent(ctx context.Context, rec Record) error {
	if err := r.wakeSandboxIfNeeded(ctx, rec.TenantID); err != nil {
		return fmt.Errorf("wake sandbox for transcript: %w", err)
	}
	var env transcriptEventEnvelope
	if err := json.Unmarshal(rec.Payload, &env); err != nil {
		return fmt.Errorf("decode transcript payload: %w", err)
	}
	_, err := r.botClient.IngestTranscriptEvent(ctx, env.GroupID, env.CallID, env.Transcript, rec.IdempotencyKey)
	return err
}

type settleLeaseEnvelope struct {
	CallID       string `json:"call_id"`
	ActualMicros int64  `json:"actual_micros"`
}

func (r *Relay) deliverSettleLease(ctx context.Context, rec Record) error {
	var env settleLeaseEnvelope
	if err := json.Unmarshal(rec.Payload, &env); err != nil {
		return fmt.Errorf("decode settle_lease payload: %w", err)
	}
	if strings.TrimSpace(env.CallID) == "" || env.ActualMicros < 0 {
		return errors.New("outbox: settle_lease requires call_id and non-negative actual_micros")
	}
	return r.leaseSettler(ctx, rec.TenantID, env.CallID, env.ActualMicros)
}
