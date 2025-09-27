# BotTrader – Adaptive Coinbase Advanced Trade Bot

An execution-focused crypto trading bot for **Coinbase Advanced Trade** that blends **trend-following entries** with a **band scalper overlay**, adaptive **maker→taker routing**, and a **graduated risk cooldown**.  
It runs on closed-bar cadence (e.g., 5-minute) with a live ticker and order-book snapshot to manage stops and exits.

---

## 🚀 Highlights

- **Background tick & book:** a 1 s ticker cache plus a lightweight best-bid/ask “book” for stop management.
- **Closed-bar loop:** fetches fully-closed candles (aligned to venue buckets), computes indicators, decides, and routes orders each bar.
- **Trend gate with debounce/hysteresis:** EMA12/EMA26 + ADX gate that avoids flip-flop; background task updates an `uptrend` flag every ~10 s.
- **Hybrid order router:** dynamically chooses **maker-first** or **taker-assisted** path using expected short-horizon alpha vs taker cost.
- **Graduated cooldown ladder** and daily loss guard; size/TTL multipliers and optional trading halt until UTC midnight.
- **Band scalper overlay:** mean-reversion entries off Bollinger bands with ADX/slope/width gates; separate “scout” mode and risk fractions.
- **Maker tooling:** post-only pegged orders (bounded reprices), TTL windows, and fee-aware partial-fill thresholds; IOC fallback by context.
- **TP/exit helpers:** fee-aware price targets; scale-out TP1/TP2 with maker-peg first, IOC allowed by config.

---

## 🏗 Architecture

| File / Module     | Responsibility                                                                                                                                    |
| ----------------- | ------------------------------------------------------------------------------------------------------------------------------------------------- |
| `main.go`         | Loads config, starts background services (ticker, book, trend monitor, ABS-TP keeper), runs the closed-bar loop, routes decisions, manages stops. |
| `candles.go`      | Fetches and processes candles; aligns, dedupes, sorts, and discards in-flight bars.                                                               |
| `product.go`      | Product metadata and ticker updater; caches trade/quote history for **order-flow imbalance**.                                                     |
| `strategy.go`     | Indicators (EMA/ATR/RSI/DMI/ADX/MVWAP), slope gates, main decision engine `DecideTradeAtPrice`, and **BandScalperDecision** overlay.              |
| `band_scalper.go` | Mean-reversion scalper logic with ADX/slope/width/z-score gates and risk fractions.                                                               |
| `orders.go`       | Limit post-only placement, maker peg maintenance (reprices, TTL), IOC placement, fills polling, TP helpers, dust/min-notional guards.             |
| `cooldown.go`     | **Cooldown ladder** and daily loss guard to trim or halt risk after drawdowns.                                                                    |

---

## 🔄 Execution Flow

1. **Boot**

   - Load env/config (product, granularity, candle limit, TTL, loss guard).
   - Start ticker updater & lightweight REST “book”.
   - Sync position from wallet and rebuild state if needed.

2. **Background Gates**

   - Start **trend monitor** (EMA12 > EMA26 & ADX ≥ min) with debounce/hysteresis to update `uptrend`.
   - Start ABS-TP keeper (take-profit maintenance).

3. **Bar Loop (each closed bar)**
   - Fetch candles → compute EMA/ATR/RSI/ADX + **order-flow imbalance** (TI/OBI).
   - Sync wallet state, ratchet trailing stops, compute unrealized PnL.
   - Compute **cooldown** from daily equity vs. start; apply size/TTL multipliers or halt.
   - **Decide** with `strategy.DecideTradeAtPrice` (trend guards, VWAP caps, DI gap, RSI, ATR regime, imbalance gates, min-PnL gates). Overlay **BandScalperDecision** if enabled.
   - **Route** decision using `executeBuyWithRouter` (maker-first vs. taker-assist). Maker orders peg to touch with bounded reprices & TTL; fallback IOC as configured.
   - **Stops & TP:** ratchet trailing stops; TP1/TP2 use maker-peg then IOC (configurable).

---

## 🧩 Strategies

### Core Trend (Confirm / Breakout / Pullback)

- **Trend gate:** EMA12/EMA26 + ADX ≥ min; adaptive **slope (bps/bar)**; VWAP deviation caps; DI gap & RSI ceilings; ATR% regime filters.
- **Sizing:** risk-fraction of equity; respects venue increments & min-notional; router compares expected alpha vs. taker cost.
- **Stops/Trails:** ATR-based trailing off EMA12/EMA26; DI-flip tightening when ADX is high.

### Band Scalper Overlay

- Mean-reversion buys near **lower Bollinger band** with checks: ADX ≤ cap, slope ≤ cap, band width ≤ cap, z-score ≤ threshold.
- Optional **scout** entries with smaller risk.
- Requires uptrend & order-flow imbalance gates and min-PnL gates for exits.

---

## ⚡ Order Routing & Execution

- **Maker (post-only):** pegged to touch, TTL window, ≤N reprices, partial-fill threshold (e.g., 85%).
- **IOC fallback:**
  - **Buy:** optional (can disable); budgets with small ask wiggle.
  - **Sell:** allowed for exits unless disabled; respects dust & fee floors.
- **Fills & Reconciliation:** polling helpers + VWAP calculator sync orders and wallet state.

---

## 🛡 Risk & Cooldown

- **Drawdown Ladder:** trims risk (size & TTL) step-wise and can halt trading after losses.
- **Daily Loss Guard:** optional hard stop for the trading day.

---

## ⚙️ Configuration

### Required API Endpoints

```env
COINBASE_KEY="ADD COINBASE KEY"
COINBASE_PK="ADD KEY"

COINBASE_PRODUCT_URL=/api/v3/brokerage/products
COINBASE_ORDER_URL=/api/v3/brokerage/orders
COINBASE_ORDER_CANCEL_URL=/api/v3/brokerage/orders/batch_cancel
COINBASE_FILLS_URL=/api/v3/brokerage/orders/historical/fills

# Supply your Coinbase Advanced Trade API key/secret via environment variables
# used inside utils.CommonHTTPRequest.
```
