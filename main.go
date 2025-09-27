// ==========================
// FILE: main.go (fixed)
// ==========================
package main

import (
	// "BotTrader/state"
	"BotTrader/accounts"
	"BotTrader/candles"
	"BotTrader/datastructures"
	"BotTrader/execution"
	"BotTrader/orders"
	"BotTrader/product"
	"BotTrader/risk"
	"BotTrader/state"
	"BotTrader/strategy"
	"BotTrader/utils"
	"context"
	"fmt"
	"log/slog"
	"math"
	"os"
	"os/signal"
	"sort"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"time"

	"github.com/joho/godotenv"
)

// -------- env helpers / config --------

func getenv(key, def string) string {
	if v := os.Getenv(key); v != "" {
		return v
	}
	return def
}

type Config struct {
	ProductID    string
	Granularity  string
	CandleLimit  int
	MakerTTL     time.Duration
	ExitMakerTTL time.Duration
	LossGuardPct float64
	StatePath    string
	PrintDIAG    bool
}

func loadConfig() Config {
	pi := getenv("PRODUCT_ID", "ETH-GBP")
	gr := getenv("GRANULARITY", "FIVE_MINUTE")

	maxBuckets := 350
	if v := getenv("COINBASE_MAX_BUCKETS", "350"); v != "" {
		if n, err := strconv.Atoi(v); err == nil && n > 0 {
			maxBuckets = n
		}
	}
	cl := maxBuckets
	if v := getenv("CANDLE_LIMIT", strconv.Itoa(maxBuckets)); v != "" {
		if n, err := strconv.Atoi(v); err == nil && n >= 50 {
			if n > maxBuckets {
				n = maxBuckets
			}
			cl = n
		}
	}

	mttl := 25 * time.Second
	if v := getenv("MAKER_TTL", "25s"); v != "" {
		if d, err := time.ParseDuration(v); err == nil && d > 0 {
			mttl = d
		}
	}
	emttl := 1 * time.Second
	if v := getenv("EXIT_MAKER_TTL", "1s"); v != "" {
		if d, err := time.ParseDuration(v); err == nil && d > 0 {
			emttl = d
		}
	}

	loss := 0.05
	if v := getenv("LOSS_GUARD_PCT", "0.05"); v != "" {
		if f, err := strconv.ParseFloat(v, 64); err == nil && f >= 0 {
			loss = f
		}
	}

	// sp := getenv("STATE_PATH", state.DefaultStatePath)
	printDiag := strings.ToLower(getenv("PRINT_DIAG", "true")) != "false"

	return Config{
		ProductID:    pi,
		Granularity:  gr,
		CandleLimit:  cl,
		MakerTTL:     mttl,
		ExitMakerTTL: emttl,
		LossGuardPct: loss,
		// StatePath:    sp,
		PrintDIAG: printDiag,
	}
}

// -------- small helpers --------

func roundDown(x, step float64) float64 {
	if step <= 0 {
		return x
	}
	n := math.Floor(x/step + 1e-12)
	return n * step
}

func snapshotBalances() (ethAvail, ethHold, gbpAvail float64) {
	ma := accounts.ListAccounts()
	for _, a := range ma.Accounts {
		switch a.Currency {
		case "GBP":
			if a.AvailableBalance.Value != "" {
				if v, err := strconv.ParseFloat(a.AvailableBalance.Value, 64); err == nil {
					gbpAvail = v
				}
			}
		case "ETH", "ETH2", "BTC":
			if a.AvailableBalance.Value != "" {
				if v, err := strconv.ParseFloat(a.AvailableBalance.Value, 64); err == nil {
					ethAvail += v
				}
			}
			if a.Hold.Value != "" {
				if h, err := strconv.ParseFloat(a.Hold.Value, 64); err == nil {
					ethHold += h
				}
			}
		}
	}
	return
}

// // -------- tiny REST-polled book to satisfy execution.Book --------

type restBook struct {
	mu  sync.RWMutex
	bid float64
	ask float64
}

func (b *restBook) BestBid() float64 { b.mu.RLock(); defer b.mu.RUnlock(); return b.bid }
func (b *restBook) BestAsk() float64 { b.mu.RLock(); defer b.mu.RUnlock(); return b.ask }
func (b *restBook) Mid() float64 {
	b.mu.RLock()
	defer b.mu.RUnlock()
	if b.bid > 0 && b.ask > 0 {
		return (b.bid + b.ask) / 2
	}
	return 0
}
func (b *restBook) start(ctx context.Context, productID string, poll time.Duration) {
	t := time.NewTicker(poll)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-t.C:
			tkr := product.GetTicker()
			if tkr == nil {
				// optional: slog.Debug("restBook: no cached ticker yet", "product", productID)
				continue
			}
			bid, _ := strconv.ParseFloat(tkr.BestBid, 64)
			ask, _ := strconv.ParseFloat(tkr.BestAsk, 64)
			b.mu.Lock()
			if bid > 0 {
				b.bid = bid
			}
			if ask > 0 {
				b.ask = ask
			}
			b.mu.Unlock()
		}
	}
}

// -------- cooldown merge (risk ladder + daily loss guard) --------

func computeAndApplyCooldown(now time.Time, equityStart, equityNow float64, cfg Config, ps *state.PersistedState) (risk.CooldownState, bool) {
	cs := risk.ComputeCooldownState(now, equityStart, equityNow)

	// daily hard-halt if the env guard is breached
	if equityStart > 0 && equityNow > 0 {
		dd := 1.0 - (equityNow / equityStart)
		if dd >= cfg.LossGuardPct {
			midnight := time.Date(now.UTC().Year(), now.UTC().Month(), now.UTC().Day()+1, 0, 0, 0, 0, time.UTC)
			cs.HaltUntil = midnight
			cs.Notes = "daily_loss_guard"
			cs.SizeMult = 0
			cs.TTLMult = 0.5
		}
	}

	ps.ProductID = cfg.ProductID
	ps.CooldownUntil = cs.HaltUntil
	ps.CooldownStep = cs.Step
	// if err := state.SaveState(cfg.StatePath, ps); err != nil {
	// 	slog.Warn("SaveState(cooldown)", "err", err.Error())
	// }

	return cs, cs.HaltUntil.After(now)
}

// -------- TTL & maker helpers --------

/*
adaptiveMakerTTL dynamically decides how long your maker orders (post-only limit orders) should remain alive before they’re canceled/replaced with a taker fallback.
Why?
If volatility is low, you can afford to keep a maker order resting longer (to pay fewer fees).
If volatility is high, you want to reduce that time-to-live (TTL) because the market will move quickly and your order risks being left behind (so you flip to taker faster).
It also adapts based on whether the trend signal is strong and whether you are in cooldown mode.
*/
func adaptiveMakerTTL(
	base time.Duration, // your base TTL (e.g. 2s)
	atrPct float64, // volatility measured as ATR% of price
	cdMult float64, // multiplier from risk/cooldown logic
	strong bool, // if signal is strong (ADX slope etc.)
) time.Duration {
	thr1 := utils.GetenvFloat("TTL_ATR_THR1", 0.0020) // ATR% below this = calm market
	thr2 := utils.GetenvFloat("TTL_ATR_THR2", 0.0040) // ATR% above this = high volatility
	mBelow1 := utils.GetenvFloat("TTL_MULT_BELOW_THR1", 1.6)
	mBelow2 := utils.GetenvFloat("TTL_MULT_BELOW_THR2", 1.2)
	mAbove2 := utils.GetenvFloat("TTL_MULT_ABOVE_THR2", 0.8)
	strongCut := utils.GetenvFloat("TTL_STRONG_SIGNAL_CUT", 0.7)
	minTTL := utils.GetenvFloat("TTL_MIN_SECONDS", 3.0)
	maxTTL := utils.GetenvFloat("TTL_MAX_SECONDS", 30.0)
	cdMin := utils.GetenvFloat("TTL_COOLDOWN_MIN", 0.25)
	cdMax := utils.GetenvFloat("TTL_COOLDOWN_MAX", 2.0)

	f := 1.0
	switch {
	case atrPct < thr1:
		f = mBelow1
	case atrPct < thr2:
		f = mBelow2
	default:
		f = mAbove2
	}
	if strong {
		f *= strongCut
	}
	ttl := time.Duration(float64(base) * f)
	if cdMult < cdMin {
		cdMult = cdMin
	}
	if cdMult > cdMax {
		cdMult = cdMax
	}
	ttl = time.Duration(float64(ttl) * cdMult)

	minDur := time.Duration(minTTL * float64(time.Second))
	maxDur := time.Duration(maxTTL * float64(time.Second))
	if ttl < minDur {
		ttl = minDur
	}
	if ttl > maxDur {
		ttl = maxDur
	}
	return ttl
}

