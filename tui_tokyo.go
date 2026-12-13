package main

import (
	"fmt"
	"github.com/charmbracelet/lipgloss"
	"strings"
)

var (
	tokyoBg     = lipgloss.Color("#1a1b26")
	tokyoFg     = lipgloss.Color("#c0caf5")
	tokyoCyan   = lipgloss.Color("#7dcfff")
	tokyoBlue   = lipgloss.Color("#7aa2f7")
	tokyoPurple = lipgloss.Color("#bb9af7")
	tokyoGreen  = lipgloss.Color("#9ece6a")
	tokyoOrange = lipgloss.Color("#ff9e64")
	tokyoRed    = lipgloss.Color("#f7768e")
	tokyoYellow = lipgloss.Color("#e0af68")
	tokyoDark   = lipgloss.Color("#1f2335")

	tokyoBox = lipgloss.NewStyle().
			BorderStyle(lipgloss.RoundedBorder()).
			BorderForeground(tokyoPurple).
			Background(tokyoBg).
			Foreground(tokyoFg).
			Padding(1, 2)

	tokyoHeader = lipgloss.NewStyle().
			Bold(true).
			Foreground(lipgloss.Color("16")).
			Background(tokyoCyan).
			Padding(0, 3).
			Align(lipgloss.Center)

	tokyoLabel = lipgloss.NewStyle().
			Bold(true).
			Foreground(tokyoBlue)

	tokyoVal = lipgloss.NewStyle().
			Bold(true).
			Foreground(tokyoYellow)

	tokyoSubHeader = lipgloss.NewStyle().
			Bold(true).
			Foreground(tokyoPurple)

	tokyoActive = lipgloss.NewStyle().
			Bold(true).
			Foreground(lipgloss.Color("16")).
			Background(tokyoGreen).
			Padding(0, 1)

	tokyoInactive = lipgloss.NewStyle().
			Bold(true).
			Foreground(lipgloss.Color("15")).
			Background(tokyoRed).
			Padding(0, 1)
)

