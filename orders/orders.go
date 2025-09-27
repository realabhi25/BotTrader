// orders.go
package orders

import (
	"BotTrader/accounts"
	"BotTrader/product"
	"BotTrader/state"
	"BotTrader/utils"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"math"
	"os"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/google/uuid"
)

/*
=========================

	Tiny helpers
	=========================
*/
func roundDownQty(q, inc float64) float64 {
	if inc <= 0 {
		return q
	}
	return math.Floor(q/inc) * inc
}
func parseF(s string) float64        { v, _ := strconv.ParseFloat(s, 64); return v }
func roundDown(x, s float64) float64 { return utils.RoundDown(x, s) }
func roundUp(x, s float64) float64   { return utils.RoundUp(x, s) }
func ifnz[T any](v float64, f func(float64) T) T {
	var z T
	if !(v > 0) {
		return z
	}
	return f(v)
}

/* =========================
   Wallet shims
   ========================= */

func getBalances() (gbpAvail, ethAvail float64, err error) {
	accs := accounts.ListAccounts()
	for _, a := range accs.Accounts {
		switch a.Currency {
		case "GBP":
			if v, e := strconv.ParseFloat(a.AvailableBalance.Value, 64); e == nil {
				gbpAvail = v
			}
		case "ETH", "ETH2", "BTC":
			if v, e := strconv.ParseFloat(a.AvailableBalance.Value, 64); e == nil {
				ethAvail += v
			}
		}
	}
	return
}
func GetWalletETH() (float64, error) { _, eth, err := getBalances(); return eth, err }
func GetWalletEth() (float64, error) { return GetWalletETH() }
func GetWalletGBP() (float64, error) { gbp, _, err := getBalances(); return gbp, err }

/* =========================
   Dust handling
   ========================= */

// DustThreshold returns a conservative minimum *size* (in base units) at which we attempt a dust sweep.
// It is size-only and MUST be paired with a notional/fee guard elsewhere.
// Priority: product BaseMin (base units) -> DUST_BASE_MULT * baseIncrement -> floor fallback.
//
// Env: DUST_BASE_MULT (default 2)
func DustThreshold(productID string) float64 {
	// 1) Prefer venue-provided per-product base minimum (in base units).
	if v := product.BaseMin(productID); v > 0 {
		return v
	}

	// 2) Otherwise, derive from base increment and a configurable multiplier.
	inc := product.SafeBaseInc(productID)
	if inc <= 0 {
		inc = utils.MinActivePosSize() // safe floor in base units
	}
	mult := utils.GetenvFloat("DUST_BASE_MULT", 2) // was hardcoded; comment said 50
	if mult < 1 {
		mult = 1
	}
	return mult * inc
}

func isDust(sz float64, productID string) bool {
	return sz > 0 && sz < DustThreshold(productID)
}

/* =========================
   Ticker helper
   ========================= */

func bestBidAsk(productID string) (bestBid, bestAsk float64) {
	if t := product.GetTicker(); t != nil {
		if t.BestBid != "" {
			bestBid, _ = strconv.ParseFloat(t.BestBid, 64)
		}
		if t.BestAsk != "" {
			bestAsk, _ = strconv.ParseFloat(t.BestAsk, 64)
		}
	}
	return
}

/* =========================
   MARKET IOC
   ========================= */

var ErrBelowMinNotional = errors.New("below min notional (fee guard)")

type placeOrderResp struct {
	Success         bool `json:"success"`
	SuccessResponse struct {
		OrderID         string `json:"order_id"`
		ProductID       string `json:"product_id"`
		Side            string `json:"side"`
		ClientOrderID   string `json:"client_order_id"`
		AttachedOrderID string `json:"attached_order_id"`
	} `json:"success_response"`
	FailureReason string          `json:"failure_reason"`
	ErrorResponse json.RawMessage `json:"error_response"`
}