// adaptiveMakerBidShade returns a dynamic shading fraction for maker bids,
// based on volatility (atrPct).
func adaptiveMakerBidShade(atrPct float64) float64 {
	// Base defaults
	base := utils.GetenvFloat("MAKER_BID_SHADE_BASE", 0.00005) // 0.005%
	mid := utils.GetenvFloat("MAKER_BID_SHADE_MID", 0.0001)    // 0.01%
	high := utils.GetenvFloat("MAKER_BID_SHADE_HIGH", 0.0002)  // 0.02%

	thr1 := utils.GetenvFloat("MAKER_SHADE_ATR_THR1", 0.0020) // 0.2%
	thr2 := utils.GetenvFloat("MAKER_SHADE_ATR_THR2", 0.0040) // 0.4%

	switch {
	case atrPct < thr1:
		return base // calm → hug tighter
	case atrPct < thr2:
		return mid // medium → standard shade
	default:
		return high // volatile → step back
	}
}
func makerBuyLimitPx(anchor, tick, bestBid, atrPct float64) float64 {
	shade := adaptiveMakerBidShade(atrPct)

	if bestBid > 0 && tick > 0 {
		px := math.Floor(bestBid/tick+1e-12) * tick
		if px > 0 {
			return px
		}
	}
	if tick <= 0 {
		return anchor
	}
	return roundDown(anchor*(1.0-shade), tick)
}

// monitorTrend runs in the background and updates uptrendFlag.
// Additions in this version:
//   - DEBOUNCE (DOWN): require N consecutive "below EMA26 by buffer" checks before flipping DOWN.
//   - HYSTERESIS (UP): after a dump, require a stricter margin above EMA26 (buffer×multiplier)
//     for M consecutive checks before flipping back UP.
//
// Why:
//   - Debounce stops a single wick from flipping the regime.
//   - Hysteresis makes it easier to turn OFF on weakness than to turn back ON, so quick
//     dump→snapback sequences don't cause rapid flip-flopping.
//
// Tunables (env):
//
//	CONFIRM_ADX_MIN                float  default 15.0  // ADX floor (same as before)
//	PRICE_GUARD_ENABLE            bool   default true   // enable/disable the price guard
//	PRICE_GUARD_BUFFER_BPS        float  default 5.0    // "below slow" buffer to flip DOWN
//	PRICE_GUARD_DEBOUNCE_N        int    default 2      // DOWN: consecutive checks required
//	PRICE_GUARD_RECOVER_BPS_MULT  float  default 1.5    // UP: stricter re-entry margin = buffer * MULT
//	PRICE_GUARD_RECOVER_N         int    default 2      // UP: consecutive checks required
//	BIG_DUMP_BPS                  float  default 40.0   // for log classification only
func monitorTrend(
	ctx context.Context,
	productID string,
	granularity string,
	uptrendFlag *atomic.Bool,
) {
	// Base knobs
	adxMin := utils.GetenvFloat("CONFIRM_ADX_MIN", 15.0)
	guardOn := utils.GetenvBool("PRICE_GUARD_ENABLE", true)
	bufBps := utils.GetenvFloat("PRICE_GUARD_BUFFER_BPS", 5.0)
	bigDump := utils.GetenvFloat("BIG_DUMP_BPS", 40.0)

	// Debounce + hysteresis knobs
	debounceNDown := int(utils.GetenvFloat("PRICE_GUARD_DEBOUNCE_N", 2.0)) // N hits to flip DOWN
	recoverMult := utils.GetenvFloat("PRICE_GUARD_RECOVER_BPS_MULT", 1.5)  // UP margin = bufBps * recoverMult
	recoverNUp := int(utils.GetenvFloat("PRICE_GUARD_RECOVER_N", 2.0))     // N hits to flip UP

	// Optional: require a small EMA gap before counting a base-failure (avoid hairline-cross flips)
	emaGapDebounceBps := utils.GetenvFloat("EMA_GAP_DEBOUNCE_BPS", 1.5) // set 0 to disable

	// cadence
	ticker := time.NewTicker(10 * time.Second)
	defer ticker.Stop()

	// Debounce counters & state cache
	var belowCnt, aboveCnt, baseFailCnt int
	prev := uptrendFlag.Load()
	var prevClose float64

	// Ensure we only count once per newly CLOSED bar
	var lastBarTime time.Time

	// fetch len: enough for EMA/DMI warmup
	const needBars = 120

	for {
		select {
		case <-ctx.Done():
			return

		case <-ticker.C:
			// Pull most recent fully-closed candles
			cs, err := candles.GetCandlestickData(productID, granularity, needBars)
			if err != nil || len(cs) < 30 {
				if err != nil {
					slog.Warn("TrendMonitor: candle fetch failed", "err", err)
				}
				continue
			}
			j := len(cs) - 1

			// Process only once per newly closed bar
			barTime := cs[j].Time // <-- change to your candle's close/end timestamp field if different
			if !barTime.After(lastBarTime) {
				// Same bar as last run; skip changing counters/state to avoid "accelerating" debounce
				continue
			}
			lastBarTime = barTime

			// Indicators
			closes := strategy.ExtractCloses(cs)
			ema12 := strategy.EMA(closes, int(utils.GetenvFloat("EMA_FAST_LEN", 12)))
			ema26 := strategy.EMA(closes, int(utils.GetenvFloat("EMA_SLOW_LEN", 26)))
			adx, _, _ := strategy.DMI(cs, int(utils.GetenvFloat("ADX_LEN", 14)))

			ema12v, ema26v := ema12[j], ema26[j]
			adxv := adx[j]
			close := cs[j].Close

			// Warmup/validity guards
			if ema12v <= 0 || ema26v <= 0 || adxv <= 0 || close <= 0 {
				continue
			}
			if math.IsNaN(ema12v) || math.IsNaN(ema26v) || math.IsNaN(adxv) || math.IsNaN(close) {
				continue
			}

			// Base EMA/ADX uptrend
			baseUptrend := (ema12v > ema26v) && (adxv >= adxMin)

			// Guard: is price below EMA26 by buffer (bps)? (positive if ema26 > close)
			belowSlow := false
			diffBps := 0.0
			if guardOn {
				diffBps = 10000.0 * (ema26v - close) / close
				if !math.IsNaN(diffBps) && !math.IsInf(diffBps, 0) {
					belowSlow = diffBps > bufBps
				}
			}

			// ---- Debounce/Hysteresis state machine ----
			newUp := prev
			reason := "ema_adx_flip" // default wording for logs

			if prev {
				// =========================
				// Currently UP  — avoid false DOWN flips
				// =========================

				// A) Price-guard path (debounced); allow big dumps to shorten by 1
				if guardOn && belowSlow {
					belowCnt++
					need := debounceNDown
					if prevClose > 0 {
						dumpBps := 10000.0 * (prevClose - close) / prevClose
						if dumpBps >= bigDump && need > 1 {
							need = need - 1
						}
					}
					if belowCnt >= need {
						newUp = false
						reason = "price_guard_triggered(bg)"
						belowCnt, aboveCnt, baseFailCnt = 0, 0, 0
					}
				} else {
					// B) Debounced base-signal failure (NO instant flip)
					// Count only if ADX < min OR (EMA12 <= EMA26 with a small gap if enabled)
					if !baseUptrend {
						okToCount := true
						if emaGapDebounceBps > 0 && ema26v > 0 {
							emaGap := 10000.0 * (ema26v - ema12v) / ema26v // >0 when ema26 above ema12
							if (ema12v <= ema26v) && (emaGap <= emaGapDebounceBps) {
								// hairline EMA kiss → only count if ADX is also below min
								okToCount = (adxv < adxMin)
							}
						}
						if okToCount {
							baseFailCnt++
							if baseFailCnt >= debounceNDown {
								newUp = false
								reason = "ema_adx_flip_debounced"
								belowCnt, aboveCnt, baseFailCnt = 0, 0, 0
							}
						}
					} else {
						// healthy UP tick; reset failure streak
						baseFailCnt = 0
					}

					// Not below EMA26 this bar → reset "below" streak
					if !belowSlow {
						belowCnt = 0
					}
				}

			} else {
				// =========================
				// Currently DOWN — require stronger proof to flip UP
				// =========================
				if baseUptrend {
					if guardOn {
						recoverBuf := bufBps * recoverMult
						aboveSlow := 10000.0*(close-ema26v)/close > recoverBuf
						if aboveSlow {
							aboveCnt++
							if aboveCnt >= recoverNUp {
								newUp = true
								reason = "ema_adx_flip" // or "guard_recovered(bg)"
								belowCnt, aboveCnt, baseFailCnt = 0, 0, 0
							}
						} else {
							aboveCnt = 0
						}
					} else {
						// Guard disabled → flip UP immediately on baseUptrend
						newUp = true
						reason = "ema_adx_flip"
						belowCnt, aboveCnt, baseFailCnt = 0, 0, 0
					}
				} else {
					aboveCnt = 0
				}
			}

			// Log flips (unchanged style, richer context)
			if prev != newUp {
				slog.Info("Trend flip (bg)",
					"from_uptrend", prev,
					"to_uptrend", newUp,
					"reason", reason,
					"close", fmt.Sprintf("%.2f", close),
					"ema12", fmt.Sprintf("%.2f", ema12v),
					"ema26", fmt.Sprintf("%.2f", ema26v),
					"adx", fmt.Sprintf("%.2f", adxv),
					"guard_on", guardOn,
					"guard_buf_bps", fmt.Sprintf("%.1f", bufBps),
					"recover_mult", fmt.Sprintf("%.2f", recoverMult),
					"debounceNDown", debounceNDown,
					"recoverNUp", recoverNUp,
					"below_slow_bps", fmt.Sprintf("%.2f", diffBps),
					"below_streak", belowCnt,
					"base_fail_streak", baseFailCnt,
					"above_streak", aboveCnt,
				)
				fmt.Println()
			}

			// Commit state & advance
			uptrendFlag.Store(newUp)
			prev = newUp
			prevClose = close
		}
	}
}

