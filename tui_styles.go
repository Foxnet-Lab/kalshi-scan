package main

import (
	"fmt"
	"strings"

	"github.com/charmbracelet/lipgloss"
)

var (
	titleStyle = lipgloss.NewStyle().
			Bold(true).
			Foreground(lipgloss.Color("86")).
			Background(lipgloss.Color("235")).
			Padding(0, 1)

	borderStyle = lipgloss.NewStyle().
			Foreground(lipgloss.Color("63"))

	labelStyle = lipgloss.NewStyle().
			Bold(true).
			Foreground(lipgloss.Color("252"))

	valueStyle = lipgloss.NewStyle().
			Foreground(lipgloss.Color("212"))

	subTitleStyle = lipgloss.NewStyle().
			Bold(true).
			Foreground(lipgloss.Color("214"))

	activeSigStyle = lipgloss.NewStyle().
			Foreground(lipgloss.Color("42"))

	inactiveSigStyle = lipgloss.NewStyle().
				Foreground(lipgloss.Color("203"))
)

func renderStyledDashboard(w int, uptime string, sigsCount, booksCount int, placed, pulled, filled int, resting, cxl, filledOrders int, storeCount int, brier float64, held int, topSigs []struct {
	Ticker string
	S      EnrichedSignal
}, tail []AgentEvent) string {
	var b strings.Builder

	title := titleStyle.Render(" LIVE TRADING DASHBOARD ")
	pad := w - len(title)
	if pad < 0 {
		pad = 0
	}
	headerLine := borderStyle.Render("──") + title + borderStyle.Render(strings.Repeat("─", maxInt(2, pad-2)))
	b.WriteString("\r\n" + headerLine + "\r\n")

	row := func(label, val string) string {
		l := labelStyle.Render(fmt.Sprintf("  %-38s", label))
		v := valueStyle.Render(val)
		return l + " " + v + "\r\n"
	}

	b.WriteString(row("System Uptime", uptime))
	b.WriteString(row("Active Signals / Books", fmt.Sprintf("%d / %d", sigsCount, booksCount)))
	b.WriteString(row("Order Activity (Placed/Pulled/Filled)", fmt.Sprintf("%d / %d / %d", placed, pulled, filled)))
	b.WriteString(row("Vector Database (Records / Brier)", fmt.Sprintf("%d / %.4f (%d held)", storeCount, brier, held)))
	b.WriteString(row("Resting Orders (Rest/Cxl/Fill)", fmt.Sprintf("%d / %d / %d", resting, cxl, filledOrders)))

	if len(topSigs) > 0 {
		st := subTitleStyle.Render("── Top Signals ─────────────────────────────────────────")
		b.WriteString(st + "\r\n")
		for _, ts := range topSigs {
			s := ts.S
			stStyle := activeSigStyle
			if s.Action != ActionActive {
				stStyle = inactiveSigStyle
			}
			line := fmt.Sprintf("  %-28s p=%4.2f conf=%4.2f %s", truncStr(ts.Ticker, 28), s.TrueProbYES, s.Confidence, stStyle.Render(string(s.Action)))
			b.WriteString(line + "\r\n")
		}
	}

	if len(tail) > 0 {
		st := subTitleStyle.Render("── Event Tail ──────────────────────────────────────────")
		b.WriteString(st + "\r\n")
		for i := len(tail) - 1; i >= 0; i-- {
			ev := tail[i]
			line := fmt.Sprintf("  %-14s %-12s %s", string(ev.Type), truncStr(ev.Ticker, 24), ev.Timestamp.Format("15:04:05"))
			b.WriteString(valueStyle.Render(line) + "\r\n")
		}
	}

	return b.String()
}
