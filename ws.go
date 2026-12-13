package main

import (
	"context"
	"crypto/tls"
	"encoding/json"
	"fmt"
	"net"
	"net/http"
	"net/url"
	"os"
	"sort"
	"strconv"
	"sync"
	"time"
)

func tlsClient(conn net.Conn, serverName string) (net.Conn, error) {
	t := tls.Client(conn, &tls.Config{ServerName: serverName, MinVersion: tls.VersionTLS12})
	if err := t.Handshake(); err != nil {
		return nil, err
	}
	return t, nil
}

func jsonMarshal(v any) ([]byte, error) { return json.Marshal(v) }

// ---------- WS command / message structs ----------

type WSCommand struct {
	ID     int                    `json:"id,omitempty"`
	Cmd    string                 `json:"cmd"`
	Params map[string]interface{} `json:"params,omitempty"`
}

type WSAck struct {
	ID     int    `json:"id"`
	Type   string `json:"type"`
	Msg    any    `json:"msg"`
	Err    int    `json:"error"`
	Detail string `json:"detail"`
}

type Level struct {
	Price string
	Size  float64
}

type LiveBook struct {
	mu        sync.Mutex
	Yes       map[string]float64
	No        map[string]float64
	Seq       int64
	Clock     int64
	Updates   int64
	UpdatedAt time.Time
}

func NewLiveBook() *LiveBook {
	return &LiveBook{Yes: map[string]float64{}, No: map[string]float64{}}
}

func (b *LiveBook) applySnapshot(yes, no [][]string) {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.Yes = map[string]float64{}
	b.No = map[string]float64{}
	for _, lv := range yes {
		if len(lv) == 2 {
			s, _ := strconv.ParseFloat(lv[1], 64)
			b.Yes[lv[0]] = s
		}
	}
	for _, lv := range no {
		if len(lv) == 2 {
			s, _ := strconv.ParseFloat(lv[1], 64)
			b.No[lv[0]] = s
		}
	}
}

func (b *LiveBook) applyDelta(side, price string, delta float64) {
	b.mu.Lock()
	defer b.mu.Unlock()
	m := b.Yes
	if side == "no" {
		m = b.No
	}
	cur := m[price] + delta
	if cur <= 0 {
		delete(m, price)
	} else {
		m[price] = cur
	}
}

// bestBid returns the highest price level with positive size, as float + raw.
func (b *LiveBook) bestBid(side string) (float64, string, float64) {
	b.mu.Lock()
	defer b.mu.Unlock()
	m := b.Yes
	if side == "no" {
		m = b.No
	}
	best := -1.0
	bestRaw := ""
	bestSize := 0.0
	for p, s := range m {
		if s <= 0 {
			continue
		}
		v, err := strconv.ParseFloat(p, 64)
		if err != nil {
			continue
		}
		if v > best {
			best, bestRaw, bestSize = v, p, s
		}
	}
	return best, bestRaw, bestSize
}

// BestLevels returns top-of-book for both sides. Kalshi orderbook streams are
// bids-only books, so asks are implied: yes_ask = 1 - best_no_bid.
func (b *LiveBook) BestLevels() (yesBid, noBid, yesAsk, noAsk, yesSize, noSize float64) {
	yb, _, ysz := b.bestBid("yes")
	nb, _, nsz := b.bestBid("no")
	yesBid, noBid, yesSize, noSize = yb, nb, ysz, nsz
	yesAsk = 1.0 - nb
	noAsk = 1.0 - yb
	if yesAsk < 0.0001 {
		yesAsk = 0.0001
	}
	if noAsk < 0.0001 {
		noAsk = 0.0001
	}
	return
}

func (b *LiveBook) depth(side string) (levels int, size float64) {
	b.mu.Lock()
	defer b.mu.Unlock()
	m := b.Yes
	if side == "no" {
		m = b.No
	}
	for _, s := range m {
		if s > 0 {
			levels++
			size += s
		}
	}
	return
}

type Message struct {
	Type   string          `json:"type"`
	ID     int             `json:"id"`
	SID    int             `json:"sid"`
	Seq    int64           `json:"seq"`
	Msg    json.RawMessage `json:"msg"`
	Error  int             `json:"error"`
	Detail string          `json:"detail"`
}

type SnapshotMsg struct {
	MarketTicker string     `json:"market_ticker"`
	MarketID     string     `json:"market_id"`
	Clock        int64      `json:"clock"`
	YesDollars   [][]string `json:"yes_dollars_fp"`
	NoDollars    [][]string `json:"no_dollars_fp"`
}

type DeltaMsg struct {
	MarketTicker string `json:"market_ticker"`
	Clock        int64  `json:"clock"`
	PriceDollars string `json:"price_dollars"`
	DeltaFP      string `json:"delta_fp"`
	Side         string `json:"side"`
}

// ---------- WS client ----------

