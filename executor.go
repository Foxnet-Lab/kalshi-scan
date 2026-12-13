package main

import (
	"context"
	"encoding/json"
	"fmt"
	"math"
	"net/url"
	"os"
	"strconv"
	"strings"
	"sync"
	"time"
)

// ExecutionAgent watches the orderbooks, evaluates edge against AgentSpace signals,
// and actively places / pulls bets.
type ExecutionAgent struct {
	space        *AgentSpace
	client       *Client
	dryRun       bool
	minEdge      float64
	maxOrderSize float64
	maxResting   time.Duration
	pollInterval time.Duration
	stopCh       chan struct{}
	wsHub        *WSBookHub // buffered live-book source when streaming

	// Risk controls (production safety layer).
	maxDailyLoss      float64 // stop trading for the day once potential exposure exceeds this
	dailyRiskUsed     float64 // potential loss exposure accrued today (fills)
	dayStart          time.Time
	maxRestingOrders  int // hard cap on concurrent resting orders
	killAfterLosses   int // consecutive edge-collapse pulls before locking for the day
	consecutiveLosses int
	riskLocked        bool
	riskLockReason    string
	lastBalanceCheck  time.Time
	lastBalance       *BalanceInfo
	verified          map[string]bool
	unverified        map[string]bool

	// Per-market concentration cap: never own more than this many contracts on
	// one ticker, and an operator override (posCapScale) to reweigh it live
	// once risk/cost are reassessed (e.g. account growth).
	maxContractsPerMarket float64
	posCapScale           float64
	underwriter           Underwriter // bookie agent; nil = static caps only

	throtMu sync.Mutex
	throt   map[string]time.Time
	i       int // poll counter for heartbeat
}

// NewExecutionAgent creates an orderbook parser and betting executor.
func NewExecutionAgent(space *AgentSpace, client *Client, dryRun bool) *ExecutionAgent {
	return &ExecutionAgent{
		space:            space,
		client:           client,
		dryRun:           dryRun,
		minEdge:          0.03, // 3 cents minimum profit edge
		maxOrderSize:     10.0, // default max contracts per order
		maxResting:       30 * time.Second,
		pollInterval:     1 * time.Second,
		stopCh:           make(chan struct{}),
		maxDailyLoss:     25.0,
		dayStart:         time.Now().UTC(),
		maxRestingOrders: 20,
		killAfterLosses:  10,
		// Conservative per-market concentration: default 3 contracts per
		// ticker, scale override 1.0. The underwriter (bookie), when attached,
		// can only tighten this — never widen it past the static cap.
		maxContractsPerMarket: 3,
		posCapScale:           1.0,
		verified:              make(map[string]bool),
		unverified:            make(map[string]bool),
		throt:                 make(map[string]time.Time),
	}
}

// SetUnderwriter attaches the bookie agent. The underwriter's job is to cap
// size/price/edge per bet; it can only tighten below the static cap.
func (ea *ExecutionAgent) SetUnderwriter(u Underwriter) { ea.underwriter = u }

// SetPositionCap configures the per-market concentration cap and its operator
// scale override (reweighed after risk/cost reassessment).
func (ea *ExecutionAgent) SetPositionCap(maxContracts, scale float64) {
	if maxContracts > 0 {
		ea.maxContractsPerMarket = maxContracts
	}
	if scale > 0 {
		ea.posCapScale = scale
	}
}

// effectivePosCap returns the scaled per-market contract cap.
func (ea *ExecutionAgent) effectivePosCap() float64 {
	return ea.maxContractsPerMarket * ea.posCapScale
}

// Run executes the continuous market listening and order management loop.
func (ea *ExecutionAgent) Run(ctx context.Context) {
	eventCh := ea.space.Subscribe(100)
	defer ea.space.Unsubscribe(eventCh)

	ticker := time.NewTicker(ea.pollInterval)
	defer ticker.Stop()
	reconTicker := time.NewTicker(30 * time.Second)
	defer reconTicker.Stop()

	for {
		select {
		case <-ctx.Done():
			return
		case ev := <-eventCh:
			ea.handleAgentEvent(ev)
		case <-reconTicker.C:
			ea.reconcile()
		case <-ticker.C:
			// Heartbeat: proves the executor loop is alive even when no
			// signal clears the gates. Every 15th tick (15s).
			if ea.i%15 == 0 {
				fmt.Fprintf(os.Stderr, "[EXECUTOR] heartbeat: active=%d ticker=%d\n",
					len(ea.space.GetAllSignalActions(ActionActive)), ea.i)
			}
			ea.i++
			ea.evaluateAllMarkets()
			ea.manageRestingOrders()
		}
	}
}

