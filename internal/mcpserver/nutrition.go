package mcpserver

// Calorie tracking on the meny-scrape database: foods with nutrition,
// recipes built ingredient by ingredient (taking the food from the pantry),
// and the food diary. Registered only when nutrition is configured.

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"sort"
	"strings"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"kjokkenhjelp/internal/app"
	"kjokkenhjelp/internal/match"
	"kjokkenhjelp/internal/meny"
	"kjokkenhjelp/internal/pantry"
	"kjokkenhjelp/internal/store"
	"kjokkenhjelp/internal/webrecipes"
)

type foodSearchIn struct {
	Query string `json:"query" jsonschema:"food in Norwegian, e.g. 'gul løk', 'kremfløte', 'kyllingfilet'"`
	Limit int    `json:"limit,omitempty" jsonschema:"max results, default 8"`
}

type trackedRef struct {
	Recipe string `json:"recipe,omitempty" jsonschema:"recipe id or name; empty = the recipe being cooked (the last changed)"`
}

type createTrackedIn struct {
	Name      string  `json:"name"`
	Portions  float64 `json:"portions,omitempty" jsonschema:"how many portions the whole recipe makes; default 1, can be set later"`
	WebRecipe string  `json:"from_web_recipe,omitempty" jsonschema:"url or name of a recipe-website recipe to copy the ingredients from (with its nutrition); otherwise the recipe starts empty"`
}

// per100In is nutrition per 100 g for a food Meny does not have.
type per100In struct {
	Kcal    float64 `json:"kcal"`
	Protein float64 `json:"protein_g"`
	Fat     float64 `json:"fat_g"`
	Carbs   float64 `json:"carbs_g"`
	Fiber   float64 `json:"fiber_g,omitempty"`
}

type amountIn struct {
	Food     string    `json:"food" jsonschema:"the food as the user said it, e.g. 'gul løk', '2 dl kremfløte' -> 'kremfløte'"`
	DocID    string    `json:"doc_id,omitempty" jsonschema:"a food from search_foods, to choose a specific product"`
	Grams    float64   `json:"grams,omitempty" jsonschema:"weight in grams; or give quantity and unit"`
	Quantity float64   `json:"quantity,omitempty" jsonschema:"amount as the user said it, e.g. 1 (stk), 2 (dl), 10 (g)"`
	Unit     string    `json:"unit,omitempty" jsonschema:"g, kg, ml, dl, l, ss, ts or stk"`
	Per100   *per100In `json:"per_100g,omitempty" jsonschema:"only for food Meny does not have: nutrition per 100 g (your best estimate); saved as the user's own food"`
}

type addIngredientIn struct {
	trackedRef
	amountIn
	FromPantry *bool  `json:"from_pantry,omitempty" jsonschema:"take it out of the pantry too (default true; only when it is there)"`
	PantryItem string `json:"pantry_item,omitempty" jsonschema:"the pantry item's name when it differs from food"`
}

type changeIngredientIn struct {
	trackedRef
	Ingredient string  `json:"ingredient" jsonschema:"the ingredient's name or id in the recipe"`
	Grams      float64 `json:"grams" jsonschema:"the new total weight in grams; 0 removes it"`
}

type updateTrackedIn struct {
	trackedRef
	Rename   string  `json:"rename,omitempty"`
	Portions float64 `json:"portions,omitempty"`
	Delete   bool    `json:"delete,omitempty" jsonschema:"delete the recipe (diary entries made from it stay)"`
}

type logMealIn struct {
	trackedRef
	Portions   float64 `json:"portions,omitempty" jsonschema:"portions eaten, e.g. 1, 1.5, 2"`
	EatenGrams float64 `json:"eaten_grams,omitempty" jsonschema:"or: grams eaten (with total_grams for the whole pot)"`
	TotalGrams float64 `json:"total_grams,omitempty" jsonschema:"weight of all the cooked food; default: the raw ingredients' weight"`
	Date       string  `json:"date,omitempty" jsonschema:"YYYY-MM-DD; default today"`
	OneOff     bool    `json:"one_off,omitempty" jsonschema:"a meal put together once (a breakfast, a quick lunch), not a recipe to keep: the diary keeps it with its ingredients and the recipe is deleted afterwards"`
}

// setNutritionIn corrects nutrition per 100 g; only the values given change.
type setNutritionIn struct {
	Food   string   `json:"food,omitempty" jsonschema:"the food, e.g. 'gul løk'"`
	DocID  string   `json:"doc_id,omitempty" jsonschema:"the exact food (from search_foods, add_tracked_ingredient or a recipe's ingredients)"`
	Kcal   *float64 `json:"kcal,omitempty"`
	Prot   *float64 `json:"protein_g,omitempty"`
	Fat    *float64 `json:"fat_g,omitempty"`
	Carbs  *float64 `json:"carbs_g,omitempty"`
	Fiber  *float64 `json:"fiber_g,omitempty"`
	Source string   `json:"source,omitempty" jsonschema:"where the value comes from, e.g. 'Matvaretabellen: gul løk, rå'"`
}

