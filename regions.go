package main

import (
	"strings"
)

// ---------- region resolver ----------
//
// Maps a Kalshi series code to an approximate anchor coordinate so the deep
// researcher can fetch location-accurate weather / alerts / quakes instead of
// always using the reference DC metro. "northAmericaRegion" is a static
// abbreviation + state-name lookup; no network.

type northAmericaRegion struct{}

// anchor is a named lat/lon pair.
type anchor struct {
	name string
	lat  float64
	lon  float64
}

// stateAnchors: two-letter state / province -> anchor metro.
var stateAnchors = map[string]anchor{
	"AL": {"Birmingham, AL", 33.52, -86.80},
	"AK": {"Anchorage, AK", 61.22, -149.90},
	"AZ": {"Phoenix, AZ", 33.45, -112.07},
	"AR": {"Little Rock, AR", 34.75, -92.29},
	"CA": {"Los Angeles, CA", 34.05, -118.24},
	"CO": {"Denver, CO", 39.74, -104.99},
	"CT": {"Hartford, CT", 41.77, -72.67},
	"DC": {"Washington, DC", 38.91, -77.04},
	"DE": {"Dover, DE", 39.16, -75.52},
	"FL": {"Miami, FL", 25.76, -80.19},
	"GA": {"Atlanta, GA", 33.75, -84.39},
	"HI": {"Honolulu, HI", 21.31, -157.86},
	"ID": {"Boise, ID", 43.62, -116.20},
	"IL": {"Chicago, IL", 41.88, -87.63},
	"IN": {"Indianapolis, IN", 39.77, -86.16},
	"IA": {"Des Moines, IA", 41.59, -93.62},
	"KS": {"Wichita, KS", 37.69, -97.34},
	"KY": {"Louisville, KY", 38.25, -85.76},
	"LA": {"New Orleans, LA", 29.95, -90.07},
	"ME": {"Portland, ME", 43.66, -70.26},
	"MD": {"Baltimore, MD", 39.29, -76.61},
	"MA": {"Boston, MA", 42.36, -71.06},
	"MI": {"Detroit, MI", 42.33, -83.05},
	"MN": {"Minneapolis, MN", 44.98, -93.27},
	"MS": {"Jackson, MS", 32.30, -90.18},
	"MO": {"St. Louis, MO", 38.63, -90.20},
	"MT": {"Billings, MT", 45.78, -108.50},
	"NE": {"Omaha, NE", 41.26, -95.93},
	"NV": {"Las Vegas, NV", 36.17, -115.14},
	"NH": {"Manchester, NH", 42.99, -71.46},
	"NJ": {"Newark, NJ", 40.74, -74.17},
	"NM": {"Albuquerque, NM", 35.08, -106.65},
	"NY": {"New York, NY", 40.71, -74.01},
	"NC": {"Charlotte, NC", 35.23, -80.84},
	"ND": {"Fargo, ND", 46.88, -96.79},
	"OH": {"Columbus, OH", 39.96, -83.00},
	"OK": {"Oklahoma City, OK", 35.47, -97.51},
	"OR": {"Portland, OR", 45.52, -122.68},
	"PA": {"Philadelphia, PA", 39.95, -75.17},
	"RI": {"Providence, RI", 41.82, -71.42},
	"SC": {"Columbia, SC", 34.00, -81.03},
	"SD": {"Sioux Falls, SD", 43.54, -96.73},
	"TN": {"Nashville, TN", 36.16, -86.78},
	"TX": {"Dallas, TX", 32.78, -96.80},
	"UT": {"Salt Lake City, UT", 40.76, -111.89},
	"VT": {"Burlington, VT", 44.48, -73.21},
	"VA": {"Richmond, VA", 37.54, -77.44},
	"WA": {"Seattle, WA", 47.61, -122.33},
	"WV": {"Charleston, WV", 38.35, -81.63},
	"WI": {"Milwaukee, WI", 43.04, -87.91},
	"WY": {"Cheyenne, WY", 41.14, -104.82},
	// Canada provinces
	"AB": {"Calgary, AB", 51.05, -114.07},
	"BC": {"Vancouver, BC", 49.28, -123.12},
	"MB": {"Winnipeg, MB", 49.90, -97.14},
	"NB": {"Moncton, NB", 46.09, -64.78},
	"NL": {"St. John's, NL", 47.56, -52.71},
	"NS": {"Halifax, NS", 44.65, -63.58},
	"ON": {"Toronto, ON", 43.65, -79.38},
	"QC": {"Montreal, QC", 45.50, -73.57},
	"SK": {"Saskatoon, SK", 52.13, -106.67},
}