// -------- main --------

func main() {
	_ = godotenv.Load()

	cfg := loadConfig()
	g, err := utils.ParseGranularity(cfg.Granularity)
	if err != nil {
		panic(err)
	}

	ctx, cancel := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer cancel()

	// Start Goroutine Ticker
	// Kick off background updater
	go product.StartTickerUpdater(ctx, cfg.ProductID)

	// start a tiny REST-backed book to drive the StopManager
	book := &restBook{}
	go book.start(ctx, cfg.ProductID, 500*time.Millisecond)

	// state + pos view for stop manager
	ps, _ := state.LoadState(cfg.StatePath)
	_, _ = bootSyncWallet(ps, cfg.ProductID)
	if ps == nil {
		ps = state.NewDefaultState(cfg.ProductID)
	}
	ps.ProductID = cfg.ProductID // <-- stamp it once
	if ps.HeldSize <= 0 {
		execution.ResetFlatState(ps) // <-- clear stale risk if flat
	}
	// rebuild entry using fills to keep risk/trailing correct on boot
	RebuildEntryFromFills(ps, cfg.ProductID)

	var uptrendFlag atomic.Bool
	// Enable below for stop manager to kick in.
	posView := execution.NewPosView(ps)
	go execution.RunStopManager(execution.Config{
		ProductID:    cfg.ProductID,
		Tick:         product.SafeQuoteTick(cfg.ProductID),
		TTL:          0,
		PollInterval: 1 * time.Second,
		Gate: func() bool {
			dust := orders.DustThreshold(cfg.ProductID)
			return !uptrendFlag.Load() &&
				ps.HeldSize > dust &&
				ps.EntryPrice > 0
		},
	}, posView, book)

	// Background trend monitor — recalculates uptrend every 10s
	// Use the same granularity you pass to the strategy (cfg.Granularity or env)
	ctx2, cancel2 := context.WithCancel(ctx)
	defer cancel2()
	go monitorTrend(ctx2, cfg.ProductID, cfg.Granularity, &uptrendFlag)
	go func() {
		t := time.NewTicker(30 * time.Second)
		defer t.Stop()
		for range t.C {
			slog.Debug("Trend gate heartbeat", "uptrend", uptrendFlag.Load())
		}
	}()

	// Start ABS TP keeper (reads effectiveUp via the same flag; keeps ABS_TP_GBP at 0.50 while true)
	go runAbsTPKeeper(ctx, &uptrendFlag, ps, cfg)

	// Equity baseline
	ethAvail, ethHold, gbpAvail := snapshotBalances()
	startEquityGBP := gbpAvail
	if tkr := product.GetTicker(); tkr != nil && tkr.Price != "" {
		if mid, e := strconv.ParseFloat(tkr.Price, 64); e == nil && mid > 0 {
			startEquityGBP += (ethAvail + ethHold) * mid
		}
	}
	equityStart := startEquityGBP
	if ps.EquityStartGBP <= 0 && equityStart > 0 {
		ps.EquityStartGBP = equityStart
		ps.ProductID = cfg.ProductID
	}

	for {
		// wait until next bar close
		now := time.Now().UTC()
		next := now.Truncate(g).Add(g)
		time.Sleep(time.Until(next) + 50*time.Millisecond)

		cs, err := candles.GetCandlestickData(cfg.ProductID, cfg.Granularity, cfg.CandleLimit)
		if err != nil || len(cs) == 0 {
			slog.Error("candles error", "err", err)
			continue
		}

		j := len(cs) - 1

		execPx := cs[j].Close
		markPx := execPx
		if tkr := product.GetTicker(); tkr != nil && tkr.Price != "" {
			if p, e := strconv.ParseFloat(tkr.Price, 64); e == nil && p > 0 {
				markPx = p
			}
		}

		// balances & equity
		ethAvail, ethHold, gbpAvail = snapshotBalances()
		equityNow := gbpAvail + (ethAvail+ethHold)*markPx
		prevIR := ps.InitialRisk

		// If flat AND any stale risk/entry remains, clear & persist
		if ps.HeldSize <= 0 && (ps.InitialRisk > 0 || ps.EntryPrice > 0 || ps.HeldStop > 0 || ps.TP1Done || ps.TP2Done) {
			fmt.Println("Resetting State : ")
			execution.ResetFlatState(ps)
			ps.ProductID = cfg.ProductID
			// if err := state.SaveState(cfg.StatePath, ps); err != nil {
			// 	slog.Warn("SaveState(reset_flat)", "err", err.Error())
			// }
			fmt.Println("PS State : ", ps)
		}
		// Optional: watchdog — log if something changed IR in this bar (shouldn’t happen while flat)
		if ps.HeldSize <= 0 && prevIR != ps.InitialRisk {
			slog.Warn("InitialRisk changed while flat", "prev", fmt.Sprintf("%.4f", prevIR), "now", fmt.Sprintf("%.4f", ps.InitialRisk))
		}

		// Seed equity baseline if needed
		if ps.EquityStartGBP <= 0 && equityNow > 0 {
			fmt.Println("EquityStartGBP : ", equityNow)
			ps.EquityStartGBP = equityNow
			ps.ProductID = cfg.ProductID
		}

		// NEW: safe R multiple (guards when flat or risk==0)
		rMultiple := safeRMultiple(ps, markPx)

		ema12 := strategy.EMA(strategy.ExtractCloses(cs), int(utils.GetenvFloat("EMA_FAST_LEN", 12)))
		ema26 := strategy.EMA(strategy.ExtractCloses(cs), int(utils.GetenvFloat("EMA_SLOW_LEN", 26)))
		rsi14 := strategy.RSI(strategy.ExtractCloses(cs), int(utils.GetenvFloat("RSI_LEN", 14)))
		atr14 := strategy.ATR(cs, int(utils.GetenvFloat("ATR_LEN", 14)))
		adx, diPlus, diMinus := strategy.DMI(cs, int(utils.GetenvFloat("ADX_LEN", 14)))
		mvwap32 := strategy.MVWAP(cs, int(utils.GetenvFloat("MVWAP_LEN", 32)))

		ema12v, ema26v := ema12[j], ema26[j]
		rsi14v := rsi14[j]
		atr14v := atr14[j]
		adxv := adx[j]
		dipv := diPlus[j]
		dimv := diMinus[j]
		vwv := mvwap32[j]

		adxMin := utils.GetenvFloat("CONFIRM_ADX_MIN", 15.0)
		uptrend := (ema12v > ema26v) && (adxv >= adxMin)
		effectiveUp := uptrendFlag.Load()

		emaSlopeOk := strategy.EmaSlopeOkAdaptive(ema12, strategy.ExtractCloses(cs), j, func() float64 {
			if execPx == 0 {
				return 0
			}
			return atr14v / execPx
		}(), adxv)

		// --- sync position from wallet each loop (single source of truth) ---
		heldFromWallet, _ := execution.UpdateHeldFromWallet(ps, cfg.ProductID)

		// unrealised PnL diag + trailing ratchet
		unrealPnLGBP := 0.0
		if ps.HeldSize > 0 && ps.EntryPrice > 0 {
			unrealPnLGBP = (markPx - ps.EntryPrice) * ps.HeldSize
			tick := product.SafeQuoteTick(cfg.ProductID)
			prev := ps.HeldStop
			ratchetStopEachBar(ps, ema12[j], atr14v, execPx, tick)
			if ps.HeldStop > prev {
				slog.Info("TRAIL ratchet",
					"prev_stop", fmt.Sprintf("%.2f", prev),
					"new_stop", fmt.Sprintf("%.2f", ps.HeldStop),
				)
				ps.ProductID = cfg.ProductID
			}
		}

		dustThr := orders.DustThreshold(cfg.ProductID)
		isDust := heldFromWallet > 0 && heldFromWallet <= dustThr

		// This is the only size we pass into the strategy.
		heldUsed := heldFromWallet

		// ---- Order-flow imbalance (shared) ----
		lookbackS := utils.GetenvFloat("IMB_LOOKBACK_S", 30.0)
		if lookbackS <= 0 {
			lookbackS = 30.0
		}
		obi, ti, _ := product.MarketImbalance(time.Duration(lookbackS) * time.Second)

		// Simple imbalance verdict for logs
		tiDom := utils.GetenvFloat("IMB_TI_DOM", 0.20)   // ~60/40 buyer share by size
		obiDom := utils.GetenvFloat("IMB_OBI_DOM", 0.05) // modest positive book pressure

		imbVerdict := "neutral"
		switch {
		case ti >= tiDom && obi >= obiDom:
			imbVerdict = "BUYERS"
		case ti <= -tiDom && obi <= -obiDom:
			imbVerdict = "SELLERS"
		case ti*obi < 0:
			imbVerdict = "divergent" // taker vs book disagree
		default:
			imbVerdict = "mixed"
		}
		// ---- Order-flow imbalance (shared) complete ----

		if cfg.PrintDIAG {
			slog.Info("Equity snapshot",
				"ETH_BTC_avail", ethAvail,
				"ETH_BTC_hold", ethHold,
				"px", fmt.Sprintf("%.2f", execPx),
				"equity_gbp", equityNow,
			)
			atrPct := 0.0
			if execPx > 0 {
				atrPct = 100.0 * atr14v / execPx
			}

			slog.Info("BAR DIAG",
				"time_utc", cs[j].Time.UTC().Format(time.RFC3339),
				"close", fmt.Sprintf("%.2f", cs[j].Close),
				"ema12", fmt.Sprintf("%.2f", ema12v),
				"ema26", fmt.Sprintf("%.2f", ema26v),
				"spread_pct", fmt.Sprintf("%.3f", 100*(ema12v-ema26v)/math.Max(ema26v, 1e-9)),
				"rsi14", fmt.Sprintf("%.2f", rsi14v),
				"atr14", fmt.Sprintf("%.2f", atr14v),
				"atr_pct", fmt.Sprintf("%.3f", atrPct),
				"adx14", fmt.Sprintf("%.1f", adxv),
				"di_plus", fmt.Sprintf("%.1f", dipv),
				"di_minus", fmt.Sprintf("%.1f", dimv),
				"mvwap32", fmt.Sprintf("%.2f", vwv),
				"px>vwap", vwv > 0 && execPx > vwv,
				"effectiveUp", effectiveUp,
				"uptrend", uptrend,
				"ema_slope_ok", emaSlopeOk,

				// --- position telemetry (wallet is source of truth) ---
				"pos_size_eth", fmt.Sprintf("%.8f", heldUsed),
				"held_from_wallet", fmt.Sprintf("%.8f", heldFromWallet),
				"is_dust", isDust,
				"dust_thr", fmt.Sprintf("%.8f", dustThr),

				"entry", fmt.Sprintf("%.2f", ps.EntryPrice),
				"stop", fmt.Sprintf("%.2f", ps.HeldStop),
				"mark", fmt.Sprintf("%.2f", markPx),
				"uPnL_gbp", fmt.Sprintf("%.2f", unrealPnLGBP),
				"R_mult", fmt.Sprintf("%.2f", rMultiple),
				"imb_lookback_s", int(lookbackS),
				"obi_proxy", fmt.Sprintf("%.3f", obi), // [-1..+1]
				"ti", fmt.Sprintf("%.3f", ti), // [-1..+1]
				"imb_verdict", imbVerdict, // BUYERS / SELLERS / mixed / divergent
			)
		}

		// ------- Cooldown (env-driven) -------
		cd, inCooldown := computeAndApplyCooldown(time.Now().UTC(), equityStart, equityNow, cfg, ps)
		if cfg.PrintDIAG {
			slog.Info("RISK/Cooldown",
				"step", cd.Step,
				"size_mult", fmt.Sprintf("%.2f", cd.SizeMult),
				"ttl_mult", fmt.Sprintf("%.2f", cd.TTLMult),
				"halt_until", cd.HaltUntil.UTC().Format(time.RFC3339),
				"notes", cd.Notes,
			)
		}
		pr, _ := product.GetProduct(cfg.ProductID)
		quoteMin := utils.ParseF(pr.QuoteMinSize)

		// ------- Decision -------
		dec, derr := strategy.DecideTradeAtPrice(
			cs,
			equityNow*cd.SizeMult, ps.FeeEMA, ps.SlipEMA,
			heldUsed,
			ps.HeldStop,
			markPx, //execPx, // passing markpx(livetick ) here instead of execPx ( last close)
			markPx,
			ps.EntryPrice,
			product.SafeBaseInc(cfg.ProductID),
			product.SafeQuoteTick(cfg.ProductID),
			quoteMin,
			&effectiveUp,
			obi, ti,
		)
		if derr != nil {
			slog.Error("decision error", "err", derr.Error())
			continue
		} else {
			slog.Info("Decision", "Strategy", dec)
		}

		// >>> BandScalper overlay
		// when turning on, turn BAND_SCALPER_ON to true
		bsDec, ok := strategy.BandScalperDecision(
			cs, j,
			ps.HeldSize,
			ps.EntryPrice,
			markPx,
			equityNow*cd.SizeMult,
			product.SafeBaseInc(cfg.ProductID),
			product.SafeQuoteTick(cfg.ProductID),
			ps.FeeEMA, ps.SlipEMA,
			&effectiveUp,
			obi, ti,
		)
		if ok {
			slog.Info("BandScalper override", "from", dec.Reason, "to", bsDec.Reason, "signal", bsDec.Signal)
			dec = betterArbitrate(dec, bsDec)
		} else {
			slog.Info("Decision", "Bollinger", bsDec)
		}

		switch dec.Signal {
		case datastructures.Buy:
			if inCooldown {
				slog.Info("FINAL DECISION signal=HOLD", "mode", "COOLDOWN", "reason", "cooldown_active")
				break
			}
			ema12Prev := ema12[j]
			if j > 0 {
				ema12Prev = ema12[j-1]
			}
			executeBuyWithRouter(cfg, ps, cs, dec, ema12Prev, ema12[j], atr14v, execPx, cd, book)
			_, _ = execution.UpdateHeldFromWallet(ps, cfg.ProductID)

		case datastructures.Exit:
			// NEW: ignore strategy-driven Exit while in uptrend.
			// (ABS_TP is handled earlier; stop manager has its own gate.)
			// if uptrend {
			// 	slog.Info("DECISION signal=HOLD", "mode", "EXIT", "reason", "ignored_in_uptrend", "uptrend", true, "dec_reason", dec.Reason)
			// 	break
			// }
			if _, err := execution.UpdateHeldFromWallet(ps, cfg.ProductID); err != nil {
				slog.Warn("wallet sync before EXIT failed", "err", err.Error())
			}
			baseInc := product.SafeBaseInc(cfg.ProductID)
			sellQty := utils.RoundDown(ps.HeldSize, baseInc)
			if sellQty < baseInc {
				if ps.HeldSize > 0 && ps.HeldSize <= 2*baseInc {
					execution.ResetFlatState(ps)
					ps.ProductID = cfg.ProductID
				}
				slog.Info("DECISION signal=HOLD", "mode", "EXIT", "reason", "size_below_min")
				break
			}

			ttl := cfg.ExitMakerTTL
			limit := execPx
			slog.Info("Placing SELL TryMakerFirstThenIOC ", "ttl", ttl)
			oid, usedMaker, err := orders.TryMakerFirstThenIOC(cfg.ProductID, "SELL", limit, sellQty, ttl, 0)
			if err != nil {
				slog.Warn("EXIT placement reported error (will reconcile anyway)", "err", err.Error())
			} else {
				slog.Info("EXIT placed",
					"order_id", oid,
					"limit", fmt.Sprintf("%.2f", limit),
					"base_sz", fmt.Sprintf("%.8f", sellQty),
					"used_maker", usedMaker,
				)
			}
			time.Sleep(ttl + time.Second*1)

			execution.ReconcileAfterExit(ps, cfg.ProductID, oid)

			// Clear Dust
			_ = orders.SweepDustSell(cfg.ProductID) // try to clear any tradable remainder
			_, _ = execution.UpdateHeldFromWallet(ps, cfg.ProductID)

			// clamp: if only dust remains, mark truly flat
			if ps.HeldSize <= orders.DustThreshold(cfg.ProductID) {
				execution.ResetFlatState(ps)
				ps.ProductID = cfg.ProductID
			}

		default:
			slog.Info("DECISION signal=HOLD", "mode", "NONE", "reason", dec.Reason)
		}
		fmt.Println()
		fmt.Println()
	}
}

