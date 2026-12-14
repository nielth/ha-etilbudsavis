// Package aicheck asks Claude whether offers the word rules matched really
// are the product ("KYLLINGFILETPÅLEGG" is not raw chicken fillet), and how
// much of the product the offer price buys. Each offer text is asked about
// once per product; the answers are kept in the store and used by deals.
package aicheck

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"strings"
	"time"

	"github.com/anthropics/anthropic-sdk-go/v2"
	"github.com/anthropics/anthropic-sdk-go/v2/option"

	"ha-etilbudsavis/internal/match"
	"ha-etilbudsavis/internal/store"
)

// DefaultModel is cheap and fast enough for a few dozen offers per sync.
const DefaultModel = "claude-haiku-5-5"

// batchSize offers go in one request.
const batchSize = 40

// recent: only offers running in this window are checked, so the first run
// does not pay for a year of history.
const recent = 21 * 24 * time.Hour

type Checker struct {
	Store  *store.Store
	Client anthropic.Client
	Model  string
	Log    *slog.Logger
}

func New(st *store.Store, apiKey, model string, log *slog.Logger) *Checker {
	if model == "" {
		model = DefaultModel
	}
	return &Checker{Store: st, Client: anthropic.NewClient(option.WithAPIKey(apiKey)), Model: model, Log: log}
}

// CheckAll checks new offers for every product.
func (c *Checker) CheckAll(ctx context.Context, now time.Time) error {
	products, err := c.Store.Products(ctx)
	if err != nil {
		return err
	}
	var errs []error
	for _, p := range products {
		if err := c.CheckProduct(ctx, p, now); err != nil {
			errs = append(errs, fmt.Errorf("%s: %w", p.Name, err))
		}
	}
	return errors.Join(errs...)
}

// CheckProduct checks the product's offers that have no verdict yet.
func (c *Checker) CheckProduct(ctx context.Context, p store.Product, now time.Time) error {
	rule := match.Compile(p.Rule)
	offers, err := c.Store.OffersWithHeadingKeywords(ctx, rule.Keywords(), now.Add(-recent))
	if err != nil {
		return err
	}
	done, err := c.Store.OfferChecks(ctx, p.ID)
	if err != nil {
		return err
	}
	var todo []pending
	queued := map[string]bool{}
	for _, o := range offers {
		if !rule.MatchText(o.Heading, o.Description, o.DealerName) {
			continue
		}
		key := store.OfferCheckKey(p, o)
		// Verdicts from before labels existed are asked again once.
		if ck, ok := done[key]; (ok && ck.Label != "") || queued[key] {
			continue
		}
		queued[key] = true
		todo = append(todo, pending{key: key, offer: o})
	}
	for start := 0; start < len(todo); start += batchSize {
		batch := todo[start:min(start+batchSize, len(todo))]
		checks, err := c.ask(ctx, p, batch, now)
		if err != nil {
			return err
		}
		if err := c.Store.SaveOfferChecks(ctx, p.ID, checks); err != nil {
			return err
		}
		rejected := 0
		for _, ck := range checks {
			if !ck.Match {
				rejected++
			}
		}
		c.Log.Info("offers checked", "product", p.Name, "checked", len(checks), "rejected", rejected)
	}
	return nil
}

type pending struct {
	key   string
	offer store.Offer
}

const system = `You check Norwegian grocery leaflet offers for a household price tracker.

For one product the household buys, you get offers that a simple word search matched. For each offer, decide:

1. match: is the offer this product, in a form a shopper would compare on price? Say no for a different food that only shares a word (KYLLINGFILETPÅLEGG is sliced cold cuts, not raw chicken fillet; "Kjøttdeig av svin" is not beef mince when the product says storfe), for ready meals, sauces, snacks or drinks named after the product, and for non-food. Different brands, sizes and pack counts of the same product are a match. Follow the product's notes when given.
2. quantity: how much of the product the offer price buys, in the product's unit (kg, l, stk ...), for the whole offer: "6-pk" avocados is 6 stk, "4 x 1,5 l" is 6 l, "600 g" is 0.6 kg, "3 for 2" at a price for 3 is 3 items' worth. Use 0 when the text does not say.
3. label: what a shopper would call this exact offer, with brand and size, in Norwegian, short: "Unik tørkeruller 8 ruller", "Tine meierismør 500 g", "Freia sjokoladeplater 150-200 g". The brand is often only in the description (store brands too: Unik, First Price, Eldorado, Coop, REMA 1000, Xtra). Leave out prices.
4. reason: a few words in Norwegian on why, mostly useful when match is false.

Answer for every offer id given.`

