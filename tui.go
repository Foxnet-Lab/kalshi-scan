package main

import (
	"fmt"
	"os"
	"os/signal"
	"sort"
	"strings"
	"sync"
	"syscall"
	"time"

	"golang.org/x/term"
)

// TUI: an OPTIONAL, non-intrusive live dashboard.
//
// Design contract: the TUI never owns stdout. All normal command output
// (researcher, executor, feed logs) keeps printing exactly as before. The
// dashboard renders BELOW the log stream, pinned to the bottom of the
// terminal, redrawing in place. If the terminal is not a TTY, or the user
// passes --tui=false, nothing changes: zero behavioral difference.
//
// Implementation notes:
//   - Renders from an AgentSpace snapshot + a rolling event tail, both read
//     through the same locks as everything else, so it cannot corrupt state.
//   - Raw mode is required so the erase-cursor sequence is not garbled by
//     the terminal driver's ONLCR translation; every \n we emit is paired
//     with \r\n manually.
//   - The pad-then-draw approach assumes no interleaved writes DURING a
//     render; interleaved log lines between renders are fine (next render
//     erases the stale block and re-pins).

type TUI struct {
	store    VectorStore
	space    *AgentSpace
	events   chan AgentEvent
	mu       sync.Mutex
	tail     []AgentEvent // rolling event tail (latest last)
	maxTail  int
	start    time.Time
	done     chan struct{}
	enabled  bool
	fd       int
	oldState *term.State
	// paging: current page + a redraw kick so keypresses repaint immediately.
	page     int
	redraw   chan struct{}
	keysDone chan struct{}
	// resize tracking: last drawn geometry + a full-clear flag when the pane
	// changed, so a resize never leaves wrapped residue that eats the border.
	// lastResize marks the most recent SIGWINCH so render() can hold the last
	// good frame while tmux reports intermediate/false sizes mid-drag.
	lastW, lastH int
	clearNext    bool
	lastResize   time.Time
	// counters
	placed, pulled, filled int
	renders                int
	lastLines              int
	lastFrame              string
	cachedBrier            float64
	cachedHeld             int
	lastBrierUpdate        time.Time
}

// Shift+1..9 / Ctrl+Shift+1..9 select TUI pages: 0 = dashboard (default),
// 1 = live agent output, 2+ = reserved. The key reader maps the modified-key
// byte sequences terminals send ("ES!C [ <digit>;5u" for Ctrl+Shift+digit,
// with plain digit and shifted-digit fallbacks) onto the page number.

// keyToPage maps a parsed key token to a page. token is the raw byte or the
// decimal-code modifier pair from a CSI-u sequence. Returns -1 when the key
// is not a page key.
func keyToPage(ascii, modifier int, csi bool) int {
	// CSI-u: ESC [ <ascii> ; <mod> u — mod 5 = Ctrl+Shift, mod 6 = Ctrl+Alt,
	// mod 4 = Ctrl. Any control-modified digit maps to a page.
	if csi && modifier >= 0 && (modifier == 4 || modifier == 5 || modifier == 6 || modifier == 7) {
		return asciiPage(ascii)
	}
	// Plain digit or Shift+digit (the 0x21..0x29 punctuation row).
	if !csi {
		if p := asciiPage(ascii); p >= 0 {
			return p
		}
		switch ascii {
		case '!', '@', '#', '$', '%', '^', '&', '*', '(':
			return mapShiftedDigit(ascii)
		}
	}
	return -1
}

func asciiPage(ascii int) int {
	if ascii >= '1' && ascii <= '9' {
		return ascii - '0'
	}
	if ascii == '0' {
		return 0
	}
	return -1
}

func mapShiftedDigit(ascii int) int {
	switch ascii {
	case '!':
		return 1
	case '@':
		return 2
	case '#':
		return 3
	case '$':
		return 4
	case '%':
		return 5
	case '^':
		return 6
	case '&':
		return 7
	case '*':
		return 8
	case '(':
		return 9
	}
	return -1
}