type WSClient struct {
	cfg     WsConfig
	conn    *WSConn
	priv    PrivKey
	books   map[string]*LiveBook
	mu      sync.Mutex
	cmdID   int
	writemu sync.Mutex
	stats   WSStats
	// OnBook, when set, is invoked after every snapshot/delta for a market so
	// the engine can publish live books into the shared AgentSpace.
	OnBook func(ticker string, book *LiveBook)
}

type WsConfig struct {
	WSURL      string
	APIKeyID   string
	KeyPath    string
	Tickers    []string
	Channels   []string
	Interval   int
	StatsEvery time.Duration
	MinSum     float64
}

type WSStats struct {
	mu        sync.Mutex
	snapshots int64
	deltas    int64
	acks      int64
	errors    int64
	start     time.Time
}

func NewWSClient(cfg WsConfig) (*WSClient, error) {
	priv, err := LoadKey(cfg.KeyPath)
	if err != nil {
		return nil, err
	}
	return &WSClient{
		cfg:   cfg,
		priv:  priv,
		books: map[string]*LiveBook{},
		stats: WSStats{start: time.Now()},
	}, nil
}

func (c *WSClient) connect() error {
	u, err := parseURL(c.cfg.WSURL)
	if err != nil {
		return err
	}

	ts := fmt.Sprintf("%d", time.Now().UnixMilli())
	sig := signRequest(c.priv, ts, "GET", u.Path)

	h := http.Header{}
	h.Set("KALSHI-ACCESS-KEY", c.cfg.APIKeyID)
	h.Set("KALSHI-ACCESS-SIGNATURE", sig)
	h.Set("KALSHI-ACCESS-TIMESTAMP", ts)
	h.Set("Content-Type", "application/json")

	conn, err := DialWS(c.cfg.WSURL, h, 20*time.Second)
	if err != nil {
		return fmt.Errorf("handshake failed: %w", err)
	}
	c.conn = conn
	fmt.Printf("[WS] connected to %s\n", c.cfg.WSURL)
	return nil
}

func parseURL(raw string) (*url.URL, error) { return url.Parse(raw) }

func (c *WSClient) subscribe(channels []string, tickers []string, interval int) error {
	params := map[string]interface{}{
		"channels":       channels,
		"market_tickers": tickers,
	}
	if interval > 0 {
		params["update_interval_ms"] = interval
	}
	cmd := WSCommand{ID: c.nextID(), Cmd: "subscribe", Params: params}
	return c.send(cmd)
}

func (c *WSClient) nextID() int {
	c.cmdID++
	return c.cmdID
}

func (c *WSClient) send(v interface{}) error {
	c.writemu.Lock()
	defer c.writemu.Unlock()
	return c.conn.WriteJSON(v)
}

func (c *WSClient) Run(duration time.Duration) error {
	if err := c.connect(); err != nil {
		return err
	}
	defer c.conn.Close()

	if err := c.subscribe(c.cfg.Channels, c.cfg.Tickers, c.cfg.Interval); err != nil {
		return err
	}
	fmt.Printf("[WS] subscribed channels=%v markets=%d interval=%dms\n",
		c.cfg.Channels, len(c.cfg.Tickers), c.cfg.Interval)

	done := make(chan struct{})
	go func() {
		defer close(done)
		c.readLoop()
	}()

	// periodic stats / top-of-book
	ticker := time.NewTicker(c.cfg.StatsEvery)
	defer ticker.Stop()
	timeout := time.NewTimer(duration)
	defer timeout.Stop()

	for {
		select {
		case <-ticker.C:
			c.printStatus()
		case <-timeout.C:
			return nil
		case <-done:
			return fmt.Errorf("connection closed")
		}
	}
}

// RunContext is the context-cancellable variant used by the engine's book hub.
// It blocks until the connection drops (returning the error for the caller to
// retry) or ctx is cancelled (returning nil).
func (c *WSClient) RunContext(ctx context.Context) error {
	if err := c.connect(); err != nil {
		return err
	}
	defer c.conn.Close()

	if err := c.subscribe(c.cfg.Channels, c.cfg.Tickers, c.cfg.Interval); err != nil {
		return err
	}
	fmt.Printf("[WS] subscribed channels=%v markets=%d interval=%dms\n",
		c.cfg.Channels, len(c.cfg.Tickers), c.cfg.Interval)

	return c.runContextLoop(ctx)
}

// RunContextWithSubscribe is RunContext but subscribes to an explicit ticker
// list (used by WSBookHub so the buffered set drives the connection).
func (c *WSClient) RunContextWithSubscribe(ctx context.Context, channels []string, tickers []string, interval int) error {
	if err := c.connect(); err != nil {
		return err
	}
	defer c.conn.Close()

	if err := c.subscribe(channels, tickers, interval); err != nil {
		return err
	}
	fmt.Printf("[WS] subscribed channels=%v markets=%d interval=%dms\n",
		channels, len(tickers), interval)

	return c.runContextLoop(ctx)
}

