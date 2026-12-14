package unitprice

import (
	"math"
	"testing"
)

// q builds an Input like the Tjek API reports it.
func q(heading, desc string, price float64, unit string, size, sizeTo, pieces float64) Input {
	in := Input{Heading: heading, Description: desc, Price: price, UnitSymbol: unit,
		SizeFrom: size, SizeTo: sizeTo, PiecesFrom: pieces, PiecesTo: pieces}
	switch unit {
	case "g":
		in.SIUnit, in.SIFactor = "kg", 0.001
	case "kg":
		in.SIUnit, in.SIFactor = "kg", 1
	case "ml":
		in.SIUnit, in.SIFactor = "l", 0.001
	case "l":
		in.SIUnit, in.SIFactor = "l", 1
	case "pcs":
		in.SIUnit, in.SIFactor = "pcs", 1
	}
	return in
}

func TestAnalyzeRealOffers(t *testing.T) {
	cases := []struct {
		name     string
		in       Input
		base     Base
		min, max float64
		source   Source
		mismatch bool
	}{
		{"kiwi pr. kg after number", q("EVERGOOD KAFFE", "500 g, filtermalt/hele bønner, pr. kg 155,80", 77.9, "g", 500, 500, 1), KG, 155.8, 155.8, Verified, false},
		{"jacobs parenthesis", q("Kyllingfilet strimler", "400g, Prior (174,75/kg)", 69.9, "g", 400, 400, 1), KG, 174.75, 174.75, Verified, false},
		{"rema number before", q("EDAMER VELLAGRET", "Tine, 850 g, 164,71 pr. kg", 140, "g", 850, 850, 1), KG, 164.71, 164.71, Verified, false},
		{"bunnpris /KG", q("KJØTTDEIG STORFE", "400 g u/salt & vann 14% Gilde pr. pk 147,50/KG", 59, "g", 400, 400, 1), KG, 147.5, 147.5, Verified, false},
		{"coop Pr kg", q("COOP KJØTTDEIG", "KUPP\nNORSK STORFE\n400 g. Pr pk. Pr kg 162,25\nFørpris 85,90\nSPAR 24%", 64.9, "g", 400, 400, 1), KG, 162.25, 162.25, Verified, false},
		{"joker range enh.pris", q("Medisterkaker/ Karbonader", "Gilde, 800/720 g Enh.pris 87,38/97,08 pr. kg Førpris 114,90/119,00", 69.9, "g", 720, 800, 1), KG, 87.38, 97.08, Verified, false},
		{"sold by weight", q("PINNEKJØTT", "Ca. 1,2 kg, urøkt, lam, First Price, pr. kg", 109, "kg", 1, 1, 1), KG, 109, 109, Computed, false},
		{"multipack liter", q("HAMAR JULEBRUS", "6 x 0,33 liter, u/sukker, pr. l 39,90", 79, "l", 0.33, 0.33, 6), Liter, 39.9, 39.9, Verified, false},
		{"api says 1 piece for 10-pack", q("COCA-COLA ORIGNAL/ZERO BOKSER 10 PK", "10 x 0,33 l. Pr pk. Pr l 24,21 Førpris fra 105,90 - 107,90\n+ PANT", 79.9, "l", 0.33, 0.33, 1), Liter, 24.21, 24.21, Verified, false},
		{"multipack without stated", q("PEPSI MAX", "12 x 330 ml", 99, "ml", 330, 330, 1), Liter, 25, 25, Computed, false},
		{"3 for 20", q("Smultringer", "Bakehuset, 34 g\nFAST JULEPRIS\n3 for 20", 20, "g", 34, 34, 3), KG, 196.08, 196.08, Computed, false},
		{"per hg", q("NYSTEKT RIBBE", "Krydret. Pr kg 299,00\nPr hg", 29.9, "g", 100, 100, 1), KG, 299, 299, Verified, false},
		{"thousands", q("Dr. Oetker Sugar Decorations", "11 g. Pr pk\nPr kg 3627,27", 39.9, "g", 11, 11, 1), KG, 3627.27, 3627.27, Verified, false},
		{"original is not current", q("COCA-COLA ZERO", "*Partivare!\nkun 14,88 PR. FLASKE\n8X1,5L (9,92/L) + PANT\nORIGINAL 129,00 (10,75/L)\nFØRPRIS 155,00", 119, "l", 1.5, 1.5, 8), Liter, 9.92, 9.92, Verified, false},
		{"drained weight kept and flagged", q("Delikat julesild 3 pk", "720 g. Pr pk Pr kg 349,82", 99, "g", 720, 720, 1), KG, 349.82, 349.82, Stated, true},
		{"api 3 pieces wrong", q("EKTE MAJONES", "495 g, Mills, pr. kg 80,61 3-pk. BILLIG PARTIVARE!", 39.9, "g", 495, 495, 3), KG, 80.61, 80.61, Stated, true},
		{"leaflet typo loses", q("FARRIS/BRIS/FRUS 1,5 L", "Utvalget kan variere. Fra 125,00/l Førpris fra 31,90-37,90", 60, "l", 1.5, 1.5, 3), Liter, 13.33, 13.33, Computed, true},
		{"60 x 0,33 with api pieces 3", q("BRUSBRETT", "60 x 0,33 l. Fra 18,13/l 1 brett fra 188,90\nKUN 5,98 PR BOKS", 359, "l", 0.33, 0.33, 3), Liter, 18.13, 18.13, Verified, false},
		{"fra lower bound", q("FREIA STORE PLATER", "PLUKK & MIKS\nFra 150 g. Fra 166,67/kg 1 stk 59,90", 100, "g", 150, 150, 3), KG, 166.67, 222.22, Stated, false},
		{"weight-priced variant", q("LUTEFISK AV SKREI", "Hel. Pr kg\nSkivet 249,00 pr kg", 229, "kg", 1, 1, 1), KG, 229, 249, Verified, false},
		{"dot decimal per piece", q("AVOKADO SPISEMODEN", "2 stk pr. pk 17.50 /STK", 35, "pcs", 2, 2, 1), Piece, 17.5, 17.5, Verified, false},
		{"pack of candles", q("Telys Maxi 16 stk", "FAST LAVPRIS\n100 % naturlig, laget av rapsolje\n4,99/stk", 79.9, "pcs", 1, 1, 1), Piece, 4.99, 4.99, Verified, false},
		{"holdbart kr/kg", q("TAFFELOST", "400g - 124,75 pr kg BF: 08.05.2027", 49.9, "g", 400, 400, 1), KG, 124.75, 124.75, Verified, false},
		{"spar en dash range", q("Poteter", "Gartner/Bjertnæs & Hoel, et utvalg, 400–1500 g 19,93–74,75/kg", 29.9, "g", 400, 1500, 1), KG, 19.93, 74.75, Verified, false},
		{"per meter", q("Aluminiumsfolie 2 x 20 m", "1,25/m\nEveryday", 49.9, "pcs", 1, 1, 1), Meter1, 125, 125, Stated, false},
		{"pr kg fra", q("Strandaskinke", "120/135 g. Pr pk Pr kg fra 591,85 Førpris 83,90/89,90", 79.9, "g", 120, 135, 1), KG, 591.85, 665.83, Verified, false},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			a := Analyze(c.in)
			p, ok := a.Get(c.base)
			if !ok {
				t.Fatalf("no %s price in %+v", c.base, a.Prices)
			}
			if !approx(p.Min, c.min) || !approx(p.Max, c.max) {
				t.Errorf("got %.2f-%.2f, want %.2f-%.2f (%+v)", p.Min, p.Max, c.min, c.max, p)
			}
			if p.Source != c.source {
				t.Errorf("source %s, want %s", p.Source, c.source)
			}
			if p.Mismatch != c.mismatch {
				t.Errorf("mismatch %v, want %v (%+v)", p.Mismatch, c.mismatch, p)
			}
		})
	}
}

