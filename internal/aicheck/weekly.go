package aicheck

import (
	"context"
	"encoding/json"
	"fmt"
	"math"
	"regexp"
	"strconv"
	"strings"
	"time"

	"github.com/anthropics/anthropic-sdk-go/v2"

	"ha-etilbudsavis/internal/deals"
	"ha-etilbudsavis/internal/i18n"
	"ha-etilbudsavis/internal/pantry"
	"ha-etilbudsavis/internal/store"
)

// Pick is one product Claude thinks is worth buying this week.
type Pick struct {
	Emoji     string  `json:"emoji,omitempty"`
	Product   string  `json:"product"`
	Dealer    string  `json:"dealer"`
	UnitPrice float64 `json:"unit_price"`
	Buy       string  `json:"buy"`
	Reason    string  `json:"reason"`
}

// Digest is the weekly notification.
type Digest struct {
	Title   string `json:"title"`
	Message string `json:"message"`
	Picks   []Pick `json:"picks"`
}

const weeklySystem = `You write the weekly grocery notification for a household, from this week's leaflet offers.

You get every product the household tracks: this week's offers (unit prices are comparable, package prices are not), the price history (lowest sale price seen, typical sale price, how many sale weeks), the computed rating, what they have at home, and their preferences.

Pick only what is worth buying THIS week, and say how much:
- A price at or near the lowest seen, or clearly below the typical sale price, is worth it. With little history, judge by the gap to the other stores this week and to the regular price, and be careful.
- Low or empty stock makes a normal price worth taking; plenty at home makes even a good price skippable.
- Stock up only on what keeps (frozen, dry goods, long shelf life), up to the target stock. Fresh food: only what is needed.
- Follow likes, dislikes, allergies and favourite stores.
- Skip everything else. Zero picks is a fine answer.

Write in %s. Each pick becomes its own phone notification: the title (emoji, product, unit price, store) is made from your fields, and the text is "buy" then "reason". So:
- emoji: one fitting emoji.
- buy: how much and which variant (brand and size from the offer), short, e.g. "Kjøp 2 × Tine meierismør 500 g." or "Kjøp 1 (du er tom)."
- reason: one short sentence on why it is worth it now, e.g. "Laveste pris sett på 3 mnd." No price or store (they are in the title).
Picks best first, at most 6. Also write title (e.g. "Ukens kjøp (3)") and message (one line per pick) as a summary for Home Assistant.
Use only numbers that appear in the data (prices with two decimals and a comma, as given); never compute new prices or savings in kroner. No greeting, no sign-off.`

var weeklySchema = map[string]any{
	"type": "object",
	"properties": map[string]any{
		"title":   map[string]any{"type": "string"},
		"message": map[string]any{"type": "string"},
		"picks": map[string]any{
			"type": "array",
			"items": map[string]any{
				"type": "object",
				"properties": map[string]any{
					"emoji":      map[string]any{"type": "string"},
					"product":    map[string]any{"type": "string"},
					"dealer":     map[string]any{"type": "string"},
					"unit_price": map[string]any{"type": "number"},
					"buy":        map[string]any{"type": "string"},
					"reason":     map[string]any{"type": "string"},
				},
				"required":             []string{"emoji", "product", "dealer", "unit_price", "buy", "reason"},
				"additionalProperties": false,
			},
		},
	},
	"required":             []string{"title", "message", "picks"},
	"additionalProperties": false,
}

type weekOffer struct {
	Dealer    string  `json:"store"`
	Heading   string  `json:"offer"`
	Price     string  `json:"package_price_kr"`
	UnitPrice string  `json:"unit_price"`
	Till      string  `json:"valid_till"`
	Member    bool    `json:"member_price,omitempty"`
	Multibuy  string  `json:"multibuy,omitempty"`
	value     float64 // unexported: for checking picks
}

