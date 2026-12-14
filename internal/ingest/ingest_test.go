package ingest

import (
	"context"
	"encoding/json"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"ha-etilbudsavis/internal/store"
	"ha-etilbudsavis/internal/tjek"
)

// A catalog's offers get the image of the page they are printed on, and the
// pages are fetched only when the catalog is.
func TestSyncStoresPageImages(t *testing.T) {
	now := time.Now()
	day := func(d int) string { return now.AddDate(0, 0, d).UTC().Format("2006-01-02T15:04:05-0700") }
	pageCalls := 0
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var out any
		switch r.URL.Path {
		case "/catalogs":
			out = []map[string]any{{"id": "CAT1", "label": "Uke 51", "run_from": day(-1), "run_till": day(5), "publication_date": day(-2),
				"offer_count": 1, "page_count": 2, "dealer": map[string]any{"id": "d1", "name": "REMA 1000"}}}
		case "/catalogs/CAT1/pages":
			pageCalls++
			out = []map[string]any{{"view": "https://img/p-1.webp", "zoom": "https://img/p-1-zoom.webp"},
				{"view": "https://img/p-2.webp", "zoom": "https://img/p-2-zoom.webp"}}
		case "/offers":
			out = []map[string]any{}
			if r.URL.Query().Get("offset") == "" || r.URL.Query().Get("offset") == "0" {
				out = []map[string]any{{"id": "O1", "catalog_id": "CAT1", "heading": "Freia storplater", "catalog_page": 2,
					"run_from": day(-1), "run_till": day(5), "pricing": map[string]any{"price": 30, "currency": "NOK"},
					"dealer": map[string]any{"id": "d1", "name": "REMA 1000"}}}
			}
		default:
			w.WriteHeader(404)
			return
		}
		json.NewEncoder(w).Encode(out)
	}))
	defer srv.Close()

	st, err := store.Open(":memory:")
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	c := tjek.New()
	c.BaseURL, c.Delay = srv.URL, 0
	s := &Syncer{Store: st, Client: c, Dealers: []string{"*"}, Log: slog.New(slog.NewTextHandler(io.Discard, nil))}
	ctx := context.Background()
	for range 2 {
		if _, err := s.Sync(ctx); err != nil {
			t.Fatal(err)
		}
	}
	o, err := st.GetOffer(ctx, "O1")
	if err != nil {
		t.Fatal(err)
	}
	if o.PageImage != "https://img/p-2-zoom.webp" {
		t.Errorf("page image %q", o.PageImage)
	}
	if u := o.LeafletURL(); u != "https://etilbudsavis.no/REMA-1000?publication=CAT1&offer=O1" {
		t.Errorf("leaflet url %q", u)
	}
	if pageCalls != 1 {
		t.Errorf("pages fetched %d times", pageCalls)
	}
}
