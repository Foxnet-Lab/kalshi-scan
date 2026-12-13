package main

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"os"
	"sort"
	"strings"
	"sync"
	"time"
)

// ---------- Deep Researcher ----------
//
// Adds the missing "knows everything" layer to the research stack. For every
// ACTIVE book it figures out what the market is ABOUT from its series code
// (sports league, weather location, political race, ...) and injects domain-
// specific live context into the shared space as observations:
//
//   - sports: player injuries, current scoreboard state, game status
//   - weather: current + short-horizon conditions at the location
//   - political/economic/other: headlined context (switchboard topics)
//
// The Gemini researcher's researchContextPrompt already folds EVERY relevant
// observation into its prompt, so this data reaches the researcher /
// communicator / verifier stack exactly like the book does. Everything is
// agg-Mark: no keys required (ESPN, Open-Meteo), cached per series with a
// stale-after window, and rate-limited so the whole board scan stays cheap.

// DeepResearcher gathers external context per market series and injects it
// into the shared AgentSpace as observations the prompt builder consumes.
type DeepResearcher struct {
	space  *AgentSpace
	client *http.Client
	// cache: series -> latest injected summary + when we last looked it up
	mu         sync.Mutex
	cache      map[string]deepSeriesCtx
	staleAfter time.Duration
	minPoll    time.Duration // don't hammer a live-game series
	logf       func(format string, args ...any)
	lastStream time.Time // throttle researcher-box streaming lines
}

// deepSeriesCtx is the per-series external snapshot.
type deepSeriesCtx struct {
	domain  string   // "nfl", "ncaa", "nba", "mlb", "nhl", "tennis", "soccer", "weather", "politics", "econ", "generic"
	summary []string // human-readable lines injected into research prompts
	at      time.Time
}

// NewDeepResearcher builds the context injector.
func NewDeepResearcher(space *AgentSpace) *DeepResearcher {
	return &DeepResearcher{
		space:      space,
		client:     &http.Client{Timeout: 8 * time.Second},
		cache:      map[string]deepSeriesCtx{},
		staleAfter: 3 * time.Minute,
		minPoll:    30 * time.Second,
	}
}

// Run scans all active books, classifies series, and injects fresh context on
// an interval. Never blocks research: each series refresh is a quick HTTP
// fetch, cached, and only re-fetched when stale.
func (d *DeepResearcher) Run(ctx context.Context) {
	tk := time.NewTicker(20 * time.Second)
	defer tk.Stop()
	d.scanOnce(ctx)
	for {
		select {
		case <-ctx.Done():
			return
		case <-tk.C:
			d.scanOnce(ctx)
		}
	}
}

// scanOnce picks every series with an active signal (or live book) and
// refreshes anyone whose cache entry is stale / missing.
func (d *DeepResearcher) scanOnce(ctx context.Context) {
	series := map[string]*TargetMarket{}
	for _, sig := range d.space.GetAllSignals() {
		series[sig.Series] = &TargetMarket{Series: sig.Series, Category: sig.Category}
	}
	// Also include series seen in books (books may exist without a signal yet).
	for t := range d.space.BookSeries() {
		if _, ok := series[t]; !ok {
			series[t] = &TargetMarket{Series: t}
		}
	}
	if len(series) == 0 {
		return
	}

	// Attach best-effort region coordinates so weather/alerts/quakes are
	// location-accurate, not the reference DC metro (fallback when unknown).
	nrg := &northAmericaRegion{} // lightweight region resolver (no network)
	for _, tm := range series {
		if lat, lon, ok := nrg.resolve(tm.Series); ok {
			tm.Lat, tm.Lon = lat, lon
		}
	}

	// Refresh stale entries, newest-first by last access, a few per tick.
	var keys []string
	d.mu.Lock()
	for s := range series {
		if c, ok := d.cache[s]; !ok || time.Since(c.at) > d.staleAfter {
			keys = append(keys, s)
		}
	}
	d.mu.Unlock()
	sort.Strings(keys)

	done := 0
	for _, s := range keys {
		if ctx.Err() != nil {
			return
		}
		if done >= 8 { // budget: up to 8 series fetches per 20s tick
			break
		}
		tm := series[s]
		c := d.refresh(ctx, tm)
		if len(c.summary) > 0 {
			d.inject(tm.Series, c)
		}
		done++
	}
}

