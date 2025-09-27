// ==========================
// FILE: execution/stop_manager.go
// ==========================
package execution

import (
	"BotTrader/orders"
	"BotTrader/product"
	"BotTrader/state"
	"BotTrader/utils"
	"errors"
	"log/slog"
	"math"
	"strings"
	"sync"
	"time"
)

// Thread-safe view of state we can read without disk I/O.
type PositionView interface {
	Get() (ps *state.PersistedState, ok bool)
}
type posView struct {
	mu sync.RWMutex
	ps *state.PersistedState
}

func NewPosView(ps *state.PersistedState) *posView { return &posView{ps: ps} }
func (v *posView) Get() (*state.PersistedState, bool) {
	v.mu.RLock()
	defer v.mu.RUnlock()
	if v.ps == nil {
		return nil, false
	}
	return v.ps, true
}
func (v *posView) Update(fn func(*state.PersistedState)) {
	v.mu.Lock()
	defer v.mu.Unlock()
	if v.ps != nil {
		fn(v.ps)
	}
}

// Book gives best bid/ask/mid. Use BestBid for sell-stop decisions.
type Book interface {
	BestBid() float64
	BestAsk() float64
	Mid() float64
}

type Config struct {
	ProductID    string
	Tick         float64
	TTL          time.Duration // kept for compatibility; unused in IOC logic
	PollInterval time.Duration
	// Gate is an optional predicate; when provided, RunStopManager will only
	// evaluate and fire stops if Gate() returns true. Use it to restrict
	// stop firing to certain regimes (e.g., only in downtrends).
	Gate func() bool
}

// RunStopManager aggressively enforces stops:
// - If bid <= stop by ≥ threshold → SELL via IOC (no maker-first)
// - Debounced to avoid duplicate fires
// - Dust-aware: ignore tiny leftovers that would be EV-negative after fees
func RunStopManager(cfg Config, v *posView, book Book) {
	if cfg.Tick <= 0 {
		cfg.Tick = product.SafeQuoteTick(cfg.ProductID)
		if cfg.Tick <= 0 {
			cfg.Tick = 0.01
		}
	}
	t := time.NewTicker(cfg.PollInterval)
	defer t.Stop()

	// thresholds (env-tunable)
	stopBreachBps := utils.GetenvFloat("STOP_BREACH_IOC_BPS", 3)      // ≥ 3 bps below stop → fire IOC
	stopDebounceMs := int(utils.GetenvFloat("STOP_DEBOUNCE_MS", 800)) // suppress refires within this window
	useBidNotMid := strings.ToLower(utils.Getenv("STOP_USE_BID", "true")) == "true"

	var lastFire time.Time
	baseInc := product.SafeBaseInc(cfg.ProductID)
	if baseInc <= 0 {
		baseInc = utils.MinActivePosSize()
	}

	for range t.C {
		if cfg.Gate != nil && !cfg.Gate() {
			continue
		}
		ps, ok := v.Get()
		if !ok || ps == nil || ps.HeldSize <= 0 || ps.HeldStop <= 0 || ps.EntryPrice <= 0 {
			continue
		}

		// Choose a conservative mark for SELL stops: best bid preferred
		var mark float64
		if useBidNotMid {
			mark = book.BestBid()
		} else {
			mark = book.Mid()
			if mark <= 0 {
				mark = book.BestBid()
			}
		}
		if !(mark > 0) {
			continue
		}

		// Check breach against stop with small hysteresis
		if mark > ps.HeldStop {
			continue
		}
		breachBps := (ps.HeldStop - mark) / mark * 1e4
		if breachBps < stopBreachBps && ps.HeldStop-mark < cfg.Tick {
			// tiny poke → let main loop handle trail tightening
			continue
		}
		if time.Since(lastFire) < time.Duration(stopDebounceMs)*time.Millisecond {
			continue
		}

		// Determine executable qty: wallet clamp + round to base increment
		// Cancel any working post-only SELL to release held ETH before IOC
		orders.CancelWorkingSellOrders(cfg.ProductID)
		time.Sleep(200 * time.Millisecond) // let hold release; tiny pause
		walletETH, _ := orders.GetWalletETH()
		qty := math.Min(ps.HeldSize, walletETH*(1-1e-6))
		if qty <= 0 {
			slog.Warn("STOP breach but no wallet ETH/BTC (skipping)", "mark", mark, "stop", ps.HeldStop)
			lastFire = time.Now()
			continue
		}
		qty = utils.RoundDown(qty, baseInc)

		// Dust-aware: don't market-out EV-negative micro remainders
		dust := orders.DustThreshold(cfg.ProductID)
		if qty < dust {
			slog.Info("STOP: qty below dust threshold; clearing local position", "qty", qty, "dust", dust)
			v.Update(func(s *state.PersistedState) {
				s.HeldSize = 0
				s.HeldStop = 0
				s.EntryPrice = 0
				s.InitialRisk = 0
				s.TP1Done = false
				s.TP2Done = false
			})
			lastFire = time.Now()
			_ = orders.SweepDustSell(cfg.ProductID)
			continue
		}

		slog.Info("STOP breach: firing IOC exit",
			"bid_or_mid", mark, "stop", ps.HeldStop, "qty", qty, "breach_bps", breachBps)

		// IOC SELL (no maker-first)
		if _, err := orders.SellBaseSizeIOC(cfg.ProductID, qty); err != nil {
			// If it's just a min-notional/dust guard, clear state and move on.
			if errors.Is(err, orders.ErrBelowMinNotional) {
				slog.Warn("IOC stop exit blocked by notional/dust; clearing local position", "err", err.Error())
				v.Update(func(s *state.PersistedState) {
					s.HeldSize = 0
					s.HeldStop = 0
					s.EntryPrice = 0
					s.InitialRisk = 0
					s.TP1Done = false
					s.TP2Done = false
				})
				lastFire = time.Now()
				_ = orders.SweepDustSell(cfg.ProductID)
				continue
			}
			// Retry once quickly; otherwise log and let main loop reconcile
			slog.Warn("IOC stop exit failed, retrying once", "err", err.Error())
			if _, err2 := orders.SellBaseSizeIOC(cfg.ProductID, qty); err2 != nil {
				slog.Error("IOC stop exit final failure", "err", err2.Error())
			} else {
				// Retry succeeded → clear position and sweep dust
				v.Update(func(s *state.PersistedState) {
					s.HeldSize = 0
					s.HeldStop = 0
					s.EntryPrice = 0
					s.InitialRisk = 0
					s.TP1Done = false
					s.TP2Done = false
				})
				_ = orders.SweepDustSell(cfg.ProductID)
			}
		} else {
			// On success, clear local in-memory position snapshot.
			ReconcileAfterExit(ps, cfg.ProductID)
			_ = orders.SweepDustSell(cfg.ProductID)
		}
		lastFire = time.Now()
	}
}
