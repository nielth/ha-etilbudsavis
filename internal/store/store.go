// Package store is the SQLite persistence layer: offers (the price
// history), products, inventory, recipes, shopping list and preferences.
package store

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"time"

	_ "modernc.org/sqlite"
)

// ErrNotFound is returned when a row does not exist.
var ErrNotFound = errors.New("not found")

type Store struct {
	db *sql.DB
}

// Open opens (and migrates) the database at path. Use ":memory:" in tests.
func Open(path string) (*Store, error) {
	dsn := "file:" + path + "?_pragma=foreign_keys(1)&_pragma=busy_timeout(5000)&_pragma=journal_mode(WAL)&_pragma=synchronous(NORMAL)"
	if path == ":memory:" {
		dsn = "file::memory:?_pragma=foreign_keys(1)"
	}
	db, err := sql.Open("sqlite", dsn)
	if err != nil {
		return nil, err
	}
	// SQLite allows one writer; a single connection avoids SQLITE_BUSY and
	// keeps :memory: databases shared.
	db.SetMaxOpenConns(1)
	s := &Store{db: db}
	if err := s.migrate(context.Background()); err != nil {
		db.Close()
		return nil, fmt.Errorf("migrate: %w", err)
	}
	return s, nil
}

func (s *Store) Close() error { return s.db.Close() }

