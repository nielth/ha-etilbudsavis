package deals

import (
	"strings"
	"testing"
	"time"

	"ha-etilbudsavis/internal/match"
	"ha-etilbudsavis/internal/store"
	"ha-etilbudsavis/internal/unitprice"
)

var now = time.Date(2026, 12, 16, 12, 0, 0, 0, time.UTC)

func week(n int) time.Time { return now.AddDate(0, 0, 7*n).Truncate(24 * time.Hour) }

func obs(dealer string, weeksAgo int, kr float64) Observation {
	from := week(-weeksAgo)
	return Observation{OfferID: dealer + from.String(), Dealer: dealer, Heading: "KYLLINGFILET", RunFrom: from, RunTill: from.AddDate(0, 0, 6),
		Unit: unitprice.UnitPrice{Base: unitprice.KG, Min: kr, Max: kr, Source: unitprice.Verified}}
}

func product() store.Product {
	return store.Product{ID: 1, Name: "Kyllingfilet", Watch: true, Rule: match.Rule{Include: []string{"kyllingfilet"}, Base: unitprice.KG}}
}

func TestPackagePriceTrap(t *testing.T) {
	// 150 kr/kg on sale earlier, now "on sale" again at 300 kr/kg (same
	// package price, half the size). Must say wait, and point at 150.
	h := []Observation{obs("KIWI", 3, 150), obs("REMA 1000", 2, 160), obs("Extra", 1, 155), obs("KIWI", 0, 300)}
	ev := Evaluate(product(), h, now, DefaultConfig())
	if ev.Rating != Poor {
		t.Fatalf("rating %s, want poor: %s", ev.Rating, ev.Advice)
	}
	if ev.Stats.Lowest == nil || ev.Stats.Lowest.Value() != 150 || ev.Stats.Lowest.Dealer != "KIWI" {
		t.Errorf("lowest %+v", ev.Stats.Lowest)
	}
	if !strings.Contains(ev.Advice, "Wait") || !strings.Contains(ev.Advice, "150,00") {
		t.Errorf("advice %q", ev.Advice)
	}
	if ev.VsLowestPct == nil || *ev.VsLowestPct != 100 {
		t.Errorf("vs lowest %v", ev.VsLowestPct)
	}
}

func TestBackAtLowIsExcellent(t *testing.T) {
	h := []Observation{obs("KIWI", 4, 150), obs("REMA 1000", 3, 300), obs("Extra", 2, 280), obs("MENY", 0, 152)}
	ev := Evaluate(product(), h, now, DefaultConfig())
	if ev.Rating != Excellent {
		t.Fatalf("rating %s: %s", ev.Rating, ev.Advice)
	}
	h = append(h, obs("Obs", 0, 140))
	ev = Evaluate(product(), h, now, DefaultConfig())
	if ev.Rating != Excellent || ev.Best.Dealer != "Obs" || !strings.Contains(ev.Advice, "new low") {
		t.Fatalf("want new low at Obs, got %s %s: %s", ev.Rating, ev.Best.Dealer, ev.Advice)
	}
}

func TestGoodAndAverage(t *testing.T) {
	h := []Observation{obs("A", 5, 150), obs("B", 4, 200), obs("C", 3, 210), obs("D", 2, 220), obs("E", 1, 250)}
	ev := Evaluate(product(), append(h, obs("F", 0, 190)), now, DefaultConfig())
	if ev.Rating != Good {
		t.Errorf("190 vs median 210: %s", ev.Rating)
	}
	ev = Evaluate(product(), append(h, obs("F", 0, 225)), now, DefaultConfig())
	if ev.Rating != Average {
		t.Errorf("225 vs median 210: %s", ev.Rating)
	}
}

func TestTargetAndUnknown(t *testing.T) {
	p := product()
	ev := Evaluate(p, []Observation{obs("KIWI", 0, 140)}, now, DefaultConfig())
	if ev.Rating != Unknown {
		t.Errorf("no history: %s", ev.Rating)
	}
	p.TargetPrice = 150
	ev = Evaluate(p, []Observation{obs("KIWI", 0, 140)}, now, DefaultConfig())
	if ev.Rating != Excellent {
		t.Errorf("below target: %s", ev.Rating)
	}
}

