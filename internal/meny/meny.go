// Package meny reads nutrition data from the meny-scrape database (MySQL)
// and keeps the user's calorie tracking there: recipes with ingredients in
// grams and a food diary, the same rows the meny-scrape website shows.
//
// Nutrition is per 100 g. A recipe ingredient keeps a copy of the
// product's values when it is added (as the website does), so later
// changes in the shop's data do not change old recipes.
package meny

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"slices"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"
	"unicode"

	"github.com/go-sql-driver/mysql"

	"kjokkenhjelp/internal/match"
)

// ErrNotFound: no such food, recipe or diary entry.
var ErrNotFound = errors.New("not found")

// customPrefix marks the user's own foods (user_products) in doc ids, as
// the website does.
const customPrefix = "custom:"

// foodsTTL is how long the food list is kept in memory.
const foodsTTL = 6 * time.Hour

// Macros is nutrition: per 100 g for a food, absolute for a recipe or a
// diary entry.
type Macros struct {
	Kcal    float64 `json:"kcal"`
	Protein float64 `json:"protein_g"`
	Fat     float64 `json:"fat_g"`
	Carbs   float64 `json:"carbs_g"`
	Fiber   float64 `json:"fiber_g"`
}

// Scale returns m times f.
func (m Macros) Scale(f float64) Macros {
	return Macros{Kcal: m.Kcal * f, Protein: m.Protein * f, Fat: m.Fat * f, Carbs: m.Carbs * f, Fiber: m.Fiber * f}
}

// Add returns m plus o.
func (m Macros) Add(o Macros) Macros {
	return Macros{Kcal: m.Kcal + o.Kcal, Protein: m.Protein + o.Protein, Fat: m.Fat + o.Fat, Carbs: m.Carbs + o.Carbs, Fiber: m.Fiber + o.Fiber}
}

// Round rounds to whole kcal and one decimal for grams, for answers.
func (m Macros) Round() Macros {
	r := func(v float64, d float64) float64 { return float64(int64(v*d+0.5)) / d }
	return Macros{Kcal: r(m.Kcal, 1), Protein: r(m.Protein, 10), Fat: r(m.Fat, 10), Carbs: r(m.Carbs, 10), Fiber: r(m.Fiber, 10)}
}

// Food is a product with nutrition per 100 g.
type Food struct {
	DocID    string  `json:"doc_id"`
	Title    string  `json:"title"`
	Subtitle string  `json:"subtitle,omitempty"`
	Category string  `json:"category,omitempty"`
	WeightG  float64 `json:"weight_g,omitempty"` // package weight; one piece for loose produce
	Per100   Macros  `json:"per_100g"`
	Custom   bool    `json:"custom,omitempty"` // the user's own food
	// NotListed names the nutrients the shop does not list (counted as 0):
	// "protein_g", "fat_g", "carbs_g", "fiber_g".
	NotListed []string `json:"not_listed,omitempty"`
	search    string   // normalized title + subtitle
	title     string   // normalized title
}

// Name is the title with the subtitle: "Gul løk (Pr stk, First price)".
func (f Food) Name() string {
	if f.Subtitle == "" {
		return f.Title
	}
	return f.Title + " (" + f.Subtitle + ")"
}

// PieceG is the weight of one piece for food sold by the piece ("Pr stk"),
// else 0.
func (f Food) PieceG() float64 {
	if strings.Contains(match.Normalize(f.Subtitle), "pr stk") {
		return f.WeightG
	}
	return 0
}

// Item is an ingredient of a recipe.
type Item struct {
	ID     int     `json:"id"`
	DocID  string  `json:"doc_id"`
	Name   string  `json:"name"`
	Grams  float64 `json:"grams"`
	Per100 Macros  `json:"per_100g"`
}

// Macros is the item's nutrition for its grams.
func (it Item) Macros() Macros { return it.Per100.Scale(it.Grams / 100) }

// Recipe is a recipe in the calorie tracker.
type Recipe struct {
	ID       int       `json:"id"`
	Name     string    `json:"name"`
	Portions float64   `json:"portions"`
	Items    []Item    `json:"items"`
	Updated  time.Time `json:"updated"`
}

// Total is the whole recipe's nutrition.
func (r Recipe) Total() Macros {
	var m Macros
	for _, it := range r.Items {
		m = m.Add(it.Macros())
	}
	return m
}

// Grams is the raw weight of all ingredients.
func (r Recipe) Grams() float64 {
	g := 0.0
	for _, it := range r.Items {
		g += it.Grams
	}
	return g
}

// Entry is a diary entry.
type Entry struct {
	ID       int     `json:"id"`
	Date     string  `json:"date"`
	Source   string  `json:"source"` // product or recipe
	DocID    string  `json:"doc_id,omitempty"`
	RecipeID int     `json:"recipe_id,omitempty"`
	Label    string  `json:"label"`
	Amount   float64 `json:"amount"` // grams for a product, portions for a recipe
	Macros
}

