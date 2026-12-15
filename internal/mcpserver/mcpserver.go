// Package mcpserver exposes prices, deals, inventory, recipes, shopping
// list and preferences as MCP tools, so an assistant can run the
// household: "what's a good deal this week", "I bought 2 kg chicken",
// "what can I cook", "add tacos for 4 to the list".
package mcpserver

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"sort"
	"strings"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"kjokkenhjelp/internal/app"
	"kjokkenhjelp/internal/deals"
	"kjokkenhjelp/internal/i18n"
	"kjokkenhjelp/internal/match"
	"kjokkenhjelp/internal/pantry"
	"kjokkenhjelp/internal/store"
	"kjokkenhjelp/internal/unitprice"
	"kjokkenhjelp/internal/webrecipes"
)

const instructions = `Kjøkkenhjelp tracks Norwegian grocery leaflet offers (etilbudsavis.no) and the user's household:
products they care about, stock at home with best-before dates, recipes, a shopping list (mirrored to Home Assistant) and preferences.

Prices: always compare unit prices (kr/kg, kr/l, kr/stk), never package prices. A product's history holds every sale price seen,
so "on sale" can be judged against earlier sales: rating excellent = at or near the lowest seen (or below the user's target),
good = below typical sale price, average = about typical, poor = wait for a better week, unknown = too little history.
Unit prices are "verified" when the printed and computed values agree; "mismatch" means drained weight, member price or a leaflet error.

Workflow tips:
- Start with overview for the big picture.
- Before saving a product, use preview_match to tune include/exclude terms so it matches only the right offers.
- Terms are substrings (Norwegian compounds); prefix "=" for whole words ("=egg").
- When the user says they bought, used or have something, update stock: add_stock for something bought (more than before), set_stock when they say how much they have now ("I only have 6", "there are 2 left"), use_stock for something used. People name things loosely: match what they say to an existing item (get_inventory, list_products) and use its name; the same thing in other words or another word order is the same item, not a new one. Anything can be stocked; items that are not tracked are kept pantry-only (watch false) until the user asks to track them.
- add_to_shopping_list returns this week's offers for the item (on_sale_now). Always tell the user whether it is on sale and the best unit price and store; for untracked items the offers come from a text search, so leave out ones that are clearly something else (for "løk": hvitløk, løkringer). Do not create a tracked product (save_product) unless the user asks to track it.
- Respect preferences (allergies, dislikes) when suggesting recipes or products.
- Recipe websites: "a recipe from Det glade kjøkken with søtpotet and fløte" -> search_web_recipes(have, source), then get_web_recipe for the one the user picks. Also use it when the user's own recipes do not fit. Recipe websites listed in search_web_recipes are stored here: use these tools, not a web search.
- Pictures: set images true only when the user asks to see pictures; otherwise give the picture link (image) as a plain link.
- Showing a recipe in a chat: a heading with the name, servings and time; the ingredients as a bulleted list, one per line with the amount first ("400 g kjøttdeig"); the steps as a numbered list; then the source link. Mark ingredients the user said they have or that are in stock, and ones that are on sale. (By voice, read ingredients first, then the steps a few at a time.)
- Recipes: "I have X and Y, what can I make?" -> suggest_recipes with have=[X, Y] first; if no saved recipe fits, or the user wants something new, meal_ideas and invent a dish from what the household usually eats (never around food they do not buy just because it is on sale). Offer to save it with save_recipe. "What can I make?" without foods -> suggest_recipes (stock, deals, expiring).
- Quantities: g, kg, ml, dl, l, stk, pk, ss, ts.`

// languageNote tells the model which language the household uses. Text
// fields (advice, reasons, notes) come back in that language.
func languageNote() string {
	if i18n.Current() == i18n.NB {
		return "\n\nLanguage: the user speaks Norwegian (bokmål). Text fields such as advice and notes are in Norwegian; answer in Norwegian."
	}
	return ""
}

// New builds the MCP server.
func New(a *app.App, version string) *mcp.Server {
	s := mcp.NewServer(&mcp.Implementation{Name: "kjokkenhjelp", Title: "Kjøkkenhjelp: grocery prices, pantry, recipes & calories", Version: version},
		&mcp.ServerOptions{Instructions: instructions + nutritionNote(a) + languageNote()})
	h := &handlers{a: a}
	h.register(s)
	return s
}

type handlers struct{ a *app.App }

// withImages is a tool result with pictures the client can show.
type withImages struct {
	Data   any
	Images []mcp.Content
}

func add[In any](s *mcp.Server, name, desc string, readOnly bool, fn func(context.Context, In) (any, error)) {
	t := &mcp.Tool{Name: name, Description: desc}
	if readOnly {
		t.Annotations = &mcp.ToolAnnotations{ReadOnlyHint: true}
	}
	mcp.AddTool(s, t, func(ctx context.Context, _ *mcp.CallToolRequest, in In) (*mcp.CallToolResult, any, error) {
		out, err := fn(ctx, in)
		if err != nil {
			return nil, nil, err
		}
		if wi, ok := out.(withImages); ok {
			// Pictures next to the JSON, which the SDK leaves out when
			// Content is set.
			text, err := json.Marshal(wi.Data)
			if err != nil {
				return nil, nil, err
			}
			res := &mcp.CallToolResult{Content: []mcp.Content{&mcp.TextContent{Text: string(text)}}}
			res.Content = append(res.Content, wi.Images...)
			return res, wi.Data, nil
		}
		return nil, out, nil
	})
}

// --- inputs ----------------------------------------------------------------

type empty struct{}

type searchIn struct {
	Query   string `json:"query" jsonschema:"words that must all appear in the offer, e.g. 'kyllingfilet' or 'evergood kaffe'"`
	Dealer  string `json:"dealer,omitempty" jsonschema:"limit to one chain, e.g. KIWI"`
	History bool   `json:"history,omitempty" jsonschema:"also include expired offers (price history)"`
	Limit   int    `json:"limit,omitempty" jsonschema:"max results, default 25"`
}

type productRef struct {
	Product string `json:"product" jsonschema:"product name or slug"`
}

type historyIn struct {
	Product string `json:"product,omitempty" jsonschema:"saved product name; or use query for an ad-hoc lookup"`
	Query   string `json:"query,omitempty" jsonschema:"ad-hoc search term when there is no saved product"`
	Base    string `json:"base,omitempty" jsonschema:"unit for ad-hoc lookups: kg, l or stk (default kg)"`
}

type dealsIn struct {
	MinRating  string `json:"min_rating,omitempty" jsonschema:"excellent, good (default), average or poor"`
	Category   string `json:"category,omitempty"`
	IncludeAll bool   `json:"include_unwatched,omitempty" jsonschema:"include products not marked watch"`
}

type ruleIn struct {
	Include      []string `json:"include" jsonschema:"heading must contain one of these (substring; '=word' for whole word)"`
	Require      []string `json:"require,omitempty" jsonschema:"all must appear in heading or description"`
	Exclude      []string `json:"exclude,omitempty" jsonschema:"none may appear in heading or description"`
	Dealers      []string `json:"dealers,omitempty" jsonschema:"limit to these chains"`
	Base         string   `json:"base,omitempty" jsonschema:"kg, l, stk, vask or 100m (default kg)"`
	MinUnitPrice float64  `json:"min_unit_price,omitempty"`
	MaxUnitPrice float64  `json:"max_unit_price,omitempty"`
}

