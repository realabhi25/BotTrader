package strategy

import (
	"BotTrader/datastructures"
	"BotTrader/utils"
	"math"
	"strconv"
)

// small env helpers (use your existing utils)
func getenvInt(key string, def int) int {
	if s := utils.Getenv(key, ""); s != "" {
		if v, err := strconv.Atoi(s); err == nil {
			return v
		}
	}
	return def
}

/* ===================== indicators ===================== */

// --- Wilder’s RMA helper (α = 1/n), seeded with SMA(n) ---
func rma(x []float64, n int) []float64 {
	out := make([]float64, len(x))
	if n <= 1 || len(x) == 0 {
		copy(out, x)
		return out
	}
	m := n
	if m > len(x) {
		m = len(x)
	}
	sum := 0.0
	for i := 0; i < m; i++ {
		sum += x[i]
	}
	out[m-1] = sum / float64(m)
	alpha := 1.0 / float64(n)
	for i := m; i < len(x); i++ {
		out[i] = out[i-1] + alpha*(x[i]-out[i-1])
	}
	return out
}

// --- EMA (standard, fine as-is) ---
func EMA(x []float64, n int) []float64 {
	out := make([]float64, len(x))
	if n <= 1 || len(x) == 0 {
		copy(out, x)
		return out
	}
	k := 2.0 / float64(n+1)
	out[0] = x[0]
	for i := 1; i < len(x); i++ {
		if math.IsNaN(x[i]) || math.IsInf(x[i], 0) || math.IsNaN(out[i-1]) || math.IsInf(out[i-1], 0) {
			out[i] = out[i-1]
			continue
		}
		out[i] = k*x[i] + (1.0-k)*out[i-1]
	}
	return out
}

// --- ATR (Wilder) ---
func ATR(cs []datastructures.Candle, n int) []float64 {
	out := make([]float64, len(cs))
	if len(cs) == 0 || n < 1 {
		return out
	}
	tr := make([]float64, len(cs))
	for i := range cs {
		if i == 0 {
			tr[i] = cs[i].High - cs[i].Low
		} else {
			h, l, pc := cs[i].High, cs[i].Low, cs[i-1].Close
			a := h - l
			b := math.Abs(h - pc)
			c := math.Abs(l - pc)
			tr[i] = math.Max(a, math.Max(b, c))
		}
	}
	// Wilder’s ATR is an RMA of TR
	return rma(tr, n)
}

// --- DMI/ADX (Wilder) ---
func DMI(cs []datastructures.Candle, n int) ([]float64, []float64, []float64) {
	L := len(cs)
	if L == 0 || n < 1 {
		return []float64{}, []float64{}, []float64{}
	}

	tr := make([]float64, L)
	plusDM := make([]float64, L)
	minusDM := make([]float64, L)
	// seed TR[0] like ATR does
	tr[0] = cs[0].High - cs[0].Low

	for i := 1; i < L; i++ {
		up := cs[i].High - cs[i-1].High
		down := cs[i-1].Low - cs[i].Low

		if up > down && up > 0 {
			plusDM[i] = up
		}
		if down > up && down > 0 {
			minusDM[i] = down
		}

		a := cs[i].High - cs[i].Low
		b := math.Abs(cs[i].High - cs[i-1].Close)
		c := math.Abs(cs[i].Low - cs[i-1].Close)
		tr[i] = math.Max(a, math.Max(b, c))
	}

	// Wilder smoothing (RMA) on components
	trRMA := rma(tr, n)           // smoothed TR (average)
	plusDMRMA := rma(plusDM, n)   // smoothed +DM (average)
	minusDMRMA := rma(minusDM, n) // smoothed -DM (average)

	plusDI := make([]float64, L)
	minusDI := make([]float64, L)
	dx := make([]float64, L)

	for i := 0; i < L; i++ {
		if trRMA[i] <= 0 {
			continue
		}
		plusDI[i] = 100.0 * (plusDMRMA[i] / trRMA[i])
		minusDI[i] = 100.0 * (minusDMRMA[i] / trRMA[i])
		den := plusDI[i] + minusDI[i]
		if den > 0 {
			dx[i] = 100.0 * math.Abs(plusDI[i]-minusDI[i]) / den
		}
	}

	// ADX is RMA of DX (not EMA)
	adx := rma(dx, n)
	return adx, plusDI, minusDI
}

