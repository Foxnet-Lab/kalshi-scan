package main

import (
	"encoding/json"
	"fmt"
	"os"
	"sync"
	"time"
)

// ---------- signal & market state ----------

// SignalAction represents the current directive for a market.
type SignalAction string

const (
	ActionActive  SignalAction = "ACTIVE"  // edge detected, favorable to trade
	ActionPull    SignalAction = "PULL"    // edge collapsed or market turned toxic, cancel orders immediately
	ActionNeutral SignalAction = "NEUTRAL" // no significant edge
	ActionExpired SignalAction = "EXPIRED" // event passed or market closed
)

// EnrichedSignal holds research-derived ground truth and heightened odds.
type EnrichedSignal struct {
	Ticker        string       `json:"ticker"`
	Series        string       `json:"series"`
	Category      string       `json:"category"`      // "crypto", "weather", "deterministic", "econ"
	TrueProbYES   float64      `json:"true_prob_yes"` // 0.0 - 1.0 (enriched by live research)
	TrueProbNO    float64      `json:"true_prob_no"`  // 1.0 - TrueProbYES
	Confidence    float64      `json:"confidence"`    // 0.0 - 1.0
	TargetSide    string       `json:"target_side"`   // "yes" or "no"
	FairPriceYES  float64      `json:"fair_price_yes"`
	FairPriceNO   float64      `json:"fair_price_no"`
	MinEdge       float64      `json:"min_edge"`       // minimum required profit edge (e.g. 0.04)
	MaxBuyPrice   float64      `json:"max_buy_price"`  // maximum price to pay
	Action        SignalAction `json:"action"`         // ACTIVE, PULL, NEUTRAL
	Source        string       `json:"source"`         // "coinbase-spot", "open-meteo", "rule-solver"
	ObservedValue float64      `json:"observed_value"` // e.g. current BTC price or temperature
	StrikeValue   float64      `json:"strike_value"`   // e.g. contract strike
	Rationale     string       `json:"rationale"`
	UpdatedAt     time.Time    `json:"updated_at"`
	ExpiresAt     time.Time    `json:"expires_at"`

	// Gemini pipeline fields (source="gemini-verified"): the Decision-1
	// verifier's independent assessment of this read.
	VerifierLevel float64 `json:"verifier_level,omitempty"` // 0..4 rubric
	VerifierConf  float64 `json:"verifier_conf,omitempty"`  // calibrated P
	GroundingUsed bool    `json:"grounding_used,omitempty"` // google search grounding
}

// BookSnapshot represents the latest orderbook state known to the agents.
type BookSnapshot struct {
	Ticker    string    `json:"ticker"`
	YesBid    *float64  `json:"yes_bid"`
	NoBid     *float64  `json:"no_bid"`
	YesAsk    *float64  `json:"yes_ask"` // 1 - NoBid
	NoAsk     *float64  `json:"no_ask"`  // 1 - YesBid
	YesDepth  float64   `json:"yes_depth"`
	NoDepth   float64   `json:"no_depth"`
	UpdatedAt time.Time `json:"updated_at"`
}

// ManagedOrder tracks an active order placed by the Execution Agent.
type ManagedOrder struct {
	OrderID        string         `json:"order_id"`
	ClientOrderID  string         `json:"client_order_id"`
	Ticker         string         `json:"ticker"`
	Side           string         `json:"side"`            // "bid" or "ask"
	TargetContract string         `json:"target_contract"` // "yes" or "no"
	PriceCents     int            `json:"price_cents"`
	PriceDollars   float64        `json:"price_dollars"`
	Count          float64        `json:"count"`
	RemainingCount float64        `json:"remaining_count"`
	FillCount      float64        `json:"fill_count"`
	Status         string         `json:"status"` // "RESTING", "FILLED", "PULLING", "CANCELLED", "REJECTED"
	SignalAtEntry  EnrichedSignal `json:"signal_at_entry"`
	EntryEdge      float64        `json:"entry_edge"`
	PlacedAt       time.Time      `json:"placed_at"`
	UpdatedAt      time.Time      `json:"updated_at"`
}

// EventType categorizes internal agent communication.
type EventType string

