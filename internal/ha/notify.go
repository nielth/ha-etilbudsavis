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
	"ha-etilbudsavis/internal/match"
	"ha-etilbudsavis/internal/pantry"
	"ha-etilbudsavis/internal/store"
)

// Notifier announces deals and expiring food. Every notification is sent
// once (remembered in the database).
//
// Pushes: one weekly digest of what is worth buying, a daily "use soon",
// and "on sale" for items on the shopping list that are not tracked.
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

// Shopping pushes when an item on the shopping list that is not tracked
// (no product, or a pantry-only one) is on sale. A text search finds
// candidates; Claude (Picker) keeps those that are the item ("ris", not
// riskrem). Without Claude, every word of the item must be a word of the
// offer (allowing plural endings). Each offer is announced once per item.
func (n *Notifier) Shopping(ctx context.Context, now time.Time) error {
	items, err := n.Store.ShoppingItems(ctx, false, now)
	if err != nil {
		return err
	}
	var errs []error
	for _, it := range items {
		if it.Done || strings.TrimSpace(it.Name) == "" {
			continue
		}
		if it.ProductID != 0 {
			p, err := n.Store.GetProduct(ctx, it.ProductID)
			if err == nil && p.Watch {
				continue // tracked: deal events and the weekly digest cover it
			}
		}
		if err := n.shoppingItem(ctx, it, now); err != nil {
			errs = append(errs, fmt.Errorf("%s: %w", it.Name, err))
		}
	}
	return errors.Join(errs...)
}

func (n *Notifier) shoppingItem(ctx context.Context, it store.ShoppingItem, now time.Time) error {
	name := strings.TrimSpace(it.Name)
	words := strings.Fields(match.Normalize(name))
	if len(words) == 0 {
		return nil
	}
	found, err := n.Store.SearchOffers(ctx, words, now, "", 40)
	if err != nil {
		return err
	}
	itemKey := strings.Join(words, " ")
	// Candidates not judged before for this item.
	var fresh []store.Offer
	for _, o := range found {
		if !wordStarts(o.Heading+" "+o.Description, words, n.Picker != nil) {
			continue
		}
		if done, err := n.Store.WasNotified(ctx, "shopask:"+itemKey+":"+o.ID); err != nil {
			return err
		} else if !done {
			fresh = append(fresh, o)
		}
		if len(fresh) == 15 {
			break
		}
	}
	if len(fresh) == 0 {
		return nil
	}
	picked := map[string]string{}
	if n.Picker != nil {
		if picked, err = n.Picker.PickForItem(ctx, name, fresh); err != nil {
			return err // asked again next time
		}
	} else {
		for _, o := range fresh {
			picked[o.ID] = ""
		}
	}
	for _, o := range fresh {
		if _, err := n.Store.MarkNotified(ctx, "shopask:"+itemKey+":"+o.ID, now); err != nil {
			return err
		}
	}
	var hits []store.Offer
	labels := map[string]string{}
	for _, o := range fresh {
		if l, ok := picked[o.ID]; ok {
			hits = append(hits, o)
			labels[o.ID] = l
		}
	}
	if len(hits) == 0 {
		return nil
	}
	// The cheapest per unit first (the search sorts by unit price).
	best := hits[0]
	label := labels[best.ID]
	if label == "" {
		label = best.Heading
	}
	msg := i18n.T("%s, %s kr at %s until %s.", label, deals.FormatKr(best.Price), best.DealerName, weekdayName(best.RunTill))
	if p, ok := best.Analysis.Primary(); ok && p.Min > 0 {
		msg = i18n.T("%s, %s kr (%s %s) at %s until %s.", label, deals.FormatKr(best.Price), deals.FormatKr(p.Min),
			p.Base.Label(), best.DealerName, weekdayName(best.RunTill))
	}
	if others := stores(hits) - 1; others > 0 {
		msg += " " + i18n.T("Also on sale at %d other store(s).", others)
	}
	title := "🛒 " + i18n.T("%s is on sale", name)
	extra := map[string]any{"group": "etilbudsavis-shopping", "tag": "etilbudsavis-shopping-" + strings.ReplaceAll(itemKey, " ", "-")}
	if best.Image != "" {
		extra["image"] = best.Image
	}
	if best.PageImage != "" {
		extra["url"], extra["clickAction"] = best.PageImage, best.PageImage
	}
	data := map[string]any{"item": name, "dealer": best.DealerName, "price": best.Price, "offer": label,
		"valid_till": best.RunTill.UTC().Format(time.RFC3339), "stores": stores(hits)}
	if err := n.REST.FireEvent(ctx, "etilbudsavis_shopping_sale", data); err != nil {
		return err
	}
	if err := n.notifyAll(ctx, title, msg, extra); err != nil {
		return err
	}
	n.Log.Info("shopping item on sale", "item", name, "dealer", best.DealerName, "offers", len(hits))
	return nil
}

// wordStarts reports whether every word is in text. loose: it may start
// a longer word ("ris" in "riskrem", for Claude to judge); otherwise only
// the word itself or with a plural or definite ending ("søtpoteter").
// Never inside a word: "ris" is not in "paprikaris" or "pris".
func wordStarts(text string, words []string, loose bool) bool {
	tw := strings.Fields(match.Normalize(text))
	for _, w := range words {
		ok := false
		for _, t := range tw {
			if !strings.HasPrefix(t, w) {
				continue
			}
			switch strings.TrimPrefix(t, w) {
			case "", "e", "r", "er", "en", "et", "ene", "a":
				ok = true
			default:
				ok = loose
			}
			if ok {
				break
			}
		}
		if !ok {
			return false
		}
	}
	return true
}

func stores(offers []store.Offer) int {
	seen := map[string]bool{}
	for _, o := range offers {
		seen[strings.ToLower(o.DealerName)] = true
	}
	return len(seen)
}

// weekdayName names the last day of an offer ("fredag"). Offers run till
// midnight, so the day before when run_till is exactly at 00:00.
func weekdayName(t time.Time) string {
	t = t.Local()
	if t.Hour() == 0 && t.Minute() == 0 {
		t = t.Add(-time.Minute)
	}
	return [...]string{i18n.T("Sunday"), i18n.T("Monday"), i18n.T("Tuesday"), i18n.T("Wednesday"),
		i18n.T("Thursday"), i18n.T("Friday"), i18n.T("Saturday")}[t.Weekday()]
}