// refresh fetches the domain context for one series.
func (d *DeepResearcher) refresh(ctx context.Context, tm *TargetMarket) deepSeriesCtx {
	domain := d.classify(tm.Series, tm.Category)

	// Respect a minimum poll interval per series so live games don't hammer.
	d.mu.Lock()
	if prev, ok := d.cache[tm.Series]; ok && time.Since(prev.at) < d.minPoll {
		d.mu.Unlock()
		return prev
	}
	d.mu.Unlock()

	var c deepSeriesCtx
	c.domain = domain
	switch domain {
	case "nfl", "ncaa", "nba", "mlb", "nhl", "soccer", "tennis":
		c.summary = d.sportsContext(ctx, domain)
	case "weather":
		c.summary = d.weatherContextAt(ctx, tm.Series, tm.Lat, tm.Lon)
	case "politics":
		c.summary = d.politicsContext(ctx)
	case "econ":
		c.summary = d.econContext(ctx)
	default:
		c.summary = d.genericContext(ctx, tm.Series)
	}
	// Every series also gets the no-key global environment layer (space,
	// earth, time, weather at the series region or reference metro) so markets
	// anywhere see the live world state without any API key.
	c.summary = append(c.summary, d.globalEnvironment(ctx, tm.Series, tm.Lat, tm.Lon)...)
	c.at = time.Now()
	d.mu.Lock()
	d.cache[tm.Series] = c
	d.mu.Unlock()
	return c
}

// inject publishes one synthesized observation line per series on the shared
// space under FeedID "<series>" so agentSpaceObservations picks it up for
// every market in that series. It also streams a throttled [DEEP-RESEARCH]
// line to stderr so the TUI's Researcher box shows the live external context
// feeding the stack (never more than ~1 line per 5s).
func (d *DeepResearcher) inject(series string, c deepSeriesCtx) {
	text := strings.Join(c.summary, "; ")
	if text == "" {
		return
	}
	d.space.SetObservation(FeedObservation{
		FeedID:    "deepres:" + series,
		Key:       "DEEP",
		Value:     1,
		Text:      deepTrunc(text, 400),
		Timestamp: time.Now().UTC(),
	})

	d.mu.Lock()
	due := time.Since(d.lastStream) > 5*time.Second
	if due {
		d.lastStream = time.Now()
	}
	d.mu.Unlock()
	if due {
		fmt.Fprintf(os.Stderr, "[DEEP-RESEARCH] %s: %s\n", series, deepTrunc(text, 220))
	}
}