// --- RSI (Wilder) ---
func RSI(closes []float64, n int) []float64 {
	out := make([]float64, len(closes))
	if n <= 1 || len(closes) == 0 {
		return out
	}

	// Seed with n-period averages of gains/losses
	gain := 0.0
	loss := 0.0
	limit := n
	if limit >= len(closes) {
		limit = len(closes) - 1
	}
	for i := 1; i <= limit; i++ {
		d := closes[i] - closes[i-1]
		if d > 0 {
			gain += d
		} else {
			loss -= d
		}
	}
	avgGain := gain / float64(n)
	avgLoss := loss / float64(n)

	// First RSI (at index = n) based on seeded averages
	if len(closes) > n {
		if avgLoss == 0 {
			out[n] = 100.0
		} else {
			rs := avgGain / avgLoss
			out[n] = 100.0 - (100.0 / (1.0 + rs))
		}
	}

	// Wilder’s smoothing onwards
	for i := n + 1; i < len(closes); i++ {
		d := closes[i] - closes[i-1]
		g, l := 0.0, 0.0
		if d > 0 {
			g = d
		} else {
			l = -d
		}
		avgGain = (avgGain*float64(n-1) + g) / float64(n)
		avgLoss = (avgLoss*float64(n-1) + l) / float64(n)

		if avgLoss == 0 {
			out[i] = 100.0
		} else {
			rs := avgGain / avgLoss
			out[i] = 100.0 - (100.0 / (1.0 + rs))
		}
	}
	return out
}

// --- MVWAP (rolling n-bar typical-price VWAP) ---
func MVWAP(cs []datastructures.Candle, n int) []float64 {
	out := make([]float64, len(cs))
	if n <= 1 || len(cs) == 0 {
		return out
	}

	num := 0.0 // sum(typ*vol) over window
	den := 0.0 // sum(vol) over window

	for i := 0; i < len(cs); i++ {
		typ := (cs[i].High + cs[i].Low + cs[i].Close) / 3.0
		vol := cs[i].Volume

		// add current bar
		num += typ * vol
		den += vol

		// drop bar i-n (so window length is at most n)
		if i >= n {
			typOld := (cs[i-n].High + cs[i-n].Low + cs[i-n].Close) / 3.0
			volOld := cs[i-n].Volume
			num -= typOld * volOld
			den -= volOld
		}

		// compute after maintaining a window of up to n bars
		if den > 0 {
			out[i] = num / den
		}
	}
	return out
}

func extractCloses(cs []datastructures.Candle) []float64 {
	out := make([]float64, len(cs))
	for i := range cs {
		out[i] = cs[i].Close
	}
	return out
}

func isFinite(x float64) bool { return !math.IsNaN(x) && !math.IsInf(x, 0) }

/* ===================== slope logic ===================== */

// slope (bps per bar) of EMA vs closes at index j (one-bar delta)
func EmaSlopeBps(ema, closes []float64, j int) float64 {
	if j < 1 || j >= len(ema) || j >= len(closes) {
		return 0
	}
	px := closes[j]
	if !(px > 0) || math.IsNaN(px) || math.IsInf(px, 0) {
		return 0
	}
	d := ema[j] - ema[j-1]
	if math.IsNaN(d) || math.IsInf(d, 0) {
		return 0
	}
	return 10000.0 * d / px
}

