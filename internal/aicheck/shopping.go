package aicheck

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"

	"github.com/anthropics/anthropic-sdk-go/v2"

	"ha-etilbudsavis/internal/store"
)

const shoppingSystem = `The user has written an item on their grocery shopping list, in Norwegian ("ris", "brunt sukker", "søtpotet").
You get offers from this week's Norwegian grocery leaflets that a text search found for it.
Pick the offers that are what the user would buy for that list item: the item itself, any brand or size.
Reject other products that only share a word: "ris" is not riskrem, risgrøt, ris-snacks or paprikaris; "løk" is not hvitløk or løkringer;
"melk" is not sjokolademelk unless asked. Plain variants count (basmatiris and jasminris are ris).
For each pick give a short Norwegian label with brand and size, without price: "Toro basmatiris 1 kg".`

var shoppingSchema = map[string]any{
	"type": "object",
	"properties": map[string]any{
		"picks": map[string]any{
			"type": "array",
			"items": map[string]any{
				"type": "object",
				"properties": map[string]any{
					"id":    map[string]any{"type": "integer"},
					"label": map[string]any{"type": "string"},
				},
				"required":             []string{"id", "label"},
				"additionalProperties": false,
			},
		},
	},
	"required":             []string{"picks"},
	"additionalProperties": false,
}

// PickForItem returns which offers are the shopping-list item, with a
// display label, by offer ID.
func (c *Checker) PickForItem(ctx context.Context, item string, offers []store.Offer) (map[string]string, error) {
	if len(offers) == 0 {
		return map[string]string{}, nil
	}
	type offerIn struct {
		ID          int     `json:"id"`
		Heading     string  `json:"heading"`
		Description string  `json:"description,omitempty"`
		Price       float64 `json:"price_kr"`
		Dealer      string  `json:"store"`
	}
	in := struct {
		Item   string    `json:"shopping_list_item"`
		Offers []offerIn `json:"offers"`
	}{Item: item}
	for i, o := range offers {
		in.Offers = append(in.Offers, offerIn{ID: i, Heading: o.Heading, Description: o.Description, Price: o.Price, Dealer: o.DealerName})
	}
	body, err := json.Marshal(in)
	if err != nil {
		return nil, err
	}
	resp, err := c.Client.Messages.New(ctx, anthropic.MessageNewParams{
		Model:     c.Model,
		MaxTokens: 4000,
		System:    []anthropic.TextBlockParam{{Text: shoppingSystem}},
		OutputConfig: anthropic.OutputConfigParam{
			Effort: anthropic.OutputConfigEffortLow,
			Format: anthropic.JSONOutputFormatParam{Schema: shoppingSchema},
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
	var a struct {
		Picks []struct {
			ID    int    `json:"id"`
			Label string `json:"label"`
		} `json:"picks"`
	}
	if err := json.Unmarshal([]byte(text.String()), &a); err != nil {
		return nil, fmt.Errorf("parse answer: %w", err)
	}
	out := map[string]string{}
	for _, p := range a.Picks {
		if p.ID >= 0 && p.ID < len(offers) {
			out[offers[p.ID].ID] = strings.TrimSpace(p.Label)
		}
	}
	return out, nil
}
