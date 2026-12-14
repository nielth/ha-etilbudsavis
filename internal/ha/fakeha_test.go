package ha

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"ha-etilbudsavis/internal/deals"
	"ha-etilbudsavis/internal/match"
	"ha-etilbudsavis/internal/pantry"
	"ha-etilbudsavis/internal/store"
	"ha-etilbudsavis/internal/unitprice"
)

// fakeHA implements the to-do services and event endpoint of the HA REST API.
type fakeHA struct {
	mu     sync.Mutex
	items  []TodoItem
	next   int
	events []string
	notes  []string
	// noDesc: like HA's built-in Shopping list, which has no descriptions.
	noDesc bool
}

func (f *fakeHA) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if r.Header.Get("Authorization") != "Bearer tok" {
		w.WriteHeader(401)
		return
	}
	body, _ := io.ReadAll(r.Body)
	var d map[string]any
	_ = json.Unmarshal(body, &d)
	find := func(ref string) int {
		for i, it := range f.items {
			if it.UID == ref || it.Summary == ref {
				return i
			}
		}
		return -1
	}
	if _, ok := d["description"]; ok && f.noDesc && strings.HasPrefix(r.URL.Path, "/api/services/todo/") {
		w.WriteHeader(400)
		w.Write([]byte(`{"message":"Entity does not support setting field: description"}`))
		return
	}
	switch {
	case strings.HasPrefix(r.URL.Path, "/api/events/"):
		f.events = append(f.events, strings.TrimPrefix(r.URL.Path, "/api/events/"))
	case strings.HasPrefix(r.URL.Path, "/api/services/notify/"):
		f.notes = append(f.notes, d["title"].(string)+"\n"+d["message"].(string))
	case r.URL.Path == "/api/services/todo/get_items":
		json.NewEncoder(w).Encode(map[string]any{"changed_states": []any{},
			"service_response": map[string]any{"todo.handleliste": map[string]any{"items": f.items}}})
		return
	case r.URL.Path == "/api/services/todo/add_item":
		f.next++
		desc, _ := d["description"].(string)
		f.items = append(f.items, TodoItem{UID: fmt.Sprint("uid", f.next), Summary: d["item"].(string), Status: "needs_action", Description: desc})
	case r.URL.Path == "/api/services/todo/update_item":
		i := find(d["item"].(string))
		if i < 0 {
			w.WriteHeader(400)
			return
		}
		if v, ok := d["rename"].(string); ok {
			f.items[i].Summary = v
		}
		if v, ok := d["status"].(string); ok {
			f.items[i].Status = v
		}
		if v, ok := d["description"].(string); ok {
			f.items[i].Description = v
		}
	case r.URL.Path == "/api/services/todo/remove_item":
		for _, ref := range d["item"].([]any) {
			if i := find(ref.(string)); i >= 0 {
				f.items = append(f.items[:i], f.items[i+1:]...)
			}
		}
	default:
		w.WriteHeader(404)
		return
	}
	w.Write([]byte("[]"))
}

func (f *fakeHA) get(summary string) (TodoItem, bool) {
	f.mu.Lock()
	defer f.mu.Unlock()
	for _, it := range f.items {
		if it.Summary == summary {
			return it, true
		}
	}
	return TodoItem{}, false
}

func setupHA(t *testing.T) (*fakeHA, *TodoSync, *pantry.Service, store.Product) {
	t.Helper()
	fake := &fakeHA{}
	srv := httptest.NewServer(fake)
	t.Cleanup(srv.Close)
	st, err := store.Open(":memory:")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { st.Close() })
	ps := &pantry.Service{Store: st, Deals: &deals.Engine{Store: st, Config: deals.DefaultConfig()}}
	p := store.Product{Name: "Melk", StockUnit: "l", Watch: true, Rule: match.Rule{Include: []string{"melk"}, Base: unitprice.Liter}}
	if err := st.SaveProduct(context.Background(), &p, time.Now()); err != nil {
		t.Fatal(err)
	}
	ts := &TodoSync{REST: NewREST(srv.URL, "tok"), Entity: "todo.handleliste", Pantry: ps, CheckoffAddsStock: true,
		Log: slog.New(slog.NewTextHandler(io.Discard, nil))}
	return fake, ts, ps, p
}

