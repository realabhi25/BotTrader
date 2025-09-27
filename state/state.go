// state/state.go
package state

import (
	"BotTrader/accounts"
	"BotTrader/product"
	"BotTrader/utils"
	"encoding/json"
	"os"
	"sort"
	"strconv"
	"strings"
	"time"
)

// DefaultStatePath kept for compatibility (unused)
const DefaultStatePath = "state.json"

// PersistedState is now an exchange-derived snapshot (no disk I/O).
type PersistedState struct {
	// Meta
	Version   int       `json:"version"`
	SavedAt   time.Time `json:"saved_at"`
	ProductID string    `json:"product_id"`

	// Position
	HeldSize   float64 `json:"held_size"`   // total ETH (avail+hold), dust-filtered
	HeldStop   float64 `json:"held_stop"`   // inferred from open stop orders
	EntryPrice float64 `json:"entry_price"` // VWAP of recent net BUY fills up to HeldSize

	// Risk accounting
	InitialRisk float64 `json:"initial_risk"` // max(Entry - HeldStop, 0)

	// Accounting (best-effort seed)
	EquityStartGBP float64 `json:"equity_start_gbp"`
	FeeEMA         float64 `json:"fee_ema_bps"`
	SlipEMA        float64 `json:"slip_ema_bps"`

	// Exits (in-memory flags only)
	TP1Done bool `json:"tp1_done"`
	TP2Done bool `json:"tp2_done"`

	// Cooldown (compat display only)
	CooldownUntil  time.Time `json:"cooldown_until"`
	CooldownStep   int       `json:"cooldown_step"`
	BarsSinceEntry int
}

func NewDefaultState(productID string) *PersistedState {
	return &PersistedState{
		Version:        3,
		SavedAt:        time.Now().UTC(),
		ProductID:      productID,
		HeldSize:       0,
		HeldStop:       0,
		EntryPrice:     0,
		InitialRisk:    0,
		EquityStartGBP: 0,
		FeeEMA:         0,
		SlipEMA:        0,
		TP1Done:        false,
		TP2Done:        false,
		CooldownUntil:  time.Time{},
		CooldownStep:   0,
	}
}

// LoadState builds a fresh PersistedState by reading balances and reconstructing entry VWAP.
// PRODUCT_ID comes from env; defaults to ETH-GBP.
func LoadState(_ string) (*PersistedState, error) {
	pid := strings.TrimSpace(os.Getenv("PRODUCT_ID"))
	if pid == "" {
		pid = "ETH-GBP" // Default
	}

	ps := &PersistedState{}
	if err := LoadExchangeState(ps, pid); err != nil {
		return nil, err
	}
	return ps, nil
}

// SaveState is a no-op (intentionally no persistence).
func SaveState(_ string, _ *PersistedState) error { return nil }

// LoadExchangeState assembles a snapshot from wallet + fills + open orders.
// LoadExchangeState refreshes HeldSize from the wallet and reconstructs EntryPrice
// from recent fills using utils.ComputeEntryVWAPFromFills so the remaining
// inventory has a correct VWAP after partial exits or restarts.
// LoadExchangeState refreshes HeldSize from the wallet and normalizes to base
// increment. It intentionally avoids importing `orders` to prevent cyclic deps.
// EntryPrice is left as-is; callers can reconstruct it from fills outside state.
func LoadExchangeState(ps *PersistedState, productID string) error {
	// 1) Read ETH balances (avail + hold)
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

	// 2) Normalize to product base increment
	baseInc := product.SafeBaseInc(productID)
	if baseInc <= 0 {
		baseInc = utils.MinActivePosSize()
	}
	held := utils.RoundDown(ethAvail+ethHold, baseInc)

	// 3) Dust threshold via env (keeps state independent of `orders`)
	dust := utils.MinActivePosSize() // uses MIN_ACTIVE_POS_SIZE (env), same as reconcile

	// 4) Treat dust-or-less as flat; clear risk state
	if held <= dust {
		ps.HeldSize = 0
		ps.EntryPrice = 0
		ps.HeldStop = 0
		ps.InitialRisk = 0
		ps.TP1Done = false
		ps.TP2Done = false
		return nil
	}

	// 5) Persist non-zero position size (entry is reconstructed by caller)
	ps.HeldSize = held
	return nil
}

/* ------------------------
   Local copies of fetchers
   ------------------------ */

// --- fills ---

type fill struct {
	ProductID   string `json:"product_id"`
	TradeTime   string `json:"trade_time"`
	Side        string `json:"side"` // BUY/SELL
	Price       string `json:"price"`
	Size        string `json:"size"`          // base size unless SizeInQuote
	SizeInQuote bool   `json:"size_in_quote"` // if true, Size is quote (GBP)
	OrderID     string `json:"order_id"`
}

type fillsResp struct {
	Fills []fill `json:"fills"`
}

func fetchFills(productID string, limit int) ([]fill, error) {
	if limit <= 0 || limit > 1000 {
		limit = 400
	}
	path := os.Getenv("COINBASE_FILLS_URL")
	if strings.TrimSpace(path) == "" {
		path = "/api/v3/brokerage/orders/historical/fills"
	}
	params := map[string]string{
		"product_id": productID,
		"limit":      strconv.Itoa(limit),
	}
	resp, err := utils.CommonHTTPRequest("GET", path, nil, params)
	if err != nil {
		return nil, err
	}
	body, err := utils.ReadResponseBody(resp)
	if err != nil {
		return nil, err
	}
	var out fillsResp
	if err := json.Unmarshal([]byte(body), &out); err != nil {
		return nil, err
	}
	sort.Slice(out.Fills, func(i, j int) bool {
		return parseTime(out.Fills[i].TradeTime).Before(parseTime(out.Fills[j].TradeTime))
	})
	return out.Fills, nil
}

