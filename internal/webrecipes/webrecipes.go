// Package webrecipes reads recipes from recipe websites that publish
// schema.org Recipe data (JSON-LD), via their sitemaps, and searches them.
//
// A crawl fetches only pages that are new or changed since the last one
// (sitemap lastmod), one request at a time with a pause between them, and
// skips paths robots.txt disallows.
package webrecipes

import (
	"context"
	"encoding/json"
	"encoding/xml"
	"errors"
	"fmt"
	"html"
	"io"
	"log/slog"
	"net/http"
	"net/url"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"time"

	"ha-etilbudsavis/internal/match"
	"ha-etilbudsavis/internal/store"
)

// Source is one recipe website.
type Source struct {
	Name    string `yaml:"name" json:"name"`
	Sitemap string `yaml:"sitemap" json:"sitemap"` // sitemap or sitemap index URL
}

// Crawler fetches recipes into the store.
type Crawler struct {
	Store     *store.Store
	HTTP      *http.Client
	UserAgent string
	Delay     time.Duration // between requests
	Log       *slog.Logger
	last      time.Time
}

func New(st *store.Store, log *slog.Logger) *Crawler {
	return &Crawler{
		Store:     st,
		HTTP:      &http.Client{Timeout: 30 * time.Second},
		UserAgent: "ha-etilbudsavis/1.0 (personal recipe collection)",
		Delay:     time.Second,
		Log:       log,
	}
}

// Result counts what a crawl did.
type Result struct {
	Pages   int `json:"pages_in_sitemap"`
	Fetched int `json:"fetched"`
	Recipes int `json:"recipes_saved"`
	Failed  int `json:"failed"`
}

// Sync crawls one source. Pages already stored with the same lastmod are
// skipped, so after the first run only new and changed recipes are read.
func (c *Crawler) Sync(ctx context.Context, src Source) (Result, error) {
	var res Result
	base, err := url.Parse(src.Sitemap)
	if err != nil {
		return res, err
	}
	disallow := c.robots(ctx, base)
	pages, err := c.sitemap(ctx, src.Sitemap, 0)
	if err != nil {
		return res, fmt.Errorf("sitemap: %w", err)
	}
	res.Pages = len(pages)
	known, err := c.Store.WebRecipeLastmods(ctx, src.Name)
	if err != nil {
		return res, err
	}
	for _, p := range pages {
		if m, ok := known[p.Loc]; ok && m == p.Lastmod {
			continue
		}
		u, err := url.Parse(p.Loc)
		if err != nil || u.Host != base.Host || blocked(u.Path, disallow) {
			continue
		}
		body, err := c.get(ctx, p.Loc)
		if err != nil {
			if ctx.Err() != nil {
				return res, ctx.Err()
			}
			res.Failed++
			c.Log.Warn("recipe page", "url", p.Loc, "err", err)
			continue
		}
		res.Fetched++
		r, ok := Parse(body)
		r.URL, r.Source, r.Lastmod, r.FetchedAt, r.IsRecipe = p.Loc, src.Name, p.Lastmod, time.Now(), ok
		if err := c.Store.SaveWebRecipe(ctx, r); err != nil {
			return res, err
		}
		if ok {
			res.Recipes++
		}
		if res.Fetched%100 == 0 {
			c.Log.Info("recipes crawl", "source", src.Name, "fetched", res.Fetched, "recipes", res.Recipes)
		}
	}
	if err := c.Store.WebRecipeSourceSynced(ctx, src.Name, time.Now()); err != nil {
		return res, err
	}
	c.Log.Info("recipes synced", "source", src.Name, "pages", res.Pages, "fetched", res.Fetched, "recipes", res.Recipes, "failed", res.Failed)
	return res, nil
}

func (c *Crawler) get(ctx context.Context, u string) ([]byte, error) {
	if wait := c.Delay - time.Since(c.last); wait > 0 {
		select {
		case <-ctx.Done():
			return nil, ctx.Err()
		case <-time.After(wait):
		}
	}
	defer func() { c.last = time.Now() }()
	req, err := http.NewRequestWithContext(ctx, "GET", u, nil)
	if err != nil {
		return nil, err
	}
	req.Header.Set("User-Agent", c.UserAgent)
	resp, err := c.HTTP.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("HTTP %d", resp.StatusCode)
	}
	return io.ReadAll(io.LimitReader(resp.Body, 8<<20))
}

type page struct {
	Loc     string `xml:"loc"`
	Lastmod string `xml:"lastmod"`
}

// Sitemaps of taxonomies and plain pages hold no recipes.
var skipSitemap = regexp.MustCompile(`(?i)(category|tag|author|attachment|page-sitemap|ingredient)`)

