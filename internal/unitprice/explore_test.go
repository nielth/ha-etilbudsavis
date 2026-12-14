package unitprice

import (
	"encoding/json"
	"fmt"
	"os"
	"regexp"
	"testing"
)

type fixtureOffer struct {
	ID          string `json:"id"`
	Heading     string `json:"heading"`
	Description string `json:"description"`
	Pricing     struct {
		Price    float64  `json:"price"`
		PrePrice *float64 `json:"pre_price"`
	} `json:"pricing"`
	Quantity struct {
		Unit *struct {
			Symbol string `json:"symbol"`
			SI     struct {
				Symbol string  `json:"symbol"`
				Factor float64 `json:"factor"`
			} `json:"si"`
		} `json:"unit"`
		Size   struct{ From, To float64 } `json:"size"`
		Pieces struct{ From, To float64 } `json:"pieces"`
	} `json:"quantity"`
	Dealer struct{ Name string } `json:"dealer"`
}

func loadFixture(t *testing.T) []fixtureOffer {
	t.Helper()
	b, err := os.ReadFile("../../testdata/offers_2026w51.json")
	if err != nil {
		t.Fatal(err)
	}
	var out []fixtureOffer
	if err := json.Unmarshal(b, &out); err != nil {
		t.Fatal(err)
	}
	return out
}

func (o fixtureOffer) input() Input {
	in := Input{Heading: o.Heading, Description: o.Description, Price: o.Pricing.Price,
		SizeFrom: o.Quantity.Size.From, SizeTo: o.Quantity.Size.To,
		PiecesFrom: o.Quantity.Pieces.From, PiecesTo: o.Quantity.Pieces.To}
	if o.Pricing.PrePrice != nil {
		in.PrePrice = *o.Pricing.PrePrice
	}
	if u := o.Quantity.Unit; u != nil {
		in.UnitSymbol, in.SIUnit, in.SIFactor = u.Symbol, u.SI.Symbol, u.SI.Factor
	}
	return in
}

func TestExploreFixture(t *testing.T) {
	if os.Getenv("EXPLORE") == "" {
		t.Skip("set EXPLORE=1")
	}
	var mism, stated, verified, computed, none int
	for _, o := range loadFixture(t) {
		a := Analyze(o.input())
		p, ok := a.Primary()
		if !ok {
			none++
			continue
		}
		switch p.Source {
		case Stated:
			stated++
		case Verified:
			verified++
		case Computed:
			computed++
		}
		for _, up := range a.Prices {
			if up.Mismatch {
				mism++
				fmt.Printf("MISMATCH %-10s %-35.35q %q price=%v %v\n   -> %+v\n", o.Dealer.Name, o.Heading, o.Description, o.Pricing.Price, o.Quantity, up)
			}
		}
	}
	fmt.Printf("verified=%d stated=%d computed=%d none=%d mismatches=%d\n", verified, stated, computed, none, mism)
}

func TestExploreMissed(t *testing.T) {
	if os.Getenv("EXPLORE") == "" {
		t.Skip("set EXPLORE=1")
	}
	re := regexp.MustCompile(`(?i)\d+[,.]\d\d\s*(?:kr)?\s*(?:/|pr\.?|per)\s*\S+|(?:/|pr\.?|per)\s*(?:kg|l|liter|stk|hg)\.?\s*\d`)
	n := 0
	for _, o := range loadFixture(t) {
		a := Analyze(o.input())
		hasStated := false
		for _, p := range append(a.Prices, a.Regular...) {
			if p.Source != Computed {
				hasStated = true
			}
		}
		if !hasStated && re.MatchString(o.Description) {
			n++
			fmt.Printf("MISSED %-10s %-30.30q %q\n", o.Dealer.Name, o.Heading, o.Description)
		}
	}
	fmt.Println("missed", n)
}
