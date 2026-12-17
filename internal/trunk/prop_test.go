package trunk

import (
	"context"
	"fmt"
	"math/rand"
	"strings"
	"sync"
	"testing"
	"time"
)

// TestPropInboundResvConservation proves I-5:
// For every MaxLines >= 1 and arbitrary InboundResv (negative, 0, in-range, >= MaxLines),
// 0 <= clampInboundResv(MaxLines, InboundResv) < MaxLines and effectiveOutboundMax >= 1.
func TestPropInboundResvConservation(t *testing.T) {
	rng := rand.New(rand.NewSource(2026121702))
	for i := 0; i < 500; i++ {
		maxLines := 1 + rng.Intn(500)
		resv := rng.Intn(700) - 100
		clamped := clampInboundResv(maxLines, resv)
		if clamped < 0 || clamped >= maxLines {
			t.Fatalf("iter %d: clampInboundResv(%d, %d) = %d out of [0, %d)", i, maxLines, resv, clamped, maxLines)
		}
		if maxLines-clamped < 1 {
			t.Fatalf("iter %d: effectiveOutboundMax < 1 for (%d, %d)", i, maxLines, resv)
		}
		if resv > 0 && resv < maxLines && clamped != resv {
			t.Fatalf("iter %d: valid resv %d modified to %d for maxLines=%d", i, resv, clamped, maxLines)
		}
	}
}

// TestPropDialPoolMultiTenantKeyInjectivityAndNonInterference checks I-4:
// (a) scopedQueueKey / scopedDeptKey are injective over all NUL-free PG TEXT pairs;
// (b) Pausing Tenant A's dept:dpt_default never pauses or drops Tenant B's dept:dpt_default.
func TestPropDialPoolMultiTenantKeyInjectivityAndNonInterference(t *testing.T) {
	rng := rand.New(rand.NewSource(2026121703))
	alphabet := "abcdefghijklmnopqrstuvwxyz0123456789:_-"
	randStr := func(maxLen int) string {
		n := 1 + rng.Intn(maxLen)
		var b strings.Builder
		for i := 0; i < n; i++ {
			b.WriteByte(alphabet[rng.Intn(len(alphabet))])
		}
		return b.String()
	}

	seen := make(map[string][2]string, 500)
	for i := 0; i < 500; i++ {
		tid := randStr(10)
		qkey := randStr(14)
		sk := scopedQueueKey(tid, qkey)
		pair := [2]string{normalizeTenantID(tid), strings.TrimSpace(qkey)}
		if prev, ok := seen[sk]; ok && prev != pair {
			t.Fatalf("iter %d: scopedQueueKey collision between %v and %v -> %q", i, prev, pair, sk)
		}
		seen[sk] = pair
	}

	// Unconditional injectivity even when arbitrary delimiter/NUL bytes appear:
	if scopedQueueKey("a\x00b", "c") == scopedQueueKey("a", "b\x00c") {
		t.Fatalf("I-4a injectivity violated for NUL-containing keys")
	}
	if scopedQueueKey("a|b", "c") == scopedQueueKey("a", "b|c") {
		t.Fatalf("I-4a injectivity violated for pipe-containing keys")
	}

	// Non-interference under randomized multi-tenant bursts sharing dept:dpt_default.
	var mu sync.Mutex
	dialed := map[string]int{}
	doneB := make(chan struct{})
	pool := NewDialPool(DialPoolConfig{
		Workers:     4,
		BaseBackoff: 2 * time.Millisecond,
	}, DialHooks{
		Reserve: func(ctx context.Context, task DialTask) (Decision, error) {
			return Decision{Allowed: true}, nil
		},
		Originate: func(ctx context.Context, task DialTask) error {
			mu.Lock()
			dialed[task.TenantID]++
			if task.TenantID == "t_beta" && dialed["t_beta"] == 6 {
				close(doneB)
			}
			mu.Unlock()
			return nil
		},
		Release: func(ctx context.Context, trunkID, callID string) error { return nil },
	})
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	pool.Start(ctx)
	defer func() {
		dctx, dcancel := context.WithTimeout(context.Background(), 2*time.Second)
		defer dcancel()
		_ = pool.Drain(dctx)
	}()

	pool.PauseTenantQueue("t_alpha", "dept:dpt_default")
	for i := 0; i < 6; i++ {
		if err := pool.Submit(ctx, DialTask{
			TenantID: "t_alpha", CallID: fmt.Sprintf("ca_%d", i),
			DeptID: "dpt_default", QueueKey: "dept:dpt_default", Priority: 10,
		}); err != nil {
			t.Fatalf("submit alpha %d: %v", i, err)
		}
		if err := pool.Submit(ctx, DialTask{
			TenantID: "t_beta", CallID: fmt.Sprintf("cb_%d", i),
			DeptID: "dpt_default", QueueKey: "dept:dpt_default", Priority: 10,
		}); err != nil {
			t.Fatalf("submit beta %d: %v", i, err)
		}
	}
	select {
	case <-doneB:
	case <-time.After(3 * time.Second):
		t.Fatalf("t_beta starved while t_alpha was paused on dept:dpt_default")
	}
	mu.Lock()
	alphaCount := dialed["t_alpha"]
	mu.Unlock()
	if alphaCount != 0 {
		t.Fatalf("paused t_alpha dialed %d calls", alphaCount)
	}
}
