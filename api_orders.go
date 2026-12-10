package main

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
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