func placeMarketIOC(productID, side string, baseSize, quoteSize float64) (string, error) {
	type marketIOC struct {
		BaseSize  string `json:"base_size,omitempty"`
		QuoteSize string `json:"quote_size,omitempty"`
	}
	type orderConfiguration struct {
		MarketMarketIOC marketIOC `json:"market_market_ioc"`
	}
	type placeOrderReq struct {
		ClientOrderID      string             `json:"client_order_id"`
		ProductID          string             `json:"product_id"`
		Side               string             `json:"side"`
		OrderConfiguration orderConfiguration `json:"order_configuration"`
	}

	pr, err := product.GetProduct(productID)
	if err != nil {
		return "", fmt.Errorf("get product: %w", err)
	}
	baseInc := parseF(pr.BaseIncrement)
	if baseInc <= 0 {
		baseInc = product.SafeBaseInc(productID)
	}
	quoteInc := parseF(pr.QuoteIncrement)
	if quoteInc <= 0 {
		quoteInc = product.SafeQuoteTick(productID)
	}
	quoteMin := parseF(pr.QuoteMinSize)

	// SELL-by-base dust guard (we cannot scale size up)
	if strings.ToUpper(side) == "SELL" && isDust(baseSize, productID) {
		return "", ErrBelowMinNotional
	}

	if baseSize > 0 {
		baseSize = utils.RoundDown(baseSize, baseInc)
	}
	if quoteSize > 0 {
		// BUY-by-quote taker min notional (fee floor)
		minByFee := utils.MinNotionalForTargetBps(utils.MaxEffectiveFeeBPS(), utils.TakerFeeRatePct(), utils.MinFeeGBP())
		if math.IsInf(minByFee, 1) || math.IsNaN(minByFee) {
			minByFee = 0 // if target < taker bps -> impossible to satisfy; fall back to platform mins
		}
		minTrade := math.Max(quoteMin, math.Max(utils.MinTradeGBP(), minByFee))

		// Skip re-bump if caller already applied headroom (prevents overshoot)
		trust := strings.ToLower(utils.Getenv("IOC_TRUSTS_CALLER_HEADROOM", "false")) == "true"
		if !trust {
			headroom := utils.GetenvFloat("FEE_BUFFER_PCT", 0.005)
			if headroom < 0 {
				headroom = 0
			}
			quoteSize *= (1 + headroom)
		}
		// Always clamp to minTrade AFTER rounding
		quoteSize = utils.RoundDown(quoteSize, quoteInc)
		if quoteSize < minTrade {
			quoteSize = utils.RoundUp(minTrade, quoteInc)
		}
	}

	// SELL-by-base taker notional guard too (avoid EV-negative micro sells)
	if strings.ToUpper(side) == "SELL" && baseSize > 0 {
		bid, _ := bestBidAsk(productID)
		estPx := bid
		if estPx <= 0 {
			// fallback to last known tick price via product ticker.Price if present
			if t := product.GetTicker(); t != nil {
				if p := parseF(t.Price); p > 0 {
					estPx = p
				}
			}
		}
		if estPx > 0 {
			notional := estPx * baseSize
			minByFee := utils.MinNotionalForTargetBps(utils.MaxEffectiveFeeBPS(), utils.TakerFeeRatePct(), utils.MinFeeGBP())
			if math.IsInf(minByFee, 1) || math.IsNaN(minByFee) {
				minByFee = 0
			}
			minTrade := math.Max(utils.MinTradeGBP(), minByFee)
			if notional < minTrade || isDust(baseSize, productID) {
				return "", ErrBelowMinNotional
			}
		}
	}

	if !(baseSize > 0 || quoteSize > 0) {
		return "", fmt.Errorf("invalid market size")
	}

	reqBody := placeOrderReq{
		ClientOrderID: uuid.New().String(),
		ProductID:     productID,
		Side:          strings.ToUpper(side),
		OrderConfiguration: orderConfiguration{
			MarketMarketIOC: marketIOC{
				BaseSize:  ifnz(baseSize, func(v float64) string { return fmt.Sprintf("%.12f", v) }),
				QuoteSize: ifnz(quoteSize, func(v float64) string { return fmt.Sprintf("%.8f", v) }),
			},
		},
	}
	body, _ := json.Marshal(reqBody)

	ordersPath := os.Getenv("COINBASE_ORDER_URL")
	if ordersPath == "" {
		ordersPath = "/api/v3/brokerage/orders"
	}
	resp, err := utils.CommonHTTPRequest("POST", ordersPath, body, nil)
	if err != nil {
		return "", err
	}
	defer resp.Body.Close()

	raw, _ := io.ReadAll(resp.Body)
	var out placeOrderResp
	if err := json.Unmarshal(raw, &out); err != nil {
		slog.Error("placeMarketIOC decode", "err", err, "body", string(raw))
		return "", fmt.Errorf("decode order response: %w", err)
	}
	if !out.Success {
		return "", fmt.Errorf("order failed: %s %s", out.FailureReason, string(out.ErrorResponse))
	}
	oid := strings.TrimSpace(out.SuccessResponse.OrderID)
	if oid == "" {
		return "", fmt.Errorf("order accepted without order_id")
	}
	slog.Info("Placed MARKET IOC", "order_id", oid, "side", side, "base", baseSize, "quote", quoteSize)
	return oid, nil
}

func PlaceMarketIOC(productID, side string, baseSize, quoteSize float64) (string, error) {
	return placeMarketIOC(productID, side, baseSize, quoteSize)
}

func BuyQuoteIOC(productID string, quoteSize float64) (string, error) {
	if !(quoteSize > 0) {
		return "", fmt.Errorf("invalid quote size")
	}
	return placeMarketIOC(productID, "BUY", 0, quoteSize)
}

func SellBaseSizeIOC(productID string, qty float64) (string, error) {
	if !(qty > 0) {
		return "", fmt.Errorf("invalid base qty")
	}
	if isDust(qty, productID) {
		return "", ErrBelowMinNotional
	}
	oid, err := placeMarketIOC(productID, "SELL", qty, 0)
	if err != nil {
		return "", err
	}
	_, _ = WaitFills(oid, 20*time.Second) // best-effort
	return oid, nil
}

func SellAllETH(productID string) error {
	pr, err := product.GetProduct(productID)
	if err != nil {
		return fmt.Errorf("get product: %w", err)
	}
	baseInc := parseF(pr.BaseIncrement)
	baseMin := parseF(pr.BaseMinSize)
	if baseInc <= 0 {
		baseInc = product.SafeBaseInc(productID)
	}

	_, eth, err := getBalances()
	if err != nil {
		return err
	}
	qty := utils.RoundDown(eth, baseInc)
	minQty := math.Max(baseMin, DustThreshold(productID))
	if qty < minQty {
		return fmt.Errorf("not enough ETH/BTC to sell (qty=%.12f < min=%.12f)", qty, minQty)
	}
	_, err = placeMarketIOC(productID, "SELL", qty, 0)
	return err
}

/* =========================
   LIMIT post-only (maker)
   ========================= */

type limitGTD struct {
	BaseSize   string `json:"base_size"`
	LimitPrice string `json:"limit_price"`
	PostOnly   bool   `json:"post_only"`
	EndTime    string `json:"end_time"` // RFC3339
}
type orderConfLimitGTD struct {
	LimitLimitGTD limitGTD `json:"limit_limit_gtd"`
}
type placeLimitReq struct {
	ClientOrderID      string            `json:"client_order_id"`
	ProductID          string            `json:"product_id"`
	Side               string            `json:"side"`
	OrderConfiguration orderConfLimitGTD `json:"order_configuration"`
}

var workingMaker sync.Map // key: PRODUCT|SIDE -> orderID

