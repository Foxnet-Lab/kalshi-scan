package main

import (
	"fmt"
	"github.com/charmbracelet/lipgloss"
	"strings"
	"time"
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

// tick carries the next-to-close market for the dashboard's close timer.
type tick struct {
	ticker string
	close  time.Time
	s      EnrichedSignal
	book   BookSnapshot
}

func renderTokyoDashboard(boxWidth int, uptime string, sigsCount, booksCount int, placed, pulled, filled int, resting, cxl, filledOrders int, storeCount int, brier float64, held int, topSigs []struct {
	Ticker string
	S      EnrichedSignal
}, geminiSigs []struct {
	Ticker string
	S      EnrichedSignal
}, tail []AgentEvent, ledger Ledger, nextClose tick, curPage int) string {
	pageBanner := fmt.Sprintf("PAGE %d  ·  Ctrl+Shift+1 Dashboard · Ctrl+Shift+2 Agent Output", curPage)
	title := tokyoHeader.Render("KALSHI HIGH-FREQUENCY TRADING ENGINE")
	pageRow := lipgloss.NewStyle().Foreground(tokyoPurple).Render(pageBanner)

	rows := []string{
		title,
		pageRow,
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

	// Next close: live countdown to the soonest-closing market, its bet info
	// and its odds. This is the timestamp that matters most.
	if nextClose.ticker != "" {
		rows = append(rows, "", tokyoSubHeader.Render("── Next Close ──────────────────────────────────────────"))
		remaining := time.Until(nextClose.close)
		ts := nextClose.close.UTC().Format("15:04:05 UTC")
		remainingStyle := tokyoVal
		if remaining < 5*time.Minute {
			remainingStyle = lipgloss.NewStyle().Bold(true).Foreground(tokyoRed)
		} else if remaining < 30*time.Minute {
			remainingStyle = lipgloss.NewStyle().Bold(true).Foreground(tokyoYellow)
		} else {
			remainingStyle = lipgloss.NewStyle().Bold(true).Foreground(tokyoGreen)
		}
		rows = append(rows,
			fmt.Sprintf("  %s  %s", tokyoLabel.Render("Market:                 "), tokyoVal.Render(truncStr(nextClose.ticker, 34))),
			fmt.Sprintf("  %s  %s", tokyoLabel.Render("Closes in:              "), remainingStyle.Render(fmt.Sprintf("%s  (at %s)", durClock(remaining), ts))),
		)
		s := nextClose.s
		badge := tokyoActive.Render("ACTIVE")
		if s.Action != ActionActive {
			badge = tokyoInactive.Render(string(s.Action))
		}
		sidePrice := s.FairPriceYES
		if strings.EqualFold(s.TargetSide, "no") {
			sidePrice = s.FairPriceNO
		}
		rows = append(rows,
			fmt.Sprintf("  %s  %s", tokyoLabel.Render("Bet:                    "), tokyoVal.Render(fmt.Sprintf("%s @ %.3f", strings.ToUpper(s.TargetSide), sidePrice))),
			fmt.Sprintf("  %s  %s", tokyoLabel.Render("True Probability:       "), tokyoVal.Render(fmt.Sprintf("YES %.3f / NO %.3f  conf %.2f", s.TrueProbYES, s.TrueProbNO, s.Confidence))),
		)
		if s.VerifierLevel > 0 {
			rows = append(rows, fmt.Sprintf("  %s  %s", tokyoLabel.Render("Verifier:               "), tokyoVal.Render(fmt.Sprintf("Level %.2f / 4  conf %.2f  %s", s.VerifierLevel, s.VerifierConf, badge))))
		} else {
			rows = append(rows, fmt.Sprintf("  %s  %s", tokyoLabel.Render("Quantum Conf / Source:  "), tokyoVal.Render(fmt.Sprintf("%.2f  %s  %s", s.Confidence, truncStr(s.Source, 12), badge))))
		}
		// Odds from the live book: both legs, mid, spread, depth.
		b := nextClose.book
		yb, ya := fOr0(b.YesBid), fOr0(b.YesAsk)
		nb, na := fOr0(b.NoBid), fOr0(b.NoAsk)
		mid := (yb + ya) / 2
		if mid <= 0 {
			mid = ya
		}
		spread := 0.0
		if ya > yb {
			spread = ya - yb
		}
		rows = append(rows,
			fmt.Sprintf("  %s  %s", tokyoLabel.Render("Odds YES:               "), tokyoVal.Render(fmt.Sprintf("bid %.3f  ask %.3f", yb, ya))),
			fmt.Sprintf("  %s  %s", tokyoLabel.Render("Odds NO:                "), tokyoVal.Render(fmt.Sprintf("bid %.3f  ask %.3f", nb, na))),
			fmt.Sprintf("  %s  %s", tokyoLabel.Render("Mid / Spread / Depth:   "), tokyoVal.Render(fmt.Sprintf("mid %.3f  spread %.3f  depth %.0f", mid, spread, b.YesDepth+b.NoDepth))),
			fmt.Sprintf("  %s  %s", tokyoLabel.Render("Edge / Max price:       "), tokyoVal.Render(fmt.Sprintf("edge %.3f  max %.3f", s.MinEdge, s.MaxBuyPrice))),
		)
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

// durClock renders a duration as HH:MM:SS for the close countdown.
func durClock(d time.Duration) string {
	if d < 0 {
		d = 0
	}
	h := int(d.Hours())
	m := int(d.Minutes()) % 60
	s := int(d.Seconds()) % 60
	return fmt.Sprintf("%02d:%02d:%02d", h, m, s)
}

// agentColumnFor maps a captured tag onto its fixed display column. The
// column ORDER is canonical (see renderAgentOutputPage) so the layout never
// re-arranges when one agent goes quiet — every agent keeps its slot.
func agentColumnFor(tag string) string {
	switch tag {
	case "GEMINI", "GEMINI-RAW", "GEMINI-VERIFY", "GEMINI-TOK", "GEMINI-RESEARCH":
		return "GEMINI"
	case "EXECUTOR", "RISK", "FEES":
		return "EXECUTOR"
	case "UNDERWRITER":
		return "UNDERWRITER"
	case "SETTLE-ALARM":
		return "SETTLE-ALARM"
	case "WS-BOOKS":
		return "WS-BOOKS"
	case "SCHEMA-RELOAD":
		return "SCHEMA"
	default:
		return "OTHER"
	}
}

// fixedAgentColumnOrder is the stable left-to-right column order for the
// live-output page. Columns with no captured lines are omitted, but the
// remaining columns always render in exactly this relative order.
var fixedAgentColumnOrder = []string{"EXECUTOR", "GEMINI", "UNDERWRITER", "SETTLE-ALARM", "WS-BOOKS", "SCHEMA", "OTHER"}

// renderAgentOutputPage is TUI page 2 (Ctrl+Shift+2): one fixed column per
// agent, streaming that agent's newest captured lines, all columns shown in
// parallel side-by-side so research, execution, and underwriting are visible
// simultaneously. Newest line per agent at the top of its column; each column
// independently truncates to its own latest N that fit the pane height.
func renderAgentOutputPage(boxWidth, paneHeight int, lines []agentLine) string {
	title := tokyoHeader.Render("KALSHI ENGINE · LIVE AGENT OUTPUT")
	pageRow := lipgloss.NewStyle().Foreground(tokyoPurple).Render("PAGE 2  ·  Ctrl+Shift+1 Dashboard · Ctrl+Shift+2 Agent Output")

	// Bucket each captured line into its canonical column, newest first.
	byCol := map[string][]agentLine{}
	for i := len(lines) - 1; i >= 0; i-- {
		col := agentColumnFor(lines[i].Tag)
		byCol[col] = append(byCol[col], lines[i])
	}

	// Stable order: filter the fixed list to columns that have output, keeping
	// the canonical relative order.
	active := make([]string, 0, len(fixedAgentColumnOrder))
	for _, c := range fixedAgentColumnOrder {
		if len(byCol[c]) > 0 {
			active = append(active, c)
		}
	}
	if len(active) == 0 {
		rows := []string{title, pageRow, "", tokyoVal.Render("  No agent output captured yet. Agents log to stderr; the tee mirrors it here.")}
		return renderAgentPageBox(boxWidth, strings.Join(rows, "\n"))
	}

	// Height budget: nCols columns side by side, each limited by the pane. The
	// header + page row take ~3 rows; leave one for breathing.
	maxHeaderRows := 4
	maxColHeight := maxInt(4, paneHeight-maxHeaderRows-1)

	// Width budget: equal columns across the inner box width.
	nCols := len(active)
	sep := 1
	colW := (boxWidth - sep*(nCols-1) - 4) / nCols
	if colW < 18 {
		colW = 18
	}

	cols := make([]string, 0, nCols)
	for _, c := range active {
		cl := byCol[c]
		n := len(cl)
		if n > maxColHeight {
			n = maxColHeight
		}
		var b strings.Builder
		for i := 0; i < n; i++ {
			l := cl[i]
			line := fmt.Sprintf("%s %s", l.At.Format("15:04:05"), l.Text)
			b.WriteString(truncStr(line, colW-2))
			b.WriteString("\n")
		}
		colText := strings.TrimRight(b.String(), "\n")
		col := lipgloss.NewStyle().
			Width(colW).
			Padding(0, 1).
			Border(lipgloss.RoundedBorder()).
			BorderForeground(tokyoCyan).
			Foreground(tokyoFg).
			Render("── " + c + " ──\n" + colText)
		cols = append(cols, col)
	}

	body := lipgloss.JoinHorizontal(lipgloss.Top, cols...)
	full := title + "\n" + pageRow + "\n\n" + body
	return renderAgentPageBox(boxWidth, full)
}

// renderAgentPageBox wraps page content in the dashboard box.
func renderAgentPageBox(boxWidth int, content string) string {
	if boxWidth < 40 {
		boxWidth = 40
	}
	return tokyoBox.Width(boxWidth).Render(content)
}
