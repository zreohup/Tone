package tenant

import (
	"context"
	"errors"
	"fmt"
	"os"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"tone/internal/store"
)

type stubLeaseStore struct {
	mu           sync.Mutex
	balance      int64
	frozen       int64
	credit       int64
	calls        map[string]int64
	renewCalls   int
	settleCalled bool
}

func (s *stubLeaseStore) AcquireCallLease(_ context.Context, tenantID, callID string, reserveMicros int64, emergencyExemption bool) (store.LeaseReceipt, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.calls == nil {
		s.calls = make(map[string]int64)
	}
	if !emergencyExemption && s.balance+s.credit-s.frozen < reserveMicros {
		return store.LeaseReceipt{}, store.ErrInsufficientFunds
	}
	if emergencyExemption && s.balance+s.credit-s.frozen < reserveMicros {
		s.credit = s.frozen + reserveMicros - s.balance
	}
	s.frozen += reserveMicros
	s.calls[callID] += reserveMicros
	return store.LeaseReceipt{
		TenantID:       tenantID,
		CallID:         callID,
		ReservedMicros: reserveMicros,
		BalanceMicros:  s.balance,
		FrozenMicros:   s.frozen,
	}, nil
}

func (s *stubLeaseStore) RenewCallLease(ctx context.Context, tenantID, callID string, addMicros int64, emergencyExemption bool) error {
	s.mu.Lock()
	s.renewCalls++
	s.mu.Unlock()
	_, err := s.AcquireCallLease(ctx, tenantID, callID, addMicros, emergencyExemption)
	return err
}

func (s *stubLeaseStore) SettleCallLease(_ context.Context, _, callID string, actualMicros int64) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.settleCalled = true
	res := s.calls[callID]
	s.frozen -= res
	if s.frozen < 0 {
		s.frozen = 0
	}
	s.balance -= actualMicros
	delete(s.calls, callID)
	return nil
}

func TestBillingMicrosModesAndExemptions(t *testing.T) {
	if got := CalculateCallCostMicros(61, 150_000); got != 300_000 {
		t.Fatalf("expected 2 min * 150000 = 300000 micros, got %d", got)
	}
	if MicrosPerCNY != 1_000_000 {
		t.Fatalf("unexpected MicrosPerCNY: %d", MicrosPerCNY)
	}

	// OnPrem mode works even without store and locks tenant_id='local'.
	onPremMeter, err := NewMeter(ModeOnPrem, nil)
	if err != nil {
		t.Fatalf("NewMeter onprem: %v", err)
	}
	res, err := onPremMeter.AcquireCallLease(context.Background(), CallBillingInput{
		CallID: "c_onprem_1", Direction: "outbound", ReserveMicros: 500_000,
	})
	if err != nil || res.TenantID != LocalID || res.Mode != ModeOnPrem {
		t.Fatalf("onprem AcquireCallLease failed: %+v err=%v", res, err)
	}

	// Cloud mode enforces balance unless inbound or emergency_redline_overflow.
	st := &stubLeaseStore{balance: 400_000}
	cloudMeter, err := NewMeter(ModeCloud, st)
	if err != nil {
		t.Fatalf("NewMeter cloud: %v", err)
	}
	cloudCtx := WithID(context.Background(), "org_alpha")

	// Normal outbound exceeding 0.40 CNY fails with ErrInsufficientFunds.
	if _, err := cloudMeter.AcquireCallLease(cloudCtx, CallBillingInput{
		CallID: "c_out_fail", Direction: "outbound", ReserveMicros: 500_000,
	}); !errors.Is(err, ErrInsufficientFunds) {
		t.Fatalf("expected ErrInsufficientFunds, got %v", err)
	}

	// Inbound call is exempted from insufficient funds.
	inRes, err := cloudMeter.AcquireCallLease(cloudCtx, CallBillingInput{
		CallID: "c_in_exempt", Direction: "inbound", ReserveMicros: 500_000,
	})
	if err != nil || !inRes.InboundExempted {
		t.Fatalf("expected inbound exemption to succeed, got %+v err=%v", inRes, err)
	}

	// Emergency redline overflow succeeds and flags EmergencyRedlineOverrun.
	emRes, err := cloudMeter.AcquireCallLease(cloudCtx, CallBillingInput{
		CallID: "c_em_redline", Direction: "outbound", ReserveMicros: 200_000, EmergencyRedline: true,
	})
	if err != nil || !emRes.EmergencyRedlineOverrun {
		t.Fatalf("expected emergency_redline_overflow to succeed and flag overrun, got %+v err=%v", emRes, err)
	}

	// Ticker-based lease renewer
	cloudMeter.LeaseInterval = 15 * time.Millisecond
	stop := cloudMeter.StartLeaseRenewer(cloudCtx, CallBillingInput{
		CallID: "c_in_exempt", Direction: "inbound", ReserveMicros: 10_000,
	}, nil)
	deadline := time.Now().Add(300 * time.Millisecond)
	for time.Now().Before(deadline) {
		st.mu.Lock()
		cnt := st.renewCalls
		st.mu.Unlock()
		if cnt >= 2 {
			break
		}
		time.Sleep(10 * time.Millisecond)
	}
	stop()
	st.mu.Lock()
	renewCnt := st.renewCalls
	st.mu.Unlock()
	if renewCnt < 2 {
		t.Fatalf("expected lease renewer to fire >=2 times, got %d", renewCnt)
	}

	if err := cloudMeter.SettleCallLease(cloudCtx, "c_in_exempt", 120_000); err != nil {
		t.Fatalf("SettleCallLease: %v", err)
	}
	if !st.settleCalled {
		t.Fatalf("expected SettleCallLease forwarded to store")
	}
}

