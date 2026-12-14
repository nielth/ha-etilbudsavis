// Package ingest downloads grocery catalogs and stores every offer with
// its unit price analysis. Each run only refetches catalogs that changed.
package ingest

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"time"

	"ha-etilbudsavis/internal/match"
	"ha-etilbudsavis/internal/store"
	"ha-etilbudsavis/internal/tjek"
	"ha-etilbudsavis/internal/unitprice"
)

// DefaultDealers are the Norwegian grocery chains on etilbudsavis.no, by
// the names the API uses.
var DefaultDealers = []string{
	"REMA 1000", "KIWI", "Extra", "Coop Mega", "Coop Prix", "Coop Marked", "Obs",
	"Matkroken", "MENY", "SPAR", "Joker", "Nærbutikken", "Bunnpris", "Holdbart",
	"Jacobs", "Gigaboks", "Europris", "Coop Extra", "Kiwi",
}

type Syncer struct {
	Store    *store.Store
	Client   *tjek.Client
	Location tjek.Location
	// Dealers to track (names). Empty means DefaultDealers. "*" means all.
	Dealers []string
	Log     *slog.Logger
	Now     func() time.Time
}

func (s *Syncer) now() time.Time {
	if s.Now != nil {
		return s.Now()
	}
	return time.Now()
}

func (s *Syncer) allowed() func(string) bool {
	list := s.Dealers
	if len(list) == 0 {
		list = DefaultDealers
	}
	set := map[string]bool{}
	for _, d := range list {
		if d == "*" {
			return func(string) bool { return true }
		}
		set[match.Normalize(d)] = true
	}
	return func(name string) bool { return set[match.Normalize(name)] }
}

// Sync fetches catalogs and new offers.
func (s *Syncer) Sync(ctx context.Context) (store.SyncRun, error) {
	start := s.now()
	id, err := s.Store.StartSync(ctx, start)
	if err != nil {
		return store.SyncRun{}, err
	}
	run := store.SyncRun{ID: id, StartedAt: start}
	syncErr := s.sync(ctx, &run)
	fin := s.now()
	run.FinishedAt = &fin
	if syncErr != nil {
		run.Error = syncErr.Error()
	}
	if err := s.Store.FinishSync(ctx, run); err != nil && syncErr == nil {
		syncErr = err
	}
	return run, syncErr
}

func (s *Syncer) sync(ctx context.Context, run *store.SyncRun) error {
	cats, err := s.Client.Catalogs(ctx, s.Location)
	if err != nil {
		return fmt.Errorf("list catalogs: %w", err)
	}
	ok := s.allowed()
	var errs []error
	for _, c := range cats {
		if !ok(c.Dealer.Name) {
			continue
		}
		if c.OfferCount == 0 {
			// Inspiration/recipe catalogs without offers.
			continue
		}
		run.Catalogs++
		if err := s.syncCatalog(ctx, c, run); err != nil {
			s.Log.Warn("catalog sync failed", "catalog", c.ID, "dealer", c.Dealer.Name, "err", err)
			errs = append(errs, fmt.Errorf("%s %s: %w", c.Dealer.Name, c.ID, err))
		}
	}
	return errors.Join(errs...)
}

