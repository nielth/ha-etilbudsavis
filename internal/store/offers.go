package store

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"net/url"
	"strings"
	"time"

	"ha-etilbudsavis/internal/unitprice"
)

type Dealer struct {
	ID      string `json:"id"`
	Name    string `json:"name"`
	Color   string `json:"color,omitempty"`
	Logo    string `json:"logo,omitempty"`
	Website string `json:"website,omitempty"`
}

type Catalog struct {
	ID         string    `json:"id"`
	DealerID   string    `json:"dealer_id"`
	Label      string    `json:"label"`
	RunFrom    time.Time `json:"run_from"`
	RunTill    time.Time `json:"run_till"`
	Publish    time.Time `json:"publish"`
	OfferCount int       `json:"offer_count"`
	PageCount  int       `json:"page_count"`
	FetchedAt  time.Time `json:"fetched_at"`
	OffersSeen int       `json:"offers_seen"`
	// HasPages: the offers' page images were stored.
	HasPages bool `json:"has_pages"`
}

// Offer is one leaflet offer with its unit price analysis.
type Offer struct {
	ID          string    `json:"id"`
	CatalogID   string    `json:"catalog_id"`
	DealerID    string    `json:"dealer_id"`
	DealerName  string    `json:"dealer"`
	Heading     string    `json:"heading"`
	Description string    `json:"description,omitempty"`
	Price       float64   `json:"price"`
	PrePrice    float64   `json:"pre_price,omitempty"`
	Currency    string    `json:"currency"`
	UnitSymbol  string    `json:"unit_symbol,omitempty"`
	SIUnit      string    `json:"si_unit,omitempty"`
	SIFactor    float64   `json:"si_factor,omitempty"`
	SizeFrom    float64   `json:"size_from,omitempty"`
	SizeTo      float64   `json:"size_to,omitempty"`
	PiecesFrom  float64   `json:"pieces_from,omitempty"`
	PiecesTo    float64   `json:"pieces_to,omitempty"`
	RunFrom     time.Time `json:"run_from"`
	RunTill     time.Time `json:"run_till"`
	Image       string    `json:"image,omitempty"`
	Webshop     string    `json:"webshop,omitempty"`
	CatalogPage int       `json:"catalog_page,omitempty"`
	// PageImage is the whole leaflet page the offer is printed on.
	PageImage string             `json:"page_image,omitempty"`
	Analysis  unitprice.Analysis `json:"unit_prices"`
	FirstSeen time.Time          `json:"first_seen"`
	LastSeen  time.Time          `json:"last_seen"`
	// Normalised text, filled by the caller (ingest) for searching.
	SearchHead string `json:"-"`
	SearchDesc string `json:"-"`
}

// Input converts the offer back to an analyzer input (for re-analysis).
func (o Offer) Input() unitprice.Input {
	return unitprice.Input{
		Heading: o.Heading, Description: o.Description, Price: o.Price, PrePrice: o.PrePrice,
		UnitSymbol: o.UnitSymbol, SIUnit: o.SIUnit, SIFactor: o.SIFactor,
		SizeFrom: o.SizeFrom, SizeTo: o.SizeTo, PiecesFrom: o.PiecesFrom, PiecesTo: o.PiecesTo,
	}
}

// Active reports whether the offer runs at t.
func (o Offer) Active(t time.Time) bool {
	return !t.Before(o.RunFrom) && t.Before(o.RunTill)
}

func (s *Store) UpsertDealer(ctx context.Context, d Dealer, now time.Time) error {
	_, err := s.db.ExecContext(ctx, `INSERT INTO dealers(id, name, color, logo, website, updated_at) VALUES(?,?,?,?,?,?)
		ON CONFLICT(id) DO UPDATE SET name=excluded.name, color=excluded.color, logo=excluded.logo, website=excluded.website, updated_at=excluded.updated_at`,
		d.ID, d.Name, d.Color, d.Logo, d.Website, now.Unix())
	return err
}