type logFoodIn struct {
	amountIn
	Date       string `json:"date,omitempty" jsonschema:"YYYY-MM-DD; default today"`
	FromPantry bool   `json:"from_pantry,omitempty" jsonschema:"also take it out of the pantry"`
}

type diaryIn struct {
	Date string `json:"date,omitempty" jsonschema:"YYYY-MM-DD; default today"`
}

type entryRef struct {
	ID int `json:"id" jsonschema:"the diary entry id (from get_diary)"`
}

// nutritionNote is the instructions' part on calorie tracking.
func nutritionNote(a *app.App) string {
	if a.Meny == nil {
		return ""
	}
	return `

Calorie tracking (the user's account on the Meny website; nutrition from the Meny shop's products):
- Tracked recipes (create_tracked_recipe ...) hold ingredients in grams and are separate from the household recipes (save_recipe).
- Cooking along: when the user says what they use ("jeg bruker 1 gul løk", "4 gulrøtter", "2 dl kremfløte", "10 g olivenolje"),
  call add_tracked_ingredient for each, on the recipe being cooked (no recipe given = the last changed one; start one with
  create_tracked_recipe when they begin a new dish). It takes the food out of the pantry when it is there. Answer briefly with
  the grams counted and the running total. If Meny has no weight for one piece, estimate the grams and say so. If the food
  picked is wrong (see other_matches), fix it: change_tracked_ingredient to 0, then add_tracked_ingredient with the doc_id.
- Eating: ask how many portions the pot makes (update_tracked_recipe portions) if not known, then log_meal with portions eaten,
  or with eaten_grams and total_grams when they weighed it ("1,5 kg mat, jeg spiste 400 g"). Report what was eaten and what
  is left of the day's goal.
- One-off meals (a breakfast or lunch put together once, not a dish to make again): build it the same way (create_tracked_recipe
  named e.g. "Frokost", add_tracked_ingredient per food), then log_meal with one_off true, so the diary keeps it with its
  ingredients and the recipe list stays clean. Ask only if it is unclear whether they want to keep it as a recipe.
- Showing nutrition: by default kcal, protein and fiber (a table for several recipes or foods); fat and carbs only when the user
  asks. By voice, kcal and protein.
- Missing nutrients: foods carry check_nutrients when Meny leaves a value out (not_listed) or lists 0 (listed_as_0). Judge it:
  if the food clearly has it (fiber in vegetables, fruit, grains, bread, beans), set a typical value per 100 g for that food in
  Norway (Matvaretabellen) with set_food_nutrition, right away and without asking, and say it in one short line ("Meny oppgir
  ikke fiber for gul løk; jeg satte 1,6 g per 100 g fra Matvaretabellen"). Leave values that are right as 0 (no fat in onions,
  no fiber in meat, milk or oil), and never change what Meny lists unless the user asks.
- Single foods ("en yoghurt", "150 g kylling"): log_food. The day: get_diary.
- Choosing a recipe by nutrition: search_web_recipes with max_kcal, min_protein_g and sort (protein, kcal, protein_per_kcal,
  fiber); results show per_portion kcal, protein, fat, carbs, fiber. get_web_recipe shows the nutrition per ingredient.
  To cook and track one: create_tracked_recipe with from_web_recipe, then adjust with change_tracked_ingredient as they cook.
- Photos: tracked recipes can have a photo (has_photo). A picture the user sends in the chat cannot be passed on: give them the
  upload_page link to add it from their phone, or use set_tracked_recipe_photo with a link or a recipe website's picture.
  A recipe copied from a recipe website gets that site's picture. Return photos (images / image true) only when asked to see them.
- Deleting or changing: update_tracked_recipe (rename, portions, delete), change_tracked_ingredient (grams, 0 removes).
- These are estimates from typical weights and shop data; say so when it matters.`
}

