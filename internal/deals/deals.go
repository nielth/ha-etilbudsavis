// Package deals answers "is this a good price?" for a product by comparing
// current offers' unit prices against every sale price seen before.
//
// Package prices lie (150 kr for 1 kg one week, 150 kr for 500 g the next,
// both "on sale"), so everything here is in kr per the product's base unit.
package deals

import (
	"context"
	"fmt"
	"math"
	"sort"
	"strings"
	"time"

	"ha-etilbudsavis/internal/i18n"
	"ha-etilbudsavis/internal/match"
	"ha-etilbudsavis/internal/store"
	"ha-etilbudsavis/internal/unitprice"
)

type Rating string

const (
	Excellent Rating = "excellent" // at or below the lowest seen, or below target
	Good      Rating = "good"      // below the typical sale price
	Average   Rating = "average"   // around the typical sale price
	Poor      Rating = "poor"      // more than usual: wait
	Unknown   Rating = "unknown"   // too little history to judge
	NoOffer   Rating = "none"      // nothing on offer now
)

// Rank orders ratings, higher is better.
func (r Rating) Rank() int {
	switch r {
	case Excellent:
		return 4
	case Good:
		return 3
	case Average:
		return 2
	case Unknown:
		return 1
	}
	return 0
}

// Config tunes the rating.
type Config struct {
	// Lookback limits history used for statistics.
	Lookback time.Duration
	// ExcellentTolerance: within this fraction of the lowest seen counts
	// as matching it (0.03 = 3%).
	ExcellentTolerance float64
	// AverageMargin: up to median × (1+margin) is "average".
	AverageMargin float64
	// MinHistory: past sale weeks needed before rating against history.
	MinHistory int
}

func DefaultConfig() Config {
	return Config{Lookback: 365 * 24 * time.Hour, ExcellentTolerance: 0.03, AverageMargin: 0.10, MinHistory: 2}
}

// Observation is one offer seen for a product, priced in the product base.
type Observation struct {
	OfferID     string               `json:"offer_id"`
	Dealer      string               `json:"dealer"`
	Heading     string               `json:"heading"`
	Label       string               `json:"label,omitempty"` // brand and size, from the Claude check
	Description string               `json:"description,omitempty"`
	Price       float64              `json:"price"`
	PrePrice    float64              `json:"pre_price,omitempty"`
	Unit        unitprice.UnitPrice  `json:"unit_price"`
	Regular     *unitprice.UnitPrice `json:"regular_unit_price,omitempty"`
	RunFrom     time.Time            `json:"run_from"`
	RunTill     time.Time            `json:"run_till"`
	MemberOnly  bool                 `json:"member_only,omitempty"`
	Multibuy    string               `json:"multibuy,omitempty"`
	Image       string               `json:"image,omitempty"`
	PageImage   string               `json:"page_image,omitempty"`  // the whole leaflet page
	Leaflet     string               `json:"leaflet_url,omitempty"` // the leaflet on etilbudsavis.no
}

// Value is the unit price used for comparisons: the lower bound, which
// is what you pay when picking the best-value variant.
func (o Observation) Value() float64 { return o.Unit.Min }

// Stats summarise past sale prices (excluding offers running now).
type Stats struct {
	Weeks        int          `json:"weeks"` // distinct dealer-weeks seen
	Lowest       *Observation `json:"lowest,omitempty"`
	Highest      *Observation `json:"highest,omitempty"`
	Median       float64      `json:"median,omitempty"`
	P25          float64      `json:"p25,omitempty"`
	RegularPrice float64      `json:"regular_price,omitempty"` // typical non-sale kr/unit
	Since        time.Time    `json:"since,omitempty"`
}

// Evaluation is the verdict for one product at one point in time.
type Evaluation struct {
	Product  store.Product  `json:"product"`
	Base     unitprice.Base `json:"base"`
	Label    string         `json:"unit_label"`
	Best     *Observation   `json:"best,omitempty"`
	Current  []Observation  `json:"current"`
	Upcoming []Observation  `json:"upcoming,omitempty"`
	History  []Observation  `json:"history"` // past, newest first
	Stats    Stats          `json:"stats"`
	Rating   Rating         `json:"rating"`
	// VsLowestPct: best now vs lowest seen before, in percent (+10 = 10%
	// more expensive than the record).
	VsLowestPct *float64 `json:"vs_lowest_pct,omitempty"`
	VsMedianPct *float64 `json:"vs_median_pct,omitempty"`
	// SavingPct vs the typical regular price.
	SavingPct *float64 `json:"saving_pct,omitempty"`
	Advice    string   `json:"advice"`
}

