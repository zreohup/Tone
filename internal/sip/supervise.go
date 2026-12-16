package sip

import (
	"context"
	"sync"
	"sync/atomic"
	"time"
)

const (
	defaultESLBaseBackoff = 500 * time.Millisecond
	defaultESLMaxBackoff  = 15 * time.Second
)

// SupervisorConfig configures the auto-reconnecting FreeSWITCH ESL Supervisor.
type SupervisorConfig struct {
	Addr          string
	Password      string
	DialFn        func(ctx context.Context, addr, password string) (*ESLClient, error)
	BaseBackoff   time.Duration
	MaxBackoff    time.Duration
	OnEvent       func(ctx context.Context, ev *Event)
	OnStateChange func(connected bool, err error)
}

// Supervisor maintains a persistent FreeSWITCH ESL connection with exponential backoff
// reconnection (time.NewTimer, zero time.Sleep) and dispatches CHANNEL_PARK, CHANNEL_ANSWER,
// CHANNEL_HANGUP_COMPLETE, and DTMF events.
type Supervisor struct {
	cfg       SupervisorConfig
	mu        sync.RWMutex
	client    *ESLClient
	connected atomic.Bool
}

// NewSupervisor creates a FreeSWITCH ESL Supervisor.
func NewSupervisor(cfg SupervisorConfig) *Supervisor {
	if cfg.DialFn == nil {
		cfg.DialFn = DialESL
	}
	if cfg.BaseBackoff <= 0 {
		cfg.BaseBackoff = defaultESLBaseBackoff
	}
	if cfg.MaxBackoff <= 0 {
		cfg.MaxBackoff = defaultESLMaxBackoff
	}
	if cfg.MaxBackoff < cfg.BaseBackoff {
		cfg.MaxBackoff = cfg.BaseBackoff
	}
	return &Supervisor{cfg: cfg}
}

// Connected reports whether the ESL TCP session is currently authenticated and live.
func (s *Supervisor) Connected() bool {
	return s != nil && s.connected.Load()
}

// Client returns the active ESLClient, or nil when disconnected.
func (s *Supervisor) Client() *ESLClient {
	if s == nil {
		return nil
	}
	s.mu.RLock()
	cli := s.client
	s.mu.RUnlock()
	return cli
}

// Run dials and supervises the ESL session until ctx is canceled.
func (s *Supervisor) Run(ctx context.Context) error {
	backoff := s.cfg.BaseBackoff
	for {
		if ctx.Err() != nil {
			s.clearClient()
			return ctx.Err()
		}

		cli, err := s.cfg.DialFn(ctx, s.cfg.Addr, s.cfg.Password)
		if err != nil {
			s.connected.Store(false)
			if s.cfg.OnStateChange != nil {
				s.cfg.OnStateChange(false, err)
			}
			if !waitBackoff(ctx, backoff) {
				return ctx.Err()
			}
			backoff *= 2
			if backoff > s.cfg.MaxBackoff {
				backoff = s.cfg.MaxBackoff
			}
			continue
		}

		// Reset backoff on successful connection and subscribe BEFORE notifying listeners.
		backoff = s.cfg.BaseBackoff
		evCh, cancelSub := cli.Subscribe("*")
		s.mu.Lock()
		s.client = cli
		s.mu.Unlock()
		s.connected.Store(true)
		if s.cfg.OnStateChange != nil {
			s.cfg.OnStateChange(true, nil)
		}

		s.pumpEvents(ctx, cli, evCh)
		cancelSub()
		s.clearClient()

		if ctx.Err() != nil {
			return ctx.Err()
		}
		if s.cfg.OnStateChange != nil {
			s.cfg.OnStateChange(false, ErrESLClosed)
		}
		if !waitBackoff(ctx, backoff) {
			return ctx.Err()
		}
		backoff *= 2
		if backoff > s.cfg.MaxBackoff {
			backoff = s.cfg.MaxBackoff
		}
	}
}

func (s *Supervisor) pumpEvents(ctx context.Context, cli *ESLClient, evCh <-chan *Event) {
	for {
		select {
		case <-ctx.Done():
			return
		case <-cli.Done():
			return
		case ev := <-evCh:
			if ev == nil || s.cfg.OnEvent == nil {
				continue
			}
			switch ev.Name() {
			case "CHANNEL_PARK", "CHANNEL_ANSWER", "CHANNEL_HANGUP", "CHANNEL_HANGUP_COMPLETE", "DTMF":
				s.cfg.OnEvent(ctx, ev)
			}
		}
	}
}

func (s *Supervisor) clearClient() {
	s.connected.Store(false)
	s.mu.Lock()
	cli := s.client
	s.client = nil
	s.mu.Unlock()
	if cli != nil {
		_ = cli.Close()
	}
}

// Close closes any active ESL client held by the Supervisor.
func (s *Supervisor) Close() error {
	if s == nil {
		return nil
	}
	s.clearClient()
	return nil
}

func waitBackoff(ctx context.Context, d time.Duration) bool {
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-ctx.Done():
		return false
	case <-t.C:
		return true
	}
}
