package mcpserver

import (
	"bytes"
	"context"
	"fmt"
	"image"
	"image/jpeg"
	"math"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"kjokkenhjelp/internal/app"
	"kjokkenhjelp/internal/config"
	"kjokkenhjelp/internal/meny/menytest"
	"kjokkenhjelp/internal/store"
)

func nutritionSession(t *testing.T) *mcp.ClientSession {
	t.Helper()
	dsn := menytest.DSN(t)
	cs, _ := sessionAppWith(t, func(c *config.Config) {
		c.Nutrition = config.Nutrition{MySQLDSN: dsn, UserID: menytest.UserID}
	})
	return cs
}

func num(t *testing.T, v any) float64 {
	t.Helper()
	f, ok := v.(float64)
	if !ok {
		t.Fatalf("not a number: %#v", v)
	}
	return f
}

func approx(a, b float64) bool { return math.Abs(a-b) < 0.6 }

func callErr(t *testing.T, cs *mcp.ClientSession, name string, args map[string]any) string {
	t.Helper()
	res, err := cs.CallTool(context.Background(), &mcp.CallToolParams{Name: name, Arguments: args})
	if err != nil {
		t.Fatal(err)
	}
	if !res.IsError {
		t.Fatalf("%s: expected an error", name)
	}
	return res.Content[0].(*mcp.TextContent).Text
}

func TestNutritionToolsOnlyWithMeny(t *testing.T) {
	tools, err := session(t).ListTools(context.Background(), nil)
	if err != nil {
		t.Fatal(err)
	}
	for _, tl := range tools.Tools {
		if tl.Name == "search_foods" || tl.Name == "log_meal" {
			t.Errorf("%s offered without a meny database", tl.Name)
		}
	}
}