const (
	EventSignalUpdated EventType = "SIGNAL_UPDATED"
	EventSignalPull    EventType = "SIGNAL_PULL"
	EventBookUpdated   EventType = "BOOK_UPDATED"
	EventOrderPlaced   EventType = "ORDER_PLACED"
	EventOrderPulled   EventType = "ORDER_PULLED"
	EventOrderFilled   EventType = "ORDER_FILLED"
)

// AgentEvent is pushed across channels to notify subscribed agents in real time.
type AgentEvent struct {
	Type      EventType `json:"type"`
	Ticker    string    `json:"ticker"`
	Timestamp time.Time `json:"timestamp"`
	Payload   any       `json:"payload,omitempty"`
}

// AgentAuditEntry logs every critical tactical action between agents.
type AgentAuditEntry struct {
	Timestamp time.Time `json:"timestamp"`
	Agent     string    `json:"agent"` // "researcher" or "executor"
	Action    string    `json:"action"`
	Ticker    string    `json:"ticker"`
	Details   string    `json:"details"`
}

// auditLogWindow caps the shared-space context trail. Every signal/book/order
// event appends an entry, so without a cap the log (and the autosaved
// agent_space.json) grows without bound and eventually swamps the file.
// Sliding window: keep only the most recent auditLogWindow entries.
const auditLogWindow = 200_000

// appendAuditLocked appends an entry under the caller's lock, enforcing the
// sliding window. Callers must hold s.mu. The window is maintained in O(1):
// once past the cap we reslice to the newest auditLogWindow entries (no copy),
// so a hot engine never pays O(n) per event and the visible log stays exactly
// capped at auditLogWindow.
func (s *AgentSpace) appendAuditLocked(entry AgentAuditEntry) {
	s.auditLog = append(s.auditLog, entry)
	if n := len(s.auditLog); n > auditLogWindow {
		s.auditLog = s.auditLog[n-auditLogWindow:]
	}
}

// ---------- AgentSpace (The Common Agent Space) ----------

// AgentSpace provides synchronized, thread-safe memory & IPC between agents.
// FeedObservation is a normalized live observation from an external feed.
type FeedObservation struct {
	FeedID    string    `json:"feed_id"`
	Key       string    `json:"key"`                 // e.g. "BTC", "KJFK", "CPI", "NY"
	Value     float64   `json:"value"`               // primary numeric observation
	Secondary float64   `json:"secondary,omitempty"` // secondary numeric (e.g. bid/ask, score)
	Text      string    `json:"text,omitempty"`      // human-readable payload
	Raw       string    `json:"raw,omitempty"`       // truncated raw response for audit
	Timestamp time.Time `json:"timestamp"`
}

type AgentSpace struct {
	mu           sync.RWMutex
	signals      map[string]EnrichedSignal
	books        map[string]BookSnapshot
	orders       map[string]*ManagedOrder
	observations map[string]FeedObservation
	auditLog     []AgentAuditEntry
	subscribers  []chan AgentEvent
	filePath     string
	ledger       Ledger
}

// Ledger is the live bank ledger: account balance + portfolio value, dialed to
// session start so realized P/L is honest. P/L is measured on EQUITY
// (balance + portfolio mark), not raw cash: buying a contract moves cash into
// portfolio value, which is capital rotation, not a loss. The exchange's own
// /portfolio/positions marks (current value, cost, realized, fees) feed the
// unrealized/fee rows.
type Ledger struct {
	Balance       float64   `json:"balance_dollars"`
	Portfolio     float64   `json:"portfolio_value_dollars"`
	Equity        float64   `json:"equity_dollars"` // balance + portfolio
	StartBalance  float64   `json:"session_start_balance"`
	StartEquity   float64   `json:"session_start_equity"`
	SessionStart  time.Time `json:"session_start"`
	RealizedPnL   float64   `json:"realized_pnl"` // equity delta over the session
	UnrealizedPL  float64   `json:"unrealized_pnl,omitempty"`
	FeesPaid      float64   `json:"fees_paid,omitempty"`
	OpenPositions int       `json:"open_positions,omitempty"`
	OpenOrders    int       `json:"open_orders"`
	LastUpdated   time.Time `json:"last_updated"`
}