// Adaptive slope threshold in bps/bar using envs:
// SLOPE_BPS_BASE_CONFIRM, SLOPE_BPS_BASE_SCOUT, CONFIRM_ADX_MIN,
// SLOPE_BPS_ATR_REF, SLOPE_BPS_ADX_REF, SLOPE_BPS_MIN, SLOPE_BPS_MAX
func AdaptiveSlopeThresholdBps(atrPct, adx float64) float64 {
	baseConfirm := utils.GetenvFloat("SLOPE_BPS_BASE_CONFIRM", 1.5)
	baseScout := utils.GetenvFloat("SLOPE_BPS_BASE_SCOUT", 3.0)
	adxMinConf := utils.GetenvFloat("CONFIRM_ADX_MIN", 20.0)

	// choose base by ADX regime
	base := baseScout
	if adx >= adxMinConf {
		base = baseConfirm
	}

	atrRef := utils.GetenvFloat("SLOPE_BPS_ATR_REF", 0.004)
	adxRef := utils.GetenvFloat("SLOPE_BPS_ADX_REF", 25.0)

	// sanitize inputs (fail closed)
	if math.IsNaN(atrPct) || math.IsInf(atrPct, 0) || atrPct < 0 {
		atrPct = 0
	}
	if math.IsNaN(adx) || math.IsInf(adx, 0) || adx < 0 {
		adx = 0
	}

	// volatility scaling: higher ATR ⇒ higher required slope
	atrMult := 1.0
	if atrRef > 0 {
		atrMult = 1 + 0.6*((atrPct/atrRef)-1)
	}

	// trend-strength scaling: higher ADX ⇒ allow lower slope
	adxMult := 1.0
	if adxRef > 0 {
		adxMult = 1 - 0.4*((adx-adxRef)/adxRef)
	}

	// clamps (keep behavior stable)
	if atrMult < 0.6 {
		atrMult = 0.6
	}
	if atrMult > 1.6 {
		atrMult = 1.6
	}
	if adxMult < 0.7 {
		adxMult = 0.7
	}
	if adxMult > 1.3 {
		adxMult = 1.3
	}

	th := base * atrMult * adxMult
	minTh := utils.GetenvFloat("SLOPE_BPS_MIN", 0.8)
	maxTh := utils.GetenvFloat("SLOPE_BPS_MAX", 5.0)
	if th < minTh {
		th = minTh
	}
	if th > maxTh {
		th = maxTh
	}
	return th
}

// EmaSlopeOkAdaptive — compatibility helper used by main.go
func EmaSlopeOkAdaptive(ema []float64, closes []float64, idx int, atrPct, adx float64) bool {
	slope := EmaSlopeBps(ema, closes, idx)
	th := AdaptiveSlopeThresholdBps(atrPct, adx)
	return slope >= th
}

func confirmGuardsOK(vwapBps, cap, diGap, diMin, rsi, rsiMax float64) bool {
	return isFinite(vwapBps) && vwapBps <= cap &&
		isFinite(diGap) && diGap >= diMin &&
		isFinite(rsi) && rsi <= rsiMax
}

