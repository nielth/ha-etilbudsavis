package mcpserver

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"ha-etilbudsavis/internal/app"
	"ha-etilbudsavis/internal/config"
	"ha-etilbudsavis/internal/ingest"
	"ha-etilbudsavis/internal/seed"
	"ha-etilbudsavis/internal/store"
	"ha-etilbudsavis/internal/tjek"
)

func session(t *testing.T) *mcp.ClientSession {
	cs, _ := sessionApp(t)
	return cs
}

func sessionApp(t *testing.T) (*mcp.ClientSession, *app.App) {
	t.Helper()
	return sessionAppWith(t, nil)
}

// sessionAppWith is sessionApp with config changes (nil: none).
func sessionAppWith(t *testing.T, change func(*config.Config)) (*mcp.ClientSession, *app.App) {
	t.Helper()
	cfg := config.Default()
	cfg.Database = ":memory:"
	if change != nil {
		change(&cfg)
	}
	a, err := app.New(cfg, slog.New(slog.NewTextHandler(io.Discard, nil)))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(a.Close)
	ctx := context.Background()
	b, err := os.ReadFile("../../testdata/offers_2026w51.json")
	if err != nil {
		t.Fatal(err)
	}
	var raw []tjek.Offer
	if err := json.Unmarshal(b, &raw); err != nil {
		t.Fatal(err)
	}
	// Shift the fixture week so it is current.
	shift := time.Since(time.Date(2026, 12, 15, 12, 0, 0, 0, time.UTC))
	var offers []store.Offer
	for _, o := range raw {
		so := ingest.Convert(o)
		so.RunFrom, so.RunTill = so.RunFrom.Add(shift), so.RunTill.Add(shift)
		offers = append(offers, so)
	}
	if _, err := a.Store.UpsertOffers(ctx, offers, time.Now()); err != nil {
		t.Fatal(err)
	}
	f, err := seed.Load("../../examples/household.yaml")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := seed.Apply(ctx, a.Store, f, time.Now()); err != nil {
		t.Fatal(err)
	}
	st, ct := mcp.NewInMemoryTransports()
	srv := New(a, "test")
	if _, err := srv.Connect(ctx, st, nil); err != nil {
		t.Fatal(err)
	}
	cs, err := mcp.NewClient(&mcp.Implementation{Name: "test"}, nil).Connect(ctx, ct, nil)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { cs.Close() })
	return cs, a
}

func call(t *testing.T, cs *mcp.ClientSession, name string, args map[string]any) map[string]any {
	t.Helper()
	res, err := cs.CallTool(context.Background(), &mcp.CallToolParams{Name: name, Arguments: args})
	if err != nil {
		t.Fatalf("%s: %v", name, err)
	}
	text := res.Content[0].(*mcp.TextContent).Text
	if res.IsError {
		t.Fatalf("%s returned error: %s", name, text)
	}
	var out map[string]any
	if err := json.Unmarshal([]byte(text), &out); err != nil {
		t.Fatalf("%s: %v: %s", name, err, text)
	}
	return out
}

