// ==========================
// FILE: utils/tradeguard.go
// ==========================
package utils

import (
	"math"
)

// MinFeeGBP is the venue's minimum absolute fee in GBP (used in effective bps calc).
// Env: MIN_FEE_GBP (default 0.01 GBP)
func MinFeeGBP() float64 {
	v := GetenvFloat("MIN_FEE_GBP", 0.01) // EXCHANGE_MIN_FEE_GBP
	if v < 0 {
		v = 0
	}
	return v
}

// MakerFeeRatePct returns the maker fee percentage (e.g., 0.0, 0.1, 0.2).
// Default 0.0 (many tiers are 0 bps maker). Override via FEE_RATE_PCT_MAKER.
func MakerFeeRatePct() float64 {
	return GetenvFloat("FEE_RATE_PCT_MAKER", 0.0)
}

// TakerFeeRatePct returns the taker fee as a fraction (e.g. 17 bps => 0.0017).
// Env: TAKER_FEE_BPS (default 17 bps)
func TakerFeeRatePct() float64 {
	bps := GetenvFloat("TAKER_FEE_BPS", 17)
	if bps < 0 {
		bps = 0
	}
	return bps / 10000.0
}

// MaxEffectiveFeeBPS reads the cap at which we block tiny orders whose effective fees would exceed this cap.
// Env: MAX_EFFECTIVE_FEE_BPS (default 40 bps)
func MaxEffectiveFeeBPS() float64 {
	v := GetenvFloat("MAX_EFFECTIVE_FEE_BPS", 40)
	if v <= 0 {
		v = 40
	}
	return v
}

// MinTradeGBP returns the platform minimum notional per trade.
// Default £1.00. Override via MIN_TRADE_GBP.
func MinTradeGBP() float64 {
	return GetenvFloat("MIN_TRADE_GBP", 1.00)
}

// EffectiveFeeBps computes realized fee in basis points for a given notional,
// considering both the percentage fee and the exchange min fee floor.
func EffectiveFeeBps(notionalGBP, feeRatePct, minFeeGBP float64) float64 {
	if notionalGBP <= 0 {
		return math.Inf(1)
	}
	feeFromRate := notionalGBP * (feeRatePct / 100.0)
	fee := feeFromRate
	if fee < minFeeGBP {
		fee = minFeeGBP
	}
	return 10000.0 * (fee / notionalGBP)
}

// MinNotionalForTargetBps returns the minimum quote notional (GBP) such that
// the *effective* fee in bps will not exceed maxEffFeeBps.
// Effective bps = max(taker_bps, min_fee_gbp / notional * 10_000).
// If taker_bps > maxEffFeeBps, it returns +Inf (i.e., block).
func MinNotionalForTargetBps(maxEffFeeBps, takerFeeRatePct, minFeeGBP float64) float64 {
	if maxEffFeeBps <= 0 {
		return math.Inf(1)
	}
	takerBps := takerFeeRatePct * 10000.0
	if takerBps > maxEffFeeBps {
		return math.Inf(1)
	}
	if minFeeGBP <= 0 {
		// No absolute fee; any notional is fine (given taker_bps <= cap).
		return 0
	}
	// Solve: (minFeeGBP / notional) * 10_000 <= maxEffFeeBps  -> notional >= minFeeGBP * 10_000 / maxEffFeeBps
	return (minFeeGBP * 10000.0) / maxEffFeeBps
}

// CheckTradeNotionalByFee validates a planned trade size at execPx against the fee guard.
// Set maker=true to use maker fee rate; false to use taker.
// Returns (ok, effectiveBps, minNotionalRequired, reason).
func CheckTradeNotionalByFee(execPx, baseSize float64, maker bool) (bool, float64, float64, string) {
	if execPx <= 0 || baseSize <= 0 {
		return false, math.Inf(1), 0, "zero px/size"
	}
	notional := execPx * baseSize
	minFee := MinFeeGBP()
	var rate float64
	if maker {
		rate = MakerFeeRatePct()
	} else {
		rate = TakerFeeRatePct()
	}
	eff := EffectiveFeeBps(notional, rate, minFee)
	target := MaxEffectiveFeeBPS()
	minReq := MinNotionalForTargetBps(target, rate, minFee)
	minReq = math.Max(minReq, MinTradeGBP())
	if eff > target {
		return false, eff, minReq, "effective fee bps too high; size below min notional"
	}
	return true, eff, minReq, ""
}

// PriceBandForMaker returns a post-only safe limit price within the spread.
// - For BUY: price <= bestBid - tick and biased toward mid by 25% of spread.
// - For SELL: price >= bestAsk + tick and biased toward mid by 25% of spread.
// Rounds to the given tick (e.g., 0.01 for GBP).
func PriceBandForMaker(bestBid, bestAsk, mid float64, isBuy bool, tick float64) float64 {
	if tick <= 0 {
		tick = 0.01
	}
	spread := bestAsk - bestBid
	if spread < 0 {
		spread = 0
	}
	if mid <= 0 {
		mid = (bestAsk + bestBid) / 2
	}
	if isBuy {
		ideal := mid - 0.25*spread
		limit := math.Min(ideal, bestBid-tick)
		return RoundDown(limit, tick)
	}
	ideal := mid + 0.25*spread
	limit := math.Max(ideal, bestAsk+tick)
	return RoundUp(limit, tick)
}
