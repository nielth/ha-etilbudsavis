package match

import (
	"testing"

	"ha-etilbudsavis/internal/unitprice"
)

func TestMatchText(t *testing.T) {
	c := Compile(Rule{Include: []string{"kyllingfilet", "kylling filet"}, Exclude: []string{"pålegg", "=lår"}, Base: unitprice.KG})
	cases := map[string]bool{
		"KYLLINGFILET":          true,
		"Kyllingfilet strimler": true,
		"KYLLING-FILET":         true, // punctuation folds to space
		"Kyllingfiletpålegg":    false,
		"KYLLING LÅR FILET":     false,
		"Kyllinglårfilet":       true, // "=lår" is whole word only
		"Kalkunfilet":           false,
	}
	for h, want := range cases {
		if got := c.MatchText(h, "", "KIWI"); got != want {
			t.Errorf("%q: %v want %v", h, got, want)
		}
	}
}

func TestWholeWordAndDealers(t *testing.T) {
	c := Compile(Rule{Include: []string{"=egg"}, Dealers: []string{"kiwi", "REMA 1000"}, Base: unitprice.Piece})
	if !c.MatchText("EGG 12 STK", "", "KIWI") || c.MatchText("Påskeegg", "", "KIWI") || c.MatchText("EGG", "", "MENY") {
		t.Error("whole word / dealer filter")
	}
}

func TestBoundsAndBase(t *testing.T) {
	c := Compile(Rule{Include: []string{"kaffe"}, Base: unitprice.KG, MaxUnitPrice: 600})
	ok := func(prices ...unitprice.UnitPrice) bool {
		_, m := c.Match(Candidate{Heading: "Kaffe", Prices: prices})
		return m
	}
	if !ok(unitprice.UnitPrice{Base: unitprice.KG, Min: 150, Max: 150}) {
		t.Error("150 kr/kg should match")
	}
	if ok(unitprice.UnitPrice{Base: unitprice.KG, Min: 900, Max: 900}) {
		t.Error("capsules at 900 kr/kg should not match")
	}
	if ok(unitprice.UnitPrice{Base: unitprice.Piece, Min: 50, Max: 50}) {
		t.Error("no kg price: no match")
	}
}

func TestNormalizeSlug(t *testing.T) {
	if n := Normalize("GRÄDDOST  Arla, 125g"); n != "græddost arla 125g" {
		t.Errorf("normalize %q", n)
	}
	if s := Slug("Kjøttdeig storfe"); s != "kjottdeig_storfe" {
		t.Errorf("slug %q", s)
	}
}
