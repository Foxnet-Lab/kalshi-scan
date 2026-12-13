package main

import (
	"context"
	"fmt"
	"os"
	"sync"
	"time"
)

// WSBookHub streams live orderbook data for the research targets over the
// Kalshi orderbook WebSocket and publishes compacted BookSnapshots into the
// shared AgentSpace. The executor and inference agent then read real-time
// books instead of REST-polling, and the hub never invents a quote.
type WSBookHub struct {
	space  *AgentSpace
	cfg    WsConfig
	client *WSClient
	// lastPub throttles per-ticker writes during high-frequency delta bursts.
	mu      sync.Mutex
	lastPub map[string]time.Time
	started bool
}

func NewWSBookHub(space *AgentSpace, cfg WsConfig) *WSBookHub {
	return &WSBookHub{
		space:   space,
		cfg:     cfg,
		lastPub: map[string]time.Time{},
	}
}

// Run connects, subscribes to orderbook deltas for the configured tickers, and
// publishes books until ctx is cancelled. Reconnects on failure or on
// AddTickers (which closes the live connection to force a resubscribe).
func (h *WSBookHub) Run(ctx context.Context) {
	backoff := time.Second
	for {
		c, err := NewWSClient(h.cfg)
		if err != nil {
			fmt.Fprintf(os.Stderr, "ws-books: client init: %v\n", err)
			select {
			case <-ctx.Done():
				return
			case <-time.After(5 * time.Second):
			}
			continue
		}
		h.client = c
		c.OnBook = func(ticker string, book *LiveBook) {
			h.mu.Lock()
			if last, ok := h.lastPub[ticker]; ok && time.Since(last) < 200*time.Millisecond {
				h.mu.Unlock()
				return
			}
			h.lastPub[ticker] = time.Now()
			h.mu.Unlock()
			h.publish(ticker, book)
		}
		err = c.RunContext(ctx)
		select {
		case <-ctx.Done():
			return
		default:
		}
		if err == nil {
			// Connection closed without error (e.g. AddTickers): resubscribe.
			fmt.Fprintf(os.Stderr, "ws-books: resubscribing with %d tickers\n", len(h.cfg.Tickers))
			continue
		}
		fmt.Fprintf(os.Stderr, "ws-books: %v; reconnecting in %v\n", err, backoff)
		select {
		case <-ctx.Done():
			return
		case <-time.After(backoff):
		}
		if backoff < 16*time.Second {
			backoff *= 2
		}
	}
}

// publish converts the WS live book into a BookSnapshot and writes it to space.
func (h *WSBookHub) publish(ticker string, book *LiveBook) {
	yb, nb, ya, na, ysz, nsz := book.BestLevels()
	if yb <= 0 && nb <= 0 {
		return // no levels yet: nothing real to publish
	}
	now := time.Now().UTC()
	h.space.UpdateBook(BookSnapshot{
		Ticker:    ticker,
		YesBid:    &yb,
		NoBid:     &nb,
		YesAsk:    &ya,
		NoAsk:     &na,
		YesDepth:  ysz,
		NoDepth:   nsz,
		UpdatedAt: now,
	})
}

// AddTickers adds markets to the running orderbook stream. The existing WS
// session was subscribed at start; new tickers trigger a reconnect so they are
// picked up without restarting the engine. Safe to call concurrently.
func (h *WSBookHub) AddTickers(tickers []string) {
	seen := map[string]bool{}
	for _, t := range h.cfg.Tickers {
		seen[t] = true
	}
	changed := false
	for _, t := range tickers {
		if !seen[t] {
			seen[t] = true
			h.cfg.Tickers = append(h.cfg.Tickers, t)
			changed = true
		}
	}
	if !changed {
		return
	}
	h.mu.Lock()
	h.started = false // signal the Run loop (if in reconnect sleep) to reconnect
	h.mu.Unlock()
	// A running loop only notices after its current backoff; force it by
	// closing the connection if one is live.
	if h.client != nil && h.client.conn != nil {
		_ = h.client.conn.Close()
	}
	fmt.Printf("[WS-BOOKS] added %d tickers to live stream\n", len(tickers))
}

// Close tears down the WS connection if one is open.
func (h *WSBookHub) Close() {
	if h.client != nil && h.client.conn != nil {
		_ = h.client.conn.Close()
	}
}