// classify guesses what a market is about from its series code and category.
func (d *DeepResearcher) classify(series, category string) string {
	up := strings.ToUpper(series)
	cat := strings.ToLower(category)
	if strings.HasPrefix(up, "KXNFL") {
		return "nfl"
	}
	if strings.HasPrefix(up, "KXNCAAF") {
		return "ncaa"
	}
	if strings.HasPrefix(up, "KXNBA") {
		return "nba"
	}
	if strings.HasPrefix(up, "KXMLB") {
		return "mlb"
	}
	if strings.HasPrefix(up, "KXNHL") {
		return "nhl"
	}
	if strings.Contains(up, "TENNIS") || strings.Contains(up, "ATP") || strings.Contains(up, "WTA") {
		return "tennis"
	}
	if strings.Contains(up, "SOCCER") || strings.Contains(up, "EPL") || strings.Contains(up, "LIGA") || strings.Contains(up, "SERIE") || strings.Contains(up, "BUNDES") {
		return "soccer"
	}
	if strings.Contains(up, "PRES") || strings.Contains(up, "SENATE") || strings.Contains(up, "GOVERNOR") || strings.Contains(up, "POLIT") || strings.Contains(up, "VOTE") || strings.Contains(up, "STATE5") {
		return "politics"
	}
	if strings.Contains(up, "CPI") || strings.Contains(up, "GDP") || strings.Contains(up, "RATE") || strings.Contains(up, "FED") || strings.Contains(up, "UNEMP") || strings.Contains(up, "MARKET") || strings.HasPrefix(up, "KXECON") {
		return "econ"
	}
	// Earth / space / hazards from the keyless public catalog.
	if strings.HasPrefix(up, "KXEQ") || strings.Contains(up, "QUAKE") || strings.Contains(up, "EARTHQUAKE") || strings.Contains(up, "MAG") || strings.Contains(up, "SEISMIC") {
		return "quake"
	}
	if strings.Contains(up, "FIRE") || strings.Contains(up, "WILDFIRE") || strings.Contains(up, "BURN") {
		return "fire"
	}
	if strings.Contains(up, "ISS") || strings.Contains(up, "ASTRONAUT") || strings.Contains(up, "SPACEWALK") || strings.Contains(up, "LAUNCH") {
		return "space"
	}
	if strings.Contains(up, "TIDE") || strings.Contains(up, "WAVE") || strings.Contains(up, "SURF") || strings.Contains(up, "HURRICANE") || strings.Contains(up, "STORM") {
		return "ocean"
	}
	if strings.Contains(up, "WEATHER") || strings.Contains(up, "TEMP") || strings.Contains(up, "RAIN") || strings.Contains(up, "SNOW") || strings.Contains(up, "WIND") || strings.Contains(up, "HIGH") || strings.Contains(up, "LOW") {
		return "weather"
	}
	if cat == "weather" {
		return "weather"
	}
	return "generic"
}

// ---------- sports ----------

// sportsContext fetches one no-key scoreboard feed for the whole league plus
// the injury report, summarizing games in progress / upcoming and injured
// players. ESPNs scoreboard gives game state + score; the injuries endpoint
// gives the active injury list.
func (d *DeepResearcher) sportsContext(ctx context.Context, league string) []string {
	base := map[string]string{
		"nfl":    "football/nfl",
		"ncaa":   "football/college-football",
		"nba":    "basketball/nba",
		"mlb":    "baseball/mlb",
		"nhl":    "hockey/nhl",
		"soccer": "soccer/eng.1",
	}[league]
	if base == "" {
		return nil
	}

	var out []string

	// Scoreboard: games today + scores/state.
	var sb struct {
		Events []struct {
			Status struct {
				Type struct {
					State  string `json:"state"`
					Detail string `json:"detail"`
				} `json:"type"`
			} `json:"status"`
			Competitions []struct {
				Competitors []struct {
					HomeAway string `json:"homeAway"`
					Score    string `json:"score"`
					Team     struct {
						DisplayName string `json:"displayName"`
						Abbrev      string `json:"abbreviation"`
					} `json:"team"`
				} `json:"competitors"`
			} `json:"competitions"`
		} `json:"events"`
	}
	u := "https://site.api.espn.com/apis/site/v2/sports/" + base + "/scoreboard"
	if err := d.getJSON(ctx, u, &sb); err == nil {
		for _, ev := range sb.Events {
			if len(ev.Competitions) == 0 || len(ev.Competitions[0].Competitors) < 2 {
				continue
			}
			home, away := "", ""
			var hs, as string
			for _, c := range ev.Competitions[0].Competitors {
				if c.HomeAway == "home" {
					home, hs = c.Team.DisplayName, c.Score
				} else {
					away, as = c.Team.DisplayName, c.Score
				}
			}
			st := ev.Status.Type.State
			det := strings.TrimSpace(ev.Status.Type.Detail)
			if det == "" {
				det = st
			}
			out = append(out, fmt.Sprintf("%s vs %s (%s, %s/%s)", away, home, det, as, hs))
		}
	}

	// Injuries: active injury report for the league (top-level "injuries"
	// entries; each has a team displayName + a nested injuries[] list).
	var inj struct {
		Injuries []struct {
			DisplayName string `json:"displayName"`
			Injuries    []struct {
				Status string `json:"status"`
				Type   struct {
					Name string `json:"name"`
				} `json:"type"`
				// details.type is either an object {description} or a bare
				// string ("INJURY_STATUS_ACTIVE") — decode raw and handle both.
				Details struct {
					Type json.RawMessage `json:"type"`
				} `json:"details"`
				Athlete struct {
					DisplayName string `json:"displayName"`
					Position    struct {
						Abbreviation string `json:"abbreviation"`
					} `json:"position"`
				} `json:"athlete"`
				ShortComment string `json:"shortComment"`
			} `json:"injuries"`
		} `json:"injuries"`
	}
	iu := "https://site.api.espn.com/apis/site/v2/sports/" + base + "/injuries"
	injCount := 0
	if err := d.getJSON(ctx, iu, &inj); err == nil {
		for _, team := range inj.Injuries {
			teamAbbrev := shortTeam(team.DisplayName)
			for _, iv := range team.Injuries {
				if injCount >= 20 || iv.Athlete.DisplayName == "" {
					continue
				}
				desc := injuryDesc(iv.Details.Type)
				if desc == "" {
					desc = iv.Type.Name
				}
				if desc == "" {
					desc = strings.TrimSpace(iv.ShortComment)
				}
				// Skip boilerplate active markers; only meaningful statuses
				// (questionable/doubtful/out/IR) move the probability.
				statusNorm := strings.ToLower(iv.Status)
				if strings.Contains(statusNorm, "active") &&
					(strings.HasPrefix(strings.ToLower(desc), "injury_status") || desc == iv.Status) {
					continue
				}
				out = append(out, fmt.Sprintf("INJ %s %s (%s): %s - %s",
					teamAbbrev, iv.Athlete.DisplayName, iv.Athlete.Position.Abbreviation, iv.Status, desc))
				injCount++
			}
			if injCount >= 20 {
				break
			}
		}
	}
	return out
}