func workingKey(productID, side string) string {
	return strings.ToUpper(productID) + "|" + strings.ToUpper(side)
}
func rememberWorkingMaker(productID, side, orderID string) {
	workingMaker.Store(workingKey(productID, side), orderID)
}
func cancelExistingWorkingMaker(productID, side string) {
	if v, ok := workingMaker.Load(workingKey(productID, side)); ok {
		if oid, _ := v.(string); oid != "" {
			if err := CancelOrder(oid); err != nil {
				slog.Warn("cancel existing maker failed", "order_id", oid, "err", err)
			}
		}
		workingMaker.Delete(workingKey(productID, side))
	}
}

// CancelWorkingMaker exposes the internal cancellation for callers outside this package.
// Safe to call even if there is no tracked maker (no-op).
func CancelWorkingMaker(productID, side string) {
	cancelExistingWorkingMaker(productID, side)
}

// CancelWorkingSellOrders is a convenience wrapper for EXIT use-cases.
func CancelWorkingSellOrders(productID string) {
	cancelExistingWorkingMaker(productID, "SELL")
}

func PlaceLimitPostOnly(productID, side string, limitPx, baseSize float64, ttl time.Duration) (string, error) {
	if !(limitPx > 0 && baseSize > 0) {
		return "", fmt.Errorf("invalid limit px/size")
	}
	if isDust(baseSize, productID) {
		return "", ErrBelowMinNotional
	}
	side = strings.ToUpper(side)
	if side != "BUY" && side != "SELL" {
		return "", fmt.Errorf("invalid side %q", side)
	}

	// defensive tick
	tick := product.SafeQuoteTick(productID)
	if tick <= 0 {
		tick = 0.01
	}

	// light join/improve logic
	adj := limitPx
	if tkr := product.GetTicker(); tkr != nil {
		bestBid := parseF(tkr.BestBid)
		bestAsk := parseF(tkr.BestAsk)
		spread := 0.0
		if bestBid > 0 && bestAsk > 0 {
			spread = bestAsk - bestBid
		}
		switch side {
		case "BUY":
			if bestBid > 0 {
				target := bestBid
				if bestAsk > 0 && spread >= 2*tick {
					target = math.Min(bestAsk-tick, bestBid+tick)
				}
				adj = roundDown(math.Min(limitPx, target), tick)
				if bestAsk > 0 && adj >= bestAsk {
					adj = roundDown(bestAsk-tick, tick)
				}
			}
		case "SELL":
			if bestAsk > 0 {
				target := bestAsk
				if bestBid > 0 && spread >= 2*tick {
					target = math.Max(bestBid+tick, bestAsk-tick)
				}
				adj = roundUp(math.Max(limitPx, target), tick)
				if bestBid > 0 && adj <= bestBid {
					adj = roundUp(bestBid+tick, tick)
				}
			}
		}
	}

	// clamp TTL within env bounds
	ttlMin := time.Duration(utils.GetenvFloat("TTL_MIN_SECONDS", 3)) * time.Second
	ttlMax := time.Duration(utils.GetenvFloat("TTL_MAX_SECONDS", 30)) * time.Second
	if ttl < ttlMin {
		ttl = ttlMin
	}
	if ttl > ttlMax {
		ttl = ttlMax
	}

	req := placeLimitReq{
		ClientOrderID: uuid.New().String(),
		ProductID:     productID,
		Side:          side,
		OrderConfiguration: orderConfLimitGTD{
			LimitLimitGTD: limitGTD{
				BaseSize:   fmt.Sprintf("%.12f", baseSize),
				LimitPrice: fmt.Sprintf("%.2f", adj),
				PostOnly:   true,
				EndTime:    time.Now().UTC().Add(ttl).Format(time.RFC3339),
			},
		},
	}
	ordersPath := os.Getenv("COINBASE_ORDER_URL")
	if ordersPath == "" {
		ordersPath = "/api/v3/brokerage/orders"
	}
	body, _ := json.Marshal(req)

	slog.Info("Placed LIMIT post-only", "side", side, "limit", adj, "size", baseSize, "ttl", ttl)

	resp, err := utils.CommonHTTPRequest("POST", ordersPath, body, nil)
	if err != nil {
		return "", err
	}
	defer resp.Body.Close()

	var out placeOrderResp
	if err := json.NewDecoder(resp.Body).Decode(&out); err != nil {
		return "", fmt.Errorf("decode place order: %w", err)
	}
	if !out.Success {
		msg := out.FailureReason
		if msg == "" {
			msg = "unknown error"
		}
		return "", errors.New(msg)
	}
	oid := strings.TrimSpace(out.SuccessResponse.OrderID)
	if oid == "" {
		return "", fmt.Errorf("order accepted without id")
	}
	rememberWorkingMaker(productID, side, oid)
	slog.Info("Success Limit post-only Order", "oid", oid, "side", side, "limit", adj, "size", baseSize, "ttl", ttl)
	return oid, nil
}

/* =========================
   Cancel
   ========================= */

type cancelOrdersReq struct {
	OrderIDs []string `json:"order_ids"`
}
type cancelOrdersResp struct {
	Results []struct {
		Success       bool   `json:"success"`
		FailureReason string `json:"failure_reason"`
		OrderID       string `json:"order_id"`
	} `json:"results"`
}

func CancelOrder(orderID string) error {
	if strings.TrimSpace(orderID) == "" {
		return fmt.Errorf("cancel: empty id")
	}
	path := os.Getenv("COINBASE_ORDER_CANCEL_URL")
	if path == "" {
		path = "/api/v3/brokerage/orders/batch_cancel"
	}
	body, _ := json.Marshal(cancelOrdersReq{OrderIDs: []string{orderID}})
	resp, err := utils.CommonHTTPRequest("POST", path, body, nil)
	if err != nil {
		return fmt.Errorf("cancel request failed: %w", err)
	}
	defer resp.Body.Close()

	var out cancelOrdersResp
	if err := json.NewDecoder(resp.Body).Decode(&out); err != nil {
		return fmt.Errorf("decode cancel: %w", err)
	}
	if len(out.Results) == 0 || !out.Results[0].Success {
		reason := ""
		if len(out.Results) > 0 {
			reason = out.Results[0].FailureReason
		}
		return fmt.Errorf("cancel failed: %s", reason)
	}
	slog.Info("order cancelled", "order_id", orderID)
	return nil
}