var schema = map[string]any{
	"type": "object",
	"properties": map[string]any{
		"results": map[string]any{
			"type": "array",
			"items": map[string]any{
				"type": "object",
				"properties": map[string]any{
					"id":       map[string]any{"type": "integer"},
					"match":    map[string]any{"type": "boolean"},
					"quantity": map[string]any{"type": "number"},
					"label":    map[string]any{"type": "string"},
					"reason":   map[string]any{"type": "string"},
				},
				"required":             []string{"id", "match", "quantity", "label", "reason"},
				"additionalProperties": false,
			},
		},
	},
	"required":             []string{"results"},
	"additionalProperties": false,
}

type answer struct {
	Results []struct {
		ID       int     `json:"id"`
		Match    bool    `json:"match"`
		Quantity float64 `json:"quantity"`
		Label    string  `json:"label"`
		Reason   string  `json:"reason"`
	} `json:"results"`
}

func (c *Checker) ask(ctx context.Context, p store.Product, batch []pending, now time.Time) ([]store.OfferCheck, error) {
	type offerIn struct {
		ID          int     `json:"id"`
		Heading     string  `json:"heading"`
		Description string  `json:"description,omitempty"`
		Price       float64 `json:"price_kr"`
		Dealer      string  `json:"store"`
	}
	in := struct {
		Product  string    `json:"product"`
		Category string    `json:"category,omitempty"`
		Notes    string    `json:"notes,omitempty"`
		Unit     string    `json:"unit"`
		Offers   []offerIn `json:"offers"`
	}{Product: p.Name, Category: p.Category, Notes: p.Notes, Unit: strings.TrimPrefix(p.Rule.Base.Label(), "kr/")}
	for i, b := range batch {
		in.Offers = append(in.Offers, offerIn{ID: i, Heading: b.offer.Heading, Description: b.offer.Description,
			Price: b.offer.Price, Dealer: b.offer.DealerName})
	}
	body, err := json.Marshal(in)
	if err != nil {
		return nil, err
	}
	resp, err := c.Client.Messages.New(ctx, anthropic.MessageNewParams{
		Model:     c.Model,
		MaxTokens: 8000,
		System:    []anthropic.TextBlockParam{{Text: system}},
		OutputConfig: anthropic.OutputConfigParam{
			Effort: anthropic.OutputConfigEffortLow,
			Format: anthropic.JSONOutputFormatParam{Schema: schema},
		},
		Messages: []anthropic.MessageParam{anthropic.NewUserMessage(anthropic.NewTextBlock(string(body)))},
	})
	if err != nil {
		return nil, err
	}
	if resp.StopReason != anthropic.StopReasonEndTurn {
		return nil, fmt.Errorf("claude stopped early: %s", resp.StopReason)
	}
	var text strings.Builder
	for _, block := range resp.Content {
		if t, ok := block.AsAny().(anthropic.TextBlock); ok {
			text.WriteString(t.Text)
		}
	}
	var a answer
	if err := json.Unmarshal([]byte(text.String()), &a); err != nil {
		return nil, fmt.Errorf("parse answer: %w", err)
	}
	var out []store.OfferCheck
	for _, r := range a.Results {
		if r.ID < 0 || r.ID >= len(batch) || r.Quantity < 0 {
			continue
		}
		out = append(out, store.OfferCheck{Key: batch[r.ID].key, Match: r.Match, Quantity: r.Quantity,
			Reason: strings.TrimSpace(r.Reason), Label: strings.TrimSpace(r.Label), Model: c.Model, CheckedAt: now})
	}
	return out, nil
}