func TestNoOfferAndUpcoming(t *testing.T) {
	h := []Observation{obs("KIWI", 3, 150), obs("REMA 1000", 2, 160)}
	ev := Evaluate(product(), h, now, DefaultConfig())
	if ev.Rating != NoOffer || !strings.Contains(ev.Advice, "150,00") {
		t.Errorf("%s %q", ev.Rating, ev.Advice)
	}
	next := obs("Extra", -1, 149) // starts next week
	ev = Evaluate(product(), append(h, next), now, DefaultConfig())
	if ev.Best == nil || ev.Best.Dealer != "Extra" || len(ev.Upcoming) != 1 || ev.Rating != Excellent {
		t.Errorf("upcoming: %+v %s", ev.Best, ev.Rating)
	}
}

func TestDealerWeekDedup(t *testing.T) {
	// Same chain, same week, two leaflets: counts as one sale week.
	a, b := obs("KIWI", 2, 150), obs("KIWI", 2, 150)
	b.OfferID = "other"
	ev := Evaluate(product(), []Observation{a, b, obs("REMA 1000", 1, 170)}, now, DefaultConfig())
	if ev.Stats.Weeks != 2 {
		t.Errorf("weeks %d", ev.Stats.Weeks)
	}
}

func TestFormatKr(t *testing.T) {
	for v, want := range map[float64]string{1234.5: "1 234,50", 9.9: "9,90", 1000000: "1 000 000,00", 0: "0,00"} {
		if got := FormatKr(v); got != want {
			t.Errorf("%v: %q want %q", v, got, want)
		}
	}
}

func TestObserveUsesChecks(t *testing.T) {
	p := product()
	c := match.Compile(p.Rule)
	offer := func(id, heading string, price float64, src unitprice.Source, perKg float64) store.Offer {
		o := store.Offer{ID: id, DealerName: "KIWI", Heading: heading, Price: price, RunFrom: week(0), RunTill: week(1)}
		if perKg > 0 {
			o.Analysis.Prices = []unitprice.UnitPrice{{Base: unitprice.KG, Min: perKg, Max: perKg, Source: src}}
		}
		return o
	}
	cold := offer("a", "KYLLINGFILETPÅLEGG", 39.9, unitprice.Computed, 266)
	guessed := offer("b", "KYLLINGFILET 1 KG", 129, unitprice.Computed, 258) // parser read 500 g
	verified := offer("c", "KYLLINGFILET", 99, unitprice.Verified, 165)
	noSize := offer("d", "KYLLINGFILET STOR PK", 189, "", 0)
	offers := []store.Offer{cold, guessed, verified, noSize}

	// Without verdicts: the word rule takes all that have a kg price.
	if got := Observe(p, c, offers, nil); len(got) != 3 {
		t.Fatalf("without checks: %d observations, want 3", len(got))
	}

	checks := map[string]store.OfferCheck{}
	for _, ck := range []struct {
		o     store.Offer
		match bool
		qty   float64
	}{{cold, false, 0}, {guessed, true, 1}, {verified, true, 0.5}, {noSize, true, 1.5}} {
		k := store.OfferCheckKey(p, ck.o)
		checks[k] = store.OfferCheck{Key: k, Match: ck.match, Quantity: ck.qty}
	}
	got := map[string]unitprice.UnitPrice{}
	for _, o := range Observe(p, c, offers, checks) {
		got[o.OfferID] = o.Unit
	}
	if _, ok := got["a"]; ok {
		t.Error("rejected offer kept")
	}
	if u := got["b"]; u.Min != 129 || u.Source != unitprice.Checked {
		t.Errorf("guessed size: %+v, want 129 kr/kg from Claude", u)
	}
	if u := got["c"]; u.Min != 165 || u.Source != unitprice.Verified {
		t.Errorf("verified price replaced: %+v", u)
	}
	if u := got["d"]; u.Min != 126 || u.Source != unitprice.Checked {
		t.Errorf("missing size: %+v, want 126 kr/kg from Claude", u)
	}
}
