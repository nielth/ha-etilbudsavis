// Package match decides whether an offer is an instance of one of the
// user's products ("Kyllingfilet", "Kjøttdeig", "Evergood kaffe").
//
// Norwegian builds compounds ("kyllingfilet", "kyllingfiletpålegg"), so
// terms match as substrings by default. Prefix a term with "=" to require a
// whole word ("=egg" matches "EGG 12 STK" but not "påskeegg").
package match

import (
	"regexp"
	"strings"
	"unicode"

	"ha-etilbudsavis/internal/unitprice"
)

// Rule describes which offers belong to a product.
type Rule struct {
	// Include: the offer heading must match at least one term. A term with
	// several words needs all of them ("evergood kaffe").
	Include []string `json:"include" yaml:"include"`
	// Require: every term must appear in heading or description (brand,
	// "økologisk").
	Require []string `json:"require,omitempty" yaml:"require,omitempty"`
	// Exclude: no term may appear in heading or description.
	Exclude []string `json:"exclude,omitempty" yaml:"exclude,omitempty"`
	// Dealers limits to these chains (names, case-insensitive). Empty: all.
	Dealers []string `json:"dealers,omitempty" yaml:"dealers,omitempty"`
	// Base is the unit prices are compared in. The offer must have it.
	Base unitprice.Base `json:"base" yaml:"base"`
	// Unit price bounds filter out obvious non-matches (kyllingpålegg at
	// 300 kr/kg when looking for raw fillet). 0 means no bound.
	MinUnitPrice float64 `json:"min_unit_price,omitempty" yaml:"min_unit_price,omitempty"`
	MaxUnitPrice float64 `json:"max_unit_price,omitempty" yaml:"max_unit_price,omitempty"`
}

// Candidate is what a rule is tested against.
type Candidate struct {
	Heading     string
	Description string
	Dealer      string
	Prices      []unitprice.UnitPrice
}

// Compiled is a rule prepared for repeated matching.
type Compiled struct {
	Rule    Rule
	include [][]term
	require [][]term
	exclude [][]term
	dealers map[string]bool
}

type term struct {
	text  string
	whole *regexp.Regexp
}

func (t term) in(s string) bool {
	if t.whole != nil {
		return t.whole.MatchString(s)
	}
	return strings.Contains(s, t.text)
}

func compileTerms(list []string) [][]term {
	var out [][]term
	for _, raw := range list {
		var words []term
		for _, w := range strings.Fields(raw) {
			if strings.HasPrefix(w, "=") {
				n := Normalize(w[1:])
				if n == "" {
					continue
				}
				words = append(words, term{text: n, whole: regexp.MustCompile(`(?:^| )` + regexp.QuoteMeta(n) + `(?: |$)`)})
				continue
			}
			if n := Normalize(w); n != "" {
				words = append(words, term{text: n})
			}
		}
		if len(words) > 0 {
			out = append(out, words)
		}
	}
	return out
}

// Compile prepares a rule.
func Compile(r Rule) *Compiled {
	c := &Compiled{
		Rule:    r,
		include: compileTerms(r.Include),
		require: compileTerms(r.Require),
		exclude: compileTerms(r.Exclude),
		dealers: map[string]bool{},
	}
	for _, d := range r.Dealers {
		c.dealers[Normalize(d)] = true
	}
	return c
}

func allIn(words []term, s string) bool {
	for _, w := range words {
		if !w.in(s) {
			return false
		}
	}
	return true
}

// MatchText checks only the text and dealer parts of the rule.
func (c *Compiled) MatchText(heading, description, dealer string) bool {
	if len(c.include) == 0 {
		return false
	}
	if len(c.dealers) > 0 && !c.dealers[Normalize(dealer)] {
		return false
	}
	h := Normalize(heading)
	all := h + " " + Normalize(description)
	ok := false
	for _, t := range c.include {
		if allIn(t, h) {
			ok = true
			break
		}
	}
	if !ok {
		return false
	}
	for _, t := range c.require {
		if !allIn(t, all) {
			return false
		}
	}
	for _, t := range c.exclude {
		if allIn(t, all) {
			return false
		}
	}
	return true
}

// Match checks text, dealer, unit and price bounds, and returns the unit
// price in the rule's base.
func (c *Compiled) Match(cand Candidate) (unitprice.UnitPrice, bool) {
	if !c.MatchText(cand.Heading, cand.Description, cand.Dealer) {
		return unitprice.UnitPrice{}, false
	}
	for _, p := range cand.Prices {
		if p.Base != c.Rule.Base {
			continue
		}
		if c.Rule.MinUnitPrice > 0 && p.Max < c.Rule.MinUnitPrice {
			return p, false
		}
		if c.Rule.MaxUnitPrice > 0 && p.Min > c.Rule.MaxUnitPrice {
			return p, false
		}
		return p, true
	}
	return unitprice.UnitPrice{}, false
}

// Keywords returns lowercase words usable for a SQL LIKE prefilter: an
// offer can only match if its heading contains one of them.
func (c *Compiled) Keywords() []string {
	var out []string
	for _, t := range c.include {
		// The longest word of each term is the most selective.
		best := t[0].text
		for _, w := range t[1:] {
			if len(w.text) > len(best) {
				best = w.text
			}
		}
		out = append(out, best)
	}
	return out
}

var folds = strings.NewReplacer("ä", "æ", "ö", "ø", "é", "e", "è", "e", "ü", "u", "á", "a", "à", "a", "&", " og ")

// Normalize lowercases, folds Swedish/German letters to Norwegian, and
// turns punctuation into single spaces.
func Normalize(s string) string {
	s = folds.Replace(strings.ToLower(s))
	var b strings.Builder
	space := true
	for _, r := range s {
		if unicode.IsLetter(r) || unicode.IsDigit(r) || r == '%' {
			b.WriteRune(r)
			space = false
		} else if !space {
			b.WriteByte(' ')
			space = true
		}
	}
	return strings.TrimSpace(b.String())
}

// Slug makes an id safe for MQTT topics and HA entity ids.
func Slug(s string) string {
	s = strings.NewReplacer("æ", "ae", "ø", "o", "å", "a").Replace(Normalize(s))
	var b strings.Builder
	for _, r := range s {
		switch {
		case r >= 'a' && r <= 'z', r >= '0' && r <= '9':
			b.WriteRune(r)
		default:
			b.WriteByte('_')
		}
	}
	return strings.Trim(regexp.MustCompile(`_+`).ReplaceAllString(b.String(), "_"), "_")
}