func NewTUI(space *AgentSpace, store VectorStore, enabled bool) *TUI {
	t := &TUI{
		space:    space,
		store:    store,
		events:   space.Subscribe(200),
		maxTail:  6,
		start:    time.Now().UTC(),
		done:     make(chan struct{}),
		enabled:  enabled,
		fd:       int(os.Stdout.Fd()),
		page:     1, // page 1 = dashboard (default), 2 = live agent output
		redraw:   make(chan struct{}, 1),
		keysDone: make(chan struct{}),
	}
	// Resume order-activity counters from restored state so a restart does not
	// zero the dashboard totals (placed/filled/pulled reflect real history).
	for _, o := range space.GetAllOrders() {
		switch o.Status {
		case "RESTING", "PULLING", "FILLED", "PARTIAL":
			t.placed++
		case "CANCELLED":
			t.pulled++
		}
		if o.Status == "FILLED" || o.Status == "PARTIAL" {
			t.filled++
		}
	}
	if enabled {
		// tmux presents a real TTY; do not require MakeRaw to enable the dashboard.
		// Remote tmux sessions often report terminal=false but still accept frames.
		t.enabled = true
	}
	return t
}

// Pump consumes events into the tail. Call from a goroutine.
func (t *TUI) Pump() {
	for {
		select {
		case <-t.done:
			return
		case ev, ok := <-t.events:
			if !ok {
				return
			}
			t.mu.Lock()
			t.tail = append(t.tail, ev)
			if len(t.tail) > t.maxTail {
				t.tail = t.tail[len(t.tail)-t.maxTail:]
			}
			switch ev.Type {
			case EventOrderPlaced:
				t.placed++
			case EventOrderPulled:
				t.pulled++
			case EventOrderFilled:
				t.filled++
			}
			t.mu.Unlock()
		}
	}
}

// RenderLoop clears the screen and redraws the dashboard immediately, then
// every interval. Also starts the terminal key reader for page switching.
func (t *TUI) RenderLoop(interval time.Duration) {
	// Enter the alternate screen so the dashboard owns a clean buffer and the
	// main scrollback is untouched. The 2J clear happens ONCE here; every
	// subsequent tick overwrites in place instead of blanking (that blank is
	// the visible "teardown").
	fmt.Fprint(os.Stdout, "\033[?1049h\033[?25l\033[2J\033[H")
	t.render()

	go t.readKeys()

	// Redraw when the terminal resizes (pane drag / split / zoom), but never
	// at the instant SIGWINCH lands: tmux reports intermediate/false sizes
	// while a drag is in flight, so coalesce signals and query the size only
	// once the flurry has been quiet for ~200ms — then repaint once, on the
	// settled geometry. (The heartbeat tick still renders meanwhile, but
	// render() holds the last good frame while signals are live.)
	resizeCh := make(chan os.Signal, 1)
	signal.Notify(resizeCh, syscall.SIGWINCH)
	defer signal.Stop(resizeCh)

	var settle *time.Timer
	tk := time.NewTicker(interval)
	defer tk.Stop()
	for {
		select {
		case <-t.done:
			t.finalize()
			return
		case <-tk.C:
			t.render()
		case <-t.redraw:
			t.render()
		case <-resizeCh:
			t.mu.Lock()
			t.lastResize = time.Now()
			t.mu.Unlock()
			if settle == nil {
				settle = time.AfterFunc(200*time.Millisecond, func() { t.redrawNow() })
			} else {
				settle.Reset(200 * time.Millisecond)
			}
		}
	}
}

// redrawNow marks the next paint as a full clear (wipes any pre-resize residue
// that wrapped into the border) and forces an immediate repaint.
func (t *TUI) redrawNow() {
	t.mu.Lock()
	t.clearNext = true
	t.mu.Unlock()
	select {
	case t.redraw <- struct{}{}:
	default:
	}
}

// readKeys reads terminal key escapes in raw mode and switches pages. Runs in
// a goroutine; safe to call even when paging is unavailable (non-tty stdin).
func (t *TUI) readKeys() {
	fd := int(os.Stdin.Fd())
	if !term.IsTerminal(fd) {
		close(t.keysDone)
		return
	}
	oldState, err := term.MakeRaw(fd)
	if err != nil {
		close(t.keysDone)
		return
	}
	defer func() {
		_ = term.Restore(fd, oldState)
		close(t.keysDone)
	}()

	buf := make([]byte, 1)
	for {
		n, _ := os.Stdin.Read(buf)
		if n != 1 {
			return
		}
		// Parse escape sequences (CSI-u modified keys). Example byte stream
		// for Ctrl+Shift+1 is typically ESC [ 4 9 ; 5 u (or ESC [ 1 ; 5 u on
		// some terminals for the digit row). We assemble the params and hand
		// them to keyToPage.
		if buf[0] == 0x1b {
			p := t.parseCSI()
			if p >= 0 {
				t.setPage(p)
			}
			continue
		}
		if p := keyToPage(int(buf[0]), -1, false); p >= 0 {
			t.setPage(p)
		}
	}
}

