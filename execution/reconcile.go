package execution

import (
	"BotTrader/accounts"
	"BotTrader/orders"
	"BotTrader/product"
	"BotTrader/state"
	"BotTrader/utils"
	"log/slog"
	"math"
	"strconv"
	"strings"
	"time"
)

// ReconcileAfterExit waits briefly for fills (if orderIDs are provided),
// then polls wallet as the source of truth and clears flat when the remainder
// is either <= MIN_ACTIVE_POS_SIZE or below fee/notional guard (logical zero).
func ReconcileAfterExit(ps *state.PersistedState, productID string, orderIDs ...string) {
	// 1) If caller provided any order IDs, give fills a short chance to settle.
	if len(orderIDs) > 0 {
		deadline := time.Now().Add(8 * time.Second)
		for _, oid := range orderIDs {
			oid = strings.TrimSpace(oid)
			if oid == "" {
				continue
			}
			if _, err := orders.WaitFills(oid, time.Until(deadline)); err != nil { // uses PRODUCT_ID env :contentReference[oaicite:9]{index=9}
				slog.Warn("post-exit fills wait", "order_id", oid, "err", err.Error())
			}
		}
	}

	// 2) Wallet is the source of truth. Poll briefly until stable enough.
	baseInc := product.SafeBaseInc(productID) // resilient fallback to 1e-8 :contentReference[oaicite:10]{index=10}
	minActive := utils.MinActivePosSize()     // env MIN_ACTIVE_POS_SIZE (you set 1e-8) :contentReference[oaicite:11]{index=11}

	const (
		maxWait  = 3 * time.Second
		interval = 250 * time.Millisecond
	)
	stopAt := time.Now().Add(maxWait)

	for {
		// Refresh wallet; don't decide flat on a failed sync.
		if _, err := UpdateHeldFromWallet(ps, productID); err != nil {
			slog.Warn("wallet sync after EXIT failed", "err", err.Error())
			if time.Now().After(stopAt) {
				slog.Warn("reconcile timeout after sync errors", "held", ps.HeldSize)
				return
			}
			time.Sleep(interval)
			continue
		}

		// Flat by env "min active" (keeps consistent with state snapshot) :contentReference[oaicite:12]{index=12}
		if ps.HeldSize <= minActive {
			ResetFlatState(ps)
			return
		}

		// Flat by notional/fee guard — mirrors SELL IOC & SweepDustSell logic. :contentReference[oaicite:13]{index=13} :contentReference[oaicite:14]{index=14}
		bestBid := 0.0
		if t := product.GetTicker(); t != nil {
			if t.BestBid != "" {
				if b, err := strconv.ParseFloat(t.BestBid, 64); err == nil && b > 0 {
					bestBid = b
				}
			}
			if bestBid <= 0 && t.Price != "" { // fallback to last price, like elsewhere
				if p, err := strconv.ParseFloat(t.Price, 64); err == nil && p > 0 {
					bestBid = p
				}
			}
		}
		if bestBid > 0 {
			estNotional := bestBid * ps.HeldSize
			minByFee := utils.MinNotionalForTargetBps(
				utils.MaxEffectiveFeeBPS(),
				utils.TakerFeeRatePct(),
				utils.MinFeeGBP(),
			) // same guard used in Sell and SweepDustSell :contentReference[oaicite:15]{index=15}
			minTrade := math.Max(utils.MinTradeGBP(), minByFee)
			if estNotional < minTrade {
				slog.Warn("remainder below notional/fee guard; marking flat",
					"held", ps.HeldSize, "est_notional", estNotional, "min_notional", minTrade)
				ResetFlatState(ps)
				return
			}
		}

		// Conservative deterministic fallback: single base step
		if ps.HeldSize <= baseInc {
			ResetFlatState(ps)
			return
		}

		if time.Now().After(stopAt) {
			slog.Warn("reconcile timeout (non-flat remainder)",
				"held", ps.HeldSize, "min_active", minActive, "base_inc", baseInc)
			return
		}
		time.Sleep(interval)
	}
}

// UpdateHeldFromWallet reads ETH balances (avail + hold) across ETH & ETH2,
// rounds to base increment, zeroes out dust (by MIN_ACTIVE_POS_SIZE), updates ps.HeldSize and returns it.
func UpdateHeldFromWallet(ps *state.PersistedState, productID string) (float64, error) {
	ma := accounts.ListAccounts()

	var ethAvail, ethHold float64
	for _, a := range ma.Accounts {
		switch a.Currency {
		case "ETH", "ETH2", "BTC":
			if v := a.AvailableBalance.Value; v != "" {
				if f, err := strconv.ParseFloat(v, 64); err == nil {
					ethAvail += f
				}
			}
			if v := a.Hold.Value; v != "" {
				if f, err := strconv.ParseFloat(v, 64); err == nil {
					ethHold += f
				}
			}
		}
	}

	baseInc := product.SafeBaseInc(productID) // :contentReference[oaicite:16]{index=16}
	if baseInc <= 0 {
		baseInc = utils.MinActivePosSize()
	}
	held := utils.RoundDown(ethAvail+ethHold, baseInc)

	// Treat tiny balances as flat using the same env knob as state snapshots. :contentReference[oaicite:17]{index=17} :contentReference[oaicite:18]{index=18}
	if held <= utils.MinActivePosSize() {
		ps.HeldSize = 0
		return 0, nil
	}

	ps.HeldSize = held
	return ps.HeldSize, nil
}

// ResetFlatState clears position-related state after a confirmed full exit.
func ResetFlatState(ps *state.PersistedState) {
	ps.HeldSize = 0
	ps.HeldStop = 0
	ps.EntryPrice = 0
	ps.InitialRisk = 0
	ps.TP1Done = false
	ps.TP2Done = false
}