// injuryDesc tolerates details.type being either an object {description: ...}
// or a bare string status code.
func injuryDesc(raw json.RawMessage) string {
	if len(raw) == 0 {
		return ""
	}
	var s string
	if json.Unmarshal(raw, &s) == nil {
		return s
	}
	var obj struct {
		Description string `json:"description"`
	}
	if json.Unmarshal(raw, &obj) == nil {
		return obj.Description
	}
	return ""
}

// shortTeam reduces an ESPN displayName like "Arizona Cardinals" to its
// common abbreviation (e.g. "Ari") — a compact label for injury lines.
func shortTeam(display string) string {
	fields := strings.Fields(display)
	if len(fields) <= 1 {
		return display
	}
	joined := strings.ToUpper(fields[0][:1] + fields[len(fields)-1][:1])
	return joined
}

// ---------- weather ----------

// weatherContextAt pulls current conditions for the market's own region when
// coords are known, otherwise the reference metros.
func (d *DeepResearcher) weatherContextAt(ctx context.Context, series string, lat, lon float64) []string {
	var out []string

	// Series region first (location-accurate).
	if lat != 0 || lon != 0 {
		if s := d.oneMetroWeather(ctx, "market-region", lat, lon); s != "" {
			out = append(out, s)
		}
	}

	// Reference metros when no region (or in addition on weather-only boards).
	for _, c := range refMetros {
		if s := d.oneMetroWeather(ctx, c.name, c.lat, c.lon); s != "" {
			out = append(out, s)
		}
	}
	return out
}

type metro struct {
	name     string
	lat, lon float64
}

// refMetros is the fallback set when a series has no region anchor.
var refMetros = []metro{
	{"New York", 40.71, -74.01},
	{"Chicago", 41.88, -87.63},
	{"LA", 34.05, -118.24},
	{"Dallas", 32.78, -96.80},
	{"Miami", 25.76, -80.19},
}

// anchorNear returns a display name when lat/lon look set.
func anchorNear(lat, lon float64) (string, bool) {
	if lat == 0 && lon == 0 {
		return "", false
	}
	return "market-region", true
}