// reconcile syncs AgentSpace order state with exchange reality (live mode):
// resting orders missing from the exchange are marked CANCELLED, fill counts
// are updated, and new fills accrue against the daily risk budget.
func (ea *ExecutionAgent) reconcile() {
	if ea.dryRun || ea.client == nil {
		return
	}
	open, err := ea.client.GetOpenOrders("")
	if err != nil {
		fmt.Fprintf(os.Stderr, "[EXECUTOR] reconcile: open orders unavailable: %v\n", err)
		return
	}
	exchangeResting := make(map[string]OpenOrder, len(open))
	for _, o := range open {
		exchangeResting[o.OrderID] = o
	}

	// Import resting orders that exist on the exchange but are unknown to the
	// space (e.g. placed before a restart). Without this the dashboard shows
	// zero resting orders after every relaunch even though bets are live.
	known := map[string]bool{}
	for _, order := range ea.space.GetAllOrders() {
		known[order.OrderID] = true
	}
	for id, ex := range exchangeResting {
		if known[id] || strings.HasPrefix(id, "sim_") {
			continue
		}
		aea := ManagedOrder{
			OrderID:        id,
			Ticker:         ex.Ticker,
			Count:          ex.Count,
			FillCount:      ex.FillCount,
			RemainingCount: ex.Count - ex.FillCount,
			Status:         "RESTING",
			PlacedAt:       time.Now().UTC(),
			UpdatedAt:      time.Now().UTC(),
		}
		ea.space.TrackOrder(&aea)
		fmt.Fprintf(os.Stderr, "[EXECUTOR] Imported pre-existing resting order %s (%s, %.0f)\n", id, ex.Ticker, ex.Count)
	}

	for _, order := range ea.space.GetActiveOrders() {
		if strings.HasPrefix(order.OrderID, "sim_") {
			continue
		}
		ex, ok := exchangeResting[order.OrderID]
		if !ok {
			// Exchange no longer shows it resting: either filled or cancelled there.
			fills, err := ea.client.GetFills(order.Ticker)
			if err == nil {
				var filled float64
				for _, f := range fills {
					if f.OrderID == order.OrderID {
						filled += f.Count
					}
				}
				if filled >= order.Count {
					loss := order.PriceDollars * filled
					if order.TargetContract == "no" {
						loss = (1.0 - order.PriceDollars) * filled
					}
					ea.dailyRiskUsed += loss
					ea.space.UpdateOrderStatus(order.OrderID, "FILLED", filled)
					fmt.Fprintf(os.Stderr, "[EXECUTOR] Reconcile: %s FILLED %.0f (exposure used %.2f/%.2f)\n",
						order.OrderID, filled, ea.dailyRiskUsed, ea.maxDailyLoss)
				} else if filled > 0 {
					ea.space.UpdateOrderStatus(order.OrderID, "PARTIAL", filled)
					fmt.Fprintf(os.Stderr, "[EXECUTOR] Reconcile: %s partial fill %.0f/%.0f\n", order.OrderID, filled, order.Count)
				} else {
					ea.space.UpdateOrderStatus(order.OrderID, "CANCELLED", 0)
					fmt.Fprintf(os.Stderr, "[EXECUTOR] Reconcile: %s vanished from exchange -> CANCELLED\n", order.OrderID)
				}
			}
			continue
		}
		if ex.FillCount > 0 && ex.FillCount != order.FillCount {
			loss := order.PriceDollars * ex.FillCount
			if order.TargetContract == "no" {
				loss = (1.0 - order.PriceDollars) * ex.FillCount
			}
			ea.dailyRiskUsed += loss
			ea.space.UpdateOrderStatus(order.OrderID, order.Status, ex.FillCount)
			fmt.Fprintf(os.Stderr, "[EXECUTOR] Reconcile: %s fill_count now %.0f (exposure used %.2f/%.2f)\n",
				order.OrderID, ex.FillCount, ea.dailyRiskUsed, ea.maxDailyLoss)
		}
	}
}

