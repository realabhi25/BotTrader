package strategy

import (
	"BotTrader/datastructures"
	"BotTrader/utils"
	"log/slog"
	"math"
	"time"
)

/* -------------------------
   Local, package-private helpers
-------------------------- */

func bbCloses(cs []datastructures.Candle) []float64 {
	out := make([]float64, len(cs))
	for i := range cs {
		out[i] = cs[i].Close
	}
	return out
}

func bbSMA(x []float64, n int) []float64 {
	out := make([]float64, len(x))
	if n <= 1 || len(x) == 0 {
		copy(out, x)
		return out
	}
	sum := 0.0
	for i := 0; i < len(x); i++ {
		sum += x[i]
		if i >= n {
			sum -= x[i-n]
		}
		if i >= n-1 {
			out[i] = sum / float64(n)
		}
	}
	return out
}

func bbRollingStd(x []float64, n int, mean []float64) []float64 {
	out := make([]float64, len(x))
	if n <= 1 || len(x) == 0 || len(mean) != len(x) {
		return out
	}
	for i := range x {
		if i < n-1 {
			continue
		}
		m := mean[i]
		if m == 0 || math.IsNaN(m) || math.IsInf(m, 0) {
			continue
		}
		sum := 0.0
		for k := i - n + 1; k <= i; k++ {
			d := x[k] - m
			sum += d * d
		}
		out[i] = math.Sqrt(sum / float64(n))
	}
	return out
}

// bbBands returns mid/upper/lower/std.
func bbBands(closes []float64, n int, k float64) (mid, up, lo, std []float64) {
	mid = bbSMA(closes, n)
	std = bbRollingStd(closes, n, mid)
	up = make([]float64, len(closes))
	lo = make([]float64, len(closes))
	for i := range closes {
		if !(std[i] > 0) || math.IsNaN(mid[i]) || math.IsInf(mid[i], 0) {
			continue
		}
		up[i] = mid[i] + k*std[i]
		lo[i] = mid[i] - k*std[i]
	}
	return
}

// BBandsZ derives z-score and band width% from bbBands.
func BBandsZ(closes []float64, n int, k float64) (mid, up, lo, std, z, width []float64) {
	mid, up, lo, std = bbBands(closes, n, k)
	L := len(closes)
	z = make([]float64, L)
	width = make([]float64, L)
	for i := 0; i < L; i++ {
		if std[i] > 0 {
			z[i] = (closes[i] - mid[i]) / std[i]
		}
		if mid[i] > 0 {
			width[i] = (up[i] - lo[i]) / mid[i]
		}
	}
	return
}

/* -------------------------
   Bollinger overlay decision
-------------------------- */

