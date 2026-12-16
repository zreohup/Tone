package trunk

import (
	"context"
	"errors"
	"math/rand/v2"
	"sync"
	"sync/atomic"
	"time"
)

var (
	// ErrDialPoolClosed is returned when submitting to a draining or closed DialPool.
	ErrDialPoolClosed = errors.New("trunk: dial pool closed")
)

// DialStatus represents the terminal outcome of a dial task processed by DialPool.
type DialStatus string

const (
	DialStatusOriginated DialStatus = "originated"
	DialStatusCanceled   DialStatus = "canceled"
	DialStatusFailed     DialStatus = "failed"
	DialStatusUnanswered DialStatus = "unanswered"
)

// DialTask holds the outbound call metadata required to reserve capacity and originate a call.
type DialTask struct {
	TenantID      string
	BatchID       string
	CallID        string
	RouteID       string
	TrunkID       string
	EntryID       string
	Phone         string
	Name          string
	AttemptNo     int
	MaxRetries    int
	RetryDelaySec int
	Variables     map[string]string
}

// DialHooks wires DialPool to trunk quota checks, batch abort/opt-out guards, ESL originate, and settlement.
type DialHooks struct {
	Reserve        func(ctx context.Context, task DialTask) (Decision, error)
	Release        func(ctx context.Context, trunkID, callID string) error
	Originate      func(ctx context.Context, task DialTask) error
	IsBatchAborted func(ctx context.Context, tenantID, batchID string) (bool, error)
	IsOptOut       func(ctx context.Context, tenantID, entryID, phone string) (bool, error)
	IsDiskLow      func() bool
	OnSettled      func(ctx context.Context, task DialTask, status DialStatus, reason string)
}

// DialPoolConfig configures worker concurrency, queue capacity, and jittered backoff bounds.
type DialPoolConfig struct {
	Workers      int
	QueueCap     int
	BaseBackoff  time.Duration
	MaxBackoff   time.Duration
	MaxDeferrals int
}

// DialPoolStats reports live counters for a DialPool instance.
type DialPoolStats struct {
	Submitted  int64
	Originated int64
	Deferred   int64
	Canceled   int64
	Failed     int64
	InFlight   int64
}

type dialItem struct {
	task      DialTask
	deferrals int
}

// IsTransientDeny reports whether a trunk reservation denial is a short-lived
// rate or concurrency limit that should be retried with jittered backoff.
func IsTransientDeny(code DenyCode) bool {
	switch code {
	case DenyTrunkCPS, DenyNumberCPS, DenyMaxLines:
		return true
	default:
		return false
	}
}

// DialPool executes bounded concurrent outbound dialing with token-bucket backoff,
// opt-out interception, disk-low deferral, and batch-abort cancellation.
type DialPool struct {
	cfg   DialPoolConfig
	hooks DialHooks

	mu        sync.Mutex
	queue     []dialItem
	started   bool
	draining  bool
	closed    bool
	pending   int64
	runCtx    context.Context
	runCancel context.CancelFunc

	notify  chan struct{}
	space   chan struct{}
	empty   chan struct{}
	drainCh chan struct{}
	wg      sync.WaitGroup

	submitted  atomic.Int64
	originated atomic.Int64
	deferred   atomic.Int64
	canceled   atomic.Int64
	failed     atomic.Int64
	inFlight   atomic.Int64
}

// NewDialPool creates a DialPool with normalized defaults.
func NewDialPool(cfg DialPoolConfig, hooks DialHooks) *DialPool {
	if cfg.Workers <= 0 {
		cfg.Workers = 8
	}
	if cfg.QueueCap <= 0 {
		cfg.QueueCap = 1024
	}
	if cfg.BaseBackoff <= 0 {
		cfg.BaseBackoff = 120 * time.Millisecond
	}
	if cfg.MaxBackoff <= 0 {
		cfg.MaxBackoff = 1000 * time.Millisecond
	}
	if cfg.MaxBackoff < cfg.BaseBackoff {
		cfg.MaxBackoff = cfg.BaseBackoff
	}
	if cfg.MaxDeferrals < 0 {
		cfg.MaxDeferrals = 0
	}
	return &DialPool{
		cfg:     cfg,
		hooks:   hooks,
		notify:  make(chan struct{}, 1),
		space:   make(chan struct{}, 1),
		empty:   make(chan struct{}, 1),
		drainCh: make(chan struct{}),
	}
}

// Start launches the bounded worker pool. Calling Start more than once is a no-op.
func (p *DialPool) Start(ctx context.Context) {
	if ctx == nil {
		ctx = context.Background()
	}
	p.mu.Lock()
	if p.started || p.closed {
		p.mu.Unlock()
		return
	}
	p.started = true
	p.runCtx, p.runCancel = context.WithCancel(ctx)
	runCtx := p.runCtx
	hasQueued := len(p.queue) > 0
	p.mu.Unlock()

	for i := 0; i < p.cfg.Workers; i++ {
		p.wg.Add(1)
		go p.worker(runCtx)
	}
	if hasQueued {
		p.signalNotify()
	}
}