// handleAgentEvent reacts immediately to high-priority signal changes (e.g. PULL).
func (ea *ExecutionAgent) handleAgentEvent(ev AgentEvent) {
	switch ev.Type {
	case EventSignalPull:
		fmt.Fprintf(os.Stderr, "[EXECUTOR] Received URGENT PULL signal for %s -> canceling active orders!\n", ev.Ticker)
		ea.pullOrdersForTicker(ev.Ticker, "Emergency pull requested by research agent")
	case EventSignalUpdated:
		sig, ok := ev.Payload.(EnrichedSignal)
		if ok && sig.Action == ActionActive {
			ea.evaluateSingleMarket(sig.Ticker)
		}
	}
}

// evaluateAllMarkets checks all active signals in AgentSpace against current books.
func (ea *ExecutionAgent) evaluateAllMarkets() {
	signals := ea.space.GetAllSignals()
	for _, sig := range signals {
		if sig.Action == ActionActive {
			ea.evaluateSingleMarket(sig.Ticker)
		}
	}
}

// evaluateSingleMarket parses the orderbook and places an order if positive edge exists.
// Signal priority: deterministic (conf=1.0, arithmetic certainty) > everything else.
// A deterministic signal OWNS its market: vector/kNN and other derived sources are
// ignored for that ticker while a deterministic signal is live.
func (ea *ExecutionAgent) evaluateSingleMarket(ticker string) {
	sig, ok := ea.space.GetSignal(ticker)
	if !ok || sig.Action != ActionActive {
		ea.logThrottled("[EXECUTOR] eval %s: no active signal now (ok=%v)\n", ticker, ok)
		return
	}

	// REAL-CASH GATE: only trade tickers verified to exist on the production
	// exchange. Research-only prototype targets feed the inference agent but
	// never receive orders.
	if !ea.verifiedTicker(ticker) {
		ea.logThrottled("[EXECUTOR] skip %s: ticker unverified on exchange\n", ticker)
		return
	}

	// Deterministic ownership: if an arithmetic-certain signal exists for this
	// ticker, never let a lower-priority source (vector_knn, book-mid) override it.
	// The deterministic researcher re-publishes every poll, so its signal is
	// always the freshest authoritative word on this market.
	if sig.Source != "arithmetic-rule-solver" {
		if det, ok := ea.space.GetSignal(ticker); ok && det.Source == "arithmetic-rule-solver" && det.Action == ActionActive {
			// a deterministic signal exists but a weaker source overwrote it in
			// the slot; re-publish it so the authoritative view wins.
			det.UpdatedAt = time.Now().UTC()
			ea.space.PublishSignal(det)
			return
		}
	}

	// Vector-derived signals are gated: only trade when the kNN evidence base
	// is actually labeled (settled outcomes or verified proxies). Unlabeled
	// analogue stubs must never move real money. The inference agent already
	// refuses to publish unless min labeled neighbors exist, but we re-check
	// the confidence floor here as defense in depth. Same extreme-probability
	// rule as gemini: a p=0.99 claim needs high confidence, not the 0.60 bar.
	if sig.Source == "vector_knn" {
		needConf := 0.60
		dev := math.Abs(sig.TrueProbYES - 0.5)
		if dev > 0.40 {
			needConf = 0.80
		} else if dev > 0.25 {
			needConf = 0.70
		}
		if sig.Confidence < needConf || sig.MinEdge < 0.25 {
			// under-labeled evidence base: publish-only, do not trade
			return
		}
	}

	// Don't duplicate resting orders on the same market
	if len(ea.space.GetActiveOrdersForTicker(ticker)) > 0 {
		ea.logThrottled("[EXECUTOR] skip %s: already resting\n", ticker)
		return
	}

	// Per-market concentration cap: never own more than the scaled cap on one
	// ticker. This is the fix for the NOAKAMARA stack (12x on one thesis).
	held := ea.space.GetHeldContracts(ticker)
	capn := ea.effectivePosCap()
	if held >= capn {
		ea.logThrottled("[EXECUTOR] skip %s: at position cap %.0f/%.0f held\n", ticker, held, capn)
		return
	}

	// Fetch current book for this market
	book, err := ea.fetchBook(ticker)
	if err != nil {
		ea.logThrottled("[EXECUTOR] skip %s: no book (%v)\n", ticker, err)
		return
	}
	ea.space.UpdateBook(*book)

	// Underwriter (bookie) gate: the bookie can only tighten below the static
	// cap. Its plan caps size and can veto price/edge. When no underwriter is
	// attached the plan fails open (approve, price/edge unlimited, size = cap).
	plan := UnderwriteVerdict{Approved: true, MaxContracts: capn - held, MaxPrice: 1.0, MinEdgeRequired: 0}
	if ea.underwriter != nil {
		if p, err := ea.underwriter.Underwrite(context.Background(), sig, *book); err == nil {
			plan = p
		}
	}
	if !plan.Approved {
		ea.logThrottled("[EXECUTOR] skip %s: underwriter declined (%s)\n", ticker, firstN(plan.Reason, 100))
		return
	}
	maxBuy := math.Min(math.Max(plan.MaxContracts, 1), capn-held) // never exceed cap
	maxBuy = math.Min(maxBuy, ea.maxOrderSize)

	// Evaluate BUY YES edge (net of exchange fee)
	if sig.TargetSide == "yes" && book.YesAsk != nil {
		marketAsk := *book.YesAsk
		edge := sig.TrueProbYES - marketAsk
		if edge >= ea.minEdge && marketAsk <= sig.MaxBuyPrice {
			// Taker fee on the contract we buy: round up(0.07 * P * (1-P)).
			fee := feePerContract(marketAsk)
			net := edge - fee
			if net >= ea.minEdge && net >= plan.MinEdgeRequired && marketAsk <= plan.MaxPrice {
				ea.placeOrder(ticker, "bid", "yes", marketAsk, maxBuy, sig, net)
				return
			}
			fmt.Fprintf(os.Stderr, "[EXECUTOR][FEES] %s YES edge=%.4f fee=%.4f net=%.4f uw_price=%.3f uw_edge=%.3f -> skip\n",
				ticker, edge, fee, net, plan.MaxPrice, plan.MinEdgeRequired)
		}
	}

	// Evaluate BUY NO edge
	if sig.TargetSide == "no" && book.NoAsk != nil {
		marketNoAsk := *book.NoAsk
		edge := sig.TrueProbNO - marketNoAsk
		if edge >= ea.minEdge {
			// Buying NO: sell YES at the NO-implied price (1 - no_ask)... but here the
			// ask for NO is 1 - yes_bid. placeOrder's "ask" side takes the YES price.
			yesPriceForNoBuy := 1.0 - marketNoAsk
			fee := feePerContract(marketNoAsk)
			net := edge - fee
			if net >= ea.minEdge && net >= plan.MinEdgeRequired && marketNoAsk <= plan.MaxPrice {
				ea.placeOrder(ticker, "ask", "no", yesPriceForNoBuy, maxBuy, sig, net)
				return
			}
			fmt.Fprintf(os.Stderr, "[EXECUTOR][FEES] %s NO edge=%.4f fee=%.4f net=%.4f uw_price=%.3f uw_edge=%.3f -> skip\n",
				ticker, edge, fee, net, plan.MaxPrice, plan.MinEdgeRequired)
		}
	}
}