// NewAgentSpace creates a new shared agent space.
func NewAgentSpace(stateFilePath string) *AgentSpace {
	s := &AgentSpace{
		signals:      make(map[string]EnrichedSignal),
		books:        make(map[string]BookSnapshot),
		orders:       make(map[string]*ManagedOrder),
		observations: make(map[string]FeedObservation),
		auditLog:     make([]AgentAuditEntry, 0, 500),
		subscribers:  make([]chan AgentEvent, 0, 16),
		filePath:     stateFilePath,
	}
	// Restore durable state (orders, signals, ledger, observations) so a
	// restart resumes the dashboard: resting orders are re-imported from the
	// exchange by the executor's reconcile, but the space itself is the
	// source of truth for what the engine already knows.
	if stateFilePath != "" {
		if data, err := os.ReadFile(stateFilePath); err == nil && len(data) > 0 {
			s.loadFromBytes(data)
		}
	}
	return s
}

// loadFromBytes restores persisted state into the space. Never fails hard: a
// torn/partial file just leaves the space empty (executor will re-discover).
func (s *AgentSpace) loadFromBytes(data []byte) {
	var disk struct {
		Signals      map[string]EnrichedSignal  `json:"signals"`
		Books        map[string]BookSnapshot    `json:"books"`
		Orders       map[string]*ManagedOrder   `json:"orders"`
		Observations map[string]FeedObservation `json:"observations"`
		Audit        []AgentAuditEntry          `json:"audit_log"`
		Ledger       *Ledger                    `json:"ledger"`
	}
	if err := json.Unmarshal(data, &disk); err != nil {
		return
	}
	s.mu.Lock()
	if len(disk.Signals) > 0 {
		for k, v := range disk.Signals {
			s.signals[k] = v
		}
	}
	if len(disk.Books) > 0 {
		for k, v := range disk.Books {
			s.books[k] = v
		}
	}
	for k, v := range disk.Orders {
		if v == nil {
			continue
		}
		s.orders[k] = v
	}
	if len(disk.Observations) > 0 {
		for k, v := range disk.Observations {
			s.observations[k] = v
		}
	}
	if len(disk.Audit) > 0 {
		s.auditLog = append(s.auditLog, disk.Audit...)
		if n := len(s.auditLog); n > auditLogWindow {
			drop := n - auditLogWindow
			kept := make([]AgentAuditEntry, auditLogWindow)
			copy(kept, s.auditLog[drop:])
			s.auditLog = kept
		}
	}
	if disk.Ledger != nil && !disk.Ledger.SessionStart.IsZero() {
		s.ledger = *disk.Ledger
	}
	s.mu.Unlock()
}

// SetObservation writes a normalized external feed observation into the shared space.
func (s *AgentSpace) SetObservation(obs FeedObservation) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if obs.Timestamp.IsZero() {
		obs.Timestamp = time.Now().UTC()
	}
	key := obs.FeedID + ":" + obs.Key
	s.observations[key] = obs
}

// GetObservation retrieves the latest observation for a feed/key pair.
func (s *AgentSpace) GetObservation(feedID, key string) (FeedObservation, bool) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	obs, ok := s.observations[feedID+":"+key]
	return obs, ok
}

// GetAllObservations returns every cached feed observation.
func (s *AgentSpace) GetAllObservations() []FeedObservation {
	s.mu.RLock()
	defer s.mu.RUnlock()
	out := make([]FeedObservation, 0, len(s.observations))
	for _, obs := range s.observations {
		out = append(out, obs)
	}
	return out
}

// PublishSignal is called by the Researcher Agent to post or update enriched odds.
func (s *AgentSpace) PublishSignal(sig EnrichedSignal) {
	s.mu.Lock()
	defer s.mu.Unlock()

	sig.UpdatedAt = time.Now().UTC()
	s.signals[sig.Ticker] = sig

	audit := AgentAuditEntry{
		Timestamp: sig.UpdatedAt,
		Agent:     "researcher",
		Action:    string(sig.Action),
		Ticker:    sig.Ticker,
		Details:   fmt.Sprintf("TrueProb=%.3f Conf=%.2f Target=%s EdgeReq=%.2f | %s", sig.TrueProbYES, sig.Confidence, sig.TargetSide, sig.MinEdge, sig.Rationale),
	}
	s.appendAuditLocked(audit)

	evType := EventSignalUpdated
	if sig.Action == ActionPull {
		evType = EventSignalPull
	}
	s.broadcastLocked(AgentEvent{
		Type:      evType,
		Ticker:    sig.Ticker,
		Timestamp: sig.UpdatedAt,
		Payload:   sig,
	})
}