func (h *handlers) registerNutrition(s *mcp.Server) {
	if h.a.Meny == nil {
		return
	}
	add(s, "search_foods", "Find foods in the Meny shop database with nutrition per 100 g (kcal, protein, fat, carbs, fiber), the plain item first. piece_g is the weight of one piece for loose produce (one onion).", true, h.searchFoods)
	add(s, "list_tracked_recipes", "The user's calorie-tracked recipes (the ones on the Meny website), with total and per-portion nutrition and whether each has a photo; the first is the one being cooked.", true, h.listTracked)
	add(s, "get_tracked_recipe", "A calorie-tracked recipe: ingredients with grams and nutrition, total, per portion, whether it has a photo. No recipe given: the one being cooked (last changed).", true, h.getTracked)
	add(s, "create_tracked_recipe", "Start a calorie-tracked recipe (saved on the Meny website), empty or copied from a recipe-website recipe. Then add ingredients as the user cooks with add_tracked_ingredient.", false, h.createTracked)
	add(s, "add_tracked_ingredient", "Add an ingredient to a calorie-tracked recipe as the user uses it (\"I'm using 1 gul løk\", \"10 g olivenolje\", \"2 dl kremfløte\"); the same food again adds to it. Finds the food in Meny, works out the grams (pieces of loose produce, dl and ss from the amount), and takes it out of the pantry when it is there. Say the grams used and the recipe's new total.", false, h.addIngredient)
	add(s, "change_tracked_ingredient", "Correct an ingredient's grams in a calorie-tracked recipe, or remove it (grams 0). The pantry is not changed.", false, h.changeIngredient)
	add(s, "update_tracked_recipe", "Rename a calorie-tracked recipe, set how many portions it makes, or delete it (with its photo; diary entries stay).", false, h.updateTracked)
	h.registerPhotos(s)
	add(s, "log_meal", "Write what the user ate of a calorie-tracked recipe to the food diary: portions (1, 1.5, 2) or grams eaten of the whole pot (eaten_grams with total_grams, the cooked weight). one_off for a meal put together once (breakfast, lunch): the diary keeps it and the recipe is removed. Returns the day's total against the calorie goal.", false, h.logMeal)
	add(s, "set_food_nutrition", "Correct a food's nutrition per 100 g for the user when Meny leaves a value out or lists 0 for something the food clearly has (fiber in onions, carrots, bread). Only the values given change. Kept as the user's own value on the Meny website, so the daily product update does not undo it; the food's ingredients in the user's recipes and the diary of the last 7 days are updated too.", false, h.setNutrition)
	add(s, "log_food", "Write a single food to the food diary (\"a yoghurt\", \"150 g kyllingfilet\").", false, h.logFood)
	add(s, "get_diary", "The food diary for a day: entries, total kcal, protein, fat, carbs, fiber, and the calorie goal with what is left.", true, h.getDiary)
	add(s, "delete_diary_entry", "Remove an entry from the food diary.", false, h.deleteEntry)
}

// --- views -----------------------------------------------------------------

func foodView(f meny.Food) map[string]any {
	m := map[string]any{"doc_id": f.DocID, "name": f.Name(), "per_100g": f.Per100.Round()}
	if p := f.PieceG(); p > 0 {
		m["piece_g"] = round1(p)
	} else if f.WeightG > 0 {
		m["package_g"] = round1(f.WeightG)
	}
	if f.Custom {
		m["own_food"] = true
	}
	if c := nutrientCheck(f); c != nil {
		m["check_nutrients"] = c
	}
	return m
}

// nutrientCheck lists the nutrients Meny leaves out or lists as 0 (other
// than kcal), for Claude to judge: no fiber in an onion is a gap, no fat
// in one is right.
func nutrientCheck(f meny.Food) map[string]any {
	zero := []string{}
	for _, n := range []struct {
		name string
		v    float64
	}{{"protein_g", f.Per100.Protein}, {"fat_g", f.Per100.Fat}, {"carbs_g", f.Per100.Carbs}, {"fiber_g", f.Per100.Fiber}} {
		if n.v == 0 && !slices.Contains(f.NotListed, n.name) {
			zero = append(zero, n.name)
		}
	}
	if len(zero) == 0 && len(f.NotListed) == 0 {
		return nil
	}
	c := map[string]any{}
	if len(f.NotListed) > 0 {
		c["not_listed"] = f.NotListed
	}
	if len(zero) > 0 {
		c["listed_as_0"] = zero
	}
	return c
}

func trackedView(r meny.Recipe) map[string]any {
	items := []map[string]any{}
	for _, it := range r.Items {
		m := it.Macros().Round()
		items = append(items, map[string]any{"id": it.ID, "name": it.Name, "grams": round1(it.Grams),
			"kcal": m.Kcal, "protein_g": m.Protein, "fat_g": m.Fat, "carbs_g": m.Carbs, "fiber_g": m.Fiber})
	}
	per := r.Portions
	if per <= 0 {
		per = 1
	}
	return map[string]any{"id": r.ID, "name": r.Name, "portions": r.Portions, "raw_grams": round1(r.Grams()),
		"total": r.Total().Round(), "per_portion": r.Total().Scale(1 / per).Round(), "ingredients": items}
}