// Client talks to the meny database as one user.
type Client struct {
	DB     *sql.DB
	UserID int

	mu     sync.Mutex
	foods  []Food
	loaded time.Time
}

// Open connects to the database and checks the connection. dsn is a
// go-sql-driver DSN: user:pass@tcp(host:3307)/meny
func Open(ctx context.Context, dsn string, userID int) (*Client, error) {
	c, err := New(dsn, userID)
	if err != nil {
		return nil, err
	}
	if err := c.Ping(ctx); err != nil {
		c.Close()
		return nil, err
	}
	return c, nil
}

// Ping checks the connection and that the user exists.
func (c *Client) Ping(ctx context.Context) error {
	pctx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	var one int
	err := c.DB.QueryRowContext(pctx, `SELECT 1 FROM users WHERE id = ?`, c.UserID).Scan(&one)
	if errors.Is(err, sql.ErrNoRows) {
		return fmt.Errorf("meny database: no user %d", c.UserID)
	}
	if err != nil {
		return fmt.Errorf("meny database: %w", err)
	}
	return nil
}

// New prepares a client without connecting; the first query connects.
func New(dsn string, userID int) (*Client, error) {
	cfg, err := mysql.ParseDSN(dsn)
	if err != nil {
		return nil, fmt.Errorf("meny database dsn: %w", err)
	}
	cfg.ParseTime = true
	if cfg.Params == nil {
		cfg.Params = map[string]string{}
	}
	cfg.Params["charset"] = "utf8mb4"
	db, err := sql.Open("mysql", cfg.FormatDSN())
	if err != nil {
		return nil, err
	}
	db.SetMaxOpenConns(4)
	db.SetConnMaxLifetime(30 * time.Minute)
	return &Client{DB: db, UserID: userID}, nil
}

// Close closes the connection pool.
func (c *Client) Close() error { return c.DB.Close() }

// --- foods -----------------------------------------------------------------

// Foods lists every product with nutrition (the user's corrections
// applied) and the user's own foods. Kept in memory for a few hours.
func (c *Client) Foods(ctx context.Context) ([]Food, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.foods != nil && time.Since(c.loaded) < foodsTTL {
		return c.foods, nil
	}
	rows, err := c.DB.QueryContext(ctx, `
		SELECT p.doc_id, COALESCE(p.title,''), COALESCE(p.subtitle,''), COALESCE(p.category_name,''), COALESCE(p.weight_kg,0),
			COALESCE(o.calories_kcal, p.calories_kcal), COALESCE(o.protein_g, p.protein_g, 0), COALESCE(o.fat_g, p.fat_g, 0),
			COALESCE(o.carbs_g, p.carbs_g, 0), COALESCE(o.fiber_g, p.fiber_g, 0),
			CONCAT_WS(',', IF(COALESCE(o.protein_g, p.protein_g) IS NULL, 'protein_g', NULL),
				IF(COALESCE(o.fat_g, p.fat_g) IS NULL, 'fat_g', NULL), IF(COALESCE(o.carbs_g, p.carbs_g) IS NULL, 'carbs_g', NULL),
				IF(COALESCE(o.fiber_g, p.fiber_g) IS NULL, 'fiber_g', NULL))
		FROM products p
		LEFT JOIN user_product_overrides o ON o.doc_id = p.doc_id AND o.user_id = ?
		WHERE p.is_active = 1 AND p.is_hidden = 0 AND COALESCE(o.calories_kcal, p.calories_kcal) IS NOT NULL`, c.UserID)
	if err != nil {
		return nil, err
	}
	var foods []Food
	for rows.Next() {
		var f Food
		var kg float64
		var notListed string
		if err := rows.Scan(&f.DocID, &f.Title, &f.Subtitle, &f.Category, &kg,
			&f.Per100.Kcal, &f.Per100.Protein, &f.Per100.Fat, &f.Per100.Carbs, &f.Per100.Fiber, &notListed); err != nil {
			rows.Close()
			return nil, err
		}
		f.WeightG = kg * 1000
		if notListed != "" {
			f.NotListed = strings.Split(notListed, ",")
		}
		foods = append(foods, f)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return nil, err
	}
	custom, err := c.customFoods(ctx)
	if err != nil {
		return nil, err
	}
	foods = append(foods, custom...)
	for i := range foods {
		foods[i].title = match.Normalize(foods[i].Title)
		foods[i].search = match.Normalize(foods[i].Title + " " + foods[i].Subtitle)
	}
	c.foods, c.loaded = foods, time.Now()
	return foods, nil
}