type saveProductIn struct {
	Name     string `json:"name" jsonschema:"product name, e.g. Kyllingfilet. Existing products are updated: only given fields change"`
	Rename   string `json:"rename,omitempty" jsonschema:"new name"`
	Category string `json:"category,omitempty"`
	// Match rule (replaces the whole rule when include is given).
	Include      []string `json:"include,omitempty" jsonschema:"match terms for the offer heading; default: the name"`
	Require      []string `json:"require,omitempty"`
	Exclude      []string `json:"exclude,omitempty"`
	Dealers      []string `json:"dealers,omitempty"`
	Base         string   `json:"base,omitempty" jsonschema:"unit to compare prices in: kg, l, stk, vask, 100m"`
	MinUnitPrice *float64 `json:"min_unit_price,omitempty"`
	MaxUnitPrice *float64 `json:"max_unit_price,omitempty"`
	TargetPrice  *float64 `json:"target_price,omitempty" jsonschema:"kr per base unit; at or below is always a buy"`
	Watch        *bool    `json:"watch,omitempty" jsonschema:"notify about deals (default true)"`
	Rating       *int     `json:"rating,omitempty" jsonschema:"-2 hate .. 2 love"`
	Notes        *string  `json:"notes,omitempty"`
	StockUnit    string   `json:"stock_unit,omitempty" jsonschema:"unit stock is counted in at home: g, kg, l, stk, pk ..."`
	MinStock     *float64 `json:"min_stock,omitempty" jsonschema:"below this is low stock"`
	TargetStock  *float64 `json:"target_stock,omitempty" jsonschema:"stock up to this on excellent deals"`
	Location     *string  `json:"location,omitempty" jsonschema:"default storage: fryser, kjøleskap, skap ..."`
	ShelfLife    *int     `json:"shelf_life_days,omitempty" jsonschema:"default best-before for new stock, in days"`
}

type listProductsIn struct {
	Category string `json:"category,omitempty"`
}

type stockIn struct {
	Product    string  `json:"product" jsonschema:"product name"`
	Quantity   float64 `json:"quantity"`
	Unit       string  `json:"unit,omitempty" jsonschema:"g, kg, l, stk ... default: the product's stock unit"`
	Location   string  `json:"location,omitempty"`
	BestBefore string  `json:"best_before,omitempty" jsonschema:"YYYY-MM-DD"`
	Note       string  `json:"note,omitempty"`
	Create     *bool   `json:"create_if_missing,omitempty" jsonschema:"create the product if unknown (default true for add_stock)"`
}

type inventoryIn struct {
	IncludeEmpty bool   `json:"include_empty,omitempty"`
	Location     string `json:"location,omitempty"`
}

type daysIn struct {
	Days int `json:"days,omitempty" jsonschema:"look ahead this many days (default 3)"`
}

type ingredientIn struct {
	Name     string  `json:"name" jsonschema:"ingredient as written, e.g. 'kyllingfilet'"`
	Product  string  `json:"product,omitempty" jsonschema:"saved product to link (for stock and price); default: a product with the same name"`
	Quantity float64 `json:"quantity,omitempty"`
	Unit     string  `json:"unit,omitempty"`
	Optional bool    `json:"optional,omitempty"`
	Note     string  `json:"note,omitempty"`
}

type saveRecipeIn struct {
	Name           string         `json:"name"`
	Servings       int            `json:"servings,omitempty"`
	Tags           []string       `json:"tags,omitempty"`
	Source         string         `json:"source,omitempty" jsonschema:"URL or book"`
	Instructions   string         `json:"instructions,omitempty"`
	Notes          string         `json:"notes,omitempty"`
	Rating         int            `json:"rating,omitempty" jsonschema:"-2 .. 2"`
	Ingredients    []ingredientIn `json:"ingredients"`
	CreateProducts bool           `json:"create_products,omitempty" jsonschema:"create products for unlinked ingredients so stock and prices are tracked"`
}

type webSearchIn struct {
	Have   []string `json:"have,omitempty" jsonschema:"food the user has, e.g. ['søtpotet', 'fløte']: recipes must use at least one"`
	Query  string   `json:"query,omitempty" jsonschema:"words that must appear (name, category, keywords or ingredients), e.g. 'suppe' or 'middag'"`
	Source string   `json:"source,omitempty" jsonschema:"one website by name, e.g. 'Det glade kjøkken'; empty for all"`
	Limit  int      `json:"limit,omitempty" jsonschema:"max results, default 8"`
	Images bool     `json:"images,omitempty" jsonschema:"also return a picture of each dish (up to 6) to show the user"`
	// Nutrition per portion (worked out from the shop's data).
	MaxKcal    float64 `json:"max_kcal,omitempty" jsonschema:"at most this many kcal per portion"`
	MinProtein float64 `json:"min_protein_g,omitempty" jsonschema:"at least this many grams of protein per portion"`
	Sort       string  `json:"sort,omitempty" jsonschema:"order by nutrition per portion: protein (most first), kcal (fewest first), protein_per_kcal (leanest protein first) or fiber (most first)"`
}

type webRecipeRef struct {
	Recipe string `json:"recipe" jsonschema:"the recipe's url (from search_web_recipes) or name"`
}

type recipeRef struct {
	Name     string `json:"name" jsonschema:"recipe name"`
	Servings int    `json:"servings,omitempty" jsonschema:"scale to this many servings"`
}

type listRecipesIn struct {
	Tag string `json:"tag,omitempty"`
}

type limitIn struct {
	Limit int `json:"limit,omitempty"`
}

type suggestIn struct {
	Limit int      `json:"limit,omitempty"`
	Have  []string `json:"have,omitempty" jsonschema:"food the user says they have now, e.g. ['kjøttdeig', 'røde linser']: recipes using it rank first"`
}

type shopAddIn struct {
	Name     string  `json:"name"`
	Quantity float64 `json:"quantity,omitempty"`
	Unit     string  `json:"unit,omitempty"`
	Note     string  `json:"note,omitempty"`
}

type shopRefIn struct {
	ID         int64  `json:"id,omitempty"`
	Name       string `json:"name,omitempty" jsonschema:"item name, when id is not known"`
	AddToStock *bool  `json:"add_to_stock,omitempty" jsonschema:"add the bought quantity to stock (default true)"`
}

type fillIn struct {
	LowStock bool        `json:"low_stock,omitempty" jsonschema:"add products below min stock"`
	Deals    bool        `json:"deals,omitempty" jsonschema:"add products with an excellent deal to stock up"`
	Recipes  []recipeRef `json:"recipes,omitempty" jsonschema:"recipes to shop for"`
}

type prefIn struct {
	Kind    string `json:"kind" jsonschema:"like, dislike, allergy, diet, store or note"`
	Subject string `json:"subject" jsonschema:"what it is about, e.g. 'koriander', 'laktose', 'KIWI'"`
	Note    string `json:"note,omitempty"`
}

// --- registration ------------------------------------------------------

