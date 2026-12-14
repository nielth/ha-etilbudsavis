// Package pantry is the household logic on top of the store: stock with
// expiry dates, recipes you can cook (and what they cost this week), and a
// shopping list built from low stock, recipes and deals.
package pantry

import (
	"context"
	"errors"
	"fmt"
	"math"
	"slices"
	"sort"
	"strings"
	"time"

	"ha-etilbudsavis/internal/deals"
	"ha-etilbudsavis/internal/i18n"
	"ha-etilbudsavis/internal/match"
	"ha-etilbudsavis/internal/store"
)

type Service struct {
	Store *store.Store
	Deals *deals.Engine
	NowFn func() time.Time
	// OnChange is called after stock or shopping list changes (used to
	// push state to Home Assistant). May be nil.
	OnChange func()
}

func (s *Service) now() time.Time {
	if s.NowFn != nil {
		return s.NowFn()
	}
	return time.Now()
}

func (s *Service) changed() {
	if s.OnChange != nil {
		s.OnChange()
	}
}

// ResolveProduct finds a product by name or slug. With create, an unknown
// name becomes a new product that matches offers by its own name.
func (s *Service) ResolveProduct(ctx context.Context, name, unit string, create bool) (store.Product, error) {
	p, err := s.Store.FindProduct(ctx, name)
	if errors.Is(err, store.ErrNotFound) {
		// The same words in another order: "filtermalt kaffe" is "Kaffe filtermalt".
		if q, ok, ferr := s.sameWords(ctx, name); ferr != nil {
			return p, ferr
		} else if ok {
			return q, nil
		}
	}
	if err == nil || !errors.Is(err, store.ErrNotFound) || !create {
		if errors.Is(err, store.ErrNotFound) {
			return p, fmt.Errorf("product %q not found", name)
		}
		return p, err
	}
	unit = NormalizeUnit(unit)
	p = store.Product{
		Name: strings.TrimSpace(name),
		Rule: match.Rule{Include: []string{strings.ToLower(strings.TrimSpace(name))}, Base: BaseForUnit(unit)},
		// Pantry-only: stock is kept, but no deal alerts or weekly picks
		// until the user asks to track it.
		Watch:     false,
		StockUnit: unit,
	}
	err = s.Store.SaveProduct(ctx, &p, s.now())
	return p, err
}

// --- stock -------------------------------------------------------------

// StockLevel is the total of a product's lots.
type StockLevel struct {
	Product    store.Product `json:"product"`
	Quantity   float64       `json:"quantity"`
	Unit       string        `json:"unit"`
	Lots       []store.Lot   `json:"lots,omitempty"`
	Low        bool          `json:"low"`
	NextExpiry *time.Time    `json:"next_expiry,omitempty"`
}

func (s *Service) Stock(ctx context.Context, p store.Product) (StockLevel, error) {
	lots, err := s.Store.Lots(ctx, p.ID)
	if err != nil {
		return StockLevel{}, err
	}
	lv := StockLevel{Product: p, Unit: p.StockUnit, Lots: lots}
	for _, l := range lots {
		lv.Quantity += l.Quantity
		if l.BestBefore != nil && (lv.NextExpiry == nil || l.BestBefore.Before(*lv.NextExpiry)) {
			lv.NextExpiry = l.BestBefore
		}
	}
	lv.Quantity = round3(lv.Quantity)
	lv.Low = p.MinStock > 0 && lv.Quantity < p.MinStock
	return lv, nil
}

// Inventory returns stock for all products that have any, or that track a
// minimum.
func (s *Service) Inventory(ctx context.Context, includeEmpty bool) ([]StockLevel, error) {
	products, err := s.Store.Products(ctx)
	if err != nil {
		return nil, err
	}
	var out []StockLevel
	for _, p := range products {
		lv, err := s.Stock(ctx, p)
		if err != nil {
			return nil, err
		}
		if lv.Quantity > 0 || includeEmpty || p.MinStock > 0 {
			out = append(out, lv)
		}
	}
	return out, nil
}