func (c *Client) customFoods(ctx context.Context) ([]Food, error) {
	rows, err := c.DB.QueryContext(ctx, `
		SELECT id, name, COALESCE(subtitle,''), COALESCE(calories_kcal,0), COALESCE(protein_g,0), COALESCE(fat_g,0),
			COALESCE(carbs_g,0), COALESCE(fiber_g,0),
			CONCAT_WS(',', IF(protein_g IS NULL, 'protein_g', NULL), IF(fat_g IS NULL, 'fat_g', NULL),
				IF(carbs_g IS NULL, 'carbs_g', NULL), IF(fiber_g IS NULL, 'fiber_g', NULL))
		FROM user_products WHERE user_id = ?`, c.UserID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []Food
	for rows.Next() {
		var f Food
		var id int64
		var notListed string
		if err := rows.Scan(&id, &f.Title, &f.Subtitle, &f.Per100.Kcal, &f.Per100.Protein, &f.Per100.Fat,
			&f.Per100.Carbs, &f.Per100.Fiber, &notListed); err != nil {
			return nil, err
		}
		if notListed != "" {
			f.NotListed = strings.Split(notListed, ",")
		}
		f.DocID, f.Custom = customPrefix+strconv.FormatInt(id, 10), true
		out = append(out, f)
	}
	return out, rows.Err()
}

// forget drops the cached food list (after the user's foods change).
func (c *Client) forget() {
	c.mu.Lock()
	c.foods = nil
	c.mu.Unlock()
}

// SearchFoods finds foods for words such as "gul løk" or "kremfløte".
// Every word must start a word of the title or subtitle, or end one: food
// names are compounds ("melk" finds "Lettmelk", "pølser" "Grillpølser").
// The plain item ranks first: the user's own foods, then the title being
// the words ("Gul løk" before "Løkringer"), then by how each word sits in
// the title: the word itself, then the end of a compound (the thing
// itself: "lettmelk" is milk), then the start of one ("melkesjokolade" is
// chocolate); then shorter titles.
func (c *Client) SearchFoods(ctx context.Context, query string, limit int) ([]Food, error) {
	foods, err := c.Foods(ctx)
	if err != nil {
		return nil, err
	}
	q := match.Normalize(query)
	words := strings.Fields(q)
	if len(words) == 0 {
		return nil, nil
	}
	type scored struct {
		f     Food
		score int
	}
	var hits []scored
	for _, f := range foods {
		if !allWordsIn(f.search, words) {
			continue
		}
		s := wordFit(f.title, words)
		switch {
		case f.title == q:
			s += 1000
		case strings.HasPrefix(f.title, q+" ") && !hasLetter(strings.TrimPrefix(f.title, q+" ")):
			s += 500 // "Kremfløte 37%", not "Melk Kondensert"
		}
		if sameWords(f.title, words) {
			s += 400 // "løk gul" for "gul løk"
		}
		if f.Custom {
			s += 2000
		}
		if f.PieceG() > 0 {
			s += 20 // loose produce: the plain item
		}
		// Extra words make it something more than the food ("Melk m/vanilje").
		if extra := len(strings.Fields(f.title)) - len(words); extra > 0 {
			s -= extra * 15
		}
		s -= len([]rune(f.Title)) * 3
		hits = append(hits, scored{f, s})
	}
	sort.SliceStable(hits, func(i, j int) bool { return hits[i].score > hits[j].score })
	if limit <= 0 {
		limit = 10
	}
	var out []Food
	for _, h := range hits {
		if len(out) == limit {
			break
		}
		out = append(out, h.f)
	}
	return out, nil
}

// Food returns one food by doc id (custom:<id> for the user's own).
func (c *Client) Food(ctx context.Context, docID string) (Food, error) {
	foods, err := c.Foods(ctx)
	if err != nil {
		return Food{}, err
	}
	for _, f := range foods {
		if f.DocID == docID {
			return f, nil
		}
	}
	return Food{}, fmt.Errorf("food %q: %w", docID, ErrNotFound)
}

// SaveCustomFood stores one of the user's own foods (nutrition per 100 g),
// or updates the one with the same name.
func (c *Client) SaveCustomFood(ctx context.Context, name string, per100 Macros) (Food, error) {
	name = strings.TrimSpace(name)
	if name == "" {
		return Food{}, errors.New("name is required")
	}
	var id int64
	err := c.DB.QueryRowContext(ctx, `SELECT id FROM user_products WHERE user_id = ? AND name = ? LIMIT 1`, c.UserID, name).Scan(&id)
	switch {
	case errors.Is(err, sql.ErrNoRows):
		res, err := c.DB.ExecContext(ctx, `
			INSERT INTO user_products (user_id, name, unit, calories_kcal, protein_g, fat_g, carbs_g, fiber_g)
			VALUES (?, ?, 'g', ?, ?, ?, ?, ?)`,
			c.UserID, name, per100.Kcal, per100.Protein, per100.Fat, per100.Carbs, per100.Fiber)
		if err != nil {
			return Food{}, err
		}
		if id, err = res.LastInsertId(); err != nil {
			return Food{}, err
		}
	case err != nil:
		return Food{}, err
	default:
		if _, err := c.DB.ExecContext(ctx, `
			UPDATE user_products SET calories_kcal = ?, protein_g = ?, fat_g = ?, carbs_g = ?, fiber_g = ?
			WHERE id = ? AND user_id = ?`,
			per100.Kcal, per100.Protein, per100.Fat, per100.Carbs, per100.Fiber, id, c.UserID); err != nil {
			return Food{}, err
		}
	}
	c.forget()
	return Food{DocID: customPrefix + strconv.FormatInt(id, 10), Title: name, Per100: per100, Custom: true}, nil
}

func hasLetter(s string) bool {
	return strings.IndexFunc(s, unicode.IsLetter) >= 0
}

// wordFit scores how the words sit in a title: per word, 60 for a word of
// the title, 40 for the end of a compound, 20 for the start of one.
func wordFit(title string, words []string) int {
	tw := strings.Fields(title)
	s := 0
	for _, w := range words {
		best := 0
		for _, f := range forms(w) {
			for _, t := range tw {
				switch {
				case t == f:
					best = max(best, 60)
				case len([]rune(f)) >= 4 && strings.HasSuffix(t, f):
					best = max(best, 40)
				case strings.HasPrefix(t, f):
					best = max(best, 20)
				}
			}
		}
		s += best
	}
	return s
}

// forms is a word and, for a plural, its stems: "pølser", "pøls", "pølse".
func forms(w string) []string {
	out := []string{w}
	for _, end := range []string{"er", "r", "e"} {
		if s := strings.TrimSuffix(w, end); s != w && len([]rune(s)) >= 3 {
			out = append(out, s)
		}
	}
	return out
}

// allWordsIn: every word starts or ends a word of text ("melk" in
// "lettmelk"); a plural word also as its stem ("pølser" in "grillpølse").
func allWordsIn(text string, words []string) bool {
	tw := strings.Fields(text)
	for _, w := range words {
		ok := slices.ContainsFunc(tw, func(t string) bool {
			return slices.ContainsFunc(forms(w), func(f string) bool {
				return strings.HasPrefix(t, f) || (len([]rune(f)) >= 4 && strings.HasSuffix(t, f))
			})
		})
		if !ok {
			return false
		}
	}
	return true
}

func allWordsStart(text string, words []string) bool {
	tw := strings.Fields(text)
	for _, w := range words {
		if !slices.ContainsFunc(tw, func(t string) bool { return strings.HasPrefix(t, w) }) {
			return false
		}
	}
	return true
}

// sameWords: text is exactly the words, in any order.
func sameWords(text string, words []string) bool {
	tw := strings.Fields(text)
	if len(tw) != len(words) {
		return false
	}
	a, b := slices.Clone(tw), slices.Clone(words)
	slices.Sort(a)
	slices.Sort(b)
	return slices.Equal(a, b)
}

// --- recipes ---------------------------------------------------------------

// Recipes lists the user's recipes with their ingredients, the last
// changed first.
func (c *Client) Recipes(ctx context.Context) ([]Recipe, error) {
	rows, err := c.DB.QueryContext(ctx, `
		SELECT id, name, portions, updated_at FROM recipes WHERE user_id = ? ORDER BY updated_at DESC, id DESC`, c.UserID)
	if err != nil {
		return nil, err
	}
	var recipes []Recipe
	byID := map[int]int{}
	for rows.Next() {
		var r Recipe
		var updated sql.NullTime
		if err := rows.Scan(&r.ID, &r.Name, &r.Portions, &updated); err != nil {
			rows.Close()
			return nil, err
		}
		r.Updated = updated.Time
		r.Items = []Item{}
		byID[r.ID] = len(recipes)
		recipes = append(recipes, r)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return nil, err
	}
	if len(recipes) == 0 {
		return recipes, nil
	}
	items, err := c.DB.QueryContext(ctx, `
		SELECT ri.recipe_id, ri.id, ri.doc_id, COALESCE(ri.product_name,''), ri.grams,
			COALESCE(ri.calories_kcal,0), COALESCE(ri.protein_g,0), COALESCE(ri.fat_g,0), COALESCE(ri.carbs_g,0), COALESCE(ri.fiber_g,0)
		FROM recipe_items ri JOIN recipes r ON r.id = ri.recipe_id
		WHERE r.user_id = ? ORDER BY ri.id`, c.UserID)
	if err != nil {
		return nil, err
	}
	defer items.Close()
	for items.Next() {
		var rid int
		var it Item
		if err := items.Scan(&rid, &it.ID, &it.DocID, &it.Name, &it.Grams,
			&it.Per100.Kcal, &it.Per100.Protein, &it.Per100.Fat, &it.Per100.Carbs, &it.Per100.Fiber); err != nil {
			return nil, err
		}
		if i, ok := byID[rid]; ok {
			recipes[i].Items = append(recipes[i].Items, it)
		}
	}
	return recipes, items.Err()
}

// Recipe finds a recipe by id or name (exact, the same words in another
// order, or a part of the name). An empty ref is the last changed recipe:
// the one being cooked.
func (c *Client) Recipe(ctx context.Context, ref string) (Recipe, error) {
	recipes, err := c.Recipes(ctx)
	if err != nil {
		return Recipe{}, err
	}
	ref = strings.TrimSpace(ref)
	if ref == "" {
		if len(recipes) == 0 {
			return Recipe{}, fmt.Errorf("no recipes yet: %w", ErrNotFound)
		}
		return recipes[0], nil
	}
	if id, err := strconv.Atoi(ref); err == nil {
		for _, r := range recipes {
			if r.ID == id {
				return r, nil
			}
		}
	}
	q := match.Normalize(ref)
	words := strings.Fields(q)
	for _, test := range []func(string) bool{
		func(n string) bool { return n == q },
		func(n string) bool { return sameWords(n, words) },
		func(n string) bool { return strings.Contains(n, q) },
		func(n string) bool { return allWordsStart(n, words) },
	} {
		for _, r := range recipes {
			if test(match.Normalize(r.Name)) {
				return r, nil
			}
		}
	}
	return Recipe{}, fmt.Errorf("recipe %q: %w", ref, ErrNotFound)
}

// CreateRecipe starts a recipe.
func (c *Client) CreateRecipe(ctx context.Context, name string, portions float64) (Recipe, error) {
	name = strings.TrimSpace(name)
	if name == "" {
		return Recipe{}, errors.New("name is required")
	}
	if portions <= 0 {
		portions = 1
	}
	res, err := c.DB.ExecContext(ctx, `INSERT INTO recipes (user_id, name, portions) VALUES (?, ?, ?)`, c.UserID, name, portions)
	if err != nil {
		return Recipe{}, err
	}
	id, err := res.LastInsertId()
	if err != nil {
		return Recipe{}, err
	}
	return c.Recipe(ctx, strconv.FormatInt(id, 10))
}

// UpdateRecipe renames a recipe or changes its portions (empty or 0: as is).
func (c *Client) UpdateRecipe(ctx context.Context, id int, name string, portions float64) error {
	r, err := c.Recipe(ctx, strconv.Itoa(id))
	if err != nil {
		return err
	}
	if strings.TrimSpace(name) != "" {
		r.Name = strings.TrimSpace(name)
	}
	if portions > 0 {
		r.Portions = portions
	}
	_, err = c.DB.ExecContext(ctx, `UPDATE recipes SET name = ?, portions = ?, updated_at = CURRENT_TIMESTAMP WHERE id = ? AND user_id = ?`,
		r.Name, r.Portions, id, c.UserID)
	return err
}

// DeleteRecipe deletes a recipe and its ingredients. Diary entries made
// from it stay, with their name and nutrition, no longer linked to it.
func (c *Client) DeleteRecipe(ctx context.Context, id int) error {
	if err := c.own(ctx, id); err != nil {
		return err
	}
	if _, err := c.DB.ExecContext(ctx, `UPDATE diet_entries SET recipe_id = NULL WHERE recipe_id = ? AND user_id = ?`, id, c.UserID); err != nil {
		return err
	}
	res, err := c.DB.ExecContext(ctx, `DELETE FROM recipes WHERE id = ? AND user_id = ?`, id, c.UserID)
	if err != nil {
		return err
	}
	if n, _ := res.RowsAffected(); n == 0 {
		return fmt.Errorf("recipe %d: %w", id, ErrNotFound)
	}
	return nil
}

// AddItem adds grams of a food to a recipe. The same food again adds to
// that ingredient (a second onion), so a recipe can be built step by step.
func (c *Client) AddItem(ctx context.Context, recipeID int, f Food, grams float64) (Item, error) {
	if grams <= 0 {
		return Item{}, errors.New("grams must be positive")
	}
	if err := c.own(ctx, recipeID); err != nil {
		return Item{}, err
	}
	name := f.Title
	if f.Subtitle != "" && !f.Custom {
		name = f.Title + " " + f.Subtitle
	}
	it := Item{DocID: f.DocID, Name: name, Grams: grams, Per100: f.Per100}
	var id int
	var have float64
	err := c.DB.QueryRowContext(ctx, `SELECT id, grams FROM recipe_items WHERE recipe_id = ? AND doc_id = ? ORDER BY id LIMIT 1`,
		recipeID, f.DocID).Scan(&id, &have)
	switch {
	case errors.Is(err, sql.ErrNoRows):
		res, err := c.DB.ExecContext(ctx, `
			INSERT INTO recipe_items (recipe_id, doc_id, product_name, grams, calories_kcal, protein_g, fat_g, carbs_g, fiber_g)
			VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?)`,
			recipeID, f.DocID, name, grams, f.Per100.Kcal, f.Per100.Protein, f.Per100.Fat, f.Per100.Carbs, f.Per100.Fiber)
		if err != nil {
			return Item{}, err
		}
		id64, err := res.LastInsertId()
		if err != nil {
			return Item{}, err
		}
		it.ID = int(id64)
	case err != nil:
		return Item{}, err
	default:
		it.ID, it.Grams = id, have+grams
		if _, err := c.DB.ExecContext(ctx, `UPDATE recipe_items SET grams = ? WHERE id = ?`, it.Grams, id); err != nil {
			return Item{}, err
		}
	}
	return it, c.touch(ctx, recipeID)
}

// SetItemGrams changes an ingredient's amount; 0 removes it.
func (c *Client) SetItemGrams(ctx context.Context, recipeID, itemID int, grams float64) error {
	if err := c.own(ctx, recipeID); err != nil {
		return err
	}
	var res sql.Result
	var err error
	if grams <= 0 {
		res, err = c.DB.ExecContext(ctx, `DELETE FROM recipe_items WHERE id = ? AND recipe_id = ?`, itemID, recipeID)
	} else {
		res, err = c.DB.ExecContext(ctx, `UPDATE recipe_items SET grams = ? WHERE id = ? AND recipe_id = ?`, grams, itemID, recipeID)
	}
	if err != nil {
		return err
	}
	if n, _ := res.RowsAffected(); n == 0 && grams <= 0 {
		return fmt.Errorf("ingredient %d: %w", itemID, ErrNotFound)
	}
	return c.touch(ctx, recipeID)
}

// FindItem finds a recipe's ingredient by id or name.
func (r Recipe) FindItem(ref string) (Item, bool) {
	ref = strings.TrimSpace(ref)
	if id, err := strconv.Atoi(ref); err == nil {
		for _, it := range r.Items {
			if it.ID == id {
				return it, true
			}
		}
	}
	q := match.Normalize(ref)
	words := strings.Fields(q)
	for _, test := range []func(string) bool{
		func(n string) bool { return n == q },
		func(n string) bool { return strings.HasPrefix(n, q) },
		func(n string) bool { return allWordsStart(n, words) },
	} {
		for _, it := range r.Items {
			if test(match.Normalize(it.Name)) {
				return it, true
			}
		}
	}
	return Item{}, false
}

func (c *Client) own(ctx context.Context, recipeID int) error {
	var owner int
	err := c.DB.QueryRowContext(ctx, `SELECT user_id FROM recipes WHERE id = ?`, recipeID).Scan(&owner)
	if errors.Is(err, sql.ErrNoRows) || (err == nil && owner != c.UserID) {
		return fmt.Errorf("recipe %d: %w", recipeID, ErrNotFound)
	}
	return err
}

func (c *Client) touch(ctx context.Context, recipeID int) error {
	_, err := c.DB.ExecContext(ctx, `UPDATE recipes SET updated_at = CURRENT_TIMESTAMP WHERE id = ?`, recipeID)
	return err
}

// --- diary -----------------------------------------------------------------

// Day returns the diary entries for a date (YYYY-MM-DD), their sum and the
// user's calorie goal.
func (c *Client) Day(ctx context.Context, date string) ([]Entry, Macros, int, error) {
	var goal int
	if err := c.DB.QueryRowContext(ctx, `SELECT calorie_goal FROM users WHERE id = ?`, c.UserID).Scan(&goal); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return nil, Macros{}, 0, fmt.Errorf("meny user %d: %w", c.UserID, ErrNotFound)
		}
		return nil, Macros{}, 0, err
	}
	rows, err := c.DB.QueryContext(ctx, `
		SELECT id, DATE_FORMAT(entry_date, '%Y-%m-%d'), source, COALESCE(doc_id,''), COALESCE(recipe_id,0), COALESCE(label,''),
			amount, calories_kcal, protein_g, fat_g, carbs_g, fiber_g
		FROM diet_entries WHERE user_id = ? AND entry_date = ? ORDER BY id`, c.UserID, date)
	if err != nil {
		return nil, Macros{}, 0, err
	}
	defer rows.Close()
	entries := []Entry{}
	var sum Macros
	for rows.Next() {
		var e Entry
		if err := rows.Scan(&e.ID, &e.Date, &e.Source, &e.DocID, &e.RecipeID, &e.Label, &e.Amount,
			&e.Kcal, &e.Protein, &e.Fat, &e.Carbs, &e.Fiber); err != nil {
			return nil, Macros{}, 0, err
		}
		sum = sum.Add(e.Macros)
		entries = append(entries, e)
	}
	return entries, sum, goal, rows.Err()
}