func (h *handlers) register(s *mcp.Server) {
	add(s, "overview", "Household summary: tracked products on sale this week (tracked_on_sale, with rating; unknown = too little history to judge), good deals, low stock, food expiring soon, shopping list, last sync. Start here; for \"what is on sale?\" answer from tracked_on_sale.", true, h.overview)

	add(s, "search_offers", "Search leaflet offers (current by default) by words, cheapest per unit first. Shows unit price, source, validity.", true, h.searchOffers)
	add(s, "price_history", "Price history and verdict for a product (or an ad-hoc query): best offer now, lowest and typical sale price, all past sales, advice.", true, h.priceHistory)
	add(s, "best_deals", "Watched products with a good deal right now, best first.", true, h.bestDeals)
	add(s, "preview_match", "Try a match rule without saving: lists which current and past offers it catches, to tune include/exclude.", true, h.previewMatch)
	add(s, "sync_offers", "Fetch the latest leaflets from etilbudsavis now (runs automatically every few hours).", false, h.syncOffers)
	add(s, "list_dealers", "Grocery chains seen so far.", true, h.listDealers)

	add(s, "list_products", "Products the user tracks, with stock, rating and current deal rating.", true, h.listProducts)
	add(s, "save_product", "Create or update a product (match rule, target price, stock settings, rating). Partial updates allowed.", false, h.saveProduct)
	add(s, "delete_product", "Delete a product and its stock.", false, h.deleteProduct)

	add(s, "get_inventory", "What is at home: quantities, lots with best-before dates, low stock.", true, h.getInventory)
	add(s, "add_stock", "Add bought/received food to stock (more than before; when the user says how much they have now, use set_stock). Use an existing item's name when it is the same thing. Unknown items are created as pantry-only (stock, not tracked for deals); save_product with include terms starts tracking.", false, h.addStock)
	add(s, "use_stock", "Remove used food from stock (takes what expires first).", false, h.useStock)
	add(s, "set_stock", "Set the total amount of a product at home: what the user says they have now (after counting), not an amount to add. Use an existing item's name when it is the same thing.", false, h.setStock)
	add(s, "expiring_soon", "Stock with best-before within N days (or already expired).", true, h.expiringSoon)

	add(s, "list_recipes", "All recipes (names, tags, servings, rating, last cooked).", true, h.listRecipes)
	add(s, "get_recipe", "A recipe with ingredient stock status and cost now vs usual. Show the ingredients as a list with amounts and the steps numbered.", true, h.getRecipe)
	add(s, "save_recipe", "Create or replace a recipe. Ingredients link to products by name for stock and price tracking.", false, h.saveRecipe)
	add(s, "delete_recipe", "Delete a recipe.", false, h.deleteRecipe)
	add(s, "suggest_recipes", "What to cook from the saved recipes: ranks them by stock, food the user says they have (have), deals, expiring food, rating and variety. Respects allergies/dislikes.", true, h.suggestRecipes)
	add(s, "meal_ideas", "Everything needed to invent a NEW dish the household would eat: usual ingredients (from their recipes, products and likes), dislikes/allergies/diets, what is in stock or expiring, and this week's offers on food they buy. Use it for ideas beyond the saved recipes; save one with save_recipe if the user wants to keep it.", true, h.mealIdeas)
	add(s, "search_web_recipes", "Search recipes collected from recipe websites (not the user's own): by food they have and/or words. Leaves out recipes with disliked or allergy foods. Each result has a picture url (image); set images true only when the user asks to see the pictures. Without arguments: which websites and how many recipes.", true, h.searchWebRecipes)
	add(s, "get_web_recipe", "A recipe from a recipe website: ingredients, steps, time, servings, link. Show the ingredients as a list with amounts and the steps numbered. To keep it, save_recipe with its ingredients and source = its url.", true, h.getWebRecipe)
	add(s, "cook_recipe", "Mark a recipe cooked: removes its ingredients from stock.", false, h.cookRecipe)

	add(s, "get_shopping_list", "The shopping list (mirrored to Home Assistant), with best deal per item.", true, h.getShopping)
	add(s, "add_to_shopping_list", "Add an item (merges with an existing one). Returns this week's offers for it (on_sale_now), also for untracked items; tell the user if it is on sale.", false, h.addShopping)
	add(s, "check_off_shopping_item", "Mark an item bought; by default adds it to stock.", false, h.checkOff)
	add(s, "remove_shopping_item", "Remove an item without buying it.", false, h.removeShopping)
	add(s, "fill_shopping_list", "Add low-stock items, stock-up deals and/or missing recipe ingredients.", false, h.fillShopping)

	add(s, "get_preferences", "Likes, dislikes, allergies, diets, favourite stores, notes.", true, h.getPreferences)
	add(s, "set_preference", "Remember a preference (like, dislike, allergy, diet, store, note).", false, h.setPreference)
	add(s, "remove_preference", "Forget a preference.", false, h.removePreference)

	h.registerNutrition(s)
}

// --- handlers --------------------------------------------------------------

func (h *handlers) product(ctx context.Context, name string) (store.Product, error) {
	p, err := h.a.Store.FindProduct(ctx, name)
	if errors.Is(err, store.ErrNotFound) {
		return p, fmt.Errorf("no product %q; use list_products or save_product", name)
	}
	return p, err
}

func (h *handlers) overview(ctx context.Context, _ empty) (any, error) {
	st, err := h.a.State(ctx)
	if err != nil {
		return nil, err
	}
	var good, onSale []map[string]any
	var low []map[string]any
	for _, ev := range st.Evaluations {
		if ev.Best != nil && ev.Rating.Rank() >= deals.Good.Rank() {
			good = append(good, compactEval(ev))
		}
		// Every tracked product on sale, also without enough history to
		// rate it (rating unknown): "what is on sale?" means these.
		if ev.Best != nil && ev.Product.Watch {
			b := ev.Best
			name := b.Heading
			if b.Label != "" {
				name = b.Label
			}
			onSale = append(onSale, map[string]any{"product": ev.Product.Name, "offer": name, "dealer": b.Dealer,
				"price": b.Price, "unit_price": b.Value(), "unit": ev.Label, "rating": ev.Rating,
				"stores": len(ev.Current), "till": b.RunTill.Local().Format("2006-01-02")})
		}
		if lv := st.Stock[ev.Product.ID]; lv.Low {
			low = append(low, map[string]any{"product": ev.Product.Name, "have": lv.Quantity, "unit": lv.Unit, "min": ev.Product.MinStock})
		}
	}
	sort.SliceStable(good, func(i, j int) bool { return good[i]["rating_rank"].(int) > good[j]["rating_rank"].(int) })
	var shop []string
	for _, it := range st.Shopping {
		shop = append(shop, strings.TrimSpace(it.Name+" "+pantry.FormatQty(it.Quantity, it.Unit)))
	}
	return map[string]any{
		"tracked_on_sale": onSale, "good_deals": good, "low_stock": low, "expiring": st.Expiring, "shopping_list": shop,
		"last_sync": st.LastSync, "offers": st.Stats, "products": len(st.Evaluations),
	}, nil
}

func compactEval(ev deals.Evaluation) map[string]any {
	m := map[string]any{"product": ev.Product.Name, "rating": ev.Rating, "rating_rank": ev.Rating.Rank(), "advice": ev.Advice, "unit": ev.Label}
	if b := ev.Best; b != nil {
		m["best"] = map[string]any{"dealer": b.Dealer, "unit_price": b.Value(), "price": b.Price, "heading": b.Heading,
			"valid_till": b.RunTill.Local().Format("2006-01-02"), "member_price": b.MemberOnly, "multibuy": b.Multibuy}
	}
	if l := ev.Stats.Lowest; l != nil {
		m["lowest_seen"] = map[string]any{"unit_price": l.Value(), "dealer": l.Dealer, "date": l.RunFrom.Local().Format("2006-01-02")}
	}
	if ev.Stats.Median > 0 {
		m["typical_sale_price"] = ev.Stats.Median
	}
	m["history_weeks"] = ev.Stats.Weeks
	return m
}

func offerView(o store.Offer) map[string]any {
	m := map[string]any{"id": o.ID, "dealer": o.DealerName, "heading": o.Heading, "description": o.Description, "price": o.Price,
		"valid_from": o.RunFrom.Local().Format("2006-01-02"), "valid_till": o.RunTill.Local().Format("2006-01-02")}
	if o.PrePrice > 0 {
		m["pre_price"] = o.PrePrice
	}
	if o.PageImage != "" {
		m["page_image"] = o.PageImage
	}
	if u := o.LeafletURL(); u != "" {
		m["leaflet_url"] = u
	}
	var ups []map[string]any
	for _, p := range o.Analysis.Prices {
		u := map[string]any{"per": p.Base.Label(), "min": p.Min, "source": p.Source}
		if p.Max != p.Min {
			u["max"] = p.Max
		}
		if p.Mismatch {
			u["mismatch"], u["other_value"] = true, p.AltMin
		}
		ups = append(ups, u)
	}
	m["unit_prices"] = ups
	if o.Analysis.MemberOnly {
		m["member_price"] = true
	}
	if o.Analysis.Multibuy != "" {
		m["multibuy"] = o.Analysis.Multibuy
	}
	return m
}

