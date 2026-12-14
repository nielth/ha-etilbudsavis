package web

import (
	"fmt"
	"html"
	"html/template"
	"math"
	"sort"
	"strings"
	"time"

	"ha-etilbudsavis/internal/deals"
	"ha-etilbudsavis/internal/i18n"
	"ha-etilbudsavis/internal/match"
)

// Dealers keep one colour slot everywhere (colour follows the entity).
// Slot order is the validated categorical order; chains beyond eight fold
// into "Other".
var dealerSlots = map[string]int{
	"rema 1000": 1, "extra": 2, "kiwi": 3, "coop mega": 4, "meny": 5, "obs": 6, "spar": 7, "bunnpris": 8,
}

func slotFor(dealer string) int {
	if s, ok := dealerSlots[match.Normalize(dealer)]; ok {
		return s
	}
	return 0 // other
}

func seriesVar(slot int) string {
	if slot == 0 {
		return "var(--series-other)"
	}
	return fmt.Sprintf("var(--series-%d)", slot)
}

type legendItem struct {
	Name  string
	Color template.CSS
}

// PriceChart draws every observation as a horizontal segment over the
// days it ran, at its unit price, coloured by dealer, with the lowest,
// typical and target prices as reference lines.
func PriceChart(ev deals.Evaluation, now time.Time) (template.HTML, []legendItem) {
	// One mark per chain per leaflet week: its cheapest offer. This is the
	// basis the statistics use, and keeps busy products (56 ribbe offers
	// in one week) readable. The tables below list everything.
	best := map[string]deals.Observation{}
	for _, list := range [][]deals.Observation{ev.History, ev.Current, ev.Upcoming} {
		for _, o := range list {
			y, w := o.RunFrom.Local().ISOWeek()
			k := fmt.Sprintf("%s|%d-%02d", match.Normalize(o.Dealer), y, w)
			if prev, ok := best[k]; !ok || o.Value() < prev.Value() {
				best[k] = o
			}
		}
	}
	obs := make([]deals.Observation, 0, len(best))
	for _, o := range best {
		obs = append(obs, o)
	}
	if len(obs) == 0 {
		return template.HTML(`<p class="muted">No offers seen yet. History builds up from the first sync.</p>`), nil
	}
	const W, H = 960.0, 340.0
	const ml, mr, mt, mb = 64.0, 112.0, 30.0, 36.0
	pw, ph := W-ml-mr, H-mt-mb

	minT, maxT := obs[0].RunFrom, obs[0].RunTill
	minV, maxV := math.Inf(1), math.Inf(-1)
	for _, o := range obs {
		if o.RunFrom.Before(minT) {
			minT = o.RunFrom
		}
		if o.RunTill.After(maxT) {
			maxT = o.RunTill
		}
		minV = math.Min(minV, o.Value())
		maxV = math.Max(maxV, o.Value())
	}
	if now.After(maxT) {
		maxT = now
	}
	if ev.Product.TargetPrice > 0 {
		minV = math.Min(minV, ev.Product.TargetPrice)
		maxV = math.Max(maxV, ev.Product.TargetPrice)
	}
	if maxT.Sub(minT) < 21*24*time.Hour {
		minT = maxT.Add(-21 * 24 * time.Hour)
	}
	lo, hi, step := niceRange(minV, maxV)
	x := func(t time.Time) float64 { return ml + pw*float64(t.Sub(minT))/float64(maxT.Sub(minT)) }
	y := func(v float64) float64 { return mt + ph*(1-(v-lo)/(hi-lo)) }

	var b strings.Builder
	fmt.Fprintf(&b, `<svg class="chart" viewBox="0 0 %.0f %.0f" role="img" aria-label="%s">`, W, H,
		html.EscapeString(i18n.T("Unit price history for %s, %s", ev.Product.Name, ev.Label)))
	// grid + y ticks
	for v := lo; v <= hi+step/2; v += step {
		fmt.Fprintf(&b, `<line class="grid" x1="%.1f" x2="%.1f" y1="%.1f" y2="%.1f"/>`, ml, ml+pw, y(v), y(v))
		fmt.Fprintf(&b, `<text class="tick" x="%.1f" y="%.1f" text-anchor="end" dominant-baseline="middle">%s</text>`, ml-8, y(v), shortKr(v))
	}
	fmt.Fprintf(&b, `<text class="tick" x="%.1f" y="%.1f" text-anchor="start">%s</text>`, 4.0, 12.0, html.EscapeString(ev.Label))
	// x ticks: months, or weeks for short ranges
	for _, tk := range timeTicks(minT, maxT) {
		fmt.Fprintf(&b, `<text class="tick" x="%.1f" y="%.1f" text-anchor="middle">%s</text>`, x(tk.t), H-12, tk.label)
		fmt.Fprintf(&b, `<line class="tickmark" x1="%.1f" x2="%.1f" y1="%.1f" y2="%.1f"/>`, x(tk.t), x(tk.t), mt+ph, mt+ph+4)
	}
	fmt.Fprintf(&b, `<line class="axis" x1="%.1f" x2="%.1f" y1="%.1f" y2="%.1f"/>`, ml, ml+pw, mt+ph, mt+ph)
	// today
	fmt.Fprintf(&b, `<line class="today" x1="%.1f" x2="%.1f" y1="%.1f" y2="%.1f"/>`, x(now), x(now), mt, mt+ph)
	fmt.Fprintf(&b, `<text class="tick" x="%.1f" y="%.1f" text-anchor="middle">%s</text>`, x(now), mt-8, i18n.T("today"))

	// reference lines, labelled at the right edge
	type ref struct {
		v     float64
		cls   string
		label string
	}
	var refs []ref
	if ev.Stats.Lowest != nil {
		refs = append(refs, ref{ev.Stats.Lowest.Value(), "ref-low", i18n.T("lowest") + " " + deals.FormatKr(ev.Stats.Lowest.Value())})
	}
	if ev.Stats.Median > 0 && ev.Stats.Weeks >= 2 {
		refs = append(refs, ref{ev.Stats.Median, "ref-med", i18n.T("typical") + " " + deals.FormatKr(ev.Stats.Median)})
	}
	if ev.Product.TargetPrice > 0 {
		refs = append(refs, ref{ev.Product.TargetPrice, "ref-target", i18n.T("target") + " " + deals.FormatKr(ev.Product.TargetPrice)})
	}
	sort.Slice(refs, func(i, j int) bool { return refs[i].v > refs[j].v })
	lastLabelY := -100.0
	for _, r := range refs {
		yy := y(r.v)
		fmt.Fprintf(&b, `<line class="%s" x1="%.1f" x2="%.1f" y1="%.1f" y2="%.1f"/>`, r.cls, ml, ml+pw, yy, yy)
		ly := math.Max(yy, lastLabelY+14) // avoid label collisions
		fmt.Fprintf(&b, `<text class="reflabel" x="%.1f" y="%.1f" dominant-baseline="middle">%s</text>`, ml+pw+8, ly, r.label)
		lastLabelY = ly
	}

	// marks: segment + start dot, with a larger invisible hit target
	sort.SliceStable(obs, func(i, j int) bool { return obs[i].Value() > obs[j].Value() }) // cheapest drawn on top
	seen := map[int]string{}
	for _, o := range obs {
		slot := slotFor(o.Dealer)
		seen[slot] = o.Dealer
		x1, x2, yy := x(o.RunFrom), x(o.RunTill), y(o.Value())
		if x2-x1 < 3 {
			x2 = x1 + 3
		}
		col := seriesVar(slot)
		tip := fmt.Sprintf("%s|%s|%s %s|%s kr|%s – %s|%s", o.Dealer, o.Heading, deals.FormatKr(o.Value()), ev.Label,
			deals.FormatKr(o.Price), i18n.Date(o.RunFrom, false), i18n.Date(o.RunTill, true), i18n.T(string(o.Unit.Source)))
		fmt.Fprintf(&b, `<g class="mark" data-tip="%s">`, html.EscapeString(tip))
		fmt.Fprintf(&b, `<rect class="hit" x="%.1f" y="%.1f" width="%.1f" height="16"/>`, x1-6, yy-8, x2-x1+12)
		fmt.Fprintf(&b, `<line x1="%.1f" x2="%.1f" y1="%.1f" y2="%.1f" stroke="%s" class="seg"/>`, x1, x2, yy, yy, col)
		fmt.Fprintf(&b, `<circle cx="%.1f" cy="%.1f" r="4" fill="%s" class="dot"/>`, x1, yy, col)
		if o.Unit.Max > o.Unit.Min+0.01 {
			// variant range: thin whisker up to the max
			ymax := y(math.Min(o.Unit.Max, hi))
			fmt.Fprintf(&b, `<line x1="%.1f" x2="%.1f" y1="%.1f" y2="%.1f" stroke="%s" class="whisker"/>`, x1, x1, yy, ymax, col)
		}
		b.WriteString(`</g>`)
	}
	b.WriteString(`</svg>`)

	var legend []legendItem
	for slot := 1; slot <= 8; slot++ {
		if name, ok := seen[slot]; ok {
			legend = append(legend, legendItem{Name: name, Color: template.CSS(seriesVar(slot))})
		}
	}
	if _, ok := seen[0]; ok {
		legend = append(legend, legendItem{Name: i18n.T("Other chains"), Color: template.CSS(seriesVar(0))})
	}
	return template.HTML(b.String()), legend
}

