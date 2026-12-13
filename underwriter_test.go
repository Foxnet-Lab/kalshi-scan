package main

import (
	"context"
	"testing"
)

// bookDW builds a standard dry-run book: YES ask 0.70 / NO ask 0.35.
func bookSurface(ticker string) BookSnapshot {
	yb, nb := 0.65, 0.30
	ya := 1.0 - nb
	na := 1.0 - yb
	return BookSnapshot{
		Ticker: ticker, YesBid: &yb, NoBid: &nb,
		YesAsk: &ya, NoAsk: &na, YesDepth: 200, NoDepth: 100,
	}
}

func sigActive(ticker string) EnrichedSignal {
	return EnrichedSignal{
		Ticker: ticker, Category: "crypto",
		TrueProbYES: 0.92, TrueProbNO: 0.08, Confidence: 0.95,
		TargetSide: "yes", FairPriceYES: 0.92, MinEdge: 0.04,
		MaxBuyPrice: 0.85, Action: ActionActive, Rationale: "spot well above strike",
	}
}

// TestPositionCapStopsConcentration: once held contracts reach the cap, the
// executor must refuse further entry even when edge remains.
func TestPositionCapStopsConcentration(t *testing.T) {
	space := NewAgentSpace("")
	executor := NewExecutionAgent(space, nil, true)
	executor.SetPositionCap(3, 1.0) // max 3 per ticker
	ticker := "KXCAP-1"
	space.UpdateBook(bookSurface(ticker))

	// Simulate 3 previously-filled contracts (the NOAKAMARA-style stack stop).
	space.TrackOrder(&ManagedOrder{
		OrderID: "a", Ticker: ticker, Status: "FILLED", FillCount: 2, Count: 2,
		SignalAtEntry: sigActive(ticker),
	})
	space.TrackOrder(&ManagedOrder{
		OrderID: "b", Ticker: ticker, Status: "FILLED", FillCount: 1, Count: 1,
		SignalAtEntry: sigActive(ticker),
	})
	if got := space.GetHeldContracts(ticker); got != 3 {
		t.Fatalf("held: got %v want 3", got)
	}
	space.PublishSignal(sigActive(ticker))
	executor.evaluateSingleMarket(ticker)
	if n := len(space.GetActiveOrdersForTicker(ticker)); n != 0 {
		t.Fatalf("expected 0 new orders at cap, got %d", n)
	}

	// Scale override: 1.5x reweight raises cap to 4.5 -> floor 4; still blocked
	// at 3 held? 4-3=1 allowed. Verify the override actually admits a trade.
	executor.SetPositionCap(3, 1.5) // effective 4.5
	executor.evaluateSingleMarket(ticker)
	if n := len(space.GetActiveOrdersForTicker(ticker)); n != 1 {
		t.Fatalf("expected override to allow 1 more (cap 4.5, held 3), got %d", n)
	}
}

// TestUnderwriterVeto: a bookie that declines must stop the trade entirely.
func TestUnderwriterVeto(t *testing.T) {
	space := NewAgentSpace("")
	executor := NewExecutionAgent(space, nil, true)
	executor.underwriter = &uwStub{fn: func(sig EnrichedSignal, b BookSnapshot) (UnderwriteVerdict, error) {
		return UnderwriteVerdict{Approved: false, MaxPrice: 1.0, MinEdgeRequired: 0, Reason: "bookie decline"}, nil
	}}
	ticker := "KXVETO-1"
	space.UpdateBook(bookSurface(ticker))
	space.PublishSignal(sigActive(ticker))
	executor.evaluateSingleMarket(ticker)
	if n := len(space.GetActiveOrdersForTicker(ticker)); n != 0 {
		t.Fatalf("underwriter veto must block order, got %d", n)
	}
}

// TestUnderwriterCapsSize: the bookie may reduce size below the static cap.
type uwStub struct {
	fn func(EnrichedSignal, BookSnapshot) (UnderwriteVerdict, error)
}

func (s *uwStub) Underwrite(ctx context.Context, sig EnrichedSignal, book BookSnapshot) (UnderwriteVerdict, error) {
	return s.fn(sig, book)
}

func TestUnderwriterCapsSize(t *testing.T) {
	space := NewAgentSpace("")
	executor := NewExecutionAgent(space, nil, true)
	executor.SetPositionCap(10, 1.0)
	executor.underwriter = &uwStub{fn: func(sig EnrichedSignal, b BookSnapshot) (UnderwriteVerdict, error) {
		return UnderwriteVerdict{Approved: true, MaxContracts: 2, MaxPrice: 1.0, MinEdgeRequired: 0, Reason: "small"}, nil
	}}
	ticker := "KXSIZE-1"
	space.UpdateBook(bookSurface(ticker))
	space.PublishSignal(sigActive(ticker))
	executor.evaluateSingleMarket(ticker)
	orders := space.GetActiveOrdersForTicker(ticker)
	if len(orders) != 1 {
		t.Fatalf("expected 1 order, got %d", len(orders))
	}
	if orders[0].Count != 2 {
		t.Fatalf("expected underwriter to cap size at 2, got %.0f", orders[0].Count)
	}
}
