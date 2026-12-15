// Package app wires the parts together and runs the background loops.
package app

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"sync"
	"time"

	"ha-etilbudsavis/internal/aicheck"
	"ha-etilbudsavis/internal/config"
	"ha-etilbudsavis/internal/deals"
	"ha-etilbudsavis/internal/ha"
	"ha-etilbudsavis/internal/i18n"
	"ha-etilbudsavis/internal/ingest"
	"ha-etilbudsavis/internal/meny"
	"ha-etilbudsavis/internal/pantry"
	"ha-etilbudsavis/internal/store"
	"ha-etilbudsavis/internal/tjek"
	"ha-etilbudsavis/internal/webnutrition"
	"ha-etilbudsavis/internal/webrecipes"
)

type App struct {
	Cfg     config.Config
	Store   *store.Store
	Client  *tjek.Client
	Syncer  *ingest.Syncer
	Deals   *deals.Engine
	Pantry  *pantry.Service
	Checker *aicheck.Checker // nil without an Anthropic API key
	Recipes *webrecipes.Crawler
	Meny    *meny.Client // nil without nutrition.mysql_dsn
	// Nutrition works out recipe-website recipes' nutrition; nil without
	// Meny or Claude.
	Nutrition *webnutrition.Analyzer
	MQTT      *ha.Publisher // nil when MQTT is not configured
	REST      *ha.REST      // nil when HA is not configured
	Todo      *ha.TodoSync  // nil when HA is not configured
	Notifier  *ha.Notifier  // nil when HA is not configured
	Log       *slog.Logger

	changed chan struct{}
	syncMu  sync.Mutex
}

// New opens the database and builds the services. It does not connect.
func New(cfg config.Config, log *slog.Logger) (*App, error) {
	if loc, err := time.LoadLocation(cfg.TimeZone); err == nil {
		time.Local = loc
	}
	if err := i18n.Set(cfg.Language); err != nil {
		return nil, err
	}
	st, err := store.Open(cfg.Database)
	if err != nil {
		return nil, err
	}
	a := &App{Cfg: cfg, Store: st, Client: tjek.New(), Log: log, changed: make(chan struct{}, 1)}
	a.Syncer = &ingest.Syncer{Store: st, Client: a.Client, Dealers: cfg.Dealers, Log: log,
		Location: tjek.Location{Lat: cfg.Location.Lat, Lng: cfg.Location.Lng, RadiusM: int(cfg.Location.RadiusKm * 1000)}}
	a.Deals = &deals.Engine{Store: st, Config: deals.Config{
		Lookback:           time.Duration(cfg.Deals.LookbackDays) * 24 * time.Hour,
		ExcellentTolerance: cfg.Deals.ExcellentTolerancePct / 100,
		AverageMargin:      cfg.Deals.AverageMarginPct / 100,
		MinHistory:         cfg.Deals.MinHistory,
	}}
	a.Pantry = &pantry.Service{Store: st, Deals: a.Deals, OnChange: a.Changed}
	if cfg.AI.APIKey != "" {
		a.Checker = aicheck.New(st, cfg.AI.APIKey, cfg.AI.Model, log.With("part", "aicheck"))
	}
	a.Recipes = webrecipes.New(st, log.With("part", "recipes"))
	if cfg.Nutrition.MySQLDSN != "" {
		if a.Meny, err = meny.New(cfg.Nutrition.MySQLDSN, cfg.Nutrition.UserID); err != nil {
			st.Close()
			return nil, err
		}
		if a.Checker != nil {
			a.Nutrition = &webnutrition.Analyzer{Store: st, Foods: a.Meny, AI: a.Checker, Model: a.Checker.Model,
				Log: log.With("part", "nutrition")}
		}
	}
	if cfg.HA.URL != "" {
		a.REST = ha.NewREST(cfg.HA.URL, cfg.HA.Token)
		if cfg.HA.TodoEntity != "" {
			a.Todo = &ha.TodoSync{REST: a.REST, Entity: cfg.HA.TodoEntity, Pantry: a.Pantry,
				CheckoffAddsStock: cfg.HA.CheckoffAddsStockOrDefault(), Log: log.With("part", "todo")}
		}
		a.Notifier = &ha.Notifier{REST: a.REST, Store: st, Services: cfg.HA.NotifyServices,
			MinRating: deals.Rating(cfg.Notify.MinRating), PublicURL: cfg.HTTP.PublicURL, Picker: a.Checker, Log: log.With("part", "notify")}
	}
	return a, nil
}