// The user's story: cook a soup step by step from the pantry, then eat
// some of it, by portions and by weight.
func TestCookAndTrack(t *testing.T) {
	cs := nutritionSession(t)
	call(t, cs, "add_stock", map[string]any{"product": "gul løk", "quantity": 2, "unit": "stk"})
	call(t, cs, "add_stock", map[string]any{"product": "gulrot", "quantity": 500, "unit": "g"})
	call(t, cs, "add_stock", map[string]any{"product": "kremfløte", "quantity": 3, "unit": "dl"})

	f := call(t, cs, "search_foods", map[string]any{"query": "gul løk"})
	first := f["foods"].([]any)[0].(map[string]any)
	if first["doc_id"] != "lok1" || num(t, first["piece_g"]) != 160 {
		t.Fatalf("search %v", f)
	}

	call(t, cs, "create_tracked_recipe", map[string]any{"name": "Søtpotetsuppe", "portions": 4})

	// "I'm using 1 gul løk": Meny's weight of one, and one fewer in the pantry.
	r := call(t, cs, "add_tracked_ingredient", map[string]any{"food": "gul løk", "quantity": 1, "unit": "stk"})
	if added := r["added"].(map[string]any); num(t, added["grams"]) != 160 {
		t.Errorf("onion %v", r)
	}
	if p := r["pantry"].(map[string]any); p["taken"] != true || p["left"] != "1 stk" {
		t.Errorf("pantry %v", p)
	}

	// Carrots have no piece weight in Meny: Claude must give grams.
	if msg := callErr(t, cs, "add_tracked_ingredient", map[string]any{"food": "gulrot", "quantity": 4, "unit": "stk"}); !strings.Contains(msg, "give grams") {
		t.Errorf("carrot by pieces: %s", msg)
	}
	r = call(t, cs, "add_tracked_ingredient", map[string]any{"food": "gulrot", "grams": 280, "quantity": 4, "unit": "stk"})
	if p := r["pantry"].(map[string]any); p["left"] != "220 g" {
		t.Errorf("carrots from the pantry in grams: %v", p)
	}

	// 2 dl cream by volume; the pantry counts dl.
	r = call(t, cs, "add_tracked_ingredient", map[string]any{"food": "kremfløte", "quantity": 2, "unit": "dl"})
	if num(t, r["added"].(map[string]any)["grams"]) != 200 || r["pantry"].(map[string]any)["left"] != "1 dl" {
		t.Errorf("cream %v", r)
	}

	// Oil is not in the pantry: added to the recipe only.
	r = call(t, cs, "add_tracked_ingredient", map[string]any{"food": "olivenolje", "grams": 10})
	if p := r["pantry"].(map[string]any); p["taken"] != false {
		t.Errorf("oil pantry %v", p)
	}

	// A second onion goes onto the same ingredient.
	r = call(t, cs, "add_tracked_ingredient", map[string]any{"food": "gul løk", "quantity": 1, "unit": "stk"})
	rec := r["recipe"].(map[string]any)
	if len(rec["ingredients"].([]any)) != 4 || num(t, r["ingredient_total_g"]) != 320 {
		t.Errorf("second onion %v", rec)
	}
	// 320 g onion 102.4 + 280 g carrot 100.8 + 200 g cream 680 + 10 g oil 90 = 973.2 kcal.
	total := num(t, rec["total"].(map[string]any)["kcal"])
	if !approx(total, 973.2) || !approx(num(t, rec["per_portion"].(map[string]any)["kcal"]), 973.2/4) {
		t.Fatalf("recipe %v", rec)
	}

	// Food Meny does not have: the user's own, with estimated nutrition.
	r = call(t, cs, "add_tracked_ingredient", map[string]any{"food": "hjemmelaget pesto", "grams": 20,
		"per_100g": map[string]any{"kcal": 450, "protein_g": 5, "fat_g": 45, "carbs_g": 4}})
	if !approx(num(t, r["recipe"].(map[string]any)["total"].(map[string]any)["kcal"]), 973.2+90) {
		t.Errorf("own food %v", r)
	}
	call(t, cs, "change_tracked_ingredient", map[string]any{"ingredient": "hjemmelaget pesto", "grams": 0})

	// Ate 1,5 of 4 portions; later 400 g of the 1,5 kg pot.
	d := call(t, cs, "log_meal", map[string]any{"portions": 1.5, "date": "2026-12-15"})
	if !approx(num(t, d["logged"].(map[string]any)["nutrition"].(map[string]any)["kcal"]), 973.2*1.5/4) {
		t.Errorf("portions %v", d)
	}
	d = call(t, cs, "log_meal", map[string]any{"recipe": "suppe", "eaten_grams": 400, "total_grams": 1500, "date": "2026-12-15"})
	logged := d["logged"].(map[string]any)
	if !approx(num(t, logged["nutrition"].(map[string]any)["kcal"]), 973.2*400/1500) || num(t, logged["portions"]) != 1.07 {
		t.Errorf("by weight %v", d)
	}
	day := call(t, cs, "get_diary", map[string]any{"date": "2026-12-15"})
	if len(day["entries"].([]any)) != 2 || num(t, day["calorie_goal"]) != 2000 ||
		!approx(num(t, day["total"].(map[string]any)["kcal"]), 973.2*(1.5/4+400.0/1500)) {
		t.Errorf("diary %v", day)
	}
	first = day["entries"].([]any)[0].(map[string]any)
	if first["amount"] != "1.5 portions" {
		t.Errorf("amount %v", first)
	}
	call(t, cs, "delete_diary_entry", map[string]any{"id": first["id"]})
	call(t, cs, "log_food", map[string]any{"food": "kyllingfilet", "grams": 150, "date": "2026-12-15"})
	day = call(t, cs, "get_diary", map[string]any{"date": "2026-12-15"})
	if len(day["entries"].([]any)) != 2 {
		t.Errorf("after delete and log_food %v", day)
	}

	// Portions changed later; the recipe list shows it.
	call(t, cs, "update_tracked_recipe", map[string]any{"recipe": "Søtpotetsuppe", "portions": 3})
	list := call(t, cs, "list_tracked_recipes", map[string]any{})
	if rs := list["recipes"].([]any); len(rs) != 1 || num(t, rs[0].(map[string]any)["portions"]) != 3 {
		t.Errorf("list %v", list)
	}
}

func TestGramsOfVolume(t *testing.T) {
	for title, want := range map[string]float64{"Hvetemel": 120, "Lettmelk": 200, "Olivenolje": 184, "Basmatiris": 160} {
		if densityOf(title)*200 != want {
			t.Errorf("%s: %v", title, densityOf(title)*200)
		}
	}
}

