package trunk

import (
	"strings"
	"sync"
	"time"
)

type DenyCode string

const (
	DenyNone           DenyCode = ""
	DenyInvalidNumber  DenyCode = "INVALID_NUMBER"
	DenyCurfewWindow   DenyCode = "CURFEW_WINDOW"
	DenyTrunkCPS       DenyCode = "TRUNK_CPS_LIMIT"
	DenyNumberCPS      DenyCode = "NUMBER_CPS_LIMIT"
	DenyNumberCooldown DenyCode = "NUMBER_COOLDOWN"
	DenyNumber24hCap   DenyCode = "NUMBER_24H_CAP"
)

// MinuteRange defines a half-open daily local-time interval [StartMinute, EndMinute)
// measured in minutes since 00:00 (0..1440). If StartMinute > EndMinute, the range spans midnight.
type MinuteRange struct {
	StartMinute int
	EndMinute   int
}

func (r MinuteRange) contains(minuteOfDay int) bool {
	if r.StartMinute == r.EndMinute {
		return false
	}
	if r.StartMinute < r.EndMinute {
		return minuteOfDay >= r.StartMinute && minuteOfDay < r.EndMinute
	}
	return minuteOfDay >= r.StartMinute || minuteOfDay < r.EndMinute
}

// Policy configures outbound curfew windows, trunk/per-number CPS, and 24h redial limits.
type Policy struct {
	Location       *time.Location
	CurfewWindows  []MinuteRange
	MaxTrunkCPS    int
	MaxNumberCPS   int
	MaxAttempts24h int
	MinRedialGap   time.Duration
}

// DefaultPolicy returns standard telecom outbound protection defaults:
// night curfew 21:00-08:30, midday rest curfew 12:00-14:00, trunk 10 CPS,
// single-number 1 CPS, max 2 dials per 24h with 2h minimum redial gap.
func DefaultPolicy(loc *time.Location) Policy {
	if loc == nil {
		loc = time.FixedZone("CST", 8*3600)
	}
	return Policy{
		Location: loc,
		CurfewWindows: []MinuteRange{
			{StartMinute: 21 * 60, EndMinute: 8*60 + 30}, // 21:00 -> 08:30
			{StartMinute: 12 * 60, EndMinute: 14 * 60},   // 12:00 -> 14:00
		},
		MaxTrunkCPS:    10,
		MaxNumberCPS:   1,
		MaxAttempts24h: 2,
		MinRedialGap:   2 * time.Hour,
	}
}

// Decision describes whether a dial attempt is permitted at a given instant.
type Decision struct {
	Allowed        bool
	Code           DenyCode
	RetryAfter     time.Duration
	AttemptsLast24 int
}

// Gate enforces curfew windows, trunk CPS, per-number CPS, and 24h redial frequency caps deterministically.
type Gate struct {
	policy Policy

	mu          sync.Mutex
	trunkHits1s []time.Time
	numberLog   map[string][]time.Time
}

// NewGate initializes a deterministic outbound frequency and curfew Gate.
func NewGate(policy Policy) *Gate {
	if policy.Location == nil {
		policy.Location = time.UTC
	}
	if policy.MaxTrunkCPS <= 0 {
		policy.MaxTrunkCPS = 10
	}
	if policy.MaxNumberCPS <= 0 {
		policy.MaxNumberCPS = 1
	}
	if policy.MaxAttempts24h <= 0 {
		policy.MaxAttempts24h = 2
	}
	return &Gate{
		policy:    policy,
		numberLog: make(map[string][]time.Time),
	}
}

// InCurfew reports whether instant now falls inside any configured quiet/curfew window.
func (g *Gate) InCurfew(now time.Time) (bool, time.Duration) {
	local := now.In(g.policy.Location)
	mod := local.Hour()*60 + local.Minute()
	secIntoMin := time.Duration(local.Second())*time.Second + time.Duration(local.Nanosecond())

	for _, w := range g.policy.CurfewWindows {
		if w.contains(mod) {
			var minsLeft int
			if w.StartMinute < w.EndMinute {
				minsLeft = w.EndMinute - mod
			} else if mod >= w.StartMinute {
				minsLeft = (1440 - mod) + w.EndMinute
			} else {
				minsLeft = w.EndMinute - mod
			}
			wait := time.Duration(minsLeft)*time.Minute - secIntoMin
			if wait < 0 {
				wait = 0
			}
			return true, wait
		}
	}
	return false, 0
}