// feePerContract is the Kalshi taker fee for one contract at price P:
// round up(0.07 * P * (1-P)) on the M=1 series (all probed live series are 1).
func feePerContract(p float64) float64 {
	if p <= 0 || p >= 1 {
		return 0
	}
	raw := 0.07 * p * (1 - p)
	// round up to whole cent (Kalshi's published table precision).
	return math.Ceil(raw*100) / 100
}

// priceToFP converts a float price to the fixed-point dollar string Kalshi V2 expects.
func priceToFP(p float64) string {
	// snap to 4 decimals; Kalshi validates against the market's price grid
	s := fmt.Sprintf("%.4f", p)
	if f, err := strconv.ParseFloat(s, 64); err == nil {
		if f < 0.0001 {
			s = "0.0001"
		}
		if f > 0.9999 {
			s = "0.9999"
		}
	}
	return s
}

// placeOrder submits a signed order to Kalshi (or simulates in dryRun).
func (ea *ExecutionAgent) placeOrder(ticker, side, contract string, priceDollars float64, count float64, sig EnrichedSignal, edge float64) {
	// --- Risk layer: enforced in dry-run too, so production behavior is exercised every day. ---

	// Day rollover resets the exposure budget.
	if now := time.Now().UTC(); now.Sub(ea.dayStart) >= 24*time.Hour {
		ea.dayStart = now
		ea.dailyRiskUsed = 0
		ea.consecutiveLosses = 0
		ea.riskLocked = false
		ea.riskLockReason = ""
	}

	if ea.riskLocked {
		fmt.Fprintf(os.Stderr, "[EXECUTOR][RISK] Trading locked: %s (order refused on %s)\n", ea.riskLockReason, ticker)
		return
	}

	// Hard cap on concurrent resting orders.
	if n := len(ea.space.GetActiveOrders()); n >= ea.maxRestingOrders {
		fmt.Fprintf(os.Stderr, "[EXECUTOR][RISK] %d resting orders >= cap %d (order refused on %s)\n", n, ea.maxRestingOrders, ticker)
		return
	}

	// Daily loss budget: potential worst-case loss of this order must fit.
	potentialLoss := priceDollars * count // buying YES at p: lose p per contract
	if contract == "no" {
		potentialLoss = (1.0 - priceDollars) * count // buying NO: lose 1-p per contract
	}
	if ea.dailyRiskUsed+potentialLoss > ea.maxDailyLoss {
		fmt.Fprintf(os.Stderr, "[EXECUTOR][RISK] Exposure %.2f + %.2f would exceed daily cap %.2f (order refused on %s)\n",
			ea.dailyRiskUsed, potentialLoss, ea.maxDailyLoss, ticker)
		return
	}

	// Live-mode balance sanity: never order more notional than the account holds.
	if !ea.dryRun && ea.client != nil {
		if bal, ok := ea.currentBalance(); ok && potentialLoss > bal.BalanceDollars*0.5 {
			fmt.Fprintf(os.Stderr, "[EXECUTOR][RISK] Order exposure %.2f exceeds half of balance %.2f (refused on %s)\n",
				potentialLoss, bal.BalanceDollars, ticker)
			return
		}
	}

	clientOrderID := fmt.Sprintf("hh_%d", time.Now().UnixNano()%1000000)
	priceFP := priceToFP(priceDollars)

	fmt.Fprintf(os.Stderr, "[EXECUTOR] Edge found on %s: Target=%s Price=$%.4f Edge=+%.1f%% (TrueProbYES=%.3f conf=%.2f) -> PLACING %s %.0f contracts\n",
		ticker, contract, priceDollars, edge*100.0, sig.TrueProbYES, sig.Confidence, strings.ToUpper(side), count)

	orderID := "sim_" + clientOrderID
	status := "RESTING"
	fillCount := 0.0

	if !ea.dryRun && ea.client != nil {
		req := OrderRequest{
			Ticker:        ticker,
			Side:          side,
			Count:         fmt.Sprintf("%.2f", count),
			Price:         priceFP,
			TimeInForce:   "good_till_canceled",
			ClientOrderID: clientOrderID,
		}
		res, err := ea.client.PlaceOrder(req)
		if err != nil {
			fmt.Fprintf(os.Stderr, "[EXECUTOR] Order REJECTED on %s: %v\n", ticker, err)
			return
		}
		orderID = res.OrderID
		fillCount = res.FillCount
		if res.FillCount >= count {
			status = "FILLED"
		}
		fmt.Fprintf(os.Stderr, "[EXECUTOR] LIVE ORDER SUCCESS: ID=%s Fills=%.0f Status=%s\n", orderID, res.FillCount, status)
	} else {
		fmt.Fprintf(os.Stderr, "[EXECUTOR] [DRY-RUN SIMULATED ORDER] Placed %s on %s at %s\n", side, ticker, priceFP)
	}

	// Filled exposure accrues against the daily loss budget immediately.
	if fillCount > 0 {
		filledLoss := priceDollars * fillCount
		if contract == "no" {
			filledLoss = (1.0 - priceDollars) * fillCount
		}
		ea.dailyRiskUsed += filledLoss
	}

	managed := &ManagedOrder{
		OrderID:        orderID,
		ClientOrderID:  clientOrderID,
		Ticker:         ticker,
		Side:           side,
		TargetContract: contract,
		PriceCents:     int(math.Round(priceDollars * 100)),
		PriceDollars:   priceDollars,
		Count:          count,
		RemainingCount: count,
		FillCount:      fillCount,
		Status:         status,
		SignalAtEntry:  sig,
		EntryEdge:      edge,
	}
	ea.space.TrackOrder(managed)
	_ = ea.space.SaveToFile()
}