// AddStock adds a lot. Quantity is converted to the product's stock unit.
func (s *Service) AddStock(ctx context.Context, p store.Product, qty float64, unit, location string, bestBefore *time.Time, note string) (store.Lot, error) {
	if qty <= 0 {
		return store.Lot{}, errors.New("quantity must be positive")
	}
	if unit == "" {
		unit = p.StockUnit
	}
	q, err := Convert(qty, unit, p.StockUnit)
	if err != nil {
		return store.Lot{}, fmt.Errorf("%s is stocked in %s: %w", p.Name, p.StockUnit, err)
	}
	now := s.now()
	if bestBefore == nil && p.ShelfLifeDays > 0 {
		t := now.AddDate(0, 0, p.ShelfLifeDays)
		bestBefore = &t
	}
	if location == "" {
		location = p.DefaultLocation
	}
	lot := store.Lot{ProductID: p.ID, Quantity: round3(q), Location: location, BestBefore: bestBefore, AddedAt: now, Note: note}
	if err := s.Store.AddLot(ctx, &lot); err != nil {
		return lot, err
	}
	s.changed()
	return lot, nil
}

// ConsumeStock takes from the lots that expire first. It returns how much
// was missing if there was not enough.
func (s *Service) ConsumeStock(ctx context.Context, p store.Product, qty float64, unit string) (float64, error) {
	if unit == "" {
		unit = p.StockUnit
	}
	q, err := Convert(qty, unit, p.StockUnit)
	if err != nil {
		return 0, fmt.Errorf("%s is stocked in %s: %w", p.Name, p.StockUnit, err)
	}
	missing, err := s.consume(ctx, p, q)
	if err == nil {
		s.changed()
	}
	return missing, err
}

func (s *Service) consume(ctx context.Context, p store.Product, q float64) (float64, error) {
	lots, err := s.Store.Lots(ctx, p.ID)
	if err != nil {
		return 0, err
	}
	for _, l := range lots {
		if q <= 1e-9 {
			break
		}
		if l.Quantity <= q+1e-9 {
			q -= l.Quantity
			if err := s.Store.DeleteLot(ctx, l.ID); err != nil {
				return 0, err
			}
			continue
		}
		l.Quantity = round3(l.Quantity - q)
		q = 0
		if err := s.Store.UpdateLot(ctx, l); err != nil {
			return 0, err
		}
	}
	return round3(math.Max(q, 0)), nil
}

// SetStock sets the total (e.g. from a Home Assistant number entity).
func (s *Service) SetStock(ctx context.Context, p store.Product, qty float64, unit string) (StockLevel, error) {
	if unit == "" {
		unit = p.StockUnit
	}
	q, err := Convert(qty, unit, p.StockUnit)
	if err != nil {
		return StockLevel{}, err
	}
	if q < 0 {
		return StockLevel{}, errors.New("quantity cannot be negative")
	}
	cur, err := s.Stock(ctx, p)
	if err != nil {
		return cur, err
	}
	diff := round3(q - cur.Quantity)
	switch {
	case diff > 0:
		if _, err := s.AddStock(ctx, p, diff, p.StockUnit, "", nil, "adjusted"); err != nil {
			return cur, err
		}
	case diff < 0:
		if _, err := s.consume(ctx, p, -diff); err != nil {
			return cur, err
		}
		s.changed()
	}
	return s.Stock(ctx, p)
}

// ExpiringLot is a lot with its product name.
type ExpiringLot struct {
	store.Lot
	Product  string `json:"product"`
	Unit     string `json:"unit"`
	DaysLeft int    `json:"days_left"`
}