type weekProduct struct {
	Name        string      `json:"product"`
	Category    string      `json:"category,omitempty"`
	Notes       string      `json:"notes,omitempty"`
	Unit        string      `json:"unit"`
	Offers      []weekOffer `json:"offers_this_week"`
	Rating      string      `json:"rating"`
	Advice      string      `json:"computed_advice"`
	Lowest      string      `json:"lowest_sale_price_seen,omitempty"`
	Typical     string      `json:"typical_sale_price,omitempty"`
	Regular     string      `json:"typical_regular_price,omitempty"`
	SaleWeeks   int         `json:"sale_weeks_seen"`
	TargetPrice string      `json:"target_price,omitempty"`
	Stock       string      `json:"at_home"`
	MinStock    string      `json:"min_stock,omitempty"`
	TargetStock string      `json:"target_stock,omitempty"`
	StockLow    bool        `json:"stock_low,omitempty"`
	ShelfLife   int         `json:"shelf_life_days,omitempty"`
	Location    string      `json:"stored_in,omitempty"`
	Liked       int         `json:"liked,omitempty"`
}

// Weekly asks Claude which products are worth buying this week and to
// write the notification. Watched products only. The answer is checked: a
// pick must name a product and an offer it was given, and every number in
// the message must come from the data; otherwise an error is returned and
// the caller falls back to the rule-based digest.
func (c *Checker) Weekly(ctx context.Context, evs []deals.Evaluation, stock map[int64]pantry.StockLevel,
	prefs []store.Preference, now time.Time) (Digest, error) {
	var products []weekProduct
	for _, ev := range evs {
		if !ev.Product.Watch {
			continue
		}
		products = append(products, weekInput(ev, stock[ev.Product.ID]))
	}
	if len(products) == 0 {
		return Digest{}, nil
	}
	type prefIn struct {
		Kind    string `json:"kind"`
		Subject string `json:"subject"`
		Note    string `json:"note,omitempty"`
	}
	in := struct {
		Today    string        `json:"today"`
		Products []weekProduct `json:"products"`
		Prefs    []prefIn      `json:"preferences,omitempty"`
	}{Today: i18n.Date(now, true), Products: products}
	for _, p := range prefs {
		in.Prefs = append(in.Prefs, prefIn{Kind: p.Kind, Subject: p.Subject, Note: p.Note})
	}
	body, err := json.Marshal(in)
	if err != nil {
		return Digest{}, err
	}
	lang := "Norwegian (bokmål)"
	if i18n.Current() == i18n.EN {
		lang = "English"
	}
	resp, err := c.Client.Messages.New(ctx, anthropic.MessageNewParams{
		Model:     c.Model,
		MaxTokens: 8000,
		System:    []anthropic.TextBlockParam{{Text: fmt.Sprintf(weeklySystem, lang)}},
		OutputConfig: anthropic.OutputConfigParam{
			Effort: anthropic.OutputConfigEffortMedium,
			Format: anthropic.JSONOutputFormatParam{Schema: weeklySchema},
		},
		Messages: []anthropic.MessageParam{anthropic.NewUserMessage(anthropic.NewTextBlock(string(body)))},
	})
	if err != nil {
		return Digest{}, err
	}
	if resp.StopReason != anthropic.StopReasonEndTurn {
		return Digest{}, fmt.Errorf("claude stopped early: %s", resp.StopReason)
	}
	var text strings.Builder
	for _, block := range resp.Content {
		if t, ok := block.AsAny().(anthropic.TextBlock); ok {
			text.WriteString(t.Text)
		}
	}
	var d Digest
	if err := json.Unmarshal([]byte(text.String()), &d); err != nil {
		return Digest{}, fmt.Errorf("parse answer: %w", err)
	}
	d.Title, d.Message = strings.TrimSpace(d.Title), strings.TrimSpace(d.Message)
	if err := checkDigest(d, products, string(body)); err != nil {
		return Digest{}, err
	}
	return d, nil
}

