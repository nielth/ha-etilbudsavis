package i18n

import (
	"io/fs"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"testing"
	"time"
)

var (
	goCall   = regexp.MustCompile(`\bT\(\s*("(?:[^"\\]|\\.)*")`)
	tmplCall = regexp.MustCompile(`\{\{\s*t\s+("(?:[^"\\]|\\.)*")`)
	verbs    = regexp.MustCompile(`%(?:\[\d+\])?[-+# 0]*\d*(?:\.\d+)?[a-zA-Z%]`)
)

// keys finds every message passed to T / {{t}} in the code.
func keys(t *testing.T) map[string]string {
	t.Helper()
	found := map[string]string{}
	err := filepath.WalkDir("..", func(path string, d fs.DirEntry, err error) error {
		if err != nil || d.IsDir() || strings.HasSuffix(path, "_test.go") {
			return err
		}
		var re *regexp.Regexp
		switch filepath.Ext(path) {
		case ".go":
			re = goCall
		case ".html":
			re = tmplCall
		default:
			return nil
		}
		b, err := os.ReadFile(path)
		if err != nil {
			return err
		}
		for _, m := range re.FindAllStringSubmatch(string(b), -1) {
			k, err := strconv.Unquote(m[1])
			if err != nil {
				t.Errorf("%s: %v", path, err)
				continue
			}
			found[k] = path
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	return found
}

// verbSet ignores %[n] indexes, so translations may reorder arguments.
func verbSet(s string) map[string]int {
	out := map[string]int{}
	for _, v := range verbs.FindAllString(s, -1) {
		out[regexp.MustCompile(`\[\d+\]`).ReplaceAllString(v, "")]++
	}
	return out
}

func TestCatalogComplete(t *testing.T) {
	used := keys(t)
	if len(used) < 50 {
		t.Fatalf("found only %d messages; is the scanner broken?", len(used))
	}
	// Unit price sources are translated through a variable.
	for _, k := range []string{"verified", "stated", "computed", "checked"} {
		used[k] = "unitprice"
	}
	for lang, cat := range catalogs {
		for k, path := range used {
			tr, ok := cat[k]
			if !ok {
				t.Errorf("%s: missing translation for %q (%s)", lang, k, path)
				continue
			}
			want, got := verbSet(k), verbSet(tr)
			if len(want) != len(got) {
				t.Errorf("%s: %q has verbs %v, translation %v", lang, k, want, got)
				continue
			}
			for v, n := range want {
				if got[v] != n {
					t.Errorf("%s: %q has verbs %v, translation %v", lang, k, want, got)
					break
				}
			}
		}
		for k := range cat {
			if _, ok := used[k]; !ok {
				t.Errorf("%s: unused translation %q", lang, k)
			}
		}
	}
}

func TestNorwegianDates(t *testing.T) {
	defer Set("en")
	if err := Set("nb"); err != nil {
		t.Fatal(err)
	}
	d := time.Date(2026, 12, 14, 12, 0, 0, 0, time.Local)
	if got := Day(d); got != "man. 14. des." {
		t.Errorf("Day: %q", got)
	}
	if got := Date(d, true); got != "14. des. 2026" {
		t.Errorf("Date: %q", got)
	}
	if got := Week(d); got != "uke 51 2026" {
		t.Errorf("Week: %q", got)
	}
	if got := T("Buy"); got != "Kjøp" {
		t.Errorf("T: %q", got)
	}
	if err := Set("de"); err == nil {
		t.Error("expected error for unknown language")
	}
}