func renderTokyoDashboard(boxWidth int, uptime string, sigsCount, booksCount int, placed, pulled, filled int, resting, cxl, filledOrders int, storeCount int, brier float64, held int, topSigs []struct {
	Ticker string
	S      EnrichedSignal
}, geminiSigs []struct {
	Ticker string
	S      EnrichedSignal
}, tail []AgentEvent, ledger Ledger) string {
	title := tokyoHeader.Render("KALSHI HIGH-FREQUENCY TRADING ENGINE")

	rows := []string{
		title,
		"",
		fmt.Sprintf("  %s  %s", tokyoLabel.Render("System Uptime:                 "), tokyoVal.Render(uptime)),
		fmt.Sprintf("  %s  %s", tokyoLabel.Render("Active Signals / Books:        "), tokyoVal.Render(fmt.Sprintf("%d / %d", sigsCount, booksCount))),
		fmt.Sprintf("  %s  %s", tokyoLabel.Render("Order Activity:                "), tokyoVal.Render(fmt.Sprintf("%d Placed / %d Pulled / %d Filled", placed, pulled, filled))),
		fmt.Sprintf("  %s  %s", tokyoLabel.Render("Vector Database:               "), tokyoVal.Render(fmt.Sprintf("%d Records / %.4f Brier (%d held out)", storeCount, brier, held))),
		fmt.Sprintf("  %s  %s", tokyoLabel.Render("Resting Orders:                "), tokyoVal.Render(fmt.Sprintf("%d Resting / %d Cancelled / %d Filled", resting, cxl, filledOrders))),
	}

	// Live bank ledger.
	rows = append(rows,
		"",
		tokyoSubHeader.Render("── Bank Ledger ─────────────────────────────────────────────"),
	)
	if !ledger.SessionStart.IsZero() {
		pnl := ledger.RealizedPnL
		pnlStyle := tokyoVal
		pnlTxt := fmt.Sprintf("+$%.2f", pnl)
		if pnl < 0 {
			pnlTxt = fmt.Sprintf("-$%.2f", -pnl)
			pnlStyle = lipgloss.NewStyle().Bold(true).Foreground(tokyoRed)
		} else if pnl > 0 {
			pnlStyle = lipgloss.NewStyle().Bold(true).Foreground(tokyoGreen)
		}
		rows = append(rows,
			fmt.Sprintf("  %s  %s", tokyoLabel.Render("Account Balance:      "), tokyoVal.Render(fmt.Sprintf("$%.2f", ledger.Balance))),
			fmt.Sprintf("  %s  %s", tokyoLabel.Render("Portfolio Value:      "), tokyoVal.Render(fmt.Sprintf("$%.2f", ledger.Portfolio))),
			fmt.Sprintf("  %s  %s", tokyoLabel.Render("Realized Profit/Loss: "), pnlStyle.Render(pnlTxt)),
			fmt.Sprintf("  %s  %s", tokyoLabel.Render("Open Positions:       "), tokyoVal.Render(fmt.Sprintf("%d", ledger.OpenOrders))),
			fmt.Sprintf("  %s  %s", tokyoLabel.Render("Session Since:        "), tokyoVal.Render(ledger.SessionStart.Format("15:04:05 MST"))),
		)
	} else {
		rows = append(rows, fmt.Sprintf("  %s", tokyoLabel.Render("Ledger: awaiting first balance poll")))
	}

	// Top signals — no abbreviations in labels.
	if len(topSigs) > 0 {
		rows = append(rows, "", tokyoSubHeader.Render("── Top Signals ─────────────────────────────────────────"))
		for _, ts := range topSigs {
			s := ts.S
			badge := tokyoActive.Render("ACTIVE")
			if s.Action != ActionActive {
				badge = tokyoInactive.Render(string(s.Action))
			}
			line := fmt.Sprintf("  %-26s Probability %.2f  Confidence %.2f  %s", truncStr(ts.Ticker, 26), s.TrueProbYES, s.Confidence, badge)
			rows = append(rows, line)
		}
	}

	// Gemini research panel.
	if len(geminiSigs) > 0 {
		rows = append(rows, "", tokyoSubHeader.Render("── Gemini Research ─────────────────────────────────────"))
		for _, ts := range geminiSigs {
			s := ts.S
			badge := tokyoActive.Render("ACTIVE")
			if s.Action != ActionActive {
				badge = tokyoInactive.Render(string(s.Action))
			}
			ground := ""
			if s.GroundingUsed {
				ground = "  Grounded with Search"
			}
			line := fmt.Sprintf("  %-26s Probability %.3f  Verifier Level %.2f / 4  Confidence %.2f  %s%s",
				truncStr(ts.Ticker, 26), s.TrueProbYES, s.VerifierLevel, s.VerifierConf, badge, ground)
			rows = append(rows, line)
		}
	}

	// Event tail — human-readable event types, no abbreviations.
	if len(tail) > 0 {
		rows = append(rows, "", tokyoSubHeader.Render("── Event Tail ──────────────────────────────────────────"))
		for i := len(tail) - 1; i >= 0; i-- {
			ev := tail[i]
			line := fmt.Sprintf("  %-16s %-12s %s", eventLabel(ev.Type), truncStr(ev.Ticker, 24), ev.Timestamp.Format("15:04:05"))
			rows = append(rows, lipgloss.NewStyle().Foreground(tokyoOrange).Render(line))
		}
	}

	content := strings.Join(rows, "\n")
	if boxWidth < 40 {
		boxWidth = 40
	}
	return tokyoBox.Width(boxWidth).Render(content)
}

// eventLabel maps internal event enums to plain-English labels.
func eventLabel(t EventType) string {
	switch t {
	case EventSignalUpdated:
		return "Signal Updated"
	case EventSignalPull:
		return "Signal Pulled"
	case EventBookUpdated:
		return "Book Updated"
	case EventOrderPlaced:
		return "Order Placed"
	case EventOrderPulled:
		return "Order Pulled"
	case EventOrderFilled:
		return "Order Filled"
	default:
		return string(t)
	}
}