// clampBuySizing ensures we don't exceed GBP headroom and prepares a non-zero IOC fallback.
// Returns (baseSizeToUse, fallbackQuoteGBP, ok, reasonIfNotOk).
func clampBuySizing(productID string, execPx, desiredBase, gbpAvail float64) (float64, float64, bool, string) {
	if execPx <= 0 || desiredBase <= 0 {
		return 0, 0, false, "invalid_px_or_size"
	}

	// --- Product increments / mins ---
	pr, err := product.GetProduct(productID)
	if err != nil || pr == nil {
		return 0, 0, false, "get_product_failed"
	}
	parseF := func(s string) float64 { f, _ := strconv.ParseFloat(s, 64); return f }
	baseInc := parseF(pr.BaseIncrement)
	baseMin := parseF(pr.BaseMinSize)
	quoteInc := parseF(pr.QuoteIncrement)
	quoteMin := parseF(pr.QuoteMinSize)

	// --- Headroom (leave a small buffer for fees/rounding) ---
	feeBuf := utils.GetenvFloat("FEE_BUFFER_PCT", 0.005) // 0.5%
	if feeBuf < 0 {
		feeBuf = 0
	}
	headroom := gbpAvail * (1.0 - feeBuf)
	if headroom <= 0 {
		return 0, 0, false, "insufficient_funds(headroom<=0)"
	}

	// --- Clamp base by cash ---
	maxBaseByCash := utils.RoundDown(headroom/execPx, baseInc)
	baseSz := desiredBase
	if baseSz > maxBaseByCash {
		baseSz = maxBaseByCash
	}
	baseSz = utils.RoundDown(baseSz, baseInc)

	// Fee-aware min notional for taker fallback (mirror of orders.placeMarketIOC logic)
	minByFee := utils.MinNotionalForTargetBps(utils.MaxEffectiveFeeBPS(), utils.TakerFeeRatePct(), utils.MinFeeGBP())
	minTrade := math.Max(quoteMin, math.Max(utils.MinTradeGBP(), minByFee))

	// If clamped base < baseMin, see if we can still satisfy minTrade within headroom
	if baseSz < baseMin {
		// If even the minimum fee-aware trade won't fit, bail out before placing anything
		if headroom < minTrade {
			need := utils.RoundUp(minTrade, quoteInc)
			return 0, 0, false, fmt.Sprintf("insufficient_funds_min_trade need=%.2f have=%.2f", need, headroom)
		}
		// Try the minimum trade size that satisfies minTrade within cash
		minBaseForTrade := utils.RoundDown(minTrade/execPx, baseInc)
		if minBaseForTrade <= 0 {
			return 0, 0, false, "min_base_calc_zero"
		}
		if minBaseForTrade > maxBaseByCash {
			return 0, 0, false, "insufficient_funds_after_rounding"
		}
		baseSz = minBaseForTrade
	}

	// Prepare a non-zero IOC fallback quote notional (bounded by headroom)
	wiggle := utils.GetenvFloat("FALLBACK_BUY_WIGGLE", 0.001) // +0.1%
	wantQuote := baseSz * execPx * (1.0 + wiggle)
	if wantQuote < minTrade {
		wantQuote = minTrade
	}
	if wantQuote > headroom {
		wantQuote = headroom
	}
	wantQuote = utils.RoundDown(wantQuote, quoteInc)

	if baseSz <= 0 || wantQuote <= 0 {
		return 0, 0, false, "post_clamp_non_positive"
	}
	return baseSz, wantQuote, true, ""
}

