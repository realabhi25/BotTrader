// ==========================
// FILE: risk/cooldown.go
// ==========================
package risk

import (
	"time"
)

type CooldownState struct {
	Step         int       // 0..4
	SizeMult     float64   // multiply equity (position sizing) e.g., 1.0, 0.75, 0.50
	TTLMult      float64   // multiply maker TTL (shorter when deeper in cooldown)
	HaltUntil    time.Time // if non-zero and in the future ⇒ block new entries
	TightenTrail bool      // enable stricter trailing when true
	Notes        string
}

func nextUTCMidnight(now time.Time) time.Time {
	utc := now.UTC()
	return time.Date(utc.Year(), utc.Month(), utc.Day()+1, 0, 0, 0, 0, time.UTC)
}

// ComputeCooldownState creates a graduated, recoverable ladder based on *daily*
// drawdown (relative to the UTC day's equity baseline).
//
// Ladder (dd = 1 - equityNow/equityStart):
//
//	< 1.00%: step 0  Size 1.00  TTL 1.00  no halt
//	1.00–1.49%: step 1  Size 0.75  TTL 0.85  tighten trail
//	1.50–1.99%: step 2  Size 0.50  TTL 0.75  tighten trail
//	2.00–2.99%: step 3  Size 0.00  TTL 0.50  halt 30 min
//	≥ 3.00%:   step 4  Size 0.00  TTL 0.50  halt until UTC midnight
func ComputeCooldownState(now time.Time, equityStart, equityNow float64) CooldownState {
	cs := CooldownState{Step: 0, SizeMult: 1.0, TTLMult: 1.0}
	if equityStart <= 0 || equityNow <= 0 {
		return cs
	}
	dd := 1.0 - (equityNow / equityStart)
	switch {
	case dd < 0.010:
		cs.Notes = "normal"
	case dd < 0.015:
		cs.Step, cs.SizeMult, cs.TTLMult = 1, 0.75, 0.85
		cs.TightenTrail = true
		cs.Notes = "cooldown step1 (soft)"
	case dd < 0.020:
		cs.Step, cs.SizeMult, cs.TTLMult = 2, 0.50, 0.75
		cs.TightenTrail = true
		cs.Notes = "cooldown step2 (half-size)"
	case dd < 0.030:
		cs.Step, cs.SizeMult, cs.TTLMult = 3, 0.00, 0.50
		cs.HaltUntil = now.Add(30 * time.Minute)
		cs.TightenTrail = true
		cs.Notes = "cooldown step3 (short halt)"
	default:
		cs.Step, cs.SizeMult, cs.TTLMult = 4, 0.00, 0.50
		cs.HaltUntil = nextUTCMidnight(now)
		cs.TightenTrail = true
		cs.Notes = "cooldown step4 (hard halt)"
	}
	return cs
}
