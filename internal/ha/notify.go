package ha

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"math"
	"strings"
	"time"

	"ha-etilbudsavis/internal/aicheck"
	"ha-etilbudsavis/internal/deals"
	"ha-etilbudsavis/internal/i18n"
	"ha-etilbudsavis/internal/pantry"
	"ha-etilbudsavis/internal/store"
)

// Notifier announces deals and expiring food. Every notification is sent
// once (remembered in the database).
//
// Pushes: one weekly digest of what is worth buying, and a daily "use soon".
//
// Events (always fired, for your own automations):
//
//	etilbudsavis_deal       a watched product has a deal at or above min rating
//	etilbudsavis_weekly     the weekly digest: picks, title and message
//	etilbudsavis_expiring   daily: food expiring within N days
//	etilbudsavis_low_stock  daily: products below their minimum
type Notifier struct {
	REST      *REST
	Store     *store.Store
	Services  []string // notify.mobile_app_x ...
	MinRating deals.Rating
	PublicURL string
	// Picker lets Claude choose and write the weekly digest. nil: the
	// rule-based digest (rating at or above MinRating).
	Picker *aicheck.Checker
	Log    *slog.Logger
}

// Weekly sends one digest per leaflet week (ISO week): what is worth
// buying now. Claude writes it when a Picker is set; if that fails or is
// off, the products rated MinRating or better are listed.
func (n *Notifier) Weekly(ctx context.Context, evs []deals.Evaluation, stock map[int64]pantry.StockLevel,
	prefs []store.Preference, now time.Time) error {
	y, w := now.Local().ISOWeek()
	key := fmt.Sprintf("weekly:%d-W%02d", y, w)
	if done, err := n.Store.WasNotified(ctx, key); err != nil || done {
		return err
	}
	d, source := Digest{}, "rules"
	if n.Picker != nil {
		ad, err := n.Picker.Weekly(ctx, evs, stock, prefs, now)
		if err == nil {
			d, source = Digest(ad), "claude"
		} else {
			n.Log.Warn("weekly digest from Claude failed, using rules", "err", err)
		}
	}
	if source == "rules" {
		d = n.ruleDigest(evs)
	}
	data := map[string]any{"title": d.Title, "message": d.Message, "picks": d.Picks, "source": source, "week": w}
	if err := n.REST.FireEvent(ctx, "etilbudsavis_weekly", data); err != nil {
		return err
	}
	// One push per pick, so each shows without opening the group. Sent
	// best last: phones list the newest on top.
	byName := map[string]deals.Evaluation{}
	for _, ev := range evs {
		byName[strings.ToLower(ev.Product.Name)] = ev
	}
	var errs []error
	for i := len(d.Picks) - 1; i >= 0; i-- {
		pk := d.Picks[i]
		ev := byName[strings.ToLower(pk.Product)]
		title := strings.TrimSpace(pk.Emoji + " " + i18n.T("%s: %s %s at %s", pk.Product, deals.FormatKr(pk.UnitPrice), ev.Label, pk.Dealer))
		msg := strings.TrimSpace(pk.Buy + " " + pk.Reason)
		extra := map[string]any{"group": "etilbudsavis-weekly", "tag": "etilbudsavis-weekly-" + ev.Product.Slug}
		if url := n.productURL(ev.Product.ID); url != "" {
			extra["url"], extra["clickAction"] = url, url
		}
		// The picture is the offer cut out of the leaflet; a tap opens
		// the whole page it is on.
		if o, ok := pickedOffer(ev, pk); ok {
			if o.Image != "" {
				extra["image"] = o.Image
			}
			if o.PageImage != "" {
				extra["url"], extra["clickAction"] = o.PageImage, o.PageImage
			}
		}
		if err := n.notifyAll(ctx, title, msg, extra); err != nil {
			errs = append(errs, err)
		}
	}
	if len(errs) > 0 {
		return errors.Join(errs...)
	}
	_, err := n.Store.MarkNotified(ctx, key, now)
	n.Log.Info("weekly digest", "picks", len(d.Picks), "source", source)
	return err
}

// Digest is the weekly notification (same shape as aicheck.Digest).
type Digest struct {
	Title   string         `json:"title"`
	Message string         `json:"message"`
	Picks   []aicheck.Pick `json:"picks"`
}

func (n *Notifier) ruleDigest(evs []deals.Evaluation) Digest {
	var d Digest
	var lines []string
	for _, ev := range evs {
		b := ev.Best
		if !ev.Product.Watch || b == nil || ev.Rating == deals.Unknown || ev.Rating.Rank() < n.MinRating.Rank() {
			continue
		}
		d.Picks = append(d.Picks, aicheck.Pick{Product: ev.Product.Name, Dealer: b.Dealer, UnitPrice: b.Value(), Reason: ev.Advice})
		lines = append(lines, i18n.T("%s %s %s at %s (%s)", ev.Product.Name, deals.FormatKr(b.Value()), ev.Label, b.Dealer, ev.Rating.Label()))
	}
	d.Title = i18n.T("Buy this week (%d)", len(d.Picks))
	d.Message = strings.Join(lines, "\n")
	return d
}

// Deals fires an event for each new deal (each product and offer once).
// The push is the weekly digest.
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
		if _, err := n.Store.MarkNotified(ctx, key, now); err != nil {
			errs = append(errs, err)
		}
		n.Log.Info("deal event", "product", ev.Product.Name, "rating", ev.Rating, "dealer", b.Dealer, "unit_price", b.Value())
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

// pickedOffer finds the offer a weekly pick is about: same store, and the
// same unit price when the store has several.
func pickedOffer(ev deals.Evaluation, pk aicheck.Pick) (deals.Observation, bool) {
	var found deals.Observation
	ok := false
	for _, o := range ev.Current {
		if !strings.EqualFold(o.Dealer, pk.Dealer) {
			continue
		}
		if !ok || math.Abs(o.Value()-pk.UnitPrice) < math.Abs(found.Value()-pk.UnitPrice) {
			found, ok = o, true
		}
	}
	return found, ok
}
