package meny_test

import (
	"context"
	"errors"
	"math"
	"testing"
	"time"

	"kjokkenhjelp/internal/meny"
	"kjokkenhjelp/internal/meny/menytest"
)

// open connects as user to a fresh test database; more users share it.
func open(t *testing.T, users ...int) []*meny.Client {
	t.Helper()
	dsn := menytest.DSN(t)
	var out []*meny.Client
	for _, u := range users {
		out = append(out, connect(t, dsn, u))
	}
	return out
}

func connect(t *testing.T, dsn string, user int) *meny.Client {
	t.Helper()
	c, err := meny.Open(context.Background(), dsn, user)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { c.Close() })
	return c
}

func near(a, b float64) bool { return math.Abs(a-b) < 0.01 }

func TestSearchFoods(t *testing.T) {
	cs := open(t, menytest.UserID, menytest.OtherUserID)
	c, other := cs[0], cs[1]
	ctx := context.Background()
	for q, want := range map[string]string{
		"gul løk":    "lok1", // the plain item first, not løkringer
		"løk gul":    "lok1",
		"løk":        "lok2", // title is the word
		"kremfløte":  "flote",
		"søtpotet":   "sotpotet",
		"kylling":    "kylling",
		"Kyllingfil": "kylling",
		"pølser":     "grillpolse", // compound and plural
	} {
		got, err := c.SearchFoods(ctx, q, 5)
		if err != nil || len(got) == 0 || got[0].DocID != want {
			t.Errorf("%q: %v %+v; want %s first", q, err, got, want)
		}
	}
	// "melk" is lettmelk (the end of the compound), not melkesjokolade.
	got, _ := c.SearchFoods(ctx, "melk", 5)
	if len(got) != 2 || got[0].DocID != "lettmelk" || got[1].DocID != "melkesjokolade" {
		t.Errorf("melk: %+v", got)
	}
	got, _ = c.SearchFoods(ctx, "gul løk", 10)
	for _, f := range got {
		if f.DocID == "hidden" || f.DocID == "nokcal" {
			t.Errorf("hidden or no-nutrition food offered: %+v", f)
		}
	}
	onion, _ := c.Food(ctx, "lok1")
	if onion.PieceG() != 160 {
		t.Errorf("piece weight %v", onion.PieceG())
	}
	cream, _ := c.Food(ctx, "flote")
	if cream.Per100.Kcal != 340 || cream.Per100.Fat != 37 {
		t.Errorf("the user's correction is not applied: %+v", cream.Per100)
	}
	// Someone else's correction does not apply.
	if f, _ := other.Food(ctx, "flote"); f.Per100.Kcal != 353 {
		t.Errorf("other user sees %v", f.Per100.Kcal)
	}

	// Own foods: found first, updated by name.
	own, err := c.SaveCustomFood(ctx, "Mammas kjøttkaker", meny.Macros{Kcal: 220, Protein: 15})
	if err != nil {
		t.Fatal(err)
	}
	again, err := c.SaveCustomFood(ctx, "Mammas kjøttkaker", meny.Macros{Kcal: 230, Protein: 16})
	if err != nil || again.DocID != own.DocID {
		t.Fatalf("not updated in place: %v %+v %+v", err, own, again)
	}
	got, _ = c.SearchFoods(ctx, "kjøttkaker", 3)
	if len(got) != 1 || got[0].DocID != own.DocID || got[0].Per100.Kcal != 230 || !got[0].Custom {
		t.Errorf("own food %+v", got)
	}
	if f, _ := other.SearchFoods(ctx, "kjøttkaker", 3); len(f) != 0 {
		t.Errorf("other user sees my food: %+v", f)
	}
}