var migrations = []string{
	// 1: initial schema
	`
CREATE TABLE dealers (
	id         TEXT PRIMARY KEY,
	name       TEXT NOT NULL,
	color      TEXT NOT NULL DEFAULT '',
	logo       TEXT NOT NULL DEFAULT '',
	website    TEXT NOT NULL DEFAULT '',
	updated_at INTEGER NOT NULL
);

CREATE TABLE catalogs (
	id          TEXT PRIMARY KEY,
	dealer_id   TEXT NOT NULL,
	label       TEXT NOT NULL DEFAULT '',
	run_from    INTEGER NOT NULL,
	run_till    INTEGER NOT NULL,
	publish     INTEGER NOT NULL DEFAULT 0,
	offer_count INTEGER NOT NULL DEFAULT 0,
	page_count  INTEGER NOT NULL DEFAULT 0,
	fetched_at  INTEGER NOT NULL DEFAULT 0,
	offers_seen INTEGER NOT NULL DEFAULT 0
);

-- Offers are the price history: they are never deleted.
CREATE TABLE offers (
	id            TEXT PRIMARY KEY,
	catalog_id    TEXT NOT NULL,
	dealer_id     TEXT NOT NULL,
	dealer_name   TEXT NOT NULL,
	heading       TEXT NOT NULL,
	description   TEXT NOT NULL DEFAULT '',
	price         REAL NOT NULL,
	pre_price     REAL NOT NULL DEFAULT 0,
	currency      TEXT NOT NULL DEFAULT 'NOK',
	unit_symbol   TEXT NOT NULL DEFAULT '',
	si_unit       TEXT NOT NULL DEFAULT '',
	si_factor     REAL NOT NULL DEFAULT 0,
	size_from     REAL NOT NULL DEFAULT 0,
	size_to       REAL NOT NULL DEFAULT 0,
	pieces_from   REAL NOT NULL DEFAULT 0,
	pieces_to     REAL NOT NULL DEFAULT 0,
	run_from      INTEGER NOT NULL,
	run_till      INTEGER NOT NULL,
	image         TEXT NOT NULL DEFAULT '',
	webshop       TEXT NOT NULL DEFAULT '',
	catalog_page  INTEGER NOT NULL DEFAULT 0,
	-- primary unit price for sorting; full analysis in analysis_json
	base          TEXT NOT NULL DEFAULT '',
	unit_min      REAL NOT NULL DEFAULT 0,
	unit_max      REAL NOT NULL DEFAULT 0,
	analysis_json TEXT NOT NULL DEFAULT '{}',
	search_head   TEXT NOT NULL DEFAULT '',
	search_desc   TEXT NOT NULL DEFAULT '',
	first_seen    INTEGER NOT NULL,
	last_seen     INTEGER NOT NULL
);
CREATE INDEX offers_run_till ON offers(run_till);
CREATE INDEX offers_dealer ON offers(dealer_id, run_from);

CREATE TABLE products (
	id              INTEGER PRIMARY KEY,
	name            TEXT NOT NULL UNIQUE COLLATE NOCASE,
	slug            TEXT NOT NULL UNIQUE,
	category        TEXT NOT NULL DEFAULT '',
	rule_json       TEXT NOT NULL DEFAULT '{}',
	target_price    REAL NOT NULL DEFAULT 0,
	watch           INTEGER NOT NULL DEFAULT 1,
	rating          INTEGER NOT NULL DEFAULT 0,
	notes           TEXT NOT NULL DEFAULT '',
	stock_unit      TEXT NOT NULL DEFAULT 'stk',
	min_stock       REAL NOT NULL DEFAULT 0,
	target_stock    REAL NOT NULL DEFAULT 0,
	default_location TEXT NOT NULL DEFAULT '',
	shelf_life_days INTEGER NOT NULL DEFAULT 0,
	created_at      INTEGER NOT NULL,
	updated_at      INTEGER NOT NULL
);

-- Inventory is kept as lots so expiry dates can be tracked. Quantities
-- are in the product's stock_unit.
CREATE TABLE inventory_lots (
	id          INTEGER PRIMARY KEY,
	product_id  INTEGER NOT NULL REFERENCES products(id) ON DELETE CASCADE,
	quantity    REAL NOT NULL,
	location    TEXT NOT NULL DEFAULT '',
	best_before INTEGER,
	added_at    INTEGER NOT NULL,
	note        TEXT NOT NULL DEFAULT ''
);
CREATE INDEX lots_product ON inventory_lots(product_id);

CREATE TABLE recipes (
	id           INTEGER PRIMARY KEY,
	name         TEXT NOT NULL UNIQUE COLLATE NOCASE,
	servings     INTEGER NOT NULL DEFAULT 0,
	tags_json    TEXT NOT NULL DEFAULT '[]',
	source       TEXT NOT NULL DEFAULT '',
	instructions TEXT NOT NULL DEFAULT '',
	notes        TEXT NOT NULL DEFAULT '',
	rating       INTEGER NOT NULL DEFAULT 0,
	last_cooked  INTEGER,
	created_at   INTEGER NOT NULL,
	updated_at   INTEGER NOT NULL
);

CREATE TABLE recipe_ingredients (
	id         INTEGER PRIMARY KEY,
	recipe_id  INTEGER NOT NULL REFERENCES recipes(id) ON DELETE CASCADE,
	product_id INTEGER REFERENCES products(id) ON DELETE SET NULL,
	name       TEXT NOT NULL,
	quantity   REAL NOT NULL DEFAULT 0,
	unit       TEXT NOT NULL DEFAULT '',
	optional   INTEGER NOT NULL DEFAULT 0,
	note       TEXT NOT NULL DEFAULT '',
	position   INTEGER NOT NULL DEFAULT 0
);
CREATE INDEX ingredients_recipe ON recipe_ingredients(recipe_id);

CREATE TABLE shopping_items (
	id         INTEGER PRIMARY KEY,
	product_id INTEGER REFERENCES products(id) ON DELETE SET NULL,
	name       TEXT NOT NULL,
	quantity   REAL NOT NULL DEFAULT 0,
	unit       TEXT NOT NULL DEFAULT '',
	reason     TEXT NOT NULL DEFAULT 'manual',
	note       TEXT NOT NULL DEFAULT '',
	done       INTEGER NOT NULL DEFAULT 0,
	done_at    INTEGER,
	ha_uid     TEXT NOT NULL DEFAULT '',
	created_at INTEGER NOT NULL,
	updated_at INTEGER NOT NULL
);

CREATE TABLE preferences (
	id         INTEGER PRIMARY KEY,
	kind       TEXT NOT NULL,
	subject    TEXT NOT NULL,
	note       TEXT NOT NULL DEFAULT '',
	created_at INTEGER NOT NULL,
	UNIQUE(kind, subject)
);

-- Remembers which notifications were sent, so a deal is announced once.
CREATE TABLE notifications (
	key     TEXT PRIMARY KEY,
	sent_at INTEGER NOT NULL
);

CREATE TABLE sync_runs (
	id          INTEGER PRIMARY KEY,
	started_at  INTEGER NOT NULL,
	finished_at INTEGER,
	catalogs    INTEGER NOT NULL DEFAULT 0,
	offers_new  INTEGER NOT NULL DEFAULT 0,
	offers_seen INTEGER NOT NULL DEFAULT 0,
	error       TEXT NOT NULL DEFAULT ''
);
`,
	// 2: Claude's verdicts on offers the word rules matched
	`
CREATE TABLE offer_checks (
	product_id INTEGER NOT NULL REFERENCES products(id) ON DELETE CASCADE,
	offer_key  TEXT NOT NULL,
	match      INTEGER NOT NULL,
	quantity   REAL NOT NULL DEFAULT 0,
	reason     TEXT NOT NULL DEFAULT '',
	model      TEXT NOT NULL,
	checked_at INTEGER NOT NULL,
	PRIMARY KEY (product_id, offer_key)
);
`,
	// 3: a display name with brand and size, read from the offer text
	`ALTER TABLE offer_checks ADD COLUMN label TEXT NOT NULL DEFAULT '';`,
	// 4: the leaflet page each offer is on, as an image
	`
ALTER TABLE offers ADD COLUMN page_image TEXT NOT NULL DEFAULT '';
ALTER TABLE catalogs ADD COLUMN has_pages INTEGER NOT NULL DEFAULT 0;
`,
	// 5: recipes read from recipe websites (kept apart from the user's own)
	`
CREATE TABLE web_recipes (
	url           TEXT PRIMARY KEY,
	source        TEXT NOT NULL,
	is_recipe     INTEGER NOT NULL DEFAULT 1,
	name          TEXT NOT NULL DEFAULT '',
	description   TEXT NOT NULL DEFAULT '',
	image         TEXT NOT NULL DEFAULT '',
	ingredients   TEXT NOT NULL DEFAULT '[]',
	instructions  TEXT NOT NULL DEFAULT '[]',
	servings      TEXT NOT NULL DEFAULT '',
	total_minutes INTEGER NOT NULL DEFAULT 0,
	category      TEXT NOT NULL DEFAULT '',
	keywords      TEXT NOT NULL DEFAULT '',
	published     INTEGER NOT NULL DEFAULT 0,
	lastmod       TEXT NOT NULL DEFAULT '',
	fetched_at    INTEGER NOT NULL
);
CREATE INDEX web_recipes_source ON web_recipes(source, is_recipe);
CREATE TABLE web_recipe_sources (
	name      TEXT PRIMARY KEY,
	last_sync INTEGER NOT NULL
);
`,
	// 6: nutrition worked out for recipe-website recipes, and which shop
	// product (meny-scrape) each food word stands for
	`
CREATE TABLE web_recipe_nutrition (
	url         TEXT PRIMARY KEY,
	lastmod     TEXT NOT NULL DEFAULT '',
	servings    REAL NOT NULL DEFAULT 0,
	grams       REAL NOT NULL DEFAULT 0,
	kcal        REAL NOT NULL DEFAULT 0,
	protein     REAL NOT NULL DEFAULT 0,
	fat         REAL NOT NULL DEFAULT 0,
	carbs       REAL NOT NULL DEFAULT 0,
	fiber       REAL NOT NULL DEFAULT 0,
	items       TEXT NOT NULL DEFAULT '[]',
	estimated   INTEGER NOT NULL DEFAULT 0,
	error       TEXT NOT NULL DEFAULT '',
	model       TEXT NOT NULL DEFAULT '',
	computed_at INTEGER NOT NULL
);
CREATE TABLE food_matches (
	term       TEXT PRIMARY KEY,
	doc_id     TEXT NOT NULL DEFAULT '',
	product    TEXT NOT NULL DEFAULT '',
	kcal       REAL NOT NULL DEFAULT 0,
	protein    REAL NOT NULL DEFAULT 0,
	fat        REAL NOT NULL DEFAULT 0,
	carbs      REAL NOT NULL DEFAULT 0,
	fiber      REAL NOT NULL DEFAULT 0,
	matched_at INTEGER NOT NULL
);
`,
	// 7: photos of the calorie-tracked recipes (kept here; the recipes are
	// in the meny database). Food matches remember fiber Claude filled in
	// where the shop lists none; the matches and recipe nutrition made
	// before that are worked out again.
	`
CREATE TABLE recipe_photos (
	recipe_id  INTEGER PRIMARY KEY,
	data       BLOB NOT NULL,
	source     TEXT NOT NULL DEFAULT '',
	updated_at INTEGER NOT NULL
);
ALTER TABLE food_matches ADD COLUMN fiber_estimated INTEGER NOT NULL DEFAULT 0;
DELETE FROM food_matches;
DELETE FROM web_recipe_nutrition;
`,
}

