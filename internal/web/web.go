// Package web serves a small read-only UI (price history charts, deals,
// inventory, recipes, shopping list), a JSON API, and the MCP endpoint.
package web

import (
	"context"
	"crypto/subtle"
	"embed"
	"encoding/json"
	"errors"
	"fmt"
	"html/template"
	"io"
	"log/slog"
	"net/http"
	"net/url"
	"sort"
	"strconv"
	"strings"
	"time"

	"kjokkenhjelp/internal/app"
	"kjokkenhjelp/internal/deals"
	"kjokkenhjelp/internal/i18n"
	"kjokkenhjelp/internal/match"
	"kjokkenhjelp/internal/pantry"
	"kjokkenhjelp/internal/photo"
	"kjokkenhjelp/internal/store"
)

//go:embed templates/*.html
var templatesFS embed.FS

type Server struct {
	App   *app.App
	MCP   http.Handler // may be nil
	Log   *slog.Logger
	pages map[string]*template.Template
}

func New(a *app.App, mcpHandler http.Handler, log *slog.Logger) (*Server, error) {
	funcs := template.FuncMap{
		"kr":   deals.FormatKr,
		"qty":  pantry.FormatQty,
		"date": i18n.Day,
		"dateY": func(t time.Time) string {
			if t.IsZero() {
				return "–"
			}
			return i18n.Date(t, true)
		},
		"short": func(t time.Time) string { return i18n.Date(t, t.Year() != time.Now().Year()) },
		"pdate": func(t *time.Time) string {
			if t == nil {
				return ""
			}
			return i18n.Date(*t, true)
		},
		"t":    i18n.T,
		"lang": func() string { return string(i18n.Current()) },
		"reason": func(r string) string {
			switch r {
			case "low_stock":
				return i18n.T("low stock")
			case "deal":
				return i18n.T("deal")
			case "recipe":
				return i18n.T("recipe")
			case "ha":
				return i18n.T("Home Assistant")
			case "manual":
				return i18n.T("added")
			}
			return r
		},
		"pct": func(p *float64) string {
			if p == nil {
				return ""
			}
			return fmt.Sprintf("%+.0f%%", *p)
		},
		"ratingLabel": deals.Rating.Label,
		"spark":       Sparkline,
		"lower":       strings.ToLower,
		"slotColor":   func(d string) template.CSS { return template.CSS(seriesVar(slotFor(d))) },
	}
	// One template set per page, so each page can define its own blocks.
	pages := map[string]*template.Template{}
	for _, name := range []string{"dashboard", "product", "search", "inventory", "recipes", "recipe", "shopping", "tracked"} {
		t, err := template.New(name).Funcs(funcs).ParseFS(templatesFS, "templates/layout.html", "templates/"+name+".html")
		if err != nil {
			return nil, fmt.Errorf("template %s: %w", name, err)
		}
		pages[name] = t
	}
	return &Server{App: a, MCP: mcpHandler, Log: log, pages: pages}, nil
}

// Handler returns the routes.
func (s *Server) Handler() http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("GET /{$}", s.dashboard)
	mux.HandleFunc("GET /product/{id}", s.product)
	mux.HandleFunc("GET /search", s.search)
	mux.HandleFunc("GET /inventory", s.inventory)
	mux.HandleFunc("GET /recipes", s.recipes)
	mux.HandleFunc("GET /recipe/{id}", s.recipe)
	mux.HandleFunc("GET /shopping", s.shopping)
	if s.App.Meny != nil {
		mux.HandleFunc("GET /tracked", s.tracked)
		mux.HandleFunc("GET /tracked/{id}/photo", s.trackedPhoto)
		mux.HandleFunc("POST /tracked/{id}/photo", s.uploadPhoto)
		mux.HandleFunc("POST /tracked/{id}/photo/delete", s.deletePhoto)
	}
	mux.HandleFunc("GET /healthz", func(w http.ResponseWriter, _ *http.Request) { w.Write([]byte("ok")) })

	api := http.NewServeMux()
	api.HandleFunc("GET /api/state", s.apiState)
	api.HandleFunc("GET /api/products", s.apiProducts)
	api.HandleFunc("GET /api/products/{id}", s.apiProduct)
	api.HandleFunc("GET /api/search", s.apiSearch)
	api.HandleFunc("POST /api/sync", s.apiSync)
	mux.Handle("/api/", s.auth(api))
	if s.MCP != nil {
		mux.Handle("/mcp", s.auth(s.MCP))
		mux.Handle("/mcp/", s.auth(s.MCP))
	}
	return s.logRequests(mux)
}