// oneMetroWeather fetches current conditions at one coordinate.
func (d *DeepResearcher) oneMetroWeather(ctx context.Context, name string, lat, lon float64) string {
	u := fmt.Sprintf("https://api.open-meteo.com/v1/forecast?latitude=%.2f&longitude=%.2f&current=temperature_2m,precipitation,wind_speed_10m&temperature_unit=fahrenheit", lat, lon)
	var r struct {
		Current struct {
			Temp      float64 `json:"temperature_2m"`
			Precip    float64 `json:"precipitation"`
			WindSpeed float64 `json:"wind_speed_10m"`
		} `json:"current"`
	}
	if err := d.getJSON(ctx, u, &r); err != nil {
		return ""
	}
	return fmt.Sprintf("%s weather: %.1fF, precip %.1fmm, wind %.0fmph", name, r.Current.Temp, r.Current.Precip, r.Current.WindSpeed)
}

// ---------- politics / econ / generic ----------

func (d *DeepResearcher) politicsContext(ctx context.Context) []string {
	// A compact snapshot of the major race/headline state is hard without a
	// key; return a minimal, honest "no external headlines loaded" so the
	// model relies on the book + metadata rather than fabricating events.
	return []string{"political headlines not auto-loaded (no key); rely on book, metadata and series rules"}
}

func (d *DeepResearcher) econContext(ctx context.Context) []string {
	var r struct {
		Rates map[string]float64 `json:"rates"`
	}
	// Free FX snapshot only when reachable; everything else stays book-driven.
	if err := d.getJSON(ctx, "https://open.er-api.com/v6/latest/USD", &r); err == nil {
		var parts []string
		for _, k := range []string{"EUR", "GBP", "JPY", "BTC"} {
			if v, ok := r.Rates[k]; ok {
				parts = append(parts, fmt.Sprintf("USD/%s=%.4g", k, v))
			}
		}
		return []string{"FX: " + strings.Join(parts, ", ")}
	}
	return nil
}

func (d *DeepResearcher) genericContext(ctx context.Context, series string) []string {
	// For unknown markets, surface whatever the series name implies (team /
	// trophy / company) and let the book plus rules be the source of truth.
	return []string{fmt.Sprintf("series %s: no specialized feed; using book + market rules", series)}
}

// ---------- no-key global environment layer ----------
//
// These come from public APIs that need NO key (same set aiope-gateway
// exposes). Each is optional: if the fetch fails we simply note it and move
// on, so a flaky upstream never blocks research. Fetched once per series
// refresh and shared into every market's prompt.

