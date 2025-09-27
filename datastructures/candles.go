package datastructures

import "time"

type Candle struct {
	Time                           time.Time
	Open, High, Low, Close, Volume float64
}

type CbCandle struct {
	Start  string `json:"start"` // unix seconds (string)
	Low    string `json:"low"`
	High   string `json:"high"`
	Open   string `json:"open"`
	Close  string `json:"close"`
	Volume string `json:"volume"`
}

type CbCandleResp struct {
	Candles []CbCandle `json:"candles"`
}

type Signal string

const (
	Buy  Signal = "BUY"
	Sell Signal = "SELL"
	Hold Signal = "HOLD"
	Exit Signal = "EXIT"
)

type Params struct {
	EMAfast     int     // 12
	EMAslow     int     // 26
	RSIlen      int     // 14
	RSImax      float64 // 55 (enter only if RSI < 55 for longs)
	ATRlen      int     // 14
	RiskPct     float64 // 0.5 = risk 0.5% of equity per trade
	ATRmult     float64 // 2.5x ATR stop
	FeePct      float64 // taker fee, e.g. 0.0006 (6 bps)
	SlippagePct float64 // expected slippage per trade side
}

// Strategy state ---------------------------------------------------------------

type Position struct {
	Side      Signal // Buy = long, Sell = short (if enabled)
	Entry     float64
	Size      float64 // quantity in base asset
	Stop      float64
	Equity    float64 // running equity in quote currency
	EntryFees float64
}

type Decision struct {
	Signal Signal
	Size   float64
	Stop   float64
	Reason string
}
