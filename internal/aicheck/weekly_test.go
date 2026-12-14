package aicheck

import "testing"

func TestCheckDigest(t *testing.T) {
	products := []weekProduct{{Name: "Tine smør", Offers: []weekOffer{{Dealer: "REMA 1000", value: 89.8}}}}
	input := `{"products":[{"product":"Tine smør","offers_this_week":[{"store":"REMA 1000","unit_price":"89,80 kr/kg"}],"lowest_sale_price_seen":"84,90 kr/kg"}]}`
	pick := Pick{Product: "Tine smør", Dealer: "REMA 1000", UnitPrice: 89.8}
	for _, c := range []struct {
		name string
		d    Digest
		ok   bool
	}{
		{"good", Digest{Title: "Ukens kjøp (1)", Message: "🧈 Tine smør 89,80 kr/kg hos REMA 1000. Nær laveste (84,90), kjøp 2 pk.", Picks: []Pick{pick}}, true},
		{"no picks", Digest{}, true},
		{"invented price", Digest{Title: "x", Message: "Tine smør 79,90 kr/kg hos REMA 1000", Picks: []Pick{pick}}, false},
		{"computed saving", Digest{Title: "x", Message: "Tine smør 89,80 kr/kg, spar 45 kr", Picks: []Pick{pick}}, false},
		{"unknown product", Digest{Title: "x", Message: "Melk", Picks: []Pick{{Product: "Melk", Dealer: "REMA 1000", UnitPrice: 89.8}}}, false},
		{"wrong store", Digest{Title: "x", Message: "Tine smør", Picks: []Pick{{Product: "Tine smør", Dealer: "KIWI", UnitPrice: 89.8}}}, false},
	} {
		if err := checkDigest(c.d, products, input); (err == nil) != c.ok {
			t.Errorf("%s: err %v", c.name, err)
		}
	}
}