func TestRegularPrice(t *testing.T) {
	a := Analyze(q("PINNEKJØTT", "Ca. 1,5 kg, kappet, urøkt/røkt, Gilde, pr. kg", 249, "kg", 1, 1, 1))
	a2 := Analyze(Input{Heading: "PINNEKJØTT", Description: "Ca. 1,5 kg, kappet, pr. kg", Price: 249, PrePrice: 359,
		SIUnit: "kg", SIFactor: 1, SizeFrom: 1, SizeTo: 1, PiecesFrom: 1, PiecesTo: 1})
	if len(a.Regular) != 0 {
		t.Errorf("no pre price, want no regular, got %+v", a.Regular)
	}
	r, ok := a2.GetRegular(KG)
	if !ok || !approx(r.Min, 359) {
		t.Errorf("regular = %+v", a2.Regular)
	}
	// Stated "Førpris 159,00–229,00 pr. kg" is a regular price, never the current one.
	a3 := Analyze(q("Ferskvarer fra Folkets", "Førpris 159,00–229,00 pr. kg\npr. kg", 149, "kg", 1, 1, 1))
	if p, _ := a3.Get(KG); !approx(p.Min, 149) {
		t.Errorf("current = %+v", a3.Prices)
	}
	if r, ok := a3.GetRegular(KG); !ok || !approx(r.Min, 159) || !approx(r.Max, 229) {
		t.Errorf("regular = %+v", a3.Regular)
	}
}

func TestFlags(t *testing.T) {
	a := Analyze(q("COOP FETTUCCINE", "300 g. Pr pk. Pr kg 89,67 Ikke medlem? 36,90", 36.9, "g", 300, 300, 1))
	if !a.MemberOnly {
		t.Error("want member flag")
	}
	b := Analyze(q("Smultringer", "Bakehuset, 34 g\n3 for 20", 20, "g", 34, 34, 3))
	if b.Multibuy != "3 for 20" {
		t.Errorf("multibuy %q", b.Multibuy)
	}
	c := Analyze(q("COOP SALAT", "2 FOR 50,-\nVasket.", 50, "g", 125, 200, 2))
	if c.Multibuy != "2 for 50" {
		t.Errorf("multibuy %q", c.Multibuy)
	}
}

func TestParseNumber(t *testing.T) {
	for in, want := range map[string]float64{"155,80": 155.8, "17.50": 17.5, "1.299,00": 1299, "39,-": 39, "3627,27": 3627.27, "1.299": 1299, "3.2": 3.2, "12": 12} {
		got, ok := parseNumber(in)
		if !ok || !approx(got, want) {
			t.Errorf("parseNumber(%q) = %v, want %v", in, got, want)
		}
	}
}

func TestPrimaryPrefersWeight(t *testing.T) {
	a := Analyze(q("EGG", "18 stk. 1,062 kg, pr. kg 56,40", 59.9, "pcs", 18, 18, 1))
	p, _ := a.Primary()
	if p.Base != KG || !approx(p.Min, 56.4) {
		t.Errorf("primary %+v", p)
	}
	s, ok := a.Get(Piece)
	if !ok || !approx(s.Min, 3.33) {
		t.Errorf("per egg %+v", s)
	}
}

func approx(a, b float64) bool { return math.Abs(a-b) < 0.011 }