/* ===================== core decision ===================== */
func DecideTradeAtPrice(
	candles []datastructures.Candle,
	equityGBP, feePct, slipPct, heldSize, heldStop, execPx, markPx, entryPrice float64,
	baseInc, quoteInc, quoteMin float64, trendGateOverride *bool,
	obi, ti float64,
) (datastructures.Decision, error) {

	// ---- Windows / params ----
	emaFastLen := int(utils.GetenvFloat("EMA_FAST_LEN", 12))
	emaSlowLen := int(utils.GetenvFloat("EMA_SLOW_LEN", 26))
	rsiLen := int(utils.GetenvFloat("RSI_LEN", 14))
	atrLen := int(utils.GetenvFloat("ATR_LEN", 14))

	adxMin := utils.GetenvFloat("CONFIRM_ADX_MIN", 15.0)

	// ATR sanity window - used for static ATR calculation. Replaced with dynamic ATR
	atrMin := utils.GetenvFloat("ATR_PCT_MIN", 0.0015)
	atrMax := utils.GetenvFloat("ATR_PCT_MAX", 0.0300)

	// risk sizing
	riskFrac := utils.GetenvFloat("RISK_FRAC", 0.005)

	// confirm guards
	confirmMaxVWAPbpsBase := utils.GetenvFloat("CONFIRM_MAX_VWAP_DEV_BPS", 60.0)
	confirmMinDiGap := utils.GetenvFloat("CONFIRM_MIN_DI_GAP", 0.8)
	confirmMaxRSI := utils.GetenvFloat("CONFIRM_MAX_RSI", 70.0)

	// trailing / flip (used for base trailing reference only; exit itself is PnL-gated)
	trailEntryATR := utils.GetenvFloat("TRAIL_ENTRY_ATR_MULT", 1.2)
	trailEMAMult := utils.GetenvFloat("TRAIL_EMA12_ATR_MULT", 0.8)
	flipEMAMult := utils.GetenvFloat("TRAIL_EMA26_ATR_MULT_ON_DIFLIP", 0.6)
	flipEntryATR := utils.GetenvFloat("TRAIL_ENTRY_ATR_MULT_ON_DIFLIP", 1.0)
	diFlipAdxMin := utils.GetenvFloat("TRAIL_DIFLIP_ADX_MIN", 20.0)

	// imbalance gates (entries only)
	imbMinTI := utils.GetenvFloat("IMB_TI_MIN_BUY", 0.15)
	imbMinOBI := utils.GetenvFloat("IMB_OBI_MIN_BUY", 0.00)

	// -------- PnL gates (core) --------
	coreMinUPnLGBP := utils.GetenvFloat("CORE_MIN_UPNL_GBP", -1) // -1 = not set
	coreMinUPnLR := utils.GetenvFloat("CORE_MIN_UPNL_R", -1)
	// Fallback to band scalper knobs if core knobs are unset
	if coreMinUPnLGBP < 0 {
		coreMinUPnLGBP = utils.GetenvFloat("BAND_MIN_UPNL_GBP", 0.0)
	}
	if coreMinUPnLR < 0 {
		coreMinUPnLR = utils.GetenvFloat("BAND_MIN_UPNL_R", 0.0)
	}

	n := len(candles)
	if n < emaSlowLen+2 {
		return datastructures.Decision{Signal: datastructures.Hold, Reason: "not_enough_candles"}, nil
	}
	j := n - 1

	// ---- Indicators ----
	closes := extractCloses(candles)
	ema12 := EMA(closes, emaFastLen)
	ema26 := EMA(closes, emaSlowLen)
	rsi14 := RSI(closes, rsiLen)
	atr14 := ATR(candles, atrLen)
	adx, diPlus, diMinus := DMI(candles, atrLen)
	mvwap32 := MVWAP(candles, 32)

	ema12v, ema26v := ema12[j], ema26[j]
	rsiNow := rsi14[j]
	atrNow := atr14[j]
	adxNow := adx[j]
	diP, diM := diPlus[j], diMinus[j]
	vwapNow := mvwap32[j]

	// Uptrend definition (EMA12 > EMA26 and ADX >= min) unless overridden
	uptrend := !(math.IsNaN(ema12v) || math.IsNaN(ema26v) || math.IsNaN(adxNow)) &&
		ema12v > ema26v && adxNow >= adxMin
	if trendGateOverride != nil {
		uptrend = *trendGateOverride
	}

	// Volatility regime
	atrPct := 0.0
	if execPx > 0 && atrNow > 0 {
		atrPct = atrNow / execPx
	}

	//static atr calculation
	volOK := atrPct >= atrMin && atrPct <= atrMax

	// Dynamic ATR Calculation
	// volOK := dynamicATRRegimeOK(atrNow, execPx, adxNow, EmaSlopeBps(ema12, closes, j), AdaptiveSlopeThresholdBps(atrPct, adxNow))

	// DI alignment and gap
	diAligned := (diP > diM)
	diGapNow := diP - diM

	// VWAP deviation in bps
	vwapBps := 0.0
	if vwapNow > 0 && execPx > 0 {
		vwapBps = 10000.0 * math.Abs(execPx-vwapNow) / execPx
	}

	// EMA12 slope (bps/bar) with adaptive threshold
	emaSlopeOK := EmaSlopeOkAdaptive(ema12, closes, j, atrPct, adxNow)

	// =================== HOLDING → manage position ===================
	if heldSize > 0 && entryPrice > 0 {
		// Compute a reference trail (still useful to raise stop in state elsewhere)
		baseTrail := math.Max(entryPrice-trailEntryATR*atrNow, ema12v-trailEMAMult*atrNow)
		baseTrail = utils.RoundUp(baseTrail, quoteInc)

		stopOut := heldStop
		if stopOut <= 0 || baseTrail > stopOut {
			stopOut = baseTrail
		}
		// DI flip with decent ADX -> tighten suggested trail reference
		if diM > diP && adxNow >= diFlipAdxMin {
			flipTrail := math.Max(ema26v-flipEMAMult*atrNow, entryPrice-flipEntryATR*atrNow)
			flipTrail = utils.RoundDown(flipTrail, quoteInc)
			if flipTrail > stopOut {
				stopOut = flipTrail
			}
		}

		// ---------- NEW: PnL gate ----------
		// We only EXIT/SELL when min PnL is reached (GBP and/or R multiple).
		var uPnLGBP float64
		uPnLGBP = (markPx - entryPrice) * heldSize // use current mark
		// risk-per-unit (approx the entry trailing risk)
		riskPerUnit := trailEntryATR * atrNow
		rMult := math.NaN()
		if riskPerUnit > 0 {
			rMult = (markPx - entryPrice) / riskPerUnit
		}

		allowExit := func() bool {
			ok := true
			if coreMinUPnLGBP > 0 {
				ok = ok && (uPnLGBP >= coreMinUPnLGBP)
			}
			if coreMinUPnLR > 0 && !math.IsNaN(rMult) {
				ok = ok && (rMult >= coreMinUPnLR)
			}
			return ok
		}()

		// Previous logic would exit on bearish triplet; now we require PnL too.
		bearishTriplet := (vwapNow > 0 && markPx < vwapNow) &&
			(ema12v < ema26v) &&
			(diM > diP)

		if bearishTriplet && allowExit {
			return datastructures.Decision{
				Signal: datastructures.Exit,
				Size:   heldSize,
				Stop:   stopOut,
				Reason: "bearish_triplet_pnl_ok",
			}, nil
		}

		// Default: HOLD (even if bearish) until PnL gate is satisfied.
		return datastructures.Decision{
			Signal: datastructures.Hold,
			Stop:   stopOut, // pass along a safer trail if higher
			Reason: "hold_trailing_pnl_gate",
		}, nil
	}

	// =================== FLAT → consider long entry ===================
	if !uptrend {
		return datastructures.Decision{Signal: datastructures.Hold, Reason: "trend_gate"}, nil
	}

	if !volOK {
		return datastructures.Decision{Signal: datastructures.Hold, Reason: "atr_regime"}, nil
	}
	if !emaSlopeOK {
		return datastructures.Decision{Signal: datastructures.Hold, Reason: "slope_gate"}, nil
	}
	if !(confirmGuardsOK(vwapBps, confirmMaxVWAPbpsBase, diGapNow, confirmMinDiGap, rsiNow, confirmMaxRSI) && diAligned) {
		return datastructures.Decision{Signal: datastructures.Hold, Reason: "confirm_guards"}, nil
	}
	// Order-flow imbalance gate for entries
	if !(ti >= imbMinTI && obi >= imbMinOBI) {
		return datastructures.Decision{Signal: datastructures.Hold, Reason: "imbalance_buy_gate"}, nil
	}

	// Stop and size
	stop := execPx - trailEntryATR*atrNow
	stop = utils.RoundUp(stop, quoteInc)
	if !(stop > 0 && stop < execPx) {
		return datastructures.Decision{Signal: datastructures.Hold, Reason: "bad_stop"}, nil
	}
	riskPerUnit := execPx - stop
	if !(riskPerUnit > 0) {
		return datastructures.Decision{Signal: datastructures.Hold, Reason: "bad_rpu"}, nil
	}

	size := utils.RoundDown((equityGBP*riskFrac)/riskPerUnit, baseInc)
	if size <= 0 || execPx*size < math.Max(quoteMin, 1e-9) {
		return datastructures.Decision{Signal: datastructures.Hold, Reason: "size_below_min"}, nil
	}

	return datastructures.Decision{
		Signal: datastructures.Buy,
		Size:   size,
		Stop:   stop,
		Reason: "confirm_buy_imb",
	}, nil
}

