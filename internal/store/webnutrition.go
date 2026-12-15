package store

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"time"
)

// Nutrients is nutrition: per 100 g for a food, absolute for a recipe.
type Nutrients struct {
	Kcal    float64 `json:"kcal"`
	Protein float64 `json:"protein_g"`
	Fat     float64 `json:"fat_g"`
	Carbs   float64 `json:"carbs_g"`
	Fiber   float64 `json:"fiber_g"`
}

// NutritionItem is one ingredient line of a recipe-website recipe, in
// grams, with the shop product it was matched to.
type NutritionItem struct {
	Line     string    `json:"line"`
	Food     string    `json:"food"`
	Grams    float64   `json:"grams"`
	DocID    string    `json:"doc_id,omitempty"` // empty: estimated, no shop product
	Product  string    `json:"product,omitempty"`
	Per100   Nutrients `json:"per_100g"`
	Skipped  bool      `json:"skipped,omitempty"` // salt, water: not counted
	Estimate bool      `json:"estimate,omitempty"`
	// FiberEstimated: the shop lists no fiber for the product; Per100's
	// fiber is Claude's estimate.
	FiberEstimated bool `json:"fiber_estimated,omitempty"`
}

// WebNutrition is the worked-out nutrition of a recipe-website recipe.
type WebNutrition struct {
	URL        string          `json:"url"`
	Lastmod    string          `json:"-"`
	Servings   float64         `json:"servings"`
	Grams      float64         `json:"grams"`
	Total      Nutrients       `json:"total"`
	Items      []NutritionItem `json:"items"`
	Estimated  int             `json:"estimated"` // lines without a shop product
	Error      string          `json:"error,omitempty"`
	Model      string          `json:"model"`
	ComputedAt time.Time       `json:"computed_at"`
}

// PerServing is the nutrition of one portion.
func (n WebNutrition) PerServing() Nutrients {
	s := n.Servings
	if s <= 0 {
		s = 1
	}
	t := n.Total
	return Nutrients{Kcal: t.Kcal / s, Protein: t.Protein / s, Fat: t.Fat / s, Carbs: t.Carbs / s, Fiber: t.Fiber / s}
}

// SaveWebNutrition stores (or replaces) a recipe's nutrition.
func (s *Store) SaveWebNutrition(ctx context.Context, n WebNutrition) error {
	items, err := json.Marshal(n.Items)
	if err != nil {
		return err
	}
	_, err = s.db.ExecContext(ctx, `
		INSERT INTO web_recipe_nutrition (url, lastmod, servings, grams, kcal, protein, fat, carbs, fiber, items, estimated, error, model, computed_at)
		VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)
		ON CONFLICT(url) DO UPDATE SET lastmod = excluded.lastmod, servings = excluded.servings, grams = excluded.grams,
			kcal = excluded.kcal, protein = excluded.protein, fat = excluded.fat, carbs = excluded.carbs, fiber = excluded.fiber,
			items = excluded.items, estimated = excluded.estimated, error = excluded.error, model = excluded.model,
			computed_at = excluded.computed_at`,
		n.URL, n.Lastmod, n.Servings, n.Grams, n.Total.Kcal, n.Total.Protein, n.Total.Fat, n.Total.Carbs, n.Total.Fiber,
		string(items), n.Estimated, n.Error, n.Model, n.ComputedAt.Unix())
	return err
}

const webNutritionCols = `url, lastmod, servings, grams, kcal, protein, fat, carbs, fiber, items, estimated, error, model, computed_at`

func scanWebNutrition(row interface{ Scan(...any) error }) (WebNutrition, error) {
	var n WebNutrition
	var items string
	var at int64
	if err := row.Scan(&n.URL, &n.Lastmod, &n.Servings, &n.Grams, &n.Total.Kcal, &n.Total.Protein, &n.Total.Fat,
		&n.Total.Carbs, &n.Total.Fiber, &items, &n.Estimated, &n.Error, &n.Model, &at); err != nil {
		return n, err
	}
	n.ComputedAt = time.Unix(at, 0)
	return n, json.Unmarshal([]byte(items), &n.Items)
}

// WebNutrition returns a recipe's nutrition, or ErrNotFound.
func (s *Store) WebNutrition(ctx context.Context, url string) (WebNutrition, error) {
	n, err := scanWebNutrition(s.db.QueryRowContext(ctx, `SELECT `+webNutritionCols+` FROM web_recipe_nutrition WHERE url = ?`, url))
	if errors.Is(err, sql.ErrNoRows) {
		return n, ErrNotFound
	}
	return n, err
}