func (s *Server) auth(next http.Handler) http.Handler {
	token := s.App.Cfg.HTTP.Token
	if token == "" {
		return next
	}
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		got := strings.TrimPrefix(r.Header.Get("Authorization"), "Bearer ")
		// Home Assistant's MCP client cannot send headers, so a direct LAN
		// request may carry the token in the URL (?token=...). Not through
		// a proxy: its access log would keep the token.
		if got == "" && r.Header.Get("X-Forwarded-For") == "" {
			got = r.URL.Query().Get("token")
		}
		if subtle.ConstantTimeCompare([]byte(got), []byte(token)) != 1 {
			w.Header().Set("WWW-Authenticate", `Bearer realm="kjokkenhjelp"`)
			http.Error(w, "unauthorized", http.StatusUnauthorized)
			return
		}
		next.ServeHTTP(w, r)
	})
}

func (s *Server) logRequests(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		start := time.Now()
		next.ServeHTTP(w, r)
		if r.URL.Path != "/healthz" {
			s.Log.Debug("http", "method", r.Method, "path", r.URL.Path, "dur", time.Since(start).Round(time.Millisecond))
		}
	})
}

func (s *Server) render(w http.ResponseWriter, name string, data map[string]any) {
	data["Page"] = name
	data["Tracking"] = s.App.Meny != nil
	if _, ok := data["Q"]; !ok {
		data["Q"] = ""
	}
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	if err := s.pages[name].ExecuteTemplate(w, name+".html", data); err != nil {
		s.Log.Error("render", "page", name, "err", err)
	}
}

func (s *Server) fail(w http.ResponseWriter, err error) {
	if errors.Is(err, store.ErrNotFound) {
		http.Error(w, "not found", http.StatusNotFound)
		return
	}
	s.Log.Error("http", "err", err)
	http.Error(w, err.Error(), http.StatusInternalServerError)
}

// --- pages -----------------------------------------------------------------

type productRow struct {
	Eval  deals.Evaluation
	Stock pantry.StockLevel
}

type category struct {
	Name string
	Rows []productRow
}

func (s *Server) dashboard(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	st, err := s.App.State(ctx)
	if err != nil {
		s.fail(w, err)
		return
	}
	cats := map[string]*category{}
	var order []string
	var buyNow []deals.Evaluation
	for _, ev := range st.Evaluations {
		name := ev.Product.Category
		if name == "" {
			name = "Other"
		}
		c, ok := cats[name]
		if !ok {
			c = &category{Name: name}
			cats[name] = c
			order = append(order, name)
		}
		c.Rows = append(c.Rows, productRow{Eval: ev, Stock: st.Stock[ev.Product.ID]})
		if ev.Best != nil && ev.Rating.Rank() >= deals.Good.Rank() && ev.Product.Watch {
			buyNow = append(buyNow, ev)
		}
	}
	sort.SliceStable(buyNow, func(i, j int) bool { return buyNow[i].Rating.Rank() > buyNow[j].Rating.Rank() })
	var list []category
	for _, n := range order {
		list = append(list, *cats[n])
	}
	s.render(w, "dashboard", map[string]any{"Categories": list, "BuyNow": buyNow, "State": st, "Now": time.Now()})
}

func (s *Server) productByID(ctx context.Context, idStr string) (store.Product, error) {
	id, err := strconv.ParseInt(idStr, 10, 64)
	if err != nil {
		return s.App.Store.FindProduct(ctx, idStr)
	}
	return s.App.Store.GetProduct(ctx, id)
}

func (s *Server) product(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	p, err := s.productByID(ctx, r.PathValue("id"))
	if err != nil {
		s.fail(w, err)
		return
	}
	now := time.Now()
	ev, err := s.App.Deals.EvaluateProduct(ctx, p, now)
	if err != nil {
		s.fail(w, err)
		return
	}
	lv, err := s.App.Pantry.Stock(ctx, p)
	if err != nil {
		s.fail(w, err)
		return
	}
	chart, legend := PriceChart(ev, now)
	ruleJSON, _ := json.MarshalIndent(p.Rule, "", "  ")
	s.render(w, "product", map[string]any{"Eval": ev, "Stock": lv, "Chart": chart, "Legend": legend, "Rule": string(ruleJSON), "Now": now})
}