func (a *App) Close() {
	if a.Meny != nil {
		a.Meny.Close()
	}
	if a.MQTT != nil {
		a.MQTT.Close()
	}
	a.Store.Close()
}

// Changed schedules a Home Assistant refresh (debounced).
func (a *App) Changed() {
	select {
	case a.changed <- struct{}{}:
	default:
	}
}

// ConnectMQTT starts the MQTT publisher if configured.
func (a *App) ConnectMQTT() error {
	c := a.Cfg.MQTT
	if c.URL == "" {
		return nil
	}
	a.MQTT = &ha.Publisher{Prefix: c.DiscoveryPrefix, Base: c.BaseTopic, Log: a.Log.With("part", "mqtt"),
		Current: func() (ha.State, error) { return a.State(context.Background()) },
		OnStockSet: func(slug string, v float64) {
			ctx := context.Background()
			p, err := a.Store.FindProduct(ctx, slug)
			if err != nil {
				a.Log.Warn("stock set for unknown product", "slug", slug)
				return
			}
			if _, err := a.Pantry.SetStock(ctx, p, v, p.StockUnit); err != nil {
				a.Log.Error("set stock", "product", p.Name, "err", err)
			}
			a.Changed()
		},
		OnCommand: func(cmd string) {
			ctx := context.Background()
			switch cmd {
			case "sync":
				if _, err := a.SyncNow(ctx); err != nil {
					a.Log.Error("sync from HA", "err", err)
				}
			case "generate":
				if _, err := a.Pantry.Generate(ctx, pantry.GenerateOptions{LowStock: true, Deals: true}); err != nil {
					a.Log.Error("generate shopping list", "err", err)
				}
				a.Changed()
			default:
				a.Log.Warn("unknown command", "cmd", cmd)
			}
		},
	}
	return a.MQTT.Connect(ha.MQTTOptions{URL: c.URL, Username: c.Username, Password: c.Password, ClientID: c.ClientID})
}

// State collects everything Home Assistant shows.
func (a *App) State(ctx context.Context) (ha.State, error) {
	now := time.Now()
	evs, err := a.Deals.EvaluateAll(ctx, now)
	if err != nil {
		return ha.State{}, err
	}
	stock := map[int64]pantry.StockLevel{}
	for _, ev := range evs {
		lv, err := a.Pantry.Stock(ctx, ev.Product)
		if err != nil {
			return ha.State{}, err
		}
		stock[ev.Product.ID] = lv
	}
	shopping, err := a.Store.ShoppingItems(ctx, false, now)
	if err != nil {
		return ha.State{}, err
	}
	expiring, err := a.Pantry.Expiring(ctx, a.Cfg.Notify.ExpiryDays)
	if err != nil {
		return ha.State{}, err
	}
	last, err := a.Store.LastSync(ctx)
	if err != nil {
		return ha.State{}, err
	}
	stats, err := a.Store.OfferStats(ctx, now)
	if err != nil {
		return ha.State{}, err
	}
	return ha.State{Evaluations: evs, Stock: stock, Shopping: shopping, Expiring: expiring, LastSync: last, Stats: stats,
		PublicURL: a.Cfg.HTTP.PublicURL, MinRating: deals.Rating(a.Cfg.Notify.MinRating)}, nil
}

// SyncNow fetches offers, then notifies and refreshes Home Assistant.
func (a *App) SyncNow(ctx context.Context) (store.SyncRun, error) {
	a.syncMu.Lock()
	defer a.syncMu.Unlock()
	run, err := a.Syncer.Sync(ctx)
	if err != nil {
		a.Log.Error("sync finished with errors", "err", err)
	} else {
		a.Log.Info("sync done", "catalogs", run.Catalogs, "new_offers", run.OffersNew, "seen", run.OffersSeen)
	}
	if a.Checker != nil {
		// Without verdicts the word rules alone decide, as before.
		if cErr := a.Checker.CheckAll(ctx, time.Now()); cErr != nil {
			a.Log.Error("offer check", "err", cErr)
		}
	}
	if a.Notifier != nil {
		evs, evErr := a.Deals.EvaluateAll(ctx, time.Now())
		if evErr == nil {
			if nErr := a.Notifier.Deals(ctx, evs, time.Now()); nErr != nil {
				a.Log.Error("deal notifications", "err", nErr)
			}
		}
		if nErr := a.Notifier.Shopping(ctx, time.Now()); nErr != nil {
			a.Log.Error("shopping list notifications", "err", nErr)
		}
	}
	a.Changed()
	return run, err
}

