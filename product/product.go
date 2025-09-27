// Product.go
package product

import (
	"BotTrader/datastructures"
	"BotTrader/utils"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"
)

// --- Imbalance buffers (TI from trades, OBI proxy from BBO history) ---

type tradeLite struct {
	ID   string
	Side string  // "BUY" or "SELL"
	Size float64 // parsed size
	Time time.Time
}

type bboPoint struct {
	Time    time.Time
	BestBid float64
	BestAsk float64
}

var (
	tradeBufMu sync.Mutex
	tradeBuf   = make([]tradeLite, 0, 1200) // ~last few minutes
	seenTrade  sync.Map                     // TradeID -> struct{} (dedupe)

	bboMu   sync.Mutex
	bboHist = make([]bboPoint, 0, 600)
)

var baseMinCache sync.Map // key: productID -> float64

func GetProduct(product string) (*datastructures.ProductResponse, error) {
	baseURL := os.Getenv("COINBASE_PRODUCT_URL")
	url := strings.TrimRight(baseURL, "/") + "/" + product

	const maxAttempts = 3
	backoff := 150 * time.Millisecond

	var lastErr error
	for attempt := 1; attempt <= maxAttempts; attempt++ {
		resp, err := utils.CommonHTTPRequest("GET", url, nil, nil)
		if err != nil {
			lastErr = fmt.Errorf("GetProduct request failed: %w", err)
			slog.Error("GetProduct http request failed", "attempt", attempt, "error", err)
			time.Sleep(backoff)
			backoff *= 2
			continue
		}
		// Ensure body is closed even if utils.ReadResponseBody doesn't.
		if resp != nil && resp.Body != nil {
			defer resp.Body.Close()
		}

		body, err := utils.ReadResponseBody(resp)
		if err != nil {
			lastErr = fmt.Errorf("GetProduct read body: %w", err)
			slog.Error("GetProduct read body failed", "attempt", attempt, "error", err)
			time.Sleep(backoff)
			backoff *= 2
			continue
		}

		trimmed := strings.TrimSpace(body)
		if resp != nil && (resp.StatusCode < 200 || resp.StatusCode >= 300) {
			// Include a short snippet for debugging
			snip := trimmed
			if len(snip) > 256 {
				snip = snip[:256] + "…"
			}
			lastErr = fmt.Errorf("GetProduct bad status %d: %s", resp.StatusCode, snip)
			slog.Error("GetProduct non-2xx status", "status", resp.StatusCode, "attempt", attempt)
			// Retry on transient server issues
			if resp.StatusCode >= 500 || resp.StatusCode == 429 {
				time.Sleep(backoff)
				backoff *= 2
				continue
			}
			return nil, lastErr
		}

		if len(trimmed) == 0 {
			lastErr = errors.New("GetProduct empty body from server")
			slog.Error("GetProduct got empty body", "attempt", attempt)
			time.Sleep(backoff)
			backoff *= 2
			continue
		}

		var pr datastructures.ProductResponse
		if err := json.Unmarshal([]byte(trimmed), &pr); err != nil {
			// Most common here is "unexpected end of JSON input" due to truncation/EOF.
			lastErr = fmt.Errorf("GetProduct unmarshal (%d bytes): %w", len(trimmed), err)
			slog.Error("GetProduct unmarshal failed", "attempt", attempt, "error", err)

			msg := strings.ToLower(err.Error())
			if strings.Contains(msg, "unexpected end of json input") ||
				strings.Contains(msg, "unexpected eof") ||
				strings.Contains(msg, "syntax error at end of input") {
				// Likely a truncated response; retry.
				time.Sleep(backoff)
				backoff *= 2
				continue
			}
			return nil, lastErr
		}

		// Success
		return &pr, nil
	}

	// Exhausted retries
	return nil, lastErr
}

type Ticker struct {
	ProductID string `json:"product_id"`
	Price     string `json:"price"`
	BestBid   string `json:"best_bid"`
	BestAsk   string `json:"best_ask"`
	Time      string `json:"time"`
}

