// ==========================
// FILE: candles/candles.go
// ==========================
package candles

import (
	"BotTrader/datastructures"
	"BotTrader/utils"
	"encoding/json"
	"fmt"
	"log/slog"
	"math"
	"os"
	"strconv"
	"time"
)

// GetCandlestickData returns the last `limit` fully-closed candles ending at "now" (time-aligned).
// Coinbase Advanced Trade caps at ~350 buckets; this helper is live-trader friendly.
func GetCandlestickData(productID, granularity string, limit int) ([]datastructures.Candle, error) {
	g, err := utils.ParseGranularity(granularity)
	if err != nil {
		return nil, err
	}

	// Coinbase Advanced Trade max buckets
	const maxBuckets = 350
	if limit <= 0 || limit > maxBuckets {
		limit = maxBuckets
	}

	// Use the last fully closed bar as the end boundary,
	// then ALIGN the window to exactly `limit` buckets.
	end := time.Now().UTC().Truncate(g)
	start := end.Add(-time.Duration(limit) * g)

	resp, err := utils.CommonHTTPRequest(
		"GET",
		os.Getenv("COINBASE_PRODUCT_URL")+"/"+productID+"/candles",
		nil,
		map[string]string{
			"start":       fmt.Sprintf("%d", start.Unix()),
			"end":         fmt.Sprintf("%d", end.Unix()),
			"granularity": granularity, // enums like FIVE_MINUTE are valid
			"limit":       fmt.Sprintf("%d", limit),
		},
	)
	if err != nil {
		slog.Error("Failed to fetch candles", "error", err)
		return nil, err
	}

	respBody, err := utils.ReadResponseBody(resp)
	if err != nil {
		slog.Error("Error reading response body", "error", err)
		return nil, err
	}

	var out datastructures.CbCandleResp
	if err := json.Unmarshal([]byte(respBody), &out); err != nil {
		return nil, fmt.Errorf("error unmarshalling response: %v", err)
	}
	if len(out.Candles) == 0 {
		return nil, fmt.Errorf(
			"no candles returned (product=%s, granularity=%s, start=%s, end=%s, limit=%d)",
			productID, granularity, start.UTC().Format(time.RFC3339), end.UTC().Format(time.RFC3339), limit,
		)
	}

	raw := make([]datastructures.Candle, 0, len(out.Candles))
	seen := make(map[int64]struct{}, len(out.Candles))
	for _, c := range out.Candles {
		ts, _ := strconv.ParseInt(c.Start, 10, 64)
		if _, ok := seen[ts]; ok {
			continue
		}
		seen[ts] = struct{}{}
		lo, _ := strconv.ParseFloat(c.Low, 64)
		hi, _ := strconv.ParseFloat(c.High, 64)
		op, _ := strconv.ParseFloat(c.Open, 64)
		cl, _ := strconv.ParseFloat(c.Close, 64)
		vol, _ := strconv.ParseFloat(c.Volume, 64)
		raw = append(raw, datastructures.Candle{
			Time: time.Unix(ts, 0).UTC(),
			Open: op, High: hi, Low: lo, Close: cl, Volume: vol,
		})
	}

	// insertion sort by time (list is small)
	for i := 1; i < len(raw); i++ {
		j := i
		for j > 0 && raw[j-1].Time.After(raw[j].Time) {
			raw[j-1], raw[j] = raw[j], raw[j-1]
			j--
		}
	}

	// drop an in-flight bar if present
	if len(raw) > 0 {
		last := raw[len(raw)-1]
		if time.Now().UTC().Before(last.Time.Add(g)) {
			raw = raw[:len(raw)-1]
		}
	}
	for i := range raw {
		if math.IsInf(raw[i].Open, 0) || math.IsInf(raw[i].High, 0) || math.IsInf(raw[i].Low, 0) || math.IsInf(raw[i].Close, 0) {
			raw[i].Open, raw[i].High, raw[i].Low, raw[i].Close = math.NaN(), math.NaN(), math.NaN(), math.NaN()
		}
	}
	return raw, nil
}

// GetCandlestickRange paginates the Coinbase AT candles endpoint across [start, end)
// and returns TIME-ASC fully-closed candles. Designed for backtests and analytics.
func GetCandlestickRange(productID, granularity string, start, end time.Time) ([]datastructures.Candle, error) {
	g, err := utils.ParseGranularity(granularity)
	if err != nil {
		return nil, err
	}
	start = start.UTC().Truncate(g)
	end = end.UTC().Truncate(g)
	if !start.Before(end) {
		return nil, fmt.Errorf("start must be before end")
	}

	const maxBuckets = 350
	candles := make([]datastructures.Candle, 0, 2048)
	seen := make(map[int64]struct{})

	cur := start
	for cur.Before(end) {
		windowEnd := cur.Add(time.Duration(maxBuckets) * g)
		if windowEnd.After(end) {
			windowEnd = end
		}
		resp, err := utils.CommonHTTPRequest(
			"GET",
			os.Getenv("COINBASE_PRODUCT_URL")+"/"+productID+"/candles",
			nil,
			map[string]string{
				"start":       fmt.Sprintf("%d", cur.Unix()),
				"end":         fmt.Sprintf("%d", windowEnd.Unix()),
				"granularity": granularity,
				"limit":       fmt.Sprintf("%d", maxBuckets),
			},
		)
		if err != nil {
			return nil, fmt.Errorf("candles request: %w", err)
		}
		body, err := utils.ReadResponseBody(resp)
		if err != nil {
			return nil, fmt.Errorf("read body: %w", err)
		}
		var out datastructures.CbCandleResp
		if err := json.Unmarshal([]byte(body), &out); err != nil {
			return nil, fmt.Errorf("decode candles: %w", err)
		}
		for _, c := range out.Candles {
			ts, _ := strconv.ParseInt(c.Start, 10, 64)
			if _, ok := seen[ts]; ok {
				continue
			}
			seen[ts] = struct{}{}
			lo, _ := strconv.ParseFloat(c.Low, 64)
			hi, _ := strconv.ParseFloat(c.High, 64)
			op, _ := strconv.ParseFloat(c.Open, 64)
			cl, _ := strconv.ParseFloat(c.Close, 64)
			vol, _ := strconv.ParseFloat(c.Volume, 64)
			candles = append(candles, datastructures.Candle{
				Time: time.Unix(ts, 0).UTC(),
				Open: op, High: hi, Low: lo, Close: cl, Volume: vol,
			})
		}
		cur = windowEnd
	}

	// insertion sort ascending (keeps deps minimal)
	for i := 1; i < len(candles); i++ {
		j := i
		for j > 0 && candles[j-1].Time.After(candles[j].Time) {
			candles[j-1], candles[j] = candles[j], candles[j-1]
			j--
		}
	}

	// Drop an in-flight final bucket if present
	if len(candles) > 0 {
		last := candles[len(candles)-1]
		if time.Now().UTC().Before(last.Time.Add(g)) {
			candles = candles[:len(candles)-1]
		}
	}
	for i := range candles {
		if math.IsInf(candles[i].Open, 0) || math.IsInf(candles[i].High, 0) || math.IsInf(candles[i].Low, 0) || math.IsInf(candles[i].Close, 0) {
			candles[i].Open, candles[i].High, candles[i].Low, candles[i].Close = math.NaN(), math.NaN(), math.NaN(), math.NaN()
		}
	}
	return candles, nil
}
