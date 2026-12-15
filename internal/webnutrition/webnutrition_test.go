package webnutrition

import (
	"context"
	"errors"
	"io"
	"log/slog"
	"math"
	"strings"
	"testing"
	"time"

	"kjokkenhjelp/internal/aicheck"
	"kjokkenhjelp/internal/meny"
	"kjokkenhjelp/internal/store"
)

type fakeFoods map[string][]meny.Food

func (f fakeFoods) SearchFoods(_ context.Context, q string, _ int) ([]meny.Food, error) {
	return f[q], nil
}

// fakeAI parses "<grams> g <food>" lines; "salt" is skipped. It picks the
// first product, except for "kremfløte" where the second is the plain one,
// and estimates "trøffelolje".
type fakeAI struct {
	parses, matches int
	asked           []string
	fail            bool
}

func (a *fakeAI) ParseIngredients(_ context.Context, _, _ string, lines []string) (aicheck.ParsedRecipe, error) {
	a.parses++
	if a.fail {
		return aicheck.ParsedRecipe{}, errors.New("overloaded")
	}
	var out aicheck.ParsedRecipe
	for i, l := range lines {
		var g float64
		var food string
		f := strings.Fields(l)
		if len(f) >= 3 {
			g = mustAtof(f[0])
			food = strings.Join(f[2:], " ")
		} else {
			food = l
		}
		out.Lines = append(out.Lines, aicheck.ParsedLine{Index: i, Food: food, Grams: g, Skip: food == "salt"})
	}
	return out, nil
}

func (a *fakeAI) MatchFoods(_ context.Context, qs []aicheck.FoodQuery) ([]aicheck.FoodChoice, error) {
	a.matches++
	var out []aicheck.FoodChoice
	for _, q := range qs {
		a.asked = append(a.asked, q.Food)
		switch {
		case q.Food == "kremfløte":
			out = append(out, aicheck.FoodChoice{Choice: 1})
		case len(q.Candidates) == 0:
			out = append(out, aicheck.FoodChoice{Choice: -1, Estimate: store.Nutrients{Kcal: 880, Fat: 99}})
		case q.Candidates[0].FiberNotListed:
			out = append(out, aicheck.FoodChoice{Choice: 0, Fiber: 3.3}) // the shop lists no fiber
		default:
			out = append(out, aicheck.FoodChoice{Choice: 0})
		}
	}
	return out, nil
}

func mustAtof(s string) float64 {
	var v float64
	for _, c := range s {
		v = v*10 + float64(c-'0')
	}
	return v
}

func setup(t *testing.T) (*Analyzer, *fakeAI) {
	t.Helper()
	st, err := store.Open(":memory:")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { st.Close() })
	foods := fakeFoods{
		"søtpotet":  {{DocID: "sp", Title: "Søtpotet", Per100: meny.Macros{Kcal: 80, Protein: 1.4, Carbs: 17, Fiber: 3}}},
		"kremfløte": {{DocID: "fl-laktosefri", Title: "Kremfløte laktosefri", Per100: meny.Macros{Kcal: 376}}, {DocID: "fl", Title: "Kremfløte 37%", Per100: meny.Macros{Kcal: 350, Fat: 37, Protein: 2}}},
		"persille":  {{DocID: "pers", Title: "Persille", Per100: meny.Macros{Kcal: 40}, NotListed: []string{"fiber_g"}}},
	}
	ai := &fakeAI{}
	now := time.Date(2026, 12, 15, 12, 0, 0, 0, time.UTC)
	return &Analyzer{Store: st, Foods: foods, AI: ai, Model: "test", Now: func() time.Time { return now },
		Log: slog.New(slog.NewTextHandler(io.Discard, nil))}, ai
}

func save(t *testing.T, st *store.Store, url, name, servings string, lines ...string) {
	t.Helper()
	if err := st.SaveWebRecipe(context.Background(), store.WebRecipe{URL: url, Source: "Det glade kjøkken", IsRecipe: true,
		Name: name, Servings: servings, Ingredients: lines, Lastmod: "v1", FetchedAt: time.Now()}); err != nil {
		t.Fatal(err)
	}
}