func TestTodoSyncBothWays(t *testing.T) {
	fake, ts, ps, milk := setupHA(t)
	ctx := context.Background()

	// Ours -> HA.
	if _, err := ps.AddShopping(ctx, store.ShoppingItem{ProductID: milk.ID, Name: "Melk", Quantity: 2, Unit: "l", Note: "low"}); err != nil {
		t.Fatal(err)
	}
	if err := ts.Sync(ctx); err != nil {
		t.Fatal(err)
	}
	h, ok := fake.get("Melk 2 l")
	if !ok || h.Description != "low" {
		t.Fatalf("not in HA: %+v", fake.items)
	}
	items, _ := ps.Store.ShoppingItems(ctx, false, time.Now())
	if items[0].HAUID != h.UID {
		t.Fatalf("uid not linked: %+v", items[0])
	}

	// Quantity change on our side renames in HA.
	if _, err := ps.AddShopping(ctx, store.ShoppingItem{ProductID: milk.ID, Name: "Melk", Quantity: 1, Unit: "l"}); err != nil {
		t.Fatal(err)
	}
	_ = ts.Sync(ctx)
	if _, ok := fake.get("Melk 3 l"); !ok {
		t.Fatalf("not renamed: %+v", fake.items)
	}

	// Typed in HA -> imported.
	_ = ts.REST.TodoAdd(ctx, "todo.handleliste", "2 kg poteter", "")
	_ = ts.Sync(ctx)
	items, _ = ps.Store.ShoppingItems(ctx, false, time.Now())
	if len(items) != 2 || items[1].Name != "Poteter" || items[1].Quantity != 2 || items[1].Unit != "kg" || items[1].Reason != "ha" {
		t.Fatalf("import: %+v", items)
	}

	// Ticked in HA -> bought, stock +3 l.
	_ = ts.REST.TodoUpdate(ctx, "todo.handleliste", "Melk 3 l", "", "completed", "")
	if err := ts.Sync(ctx); err != nil {
		t.Fatal(err)
	}
	lv, _ := ps.Stock(ctx, milk)
	if lv.Quantity != 3 {
		t.Fatalf("stock after check-off: %v", lv.Quantity)
	}

	// Removed in HA -> removed here.
	_ = ts.REST.TodoRemove(ctx, "todo.handleliste", "2 kg poteter")
	_ = ts.Sync(ctx)
	items, _ = ps.Store.ShoppingItems(ctx, false, time.Now())
	if len(items) != 0 {
		t.Fatalf("not removed: %+v", items)
	}

	// Idempotent: another sync changes nothing in HA.
	before := len(fake.items)
	_ = ts.Sync(ctx)
	if len(fake.items) != before {
		t.Fatalf("sync not idempotent: %+v", fake.items)
	}
}

func TestDealNotifiedOnce(t *testing.T) {
	fake, ts, ps, milk := setupHA(t)
	n := &Notifier{REST: ts.REST, Store: ps.Store, Services: []string{"notify.mobile_app_phone"}, MinRating: deals.Excellent,
		Log: slog.New(slog.NewTextHandler(io.Discard, nil))}
	now := time.Now()
	ev := deals.Evaluation{Product: milk, Base: unitprice.Liter, Label: "kr/l", Rating: deals.Excellent, Advice: "Buy",
		Best: &deals.Observation{OfferID: "o1", Dealer: "KIWI", Heading: "LETTMELK", Price: 19.9, RunFrom: now, RunTill: now.Add(48 * time.Hour),
			Unit: unitprice.UnitPrice{Base: unitprice.Liter, Min: 19.9, Max: 19.9}}}
	for range 2 {
		if err := n.Deals(context.Background(), []deals.Evaluation{ev}, now); err != nil {
			t.Fatal(err)
		}
	}
	// A deal is an event (once), not a push.
	if len(fake.events) != 1 || fake.events[0] != "etilbudsavis_deal" || len(fake.notes) != 0 {
		t.Fatalf("events %v notes %v", fake.events, fake.notes)
	}

	// The weekly digest pushes it, once per week. Without Claude the rule
	// digest lists products rated min_rating or better.
	for range 2 {
		if err := n.Weekly(context.Background(), []deals.Evaluation{ev}, nil, nil, now); err != nil {
			t.Fatal(err)
		}
	}
	if len(fake.events) != 2 || fake.events[1] != "etilbudsavis_weekly" || len(fake.notes) != 1 ||
		!strings.HasPrefix(fake.notes[0], "Melk: 19,90 kr/l at KIWI\n") {
		t.Fatalf("events %v notes %v", fake.events, fake.notes)
	}
}