// BandScalperDecision overlays a Bollinger-band re-entry strategy.
// Returns (decision, overrideCore). When overrideCore==true, the caller may
// replace/arbitrate the core decision with this one.
func BandScalperDecision(
	cs []datastructures.Candle,
	j int,
	heldSize float64,
	entryPrice float64,
	execPx float64,
	equityGBP float64,
	baseInc float64,
	quoteInc float64,
	feePct float64,
	slipPct float64,
	effectiveUp *bool, // trend gate from main
	obi, ti float64, // imbalance gates
) (datastructures.Decision, bool) {

	// Feature flags
	if !utils.GetenvBool("BAND_SCALPER_ON", false) && !utils.GetenvBool("BAND_SCOUT_ON", false) {
		return datastructures.Decision{Signal: datastructures.Hold, Reason: "band_off"}, false
	}

	// Params
	bandLen := int(utils.GetenvFloat("BAND_LEN", 20))
	k := utils.GetenvFloat("BAND_K", 2.0)
	bandADXMax := utils.GetenvFloat("BAND_ADX_MAX", 28.0)
	bandSlopeMax := utils.GetenvFloat("BAND_SLOPE_MAX_BPS", 3.0)
	bandWidthMax := utils.GetenvFloat("BAND_WIDTH_MAX", 0.030)
	zBuy := utils.GetenvFloat("BAND_Z_BUY", -0.9)

	bandScoutOn := utils.GetenvBool("BAND_SCOUT_ON", false)
	bandScoutADXMax := utils.GetenvFloat("BAND_SCOUT_ADX_MAX", 32.0)
	zBuyScout := utils.GetenvFloat("BAND_SCOUT_Z_BUY", -1.2)

	riskFrac := utils.GetenvFloat("RISK_FRAC_BAND", 0.0009)
	riskFracScout := utils.GetenvFloat("RISK_FRAC_BAND_SCOUT", 0.0006)
	confirmReenter := utils.GetenvBool("BAND_CONFIRM_REENTER", true)

	// Exit gating by uPnL
	minUPnLGBP := utils.GetenvFloat("BAND_MIN_UPNL_GBP", 2.0)
	minUPnLR := utils.GetenvFloat("BAND_MIN_UPNL_R", 0.6)

	// Imbalance gates (entries only)
	imbMinTI := utils.GetenvFloat("IMB_TI_MIN_BUY", 0.15)
	imbMinOBI := utils.GetenvFloat("IMB_OBI_MIN_BUY", 0.00)

	// Indicators
	closes := bbCloses(cs)
	ema12 := EMA(closes, int(utils.GetenvFloat("EMA_FAST_LEN", 12)))
	// ema26 := EMA(closes, int(utils.GetenvFloat("EMA_SLOW_LEN", 26)))
	atr := ATR(cs, int(utils.GetenvFloat("ATR_LEN", 14)))
	adx, _, _ := DMI(cs, int(utils.GetenvFloat("ATR_LEN", 14)))
	_, up, lo, std, z, width := BBandsZ(closes, bandLen, k)

	if j <= 0 || j >= len(cs) {
		return datastructures.Decision{Signal: datastructures.Hold, Reason: "band_bounds"}, false
	}
	if !(execPx > 0 && atr[j] > 0 && std[j] > 0) {
		return datastructures.Decision{Signal: datastructures.Hold, Reason: "band_inputs"}, false
	}

	emaSlope := EmaSlopeBps(ema12, closes, j)

	// ------------- FLAT → ENTRY (mean-reversion from lower band) -------------
	if heldSize <= 0 {
		// Trend gate (avoid buying mean-reversion in a downtrend)
		if !*effectiveUp {
			return datastructures.Decision{Signal: datastructures.Hold, Reason: "band_downtrend"}, false
		}
		// Imbalance gate (need some buyer pressure)
		if !(ti >= imbMinTI && obi >= imbMinOBI) {
			return datastructures.Decision{Signal: datastructures.Hold, Reason: "band_imbalance_gate"}, false
		}

		// NEW: ATR% regime specifically for band scalper (calm-to-moderate preferred)
		// if !dynamicBandATRRegimeOK(atr[j], execPx, adx[j], width[j]) {
		// 	return datastructures.Decision{Signal: datastructures.Hold, Reason: "band_atr_regime"}, false
		// }

		wasBelow := cs[j-1].Close < lo[j-1]
		reentered := execPx >= lo[j]
		if cs[j].Low <= lo[j] {
			slog.Info("BAND pierced lower",
				"time", cs[j].Time.UTC().Format(time.RFC3339),
				"low", cs[j].Low, "lower", lo[j],
				"close", cs[j].Close, "execPx", execPx,
				"z", z[j], "width", width[j],
			)
		}

		adxCap := bandADXMax
		if bandScoutOn {
			adxCap = bandScoutADXMax
		}

		widthOK := width[j] > 0 && width[j] <= bandWidthMax
		adxOK := adx[j] <= adxCap
		slopeOK := emaSlope <= bandSlopeMax

		if widthOK && adxOK && slopeOK && reentered && (wasBelow || z[j] <= zBuy || (bandScoutOn && z[j] <= zBuyScout)) {
			// Stop one ATR below price (rounded up)
			stop := execPx - utils.GetenvFloat("TRAIL_ENTRY_ATR_MULT", 1.1)*atr[j]
			stop = utils.RoundUp(stop, quoteInc)
			if !(stop > 0 && stop < execPx) {
				return datastructures.Decision{Signal: datastructures.Hold, Reason: "band_bad_stop"}, false
			}
			riskPerUnit := execPx - stop
			if !(riskPerUnit > 0) {
				return datastructures.Decision{Signal: datastructures.Hold, Reason: "band_bad_risk"}, false
			}

			// Size — conservative
			size := (equityGBP * riskFrac) / riskPerUnit
			if bandScoutOn && wasBelow && z[j] <= zBuyScout {
				size = (equityGBP * riskFracScout) / riskPerUnit
			}
			size = utils.RoundDown(math.Max(0, size), baseInc)
			if size <= 0 {
				return datastructures.Decision{Signal: datastructures.Hold, Reason: "band_size_below_min"}, false
			}

			slog.Info("BAND buy",
				"z", z[j], "width", width[j], "adx", adx[j], "emaSlope_bps", emaSlope,
				"wasBelow", wasBelow, "reentered", reentered, "stop", stop, "size", size,
				"ti", ti, "obi", obi,
			)
			return datastructures.Decision{
				Signal: datastructures.Buy,
				Size:   size,
				Stop:   stop,
				Reason: "band_buy_imb",
			}, true
		}
		return datastructures.Decision{Signal: datastructures.Hold, Reason: "band_no_entry"}, false
	}

	// ------------- HOLDING → optional exits around upper band -------------
	// uPnL & R multiple for gating exits
	var uPnLQuote float64
	if entryPrice > 0 && heldSize > 0 {
		uPnLQuote = (execPx - entryPrice) * heldSize
	}
	riskPerUnit := utils.GetenvFloat("TRAIL_ENTRY_ATR_MULT", 1.1) * atr[j]
	rMult := math.NaN()
	if riskPerUnit > 0 && entryPrice > 0 {
		rMult = (execPx - entryPrice) / riskPerUnit
	}
	allowExitByPnL := func() bool {
		ok := true
		if minUPnLGBP > 0 {
			ok = ok && (uPnLQuote >= minUPnLGBP)
		}
		if minUPnLR > 0 && !math.IsNaN(rMult) {
			ok = ok && (rMult >= minUPnLR)
		}
		return ok
	}

	wasAbove := cs[j-1].Close > up[j-1]
	reenteredBelow := execPx <= up[j]
	if cs[j].High >= up[j] {
		slog.Info("BAND pierced upper",
			"time", cs[j].Time.UTC().Format(time.RFC3339),
			"high", cs[j].High, "upper", up[j],
			"close", cs[j].Close, "execPx", execPx,
			"z", z[j], "width", width[j],
		)
	}

	// 1) clean re-entry at upper band (full exit), gated by uPnL if configured
	if confirmReenter && wasAbove && reenteredBelow {
		if allowExitByPnL() {
			return datastructures.Decision{
				Signal: datastructures.Exit,
				Size:   heldSize,
				Reason: "band_exit_upper",
			}, true
		}
		// not enough profit → let core trail handle it
		return datastructures.Decision{Signal: datastructures.Hold, Size: heldSize, Reason: "band_exit_blocked_min_upnl"}, false
	}

	// 2) optional overbought partial TP (z-threshold), also gated by uPnL
	zSell := utils.GetenvFloat("BAND_Z_SELL", 0.8)
	exitAdxMax := utils.GetenvFloat("BAND_EXIT_ADX_MAX", 28.0)
	exitSlopeMax := utils.GetenvFloat("BAND_EXIT_SLOPE_MAX_BPS", 3.0)
	if z[j] >= zSell &&
		width[j] <= bandWidthMax &&
		adx[j] <= exitAdxMax &&
		emaSlope <= exitSlopeMax {

		if allowExitByPnL() {
			tpFrac := utils.GetenvFloat("BAND_TP_FRAC", 0.5)
			if tpFrac > 0.8 {
				tpFrac = 0.8
			}
			size := utils.RoundDown(heldSize*tpFrac, baseInc)
			if size > 0 {
				return datastructures.Decision{
					Signal: datastructures.Exit,
					Size:   size,
					Reason: "band_tp_z",
				}, true
			}
		}
	}

	// default hold (overlay didn’t override)
	return datastructures.Decision{Signal: datastructures.Hold, Reason: "band_hold"}, false
}