// Raw Coinbase v3 brokerage ticker shape you showed
type cbTickerResp struct {
	Trades []struct {
		TradeID   string `json:"trade_id"`
		ProductID string `json:"product_id"`
		Price     string `json:"price"`
		Size      string `json:"size"`
		Time      string `json:"time"`
		Side      string `json:"side"`
		Bid       string `json:"bid"`
		Ask       string `json:"ask"`
		Exchange  string `json:"exchange"`
	} `json:"trades"`
	BestBid string `json:"best_bid"`
	BestAsk string `json:"best_ask"`
}

var (
	lastTicker atomic.Value // will store *Ticker
)

// StartTickerUpdater launches a background goroutine that fetches
// the latest ticker from Coinbase once per second and caches it.
func StartTickerUpdater(ctx context.Context, productID string) {

	t := time.NewTicker(1 * time.Second)
	defer t.Stop()

	for {
		select {
		case <-ctx.Done():
			return
		case <-t.C:
			tkr, err := fetchTicker(productID)
			if err != nil || tkr == nil || tkr.Price == "" {
				slog.Info("Fetch Ticker is empty or errored out ", "err", err)
				continue
			}
			lastTicker.Store(tkr)
		}
	}

}

func decodeBrokerageTicker(body string) (*Ticker, error) {
	var r cbTickerResp
	if err := json.Unmarshal([]byte(body), &r); err != nil {
		return nil, fmt.Errorf("decode ticker: %w", err)
	}
	// Derive a usable "last/mark" price:
	price := ""
	ts := ""
	if len(r.Trades) > 0 && r.Trades[0].Price != "" {
		// Coinbase typically returns most-recent trade first
		price = r.Trades[0].Price
		ts = r.Trades[0].Time
	} else if r.BestBid != "" && r.BestAsk != "" {
		// fallback: mid of best bid/ask
		if bb, err1 := strconv.ParseFloat(r.BestBid, 64); err1 == nil {
			if ba, err2 := strconv.ParseFloat(r.BestAsk, 64); err2 == nil && bb > 0 && ba > 0 {
				price = fmt.Sprintf("%.2f", (bb+ba)/2)
			}
		}
	}
	if price == "" && r.BestBid == "" && r.BestAsk == "" {
		return nil, fmt.Errorf("decode ticker: no price/best bid/ask in payload")
	}
	return &Ticker{
		Price:   price,
		BestBid: r.BestBid,
		BestAsk: r.BestAsk,
		Time:    ts,
	}, nil
}

func fetchTicker(productID string) (*Ticker, error) {
	pathPrefix := "/api/v3/brokerage/products/" + productID + "/ticker"
	resp, err := utils.CommonHTTPRequest("GET", pathPrefix, nil, nil)
	if err != nil {
		return nil, err
	}
	body, err := utils.ReadResponseBody(resp)
	if err != nil {
		return nil, err
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return nil, fmt.Errorf("ticker http %d: %s", resp.StatusCode, body)
	}

	// NEW: feed caches for TI and OBI proxy
	updateAuxCaches(body)

	return decodeBrokerageTicker(body)
}

// GetTicker returns the last cached ticker immediately.
// It does not hit Coinbase; you must call StartTickerUpdater first.
func GetTicker() *Ticker {
	v := lastTicker.Load()
	if v == nil {
		return nil
	}
	return v.(*Ticker)
}

// Helper: convenient float accessor
func GetLastPrice() float64 {
	tkr := GetTicker()
	if tkr == nil || tkr.Price == "" {
		return 0
	}
	price, _ := strconv.ParseFloat(tkr.Price, 64)
	return price
}

