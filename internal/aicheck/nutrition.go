package aicheck

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"

	"github.com/anthropics/anthropic-sdk-go/v2"

	"kjokkenhjelp/internal/store"
)

// ParsedLine is an ingredient line in grams with a generic food name.
type ParsedLine struct {
	Index int     `json:"line"`
	Food  string  `json:"food"`
	Grams float64 `json:"grams"`
	Skip  bool    `json:"skip"`
}

// ParsedRecipe is a recipe's ingredient lines in grams.
type ParsedRecipe struct {
	Servings float64      `json:"servings"`
	Lines    []ParsedLine `json:"lines"`
}

const parseSystem = `You turn the ingredient lines of a Norwegian recipe into grams, to work out its nutrition.
For each line give:
- food: the generic Norwegian grocery name to look up in a shop, singular, without amounts, preparation or brand:
  "2 stk middels store søtpoteter" -> "søtpotet", "1,5 dl kremfløte" -> "kremfløte", "2 fedd hvitløk, finhakket" -> "hvitløk",
  "400 g kjøttdeig av storfe" -> "kjøttdeig storfe", "½ ss revet fersk ingefær" -> "ingefær", "1 boks hakkede tomater" -> "hakkede tomater".
- grams: the weight in grams of the amount in the line. Use typical Norwegian weights when it is given in pieces or volume:
  1 middels løk 150 g, 1 fedd hvitløk 5 g, 1 gulrot 70 g, 1 middels søtpotet 300 g, 1 potet 120 g, 1 egg 60 g, 1 boks tomater 400 g,
  1 dl fløte or melk 100 g, 1 dl hvetemel 60 g, 1 dl sukker 85 g, 1 dl ris 80 g, 1 ss olje 14 g, 1 ss smør 15 g, 1 ts 5 g.
  "olje til steking" 10 g. Without an amount, the usual amount for the dish and the number of servings.
- skip: true for what adds no real nutrition or is not eaten: salt, pepper, water, ice, baking powder, a pinch of spice,
  garnish on top (vårløk, persille, sitronbåter) and bread served on the side. Then grams may be 0.
  Count pasta, rice, potatoes and other main parts of the meal, also when listed as a side ("pasta eller ris til servering"):
  use the usual amount for the servings (dry pasta or rice about 75 g per portion).
servings: how many portions the recipe makes (from the servings text; otherwise a sensible guess for the amounts).
Answer every line, with its number.`

var parseSchema = map[string]any{
	"type": "object",
	"properties": map[string]any{
		"servings": map[string]any{"type": "number"},
		"lines": map[string]any{
			"type": "array",
			"items": map[string]any{
				"type": "object",
				"properties": map[string]any{
					"line":  map[string]any{"type": "integer"},
					"food":  map[string]any{"type": "string"},
					"grams": map[string]any{"type": "number"},
					"skip":  map[string]any{"type": "boolean"},
				},
				"required":             []string{"line", "food", "grams", "skip"},
				"additionalProperties": false,
			},
		},
	},
	"required":             []string{"servings", "lines"},
	"additionalProperties": false,
}

// ParseIngredients turns a recipe's ingredient lines into foods and grams.
func (c *Checker) ParseIngredients(ctx context.Context, name, servings string, lines []string) (ParsedRecipe, error) {
	type lineIn struct {
		N    int    `json:"line"`
		Text string `json:"text"`
	}
	in := struct {
		Recipe   string   `json:"recipe"`
		Servings string   `json:"servings,omitempty"`
		Lines    []lineIn `json:"lines"`
	}{Recipe: name, Servings: servings}
	for i, l := range lines {
		in.Lines = append(in.Lines, lineIn{N: i, Text: l})
	}
	var out ParsedRecipe
	if err := c.structured(ctx, parseSystem, parseSchema, in, 6000, &out); err != nil {
		return out, err
	}
	var ok []ParsedLine
	for _, l := range out.Lines {
		if l.Index >= 0 && l.Index < len(lines) && l.Grams >= 0 {
			l.Food = strings.TrimSpace(l.Food)
			ok = append(ok, l)
		}
	}
	out.Lines = ok
	return out, nil
}

// FoodQuery is a food word with the shop products a search found for it.
type FoodQuery struct {
	Food       string
	Candidates []FoodCandidate
}

// FoodCandidate is a shop product with nutrition per 100 g.
type FoodCandidate struct {
	Name   string
	Per100 store.Nutrients
	// FiberNotListed: the shop gives no fiber for it (shown as 0).
	FiberNotListed bool
}

// FoodChoice is the product picked for a food (Choice -1: none fits,
// Estimate is then typical nutrition per 100 g). Fiber, when above 0, is
// fiber per 100 g for a chosen product whose listed fiber is missing or
// wrongly 0.
type FoodChoice struct {
	Choice   int
	Estimate store.Nutrients
	Fiber    float64
}