/* =========================
   Fills (per-order + history)
   ========================= */

type Fill struct {
	ProductID   string `json:"product_id"`
	TradeTime   string `json:"trade_time"`
	Side        string `json:"side"`  // BUY/SELL
	Price       string `json:"price"` // quote px
	Size        string `json:"size"`  // base or quote (if SizeInQuote)
	SizeInQuote bool   `json:"size_in_quote"`
	Commission  string `json:"commission"` // fee (quote)
	Liquidity   string `json:"liquidity"`  // MAKER/TAKER
	OrderID     string `json:"order_id"`
}

type fillsResp struct {
	Fills []Fill `json:"fills"`
}

func FetchFills(productID string, limit int) ([]Fill, error) {
	if limit <= 0 || limit > 1000 {
		limit = 400
	}
	path := os.Getenv("COINBASE_FILLS_URL")
	if strings.TrimSpace(path) == "" {
		path = "/api/v3/brokerage/orders/historical/fills"
	}
	params := map[string]string{"product_id": productID, "limit": strconv.Itoa(limit)}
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
		return nil, fmt.Errorf("decode fills: %w", err)
	}
	// oldest → newest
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

// Poll fills for an order id (best-effort)
func WaitFills(orderID string, timeout time.Duration) ([]Fill, error) {
	if strings.TrimSpace(orderID) == "" {
		return nil, fmt.Errorf("empty order id")
	}
	deadline := time.Now().Add(timeout)
	productID := strings.TrimSpace(os.Getenv("PRODUCT_ID"))
	if productID == "" {
		productID = os.Getenv("PRODUCT_ID")
	}
	for time.Now().Before(deadline) {
		f, err := FetchFills(productID, 250)
		if err == nil {
			var out []Fill
			for _, x := range f {
				if x.OrderID == orderID {
					out = append(out, x)
				}
			}
			if len(out) > 0 {
				return out, nil
			}
		}
		time.Sleep(500 * time.Millisecond)
	}
	return nil, fmt.Errorf("fills not found for %s within %s", orderID, timeout.String())
}

// FillVWAP returns (avgPx, baseFilled, quoteFilled) for an order id.
func FillVWAP(orderID string) (avgPx, baseFilled, quoteFilled float64, err error) {
	fills, err := WaitFills(orderID, 8*time.Second)
	if err != nil {
		return 0, 0, 0, err
	}

	var base, quote float64
	for _, f := range fills {
		px := parseF(f.Price)
		if px <= 0 {
			continue
		}
		if f.SizeInQuote {
			q := parseF(f.Size)
			quote += q
			base += q / px
		} else {
			b := parseF(f.Size)
			base += b
			quote += b * px
		}
	}
	if base > 0 {
		return quote / base, base, quote, nil
	}
	return 0, 0, 0, nil
}

// ComputeEntryVWAPFromFills reconstructs entry VWAP for current inventory.
func ComputeEntryVWAPFromFills(fills []Fill, heldSize float64) float64 {
	if heldSize <= 0 || len(fills) == 0 {
		return 0
	}
	need := heldSize
	var q, b float64
	for i := len(fills) - 1; i >= 0 && need > 0; i-- {
		f := fills[i]
		px := parseF(f.Price)
		if px <= 0 {
			continue
		}
		switch strings.ToUpper(f.Side) {
		case "BUY":
			if f.SizeInQuote {
				qtake := math.Min(parseF(f.Size), need*px)
				q += qtake
				b += qtake / px
				need -= qtake / px
			} else {
				take := math.Min(parseF(f.Size), need)
				b += take
				q += take * px
				need -= take
			}
		case "SELL":
			if f.SizeInQuote {
				need += parseF(f.Size) / px
			} else {
				need += parseF(f.Size)
			}
		}
	}
	if b > 0 {
		return q / b
	}
	return 0
}

/* =========================
   Maker-first then IOC
   ========================= */