// Expiring lists lots with best-before within days (negative days left
// means expired).
func (s *Service) Expiring(ctx context.Context, days int) ([]ExpiringLot, error) {
	products, err := s.Store.Products(ctx)
	if err != nil {
		return nil, err
	}
	names := map[int64]store.Product{}
	for _, p := range products {
		names[p.ID] = p
	}
	lots, err := s.Store.Lots(ctx, 0)
	if err != nil {
		return nil, err
	}
	today := startOfDay(s.now())
	limit := today.AddDate(0, 0, days)
	var out []ExpiringLot
	for _, l := range lots {
		if l.BestBefore == nil || l.BestBefore.After(limit) {
			continue
		}
		p := names[l.ProductID]
		left := int(math.Round(startOfDay(*l.BestBefore).Sub(today).Hours() / 24))
		out = append(out, ExpiringLot{Lot: l, Product: p.Name, Unit: p.StockUnit, DaysLeft: left})
	}
	return out, nil
}

// --- recipes -----------------------------------------------------------

// IngredientStatus is one ingredient checked against stock and prices.
type IngredientStatus struct {
	store.Ingredient
	Product   string  `json:"product,omitempty"`
	Needed    float64 `json:"needed"`
	Have      float64 `json:"have"`
	Missing   float64 `json:"missing"`
	Tracked   bool    `json:"tracked"` // linked to a product with stock
	Unit      string  `json:"unit"`
	CostNow   float64 `json:"cost_now,omitempty"`   // at best current offer
	CostUsual float64 `json:"cost_usual,omitempty"` // at typical sale price
	Deal      string  `json:"deal,omitempty"`
	Rating    string  `json:"rating,omitempty"`
}

// RecipeStatus says whether a recipe can be cooked and what it costs.
type RecipeStatus struct {
	Recipe      store.Recipe       `json:"recipe"`
	Servings    int                `json:"servings"`
	Ingredients []IngredientStatus `json:"ingredients"`
	CanCook     bool               `json:"can_cook"`
	MissingN    int                `json:"missing_count"`
	Untracked   int                `json:"untracked_count"`
	CostNow     float64            `json:"cost_now"`
	CostUsual   float64            `json:"cost_usual"`
	OnSale      int                `json:"ingredients_on_sale"`
	Blocked     string             `json:"blocked,omitempty"` // by an allergy/dislike preference
}

// CheckRecipe evaluates a recipe for the given servings (0: as written).
func (s *Service) CheckRecipe(ctx context.Context, r store.Recipe, servings int, evals map[int64]deals.Evaluation) (RecipeStatus, error) {
	scale := 1.0
	if servings > 0 && r.Servings > 0 {
		scale = float64(servings) / float64(r.Servings)
	} else {
		servings = r.Servings
	}
	st := RecipeStatus{Recipe: r, Servings: servings, CanCook: true}
	for _, ing := range r.Ingredients {
		is := IngredientStatus{Ingredient: ing, Needed: round3(ing.Quantity * scale), Unit: NormalizeUnit(ing.Unit)}
		if ing.ProductID == 0 {
			st.Untracked++
			st.Ingredients = append(st.Ingredients, is)
			continue
		}
		p, err := s.Store.GetProduct(ctx, ing.ProductID)
		if err != nil {
			return st, err
		}
		is.Product, is.Tracked = p.Name, true
		lv, err := s.Stock(ctx, p)
		if err != nil {
			return st, err
		}
		if have, err := Convert(lv.Quantity, p.StockUnit, is.Unit); err == nil {
			is.Have = round3(have)
		} else {
			// Units do not convert (recipe says "1 boks", stock in g):
			// any stock counts as enough.
			if lv.Quantity > 0 {
				is.Have = is.Needed
			}
		}
		is.Missing = round3(math.Max(0, is.Needed-is.Have))
		if is.Missing > 1e-9 && !ing.Optional {
			st.CanCook = false
			st.MissingN++
		}
		if ev, ok := evals[p.ID]; ok {
			amount, ok := ToBase(is.Needed, is.Unit, ev.Base)
			if ok && ev.Best != nil {
				is.CostNow = round2(amount * ev.Best.Value())
				is.Deal = fmt.Sprintf("%s %s %s", ev.Best.Dealer, deals.FormatKr(ev.Best.Value()), ev.Label)
				is.Rating = string(ev.Rating)
				if ev.Rating == deals.Excellent || ev.Rating == deals.Good {
					st.OnSale++
				}
			}
			if ok && ev.Stats.Median > 0 {
				is.CostUsual = round2(amount * ev.Stats.Median)
			}
			st.CostNow += is.CostNow
			st.CostUsual += is.CostUsual
		}
		st.Ingredients = append(st.Ingredients, is)
	}
	st.CostNow, st.CostUsual = round2(st.CostNow), round2(st.CostUsual)
	return st, nil
}