const matchSystem = `You pick the Norwegian grocery product that best stands for a recipe ingredient, to work out the recipe's nutrition.
For each food you get products a shop search found (name and nutrition per 100 g).
choice: the number of the product that is the plain, usual form of the food as used in cooking: "kremfløte" -> plain kremfløte,
not a lactose-free or flavoured one if a plain one is there; "løk" -> gul løk, not løkringer; "kyllingfilet" -> raw, not cooked
pålegg; "hvetemel" -> plain flour. Brand and pack size do not matter. -1 when none is that food.
estimate: when choice is -1, typical nutrition per 100 g of the food (raw); otherwise zeros.
fiber_g: shops often leave fiber out (fiber_not_listed) or list 0. When the chosen product's fiber is missing or 0 but the food
has fiber (vegetables, fruit, grains, flour, bread, beans, nuts), the typical fiber per 100 g of that food in Norway
(Matvaretabellen, raw); otherwise -1 (the listed value is right, as 0 is for meat, fish, dairy, oil, sugar).`

var nutrientsSchema = map[string]any{
	"type": "object",
	"properties": map[string]any{
		"kcal":      map[string]any{"type": "number"},
		"protein_g": map[string]any{"type": "number"},
		"fat_g":     map[string]any{"type": "number"},
		"carbs_g":   map[string]any{"type": "number"},
		"fiber_g":   map[string]any{"type": "number"},
	},
	"required":             []string{"kcal", "protein_g", "fat_g", "carbs_g", "fiber_g"},
	"additionalProperties": false,
}

var matchSchema = map[string]any{
	"type": "object",
	"properties": map[string]any{
		"foods": map[string]any{
			"type": "array",
			"items": map[string]any{
				"type": "object",
				"properties": map[string]any{
					"food":     map[string]any{"type": "integer"},
					"choice":   map[string]any{"type": "integer"},
					"estimate": nutrientsSchema,
					"fiber_g":  map[string]any{"type": "number"},
				},
				"required":             []string{"food", "choice", "estimate", "fiber_g"},
				"additionalProperties": false,
			},
		},
	},
	"required":             []string{"foods"},
	"additionalProperties": false,
}

// MatchFoods picks a shop product (or an estimate) for each food. The
// answer has one choice per query, in order; foods Claude left out get
// Choice -1 with no estimate.
func (c *Checker) MatchFoods(ctx context.Context, qs []FoodQuery) ([]FoodChoice, error) {
	type candIn struct {
		N              int             `json:"product"`
		Name           string          `json:"name"`
		Per100         store.Nutrients `json:"per_100g"`
		FiberNotListed bool            `json:"fiber_not_listed,omitempty"`
	}
	type foodIn struct {
		N        int      `json:"food"`
		Food     string   `json:"name"`
		Products []candIn `json:"products"`
	}
	var in struct {
		Foods []foodIn `json:"foods"`
	}
	for i, q := range qs {
		f := foodIn{N: i, Food: q.Food, Products: []candIn{}}
		for j, c := range q.Candidates {
			f.Products = append(f.Products, candIn{N: j, Name: c.Name, Per100: c.Per100, FiberNotListed: c.FiberNotListed})
		}
		in.Foods = append(in.Foods, f)
	}
	var out struct {
		Foods []struct {
			Food     int             `json:"food"`
			Choice   int             `json:"choice"`
			Estimate store.Nutrients `json:"estimate"`
			Fiber    float64         `json:"fiber_g"`
		} `json:"foods"`
	}
	if err := c.structured(ctx, matchSystem, matchSchema, in, 8000, &out); err != nil {
		return nil, err
	}
	res := make([]FoodChoice, len(qs))
	for i := range res {
		res[i].Choice = -1
	}
	for _, f := range out.Foods {
		if f.Food < 0 || f.Food >= len(qs) {
			continue
		}
		ch := f.Choice
		if ch >= len(qs[f.Food].Candidates) {
			ch = -1
		}
		fiber := f.Fiber
		if ch < 0 || fiber < 0 || fiber > 60 {
			fiber = 0
		}
		res[f.Food] = FoodChoice{Choice: ch, Estimate: f.Estimate, Fiber: fiber}
	}
	return res, nil
}

// structured asks Claude with a JSON schema for the answer.
func (c *Checker) structured(ctx context.Context, system string, schema map[string]any, in any, maxTokens int64, out any) error {
	body, err := json.Marshal(in)
	if err != nil {
		return err
	}
	resp, err := c.Client.Messages.New(ctx, anthropic.MessageNewParams{
		Model:     c.Model,
		MaxTokens: maxTokens,
		System:    []anthropic.TextBlockParam{{Text: system}},
		OutputConfig: anthropic.OutputConfigParam{
			Effort: anthropic.OutputConfigEffortLow,
			Format: anthropic.JSONOutputFormatParam{Schema: schema},
		},
		Messages: []anthropic.MessageParam{anthropic.NewUserMessage(anthropic.NewTextBlock(string(body)))},
	})
	if err != nil {
		return err
	}
	if resp.StopReason != anthropic.StopReasonEndTurn {
		return fmt.Errorf("claude stopped early: %s", resp.StopReason)
	}
	var text strings.Builder
	for _, block := range resp.Content {
		if t, ok := block.AsAny().(anthropic.TextBlock); ok {
			text.WriteString(t.Text)
		}
	}
	if err := json.Unmarshal([]byte(text.String()), out); err != nil {
		return fmt.Errorf("parse answer: %w", err)
	}
	return nil
}