// logThrottled writes a diagnostic line to stderr at most once per 5s per
// ticker, so live skip-reasons are visible without flooding the log.
func (ea *ExecutionAgent) logThrottled(format string, args ...any) {
	ea.throtMu.Lock()
	key := fmt.Sprintf(format, args...)
	if t, ok := ea.throt[key]; ok && time.Since(t) < 5*time.Second {
		ea.throtMu.Unlock()
		return
	}
	ea.throt[key] = time.Now()
	ea.throtMu.Unlock()
	fmt.Fprintf(os.Stderr, format, args...)
}

// verifiedTicker returns true if the ticker was confirmed to exist on the
// production exchange. Results are cached; misses are re-checked at most once
// per run so a temporarily rate-limited lookup does not permanently blacklist.
func (ea *ExecutionAgent) verifiedTicker(ticker string) bool {
	if ea.verified[ticker] {
		return true
	}
	if ea.unverified[ticker] {
		return false
	}
	if ea.client == nil {
		// Dry-run without a client: keep the prototype flowing.
		ea.verified[ticker] = true
		return true
	}
	exists, err := ea.client.MarketExists(ticker)
	if err != nil {
		fmt.Fprintf(os.Stderr, "[EXECUTOR][RISK] ticker verification unavailable for %s: %v (refusing to trade)\n", ticker, err)
		return false
	}
	if exists {
		ea.verified[ticker] = true
		return true
	}
	ea.unverified[ticker] = true
	fmt.Fprintf(os.Stderr, "[EXECUTOR][RISK] %s not found on production exchange: research-only, no orders\n", ticker)
	return false
}