// CookRecipe removes the ingredients from stock and records the date.
func (s *Service) CookRecipe(ctx context.Context, r store.Recipe, servings int) (map[string]float64, error) {
	scale := 1.0
	if servings > 0 && r.Servings > 0 {
		scale = float64(servings) / float64(r.Servings)
	}
	short := map[string]float64{}
	for _, ing := range r.Ingredients {
		if ing.ProductID == 0 || ing.Quantity <= 0 {
			continue
		}
		p, err := s.Store.GetProduct(ctx, ing.ProductID)
		if err != nil {
			return short, err
		}
		q, err := Convert(ing.Quantity*scale, ing.Unit, p.StockUnit)
		if err != nil {
			// Not convertible: skip rather than guess.
			continue
		}
		missing, err := s.consume(ctx, p, q)
		if err != nil {
			return short, err
		}
		if missing > 0 {
			short[p.Name] = missing
		}
	}
	now := s.now()
	r.LastCooked = &now
	if err := s.Store.SaveRecipe(ctx, &r, now); err != nil {
		return short, err
	}
	s.changed()
	return short, nil
}

// Suggestion ranks a recipe for "what should I cook".
type Suggestion struct {
	RecipeStatus
	Score  float64  `json:"score"`
	Reason []string `json:"reasons"`
}

// SuggestRecipes ranks recipes by what is in stock, what is on sale,
// rating and how long since they were cooked. Recipes with an allergy
// or dislike are left out. have lists food the user says they have now
// ("kjøttdeig", "røde linser"): recipes using it rank first.
func (s *Service) SuggestRecipes(ctx context.Context, limit int, have ...string) ([]Suggestion, error) {
	recipes, err := s.Store.Recipes(ctx)
	if err != nil {
		return nil, err
	}
	evals, err := s.evalMap(ctx)
	if err != nil {
		return nil, err
	}
	prefs, err := s.Store.Preferences(ctx)
	if err != nil {
		return nil, err
	}
	now := s.now()
	var out []Suggestion
	for _, r := range recipes {
		st, err := s.CheckRecipe(ctx, r, 0, evals)
		if err != nil {
			return nil, err
		}
		if b := blockedBy(r, prefs); b != "" {
			continue
		}
		sg := Suggestion{RecipeStatus: st}
		if uses := usesFood(r, have); len(uses) > 0 {
			sg.Score += 30 * float64(len(uses))
			sg.Reason = append(sg.Reason, i18n.T("uses %s", strings.Join(uses, ", ")))
		} else if len(have) > 0 {
			sg.Score -= 30
		}
		tracked := len(r.Ingredients) - st.Untracked
		if tracked > 0 {
			have := float64(tracked-st.MissingN) / float64(tracked)
			sg.Score += 40 * have
			if st.CanCook {
				sg.Reason = append(sg.Reason, i18n.T("everything in stock"))
			} else {
				sg.Reason = append(sg.Reason, i18n.T("%d ingredient(s) missing", st.MissingN))
			}
		}
		if st.OnSale > 0 {
			sg.Score += 10 * float64(st.OnSale)
			sg.Reason = append(sg.Reason, i18n.T("%d ingredient(s) on a good sale", st.OnSale))
		}
		if st.CostUsual > 0 && st.CostNow > 0 && st.CostNow < st.CostUsual {
			sg.Score += 10
			sg.Reason = append(sg.Reason, i18n.T("cheaper than usual (%s vs %s kr)", deals.FormatKr(st.CostNow), deals.FormatKr(st.CostUsual)))
		}
		sg.Score += 8 * float64(r.Rating)
		if r.LastCooked == nil {
			sg.Score += 5
		} else {
			days := now.Sub(*r.LastCooked).Hours() / 24
			sg.Score += math.Min(days, 30) / 3
			if days < 4 {
				sg.Score -= 20
				sg.Reason = append(sg.Reason, i18n.T("cooked recently"))
			}
		}
		// Uses food that is about to expire.
		for _, is := range st.Ingredients {
			if !is.Tracked || is.Have <= 0 {
				continue
			}
			p, _ := s.Store.GetProduct(ctx, is.ProductID)
			lv, _ := s.Stock(ctx, p)
			if lv.NextExpiry != nil && lv.NextExpiry.Sub(now) < 4*24*time.Hour {
				sg.Score += 15
				sg.Reason = append(sg.Reason, i18n.T("uses %s before it expires", p.Name))
			}
		}
		out = append(out, sg)
	}
	sort.SliceStable(out, func(i, j int) bool { return out[i].Score > out[j].Score })
	if limit > 0 && len(out) > limit {
		out = out[:limit]
	}
	return out, nil
}