func TestToolsEndToEnd(t *testing.T) {
	cs := session(t)
	tools, err := cs.ListTools(context.Background(), nil)
	if err != nil || len(tools.Tools) < 25 {
		t.Fatalf("tools: %d %v", len(tools.Tools), err)
	}

	s := call(t, cs, "search_offers", map[string]any{"query": "kyllingfilet"})
	if s["count"].(float64) < 3 {
		t.Errorf("search: %v", s["count"])
	}

	pv := call(t, cs, "preview_match", map[string]any{"include": []string{"kaffe"}, "exclude": []string{"kapsler"}, "base": "kg"})
	if len(pv["current_offers"].([]any)) == 0 {
		t.Error("preview found nothing")
	}

	sp := call(t, cs, "save_product", map[string]any{"name": "Tacolefser", "stock_unit": "stk", "include": []string{"tortilla", "tacolefse"}, "category": "Tørrvarer"})
	if sp["created"] != true {
		t.Errorf("save_product %v", sp)
	}
	call(t, cs, "save_product", map[string]any{"name": "Kyllingfilet", "target_price": 150.0})

	// Anything can be stocked; unknown items are pantry-only, not tracked.
	call(t, cs, "add_stock", map[string]any{"product": "Hvitløk", "quantity": 2, "unit": "stk"})
	watched := func(name string) any {
		for _, e := range call(t, cs, "list_products", map[string]any{})["products"].([]any) {
			if m := e.(map[string]any); m["name"] == name {
				return m["watch"]
			}
		}
		return nil
	}
	if w := watched("Hvitløk"); w != false {
		t.Errorf("pantry-only item watch = %v", w)
	}
	call(t, cs, "save_product", map[string]any{"name": "Hvitløk", "include": []string{"hvitløk"}})
	if w := watched("Hvitløk"); w != true {
		t.Errorf("tracked after save_product: watch = %v", w)
	}
	as := call(t, cs, "add_stock", map[string]any{"product": "Kyllingfilet", "quantity": 1.2, "unit": "kg", "best_before": time.Now().AddDate(0, 0, 2).Format("2006-01-02")})
	if as["now_have"].(float64) != 1200 {
		t.Errorf("add_stock %v", as)
	}
	us := call(t, cs, "use_stock", map[string]any{"product": "Kyllingfilet", "quantity": 200, "unit": "g"})
	if us["now_have"].(float64) != 1000 {
		t.Errorf("use_stock %v", us)
	}
	ex := call(t, cs, "expiring_soon", map[string]any{"days": 3})
	if len(ex["expiring"].([]any)) != 1 {
		t.Errorf("expiring %v", ex)
	}

	sr := call(t, cs, "save_recipe", map[string]any{"name": "Taco", "servings": 4, "tags": []string{"fredag"}, "create_products": true,
		"ingredients": []map[string]any{
			{"name": "Kjøttdeig storfe", "quantity": 400, "unit": "g"},
			{"name": "Tacolefser", "quantity": 8, "unit": "stk"},
			{"name": "Tacokrydder", "quantity": 1, "unit": "pose"},
		}})
	if sr["ingredients"].(float64) != 3 {
		t.Errorf("save_recipe %v", sr)
	}
	gr := call(t, cs, "get_recipe", map[string]any{"name": "Taco", "servings": 2})
	if gr["servings"].(float64) != 2 || gr["can_cook"] != false {
		t.Errorf("get_recipe %v", gr)
	}
	call(t, cs, "set_preference", map[string]any{"kind": "allergy", "subject": "koriander"})
	sg := call(t, cs, "suggest_recipes", map[string]any{})
	if len(sg["suggestions"].([]any)) != 1 {
		t.Errorf("suggest %v", sg)
	}

	// "I have red lentils": the recipe using them ranks first.
	call(t, cs, "save_recipe", map[string]any{"name": "Linsesuppe", "servings": 4,
		"ingredients": []map[string]any{{"name": "Røde linser", "quantity": 300, "unit": "g"}, {"name": "Løk", "quantity": 1, "unit": "stk"}}})
	for _, food := range []string{"røde linser", "kjøttdeig"} {
		want := map[string]string{"røde linser": "Linsesuppe", "kjøttdeig": "Taco"}[food]
		sh := call(t, cs, "suggest_recipes", map[string]any{"have": []string{food}})
		first := sh["suggestions"].([]any)[0].(map[string]any)
		if first["recipe"] != want || !strings.Contains(fmt.Sprint(first["reasons"]), food) {
			t.Errorf("have %s: first %v", food, first)
		}
	}
	mi := call(t, cs, "meal_ideas", map[string]any{})
	if !strings.Contains(fmt.Sprint(mi["usual_ingredients"]), "Røde linser") || !strings.Contains(fmt.Sprint(mi["allergies"]), "koriander") ||
		len(mi["saved_recipes"].([]any)) != 2 || mi["guidance"] == "" {
		t.Errorf("meal_ideas %v", mi)
	}
	// Offers are only for products the household buys.
	bought := fmt.Sprint(mi["products_they_buy"])
	for _, o := range mi["on_sale_they_buy"].([]any) {
		if p := o.(map[string]any)["product"].(string); !strings.Contains(bought, p) {
			t.Errorf("offer for %s, which they do not buy", p)
		}
	}

	fl := call(t, cs, "fill_shopping_list", map[string]any{"recipes": []map[string]any{{"name": "Taco"}}})
	if len(fl["added_or_updated"].([]any)) < 2 {
		t.Errorf("fill %v", fl)
	}
	added := call(t, cs, "add_to_shopping_list", map[string]any{"name": "Kjøttdeig storfe", "quantity": 0.4, "unit": "kg"})
	if added["tracked"] != true || len(added["on_sale_now"].([]any)) == 0 {
		t.Errorf("tracked item offers %v", added)
	}
	// Untracked: offers come from a text search, and no product is made.
	onion := call(t, cs, "add_to_shopping_list", map[string]any{"name": "Rødløk"})
	if onion["tracked"] != false || len(onion["on_sale_now"].([]any)) == 0 {
		t.Errorf("untracked item offers %v", onion)
	}
	if ps := call(t, cs, "list_products", map[string]any{}); strings.Contains(fmt.Sprint(ps), "Rødløk") {
		t.Errorf("untracked item became a product")
	}
	gs := call(t, cs, "get_shopping_list", map[string]any{})
	var meat map[string]any
	for _, it := range gs["items"].([]any) {
		m := it.(map[string]any)
		if m["name"] == "Kjøttdeig storfe" {
			meat = m
		}
	}
	if meat == nil || meat["quantity"].(float64) != 800 || !strings.Contains(meat["note"].(string), "Billigst:") {
		t.Errorf("merged meat item %v", meat)
	}
	call(t, cs, "check_off_shopping_item", map[string]any{"name": "Kjøttdeig storfe"})
	inv := call(t, cs, "get_inventory", map[string]any{})
	found := false
	for _, it := range inv["inventory"].([]any) {
		m := it.(map[string]any)
		if m["product"] == "Kjøttdeig storfe" && m["quantity"].(float64) == 800 {
			found = true
		}
	}
	if !found {
		t.Errorf("bought meat not in stock: %v", inv)
	}

	ph := call(t, cs, "price_history", map[string]any{"product": "Kyllingfilet"})
	if ph["rating"] != "excellent" { // REMA 146,53 kr/kg is under the 150 target
		t.Errorf("price_history rating %v", ph["rating"])
	}
	ov := call(t, cs, "overview", map[string]any{})
	if ov["products"].(float64) < 15 {
		t.Errorf("overview %v", ov["products"])
	}
	// The fixture has one week of history: most products are "unknown",
	// yet they are on sale and must be listed.
	unknown := 0
	for _, o := range ov["tracked_on_sale"].([]any) {
		if o.(map[string]any)["rating"] == "unknown" {
			unknown++
		}
	}
	if unknown == 0 {
		t.Errorf("tracked_on_sale %v", ov["tracked_on_sale"])
	}
	bd := call(t, cs, "best_deals", map[string]any{"min_rating": "excellent"})
	if bd["count"].(float64) < 1 {
		t.Errorf("best_deals: %v", bd)
	}
}

