package main

import (
	"context"
	"fmt"
	"os"
	"sort"
	"sync"
	"time"
)

// WSBookHub streams live orderbooks over one persistent WebSocket connection
// and keeps a hub-owned buffer (survives reconnects) that the executor and
// inference read from directly. It resubscribes incrementally on a live
// connection — no teardown — and never invents a quote.
type WSBookHub struct {
	space *AgentSpace
	cfg   WsConfig
	mu    sync.Mutex
	// buffer is the hub-owned live book per ticker; it outlives any single
	// WS connection so a reconnect does not drop the stream.
	buffer map[string]*LiveBook
	// desired is the full set of tickers we want streamed.
	desired map[string]bool
	client  *WSClient
	lastPub map[string]time.Time
}

func NewWSBookHub(space *AgentSpace, cfg WsConfig) *WSBookHub {
	return &WSBookHub{
		space:   space,
		cfg:     cfg,
		buffer:  map[string]*LiveBook{},
		desired: map[string]bool{},
		lastPub: map[string]time.Time{},
	}
}

// SetTickers replaces the streamed set and resubscribes on the live
// connection when possible (no reconnect). Empty list keeps the socket open
// so adds later are instant.
func (h *WSBookHub) SetTickers(tickers []string) {
	h.mu.Lock()
	n := 0
	for _, t := range tickers {
		if t == "" {
			continue
		}
		h.desired[t] = true
		n++
	}
	list := h.tickerListLocked()
	h.mu.Unlock()
	h.resubscribe(list)
	if n > 0 {
		fmt.Fprintf(os.Stderr, "[WS-BOOKS] stream set -> %d markets (buffered)\n", len(list))
	}
}

// AddTickers adds markets to the stream incrementally.
func (h *WSBookHub) AddTickers(tickers []string) {
	h.mu.Lock()
	added := 0
	for _, t := range tickers {
		if t == "" || h.desired[t] {
			continue
		}
		h.desired[t] = true
		added++
	}
	list := h.tickerListLocked()
	h.mu.Unlock()
	h.resubscribe(list)
	if added > 0 {
		fmt.Fprintf(os.Stderr, "[WS-BOOKS] stream +%d -> %d markets (buffered)\n", added, len(list))
	}
}

// RemoveTickers drops markets from the stream (schema targets that expired).
func (h *WSBookHub) RemoveTickers(tickers []string) {
	h.mu.Lock()
	for _, t := range tickers {
		delete(h.desired, t)
		delete(h.buffer, t)
	}
	list := h.tickerListLocked()
	h.mu.Unlock()
	h.resubscribe(list)
}

func (h *WSBookHub) tickerListLocked() []string {
	out := make([]string, 0, len(h.desired))
	for t := range h.desired {
		out = append(out, t)
	}
	sort.Strings(out)
	return out
}

func (h *WSBookHub) TickerCount() int {
	h.mu.Lock()
	defer h.mu.Unlock()
	return len(h.desired)
}

// resubscribe pushes the full current set to the live connection. Kalshi's
// subscribe is replace-on-same-channel, so sending the merged list adjusts the
// stream without disconnecting. No-op when there is no live client.
func (h *WSBookHub) resubscribe(list []string) {
	h.mu.Lock()
	c := h.client
	h.mu.Unlock()
	if c == nil {
		return
	}
	c.writemu.Lock()
	defer c.writemu.Unlock()
	cmd := WSCommand{ID: c.nextID(), Cmd: "subscribe", Params: map[string]interface{}{
		"channels":       h.cfg.Channels,
		"market_tickers": list,
	}}
	if h.cfg.Interval > 0 {
		cmd.Params["update_interval_ms"] = h.cfg.Interval
	}
	if err := c.conn.WriteJSON(cmd); err != nil {
		fmt.Fprintf(os.Stderr, "ws-books: resubscribe write: %v\n", err)
	}
}

