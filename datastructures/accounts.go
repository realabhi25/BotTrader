package datastructures

import (
	"fmt"
	"time"
)

type Account struct {
	UUID              string     `json:"uuid"`
	Name              string     `json:"name"`
	Currency          string     `json:"currency"`
	AvailableBalance  Balance    `json:"available_balance"`
	Default           bool       `json:"default"`
	Active            bool       `json:"active"`
	CreatedAt         time.Time  `json:"created_at"`
	UpdatedAt         time.Time  `json:"updated_at"`
	DeletedAt         *time.Time `json:"deleted_at"` // Use pointer to handle null
	Type              string     `json:"type"`
	Ready             bool       `json:"ready"`
	Hold              Balance    `json:"hold"`
	RetailPortfolioID string     `json:"retail_portfolio_id"`
	Platform          string     `json:"platform"`
}

type Balance struct {
	Value    string `json:"value"`
	Currency string `json:"currency"`
}

type MultiAccountResponse struct {
	Accounts []Account `json:"accounts"`
}

type SingleAccountResponse struct {
	Account Account `json:"account"`
}

type APIError struct {
	Status               int
	Category             string // auth, rate_limit, validation, insufficient_funds, server, empty_body, bad_json, unknown
	Code                 string
	Message              string
	PreviewFailureReason string
	RequestID            string
	RetryAfter           time.Duration
	BodyPreview          string
}

func (e *APIError) Error() string {
	return fmt.Sprintf("coinbase: status=%d category=%s code=%s msg=%s req_id=%s",
		e.Status, e.Category, e.Code, e.Message, e.RequestID)
}

type CbErrPayload struct {
	Error                string `json:"error"`
	Message              string `json:"message"`
	Code                 string `json:"code"`
	ErrorDetails         string `json:"error_details"`
	PreviewFailureReason string `json:"preview_failure_reason"`
}
