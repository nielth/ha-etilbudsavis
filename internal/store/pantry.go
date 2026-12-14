package store

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"strings"
	"time"

	"ha-etilbudsavis/internal/match"
)

// Product is something the user buys, likes, stocks or cooks with.
type Product struct {
	ID       int64      `json:"id"`
	Name     string     `json:"name"`
	Slug     string     `json:"slug"`
	Category string     `json:"category,omitempty"`
	Rule     match.Rule `json:"match"`
	// TargetPrice in kr per Rule.Base: at or below it is always a buy.
	TargetPrice float64 `json:"target_price,omitempty"`
	// Watch: announce good deals for this product.
	Watch bool `json:"watch"`
	// Rating: -2 hate, -1 dislike, 0 neutral, 1 like, 2 love.
	Rating int    `json:"rating"`
	Notes  string `json:"notes,omitempty"`
	// Stock is kept in StockUnit (g, kg, ml, l, stk, pk ...).
	StockUnit       string    `json:"stock_unit"`
	MinStock        float64   `json:"min_stock,omitempty"`
	TargetStock     float64   `json:"target_stock,omitempty"`
	DefaultLocation string    `json:"default_location,omitempty"`
	ShelfLifeDays   int       `json:"shelf_life_days,omitempty"`
	CreatedAt       time.Time `json:"created_at"`
	UpdatedAt       time.Time `json:"updated_at"`
}

const productCols = `id, name, slug, category, rule_json, target_price, watch, rating, notes, stock_unit, min_stock, target_stock,
	default_location, shelf_life_days, created_at, updated_at`

func scanProduct(sc interface{ Scan(...any) error }) (Product, error) {
	var p Product
	var rule string
	var watch int
	var created, updated int64
	err := sc.Scan(&p.ID, &p.Name, &p.Slug, &p.Category, &rule, &p.TargetPrice, &watch, &p.Rating, &p.Notes, &p.StockUnit,
		&p.MinStock, &p.TargetStock, &p.DefaultLocation, &p.ShelfLifeDays, &created, &updated)
	if err != nil {
		return p, err
	}
	p.Watch = watch == 1
	p.CreatedAt, p.UpdatedAt = fromUnix(created), fromUnix(updated)
	err = json.Unmarshal([]byte(rule), &p.Rule)
	return p, err
}

// SaveProduct inserts (ID 0) or updates a product.
func (s *Store) SaveProduct(ctx context.Context, p *Product, now time.Time) error {
	if p.Slug == "" {
		p.Slug = match.Slug(p.Name)
	}
	p.UpdatedAt = now
	if p.ID == 0 {
		p.CreatedAt = now
		res, err := s.db.ExecContext(ctx, `INSERT INTO products(name, slug, category, rule_json, target_price, watch, rating, notes, stock_unit,
			min_stock, target_stock, default_location, shelf_life_days, created_at, updated_at) VALUES(?,?,?,?,?,?,?,?,?,?,?,?,?,?,?)`,
			p.Name, p.Slug, p.Category, mustJSON(p.Rule), p.TargetPrice, b2i(p.Watch), p.Rating, p.Notes, p.StockUnit,
			p.MinStock, p.TargetStock, p.DefaultLocation, p.ShelfLifeDays, now.Unix(), now.Unix())
		if err != nil {
			return err
		}
		p.ID, err = res.LastInsertId()
		return err
	}
	_, err := s.db.ExecContext(ctx, `UPDATE products SET name=?, slug=?, category=?, rule_json=?, target_price=?, watch=?, rating=?, notes=?,
		stock_unit=?, min_stock=?, target_stock=?, default_location=?, shelf_life_days=?, updated_at=? WHERE id=?`,
		p.Name, p.Slug, p.Category, mustJSON(p.Rule), p.TargetPrice, b2i(p.Watch), p.Rating, p.Notes, p.StockUnit,
		p.MinStock, p.TargetStock, p.DefaultLocation, p.ShelfLifeDays, now.Unix(), p.ID)
	return err
}