func (s *Server) search(w http.ResponseWriter, r *http.Request) {
	q := strings.TrimSpace(r.URL.Query().Get("q"))
	history := r.URL.Query().Get("history") == "1"
	var offers []store.Offer
	if q != "" {
		at := time.Now()
		if history {
			at = time.Time{}
		}
		var err error
		offers, err = s.App.Store.SearchOffers(r.Context(), strings.Fields(match.Normalize(q)), at, r.URL.Query().Get("dealer"), 200)
		if err != nil {
			s.fail(w, err)
			return
		}
	}
	s.render(w, "search", map[string]any{"Q": q, "History": history, "Offers": offers})
}

func (s *Server) inventory(w http.ResponseWriter, r *http.Request) {
	inv, err := s.App.Pantry.Inventory(r.Context(), false)
	if err != nil {
		s.fail(w, err)
		return
	}
	exp, err := s.App.Pantry.Expiring(r.Context(), s.App.Cfg.Notify.ExpiryDays)
	if err != nil {
		s.fail(w, err)
		return
	}
	s.render(w, "inventory", map[string]any{"Inventory": inv, "Expiring": exp, "Now": time.Now()})
}

func (s *Server) recipes(w http.ResponseWriter, r *http.Request) {
	sg, err := s.App.Pantry.SuggestRecipes(r.Context(), 0)
	if err != nil {
		s.fail(w, err)
		return
	}
	s.render(w, "recipes", map[string]any{"Suggestions": sg})
}

func (s *Server) recipe(w http.ResponseWriter, r *http.Request) {
	id, err := strconv.ParseInt(r.PathValue("id"), 10, 64)
	if err != nil {
		http.NotFound(w, r)
		return
	}
	rec, err := s.App.Store.GetRecipe(r.Context(), id)
	if err != nil {
		s.fail(w, err)
		return
	}
	servings, _ := strconv.Atoi(r.URL.Query().Get("servings"))
	st, err := s.App.Pantry.RecipeStatusWithBlock(r.Context(), rec, servings)
	if err != nil {
		s.fail(w, err)
		return
	}
	s.render(w, "recipe", map[string]any{"Status": st})
}

func (s *Server) shopping(w http.ResponseWriter, r *http.Request) {
	items, err := s.App.Store.ShoppingItems(r.Context(), true, time.Now())
	if err != nil {
		s.fail(w, err)
		return
	}
	s.render(w, "shopping", map[string]any{"Items": items})
}

// --- JSON API --------------------------------------------------------------

func writeJSON(w http.ResponseWriter, v any) {
	w.Header().Set("Content-Type", "application/json")
	enc := json.NewEncoder(w)
	enc.SetIndent("", "  ")
	_ = enc.Encode(v)
}

func (s *Server) apiState(w http.ResponseWriter, r *http.Request) {
	st, err := s.App.State(r.Context())
	if err != nil {
		s.fail(w, err)
		return
	}
	writeJSON(w, st)
}

func (s *Server) apiProducts(w http.ResponseWriter, r *http.Request) {
	evs, err := s.App.Deals.EvaluateAll(r.Context(), time.Now())
	if err != nil {
		s.fail(w, err)
		return
	}
	writeJSON(w, evs)
}

func (s *Server) apiProduct(w http.ResponseWriter, r *http.Request) {
	p, err := s.productByID(r.Context(), r.PathValue("id"))
	if err != nil {
		s.fail(w, err)
		return
	}
	ev, err := s.App.Deals.EvaluateProduct(r.Context(), p, time.Now())
	if err != nil {
		s.fail(w, err)
		return
	}
	writeJSON(w, ev)
}

func (s *Server) apiSearch(w http.ResponseWriter, r *http.Request) {
	q := r.URL.Query()
	at := time.Now()
	if q.Get("history") == "1" {
		at = time.Time{}
	}
	offers, err := s.App.Store.SearchOffers(r.Context(), strings.Fields(match.Normalize(q.Get("q"))), at, q.Get("dealer"), 200)
	if err != nil {
		s.fail(w, err)
		return
	}
	writeJSON(w, offers)
}