// currentBalance returns the cached account balance, refreshing at most every 30s.
func (ea *ExecutionAgent) currentBalance() (*BalanceInfo, bool) {
	if time.Since(ea.lastBalanceCheck) < 30*time.Second && ea.lastBalance != nil {
		return ea.lastBalance, true
	}
	bal, err := ea.client.GetBalance()
	if err != nil {
		return nil, false
	}
	ea.lastBalanceCheck = time.Now()
	ea.lastBalance = bal
	return bal, true
}

// manageRestingOrders actively audits in-flight bets and pulls them if the thesis fails.
func (ea *ExecutionAgent) manageRestingOrders() {
	active := ea.space.GetActiveOrders()
	now := time.Now().UTC()

	for _, order := range active {
		sig, hasSig := ea.space.GetSignal(order.Ticker)

		// Condition 0: stale signal sweep. If research no longer has a live,
		// tradeable view of this market (expired, neutral, or vanished), the
		// thesis is gone: pull immediately.
		if !hasSig || (sig.Action != ActionActive && sig.Action != ActionPull) {
			ea.cancelAndPull(order, "Signal stale/expired: no live tradeable thesis")
			continue
		}

		// Condition 1: Research Agent explicitly marked PULL
		if hasSig && sig.Action == ActionPull {
			ea.cancelAndPull(order, "Signal marked PULL by research agent")
			continue
		}

		// Condition 2: Edge has evaporated due to fresh research odds
		if hasSig {
			currentEdge := 0.0
			if order.TargetContract == "yes" {
				currentEdge = sig.TrueProbYES - order.PriceDollars
			} else {
				currentEdge = sig.TrueProbNO - (1.0 - order.PriceDollars)
			}
			if currentEdge <= 0.005 {
				ea.cancelAndPull(order, fmt.Sprintf("Edge collapsed from +%.1f%% down to %+.1f%%", order.EntryEdge*100, currentEdge*100))
				ea.consecutiveLosses++
				if ea.killAfterLosses > 0 && ea.consecutiveLosses >= ea.killAfterLosses {
					ea.riskLocked = true
					ea.riskLockReason = fmt.Sprintf("kill switch: %d consecutive edge-collapse pulls", ea.consecutiveLosses)
					fmt.Fprintf(os.Stderr, "[EXECUTOR][RISK] %s\n", ea.riskLockReason)
				}
				continue
			}
			// Healthy edge: reset the consecutive-loss streak.
			ea.consecutiveLosses = 0
		}

		// Condition 3: Resting time expired without fill
		if now.Sub(order.PlacedAt) > ea.maxResting {
			ea.cancelAndPull(order, fmt.Sprintf("Order rested > %v without filling", ea.maxResting))
			continue
		}
	}
}

func (ea *ExecutionAgent) pullOrdersForTicker(ticker, reason string) {
	orders := ea.space.GetActiveOrdersForTicker(ticker)
	for _, o := range orders {
		ea.cancelAndPull(o, reason)
	}
}