// reconcileAfterOrder syncs HeldSize from wallet and sets EntryPrice using
// recent fills VWAP up to HeldSize. This removes size/entry drift and fixes
// trail/risk after partials or wallet lag.
func reconcileAfterOrder(ps *state.PersistedState, productID, orderID string, fallbackEntryPx float64) {
	// 0) Try to seed from the specific order (fast path; helpful on fresh entries)
	var seedVWAP, seedBase float64
	if orderID != "" {
		if vwap, base, _, err := orders.FillVWAP(orderID); err == nil && vwap > 0 && base > 0 {
			seedVWAP, seedBase = vwap, base
			ps.EntryPrice = seedVWAP
		}
	}

	// 1) Wallet is the source of truth for inventory size (balances can lag a bit)
	//    Poll briefly until we see a stable non-zero (or we confirm it's zero).
	baseInc := product.SafeBaseInc(productID)
	dust := orders.DustThreshold(productID)

	// Single shot first
	if _, err := execution.UpdateHeldFromWallet(ps, productID); err != nil {
		slog.Warn("wallet sync after order failed", "err", err.Error())
	}

	// Backoff/poll up to ~4s if needed to catch balance update
	if ps.HeldSize <= 0 {
		deadline := time.Now().Add(4 * time.Second)
		for time.Now().Before(deadline) {
			time.Sleep(250 * time.Millisecond)
			if h, _ := execution.UpdateHeldFromWallet(ps, productID); h > 0 {
				break
			}
		}
	}

	// If we're effectively flat, normalize AND clear entry/stop risk.
	if ps.HeldSize <= dust {
		ps.HeldSize = 0
		ps.EntryPrice = 0
		ps.HeldStop = 0
		ps.InitialRisk = 0
		return
	}

	// 2) Recompute EntryPrice from all recent fills up to HeldSize (authoritative)
	//    Fetch a decent window; adapt to utils.EntryFill and compute robust VWAP.
	rawFills, err := orders.FetchFills(productID, 400)
	if err != nil || len(rawFills) == 0 {
		// Fall back to seeded VWAP or caller-provided fallback on data gaps.
		if ps.EntryPrice <= 0 {
			if seedVWAP > 0 {
				ps.EntryPrice = seedVWAP
			} else if fallbackEntryPx > 0 {
				ps.EntryPrice = fallbackEntryPx
			}
		}
		return
	}

	toTime := func(s string) time.Time {
		// Coinbase returns RFC3339 (with Z). Be defensive just in case.
		if t, err := time.Parse(time.RFC3339Nano, s); err == nil {
			return t
		}
		if t, err := time.Parse(time.RFC3339, s); err == nil {
			return t
		}
		return time.Time{}
	}

	var efills []utils.EntryFill
	efills = efills[:0]
	for _, f := range rawFills {
		px, _ := strconv.ParseFloat(f.Price, 64)
		if !(px > 0) {
			continue
		}
		var base float64
		if f.SizeInQuote {
			q, _ := strconv.ParseFloat(f.Size, 64)
			if px > 0 {
				base = q / px
			}
		} else {
			base, _ = strconv.ParseFloat(f.Size, 64)
		}
		if base <= 0 {
			continue
		}
		efills = append(efills, utils.EntryFill{
			Side:      strings.ToUpper(f.Side),
			Price:     px,
			Base:      base,
			TradeTime: toTime(f.TradeTime),
		})
	}

	// Just in case fills came unordered; ensure oldest -> newest before ComputeEntryVWAPFromFills.
	sort.SliceStable(efills, func(i, j int) bool { return efills[i].TradeTime.Before(efills[j].TradeTime) })

	entry := utils.ComputeEntryVWAPFromFills(efills, ps.HeldSize)
	if entry > 0 {
		ps.EntryPrice = entry
	} else if ps.EntryPrice <= 0 {
		// Persist a sane value if VWAP reconstruction failed (e.g., very old inventory)
		if seedVWAP > 0 {
			ps.EntryPrice = seedVWAP
		} else if fallbackEntryPx > 0 {
			ps.EntryPrice = fallbackEntryPx
		}
	}

	// 3) Final touch-ups
	// Round held size to base increment (prevents drift like 0.08158999 vs 0.09059871).
	ps.HeldSize = utils.RoundDown(ps.HeldSize, baseInc)
	slog.Info("reconcileAfterOrder : seedBase", seedBase)
}