func (c *Crawler) sitemap(ctx context.Context, u string, depth int) ([]page, error) {
	if depth > 2 {
		return nil, nil
	}
	body, err := c.get(ctx, u)
	if err != nil {
		return nil, err
	}
	var doc struct {
		XMLName  xml.Name
		Sitemaps []page `xml:"sitemap"`
		URLs     []page `xml:"url"`
	}
	if err := xml.Unmarshal(body, &doc); err != nil {
		return nil, err
	}
	out := doc.URLs
	for _, sm := range doc.Sitemaps {
		if skipSitemap.MatchString(sm.Loc) {
			continue
		}
		more, err := c.sitemap(ctx, strings.TrimSpace(sm.Loc), depth+1)
		if err != nil {
			return nil, err
		}
		out = append(out, more...)
	}
	for i := range out {
		out[i].Loc, out[i].Lastmod = strings.TrimSpace(out[i].Loc), strings.TrimSpace(out[i].Lastmod)
	}
	return out, nil
}

// robots returns the Disallow prefixes for all user agents ("*").
func (c *Crawler) robots(ctx context.Context, base *url.URL) []string {
	body, err := c.get(ctx, base.Scheme+"://"+base.Host+"/robots.txt")
	if err != nil {
		return nil
	}
	var out []string
	all := false
	for _, line := range strings.Split(string(body), "\n") {
		k, v, ok := strings.Cut(strings.TrimSpace(line), ":")
		if !ok {
			continue
		}
		k, v = strings.ToLower(strings.TrimSpace(k)), strings.TrimSpace(v)
		switch k {
		case "user-agent":
			all = v == "*"
		case "disallow":
			if all && v != "" {
				out = append(out, v)
			}
		}
	}
	return out
}

func blocked(path string, disallow []string) bool {
	for _, d := range disallow {
		if strings.HasPrefix(path, d) {
			return true
		}
	}
	return false
}

// --- parsing -------------------------------------------------------------

var ldJSON = regexp.MustCompile(`(?is)<script[^>]*application/ld\+json[^>]*>(.*?)</script>`)

// Parse finds the schema.org Recipe in a page. ok is false when there is
// none.
func Parse(page []byte) (store.WebRecipe, bool) {
	for _, m := range ldJSON.FindAllSubmatch(page, -1) {
		var v any
		if err := json.Unmarshal(m[1], &v); err != nil {
			continue
		}
		if obj := findRecipe(v); obj != nil {
			return fromSchema(obj), true
		}
	}
	return store.WebRecipe{}, false
}

func findRecipe(v any) map[string]any {
	switch t := v.(type) {
	case []any:
		for _, e := range t {
			if r := findRecipe(e); r != nil {
				return r
			}
		}
	case map[string]any:
		if isType(t["@type"], "Recipe") {
			return t
		}
		if g, ok := t["@graph"]; ok {
			return findRecipe(g)
		}
	}
	return nil
}

func isType(v any, want string) bool {
	switch t := v.(type) {
	case string:
		return t == want
	case []any:
		for _, e := range t {
			if s, _ := e.(string); s == want {
				return true
			}
		}
	}
	return false
}

func fromSchema(o map[string]any) store.WebRecipe {
	r := store.WebRecipe{
		Name:        text(o["name"]),
		Description: text(o["description"]),
		Image:       image(o["image"]),
		Servings:    yield(o["recipeYield"]),
		Category:    strings.Join(list(o["recipeCategory"]), ", "),
		Keywords:    strings.Join(dedupe(splitKeywords(o["keywords"])), ", "),
	}
	for _, s := range list(o["recipeIngredient"]) {
		if s = text(s); s != "" {
			r.Ingredients = append(r.Ingredients, s)
		}
	}
	r.Instructions = steps(o["recipeInstructions"])
	r.TotalMinutes = minutes(str(o["totalTime"]))
	if r.TotalMinutes == 0 {
		r.TotalMinutes = minutes(str(o["prepTime"])) + minutes(str(o["cookTime"]))
	}
	if t, err := time.Parse(time.RFC3339, str(o["datePublished"])); err == nil {
		r.Published = t
	}
	return r
}

var tags = regexp.MustCompile(`<[^>]*>`)

// text cleans HTML out of a string value.
func text(v any) string {
	s := html.UnescapeString(tags.ReplaceAllString(str(v), " "))
	return strings.Join(strings.Fields(s), " ")
}

func str(v any) string {
	switch t := v.(type) {
	case string:
		return t
	case float64:
		return strconv.FormatFloat(t, 'f', -1, 64)
	}
	return ""
}

func list(v any) []string {
	switch t := v.(type) {
	case string:
		return []string{t}
	case []any:
		var out []string
		for _, e := range t {
			if s := str(e); s != "" {
				out = append(out, s)
			}
		}
		return out
	}
	return nil
}

func splitKeywords(v any) []string {
	var out []string
	for _, s := range list(v) {
		for _, k := range strings.Split(s, ",") {
			if k = strings.TrimSpace(k); k != "" {
				out = append(out, k)
			}
		}
	}
	return out
}

