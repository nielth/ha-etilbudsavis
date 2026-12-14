package pantry

import (
	"context"
	"testing"
	"time"

	"ha-etilbudsavis/internal/deals"
	"ha-etilbudsavis/internal/match"
	"ha-etilbudsavis/internal/store"
	"ha-etilbudsavis/internal/unitprice"
)

var now = time.Date(2026, 12, 16, 12, 0, 0, 0, time.Local)

func setup(t *testing.T) (*Service, context.Context) {
	t.Helper()
	st, err := store.Open(":memory:")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { st.Close() })
	s := &Service{Store: st, Deals: &deals.Engine{Store: st, Config: deals.DefaultConfig()}, NowFn: func() time.Time { return now }}
	return s, context.Background()
}

func mkProduct(t *testing.T, s *Service, name, unit string, minStock, target float64) store.Product {
	t.Helper()
	p := store.Product{Name: name, StockUnit: unit, MinStock: minStock, TargetStock: target, Watch: true,
		Rule: match.Rule{Include: []string{name}, Base: BaseForUnit(unit)}}
	if err := s.Store.SaveProduct(context.Background(), &p, now); err != nil {
		t.Fatal(err)
	}
	return p
}

func TestConvert(t *testing.T) {
	for _, c := range []struct {
		q        float64
		from, to string
		want     float64
	}{{400, "g", "kg", 0.4}, {1.5, "l", "dl", 15}, {2, "ss", "ml", 30}, {3, "", "stk", 3}, {1, "Kilo", "g", 1000}} {
		got, err := Convert(c.q, c.from, c.to)
		if err != nil || got != c.want {
			t.Errorf("%v %s->%s = %v %v", c.q, c.from, c.to, got, err)
		}
	}
	if _, err := Convert(1, "kg", "l"); err == nil {
		t.Error("kg->l must fail")
	}
}

func TestStockFIFO(t *testing.T) {
	s, ctx := setup(t)
	p := mkProduct(t, s, "Kyllingfilet", "g", 400, 2000)
	early, late := now.AddDate(0, 0, 2), now.AddDate(0, 0, 30)
	if _, err := s.AddStock(ctx, p, 0.6, "kg", "fryser", &late, ""); err != nil {
		t.Fatal(err)
	}
	if _, err := s.AddStock(ctx, p, 400, "g", "kjøleskap", &early, ""); err != nil {
		t.Fatal(err)
	}
	lv, _ := s.Stock(ctx, p)
	if lv.Quantity != 1000 || lv.NextExpiry == nil || !lv.NextExpiry.Equal(early) {
		t.Fatalf("stock %+v", lv)
	}
	// Using 500 g empties the lot that expires first, then takes 100 g.
	missing, err := s.ConsumeStock(ctx, p, 500, "g")
	if err != nil || missing != 0 {
		t.Fatal(missing, err)
	}
	lv, _ = s.Stock(ctx, p)
	if lv.Quantity != 500 || len(lv.Lots) != 1 || lv.Lots[0].Location != "fryser" {
		t.Fatalf("after use %+v", lv)
	}
	// Setting to 300 g: below min 400 is low.
	lv, err = s.SetStock(ctx, p, 300, "g")
	if err != nil || lv.Quantity != 300 || !lv.Low {
		t.Fatalf("set %+v %v", lv, err)
	}
	if m, _ := s.ConsumeStock(ctx, p, 1, "kg"); m != 700 {
		t.Errorf("missing %v, want 700", m)
	}
}

func TestShelfLifeAndExpiring(t *testing.T) {
	s, ctx := setup(t)
	p := mkProduct(t, s, "Melk", "l", 1, 0)
	p.ShelfLifeDays = 2
	_ = s.Store.SaveProduct(ctx, &p, now)
	if _, err := s.AddStock(ctx, p, 1, "l", "", nil, ""); err != nil {
		t.Fatal(err)
	}
	exp, err := s.Expiring(ctx, 3)
	if err != nil || len(exp) != 1 || exp[0].DaysLeft != 2 || exp[0].Product != "Melk" {
		t.Fatalf("expiring %+v %v", exp, err)
	}
}

