package main

import "testing"

func TestShortTeam(t *testing.T) {
	cases := map[string]string{
		"Arizona Cardinals":   "AC",
		"Kansas City Chiefs":  "KC",
		"Bills":               "Bills",
		"San Francisco 49ers": "S4",
		"NY":                  "NY",
	}
	for in, want := range cases {
		if got := shortTeam(in); got != want {
			t.Errorf("shortTeam(%q) = %q, want %q", in, got, want)
		}
	}
}

func TestDeepClassify(t *testing.T) {
	d := &DeepResearcher{}
	cases := []struct{ series, cat, want string }{
		{"KXNFLRRYDS", "book", "nfl"},
		{"KXNCAAF1H", "book", "ncaa"},
		{"KXNBATOTAL", "book", "nba"},
		{"KXMLBRUNS", "book", "mlb"},
		{"KXNHLTOTAL", "book", "nhl"},
		{"KXLALIGA", "book", "soccer"},
		{"KXWIMBLEDONATP", "book", "tennis"},
		{"KXPRESPERSON", "book", "politics"},
		{"KXSENATENYD", "book", "politics"},
		{"KXCPI", "book", "econ"},
		{"KXNYWEATHER", "book", "weather"},
		{"KXEQSOUTHERNCA", "book", "quake"},
		{"KXCAWILDFIRES", "book", "fire"},
		{"KXISS_LAUNCH", "book", "space"},
		{"KXFLORIDATIDE", "book", "ocean"},
		{"KXEUCLIMATE", "book", "generic"}, // UCL substring must not misclassify as soccer
		{"KXUNKNOWNXYZ", "", "generic"},
	}
	for _, c := range cases {
		if got := d.classify(c.series, c.cat); got != c.want {
			t.Errorf("classify(%s,%s) = %q, want %q", c.series, c.cat, got, c.want)
		}
	}
}

// TestDeepInjectRoundTrip: injected observations must land in the space and be
// picked up by the Gemini prompt builder's observation lookup for the series.
func TestDeepInjectRoundTrip(t *testing.T) {
	space := NewAgentSpace("")
	d := NewDeepResearcher(space)
	d.inject("KXNFLRRYDS", deepSeriesCtx{domain: "nfl", summary: []string{"KC 20 CHI 23 4th", "INJ Ari: Mahomes Questionable - knee"}})

	obs := space.GetAllObservations()
	if len(obs) == 0 {
		t.Fatalf("no observations injected")
	}
	// Must be keyed so agentSpaceObservations finds it for a KXNFL market.
	found := 0
	for _, o := range obs {
		if o.FeedID == "deepres:KXNFLRRYDS" && o.Key == "DEEP" {
			if o.Text == "" {
				t.Errorf("deep observation has empty text")
			}
			found++
		}
	}
	if found == 0 {
		t.Fatalf("deep observation not found in space")
	}
}