// LogRecipe writes portions of a recipe to the diary. A one-off meal (a
// breakfast put together once) is written on its own, named with its
// ingredients, so the recipe can be deleted afterwards.
func (c *Client) LogRecipe(ctx context.Context, date string, r Recipe, portions float64, oneOff bool) (Entry, error) {
	if portions <= 0 {
		return Entry{}, errors.New("portions must be positive")
	}
	per := r.Portions
	if per <= 0 {
		per = 1
	}
	e := Entry{Date: date, Source: "recipe", RecipeID: r.ID, Label: r.Name, Amount: portions, Macros: r.Total().Scale(portions / per)}
	var recipeID any = r.ID
	if oneOff {
		recipeID, e.RecipeID, e.Label = nil, 0, mealLabel(r)
	}
	res, err := c.DB.ExecContext(ctx, `
		INSERT INTO diet_entries (user_id, entry_date, source, recipe_id, label, amount, calories_kcal, protein_g, fat_g, carbs_g, fiber_g)
		VALUES (?, ?, 'recipe', ?, ?, ?, ?, ?, ?, ?, ?)`,
		c.UserID, date, recipeID, e.Label, portions, e.Kcal, e.Protein, e.Fat, e.Carbs, e.Fiber)
	if err != nil {
		return Entry{}, err
	}
	id, err := res.LastInsertId()
	e.ID = int(id)
	return e, err
}

