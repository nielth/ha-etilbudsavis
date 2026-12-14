// Package unitprice turns a leaflet offer into comparable unit prices
// (kr/kg, kr/l, kr/stk, ...).
//
// Two independent sources are combined:
//
//   - "stated": the unit price the store printed in the description
//     ("pr. kg 155,80", "(174,75/kg)", "Enh.pris 87,38/97,08 pr. kg").
//     Norwegian law requires stores to print it, so it wins when present.
//   - "computed": package price divided by the structured quantity
//     (size × SI factor × pieces) from the API.
//
// When both exist they are cross-checked; a disagreement is flagged instead
// of silently trusting either, because the API quantity is sometimes wrong
// (e.g. a "3-pk" tagged as 3 pieces while the price is per item).
package unitprice

import (
	"math"
	"regexp"
	"sort"
	"strconv"
	"strings"
)

// Base is the unit a price is normalised to.
type Base string

const (
	KG     Base = "kg"
	Liter  Base = "l"
	Piece  Base = "stk"
	Wash   Base = "vask"
	Meter1 Base = "100m"
)

// Label returns a human label such as "kr/kg".
func (b Base) Label() string {
	if b == Meter1 {
		return "kr/100 m"
	}
	return "kr/" + string(b)
}

// ParseBase accepts user input like "kg", "kilo", "liter", "stk".
func ParseBase(s string) (Base, bool) {
	switch strings.ToLower(strings.TrimSpace(s)) {
	case "kg", "kilo":
		return KG, true
	case "l", "liter", "ltr":
		return Liter, true
	case "stk", "pcs", "piece", "stykk":
		return Piece, true
	case "vask":
		return Wash, true
	case "100m", "100 m":
		return Meter1, true
	}
	return "", false
}

// Source says where a unit price came from.
type Source string

const (
	Stated   Source = "stated"   // printed by the store, not verified
	Computed Source = "computed" // derived from quantity only
	Verified Source = "verified" // stated and computed agree
	Checked  Source = "checked"  // package size read by Claude
)

// Input is the subset of an offer the engine needs.
type Input struct {
	Heading     string
	Description string
	Price       float64
	PrePrice    float64 // 0 when unknown
	UnitSymbol  string  // "g", "kg", "ml", "l", "pcs" ...
	SIUnit      string  // "kg", "l", "pcs"
	SIFactor    float64
	SizeFrom    float64
	SizeTo      float64
	PiecesFrom  float64
	PiecesTo    float64
}

// UnitPrice is a (possibly ranged) price per base unit.
type UnitPrice struct {
	Base   Base    `json:"base"`
	Min    float64 `json:"min"`
	Max    float64 `json:"max"`
	Source Source  `json:"source"`
	// Mismatch is set when the printed and the computed price disagree.
	// AltMin/AltMax hold the value that lost, so it can be inspected.
	Mismatch bool    `json:"mismatch,omitempty"`
	AltMin   float64 `json:"alt_min,omitempty"`
	AltMax   float64 `json:"alt_max,omitempty"`
	// From is true when the store wrote "Fra 125,00/kg": the value is a
	// lower bound across variants.
	From bool `json:"from,omitempty"`
}

// Analysis is the full result for one offer.
type Analysis struct {
	Prices []UnitPrice `json:"prices"`
	// Regular holds unit prices for the ordinary (pre-sale) price, either
	// stated ("Førpris 159,00 pr. kg") or computed from pre_price.
	Regular    []UnitPrice `json:"regular,omitempty"`
	MemberOnly bool        `json:"member_only,omitempty"`
	Multibuy   string      `json:"multibuy,omitempty"` // e.g. "3 for 20"
	// PiecesFixed is set when "N x size" in the text corrected a pieces=1
	// quantity from the API.
	PiecesFixed int `json:"pieces_fixed,omitempty"`
}

// Primary returns the best unit price for comparisons: weight and volume
// before washes/metres, pieces last.
func (a Analysis) Primary() (UnitPrice, bool) {
	for _, b := range []Base{KG, Liter, Wash, Meter1, Piece} {
		if p, ok := a.Get(b); ok {
			return p, true
		}
	}
	return UnitPrice{}, false
}

// Get returns the unit price for one base.
func (a Analysis) Get(b Base) (UnitPrice, bool) {
	for _, p := range a.Prices {
		if p.Base == b {
			return p, true
		}
	}
	return UnitPrice{}, false
}