func (h *handlers) searchOffers(ctx context.Context, in searchIn) (any, error) {
	words := strings.Fields(match.Normalize(in.Query))
	if len(words) == 0 {
		return nil, errors.New("query is empty")
	}
	limit := in.Limit
	if limit <= 0 || limit > 100 {
		limit = 25
	}
	at := time.Now()
	if in.History {
		at = time.Time{}
	}
	offers, err := h.a.Store.SearchOffers(ctx, words, at, in.Dealer, limit)
	if err != nil {
		return nil, err
	}
	out := make([]map[string]any, 0, len(offers))
	for _, o := range offers {
		out = append(out, offerView(o))
	}
	return map[string]any{"count": len(out), "offers": out, "sorted_by": "lowest unit price"}, nil
}

func (h *handlers) priceHistory(ctx context.Context, in historyIn) (any, error) {
	now := time.Now()
	var ev deals.Evaluation
	var err error
	switch {
	case in.Product != "":
		p, perr := h.product(ctx, in.Product)
		if perr != nil {
			return nil, perr
		}
		ev, err = h.a.Deals.EvaluateProduct(ctx, p, now)
	case in.Query != "":
		base := unitprice.KG
		if in.Base != "" {
			b, ok := unitprice.ParseBase(in.Base)
			if !ok {
				return nil, fmt.Errorf("unknown base %q", in.Base)
			}
			base = b
		}
		ev, err = h.a.Deals.Preview(ctx, match.Rule{Include: []string{in.Query}, Base: base}, now)
	default:
		return nil, errors.New("give product or query")
	}
	if err != nil {
		return nil, err
	}
	return evalView(ev, 40), nil
}

func evalView(ev deals.Evaluation, maxHistory int) map[string]any {
	m := compactEval(ev)
	delete(m, "rating_rank")
	obs := func(list []deals.Observation, n int) []map[string]any {
		out := []map[string]any{}
		for i, o := range list {
			if n > 0 && i == n {
				break
			}
			e := map[string]any{"dealer": o.Dealer, "heading": o.Heading, "unit_price": o.Value(), "price": o.Price,
				"from": o.RunFrom.Local().Format("2006-01-02"), "till": o.RunTill.Local().Format("2006-01-02"), "source": o.Unit.Source}
			if o.Unit.Max != o.Unit.Min {
				e["unit_price_max"] = o.Unit.Max
			}
			if o.Regular != nil {
				e["regular_unit_price"] = o.Regular.Min
			}
			if o.MemberOnly {
				e["member_price"] = true
			}
			out = append(out, e)
		}
		return out
	}
	m["current_offers"] = obs(ev.Current, 15)
	m["upcoming_offers"] = obs(ev.Upcoming, 10)
	m["history"] = obs(ev.History, maxHistory)
	m["stats"] = map[string]any{"sale_weeks": ev.Stats.Weeks, "median": ev.Stats.Median, "p25": ev.Stats.P25,
		"regular_price": ev.Stats.RegularPrice, "since": ev.Stats.Since}
	m["vs_lowest_pct"], m["vs_median_pct"], m["saving_vs_regular_pct"] = ev.VsLowestPct, ev.VsMedianPct, ev.SavingPct
	m["match"] = ev.Product.Rule
	return m
}

func (h *handlers) bestDeals(ctx context.Context, in dealsIn) (any, error) {
	minR := deals.Good
	if in.MinRating != "" {
		minR = deals.Rating(in.MinRating)
	}
	evs, err := h.a.Deals.EvaluateAll(ctx, time.Now())
	if err != nil {
		return nil, err
	}
	var out []map[string]any
	for _, ev := range evs {
		if ev.Best == nil || ev.Rating.Rank() < minR.Rank() || (!ev.Product.Watch && !in.IncludeAll) {
			continue
		}
		if in.Category != "" && !strings.EqualFold(ev.Product.Category, in.Category) {
			continue
		}
		out = append(out, compactEval(ev))
	}
	sort.SliceStable(out, func(i, j int) bool { return out[i]["rating_rank"].(int) > out[j]["rating_rank"].(int) })
	return map[string]any{"deals": out, "count": len(out)}, nil
}

func (r ruleIn) rule() (match.Rule, error) {
	base := unitprice.KG
	if r.Base != "" {
		b, ok := unitprice.ParseBase(r.Base)
		if !ok {
			return match.Rule{}, fmt.Errorf("unknown base %q (kg, l, stk, vask, 100m)", r.Base)
		}
		base = b
	}
	if len(r.Include) == 0 {
		return match.Rule{}, errors.New("include needs at least one term")
	}
	return match.Rule{Include: r.Include, Require: r.Require, Exclude: r.Exclude, Dealers: r.Dealers, Base: base,
		MinUnitPrice: r.MinUnitPrice, MaxUnitPrice: r.MaxUnitPrice}, nil
}

func (h *handlers) previewMatch(ctx context.Context, in ruleIn) (any, error) {
	rule, err := in.rule()
	if err != nil {
		return nil, err
	}
	ev, err := h.a.Deals.Preview(ctx, rule, time.Now())
	if err != nil {
		return nil, err
	}
	// Also show near misses: offers matching the include terms that the
	// rest of the rule rejected, so exclusions can be checked.
	loose := match.Rule{Include: rule.Include, Base: rule.Base}
	lev, err := h.a.Deals.Preview(ctx, loose, time.Now())
	if err != nil {
		return nil, err
	}
	kept := map[string]bool{}
	for _, o := range append(append([]deals.Observation{}, ev.Current...), ev.History...) {
		kept[o.OfferID] = true
	}
	var rejected []string
	for _, o := range append(append([]deals.Observation{}, lev.Current...), lev.History...) {
		if !kept[o.OfferID] && len(rejected) < 25 {
			rejected = append(rejected, fmt.Sprintf("%s: %s (%s %s)", o.Dealer, o.Heading, deals.FormatKr(o.Value()), lev.Label))
		}
	}
	v := evalView(ev, 25)
	v["rejected_by_exclude_or_bounds"] = rejected
	delete(v, "advice")
	return v, nil
}

func (h *handlers) syncOffers(ctx context.Context, _ empty) (any, error) {
	run, err := h.a.SyncNow(ctx)
	res := map[string]any{"catalogs": run.Catalogs, "new_offers": run.OffersNew, "offers_seen": run.OffersSeen}
	if err != nil {
		res["errors"] = err.Error()
	}
	return res, nil
}

func (h *handlers) listDealers(ctx context.Context, _ empty) (any, error) {
	d, err := h.a.Store.Dealers(ctx)
	if err != nil {
		return nil, err
	}
	names := make([]string, 0, len(d))
	for _, x := range d {
		names = append(names, x.Name)
	}
	return map[string]any{"dealers": names}, nil
}

func (h *handlers) listProducts(ctx context.Context, in listProductsIn) (any, error) {
	evs, err := h.a.Deals.EvaluateAll(ctx, time.Now())
	if err != nil {
		return nil, err
	}
	var out []map[string]any
	for _, ev := range evs {
		p := ev.Product
		if in.Category != "" && !strings.EqualFold(p.Category, in.Category) {
			continue
		}
		lv, err := h.a.Pantry.Stock(ctx, p)
		if err != nil {
			return nil, err
		}
		e := map[string]any{"name": p.Name, "category": p.Category, "base": p.Rule.Base, "watch": p.Watch, "rating": p.Rating,
			"stock": lv.Quantity, "stock_unit": p.StockUnit, "low": lv.Low, "deal": ev.Rating}
		if ev.Best != nil {
			e["best_now"] = fmt.Sprintf("%s %s %s", ev.Best.Dealer, deals.FormatKr(ev.Best.Value()), ev.Label)
		}
		if p.TargetPrice > 0 {
			e["target_price"] = p.TargetPrice
		}
		out = append(out, e)
	}
	return map[string]any{"products": out}, nil
}