// EvaluateAndReserve atomically checks curfew, trunk CPS, per-number CPS, cooldown,
// and 24h redial limits at timestamp now, reserving a slot when permitted.
func (g *Gate) EvaluateAndReserve(rawPhone string, now time.Time) Decision {
	phone := normalizePhoneKey(rawPhone)
	if phone == "" {
		return Decision{Allowed: false, Code: DenyInvalidNumber}
	}

	if blocked, retry := g.InCurfew(now); blocked {
		return Decision{Allowed: false, Code: DenyCurfewWindow, RetryAfter: retry}
	}

	g.mu.Lock()
	defer g.mu.Unlock()

	cutoff1s := now.Add(-time.Second)
	cutoff24h := now.Add(-24 * time.Hour)

	g.trunkHits1s = pruneWindow(g.trunkHits1s, cutoff1s, now)
	history := pruneWindow(g.numberLog[phone], cutoff24h, now)
	if len(history) == 0 {
		delete(g.numberLog, phone)
	} else {
		g.numberLog[phone] = history
	}

	// 1. Single-number 1-second CPS check.
	numRecent1s := 0
	var earliest1s time.Time
	for _, ts := range history {
		if ts.After(cutoff1s) {
			if numRecent1s == 0 || ts.Before(earliest1s) {
				earliest1s = ts
			}
			numRecent1s++
		}
	}
	if numRecent1s >= g.policy.MaxNumberCPS {
		return Decision{
			Allowed:        false,
			Code:           DenyNumberCPS,
			RetryAfter:     earliest1s.Add(time.Second).Sub(now),
			AttemptsLast24: len(history),
		}
	}

	// 2. Single-number 24h redial count cap.
	if len(history) >= g.policy.MaxAttempts24h {
		oldest := history[0]
		return Decision{
			Allowed:        false,
			Code:           DenyNumber24hCap,
			RetryAfter:     oldest.Add(24 * time.Hour).Sub(now),
			AttemptsLast24: len(history),
		}
	}

	// 3. Single-number minimum redial cooldown gap.
	if g.policy.MinRedialGap > 0 && len(history) > 0 {
		lastDial := history[len(history)-1]
		nextAllowed := lastDial.Add(g.policy.MinRedialGap)
		if now.Before(nextAllowed) {
			return Decision{
				Allowed:        false,
				Code:           DenyNumberCooldown,
				RetryAfter:     nextAllowed.Sub(now),
				AttemptsLast24: len(history),
			}
		}
	}

	// 4. Trunk-wide CPS sliding-window limit.
	if len(g.trunkHits1s) >= g.policy.MaxTrunkCPS {
		oldestTrunk := g.trunkHits1s[0]
		return Decision{
			Allowed:        false,
			Code:           DenyTrunkCPS,
			RetryAfter:     oldestTrunk.Add(time.Second).Sub(now),
			AttemptsLast24: len(history),
		}
	}

	g.trunkHits1s = append(g.trunkHits1s, now)
	history = append(history, now)
	g.numberLog[phone] = history
	return Decision{
		Allowed:        true,
		Code:           DenyNone,
		AttemptsLast24: len(history),
	}
}

func pruneWindow(times []time.Time, cutoff time.Time, upper time.Time) []time.Time {
	if len(times) == 0 {
		return times
	}
	remaining := make([]time.Time, 0, len(times))
	for _, ts := range times {
		if ts.After(cutoff) && !ts.After(upper) {
			remaining = append(remaining, ts)
		}
	}
	return remaining
}

func normalizePhoneKey(raw string) string {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return ""
	}
	var digits []byte
	for i := 0; i < len(trimmed); i++ {
		c := trimmed[i]
		if c >= '0' && c <= '9' {
			digits = append(digits, c)
		}
	}
	if len(digits) < 7 {
		return ""
	}
	if len(digits) == 13 && string(digits[:2]) == "86" && digits[2] == '1' {
		digits = digits[2:]
	}
	return string(digits)
}