// TryMakerFirstThenIOC places a post-only maker order, maintains it near the touch,
// and only falls back to IOC when allowed by config (entries vs exits).
// - Retries maker twice on post-only/cross errors with safe inside-spread limits.
// - Reprices maker up to 2x during TTL to stay near the touch.
// - For BUY (entries): honors DISABLE_IOC_ON_MISS (default false).
// - For SELL (exits): honors EXIT_ENABLE_IOC (default true).
func TryMakerFirstThenIOC(productID, side string, limitPx, baseSize float64, ttl time.Duration, fallbackQuote float64) (string, bool, error) {
	side = strings.ToUpper(side)
	if side != "BUY" && side != "SELL" {
		return "", false, fmt.Errorf("invalid side %q", side)
	}
	if baseSize <= 0 {
		return "", false, fmt.Errorf("invalid base size")
	}

	// Dust guard (size-only; if you'd like BUY to be more permissive, we can make this side-aware)
	if isDust(baseSize, productID) {
		return "", true, ErrBelowMinNotional
	}

	// Clamp TTL
	ttlMin := time.Duration(utils.GetenvFloat("TTL_MIN_SECONDS", 3)) * time.Second
	ttlMax := time.Duration(utils.GetenvFloat("TTL_MAX_SECONDS", 30)) * time.Second
	if ttl < ttlMin {
		ttl = ttlMin
	}
	if ttl > ttlMax {
		ttl = ttlMax
	}

	deadline := time.Now().Add(ttl)
	tick := product.SafeQuoteTick(productID)
	if tick <= 0 {
		tick = 0.01
	}

	// --- 1) Place maker with up to 2 immediate retries on post-only/cross errors
	makerLimit := limitPx
	makerOID, mErr := PlaceLimitPostOnly(productID, side, makerLimit, baseSize, ttl)
	if mErr != nil {
		const maxMakerPlaceRetries = 2
		for tries := 0; tries < maxMakerPlaceRetries && (isPostOnlyWouldTake(mErr) || isCrossed(mErr)); tries++ {
			bid, ask := bestBidAsk(productID)
			makerLimit = safeMakerLimit(side, makerLimit, bid, ask, tick) // just inside spread (post-only safe)
			remTTL := time.Until(deadline)
			if remTTL <= 0 {
				break
			}
			makerOID, mErr = PlaceLimitPostOnly(productID, side, makerLimit, baseSize, remTTL)
			if mErr == nil {
				break
			}
		}
	}

	// If still failing, check for very recent maker fills (race), else IOC by context
	if mErr != nil {
		slog.Warn("maker placement failed; checking for latent fills", "err", mErr.Error())
		time.Sleep(300 * time.Millisecond)
		if fills, ferr := FetchFills(productID, 50); ferr == nil {
			cutoff := time.Now().Add(-2 * time.Second)
			for _, f := range fills {
				if !strings.EqualFold(f.ProductID, productID) || !strings.EqualFold(f.Side, side) {
					continue
				}
				if !strings.EqualFold(f.Liquidity, "MAKER") {
					continue
				}
				if tm, err := utils.ParseFillTime(f.TradeTime); err == nil && tm.After(cutoff) {
					// Likely filled despite placement err; let caller reconcile.
					return "", true, nil
				}
			}
		}
		// No fresh fills — IOC based on entry/exit rules
		slog.Info("Maker Error, Trying iocByContext")
		return iocByContext(productID, side, baseSize, limitPx, fallbackQuote)
	}

	// --- 2) Maker is live — maintain it near the touch (<= 2 reprices during TTL)
	pollMs := int(utils.GetenvFloat("MAKER_POLL_MS", 300))
	if pollMs <= 0 {
		pollMs = 300
	}
	fillThreshold := utils.GetenvFloat("MAKER_FILL_THRESHOLD", 0.85)

	// legacy flag respected; if set but no MAX provided, allow 1 reprice
	doRepriceLegacy := strings.ToLower(utils.Getenv("MAKER_REPRICE_ONCE", "false")) == "true"
	maxReprices := int(utils.GetenvFloat("MAKER_REPRICE_MAX", 2))
	if maxReprices < 0 {
		maxReprices = 0
	}
	if doRepriceLegacy && maxReprices == 0 {
		maxReprices = 1
	}

	repriceDelayMs := int(utils.GetenvFloat("MAKER_REPRICE_AFTER_MS", 0)) // 0 => mid-TTL
	var nextRepriceAt time.Time
	if repriceDelayMs > 0 {
		nextRepriceAt = time.Now().Add(time.Duration(repriceDelayMs) * time.Millisecond)
	} else {
		nextRepriceAt = time.Now().Add(ttl / 2)
	}
	reprices := 0
	currentLimit := makerLimit
	var filledBase float64

	for time.Now().Before(deadline) {
		// Progress: best-effort filled amount
		if _, base, _, err := FillVWAP(makerOID); err == nil && base > 0 {
			filledBase = base
			if filledBase >= fillThreshold*baseSize {
				return makerOID, true, nil
			}
		}

		// If we drifted from the touch, reprice (bounded by maxReprices)
		if reprices < maxReprices && time.Now().After(nextRepriceAt) {
			bid, ask := bestBidAsk(productID)
			if makerNotNearTouch(side, currentLimit, bid, ask, tick) {
				_ = CancelOrder(makerOID)
				time.Sleep(300 * time.Millisecond) // let venue release holds; no open-orders poll available

				rem := utils.RoundDown(baseSize-filledBase, product.SafeBaseInc(productID))
				if rem <= 0 || isDust(rem, productID) {
					return makerOID, true, nil
				}

				newLimit := safeMakerLimit(side, currentLimit, bid, ask, tick)
				remTTL := time.Until(deadline)
				if remTTL <= 0 {
					break
				}
				if oid2, err := PlaceLimitPostOnly(productID, side, newLimit, rem, remTTL); err == nil {
					makerOID = oid2
					currentLimit = newLimit
					reprices++
					nextRepriceAt = time.Now().Add(time.Duration(pollMs) * time.Millisecond) // small gap before next check
					continue
				}
			}
		}

		time.Sleep(time.Duration(pollMs) * time.Millisecond)
	}

	// --- 3) TTL expired — cancel maker and IOC remainder according to context
	_ = CancelOrder(makerOID)
	time.Sleep(300 * time.Millisecond) // allow holds to release

	rem := utils.RoundDown(baseSize-filledBase, product.SafeBaseInc(productID))
	if rem <= 0 || isDust(rem, productID) {
		return makerOID, true, nil
	}
	slog.Info("TryMaker exhausted, Final try to iocByContext")
	return iocByContext(productID, side, rem, limitPx, fallbackQuote)
}

// ----------------------------------------------------------------------------
// Helpers used by TryMakerFirstThenIOC
// ----------------------------------------------------------------------------

func isPostOnlyWouldTake(err error) bool {
	if err == nil {
		return false
	}
	s := strings.ToUpper(err.Error())
	return strings.Contains(s, "POST") && (strings.Contains(s, "TAKE") || strings.Contains(s, "WOULD") || strings.Contains(s, "CROSS"))
}

func isCrossed(err error) bool {
	if err == nil {
		return false
	}
	s := strings.ToUpper(err.Error())
	return strings.Contains(s, "CROSS") || strings.Contains(s, "CROSSED") || strings.Contains(s, "WOULD TAKE")
}

// Choose a post-only safe price just inside the spread.
func safeMakerLimit(side string, prevLimit, bid, ask, tick float64) float64 {
	if tick <= 0 {
		tick = 0.01
	}
	switch side {
	case "BUY":
		if ask > 0 && bid > 0 {
			// 1 tick below ask, never at/above ask (would take)
			return roundDown(math.Min(ask-tick, math.Max(bid, prevLimit)), tick)
		}
		if bid > 0 {
			return roundDown(bid, tick)
		}
	case "SELL":
		if ask > 0 && bid > 0 {
			// 1 tick above bid, never at/below bid (would take)
			return roundUp(math.Max(bid+tick, math.Min(ask, prevLimit)), tick)
		}
		if ask > 0 {
			return roundUp(ask, tick)
		}
	}
	return prevLimit
}