func parseTime(s string) time.Time {
	if s == "" {
		return time.Time{}
	}
	if t, err := time.Parse(time.RFC3339Nano, s); err == nil {
		return t
	}
	if t, err := time.Parse(time.RFC3339, s); err == nil {
		return t
	}
	if ms, err := strconv.ParseInt(s, 10, 64); err == nil {
		sec := ms / 1000
		ns := (ms % 1000) * int64(time.Millisecond)
		return time.Unix(sec, ns).UTC()
	}
	return time.Time{}
}

// Newest→older BUYs until HeldSize covered; SELL increases need.
// func computeEntryVWAPFromFills(fills []fill, heldSize float64) float64 {
// 	if heldSize <= 0 || len(fills) == 0 {
// 		return 0
// 	}
// 	need := heldSize
// 	sumNotional := 0.0
// 	sumBase := 0.0

// 	for i := len(fills) - 1; i >= 0 && need > 0; i-- {
// 		f := fills[i]
// 		px, _ := strconv.ParseFloat(f.Price, 64)
// 		if !(px > 0) {
// 			continue
// 		}
// 		if f.SizeInQuote {
// 			q, _ := strconv.ParseFloat(f.Size, 64)
// 			b := math.Abs(q / px)
// 			switch strings.ToUpper(f.Side) {
// 			case "BUY":
// 				take := math.Min(b, need)
// 				sumNotional += take * px
// 				sumBase += take
// 				need -= take
// 			case "SELL":
// 				need += b
// 			}
// 		} else {
// 			b, _ := strconv.ParseFloat(f.Size, 64)
// 			b = math.Abs(b)
// 			switch strings.ToUpper(f.Side) {
// 			case "BUY":
// 				take := math.Min(b, need)
// 				sumNotional += take * px
// 				sumBase += take
// 				need -= take
// 			case "SELL":
// 				need += b
// 			}
// 		}
// 	}
// 	if sumBase <= 0 {
// 		return 0
// 	}
// 	return sumNotional / sumBase
// }

// --- open orders / stops ---

type openOrder struct {
	OrderID            string          `json:"order_id"`
	ProductID          string          `json:"product_id"`
	Side               string          `json:"side"`
	Status             string          `json:"status"`
	OrderType          string          `json:"order_type"`
	OrderConfiguration json.RawMessage `json:"order_configuration"`
}

type openOrdersResp struct {
	Orders []openOrder `json:"orders"`
}

func fetchOpenOrders(productID string) ([]openOrder, error) {
	path := os.Getenv("COINBASE_OPEN_ORDERS_URL")
	if strings.TrimSpace(path) == "" {
		path = "/api/v3/brokerage/orders/historical/open_orders"
	}
	params := map[string]string{
		"product_id": productID,
		"limit":      "250",
	}
	resp, err := utils.CommonHTTPRequest("GET", path, nil, params)
	if err != nil {
		return nil, err
	}
	body, err := utils.ReadResponseBody(resp)
	if err != nil {
		return nil, err
	}
	var out openOrdersResp
	if err := json.Unmarshal([]byte(body), &out); err != nil {
		return nil, err
	}
	return out.Orders, nil
}

func extractActiveSellStop(orders []openOrder) float64 {
	stop := 0.0
	for _, o := range orders {
		if strings.ToUpper(o.Side) != "SELL" {
			continue
		}
		sp := sniffStopPrice(o.OrderConfiguration)
		if sp <= 0 {
			continue
		}
		if stop <= 0 || sp < stop {
			stop = sp
		}
	}
	return stop
}

func sniffStopPrice(raw json.RawMessage) float64 {
	if len(raw) == 0 {
		return 0
	}
	// {"stop_limit_gtd":{"stop_price":"..."}}
	var s1 struct {
		StopLimitGTD *struct {
			StopPrice string `json:"stop_price"`
		} `json:"stop_limit_gtd"`
	}
	if json.Unmarshal(raw, &s1) == nil && s1.StopLimitGTD != nil {
		if p, err := strconv.ParseFloat(s1.StopLimitGTD.StopPrice, 64); err == nil && p > 0 {
			return p
		}
	}
	// {"stop_limit_gtc":{"stop_price":"..."}}
	var s2 struct {
		StopLimitGTC *struct {
			StopPrice string `json:"stop_price"`
		} `json:"stop_limit_gtc"`
	}
	if json.Unmarshal(raw, &s2) == nil && s2.StopLimitGTC != nil {
		if p, err := strconv.ParseFloat(s2.StopLimitGTC.StopPrice, 64); err == nil && p > 0 {
			return p
		}
	}
	// generic {"stop_price":"..."}
	var s3 struct {
		StopPrice string `json:"stop_price"`
	}
	if json.Unmarshal(raw, &s3) == nil {
		if p, err := strconv.ParseFloat(s3.StopPrice, 64); err == nil && p > 0 {
			return p
		}
	}
	return 0
}