func (h *handlers) saveProduct(ctx context.Context, in saveProductIn) (any, error) {
	if strings.TrimSpace(in.Name) == "" {
		return nil, errors.New("name is required")
	}
	p, err := h.a.Store.FindProduct(ctx, in.Name)
	isNew := errors.Is(err, store.ErrNotFound)
	if err != nil && !isNew {
		return nil, err
	}
	if isNew {
		unit := pantry.NormalizeUnit(in.StockUnit)
		p = store.Product{Name: strings.TrimSpace(in.Name), Watch: true, StockUnit: unit,
			Rule: match.Rule{Include: []string{strings.ToLower(strings.TrimSpace(in.Name))}, Base: pantry.BaseForUnit(unit)}}
	}
	if in.Rename != "" {
		p.Name, p.Slug = in.Rename, ""
	}
	if in.Category != "" {
		p.Category = in.Category
	}
	if len(in.Include) > 0 {
		p.Rule.Include, p.Rule.Require, p.Rule.Exclude, p.Rule.Dealers = in.Include, in.Require, in.Exclude, in.Dealers
	} else {
		if in.Require != nil {
			p.Rule.Require = in.Require
		}
		if in.Exclude != nil {
			p.Rule.Exclude = in.Exclude
		}
		if in.Dealers != nil {
			p.Rule.Dealers = in.Dealers
		}
	}
	if in.Base != "" {
		b, ok := unitprice.ParseBase(in.Base)
		if !ok {
			return nil, fmt.Errorf("unknown base %q", in.Base)
		}
		p.Rule.Base = b
	}
	if in.StockUnit != "" && !isNew {
		newUnit := pantry.NormalizeUnit(in.StockUnit)
		if newUnit != p.StockUnit {
			if err := h.convertLots(ctx, p, newUnit); err != nil {
				return nil, err
			}
			p.StockUnit = newUnit
		}
	}
	setF := func(dst *float64, v *float64) {
		if v != nil {
			*dst = *v
		}
	}
	setF(&p.Rule.MinUnitPrice, in.MinUnitPrice)
	setF(&p.Rule.MaxUnitPrice, in.MaxUnitPrice)
	setF(&p.TargetPrice, in.TargetPrice)
	setF(&p.MinStock, in.MinStock)
	setF(&p.TargetStock, in.TargetStock)
	if in.Watch != nil {
		p.Watch = *in.Watch
	} else if !isNew && !p.Watch && len(in.Include) > 0 {
		// A pantry-only item given offer terms: the user wants it tracked.
		p.Watch = true
	}
	if in.Rating != nil {
		p.Rating = *in.Rating
	}
	if in.Notes != nil {
		p.Notes = *in.Notes
	}
	if in.Location != nil {
		p.DefaultLocation = *in.Location
	}
	if in.ShelfLife != nil {
		p.ShelfLifeDays = *in.ShelfLife
	}
	if err := h.a.Store.SaveProduct(ctx, &p, time.Now()); err != nil {
		return nil, err
	}
	h.a.Changed()
	ev, err := h.a.Deals.EvaluateProduct(ctx, p, time.Now())
	if err != nil {
		return nil, err
	}
	return map[string]any{"saved": p.Name, "created": isNew, "product": p, "deal_now": compactEval(ev),
		"matching_offers_now": len(ev.Current), "matching_history": len(ev.History)}, nil
}

func (h *handlers) convertLots(ctx context.Context, p store.Product, newUnit string) error {
	lots, err := h.a.Store.Lots(ctx, p.ID)
	if err != nil {
		return err
	}
	for _, l := range lots {
		q, err := pantry.Convert(l.Quantity, p.StockUnit, newUnit)
		if err != nil {
			return fmt.Errorf("existing stock is in %s: %w", p.StockUnit, err)
		}
		l.Quantity = q
		if err := h.a.Store.UpdateLot(ctx, l); err != nil {
			return err
		}
	}
	return nil
}

func (h *handlers) deleteProduct(ctx context.Context, in productRef) (any, error) {
	p, err := h.product(ctx, in.Product)
	if err != nil {
		return nil, err
	}
	if err := h.a.Store.DeleteProduct(ctx, p.ID); err != nil {
		return nil, err
	}
	h.a.Changed()
	return map[string]any{"deleted": p.Name}, nil
}

func (h *handlers) getInventory(ctx context.Context, in inventoryIn) (any, error) {
	inv, err := h.a.Pantry.Inventory(ctx, in.IncludeEmpty)
	if err != nil {
		return nil, err
	}
	var out []map[string]any
	for _, lv := range inv {
		var lots []map[string]any
		for _, l := range lv.Lots {
			if in.Location != "" && !strings.EqualFold(l.Location, in.Location) {
				continue
			}
			e := map[string]any{"quantity": l.Quantity, "location": l.Location, "added": l.AddedAt.Local().Format("2006-01-02")}
			if l.BestBefore != nil {
				e["best_before"] = l.BestBefore.Local().Format("2006-01-02")
			}
			lots = append(lots, e)
		}
		if in.Location != "" && len(lots) == 0 {
			continue
		}
		out = append(out, map[string]any{"product": lv.Product.Name, "quantity": lv.Quantity, "unit": lv.Unit, "low": lv.Low,
			"min_stock": lv.Product.MinStock, "lots": lots})
	}
	return map[string]any{"inventory": out}, nil
}

func parseDate(s string) (*time.Time, error) {
	if s == "" {
		return nil, nil
	}
	t, err := time.ParseInLocation("2006-01-02", s, time.Local)
	if err != nil {
		return nil, fmt.Errorf("best_before must be YYYY-MM-DD: %w", err)
	}
	return &t, nil
}

func (h *handlers) addStock(ctx context.Context, in stockIn) (any, error) {
	create := in.Create == nil || *in.Create
	p, err := h.a.Pantry.ResolveProduct(ctx, in.Product, in.Unit, create)
	if err != nil {
		return nil, err
	}
	bb, err := parseDate(in.BestBefore)
	if err != nil {
		return nil, err
	}
	if _, err := h.a.Pantry.AddStock(ctx, p, in.Quantity, in.Unit, in.Location, bb, in.Note); err != nil {
		return nil, err
	}
	lv, err := h.a.Pantry.Stock(ctx, p)
	if err != nil {
		return nil, err
	}
	return map[string]any{"product": p.Name, "now_have": lv.Quantity, "unit": lv.Unit}, nil
}

func (h *handlers) useStock(ctx context.Context, in stockIn) (any, error) {
	p, err := h.product(ctx, in.Product)
	if err != nil {
		return nil, err
	}
	missing, err := h.a.Pantry.ConsumeStock(ctx, p, in.Quantity, in.Unit)
	if err != nil {
		return nil, err
	}
	lv, err := h.a.Pantry.Stock(ctx, p)
	if err != nil {
		return nil, err
	}
	res := map[string]any{"product": p.Name, "now_have": lv.Quantity, "unit": lv.Unit, "low": lv.Low}
	if missing > 0 {
		res["note"] = fmt.Sprintf("used %s more than was in stock; stock is now 0", pantry.FormatQty(missing, p.StockUnit))
	}
	return res, nil
}