// parseCSI consumes one CSI sequence from stdin after an ESC, returning a
// page number or -1. Handles "ESC [ <num> ; <mod> u" and the Common
// "ESC [ <num> ; <mod> ~" fallback, plus bare digits.
func (t *TUI) parseCSI() int {
	lb := make([]byte, 16)
	n, _ := os.Stdin.Read(lb) // typically '[' plus params; loop below is safer
	if n < 1 || lb[0] != '[' {
		return -1
	}
	// Accumulate until a terminating byte (u / ~ / letter).
	rest := lb[1:n]
	i := 0
	for {
		// Ensure at least one more byte available.
		if i >= len(rest) {
			b := make([]byte, 1)
			if _, err := os.Stdin.Read(b); err != nil {
				return -1
			}
			rest = append(rest, b[0])
		}
		c := rest[i]
		if c == 'u' || c == '~' {
			return csiPageNum(rest[:i])
		}
		if c >= 'A' && c <= 'Z' || c == 'P' || c == 'S' {
			return -1
		}
		i++
	}
}

// csiPageNum parses "1;5" or "49;5" style params and maps to a page.
func csiPageNum(params []byte) int {
	var nums []int
	cur := 0
	has := false
	for _, c := range params {
		has = true
		switch {
		case c >= '0' && c <= '9':
			cur = cur*10 + int(c-'0')
		case c == ';':
			nums = append(nums, cur)
			cur = 0
		default:
			return -1
		}
	}
	if has {
		nums = append(nums, cur)
	}
	if len(nums) == 0 {
		return -1
	}
	// CSI-u digit row: first param is the encoded key (49='1'..57='9', 48='0')
	// for the xterm/kitty protocol, or the bare key number (1..9) in the
	// legacy modified form. Second param (when present) is the modifier bitmask.
	var ascii, modifier int
	if len(nums) == 1 {
		ascii = nums[0]
		modifier = -1
	} else {
		ascii = nums[0]
		modifier = nums[1]
	}
	return keyToPage(ascii, modifier, true)
}

// setPage switches the active page and forces a redraw.
func (t *TUI) setPage(p int) {
	if p < 0 {
		p = 0
	}
	t.mu.Lock()
	if t.page != p {
		t.page = p
	}
	t.mu.Unlock()
	select {
	case t.redraw <- struct{}{}:
	default:
	}
}

// countTerminalLines walks the wrapped lines of a string in the current width.
func countTerminalLines(s string, width int) int {
	n := 0
	for _, line := range strings.Split(s, "\n") {
		cells := len([]rune(line))
		if cells == 0 {
			n++
			continue
		}
		if width > 0 && cells > width {
			n += (cells + width - 1) / width
		} else {
			n++
		}
	}
	return n
}

// heightOf returns the number of terminal rows the rendered frame occupies.
func heightOf(out string) int {
	return countTerminalLines(strings.TrimRight(out, "\n"), 1_000_000)
}

