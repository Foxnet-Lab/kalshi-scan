package main

import (
	"testing"
	"time"
)

func TestAgentSpacePubSub(t *testing.T) {
	space := NewAgentSpace("/tmp/opencode/test_agentspace.json")
	evCh := space.Subscribe(10)
	defer space.Unsubscribe(evCh)

	sig := EnrichedSignal{
		Ticker:      "KXTEST-26DEC10-T100",
		Category:    "crypto",
		TrueProbYES: 0.88,
		Confidence:  0.95,
		TargetSide:  "yes",
		Action:      ActionActive,
		Rationale:   "Test thesis confirmed",
	}

	space.PublishSignal(sig)

	// Verify signal in storage
	gotSig, ok := space.GetSignal("KXTEST-26DEC10-T100")
	if !ok {
		t.Fatalf("expected signal to exist")
	}
	if gotSig.TrueProbYES != 0.88 {
		t.Fatalf("expected TrueProbYES 0.88, got %.2f", gotSig.TrueProbYES)
	}

	// Verify event delivered
	select {
	case ev := <-evCh:
		if ev.Type != EventSignalUpdated {
			t.Fatalf("expected EventSignalUpdated, got %s", ev.Type)
		}
		if ev.Ticker != "KXTEST-26DEC10-T100" {
			t.Fatalf("expected ticker KXTEST-26DEC10-T100, got %s", ev.Ticker)
		}
	case <-time.After(1 * time.Second):
		t.Fatalf("timeout waiting for agent event")
	}

	// Test PullSignal
	space.PullSignal("KXTEST-26DEC10-T100", "thesis invalidated")
	gotSig2, _ := space.GetSignal("KXTEST-26DEC10-T100")
	if gotSig2.Action != ActionPull {
		t.Fatalf("expected ActionPull, got %s", gotSig2.Action)
	}

	select {
	case ev := <-evCh:
		if ev.Type != EventSignalPull {
			t.Fatalf("expected EventSignalPull, got %s", ev.Type)
		}
	case <-time.After(1 * time.Second):
		t.Fatalf("timeout waiting for pull event")
	}
}

func TestDualAgentPlacingAndPulling(t *testing.T) {
	space := NewAgentSpace("")
	executor := NewExecutionAgent(space, nil, true) // dry-run mode

	ticker := "KXBTC1M-26DEC10H1400-T98000"

	// Mock book: YES ask = 0.70 (best no_bid = 0.30)
	yb := 0.65
	nb := 0.30
	ya := 1.0 - nb
	na := 1.0 - yb
	book := BookSnapshot{
		Ticker:   ticker,
		YesBid:   &yb,
		NoBid:    &nb,
		YesAsk:   &ya, // 0.70
		NoAsk:    &na, // 0.35
		YesDepth: 200,
		NoDepth:  100,
	}
	space.UpdateBook(book)

	// Step 1: Research Agent publishes heightened odds (TrueProb = 0.92 vs Ask = 0.70 -> Edge = +22%)
	enrichedSig := EnrichedSignal{
		Ticker:       ticker,
		Category:     "crypto",
		TrueProbYES:  0.92,
		TrueProbNO:   0.08,
		Confidence:   0.95,
		TargetSide:   "yes",
		FairPriceYES: 0.92,
		MinEdge:      0.04,
		MaxBuyPrice:  0.85,
		Action:       ActionActive,
		Rationale:    "Spot $98,450 comfortably > strike $98,000",
	}
	space.PublishSignal(enrichedSig)

	// Step 2: Executor evaluates and places bet
	executor.evaluateSingleMarket(ticker)

	orders := space.GetActiveOrdersForTicker(ticker)
	if len(orders) != 1 {
		t.Fatalf("expected 1 active order, got %d", len(orders))
	}
	order := orders[0]
	if order.Status != "RESTING" {
		t.Fatalf("expected order status RESTING, got %s", order.Status)
	}
	if order.PriceCents != 70 {
		t.Fatalf("expected price 70c, got %d", order.PriceCents)
	}

	// Step 3: Real world shifts - BTC dips below strike, Research Agent triggers emergency PULL
	space.PullSignal(ticker, "Spot collapsed below strike")

	// Step 4: Executor watchdog checks resting orders
	executor.manageRestingOrders()

	// Verify order was immediately pulled
	activeAfterPull := space.GetActiveOrdersForTicker(ticker)
	if len(activeAfterPull) != 0 {
		t.Fatalf("expected 0 active orders after pull, got %d", len(activeAfterPull))
	}

	if order.Status != "CANCELLED" {
		t.Fatalf("expected order status CANCELLED, got %s", order.Status)
	}
}

func TestEdgeCollapsePull(t *testing.T) {
	space := NewAgentSpace("")
	executor := NewExecutionAgent(space, nil, true)

	ticker := "KXWEATHER-26DEC10-NYCHIGH"

	// Initial thesis: High probability 0.85, placed order @ 0.75 (edge = +10%)
	sig := EnrichedSignal{
		Ticker:       ticker,
		Category:     "weather",
		TrueProbYES:  0.85,
		TargetSide:   "yes",
		FairPriceYES: 0.85,
		MinEdge:      0.03,
		MaxBuyPrice:  0.80,
		Action:       ActionActive,
	}
	space.PublishSignal(sig)

	order := &ManagedOrder{
		OrderID:        "ord_test_01",
		Ticker:         ticker,
		Side:           "bid",
		TargetContract: "yes",
		PriceCents:     75,
		PriceDollars:   0.75,
		Count:          5,
		Status:         "RESTING",
		EntryEdge:      0.10,
		PlacedAt:       time.Now().UTC(),
	}
	space.TrackOrder(order)

	// Weather update arrives: Cold front moved in, TrueProbYES drops to 0.72 (< 0.75 entry price)
	revisedSig := sig
	revisedSig.TrueProbYES = 0.72
	revisedSig.Rationale = "Cold front arrived earlier than expected"
	space.PublishSignal(revisedSig)

	// Executor watchdog runs
	executor.manageRestingOrders()

	if order.Status != "CANCELLED" {
		t.Fatalf("expected order status CANCELLED after edge collapsed, got %s", order.Status)
	}
}