// safeRMultiple guards R calc when flat or risk is zero.
func safeRMultiple(ps *state.PersistedState, markPx float64) float64 {
	if ps.HeldSize <= 0 || ps.EntryPrice <= 0 || ps.InitialRisk <= 1e-9 {
		return 0
	}
	return (markPx - ps.EntryPrice) / ps.InitialRisk
}

func bootSyncWallet(ps *state.PersistedState, productID string) (float64, error) {
	// 1) Read wallet and write HeldSize
	if h, err := execution.UpdateHeldFromWallet(ps, productID); err == nil {
		// 2) If we have size but no entry, seed an entry so trailing/TP logic can work
		if h > 0 && ps.EntryPrice <= 0 {
			if tkr := product.GetTicker(); tkr != nil && tkr.Price != "" {
				px := utils.MustParse(tkr.Price)
				if px > 0 {
					ps.EntryPrice = px
				}
			}
		}
		return h, nil
	} else {
		return 0, err
	}
}

// Route a BUY through either:
//
//	A) HYBRID path: partial taker IOC (fast fill for momentum) + maker remainder
//	B) MAKER-FIRST path: provide liquidity, fall back to IOC only if needed
//
// Key invariants:
//   - After *each* execution leg we reconcile fills and seed a protective stop
//     (seedStopAfterBuy) so the position is never left unprotected.
//   - seedStopAfterBuy only *raises* stops and seeds InitialRisk once, so
//     calling it multiple times is safe and idempotent.
func executeBuyWithRouter(
	cfg Config,
	ps *state.PersistedState,
	cs []datastructures.Candle,
	dec datastructures.Decision,
	ema12Prev, ema12Now, atrNow, execPx float64,
	cd risk.CooldownState,
	book *restBook,
) {
	// ---------- LEG 0: Pre-checks & router planning ----------
	if execPx <= 0 || ema12Now <= 0 || ps == nil {
		return
	}

	// Compute ATR% (vol regime) and adaptive maker TTL for quote persistence.
	atrPct := 0.0
	if execPx > 0 && atrNow > 0 {
		atrPct = atrNow / execPx
	}
	isConfirmish := strings.Contains(strings.ToLower(dec.Reason), "confirm")
	ttl := adaptiveMakerTTL(cfg.MakerTTL, atrPct, cd.TTLMult, isConfirmish)

	// Estimate short-horizon alpha vs taker cost (fee + slippage).
	// If near-term alpha outweighs taker costs, we allow a partial taker leg first.
	barDur, err := utils.ParseGranularity(cfg.Granularity)
	if err != nil || barDur <= 0 {
		barDur = 5 * time.Minute
	}
	slopeBpsPerBar := 0.0
	if execPx > 0 {
		slopeBpsPerBar = 10000.0 * (ema12Now - ema12Prev) / execPx
	}
	hBars := math.Max(0.6, float64(ttl)/float64(barDur)) // ≥ 0.6 bar
	expectedAlphaBps := slopeBpsPerBar * hBars

	fee := ps.FeeEMA
	if !(fee > 0) {
		fee = utils.GetenvFloat("FEE_EMA_INIT", 0.0010)
	}
	slip := ps.SlipEMA
	if !(slip > 0) {
		slip = utils.GetenvFloat("SLIP_EMA_INIT", 0.0007)
	}
	takerCostBps := (fee + slip) * 10000.0
	alphaMargin := utils.GetenvFloat("ROUTER_ALPHA_MARGIN_BPS", 2.0)
	routerTakerFirst := expectedAlphaBps >= (takerCostBps + alphaMargin)

	slog.Info("BUY router",
		"reason", dec.Reason,
		"emaSlope_bps_per_bar", fmt.Sprintf("%.2f", slopeBpsPerBar),
		"expectedAlpha_bps", fmt.Sprintf("%.2f", expectedAlphaBps),
		"takerCost_bps", fmt.Sprintf("%.2f", takerCostBps),
		"ttl", ttl.String(),
		"path", map[bool]string{true: "HYBRID(taker+maker)", false: "MAKER_FIRST"}[routerTakerFirst],
	)

	// Ensure we can afford the target size and compute IOC quote headroom.
	_, _, gbpAvail := snapshotBalances()
	baseSz, fallbackQuote, ok, why := clampBuySizing(cfg.ProductID, execPx, dec.Size, gbpAvail)
	if !ok || baseSz <= 0 {
		slog.Info("DECISION signal=HOLD", "mode", "FUNDS", "reason", why)
		return
	}

	// Build a competitive maker limit around best bid with ATR-aware shading.
	bestBid := book.BestBid()
	if bestBid == 0 {
		if tkr := product.GetTicker(); tkr != nil && tkr.BestBid != "" {
			if bb, e := strconv.ParseFloat(tkr.BestBid, 64); e == nil {
				bestBid = bb
			}
		}
	}
	tick := product.SafeQuoteTick(cfg.ProductID)
	limit := makerBuyLimitPx(execPx, tick, bestBid, atrPct)

	// ===========================
	// LEG A: HYBRID path (taker-first partial)  → immediate protection → maker remainder
	// ===========================
	if routerTakerFirst {
		// ----- A1: Taker IOC partial for momentum capture -----
		// We take a fraction of the intended notional immediately if alpha > taker cost.
		frac := utils.GetenvFloat("HYBRID_TAKER_FRAC", 0.35)
		if frac < 0 {
			frac = 0
		}
		if frac > 1 {
			frac = 1
		}

		pr, _ := product.GetProduct(cfg.ProductID)
		parseF := func(s string) float64 { f, _ := strconv.ParseFloat(s, 64); return f }
		quoteInc := parseF(pr.QuoteIncrement)
		quoteMin := parseF(pr.QuoteMinSize)

		// Headroom to avoid insufficient funds after fees.
		feeHeadroom := utils.GetenvFloat("FEE_BUFFER_PCT", 0.005)
		headroom := gbpAvail * (1.0 - feeHeadroom)
		if headroom < 0 {
			headroom = 0
		}

		partialQuote := fallbackQuote * frac
		if partialQuote > headroom {
			partialQuote = headroom
		}
		if quoteInc > 0 {
			partialQuote = utils.RoundDown(partialQuote, quoteInc)
		}
		if partialQuote < quoteMin {
			partialQuote = quoteMin
		}

		var takerOID string
		if partialQuote > 0 {
			// Place MARKET IOC for the partial leg.
			if oid, err := orders.BuyQuoteIOC(cfg.ProductID, partialQuote); err != nil {
				slog.Error("HYBRID taker leg failed", "err", err.Error())
			} else {
				takerOID = oid
				slog.Info("Placed MARKET IOC (hybrid taker)", "quote", fmt.Sprintf("%.2f", partialQuote))

				// Wait for fills (short timeout), then reconcile position with actual fills/VWAP.
				if _, e := orders.WaitFills(oid, 10*time.Second); e != nil {
					slog.Warn("HYBRID taker: fills not ready", "order_id", oid, "err", e.Error())
				}
				reconcileAfterOrder(ps, cfg.ProductID, oid, execPx)

				// >>> A1-protection: Seed initial protective stop & InitialRisk
				// Ensures we are not naked while we wait for the maker remainder.
				seedStopAfterBuy(ps, atrNow, ema12Now, tick, execPx)
				ps.ProductID = cfg.ProductID
				// _ = state.SaveState(cfg.StatePath, ps)
			}
		}

		// ----- A2: Maker remainder (provide liquidity for the rest) -----
		// Compute remaining desired base after the taker fills.
		remDesired := baseSz
		if takerOID != "" {
			if _, baseFilled, _, err := orders.FillVWAP(takerOID); err == nil && baseFilled > 0 {
				remDesired = utils.RoundDown(baseSz-baseFilled, parseF(pr.BaseIncrement))
			}
		}

		// Re-clamp sizing with fresh funds snapshot (wallet may have updated).
		_, _, gbpAvail2 := snapshotBalances()
		if remDesired > 0 {
			baseR, fbQuoteR, ok2, why2 := clampBuySizing(cfg.ProductID, execPx, remDesired, gbpAvail2)
			if !ok2 || baseR <= 0 {
				if !ok2 {
					slog.Info("HYBRID remainder skipped", "reason", why2)
				}
				return
			}

			// Place maker-first for the remainder, with IOC fallback if allowed by your orders.TryMakerFirstThenIOC.
			oid, usedMaker, err := chooseMakerAlgoForEntry(cfg.ProductID, "BUY", limit, baseR, ttl, fbQuoteR, book)
			if err != nil {
				slog.Error("BUY remainder failed", "err", err.Error())
				return
			}
			slog.Info("BUY placed (hybrid remainder)",
				"order_id", oid, "limit", fmt.Sprintf("%.2f", limit),
				"base_sz", fmt.Sprintf("%.8f", baseR),
				"fallback_quote", fmt.Sprintf("%.2f", fbQuoteR),
				"used_maker", usedMaker,
			)

			// Reconcile after maker leg fills and raise/seed protection again if applicable.
			reconcileAfterOrder(ps, cfg.ProductID, oid, execPx)

			// >>> A2-protection: Re-seed/raise stop after the remainder fills.
			// If InitialRisk wasn't seeded in A1, it will be seeded here.
			// If stop can be tightened (only upward for longs), this call will do so.
			seedStopAfterBuy(ps, atrNow, ema12Now, tick, execPx)
			ps.ProductID = cfg.ProductID
			// _ = state.SaveState(cfg.StatePath, ps)
		}
		return
	}

	// ===========================
	// LEG B: MAKER-FIRST route (single leg + protection)
	// ===========================
	// Provide liquidity to reduce fees; TryMakerFirstThenIOC may fall back if maker doesn't fill.
	oid, usedMaker, err := chooseMakerAlgoForEntry(cfg.ProductID, "BUY", limit, baseSz, ttl, fallbackQuote, book)
	if err != nil {
		slog.Error("BUY remainder failed", "err", err.Error())

		// Post-error safety: catch latent/partial maker fills
		reconcileAfterOrder(ps, cfg.ProductID, "", execPx)
		if ps.HeldSize > orders.DustThreshold(cfg.ProductID) && ps.EntryPrice > 0 {
			seedStopAfterBuy(ps, atrNow, ema12Now, tick, execPx)
			ps.ProductID = cfg.ProductID
		}
		return
	}
	slog.Info("BUY placed",
		"order_id", oid,
		"limit", fmt.Sprintf("%.2f", limit),
		"base_sz", fmt.Sprintf("%.8f", baseSz),
		"fallback_quote", fmt.Sprintf("%.2f", fallbackQuote),
		"used_maker", usedMaker,
	)

	// Reconcile wallet/fills to set HeldSize and EntryPrice accurately.
	reconcileAfterOrder(ps, cfg.ProductID, oid, execPx)

	// >>> B-protection: Seed protective stop immediately after the maker-first leg.
	seedStopAfterBuy(ps, atrNow, ema12Now, tick, execPx)
	ps.ProductID = cfg.ProductID
	// _ = state.SaveState(cfg.StatePath, ps)
}