func weekInput(ev deals.Evaluation, lv pantry.StockLevel) weekProduct {
	unit := ev.Label
	price := func(v float64) string { return deals.FormatKr(v) + " " + unit }
	p := weekProduct{Name: ev.Product.Name, Category: ev.Product.Category, Notes: ev.Product.Notes, Unit: unit,
		Rating: string(ev.Rating), Advice: ev.Advice, SaleWeeks: ev.Stats.Weeks, ShelfLife: ev.Product.ShelfLifeDays,
		Location: ev.Product.DefaultLocation, Liked: ev.Product.Rating, StockLow: lv.Low,
		Stock: trim(lv.Quantity) + " " + ev.Product.StockUnit}
	for _, o := range ev.Current {
		name := o.Heading
		if o.Label != "" {
			name = o.Label
		}
		p.Offers = append(p.Offers, weekOffer{Dealer: o.Dealer, Heading: name, Price: deals.FormatKr(o.Price) + " kr",
			UnitPrice: price(o.Value()), Till: i18n.Day(o.RunTill), Member: o.MemberOnly, Multibuy: o.Multibuy, value: o.Value()})
	}
	if l := ev.Stats.Lowest; l != nil {
		p.Lowest = fmt.Sprintf("%s (%s, %s)", price(l.Value()), l.Dealer, i18n.Date(l.RunFrom, true))
	}
	if ev.Stats.Median > 0 {
		p.Typical = price(ev.Stats.Median)
	}
	if ev.Stats.RegularPrice > 0 {
		p.Regular = price(ev.Stats.RegularPrice)
	}
	if ev.Product.TargetPrice > 0 {
		p.TargetPrice = price(ev.Product.TargetPrice)
	}
	if ev.Product.MinStock > 0 {
		p.MinStock = trim(ev.Product.MinStock) + " " + ev.Product.StockUnit
	}
	if ev.Product.TargetStock > 0 {
		p.TargetStock = trim(ev.Product.TargetStock) + " " + ev.Product.StockUnit
	}
	return p
}

var numberRe = regexp.MustCompile(`\d+(?:[  ]\d{3})*(?:,\d+)?`)

// numbers returns every number written in s ("1 234,50" -> 1234.5).
func numbers(s string) []float64 {
	var out []float64
	for _, m := range numberRe.FindAllString(s, -1) {
		m = strings.NewReplacer(" ", "", " ", "", ",", ".").Replace(m)
		if v, err := strconv.ParseFloat(m, 64); err == nil {
			out = append(out, v)
		}
	}
	return out
}

func checkDigest(d Digest, products []weekProduct, input string) error {
	if len(d.Picks) == 0 {
		return nil
	}
	if d.Message == "" {
		return fmt.Errorf("empty message for %d picks", len(d.Picks))
	}
	byName := map[string]weekProduct{}
	for _, p := range products {
		byName[strings.ToLower(p.Name)] = p
	}
	for _, pk := range d.Picks {
		p, ok := byName[strings.ToLower(pk.Product)]
		if !ok {
			return fmt.Errorf("pick %q is not a tracked product", pk.Product)
		}
		found := false
		for _, o := range p.Offers {
			if strings.EqualFold(o.Dealer, pk.Dealer) && math.Abs(o.value-pk.UnitPrice) < 0.011 {
				found = true
				break
			}
		}
		if !found {
			return fmt.Errorf("pick %s: no offer at %s for %.2f", pk.Product, pk.Dealer, pk.UnitPrice)
		}
	}
	known := numbers(input)
	text := d.Title + "\n" + d.Message
	for _, pk := range d.Picks {
		text += "\n" + pk.Buy + "\n" + pk.Reason
	}
	for _, v := range numbers(text) {
		// Small whole numbers are counts, pack sizes and dates.
		if v == math.Trunc(v) && v <= 31 {
			continue
		}
		ok := false
		for _, k := range known {
			if math.Abs(k-v) < 0.011 || (v == math.Trunc(v) && math.Abs(k-v) < 1) {
				ok = true
				break
			}
		}
		if !ok {
			return fmt.Errorf("message has a number not in the data: %v", v)
		}
	}
	return nil
}

func trim(v float64) string {
	return strings.TrimSuffix(strings.TrimRight(strconv.FormatFloat(v, 'f', 2, 64), "0"), ".")
}