func (s *Store) migrate(ctx context.Context) error {
	var version int
	if err := s.db.QueryRowContext(ctx, "PRAGMA user_version").Scan(&version); err != nil {
		return err
	}
	for i := version; i < len(migrations); i++ {
		tx, err := s.db.BeginTx(ctx, nil)
		if err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx, migrations[i]); err != nil {
			tx.Rollback()
			return fmt.Errorf("migration %d: %w", i+1, err)
		}
		if _, err := tx.ExecContext(ctx, fmt.Sprintf("PRAGMA user_version = %d", i+1)); err != nil {
			tx.Rollback()
			return err
		}
		if err := tx.Commit(); err != nil {
			return err
		}
	}
	return nil
}

// --- helpers ---------------------------------------------------------------

func unix(t time.Time) int64 {
	if t.IsZero() {
		return 0
	}
	return t.Unix()
}

func fromUnix(v int64) time.Time {
	if v == 0 {
		return time.Time{}
	}
	return time.Unix(v, 0)
}

func nullUnix(t *time.Time) any {
	if t == nil || t.IsZero() {
		return nil
	}
	return t.Unix()
}

func fromNullUnix(v sql.NullInt64) *time.Time {
	if !v.Valid {
		return nil
	}
	t := time.Unix(v.Int64, 0)
	return &t
}