func (s *Store) Dealers(ctx context.Context) ([]Dealer, error) {
	rows, err := s.db.QueryContext(ctx, `SELECT id, name, color, logo, website FROM dealers ORDER BY name`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []Dealer
	for rows.Next() {
		var d Dealer
		if err := rows.Scan(&d.ID, &d.Name, &d.Color, &d.Logo, &d.Website); err != nil {
			return nil, err
		}
		out = append(out, d)
	}
	return out, rows.Err()
}

// GetCatalog returns ErrNotFound for unknown ids.
func (s *Store) GetCatalog(ctx context.Context, id string) (Catalog, error) {
	var c Catalog
	var rf, rt, pub, fetched int64
	err := s.db.QueryRowContext(ctx, `SELECT id, dealer_id, label, run_from, run_till, publish, offer_count, page_count, fetched_at, offers_seen, has_pages
		FROM catalogs WHERE id=?`, id).Scan(&c.ID, &c.DealerID, &c.Label, &rf, &rt, &pub, &c.OfferCount, &c.PageCount, &fetched, &c.OffersSeen, &c.HasPages)
	if errors.Is(err, sql.ErrNoRows) {
		return c, ErrNotFound
	}
	c.RunFrom, c.RunTill, c.Publish, c.FetchedAt = fromUnix(rf), fromUnix(rt), fromUnix(pub), fromUnix(fetched)
	return c, err
}

func (s *Store) UpsertCatalog(ctx context.Context, c Catalog) error {
	_, err := s.db.ExecContext(ctx, `INSERT INTO catalogs(id, dealer_id, label, run_from, run_till, publish, offer_count, page_count, fetched_at, offers_seen, has_pages)
		VALUES(?,?,?,?,?,?,?,?,?,?,?)
		ON CONFLICT(id) DO UPDATE SET dealer_id=excluded.dealer_id, label=excluded.label, run_from=excluded.run_from,
		run_till=excluded.run_till, publish=excluded.publish, offer_count=excluded.offer_count, page_count=excluded.page_count,
		fetched_at=excluded.fetched_at, offers_seen=excluded.offers_seen, has_pages=excluded.has_pages`,
		c.ID, c.DealerID, c.Label, unix(c.RunFrom), unix(c.RunTill), unix(c.Publish), c.OfferCount, c.PageCount, unix(c.FetchedAt), c.OffersSeen, c.HasPages)
	return err
}

// UpsertOffers stores offers; it returns how many were new.
func (s *Store) UpsertOffers(ctx context.Context, offers []Offer, now time.Time) (int, error) {
	newCount := 0
	err := s.Tx(ctx, func(tx *sql.Tx) error {
		stmt, err := tx.PrepareContext(ctx, `INSERT INTO offers(id, catalog_id, dealer_id, dealer_name, heading, description, price, pre_price, currency,
			unit_symbol, si_unit, si_factor, size_from, size_to, pieces_from, pieces_to, run_from, run_till, image, webshop, catalog_page,
			base, unit_min, unit_max, analysis_json, search_head, search_desc, first_seen, last_seen, page_image)
			VALUES(?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?)
			ON CONFLICT(id) DO UPDATE SET catalog_id=excluded.catalog_id, dealer_name=excluded.dealer_name, heading=excluded.heading,
			description=excluded.description, price=excluded.price, pre_price=excluded.pre_price, unit_symbol=excluded.unit_symbol,
			si_unit=excluded.si_unit, si_factor=excluded.si_factor, size_from=excluded.size_from, size_to=excluded.size_to,
			pieces_from=excluded.pieces_from, pieces_to=excluded.pieces_to, run_from=excluded.run_from, run_till=excluded.run_till,
			image=excluded.image, webshop=excluded.webshop, catalog_page=excluded.catalog_page, base=excluded.base,
			unit_min=excluded.unit_min, unit_max=excluded.unit_max, analysis_json=excluded.analysis_json,
			search_head=excluded.search_head, search_desc=excluded.search_desc, last_seen=excluded.last_seen,
			page_image=CASE WHEN excluded.page_image != '' THEN excluded.page_image ELSE offers.page_image END`)
		if err != nil {
			return err
		}
		defer stmt.Close()
		exists, err := tx.PrepareContext(ctx, `SELECT 1 FROM offers WHERE id=?`)
		if err != nil {
			return err
		}
		defer exists.Close()
		for _, o := range offers {
			var one int
			if err := exists.QueryRowContext(ctx, o.ID).Scan(&one); errors.Is(err, sql.ErrNoRows) {
				newCount++
			} else if err != nil {
				return err
			}
			var base string
			var umin, umax float64
			if p, ok := o.Analysis.Primary(); ok {
				base, umin, umax = string(p.Base), p.Min, p.Max
			}
			if _, err := stmt.ExecContext(ctx, o.ID, o.CatalogID, o.DealerID, o.DealerName, o.Heading, o.Description, o.Price, o.PrePrice, o.Currency,
				o.UnitSymbol, o.SIUnit, o.SIFactor, o.SizeFrom, o.SizeTo, o.PiecesFrom, o.PiecesTo, unix(o.RunFrom), unix(o.RunTill),
				o.Image, o.Webshop, o.CatalogPage, base, umin, umax, mustJSON(o.Analysis), o.SearchHead, o.SearchDesc, now.Unix(), now.Unix(), o.PageImage); err != nil {
				return err
			}
		}
		return nil
	})
	return newCount, err
}

const offerCols = `id, catalog_id, dealer_id, dealer_name, heading, description, price, pre_price, currency, unit_symbol, si_unit, si_factor,
	size_from, size_to, pieces_from, pieces_to, run_from, run_till, image, webshop, catalog_page, analysis_json, search_head, search_desc, first_seen, last_seen, page_image`

func scanOffers(rows *sql.Rows) ([]Offer, error) {
	defer rows.Close()
	var out []Offer
	for rows.Next() {
		var o Offer
		var rf, rt, fs, ls int64
		var aj string
		if err := rows.Scan(&o.ID, &o.CatalogID, &o.DealerID, &o.DealerName, &o.Heading, &o.Description, &o.Price, &o.PrePrice, &o.Currency,
			&o.UnitSymbol, &o.SIUnit, &o.SIFactor, &o.SizeFrom, &o.SizeTo, &o.PiecesFrom, &o.PiecesTo, &rf, &rt, &o.Image, &o.Webshop,
			&o.CatalogPage, &aj, &o.SearchHead, &o.SearchDesc, &fs, &ls, &o.PageImage); err != nil {
			return nil, err
		}
		o.RunFrom, o.RunTill, o.FirstSeen, o.LastSeen = fromUnix(rf), fromUnix(rt), fromUnix(fs), fromUnix(ls)
		if err := json.Unmarshal([]byte(aj), &o.Analysis); err != nil {
			return nil, err
		}
		out = append(out, o)
	}
	return out, rows.Err()
}

// GetOffer returns one offer.
func (s *Store) GetOffer(ctx context.Context, id string) (Offer, error) {
	rows, err := s.db.QueryContext(ctx, `SELECT `+offerCols+` FROM offers WHERE id=?`, id)
	if err != nil {
		return Offer{}, err
	}
	list, err := scanOffers(rows)
	if err != nil {
		return Offer{}, err
	}
	if len(list) == 0 {
		return Offer{}, ErrNotFound
	}
	return list[0], nil
}

// OffersWithHeadingKeywords returns offers whose normalised heading
// contains any keyword, running after since. Keywords must already be
// normalised (match.Normalize).
func (s *Store) OffersWithHeadingKeywords(ctx context.Context, keywords []string, since time.Time) ([]Offer, error) {
	if len(keywords) == 0 {
		return nil, nil
	}
	var cond []string
	args := []any{since.Unix()}
	for _, k := range keywords {
		cond = append(cond, "search_head LIKE ? ESCAPE '\\'")
		args = append(args, "%"+likeEscape(k)+"%")
	}
	rows, err := s.db.QueryContext(ctx, `SELECT `+offerCols+` FROM offers WHERE run_till >= ? AND (`+strings.Join(cond, " OR ")+`) ORDER BY run_from`, args...)
	if err != nil {
		return nil, err
	}
	return scanOffers(rows)
}

// SearchOffers finds offers where every word appears in heading or
// description. activeAt filters to offers running then (zero: all history).
func (s *Store) SearchOffers(ctx context.Context, words []string, activeAt time.Time, dealer string, limit int) ([]Offer, error) {
	q := `SELECT ` + offerCols + ` FROM offers WHERE 1=1`
	var args []any
	for _, w := range words {
		q += ` AND (search_head || ' ' || search_desc) LIKE ? ESCAPE '\'`
		args = append(args, "%"+likeEscape(w)+"%")
	}
	if !activeAt.IsZero() {
		q += ` AND run_from <= ? AND run_till > ?`
		args = append(args, activeAt.Unix(), activeAt.Unix())
	}
	if dealer != "" {
		q += ` AND dealer_name = ? COLLATE NOCASE`
		args = append(args, dealer)
	}
	q += ` ORDER BY (unit_min = 0), CASE base WHEN 'kg' THEN 0 WHEN 'l' THEN 1 WHEN 'vask' THEN 2 WHEN '100m' THEN 3 ELSE 4 END, unit_min, price LIMIT ?`
	args = append(args, limit)
	rows, err := s.db.QueryContext(ctx, q, args...)
	if err != nil {
		return nil, err
	}
	return scanOffers(rows)
}

// AllOffers streams every offer (used to re-run analysis after parser
// improvements).
func (s *Store) AllOffers(ctx context.Context) ([]Offer, error) {
	rows, err := s.db.QueryContext(ctx, `SELECT `+offerCols+` FROM offers`)
	if err != nil {
		return nil, err
	}
	return scanOffers(rows)
}

// UpdateAnalysis rewrites the analysis of existing offers.
func (s *Store) UpdateAnalysis(ctx context.Context, offers []Offer) error {
	return s.Tx(ctx, func(tx *sql.Tx) error {
		stmt, err := tx.PrepareContext(ctx, `UPDATE offers SET base=?, unit_min=?, unit_max=?, analysis_json=?, search_head=?, search_desc=? WHERE id=?`)
		if err != nil {
			return err
		}
		defer stmt.Close()
		for _, o := range offers {
			var base string
			var umin, umax float64
			if p, ok := o.Analysis.Primary(); ok {
				base, umin, umax = string(p.Base), p.Min, p.Max
			}
			if _, err := stmt.ExecContext(ctx, base, umin, umax, mustJSON(o.Analysis), o.SearchHead, o.SearchDesc, o.ID); err != nil {
				return err
			}
		}
		return nil
	})
}

// OfferStats summarises the database.
type OfferStats struct {
	Offers       int       `json:"offers"`
	ActiveOffers int       `json:"active_offers"`
	Dealers      int       `json:"dealers"`
	Catalogs     int       `json:"catalogs"`
	Oldest       time.Time `json:"oldest"`
}

func (s *Store) OfferStats(ctx context.Context, now time.Time) (OfferStats, error) {
	var st OfferStats
	var oldest sql.NullInt64
	err := s.db.QueryRowContext(ctx, `SELECT COUNT(*), COALESCE(SUM(run_from <= ?1 AND run_till > ?1),0), COUNT(DISTINCT dealer_id),
		COUNT(DISTINCT catalog_id), MIN(run_from) FROM offers`, now.Unix()).
		Scan(&st.Offers, &st.ActiveOffers, &st.Dealers, &st.Catalogs, &oldest)
	if oldest.Valid {
		st.Oldest = fromUnix(oldest.Int64)
	}
	return st, err
}

func likeEscape(s string) string {
	return strings.NewReplacer(`\`, `\\`, `%`, `\%`, `_`, `\_`).Replace(s)
}

// LeafletURL opens the offer in its leaflet on etilbudsavis.no
// ("https://etilbudsavis.no/REMA-1000?publication=ID&offer=ID"), the way
// the site links offers itself.
func (o Offer) LeafletURL() string {
	if o.CatalogID == "" || o.DealerName == "" {
		return ""
	}
	u := "https://etilbudsavis.no/" + url.PathEscape(strings.ReplaceAll(strings.TrimSpace(o.DealerName), " ", "-")) +
		"?publication=" + url.QueryEscape(o.CatalogID)
	if o.ID != "" {
		u += "&offer=" + url.QueryEscape(o.ID)
	}
	return u
}