// seedStopAfterBuy computes and persists an initial trailing stop right after entry,
// and seeds InitialRisk so R-multiple/TP work immediately.
func seedStopAfterBuy(ps *state.PersistedState, atrNow, ema12Now, tick, lastPx float64) {
	if ps == nil || ps.HeldSize <= 0 {
		return
	}
	if !(ps.EntryPrice > 0 && atrNow > 0 && tick > 0 && lastPx > 0) {
		return
	}

	trailEntryATR := utils.GetenvFloat("TRAIL_ENTRY_ATR_MULT", 1.2)
	trailEMAMult := utils.GetenvFloat("TRAIL_EMA12_ATR_MULT", 0.8)

	c1 := ps.EntryPrice - trailEntryATR*atrNow
	c2 := ema12Now - trailEMAMult*atrNow
	baseTrail := math.Max(c1, c2)
	if baseTrail <= 0 {
		baseTrail = ps.EntryPrice - tick
	}

	stop := utils.RoundDown(baseTrail, tick)

	ceil := math.Min(ps.EntryPrice, lastPx) - tick
	if stop >= ceil {
		stop = utils.RoundDown(ceil, tick)
	}
	if stop <= 0 {
		stop = math.Max(ceil-tick, tick)
	}

	if stop > ps.HeldStop {
		ps.HeldStop = stop
	}

	if ps.InitialRisk <= 0 && ps.HeldStop > 0 {
		ir := ps.EntryPrice - ps.HeldStop
		if ir < tick {
			ps.HeldStop = ps.EntryPrice - tick
			ir = tick
		}

		ps.InitialRisk = ir
	}
}

// maybeAbsTakeProfit checks absolute PnL in GBP and exits the whole position if >= threshold.
// It uses a maker-first short TTL with IOC fallback, then reconciles/clears dust.
// Returns true if it placed an exit this bar (caller should 'continue' the loop).
func maybeAbsTakeProfit(ps *state.PersistedState, cfg Config, markPx, execPx float64) bool {
	if ps == nil || ps.HeldSize <= 0 || ps.EntryPrice <= 0 {
		slog.Info("Not in a position, Skip")
		return false
	}
	absGBP := utils.GetenvFloat("ABS_TP_GBP", 0.0) // e.g., 5.0 to lock £5
	bandGBP := utils.GetenvFloat("BAND_MIN_UPNL_GBP", 0.0)
	if absGBP <= 0 {
		return false // disabled
	}
	// Unrealized PnL in GBP at current mark
	grossPnL := ps.HeldSize * (markPx - ps.EntryPrice)
	if grossPnL < absGBP && grossPnL < bandGBP {
		return false
	}
	slog.Info("Inside maybeAbsTakeProfit - ", "grossPnl", grossPnL)

	// Size to exit (full position), rounded to base increment
	baseInc := product.SafeBaseInc(cfg.ProductID)
	sellQty := utils.RoundDown(ps.HeldSize, baseInc)
	if sellQty < baseInc {
		return false
	}

	// Short maker TTL for take-profit, default 3s
	ttlSec := utils.GetenvFloat("ABS_TP_TTL_S", 3.0)
	if ttlSec <= 0 {
		ttlSec = 3.0
	}
	ttl := time.Duration(ttlSec*1000.0) * time.Millisecond

	// Anchor price: current execPx; PlaceLimitPostOnly will join/improve to best ask w/o crossing.
	limit := execPx

	slog.Info("ABS_TP triggered",
		"pnl_gbp", fmt.Sprintf("%.2f", grossPnL),
		"threshold_gbp", fmt.Sprintf("%.2f", absGBP),
		"threshold_band_gbp", fmt.Sprintf("%.2f", bandGBP),
		"size", fmt.Sprintf("%.8f", sellQty),
		"limit_anchor", fmt.Sprintf("%.2f", limit),
		"ttl", ttl.String(),
	)

	// Maker-first then IOC fallback for safety.
	oid, usedMaker, err := orders.TryMakerFirstThenIOC(cfg.ProductID, "SELL", limit, sellQty, ttl, 0 /* no quote for sells */)
	if err != nil {
		slog.Warn("ABS_TP exit placement reported error (will reconcile anyway)", "err", err.Error())
	} else {
		slog.Info("ABS_TP exit placed",
			"order_id", oid,
			"used_maker", usedMaker,
			"limit", fmt.Sprintf("%.2f", limit),
			"size", fmt.Sprintf("%.8f", sellQty),
		)
	}

	// Reconcile no matter what; clears dust and prevents repeated sells.
	execution.ReconcileAfterExit(ps, cfg.ProductID, oid)

	// Clear Dust
	_ = orders.SweepDustSell(cfg.ProductID) // try to clear any tradable remainder
	_, _ = execution.UpdateHeldFromWallet(ps, cfg.ProductID)

	// clamp: if only dust remains, mark truly flat
	if ps.HeldSize <= orders.DustThreshold(cfg.ProductID) {
		execution.ResetFlatState(ps)
		ps.ProductID = cfg.ProductID
	}
	// _ = state.SaveState(cfg.StatePath, ps)
	return true
}

// ---- Background ABS TP gate & executor ----
func runAbsTPKeeper(ctx context.Context, up *atomic.Bool, ps *state.PersistedState, cfg Config) {
	// How often to check prices / try TP (tune if you hit rate limits)
	period := time.Duration(utils.GetenvFloat("ABS_TP_POLL_S", 5)) * time.Second
	if period <= 0 {
		period = 5 * time.Second
	}
	t := time.NewTicker(period)
	defer t.Stop()
	slog.Info("ABS TP keeper started", "product", cfg.ProductID, "period", period.String())

	for {
		select {
		case <-ctx.Done():
			slog.Info("ABS TP keeper stopped")
			return
		case <-t.C:
			abs := utils.GetenvFloat("ABS_TP_GBP", 0)
			bandGBP := utils.GetenvFloat("BAND_MIN_UPNL_GBP", 0.0)

			if abs <= 0 {
				slog.Info("ABS TP disabled", "ABS_TP_GBP", abs)
				continue
			}
			tkr := product.GetTicker()
			if tkr == nil || tkr.Price == "" {
				slog.Error("ABS TP: no ticker price for", "product", cfg.ProductID)
				continue
			}
			price, err := strconv.ParseFloat(tkr.Price, 64)
			if err != nil || price <= 0 {
				slog.Error("ABS TP: bad ticker price", "raw", tkr.Price, "err", err)
				continue
			}
			// maybeAbsTakeProfit is already idempotent and reconciles dust. :contentReference[oaicite:0]{index=0}
			// Position check
			if ps == nil || ps.HeldSize <= 0 || ps.EntryPrice <= 0 {
				continue
			}

			pnl := ps.HeldSize * (price - ps.EntryPrice)
			if pnl < abs && pnl < bandGBP {
				// slog.Info("ABS TP: below threshold", "pnl_gbp", fmt.Sprintf("%.2f", pnl), "thr", fmt.Sprintf("%.2f", abs))
				continue
			}

			// slog.Info("ABS TP: threshold met, attempting exit", "pnl_gbp", fmt.Sprintf("%.2f", pnl), "thr", fmt.Sprintf("%.2f", abs))
			maybeAbsTakeProfit(ps, cfg, price, price)
		}
	}
}