// Observe extracts matching observations from offers. checks holds
// Claude's verdicts by store.OfferCheckKey (nil when not used): an offer
// it rejected is skipped, and the package size it read replaces a unit
// price that the leaflet did not confirm.
func Observe(p store.Product, c *match.Compiled, offers []store.Offer, checks map[string]store.OfferCheck) []Observation {
	var out []Observation
	seen := map[string]bool{}
	for _, o := range offers {
		cand := match.Candidate{Heading: o.Heading, Description: o.Description, Dealer: o.DealerName, Prices: o.Analysis.Prices}
		ck, checked := checks[store.OfferCheckKey(p, o)]
		if checked {
			if !ck.Match {
				continue
			}
			if up, ok := o.Analysis.Get(c.Rule.Base); ck.Quantity > 0 && (!ok || up.Source != unitprice.Verified) {
				v := round2(o.Price / ck.Quantity)
				cand.Prices = []unitprice.UnitPrice{{Base: c.Rule.Base, Min: v, Max: v, Source: unitprice.Checked}}
			}
		}
		up, ok := c.Match(cand)
		if !ok {
			continue
		}
		// The same offer often appears in several catalogs of one chain.
		key := fmt.Sprintf("%s|%s|%s|%.2f", match.Normalize(o.DealerName), o.RunFrom.Format("2006-01-02"), match.Normalize(o.Heading), up.Min)
		if seen[key] {
			continue
		}
		seen[key] = true
		obs := Observation{
			OfferID: o.ID, Dealer: o.DealerName, Heading: o.Heading, Label: ck.Label, Description: o.Description, Price: o.Price,
			PrePrice: o.PrePrice, Unit: up, RunFrom: o.RunFrom, RunTill: o.RunTill,
			MemberOnly: o.Analysis.MemberOnly, Multibuy: o.Analysis.Multibuy, Image: o.Image,
			PageImage: o.PageImage, Leaflet: o.LeafletURL(),
		}
		if r, ok := o.Analysis.GetRegular(c.Rule.Base); ok {
			obs.Regular = &r
		}
		out = append(out, obs)
	}
	return out
}

// Evaluate rates a product given its observations.
func Evaluate(p store.Product, obs []Observation, now time.Time, cfg Config) Evaluation {
	ev := Evaluation{Product: p, Base: p.Rule.Base, Label: p.Rule.Base.Label(), Current: []Observation{}, History: []Observation{}}
	since := now.Add(-cfg.Lookback)
	for _, o := range obs {
		switch {
		case o.RunTill.Before(since):
			continue
		case o.RunFrom.After(now):
			ev.Upcoming = append(ev.Upcoming, o)
		case now.Before(o.RunTill):
			ev.Current = append(ev.Current, o)
		default:
			ev.History = append(ev.History, o)
		}
	}
	byValue := func(list []Observation) {
		sort.SliceStable(list, func(i, j int) bool { return list[i].Value() < list[j].Value() })
	}
	byValue(ev.Current)
	byValue(ev.Upcoming)
	sort.SliceStable(ev.History, func(i, j int) bool { return ev.History[i].RunFrom.After(ev.History[j].RunFrom) })
	ev.Stats = stats(ev.History, ev.Current, ev.Upcoming)

	switch {
	case len(ev.Current) > 0:
		b := ev.Current[0]
		ev.Best = &b
	case len(ev.Upcoming) > 0:
		b := ev.Upcoming[0]
		ev.Best = &b
	}
	rate(&ev, now, cfg)
	return ev
}