// GetRegular returns the ordinary unit price for one base.
func (a Analysis) GetRegular(b Base) (UnitPrice, bool) {
	for _, p := range a.Regular {
		if p.Base == b {
			return p, true
		}
	}
	return UnitPrice{}, false
}

// tolerance for stated vs computed agreement. Stores round the printed
// price, and "ca." weights drift a little.
const tolerance = 0.03

// Analyze computes all unit prices for an offer.
func Analyze(in Input) Analysis {
	text := in.Heading + "\n" + in.Description
	var a Analysis

	stated := parseStated(in.Description)
	// The heading occasionally carries the unit price too.
	for _, s := range parseStated(in.Heading) {
		if !hasBase(stated, s.Base, s.pre) {
			stated = append(stated, s)
		}
	}
	current := statedCurrent(stated)

	opts := pieceOptions(text, in)
	chosen := opts[0]
	if len(current) > 0 {
		// Take the first interpretation of the quantity that agrees with
		// what the store printed.
	search:
		for _, o := range opts {
			for _, c := range computeFromQuantity(in.Price, in, o.from, o.to) {
				for _, s := range current {
					if s.Base == c.Base && agrees(s.Min, s.Max, c, s.from) {
						chosen = o
						break search
					}
				}
			}
		}
	}
	if chosen.from == opts[0].from {
		for _, o := range opts[1:] {
			if o.preferWithoutStated {
				chosen = o
				break
			}
		}
	}
	if chosen.fixed {
		a.PiecesFixed = int(chosen.from)
	}
	computed := computeFromQuantity(in.Price, in, chosen.from, chosen.to)
	soldByWeight := soldByWeightRe.MatchString(in.Description) || looseKgRe.MatchString(in.Description)
	a.Prices = reconcile(stated, false, computed, soldByWeight && isOneKg(in, chosen))

	if in.PrePrice > 0 {
		pre := computeFromQuantity(in.PrePrice, in, chosen.from, chosen.to)
		a.Regular = reconcile(stated, true, pre, false)
		// A regular price lower than the offer price is noise ("Førpris fra").
		a.Regular = filterRegular(a.Regular, a.Prices)
	} else {
		a.Regular = reconcile(stated, true, nil, false)
	}

	a.MemberOnly = memberRe.MatchString(text)
	if m := multibuyRe.FindStringSubmatch(text); m != nil {
		a.Multibuy = m[1] + " for " + strings.TrimSuffix(m[2], ",-")
	}
	return a
}

// pieceOption is one interpretation of how many pieces the price covers.
type pieceOption struct {
	from, to float64
	fixed    bool
	// preferWithoutStated: use this even when nothing printed confirms it
	// (an explicit "N x size" while the API said a single piece).
	preferWithoutStated bool
}

var (
	countRe        = regexp.MustCompile(`(?i)\b(\d{1,3})\s*(?:-\s*)?(?:stk|pk|pakn|pack|ruller|poser|bokser|flasker)\b`)
	soldByWeightRe = regexp.MustCompile(`(?i)(?:^|[\s.,/])pr\.?\s*kg\s*(?:$|[^\d\s:]|\s+[^\d\s])`)
	looseKgRe      = regexp.MustCompile(`(?i)løsvekt`)
)

func pieceOptions(text string, in Input) []pieceOption {
	opts := []pieceOption{{from: in.PiecesFrom, to: in.PiecesTo}}
	seen := map[float64]bool{in.PiecesFrom: true}
	add := func(n int, prefer bool) {
		f := float64(n)
		if n < 2 || seen[f] {
			return
		}
		seen[f] = true
		opts = append(opts, pieceOption{from: f, to: f, fixed: true, preferWithoutStated: prefer})
	}
	if n := multipackCount(text, in); n > 0 {
		add(n, in.PiecesFrom <= 1)
	}
	// "Telys 16 stk", "Toalettpapir 24pk": a pack priced as one piece.
	if strings.EqualFold(in.SIUnit, "pcs") && in.SizeFrom == 1 && in.SizeTo <= 1 {
		for _, m := range countRe.FindAllStringSubmatch(text, -1) {
			if n, err := strconv.Atoi(m[1]); err == nil {
				add(n, false)
			}
		}
	}
	return opts
}

