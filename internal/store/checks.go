package store

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"strings"
	"time"
)

// OfferCheck is Claude's verdict on whether an offer the word rules matched
// really is the product, and how much of it the offer price buys.
type OfferCheck struct {
	Key   string `json:"key"`
	Match bool   `json:"match"`
	// Quantity in the product's base unit (kg, l, stk ...) for the offer
	// price. 0 when it could not be told.
	Quantity float64 `json:"quantity,omitempty"`
	Reason   string  `json:"reason,omitempty"`
	// Label names the offer with brand and size ("Unik tørkeruller 8 ruller").
	Label     string    `json:"label,omitempty"`
	Model     string    `json:"model"`
	CheckedAt time.Time `json:"checked_at"`
}

// OfferCheckKey identifies an offer's text and price for one product. The
// same offer is printed in several catalogs and weeks; one verdict covers
// them all. Renaming the product or changing its unit asks again.
func OfferCheckKey(p Product, o Offer) string {
	h := sha256.New()
	fmt.Fprintf(h, "%s\x00%s\x00%s\x00%s\x00%.2f",
		strings.ToLower(p.Name), p.Rule.Base, strings.ToLower(strings.TrimSpace(o.Heading)),
		strings.ToLower(strings.TrimSpace(o.Description)), o.Price)
	return hex.EncodeToString(h.Sum(nil))[:24]
}

// OfferChecks returns the verdicts for a product by key.
func (s *Store) OfferChecks(ctx context.Context, productID int64) (map[string]OfferCheck, error) {
	rows, err := s.db.QueryContext(ctx,
		`SELECT offer_key, match, quantity, reason, label, model, checked_at FROM offer_checks WHERE product_id = ?`, productID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := map[string]OfferCheck{}
	for rows.Next() {
		var c OfferCheck
		var at int64
		if err := rows.Scan(&c.Key, &c.Match, &c.Quantity, &c.Reason, &c.Label, &c.Model, &at); err != nil {
			return nil, err
		}
		c.CheckedAt = time.Unix(at, 0)
		out[c.Key] = c
	}
	return out, rows.Err()
}

// SaveOfferChecks stores verdicts, replacing older ones with the same key.
func (s *Store) SaveOfferChecks(ctx context.Context, productID int64, checks []OfferCheck) error {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	for _, c := range checks {
		if _, err := tx.ExecContext(ctx,
			`INSERT OR REPLACE INTO offer_checks (product_id, offer_key, match, quantity, reason, label, model, checked_at)
			 VALUES (?, ?, ?, ?, ?, ?, ?, ?)`,
			productID, c.Key, c.Match, c.Quantity, c.Reason, c.Label, c.Model, unix(c.CheckedAt)); err != nil {
			return err
		}
	}
	return tx.Commit()
}