// saveWithNutrition stores web recipes with worked-out nutrition.
func saveWithNutrition(t *testing.T, a *app.App) {
	t.Helper()
	ctx := context.Background()
	for _, r := range []struct {
		url, name string
		servings  float64
		kcal, pro float64
		items     []store.NutritionItem
	}{
		{"https://dgk/suppe", "Søtpotetsuppe", 4, 1600, 40, []store.NutritionItem{
			{Line: "1 gul løk", Food: "gul løk", Grams: 160, DocID: "lok1", Product: "Gul løk (Pr stk, First price)", Per100: store.Nutrients{Kcal: 32, Protein: 1.1}},
			{Line: "2 dl kremfløte", Food: "kremfløte", Grams: 200, DocID: "flote", Product: "Kremfløte 37% (3dl Tine)", Per100: store.Nutrients{Kcal: 353, Fat: 37}},
			{Line: "salt", Food: "salt", Skipped: true},
			{Line: "1 ss trøffelolje", Food: "trøffelolje", Grams: 14, Estimate: true, Per100: store.Nutrients{Kcal: 880}},
		}},
		{"https://dgk/kylling", "Kylling i form", 4, 2400, 160, nil},
		{"https://dgk/salat", "Linsesalat", 2, 900, 40, nil},
		{"https://dgk/ny", "Ny gryte", 4, 0, 0, nil}, // not worked out
	} {
		if err := a.Store.SaveWebRecipe(ctx, store.WebRecipe{URL: r.url, Source: "Det glade kjøkken", IsRecipe: true, Name: r.name,
			Ingredients: []string{"x"}, Lastmod: "v1", FetchedAt: time.Now()}); err != nil {
			t.Fatal(err)
		}
		if r.kcal == 0 {
			continue
		}
		estimated := 0
		for _, it := range r.items {
			if it.Estimate {
				estimated++
			}
		}
		if err := a.Store.SaveWebNutrition(ctx, store.WebNutrition{URL: r.url, Lastmod: "v1", Servings: r.servings,
			Total: store.Nutrients{Kcal: r.kcal, Protein: r.pro}, Items: r.items, Estimated: estimated, ComputedAt: time.Now()}); err != nil {
			t.Fatal(err)
		}
	}
}

func names(res map[string]any) []string {
	var out []string
	for _, r := range res["results"].([]any) {
		out = append(out, r.(map[string]any)["name"].(string))
	}
	return out
}

func TestWebRecipeNutritionSearch(t *testing.T) {
	cs, a := sessionApp(t)
	saveWithNutrition(t, a)
	// Per portion: suppe 400 kcal 10 g, kylling 600 kcal 40 g, salat 450 kcal 20 g.
	res := call(t, cs, "search_web_recipes", map[string]any{"sort": "protein"})
	if got := strings.Join(names(res), ","); got != "Kylling i form,Linsesalat,Søtpotetsuppe" || num(t, res["nutrition_not_worked_out_yet"]) != 1 {
		t.Errorf("by protein %v", res)
	}
	res = call(t, cs, "search_web_recipes", map[string]any{"max_kcal": 500, "sort": "kcal"})
	if got := strings.Join(names(res), ","); got != "Søtpotetsuppe,Linsesalat" {
		t.Errorf("under 500 kcal %v", got)
	}
	res = call(t, cs, "search_web_recipes", map[string]any{"min_protein_g": 15, "sort": "protein_per_kcal"})
	if got := strings.Join(names(res), ","); got != "Kylling i form,Linsesalat" {
		t.Errorf("protein per kcal %v", got)
	}
	first := res["results"].([]any)[0].(map[string]any)
	if pp := first["per_portion"].(map[string]any); num(t, pp["kcal"]) != 600 || num(t, pp["protein_g"]) != 40 {
		t.Errorf("per portion %v", first)
	}
	if msg := callErr(t, cs, "search_web_recipes", map[string]any{"sort": "sugar"}); !strings.Contains(msg, "use protein") {
		t.Errorf("bad sort %s", msg)
	}

	r := call(t, cs, "get_web_recipe", map[string]any{"recipe": "https://dgk/suppe"})
	n := r["nutrition"].(map[string]any)
	lines := n["ingredients"].([]any)
	if num(t, n["servings"]) != 4 || len(lines) != 4 || lines[2].(map[string]any)["counted"] != false ||
		!strings.HasPrefix(lines[3].(map[string]any)["product"].(string), "estimate") || num(t, n["estimated_lines"]) != 1 {
		t.Errorf("nutrition %v", n)
	}
}

