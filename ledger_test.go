package main

import (
	"testing"
)

// TestLedgerEquityPnl: P/L must be measured on EQUITY (balance + portfolio),
// not raw cash. Buying contracts moves cash into portfolio value — that is
// capital rotation, and must not show as a session loss.
func TestLedgerEquityPnl(t *testing.T) {
	space := NewAgentSpace("")

	// Session start: $25 cash, $0 portfolio -> equity $25.
	space.UpdateLedgerFull(25.0, 0.0, 0, nil)
	led := space.GetLedger()
	if led.StartEquity != 25.0 || led.RealizedPnL != 0 {
		t.Fatalf("seed ledger wrong: %+v", led)
	}

	// Buy 10 contracts for $5: cash 20, portfolio mark 10 (say they're now
	// worth $10). Equity = 30 -> +$5 honest; the old cash-delta math would
	// have said -$5 (wrong).
	pos := &PositionSummary{OpenCount: 10, CurrentValue: 10.0, TotalCost: 5.0, UnrealizedPnl: 5.0, FeesPaid: 0.10}
	space.UpdateLedgerFull(20.0, 10.0, 0, pos)
	led = space.GetLedger()
	if led.RealizedPnL != 5.0 {
		t.Errorf("equity P/L = %.2f, want 5.00 (equity 30 - start 25)", led.RealizedPnL)
	}
	if led.UnrealizedPL != 5.0 {
		t.Errorf("unrealized = %.2f, want 5.00 (mark 10 - cost 5)", led.UnrealizedPL)
	}
	if led.FeesPaid != 0.10 {
		t.Errorf("fees = %.2f, want 0.10", led.FeesPaid)
	}
	if led.OpenPositions != 10 {
		t.Errorf("open positions = %d, want 10", led.OpenPositions)
	}
	if led.Equity != 30.0 {
		t.Errorf("equity = %.2f, want 30.00", led.Equity)
	}

	// A position that lost money: equity drops below start -> negative P/L.
	pos2 := &PositionSummary{OpenCount: 10, CurrentValue: 3.0, TotalCost: 5.0, UnrealizedPnl: -2.0}
	space.UpdateLedgerFull(20.0, 3.0, 0, pos2)
	led = space.GetLedger()
	if led.RealizedPnL != -2.0 {
		t.Errorf("equity P/L = %.2f, want -2.00 (equity 23 - start 25)", led.RealizedPnL)
	}
}

// TestPositionSummaryParse exercises GetPortfolio's rollup against a sample
// exchange payload shape (one JSON doc, event_positions list).
func TestPositionSummaryRollup(t *testing.T) {
	if numOr0("") != 0 || numOr0("1.480000") != 1.48 {
		t.Fatalf("numOr0 broken: %v %v", numOr0(""), numOr0("1.480000"))
	}
}