func TestRecipeAndShopping(t *testing.T) {
	s, ctx := setup(t)
	chicken := mkProduct(t, s, "Kyllingfilet", "g", 0, 0)
	rice := mkProduct(t, s, "Ris", "kg", 0, 0)
	r := store.Recipe{Name: "Kylling og ris", Servings: 4, Ingredients: []store.Ingredient{
		{Name: "kyllingfilet", ProductID: chicken.ID, Quantity: 600, Unit: "g"},
		{Name: "ris", ProductID: rice.ID, Quantity: 4, Unit: "dl"}, // not convertible to kg
		{Name: "salt"},
	}}
	if err := s.Store.SaveRecipe(ctx, &r, now); err != nil {
		t.Fatal(err)
	}
	_, _ = s.AddStock(ctx, chicken, 400, "g", "", nil, "")
	_, _ = s.AddStock(ctx, rice, 1, "kg", "", nil, "")
	st, err := s.CheckRecipe(ctx, r, 2, nil) // half: 300 g chicken
	if err != nil || !st.CanCook || st.Untracked != 1 {
		t.Fatalf("2 servings: %+v %v", st, err)
	}
	st, _ = s.CheckRecipe(ctx, r, 4, nil)
	if st.CanCook || st.Ingredients[0].Missing != 200 {
		t.Fatalf("4 servings: %+v", st.Ingredients[0])
	}
	items, err := s.Generate(ctx, GenerateOptions{Recipes: []RecipeServings{{RecipeID: r.ID, Servings: 4}}})
	if err != nil || len(items) != 1 || items[0].Quantity != 200 || items[0].Unit != "g" {
		t.Fatalf("generate %+v %v", items, err)
	}
	// Adding the same product again merges.
	it, err := s.AddShopping(ctx, store.ShoppingItem{ProductID: chicken.ID, Name: "Kyllingfilet", Quantity: 0.5, Unit: "kg"})
	if err != nil || it.Quantity != 700 {
		t.Fatalf("merge %+v %v", it, err)
	}
	// Ticking it off adds 700 g to stock.
	if _, err := s.CheckOff(ctx, it.ID, true); err != nil {
		t.Fatal(err)
	}
	lv, _ := s.Stock(ctx, chicken)
	if lv.Quantity != 1100 {
		t.Errorf("stock after buying %v", lv.Quantity)
	}
	short, err := s.CookRecipe(ctx, r, 4)
	if err != nil || len(short) != 0 {
		t.Fatal(short, err)
	}
	lv, _ = s.Stock(ctx, chicken)
	if lv.Quantity != 500 {
		t.Errorf("stock after cooking %v", lv.Quantity)
	}
}

func TestGenerateLowStockAndDeals(t *testing.T) {
	s, ctx := setup(t)
	p := mkProduct(t, s, "Kaffe", "g", 250, 1500)
	p.Rule.Base = unitprice.KG
	_ = s.Store.SaveProduct(ctx, &p, now)
	items, err := s.Generate(ctx, GenerateOptions{LowStock: true, Deals: true})
	if err != nil || len(items) != 1 || items[0].Quantity != 1500 || items[0].Reason != "low_stock" {
		t.Fatalf("%+v %v", items, err)
	}
}

func TestBlockedByAllergy(t *testing.T) {
	r := store.Recipe{Ingredients: []store.Ingredient{{Name: "Hasselnøtter"}}}
	if b := blockedBy(r, []store.Preference{{Kind: "allergy", Subject: "nøtter"}}); b == "" {
		t.Error("allergy not detected")
	}
	if b := blockedBy(r, []store.Preference{{Kind: "like", Subject: "nøtter"}}); b != "" {
		t.Error("like must not block")
	}
}

func TestResolveSameWords(t *testing.T) {
	s, ctx := setup(t)
	p := mkProduct(t, s, "Kaffe filtermalt", "stk", 0, 0)
	got, err := s.ResolveProduct(ctx, "filtermalt kaffe", "stk", true)
	if err != nil || got.ID != p.ID {
		t.Fatalf("got %+v, %v; want product %d", got, err, p.ID)
	}
	other, err := s.ResolveProduct(ctx, "kaffe", "stk", true)
	if err != nil || other.ID == p.ID {
		t.Fatalf("kaffe alone should be a new item: %+v %v", other, err)
	}
}