// mealLabel is "Frokost: Havregryn, Lettmelk, Banan", at most 255 letters
// (the diary's label).
func mealLabel(r Recipe) string {
	var names []string
	for _, it := range r.Items {
		n := it.Name
		if f := strings.Fields(n); len(f) > 3 {
			n = strings.Join(f[:3], " ")
		}
		names = append(names, n)
	}
	label := r.Name
	if len(names) > 0 {
		label += ": " + strings.Join(names, ", ")
	}
	if rs := []rune(label); len(rs) > 255 {
		label = string(rs[:254]) + "…"
	}
	return label
}

// LogFood writes grams of a food to the diary.
func (c *Client) LogFood(ctx context.Context, date string, f Food, grams float64) (Entry, error) {
	if grams <= 0 {
		return Entry{}, errors.New("grams must be positive")
	}
	e := Entry{Date: date, Source: "product", DocID: f.DocID, Label: f.Title, Amount: grams, Macros: f.Per100.Scale(grams / 100)}
	res, err := c.DB.ExecContext(ctx, `
		INSERT INTO diet_entries (user_id, entry_date, source, doc_id, label, amount, calories_kcal, protein_g, fat_g, carbs_g, fiber_g)
		VALUES (?, ?, 'product', ?, ?, ?, ?, ?, ?, ?, ?)`,
		c.UserID, date, f.DocID, f.Title, grams, e.Kcal, e.Protein, e.Fat, e.Carbs, e.Fiber)
	if err != nil {
		return Entry{}, err
	}
	id, err := res.LastInsertId()
	e.ID = int(id)
	return e, err
}