func (h *handlers) setStock(ctx context.Context, in stockIn) (any, error) {
	p, err := h.a.Pantry.ResolveProduct(ctx, in.Product, in.Unit, in.Create != nil && *in.Create)
	if err != nil {
		return nil, err
	}
	lv, err := h.a.Pantry.SetStock(ctx, p, in.Quantity, in.Unit)
	if err != nil {
		return nil, err
	}
	return map[string]any{"product": p.Name, "now_have": lv.Quantity, "unit": lv.Unit, "low": lv.Low}, nil
}

func (h *handlers) expiringSoon(ctx context.Context, in daysIn) (any, error) {
	days := in.Days
	if days <= 0 {
		days = 3
	}
	list, err := h.a.Pantry.Expiring(ctx, days)
	if err != nil {
		return nil, err
	}
	return map[string]any{"expiring": list}, nil
}

func (h *handlers) listRecipes(ctx context.Context, in listRecipesIn) (any, error) {
	rs, err := h.a.Store.Recipes(ctx)
	if err != nil {
		return nil, err
	}
	var out []map[string]any
	for _, r := range rs {
		if in.Tag != "" && !containsFold(r.Tags, in.Tag) {
			continue
		}
		e := map[string]any{"name": r.Name, "servings": r.Servings, "tags": r.Tags, "rating": r.Rating, "ingredients": len(r.Ingredients)}
		if r.LastCooked != nil {
			e["last_cooked"] = r.LastCooked.Local().Format("2006-01-02")
		}
		out = append(out, e)
	}
	return map[string]any{"recipes": out}, nil
}

func (h *handlers) recipe(ctx context.Context, name string) (store.Recipe, error) {
	r, err := h.a.Store.FindRecipe(ctx, name)
	if errors.Is(err, store.ErrNotFound) {
		return r, fmt.Errorf("no recipe %q; use list_recipes", name)
	}
	return r, err
}

func (h *handlers) getRecipe(ctx context.Context, in recipeRef) (any, error) {
	r, err := h.recipe(ctx, in.Name)
	if err != nil {
		return nil, err
	}
	return h.a.Pantry.RecipeStatusWithBlock(ctx, r, in.Servings)
}

func (h *handlers) saveRecipe(ctx context.Context, in saveRecipeIn) (any, error) {
	if strings.TrimSpace(in.Name) == "" {
		return nil, errors.New("name is required")
	}
	r := store.Recipe{}
	if existing, err := h.a.Store.FindRecipe(ctx, in.Name); err == nil {
		r = existing
	} else if !errors.Is(err, store.ErrNotFound) {
		return nil, err
	}
	r.Name, r.Servings, r.Tags, r.Source = strings.TrimSpace(in.Name), in.Servings, in.Tags, in.Source
	r.Instructions, r.Notes, r.Rating = in.Instructions, in.Notes, in.Rating
	r.Ingredients = nil
	var unlinked, created []string
	for _, ii := range in.Ingredients {
		ing := store.Ingredient{Name: ii.Name, Quantity: ii.Quantity, Unit: pantry.NormalizeUnit(ii.Unit), Optional: ii.Optional, Note: ii.Note}
		if ii.Unit == "" {
			ing.Unit = ""
		}
		ref := ii.Product
		if ref == "" {
			ref = ii.Name
		}
		p, err := h.a.Store.FindProduct(ctx, ref)
		switch {
		case err == nil:
			ing.ProductID = p.ID
		case !errors.Is(err, store.ErrNotFound):
			return nil, err
		case ii.Product != "" || in.CreateProducts:
			np, err := h.a.Pantry.ResolveProduct(ctx, ref, ii.Unit, true)
			if err != nil {
				return nil, err
			}
			ing.ProductID = np.ID
			created = append(created, np.Name)
		default:
			unlinked = append(unlinked, ii.Name)
		}
		r.Ingredients = append(r.Ingredients, ing)
	}
	if err := h.a.Store.SaveRecipe(ctx, &r, time.Now()); err != nil {
		return nil, err
	}
	res := map[string]any{"saved": r.Name, "id": r.ID, "ingredients": len(r.Ingredients)}
	if len(unlinked) > 0 {
		res["not_tracked"] = unlinked
		res["hint"] = "These ingredients are not linked to products, so stock and prices are not tracked. Save with create_products=true or link with product."
	}
	if len(created) > 0 {
		res["products_created"] = created
	}
	return res, nil
}

func (h *handlers) deleteRecipe(ctx context.Context, in recipeRef) (any, error) {
	r, err := h.recipe(ctx, in.Name)
	if err != nil {
		return nil, err
	}
	return map[string]any{"deleted": r.Name}, h.a.Store.DeleteRecipe(ctx, r.ID)
}

func (h *handlers) suggestRecipes(ctx context.Context, in suggestIn) (any, error) {
	limit := in.Limit
	if limit <= 0 {
		limit = 5
	}
	sg, err := h.a.Pantry.SuggestRecipes(ctx, limit, in.Have...)
	if err != nil {
		return nil, err
	}
	var out []map[string]any
	for _, s := range sg {
		var missing []string
		for _, is := range s.Ingredients {
			if is.Tracked && is.Missing > 0 && !is.Optional {
				missing = append(missing, strings.TrimSpace(is.Name+" "+pantry.FormatQty(is.Missing, is.Unit)))
			}
		}
		out = append(out, map[string]any{"recipe": s.Recipe.Name, "score": int(s.Score), "reasons": s.Reason, "can_cook": s.CanCook,
			"missing": missing, "cost_now": s.CostNow, "cost_usual": s.CostUsual})
	}
	return map[string]any{"suggestions": out}, nil
}

func (h *handlers) cookRecipe(ctx context.Context, in recipeRef) (any, error) {
	r, err := h.recipe(ctx, in.Name)
	if err != nil {
		return nil, err
	}
	short, err := h.a.Pantry.CookRecipe(ctx, r, in.Servings)
	if err != nil {
		return nil, err
	}
	res := map[string]any{"cooked": r.Name}
	if len(short) > 0 {
		res["stock_was_short"] = short
	}
	return res, nil
}

func (h *handlers) getShopping(ctx context.Context, _ empty) (any, error) {
	items, err := h.a.Store.ShoppingItems(ctx, true, time.Now())
	if err != nil {
		return nil, err
	}
	return map[string]any{"items": items}, nil
}

func (h *handlers) addShopping(ctx context.Context, in shopAddIn) (any, error) {
	if strings.TrimSpace(in.Name) == "" {
		return nil, errors.New("name is required")
	}
	it := store.ShoppingItem{Name: strings.TrimSpace(in.Name), Quantity: in.Quantity, Unit: in.Unit, Note: in.Note, Reason: "manual"}
	if p, err := h.a.Store.FindProduct(ctx, in.Name); err == nil {
		it.ProductID, it.Name = p.ID, p.Name
		if it.Unit == "" && it.Quantity > 0 {
			it.Unit = p.StockUnit
		}
		if ev, err := h.a.Deals.EvaluateProduct(ctx, p, time.Now()); err == nil && ev.Best != nil {
			it.Note = strings.TrimSpace(it.Note + " " + pantry.DealNote(ev))
		}
	}
	saved, err := h.a.Pantry.AddShopping(ctx, it)
	if err != nil {
		return nil, err
	}
	sale, tracked, err := h.onSaleNow(ctx, saved)
	if err != nil {
		return nil, err
	}
	return map[string]any{"item": saved, "tracked": tracked, "on_sale_now": sale}, nil
}