// cityAnchors: a few well-known city/region strings that appear in series
// codes (sports game markets, weather venues).
var cityAnchors = map[string]anchor{
	"NEWYORKCITY":  {"New York, NY", 40.71, -74.01},
	"LOSANGELES":   {"Los Angeles, CA", 34.05, -118.24},
	"SANFRANCISCO": {"San Francisco, CA", 37.77, -122.42},
	"MIAMI":        {"Miami, FL", 25.76, -80.19},
	"CHICAGO":      {"Chicago, IL", 41.88, -87.63},
	"HOUSTON":      {"Houston, TX", 29.76, -95.37},
	"SEATTLE":      {"Seattle, WA", 47.61, -122.33},
	"PHOENIX":      {"Phoenix, AZ", 33.45, -112.07},
	"DENVER":       {"Denver, CO", 39.74, -104.99},
	"ATLANTA":      {"Atlanta, GA", 33.75, -84.39},
	"NASHVILLE":    {"Nashville, TN", 36.16, -86.78},
	"LASVEGAS":     {"Las Vegas, NV", 36.17, -115.14},
	"AUSTIN":       {"Austin, TX", 30.27, -97.74},
	"DALLAS":       {"Dallas, TX", 32.78, -96.80},
	"BOSTON":       {"Boston, MA", 42.36, -71.06},
	"PHILADELPHIA": {"Philadelphia, PA", 39.95, -75.17},
	"WASHINGTONDC": {"Washington, DC", 38.91, -77.04},
	"SALTLAKECITY": {"Salt Lake City, UT", 40.76, -111.89},
	"INDIANAPOLIS": {"Indianapolis, IN", 39.77, -86.16},
	"TORONTO":      {"Toronto, ON", 43.65, -79.38},
	"VANCOUVER":    {"Vancouver, BC", 49.28, -123.12},
}

// fullStateNames: state name (uppercase, spaces stripped) -> abbrev.
var fullStateNames = map[string]string{
	"ALABAMA": "AL", "ALASKA": "AK", "ARIZONA": "AZ", "ARKANSAS": "AR",
	"CALIFORNIA": "CA", "COLORADO": "CO", "CONNECTICUT": "CT", "DELAWARE": "DE",
	"DISTRICTOFCOLUMBIA": "DC", "FLORIDA": "FL", "GEORGIA": "GA", "HAWAII": "HI",
	"IDAHO": "ID", "ILLINOIS": "IL", "INDIANA": "IN", "IOWA": "IA",
	"KANSAS": "KS", "KENTUCKY": "KY", "LOUISIANA": "LA", "MAINE": "ME",
	"MARYLAND": "MD", "MASSACHUSETTS": "MA", "MICHIGAN": "MI", "MINNESOTA": "MN",
	"MISSISSIPPI": "MS", "MISSOURI": "MO", "MONTANA": "MT", "NEBRASKA": "NE",
	"NEVADA": "NV", "NEWHAMPSHIRE": "NH", "NEWJERSEY": "NJ", "NEWMEXICO": "NM",
	"NEWYORK": "NY", "NORTHCAROLINA": "NC", "NORTHDAKOTA": "ND", "OHIO": "OH",
	"OKLAHOMA": "OK", "OREGON": "OR", "PENNSYLVANIA": "PA", "RHODEISLAND": "RI",
	"SOUTHCAROLINA": "SC", "SOUTHDAKOTA": "SD", "TENNESSEE": "TN", "TEXAS": "TX",
	"UTAH": "UT", "VERMONT": "VT", "VIRGINIA": "VA", "WASHINGTON": "WA",
	"WESTVIRGINIA": "WV", "WISCONSIN": "WI", "WYOMING": "WY",
	"ALBERTA": "AB", "BRITISHCOLUMBIA": "BC", "ONTARIO": "ON", "QUEBEC": "QC",
}

