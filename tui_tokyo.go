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
			Border(lipgloss.RoundedBorder()).
			BorderForeground(tokyoPurple).
			Background(tokyoBg).
			Foreground(tokyoFg).
			Padding(1, 2).
			Width(98)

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

func renderTokyoDashboard(uptime string, sigsCount, booksCount int, placed, pulled, filled int, resting, cxl, filledOrders int, storeCount int, brier float64, held int, topSigs []struct {
	Ticker string
	S      EnrichedSignal
}, tail []AgentEvent) string {
	title := tokyoHeader.Render("⚡ KALSHI HIGH-FREQUENCY TRADING ENGINE [TOKYO NIGHT] ⚡")

	rows := []string{
		title,
		"",
		fmt.Sprintf("  %s  %s", tokyoLabel.Render("System Uptime:               "), tokyoVal.Render(uptime)),
		fmt.Sprintf("  %s  %s", tokyoLabel.Render("Active Signals / Books:      "), tokyoVal.Render(fmt.Sprintf("%d signals / %d books", sigsCount, booksCount))),
		fmt.Sprintf("  %s  %s", tokyoLabel.Render("Order Activity:              "), tokyoVal.Render(fmt.Sprintf("%d Placed / %d Pulled / %d Filled", placed, pulled, filled))),
		fmt.Sprintf("  %s  %s", tokyoLabel.Render("Vector Database:             "), tokyoVal.Render(fmt.Sprintf("%d Records / %.4f Brier (%d held-out)", storeCount, brier, held))),
		fmt.Sprintf("  %s  %s", tokyoLabel.Render("Resting Orders:              "), tokyoVal.Render(fmt.Sprintf("%d Resting / %d Cancelled / %d Filled", resting, cxl, filledOrders))),
	}

	if len(topSigs) > 0 {
		rows = append(rows, "", tokyoSubHeader.Render("── Top Signals (Ranked by Edge Magnitude) ────────────────────────"))
		for _, ts := range topSigs {
			s := ts.S
			badge := tokyoActive.Render("ACTIVE")
			if s.Action != ActionActive {
				badge = tokyoInactive.Render(string(s.Action))
			}
			line := fmt.Sprintf("  %-38s Prob=%.2f Conf=%.2f %s", ts.Ticker, s.TrueProbYES, s.Confidence, badge)
			rows = append(rows, line)
		}
	}

	if len(tail) > 0 {
		rows = append(rows, "", tokyoSubHeader.Render("── Real-Time Event Tail ──────────────────────────────────────────"))
		for i := len(tail) - 1; i >= 0; i-- {
			ev := tail[i]
			line := fmt.Sprintf("  %-16s %-32s [%s]", string(ev.Type), ev.Ticker, ev.Timestamp.Format("15:04:05"))
			rows = append(rows, lipgloss.NewStyle().Foreground(tokyoOrange).Render(line))
		}
	}

	content := strings.Join(rows, "\r\n")
	return tokyoBox.Render(content)
}