func round1(v float64) float64 { return float64(int64(v*10+0.5)) / 10 }

// --- handlers --------------------------------------------------------------

func (h *handlers) searchFoods(ctx context.Context, in foodSearchIn) (any, error) {
	limit := in.Limit
	if limit <= 0 || limit > 25 {
		limit = 8
	}
	foods, err := h.a.Meny.SearchFoods(ctx, in.Query, limit)
	if err != nil {
		return nil, err
	}
	out := []map[string]any{}
	for _, f := range foods {
		out = append(out, foodView(f))
	}
	return map[string]any{"foods": out}, nil
}

func (h *handlers) listTracked(ctx context.Context, in trackedListIn) (any, error) {
	recipes, err := h.a.Meny.Recipes(ctx)
	if err != nil {
		return nil, err
	}
	out := []map[string]any{}
	var ids []int
	for _, r := range recipes {
		v := trackedView(r)
		delete(v, "ingredients")
		v["ingredients"] = len(r.Items)
		out = append(out, v)
		ids = append(ids, r.ID)
	}
	pics, err := h.withPhotos(ctx, out, ids, in.Images)
	if err != nil {
		return nil, err
	}
	res := map[string]any{"recipes": out}
	if len(pics) > 0 {
		return withImages{Data: res, Images: pics}, nil
	}
	return res, nil
}

func (h *handlers) getTracked(ctx context.Context, in trackedGetIn) (any, error) {
	r, err := h.a.Meny.Recipe(ctx, in.Recipe)
	if err != nil {
		return nil, err
	}
	v := trackedView(r)
	pics, err := h.withPhotos(ctx, []map[string]any{v}, []int{r.ID}, in.Image)
	if err != nil {
		return nil, err
	}
	if len(pics) > 0 {
		return withImages{Data: v, Images: pics}, nil
	}
	return v, nil
}

func (h *handlers) createTracked(ctx context.Context, in createTrackedIn) (any, error) {
	r, err := h.a.Meny.CreateRecipe(ctx, in.Name, in.Portions)
	if err != nil {
		return nil, err
	}
	res := map[string]any{}
	if in.WebRecipe != "" {
		copied, skipped, servings, err := h.copyWebRecipe(ctx, r, in.WebRecipe)
		if err != nil {
			h.deleteTracked(ctx, r) // nothing half-made left behind
			return nil, err
		}
		if in.Portions <= 0 && servings > 0 {
			if err := h.a.Meny.UpdateRecipe(ctx, r.ID, "", servings); err != nil {
				return nil, err
			}
		}
		res["copied"] = copied
		if len(skipped) > 0 {
			res["not_copied"] = skipped
		}
		// The website's picture until the user uploads their own.
		if wr, err := h.a.Store.GetWebRecipe(ctx, in.WebRecipe); err == nil && wr.Image != "" {
			if err := h.savePhoto(ctx, r.ID, wr.Image); err == nil {
				res["photo"] = "the recipe website's picture"
			}
		}
		if r, err = h.a.Meny.Recipe(ctx, fmt.Sprint(r.ID)); err != nil {
			return nil, err
		}
	}
	res["recipe"] = trackedView(r)
	return res, nil
}

func (h *handlers) addIngredient(ctx context.Context, in addIngredientIn) (any, error) {
	r, err := h.a.Meny.Recipe(ctx, in.Recipe)
	if err != nil {
		return nil, err
	}
	f, alts, err := h.resolveFood(ctx, in.amountIn)
	if err != nil {
		return nil, err
	}
	g, how, err := gramsOf(f, in.amountIn)
	if err != nil {
		return nil, err
	}
	it, err := h.a.Meny.AddItem(ctx, r.ID, f, g)
	if err != nil {
		return nil, err
	}
	added := map[string]any{"food": f.Name(), "doc_id": f.DocID, "grams": round1(g), "how": how,
		"nutrition": f.Per100.Scale(g / 100).Round()}
	if c := nutrientCheck(f); c != nil {
		added["check_nutrients"] = c
	}
	res := map[string]any{"added": added, "ingredient_total_g": round1(it.Grams)}
	if len(alts) > 0 {
		res["other_matches"] = alts
	}
	if in.FromPantry == nil || *in.FromPantry {
		name := in.PantryItem
		if name == "" {
			name = in.Food
		}
		res["pantry"] = h.takeFromPantry(ctx, name, f, g, in.amountIn)
	}
	if r, err = h.a.Meny.Recipe(ctx, fmt.Sprint(r.ID)); err != nil {
		return nil, err
	}
	res["recipe"] = trackedView(r)
	return res, nil
}