func (s *Syncer) syncCatalog(ctx context.Context, c tjek.Catalog, run *store.SyncRun) error {
	now := s.now()
	existing, err := s.Store.GetCatalog(ctx, c.ID)
	known := err == nil
	if err != nil && !errors.Is(err, store.ErrNotFound) {
		return err
	}
	// Refetch when new, changed, incomplete, or once a day while running
	// (stores occasionally fix prices in a published leaflet).
	if known && existing.OfferCount == c.OfferCount && existing.Publish.Equal(c.Publish.Time) &&
		existing.OffersSeen >= c.OfferCount && existing.HasPages && now.Sub(existing.FetchedAt) < 24*time.Hour {
		return nil
	}
	if err := s.Store.UpsertDealer(ctx, store.Dealer{ID: c.Dealer.ID, Name: c.Dealer.Name, Color: c.Dealer.Color,
		Logo: c.Dealer.Logo, Website: c.Dealer.Website}, now); err != nil {
		return err
	}
	offers, err := s.Client.CatalogOffers(ctx, c.ID)
	if err != nil {
		return err
	}
	// Page images let a tap on an offer show the whole leaflet page. Not
	// fatal: the offers are stored without them and fetched again later.
	pages, err := s.Client.CatalogPages(ctx, c.ID)
	if err != nil {
		s.Log.Warn("catalog pages", "catalog", c.ID, "err", err)
	}
	conv := make([]store.Offer, 0, len(offers))
	for _, o := range offers {
		so := Convert(o)
		if p := so.CatalogPage; p >= 1 && p <= len(pages) {
			so.PageImage = pages[p-1].Zoom
			if so.PageImage == "" {
				so.PageImage = pages[p-1].View
			}
		}
		if so.DealerName == "" {
			so.DealerName = c.Dealer.Name
		}
		if so.CatalogID == "" {
			so.CatalogID = c.ID
		}
		conv = append(conv, so)
	}
	n, err := s.Store.UpsertOffers(ctx, conv, now)
	if err != nil {
		return err
	}
	run.OffersNew += n
	run.OffersSeen += len(conv)
	s.Log.Info("catalog synced", "dealer", c.Dealer.Name, "catalog", c.ID, "label", c.Label, "offers", len(conv), "new", n)
	return s.Store.UpsertCatalog(ctx, store.Catalog{
		ID: c.ID, DealerID: c.Dealer.ID, Label: c.Label, RunFrom: c.RunFrom.Time, RunTill: c.RunTill.Time,
		Publish: c.Publish.Time, OfferCount: c.OfferCount, PageCount: c.PageCount, FetchedAt: now, OffersSeen: len(conv),
		HasPages: len(pages) > 0,
	})
}

// Convert maps an API offer to a stored offer with analysis.
func Convert(o tjek.Offer) store.Offer {
	so := store.Offer{
		ID: o.ID, CatalogID: o.CatalogID, DealerID: o.DealerID, DealerName: o.Dealer.Name,
		Heading: o.Heading, Description: o.Description, Price: o.Pricing.Price, Currency: o.Pricing.Currency,
		SizeFrom: o.Quantity.Size.From, SizeTo: o.Quantity.Size.To,
		PiecesFrom: o.Quantity.Pieces.From, PiecesTo: o.Quantity.Pieces.To,
		RunFrom: o.RunFrom.Time, RunTill: o.RunTill.Time, Image: o.Images.View, CatalogPage: o.CatalogPage,
	}
	if so.DealerID == "" {
		so.DealerID = o.Dealer.ID
	}
	if so.Image == "" {
		so.Image = o.Images.Thumb
	}
	if so.Currency == "" {
		so.Currency = "NOK"
	}
	if o.Pricing.PrePrice != nil {
		so.PrePrice = *o.Pricing.PrePrice
	}
	if o.Links.Webshop != nil {
		so.Webshop = *o.Links.Webshop
	}
	if u := o.Quantity.Unit; u != nil {
		so.UnitSymbol, so.SIUnit, so.SIFactor = u.Symbol, u.SI.Symbol, u.SI.Factor
	}
	Analyze(&so)
	return so
}

// Analyze (re)computes unit prices and search text.
func Analyze(o *store.Offer) {
	o.Analysis = unitprice.Analyze(o.Input())
	o.SearchHead = match.Normalize(o.Heading)
	o.SearchDesc = match.Normalize(o.Description)
}

// Reanalyze recomputes every stored offer, e.g. after parser changes.
func Reanalyze(ctx context.Context, st *store.Store) (int, error) {
	offers, err := st.AllOffers(ctx)
	if err != nil {
		return 0, err
	}
	for i := range offers {
		Analyze(&offers[i])
	}
	return len(offers), st.UpdateAnalysis(ctx, offers)
}