func TestPG17BillingThreeStepAnd200ConcurrentZeroOverdraft(t *testing.T) {
	dsn := strings.TrimSpace(os.Getenv("TONE_TEST_PG_DSN"))
	if dsn == "" {
		t.Skip("TONE_TEST_PG_DSN not set")
	}
	ctx := context.Background()
	adminPool, err := pgxpool.New(ctx, dsn)
	if err != nil {
		t.Fatalf("open admin pool: %v", err)
	}
	defer adminPool.Close()

	if err := store.Migrate(ctx, adminPool); err != nil {
		t.Fatalf("migrate: %v", err)
	}
	const appRole = "tone_rls_app"
	const appPass = "tone_rls_secret_2026"
	if err := store.EnsureAppRole(ctx, adminPool, appRole, appPass); err != nil {
		t.Fatalf("ensure app role: %v", err)
	}
	appCfg, err := pgxpool.ParseConfig(dsn)
	if err != nil {
		t.Fatalf("parse dsn: %v", err)
	}
	appDSN := fmt.Sprintf("postgres://%s:%s@%s:%d/%s?sslmode=disable",
		appRole, appPass, appCfg.ConnConfig.Host, appCfg.ConnConfig.Port, appCfg.ConnConfig.Database)
	st, err := store.Open(ctx, appDSN)
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	defer st.Close()

	const tid = "org_billing_t"
	if _, err := st.UpsertTenant(ctx, store.Tenant{
		TenantID: tid, Name: "Billing Test Org", Edition: "cloud", Status: "active",
	}); err != nil {
		t.Fatalf("upsert tenant: %v", err)
	}
	if err := st.WithTx(ctx, tid, func(tx pgx.Tx) error {
		_, e := tx.Exec(ctx, `
			UPDATE tenants
			SET balance_micros = 1000000, frozen_micros = 0, credit_micros = 0, monthly_used_micros = 0, monthly_cap_micros = 0
			WHERE tenant_id = $1
		`, tid)
		return e
	}); err != nil {
		t.Fatalf("seed 1 CNY balance: %v", err)
	}

	meter, err := NewMeter(ModeCloud, st)
	if err != nil {
		t.Fatalf("NewMeter: %v", err)
	}
	cctx := WithID(ctx, tid)

	// 200 concurrent attempts at 500,000 micros on 1,000,000 micros (1 CNY) -> max 2 approved, 0 overdraft.
	const workers = 200
	var approved atomic.Int32
	var wg sync.WaitGroup
	var winCallID string
	var winMu sync.Mutex
	for i := 0; i < workers; i++ {
		wg.Add(1)
		go func(idx int) {
			defer wg.Done()
			cid := fmt.Sprintf("bill_c_%03d_%d", idx, time.Now().UnixNano())
			if _, cErr := st.CreateCall(ctx, tid, store.Call{
				ID: cid, Direction: "outbound", Caller: "4008000001", Callee: "13800001234", Status: "dialing",
			}); cErr != nil {
				return
			}
			_, lErr := meter.AcquireCallLease(cctx, CallBillingInput{
				CallID: cid, Direction: "outbound", ReserveMicros: 500_000,
			})
			if lErr == nil {
				approved.Add(1)
				winMu.Lock()
				if winCallID == "" {
					winCallID = cid
				}
				winMu.Unlock()
			}
		}(i)
	}
	wg.Wait()
	if got := approved.Load(); got != 2 {
		t.Fatalf("expected exactly 2 approved leases out of 200 concurrent attempts on 1 CNY, got %d", got)
	}

	// Settle one winning call for 300,000 micros, leaving 500,000 frozen and 700,000 balance.
	if err := meter.SettleCallLease(cctx, winCallID, 300_000); err != nil {
		t.Fatalf("SettleCallLease: %v", err)
	}
	ten, err := st.GetTenant(ctx, tid)
	if err != nil {
		t.Fatalf("GetTenant: %v", err)
	}
	if ten.BalanceMicros != 700_000 || ten.FrozenMicros != 500_000 || ten.MonthlyUsedMicros != 300_000 {
		t.Fatalf("unexpected post-settle tenant ledger: bal=%d frozen=%d used=%d",
			ten.BalanceMicros, ten.FrozenMicros, ten.MonthlyUsedMicros)
	}

	// Cleanup test tenant via adminPool
	cleanTx, err := adminPool.Begin(ctx)
	if err == nil {
		_, _ = cleanTx.Exec(ctx, "SELECT set_config('app.tenant_id', $1, true)", tid)
		_, _ = cleanTx.Exec(ctx, "DELETE FROM calls WHERE tenant_id = $1", tid)
		_, _ = cleanTx.Exec(ctx, "DELETE FROM tenants WHERE tenant_id = $1", tid)
		_ = cleanTx.Commit(ctx)
	}
}
