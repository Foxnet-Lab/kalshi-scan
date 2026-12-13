package main

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strconv"
	"time"
)

// ---------- order and balance types ----------

type BalanceInfo struct {
	BalanceCents     int64   `json:"balance"`
	BalanceDollars   float64 `json:"balance_dollars,string"`
	PortfolioValue   float64 `json:"portfolio_value_dollars,string"`
	UpdatedTimestamp int64   `json:"updated_ts"`
}

type OrderRequest struct {
	Ticker           string `json:"ticker"`
	Side             string `json:"side"` // "bid" = buy YES, "ask" = sell YES (or buy NO)
	Count            string `json:"count"`
	Price            string `json:"price"`         // fixed-point dollars, YES-leg price, e.g. "0.7000"
	TimeInForce      string `json:"time_in_force"` // "good_till_canceled", "immediate_or_cancel"
	SelfTradePrevent string `json:"self_trade_prevention_type"`
	ClientOrderID    string `json:"client_order_id,omitempty"`
	PostOnly         bool   `json:"post_only,omitempty"`
}

type OrderResponse struct {
	OrderID        string  `json:"order_id"`
	ClientOrderID  string  `json:"client_order_id"`
	Ticker         string  `json:"ticker"`
	Side           string  `json:"side"`
	Price          int     `json:"price"`
	Count          float64 `json:"count,string"`
	RemainingCount float64 `json:"remaining_count,string"`
	FillCount      float64 `json:"fill_count,string"`
	Status         string  `json:"status"`
	TimestampMS    int64   `json:"ts_ms"`
}

// ---------- authed POST and DELETE ----------

func (c *Client) authedPost(path string, body []byte) ([]byte, error) {
	if !c.tb.Take(c.cfg.TokenCost, 30*time.Second) {
		return nil, fmt.Errorf("rate limit: timed out waiting for tokens")
	}

	full := c.cfg.BaseURL + path
	u, err := url.Parse(full)
	if err != nil {
		return nil, err
	}

	ts := fmt.Sprintf("%d", time.Now().UnixMilli())
	sig := signRequest(c.priv, ts, "POST", u.Path)

	req, err := http.NewRequest("POST", full, bytes.NewReader(body))
	if err != nil {
		return nil, err
	}
	req.Header.Set("KALSHI-ACCESS-KEY", c.cfg.APIKeyID)
	req.Header.Set("KALSHI-ACCESS-SIGNATURE", sig)
	req.Header.Set("KALSHI-ACCESS-TIMESTAMP", ts)
	req.Header.Set("Content-Type", "application/json")

	resp, err := c.hc.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()

	resBody, err := io.ReadAll(resp.Body)
	if err != nil {
		return nil, err
	}
	if resp.StatusCode != 200 && resp.StatusCode != 201 {
		return nil, fmt.Errorf("http %d: %s", resp.StatusCode, truncate(string(resBody), 200))
	}
	return resBody, nil
}

func (c *Client) authedDelete(path string, params url.Values) ([]byte, error) {
	if !c.tb.Take(c.cfg.TokenCost, 30*time.Second) {
		return nil, fmt.Errorf("rate limit: timed out waiting for tokens")
	}

	full := c.cfg.BaseURL + path
	if len(params) > 0 {
		full += "?" + params.Encode()
	}
	u, err := url.Parse(full)
	if err != nil {
		return nil, err
	}

	ts := fmt.Sprintf("%d", time.Now().UnixMilli())
	// Sign the path without query string per Kalshi V2 spec
	sig := signRequest(c.priv, ts, "DELETE", u.Path)

	req, err := http.NewRequest("DELETE", full, nil)
	if err != nil {
		return nil, err
	}
	req.Header.Set("KALSHI-ACCESS-KEY", c.cfg.APIKeyID)
	req.Header.Set("KALSHI-ACCESS-SIGNATURE", sig)
	req.Header.Set("KALSHI-ACCESS-TIMESTAMP", ts)
	req.Header.Set("Content-Type", "application/json")

	resp, err := c.hc.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()

	resBody, err := io.ReadAll(resp.Body)
	if err != nil {
		return nil, err
	}
	if resp.StatusCode != 200 && resp.StatusCode != 204 {
		return nil, fmt.Errorf("http %d: %s", resp.StatusCode, truncate(string(resBody), 200))
	}
	return resBody, nil
}

// ---------- client methods ----------

func (c *Client) GetBalance() (*BalanceInfo, error) {
	body, err := c.authedGet("/portfolio/balance", nil)
	if err != nil {
		return nil, err
	}
	var b BalanceInfo
	if err := json.Unmarshal(body, &b); err != nil {
		return nil, fmt.Errorf("unmarshal balance: %w", err)
	}
	return &b, nil
}

// PositionSummary rolls up the exchange's own per-position accounting into the
// numbers the ledger needs for honest mark-to-market math.
type PositionSummary struct {
	OpenCount     int     `json:"-"`
	CurrentValue  float64 `json:"-"` // sum of event_exposure_dollars (live mark)
	TotalCost     float64 `json:"-"` // sum of total_cost_dollars
	RealizedPnl   float64 `json:"-"` // exchange-reported realized P/L
	FeesPaid      float64 `json:"-"` // exchange-reported fees
	UnrealizedPnl float64 `json:"-"` // CurrentValue - TotalCost
}