func (h *handlers) changeIngredient(ctx context.Context, in changeIngredientIn) (any, error) {
	r, err := h.a.Meny.Recipe(ctx, in.Recipe)
	if err != nil {
		return nil, err
	}
	it, ok := r.FindItem(in.Ingredient)
	if !ok {
		return nil, fmt.Errorf("no ingredient %q in %s; get_tracked_recipe lists them", in.Ingredient, r.Name)
	}
	if err := h.a.Meny.SetItemGrams(ctx, r.ID, it.ID, in.Grams); err != nil {
		return nil, err
	}
	if r, err = h.a.Meny.Recipe(ctx, fmt.Sprint(r.ID)); err != nil {
		return nil, err
	}
	return map[string]any{"changed": it.Name, "grams": in.Grams, "recipe": trackedView(r)}, nil
}

func (h *handlers) updateTracked(ctx context.Context, in updateTrackedIn) (any, error) {
	r, err := h.a.Meny.Recipe(ctx, in.Recipe)
	if err != nil {
		return nil, err
	}
	if in.Delete {
		if err := h.deleteTracked(ctx, r); err != nil {
			return nil, err
		}
		return map[string]any{"deleted": r.Name}, nil
	}
	if in.Portions < 0 {
		return nil, errors.New("portions must be positive")
	}
	if err := h.a.Meny.UpdateRecipe(ctx, r.ID, in.Rename, in.Portions); err != nil {
		return nil, err
	}
	if r, err = h.a.Meny.Recipe(ctx, fmt.Sprint(r.ID)); err != nil {
		return nil, err
	}
	return trackedView(r), nil
}

func (h *handlers) logMeal(ctx context.Context, in logMealIn) (any, error) {
	r, err := h.a.Meny.Recipe(ctx, in.Recipe)
	if err != nil {
		return nil, err
	}
	date, err := diaryDate(in.Date)
	if err != nil {
		return nil, err
	}
	if len(r.Items) == 0 {
		return nil, fmt.Errorf("%s has no ingredients yet", r.Name)
	}
	per := r.Portions
	if per <= 0 {
		per = 1
	}
	portions := in.Portions
	var note string
	switch {
	case portions > 0 && in.EatenGrams > 0:
		return nil, errors.New("give portions or eaten_grams, not both")
	case portions > 0:
	case in.EatenGrams > 0:
		total := in.TotalGrams
		if total <= 0 {
			total = r.Grams()
			note = fmt.Sprintf("share of the raw ingredients' weight (%.0f g); cooked food is often lighter or heavier, so give total_grams for the weighed pot", total)
		}
		if in.EatenGrams > total {
			return nil, fmt.Errorf("ate %.0f g of %.0f g in total", in.EatenGrams, total)
		}
		portions = per * in.EatenGrams / total
	default:
		return nil, errors.New("give portions or eaten_grams")
	}
	e, err := h.a.Meny.LogRecipe(ctx, date, r, portions, in.OneOff)
	if err != nil {
		return nil, err
	}
	if in.OneOff {
		if err := h.deleteTracked(ctx, r); err != nil {
			return nil, err
		}
	}
	res, err := h.dayView(ctx, date)
	if err != nil {
		return nil, err
	}
	logged := map[string]any{"id": e.ID, "recipe": e.Label, "portions": round2(portions), "of_portions": r.Portions,
		"nutrition": e.Macros.Round()}
	if in.OneOff {
		logged["recipe_removed"] = true
	}
	res["logged"] = logged
	if note != "" {
		res["note"] = note
	}
	return res, nil
}

func (h *handlers) logFood(ctx context.Context, in logFoodIn) (any, error) {
	date, err := diaryDate(in.Date)
	if err != nil {
		return nil, err
	}
	f, alts, err := h.resolveFood(ctx, in.amountIn)
	if err != nil {
		return nil, err
	}
	g, how, err := gramsOf(f, in.amountIn)
	if err != nil {
		return nil, err
	}
	e, err := h.a.Meny.LogFood(ctx, date, f, g)
	if err != nil {
		return nil, err
	}
	res, err := h.dayView(ctx, date)
	if err != nil {
		return nil, err
	}
	logged := map[string]any{"id": e.ID, "food": f.Name(), "doc_id": f.DocID, "grams": round1(g), "how": how, "nutrition": e.Macros.Round()}
	if c := nutrientCheck(f); c != nil {
		logged["check_nutrients"] = c
	}
	res["logged"] = logged
	if len(alts) > 0 {
		res["other_matches"] = alts
	}
	if in.FromPantry {
		res["pantry"] = h.takeFromPantry(ctx, in.Food, f, g, in.amountIn)
	}
	return res, nil
}