func (t *TUI) render() {
	t.mu.Lock()
	defer t.mu.Unlock()

	w, h, err := term.GetSize(t.fd)
	// tmux can report false/intermediate sizes while a pane drag is in flight
	// and a SIGWINCH can land before the pty has settled. Never commit an
	// implausible read (err, too small) as the next geometry — that is what
	// shreds the box border mid-drag. Hold the last good frame instead.
	switch {
	case err == nil && w >= 24 && h >= 9:
		// plausible: use as-is
	case t.lastW > 0:
		w, h = t.lastW, t.lastH
	default:
		w, h = 79, 39
	}
	// Detect a geometry change: a pane resize must trigger a FULL clear so the
	// pre-resize frame (wrapped at the old width) can't shred the left border.
	// While SIGWINCHes are still arriving (or were sent <150ms ago), keep the
	// previous frame — a mid-drag read is often a false resolution; the
	// settled repaint fires ~200ms after the last signal.
	if time.Since(t.lastResize) < 150*time.Millisecond && t.lastW > 0 {
		w, h = t.lastW, t.lastH
	}
	if w != t.lastW || h != t.lastH {
		t.clearNext = true
		t.lastW = w
		t.lastH = h
	}

	snap := t.space.Snapshot()
	// Heartbeat clock: updates every second so the panel reads as alive.
	uptime := time.Since(t.start).Round(time.Second).String()
	sigsCount := len(snap["signals"].(map[string]EnrichedSignal))
	booksCount := len(snap["books"].(map[string]BookSnapshot))

	orders := snap["orders"].(map[string]*ManagedOrder)
	resting, cancelled, filled := 0, 0, 0
	for _, o := range orders {
		switch o.Status {
		case "RESTING":
			resting++
		case "CANCELLED":
			cancelled++
		case "FILLED":
			filled++
		}
	}

	brier, held := t.cachedBrier, t.cachedHeld
	if t.store != nil {
		// Honest number: full-history walk-forward Brier computed ONCE at startup
		// (O(n^2), several seconds) and cached. The capped rolling metric is
		// misleadingly optimistic (near-settlement snapshots), so we show truth.
		if t.lastBrierUpdate.IsZero() {
			brier, held = brierUncapped(t.store)
			t.cachedBrier, t.cachedHeld = brier, held
			t.lastBrierUpdate = time.Now()
		}
	}
	storeCount := 0
	if t.store != nil {
		storeCount = t.store.Count()
	}

	sig := snap["signals"].(map[string]EnrichedSignal)
	keys := make([]string, 0, len(sig))
	for k := range sig {
		// Rule certitudes (arithmetic solver) are deterministic, not research
		// signals — excluding them so Top Signals reflects actual model reads.
		if sig[k].Source == "arithmetic-rule-solver" {
			continue
		}
		keys = append(keys, k)
	}
	// Show the strongest *conviction* reads, not just the loudest p. A market at
	// p=0.99 with model confidence 0.5 has no edge; one at p=0.75 with conf 0.9
	// has real momentum. Score = deviation * confidence.
	weight := func(s EnrichedSignal) float64 { return mathAbs(s.TrueProbYES-0.5) * s.Confidence }
	sort.Slice(keys, func(i, j int) bool {
		return weight(sig[keys[i]]) > weight(sig[keys[j]])
	})
	var topSigs []struct {
		Ticker string
		S      EnrichedSignal
	}
	n := len(keys)
	if n > 5 {
		n = 5
	}
	for i := 0; i < n; i++ {
		topSigs = append(topSigs, struct {
			Ticker string
			S      EnrichedSignal
		}{keys[i], sig[keys[i]]})
	}

	// Next close: the tradeable signal whose market expires soonest. This is
	// the decision that matters most right now — a market with a bet on it
	// that is about to close. Countdown updates every tick.
	var nextClose tick
	for _, k2 := range keys {
		s := sig[k2]
		if s.ExpiresAt.IsZero() || !s.ExpiresAt.After(time.Now().UTC()) {
			continue
		}
		if nextClose.ticker == "" || s.ExpiresAt.Before(nextClose.close) {
			nextClose = tick{ticker: k2, close: s.ExpiresAt, s: s}
		}
	}
	if nextClose.ticker != "" {
		if b, ok := snap["books"].(map[string]BookSnapshot)[nextClose.ticker]; ok {
			nextClose.book = b
		}
	}

	// Gemini Research panel: every gemini-verified signal with its verifier
	// trail, most confident first.
	var geminiSigs []struct {
		Ticker string
		S      EnrichedSignal
	}
	for k, v := range sig {
		if v.Source == "gemini-verified" {
			geminiSigs = append(geminiSigs, struct {
				Ticker string
				S      EnrichedSignal
			}{k, v})
		}
	}
	sort.Slice(geminiSigs, func(i, j int) bool {
		return geminiSigs[i].S.VerifierConf > geminiSigs[j].S.VerifierConf
	})
	if len(geminiSigs) > 6 {
		geminiSigs = geminiSigs[:6]
	}

	tail := make([]AgentEvent, len(t.tail))
	copy(tail, t.tail)

	ledger := t.space.GetLedger()

	// Height budget: the box must fit fully inside the viewport (h rows) or
	// the top rows scroll out (overflow) and each repaint churns the scrollback
	// (flicker). Start with the panels, then trim the event tail (lowest value)
	// until the whole dashboard fits.
	curPage := t.page // page is written from the key goroutine via setPage (guarded); render already holds t.mu

	var outFinal string
	if curPage == 2 {
		outFinal = renderAgentOutputPage(w-6, h, agentLog.snapshotPerAgent(6))
	} else {
		trimNext := false // drop the Next Close panel last (it's the most useful)
		for {
			nc := nextClose
			if trimNext {
				nc = tick{}
			}
			out := renderTokyoDashboard(w-6, uptime, sigsCount, booksCount, t.placed, t.pulled, t.filled, resting, cancelled, filled, storeCount, brier, held, topSigs, geminiSigs, tail, ledger, nc, curPage)
			cells := heightOf(out)
			if cells <= h {
				outFinal = out
				break
			}
			if len(tail) > 0 {
				tail = tail[1:]
				continue
			}
			if len(geminiSigs) > 0 {
				geminiSigs = geminiSigs[:len(geminiSigs)-1]
				continue
			}
			if len(topSigs) > 0 {
				topSigs = topSigs[:len(topSigs)-1]
				continue
			}
			if !trimNext {
				trimNext = true
				continue
			}
			outFinal = out // give up gracefully; nothing left to trim
			break
		}
	}

	// Fixed alternate-screen frame. No log-stream interleaving, no raw mode.
	// Overwrite-in-place: home the cursor, paint, then clear from the cursor
	// to the end of the screen. On a pane resize do a FULL 2J clear first so
	// the stale (old-width, auto-wrapped) frame can't leave residue that eats
	// the box border. Differential: skip repaint when the frame is identical.
	if t.lastFrame != outFinal || t.clearNext {
		if t.clearNext {
			fmt.Fprint(os.Stdout, "\033[2J")
			t.clearNext = false
		}
		fmt.Fprint(os.Stdout, "\033[H")
		fmt.Fprint(os.Stdout, strings.ReplaceAll(outFinal, "\n", "\r\n"))
		fmt.Fprint(os.Stdout, "\033[J")
		t.lastFrame = outFinal
	}
	t.lastLines = strings.Count(outFinal, "\n") + 1
	t.renders++
}