// ratchetStopEachBar lifts the stop while holding, using the same ATR/EMA blend as at entry.
// It NEVER lowers the stop. It also clamps the new stop to not exceed the current price.
// Uses envs: TRAIL_ENTRY_ATR_MULT (default 1.2), TRAIL_EMA12_ATR_MULT (default 0.8).
func ratchetStopEachBar(ps *state.PersistedState, ema12Now, atrNow, execPx, tick float64) {
	if ps == nil || ps.HeldSize <= 0 || ps.EntryPrice <= 0 {
		return
	}
	if !(atrNow > 0 && tick > 0 && execPx > 0) {
		return
	}

	trailEntryATR := utils.GetenvFloat("TRAIL_ENTRY_ATR_MULT", 1.2)
	trailEMAMult := utils.GetenvFloat("TRAIL_EMA12_ATR_MULT", 0.8)

	// Candidate from (entry - k1*ATR) vs (EMA12 - k2*ATR)
	c1 := ps.EntryPrice - trailEntryATR*atrNow
	c2 := ema12Now - trailEMAMult*atrNow
	cand := math.Max(c1, c2)

	// Never set a stop above the current price (for a long)
	if cand > execPx {
		cand = execPx
	}

	newStop := utils.RoundDown(cand, tick)
	if newStop > ps.HeldStop {
		ps.HeldStop = newStop
	}
}

/*
keeps your rank (Exit > Sell > Hold > Buy),
when same signal:
Exit → pick the one that exits more,
Buy → pick the one with a valid stop and larger size; if sizes ~equal, prefer the band buy (so your overlay can actually override),
Hold → pick the one with the better trailing stop (higher for longs), so you don’t discard a tighter trail update,
Sell → mirror Exit logic.
*/
func betterArbitrate(a, b datastructures.Decision) datastructures.Decision {
	rank := map[datastructures.Signal]int{
		datastructures.Exit: 4,
		datastructures.Sell: 3,
		datastructures.Buy:  2,
		datastructures.Hold: 1,
	}

	// Different ranks → higher wins
	if rank[b.Signal] != rank[a.Signal] {
		if rank[b.Signal] > rank[a.Signal] {
			return b
		}
		return a
	}

	// Same rank → tie-break by signal type
	switch a.Signal {
	case datastructures.Exit:
		// Prefer larger exit (risk-first). If equal, prefer one with a valid stop.
		if b.Size > a.Size+1e-12 {
			return b
		}
		if a.Size > b.Size+1e-12 {
			return a
		}
		// equal size: pick one that carries a stop; if both/none, keep a
		if (b.Stop > 0) && !(a.Stop > 0) {
			return b
		}
		return a

	case datastructures.Buy:
		// Prefer a decision that has a valid stop
		aHasStop := a.Stop > 0
		bHasStop := b.Stop > 0
		if bHasStop && !aHasStop {
			return b
		}
		if aHasStop && !bHasStop {
			return a
		}
		// Prefer larger intended size (encodes better risk-per-unit in your sizing logic)
		if b.Size > a.Size+1e-12 {
			return b
		}
		if a.Size > b.Size+1e-12 {
			return a
		}
		// Sizes ~equal → allow Bollinger overlay to override core when active
		if strings.Contains(strings.ToLower(b.Reason), "band") && !strings.Contains(strings.ToLower(a.Reason), "band") {
			return b
		}
		return a

	case datastructures.Hold:
		// Keep tighter trailing stop if provided (higher stop for longs)
		// Note: Hold decisions sometimes carry an updated Stop; keep the safer one.
		if b.Stop > a.Stop && b.Stop > 0 {
			return b
		}
		return a

	case datastructures.Sell:
		// Mirror Exit: prefer to reduce more; else prefer one with a valid stop
		if b.Size > a.Size+1e-12 {
			return b
		}
		if a.Size > b.Size+1e-12 {
			return a
		}
		if (b.Stop > 0) && !(a.Stop > 0) {
			return b
		}
		return a

	default:
		return a
	}
}

// RebuildEntryFromFills recomputes ps.EntryPrice from recent fills up to HeldSize.
// Do this after LoadExchangeState to avoid state<->orders cyclic imports.
func RebuildEntryFromFills(ps *state.PersistedState, productID string) {
	// If flat (or effectively flat), nothing to do.
	if ps.HeldSize <= utils.GetenvFloat("MIN_ACTIVE_POS_SIZE", 1e-4) {
		return
	}

	raw, err := orders.FetchFills(productID, 800)
	if err != nil || len(raw) == 0 {
		return
	}

	toTime := func(s string) time.Time {
		if t, err := time.Parse(time.RFC3339Nano, s); err == nil {
			return t
		}
		if t, err := time.Parse(time.RFC3339, s); err == nil {
			return t
		}
		return time.Time{}
	}

	efills := make([]utils.EntryFill, 0, len(raw))
	for _, f := range raw {
		px, _ := strconv.ParseFloat(strings.TrimSpace(f.Price), 64)
		if !(px > 0) {
			continue
		}

		var base float64
		if f.SizeInQuote {
			q, _ := strconv.ParseFloat(strings.TrimSpace(f.Size), 64)
			if px > 0 {
				base = q / px
			}
		} else {
			base, _ = strconv.ParseFloat(strings.TrimSpace(f.Size), 64)
		}
		if base <= 0 {
			continue
		}

		efills = append(efills, utils.EntryFill{
			Side:      strings.ToUpper(strings.TrimSpace(f.Side)),
			Price:     px,
			Base:      base,
			TradeTime: toTime(f.TradeTime),
		})
	}

	// Oldest -> newest for stable reconstruction
	sort.SliceStable(efills, func(i, j int) bool {
		ti, tj := efills[i].TradeTime, efills[j].TradeTime
		if ti.IsZero() || tj.IsZero() {
			return i < j
		}
		return ti.Before(tj)
	})

	if v := utils.ComputeEntryVWAPFromFills(efills, ps.HeldSize); v > 0 {
		ps.EntryPrice = v
	}
}

// chooseMakerAlgo places a maker-first order for entries (BUY) using either:
// - TryMakerFirstThenIOC (improve by 1 tick) or
// - TryPeggedMakerThenIOC (join touch),
// selected by spread or env override.
//
// Env: MAKER_ROUTER_MODE = {auto|improve|pegged} (default auto)
func chooseMakerAlgoForEntry(
	productID string,
	side string, // "BUY" only for now; can be extended
	limitPx float64, // anchor
	baseSize float64,
	ttl time.Duration,
	fallbackQuote float64, // for BUY IOC budgeting
	book *restBook,
) (string, bool, error) {
	mode := strings.ToLower(utils.Getenv("MAKER_ROUTER_MODE", "auto"))

	// Compute spread in ticks
	tick := product.SafeQuoteTick(productID)
	bid := book.BestBid()
	ask := book.BestAsk()
	spreadTicks := 0
	if tick > 0 && bid > 0 && ask > 0 {
		spreadTicks = int(math.Round((ask - bid) / tick))
	}

	usePegged := false
	switch mode {
	case "improve":
		usePegged = false
	case "pegged":
		usePegged = true
	default: // auto
		// If there is nothing to improve (≤1 tick), pegging is fine; otherwise improve by 1 tick.
		usePegged = (spreadTicks <= 1)
	}

	if usePegged {
		return orders.TryPeggedMakerThenIOC(productID, side, limitPx, baseSize, ttl, fallbackQuote)
	}
	return orders.TryMakerFirstThenIOC(productID, side, limitPx, baseSize, ttl, fallbackQuote)
}