// usesFood returns the foods in have that a recipe uses. "røde linser"
// matches the ingredient "linser, røde" and "rødelinser": every word of
// the food must appear in one ingredient.
func usesFood(r store.Recipe, have []string) []string {
	var out []string
	for _, food := range have {
		words := strings.Fields(match.Normalize(food))
		if len(words) == 0 {
			continue
		}
		for _, ing := range r.Ingredients {
			text := match.Normalize(ing.Name)
			all := true
			for _, w := range words {
				if !strings.Contains(text, w) {
					all = false
					break
				}
			}
			if all {
				out = append(out, strings.TrimSpace(food))
				break
			}
		}
	}
	return out
}

func blockedBy(r store.Recipe, prefs []store.Preference) string {
	for _, p := range prefs {
		if p.Kind != "allergy" && p.Kind != "dislike" {
			continue
		}
		subj := match.Normalize(p.Subject)
		if subj == "" {
			continue
		}
		for _, ing := range r.Ingredients {
			if strings.Contains(match.Normalize(ing.Name), subj) {
				return p.Kind + ": " + p.Subject
			}
		}
	}
	return ""
}

// RecipeStatusWithBlock adds the preference check to CheckRecipe.
func (s *Service) RecipeStatusWithBlock(ctx context.Context, r store.Recipe, servings int) (RecipeStatus, error) {
	evals, err := s.evalMap(ctx)
	if err != nil {
		return RecipeStatus{}, err
	}
	st, err := s.CheckRecipe(ctx, r, servings, evals)
	if err != nil {
		return st, err
	}
	prefs, err := s.Store.Preferences(ctx)
	if err != nil {
		return st, err
	}
	st.Blocked = blockedBy(r, prefs)
	return st, nil
}

func (s *Service) evalMap(ctx context.Context) (map[int64]deals.Evaluation, error) {
	evs, err := s.Deals.EvaluateAll(ctx, s.now())
	if err != nil {
		return nil, err
	}
	m := map[int64]deals.Evaluation{}
	for _, e := range evs {
		m[e.Product.ID] = e
	}
	return m, nil
}

// --- shopping list -----------------------------------------------------