func TestTrackFromWebRecipe(t *testing.T) {
	dsn := menytest.DSN(t)
	cs, a := sessionAppWith(t, func(c *config.Config) {
		c.Nutrition = config.Nutrition{MySQLDSN: dsn, UserID: menytest.UserID}
	})
	saveWithNutrition(t, a)
	res := call(t, cs, "create_tracked_recipe", map[string]any{"name": "Suppe fra DGK", "from_web_recipe": "Søtpotetsuppe"})
	rec := res["recipe"].(map[string]any)
	// Two shop products copied; salt left out, the estimate reported.
	if num(t, res["copied"]) != 2 || len(res["not_copied"].([]any)) != 1 || num(t, rec["portions"]) != 4 ||
		!approx(num(t, rec["total"].(map[string]any)["kcal"]), 51.2+706) {
		t.Fatalf("copy %v", res)
	}
	// Then cooked on: more onion.
	r := call(t, cs, "add_tracked_ingredient", map[string]any{"food": "gul løk", "quantity": 1, "unit": "stk", "from_pantry": false})
	if num(t, r["ingredient_total_g"]) != 320 {
		t.Errorf("more onion %v", r)
	}
	// Not worked out: no half-made recipe left.
	if msg := callErr(t, cs, "create_tracked_recipe", map[string]any{"name": "Gryte", "from_web_recipe": "Ny gryte"}); !strings.Contains(msg, "not worked out") {
		t.Errorf("not worked out: %s", msg)
	}
	list := call(t, cs, "list_tracked_recipes", map[string]any{})
	if len(list["recipes"].([]any)) != 1 {
		t.Errorf("half-made recipe left: %v", list)
	}
}

// Meny lists no fiber for red onion: Claude is told, sets it, and the
// recipe and today's diary count it.
func TestFixMissingFiber(t *testing.T) {
	cs := nutritionSession(t)
	f := call(t, cs, "search_foods", map[string]any{"query": "rødløk"})
	red := f["foods"].([]any)[0].(map[string]any)
	check, _ := red["check_nutrients"].(map[string]any)
	if red["doc_id"] != "rodlok" || check == nil || check["not_listed"].([]any)[0] != "fiber_g" {
		t.Fatalf("red onion %v", red)
	}
	// Chicken lists 0 carbs and fiber: reported, for Claude to judge.
	f = call(t, cs, "search_foods", map[string]any{"query": "kyllingfilet"})
	if c := f["foods"].([]any)[0].(map[string]any)["check_nutrients"].(map[string]any); len(c["listed_as_0"].([]any)) != 2 {
		t.Errorf("chicken %v", c)
	}

	call(t, cs, "create_tracked_recipe", map[string]any{"name": "Salsa", "portions": 2})
	r := call(t, cs, "add_tracked_ingredient", map[string]any{"food": "rødløk", "grams": 200})
	if r["added"].(map[string]any)["check_nutrients"] == nil {
		t.Errorf("no check when adding %v", r["added"])
	}
	call(t, cs, "log_meal", map[string]any{"portions": 1})

	r = call(t, cs, "set_food_nutrition", map[string]any{"doc_id": "rodlok", "fiber_g": 1.7, "source": "Matvaretabellen"})
	food := r["food"].(map[string]any)
	if num(t, food["per_100g"].(map[string]any)["fiber_g"]) != 1.7 || food["check_nutrients"] != nil ||
		num(t, r["recipe_ingredients_updated"]) != 1 || num(t, r["diary_entries_updated"]) != 1 {
		t.Fatalf("set %v", r)
	}
	d := call(t, cs, "get_diary", map[string]any{})
	if !approx(num(t, d["total"].(map[string]any)["fiber_g"]), 1.7) {
		t.Errorf("diary fiber %v", d["total"])
	}
	if msg := callErr(t, cs, "set_food_nutrition", map[string]any{"food": "rødløk"}); !strings.Contains(msg, "no nutrient") {
		t.Errorf("nothing to set: %s", msg)
	}
}

