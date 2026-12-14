package seed

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"testing"
	"time"

	"ha-etilbudsavis/internal/deals"
	"ha-etilbudsavis/internal/ingest"
	"ha-etilbudsavis/internal/store"
	"ha-etilbudsavis/internal/tjek"
)

func fixtureStore(t *testing.T) *store.Store {
	t.Helper()
	b, err := os.ReadFile("../../testdata/offers_2026w51.json")
	if err != nil {
		t.Fatal(err)
	}
	var raw []tjek.Offer
	if err := json.Unmarshal(b, &raw); err != nil {
		t.Fatal(err)
	}
	st, err := store.Open(":memory:")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { st.Close() })
	var offers []store.Offer
	for _, o := range raw {
		offers = append(offers, ingest.Convert(o))
	}
	if _, err := st.UpsertOffers(context.Background(), offers, time.Now()); err != nil {
		t.Fatal(err)
	}
	return st
}

// The example household must import cleanly.
func TestExampleImports(t *testing.T) {
	f, err := Load("../../examples/household.yaml")
	if err != nil {
		t.Fatal(err)
	}
	st := fixtureStore(t)
	res, err := Apply(context.Background(), st, f, time.Now())
	if err != nil {
		t.Fatal(err)
	}
	if res.Products == 0 {
		t.Fatal("no products")
	}
}

// EXPLORE=1 prints what each example product matches in the fixture week.
func TestExploreExampleMatches(t *testing.T) {
	if os.Getenv("EXPLORE") == "" {
		t.Skip("set EXPLORE=1")
	}
	f, err := Load("../../examples/household.yaml")
	if err != nil {
		t.Fatal(err)
	}
	st := fixtureStore(t)
	ctx := context.Background()
	if _, err := Apply(ctx, st, f, time.Now()); err != nil {
		t.Fatal(err)
	}
	eng := &deals.Engine{Store: st, Config: deals.DefaultConfig()}
	now := time.Date(2026, 12, 15, 12, 0, 0, 0, time.UTC)
	evs, err := eng.EvaluateAll(ctx, now)
	if err != nil {
		t.Fatal(err)
	}
	for _, ev := range evs {
		fmt.Printf("\n== %s (%s) %d offers\n", ev.Product.Name, ev.Label, len(ev.Current))
		for _, o := range ev.Current {
			fmt.Printf("   %7.2f-%-7.2f %-6s %-11s %-38.38q %.60q\n", o.Unit.Min, o.Unit.Max, o.Unit.Source, o.Dealer, o.Heading, o.Description)
		}
	}
}