// Run blocks until ctx is cancelled.
func (a *App) Run(ctx context.Context) {
	var wg sync.WaitGroup
	if a.Meny != nil {
		if err := a.Meny.Ping(ctx); err != nil {
			a.Log.Error("nutrition: cannot reach the meny database; calorie tools will fail until it can", "err", err)
		} else {
			a.Log.Info("nutrition: meny database connected", "user", a.Cfg.Nutrition.UserID)
		}
	}
	loops := []func(context.Context){a.syncLoop, a.refreshLoop, a.dailyLoop, a.weeklyLoop, a.recipesLoop}
	if a.Todo != nil {
		loops = append(loops, a.todoLoop)
	}
	if a.Nutrition != nil {
		loops = append(loops, a.nutritionLoop)
	}
	for _, l := range loops {
		wg.Add(1)
		go func() {
			defer wg.Done()
			l(ctx)
		}()
	}
	wg.Wait()
}

func (a *App) syncLoop(ctx context.Context) {
	interval := a.Cfg.SyncInterval
	first := time.Duration(0)
	if last, err := a.Store.LastSync(ctx); err == nil && last != nil && last.FinishedAt != nil && last.Error == "" {
		if since := time.Since(*last.FinishedAt); since < interval {
			first = interval - since
		}
	}
	a.Log.Info("next sync", "in", first.Round(time.Second))
	timer := time.NewTimer(first)
	defer timer.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-timer.C:
			_, _ = a.SyncNow(ctx)
			timer.Reset(interval)
		}
	}
}

func (a *App) refreshLoop(ctx context.Context) {
	for {
		select {
		case <-ctx.Done():
			return
		case <-a.changed:
		}
		// Debounce bursts (a recipe consuming ten ingredients).
		select {
		case <-ctx.Done():
			return
		case <-time.After(1500 * time.Millisecond):
		}
		if a.MQTT != nil {
			a.MQTT.Refresh()
		}
		if a.Todo != nil {
			if err := a.Todo.Sync(ctx); err != nil {
				a.Log.Warn("todo sync", "err", err)
			}
		}
	}
}

func (a *App) todoLoop(ctx context.Context) {
	t := time.NewTicker(a.Cfg.HA.TodoPoll)
	defer t.Stop()
	for {
		if err := a.Todo.Sync(ctx); err != nil && !errors.Is(err, context.Canceled) {
			a.Log.Warn("todo sync", "err", err)
		}
		select {
		case <-ctx.Done():
			return
		case <-t.C:
		}
	}
}

func (a *App) dailyLoop(ctx context.Context) {
	at, _ := time.Parse("15:04", a.Cfg.Notify.DailyAt)
	for {
		now := time.Now()
		next := time.Date(now.Year(), now.Month(), now.Day(), at.Hour(), at.Minute(), 0, 0, time.Local)
		if !next.After(now) {
			next = next.AddDate(0, 0, 1)
		}
		select {
		case <-ctx.Done():
			return
		case <-time.After(time.Until(next)):
		}
		a.daily(ctx)
	}
}

// weeklyLoop sends the weekly digest at notifications.weekly_day/weekly_at.
// Started later that week (after a restart), it sends it at once; the
// digest itself is only sent once per week.
func (a *App) weeklyLoop(ctx context.Context) {
	if a.Notifier == nil {
		return
	}
	at, _ := time.Parse("15:04", a.Cfg.Notify.WeeklyAt)
	day := a.Cfg.Notify.Weekday()
	slot := func(now time.Time) time.Time {
		// This week's send time (weeks start on Monday, like ISO weeks).
		offset := (int(day) + 6) % 7
		monday := now.AddDate(0, 0, -((int(now.Weekday()) + 6) % 7))
		d := monday.AddDate(0, 0, offset)
		return time.Date(d.Year(), d.Month(), d.Day(), at.Hour(), at.Minute(), 0, 0, time.Local)
	}
	for {
		now := time.Now()
		next := slot(now)
		if !now.Before(next) {
			a.weekly(ctx)
			next = slot(now.AddDate(0, 0, 7))
		}
		select {
		case <-ctx.Done():
			return
		case <-time.After(time.Until(next)):
		}
	}
}