func TestRecipeAndDiary(t *testing.T) {
	cs := open(t, menytest.UserID, menytest.OtherUserID)
	c, other := cs[0], cs[1]
	ctx := context.Background()
	r, err := c.CreateRecipe(ctx, "Søtpotetsuppe", 4)
	if err != nil {
		t.Fatal(err)
	}
	onion, _ := c.Food(ctx, "lok1")
	cream, _ := c.Food(ctx, "flote")
	oil, _ := c.Food(ctx, "olje")
	for _, step := range []struct {
		f meny.Food
		g float64
	}{{onion, 160}, {cream, 200}, {oil, 10}, {onion, 160}} { // a second onion later
		if _, err := c.AddItem(ctx, r.ID, step.f, step.g); err != nil {
			t.Fatal(err)
		}
	}
	// No recipe named: the one being cooked.
	r, err = c.Recipe(ctx, "")
	if err != nil || r.Name != "Søtpotetsuppe" || len(r.Items) != 3 {
		t.Fatalf("current recipe %v %+v", err, r)
	}
	it, ok := r.FindItem("gul løk")
	if !ok || it.Grams != 320 {
		t.Fatalf("second onion not added to the first: %+v", r.Items)
	}
	// 320 g onion 102.4 + 200 g cream 680 + 10 g oil 90 = 872.4 kcal.
	if tot := r.Total(); !near(tot.Kcal, 872.4) || !near(tot.Fat, 0.32+74+10) || r.Grams() != 530 {
		t.Errorf("total %+v grams %v", tot, r.Grams())
	}

	// Change and remove an ingredient.
	if err := c.SetItemGrams(ctx, r.ID, it.ID, 160); err != nil {
		t.Fatal(err)
	}
	oilItem, _ := r.FindItem("olivenolje")
	if err := c.SetItemGrams(ctx, r.ID, oilItem.ID, 0); err != nil {
		t.Fatal(err)
	}
	r, _ = c.Recipe(ctx, "suppe")
	if len(r.Items) != 2 || !near(r.Total().Kcal, 51.2+680) {
		t.Errorf("after edits %+v", r)
	}
	if err := c.UpdateRecipe(ctx, r.ID, "", 2); err != nil {
		t.Fatal(err)
	}

	// Diary: 1,5 portions of 2 = three quarters of the pot.
	e, err := c.LogRecipe(ctx, "2026-12-15", mustRecipe(t, c, "Søtpotetsuppe"), 1.5, false)
	if err != nil || !near(e.Kcal, 731.2*0.75) {
		t.Fatalf("log recipe %v %+v", err, e)
	}
	chicken, _ := c.Food(ctx, "kylling")
	if _, err := c.LogFood(ctx, "2026-12-15", chicken, 150); err != nil {
		t.Fatal(err)
	}
	if _, err := c.LogFood(ctx, "2026-12-14", chicken, 100); err != nil {
		t.Fatal(err)
	}
	entries, sum, goal, err := c.Day(ctx, "2026-12-15")
	if err != nil || len(entries) != 2 || goal != 2000 || !near(sum.Kcal, 548.4+166.5) || !near(sum.Protein, entries[0].Protein+34.5) {
		t.Fatalf("day %v %+v %+v %d", err, entries, sum, goal)
	}

	// Another user sees none of it and cannot change it.
	if _, err := other.Recipe(ctx, "Søtpotetsuppe"); !errors.Is(err, meny.ErrNotFound) {
		t.Errorf("other user finds my recipe: %v", err)
	}
	if _, err := other.AddItem(ctx, r.ID, onion, 100); !errors.Is(err, meny.ErrNotFound) {
		t.Errorf("other user adds to my recipe: %v", err)
	}
	if err := other.DeleteEntry(ctx, e.ID); !errors.Is(err, meny.ErrNotFound) {
		t.Errorf("other user deletes my entry: %v", err)
	}

	if err := c.DeleteEntry(ctx, e.ID); err != nil {
		t.Fatal(err)
	}
	if err := c.DeleteRecipe(ctx, r.ID); err != nil {
		t.Fatal(err)
	}
	if entries, _, _, _ := c.Day(ctx, "2026-12-15"); len(entries) != 1 {
		t.Errorf("after delete %+v", entries)
	}
}

func mustRecipe(t *testing.T, c *meny.Client, ref string) meny.Recipe {
	t.Helper()
	r, err := c.Recipe(context.Background(), ref)
	if err != nil {
		t.Fatal(err)
	}
	return r
}