// PullSignal issues an immediate pull directive for any resting orders on this market.
func (s *AgentSpace) PullSignal(ticker string, reason string) {
	s.mu.Lock()
	defer s.mu.Unlock()

	sig, exists := s.signals[ticker]
	if !exists {
		sig = EnrichedSignal{Ticker: ticker}
	}
	sig.Action = ActionPull
	sig.Rationale = reason
	sig.UpdatedAt = time.Now().UTC()
	s.signals[ticker] = sig

	audit := AgentAuditEntry{
		Timestamp: sig.UpdatedAt,
		Agent:     "researcher",
		Action:    "PULL_SIGNAL",
		Ticker:    ticker,
		Details:   fmt.Sprintf("Pull triggered: %s", reason),
	}
	s.appendAuditLocked(audit)

	s.broadcastLocked(AgentEvent{
		Type:      EventSignalPull,
		Ticker:    ticker,
		Timestamp: sig.UpdatedAt,
		Payload:   sig,
	})
}

// GetSignal retrieves the latest enriched signal for a ticker.
func (s *AgentSpace) GetSignal(ticker string) (EnrichedSignal, bool) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	sig, ok := s.signals[ticker]
	return sig, ok
}

// GetAllSignals returns all currently held signals.
func (s *AgentSpace) GetAllSignals() []EnrichedSignal {
	s.mu.RLock()
	defer s.mu.RUnlock()
	out := make([]EnrichedSignal, 0, len(s.signals))
	for _, sig := range s.signals {
		out = append(out, sig)
	}
	return out
}

// GetAllSignalActions returns signals filtered by action.
func (s *AgentSpace) GetAllSignalActions(a SignalAction) []EnrichedSignal {
	s.mu.RLock()
	defer s.mu.RUnlock()
	var out []EnrichedSignal
	for _, sig := range s.signals {
		if sig.Action == a {
			out = append(out, sig)
		}
	}
	return out
}

// UpdateBook is called by the Execution Agent when parsing fresh orderbook data.
func (s *AgentSpace) UpdateBook(book BookSnapshot) {
	s.mu.Lock()
	defer s.mu.Unlock()

	book.UpdatedAt = time.Now().UTC()
	s.books[book.Ticker] = book

	s.broadcastLocked(AgentEvent{
		Type:      EventBookUpdated,
		Ticker:    book.Ticker,
		Timestamp: book.UpdatedAt,
		Payload:   book,
	})
}

// BookSeries returns the distinct series of all cached books, used by the deep
// researcher to discover which markets to enrich even before signals exist.
func (s *AgentSpace) BookSeries() map[string]bool {
	s.mu.RLock()
	defer s.mu.RUnlock()
	out := make(map[string]bool, len(s.books))
	for t := range s.books {
		out[seriesOf(t)] = true
	}
	return out
}

// GetBook retrieves the current cached book snapshot for a ticker.
func (s *AgentSpace) GetBook(ticker string) (BookSnapshot, bool) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	b, ok := s.books[ticker]
	return b, ok
}

// TrackOrder records a new order submitted by the Execution Agent.
func (s *AgentSpace) TrackOrder(order *ManagedOrder) {
	s.mu.Lock()
	defer s.mu.Unlock()

	now := time.Now().UTC()
	order.PlacedAt = now
	order.UpdatedAt = now
	s.orders[order.OrderID] = order

	audit := AgentAuditEntry{
		Timestamp: now,
		Agent:     "executor",
		Action:    "ORDER_PLACED",
		Ticker:    order.Ticker,
		Details:   fmt.Sprintf("Side=%s Price=%dc Count=%.0f ID=%s Status=%s", order.Side, order.PriceCents, order.Count, order.OrderID, order.Status),
	}
	s.appendAuditLocked(audit)

	s.broadcastLocked(AgentEvent{
		Type:      EventOrderPlaced,
		Ticker:    order.Ticker,
		Timestamp: now,
		Payload:   *order,
	})
}