// AddShopping adds an item, merging with an open item for the same
// product (or name) and unit.
func (s *Service) AddShopping(ctx context.Context, it store.ShoppingItem) (store.ShoppingItem, error) {
	now := s.now()
	it.Unit = NormalizeUnit(it.Unit)
	if it.Quantity == 0 {
		it.Unit = ""
	}
	if it.Reason == "" {
		it.Reason = "manual"
	}
	open, err := s.Store.ShoppingItems(ctx, false, now)
	if err != nil {
		return it, err
	}
	for _, o := range open {
		same := (it.ProductID != 0 && o.ProductID == it.ProductID) || match.Normalize(o.Name) == match.Normalize(it.Name)
		if !same {
			continue
		}
		if it.Quantity > 0 {
			if q, err := Convert(it.Quantity, it.Unit, o.Unit); err == nil && o.Quantity > 0 {
				o.Quantity = round3(o.Quantity + q)
			} else if o.Quantity == 0 {
				o.Quantity, o.Unit = it.Quantity, it.Unit
			}
		}
		if it.Note != "" && !strings.Contains(o.Note, it.Note) {
			o.Note = strings.TrimSpace(o.Note + "; " + it.Note)
		}
		err := s.Store.SaveShoppingItem(ctx, &o, now)
		s.changed()
		return o, err
	}
	err = s.Store.SaveShoppingItem(ctx, &it, now)
	s.changed()
	return it, err
}

// CheckOff marks an item bought. With addToStock, a linked product's
// stock grows by the item's quantity.
func (s *Service) CheckOff(ctx context.Context, id int64, addToStock bool) (store.ShoppingItem, error) {
	now := s.now()
	items, err := s.Store.ShoppingItems(ctx, true, now)
	if err != nil {
		return store.ShoppingItem{}, err
	}
	for _, it := range items {
		if it.ID != id {
			continue
		}
		if it.Done {
			return it, nil
		}
		it.Done, it.DoneAt = true, &now
		if err := s.Store.SaveShoppingItem(ctx, &it, now); err != nil {
			return it, err
		}
		if addToStock && it.ProductID != 0 && it.Quantity > 0 {
			p, err := s.Store.GetProduct(ctx, it.ProductID)
			if err == nil {
				if _, err := s.AddStock(ctx, p, it.Quantity, it.Unit, "", nil, "bought"); err != nil {
					return it, fmt.Errorf("checked off, but stock not updated: %w", err)
				}
			}
		}
		s.changed()
		return it, nil
	}
	return store.ShoppingItem{}, store.ErrNotFound
}

// GenerateOptions selects what goes onto the list.
type GenerateOptions struct {
	LowStock bool `json:"low_stock"`
	// Deals: add products with an excellent deal now and stock below
	// target_stock ("stock up").
	Deals   bool             `json:"deals"`
	Recipes []RecipeServings `json:"recipes,omitempty"`
}

type RecipeServings struct {
	RecipeID int64 `json:"recipe_id"`
	Servings int   `json:"servings,omitempty"`
}