func stats(history, current, upcoming []Observation) Stats {
	var st Stats
	// One value per dealer-week: a chain that runs the same price in two
	// leaflets should not double its weight.
	type key struct {
		dealer string
		week   string
	}
	best := map[key]Observation{}
	for _, o := range history {
		y, w := o.RunFrom.Local().ISOWeek()
		k := key{match.Normalize(o.Dealer), fmt.Sprintf("%d-%02d", y, w)}
		if prev, ok := best[k]; !ok || o.Value() < prev.Value() {
			best[k] = o
		}
	}
	var values []float64
	for _, o := range best {
		values = append(values, o.Value())
		if st.Lowest == nil || o.Value() < st.Lowest.Value() || (o.Value() == st.Lowest.Value() && o.RunFrom.After(st.Lowest.RunFrom)) {
			c := o
			st.Lowest = &c
		}
		if st.Highest == nil || o.Value() > st.Highest.Value() {
			c := o
			st.Highest = &c
		}
		if st.Since.IsZero() || o.RunFrom.Before(st.Since) {
			st.Since = o.RunFrom
		}
	}
	st.Weeks = len(values)
	sort.Float64s(values)
	st.Median = round2(quantile(values, 0.5))
	st.P25 = round2(quantile(values, 0.25))

	// Typical regular price from all offers that state one (incl. now).
	var regular []float64
	for _, list := range [][]Observation{history, current, upcoming} {
		for _, o := range list {
			if o.Regular != nil && o.Regular.Min > 0 {
				regular = append(regular, o.Regular.Min)
			}
		}
	}
	sort.Float64s(regular)
	st.RegularPrice = round2(quantile(regular, 0.5))
	return st
}

func rate(ev *Evaluation, now time.Time, cfg Config) {
	unit := ev.Label
	if ev.Best == nil {
		ev.Rating = NoOffer
		if ev.Stats.Lowest != nil {
			l := ev.Stats.Lowest
			ev.Advice = T("Not on offer now. Lowest seen: %s %s at %s (%s).", kr(l.Value()), unit, l.Dealer, weekLabel(l.RunFrom))
		} else {
			ev.Advice = T("Not on offer now, and not seen on offer yet.")
		}
		return
	}
	b := ev.Best
	v := b.Value()
	when := ""
	if b.RunFrom.After(now) {
		when = T(" from %s", i18n.Day(b.RunFrom))
	}
	where := T("%s %s at %s%s", kr(v), unit, b.Dealer, when)

	if st := ev.Stats; st.Lowest != nil {
		d := pct(v, st.Lowest.Value())
		ev.VsLowestPct = &d
		if st.Median > 0 {
			m := pct(v, st.Median)
			ev.VsMedianPct = &m
		}
	}
	if ev.Stats.RegularPrice > 0 {
		s := -pct(v, ev.Stats.RegularPrice)
		ev.SavingPct = &s
	}
	target := ev.Product.TargetPrice
	st := ev.Stats

	switch {
	case target > 0 && v <= target:
		ev.Rating = Excellent
		ev.Advice = T("Buy: %s is at or below your target of %s %s.", where, kr(target), unit)
	case st.Weeks < cfg.MinHistory || st.Lowest == nil:
		ev.Rating = Unknown
		ev.Advice = T("%s. Not enough history yet to judge (%d earlier sale weeks).", where, st.Weeks)
		if len(ev.Current) > 1 {
			ev.Advice += T(" Cheapest of %d current offers.", len(ev.Current))
		}
	case v <= st.Lowest.Value()*(1+cfg.ExcellentTolerance):
		ev.Rating = Excellent
		if v < st.Lowest.Value()*(1-0.005) {
			ev.Advice = T("Buy and stock up: %s is a new low (previous low %s %s at %s, %s).",
				where, kr(st.Lowest.Value()), unit, st.Lowest.Dealer, weekLabel(st.Lowest.RunFrom))
		} else {
			ev.Advice = T("Buy and stock up: %s matches the lowest seen in %d sale weeks.", where, st.Weeks)
		}
	case v <= st.Median:
		ev.Rating = Good
		ev.Advice = T("Good: %s is below the typical sale price of %s %s. Lowest seen %s %s at %s (%s).",
			where, kr(st.Median), unit, kr(st.Lowest.Value()), unit, st.Lowest.Dealer, weekLabel(st.Lowest.RunFrom))
	case v <= st.Median*(1+cfg.AverageMargin):
		ev.Rating = Average
		ev.Advice = T("Average: %s is about the typical sale price (%s %s). It has been %s %s at %s (%s).",
			where, kr(st.Median), unit, kr(st.Lowest.Value()), unit, st.Lowest.Dealer, weekLabel(st.Lowest.RunFrom))
	default:
		ev.Rating = Poor
		ev.Advice = T("Wait: %s is %.0f%% above the lowest sale price. It was %s %s at %s (%s); typical sale price is %s %s.",
			where, pct(v, st.Lowest.Value()), kr(st.Lowest.Value()), unit, st.Lowest.Dealer, weekLabel(st.Lowest.RunFrom), kr(st.Median), unit)
	}
	if b.MemberOnly {
		ev.Advice += T(" Member price.")
	}
	if b.Unit.Mismatch {
		ev.Advice += T(" Note: printed and computed unit prices disagree (drained weight, member price, or leaflet error).")
	}
}

