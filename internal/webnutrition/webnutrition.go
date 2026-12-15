// Package webnutrition works out the nutrition of recipe-website recipes:
// Claude turns each ingredient line into a food and grams, the food is
// matched to a shop product with nutrition (meny-scrape), and the lines
// are added up. A food word's product is remembered, so "kremfløte" is
// looked up once for all recipes.
package webnutrition

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"

	"kjokkenhjelp/internal/aicheck"
	"kjokkenhjelp/internal/match"
	"kjokkenhjelp/internal/meny"
	"kjokkenhjelp/internal/store"
)

// AI is what Claude does here (aicheck.Checker).
type AI interface {
	ParseIngredients(ctx context.Context, name, servings string, lines []string) (aicheck.ParsedRecipe, error)
	MatchFoods(ctx context.Context, qs []aicheck.FoodQuery) ([]aicheck.FoodChoice, error)
}

// Foods finds shop products (meny.Client).
type Foods interface {
	SearchFoods(ctx context.Context, query string, limit int) ([]meny.Food, error)
}

// Analyzer works out recipe nutrition.
type Analyzer struct {
	Store *store.Store
	Foods Foods
	AI    AI
	Model string // recorded with the result
	Log   *slog.Logger
	Now   func() time.Time
}

// candidates is how many shop products Claude chooses between; enough
// that the plain one is among them ("Lettmelk" for "melk").
const candidates = 12

// retryAfter: a failed recipe is tried again after this.
const retryAfter = 24 * time.Hour

func (a *Analyzer) now() time.Time {
	if a.Now != nil {
		return a.Now()
	}
	return time.Now()
}

// Run works out up to limit recipes that have no nutrition yet (or
// changed), and returns how many it did.
func (a *Analyzer) Run(ctx context.Context, limit int) (int, error) {
	recipes, err := a.Store.WebRecipesWithoutNutrition(ctx, limit, retryAfter, a.now())
	if err != nil {
		return 0, err
	}
	done := 0
	for _, r := range recipes {
		n, err := a.Analyze(ctx, r)
		if err != nil {
			if ctx.Err() != nil {
				return done, ctx.Err()
			}
			if errors.Is(err, ErrFoods) {
				return done, err // the database, not the recipe: try again later
			}
			// Remember the failure so the next recipes get their turn.
			a.Log.Warn("recipe nutrition", "recipe", r.Name, "err", err)
			n = store.WebNutrition{URL: r.URL, Lastmod: r.Lastmod, Error: err.Error(), Model: a.Model, ComputedAt: a.now()}
		}
		if err := a.Store.SaveWebNutrition(ctx, n); err != nil {
			return done, err
		}
		done++
	}
	return done, nil
}

// Analyze works out one recipe's nutrition (not saved).
func (a *Analyzer) Analyze(ctx context.Context, r store.WebRecipe) (store.WebNutrition, error) {
	if len(r.Ingredients) == 0 {
		return store.WebNutrition{}, errors.New("no ingredients")
	}
	parsed, err := a.AI.ParseIngredients(ctx, r.Name, r.Servings, r.Ingredients)
	if err != nil {
		return store.WebNutrition{}, fmt.Errorf("parse: %w", err)
	}
	byLine := map[int]aicheck.ParsedLine{}
	var terms []string
	for _, l := range parsed.Lines {
		byLine[l.Index] = l
		if t := Term(l.Food); !l.Skip && l.Grams > 0 && t != "" {
			terms = append(terms, t)
		}
	}
	matches, err := a.match(ctx, terms)
	if err != nil {
		return store.WebNutrition{}, fmt.Errorf("match: %w", err)
	}
	n := store.WebNutrition{URL: r.URL, Lastmod: r.Lastmod, Servings: servings(r.Servings, parsed.Servings),
		Items: []store.NutritionItem{}, Model: a.Model, ComputedAt: a.now()}
	for i, line := range r.Ingredients {
		l, ok := byLine[i]
		it := store.NutritionItem{Line: line, Food: l.Food, Grams: l.Grams}
		m, found := matches[Term(l.Food)]
		switch {
		case !ok || l.Skip || l.Grams <= 0:
			it.Skipped = true
		case !found:
			it.Skipped = true // the food could not be looked up
			n.Estimated++
		default:
			it.DocID, it.Product, it.Per100, it.Estimate = m.DocID, m.Product, m.Per100, m.DocID == ""
			it.FiberEstimated = m.FiberEstimated
			if it.Estimate {
				n.Estimated++
			}
			n.Grams += l.Grams
			f := l.Grams / 100
			n.Total.Kcal += m.Per100.Kcal * f
			n.Total.Protein += m.Per100.Protein * f
			n.Total.Fat += m.Per100.Fat * f
			n.Total.Carbs += m.Per100.Carbs * f
			n.Total.Fiber += m.Per100.Fiber * f
		}
		n.Items = append(n.Items, it)
	}
	return n, nil
}

