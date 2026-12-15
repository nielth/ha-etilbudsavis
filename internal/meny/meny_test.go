package meny_test

import (
	"context"
	"errors"
	"math"
	"testing"

	"ha-etilbudsavis/internal/meny"
	"ha-etilbudsavis/internal/meny/menytest"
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
	e, err := c.LogRecipe(ctx, "2026-12-15", mustRecipe(t, c, "Søtpotetsuppe"), 1.5)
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