// Engine loads offers from the store and evaluates products.
type Engine struct {
	Store  *store.Store
	Config Config
}

// EvaluateProduct evaluates one product now.
func (e *Engine) EvaluateProduct(ctx context.Context, p store.Product, now time.Time) (Evaluation, error) {
	c := match.Compile(p.Rule)
	offers, err := e.Store.OffersWithHeadingKeywords(ctx, c.Keywords(), now.Add(-e.Config.Lookback))
	if err != nil {
		return Evaluation{}, err
	}
	var checks map[string]store.OfferCheck
	if p.ID != 0 {
		if checks, err = e.Store.OfferChecks(ctx, p.ID); err != nil {
			return Evaluation{}, err
		}
	}
	return Evaluate(p, Observe(p, c, offers, checks), now, e.Config), nil
}

// EvaluateAll evaluates every product.
func (e *Engine) EvaluateAll(ctx context.Context, now time.Time) ([]Evaluation, error) {
	products, err := e.Store.Products(ctx)
	if err != nil {
		return nil, err
	}
	out := make([]Evaluation, 0, len(products))
	for _, p := range products {
		ev, err := e.EvaluateProduct(ctx, p, now)
		if err != nil {
			return nil, fmt.Errorf("%s: %w", p.Name, err)
		}
		out = append(out, ev)
	}
	return out, nil
}

// Preview shows what a rule would match without saving a product.
func (e *Engine) Preview(ctx context.Context, rule match.Rule, now time.Time) (Evaluation, error) {
	return e.EvaluateProduct(ctx, store.Product{Name: "preview", Rule: rule}, now)
}

// --- helpers ---------------------------------------------------------------

func quantile(sorted []float64, q float64) float64 {
	if len(sorted) == 0 {
		return 0
	}
	pos := q * float64(len(sorted)-1)
	lo := int(math.Floor(pos))
	hi := int(math.Ceil(pos))
	if lo == hi {
		return sorted[lo]
	}
	return sorted[lo] + (sorted[hi]-sorted[lo])*(pos-float64(lo))
}

func pct(v, ref float64) float64 {
	if ref == 0 {
		return 0
	}
	return math.Round((v/ref-1)*1000) / 10
}

func round2(v float64) float64 { return math.Round(v*100) / 100 }

// kr formats 1234.5 as "1 234,50".
func kr(v float64) string { return FormatKr(v) }

// FormatKr formats a price the Norwegian way: "1 234,50".
func FormatKr(v float64) string {
	s := fmt.Sprintf("%.2f", v)
	intPart, dec, _ := strings.Cut(s, ".")
	neg := strings.HasPrefix(intPart, "-")
	intPart = strings.TrimPrefix(intPart, "-")
	var b strings.Builder
	for i, r := range intPart {
		if i > 0 && (len(intPart)-i)%3 == 0 {
			b.WriteRune(' ')
		}
		b.WriteRune(r)
	}
	out := b.String() + "," + dec
	if neg {
		out = "-" + out
	}
	return out
}

func weekLabel(t time.Time) string { return i18n.Week(t) }

// T is i18n.T, short for the advice texts.
var T = i18n.T

// Label is the user-facing name of a rating ("Buy", "Wait", ...).
func (r Rating) Label() string {
	switch r {
	case Excellent:
		return T("Buy")
	case Good:
		return T("Good")
	case Average:
		return T("Average")
	case Poor:
		return T("Wait")
	case Unknown:
		return T("New")
	}
	return T("No offer")
}