// WebNutritionAll returns every worked-out recipe's nutrition (without
// failed ones), by url.
func (s *Store) WebNutritionAll(ctx context.Context) (map[string]WebNutrition, error) {
	rows, err := s.db.QueryContext(ctx, `SELECT `+webNutritionCols+` FROM web_recipe_nutrition WHERE error = ''`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := map[string]WebNutrition{}
	for rows.Next() {
		n, err := scanWebNutrition(rows)
		if err != nil {
			return nil, err
		}
		out[n.URL] = n
	}
	return out, rows.Err()
}

// WebRecipesWithoutNutrition lists recipes not worked out yet, or changed
// since (lastmod). Failed ones are tried again after retryAfter.
func (s *Store) WebRecipesWithoutNutrition(ctx context.Context, limit int, retryAfter time.Duration, now time.Time) ([]WebRecipe, error) {
	rows, err := s.db.QueryContext(ctx, `
		SELECT r.url FROM web_recipes r LEFT JOIN web_recipe_nutrition n ON n.url = r.url
		WHERE r.is_recipe = 1 AND r.ingredients != '[]' AND (n.url IS NULL OR n.lastmod != r.lastmod
			OR (n.error != '' AND n.computed_at < ?))
		ORDER BY r.published DESC, r.url LIMIT ?`, now.Add(-retryAfter).Unix(), limit)
	if err != nil {
		return nil, err
	}
	var urls []string
	for rows.Next() {
		var u string
		if err := rows.Scan(&u); err != nil {
			rows.Close()
			return nil, err
		}
		urls = append(urls, u)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return nil, err
	}
	var out []WebRecipe
	for _, u := range urls {
		r, err := s.GetWebRecipe(ctx, u)
		if err != nil {
			return nil, err
		}
		out = append(out, r)
	}
	return out, nil
}

// CountWebNutrition counts recipes with nutrition and those still to do.
func (s *Store) CountWebNutrition(ctx context.Context) (done, todo int, err error) {
	err = s.db.QueryRowContext(ctx, `
		SELECT COALESCE(SUM(n.url IS NOT NULL AND n.error = '' AND n.lastmod = r.lastmod), 0),
			COALESCE(SUM(n.url IS NULL OR n.error != '' OR n.lastmod != r.lastmod), 0)
		FROM web_recipes r LEFT JOIN web_recipe_nutrition n ON n.url = r.url
		WHERE r.is_recipe = 1 AND r.ingredients != '[]'`).Scan(&done, &todo)
	return done, todo, err
}

// FoodMatch is the shop product a food word stands for ("kremfløte"),
// or an estimate when the shop has none.
type FoodMatch struct {
	Term    string
	DocID   string // empty: estimate
	Product string
	Per100  Nutrients
	// FiberEstimated: the shop lists no fiber for the product, so Per100's
	// fiber is Claude's estimate for the food.
	FiberEstimated bool
}

// FoodMatches returns the known matches for terms.
func (s *Store) FoodMatches(ctx context.Context, terms []string) (map[string]FoodMatch, error) {
	out := map[string]FoodMatch{}
	for _, t := range terms {
		var m FoodMatch
		err := s.db.QueryRowContext(ctx, `SELECT term, doc_id, product, kcal, protein, fat, carbs, fiber, fiber_estimated FROM food_matches WHERE term = ?`, t).
			Scan(&m.Term, &m.DocID, &m.Product, &m.Per100.Kcal, &m.Per100.Protein, &m.Per100.Fat, &m.Per100.Carbs, &m.Per100.Fiber, &m.FiberEstimated)
		if errors.Is(err, sql.ErrNoRows) {
			continue
		}
		if err != nil {
			return nil, err
		}
		out[t] = m
	}
	return out, nil
}

// SaveFoodMatch remembers what a food word stands for.
func (s *Store) SaveFoodMatch(ctx context.Context, m FoodMatch, now time.Time) error {
	_, err := s.db.ExecContext(ctx, `
		INSERT INTO food_matches (term, doc_id, product, kcal, protein, fat, carbs, fiber, fiber_estimated, matched_at) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?)
		ON CONFLICT(term) DO UPDATE SET doc_id = excluded.doc_id, product = excluded.product, kcal = excluded.kcal,
			protein = excluded.protein, fat = excluded.fat, carbs = excluded.carbs, fiber = excluded.fiber,
			fiber_estimated = excluded.fiber_estimated, matched_at = excluded.matched_at`,
		m.Term, m.DocID, m.Product, m.Per100.Kcal, m.Per100.Protein, m.Per100.Fat, m.Per100.Carbs, m.Per100.Fiber, m.FiberEstimated, now.Unix())
	return err
}

// SaveRecipePhoto stores the photo (a JPEG) of a calorie-tracked recipe.
func (s *Store) SaveRecipePhoto(ctx context.Context, recipeID int, jpeg []byte, source string, now time.Time) error {
	_, err := s.db.ExecContext(ctx, `
		INSERT INTO recipe_photos (recipe_id, data, source, updated_at) VALUES (?, ?, ?, ?)
		ON CONFLICT(recipe_id) DO UPDATE SET data = excluded.data, source = excluded.source, updated_at = excluded.updated_at`,
		recipeID, jpeg, source, now.Unix())
	return err
}

// RecipePhoto returns a recipe's photo; nil when it has none.
func (s *Store) RecipePhoto(ctx context.Context, recipeID int) ([]byte, error) {
	var b []byte
	err := s.db.QueryRowContext(ctx, `SELECT data FROM recipe_photos WHERE recipe_id = ?`, recipeID).Scan(&b)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	return b, err
}

// RecipePhotoIDs lists the recipes with a photo.
func (s *Store) RecipePhotoIDs(ctx context.Context) (map[int]bool, error) {
	rows, err := s.db.QueryContext(ctx, `SELECT recipe_id FROM recipe_photos`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := map[int]bool{}
	for rows.Next() {
		var id int
		if err := rows.Scan(&id); err != nil {
			return nil, err
		}
		out[id] = true
	}
	return out, rows.Err()
}

// DeleteRecipePhoto removes a recipe's photo.
func (s *Store) DeleteRecipePhoto(ctx context.Context, recipeID int) error {
	_, err := s.db.ExecContext(ctx, `DELETE FROM recipe_photos WHERE recipe_id = ?`, recipeID)
	return err
}
