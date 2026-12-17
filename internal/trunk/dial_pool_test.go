package trunk

import (
	"context"
	"errors"
	"fmt"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

type burstLimiter struct {
	mu          sync.Mutex
	maxLines    int
	cpsLimit    int
	active      map[string]struct{}
	peakActive  int
	recent1s    []time.Time
	peakCPS     int
}

func newBurstLimiter(cpsLimit, maxLines int) *burstLimiter {
	return &burstLimiter{
		maxLines: maxLines,
		cpsLimit: cpsLimit,
		active:   make(map[string]struct{}),
	}
}

func (l *burstLimiter) reserve(callID string, now time.Time) Decision {
	l.mu.Lock()
	defer l.mu.Unlock()

	if len(l.active) >= l.maxLines {
		return Decision{Allowed: false, Code: DenyMaxLines, RetryAfter: 150 * time.Millisecond}
	}

	cutoff := now.Add(-time.Second)
	kept := l.recent1s[:0]
	for _, ts := range l.recent1s {
		if ts.After(cutoff) {
			kept = append(kept, ts)
		}
	}
	l.recent1s = kept

	if len(l.recent1s) >= l.cpsLimit {
		retry := l.recent1s[0].Add(time.Second).Sub(now)
		if retry < 120*time.Millisecond {
			retry = 120 * time.Millisecond
		}
		return Decision{Allowed: false, Code: DenyTrunkCPS, RetryAfter: retry}
	}

	l.active[callID] = struct{}{}
	if len(l.active) > l.peakActive {
		l.peakActive = len(l.active)
	}
	l.recent1s = append(l.recent1s, now)
	if len(l.recent1s) > l.peakCPS {
		l.peakCPS = len(l.recent1s)
	}
	return Decision{Allowed: true, Code: DenyNone}
}

func (l *burstLimiter) release(callID string) {
	l.mu.Lock()
	delete(l.active, callID)
	l.mu.Unlock()
}

func TestDialPoolBurstZeroDrop(t *testing.T) {
	const (
		totalTasks = 20
		cpsLimit   = 5
		maxLines   = 4
	)

	lim := newBurstLimiter(cpsLimit, maxLines)
	var mu sync.Mutex
	originated := make(map[string]bool, totalTasks)
	var lineTimers sync.WaitGroup

	pool := NewDialPool(DialPoolConfig{
		Workers:     6,
		QueueCap:    32,
		BaseBackoff: 120 * time.Millisecond,
		MaxBackoff:  350 * time.Millisecond,
	}, DialHooks{
		Reserve: func(_ context.Context, task DialTask) (Decision, error) {
			return lim.reserve(task.CallID, time.Now()), nil
		},
		Release: func(_ context.Context, _, callID string) error {
			lim.release(callID)
			return nil
		},
		Originate: func(_ context.Context, task DialTask) error {
			mu.Lock()
			originated[task.CallID] = true
			mu.Unlock()
			// Simulate brief call occupancy before hangup releases the trunk line.
			lineTimers.Add(1)
			go func(cid string) {
				defer lineTimers.Done()
				tm := time.NewTimer(180 * time.Millisecond)
				defer tm.Stop()
				<-tm.C
				lim.release(cid)
			}(task.CallID)
			return nil
		},
	})

	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	pool.Start(ctx)

	for i := 0; i < totalTasks; i++ {
		err := pool.Submit(ctx, DialTask{
			TenantID: "t-burst",
			BatchID:  "b-burst",
			CallID:   fmt.Sprintf("call-%02d", i),
			RouteID:  "r-1",
			TrunkID:  "trk-1",
			EntryID:  fmt.Sprintf("ent-%02d", i),
			Phone:    fmt.Sprintf("1380000%04d", i),
			Name:     fmt.Sprintf("Customer-%02d", i),
			Variables: map[string]string{
				"seq": fmt.Sprintf("%d", i),
			},
		})
		if err != nil {
			t.Fatalf("Submit(%d) failed: %v", i, err)
		}
	}

	if err := pool.Drain(ctx); err != nil {
		t.Fatalf("Drain failed: %v", err)
	}
	lineTimers.Wait()

	stats := pool.Stats()
	if stats.Submitted != totalTasks {
		t.Fatalf("Submitted = %d, want %d", stats.Submitted, totalTasks)
	}
	if stats.Originated != totalTasks {
		t.Fatalf("Originated = %d, want %d (stats=%+v)", stats.Originated, totalTasks, stats)
	}
	if stats.Failed != 0 || stats.Canceled != 0 || stats.InFlight != 0 {
		t.Fatalf("unexpected non-zero failure/cancel/inflight stats: %+v", stats)
	}
	if stats.Deferred == 0 {
		t.Fatalf("expected burst throttling deferrals > 0, got 0")
	}

	mu.Lock()
	gotCount := len(originated)
	mu.Unlock()
	if gotCount != totalTasks {
		t.Fatalf("unique originated calls = %d, want %d", gotCount, totalTasks)
	}

	lim.mu.Lock()
	peakLines := lim.peakActive
	peakCPS := lim.peakCPS
	lim.mu.Unlock()
	if peakLines > maxLines {
		t.Fatalf("peak active lines = %d, exceeds MaxLines=%d", peakLines, maxLines)
	}
	if peakCPS > cpsLimit {
		t.Fatalf("peak 1s CPS = %d, exceeds CPSLimit=%d", peakCPS, cpsLimit)
	}
}

func TestDialPoolOptOutSkip(t *testing.T) {
	optOutPhones := map[string]bool{
		"13900000001": true,
		"13900000002": true,
		"13900000003": true,
		"13900000004": true,
		"13900000005": true,
	}

	var mu sync.Mutex
	dialedPhones := make(map[string]int)
	canceledReasons := make(map[string]string)

	pool := NewDialPool(DialPoolConfig{
		Workers:  4,
		QueueCap: 16,
	}, DialHooks{
		IsOptOut: func(_ context.Context, _, _, phone string) (bool, error) {
			return optOutPhones[phone], nil
		},
		Reserve: func(_ context.Context, _ DialTask) (Decision, error) {
			return Decision{Allowed: true}, nil
		},
		Originate: func(_ context.Context, task DialTask) error {
			mu.Lock()
			dialedPhones[task.Phone]++
			mu.Unlock()
			return nil
		},
		OnSettled: func(_ context.Context, task DialTask, status DialStatus, reason string) {
			if status == DialStatusCanceled {
				mu.Lock()
				canceledReasons[task.Phone] = reason
				mu.Unlock()
			}
		},
	})

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	pool.Start(ctx)

	for i := 1; i <= 5; i++ {
		if err := pool.Submit(ctx, DialTask{
			TenantID: "t-opt",
			BatchID:  "b-opt",
			CallID:   fmt.Sprintf("call-opt-%d", i),
			EntryID:  fmt.Sprintf("ent-opt-%d", i),
			Phone:    fmt.Sprintf("1390000000%d", i),
		}); err != nil {
			t.Fatalf("Submit opt-out %d: %v", i, err)
		}
	}
	for i := 1; i <= 5; i++ {
		if err := pool.Submit(ctx, DialTask{
			TenantID: "t-opt",
			BatchID:  "b-opt",
			CallID:   fmt.Sprintf("call-ok-%d", i),
			EntryID:  fmt.Sprintf("ent-ok-%d", i),
			Phone:    fmt.Sprintf("1380000000%d", i),
		}); err != nil {
			t.Fatalf("Submit normal %d: %v", i, err)
		}
	}

	if err := pool.Drain(ctx); err != nil {
		t.Fatalf("Drain failed: %v", err)
	}

	stats := pool.Stats()
	if stats.Originated != 5 || stats.Canceled != 5 || stats.Failed != 0 || stats.InFlight != 0 {
		t.Fatalf("unexpected stats: %+v", stats)
	}

	mu.Lock()
	defer mu.Unlock()
	for phone := range optOutPhones {
		if dialedPhones[phone] != 0 {
			t.Fatalf("opt-out phone %s was dialed %d times, want 0", phone, dialedPhones[phone])
		}
		if canceledReasons[phone] != "opt_out" {
			t.Fatalf("opt-out phone %s cancel reason = %q, want opt_out", phone, canceledReasons[phone])
		}
	}
	if len(dialedPhones) != 5 {
		t.Fatalf("dialed normal phone count = %d, want 5", len(dialedPhones))
	}
}

func TestDialPoolBatchAbort(t *testing.T) {
	const totalTasks = 16

	var aborted atomic.Bool
	var dialedBeforeAbort atomic.Int64
	var dialedAfterAbort atomic.Int64
	var canceledBatch atomic.Int64

	lim := newBurstLimiter(2, 2)

	pool := NewDialPool(DialPoolConfig{
		Workers:     4,
		QueueCap:    32,
		BaseBackoff: 120 * time.Millisecond,
		MaxBackoff:  250 * time.Millisecond,
	}, DialHooks{
		IsBatchAborted: func(_ context.Context, _, _ string) (bool, error) {
			return aborted.Load(), nil
		},
		Reserve: func(_ context.Context, task DialTask) (Decision, error) {
			return lim.reserve(task.CallID, time.Now()), nil
		},
		Originate: func(_ context.Context, _ DialTask) error {
			if aborted.Load() {
				dialedAfterAbort.Add(1)
				return nil
			}
			n := dialedBeforeAbort.Add(1)
			if n >= 2 {
				aborted.Store(true)
			}
			return nil
		},
		OnSettled: func(_ context.Context, _ DialTask, status DialStatus, reason string) {
			if status == DialStatusCanceled && reason == "batch_aborted" {
				canceledBatch.Add(1)
			}
		},
	})

	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	pool.Start(ctx)

	for i := 0; i < totalTasks; i++ {
		if err := pool.Submit(ctx, DialTask{
			TenantID: "t-abort",
			BatchID:  "b-abort",
			CallID:   fmt.Sprintf("call-ab-%02d", i),
			TrunkID:  "trk-ab",
			Phone:    fmt.Sprintf("1370000%04d", i),
		}); err != nil {
			t.Fatalf("Submit(%d) failed: %v", i, err)
		}
	}

	if err := pool.Drain(ctx); err != nil {
		t.Fatalf("Drain failed: %v", err)
	}

	stats := pool.Stats()
	if stats.Submitted != totalTasks || stats.InFlight != 0 {
		t.Fatalf("unexpected stats: %+v", stats)
	}
	if dialedAfterAbort.Load() != 0 {
		t.Fatalf("expected 0 originate calls after batch abort, got %d", dialedAfterAbort.Load())
	}
	if canceledBatch.Load() != totalTasks-stats.Originated {
		t.Fatalf("canceledBatch = %d, want %d (originated=%d)", canceledBatch.Load(), totalTasks-stats.Originated, stats.Originated)
	}
	if canceledBatch.Load() == 0 {
		t.Fatalf("expected remaining queued tasks to be canceled, got 0")
	}
}

func TestDialPoolQuietHoursAndOriginateFail(t *testing.T) {
	type settledRec struct {
		status DialStatus
		reason string
	}
	var mu sync.Mutex
	settled := make(map[string]settledRec)
	released := make(map[string]string)
	originateCalls := make(map[string]int)

	pool := NewDialPool(DialPoolConfig{
		Workers:  2,
		QueueCap: 8,
	}, DialHooks{
		Reserve: func(_ context.Context, task DialTask) (Decision, error) {
			switch task.CallID {
			case "call-curfew":
				return Decision{Allowed: false, Code: DenyCurfewWindow, RetryAfter: 2 * time.Hour}, nil
			case "call-24h":
				return Decision{Allowed: false, Code: DenyNumber24hCap, AttemptsLast24: 2}, nil
			default:
				return Decision{Allowed: true, Code: DenyNone}, nil
			}
		},
		Release: func(_ context.Context, trunkID, callID string) error {
			mu.Lock()
			released[callID] = trunkID
			mu.Unlock()
			return nil
		},
		Originate: func(_ context.Context, task DialTask) error {
			mu.Lock()
			originateCalls[task.CallID]++
			mu.Unlock()
			if task.CallID == "call-unanswered" {
				return errors.New("USER_BUSY")
			}
			return nil
		},
		OnSettled: func(_ context.Context, task DialTask, status DialStatus, reason string) {
			mu.Lock()
			settled[task.CallID] = settledRec{status: status, reason: reason}
			mu.Unlock()
		},
	})

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	pool.Start(ctx)

	tasks := []DialTask{
		{TenantID: "t1", CallID: "call-curfew", TrunkID: "trk-1", Phone: "13600000001"},
		{TenantID: "t1", CallID: "call-24h", TrunkID: "trk-1", Phone: "13600000002"},
		{TenantID: "t1", CallID: "call-unanswered", TrunkID: "trk-9", Phone: "13600000003"},
	}
	for _, tk := range tasks {
		if err := pool.Submit(ctx, tk); err != nil {
			t.Fatalf("Submit(%s): %v", tk.CallID, err)
		}
	}

	if err := pool.Drain(ctx); err != nil {
		t.Fatalf("Drain: %v", err)
	}

	mu.Lock()
	defer mu.Unlock()

	if got := settled["call-curfew"]; got.status != DialStatusFailed || got.reason != string(DenyCurfewWindow) {
		t.Fatalf("call-curfew settled = %+v, want failed/%s", got, DenyCurfewWindow)
	}
	if originateCalls["call-curfew"] != 0 {
		t.Fatalf("call-curfew should not originate")
	}
	if got := settled["call-24h"]; got.status != DialStatusFailed || got.reason != string(DenyNumber24hCap) {
		t.Fatalf("call-24h settled = %+v, want failed/%s", got, DenyNumber24hCap)
	}
	if got := settled["call-unanswered"]; got.status != DialStatusUnanswered || got.reason != "USER_BUSY" {
		t.Fatalf("call-unanswered settled = %+v, want unanswered/USER_BUSY", got)
	}
	if released["call-unanswered"] != "trk-9" {
		t.Fatalf("call-unanswered Release trunkID = %q, want trk-9", released["call-unanswered"])
	}
	if _, ok := released["call-curfew"]; ok {
		t.Fatalf("call-curfew should not call Release")
	}

	stats := pool.Stats()
	if stats.Failed != 3 || stats.Originated != 0 || stats.InFlight != 0 {
		t.Fatalf("unexpected stats: %+v", stats)
	}
}

func TestDialPoolDiskLowAndSubmitAfterDrain(t *testing.T) {
	var settledStatus DialStatus
	var settledReason string
	var mu sync.Mutex

	pool := NewDialPool(DialPoolConfig{
		Workers:      1,
		QueueCap:     4,
		BaseBackoff:  10 * time.Millisecond,
		MaxBackoff:   20 * time.Millisecond,
		MaxDeferrals: 2,
	}, DialHooks{
		IsDiskLow: func() bool {
			return true
		},
		OnSettled: func(_ context.Context, _ DialTask, status DialStatus, reason string) {
			mu.Lock()
			settledStatus = status
			settledReason = reason
			mu.Unlock()
		},
	})

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	pool.Start(ctx)

	if err := pool.Submit(ctx, DialTask{TenantID: "t1", CallID: "call-disk", Phone: "13500000001"}); err != nil {
		t.Fatalf("Submit: %v", err)
	}
	if err := pool.Drain(ctx); err != nil {
		t.Fatalf("Drain: %v", err)
	}

	mu.Lock()
	st, rsn := settledStatus, settledReason
	mu.Unlock()
	if st != DialStatusFailed || rsn != "disk_low" {
		t.Fatalf("disk_low settled = (%s, %q), want (failed, disk_low)", st, rsn)
	}
	if stats := pool.Stats(); stats.Deferred != 2 || stats.Failed != 1 || stats.InFlight != 0 {
		t.Fatalf("unexpected disk_low stats: %+v", stats)
	}

	if err := pool.Submit(ctx, DialTask{CallID: "after-drain"}); !errors.Is(err, ErrDialPoolClosed) {
		t.Fatalf("Submit after Drain err = %v, want ErrDialPoolClosed", err)
	}
}

func TestDialPoolMultiQueuePriorityAndDRR(t *testing.T) {
	const (
		countA = 100
		countB = 10
		countC = 3
		total  = countA + countB + countC
	)

	var mu sync.Mutex
	order := make([]string, 0, total)
	queues := make([]string, 0, total)

	pool := NewDialPool(DialPoolConfig{
		Workers:  1,
		QueueCap: 256,
	}, DialHooks{
		Reserve: func(_ context.Context, _ DialTask) (Decision, error) {
			return Decision{Allowed: true, Code: DenyNone}, nil
		},
		Originate: func(_ context.Context, task DialTask) error {
			mu.Lock()
			order = append(order, task.CallID)
			queues = append(queues, task.QueueKey)
			mu.Unlock()
			return nil
		},
	})

	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()

	// Submit 100 to qA (priority 10), then 10 to qB (priority 10), then 3 to qC (priority 90)
	// before starting workers so all 113 tasks compete from the first pop.
	for i := 0; i < countA; i++ {
		if err := pool.Submit(ctx, DialTask{
			TenantID: "t-mq",
			DeptID:   "dept-a",
			QueueKey: "qA",
			Priority: 10,
			CallID:   fmt.Sprintf("a-%03d", i),
			Phone:    fmt.Sprintf("1310000%04d", i),
		}); err != nil {
			t.Fatalf("Submit qA[%d]: %v", i, err)
		}
	}
	for i := 0; i < countB; i++ {
		if err := pool.Submit(ctx, DialTask{
			TenantID: "t-mq",
			DeptID:   "dept-b",
			QueueKey: "qB",
			Priority: 10,
			CallID:   fmt.Sprintf("b-%02d", i),
			Phone:    fmt.Sprintf("1320000%04d", i),
		}); err != nil {
			t.Fatalf("Submit qB[%d]: %v", i, err)
		}
	}
	for i := 0; i < countC; i++ {
		if err := pool.Submit(ctx, DialTask{
			TenantID: "t-mq",
			DeptID:   "dept-c",
			QueueKey: "qC",
			Priority: 90,
			CallID:   fmt.Sprintf("c-%02d", i),
			Phone:    fmt.Sprintf("1330000%04d", i),
		}); err != nil {
			t.Fatalf("Submit qC[%d]: %v", i, err)
		}
	}

	pool.Start(ctx)
	if err := pool.Drain(ctx); err != nil {
		t.Fatalf("Drain: %v", err)
	}

	mu.Lock()
	defer mu.Unlock()
	if len(order) != total {
		t.Fatalf("originated len = %d, want %d", len(order), total)
	}

	// Queue C (priority 90) must dial strictly first in FIFO order.
	for i := 0; i < countC; i++ {
		wantID := fmt.Sprintf("c-%02d", i)
		if order[i] != wantID || queues[i] != "qC" {
			t.Fatalf("order[%d] = (%s, %s), want (%s, qC)", i, order[i], queues[i], wantID)
		}
	}

	// Queue A and Queue B (both priority 10) must interleave fairly: all 10 of qB
	// must complete within the first 20 normal dispatches (indices 3..22).
	seenA, seenB := 0, 0
	for i := countC; i < countC+countB*2; i++ {
		switch queues[i] {
		case "qA":
			seenA++
		case "qB":
			seenB++
		default:
			t.Fatalf("unexpected queue %q at index %d", queues[i], i)
		}
	}
	if seenA != countB || seenB != countB {
		t.Fatalf("first %d normal dispatches had qA=%d qB=%d, want %d/%d fair interleaving",
			countB*2, seenA, seenB, countB, countB)
	}

	stats := pool.Stats()
	if stats.Originated != total || stats.Failed != 0 || stats.InFlight != 0 {
		t.Fatalf("unexpected stats: %+v", stats)
	}
}

func TestDialPoolPauseResumeZeroDrop(t *testing.T) {
	const (
		countA = 12
		countB = 6
		countC = 3
	)

	var (
		mu         sync.Mutex
		origByQ    = make(map[string]int)
		bcDoneOnce sync.Once
		bcDone     = make(chan struct{})
	)

	pool := NewDialPool(DialPoolConfig{
		Workers:  4,
		QueueCap: 64,
	}, DialHooks{
		Reserve: func(_ context.Context, _ DialTask) (Decision, error) {
			return Decision{Allowed: true, Code: DenyNone}, nil
		},
		Originate: func(_ context.Context, task DialTask) error {
			mu.Lock()
			origByQ[task.QueueKey]++
			bcTotal := origByQ["qB"] + origByQ["qC"]
			mu.Unlock()
			if bcTotal == countB+countC {
				bcDoneOnce.Do(func() { close(bcDone) })
			}
			return nil
		},
	})

	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()

	// Pause qA before starting workers; qB and qC must dial while qA retains all items.
	pool.PauseQueue("qA")
	pool.Start(ctx)

	for i := 0; i < countA; i++ {
		if err := pool.Submit(ctx, DialTask{
			TenantID: "local",
			DeptID:   "dept-a",
			QueueKey: "qA",
			Priority: 10,
			CallID:   fmt.Sprintf("pa-%02d", i),
			Phone:    fmt.Sprintf("1340000%04d", i),
		}); err != nil {
			t.Fatalf("Submit qA[%d]: %v", i, err)
		}
	}
	for i := 0; i < countB; i++ {
		if err := pool.Submit(ctx, DialTask{
			TenantID: "local",
			DeptID:   "dept-b",
			QueueKey: "qB",
			Priority: 10,
			CallID:   fmt.Sprintf("pb-%02d", i),
			Phone:    fmt.Sprintf("1350000%04d", i),
		}); err != nil {
			t.Fatalf("Submit qB[%d]: %v", i, err)
		}
	}
	for i := 0; i < countC; i++ {
		if err := pool.Submit(ctx, DialTask{
			TenantID: "local",
			DeptID:   "dept-c",
			QueueKey: "qC",
			Priority: 90,
			CallID:   fmt.Sprintf("pc-%02d", i),
			Phone:    fmt.Sprintf("1360000%04d", i),
		}); err != nil {
			t.Fatalf("Submit qC[%d]: %v", i, err)
		}
	}

	select {
	case <-bcDone:
	case <-ctx.Done():
		t.Fatalf("timed out waiting for qB and qC to finish while qA is paused")
	}

	// Verify qA did not dial while paused and retains all queued items.
	mu.Lock()
	gotAWhilePaused := origByQ["qA"]
	mu.Unlock()
	if gotAWhilePaused != 0 {
		t.Fatalf("qA originated %d calls while paused, want 0", gotAWhilePaused)
	}

	snaps := pool.QueueSnapshots()
	snapMap := make(map[string]QueueStat, len(snaps))
	for _, s := range snaps {
		snapMap[s.QueueKey] = s
	}
	if qa := snapMap["qA"]; !qa.Paused || qa.Queued != countA || qa.InFlight != 0 || qa.Originated != 0 {
		t.Fatalf("paused qA snapshot = %+v, want paused=true queued=%d in_flight=0 originated=0", qa, countA)
	}

	// Resume qA and verify all remaining items drain with zero drops.
	pool.ResumeQueue("qA")
	if err := pool.Drain(ctx); err != nil {
		t.Fatalf("Drain after resume: %v", err)
	}

	finalSnaps := pool.QueueSnapshots()
	if len(finalSnaps) != 3 {
		t.Fatalf("QueueSnapshots len = %d, want 3", len(finalSnaps))
	}
	if finalSnaps[0].QueueKey != "qA" || finalSnaps[1].QueueKey != "qB" || finalSnaps[2].QueueKey != "qC" {
		t.Fatalf("QueueSnapshots not sorted deterministically: %+v", finalSnaps)
	}
	if finalSnaps[0].Paused || finalSnaps[0].Queued != 0 || finalSnaps[0].InFlight != 0 || finalSnaps[0].Originated != countA {
		t.Fatalf("final qA snapshot = %+v, want paused=false queued=0 in_flight=0 originated=%d", finalSnaps[0], countA)
	}
	if finalSnaps[1].Originated != countB || finalSnaps[2].Originated != countC {
		t.Fatalf("final qB/qC snapshots = %+v / %+v", finalSnaps[1], finalSnaps[2])
	}
}

func TestDialPoolDeptMaxOutboundAndSnapshots(t *testing.T) {
	const (
		deptCap   = 2
		capTasks  = 6
		freeTasks = 4
	)

	var (
		mu            sync.Mutex
		activeCap     int
		peakCap       int
		capEntered    = make(chan struct{}, capTasks)
		releaseCap    = make(chan struct{})
		freeDoneOnce  sync.Once
		freeDone      = make(chan struct{})
		freeCompleted int
	)

	pool := NewDialPool(DialPoolConfig{
		Workers:  6,
		QueueCap: 32,
	}, DialHooks{
		Reserve: func(_ context.Context, _ DialTask) (Decision, error) {
			return Decision{Allowed: true, Code: DenyNone}, nil
		},
		Originate: func(_ context.Context, task DialTask) error {
			if task.DeptID == "dept-cap" {
				mu.Lock()
				activeCap++
				if activeCap > peakCap {
					peakCap = activeCap
				}
				mu.Unlock()
				capEntered <- struct{}{}
				<-releaseCap
				mu.Lock()
				activeCap--
				mu.Unlock()
				if task.CallID == "cap-fail" {
					return errors.New("NO_ANSWER")
				}
				return nil
			}
			mu.Lock()
			freeCompleted++
			done := freeCompleted == freeTasks
			mu.Unlock()
			if done {
				freeDoneOnce.Do(func() { close(freeDone) })
			}
			return nil
		},
	})

	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	pool.Start(ctx)

	for i := 0; i < capTasks; i++ {
		cid := fmt.Sprintf("cap-%02d", i)
		if i == capTasks-1 {
			cid = "cap-fail"
		}
		if err := pool.Submit(ctx, DialTask{
			TenantID:        "t-cap",
			DeptID:          "dept-cap",
			QueueKey:        "dept:dept-cap",
			Priority:        20,
			DeptMaxOutbound: deptCap,
			CallID:          cid,
			Phone:           fmt.Sprintf("1370000%04d", i),
		}); err != nil {
			t.Fatalf("Submit cap[%d]: %v", i, err)
		}
	}
	for i := 0; i < freeTasks; i++ {
		if err := pool.Submit(ctx, DialTask{
			TenantID: "t-cap",
			DeptID:   "dept-free",
			QueueKey: "dept:dept-free",
			Priority: 10,
			CallID:   fmt.Sprintf("free-%02d", i),
			Phone:    fmt.Sprintf("1380000%04d", i),
		}); err != nil {
			t.Fatalf("Submit free[%d]: %v", i, err)
		}
	}

	// Wait for dept-cap to saturate at deptCap and for dept-free to finish unblocked.
	for i := 0; i < deptCap; i++ {
		select {
		case <-capEntered:
		case <-ctx.Done():
			t.Fatalf("timed out waiting for dept-cap slot %d", i)
		}
	}
	select {
	case <-freeDone:
	case <-ctx.Done():
		t.Fatalf("timed out waiting for dept-free to finish while dept-cap is capped")
	}

	// Mid-flight snapshot must show dept-cap at in_flight==deptCap and queued==capTasks-deptCap.
	midSnaps := pool.QueueSnapshots()
	midMap := make(map[string]QueueStat, len(midSnaps))
	for _, s := range midSnaps {
		midMap[s.QueueKey] = s
	}
	if cs := midMap["dept:dept-cap"]; cs.DeptID != "dept-cap" || cs.Priority != 20 || cs.InFlight != deptCap || cs.Queued != capTasks-deptCap {
		t.Fatalf("mid-flight dept-cap snapshot = %+v, want in_flight=%d queued=%d", cs, deptCap, capTasks-deptCap)
	}

	// Release all blocked dept-cap calls and drain.
	close(releaseCap)
	if err := pool.Drain(ctx); err != nil {
		t.Fatalf("Drain: %v", err)
	}

	mu.Lock()
	gotPeak := peakCap
	mu.Unlock()
	if gotPeak > deptCap {
		t.Fatalf("dept-cap peak concurrent in-flight = %d, exceeds DeptMaxOutbound=%d", gotPeak, deptCap)
	}

	finalSnaps := pool.QueueSnapshots()
	finalMap := make(map[string]QueueStat, len(finalSnaps))
	for _, s := range finalSnaps {
		finalMap[s.QueueKey] = s
	}
	if cs := finalMap["dept:dept-cap"]; cs.Originated != capTasks-1 || cs.Failed != 1 || cs.InFlight != 0 || cs.Queued != 0 {
		t.Fatalf("final dept-cap snapshot = %+v, want originated=%d failed=1 in_flight=0 queued=0", cs, capTasks-1)
	}
	if fs := finalMap["dept:dept-free"]; fs.Originated != freeTasks || fs.Failed != 0 || fs.InFlight != 0 || fs.Queued != 0 {
		t.Fatalf("final dept-free snapshot = %+v, want originated=%d failed=0 in_flight=0 queued=0", fs, freeTasks)
	}
}

func TestDialPoolMultiTenantDefaultDeptIsolation(t *testing.T) {
	const (
		deptCap        = 2
		alphaCount     = 6
		betaWave1Count = 5
		betaWave2Count = 4
	)

	var (
		mu              sync.Mutex
		origByTenant    = make(map[string]int)
		activeByTenant  = make(map[string]int)
		peakByTenant    = make(map[string]int)
		betaWave1Done   = make(chan struct{})
		betaWave1Once   sync.Once
		holdWave2       atomic.Bool
		betaWave2Enter  = make(chan struct{}, betaWave2Count)
		alphaEnter      = make(chan struct{}, alphaCount)
		releaseWave2    = make(chan struct{})
	)

	pool := NewDialPool(DialPoolConfig{
		Workers:  6,
		QueueCap: 64,
	}, DialHooks{
		Reserve: func(_ context.Context, _ DialTask) (Decision, error) {
			return Decision{Allowed: true, Code: DenyNone}, nil
		},
		Originate: func(_ context.Context, task DialTask) error {
			mu.Lock()
			activeByTenant[task.TenantID]++
			if activeByTenant[task.TenantID] > peakByTenant[task.TenantID] {
				peakByTenant[task.TenantID] = activeByTenant[task.TenantID]
			}
			mu.Unlock()

			if holdWave2.Load() {
				if task.TenantID == "t_beta" {
					betaWave2Enter <- struct{}{}
				} else if task.TenantID == "t_alpha" {
					alphaEnter <- struct{}{}
				}
				<-releaseWave2
			}

			mu.Lock()
			activeByTenant[task.TenantID]--
			origByTenant[task.TenantID]++
			bCount := origByTenant["t_beta"]
			mu.Unlock()

			if bCount == betaWave1Count {
				betaWave1Once.Do(func() { close(betaWave1Done) })
			}
			return nil
		},
	})

	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()

	// Pause only t_alpha's default department queue before submitting tasks for both tenants.
	pool.PauseTenantQueue("t_alpha", "dept:dpt_default")
	pool.Start(ctx)

	for i := 0; i < alphaCount; i++ {
		if err := pool.Submit(ctx, DialTask{
			TenantID:        "t_alpha",
			DeptID:          "dpt_default",
			QueueKey:        "dept:dpt_default",
			Priority:        10,
			DeptMaxOutbound: deptCap,
			CallID:          fmt.Sprintf("alpha-%02d", i),
			Phone:           fmt.Sprintf("1311000%04d", i),
		}); err != nil {
			t.Fatalf("Submit t_alpha[%d]: %v", i, err)
		}
	}
	for i := 0; i < betaWave1Count; i++ {
		if err := pool.Submit(ctx, DialTask{
			TenantID:        "t_beta",
			DeptID:          "dpt_default",
			QueueKey:        "dept:dpt_default",
			Priority:        10,
			DeptMaxOutbound: deptCap,
			CallID:          fmt.Sprintf("beta-w1-%02d", i),
			Phone:           fmt.Sprintf("1321000%04d", i),
		}); err != nil {
			t.Fatalf("Submit t_beta wave1[%d]: %v", i, err)
		}
	}

	// Phase 1: t_beta must complete wave 1 completely unblocked while t_alpha remains frozen.
	select {
	case <-betaWave1Done:
	case <-ctx.Done():
		t.Fatalf("timed out waiting for t_beta wave 1 while t_alpha is paused")
	}

	// Wait briefly until t_beta in-flight settles to 0 via snapshot polling (no time.Sleep).
	for {
		betaSnaps := pool.TenantQueueSnapshots("t_beta")
		if len(betaSnaps) == 1 && betaSnaps[0].InFlight == 0 && betaSnaps[0].Originated == betaWave1Count {
			break
		}
		if ctx.Err() != nil {
			t.Fatalf("timed out waiting for t_beta snapshot to settle: %+v", betaSnaps)
		}
		tm := time.NewTimer(5 * time.Millisecond)
		select {
		case <-tm.C:
		case <-ctx.Done():
			tm.Stop()
			t.Fatalf("context canceled waiting for t_beta snapshot")
		}
		tm.Stop()
	}

	mu.Lock()
	alphaOrigWhilePaused := origByTenant["t_alpha"]
	mu.Unlock()
	if alphaOrigWhilePaused != 0 {
		t.Fatalf("t_alpha originated %d calls while paused, want 0", alphaOrigWhilePaused)
	}

	alphaSnaps := pool.TenantQueueSnapshots("t_alpha")
	if len(alphaSnaps) != 1 {
		t.Fatalf("TenantQueueSnapshots(t_alpha) len = %d, want 1 (%+v)", len(alphaSnaps), alphaSnaps)
	}
	if a := alphaSnaps[0]; a.TenantID != "t_alpha" || a.QueueKey != "dept:dpt_default" || a.DeptID != "dpt_default" ||
		!a.Paused || a.Queued != alphaCount || a.InFlight != 0 || a.Originated != 0 {
		t.Fatalf("paused t_alpha snapshot = %+v, want isolated paused queue with queued=%d", a, alphaCount)
	}

	betaSnaps := pool.TenantQueueSnapshots("t_beta")
	if len(betaSnaps) != 1 {
		t.Fatalf("TenantQueueSnapshots(t_beta) len = %d, want 1 (%+v)", len(betaSnaps), betaSnaps)
	}
	if b := betaSnaps[0]; b.TenantID != "t_beta" || b.QueueKey != "dept:dpt_default" || b.DeptID != "dpt_default" ||
		b.Paused || b.Queued != 0 || b.InFlight != 0 || b.Originated != betaWave1Count {
		t.Fatalf("t_beta wave1 snapshot = %+v, want isolated active queue with originated=%d", b, betaWave1Count)
	}

	// Phase 2: Prove DeptMaxOutbound=2 is isolated per tenant (t_beta holding 2 slots does NOT block t_alpha).
	holdWave2.Store(true)
	for i := 0; i < betaWave2Count; i++ {
		if err := pool.Submit(ctx, DialTask{
			TenantID:        "t_beta",
			DeptID:          "dpt_default",
			QueueKey:        "dept:dpt_default",
			Priority:        10,
			DeptMaxOutbound: deptCap,
			CallID:          fmt.Sprintf("beta-w2-%02d", i),
			Phone:           fmt.Sprintf("1322000%04d", i),
		}); err != nil {
			t.Fatalf("Submit t_beta wave2[%d]: %v", i, err)
		}
	}
	for i := 0; i < deptCap; i++ {
		select {
		case <-betaWave2Enter:
		case <-ctx.Done():
			t.Fatalf("timed out waiting for t_beta wave2 slot %d", i)
		}
	}

	// Resume t_alpha while t_beta occupies all 2 of its own DeptMaxOutbound slots.
	pool.ResumeTenantQueue("t_alpha", "dept:dpt_default")
	for i := 0; i < deptCap; i++ {
		select {
		case <-alphaEnter:
		case <-ctx.Done():
			t.Fatalf("timed out waiting for t_alpha slot %d while t_beta holds %d slots (cross-tenant DeptMaxOutbound leak)", i, deptCap)
		}
	}

	// Mid-flight snapshots must independently show in_flight=2 for both tenants on dept:dpt_default.
	midAlpha := pool.TenantQueueSnapshots("t_alpha")
	midBeta := pool.TenantQueueSnapshots("t_beta")
	if len(midAlpha) != 1 || midAlpha[0].InFlight != deptCap || midAlpha[0].Paused {
		t.Fatalf("mid-flight t_alpha snapshot = %+v, want in_flight=%d paused=false", midAlpha, deptCap)
	}
	if len(midBeta) != 1 || midBeta[0].InFlight != deptCap || midBeta[0].Paused {
		t.Fatalf("mid-flight t_beta snapshot = %+v, want in_flight=%d paused=false", midBeta, deptCap)
	}

	// Release all held calls and drain to completion with zero drops.
	holdWave2.Store(false)
	close(releaseWave2)
	if err := pool.Drain(ctx); err != nil {
		t.Fatalf("Drain: %v", err)
	}

	mu.Lock()
	peakAlpha := peakByTenant["t_alpha"]
	peakBeta := peakByTenant["t_beta"]
	origAlpha := origByTenant["t_alpha"]
	origBeta := origByTenant["t_beta"]
	mu.Unlock()

	if peakAlpha > deptCap || peakBeta > deptCap {
		t.Fatalf("per-tenant peak in-flight exceeded DeptMaxOutbound=%d: alpha=%d beta=%d", deptCap, peakAlpha, peakBeta)
	}
	if origAlpha != alphaCount || origBeta != betaWave1Count+betaWave2Count {
		t.Fatalf("final originated counts alpha=%d beta=%d, want %d/%d", origAlpha, origBeta, alphaCount, betaWave1Count+betaWave2Count)
	}

	finalAlpha := pool.TenantQueueSnapshots("t_alpha")
	if len(finalAlpha) != 1 || finalAlpha[0].Originated != alphaCount || finalAlpha[0].Queued != 0 || finalAlpha[0].InFlight != 0 {
		t.Fatalf("final t_alpha snapshot = %+v, want originated=%d queued=0 in_flight=0", finalAlpha, alphaCount)
	}
	finalBeta := pool.TenantQueueSnapshots("t_beta")
	if len(finalBeta) != 1 || finalBeta[0].Originated != betaWave1Count+betaWave2Count || finalBeta[0].Queued != 0 || finalBeta[0].InFlight != 0 {
		t.Fatalf("final t_beta snapshot = %+v, want originated=%d queued=0 in_flight=0", finalBeta, betaWave1Count+betaWave2Count)
	}
	allSnaps := pool.QueueSnapshots()
	if len(allSnaps) != 2 || allSnaps[0].TenantID != "t_alpha" || allSnaps[1].TenantID != "t_beta" {
		t.Fatalf("QueueSnapshots() = %+v, want 2 sorted tenant-scoped entries", allSnaps)
	}
}