func (t *TUI) rule(w int, title string) string {
	if w < len(title)+8 {
		return title + "\r\n"
	}
	dash := w - len(title) - 4
	left := dash / 2
	return fmt.Sprintf("%s %s %s\r\n", strings.Repeat("─", left), title, strings.Repeat("─", dash-left))
}

func (t *TUI) subRule(w int, title string) string {
	if w < len(title)+6 {
		return title + "\r\n"
	}
	return fmt.Sprintf("── %s %s\r\n", title, strings.Repeat("─", maxInt(0, w-len(title)-6)))
}

func (t *TUI) kvRow(w int, k, v string) string {
	line := fmt.Sprintf("  %-30s %s", k, v)
	return t.fit(line, w)
}

func (t *TUI) sigRow(w int, ticker string, s EnrichedSignal) string {
	line := fmt.Sprintf("  %-28s p=%4.2f conf=%4.2f %-8s %-14s %s",
		truncStr(ticker, 28), s.TrueProbYES, s.Confidence, s.Action, truncStr(s.Source, 14), truncStr(s.Rationale, 28))
	return t.fit(line, w)
}

func (t *TUI) fit(line string, w int) string {
	if w <= 0 {
		return line + "\r\n"
	}
	return truncStr(line, w-1) + "\r\n"
}

func (t *TUI) finalize() {
	fmt.Fprint(os.Stdout, "\033[?25h\033[0m\033[?1049l")
}

// Close stops the TUI: unsubscribes, restores terminal, prints final newline.
func (t *TUI) Close() {
	select {
	case <-t.done:
		return
	default:
	}
	close(t.done)
	t.space.Unsubscribe(t.events)
	// give the render loop a beat to exit cleanly (restore terminal state)
	time.Sleep(1200 * time.Millisecond)
	t.mu.Lock()
	restored := t.oldState != nil
	if restored {
		_ = term.Restore(t.fd, t.oldState)
		t.oldState = nil
	}
	t.mu.Unlock()
	if restored {
		fmt.Fprint(os.Stdout, "\r\n")
	}
}

func truncStr(s string, n int) string {
	if len(s) <= n {
		return s
	}
	if n <= 1 {
		return s[:1]
	}
	return s[:n-1] + "…"
}

func maxInt(a, b int) int {
	if a > b {
		return a
	}
	return b
}

func mathAbs(x float64) float64 {
	if x < 0 {
		return -x
	}
	return x
}

// Feed observation summary sub-table for the TUI dashboard.
func (t *TUI) feedSubTable(w int, obsMap map[string]FeedObservation) string {
	if len(obsMap) == 0 {
		return ""
	}
	keys := make([]string, 0, len(obsMap))
	for k := range obsMap {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	n := len(keys)
	if n > 4 {
		n = 4
	}
	var b strings.Builder
	b.WriteString(t.subRule(w, "live feed observations"))
	for i := 0; i < n; i++ {
		o := obsMap[keys[i]]
		age := time.Since(o.Timestamp).Round(time.Second)
		line := fmt.Sprintf("  %-14s %-10s val=%10.2f age=%s", truncStr(o.FeedID, 14), truncStr(o.Key, 10), o.Value, age)
		b.WriteString(t.fit(line, w))
	}
	return b.String()
}
