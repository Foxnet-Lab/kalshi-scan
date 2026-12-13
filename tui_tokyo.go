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
		equity := ledger.Balance + ledger.Portfolio
		unrealTxt := fmt.Sprintf("+$%.2f", ledger.UnrealizedPL)
		unrealStyle := lipgloss.NewStyle().Bold(true).Foreground(tokyoYellow)
		if ledger.UnrealizedPL < 0 {
			unrealTxt = fmt.Sprintf("-$%.2f", -ledger.UnrealizedPL)
			unrealStyle = lipgloss.NewStyle().Bold(true).Foreground(tokyoRed)
		}
		rows = append(rows,
			fmt.Sprintf("  %s  %s", tokyoLabel.Render("Total Equity:          "), tokyoVal.Render(fmt.Sprintf("$%.2f", equity))),
			fmt.Sprintf("  %s  %s", tokyoLabel.Render("Account Balance (cash):"), tokyoVal.Render(fmt.Sprintf("$%.2f", ledger.Balance))),
			fmt.Sprintf("  %s  %s", tokyoLabel.Render("Portfolio Mark:        "), tokyoVal.Render(fmt.Sprintf("$%.2f", ledger.Portfolio))),
			fmt.Sprintf("  %s  %s", tokyoLabel.Render("Session P/L (equity):  "), pnlStyle.Render(pnlTxt)),
			fmt.Sprintf("  %s  %s", tokyoLabel.Render("Unrealized P/L:        "), unrealStyle.Render(unrealTxt)),
		)
		if ledger.FeesPaid != 0 {
			rows = append(rows,
				fmt.Sprintf("  %s  %s", tokyoLabel.Render("Fees Paid:             "), tokyoVal.Render(fmt.Sprintf("$%.2f", ledger.FeesPaid))),
			)
		}
		rows = append(rows,
			fmt.Sprintf("  %s  %s", tokyoLabel.Render("Open Positions / Orders:"), tokyoVal.Render(fmt.Sprintf("%d / %d", ledger.OpenPositions, ledger.OpenOrders))),
			fmt.Sprintf("  %s  %s", tokyoLabel.Render("Session Since:         "), tokyoVal.Render(ledger.SessionStart.Format("15:04:05 MST"))),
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

// agentColumnFor maps a captured tag onto its fixed display row. The row
// ORDER is canonical (see renderAgentOutputPage) so the layout never
// re-arranges when one agent goes quiet — every agent keeps its slot.
func agentColumnFor(tag string) string {
	switch tag {
	case "GEMINI", "GEMINI-RAW", "GEMINI-VERIFY", "GEMINI-TOK", "GEMINI-RESEARCH", "DEEP-RESEARCH":
		return "RESEARCHER"
	case "GEMINI-OUT", "COMMUNICATOR", "SYNTHESIS":
		return "COMMUNICATOR"
	case "EMBED", "EMBEDDER", "EMBEDDING", "VECTOR", "VECTOR-INFER", "INFERENCE":
		return "EMBEDDER"
	case "UNDERWRITER":
		return "UNDERWRITER"
	case "EXECUTOR", "RISK", "FEES":
		return "EXECUTOR"
	default:
		// SETTLE-ALARM, WS-BOOKS, SCHEMA-RELOAD, OUT, ... all fold here.
		return "MISC"
	}
}

// fixedAgentRowOrder is the stable top-to-bottom order of the agent rows on
// page 2. Every row always renders (empty rows show a placeholder) so the
// layout never collapses or reorders as agents go quiet.
var fixedAgentRowOrder = []string{"UNDERWRITER", "EXECUTOR", "RESEARCHER", "COMMUNICATOR", "EMBEDDER", "MISC"}

// agentRowLabel colorizes a row label in cyan.
func agentRowLabel(label string) string {
	return lipgloss.NewStyle().Bold(true).Foreground(tokyoCyan).Render(label)
}

// renderAgentOutputPage is TUI page 2 (Ctrl+Shift+2): six agent chunks
// (UNDERWRITER / EXECUTOR / RESEARCHER / COMMUNICATOR / EMBEDDER / MISC)
// arranged in a grid that fills top-left -> bottom-right. Each chunk is a
// fixed 10-line block streaming chat-style: newest line wraps at the chunk
// edge and lands at the bottom of the block; older lines scroll off the top.
// All six chunks are always rendered in stable order; when the page is taller
// than the pane the quietest chunks (no output) collapse first, then the
// oldest-chunked ones, so the live feed stays readable.
func renderAgentOutputPage(boxWidth, paneHeight int, lines []agentLine) string {
	title := tokyoHeader.Render("KALSHI ENGINE · LIVE AGENT OUTPUT")
	pageRow := lipgloss.NewStyle().Foreground(tokyoPurple).Render("PAGE 2  ·  Ctrl+Shift+1 Dashboard · Ctrl+Shift+2 Agent Output")

	// Bucket each captured line into its canonical row, newest first.
	byRow := map[string][]agentLine{}
	for i := len(lines) - 1; i >= 0; i-- {
		row := agentColumnFor(lines[i].Tag)
		byRow[row] = append(byRow[row], lines[i])
	}

	// Inner width excludes the dashboard box's border (2) + padding (4).
	inner := boxWidth - 6
	if inner < 40 {
		inner = 40
	}

	// Grid: each 10-line chunk needs ~60 columns; prefer 1 readable column and
	// allow 2 only on very wide panes.
	const fixedBlockLines = 10
	minChunkW := 60
	cols := inner / minChunkW
	if cols < 1 {
		cols = 1
	}
	if cols > 2 {
		cols = 2
	}
	sep := 1
	chunkW := (inner - sep*(cols-1)) / cols

	// Label column: must fit "[COMMUNICATOR]" (14 chars with brackets).
	labelW := 14
	textW := chunkW - labelW - 3
	if textW < 8 {
		textW = 8
	}
	indent := strings.Repeat(" ", labelW+1)

	// Build each agent's fixed-10-line chunk (chat-style, newest at bottom).
	type chunk struct {
		agent   string
		lines   []string // exactly fixedBlockLines rows, each exactly chunkW visible cols
		hasData bool
	}
	chunks := make([]chunk, 0, len(fixedAgentRowOrder))
	for _, agent := range fixedAgentRowOrder {
		cl := byRow[agent]
		labelStyled := agentRowLabel(padCell("["+agent+"]", labelW))

		var stream []string
		for i := 0; i < len(cl); i++ {
			l := cl[i]
			src := l.At.Format("15:04:05") + " " + l.Text
			stream = append(stream, wrapRunes(src, textW)...)
		}
		if len(stream) > fixedBlockLines {
			stream = stream[len(stream)-fixedBlockLines:]
		}

		var block []string
		if len(stream) == 0 {
			block = append(block, labelStyled+" "+padCell(tokyoInactive.Render("waiting"), textW))
		} else {
			for k := 0; k < len(stream); k++ {
				if k == 0 {
					block = append(block, labelStyled+" "+padCell(stream[k], textW))
				} else {
					block = append(block, indent+" "+padCell(stream[k], textW))
				}
			}
		}
		for len(block) < fixedBlockLines {
			block = append(block, indent+" "+strings.Repeat(" ", textW))
		}
		chunks = append(chunks, chunk{agent: agent, lines: block, hasData: len(stream) > 0})
	}

	// Stitch, dropping quietest chunks first if the page is taller than the
	// pane (60 rows with all 6 chunks). The dashboard fallback also trims the
	// tail, but we do chunk-level collapsing here so the live stream survives.
	rows := []string{title, pageRow, ""}
	maxAllowed := heightOf(renderAgentPageBox(boxWidth, strings.Join(rows, "\n"))) + paneHeight
	renderAll := func(list []chunk) string {
		out := []string{title, pageRow, ""}
		for r := 0; r < len(list); r += cols {
			group := list[r : r+minInt(cols, len(list)-r)]
			for lineIdx := 0; lineIdx < fixedBlockLines; lineIdx++ {
				parts := make([]string, 0, len(group))
				for ci := range group {
					parts = append(parts, group[ci].lines[lineIdx])
				}
				out = append(out, strings.Join(parts, "│"))
			}
		}
		return renderAgentPageBox(boxWidth, strings.Join(out, "\n"))
	}

	full := renderAll(chunks)
	if paneHeight >= heightOf(full) {
		return full
	}
	// Collapse: drop empty chunks first, then oldest-in-list chunks, until the
	// live stream fits the pane.
	for len(chunks) > 1 && heightOf(renderAll(chunks)) > paneHeight {
		// Prefer dropping a chunk with no data.
		var idx = -1
		for i := len(chunks) - 1; i >= 0; i-- {
			if !chunks[i].hasData {
				idx = i
				break
			}
		}
		if idx < 0 {
			idx = len(chunks) - 1
		}
		chunks = append(chunks[:idx], chunks[idx+1:]...)
	}
	_ = maxAllowed
	return renderAll(chunks)
}

// minInt returns the smaller of a and b.
func minInt(a, b int) int {
	if a < b {
		return a
	}
	return b
}

// wrapRunes splits s into lines of at most w visible columns, preferring word
// boundaries so tokens (tickers, JSON keys, END-markers) stay intact — like a
// chat renderer. A single overlong unbroken token (e.g. a long ticker or a
// minified JSON blob) is hard-broken as a last resort.
func wrapRunes(s string, w int) []string {
	if w < 1 {
		w = 1
	}
	words := strings.Fields(s)
	if len(words) == 0 {
		// Whitespace-only: keep a single padded blank line.
		return []string{""}
	}
	var out []string
	cur := ""
	for _, word := range words {
		if cur == "" {
			cur = word
			continue
		}
		probe := cur + " " + word
		if len([]rune(probe)) <= w {
			cur = probe
			continue
		}
		out = append(out, cur)
		cur = word
	}
	if cur != "" {
		out = append(out, cur)
	}
	// Hard-break any single word still wider than w (long ticker / JSON).
	var fixed []string
	for _, line := range out {
		if len([]rune(line)) <= w {
			fixed = append(fixed, line)
			continue
		}
		r := []rune(line)
		for i := 0; i < len(r); i += w {
			end := i + w
			if end > len(r) {
				end = len(r)
			}
			fixed = append(fixed, string(r[i:end]))
		}
	}
	return fixed
}

// cycCell pads a column header to the cell width in plain runes, then wraps
// in cyan ANSI so the escape codes do not break column alignment.
func cycCell(text string, w int) string {
	return lipgloss.NewStyle().Foreground(tokyoCyan).Bold(true).Render(padCell(text, w))
}

// padCell pads a plain string to exactly w characters with spaces.
func padCell(s string, w int) string {
	r := []rune(s)
	if len(r) >= w {
		return string(r[:w])
	}
	return s + strings.Repeat(" ", w-len(r))
}

// renderAgentPageBox wraps page content in the dashboard box.
func renderAgentPageBox(boxWidth int, content string) string {
	if boxWidth < 40 {
		boxWidth = 40
	}
	return tokyoBox.Width(boxWidth).Render(content)
}