func TestWebRecipes(t *testing.T) {
	cs, a := sessionApp(t)
	a.Cfg.Recipes.Sources = []config.RecipeSource{{Name: "Det glade kjøkken", Sitemap: "https://detgladekjokken.no/sitemap_index.xml"}}
	ctx := context.Background()
	for _, r := range []store.WebRecipe{
		{URL: "https://dgk/a", Name: "Søtpotetsuppe", Ingredients: []string{"2 søtpoteter", "3 dl matfløte"}, Instructions: []string{"Kok."}},
		{URL: "https://dgk/b", Name: "Torskegrateng", Ingredients: []string{"torsk", "fløte"}},
		{URL: "https://other/c", Name: "Søtpotetmos", Ingredients: []string{"søtpotet", "fløte"}},
	} {
		r.Source, r.IsRecipe, r.FetchedAt = "Det glade kjøkken", true, time.Now()
		if r.URL == "https://other/c" {
			r.Source = "Annet"
		}
		if err := a.Store.SaveWebRecipe(ctx, r); err != nil {
			t.Fatal(err)
		}
	}
	call(t, cs, "set_preference", map[string]any{"kind": "dislike", "subject": "torsk"})
	res := call(t, cs, "search_web_recipes", map[string]any{"have": []string{"søtpotet", "fløte"}, "source": "detgladekjokken.no"})
	got := res["results"].([]any)
	if len(got) != 1 || got[0].(map[string]any)["name"] != "Søtpotetsuppe" {
		t.Errorf("search %v", res)
	}
	info := call(t, cs, "search_web_recipes", map[string]any{})
	if !strings.Contains(fmt.Sprint(info["sources"]), "recipes:2") {
		t.Errorf("sources %v", info)
	}
	r := call(t, cs, "get_web_recipe", map[string]any{"recipe": "https://dgk/a"})
	if r["name"] != "Søtpotetsuppe" || len(r["ingredients"].([]any)) != 2 {
		t.Errorf("get %v", r)
	}
}

func TestWebRecipePictures(t *testing.T) {
	cs, a := sessionApp(t)
	pic := []byte("\x89PNG\r\n\x1a\nfake")
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/a.png" {
			http.NotFound(w, r)
			return
		}
		w.Header().Set("Content-Type", "image/png")
		w.Write(pic)
	}))
	defer srv.Close()
	ctx := context.Background()
	for _, r := range []store.WebRecipe{
		{URL: "https://dgk/a", Name: "Søtpotetsuppe", Image: srv.URL + "/a.png", Ingredients: []string{"søtpotet"}},
		{URL: "https://dgk/b", Name: "Søtpotetmos", Image: srv.URL + "/missing.png", Ingredients: []string{"søtpotet"}},
	} {
		r.Source, r.IsRecipe, r.FetchedAt = "Det glade kjøkken", true, time.Now()
		if err := a.Store.SaveWebRecipe(ctx, r); err != nil {
			t.Fatal(err)
		}
	}
	// Without images: only the urls.
	res, err := cs.CallTool(ctx, &mcp.CallToolParams{Name: "search_web_recipes", Arguments: map[string]any{"have": []string{"søtpotet"}}})
	if err != nil || len(res.Content) != 1 || !strings.Contains(res.Content[0].(*mcp.TextContent).Text, srv.URL+"/a.png") {
		t.Fatalf("no images: %v %+v", err, res)
	}
	// With images: the JSON, then name and picture; a missing one is skipped.
	res, err = cs.CallTool(ctx, &mcp.CallToolParams{Name: "search_web_recipes", Arguments: map[string]any{"have": []string{"søtpotet"}, "images": true}})
	if err != nil || res.IsError || len(res.Content) != 3 {
		t.Fatalf("images: %v %+v", err, res)
	}
	if txt := res.Content[1].(*mcp.TextContent).Text; txt != "Søtpotetsuppe:" {
		t.Errorf("label %q", txt)
	}
	if img := res.Content[2].(*mcp.ImageContent); img.MIMEType != "image/png" || string(img.Data) != string(pic) {
		t.Errorf("image %+v", img)
	}
}
