package ha

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"strings"
	"time"

	"ha-etilbudsavis/internal/deals"
	"ha-etilbudsavis/internal/i18n"
	"ha-etilbudsavis/internal/pantry"
	"ha-etilbudsavis/internal/store"
)

// Notifier announces deals and expiring food. Every notification is sent
// once (remembered in the database).
//
// Events (always fired, for your own automations):
//
//	etilbudsavis_deal       a watched product has a deal at or above min rating
//	etilbudsavis_expiring   daily: food expiring within N days
//	etilbudsavis_low_stock  daily: products below their minimum
type Notifier struct {
	REST      *REST
	Store     *store.Store
	Services  []string // notify.mobile_app_x ...
	MinRating deals.Rating
	PublicURL string
	Log       *slog.Logger
}

// Deals notifies about new deals. Each (product, offer) pair once.
func (n *Notifier) Deals(ctx context.Context, evs []deals.Evaluation, now time.Time) error {
	var errs []error
	for _, ev := range evs {
		b := ev.Best
		if !ev.Product.Watch || b == nil || ev.Rating.Rank() < n.MinRating.Rank() || ev.Rating == deals.Unknown {
			continue
		}
		key := fmt.Sprintf("deal:%d:%s", ev.Product.ID, b.OfferID)
		if done, err := n.Store.WasNotified(ctx, key); err != nil || done {
			if err != nil {
				errs = append(errs, err)
			}
			continue
		}
		data := map[string]any{
			"product": ev.Product.Name, "product_id": ev.Product.ID, "slug": ev.Product.Slug, "rating": ev.Rating,
			"unit_price": b.Value(), "unit": ev.Label, "price": b.Price, "dealer": b.Dealer, "heading": b.Heading,
			"valid_from": b.RunFrom.UTC().Format(time.RFC3339), "valid_till": b.RunTill.UTC().Format(time.RFC3339),
			"advice": ev.Advice, "image": b.Image, "vs_lowest_pct": ev.VsLowestPct,
		}
		if ev.Stats.Lowest != nil {
			data["lowest_price"], data["lowest_dealer"] = ev.Stats.Lowest.Value(), ev.Stats.Lowest.Dealer
		}
		url := n.productURL(ev.Product.ID)
		if url != "" {
			data["url"] = url
		}
		if err := n.REST.FireEvent(ctx, "etilbudsavis_deal", data); err != nil {
			errs = append(errs, err)
			continue
		}
		title := i18n.T("%s: %s %s at %s", ev.Product.Name, deals.FormatKr(b.Value()), ev.Label, b.Dealer)
		msg := i18n.T("%s\n%s, %s kr. Until %s.", ev.Advice, b.Heading, deals.FormatKr(b.Price), i18n.Day(b.RunTill))
		extra := map[string]any{"group": "etilbudsavis-deals", "tag": "etilbudsavis-deal-" + ev.Product.Slug}
		if b.Image != "" {
			extra["image"] = b.Image
		}
		if url != "" {
			extra["url"], extra["clickAction"] = url, url
		}
		if err := n.notifyAll(ctx, title, msg, extra); err != nil {
			errs = append(errs, err)
		}
		if _, err := n.Store.MarkNotified(ctx, key, now); err != nil {
			errs = append(errs, err)
		}
		n.Log.Info("deal notified", "product", ev.Product.Name, "rating", ev.Rating, "dealer", b.Dealer, "unit_price", b.Value())
	}
	return errors.Join(errs...)
}

// Daily sends one digest per day of expiring food and low stock.
func (n *Notifier) Daily(ctx context.Context, expiring []pantry.ExpiringLot, low []pantry.StockLevel, now time.Time) error {
	day := now.Local().Format("2006-01-02")
	var errs []error
	if len(expiring) > 0 {
		key := "expiring:" + day
		if done, err := n.Store.WasNotified(ctx, key); err == nil && !done {
			var items []map[string]any
			var lines []string
			for _, l := range expiring {
				items = append(items, map[string]any{"product": l.Product, "quantity": l.Quantity, "unit": l.Unit,
					"best_before": dateStr(l.BestBefore), "days_left": l.DaysLeft, "location": l.Location})
				lines = append(lines, fmt.Sprintf("%s (%s %s) %s", l.Product, trimFloat(l.Quantity), l.Unit, daysText(l.DaysLeft)))
			}
			if err := n.REST.FireEvent(ctx, "etilbudsavis_expiring", map[string]any{"items": items}); err != nil {
				errs = append(errs, err)
			} else {
				if err := n.notifyAll(ctx, i18n.T("Use soon"), strings.Join(lines, "\n"), map[string]any{"tag": "etilbudsavis-expiring"}); err != nil {
					errs = append(errs, err)
				}
				_, _ = n.Store.MarkNotified(ctx, key, now)
			}
		}
	}
	if len(low) > 0 {
		key := "low:" + day
		if done, err := n.Store.WasNotified(ctx, key); err == nil && !done {
			// Low stock is an event only (no push): it also lands on the
			// shopping list via "Fill shopping list".
			var items []map[string]any
			for _, l := range low {
				items = append(items, map[string]any{"product": l.Product.Name, "quantity": l.Quantity, "unit": l.Unit, "min": l.Product.MinStock})
			}
			if err := n.REST.FireEvent(ctx, "etilbudsavis_low_stock", map[string]any{"items": items}); err != nil {
				errs = append(errs, err)
			} else {
				_, _ = n.Store.MarkNotified(ctx, key, now)
			}
		}
	}
	return errors.Join(errs...)
}

func (n *Notifier) notifyAll(ctx context.Context, title, msg string, data map[string]any) error {
	var errs []error
	for _, s := range n.Services {
		if err := n.REST.Notify(ctx, s, title, msg, data); err != nil {
			errs = append(errs, fmt.Errorf("%s: %w", s, err))
		}
	}
	return errors.Join(errs...)
}

func (n *Notifier) productURL(id int64) string {
	if n.PublicURL == "" {
		return ""
	}
	return fmt.Sprintf("%s/product/%d", strings.TrimRight(n.PublicURL, "/"), id)
}

func daysText(d int) string {
	switch {
	case d < 0:
		return i18n.T("expired %d day(s) ago", -d)
	case d == 0:
		return i18n.T("expires today")
	case d == 1:
		return i18n.T("expires tomorrow")
	}
	return i18n.T("in %d days", d)
}