func mustJSON(v any) string {
	b, err := json.Marshal(v)
	if err != nil {
		panic(err)
	}
	return string(b)
}

func b2i(b bool) int {
	if b {
		return 1
	}
	return 0
}

// Tx runs fn in a transaction.
func (s *Store) Tx(ctx context.Context, fn func(*sql.Tx) error) error {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	if err := fn(tx); err != nil {
		tx.Rollback()
		return err
	}
	return tx.Commit()
}

// --- notifications & sync runs -----------------------------------------

// MarkNotified records key; it returns false when it was already sent.
func (s *Store) MarkNotified(ctx context.Context, key string, now time.Time) (bool, error) {
	res, err := s.db.ExecContext(ctx, `INSERT OR IGNORE INTO notifications(key, sent_at) VALUES(?, ?)`, key, now.Unix())
	if err != nil {
		return false, err
	}
	n, _ := res.RowsAffected()
	return n == 1, nil
}

// WasNotified reports whether key has been sent.
func (s *Store) WasNotified(ctx context.Context, key string) (bool, error) {
	var n int
	err := s.db.QueryRowContext(ctx, `SELECT COUNT(*) FROM notifications WHERE key = ?`, key).Scan(&n)
	return n > 0, err
}

type SyncRun struct {
	ID         int64      `json:"id"`
	StartedAt  time.Time  `json:"started_at"`
	FinishedAt *time.Time `json:"finished_at,omitempty"`
	Catalogs   int        `json:"catalogs"`
	OffersNew  int        `json:"offers_new"`
	OffersSeen int        `json:"offers_seen"`
	Error      string     `json:"error,omitempty"`
}

func (s *Store) StartSync(ctx context.Context, now time.Time) (int64, error) {
	res, err := s.db.ExecContext(ctx, `INSERT INTO sync_runs(started_at) VALUES(?)`, now.Unix())
	if err != nil {
		return 0, err
	}
	return res.LastInsertId()
}

func (s *Store) FinishSync(ctx context.Context, r SyncRun) error {
	_, err := s.db.ExecContext(ctx, `UPDATE sync_runs SET finished_at=?, catalogs=?, offers_new=?, offers_seen=?, error=? WHERE id=?`,
		nullUnix(r.FinishedAt), r.Catalogs, r.OffersNew, r.OffersSeen, r.Error, r.ID)
	return err
}

// LastSync returns the most recent finished sync, if any.
func (s *Store) LastSync(ctx context.Context) (*SyncRun, error) {
	var r SyncRun
	var started int64
	var finished sql.NullInt64
	err := s.db.QueryRowContext(ctx, `SELECT id, started_at, finished_at, catalogs, offers_new, offers_seen, error
		FROM sync_runs WHERE finished_at IS NOT NULL ORDER BY id DESC LIMIT 1`).
		Scan(&r.ID, &started, &finished, &r.Catalogs, &r.OffersNew, &r.OffersSeen, &r.Error)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	r.StartedAt = fromUnix(started)
	r.FinishedAt = fromNullUnix(finished)
	return &r, nil
}
