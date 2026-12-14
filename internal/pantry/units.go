package pantry

import (
	"fmt"
	"strings"

	"ha-etilbudsavis/internal/unitprice"
)

type dimension string

const (
	mass   dimension = "mass"   // base: g
	volume dimension = "volume" // base: ml
	count  dimension = "count"  // base: stk
)

type unitDef struct {
	dim    dimension
	factor float64 // in base units
	canon  string
}

var unitTable = map[string]unitDef{
	"g": {mass, 1, "g"}, "gram": {mass, 1, "g"}, "gr": {mass, 1, "g"},
	"hg": {mass, 100, "hg"},
	"kg": {mass, 1000, "kg"}, "kilo": {mass, 1000, "kg"},
	"ml": {volume, 1, "ml"},
	"cl": {volume, 10, "cl"},
	"dl": {volume, 100, "dl"},
	"l":  {volume, 1000, "l"}, "liter": {volume, 1000, "l"}, "ltr": {volume, 1000, "l"},
	"ss": {volume, 15, "ss"}, "spiseskje": {volume, 15, "ss"}, "tbsp": {volume, 15, "ss"},
	"ts": {volume, 5, "ts"}, "teskje": {volume, 5, "ts"}, "tsp": {volume, 5, "ts"},
	"stk": {count, 1, "stk"}, "": {count, 1, "stk"}, "pcs": {count, 1, "stk"}, "stykk": {count, 1, "stk"},
}

// NormalizeUnit returns the canonical spelling ("Kilo" -> "kg"). Unknown
// units (pk, boks, fedd) are kept lowercase and only convert to themselves.
func NormalizeUnit(u string) string {
	u = strings.ToLower(strings.TrimSpace(strings.TrimSuffix(strings.TrimSpace(u), ".")))
	if d, ok := unitTable[u]; ok {
		return d.canon
	}
	return u
}

// Convert converts a quantity between units of the same dimension.
func Convert(q float64, from, to string) (float64, error) {
	f, t := NormalizeUnit(from), NormalizeUnit(to)
	if f == t {
		return q, nil
	}
	df, okF := unitTable[f]
	dt, okT := unitTable[t]
	if !okF || !okT || df.dim != dt.dim {
		return 0, fmt.Errorf("cannot convert %s to %s", unitOrStk(from), unitOrStk(to))
	}
	return q * df.factor / dt.factor, nil
}

func unitOrStk(u string) string {
	if strings.TrimSpace(u) == "" {
		return "stk"
	}
	return u
}

// BaseForUnit guesses the price comparison base from a stock unit.
func BaseForUnit(u string) unitprice.Base {
	switch unitTable[NormalizeUnit(u)].dim {
	case mass:
		return unitprice.KG
	case volume:
		return unitprice.Liter
	}
	return unitprice.Piece
}

// ToBase converts a quantity to the amount in a price base (kg, l, stk),
// so it can be multiplied by a unit price.
func ToBase(q float64, unit string, base unitprice.Base) (float64, bool) {
	var target string
	switch base {
	case unitprice.KG:
		target = "kg"
	case unitprice.Liter:
		target = "l"
	case unitprice.Piece:
		target = "stk"
	default:
		return 0, false
	}
	v, err := Convert(q, unit, target)
	return v, err == nil
}