// UpdateOrderStatus modifies order status and notifies listeners.
func (s *AgentSpace) UpdateOrderStatus(orderID string, status string, fillCount float64) {
	s.mu.Lock()
	defer s.mu.Unlock()

	order, ok := s.orders[orderID]
	if !ok {
		return
	}
	order.Status = status
	if fillCount > 0 {
		order.FillCount = fillCount
		order.RemainingCount = order.Count - fillCount
	}
	order.UpdatedAt = time.Now().UTC()

	evType := EventOrderPlaced
	if status == "CANCELLED" {
		evType = EventOrderPulled
	} else if status == "FILLED" {
		evType = EventOrderFilled
	}

	audit := AgentAuditEntry{
		Timestamp: order.UpdatedAt,
		Agent:     "executor",
		Action:    "ORDER_STATUS_" + status,
		Ticker:    order.Ticker,
		Details:   fmt.Sprintf("ID=%s Fills=%.0f Rem=%.0f", order.OrderID, order.FillCount, order.RemainingCount),
	}
	s.appendAuditLocked(audit)

	s.broadcastLocked(AgentEvent{
		Type:      evType,
		Ticker:    order.Ticker,
		Timestamp: order.UpdatedAt,
		Payload:   *order,
	})
}

// GetActiveOrders returns all orders currently marked as resting or in-flight.
func (s *AgentSpace) GetActiveOrders() []*ManagedOrder {
	s.mu.RLock()
	defer s.mu.RUnlock()
	var out []*ManagedOrder
	for _, o := range s.orders {
		if o.Status == "RESTING" || o.Status == "PULLING" {
			out = append(out, o)
		}
	}
	return out
}

// GetAllOrders returns every tracked order (any status). Used by reconcile to
// decide which exchange orders are already known vs. need importing.
func (s *AgentSpace) GetAllOrders() []*ManagedOrder {
	s.mu.RLock()
	defer s.mu.RUnlock()
	out := make([]*ManagedOrder, 0, len(s.orders))
	for _, o := range s.orders {
		out = append(out, o)
	}
	return out
}

// GetActiveOrdersForTicker returns active orders specifically for a given ticker.
func (s *AgentSpace) GetActiveOrdersForTicker(ticker string) []*ManagedOrder {
	s.mu.RLock()
	defer s.mu.RUnlock()
	var out []*ManagedOrder
	for _, o := range s.orders {
		if o.Ticker == ticker && (o.Status == "RESTING" || o.Status == "PULLING") {
			out = append(out, o)
		}
	}
	return out
}

// GetHeldContracts returns the number of contracts actually filled (owned) on
// a ticker across all filled orders. Used by the executor's per-market
// position cap so it never over-concentrates on one thesis.
func (s *AgentSpace) GetHeldContracts(ticker string) float64 {
	s.mu.RLock()
	defer s.mu.RUnlock()
	var held float64
	for _, o := range s.orders {
		if o.Ticker != ticker || o.Status != "FILLED" {
			continue
		}
		held += o.FillCount
	}
	return held
}

// Subscribe returns an event channel delivering real-time agent updates.
func (s *AgentSpace) Subscribe(bufSize int) chan AgentEvent {
	s.mu.Lock()
	defer s.mu.Unlock()
	ch := make(chan AgentEvent, bufSize)
	s.subscribers = append(s.subscribers, ch)
	return ch
}

// Unsubscribe removes an event listener.
func (s *AgentSpace) Unsubscribe(ch chan AgentEvent) {
	s.mu.Lock()
	defer s.mu.Unlock()
	for i, sub := range s.subscribers {
		if sub == ch {
			s.subscribers = append(s.subscribers[:i], s.subscribers[i+1:]...)
			close(ch)
			break
		}
	}
}

func (s *AgentSpace) broadcastLocked(ev AgentEvent) {
	for _, ch := range s.subscribers {
		select {
		case ch <- ev:
		default:
			// Non-blocking drop if consumer is congested
		}
	}
}