// True if our maker is not at/near the near-side touch (=> should consider nudging)
func makerNotNearTouch(side string, myPx, bid, ask, tick float64) bool {
	if tick <= 0 || bid <= 0 || ask <= 0 || myPx <= 0 {
		return false
	}
	switch side {
	case "BUY":
		return myPx < bid || ((ask-bid) >= 2*tick && myPx < ask-tick)
	case "SELL":
		return myPx > ask || ((ask-bid) >= 2*tick && myPx > bid+tick)
	}
	return false
}

// IOC routing respecting entry/exit semantics.
//
// BUY (entries): honor DISABLE_IOC_ON_MISS (default false → IOC allowed; true → no IOC).
// SELL (exits):  honor EXIT_ENABLE_IOC (default true → IOC allowed).
func iocByContext(productID, side string, baseSize, limitPx, fallbackQuote float64) (string, bool, error) {
	disableIOC := strings.ToLower(utils.Getenv("DISABLE_IOC_ON_MISS", "false")) == "true"
	if disableIOC {
		return "", false, fmt.Errorf("maker miss – IOC disabled by config")
	}
	switch side {
	case "BUY":
		// Use current ask for safer quote budgeting
		_, ask := bestBidAsk(productID)
		px := limitPx
		if ask > 0 {
			px = ask
		}
		if fallbackQuote <= 0 {
			fallbackQuote = baseSize * px * (1 + utils.GetenvFloat("FALLBACK_BUY_WIGGLE", 0.001))
		}
		oid, err := placeMarketIOC(productID, side, 0, fallbackQuote)
		return oid, false, err

	case "SELL":
		enableExitIOC := strings.ToLower(utils.Getenv("EXIT_ENABLE_IOC", "true")) == "true"
		if !enableExitIOC {
			return "", false, fmt.Errorf("exit IOC disabled by config")
		}
		oid, err := placeMarketIOC(productID, side, baseSize, 0)
		return oid, false, err
	}
	return "", false, fmt.Errorf("unreachable")
}