// Submit enqueues a dial task, waiting for queue capacity or ctx cancellation.
func (p *DialPool) Submit(ctx context.Context, task DialTask) error {
	if ctx == nil {
		ctx = context.Background()
	}
	for {
		if err := ctx.Err(); err != nil {
			return err
		}
		p.mu.Lock()
		if p.draining || p.closed {
			p.mu.Unlock()
			return ErrDialPoolClosed
		}
		runCtx := p.runCtx
		if runCtx != nil && runCtx.Err() != nil {
			err := runCtx.Err()
			p.mu.Unlock()
			return err
		}
		if len(p.queue) < p.cfg.QueueCap {
			p.queue = append(p.queue, dialItem{task: cloneDialTask(task)})
			p.pending++
			p.submitted.Add(1)
			p.inFlight.Add(1)
			p.mu.Unlock()
			p.signalNotify()
			return nil
		}
		p.mu.Unlock()

		if runCtx != nil {
			select {
			case <-ctx.Done():
				return ctx.Err()
			case <-p.drainCh:
				return ErrDialPoolClosed
			case <-runCtx.Done():
				return runCtx.Err()
			case <-p.space:
			}
		} else {
			select {
			case <-ctx.Done():
				return ctx.Err()
			case <-p.drainCh:
				return ErrDialPoolClosed
			case <-p.space:
			}
		}
	}
}

// Drain stops accepting new tasks, waits for all in-flight and deferred tasks to settle
// (or ctx expiration), and shuts down all worker goroutines.
func (p *DialPool) Drain(ctx context.Context) error {
	if ctx == nil {
		ctx = context.Background()
	}
	p.mu.Lock()
	if !p.draining {
		p.draining = true
		close(p.drainCh)
	}
	started := p.started
	runCtx := p.runCtx
	runCancel := p.runCancel
	if !started {
		p.closed = true
		p.mu.Unlock()
		return nil
	}
	p.mu.Unlock()

	var drainErr error
	for {
		p.mu.Lock()
		rem := p.pending
		p.mu.Unlock()
		if rem <= 0 {
			break
		}
		select {
		case <-p.empty:
		case <-ctx.Done():
			drainErr = ctx.Err()
			goto shutdown
		case <-runCtx.Done():
			drainErr = runCtx.Err()
			goto shutdown
		}
	}

shutdown:
	if runCancel != nil {
		runCancel()
	}
	p.mu.Lock()
	p.closed = true
	p.mu.Unlock()
	p.signalNotify()
	p.wg.Wait()
	return drainErr
}

// Stats returns a point-in-time snapshot of DialPool counters.
func (p *DialPool) Stats() DialPoolStats {
	return DialPoolStats{
		Submitted:  p.submitted.Load(),
		Originated: p.originated.Load(),
		Deferred:   p.deferred.Load(),
		Canceled:   p.canceled.Load(),
		Failed:     p.failed.Load(),
		InFlight:   p.inFlight.Load(),
	}
}

func (p *DialPool) worker(ctx context.Context) {
	defer p.wg.Done()
	for {
		it, ok := p.pop(ctx)
		if !ok {
			return
		}
		p.process(ctx, it)
	}
}

func (p *DialPool) pop(ctx context.Context) (dialItem, bool) {
	for {
		p.mu.Lock()
		if len(p.queue) > 0 {
			it := p.queue[0]
			p.queue[0] = dialItem{}
			p.queue = p.queue[1:]
			if len(p.queue) == 0 {
				p.queue = nil
			}
			more := len(p.queue) > 0
			p.mu.Unlock()
			p.signalSpace()
			if more {
				p.signalNotify()
			}
			return it, true
		}
		if p.closed {
			p.mu.Unlock()
			return dialItem{}, false
		}
		p.mu.Unlock()

		select {
		case <-ctx.Done():
			return dialItem{}, false
		case <-p.notify:
		}
	}
}