// cancelAndPull pulls the resting order off the books immediately.
func (ea *ExecutionAgent) cancelAndPull(order *ManagedOrder, reason string) {
	fmt.Fprintf(os.Stderr, "[EXECUTOR] PULLING ORDER %s on %s: %s\n", order.OrderID, order.Ticker, reason)
	order.Status = "PULLING"

	if !ea.dryRun && ea.client != nil && !strings.HasPrefix(order.OrderID, "sim_") {
		err := ea.client.CancelOrder(order.OrderID, order.Ticker)
		if err != nil {
			fmt.Fprintf(os.Stderr, "[EXECUTOR] Cancel API error for %s: %v\n", order.OrderID, err)
		}
	}

	ea.space.UpdateOrderStatus(order.OrderID, "CANCELLED", 0)
	_ = ea.space.SaveToFile()
}

// fetchBook parses the REAL Kalshi orderbook response: bids-only book in
// orderbook_fp {yes_dollars, no_dollars}, each level = [price_dollars, count_fp].
// Asks are implied: yes_ask = 1 - best_no_bid, no_ask = 1 - best_yes_bid.
// Production rule: there is no synthetic book. No cached book and no client
// means no trade — never a fabricated quote.
func (ea *ExecutionAgent) fetchBook(ticker string) (*BookSnapshot, error) {
	// Buffered WS book always wins: it is the freshest live view with zero
	// REST latency, and survives reconnects inside the hub.
	if ea.wsHub != nil {
		if b, ok := ea.wsHub.GetBook(ticker); ok && b.YesAsk != nil && *b.YesAsk > 0 {
			return b, nil
		}
	}

	// Cached book from AgentSpace (shared agents view).
	if b, ok := ea.space.GetBook(ticker); ok {
		return &b, nil
	}

	if ea.client == nil {
		return nil, fmt.Errorf("no client available for live book fetch")
	}

	body, err := ea.client.authedGet(fmt.Sprintf("/markets/%s/orderbook", ticker), url.Values{})
	if err != nil {
		return nil, err
	}

	var ob struct {
		OrderbookFP struct {
			YesDollars [][]string `json:"yes_dollars"`
			NoDollars  [][]string `json:"no_dollars"`
		} `json:"orderbook_fp"`
	}
	if err := json.Unmarshal(body, &ob); err != nil {
		return nil, err
	}

	// NOTE: yes_dollars = YES bids (ascending), no_dollars = NO bids.
	// Best bid = LAST element (highest price).
	var bestYesBid, bestNoBid *float64
	var yesDepth, noDepth float64

	if len(ob.OrderbookFP.YesDollars) > 0 {
		last := ob.OrderbookFP.YesDollars[len(ob.OrderbookFP.YesDollars)-1]
		if len(last) == 2 {
			if p, err := strconv.ParseFloat(last[0], 64); err == nil {
				bestYesBid = &p
			}
		}
		for _, lv := range ob.OrderbookFP.YesDollars {
			if len(lv) == 2 {
				if c, err := strconv.ParseFloat(lv[1], 64); err == nil {
					yesDepth += c
				}
			}
		}
	}
	if len(ob.OrderbookFP.NoDollars) > 0 {
		last := ob.OrderbookFP.NoDollars[len(ob.OrderbookFP.NoDollars)-1]
		if len(last) == 2 {
			if p, err := strconv.ParseFloat(last[0], 64); err == nil {
				bestNoBid = &p
			}
		}
		for _, lv := range ob.OrderbookFP.NoDollars {
			if len(lv) == 2 {
				if c, err := strconv.ParseFloat(lv[1], 64); err == nil {
					noDepth += c
				}
			}
		}
	}

	var yesAsk, noAsk *float64
	if bestNoBid != nil {
		ya := 1.0 - *bestNoBid
		yesAsk = &ya
	}
	if bestYesBid != nil {
		na := 1.0 - *bestYesBid
		noAsk = &na
	}

	return &BookSnapshot{
		Ticker:    ticker,
		YesBid:    bestYesBid,
		NoBid:     bestNoBid,
		YesAsk:    yesAsk,
		NoAsk:     noAsk,
		YesDepth:  yesDepth,
		NoDepth:   noDepth,
		UpdatedAt: time.Now().UTC(),
	}, nil
}