// Generate fills the shopping list. It returns the items added or updated.
func (s *Service) Generate(ctx context.Context, opt GenerateOptions) ([]store.ShoppingItem, error) {
	evals, err := s.evalMap(ctx)
	if err != nil {
		return nil, err
	}
	var added []store.ShoppingItem
	add := func(it store.ShoppingItem) error {
		if it.ProductID != 0 {
			if ev, ok := evals[it.ProductID]; ok && ev.Best != nil {
				it.Note = strings.TrimSpace(it.Note + " " + DealNote(ev))
			}
		}
		saved, err := s.AddShopping(ctx, it)
		if err == nil {
			added = append(added, saved)
		}
		return err
	}
	products, err := s.Store.Products(ctx)
	if err != nil {
		return nil, err
	}
	for _, p := range products {
		lv, err := s.Stock(ctx, p)
		if err != nil {
			return nil, err
		}
		ev := evals[p.ID]
		switch {
		case opt.LowStock && lv.Low:
			want := p.TargetStock
			if want <= 0 {
				want = p.MinStock
			}
			if err := add(store.ShoppingItem{ProductID: p.ID, Name: p.Name, Quantity: round3(want - lv.Quantity), Unit: p.StockUnit,
				Reason: "low_stock", Note: i18n.T("have %s %s.", trimNum(lv.Quantity), p.StockUnit)}); err != nil {
				return nil, err
			}
		case opt.Deals && ev.Rating == deals.Excellent && p.TargetStock > 0 && lv.Quantity < p.TargetStock:
			if err := add(store.ShoppingItem{ProductID: p.ID, Name: p.Name, Quantity: round3(p.TargetStock - lv.Quantity), Unit: p.StockUnit,
				Reason: "deal", Note: i18n.T("stock up.")}); err != nil {
				return nil, err
			}
		}
	}
	for _, rs := range opt.Recipes {
		r, err := s.Store.GetRecipe(ctx, rs.RecipeID)
		if err != nil {
			return nil, fmt.Errorf("recipe %d: %w", rs.RecipeID, err)
		}
		st, err := s.CheckRecipe(ctx, r, rs.Servings, evals)
		if err != nil {
			return nil, err
		}
		for _, is := range st.Ingredients {
			switch {
			case is.Optional:
			case is.Tracked && is.Missing > 0:
				if err := add(store.ShoppingItem{ProductID: is.ProductID, Name: is.Product, Quantity: is.Missing, Unit: is.Unit,
					Reason: "recipe", Note: i18n.T("for %s.", r.Name)}); err != nil {
					return nil, err
				}
			case !is.Tracked:
				// Untracked: we cannot know, so add it unless it is a
				// typical staple with no quantity (salt, pepper).
				if is.Quantity > 0 {
					if err := add(store.ShoppingItem{Name: is.Name, Quantity: is.Needed, Unit: is.Unit, Reason: "recipe",
						Note: i18n.T("for %s (not tracked, check the cupboard).", r.Name)}); err != nil {
						return nil, err
					}
				}
			}
		}
	}
	return added, nil
}

// DealNote describes the best offer for a shopping list note.
func DealNote(ev deals.Evaluation) string {
	b := ev.Best
	note := i18n.T("Best: %s %s %s (%s kr", b.Dealer, deals.FormatKr(b.Value()), ev.Label, deals.FormatKr(b.Price))
	if b.Multibuy != "" {
		note += ", " + b.Multibuy
	}
	note += i18n.T(") until %s, %s.", i18n.Day(b.RunTill), strings.ToLower(ev.Rating.Label()))
	return note
}

// --- helpers -----------------------------------------------------------

func round3(v float64) float64 { return math.Round(v*1000) / 1000 }
func round2(v float64) float64 { return math.Round(v*100) / 100 }

func startOfDay(t time.Time) time.Time {
	y, m, d := t.Local().Date()
	return time.Date(y, m, d, 0, 0, 0, 0, time.Local)
}

func trimNum(v float64) string {
	s := fmt.Sprintf("%.3f", v)
	s = strings.TrimRight(strings.TrimRight(s, "0"), ".")
	return s
}

// FormatQty formats a quantity without trailing zeros: "1.5 kg".
func FormatQty(q float64, unit string) string {
	if q == 0 {
		return ""
	}
	return strings.TrimSpace(trimNum(q) + " " + unit)
}

// sameWords finds the product whose name has the same words as name, in
// any order.
func (s *Service) sameWords(ctx context.Context, name string) (store.Product, bool, error) {
	key := wordKey(name)
	if key == "" {
		return store.Product{}, false, nil
	}
	ps, err := s.Store.Products(ctx)
	if err != nil {
		return store.Product{}, false, err
	}
	for _, p := range ps {
		if wordKey(p.Name) == key {
			return p, true, nil
		}
	}
	return store.Product{}, false, nil
}

func wordKey(name string) string {
	w := strings.Fields(match.Normalize(name))
	slices.Sort(w)
	return strings.Join(w, " ")
}