// match returns the product for each term: remembered, or chosen by
// Claude among the shop search's best hits (an estimate when none fits).
func (a *Analyzer) match(ctx context.Context, terms []string) (map[string]store.FoodMatch, error) {
	known, err := a.Store.FoodMatches(ctx, terms)
	if err != nil {
		return nil, err
	}
	var qs []aicheck.FoodQuery
	var found [][]meny.Food
	seen := map[string]bool{}
	for _, t := range terms {
		if _, ok := known[t]; ok || seen[t] {
			continue
		}
		seen[t] = true
		foods, err := a.search(ctx, t)
		if err != nil {
			return nil, err
		}
		q := aicheck.FoodQuery{Food: t}
		for _, f := range foods {
			q.Candidates = append(q.Candidates, aicheck.FoodCandidate{Name: f.Name(), Per100: store.Nutrients(f.Per100),
				FiberNotListed: slices.Contains(f.NotListed, "fiber_g")})
		}
		qs = append(qs, q)
		found = append(found, foods)
	}
	if len(qs) == 0 {
		return known, nil
	}
	choices, err := a.AI.MatchFoods(ctx, qs)
	if err != nil {
		return nil, err
	}
	for i, q := range qs {
		c := choices[i]
		m := store.FoodMatch{Term: q.Food}
		switch {
		case c.Choice >= 0:
			f := found[i][c.Choice]
			m.DocID, m.Product, m.Per100 = f.DocID, f.Name(), store.Nutrients(f.Per100)
			if c.Fiber > 0 && f.Per100.Fiber == 0 {
				m.Per100.Fiber, m.FiberEstimated = c.Fiber, true
			}
		case c.Estimate.Kcal > 0 || c.Estimate.Protein > 0 || c.Estimate.Fat > 0 || c.Estimate.Carbs > 0:
			m.Per100 = c.Estimate
		default:
			continue // no answer: asked again with the next recipe that has it
		}
		if err := a.Store.SaveFoodMatch(ctx, m, a.now()); err != nil {
			return nil, err
		}
		known[q.Food] = m
	}
	return known, nil
}

// ErrFoods: the shop's foods could not be read (the meny database is down
// or refuses the login). Run stops without marking recipes as failed.
var ErrFoods = errors.New("foods unavailable")

// search finds candidates; with none, the last word alone ("hakket
// persille" -> "persille").
func (a *Analyzer) search(ctx context.Context, term string) ([]meny.Food, error) {
	foods, err := a.Foods.SearchFoods(ctx, term, candidates)
	if err != nil {
		return nil, fmt.Errorf("%w: %w", ErrFoods, err)
	}
	if len(foods) > 0 {
		return foods, nil
	}
	w := strings.Fields(term)
	if len(w) < 2 {
		return nil, nil
	}
	foods, err = a.Foods.SearchFoods(ctx, w[len(w)-1], candidates)
	if err != nil {
		return nil, fmt.Errorf("%w: %w", ErrFoods, err)
	}
	return foods, nil
}

// Term is the key a food is remembered by.
func Term(food string) string { return match.Normalize(food) }

var firstNumber = regexp.MustCompile(`\d+(?:[.,]\d+)?`)

// servings reads "4 porsjoner"; else Claude's count; else 4.
func servings(text string, claude float64) float64 {
	if m := firstNumber.FindString(text); m != "" {
		if v, err := strconv.ParseFloat(strings.ReplaceAll(m, ",", "."), 64); err == nil && v > 0 && v < 100 {
			return v
		}
	}
	if claude > 0 {
		return claude
	}
	return 4
}
