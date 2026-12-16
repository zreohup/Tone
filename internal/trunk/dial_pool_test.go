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