func (s *Server) apiSync(w http.ResponseWriter, r *http.Request) {
	run, err := s.App.SyncNow(r.Context())
	if err != nil {
		run.Error = err.Error()
	}
	writeJSON(w, run)
}

// --- calorie-tracked recipes (meny database) and their photos --------------

type trackedRow struct {
	ID                   int
	Name                 string
	Portions             string
	Kcal, Protein, Fiber string
	HasPhoto             bool
	Version              int64
}

func (s *Server) tracked(w http.ResponseWriter, r *http.Request) {
	recipes, err := s.App.Meny.Recipes(r.Context())
	if err != nil {
		s.fail(w, err)
		return
	}
	have, err := s.App.Store.RecipePhotoIDs(r.Context())
	if err != nil {
		s.fail(w, err)
		return
	}
	var rows []trackedRow
	for _, rec := range recipes {
		per := rec.Portions
		if per <= 0 {
			per = 1
		}
		m := rec.Total().Scale(1 / per).Round()
		rows = append(rows, trackedRow{ID: rec.ID, Name: rec.Name, Portions: strconv.FormatFloat(rec.Portions, 'f', -1, 64),
			Kcal: strconv.FormatFloat(m.Kcal, 'f', -1, 64), Protein: strconv.FormatFloat(m.Protein, 'f', -1, 64),
			Fiber: strconv.FormatFloat(m.Fiber, 'f', -1, 64), HasPhoto: have[rec.ID], Version: time.Now().Unix()})
	}
	s.render(w, "tracked", map[string]any{"Recipes": rows, "Error": r.URL.Query().Get("error")})
}

// trackedID is the {id} of a recipe that is the user's.
func (s *Server) trackedID(r *http.Request) (int, error) {
	id, err := strconv.Atoi(r.PathValue("id"))
	if err != nil {
		return 0, store.ErrNotFound
	}
	rec, err := s.App.Meny.Recipe(r.Context(), strconv.Itoa(id))
	if err != nil || rec.ID != id {
		return 0, store.ErrNotFound
	}
	return id, nil
}

func (s *Server) trackedPhoto(w http.ResponseWriter, r *http.Request) {
	id, err := strconv.Atoi(r.PathValue("id"))
	if err != nil {
		http.NotFound(w, r)
		return
	}
	b, err := s.App.Store.RecipePhoto(r.Context(), id)
	if err != nil {
		s.fail(w, err)
		return
	}
	if b == nil {
		http.NotFound(w, r)
		return
	}
	w.Header().Set("Content-Type", "image/jpeg")
	w.Header().Set("Cache-Control", "private, max-age=86400")
	w.Write(b)
}

func (s *Server) uploadPhoto(w http.ResponseWriter, r *http.Request) {
	id, err := s.trackedID(r)
	if err != nil {
		s.fail(w, err)
		return
	}
	back := func(msg string) {
		u := fmt.Sprintf("/tracked#r%d", id)
		if msg != "" {
			u = "/tracked?error=" + url.QueryEscape(msg) + fmt.Sprintf("#r%d", id)
		}
		http.Redirect(w, r, u, http.StatusSeeOther)
	}
	r.Body = http.MaxBytesReader(w, r.Body, photo.MaxInput+1<<20)
	f, _, err := r.FormFile("photo")
	if err != nil {
		back(i18n.T("No picture received."))
		return
	}
	defer f.Close()
	b, err := io.ReadAll(f)
	if err != nil {
		back(i18n.T("No picture received."))
		return
	}
	jpg, err := photo.Shrink(b)
	if err != nil {
		back(err.Error())
		return
	}
	if err := s.App.Store.SaveRecipePhoto(r.Context(), id, jpg, "upload", time.Now()); err != nil {
		s.fail(w, err)
		return
	}
	back("")
}

func (s *Server) deletePhoto(w http.ResponseWriter, r *http.Request) {
	id, err := s.trackedID(r)
	if err != nil {
		s.fail(w, err)
		return
	}
	if err := s.App.Store.DeleteRecipePhoto(r.Context(), id); err != nil {
		s.fail(w, err)
		return
	}
	http.Redirect(w, r, fmt.Sprintf("/tracked#r%d", id), http.StatusSeeOther)
}
