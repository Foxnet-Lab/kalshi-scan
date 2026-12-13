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
// publishes books until ctx is cancelled. Reconnects on failure after a delay.
func (h *WSBookHub) Run(ctx context.Context) {
	c, err := NewWSClient(h.cfg)
	if err != nil {
		fmt.Fprintf(os.Stderr, "ws-books: client init: %v\n", err)
		return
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

	backoff := time.Second
	for {
		err := c.RunContext(ctx)
		if err == nil {
			return
		}
		select {
		case <-ctx.Done():
			return
		case <-time.After(backoff):
		}
		fmt.Fprintf(os.Stderr, "ws-books: %v; reconnecting in %v\n", err, backoff)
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

// Close tears down the WS connection if one is open.
func (h *WSBookHub) Close() {
	if h.client != nil && h.client.conn != nil {
		_ = h.client.conn.Close()
	}
}