// isOneKg reports whether the quantity is exactly 1 kg, i.e. the price is
// already a price per kg.
func isOneKg(in Input, o pieceOption) bool {
	if !strings.EqualFold(in.SIUnit, "kg") {
		return false
	}
	f := in.SIFactor
	if f <= 0 {
		f = 1
	}
	return math.Abs(in.SizeFrom*f*o.from-1) < 1e-9 && math.Abs(in.SizeTo*f*o.to-1) < 1e-9
}

// ---------------------------------------------------------------------------
// Stated unit prices

type statedPrice struct {
	Base Base
	Min  float64
	Max  float64
	pre  bool // belongs to the ordinary price ("Førpris ... pr. kg")
	from bool
}

// unitTokenRe finds "pr. kg", "pr kg", "/kg", "per liter", "pr. 100 g",
// "/100m", "pr. vask" ... The unit is group 1.
var unitTokenRe = regexp.MustCompile(`(?i)(?:\bpr\.?|\bper|/)\s*(100\s*g|100\s*ml|100\s*m|kg|kilo|hg|ltr|liter|l|dl|cl|stk|stykk|pose|boks|flaske|vask|meter|m)(?:\b|$)`)

// numberRe matches 12,50  12.50  1.299,00  39,-  and ranges 9,90-12,90,
// 87,38/97,08, 19,93–74,75.
const numPat = `\d{1,3}(?:\.\d{3})+(?:,\d+)?|\d+(?:[.,]\d+)?(?:,-)?`

var (
	numBeforeRe = regexp.MustCompile(`(?i)(` + numPat + `)(?:\s*[-–/]\s*(` + numPat + `))?\s*(?:kr\.?|nok)?\s*$`)
	numAfterRe  = regexp.MustCompile(`(?i)^\s*[:.]?\s*(fra\s+)?(?:kr\.?\s*)?(` + numPat + `)(?:\s*[-–/]\s*(` + numPat + `))?`)
	// Words that make the following number an ordinary/comparison price.
	preContextRe  = regexp.MustCompile(`(?i)(førpris|\bfør\b|original|ord\.?\s*pris|ordinær|veil\.?|ikke[- ]?medlem)\s*:?\s*(?:fra\s*)?(?:(?:` + numPat + `)\s*(?:kr\.?)?\s*\(\s*)?$`)
	fromContextRe = regexp.MustCompile(`(?i)\bfra\s*$`)
	// "pr. kg" inside a segment that started with "Førpris".
	segmentPreRe = regexp.MustCompile(`(?i)^\s*(førpris|ord\.?\s*pris|ordinær pris|veil\.? pris)`)
	segmentSplit = regexp.MustCompile(`\n|\s/\s|\|`)
)

func parseStated(desc string) []statedPrice {
	var out []statedPrice
	for _, seg := range segmentSplit.Split(desc, -1) {
		for _, sp := range parseSegment(seg) {
			// First mention wins: later ones are usually comparisons.
			if !hasBase(out, sp.Base, sp.pre) {
				out = append(out, sp)
			}
		}
	}
	return out
}

func parseSegment(seg string) []statedPrice {
	var out []statedPrice
	segIsPre := segmentPreRe.MatchString(seg)
	for _, loc := range unitTokenRe.FindAllStringSubmatchIndex(seg, -1) {
		unitWord := strings.ToLower(seg[loc[2]:loc[3]])
		base, mult, ok := baseFor(unitWord)
		if !ok {
			continue
		}
		before := seg[:loc[0]]
		after := seg[loc[1]:]

		var nums []string
		var numStart int
		afterFrom := false
		if m := numBeforeRe.FindStringSubmatchIndex(before); m != nil {
			nums = []string{before[m[2]:m[3]]}
			if m[4] >= 0 {
				nums = append(nums, before[m[4]:m[5]])
			}
			numStart = m[0]
			// "pr. kg" right after a weight like "1,2 kg" is not a price:
			// the regex demands the number be directly before the token,
			// so "1,2 kg, pr. kg" never matches here.
		} else if m := numAfterRe.FindStringSubmatch(after); m != nil {
			nums = []string{m[2]}
			if m[3] != "" {
				nums = append(nums, m[3])
			}
			numStart = loc[0]
			afterFrom = m[1] != ""
		} else {
			continue
		}
		lo, okLo := parseNumber(nums[0])
		if !okLo || lo <= 0 {
			continue
		}
		hi := lo
		if len(nums) == 2 {
			if v, ok := parseNumber(nums[1]); ok && v > 0 {
				hi = v
			}
		}
		if hi < lo {
			lo, hi = hi, lo
		}
		ctx := seg[:numStart]
		sp := statedPrice{
			Base: base,
			Min:  round2(lo * mult),
			Max:  round2(hi * mult),
			pre:  segIsPre || preContextRe.MatchString(ctx),
			from: afterFrom || fromContextRe.MatchString(ctx),
		}
		if !hasBase(out, sp.Base, sp.pre) {
			out = append(out, sp)
		}
	}
	return out
}

