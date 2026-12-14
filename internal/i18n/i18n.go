// Package i18n translates user-facing text. The English text is the key
// (gettext style), so code stays readable and English needs no catalog.
// Other languages have a catalog: a missing entry falls back to English,
// and TestCatalogComplete catches it.
//
// The language is chosen once at start-up (config "language").
package i18n

import (
	"fmt"
	"sort"
	"strings"
	"time"
)

type Lang string

const (
	EN Lang = "en"
	NB Lang = "nb"
)

var catalogs = map[Lang]map[string]string{NB: nb}

var current = EN

// Set selects the language: "nb" (norsk bokmål) or "en".
func Set(lang string) error {
	l := Lang(strings.ToLower(strings.TrimSpace(lang)))
	switch l {
	case "", EN:
		current = EN
	case NB, "no", "nob":
		current = NB
	default:
		return fmt.Errorf("unknown language %q (supported: %s)", lang, strings.Join(Supported(), ", "))
	}
	return nil
}

// Supported lists the language codes Set accepts.
func Supported() []string {
	out := []string{string(EN)}
	for l := range catalogs {
		out = append(out, string(l))
	}
	sort.Strings(out)
	return out
}

func Current() Lang { return current }

// T translates an English message and formats it like fmt.Sprintf.
// Translations may reorder arguments with %[n]s.
func T(msg string, args ...any) string {
	if c := catalogs[current]; c != nil {
		if tr, ok := c[msg]; ok {
			msg = tr
		}
	}
	if len(args) == 0 {
		return msg
	}
	return fmt.Sprintf(msg, args...)
}

var (
	nbDays   = []string{"søn.", "man.", "tir.", "ons.", "tor.", "fre.", "lør."}
	nbMonths = []string{"jan.", "feb.", "mars", "apr.", "mai", "juni", "juli", "aug.", "sep.", "okt.", "nov.", "des."}
)

// Day formats a date with weekday: "Mon 14 Dec" / "man. 14. des.".
func Day(t time.Time) string {
	t = t.Local()
	if current == NB {
		return fmt.Sprintf("%s %d. %s", nbDays[t.Weekday()], t.Day(), nbMonths[t.Month()-1])
	}
	return t.Format("Mon 2 Jan")
}

// Date formats a date without weekday: "14 Dec" / "14. des.",
// with the year when withYear is set.
func Date(t time.Time, withYear bool) string {
	t = t.Local()
	if current == NB {
		s := fmt.Sprintf("%d. %s", t.Day(), nbMonths[t.Month()-1])
		if withYear {
			s += fmt.Sprintf(" %d", t.Year())
		}
		return s
	}
	if withYear {
		return t.Format("2 Jan 2006")
	}
	return t.Format("2 Jan")
}

// Month is the short month name for chart axes: "Dec" / "des".
func Month(t time.Time) string {
	if current == NB {
		return strings.TrimSuffix(nbMonths[t.Month()-1], ".")
	}
	return t.Format("Jan")
}

// Week formats an ISO week: "week 50 2026" / "uke 50 2026".
func Week(t time.Time) string {
	y, w := t.Local().ISOWeek()
	return T("week %d %d", w, y)
}