// ----- light helpers / pass-throughs to your utils -----

func ExtractCloses(cs []datastructures.Candle) []float64 { return extractCloses(cs) }

// ===== Breakout / Pullback detectors =====

// highest high / lowest low helpers over a lookback
func highestHigh(cs []datastructures.Candle, start, end int) float64 {
	h := math.NaN()
	for i := start; i <= end; i++ {
		if i < 0 || i >= len(cs) {
			continue
		}
		if !isFinite(cs[i].High) {
			continue
		}
		if !isFinite(h) || cs[i].High > h {
			h = cs[i].High
		}
	}
	return h
}
func lowestLow(cs []datastructures.Candle, start, end int) float64 {
	l := math.NaN()
	for i := start; i <= end; i++ {
		if i < 0 || i >= len(cs) {
			continue
		}
		if !isFinite(cs[i].Low) {
			continue
		}
		if !isFinite(l) || cs[i].Low < l {
			l = cs[i].Low
		}
	}
	return l
}

// Was the tape in a narrow consolidation recently? (ATR% below a small threshold for M of the last N bars)
func wasConsolidatingATR(cs []datastructures.Candle, atr []float64, j, n, need int, thrPct float64) bool {
	if j < 0 || j >= len(cs) || len(atr) != len(cs) {
		return false
	}
	cnt := 0
	for i := j - n + 1; i <= j; i++ {
		if i < 1 {
			continue
		}
		execPx := cs[i].Close
		if !(execPx > 0 && isFinite(atr[i])) {
			continue
		}
		atrPct := atr[i] / execPx
		if atrPct <= thrPct {
			cnt++
		}
	}
	return cnt >= need
}