// DeleteEntry removes a diary entry.
func (c *Client) DeleteEntry(ctx context.Context, id int) error {
	res, err := c.DB.ExecContext(ctx, `DELETE FROM diet_entries WHERE id = ? AND user_id = ?`, id, c.UserID)
	if err != nil {
		return err
	}
	if n, _ := res.RowsAffected(); n == 0 {
		return fmt.Errorf("diary entry %d: %w", id, ErrNotFound)
	}
	return nil
}

// --- nutrition fixes -------------------------------------------------------

// Nutrients are values per 100 g to set; nil leaves one as it is.
type Nutrients struct {
	Kcal    *float64 `json:"kcal,omitempty"`
	Protein *float64 `json:"protein_g,omitempty"`
	Fat     *float64 `json:"fat_g,omitempty"`
	Carbs   *float64 `json:"carbs_g,omitempty"`
	Fiber   *float64 `json:"fiber_g,omitempty"`
}

// fields pairs each column with its value and the Macros field it changes.
func (n Nutrients) fields() []nutrientField {
	all := []nutrientField{
		{"calories_kcal", n.Kcal, func(m *Macros) *float64 { return &m.Kcal }},
		{"protein_g", n.Protein, func(m *Macros) *float64 { return &m.Protein }},
		{"fat_g", n.Fat, func(m *Macros) *float64 { return &m.Fat }},
		{"carbs_g", n.Carbs, func(m *Macros) *float64 { return &m.Carbs }},
		{"fiber_g", n.Fiber, func(m *Macros) *float64 { return &m.Fiber }},
	}
	var out []nutrientField
	for _, f := range all {
		if f.value != nil {
			out = append(out, f)
		}
	}
	return out
}

