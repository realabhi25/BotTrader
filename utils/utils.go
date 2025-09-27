// utils.go
package utils

import (
	"BotTrader/auth"
	"BotTrader/datastructures"
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"math"
	"net/http"
	"net/url"
	"os"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"time"
)

func ParseF(s string) float64 { v, _ := strconv.ParseFloat(s, 64); return v }

// CommonHTTPRequest builds the JWT, attaches it as Authorization, and calls the Advanced Trade REST API.
// Env required: COINBASE_BASE_URL (e.g., "api.coinbase.com")
func CommonHTTPRequest(method, pathPrefix string, body []byte, params map[string]string) (*http.Response, error) {
	baseURL := os.Getenv("COINBASE_BASE_URL")
	if baseURL == "" {
		return nil, fmt.Errorf("COINBASE_BASE_URL not set")
	}

	// JWT target (scheme + host)
	jwturi := fmt.Sprintf("%s %s%s", method, baseURL, pathPrefix)

	// Full request URI
	uri := fmt.Sprintf("%s%s", "https://"+baseURL, pathPrefix)
	if len(params) > 0 {
		q := url.Values{}
		for k, v := range params {
			q.Add(k, v)
		}
		uri = fmt.Sprintf("%s?%s", uri, q.Encode())
	}

	jwt, err := auth.BuildJWT(jwturi)
	if err != nil {
		return nil, fmt.Errorf("build JWT: %w", err)
	}

	req, err := http.NewRequest(method, uri, bytes.NewBuffer(body))
	if err != nil {
		return nil, fmt.Errorf("new request: %w", err)
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Authorization", "Bearer "+jwt)

	client := &http.Client{Timeout: 60 * time.Second}
	return client.Do(req)
}

func ReadResponseBody(resp *http.Response) (string, error) {
	defer resp.Body.Close()
	b, err := io.ReadAll(resp.Body)
	if err != nil {
		return "", fmt.Errorf("read body: %w", err)
	}
	return string(b), nil
}

func MustParse(s string) float64 {
	v, _ := strconv.ParseFloat(s, 64)
	return v
}

// ParseGranularity accepts constants like "FIVE_MINUTE" or seconds like "300".
func ParseGranularity(s string) (time.Duration, error) {
	switch s {
	case "ONE_MINUTE":
		return time.Minute, nil
	case "FIVE_MINUTE":
		return 5 * time.Minute, nil
	case "FIFTEEN_MINUTE":
		return 15 * time.Minute, nil
	case "ONE_HOUR":
		return time.Hour, nil
	case "ONE_DAY":
		return 24 * time.Hour, nil
	default:
		if secs, err := strconv.Atoi(s); err == nil && secs > 0 {
			return time.Duration(secs) * time.Second, nil
		}
		return 0, fmt.Errorf("unsupported granularity: %s", s)
	}
}

func RoundDown(x, step float64) float64 {
	if step <= 0 {
		return x
	}
	n := math.Floor(x/step + 1e-12)
	return n * step
}

// Round up to the next valid tick. Use this for LONG protective stops so we don't
// make the stop looser than intended by rounding down.
func RoundUp(x, step float64) float64 {
	if step <= 0 {
		return x
	}
	n := math.Ceil(x/step - 1e-12)
	return n * step
}

func Getenv(key, def string) string {
	if v := os.Getenv(key); v != "" {
		return v
	}
	return def
}

// GetenvBool with default
func GetenvBool(name string, def bool) bool {
	v := os.Getenv(name)
	if v == "" {
		return def
	}
	switch v {
	case "1", "true", "TRUE", "True", "yes", "YES":
		return true
	case "0", "false", "FALSE", "False", "no", "NO":
		return false
	default:
		return def
	}
}

func GetenvFloat(name string, def float64) float64 {
	v := os.Getenv(name)
	if v == "" {
		return def
	}
	f, err := strconv.ParseFloat(v, 64)
	if err != nil || math.IsNaN(f) || math.IsInf(f, 0) {
		return def
	}
	return f
}

// Exit-specific knobs
func ExitIOCFallbackEnabled() bool {
	return GetenvBool("EXIT_ENABLE_IOC", true)
}

func ExitMakerFillThreshold() float64 {
	thr := GetenvFloat("EXIT_MAKER_FILL_THRESHOLD", 0.60)
	if thr < 0.0 {
		thr = 0.0
	}
	if thr > 1.0 {
		thr = 1.0
	}
	return thr
}

func MinActivePosSize() float64 {
	return GetenvFloat("MIN_ACTIVE_POS_SIZE", 1e-7)
}

func PreviewBody(b []byte, n int) string {
	s := strings.TrimSpace(string(b))
	if len(s) > n {
		return s[:n] + "…"
	}
	return s
}

func parseRetryAfter(h http.Header) time.Duration {
	ra := strings.TrimSpace(h.Get("Retry-After"))
	if ra == "" {
		return 0
	}
	// either seconds or http-date; handle seconds fast-path
	if secs, err := strconv.Atoi(ra); err == nil && secs >= 0 {
		return time.Duration(secs) * time.Second
	}
	if t, err := http.ParseTime(ra); err == nil {
		return time.Until(t)
	}
	return 0
}

func RequestID(h http.Header) string {
	if v := h.Get("CB-Request-ID"); v != "" {
		return v
	}
	if v := h.Get("X-Request-Id"); v != "" {
		return v
	}
	return ""
}

func ClassifyAPIError(status int, body []byte, h http.Header) *datastructures.APIError {
	ce := datastructures.CbErrPayload{}
	_ = json.Unmarshal(body, &ce) // best-effort; ok if this fails

	code := ce.Code
	if code == "" {
		code = ce.Error
	}

	cat := "unknown"
	switch {
	case status == 429:
		cat = "rate_limit"
	case status >= 500:
		cat = "server"
	case status == 401 || status == 403:
		cat = "auth"
	case status == 400 || status == 409 || status == 422:
		cat = "validation"
	}

	// refine insufficient funds
	bs := strings.ToUpper(string(body))
	if strings.Contains(bs, "INSUFFICIENT_FUND") {
		cat = "insufficient_funds"
	}

	return &datastructures.APIError{
		Status:               status,
		Category:             cat,
		Code:                 code,
		Message:              ce.Message,
		PreviewFailureReason: ce.PreviewFailureReason,
		RequestID:            RequestID(h),
		RetryAfter:           parseRetryAfter(h),
		BodyPreview:          PreviewBody(body, 512),
	}
}

func ShouldRetry(status int, category string) bool {
	if status == 0 { // network/transport error
		return true
	}
	if status == 429 || status >= 500 {
		return true
	}
	if category == "empty_body" {
		return true
	}
	return false
}

func Backoff(attempt int, ra time.Duration) time.Duration {
	// simple exp backoff with jitter; honor Retry-After if set and larger
	base := time.Duration(200*(1<<attempt)) * time.Millisecond // 200ms, 400ms, 800ms
	jitter := time.Duration(time.Now().UnixNano()%100) * time.Millisecond
	d := base + jitter
	if ra > d {
		d = ra
	}
	if d > 5*time.Second {
		d = 5 * time.Second
	}
	return d
}

// normalizeNullableObjects swaps `"foo":null` -> `"foo":{}` for specific fields
var nullObjFix = regexp.MustCompile(`"(?P<k>fcm_trading_session_details|future_product_details)"\s*:\s*null`)

func normalizeNullableObjects(b []byte) []byte {
	return nullObjFix.ReplaceAll(b, []byte(`"$k":{}`))
}

// EntryFill is a dependency-free, normalized view of a fill used to
// reconstruct the current position's entry VWAP. Base must be expressed
// in *base units* (e.g., ETH), and Price in *quote per base* (e.g., GBP/ETH).
type EntryFill struct {
	Side      string    // "BUY" or "SELL"
	Price     float64   // quote per base
	Base      float64   // base amount (positive)
	TradeTime time.Time // used only for sorting (oldest -> newest); zero value is allowed
}

// ComputeEntryVWAPFromFills walks newest->oldest and rebuilds the entry VWAP
// for the *current* inventory (heldSize) by netting SELLs against BUYs.
// - We sum BUY notional until `need == 0`, increasing `need` on SELLs.
// - If we run out of BUY notional (sumBase==0), returns 0 (unknown).
func ComputeEntryVWAPFromFills(fills []EntryFill, heldSize float64) float64 {
	if heldSize <= 0 || len(fills) == 0 {
		return 0
	}

	// Ensure oldest -> newest for stable processing.
	sort.SliceStable(fills, func(i, j int) bool {
		ti, tj := fills[i].TradeTime, fills[j].TradeTime
		// If either time is zero, keep original order.
		if ti.IsZero() || tj.IsZero() {
			return i < j
		}
		return ti.Before(tj)
	})

	need := heldSize
	var sumNotional, sumBase float64

	// Walk from newest to oldest.
	for i := len(fills) - 1; i >= 0 && need > 0; i-- {
		f := fills[i]
		if !(f.Price > 0 && f.Base > 0) {
			continue
		}
		switch strings.ToUpper(f.Side) {
		case "BUY":
			take := f.Base
			if take > need {
				take = need
			}
			sumNotional += take * f.Price
			sumBase += take
			need -= take
		case "SELL":
			// A sell increases the amount of earlier BUY we need to
			// accumulate to explain today's inventory.
			need += f.Base
		}
	}

	if sumBase <= 0 {
		return 0
	}
	return sumNotional / sumBase
}

// parseFillTime parses Coinbase "trade_time" which may be RFC3339 or RFC3339Nano.
func ParseFillTime(s string) (time.Time, error) {
	if t, err := time.Parse(time.RFC3339Nano, s); err == nil {
		return t, nil
	}
	return time.Parse(time.RFC3339, s)
}
