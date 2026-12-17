package trunk

import (
	"context"
	"errors"
	"math/rand/v2"
	"sort"
	"strconv"
	"strings"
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

const (
	expressPriorityThreshold = 50
	defaultQueuePriority     = 10
	drrCost                  = 10
	defaultTenantID          = "local"
)

// DialTask holds the outbound call metadata required to reserve capacity and originate a call.
type DialTask struct {
	TenantID        string
	BatchID         string
	CallID          string
	RouteID         string
	TrunkID         string
	EntryID         string
	DeptID          string
	QueueKey        string
	Priority        int
	DeptMaxOutbound int
	Phone           string
	Name            string
	AttemptNo       int
	MaxRetries      int
	RetryDelaySec   int
	Variables       map[string]string
}

// QueueStat reports live per-queue dispatch, concurrency, and outcome counters.
type QueueStat struct {
	TenantID   string `json:"tenant_id,omitempty"`
	QueueKey   string `json:"queue_key"`
	DeptID     string `json:"dept_id"`
	Paused     bool   `json:"paused"`
	Priority   int    `json:"priority"`
	Queued     int    `json:"queued"`
	InFlight   int    `json:"in_flight"`
	Originated int64  `json:"originated"`
	Failed     int64  `json:"failed"`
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
	tenantID  string
	qkey      string
	skey      string
	seq       uint64
	deferrals int
}

type dialQueue struct {
	skey        string
	tenantID    string
	key         string
	deptID      string
	priority    int
	maxOutbound int
	paused      bool
	deficit     int
	express     []dialItem
	normal      []dialItem
	inFlight    int
	originated  int64
	failed      int64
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

// DialPool executes bounded concurrent outbound dialing with multi-queue weighted DRR,
// high-priority express lane, per-dept concurrency caps, pause/resume controls,
// token-bucket backoff, opt-out interception, disk-low deferral, and batch-abort cancellation.
type DialPool struct {
	cfg   DialPoolConfig
	hooks DialHooks

	mu           sync.Mutex
	queues       map[string]*dialQueue
	ring         []string
	rrCursor     int
	deptInFlight map[string]int
	queuedTotal  int
	nextSeq      uint64
	started      bool
	draining     bool
	closed       bool
	pending      int64
	runCtx       context.Context
	runCancel    context.CancelFunc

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
		cfg:          cfg,
		hooks:        hooks,
		queues:       make(map[string]*dialQueue),
		deptInFlight: make(map[string]int),
		notify:       make(chan struct{}, 1),
		space:        make(chan struct{}, 1),
		empty:        make(chan struct{}, 1),
		drainCh:      make(chan struct{}),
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
	hasReady := p.hasDispatchableLocked()
	p.mu.Unlock()

	for i := 0; i < p.cfg.Workers; i++ {
		p.wg.Add(1)
		go p.worker(runCtx)
	}
	if hasReady {
		p.signalNotify()
	}
}

// Submit enqueues a dial task, waiting for queue capacity or ctx cancellation.
func (p *DialPool) Submit(ctx context.Context, task DialTask) error {
	if ctx == nil {
		ctx = context.Background()
	}
	cloned := cloneDialTask(task)
	tenantID := normalizeTenantID(cloned.TenantID)
	qkey := resolveQueueKey(cloned)
	skey := scopedQueueKey(tenantID, qkey)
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
		if p.queuedTotal < p.cfg.QueueCap {
			p.nextSeq++
			it := dialItem{
				task:     cloned,
				tenantID: tenantID,
				qkey:     qkey,
				skey:     skey,
				seq:      p.nextSeq,
			}
			p.enqueueLocked(it)
			p.pending++
			p.submitted.Add(1)
			p.inFlight.Add(1)
			ready := p.hasDispatchableLocked()
			p.mu.Unlock()
			if ready {
				p.signalNotify()
			}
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

// PauseTenantQueue pauses dispatch for queueKey within tenantID while retaining all queued tasks with zero drops.
func (p *DialPool) PauseTenantQueue(tenantID, queueKey string) {
	qkey := strings.TrimSpace(queueKey)
	if qkey == "" {
		return
	}
	p.mu.Lock()
	q := p.ensureQueueLocked(tenantID, qkey)
	q.paused = true
	p.mu.Unlock()
}

// ResumeTenantQueue resumes dispatch for queueKey within tenantID and wakes workers immediately if tasks are ready.
func (p *DialPool) ResumeTenantQueue(tenantID, queueKey string) {
	qkey := strings.TrimSpace(queueKey)
	if qkey == "" {
		return
	}
	skey := scopedQueueKey(tenantID, qkey)
	p.mu.Lock()
	q, ok := p.queues[skey]
	if !ok {
		p.mu.Unlock()
		return
	}
	wasPaused := q.paused
	q.paused = false
	ready := wasPaused && p.hasDispatchableLocked()
	p.mu.Unlock()
	if ready {
		p.signalNotify()
	}
}

// PauseQueue pauses dispatch for queueKey in the default "local" tenant while retaining all queued tasks with zero drops.
func (p *DialPool) PauseQueue(queueKey string) {
	p.PauseTenantQueue(defaultTenantID, queueKey)
}

// ResumeQueue resumes dispatch for queueKey in the default "local" tenant and wakes workers immediately if tasks are ready.
func (p *DialPool) ResumeQueue(queueKey string) {
	p.ResumeTenantQueue(defaultTenantID, queueKey)
}

func queueStatFromQueue(q *dialQueue) QueueStat {
	return QueueStat{
		TenantID:   q.tenantID,
		QueueKey:   q.key,
		DeptID:     q.deptID,
		Paused:     q.paused,
		Priority:   q.priority,
		Queued:     len(q.express) + len(q.normal),
		InFlight:   q.inFlight,
		Originated: q.originated,
		Failed:     q.failed,
	}
}

// TenantQueueSnapshots returns a deterministic sorted point-in-time snapshot of queues belonging to tenantID.
func (p *DialPool) TenantQueueSnapshots(tenantID string) []QueueStat {
	tid := normalizeTenantID(tenantID)
	p.mu.Lock()
	out := make([]QueueStat, 0, len(p.queues))
	for _, q := range p.queues {
		if q.tenantID != tid {
			continue
		}
		out = append(out, queueStatFromQueue(q))
	}
	p.mu.Unlock()
	sort.Slice(out, func(i, j int) bool {
		return out[i].QueueKey < out[j].QueueKey
	})
	return out
}

// QueueSnapshots returns a deterministic sorted point-in-time snapshot of all known queues.
func (p *DialPool) QueueSnapshots() []QueueStat {
	p.mu.Lock()
	out := make([]QueueStat, 0, len(p.queues))
	for _, q := range p.queues {
		out = append(out, queueStatFromQueue(q))
	}
	p.mu.Unlock()
	sort.Slice(out, func(i, j int) bool {
		if out[i].TenantID != out[j].TenantID {
			return out[i].TenantID < out[j].TenantID
		}
		return out[i].QueueKey < out[j].QueueKey
	})
	return out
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
		if it, ok := p.popNextLocked(); ok {
			more := p.hasDispatchableLocked()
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

func normalizeTenantID(tenantID string) string {
	if t := strings.TrimSpace(tenantID); t != "" {
		return t
	}
	return defaultTenantID
}

func scopedQueueKey(tenantID, queueKey string) string {
	tid := normalizeTenantID(tenantID)
	qk := strings.TrimSpace(queueKey)
	return strconv.Itoa(len(tid)) + ":" + tid + "|" + qk
}

func scopedDeptKey(tenantID, deptID string) string {
	tid := normalizeTenantID(tenantID)
	did := strings.TrimSpace(deptID)
	return strconv.Itoa(len(tid)) + ":" + tid + "|" + did
}

func (p *DialPool) ensureQueueLocked(tenantID, qkey string) *dialQueue {
	tid := normalizeTenantID(tenantID)
	skey := scopedQueueKey(tid, qkey)
	if q, ok := p.queues[skey]; ok {
		return q
	}
	q := &dialQueue{
		skey:     skey,
		tenantID: tid,
		key:      qkey,
	}
	p.queues[skey] = q
	p.ring = append(p.ring, skey)
	return q
}

func (p *DialPool) enqueueLocked(it dialItem) {
	q := p.ensureQueueLocked(it.tenantID, it.qkey)
	if d := strings.TrimSpace(it.task.DeptID); d != "" {
		q.deptID = d
	}
	if it.task.Priority > 0 {
		q.priority = it.task.Priority
	}
	if it.task.DeptMaxOutbound > 0 {
		q.maxOutbound = it.task.DeptMaxOutbound
	}
	if it.task.Priority >= expressPriorityThreshold {
		q.express = insertExpress(q.express, it)
	} else {
		q.normal = append(q.normal, it)
	}
	p.queuedTotal++
}

func (p *DialPool) canDispatchLocked(q *dialQueue, task DialTask) bool {
	lim := task.DeptMaxOutbound
	if lim <= 0 {
		lim = q.maxOutbound
	}
	if lim <= 0 {
		return true
	}
	if d := strings.TrimSpace(task.DeptID); d != "" {
		return p.deptInFlight[scopedDeptKey(q.tenantID, d)] < lim
	}
	return q.inFlight < lim
}

func (p *DialPool) hasDispatchableLocked() bool {
	for _, q := range p.queues {
		if q.paused {
			continue
		}
		if len(q.express) > 0 && p.canDispatchLocked(q, q.express[0].task) {
			return true
		}
		if len(q.normal) > 0 && p.canDispatchLocked(q, q.normal[0].task) {
			return true
		}
	}
	return false
}

func (p *DialPool) markActiveLocked(q *dialQueue, it dialItem) {
	q.inFlight++
	if d := strings.TrimSpace(it.task.DeptID); d != "" {
		p.deptInFlight[scopedDeptKey(it.tenantID, d)]++
	}
	p.queuedTotal--
}

func (p *DialPool) popNextLocked() (dialItem, bool) {
	if it, ok := p.popExpressLocked(); ok {
		return it, true
	}
	return p.popNormalLocked()
}

func (p *DialPool) popExpressLocked() (dialItem, bool) {
	var bestQ *dialQueue
	for _, qkey := range p.ring {
		q := p.queues[qkey]
		if q == nil || q.paused || len(q.express) == 0 {
			continue
		}
		head := q.express[0]
		if !p.canDispatchLocked(q, head.task) {
			continue
		}
		if bestQ == nil ||
			head.task.Priority > bestQ.express[0].task.Priority ||
			(head.task.Priority == bestQ.express[0].task.Priority && head.seq < bestQ.express[0].seq) {
			bestQ = q
		}
	}
	if bestQ == nil {
		return dialItem{}, false
	}
	it := bestQ.express[0]
	bestQ.express[0] = dialItem{}
	bestQ.express = bestQ.express[1:]
	if len(bestQ.express) == 0 {
		bestQ.express = nil
	}
	p.markActiveLocked(bestQ, it)
	return it, true
}

func (p *DialPool) popNormalLocked() (dialItem, bool) {
	n := len(p.ring)
	if n == 0 {
		return dialItem{}, false
	}
	if p.rrCursor >= n {
		p.rrCursor = 0
	}

	eligible := false
	for _, qkey := range p.ring {
		q := p.queues[qkey]
		if q == nil {
			continue
		}
		if len(q.normal) == 0 {
			q.deficit = 0
			continue
		}
		if !q.paused && p.canDispatchLocked(q, q.normal[0].task) {
			eligible = true
		}
	}
	if !eligible {
		return dialItem{}, false
	}

	// Continue current queue's burst if it still has enough deficit from its quantum.
	if cur := p.queues[p.ring[p.rrCursor]]; cur != nil &&
		!cur.paused && len(cur.normal) > 0 &&
		cur.deficit >= drrCost &&
		p.canDispatchLocked(cur, cur.normal[0].task) {
		it := popNormalHead(cur)
		cur.deficit -= drrCost
		if cur.deficit < drrCost || len(cur.normal) == 0 {
			p.rrCursor = (p.rrCursor + 1) % n
		}
		p.markActiveLocked(cur, it)
		return it, true
	}

	// Deficit Round-Robin: at most drrCost full passes guarantees any eligible queue (quantum >= 1) pops.
	maxSteps := n * drrCost
	for step := 0; step < maxSteps; step++ {
		q := p.queues[p.ring[p.rrCursor]]
		if q != nil && !q.paused && len(q.normal) > 0 && p.canDispatchLocked(q, q.normal[0].task) {
			q.deficit += queueQuantum(q.priority)
			if q.deficit >= drrCost {
				it := popNormalHead(q)
				q.deficit -= drrCost
				if q.deficit < drrCost || len(q.normal) == 0 {
					p.rrCursor = (p.rrCursor + 1) % n
				}
				p.markActiveLocked(q, it)
				return it, true
			}
		} else if q != nil && len(q.normal) == 0 {
			q.deficit = 0
		}
		p.rrCursor = (p.rrCursor + 1) % n
	}
	return dialItem{}, false
}

func popNormalHead(q *dialQueue) dialItem {
	it := q.normal[0]
	q.normal[0] = dialItem{}
	q.normal = q.normal[1:]
	if len(q.normal) == 0 {
		q.normal = nil
	}
	return it
}

func queueQuantum(priority int) int {
	if priority <= 0 {
		return defaultQueuePriority
	}
	if priority >= expressPriorityThreshold {
		return expressPriorityThreshold - 1
	}
	return priority
}

func insertExpress(items []dialItem, it dialItem) []dialItem {
	idx := len(items)
	for i, existing := range items {
		if it.task.Priority > existing.task.Priority ||
			(it.task.Priority == existing.task.Priority && it.seq < existing.seq) {
			idx = i
			break
		}
	}
	items = append(items, dialItem{})
	copy(items[idx+1:], items[idx:])
	items[idx] = it
	return items
}

func resolveQueueKey(task DialTask) string {
	if k := strings.TrimSpace(task.QueueKey); k != "" {
		return k
	}
	if d := strings.TrimSpace(task.DeptID); d != "" {
		return "dept:" + d
	}
	if b := strings.TrimSpace(task.BatchID); b != "" {
		return "batch:" + b
	}
	return "default"
}

func (p *DialPool) process(ctx context.Context, it dialItem) {
	if ctx.Err() != nil {
		p.abortActive(it)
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
			p.settle(ctx, it, DialStatusCanceled, "batch_aborted")
			return
		}
		if err != nil {
			if ctx.Err() != nil {
				p.abortActive(it)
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
			p.settle(ctx, it, DialStatusCanceled, "opt_out")
			return
		}
		if err != nil {
			if ctx.Err() != nil {
				p.abortActive(it)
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
				p.abortActive(it)
				return
			}
			p.settle(ctx, it, DialStatusFailed, err.Error())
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
			p.settle(ctx, it, DialStatusFailed, reason)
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
					p.settle(ctx, it, DialStatusUnanswered, err.Error()+"; release: "+relErr.Error())
					return
				}
			}
			p.settle(ctx, it, DialStatusUnanswered, err.Error())
			return
		}
	}

	p.settle(ctx, it, DialStatusOriginated, "")
}

func (p *DialPool) deferItem(ctx context.Context, it dialItem, retryAfter time.Duration, reason string) {
	it.deferrals++
	if p.cfg.MaxDeferrals > 0 && it.deferrals > p.cfg.MaxDeferrals {
		p.settle(ctx, it, DialStatusFailed, reason)
		return
	}
	p.releaseActive(it)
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
	p.enqueueLocked(it)
	ready := p.hasDispatchableLocked()
	p.mu.Unlock()
	if ready {
		p.signalNotify()
	}
}

func (p *DialPool) settle(ctx context.Context, it dialItem, status DialStatus, reason string) {
	switch status {
	case DialStatusOriginated:
		p.originated.Add(1)
	case DialStatusCanceled:
		p.canceled.Add(1)
	case DialStatusFailed, DialStatusUnanswered:
		p.failed.Add(1)
	}
	p.settleQueue(it, status)
	if p.hooks.OnSettled != nil {
		p.hooks.OnSettled(ctx, it.task, status, reason)
	}
	p.finishTask()
}

func (p *DialPool) abortActive(it dialItem) {
	p.releaseActive(it)
	p.finishTask()
}

func (p *DialPool) releaseActive(it dialItem) {
	p.mu.Lock()
	p.releaseActiveLocked(it)
	ready := p.hasDispatchableLocked()
	p.mu.Unlock()
	if ready {
		p.signalNotify()
	}
}

func (p *DialPool) settleQueue(it dialItem, status DialStatus) {
	p.mu.Lock()
	p.releaseActiveLocked(it)
	if q := p.queues[it.skey]; q != nil {
		switch status {
		case DialStatusOriginated:
			q.originated++
		case DialStatusFailed, DialStatusUnanswered:
			q.failed++
		}
	}
	ready := p.hasDispatchableLocked()
	p.mu.Unlock()
	if ready {
		p.signalNotify()
	}
}

func (p *DialPool) releaseActiveLocked(it dialItem) {
	if q := p.queues[it.skey]; q != nil && q.inFlight > 0 {
		q.inFlight--
	}
	if d := strings.TrimSpace(it.task.DeptID); d != "" {
		dkey := scopedDeptKey(it.tenantID, d)
		if p.deptInFlight[dkey] > 1 {
			p.deptInFlight[dkey]--
		} else {
			delete(p.deptInFlight, dkey)
		}
	}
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