// QuoteTick returns the quote/price increment for the product, falling back to 0.01 if missing.
// Prefer QuoteIncrement, then PriceIncrement if present.
func QuoteTick(p *datastructures.ProductResponse) float64 {
	// Try QuoteIncrement first (preferred for quote currency like GBP)
	if p.QuoteIncrement != "" {
		if f, err := strconv.ParseFloat(p.QuoteIncrement, 64); err == nil && f > 0 {
			return f
		}
	}
	// Fallback: PriceIncrement
	if p.PriceIncrement != "" {
		if f, err := strconv.ParseFloat(p.PriceIncrement, 64); err == nil && f > 0 {
			return f
		}
	}
	// Sensible GBP default
	return 0.01
}

// BaseIncrement returns the minimum tradeable step for the base asset (e.g., ETH).
// Falls back to 1e-8 if missing.
func BaseIncrement(p *datastructures.ProductResponse) float64 {
	if p.BaseIncrement != "" {
		if f, err := strconv.ParseFloat(p.BaseIncrement, 64); err == nil && f > 0 {
			return f
		}
	}
	return utils.MinActivePosSize()
}

// SafeQuoteTick loads the product by ID and returns a safe quote tick.
// On any failure it logs and returns 0.01.
func SafeQuoteTick(productID string) float64 {
	p, err := GetProduct(productID)
	if err != nil || p == nil {
		if err != nil {
			slog.Warn("SafeQuoteTick: GetProduct failed, using default", "product", productID, "err", err.Error())
		} else {
			slog.Warn("SafeQuoteTick: nil product, using default", "product", productID)
		}
		return 0.01
	}
	return QuoteTick(p)
}

// SafeBaseInc loads the product by ID and returns a safe base increment.
// On any failure it logs and returns 1e-8.
func SafeBaseInc(productID string) float64 {
	p, err := GetProduct(productID)
	if err != nil || p == nil {
		if err != nil {
			slog.Warn("SafeBaseInc: GetProduct failed, using default", "product", productID, "err", err.Error())
		} else {
			slog.Warn("SafeBaseInc: nil product, using default", "product", productID)
		}
		return utils.MinActivePosSize()
	}
	return BaseIncrement(p)
}

// BaseMin returns the exchange BaseMinSize (minimum tradable base units) for a product.
// If the product call fails or the field can't be parsed, it returns 0.
func BaseMin(productID string) float64 {
	if v, ok := baseMinCache.Load(productID); ok {
		if f, ok2 := v.(float64); ok2 {
			return f
		}
	}

	p, err := GetProduct(productID)
	if err != nil || p == nil {
		return 0
	}
	f, err := strconv.ParseFloat(p.BaseMinSize, 64)
	if err != nil {
		return 0
	}
	baseMinCache.Store(productID, f)
	return f
}

// updateAuxCaches parses the raw brokerage ticker JSON and stashes:
//   - recent trades (for TI)
//   - recent best bid/ask points (for OBI proxy)
func updateAuxCaches(raw string) {
	// Parse raw into the same shape you already have
	var r cbTickerResp
	if err := json.Unmarshal([]byte(raw), &r); err != nil {
		return
	}

	now := time.Now().UTC()
	// ---- BBO history (proxy for OBI without depth) ----
	if r.BestBid != "" || r.BestAsk != "" {
		bid, _ := strconv.ParseFloat(r.BestBid, 64)
		ask, _ := strconv.ParseFloat(r.BestAsk, 64)
		if bid > 0 && ask > 0 && ask > bid {
			bboMu.Lock()
			bboHist = append(bboHist, bboPoint{Time: now, BestBid: bid, BestAsk: ask})
			// keep ~10 minutes at 1 Hz
			cut := now.Add(-10 * time.Minute)
			i := 0
			for ; i < len(bboHist); i++ {
				if bboHist[i].Time.After(cut) {
					break
				}
			}
			if i > 0 && i < len(bboHist) {
				bboHist = append([]bboPoint(nil), bboHist[i:]...)
			}
			bboMu.Unlock()
		}
	}

	// ---- Trades buffer (for TI) ----
	if len(r.Trades) == 0 {
		return
	}
	tradeBufMu.Lock()
	defer tradeBufMu.Unlock()

	for _, t := range r.Trades {
		if t.TradeID == "" {
			continue
		}
		if _, dup := seenTrade.Load(t.TradeID); dup {
			continue
		}
		seenTrade.Store(t.TradeID, struct{}{})

		sz, _ := strconv.ParseFloat(t.Size, 64)
		ts := parseTickerTime(t.Time) // helper below
		side := strings.ToUpper(strings.TrimSpace(t.Side))
		if sz <= 0 || (side != "BUY" && side != "SELL") {
			continue
		}
		tradeBuf = append(tradeBuf, tradeLite{
			ID: t.TradeID, Side: side, Size: sz, Time: ts,
		})
	}

	// Trim to last ~10 minutes
	cut := now.Add(-10 * time.Minute)
	k := 0
	for ; k < len(tradeBuf); k++ {
		if tradeBuf[k].Time.After(cut) {
			break
		}
	}
	if k > 0 && k < len(tradeBuf) {
		tradeBuf = append([]tradeLite(nil), tradeBuf[k:]...)
	}
}

