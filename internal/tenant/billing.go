package tenant

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"

	"tone/internal/store"
)

const (
	// MicrosPerCNY defines exact integer micro-currency unit (1 CNY = 1,000,000 micros).
	MicrosPerCNY int64 = 1_000_000

	// DefaultLeaseStepSec is the 45-second pre-freeze slice interval.
	DefaultLeaseStepSec = 45

	// DefaultLeaseInterval is the 45-second lease renewal interval.
	DefaultLeaseInterval = 45 * time.Second
)

var (
	// ErrInsufficientFunds indicates cloud balance+credit-frozen cannot cover reserveMicros.
	ErrInsufficientFunds = errors.New("tenant: insufficient balance for call lease")

	// ErrInvalidBillingInput indicates missing call_id or negative micro-currency amount.
	ErrInvalidBillingInput = errors.New("tenant: invalid billing input")
)

// LeaseStore abstracts the PG17 transactional pre-freeze methods implemented by *store.Store.
type LeaseStore interface {
	AcquireCallLease(ctx context.Context, tenantID, callID string, reserveMicros int64, emergencyExemption bool) (store.LeaseReceipt, error)
	RenewCallLease(ctx context.Context, tenantID, callID string, addMicros int64, emergencyExemption bool) error
	SettleCallLease(ctx context.Context, tenantID, callID string, actualMicros int64) error
}

// CallBillingInput defines parameters for acquiring or renewing a call lease.
type CallBillingInput struct {
	CallID           string
	Direction        string // "inbound" or "outbound"
	ReserveMicros    int64
	EmergencyRedline bool
}

// CallLeaseResult captures the pre-freeze result and emergency overflow state.
type CallLeaseResult struct {
	TenantID                string
	CallID                  string
	Mode                    Mode
	ReservedMicros          int64
	BalanceMicros           int64
	FrozenMicros            int64
	InboundExempted         bool
	EmergencyRedlineOverrun bool
}

// Meter drives the 3-step integer micro-unit pre-freeze engine across onprem and cloud modes.
type Meter struct {
	Mode          Mode
	Store         LeaseStore
	LeaseInterval time.Duration
}

// NewMeter constructs a billing Meter for mode ("onprem" or "cloud").
func NewMeter(mode Mode, st LeaseStore) (*Meter, error) {
	if mode != ModeOnPrem && mode != ModeCloud {
		return nil, fmt.Errorf("%w: %q", ErrInvalidMode, mode)
	}
	return &Meter{
		Mode:          mode,
		Store:         st,
		LeaseInterval: DefaultLeaseInterval,
	}, nil
}

// CalculateCallCostMicros computes exact integer micro-currency cost billed per minute ceiling.
func CalculateCallCostMicros(durationSec int, ratePerMinMicros int64) int64 {
	if durationSec <= 0 || ratePerMinMicros <= 0 {
		return 0
	}
	minutes := int64((durationSec + 59) / 60)
	return minutes * ratePerMinMicros
}

// AcquireCallLease executes step 1 of the 3-step pre-freeze engine.
// Inbound calls and emergency_redline_overflow calls are exempted from balance rejection.
func (m *Meter) AcquireCallLease(ctx context.Context, in CallBillingInput) (CallLeaseResult, error) {
	if m == nil {
		return CallLeaseResult{}, ErrInvalidMode
	}
	callID := strings.TrimSpace(in.CallID)
	if callID == "" || in.ReserveMicros < 0 {
		return CallLeaseResult{}, fmt.Errorf("%w: call_id required and reserve_micros >= 0", ErrInvalidBillingInput)
	}
	tid, err := ResolveID(ctx, m.Mode)
	if err != nil {
		return CallLeaseResult{}, err
	}

	inbound := strings.EqualFold(strings.TrimSpace(in.Direction), "inbound")
	exemption := inbound || in.EmergencyRedline

	if m.Mode == ModeOnPrem {
		if m.Store == nil {
			return CallLeaseResult{
				TenantID:        tid,
				CallID:          callID,
				Mode:            ModeOnPrem,
				ReservedMicros:  0,
				InboundExempted: inbound,
			}, nil
		}
		receipt, sErr := m.Store.AcquireCallLease(ctx, tid, callID, in.ReserveMicros, true)
		if sErr != nil {
			return CallLeaseResult{}, sErr
		}
		return CallLeaseResult{
			TenantID:                receipt.TenantID,
			CallID:                  receipt.CallID,
			Mode:                    ModeOnPrem,
			ReservedMicros:          receipt.ReservedMicros,
			BalanceMicros:           receipt.BalanceMicros,
			FrozenMicros:            receipt.FrozenMicros,
			InboundExempted:         inbound,
			EmergencyRedlineOverrun: receipt.BalanceMicros < receipt.FrozenMicros,
		}, nil
	}

	if m.Store == nil {
		return CallLeaseResult{}, fmt.Errorf("%w: cloud billing requires lease store", ErrInvalidBillingInput)
	}
	receipt, err := m.Store.AcquireCallLease(ctx, tid, callID, in.ReserveMicros, exemption)
	if err != nil {
		if errors.Is(err, store.ErrInsufficientFunds) {
			return CallLeaseResult{}, fmt.Errorf("%w: %v", ErrInsufficientFunds, err)
		}
		return CallLeaseResult{}, err
	}
	return CallLeaseResult{
		TenantID:                receipt.TenantID,
		CallID:                  receipt.CallID,
		Mode:                    ModeCloud,
		ReservedMicros:          receipt.ReservedMicros,
		BalanceMicros:           receipt.BalanceMicros,
		FrozenMicros:            receipt.FrozenMicros,
		InboundExempted:         inbound,
		EmergencyRedlineOverrun: in.EmergencyRedline && receipt.BalanceMicros < receipt.FrozenMicros,
	}, nil
}