func dedupe(in []string) []string {
	seen := map[string]bool{}
	var out []string
	for _, s := range in {
		if k := strings.ToLower(s); !seen[k] {
			seen[k] = true
			out = append(out, s)
		}
	}
	return out
}

func image(v any) string {
	switch t := v.(type) {
	case string:
		return t
	case []any:
		if len(t) > 0 {
			return image(t[0])
		}
	case map[string]any:
		return str(t["url"])
	}
	return ""
}

// yield prefers the text form ("4 porsjoner") over a bare number.
func yield(v any) string {
	best := ""
	for _, s := range list(v) {
		if len(s) > len(best) {
			best = s
		}
	}
	return strings.TrimSpace(best)
}

func steps(v any) []string {
	var out []string
	switch t := v.(type) {
	case string:
		for _, line := range strings.Split(html.UnescapeString(tags.ReplaceAllString(t, "\n")), "\n") {
			if line = strings.Join(strings.Fields(line), " "); line != "" {
				out = append(out, line)
			}
		}
	case []any:
		for _, e := range t {
			out = append(out, steps(e)...)
		}
	case map[string]any:
		if isType(t["@type"], "HowToSection") {
			if n := text(t["name"]); n != "" {
				out = append(out, n+":")
			}
			out = append(out, steps(t["itemListElement"])...)
		} else if s := text(t["text"]); s != "" {
			out = append(out, s)
		} else if s := text(t["name"]); s != "" {
			out = append(out, s)
		}
	}
	return out
}

var isoDuration = regexp.MustCompile(`^P(?:(\d+)D)?(?:T(?:(\d+)H)?(?:(\d+)M)?)?`)

// minutes reads an ISO 8601 duration ("PT1H30M").
func minutes(s string) int {
	m := isoDuration.FindStringSubmatch(strings.ToUpper(strings.TrimSpace(s)))
	if m == nil {
		return 0
	}
	n := func(x string) int { v, _ := strconv.Atoi(x); return v }
	return n(m[1])*24*60 + n(m[2])*60 + n(m[3])
}

// --- search --------------------------------------------------------------

// Hit is a search result.
type Hit struct {
	Recipe store.WebRecipe
	Uses   []string // foods from have the recipe uses
	Score  float64
}

// Search ranks recipes for food the user has (have: "søtpotet", "fløte")
// and an optional free-text query ("suppe", "middag", "kylling"). With
// have, a recipe must use at least one of the foods; with a query, every
// query word must appear in it. Recipes with a disliked or allergy food
// are left out.
func Search(recipes []store.WebRecipe, have []string, query string, avoid []string, limit int) []Hit {
	qWords := strings.Fields(match.Normalize(query))
	var avoidN []string
	for _, a := range avoid {
		if a = match.Normalize(a); a != "" {
			avoidN = append(avoidN, a)
		}
	}
	var out []Hit
	for _, r := range recipes {
		ings := make([]string, len(r.Ingredients))
		for i, s := range r.Ingredients {
			ings[i] = match.Normalize(s)
		}
		name := match.Normalize(r.Name)
		all := name + " " + match.Normalize(r.Category+" "+r.Keywords) + " " + strings.Join(ings, " ")
		if bad := firstContained(name+" "+strings.Join(ings, " "), avoidN); bad != "" {
			continue
		}
		h := Hit{Recipe: r}
		for _, food := range have {
			words := strings.Fields(match.Normalize(food))
			if len(words) == 0 {
				continue
			}
			for _, ing := range ings {
				if containsAll(ing, words) {
					h.Uses = append(h.Uses, strings.TrimSpace(food))
					h.Score += 10
					break
				}
			}
			if containsAll(name, words) {
				h.Score += 3
			}
		}
		if len(have) > 0 && len(h.Uses) == 0 {
			continue
		}
		if len(qWords) > 0 {
			if !containsAll(all, qWords) {
				continue
			}
			for _, w := range qWords {
				if strings.Contains(name, w) {
					h.Score += 4
				}
			}
		}
		// Fewer ingredients: less to buy, quicker on a weekday.
		h.Score -= float64(len(r.Ingredients)) * 0.2
		out = append(out, h)
	}
	sort.SliceStable(out, func(i, j int) bool {
		if out[i].Score != out[j].Score {
			return out[i].Score > out[j].Score
		}
		return out[i].Recipe.Name < out[j].Recipe.Name
	})
	if limit > 0 && len(out) > limit {
		out = out[:limit]
	}
	return out
}

func containsAll(s string, words []string) bool {
	for _, w := range words {
		if !strings.Contains(s, w) {
			return false
		}
	}
	return true
}

func firstContained(s string, subs []string) string {
	for _, w := range subs {
		if strings.Contains(s, w) {
			return w
		}
	}
	return ""
}

// ErrNoSources is returned when no recipe website is configured.
var ErrNoSources = errors.New("no recipe sources configured (recipes.sources)")