func TestTodoWithoutDescriptions(t *testing.T) {
	fake, ts, ps, milk := setupHA(t)
	fake.noDesc = true
	ctx := context.Background()
	if _, err := ps.AddShopping(ctx, store.ShoppingItem{ProductID: milk.ID, Name: "Melk", Quantity: 2, Unit: "l", Note: "low"}); err != nil {
		t.Fatal(err)
	}
	for range 2 {
		if err := ts.Sync(ctx); err != nil {
			t.Fatal(err)
		}
	}
	if _, ok := fake.get("Melk 2 l"); !ok || len(fake.items) != 1 {
		t.Fatalf("items %+v", fake.items)
	}
}

func TestShoppingItemOnSale(t *testing.T) {
	fake, ts, ps, milk := setupHA(t)
	n := &Notifier{REST: ts.REST, Store: ps.Store, Services: []string{"notify.mobile_app_phone"}, MinRating: deals.Excellent,
		Log: slog.New(slog.NewTextHandler(io.Discard, nil))}
	ctx := context.Background()
	now := time.Now()
	offer := func(id, heading, dealer string, price float64) store.Offer {
		return store.Offer{ID: id, CatalogID: "c", DealerName: dealer, Heading: heading, Price: price,
			RunFrom: now.Add(-time.Hour), RunTill: now.Add(72 * time.Hour), SearchHead: match.Normalize(heading)}
	}
	if _, err := ps.Store.UpsertOffers(ctx, []store.Offer{
		offer("r1", "Jasmin ris 1 kg", "KIWI", 29.9),
		offer("r2", "Riskrem", "REMA 1000", 24.9),
		offer("r3", "Paprikaris", "SPAR", 19.9),
		offer("m1", "Lettmelk", "KIWI", 19.9),
	}, now); err != nil {
		t.Fatal(err)
	}
	for _, it := range []store.ShoppingItem{{Name: "Ris"}, {Name: "Melk", ProductID: milk.ID}} {
		if _, err := ps.AddShopping(ctx, it); err != nil {
			t.Fatal(err)
		}
	}
	for range 2 {
		if err := n.Shopping(ctx, now); err != nil {
			t.Fatal(err)
		}
	}
	// One push for the untracked item, once; riskrem and paprikaris are not
	// rice, and tracked milk is left to the deal events and digest.
	if len(fake.notes) != 1 || !strings.HasPrefix(fake.notes[0], "🛒 Ris is on sale\nJasmin ris 1 kg, 29,90 kr at KIWI") ||
		strings.Contains(fake.notes[0], "other store") {
		t.Fatalf("notes %q", fake.notes)
	}
	// A new offer for it later is announced too.
	if _, err := ps.Store.UpsertOffers(ctx, []store.Offer{offer("r4", "Basmati RIS", "Extra", 39.9)}, now); err != nil {
		t.Fatal(err)
	}
	if err := n.Shopping(ctx, now); err != nil || len(fake.notes) != 2 || !strings.Contains(fake.notes[1], "Extra") {
		t.Fatalf("new offer: %v %q", err, fake.notes)
	}
}