// Run keeps the persistent connection alive, subscribing to the desired set.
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
		h.mu.Lock()
		h.client = c
		list := h.tickerListLocked()
		h.mu.Unlock()

		c.OnBook = func(ticker string, book *LiveBook) {
			h.ingest(ticker, book)
		}

		// Subscribe with whatever we already want.
		if err := c.RunContextWithSubscribe(ctx, h.cfg.Channels, list, h.cfg.Interval); err != nil {
			fmt.Fprintf(os.Stderr, "ws-books: %v\n", err)
		}
		// A changed set during the connection may have been lost if we
		// reconnected; push the current desired set to the fresh conn.
		h.mu.Lock()
		cur := h.tickerListLocked()
		h.mu.Unlock()
		if len(cur) > 0 && !sameStrings(cur, list) {
			h.resubscribe(cur)
		}

		select {
		case <-ctx.Done():
			return
		default:
		}
		fmt.Fprintf(os.Stderr, "ws-books: reconnecting in %v (%d buffered)\n", backoff, h.TickerCount())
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

// ingest writes the delta into the hub buffer and (conflation-throttled) into
// the shared AgentSpace so the executor/inference see a fresh book.
func (h *WSBookHub) ingest(ticker string, lb *LiveBook) {
	h.mu.Lock()
	// Copy the live book look into the hub buffer (cheap: best levels+seq).
	yb, nb, ya, na, ysz, nsz := lb.BestLevels()
	snap := BookSnapshot{
		Ticker: ticker,
	}
	if yb > 0 {
		snap.YesBid = &yb
	} else {
		snap.YesBid = nil
	}
	if nb > 0 {
		snap.NoBid = &nb
	} else {
		snap.NoBid = nil
	}
	snap.YesAsk = &ya
	snap.NoAsk = &na
	snap.YesDepth = ysz
	snap.NoDepth = nsz
	snap.UpdatedAt = time.Now().UTC()

	// Maintain a raw LiveBook in the buffer too, surviving reconnects.
	if h.buffer[ticker] == nil {
		h.buffer[ticker] = NewLiveBook()
	}
	raw := h.buffer[ticker]
	raw.mu.Lock()
	raw.Yes = map[string]float64{}
	for k, v := range lb.Yes {
		raw.Yes[k] = v
	}
	raw.No = map[string]float64{}
	for k, v := range lb.No {
		raw.No[k] = v
	}
	raw.Seq = lb.Seq
	raw.Clock = lb.Clock
	raw.UpdatedAt = time.Now()
	raw.mu.Unlock()

	// Conflation throttle for the space publish.
	if last, ok := h.lastPub[ticker]; ok && time.Since(last) < 150*time.Millisecond {
		h.mu.Unlock()
		return
	}
	h.lastPub[ticker] = time.Now()
	h.mu.Unlock()

	h.space.UpdateBook(snap)
}

// GetBook returns the buffered live book for a ticker (nil if not streamed).
func (h *WSBookHub) GetBook(ticker string) (*BookSnapshot, bool) {
	h.mu.Lock()
	defer h.mu.Unlock()
	raw, ok := h.buffer[ticker]
	if !ok {
		return nil, false
	}
	yb, nb, ya, na, ysz, nsz := raw.BestLevels()
	snap := &BookSnapshot{Ticker: ticker,
		YesDepth: ysz, NoDepth: nsz, UpdatedAt: time.Now().UTC()}
	if yb > 0 {
		snap.YesBid = &yb
	}
	if nb > 0 {
		snap.NoBid = &nb
	}
	ya2, na2 := ya, na
	snap.YesAsk = &ya2
	snap.NoAsk = &na2
	return snap, true
}

// StreamedTickers returns the sorted desired set (for debugging/TUI).
func (h *WSBookHub) StreamedTickers() []string {
	h.mu.Lock()
	defer h.mu.Unlock()
	return h.tickerListLocked()
}

// Close tears the connection down.
func (h *WSBookHub) Close() {
	h.mu.Lock()
	c := h.client
	h.mu.Unlock()
	if c != nil && c.conn != nil {
		_ = c.conn.Close()
	}
}

// sameStrings reports whether two sorted string slices are equal.
func sameStrings(a, b []string) bool {
	if len(a) != len(b) {
		return false
	}
	for i := range a {
		if a[i] != b[i] {
			return false
		}
	}
	return true
}