func (p *DialPool) process(ctx context.Context, it dialItem) {
	if ctx.Err() != nil {
		p.finishTask()
		return
	}

	// 1. Disk-low protection.
	if p.hooks.IsDiskLow != nil && p.hooks.IsDiskLow() {
		p.deferItem(ctx, it, 0, "disk_low")
		return
	}

	// 2. Batch abort interception (zero ESL originate).
	if p.hooks.IsBatchAborted != nil {
		aborted, err := p.hooks.IsBatchAborted(ctx, it.task.TenantID, it.task.BatchID)
		if aborted {
			p.settle(ctx, it.task, DialStatusCanceled, "batch_aborted")
			return
		}
		if err != nil {
			if ctx.Err() != nil {
				p.finishTask()
				return
			}
			p.deferItem(ctx, it, 0, "batch_abort_check_error")
			return
		}
	}

	// 3. Customer opt-out interception (zero ESL originate).
	if p.hooks.IsOptOut != nil {
		optedOut, err := p.hooks.IsOptOut(ctx, it.task.TenantID, it.task.EntryID, it.task.Phone)
		if optedOut {
			p.settle(ctx, it.task, DialStatusCanceled, "opt_out")
			return
		}
		if err != nil {
			if ctx.Err() != nil {
				p.finishTask()
				return
			}
			p.deferItem(ctx, it, 0, "opt_out_check_error")
			return
		}
	}

	// 4. Trunk rate & concurrency reservation.
	if p.hooks.Reserve != nil {
		dec, err := p.hooks.Reserve(ctx, it.task)
		if err != nil {
			if ctx.Err() != nil {
				p.finishTask()
				return
			}
			p.settle(ctx, it.task, DialStatusFailed, err.Error())
			return
		}
		if !dec.Allowed {
			if IsTransientDeny(dec.Code) {
				p.deferItem(ctx, it, dec.RetryAfter, string(dec.Code))
				return
			}
			reason := string(dec.Code)
			if reason == "" {
				reason = "denied"
			}
			p.settle(ctx, it.task, DialStatusFailed, reason)
			return
		}
	}

	// 5. Originate outbound call; release trunk lease on failure.
	if p.hooks.Originate != nil {
		if err := p.hooks.Originate(ctx, it.task); err != nil {
			if p.hooks.Release != nil {
				relCtx := ctx
				var relCancel context.CancelFunc
				if relCtx.Err() != nil {
					relCtx, relCancel = context.WithTimeout(context.Background(), 2*time.Second)
				}
				relErr := p.hooks.Release(relCtx, it.task.TrunkID, it.task.CallID)
				if relCancel != nil {
					relCancel()
				}
				if relErr != nil {
					p.settle(ctx, it.task, DialStatusUnanswered, err.Error()+"; release: "+relErr.Error())
					return
				}
			}
			p.settle(ctx, it.task, DialStatusUnanswered, err.Error())
			return
		}
	}

	p.settle(ctx, it.task, DialStatusOriginated, "")
}

func (p *DialPool) deferItem(ctx context.Context, it dialItem, retryAfter time.Duration, reason string) {
	it.deferrals++
	if p.cfg.MaxDeferrals > 0 && it.deferrals > p.cfg.MaxDeferrals {
		p.settle(ctx, it.task, DialStatusFailed, reason)
		return
	}
	p.deferred.Add(1)
	wait := p.computeBackoff(it.deferrals, retryAfter)

	p.wg.Add(1)
	go func() {
		defer p.wg.Done()
		timer := time.NewTimer(wait)
		defer timer.Stop()
		select {
		case <-ctx.Done():
			p.finishTask()
			return
		case <-timer.C:
			p.requeue(it)
		}
	}()
}

func (p *DialPool) requeue(it dialItem) {
	p.mu.Lock()
	if p.closed || (p.runCtx != nil && p.runCtx.Err() != nil) {
		p.mu.Unlock()
		p.finishTask()
		return
	}
	p.queue = append(p.queue, it)
	p.mu.Unlock()
	p.signalNotify()
}

func (p *DialPool) settle(ctx context.Context, task DialTask, status DialStatus, reason string) {
	switch status {
	case DialStatusOriginated:
		p.originated.Add(1)
	case DialStatusCanceled:
		p.canceled.Add(1)
	case DialStatusFailed, DialStatusUnanswered:
		p.failed.Add(1)
	}
	if p.hooks.OnSettled != nil {
		p.hooks.OnSettled(ctx, task, status, reason)
	}
	p.finishTask()
}

func (p *DialPool) finishTask() {
	p.inFlight.Add(-1)
	p.mu.Lock()
	p.pending--
	rem := p.pending
	p.mu.Unlock()
	if rem <= 0 {
		p.signalEmpty()
	}
}

func (p *DialPool) computeBackoff(attempt int, retryAfter time.Duration) time.Duration {
	base := p.cfg.BaseBackoff
	maxB := p.cfg.MaxBackoff
	if maxB <= base {
		return base
	}
	shift := attempt
	if shift < 1 {
		shift = 1
	}
	if shift > 4 {
		shift = 4
	}
	ceil := base << shift
	if retryAfter > 0 && retryAfter < ceil {
		ceil = retryAfter
	}
	if ceil < base {
		ceil = base
	}
	if ceil > maxB {
		ceil = maxB
	}
	span := ceil - base
	if span <= 0 {
		return base
	}
	return base + time.Duration(rand.Int64N(int64(span)+1))
}

func (p *DialPool) signalNotify() {
	select {
	case p.notify <- struct{}{}:
	default:
	}
}

func (p *DialPool) signalSpace() {
	select {
	case p.space <- struct{}{}:
	default:
	}
}

func (p *DialPool) signalEmpty() {
	select {
	case p.empty <- struct{}{}:
	default:
	}
}

func cloneDialTask(task DialTask) DialTask {
	if len(task.Variables) == 0 {
		return task
	}
	cp := make(map[string]string, len(task.Variables))
	for k, v := range task.Variables {
		cp[k] = v
	}
	task.Variables = cp
	return task
}
