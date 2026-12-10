package main

import (
	"fmt"
	"strings"

	"github.com/charmbracelet/lipgloss"
)

var (
	boxStyle = lipgloss.NewStyle().
			Border(lipgloss.RoundedBorder()).
			BorderForeground(lipgloss.Color("63")).
			Padding(1, 2).
			Width(90)

	headerStyle = lipgloss.NewStyle().
			Bold(true).
			Foreground(lipgloss.Color("86")).
			Background(lipgloss.Color("235")).
			Padding(0, 2).
			Align(lipgloss.Center)

	keyStyle = lipgloss.NewStyle().
			Bold(true).
			Foreground(lipgloss.Color("252"))

	valStyle = lipgloss.NewStyle().
			Foreground(lipgloss.Color("212"))

	subHeaderStyle = lipgloss.NewStyle().
			Bold(true).
			Foreground(lipgloss.Color("214"))

	activeBadge = lipgloss.NewStyle().
			Bold(true).
			Foreground(lipgloss.Color("16")).
			Background(lipgloss.Color("42")).
			Padding(0, 1)

	inactiveBadge = lipgloss.NewStyle().
			Bold(true).
			Foreground(lipgloss.Color("15")).
			Background(lipgloss.Color("203")).
			Padding(0, 1)
)

func renderBadassDashboard(uptime string, sigsCount, booksCount int, placed, pulled, filled int, resting, cxl, filledOrders int, storeCount int, brier float64, held int, topSigs []struct {
	Ticker string
	S      EnrichedSignal
}, tail []AgentEvent) string {
	title := headerStyle.Render("⚡ KALSHI HIGH-FREQUENCY DUAL-AGENT ENGINE ⚡")

	rows := []string{
		title,
		"",
		fmt.Sprintf("  %s  %s", keyStyle.Render("System Uptime:               "), valStyle.Render(uptime)),
		fmt.Sprintf("  %s  %s", keyStyle.Render("Active Signals / Books:      "), valStyle.Render(fmt.Sprintf("%d / %d", sigsCount, booksCount))),
		fmt.Sprintf("  %s  %s", keyStyle.Render("Order Activity (P/P/F):      "), valStyle.Render(fmt.Sprintf("%d / %d / %d", placed, pulled, filled))),
		fmt.Sprintf("  %s  %s", keyStyle.Render("Vector Database (Rec/Brier): "), valStyle.Render(fmt.Sprintf("%d / %.4f (%d held)", storeCount, brier, held))),
		fmt.Sprintf("  %s  %s", keyStyle.Render("Resting Orders (R/C/F):      "), valStyle.Render(fmt.Sprintf("%d / %d / %d", resting, cxl, filledOrders))),
	}

	if len(topSigs) > 0 {
		rows = append(rows, "", subHeaderStyle.Render("── Top Signals ─────────────────────────────────────────"))
		for _, ts := range topSigs {
			s := ts.S
			badge := activeBadge.Render("ACTIVE")
			if s.Action != ActionActive {
				badge = inactiveBadge.Render(string(s.Action))
			}
			line := fmt.Sprintf("  %-26s p=%4.2f conf=%4.2f %s", truncStr(ts.Ticker, 26), s.TrueProbYES, s.Confidence, badge)
			rows = append(rows, line)
		}
	}

	if len(tail) > 0 {
		rows = append(rows, "", subHeaderStyle.Render("── Event Tail ──────────────────────────────────────────"))
		for i := len(tail) - 1; i >= 0; i-- {
			ev := tail[i]
			line := fmt.Sprintf("  %-14s %-12s %s", string(ev.Type), truncStr(ev.Ticker, 24), ev.Timestamp.Format("15:04:05"))
			rows = append(rows, valStyle.Render(line))
		}
	}

	content := strings.Join(rows, "\r\n")
	boxed := boxStyle.Render(content)
	return "\r\n" + boxed + "\r\n"
}
