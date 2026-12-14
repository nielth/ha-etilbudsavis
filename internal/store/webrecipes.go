package store

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"strings"
	"time"
)

// WebRecipe is a recipe read from a recipe website (schema.org Recipe).
// Pages without a recipe are stored with IsRecipe false, so they are not
// fetched again until the site changes them.
type WebRecipe struct {
	URL          string    `json:"url"`
	Source       string    `json:"source"`
	IsRecipe     bool      `json:"-"`
	Name         string    `json:"name"`
	Description  string    `json:"description,omitempty"`
	Image        string    `json:"image,omitempty"`
	Ingredients  []string  `json:"ingredients"`
	Instructions []string  `json:"instructions"`
	Servings     string    `json:"servings,omitempty"`
	TotalMinutes int       `json:"total_minutes,omitempty"`
	Category     string    `json:"category,omitempty"`
	Keywords     string    `json:"keywords,omitempty"`
	Published    time.Time `json:"published,omitempty"`
	Lastmod      string    `json:"-"`
	FetchedAt    time.Time `json:"-"`
}

const webRecipeCols = `url, source, is_recipe, name, description, image, ingredients, instructions, servings,
	total_minutes, category, keywords, published, lastmod, fetched_at`

func scanWebRecipes(rows *sql.Rows) ([]WebRecipe, error) {
	defer rows.Close()
	var out []WebRecipe
	for rows.Next() {
		var r WebRecipe
		var ing, ins string
		var pub, fetched int64
		if err := rows.Scan(&r.URL, &r.Source, &r.IsRecipe, &r.Name, &r.Description, &r.Image, &ing, &ins, &r.Servings,
			&r.TotalMinutes, &r.Category, &r.Keywords, &pub, &r.Lastmod, &fetched); err != nil {
			return nil, err
		}
		_ = json.Unmarshal([]byte(ing), &r.Ingredients)
		_ = json.Unmarshal([]byte(ins), &r.Instructions)
		r.Published, r.FetchedAt = fromUnix(pub), fromUnix(fetched)
		out = append(out, r)
	}
	return out, rows.Err()
}

// SaveWebRecipe inserts or replaces a page.
func (s *Store) SaveWebRecipe(ctx context.Context, r WebRecipe) error {
	_, err := s.db.ExecContext(ctx, `INSERT OR REPLACE INTO web_recipes (`+webRecipeCols+`)
		VALUES (?,?,?,?,?,?,?,?,?,?,?,?,?,?,?)`,
		r.URL, r.Source, b2i(r.IsRecipe), r.Name, r.Description, r.Image, mustJSON(nonNilStrings(r.Ingredients)),
		mustJSON(nonNilStrings(r.Instructions)), r.Servings, r.TotalMinutes, r.Category, r.Keywords,
		unix(r.Published), r.Lastmod, unix(r.FetchedAt))
	return err
}

// WebRecipeLastmods returns the stored lastmod of every page of a source.
func (s *Store) WebRecipeLastmods(ctx context.Context, source string) (map[string]string, error) {
	rows, err := s.db.QueryContext(ctx, `SELECT url, lastmod FROM web_recipes WHERE source = ?`, source)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := map[string]string{}
	for rows.Next() {
		var u, m string
		if err := rows.Scan(&u, &m); err != nil {
			return nil, err
		}
		out[u] = m
	}
	return out, rows.Err()
}

// WebRecipes returns all recipes, or one source's ("" for all).
func (s *Store) WebRecipes(ctx context.Context, source string) ([]WebRecipe, error) {
	q := `SELECT ` + webRecipeCols + ` FROM web_recipes WHERE is_recipe = 1`
	var args []any
	if source != "" {
		q += ` AND source = ? COLLATE NOCASE`
		args = append(args, source)
	}
	rows, err := s.db.QueryContext(ctx, q+` ORDER BY name`, args...)
	if err != nil {
		return nil, err
	}
	return scanWebRecipes(rows)
}

// GetWebRecipe finds a recipe by URL, or by name (exact, then partial).
func (s *Store) GetWebRecipe(ctx context.Context, ref string) (WebRecipe, error) {
	ref = strings.TrimSpace(ref)
	for _, q := range []struct {
		where string
		arg   string
	}{
		{`url = ?`, ref},
		{`name = ? COLLATE NOCASE`, ref},
		{`name LIKE ?`, "%" + ref + "%"},
	} {
		rows, err := s.db.QueryContext(ctx, `SELECT `+webRecipeCols+` FROM web_recipes WHERE is_recipe = 1 AND `+q.where+` ORDER BY length(name) LIMIT 1`, q.arg)
		if err != nil {
			return WebRecipe{}, err
		}
		rs, err := scanWebRecipes(rows)
		if err != nil {
			return WebRecipe{}, err
		}
		if len(rs) > 0 {
			return rs[0], nil
		}
	}
	return WebRecipe{}, ErrNotFound
}

// WebRecipeSources returns each source with its recipe count and last sync.
func (s *Store) WebRecipeSources(ctx context.Context) (map[string]int, map[string]time.Time, error) {
	counts := map[string]int{}
	rows, err := s.db.QueryContext(ctx, `SELECT source, count(*) FROM web_recipes WHERE is_recipe = 1 GROUP BY source`)
	if err != nil {
		return nil, nil, err
	}
	for rows.Next() {
		var n string
		var c int
		if err := rows.Scan(&n, &c); err != nil {
			rows.Close()
			return nil, nil, err
		}
		counts[n] = c
	}
	rows.Close()
	synced := map[string]time.Time{}
	rows, err = s.db.QueryContext(ctx, `SELECT name, last_sync FROM web_recipe_sources`)
	if err != nil {
		return nil, nil, err
	}
	defer rows.Close()
	for rows.Next() {
		var n string
		var at int64
		if err := rows.Scan(&n, &at); err != nil {
			return nil, nil, err
		}
		synced[n] = fromUnix(at)
	}
	return counts, synced, rows.Err()
}

// WebRecipeSourceSynced records a finished crawl of a source.
func (s *Store) WebRecipeSourceSynced(ctx context.Context, name string, at time.Time) error {
	_, err := s.db.ExecContext(ctx, `INSERT OR REPLACE INTO web_recipe_sources (name, last_sync) VALUES (?, ?)`, name, unix(at))
	return err
}

// LastWebRecipeSync is when a source was last crawled completely.
func (s *Store) LastWebRecipeSync(ctx context.Context, name string) (time.Time, error) {
	var at int64
	err := s.db.QueryRowContext(ctx, `SELECT last_sync FROM web_recipe_sources WHERE name = ?`, name).Scan(&at)
	if errors.Is(err, sql.ErrNoRows) {
		return time.Time{}, nil
	}
	return fromUnix(at), err
}

func nonNilStrings(v []string) []string {
	if v == nil {
		return []string{}
	}
	return v
}