// resolve returns an anchor lat/lon for a series code, best-effort. Checks
// embedded state abbreviations (trailing 2-letter hints), full state names,
// then known city codes.
func (r *northAmericaRegion) resolve(series string) (lat, lon float64, ok bool) {
	up := strings.ToUpper(strings.TrimSpace(series))

	// known city codes first (most specific: 3-letter + names).
	for city, a := range cityAnchors {
		if strings.Contains(up, city) {
			return a.lat, a.lon, true
		}
	}
	// Short 3-letter city codes (MIA, NYC, LAX, ...) present directly.
	for _, code := range []string{"MIA", "NYC", "LAX", "CHI", "DAL", "HOU", "PHX", "SEA", "DEN", "ATL", "BOS", "AUS", "ORD"} {
		if a, ok := shortCityAnchors[code]; ok && strings.Contains(up, code) {
			return a.lat, a.lon, true
		}
	}

	// Full state names embedded (KXEQNORTHCAROLINA, KXSNOWTENNESSEE, ...).
	for name, abbr := range fullStateNames {
		if strings.Contains(up, name) {
			if a, ok := stateAnchors[abbr]; ok {
				return a.lat, a.lon, true
			}
		}
	}

	// Trailing 2-letter state hint: KXPRESNOMD -> MD, KXNFLSPREADCA -> CA.
	if cand := trailingState(up); cand != "" {
		if a, ok := stateAnchors[cand]; ok {
			return a.lat, a.lon, true
		}
	}
	// Weather-family series often end "...WEATHER"/"TEMP"/"RAIN": scan the
	// stripped stem too (KXNYWEATHER -> NY).
	for _, suf := range []string{"WEATHER", "TEMPERATURE", "TEMP", "RAIN", "SNOW", "WIND"} {
		if strings.HasSuffix(up, suf) && len(up) > len(suf)+2 {
			stem := up[:len(up)-len(suf)]
			for n := 2; n <= 3 && n <= len(stem); n++ {
				if a, ok := stateAnchors[stem[len(stem)-n:]]; ok {
					return a.lat, a.lon, true
				}
			}
		}
	}
	// Isolated 2-letter tokens from separators (KXPRES-NOMD, KXSENATE-NY-D).
	for _, tok := range tokenize(up) {
		if a, ok := stateAnchors[tok]; ok {
			return a.lat, a.lon, true
		}
	}
	return 0, 0, false
}

// shortCityAnchors: 3-letter airport-style codes for common metros.
var shortCityAnchors = map[string]anchor{
	"MIA": {"Miami, FL", 25.76, -80.19},
	"NYC": {"New York, NY", 40.71, -74.01},
	"LAX": {"Los Angeles, CA", 34.05, -118.24},
	"CHI": {"Chicago, IL", 41.88, -87.63},
	"DAL": {"Dallas, TX", 32.78, -96.80},
	"HOU": {"Houston, TX", 29.76, -95.37},
	"PHX": {"Phoenix, AZ", 33.45, -112.07},
	"SEA": {"Seattle, WA", 47.61, -122.33},
	"DEN": {"Denver, CO", 39.74, -104.99},
	"ATL": {"Atlanta, GA", 33.75, -84.39},
	"BOS": {"Boston, MA", 42.36, -71.06},
	"AUS": {"Austin, TX", 30.27, -97.74},
}

// trailingState scans the last 2 and 3 characters as a state code (KXPRESNOMD
// -> MD; KXSENATENYD -> NY).
func trailingState(up string) string {
	for n := 2; n <= 3 && n <= len(up); n++ {
		suf := up[len(up)-n:]
		if _, ok := stateAnchors[suf]; ok {
			return suf
		}
	}
	return ""
}

// tokenize splits an uppercased series on non-alphanumerics and also yields
// embedded 2-letter county/state hints (researcher.go's seriesOf strips the
// KX prefix; codes carry trailing state like "MD" in KXPRESNOMD).
func tokenize(up string) []string {
	var out []string
	var cur strings.Builder
	emit := func() {
		if cur.Len() >= 2 {
			out = append(out, cur.String())
		}
		cur.Reset()
	}
	for _, r := range up {
		if (r >= 'A' && r <= 'Z') || (r >= '0' && r <= '9') {
			cur.WriteRune(r)
		} else {
			emit()
		}
	}
	emit()
	// Also split long runs into trailing 2-char slices so "KXPRESNOMD" yields
	// hints like MD, OM, ...
	if len(out) == 1 && len(out[0]) >= 4 {
		run := out[0]
		seen := map[string]bool{}
		for n := 2; n < len(run); n++ {
			tok := run[len(run)-n:]
			if _, ok := stateAnchors[tok]; ok && !seen[tok] {
				seen[tok] = true
				out = append(out, tok)
			}
		}
	}
	return out
}