// RenewCallLease executes step 2 (every 45s) to freeze an additional slice for an active call.
func (m *Meter) RenewCallLease(ctx context.Context, in CallBillingInput) error {
	if m == nil {
		return ErrInvalidMode
	}
	callID := strings.TrimSpace(in.CallID)
	if callID == "" || in.ReserveMicros < 0 {
		return fmt.Errorf("%w: call_id required and reserve_micros >= 0", ErrInvalidBillingInput)
	}
	tid, err := ResolveID(ctx, m.Mode)
	if err != nil {
		return err
	}
	inbound := strings.EqualFold(strings.TrimSpace(in.Direction), "inbound")
	exemption := inbound || in.EmergencyRedline

	if m.Mode == ModeOnPrem {
		if m.Store == nil {
			return nil
		}
		return m.Store.RenewCallLease(ctx, tid, callID, in.ReserveMicros, true)
	}
	if m.Store == nil {
		return fmt.Errorf("%w: cloud billing requires lease store", ErrInvalidBillingInput)
	}
	if err := m.Store.RenewCallLease(ctx, tid, callID, in.ReserveMicros, exemption); err != nil {
		if errors.Is(err, store.ErrInsufficientFunds) {
			return fmt.Errorf("%w: %v", ErrInsufficientFunds, err)
		}
		return err
	}
	return nil
}

// SettleCallLease executes step 3 on hangup, unfreezing reserved_micros and charging actualMicros.
func (m *Meter) SettleCallLease(ctx context.Context, callID string, actualMicros int64) error {
	if m == nil {
		return ErrInvalidMode
	}
	cid := strings.TrimSpace(callID)
	if cid == "" || actualMicros < 0 {
		return fmt.Errorf("%w: call_id required and actual_micros >= 0", ErrInvalidBillingInput)
	}
	tid, err := ResolveID(ctx, m.Mode)
	if err != nil {
		return err
	}
	if m.Mode == ModeOnPrem && m.Store == nil {
		return nil
	}
	if m.Store == nil {
		return fmt.Errorf("%w: cloud billing requires lease store", ErrInvalidBillingInput)
	}
	return m.Store.SettleCallLease(ctx, tid, cid, actualMicros)
}

// StartLeaseRenewer runs a 45s ticker renewing the active call lease until stop() is called or ctx ends.
func (m *Meter) StartLeaseRenewer(ctx context.Context, in CallBillingInput, onErr func(error)) func() {
	interval := m.LeaseInterval
	if interval <= 0 {
		interval = DefaultLeaseInterval
	}
	rCtx, cancel := context.WithCancel(ctx)
	done := make(chan struct{})
	go func() {
		defer close(done)
		ticker := time.NewTicker(interval)
		defer ticker.Stop()
		for {
			select {
			case <-rCtx.Done():
				return
			case <-ticker.C:
				if err := m.RenewCallLease(rCtx, in); err != nil {
					if onErr != nil {
						onErr(err)
					}
					return
				}
			}
		}
	}()
	return func() {
		cancel()
		<-done
	}
}