// UpdateLedger writes the latest bank snapshot. The first write seeds the
// session-start baseline (equity, not just cash); subsequent writes derive
// P/L as EQUITY delta, so buying contracts (cash -> portfolio) never shows as
// a fake loss. Optional position marks refine unrealized P/L + fees.
func (s *AgentSpace) UpdateLedger(balance, portfolio float64, openOrders int) {
	s.UpdateLedgerFull(balance, portfolio, openOrders, nil)
}

// UpdateLedgerFull is UpdateLedger plus exchange-reported position accounting.
func (s *AgentSpace) UpdateLedgerFull(balance, portfolio float64, openOrders int, pos *PositionSummary) {
	s.mu.Lock()
	defer s.mu.Unlock()
	now := time.Now().UTC()
	equity := balance + portfolio
	if s.ledger.SessionStart.IsZero() {
		s.ledger = Ledger{
			Balance:      balance,
			Portfolio:    portfolio,
			Equity:       equity,
			StartBalance: balance,
			StartEquity:  equity,
			SessionStart: now,
			OpenOrders:   openOrders,
			LastUpdated:  now,
		}
		if pos != nil {
			s.ledger.UnrealizedPL = pos.UnrealizedPnl
			s.ledger.FeesPaid = pos.FeesPaid
			s.ledger.OpenPositions = pos.OpenCount
		}
		return
	}
	s.ledger.Balance = balance
	s.ledger.Portfolio = portfolio
	s.ledger.Equity = equity
	// Re-baseline ledger files written before the equity field existed: a
	// nonzero StartBalance with a zero StartEquity means the baseline predates
	// the fix, so anchor the session at today's equity instead of reporting the
	// whole account history as P/L.
	if s.ledger.StartEquity == 0 && s.ledger.StartBalance != 0 {
		s.ledger.StartBalance = balance
		s.ledger.StartEquity = equity
	}
	s.ledger.RealizedPnL = equity - s.ledger.StartEquity
	s.ledger.OpenOrders = openOrders
	s.ledger.LastUpdated = now
	if pos != nil {
		s.ledger.UnrealizedPL = pos.UnrealizedPnl
		s.ledger.FeesPaid = pos.FeesPaid
		s.ledger.OpenPositions = pos.OpenCount
	}
}

// GetLedger returns a copy of the live bank ledger.
func (s *AgentSpace) GetLedger() Ledger {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return s.ledger
}

// Snapshot serializes the current agent space state.
// Deep-copies all maps under the lock so JSON marshaling outside the lock
// cannot race with concurrent writers.
func (s *AgentSpace) Snapshot() map[string]any {
	s.mu.RLock()
	defer s.mu.RUnlock()

	signalsCopy := make(map[string]EnrichedSignal, len(s.signals))
	for k, v := range s.signals {
		signalsCopy[k] = v
	}
	booksCopy := make(map[string]BookSnapshot, len(s.books))
	for k, v := range s.books {
		booksCopy[k] = v
	}
	ordersCopy := make(map[string]*ManagedOrder, len(s.orders))
	for k, v := range s.orders {
		o := *v // shallow copy of the struct; pointer identity preserved in list
		ordersCopy[k] = &o
	}
	obsCopy := make(map[string]FeedObservation, len(s.observations))
	for k, v := range s.observations {
		obsCopy[k] = v
	}
	auditCopy := make([]AgentAuditEntry, len(s.auditLog))
	copy(auditCopy, s.auditLog)

	return map[string]any{
		"signals":      signalsCopy,
		"books":        booksCopy,
		"orders":       ordersCopy,
		"observations": obsCopy,
		"audit_log":    auditCopy,
		"ledger":       s.ledger,
		"updated":      time.Now().UTC().Format(time.RFC3339),
	}
}

// SaveToFile flushes the common agent space to disk for external visibility.
func (s *AgentSpace) SaveToFile() error {
	if s.filePath == "" {
		return nil
	}
	snap := s.Snapshot()
	data, err := json.MarshalIndent(snap, "", "  ")
	if err != nil {
		return err
	}
	return os.WriteFile(s.filePath, data, 0644)
}