func TestRun(t *testing.T) {
	a, ai := setup(t)
	ctx := context.Background()
	save(t, a.Store, "u1", "Søtpotetsuppe", "4 porsjoner", "600 g søtpotet", "200 g kremfløte", "salt", "10 g trøffelolje", "20 g hakket persille")
	save(t, a.Store, "u2", "Søtpotetmos", "2", "400 g søtpotet", "100 g kremfløte")

	n, err := a.Run(ctx, 10)
	if err != nil || n != 2 {
		t.Fatalf("run %d %v", n, err)
	}
	soup, err := a.Store.WebNutrition(ctx, "u1")
	if err != nil {
		t.Fatal(err)
	}
	// 600 g søtpotet 480 + 200 g plain cream 700 + 10 g estimate 88 + 20 g persille 8 = 1276 kcal.
	if math.Abs(soup.Total.Kcal-1276) > 0.01 || soup.Servings != 4 || soup.Estimated != 1 || soup.Grams != 830 {
		t.Fatalf("soup %+v", soup)
	}
	if ps := soup.PerServing(); math.Abs(ps.Kcal-319) > 0.01 {
		t.Errorf("per serving %+v", ps)
	}
	if it := soup.Items[1]; it.DocID != "fl" || it.Product != "Kremfløte 37%" {
		t.Errorf("cream matched to %+v", it)
	}
	if !soup.Items[2].Skipped || soup.Items[3].DocID != "" || !soup.Items[3].Estimate {
		t.Errorf("salt / estimate %+v", soup.Items)
	}
	// "hakket persille" found through its last word.
	if soup.Items[4].DocID != "pers" {
		t.Errorf("persille %+v", soup.Items[4])
	}
	// Foods are looked up once: the second recipe asked Claude nothing new.
	if ai.matches != 1 || len(ai.asked) != 4 {
		t.Errorf("matching calls %d asked %v", ai.matches, ai.asked)
	}
	mos, _ := a.Store.WebNutrition(ctx, "u2")
	if mos.Servings != 2 || math.Abs(mos.Total.Kcal-670) > 0.01 {
		t.Errorf("mos %+v", mos)
	}

	// Nothing left; a changed recipe is done again.
	if n, _ := a.Run(ctx, 10); n != 0 {
		t.Errorf("ran again: %d", n)
	}
	if err := a.Store.SaveWebRecipe(ctx, store.WebRecipe{URL: "u2", Source: "Det glade kjøkken", IsRecipe: true, Name: "Søtpotetmos",
		Servings: "2", Ingredients: []string{"500 g søtpotet"}, Lastmod: "v2", FetchedAt: time.Now()}); err != nil {
		t.Fatal(err)
	}
	if n, _ := a.Run(ctx, 10); n != 1 {
		t.Errorf("changed recipe not redone: %d", n)
	}
	if done, todo, _ := a.Store.CountWebNutrition(ctx); done != 2 || todo != 0 {
		t.Errorf("count %d %d", done, todo)
	}
}

func TestFailureIsRetriedLater(t *testing.T) {
	a, ai := setup(t)
	ctx := context.Background()
	save(t, a.Store, "u1", "Suppe", "4", "600 g søtpotet")
	ai.fail = true
	if n, err := a.Run(ctx, 10); err != nil || n != 1 {
		t.Fatalf("run %d %v", n, err)
	}
	if n, _ := a.Run(ctx, 10); n != 0 {
		t.Errorf("retried at once")
	}
	if all, _ := a.Store.WebNutritionAll(ctx); len(all) != 0 {
		t.Errorf("failed recipe listed %+v", all)
	}
	ai.fail = false
	later := a.now().Add(25 * time.Hour)
	a.Now = func() time.Time { return later }
	if n, _ := a.Run(ctx, 10); n != 1 {
		t.Errorf("not retried after a day")
	}
	if n, _ := a.Store.WebNutrition(ctx, "u1"); n.Error != "" || n.Total.Kcal != 480 {
		t.Errorf("after retry %+v", n)
	}
}

func TestServings(t *testing.T) {
	for _, c := range []struct {
		text   string
		claude float64
		want   float64
	}{{"4 porsjoner", 2, 4}, {"Ca. 2,5 liter", 0, 2.5}, {"", 6, 6}, {"", 0, 4}, {"1000", 3, 3}} {
		if got := servings(c.text, c.claude); got != c.want {
			t.Errorf("%q %v: %v", c.text, c.claude, got)
		}
	}
}

// Parsley's fiber is not listed in the shop: Claude's value counts, marked.
func TestMissingFiberFilled(t *testing.T) {
	a, _ := setup(t)
	ctx := context.Background()
	save(t, a.Store, "u1", "Suppe", "2", "100 g kremfløte", "20 g hakket persille")
	if _, err := a.Run(ctx, 10); err != nil {
		t.Fatal(err)
	}
	n, err := a.Store.WebNutrition(ctx, "u1")
	if err != nil {
		t.Fatal(err)
	}
	cream, parsley := n.Items[0], n.Items[1]
	if cream.FiberEstimated || !parsley.FiberEstimated || parsley.Per100.Fiber != 3.3 || math.Abs(n.Total.Fiber-0.66) > 0.001 {
		t.Errorf("fiber %+v %+v total %v", cream, parsley, n.Total.Fiber)
	}
	m, _ := a.Store.FoodMatches(ctx, []string{"hakket persille"})
	if !m["hakket persille"].FiberEstimated {
		t.Errorf("not remembered %+v", m)
	}
}

type downFoods struct{}

func (downFoods) SearchFoods(context.Context, string, int) ([]meny.Food, error) {
	return nil, errors.New("Error 1045: Access denied")
}

// A database that refuses the login is not the recipes' fault: the run
// stops and nothing is marked as failed.
func TestDatabaseDownStopsRun(t *testing.T) {
	a, _ := setup(t)
	a.Foods = downFoods{}
	ctx := context.Background()
	save(t, a.Store, "u1", "Suppe", "2", "100 g kremfløte")
	save(t, a.Store, "u2", "Mos", "2", "400 g søtpotet")
	n, err := a.Run(ctx, 10)
	if !errors.Is(err, ErrFoods) || n != 0 {
		t.Fatalf("run %d %v", n, err)
	}
	if _, todo, _ := a.Store.CountWebNutrition(ctx); todo != 2 {
		t.Errorf("recipes marked: %d left", todo)
	}
}