// Sparkline: lowest unit price per past sale week, ending with today's
// best offer. One series, no legend. Empty without history.
func Sparkline(ev deals.Evaluation) template.HTML {
	type pt struct {
		t time.Time
		v float64
	}
	byWeek := map[string]pt{}
	for _, o := range ev.History {
		yy, w := o.RunFrom.Local().ISOWeek()
		k := fmt.Sprintf("%d-%02d", yy, w)
		if p, ok := byWeek[k]; !ok || o.Value() < p.v {
			byWeek[k] = pt{o.RunFrom, o.Value()}
		}
	}
	if len(byWeek) == 0 {
		return ""
	}
	var pts []pt
	for _, p := range byWeek {
		pts = append(pts, p)
	}
	sort.Slice(pts, func(i, j int) bool { return pts[i].t.Before(pts[j].t) })
	if ev.Best != nil {
		pts = append(pts, pt{ev.Best.RunFrom, ev.Best.Value()})
	}
	if len(pts) < 2 {
		return ""
	}
	const W, H, pad = 120.0, 28.0, 4.0
	minV, maxV := pts[0].v, pts[0].v
	for _, p := range pts {
		minV, maxV = math.Min(minV, p.v), math.Max(maxV, p.v)
	}
	if maxV-minV < 0.01 {
		maxV = minV + 1
	}
	var d strings.Builder
	for i, p := range pts {
		xx := pad + (W-2*pad)*float64(i)/float64(len(pts)-1)
		yy := pad + (H-2*pad)*(1-(p.v-minV)/(maxV-minV))
		if i == 0 {
			fmt.Fprintf(&d, "M%.1f %.1f", xx, yy)
		} else {
			fmt.Fprintf(&d, " L%.1f %.1f", xx, yy)
		}
	}
	last := pts[len(pts)-1]
	ly := pad + (H-2*pad)*(1-(last.v-minV)/(maxV-minV))
	return template.HTML(fmt.Sprintf(`<svg class="spark" viewBox="0 0 %.0f %.0f" aria-hidden="true"><path d="%s"/><circle cx="%.1f" cy="%.1f" r="3"/></svg>`,
		W, H, d.String(), W-pad, ly))
}