// baseFor maps a unit word to a base and the factor that converts a price
// per that unit into a price per base ("pr. hg 29,90" -> 299 kr/kg).
func baseFor(w string) (Base, float64, bool) {
	w = strings.Join(strings.Fields(w), "")
	switch w {
	case "kg", "kilo":
		return KG, 1, true
	case "hg", "100g":
		return KG, 10, true
	case "l", "ltr", "liter":
		return Liter, 1, true
	case "dl", "100ml":
		return Liter, 10, true
	case "cl":
		return Liter, 100, true
	case "stk", "stykk", "pose", "boks", "flaske":
		return Piece, 1, true
	case "vask":
		return Wash, 1, true
	case "100m":
		return Meter1, 1, true
	case "meter", "m":
		return Meter1, 100, true
	}
	return "", 0, false
}

func hasBase(list []statedPrice, b Base, pre bool) bool {
	for _, s := range list {
		if s.Base == b && s.pre == pre {
			return true
		}
	}
	return false
}

func statedCurrent(list []statedPrice) []statedPrice {
	var out []statedPrice
	for _, s := range list {
		if !s.pre {
			out = append(out, s)
		}
	}
	return out
}

// parseNumber handles Norwegian formatting.
func parseNumber(s string) (float64, bool) {
	s = strings.TrimSpace(s)
	s = strings.TrimSuffix(s, ",-")
	switch {
	case strings.Contains(s, ",") && strings.Contains(s, "."):
		s = strings.ReplaceAll(s, ".", "")
		s = strings.ReplaceAll(s, ",", ".")
	case strings.Contains(s, ","):
		s = strings.ReplaceAll(s, ",", ".")
	case strings.Count(s, ".") == 1:
		// "1.299" is a thousand separator, "17.50" and "3.2" are decimals.
		i := strings.Index(s, ".")
		if len(s)-i-1 == 3 && i <= 3 {
			s = strings.ReplaceAll(s, ".", "")
		}
	case strings.Count(s, ".") > 1:
		s = strings.ReplaceAll(s, ".", "")
	}
	v, err := strconv.ParseFloat(s, 64)
	return v, err == nil
}

// ---------------------------------------------------------------------------
// Computed unit prices

func computeFromQuantity(price float64, in Input, piecesFrom, piecesTo float64) []UnitPrice {
	if price <= 0 || in.SizeFrom <= 0 {
		return nil
	}
	if piecesFrom <= 0 {
		piecesFrom = 1
	}
	if piecesTo <= 0 {
		piecesTo = piecesFrom
	}
	sizeTo := in.SizeTo
	if sizeTo <= 0 {
		sizeTo = in.SizeFrom
	}
	factor := in.SIFactor
	if factor <= 0 {
		factor = 1
	}
	var base Base
	switch strings.ToLower(in.SIUnit) {
	case "kg":
		base = KG
	case "l":
		base = Liter
	case "pcs":
		base = Piece
	default:
		return nil
	}
	smallest := in.SizeFrom * factor * piecesFrom
	largest := sizeTo * factor * piecesTo
	if smallest <= 0 || largest <= 0 {
		return nil
	}
	lo, hi := price/largest, price/smallest
	return []UnitPrice{{Base: base, Min: round2(lo), Max: round2(hi), Source: Computed}}
}

// multipackRe finds "12 x 330 ml", "8X1,5L", "6 x 0,33 liter".
var multipackRe = regexp.MustCompile(`(?i)(\d{1,2})\s*[x×]\s*(\d+(?:[.,]\d+)?)\s*(g|kg|ml|cl|dl|l|liter)\b`)