// A breakfast put together once: tracked like a recipe, logged, gone from
// the recipe list, kept in the diary with its ingredients.
func TestOneOffBreakfast(t *testing.T) {
	cs := nutritionSession(t)
	call(t, cs, "create_tracked_recipe", map[string]any{"name": "Frokost"})
	call(t, cs, "add_tracked_ingredient", map[string]any{"food": "lettmelk", "grams": 200})
	call(t, cs, "add_tracked_ingredient", map[string]any{"food": "søtpotet", "grams": 100})
	r := call(t, cs, "log_meal", map[string]any{"portions": 1, "one_off": true})
	logged := r["logged"].(map[string]any)
	if logged["recipe_removed"] != true || !strings.HasPrefix(logged["recipe"].(string), "Frokost: Lettmelk") ||
		!approx(num(t, logged["nutrition"].(map[string]any)["kcal"]), 76+80) {
		t.Fatalf("one-off %v", r)
	}
	if l := call(t, cs, "list_tracked_recipes", map[string]any{}); len(l["recipes"].([]any)) != 0 {
		t.Errorf("recipe kept %v", l)
	}
	if d := call(t, cs, "get_diary", map[string]any{}); len(d["entries"].([]any)) != 1 {
		t.Errorf("diary %v", d)
	}
}

func TestTrackedRecipePhoto(t *testing.T) {
	var jpg bytes.Buffer
	img := image.NewRGBA(image.Rect(0, 0, 2000, 1500))
	jpeg.Encode(&jpg, img, nil)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "image/jpeg")
		w.Write(jpg.Bytes())
	}))
	defer srv.Close()
	dsn := menytest.DSN(t)
	cs, a := sessionAppWith(t, func(c *config.Config) {
		c.Nutrition = config.Nutrition{MySQLDSN: dsn, UserID: menytest.UserID}
		c.HTTP.PublicURL = "http://kjokken.lan:8090"
	})
	call(t, cs, "create_tracked_recipe", map[string]any{"name": "Grøt"})
	l := call(t, cs, "list_tracked_recipes", map[string]any{})
	rec := l["recipes"].([]any)[0].(map[string]any)
	id := int(num(t, rec["id"]))
	if rec["has_photo"] != false || rec["upload_page"] != fmt.Sprintf("http://kjokken.lan:8090/tracked#r%d", id) {
		t.Fatalf("no photo yet %v", rec)
	}
	r := call(t, cs, "set_tracked_recipe_photo", map[string]any{"image_url": srv.URL + "/grot.jpg"})
	if r["photo"] != "saved" {
		t.Fatalf("set photo %v", r)
	}
	// Stored shrunk; sent only when asked.
	b, _ := a.Store.RecipePhoto(context.Background(), id)
	if pic, err := jpeg.Decode(bytes.NewReader(b)); err != nil || pic.Bounds().Dx() != 1280 {
		t.Fatalf("stored photo %v", err)
	}
	res, err := cs.CallTool(context.Background(), &mcp.CallToolParams{Name: "get_tracked_recipe", Arguments: map[string]any{}})
	if err != nil || len(res.Content) != 1 {
		t.Fatalf("photo sent unasked: %v %d", err, len(res.Content))
	}
	res, err = cs.CallTool(context.Background(), &mcp.CallToolParams{Name: "get_tracked_recipe", Arguments: map[string]any{"image": true}})
	if err != nil || len(res.Content) != 2 {
		t.Fatalf("photo when asked: %v %d", err, len(res.Content))
	}
	// Deleting the recipe deletes its photo.
	call(t, cs, "update_tracked_recipe", map[string]any{"delete": true})
	if b, _ := a.Store.RecipePhoto(context.Background(), id); b != nil {
		t.Error("photo left after deleting the recipe")
	}
}