func niceRange(minV, maxV float64) (lo, hi, step float64) {
	if maxV-minV < 1e-9 {
		minV, maxV = minV*0.9, maxV*1.1+1
	}
	span := maxV - minV
	raw := span / 5
	mag := math.Pow(10, math.Floor(math.Log10(raw)))
	for _, m := range []float64{1, 2, 2.5, 5, 10} {
		if raw <= m*mag {
			step = m * mag
			break
		}
	}
	lo = math.Floor(minV/step) * step
	if minV-lo < step*0.25 {
		lo -= step
	}
	if lo < 0 {
		lo = 0
	}
	hi = math.Ceil(maxV/step) * step
	if hi-maxV < step*0.25 {
		hi += step
	}
	return lo, hi, step
}

type tick struct {
	t     time.Time
	label string
}

func timeTicks(from, to time.Time) []tick {
	var out []tick
	span := to.Sub(from)
	if span < 70*24*time.Hour {
		// Mondays
		t := time.Date(from.Year(), from.Month(), from.Day(), 0, 0, 0, 0, time.Local)
		for t.Weekday() != time.Monday {
			t = t.AddDate(0, 0, 1)
		}
		every := 1
		if span > 35*24*time.Hour {
			every = 2
		}
		for i := 0; t.Before(to); t, i = t.AddDate(0, 0, 7), i+1 {
			if i%every == 0 {
				_, w := t.ISOWeek()
				out = append(out, tick{t, i18n.T("w%d", w)})
			}
		}
		return out
	}
	t := time.Date(from.Year(), from.Month(), 1, 0, 0, 0, 0, time.Local).AddDate(0, 1, 0)
	every := 1
	if span > 400*24*time.Hour {
		every = 3
	}
	for i := 0; t.Before(to); t, i = t.AddDate(0, 1, 0), i+1 {
		if i%every == 0 {
			label := i18n.Month(t)
			if t.Month() == time.January {
				label += t.Format(" 2006")
			}
			out = append(out, tick{t, label})
		}
	}
	return out
}

func shortKr(v float64) string {
	if v == math.Trunc(v) {
		return fmt.Sprintf("%.0f", v)
	}
	return strings.Replace(fmt.Sprintf("%.1f", v), ".", ",", 1)
}