func (h *handlers) setNutrition(ctx context.Context, in setNutritionIn) (any, error) {
	if in.Food == "" && in.DocID == "" {
		return nil, errors.New("give food or doc_id")
	}
	f, alts, err := h.resolveFood(ctx, amountIn{Food: in.Food, DocID: in.DocID})
	if err != nil {
		return nil, err
	}
	fixed, err := h.a.Meny.SetNutrition(ctx, f, meny.Nutrients{Kcal: in.Kcal, Protein: in.Prot, Fat: in.Fat, Carbs: in.Carbs, Fiber: in.Fiber})
	if err != nil {
		return nil, err
	}
	res := map[string]any{"food": foodView(fixed.Food), "recipe_ingredients_updated": fixed.RecipeItems,
		"diary_entries_updated": fixed.DiaryEntries, "diary_days_back": fixed.DiaryDaysCount}
	if in.Source != "" {
		res["source"] = in.Source
	}
	if in.DocID == "" && len(alts) > 0 {
		res["other_matches"] = alts // a different product than meant: set it on that doc_id
	}
	return res, nil
}

func (h *handlers) getDiary(ctx context.Context, in diaryIn) (any, error) {
	date, err := diaryDate(in.Date)
	if err != nil {
		return nil, err
	}
	return h.dayView(ctx, date)
}

func (h *handlers) deleteEntry(ctx context.Context, in entryRef) (any, error) {
	if err := h.a.Meny.DeleteEntry(ctx, in.ID); err != nil {
		return nil, err
	}
	return map[string]any{"deleted": in.ID}, nil
}

func (h *handlers) dayView(ctx context.Context, date string) (map[string]any, error) {
	entries, sum, goal, err := h.a.Meny.Day(ctx, date)
	if err != nil {
		return nil, err
	}
	out := []map[string]any{}
	for _, e := range entries {
		amount := fmt.Sprintf("%s g", trimNum(e.Amount))
		if e.Source == "recipe" {
			amount = fmt.Sprintf("%s portions", trimNum(round2(e.Amount)))
		}
		m := e.Macros.Round()
		out = append(out, map[string]any{"id": e.ID, "what": e.Label, "amount": amount,
			"kcal": m.Kcal, "protein_g": m.Protein, "fat_g": m.Fat, "carbs_g": m.Carbs, "fiber_g": m.Fiber})
	}
	t := sum.Round()
	return map[string]any{"date": date, "entries": out, "total": t, "calorie_goal": goal, "kcal_left": float64(goal) - t.Kcal}, nil
}

// --- helpers ---------------------------------------------------------------

// resolveFood picks the food: a chosen doc_id, the user's own food with
// the given nutrition, or the best Meny match (with the next matches, so a
// wrong pick can be corrected).
func (h *handlers) resolveFood(ctx context.Context, in amountIn) (meny.Food, []string, error) {
	if in.DocID != "" {
		f, err := h.a.Meny.Food(ctx, in.DocID)
		return f, nil, err
	}
	if strings.TrimSpace(in.Food) == "" {
		return meny.Food{}, nil, errors.New("food is required")
	}
	if in.Per100 != nil {
		f, err := h.a.Meny.SaveCustomFood(ctx, in.Food, meny.Macros{Kcal: in.Per100.Kcal, Protein: in.Per100.Protein,
			Fat: in.Per100.Fat, Carbs: in.Per100.Carbs, Fiber: in.Per100.Fiber})
		return f, nil, err
	}
	foods, err := h.a.Meny.SearchFoods(ctx, in.Food, 4)
	if err != nil {
		return meny.Food{}, nil, err
	}
	if len(foods) == 0 {
		return meny.Food{}, nil, fmt.Errorf("no food %q in the Meny database; try other words with search_foods, or give per_100g (your estimate) to add it as the user's own food", in.Food)
	}
	var alts []string
	for _, f := range foods[1:] {
		alts = append(alts, f.Name()+" ["+f.DocID+"]")
	}
	return foods[0], alts, nil
}

// density in g/ml for foods measured by volume, by how a word of the
// title ends ("hvetemel", "olivenolje", "basmatiris"); water-like otherwise.
var density = []struct {
	end string
	gml float64
}{
	{"olje", 0.92}, {"melis", 0.5}, {"mel", 0.6}, {"sukker", 0.85}, {"ris", 0.8}, {"gryn", 0.4},
	{"kakao", 0.45}, {"smør", 0.95}, {"honning", 1.4}, {"sirup", 1.4}, {"salt", 1.2},
}

func densityOf(title string) float64 {
	for _, w := range strings.Fields(match.Normalize(title)) {
		for _, d := range density {
			if strings.HasSuffix(w, d.end) {
				return d.gml
			}
		}
	}
	return 1
}