// multipackCount returns N when the text says "N x size" and the size
// matches the API quantity.
func multipackCount(text string, in Input) int {
	if in.SizeFrom <= 0 {
		return 0
	}
	m := multipackRe.FindStringSubmatch(text)
	if m == nil {
		return 0
	}
	n, err := strconv.Atoi(m[1])
	if err != nil || n < 2 {
		return 0
	}
	size, ok := parseNumber(m[2])
	if !ok {
		return 0
	}
	var f float64
	switch strings.ToLower(m[3]) {
	case "g":
		f = 0.001
	case "kg", "l", "liter":
		f = 1
	case "ml":
		f = 0.001
	case "cl":
		f = 0.01
	case "dl":
		f = 0.1
	}
	inner := size * f
	apiInner := in.SizeFrom * in.SIFactor
	if in.SIFactor <= 0 {
		apiInner = in.SizeFrom
	}
	if apiInner <= 0 || math.Abs(inner-apiInner)/apiInner > 0.02 {
		return 0
	}
	return n
}

// ---------------------------------------------------------------------------

// implausibleRatio: a stated price this far from the computed one is a typo
// in the leaflet rather than drained weight or a member price.
const implausibleRatio = 5.0

func reconcile(stated []statedPrice, pre bool, computed []UnitPrice, pricePerKg bool) []UnitPrice {
	var out []UnitPrice
	used := map[Base]bool{}
	for _, s := range stated {
		if s.pre != pre || used[s.Base] {
			continue
		}
		used[s.Base] = true
		up := UnitPrice{Base: s.Base, Min: s.Min, Max: s.Max, Source: Stated, From: s.from}
		c, ok := find(computed, s.Base)
		if !ok {
			out = append(out, up)
			continue
		}
		ratio := s.Min / c.Min
		switch {
		case agrees(s.Min, s.Max, c, s.from):
			up.Source = Verified
			if s.from && c.Max > up.Max {
				up.Max = c.Max
			}
		case s.Base == KG && pricePerKg && ratio > 0.5 && ratio < 2:
			// "Hel. Pr kg / Skivet 249,00 pr kg": the price is per kg and
			// the stated one is a variant. Both are real.
			up = UnitPrice{Base: KG, Min: math.Min(s.Min, c.Min), Max: math.Max(s.Max, c.Max), Source: Verified}
		case s.from && s.Min <= c.Max*(1+tolerance):
			// "Fra 166,67/kg": lower bound across variants.
			up.Max = math.Max(c.Max, s.Max)
		case ratio > implausibleRatio || ratio < 1/implausibleRatio:
			up = c
			up.Mismatch = true
			up.AltMin, up.AltMax = s.Min, s.Max
		default:
			// Drained weight, member price or a wrong API quantity: the
			// printed price is the legally required one, keep it.
			up.Mismatch = true
			up.AltMin, up.AltMax = c.Min, c.Max
		}
		out = append(out, up)
	}
	for _, c := range computed {
		if !used[c.Base] {
			out = append(out, c)
		}
	}
	sort.SliceStable(out, func(i, j int) bool { return baseOrder(out[i].Base) < baseOrder(out[j].Base) })
	return out
}

func agrees(min, max float64, c UnitPrice, from bool) bool {
	if near(min, c.Min) || near(max, c.Max) || near(min, c.Max) || near(max, c.Min) {
		return true
	}
	// Ranges that overlap (variants of different sizes, or "Fra 125,00/kg").
	isRange := max-min > 0.0001 || c.Max-c.Min > 0.0001 || from
	return isRange && min <= c.Max*(1+tolerance) && c.Min <= max*(1+tolerance)
}

func near(a, b float64) bool {
	if a == 0 || b == 0 {
		return false
	}
	return math.Abs(a-b)/math.Max(a, b) <= tolerance
}

func find(list []UnitPrice, b Base) (UnitPrice, bool) {
	for _, p := range list {
		if p.Base == b {
			return p, true
		}
	}
	return UnitPrice{}, false
}

func filterRegular(regular, current []UnitPrice) []UnitPrice {
	var out []UnitPrice
	for _, r := range regular {
		c, ok := find(current, r.Base)
		if ok && r.Max < c.Min*(1-tolerance) {
			continue
		}
		out = append(out, r)
	}
	return out
}

func baseOrder(b Base) int {
	switch b {
	case KG:
		return 0
	case Liter:
		return 1
	case Wash:
		return 2
	case Meter1:
		return 3
	}
	return 4
}

var (
	memberRe   = regexp.MustCompile(`(?i)ikke[- ]?medlem|medlemspris|for medlemmer|medlemstilbud|kun medlem`)
	multibuyRe = regexp.MustCompile(`(?i)\b(\d)\s+for\s+(\d+(?:[.,]\d+)?)`)
)

func round2(v float64) float64 { return math.Round(v*100) / 100 }