// GetPortfolio returns live position accounting from /portfolio/positions plus
// the current balance. Position-level marks let the ledger separate real P/L
// (equity delta, NOT cash delta) from capital rotation.
func (c *Client) GetPortfolio() (*BalanceInfo, *PositionSummary, error) {
	bal, err := c.GetBalance()
	if err != nil {
		return nil, nil, err
	}
	body, err := c.authedGet("/portfolio/positions", nil)
	if err != nil {
		return nil, nil, err
	}
	var pr struct {
		Positions []struct {
			EventTicker   string `json:"event_ticker"`
			EventExposure string `json:"event_exposure_dollars"`
			RealizedPnl   string `json:"realized_pnl_dollars"`
			TotalCost     string `json:"total_cost_dollars"`
			FeesPaid      string `json:"fees_paid_dollars"`
		} `json:"event_positions"`
	}
	if err := json.Unmarshal(body, &pr); err != nil {
		return nil, nil, fmt.Errorf("unmarshal positions: %w", err)
	}
	sum := &PositionSummary{}
	for _, p := range pr.Positions {
		sum.OpenCount++
		sum.CurrentValue += numOr0(p.EventExposure)
		sum.TotalCost += numOr0(p.TotalCost)
		sum.RealizedPnl += numOr0(p.RealizedPnl)
		sum.FeesPaid += numOr0(p.FeesPaid)
	}
	sum.UnrealizedPnl = sum.CurrentValue - sum.TotalCost
	return bal, sum, nil
}

// numOr0 parses a fixed-point dollar string ("1.480000") safely.
func numOr0(s string) float64 {
	if s == "" {
		return 0
	}
	if f, err := strconv.ParseFloat(s, 64); err == nil {
		return f
	}
	return 0
}

func (c *Client) PlaceOrder(req OrderRequest) (*OrderResponse, error) {
	if req.SelfTradePrevent == "" {
		req.SelfTradePrevent = "taker_at_cross"
	}
	if req.TimeInForce == "" {
		req.TimeInForce = "good_till_canceled"
	}

	payload, err := json.Marshal(req)
	if err != nil {
		return nil, err
	}

	body, err := c.authedPost("/portfolio/events/orders", payload)
	if err != nil {
		return nil, err
	}

	var res OrderResponse
	if err := json.Unmarshal(body, &res); err != nil {
		return nil, fmt.Errorf("unmarshal order response: %w", err)
	}
	return &res, nil
}

func (c *Client) CancelOrder(orderID, ticker string) error {
	params := url.Values{}
	if ticker != "" {
		params.Set("market_ticker", ticker)
	}
	path := fmt.Sprintf("/portfolio/events/orders/%s", orderID)
	_, err := c.authedDelete(path, params)
	return err
}

// MarketExists reports whether a market ticker is live on the exchange.
// Used by the executor's real-cash gate before placing any order.
func (c *Client) MarketExists(ticker string) (bool, error) {
	params := url.Values{}
	params.Set("tickers", ticker)
	body, err := c.authedGet("/markets", params)
	if err != nil {
		return false, err
	}
	var mr struct {
		Markets []struct {
			Ticker string `json:"ticker"`
			Status string `json:"status"`
		} `json:"markets"`
	}
	if err := json.Unmarshal(body, &mr); err != nil {
		return false, err
	}
	for _, m := range mr.Markets {
		if m.Ticker == ticker {
			return true, nil
		}
	}
	return false, nil
}

// FillRecord is one execution against a resting order.
type FillRecord struct {
	TradeID     string  `json:"trade_id"`
	OrderID     string  `json:"order_id"`
	Ticker      string  `json:"ticker"`
	Side        string  `json:"side"`
	Price       float64 `json:"price,string"`
	Count       float64 `json:"count,string"`
	CreatedTime string  `json:"created_time"`
}

// GetFills returns executed fills for the account, optionally filtered by ticker.
func (c *Client) GetFills(ticker string) ([]FillRecord, error) {
	params := url.Values{}
	params.Set("limit", "500")
	if ticker != "" {
		params.Set("ticker", ticker)
	}
	body, err := c.authedGet("/portfolio/fills", params)
	if err != nil {
		return nil, err
	}
	var resp struct {
		Fills  []FillRecord `json:"fills"`
		Cursor string       `json:"cursor"`
	}
	if err := json.Unmarshal(body, &resp); err != nil {
		return nil, err
	}
	return resp.Fills, nil
}

// OpenOrder mirrors the subset of an order we need for reconciliation.
type OpenOrder struct {
	OrderID   string  `json:"order_id"`
	Ticker    string  `json:"ticker"`
	Status    string  `json:"status"`
	Count     float64 `json:"count,string"`
	FillCount float64 `json:"fill_count,string"`
}

// GetOpenOrders returns currently resting orders from the exchange.
func (c *Client) GetOpenOrders(ticker string) ([]OpenOrder, error) {
	params := url.Values{}
	params.Set("limit", "500")
	params.Set("status", "resting")
	if ticker != "" {
		params.Set("ticker", ticker)
	}
	body, err := c.authedGet("/portfolio/orders", params)
	if err != nil {
		return nil, err
	}
	var resp struct {
		Orders []OpenOrder `json:"orders"`
		Cursor string      `json:"cursor"`
	}
	if err := json.Unmarshal(body, &resp); err != nil {
		return nil, err
	}
	return resp.Orders, nil
}