// onSaleNow lists this week's offers for a shopping item, cheapest per unit
// first: the tracked product's matched offers, or for anything else a text
// search on the item's name (which can include related products).
func (h *handlers) onSaleNow(ctx context.Context, it store.ShoppingItem) ([]map[string]any, bool, error) {
	out := []map[string]any{}
	now := time.Now()
	if it.ProductID != 0 {
		p, err := h.a.Store.GetProduct(ctx, it.ProductID)
		if err != nil {
			return nil, true, err
		}
		ev, err := h.a.Deals.EvaluateProduct(ctx, p, now)
		if err != nil {
			return nil, true, err
		}
		for i, o := range ev.Current {
			if i == 8 {
				break
			}
			v := map[string]any{"dealer": o.Dealer, "heading": o.Heading, "price": o.Price,
				"unit_price": o.Value(), "unit": ev.Label, "valid_till": o.RunTill.Local().Format("2006-01-02")}
			if o.Label != "" {
				v["label"] = o.Label
			}
			out = append(out, v)
		}
		return out, true, nil
	}
	words := strings.Fields(match.Normalize(it.Name))
	if len(words) == 0 {
		return out, false, nil
	}
	offers, err := h.a.Store.SearchOffers(ctx, words, now, "", 8)
	if err != nil {
		return nil, false, err
	}
	for _, o := range offers {
		out = append(out, offerView(o))
	}
	return out, false, nil
}

func (h *handlers) findShopping(ctx context.Context, in shopRefIn) (store.ShoppingItem, error) {
	items, err := h.a.Store.ShoppingItems(ctx, false, time.Now())
	if err != nil {
		return store.ShoppingItem{}, err
	}
	for _, it := range items {
		if (in.ID != 0 && it.ID == in.ID) || (in.ID == 0 && in.Name != "" && match.Normalize(it.Name) == match.Normalize(in.Name)) {
			return it, nil
		}
	}
	return store.ShoppingItem{}, errors.New("no such open item on the shopping list")
}

func (h *handlers) checkOff(ctx context.Context, in shopRefIn) (any, error) {
	it, err := h.findShopping(ctx, in)
	if err != nil {
		return nil, err
	}
	add := in.AddToStock == nil || *in.AddToStock
	done, err := h.a.Pantry.CheckOff(ctx, it.ID, add)
	if err != nil {
		return nil, err
	}
	return map[string]any{"bought": done.Name, "added_to_stock": add && done.ProductID != 0 && done.Quantity > 0}, nil
}

func (h *handlers) removeShopping(ctx context.Context, in shopRefIn) (any, error) {
	it, err := h.findShopping(ctx, in)
	if err != nil {
		return nil, err
	}
	if err := h.a.Store.DeleteShoppingItem(ctx, it.ID); err != nil {
		return nil, err
	}
	if h.a.Todo != nil && it.HAUID != "" {
		if err := h.a.Todo.Remove(ctx, it.HAUID); err != nil {
			return map[string]any{"removed": it.Name, "warning": "not removed from Home Assistant: " + err.Error()}, nil
		}
	}
	h.a.Changed()
	return map[string]any{"removed": it.Name}, nil
}

func (h *handlers) fillShopping(ctx context.Context, in fillIn) (any, error) {
	opt := pantry.GenerateOptions{LowStock: in.LowStock, Deals: in.Deals}
	for _, rr := range in.Recipes {
		r, err := h.recipe(ctx, rr.Name)
		if err != nil {
			return nil, err
		}
		opt.Recipes = append(opt.Recipes, pantry.RecipeServings{RecipeID: r.ID, Servings: rr.Servings})
	}
	if !opt.LowStock && !opt.Deals && len(opt.Recipes) == 0 {
		opt.LowStock, opt.Deals = true, true
	}
	added, err := h.a.Pantry.Generate(ctx, opt)
	if err != nil {
		return nil, err
	}
	return map[string]any{"added_or_updated": added}, nil
}

func (h *handlers) getPreferences(ctx context.Context, _ empty) (any, error) {
	ps, err := h.a.Store.Preferences(ctx)
	if err != nil {
		return nil, err
	}
	liked := []string{}
	disliked := []string{}
	evs, err := h.a.Store.Products(ctx)
	if err == nil {
		for _, p := range evs {
			if p.Rating > 0 {
				liked = append(liked, p.Name)
			} else if p.Rating < 0 {
				disliked = append(disliked, p.Name)
			}
		}
	}
	return map[string]any{"preferences": ps, "liked_products": liked, "disliked_products": disliked}, nil
}

var prefKinds = map[string]bool{"like": true, "dislike": true, "allergy": true, "diet": true, "store": true, "note": true}

func (h *handlers) setPreference(ctx context.Context, in prefIn) (any, error) {
	kind := strings.ToLower(strings.TrimSpace(in.Kind))
	if !prefKinds[kind] {
		return nil, fmt.Errorf("kind must be one of like, dislike, allergy, diet, store, note")
	}
	p := store.Preference{Kind: kind, Subject: strings.TrimSpace(in.Subject), Note: in.Note}
	if p.Subject == "" {
		return nil, errors.New("subject is required")
	}
	if err := h.a.Store.SavePreference(ctx, &p, time.Now()); err != nil {
		return nil, err
	}
	return map[string]any{"saved": p}, nil
}

func (h *handlers) removePreference(ctx context.Context, in prefIn) (any, error) {
	if err := h.a.Store.DeletePreference(ctx, strings.ToLower(in.Kind), in.Subject); err != nil {
		return nil, err
	}
	return map[string]any{"removed": in.Kind + ": " + in.Subject}, nil
}

func containsFold(list []string, s string) bool {
	for _, x := range list {
		if strings.EqualFold(x, s) {
			return true
		}
	}
	return false
}

// mealIdeas gathers what Claude needs to invent a dish the household
// would actually eat. Offers are only for products the household buys
// (tracked or in the pantry), so a cod sale does not become a cod dinner
// for people who never eat cod.
func (h *handlers) mealIdeas(ctx context.Context, _ empty) (any, error) {
	now := time.Now()
	recipes, err := h.a.Store.Recipes(ctx)
	if err != nil {
		return nil, err
	}
	prefs, err := h.a.Store.Preferences(ctx)
	if err != nil {
		return nil, err
	}
	products, err := h.a.Store.Products(ctx)
	if err != nil {
		return nil, err
	}
	evs, err := h.a.Deals.EvaluateAll(ctx, now)
	if err != nil {
		return nil, err
	}
	stock, err := h.a.Pantry.Inventory(ctx, false)
	if err != nil {
		return nil, err
	}

	// Usual ingredients: how many saved recipes use each one.
	count := map[string]int{}
	names := map[string]string{}
	var saved []string
	for _, r := range recipes {
		saved = append(saved, r.Name)
		seen := map[string]bool{}
		for _, ing := range r.Ingredients {
			k := strings.ToLower(strings.TrimSpace(ing.Name))
			if k == "" || seen[k] {
				continue
			}
			seen[k] = true
			count[k]++
			names[k] = strings.TrimSpace(ing.Name)
		}
	}
	type usual struct {
		Name    string `json:"name"`
		Recipes int    `json:"in_recipes"`
	}
	var usualIng []usual
	for k, n := range count {
		usualIng = append(usualIng, usual{names[k], n})
	}
	sort.Slice(usualIng, func(i, j int) bool {
		if usualIng[i].Recipes != usualIng[j].Recipes {
			return usualIng[i].Recipes > usualIng[j].Recipes
		}
		return usualIng[i].Name < usualIng[j].Name
	})
	var bought []string
	for _, p := range products {
		bought = append(bought, p.Name)
	}
	byKind := map[string][]string{}
	for _, p := range prefs {
		v := p.Subject
		if p.Note != "" {
			v += " (" + p.Note + ")"
		}
		byKind[p.Kind] = append(byKind[p.Kind], v)
	}

	var have []map[string]any
	for _, lv := range stock {
		if lv.Quantity <= 0 {
			continue
		}
		m := map[string]any{"name": lv.Product.Name, "quantity": pantry.FormatQty(lv.Quantity, lv.Unit)}
		if lv.NextExpiry != nil {
			m["best_before"] = lv.NextExpiry.Local().Format("2006-01-02")
			if lv.NextExpiry.Sub(now) < 4*24*time.Hour {
				m["use_soon"] = true
			}
		}
		have = append(have, m)
	}
	var sale []map[string]any
	for _, ev := range evs {
		b := ev.Best
		if b == nil {
			continue
		}
		name := b.Heading
		if b.Label != "" {
			name = b.Label
		}
		sale = append(sale, map[string]any{"product": ev.Product.Name, "offer": name, "dealer": b.Dealer,
			"unit_price": deals.FormatKr(b.Value()) + " " + ev.Label, "rating": ev.Rating})
	}
	return map[string]any{
		"saved_recipes":     saved,
		"usual_ingredients": usualIng,
		"products_they_buy": bought,
		"likes":             byKind["like"],
		"dislikes":          byKind["dislike"],
		"allergies":         byKind["allergy"],
		"diets":             byKind["diet"],
		"in_stock":          have,
		"on_sale_they_buy":  sale,
		"guidance": "Build dishes from usual_ingredients, products_they_buy, likes and in_stock, preferring what is use_soon or on_sale_they_buy. " +
			"Never use dislikes or allergies. Do not build a dish around food that appears nowhere above (for example fish they never buy) just because it is cheap, unless the user asks for something new. " +
			"Do not repeat saved_recipes. Basics (salt, oil, spices, onion, garlic) can be assumed.",
	}, nil
}