// TryPeggedMakerThenIOC keeps a post-only order pegged to touch (best bid for BUY, best ask for SELL)
// until ttl expires. If maker fill < threshold when ttl ends, it optionally falls back to IOC.
// Returns (orderID, usedMaker, err).
func TryPeggedMakerThenIOC(productID, side string, limitPx, baseSize float64, ttl time.Duration, fallbackQuote float64) (string, bool, error) {
	side = strings.ToUpper(side)
	if side != "BUY" && side != "SELL" {
		return "", false, fmt.Errorf("invalid side %q", side)
	}
	if baseSize <= 0 {
		return "", false, fmt.Errorf("invalid base size")
	}
	// Dust: size-only check. If you prefer BUY to be more permissive, make isDust side-aware.
	if isDust(baseSize, productID) {
		return "", false, fmt.Errorf("size below dust: %.8f", baseSize)
	}

	// Clamp TTL to env bounds
	ttlMin := time.Duration(utils.GetenvFloat("TTL_MIN_SECONDS", 3)) * time.Second
	ttlMax := time.Duration(utils.GetenvFloat("TTL_MAX_SECONDS", 30)) * time.Second
	if ttl < ttlMin {
		ttl = ttlMin
	}
	if ttl > ttlMax {
		ttl = ttlMax
	}
	deadline := time.Now().Add(ttl)

	// One working maker per side/product
	cancelExistingWorkingMaker(productID, side)

	tick := product.SafeQuoteTick(productID)
	if tick <= 0 {
		tick = 0.01
	}
	poll := time.Duration(utils.GetenvFloat("MAKER_POLL_MS", 300)) * time.Millisecond

	fillThr := utils.GetenvFloat("MAKER_FILL_THRESHOLD", 0.92)
	if fillThr <= 0 || fillThr > 1 {
		fillThr = 0.85
	}

	disableIOCEntries := strings.EqualFold(utils.Getenv("DISABLE_IOC_ON_MISS", "false"), "true")
	enableExitIOC := !strings.EqualFold(utils.Getenv("EXIT_ENABLE_IOC", "true"), "false")

	// state
	remaining := baseSize
	var makerOID string
	var lastPx float64
	var prevFilled float64 // cumulative filled base from FillVWAP
	reprices := 0
	const maxReprices = 2
	const postOnlyRetries = 2

	for time.Now().Before(deadline) && remaining > 0 {
		bid, ask := bestBidAsk(productID)

		// --- Compute desired pegged price at touch, respecting limitPx guard and tick rounding
		var want float64
		if side == "BUY" {
			// join bid, but never above our limit
			capPx := utils.RoundDown(limitPx, tick)
			if capPx < bid && capPx > 0 {
				want = capPx
			} else {
				want = bid
			}
			want = utils.RoundDown(want, tick)
		} else { // SELL
			// join ask, but never below our limit
			capPx := utils.RoundUp(limitPx, tick)
			if capPx > ask && capPx > 0 {
				want = capPx
			} else {
				want = ask
			}
			want = utils.RoundUp(want, tick)
		}
		if want <= 0 {
			time.Sleep(poll)
			continue
		}

		// (Re)place only if price changed by ≥ 1 tick or no working order
		priceChanged := math.Abs(want-lastPx) >= (tick - 1e-12)
		if makerOID == "" || (priceChanged && reprices < maxReprices) {
			// Cancel the previous maker (if any) and pause briefly
			if makerOID != "" {
				if err := CancelOrder(makerOID); err != nil {
					slog.Warn("peg: cancel maker failed", "order_id", makerOID, "err", err)
				}
				time.Sleep(300 * time.Millisecond) // let venue release holds
				rememberWorkingMaker(productID, side, "")
				makerOID = ""
			}

			// Respect remaining TTL
			left := time.Until(deadline)
			if left <= 200*time.Millisecond {
				break
			}

			// Try post-only place, with up to 2 retries if it would take/cross
			var err error
			tryPx := want
			for tries := 0; tries <= postOnlyRetries; tries++ {
				makerOID, err = PlaceLimitPostOnly(productID, side, tryPx, remaining, left)
				if err == nil {
					break
				}
				// Reprice to a post-only safe level if we got a post-only/cross style error
				up := strings.ToUpper(err.Error())
				postOnlyErr := strings.Contains(up, "POST") && (strings.Contains(up, "TAKE") || strings.Contains(up, "WOULD") || strings.Contains(up, "CROSS"))
				crossedErr := strings.Contains(up, "CROSS")
				if tries < postOnlyRetries && (postOnlyErr || crossedErr) {
					// For pegged mode, step 1 tick away from crossing to ensure maker acceptance
					if side == "BUY" {
						if bid > 0 && ask > 0 {
							// stay on/below bid; if we were at ask by cap, pull back to bid
							tryPx = utils.RoundDown(math.Min(bid, tryPx), tick)
						}
					} else {
						if bid > 0 && ask > 0 {
							// stay on/above ask; if we were at bid by cap, push up to ask
							tryPx = utils.RoundUp(math.Max(ask, tryPx), tick)
						}
					}
					continue
				}
				// Other errors: break and retry outer loop later
				break
			}
			if makerOID == "" {
				slog.Warn("peg: place post-only failed", "side", side, "limit", tryPx, "err", err)
				time.Sleep(poll)
				continue
			}

			lastPx = tryPx
			rememberWorkingMaker(productID, side, makerOID)
			if priceChanged {
				reprices++
			}
		}

		// --- Check cumulative fills; use delta to update remaining
		if makerOID != "" {
			if _, bFilled, _, _ := FillVWAP(makerOID); bFilled > 0 {
				delta := bFilled - prevFilled
				if delta > 0 {
					remaining = math.Max(0, remaining-delta)
					prevFilled = bFilled
				}
				if bFilled/baseSize >= fillThr || remaining <= 0 || isDust(remaining, productID) {
					cancelExistingWorkingMaker(productID, side)
					return makerOID, true, nil
				}
			}
		}

		time.Sleep(poll)
	}

	// --- TTL over: close maker, evaluate final fills, then IOC by context
	if makerOID != "" {
		if err := CancelOrder(makerOID); err != nil {
			slog.Warn("peg: cancel on ttl", "order_id", makerOID, "err", err)
		}
		time.Sleep(300 * time.Millisecond)
		rememberWorkingMaker(productID, side, "")
		if _, bFilled, _, _ := FillVWAP(makerOID); bFilled/baseSize >= fillThr {
			return makerOID, true, nil
		}
		// recompute remaining from cumulative (in case it grew on cancel)
		if bFilled := prevFilled; bFilled > 0 {
			if _, latestFilled, _, _ := FillVWAP(makerOID); latestFilled >= bFilled {
				remaining = math.Max(0, baseSize-latestFilled)
			} else {
				remaining = math.Max(0, baseSize-bFilled)
			}
		}
	}

	// If nothing left or only dust, treat as filled
	if remaining <= 0 || isDust(remaining, productID) {
		return makerOID, true, nil
	}

	// --- IOC fallback by context
	if side == "BUY" {
		if disableIOCEntries {
			return "", false, fmt.Errorf("maker miss – IOC disabled by config")
		}
		// Budget quote from current ask (safer than stale limit)
		_, ask := bestBidAsk(productID)
		px := limitPx
		if ask > 0 {
			px = ask
		}
		if fallbackQuote <= 0 {
			fallbackQuote = remaining * px * (1 + utils.GetenvFloat("FALLBACK_BUY_WIGGLE", 0.001))
		}
		if _, err := placeMarketIOC(productID, side, 0, fallbackQuote); err != nil {
			return "", false, fmt.Errorf("peg->IOC BUY failed: %w", err)
		}
		return "", false, nil
	}

	// SELL exits
	if !enableExitIOC {
		return "", false, fmt.Errorf("exit IOC disabled by config")
	}
	if _, err := placeMarketIOC(productID, side, remaining, 0); err != nil {
		return "", false, fmt.Errorf("peg->IOC SELL failed: %w", err)
	}
	return "", false, nil
}

/* =========================
   TP scaling (fee-aware)
   ========================= */

func feeBPS(_ *state.PersistedState, _ string) float64 {
	// conservative default; if you track maker vs taker, blend your EMA here
	return utils.TakerFeeRatePct() * 100.0
}

func requiredPriceForNetKR(entry, targetProfit float64, ps *state.PersistedState, exitSide string) float64 {
	if !(entry > 0 && targetProfit > 0) {
		return math.Inf(1)
	}
	includeFees := strings.ToLower(utils.Getenv("FEES_IN_R", "true")) == "true"

	P := entry + targetProfit
	if includeFees {
		bbps := feeBPS(ps, "BUY")
		sbps := feeBPS(ps, exitSide)
		P = entry + targetProfit + entry*(bbps/10000.0) + P*(sbps/10000.0)
	}
	return P
}

/* =========================
   misc
   ========================= */

func parseDurationDefault(s string, d time.Duration) time.Duration {
	if dur, err := time.ParseDuration(s); err == nil && dur > 0 {
		return dur
	}
	return d
}