type nutrientField struct {
	column string
	value  *float64
	of     func(*Macros) *float64
}

// Fixed is what SetNutrition changed besides the food itself.
type Fixed struct {
	Food           Food `json:"food"`
	RecipeItems    int  `json:"recipe_ingredients_updated"`
	DiaryEntries   int  `json:"diary_entries_updated"`
	DiaryDaysCount int  `json:"diary_days_back"`
}

// fixDays is how far back diary entries get a fixed value.
const fixDays = 7

// SetNutrition corrects a food's nutrition per 100 g for this user, for a
// value the shop leaves out or gets wrong (no fiber listed for onions). It
// is stored as the user's override in meny-scrape (the user's own foods
// are changed directly), which the daily product scrape does not touch.
// The ingredients made from the food in the user's recipes, and the diary
// of the last week, get the new value too.
func (c *Client) SetNutrition(ctx context.Context, f Food, n Nutrients) (Fixed, error) {
	fields := n.fields()
	if len(fields) == 0 {
		return Fixed{}, errors.New("no nutrient given")
	}
	for _, fl := range fields {
		if *fl.value < 0 || (*fl.value > 100 && fl.column != "calories_kcal") || *fl.value > 900 {
			return Fixed{}, fmt.Errorf("%s %v per 100 g is not possible", fl.column, *fl.value)
		}
	}
	recipes, err := c.Recipes(ctx)
	if err != nil {
		return Fixed{}, err
	}
	tx, err := c.DB.BeginTx(ctx, nil)
	if err != nil {
		return Fixed{}, err
	}
	defer tx.Rollback()

	var sets []string
	var args []any
	if f.Custom {
		for _, fl := range fields {
			sets = append(sets, fl.column+" = ?")
			args = append(args, *fl.value)
		}
		args = append(args, strings.TrimPrefix(f.DocID, customPrefix), c.UserID)
		if _, err := tx.ExecContext(ctx, `UPDATE user_products SET `+strings.Join(sets, ", ")+` WHERE id = ? AND user_id = ?`, args...); err != nil {
			return Fixed{}, err
		}
	} else {
		// Only the given values; the others stay NULL, so the shop's
		// values keep counting (and keep updating) for them.
		cols := []string{"user_id", "doc_id"}
		marks := []string{"?", "?"}
		args = []any{c.UserID, f.DocID}
		for _, fl := range fields {
			cols = append(cols, fl.column)
			marks = append(marks, "?")
			args = append(args, *fl.value)
			sets = append(sets, fl.column+" = VALUES("+fl.column+")")
		}
		if _, err := tx.ExecContext(ctx, `INSERT INTO user_product_overrides (`+strings.Join(cols, ", ")+`) VALUES (`+
			strings.Join(marks, ", ")+`) ON DUPLICATE KEY UPDATE `+strings.Join(sets, ", "), args...); err != nil {
			return Fixed{}, err
		}
	}

	out := Fixed{DiaryDaysCount: fixDays}
	since := time.Now().AddDate(0, 0, -fixDays).Format("2006-01-02")
	for _, r := range recipes {
		per := r.Portions
		if per <= 0 {
			per = 1
		}
		for _, it := range r.Items {
			if it.DocID != f.DocID {
				continue
			}
			// The recipe's diary entries get the difference this
			// ingredient makes per portion.
			var diff Macros
			newPer100 := it.Per100
			var sets []string
			var args []any
			for _, fl := range fields {
				*fl.of(&diff) = (*fl.value - *fl.of(&it.Per100)) * it.Grams / 100 / per
				*fl.of(&newPer100) = *fl.value
				sets = append(sets, fl.column+" = ?")
				args = append(args, *fl.value)
			}
			if _, err := tx.ExecContext(ctx, `UPDATE recipe_items SET `+strings.Join(sets, ", ")+` WHERE id = ?`,
				append(args, it.ID)...); err != nil {
				return Fixed{}, err
			}
			out.RecipeItems++
			sets, args = nil, nil
			for _, fl := range fields {
				sets = append(sets, fl.column+" = GREATEST(0, "+fl.column+" + amount * ?)")
				args = append(args, *fl.of(&diff))
			}
			res, err := tx.ExecContext(ctx, `UPDATE diet_entries SET `+strings.Join(sets, ", ")+`
				WHERE user_id = ? AND source = 'recipe' AND recipe_id = ? AND entry_date >= ?`,
				append(args, c.UserID, r.ID, since)...)
			if err != nil {
				return Fixed{}, err
			}
			n, _ := res.RowsAffected()
			out.DiaryEntries += int(n)
		}
	}
	// The food logged on its own: amount is grams.
	sets, args = nil, nil
	for _, fl := range fields {
		sets = append(sets, fl.column+" = amount * ? / 100")
		args = append(args, *fl.value)
	}
	res, err := tx.ExecContext(ctx, `UPDATE diet_entries SET `+strings.Join(sets, ", ")+`
		WHERE user_id = ? AND source = 'product' AND doc_id = ? AND entry_date >= ?`,
		append(args, c.UserID, f.DocID, since)...)
	if err != nil {
		return Fixed{}, err
	}
	n2, _ := res.RowsAffected()
	out.DiaryEntries += int(n2)
	if err := tx.Commit(); err != nil {
		return Fixed{}, err
	}
	c.forget()
	out.Food, err = c.Food(ctx, f.DocID)
	return out, err
}