func parseTickerTime(s string) time.Time {
	// Coinbase sends RFC3339 or RFC3339Nano
	if t, err := time.Parse(time.RFC3339Nano, s); err == nil {
		return t.UTC()
	}
	if t, err := time.Parse(time.RFC3339, s); err == nil {
		return t.UTC()
	}
	return time.Now().UTC()
}

// MarketImbalance computes both:
//   - TI (taker imbalance) from recent trades in the ticker stream
//   - OBI (proxy) from recent best-bid/ask changes (no book sizes in ticker)
//
// It returns values in [-1, +1]. Positive => buy-side dominance.
//
// lookback: how far back to consider (e.g., 30*time.Second).
// MarketImbalance computes both:
//   - TI (taker imbalance) from recent trades cached via the ticker stream
//   - OBI (proxy) from recent best-bid/ask movements (since depth isn't in ticker)
//
// Returns values in [-1, +1]. Positive => buy-side dominance.
// `sampleNTrades` is the number of trades used within the lookback window.
func MarketImbalance(lookback time.Duration) (obiProxy, ti float64, sampleNTrades int) {
	now := time.Now().UTC()
	if lookback <= 0 {
		lookback = 30 * time.Second
	}
	from := now.Add(-lookback)

	// ---------- TI: size-weighted taker imbalance ----------
	var buySz, sellSz float64
	var tradeCount int

	tradeBufMu.Lock()
	for _, tr := range tradeBuf {
		if tr.Time.Before(from) {
			continue
		}
		tradeCount++
		if tr.Side == "BUY" {
			buySz += tr.Size
		} else if tr.Side == "SELL" {
			sellSz += tr.Size
		}
	}
	tradeBufMu.Unlock()

	den := buySz + sellSz
	if den > 0 {
		ti = (buySz - sellSz) / den
	} else {
		ti = 0
	}
	sampleNTrades = tradeCount

	// ---------- OBI proxy: BBO-pressure from best bid/ask ticks ----------
	// Idea: buyer pressure when bid steps up and/or ask steps down more often.
	var upBid, downBid, upAsk, downAsk int
	var prev bboPoint
	havePrev := false

	bboMu.Lock()
	for _, p := range bboHist {
		if p.Time.Before(from) {
			continue
		}
		if !havePrev {
			prev = p
			havePrev = true
			continue
		}
		if p.BestBid > prev.BestBid {
			upBid++
		} else if p.BestBid < prev.BestBid {
			downBid++
		}
		if p.BestAsk > prev.BestAsk {
			upAsk++
		} else if p.BestAsk < prev.BestAsk {
			downAsk++
		}
		prev = p
	}
	bboMu.Unlock()

	// Normalize to [-1, +1]
	num := float64(upBid + downAsk - downBid - upAsk)
	den2 := float64(upBid + downAsk + downBid + upAsk)
	if den2 > 0 {
		obiProxy = num / den2
	} else {
		obiProxy = 0
	}

	return
}