// TP1: scale out a fraction using B peg-to-touch maker, fallback to IOC only if enabled.
// markPx is the current mark/close; used as the minimum acceptable limit for SELL.
func MaybeScaleOutTP1(ps *state.PersistedState, productID string, markPx float64) error {
	if ps.HeldSize <= 0 {
		return nil
	}
	frac := utils.GetenvFloat("TP1_FRAC", 0.5)
	if frac <= 0 || frac >= 1 {
		frac = 0.5
	}
	baseInc := product.SafeBaseInc(productID)
	qty := math.Floor((ps.HeldSize*frac)/baseInc) * baseInc
	if isDust(qty, productID) {
		return fmt.Errorf("tp1: qty below dust (qty=%.8f)", qty)
	}

	ttl := parseDurationDefault(utils.Getenv("MAKER_TP_TTL", "2s"), 2*time.Second)
	tick := product.SafeQuoteTick(productID)
	limit := utils.RoundUp(markPx, tick) // SELL guard: won't go below mark

	oid, usedMaker, err := TryPeggedMakerThenIOC(productID, "SELL", limit, qty, ttl, 0)
	if err != nil {
		slog.Warn("EXIT placement reported error (will reconcile anyway)", "err", err)
		return err
	}
	slog.Info("EXIT placed", "order_id", oid, "limit", limit, "base_sz", qty, "used_maker", usedMaker)
	return nil
}

// TP2: scale out the remaining size using B peg-to-touch.
func MaybeScaleOutTP2(ps *state.PersistedState, productID string, markPx float64) error {
	if ps.HeldSize <= 0 {
		return nil
	}
	baseInc := product.SafeBaseInc(productID)
	qty := math.Floor(ps.HeldSize/baseInc) * baseInc
	if isDust(qty, productID) {
		return fmt.Errorf("tp2: qty below dust (qty=%.8f)", qty)
	}

	ttl := parseDurationDefault(utils.Getenv("MAKER_TP_TTL", "2s"), 2*time.Second)
	tick := product.SafeQuoteTick(productID)
	limit := utils.RoundUp(markPx, tick)

	oid, usedMaker, err := TryPeggedMakerThenIOC(productID, "SELL", limit, qty, ttl, 0)
	if err != nil {
		slog.Warn("EXIT placement reported error (will reconcile anyway)", "err", err)
		return err
	}
	slog.Info("EXIT placed", "order_id", oid, "limit", limit, "base_sz", qty, "used_maker", usedMaker)
	return nil
}

// SweepDustSell cancels any working SELL maker, then sells any tradeable wallet
// remainder via MARKET IOC. If remainder < dust threshold or fails fee/notional
// guard (including no price), it no-ops (position treated as logical zero).
func SweepDustSell(productID string) error {
	// 1) Cancel any working SELL makers and give the venue a moment to release holds.
	CancelWorkingSellOrders(productID)

	// Poll wallet briefly (up to ~1s) for holds to release.
	var avail float64
	releaseDeadline := time.Now().Add(1 * time.Second)
	for {
		a, _ := GetWalletETH() // available only
		avail = a
		if avail > 0 || time.Now().After(releaseDeadline) {
			break
		}
		time.Sleep(250 * time.Millisecond)
	}
	if avail <= 0 {
		slog.Debug("SweepDust: no available base after cancel; skipping")
		return nil
	}

	// 2) Quantize to base step; skip if below dust.
	baseInc := product.SafeBaseInc(productID)
	qty := roundDownQty(avail, baseInc)

	// epsilon-safe zero check
	const eps = 1e-15
	if qty <= eps {
		slog.Debug("SweepDust: rounded qty to zero; skipping", "avail", avail, "baseInc", baseInc)
		return nil
	}
	dust := DustThreshold(productID)
	if qty+eps < dust {
		slog.Debug("SweepDust: below dust, skipping", "avail", avail, "qty", qty, "dust", dust)
		return nil
	}

	// 3) Price + notional/fee guard (align with SELL IOC guard: max(MinTradeGBP, minByFee)).
	bid, _ := bestBidAsk(productID)
	estPx := bid
	if estPx <= 0 {
		if t := product.GetTicker(); t != nil {
			if p := parseF(t.Price); p > 0 {
				estPx = p
			}
		}
	}
	if estPx <= 0 {
		slog.Warn("SweepDust: no price available; skipping IOC (logical zero for now)", "qty", qty)
		return nil
	}

	minByFee := utils.MinNotionalForTargetBps(
		utils.MaxEffectiveFeeBPS(),
		utils.TakerFeeRatePct(),
		utils.MinFeeGBP(),
	)
	minNotional := math.Max(utils.MinTradeGBP(), minByFee)
	if estPx*qty < minNotional {
		slog.Warn("SweepDust: IOC sell blocked by notional/fee guard; leaving as logical zero",
			"qty", qty, "est_notional", estPx*qty, "min_notional", minNotional)
		return nil
	}

	// 4) Fire IOC to clear the remainder (with one-step retry on INSUFFICIENT_FUND).
	slog.Info("SweepDust: selling remainder", "qty", qty, "dust", dust)
	if _, err := PlaceMarketIOC(productID, "SELL", qty, 0); err != nil {
		if isInsufficientFund(err) && qty > baseInc {
			// Retry once with qty reduced by one base step (re-guard notional first).
			q2 := roundDownQty(qty-baseInc, baseInc)
			if q2 > eps && estPx*q2 >= minNotional {
				slog.Warn("SweepDust: retrying IOC with smaller qty after insufficient funds", "prev_qty", qty, "retry_qty", q2)
				if _, err2 := PlaceMarketIOC(productID, "SELL", q2, 0); err2 == nil {
					return nil
				}
			}
		}
		slog.Warn("SweepDust: IOC sell failed", "qty", qty, "err", err)
		return err
	}
	return nil
}

// isInsufficientFund detects the common venue error without tight coupling to error types.
func isInsufficientFund(err error) bool {
	if err == nil {
		return false
	}
	// Match typical payloads: {"error":"INSUFFICIENT_FUND", ...} or wrapped strings.
	s := strings.ToUpper(err.Error())
	return strings.Contains(s, "INSUFFICIENT_FUND") || strings.Contains(s, "INSUFFICIENT FUNDS")
}