func (a *App) weekly(ctx context.Context) {
	now := time.Now()
	st, err := a.State(ctx)
	if err != nil {
		a.Log.Error("weekly digest", "err", err)
		return
	}
	prefs, err := a.Store.Preferences(ctx)
	if err != nil {
		a.Log.Error("weekly digest", "err", err)
		return
	}
	if err := a.Notifier.Weekly(ctx, st.Evaluations, st.Stock, prefs, now); err != nil {
		a.Log.Error("weekly digest", "err", err)
	}
}

func (a *App) daily(ctx context.Context) {
	now := time.Now()
	if err := a.Store.PurgeShopping(ctx, now.AddDate(0, 0, -14)); err != nil {
		a.Log.Error("purge shopping", "err", err)
	}
	if a.Notifier == nil {
		a.Changed()
		return
	}
	expiring, err := a.Pantry.Expiring(ctx, a.Cfg.Notify.ExpiryDays)
	if err != nil {
		a.Log.Error("expiring", "err", err)
		return
	}
	inv, err := a.Pantry.Inventory(ctx, false)
	if err != nil {
		a.Log.Error("inventory", "err", err)
		return
	}
	var low []pantry.StockLevel
	for _, lv := range inv {
		if lv.Low {
			low = append(low, lv)
		}
	}
	if err := a.Notifier.Daily(ctx, expiring, low, now); err != nil {
		a.Log.Error("daily notifications", "err", err)
	}
	a.Changed()
}

// RecipeSources are the configured recipe websites.
func (a *App) RecipeSources() []webrecipes.Source {
	var out []webrecipes.Source
	for _, s := range a.Cfg.Recipes.Sources {
		out = append(out, webrecipes.Source{Name: s.Name, Sitemap: s.Sitemap})
	}
	return out
}

// SyncRecipes crawls every recipe website now.
func (a *App) SyncRecipes(ctx context.Context) error {
	srcs := a.RecipeSources()
	if len(srcs) == 0 {
		return webrecipes.ErrNoSources
	}
	var errs []error
	for _, src := range srcs {
		if _, err := a.Recipes.Sync(ctx, src); err != nil {
			errs = append(errs, fmt.Errorf("%s: %w", src.Name, err))
		}
	}
	return errors.Join(errs...)
}

// recipesLoop checks the recipe websites for new recipes every
// recipes.every (a week by default). A crawl cut short by a restart is
// finished at the next start, since only unseen pages are fetched.
func (a *App) recipesLoop(ctx context.Context) {
	if len(a.Cfg.Recipes.Sources) == 0 {
		return
	}
	for {
		next := a.Cfg.Recipes.Every
		for _, src := range a.RecipeSources() {
			last, err := a.Store.LastWebRecipeSync(ctx, src.Name)
			if err != nil {
				a.Log.Warn("recipes", "err", err)
				next = min(next, time.Hour)
				continue
			}
			if due := time.Until(last.Add(a.Cfg.Recipes.Every)); due > 0 {
				next = min(next, due)
				continue
			}
			if _, err := a.Recipes.Sync(ctx, src); err != nil {
				if ctx.Err() != nil {
					return
				}
				a.Log.Warn("recipes sync", "source", src.Name, "err", err)
				next = min(next, time.Hour) // try again soon
			}
		}
		select {
		case <-ctx.Done():
			return
		case <-time.After(next):
		}
	}
}

// nutritionLoop works out the nutrition of recipe-website recipes in the
// background: a batch at a time while there are new ones, then hourly to
// pick up recipes found by the weekly crawl.
func (a *App) nutritionLoop(ctx context.Context) {
	const batch = 10
	for {
		wait := time.Hour
		n, err := a.Nutrition.Run(ctx, batch)
		switch {
		case ctx.Err() != nil:
			return
		case err != nil:
			a.Log.Warn("recipe nutrition", "err", err)
			wait = 10 * time.Minute
		case n > 0:
			done, todo, _ := a.Store.CountWebNutrition(ctx)
			a.Log.Info("recipe nutrition", "worked_out", done, "left", todo)
			wait = 2 * time.Second
		}
		select {
		case <-ctx.Done():
			return
		case <-time.After(wait):
		}
	}
}