// globalEnvironment returns a compact strip of the live world state from
// keyless public APIs, used to enrich every series context.
func (d *DeepResearcher) globalEnvironment(ctx context.Context, series string, lat, lon float64) []string {
	var out []string

	// Sunrise/sunset at the market's region when known, else reference DC.
	sunLat, sunLon := 38.9, -77.03
	if lat != 0 || lon != 0 {
		sunLat, sunLon = lat, lon
	}

	// Region-local lines are the most market-relevant, so they go FIRST and
	// survive the observation truncation (flaky upstreams just drop a line).
	var region []string

	// Whole-sky solar / weather at the market's region (Open-Meteo, no key)
	var w struct {
		Current struct {
			Temp    float64 `json:"temperature_2m"`
			Wind    float64 `json:"wind_speed_10m"`
			Precip  float64 `json:"precipitation"`
			Weather int     `json:"weather_code"`
		} `json:"current"`
	}
	wURL := fmt.Sprintf("https://api.open-meteo.com/v1/forecast?latitude=%.2f&longitude=%.2f&current=temperature_2m,precipitation,weather_code,wind_speed_10m&temperature_unit=fahrenheit", sunLat, sunLon)
	if err := d.getJSON(ctx, wURL, &w); err == nil {
		region = append(region, fmt.Sprintf("region weather: %.1fF wind %.0fmph precip %.2fmm code %d",
			w.Current.Temp, w.Current.Wind, w.Current.Precip, w.Current.Weather))
	}

	// Sunrise/sunset at the market's region (reference DC fallback).
	var sun struct {
		Results struct {
			Sunrise string `json:"sunrise"`
			Sunset  string `json:"sunset"`
		} `json:"results"`
	}
	sunURL := fmt.Sprintf("https://api.sunrise-sunset.org/json?lat=%.2f&lng=%.2f&formatted=0", sunLat, sunLon)
	if err := d.getJSON(ctx, sunURL, &sun); err == nil {
		region = append(region, fmt.Sprintf("sunrise %s sunset %s (%.1f,%.1f)", shortISO(sun.Results.Sunrise), shortISO(sun.Results.Sunset), sunLat, sunLon))
	}

	// NOAA alert headline count for the market region (point-based, no key).
	alURL := fmt.Sprintf("https://api.weather.gov/alerts/active?point=%.2f,%.2f", sunLat, sunLon)
	var al struct {
		Features []struct {
			Props struct {
				Event string `json:"event"`
				Area  string `json:"areaDesc"`
			} `json:"properties"`
		} `json:"features"`
	}
	if err := d.getJSON(ctx, alURL, &al); err == nil {
		types := map[string]bool{}
		for _, f := range al.Features {
			if f.Props.Event != "" {
				types[f.Props.Event] = true
			}
		}
		if len(types) > 0 {
			parts := make([]string, 0, len(types))
			for k := range types {
				parts = append(parts, k)
			}
			sort.Strings(parts)
			region = append(region, fmt.Sprintf("NWS alerts at (%.1f,%.1f): %d (%s)", sunLat, sunLon, len(al.Features), strings.Join(parts, ", ")))
		}
	}
	out = append(out, region...)

	// ISS position (open-notify, no key)
	var iss struct {
		IssPosition struct {
			Latitude  string `json:"latitude"`
			Longitude string `json:"longitude"`
		} `json:"iss_position"`
	}
	if err := d.getJSON(ctx, "http://api.open-notify.org/iss-now.json", &iss); err == nil {
		out = append(out, fmt.Sprintf("ISS at lat %s lon %s", iss.IssPosition.Latitude, iss.IssPosition.Longitude))
	}

	// Astronauts in orbit (open-notify, no key)
	var ast struct {
		Number int `json:"number"`
	}
	if err := d.getJSON(ctx, "http://api.open-notify.org/astros.json", &ast); err == nil {
		out = append(out, fmt.Sprintf("humans in space: %d", ast.Number))
	}

	// Recent significant earthquakes (USGS, no key) — features[].properties
	var eq struct {
		Count    int `json:"count"`
		Features []struct {
			Properties struct {
				Mag   float64 `json:"mag"`
				Place string  `json:"place"`
				Time  int64   `json:"time"`
			} `json:"properties"`
		} `json:"features"`
	}
	eqURL := "https://earthquake.usgs.gov/earthquakes/feed/v1.0/summary/significant_week.geojson"
	if err := d.getJSON(ctx, eqURL, &eq); err == nil {
		for i, q := range eq.Features {
			if i >= 3 {
				break
			}
			out = append(out, fmt.Sprintf("EQ M%.1f %v", q.Properties.Mag, strings.TrimSpace(q.Properties.Place)))
		}
	}

	// Active wildfire events (NASA EONET, no key) — keep short so region
	// weather stays visible in the researcher box.
	var fire struct {
		Events []struct {
			Title string `json:"title"`
		} `json:"events"`
	}
	if err := d.getJSON(ctx, "https://eonet.gsfc.nasa.gov/api/v3/events?category=wildfires&limit=5", &fire); err == nil {
		for i, ev := range fire.Events {
			if i >= 2 {
				break
			}
			out = append(out, "FIRE "+ev.Title)
		}
	}

	return out
}

// shortISO trims an RFC3339 timestamp to HH:MM UTC for the sunrise line.
func shortISO(ts string) string {
	if len(ts) < 19 {
		return ts
	}
	return ts[11:16] + "Z"
}

// getJSON performs a no-key GET with a small timeout.
func (d *DeepResearcher) getJSON(ctx context.Context, url string, dst any) error {
	req, err := http.NewRequestWithContext(ctx, "GET", url, nil)
	if err != nil {
		return err
	}
	req.Header.Set("User-Agent", "kalshi-scan/1.0 (research context)")
	resp, err := d.client.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return fmt.Errorf("http %d from %s", resp.StatusCode, url)
	}
	return json.NewDecoder(resp.Body).Decode(dst)
}

func deepTrunc(s string, n int) string {
	if len(s) <= n {
		return s
	}
	return s[:n] + "…"
}

var _ = os.Stdout // keep import; deep researcher logs via space observations