func (h *handlers) searchWebRecipes(ctx context.Context, in webSearchIn) (any, error) {
	counts, synced, err := h.a.Store.WebRecipeSources(ctx)
	if err != nil {
		return nil, err
	}
	var sources []map[string]any
	for _, src := range h.a.RecipeSources() {
		m := map[string]any{"name": src.Name, "recipes": counts[src.Name]}
		if t, ok := synced[src.Name]; ok {
			m["last_checked"] = t.Local().Format("2006-01-02")
		} else {
			m["last_checked"] = "first read in progress"
		}
		sources = append(sources, m)
	}
	byNutrition := in.MaxKcal > 0 || in.MinProtein > 0 || in.Sort != ""
	if len(in.Have) == 0 && strings.TrimSpace(in.Query) == "" && !byNutrition {
		if done, todo, err := h.a.Store.CountWebNutrition(ctx); err == nil && h.a.Nutrition != nil {
			return map[string]any{"sources": sources, "nutrition": map[string]int{"worked_out": done, "left": todo}}, nil
		}
		return map[string]any{"sources": sources}, nil
	}
	source := in.Source
	if source != "" {
		// Accept "det glade kjøkken", "detgladekjokken.no" and the like.
		want := siteKey(source)
		for _, src := range h.a.RecipeSources() {
			if n := siteKey(src.Name); strings.Contains(n, want) || strings.Contains(want, n) {
				source = src.Name
			}
		}
	}
	all, err := h.a.Store.WebRecipes(ctx, source)
	if err != nil {
		return nil, err
	}
	prefs, err := h.a.Store.Preferences(ctx)
	if err != nil {
		return nil, err
	}
	var avoid []string
	for _, p := range prefs {
		if p.Kind == "dislike" || p.Kind == "allergy" {
			avoid = append(avoid, p.Subject)
		}
	}
	limit := in.Limit
	if limit <= 0 || limit > 30 {
		limit = 8
	}
	nut, err := h.a.Store.WebNutritionAll(ctx)
	if err != nil {
		return nil, err
	}
	var hits []webrecipes.Hit
	var unknown int
	if byNutrition {
		if hits, unknown, err = filterByNutrition(webrecipes.Search(all, in.Have, in.Query, avoid, 0), nut, in, limit); err != nil {
			return nil, err
		}
	} else {
		hits = webrecipes.Search(all, in.Have, in.Query, avoid, limit)
	}
	out := []map[string]any{}
	for _, hit := range hits {
		r := hit.Recipe
		m := map[string]any{"name": r.Name, "source": r.Source, "url": r.URL, "ingredients": len(r.Ingredients)}
		if len(hit.Uses) > 0 {
			m["uses"] = hit.Uses
		}
		if r.TotalMinutes > 0 {
			m["minutes"] = r.TotalMinutes
		}
		if r.Category != "" {
			m["category"] = r.Category
		}
		if r.Image != "" {
			m["image"] = r.Image
		}
		if n, ok := nut[r.URL]; ok {
			m["per_portion"] = roundNutrients(n.PerServing())
			m["servings"] = n.Servings
		}
		out = append(out, m)
	}
	res := map[string]any{"count": len(out), "results": out, "searched": len(all), "sources": sources}
	if unknown > 0 {
		res["nutrition_not_worked_out_yet"] = unknown
	}
	if !in.Images {
		return res, nil
	}
	var pics []mcp.Content
	for _, hit := range hits {
		if len(pics) == maxPictures {
			break
		}
		if img, mime, err := h.picture(ctx, hit.Recipe.Image); err == nil {
			pics = append(pics, &mcp.TextContent{Text: hit.Recipe.Name + ":"}, &mcp.ImageContent{Data: img, MIMEType: mime})
		}
	}
	return withImages{Data: res, Images: pics}, nil
}

func (h *handlers) getWebRecipe(ctx context.Context, in webRecipeRef) (any, error) {
	r, err := h.a.Store.GetWebRecipe(ctx, in.Recipe)
	if errors.Is(err, store.ErrNotFound) {
		return nil, fmt.Errorf("no web recipe %q; use search_web_recipes", in.Recipe)
	}
	if err != nil {
		return nil, err
	}
	b, err := json.Marshal(r)
	if err != nil {
		return nil, err
	}
	var out map[string]any
	if err := json.Unmarshal(b, &out); err != nil {
		return nil, err
	}
	if n, err := h.a.Store.WebNutrition(ctx, r.URL); err == nil && n.Error == "" {
		out["nutrition"] = nutritionView(n)
	} else if h.a.Nutrition != nil {
		out["nutrition"] = "not worked out yet"
	}
	return out, nil
}

var asciiFold = strings.NewReplacer("ø", "o", "æ", "ae", "å", "a", " ", "")

// siteKey compares website names loosely: "Det glade kjøkken" and
// "detgladekjokken.no" match (the caller checks containment both ways).
func siteKey(s string) string {
	return asciiFold.Replace(match.Normalize(s))
}

const (
	maxPictures   = 6
	maxPictureLen = 800 << 10
)

var pictureClient = &http.Client{Timeout: 10 * time.Second}

// picture downloads a recipe picture. Too large or not an image: an error.
func (h *handlers) picture(ctx context.Context, url string) ([]byte, string, error) {
	return fetchImage(ctx, url, maxPictureLen)
}

// fetchImage downloads a picture of at most limit bytes.
func fetchImage(ctx context.Context, url string, limit int) ([]byte, string, error) {
	if url == "" {
		return nil, "", errors.New("no picture")
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
	if err != nil {
		return nil, "", err
	}
	req.Header.Set("User-Agent", "kjokkenhjelp/1.0 (personal recipe collection)")
	resp, err := pictureClient.Do(req)
	if err != nil {
		return nil, "", err
	}
	defer resp.Body.Close()
	mime := strings.TrimSpace(strings.Split(resp.Header.Get("Content-Type"), ";")[0])
	if resp.StatusCode != http.StatusOK || !strings.HasPrefix(mime, "image/") {
		return nil, "", fmt.Errorf("picture: %s %s", resp.Status, mime)
	}
	b, err := io.ReadAll(io.LimitReader(resp.Body, int64(limit)+1))
	if err != nil {
		return nil, "", err
	}
	if len(b) > limit {
		return nil, "", errors.New("picture too large")
	}
	return b, mime, nil
}