func (c *WSClient) runContextLoop(ctx context.Context) error {
	done := make(chan struct{})
	go func() {
		defer close(done)
		c.readLoop()
	}()

	select {
	case <-ctx.Done():
		return nil
	case <-done:
		return fmt.Errorf("connection closed")
	}
}

// readLoop consumes WS frames until the connection fails.
func (c *WSClient) readLoop() {
	for {
		data, err := c.conn.ReadMessage()
		if err != nil {
			fmt.Fprintln(os.Stderr, "[WS] read:", err)
			return
		}
		if os.Getenv("WS_DEBUG") != "" {
			fmt.Fprintf(os.Stderr, "[WS RAW] %s\n", string(data))
		}
		var m Message
		if err := json.Unmarshal(data, &m); err != nil {
			continue
		}
		c.handle(m)
	}
}

func (c *WSClient) handle(m Message) {
	switch m.Type {
	case "orderbook_snapshot":
		var s SnapshotMsg
		if json.Unmarshal(m.Msg, &s) != nil {
			return
		}
		book := c.getBook(s.MarketTicker)
		book.applySnapshot(s.YesDollars, s.NoDollars)
		book.mu.Lock()
		book.Seq = m.Seq
		book.Clock = s.Clock
		book.mu.Unlock()
		c.stats.mu.Lock()
		c.stats.snapshots++
		c.stats.mu.Unlock()
		if c.OnBook != nil {
			c.OnBook(s.MarketTicker, book)
		}

	case "orderbook_delta":
		var d DeltaMsg
		if json.Unmarshal(m.Msg, &d) != nil {
			return
		}
		delta, err := strconv.ParseFloat(d.DeltaFP, 64)
		if err != nil {
			return
		}
		book := c.getBook(d.MarketTicker)
		book.applyDelta(d.Side, d.PriceDollars, delta)
		book.mu.Lock()
		book.Seq = m.Seq
		book.Clock = d.Clock
		book.Updates++
		book.mu.Unlock()
		c.stats.mu.Lock()
		c.stats.deltas++
		c.stats.mu.Unlock()
		if c.OnBook != nil {
			c.OnBook(d.MarketTicker, book)
		}

	case "ok", "subscribed", "unsubscribed":
		c.stats.mu.Lock()
		c.stats.acks++
		c.stats.mu.Unlock()

	case "error":
		c.stats.mu.Lock()
		c.stats.errors++
		c.stats.mu.Unlock()
		fmt.Printf("[WS] ERROR code=%d id=%d detail=%s\n", m.Error, m.ID, m.Detail)
	}
}

func (c *WSClient) getBook(ticker string) *LiveBook {
	c.mu.Lock()
	defer c.mu.Unlock()
	b, ok := c.books[ticker]
	if !ok {
		b = NewLiveBook()
		c.books[ticker] = b
	}
	return b
}

func (c *WSClient) printStatus() {
	c.stats.mu.Lock()
	s, d, a, e := c.stats.snapshots, c.stats.deltas, c.stats.acks, c.stats.errors
	elapsed := time.Since(c.stats.start)
	c.stats.mu.Unlock()

	fmt.Printf("\n--- WS %s | snaps=%d deltas=%d acks=%d errs=%d rate=%.0f msg/s ---\n",
		elapsed.Round(time.Second), s, d, a, e, float64(s+d)/elapsed.Seconds())

	// Top books by combined depth, show best bids and sum
	type row struct {
		ticker string
		yb, nb float64
		ys, ns float64
		sum    float64
		upd    int64
	}
	var rows []row
	c.mu.Lock()
	for t, b := range c.books {
		yb, _, ys := b.bestBid("yes")
		nb, _, ns := b.bestBid("no")
		if yb < 0 && nb < 0 {
			continue
		}
		b.mu.Lock()
		upd := b.Updates
		b.mu.Unlock()
		rows = append(rows, row{t, yb, nb, ys, ns, yb + nb, upd})
	}
	c.mu.Unlock()
	sort.Slice(rows, func(i, j int) bool { return rows[i].ys+rows[i].ns > rows[j].ys+rows[j].ns })
	for _, r := range rows[:min(len(rows), 12)] {
		flag := ""
		if r.sum >= c.cfg.MinSum && r.yb >= 0 && r.nb >= 0 {
			flag = " <<< NEAR-ARB"
		}
		fmt.Printf("  %-58s yb=%.3f(%.0f) nb=%.3f(%.0f) sum=%.3f upd=%d%s\n",
			r.ticker, r.yb, r.ys, r.nb, r.ns, r.sum, r.upd, flag)
	}
}

func min(a, b int) int {
	if a < b {
		return a
	}
	return b
}