// gramsOf works out the grams of an amount: grams as given, weight units
// converted, volume through the food's density, pieces through the weight
// of one piece of loose produce.
func gramsOf(f meny.Food, in amountIn) (float64, string, error) {
	if in.Grams > 0 {
		return in.Grams, "", nil
	}
	if in.Quantity <= 0 {
		return 0, "", errors.New("give grams, or quantity with a unit")
	}
	unit := pantry.NormalizeUnit(in.Unit)
	if g, err := pantry.Convert(in.Quantity, unit, "g"); err == nil {
		return g, "", nil
	}
	if ml, err := pantry.Convert(in.Quantity, unit, "ml"); err == nil {
		g := ml * densityOf(f.Title)
		return g, fmt.Sprintf("%s %s ≈ %.0f g", trimNum(in.Quantity), unit, g), nil
	}
	if unit == "stk" {
		if p := f.PieceG(); p > 0 {
			g := in.Quantity * p
			return g, fmt.Sprintf("%s stk × %.0f g (Meny's weight of one)", trimNum(in.Quantity), p), nil
		}
		return 0, "", fmt.Errorf("Meny has no weight for one %s; give grams (your estimate of one, e.g. 1 gulrot ≈ 70 g) and tell the user", f.Title)
	}
	return 0, "", fmt.Errorf("cannot turn %s %s into grams; give grams", trimNum(in.Quantity), in.Unit)
}

// takeFromPantry removes what was used from the pantry when the item is
// there, in the pantry's own unit. Never an error: the recipe is what
// matters; the answer says what happened.
func (h *handlers) takeFromPantry(ctx context.Context, name string, f meny.Food, grams float64, in amountIn) map[string]any {
	p, err := h.a.Pantry.ResolveProduct(ctx, name, "", false)
	if err != nil {
		if p, err = h.a.Pantry.ResolveProduct(ctx, f.Title, "", false); err != nil {
			return map[string]any{"taken": false, "note": "not in the pantry"}
		}
	}
	lv, err := h.a.Pantry.Stock(ctx, p)
	if err != nil || lv.Quantity <= 0 {
		return map[string]any{"taken": false, "item": p.Name, "note": "none in stock"}
	}
	q, ok := pantryAmount(p, f, grams, in)
	if !ok {
		return map[string]any{"taken": false, "item": p.Name,
			"note": fmt.Sprintf("the pantry counts it in %s; use use_stock with the amount", p.StockUnit)}
	}
	missing, err := h.a.Pantry.ConsumeStock(ctx, p, q, p.StockUnit)
	if err != nil {
		return map[string]any{"taken": false, "item": p.Name, "note": err.Error()}
	}
	lv, _ = h.a.Pantry.Stock(ctx, p)
	res := map[string]any{"taken": true, "item": p.Name, "used": pantry.FormatQty(q-missing, p.StockUnit),
		"left": pantry.FormatQty(lv.Quantity, lv.Unit)}
	if missing > 0 {
		res["note"] = "used more than the pantry had; it is now empty"
	}
	return res
}

// pantryAmount is the amount used in the pantry item's unit.
func pantryAmount(p store.Product, f meny.Food, grams float64, in amountIn) (float64, bool) {
	unit := p.StockUnit
	if in.Quantity > 0 {
		if q, err := pantry.Convert(in.Quantity, in.Unit, unit); err == nil {
			return q, true
		}
	}
	if q, err := pantry.Convert(grams, "g", unit); err == nil {
		return q, true
	}
	if pantry.NormalizeUnit(unit) == "stk" {
		if piece := f.PieceG(); piece > 0 {
			return grams / piece, true
		}
	}
	return 0, false
}

func diaryDate(s string) (string, error) {
	s = strings.TrimSpace(s)
	if s == "" {
		return time.Now().Format("2006-01-02"), nil
	}
	if _, err := time.Parse("2006-01-02", s); err != nil {
		return "", fmt.Errorf("date %q: use YYYY-MM-DD", s)
	}
	return s, nil
}

func round2(v float64) float64 { return float64(int64(v*100+0.5)) / 100 }

func trimNum(v float64) string {
	return strings.TrimSuffix(strings.TrimRight(fmt.Sprintf("%.2f", v), "0"), ".")
}

