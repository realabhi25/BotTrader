// Accounts.go
package accounts

import (
	"BotTrader/datastructures"
	"BotTrader/product"
	"BotTrader/utils"
	"bytes"
	"encoding/json"
	"fmt"
	"log/slog"
	"os"
	"strconv"
	"strings"
	"time"
)

func ListAccounts() datastructures.MultiAccountResponse {
	url := strings.TrimRight(os.Getenv("COINBASE_ACCOUNTS_URL"), "/")

	const maxAttempts = 3
	headers := map[string]string{
		"Accept":     "application/json",
		"User-Agent": "gbot/1.0 (+accounts)",
	}

	var lastGood datastructures.MultiAccountResponse

	for attempt := 0; attempt < maxAttempts; attempt++ {
		resp, err := utils.CommonHTTPRequest("GET", url, nil, headers)
		if err != nil {
			slog.Warn("ListAccounts transport error", "attempt", attempt+1, "error", err)
			time.Sleep(utils.Backoff(attempt, 0))
			continue
		}

		body, readErr := utils.ReadResponseBody(resp)
		if readErr != nil {
			slog.Warn("ListAccounts read body failed", "attempt", attempt+1, "status", resp.StatusCode, "req_id", utils.RequestID(resp.Header), "error", readErr)
			time.Sleep(utils.Backoff(attempt, 0))
			continue
		}

		if resp.StatusCode < 200 || resp.StatusCode > 299 {
			apiErr := utils.ClassifyAPIError(resp.StatusCode, []byte(body), resp.Header)
			slog.Warn("ListAccounts non-2xx",
				"attempt", attempt+1,
				"status", apiErr.Status,
				"category", apiErr.Category,
				"code", apiErr.Code,
				"msg", apiErr.Message,
				"reason", apiErr.PreviewFailureReason,
				"req_id", apiErr.RequestID,
				"retry_after", apiErr.RetryAfter.String(),
				"body", apiErr.BodyPreview,
			)
			if utils.ShouldRetry(resp.StatusCode, apiErr.Category) && attempt < maxAttempts-1 {
				time.Sleep(utils.Backoff(attempt, apiErr.RetryAfter))
				continue
			}
			// return empty response but we’ve logged why
			return datastructures.MultiAccountResponse{}
		}

		raw := []byte(body)
		if len(bytes.TrimSpace(raw)) == 0 {
			slog.Warn("ListAccounts empty body", "attempt", attempt+1, "status", resp.StatusCode, "req_id", utils.RequestID(resp.Header))
			if attempt < maxAttempts-1 {
				time.Sleep(utils.Backoff(attempt, 0))
				continue
			}
			return datastructures.MultiAccountResponse{}
		}

		ct := strings.ToLower(resp.Header.Get("Content-Type"))
		if !strings.Contains(ct, "application/json") {
			slog.Warn("ListAccounts non-JSON content-type", "attempt", attempt+1, "status", resp.StatusCode, "content_type", ct, "body_preview", utils.PreviewBody(raw, 256))
			// No good to retry unless very short (possible CDN)
			if attempt < maxAttempts-1 && len(raw) < 32 {
				time.Sleep(utils.Backoff(attempt, 0))
				continue
			}
			return datastructures.MultiAccountResponse{}
		}

		var accountResponse datastructures.MultiAccountResponse
		if err := json.Unmarshal(raw, &accountResponse); err != nil {
			slog.Warn("ListAccounts unmarshal failed", "attempt", attempt+1, "status", resp.StatusCode, "req_id", utils.RequestID(resp.Header), "err", err, "body_preview", utils.PreviewBody(raw, 256))
			// Retry only when the body is suspiciously short, which often means edge issues.
			if attempt < maxAttempts-1 && len(raw) < 64 {
				time.Sleep(utils.Backoff(attempt, 0))
				continue
			}
			return datastructures.MultiAccountResponse{}
		}

		lastGood = accountResponse
		return lastGood
	}

	return lastGood // empty if all attempts failed
}

func GetAccount(account_uuid string) datastructures.SingleAccountResponse {
	resp, err := utils.CommonHTTPRequest("GET", os.Getenv("COINBASE_ACCOUNTS_URL")+"/"+account_uuid, nil, nil)
	if err != nil {
		slog.Error("Failed to fetch account", "error", err)
		return datastructures.SingleAccountResponse{}
	}
	respBody, err := utils.ReadResponseBody(resp)
	if err != nil {
		slog.Error("Error reading response body", "error", err)
		return datastructures.SingleAccountResponse{}
	}
	var accountResponse datastructures.SingleAccountResponse
	if err := json.Unmarshal([]byte(respBody), &accountResponse); err != nil {
		slog.Error("Error unmarshalling JSON response - Get Account", "error", err)
		return datastructures.SingleAccountResponse{}
	}
	return accountResponse
}

// Equity helper (not used by main loop, kept for convenience)
func FetchGBPEquity() (float64, error) {
	multiAccounts := ListAccounts()

	var gbpAvail, gbpHold float64
	var ethAvail, ethHold float64

	for _, account := range multiAccounts.Accounts {
		switch account.Currency {
		case "GBP":
			if v, err := strconv.ParseFloat(account.AvailableBalance.Value, 64); err == nil {
				gbpAvail = v
			}
			if account.Hold.Value != "" {
				if h, err := strconv.ParseFloat(account.Hold.Value, 64); err == nil {
					gbpHold = h
				}
			}
		case "ETH", "ETH2", "BTC":
			if v, err := strconv.ParseFloat(account.AvailableBalance.Value, 64); err == nil {
				ethAvail += v
			}
			if account.Hold.Value != "" {
				if h, err := strconv.ParseFloat(account.Hold.Value, 64); err == nil {
					ethHold += h
				}
			}
		}
	}

	prod, err := product.GetProduct(os.Getenv("PRODUCT_ID"))
	if err != nil {
		return 0, err
	}
	px := 0.0
	if prod.MidMarketPrice != "" {
		px, _ = strconv.ParseFloat(prod.MidMarketPrice, 64)
	}
	if px == 0 && prod.Price != "" {
		px, _ = strconv.ParseFloat(prod.Price, 64)
	}
	if px == 0 {
		return 0, fmt.Errorf("no valid price for PRODUCT_ID")
	}

	equity := gbpAvail + gbpHold + (ethAvail+ethHold)*px
	slog.Info("Equity snapshot",
		"ETH_BTC_avail", ethAvail, "ETH_BTC_hold", ethHold, "px", px, "equity_gbp", equity,
	)
	return equity, nil
}