func (s *Store) Products(ctx context.Context) ([]Product, error) {
	rows, err := s.db.QueryContext(ctx, `SELECT `+productCols+` FROM products ORDER BY category, name`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []Product
	for rows.Next() {
		p, err := scanProduct(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, p)
	}
	return out, rows.Err()
}

func (s *Store) GetProduct(ctx context.Context, id int64) (Product, error) {
	p, err := scanProduct(s.db.QueryRowContext(ctx, `SELECT `+productCols+` FROM products WHERE id=?`, id))
	if errors.Is(err, sql.ErrNoRows) {
		return p, ErrNotFound
	}
	return p, err
}

// FindProduct looks a product up by exact name or slug.
func (s *Store) FindProduct(ctx context.Context, nameOrSlug string) (Product, error) {
	p, err := scanProduct(s.db.QueryRowContext(ctx, `SELECT `+productCols+` FROM products WHERE name = ? COLLATE NOCASE OR slug = ?`,
		strings.TrimSpace(nameOrSlug), match.Slug(nameOrSlug)))
	if errors.Is(err, sql.ErrNoRows) {
		return p, ErrNotFound
	}
	return p, err
}

func (s *Store) DeleteProduct(ctx context.Context, id int64) error {
	res, err := s.db.ExecContext(ctx, `DELETE FROM products WHERE id=?`, id)
	if err != nil {
		return err
	}
	if n, _ := res.RowsAffected(); n == 0 {
		return ErrNotFound
	}
	return nil
}

// --- inventory -------------------------------------------------------------

type Lot struct {
	ID         int64      `json:"id"`
	ProductID  int64      `json:"product_id"`
	Quantity   float64    `json:"quantity"`
	Location   string     `json:"location,omitempty"`
	BestBefore *time.Time `json:"best_before,omitempty"`
	AddedAt    time.Time  `json:"added_at"`
	Note       string     `json:"note,omitempty"`
}

func (s *Store) AddLot(ctx context.Context, l *Lot) error {
	res, err := s.db.ExecContext(ctx, `INSERT INTO inventory_lots(product_id, quantity, location, best_before, added_at, note) VALUES(?,?,?,?,?,?)`,
		l.ProductID, l.Quantity, l.Location, nullUnix(l.BestBefore), l.AddedAt.Unix(), l.Note)
	if err != nil {
		return err
	}
	l.ID, err = res.LastInsertId()
	return err
}

func (s *Store) UpdateLot(ctx context.Context, l Lot) error {
	_, err := s.db.ExecContext(ctx, `UPDATE inventory_lots SET quantity=?, location=?, best_before=?, note=? WHERE id=?`,
		l.Quantity, l.Location, nullUnix(l.BestBefore), l.Note, l.ID)
	return err
}

func (s *Store) DeleteLot(ctx context.Context, id int64) error {
	_, err := s.db.ExecContext(ctx, `DELETE FROM inventory_lots WHERE id=?`, id)
	return err
}

// Lots returns lots, oldest expiry first (no date last). productID 0: all.
func (s *Store) Lots(ctx context.Context, productID int64) ([]Lot, error) {
	q := `SELECT id, product_id, quantity, location, best_before, added_at, note FROM inventory_lots`
	var args []any
	if productID != 0 {
		q += ` WHERE product_id=?`
		args = append(args, productID)
	}
	q += ` ORDER BY best_before IS NULL, best_before, added_at`
	rows, err := s.db.QueryContext(ctx, q, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []Lot
	for rows.Next() {
		var l Lot
		var bb sql.NullInt64
		var added int64
		if err := rows.Scan(&l.ID, &l.ProductID, &l.Quantity, &l.Location, &bb, &added, &l.Note); err != nil {
			return nil, err
		}
		l.BestBefore, l.AddedAt = fromNullUnix(bb), fromUnix(added)
		out = append(out, l)
	}
	return out, rows.Err()
}

// --- recipes ---------------------------------------------------------------

type Ingredient struct {
	ID        int64   `json:"id,omitempty"`
	ProductID int64   `json:"product_id,omitempty"`
	Name      string  `json:"name"`
	Quantity  float64 `json:"quantity,omitempty"`
	Unit      string  `json:"unit,omitempty"`
	Optional  bool    `json:"optional,omitempty"`
	Note      string  `json:"note,omitempty"`
}

type Recipe struct {
	ID           int64        `json:"id"`
	Name         string       `json:"name"`
	Servings     int          `json:"servings,omitempty"`
	Tags         []string     `json:"tags,omitempty"`
	Source       string       `json:"source,omitempty"`
	Instructions string       `json:"instructions,omitempty"`
	Notes        string       `json:"notes,omitempty"`
	Rating       int          `json:"rating"`
	LastCooked   *time.Time   `json:"last_cooked,omitempty"`
	Ingredients  []Ingredient `json:"ingredients"`
	CreatedAt    time.Time    `json:"created_at"`
	UpdatedAt    time.Time    `json:"updated_at"`
}

// SaveRecipe inserts or updates a recipe and replaces its ingredients.
func (s *Store) SaveRecipe(ctx context.Context, r *Recipe, now time.Time) error {
	if r.Tags == nil {
		r.Tags = []string{}
	}
	r.UpdatedAt = now
	return s.Tx(ctx, func(tx *sql.Tx) error {
		if r.ID == 0 {
			r.CreatedAt = now
			res, err := tx.ExecContext(ctx, `INSERT INTO recipes(name, servings, tags_json, source, instructions, notes, rating, last_cooked, created_at, updated_at)
				VALUES(?,?,?,?,?,?,?,?,?,?)`, r.Name, r.Servings, mustJSON(r.Tags), r.Source, r.Instructions, r.Notes, r.Rating,
				nullUnix(r.LastCooked), now.Unix(), now.Unix())
			if err != nil {
				return err
			}
			if r.ID, err = res.LastInsertId(); err != nil {
				return err
			}
		} else {
			if _, err := tx.ExecContext(ctx, `UPDATE recipes SET name=?, servings=?, tags_json=?, source=?, instructions=?, notes=?, rating=?,
				last_cooked=?, updated_at=? WHERE id=?`, r.Name, r.Servings, mustJSON(r.Tags), r.Source, r.Instructions, r.Notes, r.Rating,
				nullUnix(r.LastCooked), now.Unix(), r.ID); err != nil {
				return err
			}
			if _, err := tx.ExecContext(ctx, `DELETE FROM recipe_ingredients WHERE recipe_id=?`, r.ID); err != nil {
				return err
			}
		}
		for i := range r.Ingredients {
			ing := &r.Ingredients[i]
			var pid any
			if ing.ProductID != 0 {
				pid = ing.ProductID
			}
			res, err := tx.ExecContext(ctx, `INSERT INTO recipe_ingredients(recipe_id, product_id, name, quantity, unit, optional, note, position)
				VALUES(?,?,?,?,?,?,?,?)`, r.ID, pid, ing.Name, ing.Quantity, ing.Unit, b2i(ing.Optional), ing.Note, i)
			if err != nil {
				return err
			}
			if ing.ID, err = res.LastInsertId(); err != nil {
				return err
			}
		}
		return nil
	})
}

func (s *Store) loadIngredients(ctx context.Context, r *Recipe) error {
	rows, err := s.db.QueryContext(ctx, `SELECT id, COALESCE(product_id, 0), name, quantity, unit, optional, note
		FROM recipe_ingredients WHERE recipe_id=? ORDER BY position`, r.ID)
	if err != nil {
		return err
	}
	defer rows.Close()
	r.Ingredients = []Ingredient{}
	for rows.Next() {
		var ing Ingredient
		var opt int
		if err := rows.Scan(&ing.ID, &ing.ProductID, &ing.Name, &ing.Quantity, &ing.Unit, &opt, &ing.Note); err != nil {
			return err
		}
		ing.Optional = opt == 1
		r.Ingredients = append(r.Ingredients, ing)
	}
	return rows.Err()
}

const recipeCols = `id, name, servings, tags_json, source, instructions, notes, rating, last_cooked, created_at, updated_at`

func scanRecipe(sc interface{ Scan(...any) error }) (Recipe, error) {
	var r Recipe
	var tags string
	var last sql.NullInt64
	var created, updated int64
	if err := sc.Scan(&r.ID, &r.Name, &r.Servings, &tags, &r.Source, &r.Instructions, &r.Notes, &r.Rating, &last, &created, &updated); err != nil {
		return r, err
	}
	r.LastCooked, r.CreatedAt, r.UpdatedAt = fromNullUnix(last), fromUnix(created), fromUnix(updated)
	err := json.Unmarshal([]byte(tags), &r.Tags)
	return r, err
}

// Recipes returns all recipes with ingredients.
func (s *Store) Recipes(ctx context.Context) ([]Recipe, error) {
	rows, err := s.db.QueryContext(ctx, `SELECT `+recipeCols+` FROM recipes ORDER BY name`)
	if err != nil {
		return nil, err
	}
	var out []Recipe
	for rows.Next() {
		r, err := scanRecipe(rows)
		if err != nil {
			rows.Close()
			return nil, err
		}
		out = append(out, r)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return nil, err
	}
	for i := range out {
		if err := s.loadIngredients(ctx, &out[i]); err != nil {
			return nil, err
		}
	}
	return out, nil
}

func (s *Store) GetRecipe(ctx context.Context, id int64) (Recipe, error) {
	r, err := scanRecipe(s.db.QueryRowContext(ctx, `SELECT `+recipeCols+` FROM recipes WHERE id=?`, id))
	if errors.Is(err, sql.ErrNoRows) {
		return r, ErrNotFound
	}
	if err != nil {
		return r, err
	}
	return r, s.loadIngredients(ctx, &r)
}

func (s *Store) FindRecipe(ctx context.Context, name string) (Recipe, error) {
	var id int64
	err := s.db.QueryRowContext(ctx, `SELECT id FROM recipes WHERE name = ? COLLATE NOCASE`, strings.TrimSpace(name)).Scan(&id)
	if errors.Is(err, sql.ErrNoRows) {
		return Recipe{}, ErrNotFound
	}
	if err != nil {
		return Recipe{}, err
	}
	return s.GetRecipe(ctx, id)
}

func (s *Store) DeleteRecipe(ctx context.Context, id int64) error {
	res, err := s.db.ExecContext(ctx, `DELETE FROM recipes WHERE id=?`, id)
	if err != nil {
		return err
	}
	if n, _ := res.RowsAffected(); n == 0 {
		return ErrNotFound
	}
	return nil
}

// --- shopping list -----------------------------------------------------

type ShoppingItem struct {
	ID        int64      `json:"id"`
	ProductID int64      `json:"product_id,omitempty"`
	Name      string     `json:"name"`
	Quantity  float64    `json:"quantity,omitempty"`
	Unit      string     `json:"unit,omitempty"`
	Reason    string     `json:"reason"` // manual, low_stock, recipe, deal, ha
	Note      string     `json:"note,omitempty"`
	Done      bool       `json:"done"`
	DoneAt    *time.Time `json:"done_at,omitempty"`
	HAUID     string     `json:"ha_uid,omitempty"`
	CreatedAt time.Time  `json:"created_at"`
	UpdatedAt time.Time  `json:"updated_at"`
}

func (s *Store) SaveShoppingItem(ctx context.Context, it *ShoppingItem, now time.Time) error {
	var pid any
	if it.ProductID != 0 {
		pid = it.ProductID
	}
	it.UpdatedAt = now
	if it.ID == 0 {
		it.CreatedAt = now
		res, err := s.db.ExecContext(ctx, `INSERT INTO shopping_items(product_id, name, quantity, unit, reason, note, done, done_at, ha_uid, created_at, updated_at)
			VALUES(?,?,?,?,?,?,?,?,?,?,?)`, pid, it.Name, it.Quantity, it.Unit, it.Reason, it.Note, b2i(it.Done), nullUnix(it.DoneAt), it.HAUID, now.Unix(), now.Unix())
		if err != nil {
			return err
		}
		it.ID, err = res.LastInsertId()
		return err
	}
	_, err := s.db.ExecContext(ctx, `UPDATE shopping_items SET product_id=?, name=?, quantity=?, unit=?, reason=?, note=?, done=?, done_at=?, ha_uid=?, updated_at=?
		WHERE id=?`, pid, it.Name, it.Quantity, it.Unit, it.Reason, it.Note, b2i(it.Done), nullUnix(it.DoneAt), it.HAUID, now.Unix(), it.ID)
	return err
}

// ShoppingItems lists items; includeDone also returns those bought in the
// last 7 days.
func (s *Store) ShoppingItems(ctx context.Context, includeDone bool, now time.Time) ([]ShoppingItem, error) {
	q := `SELECT id, COALESCE(product_id,0), name, quantity, unit, reason, note, done, done_at, ha_uid, created_at, updated_at FROM shopping_items`
	var args []any
	if includeDone {
		q += ` WHERE done=0 OR done_at >= ?`
		args = append(args, now.Add(-7*24*time.Hour).Unix())
	} else {
		q += ` WHERE done=0`
	}
	q += ` ORDER BY done, created_at`
	rows, err := s.db.QueryContext(ctx, q, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []ShoppingItem
	for rows.Next() {
		var it ShoppingItem
		var done int
		var doneAt sql.NullInt64
		var created, updated int64
		if err := rows.Scan(&it.ID, &it.ProductID, &it.Name, &it.Quantity, &it.Unit, &it.Reason, &it.Note, &done, &doneAt, &it.HAUID, &created, &updated); err != nil {
			return nil, err
		}
		it.Done, it.DoneAt, it.CreatedAt, it.UpdatedAt = done == 1, fromNullUnix(doneAt), fromUnix(created), fromUnix(updated)
		out = append(out, it)
	}
	return out, rows.Err()
}

func (s *Store) DeleteShoppingItem(ctx context.Context, id int64) error {
	_, err := s.db.ExecContext(ctx, `DELETE FROM shopping_items WHERE id=?`, id)
	return err
}

// PurgeShopping removes bought items older than the cutoff.
func (s *Store) PurgeShopping(ctx context.Context, before time.Time) error {
	_, err := s.db.ExecContext(ctx, `DELETE FROM shopping_items WHERE done=1 AND done_at < ?`, before.Unix())
	return err
}

// --- preferences -----------------------------------------------------------

type Preference struct {
	ID        int64     `json:"id"`
	Kind      string    `json:"kind"` // like, dislike, allergy, diet, store, note
	Subject   string    `json:"subject"`
	Note      string    `json:"note,omitempty"`
	CreatedAt time.Time `json:"created_at"`
}

func (s *Store) SavePreference(ctx context.Context, p *Preference, now time.Time) error {
	p.CreatedAt = now
	res, err := s.db.ExecContext(ctx, `INSERT INTO preferences(kind, subject, note, created_at) VALUES(?,?,?,?)
		ON CONFLICT(kind, subject) DO UPDATE SET note=excluded.note`, p.Kind, p.Subject, p.Note, now.Unix())
	if err != nil {
		return err
	}
	p.ID, _ = res.LastInsertId()
	return nil
}

func (s *Store) Preferences(ctx context.Context) ([]Preference, error) {
	rows, err := s.db.QueryContext(ctx, `SELECT id, kind, subject, note, created_at FROM preferences ORDER BY kind, subject`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []Preference
	for rows.Next() {
		var p Preference
		var created int64
		if err := rows.Scan(&p.ID, &p.Kind, &p.Subject, &p.Note, &created); err != nil {
			return nil, err
		}
		p.CreatedAt = fromUnix(created)
		out = append(out, p)
	}
	return out, rows.Err()
}

func (s *Store) DeletePreference(ctx context.Context, kind, subject string) error {
	res, err := s.db.ExecContext(ctx, `DELETE FROM preferences WHERE kind=? AND subject=?`, kind, subject)
	if err != nil {
		return err
	}
	if n, _ := res.RowsAffected(); n == 0 {
		return ErrNotFound
	}
	return nil
}