// copyWebRecipe fills a tracked recipe with a recipe-website recipe's
// ingredients in grams (as worked out), and returns how many were copied,
// the lines left out and the recipe's servings.
func (h *handlers) copyWebRecipe(ctx context.Context, r meny.Recipe, ref string) (int, []string, float64, error) {
	wr, err := h.a.Store.GetWebRecipe(ctx, ref)
	if errors.Is(err, store.ErrNotFound) {
		return 0, nil, 0, fmt.Errorf("no web recipe %q; use search_web_recipes", ref)
	}
	if err != nil {
		return 0, nil, 0, err
	}
	n, err := h.a.Store.WebNutrition(ctx, wr.URL)
	if errors.Is(err, store.ErrNotFound) || (err == nil && n.Error != "") {
		return 0, nil, 0, fmt.Errorf("the nutrition of %s is not worked out yet; add the ingredients with add_tracked_ingredient instead", wr.Name)
	}
	if err != nil {
		return 0, nil, 0, err
	}
	copied := 0
	var skipped []string
	for _, it := range n.Items {
		switch {
		case it.Skipped:
		case it.DocID == "":
			skipped = append(skipped, it.Line+" (not in the shop's data; add it with per_100g if wanted)")
		default:
			f := meny.Food{DocID: it.DocID, Title: it.Product, Per100: meny.Macros(it.Per100)}
			if _, err := h.a.Meny.AddItem(ctx, r.ID, f, it.Grams); err != nil {
				return copied, skipped, n.Servings, err
			}
			copied++
			// The fiber Claude filled in becomes the user's value for the
			// product, as set_food_nutrition would make it.
			if it.FiberEstimated {
				if mf, err := h.a.Meny.Food(ctx, it.DocID); err == nil && mf.Per100.Fiber == 0 {
					fiber := it.Per100.Fiber
					if _, err := h.a.Meny.SetNutrition(ctx, mf, meny.Nutrients{Fiber: &fiber}); err != nil {
						return copied, skipped, n.Servings, err
					}
				}
			}
		}
	}
	return copied, skipped, n.Servings, nil
}

// --- recipe-website nutrition -----------------------------------------------

func roundNutrients(n store.Nutrients) meny.Macros { return meny.Macros(n).Round() }

func nutritionView(n store.WebNutrition) map[string]any {
	var lines []map[string]any
	for _, it := range n.Items {
		l := map[string]any{"line": it.Line}
		switch {
		case it.Skipped:
			l["counted"] = false
		default:
			l["grams"] = round1(it.Grams)
			l["kcal"] = round1(it.Per100.Kcal * it.Grams / 100)
			l["protein_g"] = round1(it.Per100.Protein * it.Grams / 100)
			l["fiber_g"] = round1(it.Per100.Fiber * it.Grams / 100)
			if it.FiberEstimated {
				l["fiber_estimated"] = true // the shop lists none
			}
			if it.Estimate {
				l["product"] = "estimate (not in the shop's data)"
			} else {
				l["product"] = it.Product
			}
		}
		lines = append(lines, l)
	}
	v := map[string]any{"servings": n.Servings, "per_portion": roundNutrients(n.PerServing()), "total": roundNutrients(n.Total),
		"ingredients": lines, "note": "worked out from the ingredient lines with typical weights; an estimate, not a lab value"}
	if n.Estimated > 0 {
		v["estimated_lines"] = n.Estimated
	}
	return v
}

// filterByNutrition keeps the hits with worked-out nutrition that meet the
// limits, ordered by in.Sort, and counts the ones not worked out yet.
func filterByNutrition(hits []webrecipes.Hit, nut map[string]store.WebNutrition, in webSearchIn, limit int) ([]webrecipes.Hit, int, error) {
	key := map[string]func(store.Nutrients) float64{
		"":                 nil,
		"protein":          func(p store.Nutrients) float64 { return p.Protein },
		"kcal":             func(p store.Nutrients) float64 { return -p.Kcal },
		"protein_per_kcal": func(p store.Nutrients) float64 { return p.Protein / max(p.Kcal, 1) },
		"fiber":            func(p store.Nutrients) float64 { return p.Fiber },
	}
	by, ok := key[in.Sort]
	if !ok {
		return nil, 0, fmt.Errorf("sort %q: use protein, kcal, protein_per_kcal or fiber", in.Sort)
	}
	var out []webrecipes.Hit
	unknown := 0
	for _, h := range hits {
		n, ok := nut[h.Recipe.URL]
		if !ok {
			unknown++
			continue
		}
		p := n.PerServing()
		if (in.MaxKcal > 0 && p.Kcal > in.MaxKcal) || (in.MinProtein > 0 && p.Protein < in.MinProtein) {
			continue
		}
		out = append(out, h)
	}
	if by != nil {
		sort.SliceStable(out, func(i, j int) bool {
			return by(nut[out[i].Recipe.URL].PerServing()) > by(nut[out[j].Recipe.URL].PerServing())
		})
	}
	if len(out) > limit {
		out = out[:limit]
	}
	return out, unknown, nil
}