func TestSetNutrition(t *testing.T) {
	dsn := menytest.DSN(t)
	c, other := connect(t, dsn, menytest.UserID), connect(t, dsn, menytest.OtherUserID)
	ctx := context.Background()
	red, err := c.Food(ctx, "rodlok")
	if err != nil || len(red.NotListed) != 1 || red.NotListed[0] != "fiber_g" {
		t.Fatalf("not listed: %v %+v", err, red)
	}
	if onion, _ := c.Food(ctx, "lok1"); len(onion.NotListed) != 0 {
		t.Errorf("onion lists everything: %+v", onion)
	}
	today := time.Now().Format("2006-01-02")
	old := time.Now().AddDate(0, 0, -30).Format("2006-01-02")
	r, _ := c.CreateRecipe(ctx, "Salsa", 2)
	if _, err := c.AddItem(ctx, r.ID, red, 200); err != nil {
		t.Fatal(err)
	}
	r = mustRecipe(t, c, "Salsa")
	if _, err := c.LogRecipe(ctx, today, r, 1, false); err != nil {
		t.Fatal(err)
	}
	if _, err := c.LogRecipe(ctx, old, r, 1, false); err != nil {
		t.Fatal(err)
	}
	if _, err := c.LogFood(ctx, today, red, 50); err != nil {
		t.Fatal(err)
	}

	fiber := 1.7
	fixed, err := c.SetNutrition(ctx, red, meny.Nutrients{Fiber: &fiber})
	if err != nil {
		t.Fatal(err)
	}
	if fixed.Food.Per100.Fiber != 1.7 || len(fixed.Food.NotListed) != 0 || fixed.Food.Per100.Kcal != 40 ||
		fixed.RecipeItems != 1 || fixed.DiaryEntries != 2 {
		t.Fatalf("fixed %+v", fixed)
	}
	// The recipe and this week's diary count it: 200 g → 3.4 g, 1 of 2
	// portions 1.7 g; 50 g on its own 0.85 g. A month ago stays as it was.
	if r = mustRecipe(t, c, "Salsa"); !near(r.Total().Fiber, 3.4) {
		t.Errorf("recipe fiber %+v", r.Total())
	}
	if _, sum, _, _ := c.Day(ctx, today); !near(sum.Fiber, 1.7+0.85) {
		t.Errorf("today's fiber %v", sum.Fiber)
	}
	if _, sum, _, _ := c.Day(ctx, old); sum.Fiber != 0 {
		t.Errorf("old day changed: %v", sum.Fiber)
	}
	// Setting it again changes by the difference, not twice.
	fiber = 2
	if _, err := c.SetNutrition(ctx, fixed.Food, meny.Nutrients{Fiber: &fiber}); err != nil {
		t.Fatal(err)
	}
	if _, sum, _, _ := c.Day(ctx, today); !near(sum.Fiber, 2+1) {
		t.Errorf("today's fiber after a second fix %v", sum.Fiber)
	}
	// The daily scrape rewrites products; the user's value stays on top.
	if _, err := c.DB.ExecContext(ctx, `UPDATE products SET fiber_g = NULL, calories_kcal = 41 WHERE doc_id = 'rodlok'`); err != nil {
		t.Fatal(err)
	}
	fresh := connect(t, dsn, menytest.UserID) // past the food cache
	if f, _ := fresh.Food(ctx, "rodlok"); f.Per100.Fiber != 2 || f.Per100.Kcal != 41 {
		t.Errorf("after a scrape %+v", f)
	}
	// Only this user's value.
	if f, _ := other.Food(ctx, "rodlok"); f.Per100.Fiber != 0 {
		t.Errorf("other user got my fiber: %+v", f)
	}
	if _, err := c.SetNutrition(ctx, red, meny.Nutrients{}); err == nil {
		t.Error("nothing to set")
	}
	big := 250.0
	if _, err := c.SetNutrition(ctx, red, meny.Nutrients{Fiber: &big}); err == nil {
		t.Error("250 g fiber per 100 g")
	}
}

func TestOneOffMeal(t *testing.T) {
	c := open(t, menytest.UserID)[0]
	ctx := context.Background()
	r, _ := c.CreateRecipe(ctx, "Frokost", 1)
	for _, id := range []string{"lettmelk", "sotpotet"} {
		f, _ := c.Food(ctx, id)
		if _, err := c.AddItem(ctx, r.ID, f, 200); err != nil {
			t.Fatal(err)
		}
	}
	r = mustRecipe(t, c, "Frokost")
	e, err := c.LogRecipe(ctx, "2026-12-15", r, 1, true)
	if err != nil || e.RecipeID != 0 || e.Label != "Frokost: Lettmelk 1l Tine, Søtpotet Pr stk" || !near(e.Kcal, 76+160) {
		t.Fatalf("one-off %v %+v", err, e)
	}
	if err := c.DeleteRecipe(ctx, r.ID); err != nil {
		t.Fatal(err)
	}
	// A kept recipe's entry loses its link when the recipe is deleted.
	r2, _ := c.CreateRecipe(ctx, "Grøt", 2)
	f, _ := c.Food(ctx, "lettmelk")
	c.AddItem(ctx, r2.ID, f, 400)
	if _, err := c.LogRecipe(ctx, "2026-12-15", mustRecipe(t, c, "Grøt"), 1, false); err != nil {
		t.Fatal(err)
	}
	if err := c.DeleteRecipe(ctx, r2.ID); err != nil {
		t.Fatal(err)
	}
	entries, sum, _, _ := c.Day(ctx, "2026-12-15")
	if len(entries) != 2 || entries[1].RecipeID != 0 || entries[1].Label != "Grøt" || !near(sum.Kcal, 236+76) {
		t.Errorf("diary after deleting %+v", entries)
	}
}
