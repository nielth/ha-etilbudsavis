package webrecipes

import (
	"context"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"

	"ha-etilbudsavis/internal/store"
)

const recipePage = `<html><head>
<script type="application/ld+json">{"@context":"https://schema.org","@graph":[
 {"@type":"Article","headline":"Søtpotetsuppe"},
 {"@type":"Recipe","name":"Søtpotetsuppe med &amp; chili",
  "image":["https://x/a.jpg","https://x/b.jpg"],
  "recipeYield":["4","4 porsjoner"],"totalTime":"PT1H5M",
  "recipeCategory":["Middag","Suppe"],"keywords":"suppe, søtpotet, suppe",
  "recipeIngredient":["2 søtpoteter","3 dl matfløte","1 <b>rød</b> chili"],
  "recipeInstructions":[{"@type":"HowToSection","name":"Suppe","itemListElement":[
     {"@type":"HowToStep","text":"Skrell søtpotetene."},{"@type":"HowToStep","text":"Kok med fløte."}]}],
  "datePublished":"2024-01-02T10:00:00+01:00"}]}
</script></head><body>…</body></html>`

type site struct {
	mu      sync.Mutex
	hits    map[string]int
	lastmod string
}

func (s *site) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	s.mu.Lock()
	s.hits[r.URL.Path]++
	lastmod := s.lastmod
	s.mu.Unlock()
	host := "http://" + r.Host
	switch r.URL.Path {
	case "/robots.txt":
		fmt.Fprint(w, "User-agent: Googlebot\nDisallow: /oppskrift/\n\nUser-agent: *\nDisallow: /ingredients/\n")
	case "/sitemap_index.xml":
		fmt.Fprintf(w, `<?xml version="1.0"?><sitemapindex><sitemap><loc>%[1]s/post-sitemap.xml</loc></sitemap>
			<sitemap><loc>%[1]s/category-sitemap.xml</loc></sitemap></sitemapindex>`, host)
	case "/post-sitemap.xml":
		fmt.Fprintf(w, `<?xml version="1.0"?><urlset>
			<url><loc>%[1]s/oppskrift/sotpotetsuppe/</loc><lastmod>%[2]s</lastmod></url>
			<url><loc>%[1]s/ukemeny/uke-51/</loc><lastmod>2024-01-01</lastmod></url>
			<url><loc>%[1]s/ingredients/fløte/</loc><lastmod>2024-01-01</lastmod></url>
			<url><loc>https://elsewhere.example/oppskrift/x/</loc><lastmod>2024-01-01</lastmod></url>
			</urlset>`, host, lastmod)
	case "/oppskrift/sotpotetsuppe/":
		fmt.Fprint(w, recipePage)
	case "/ukemeny/uke-51/":
		fmt.Fprint(w, `<html><script type="application/ld+json">{"@type":"Article"}</script></html>`)
	default:
		w.WriteHeader(404)
	}
}

func TestSync(t *testing.T) {
	st, err := store.Open(":memory:")
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	s := &site{hits: map[string]int{}, lastmod: "2024-01-02"}
	srv := httptest.NewServer(s)
	defer srv.Close()
	c := New(st, slog.New(slog.NewTextHandler(io.Discard, nil)))
	c.Delay = 0
	src := Source{Name: "Testkjøkken", Sitemap: srv.URL + "/sitemap_index.xml"}
	ctx := context.Background()

	res, err := c.Sync(ctx, src)
	if err != nil {
		t.Fatal(err)
	}
	// The robots group for Googlebot does not apply; ours (*) blocks /ingredients/.
	if res.Fetched != 2 || res.Recipes != 1 || s.hits["/ingredients/fløte/"] != 0 || s.hits["/category-sitemap.xml"] != 0 {
		t.Fatalf("first sync %+v hits %v", res, s.hits)
	}
	r, err := st.GetWebRecipe(ctx, "søtpotetsuppe")
	if err != nil {
		t.Fatal(err)
	}
	if r.Name != "Søtpotetsuppe med & chili" || r.Servings != "4 porsjoner" || r.TotalMinutes != 65 || r.Image != "https://x/a.jpg" ||
		r.Category != "Middag, Suppe" || r.Keywords != "suppe, søtpotet" || len(r.Ingredients) != 3 || r.Ingredients[2] != "1 rød chili" ||
		strings.Join(r.Instructions, "|") != "Suppe:|Skrell søtpotetene.|Kok med fløte." || r.Published.Year() != 2024 {
		t.Errorf("parsed %+v", r)
	}

	// A week later nothing changed: no page is fetched again.
	res, err = c.Sync(ctx, src)
	if err != nil || res.Fetched != 0 {
		t.Fatalf("second sync %+v %v", res, err)
	}
	// The site edits the recipe: only that page is read again.
	s.mu.Lock()
	s.lastmod = "2024-02-01"
	s.mu.Unlock()
	if res, err = c.Sync(ctx, src); err != nil || res.Fetched != 1 || res.Recipes != 1 {
		t.Fatalf("changed sync %+v %v", res, err)
	}
	if n := s.hits["/oppskrift/sotpotetsuppe/"]; n != 2 {
		t.Errorf("recipe fetched %d times", n)
	}
	if all, _ := st.WebRecipes(ctx, "testkjøkken"); len(all) != 1 {
		t.Errorf("stored %d recipes", len(all))
	}
}

func TestSearch(t *testing.T) {
	recipes := []store.WebRecipe{
		{Name: "Søtpotetsuppe", Category: "Middag", Ingredients: []string{"2 søtpoteter", "3 dl matfløte", "1 løk"}},
		{Name: "Søtpotetfries", Ingredients: []string{"2 søtpoteter", "olje", "salt"}},
		{Name: "Fiskegrateng", Ingredients: []string{"400 g torsk", "3 dl fløte", "makaroni"}},
		{Name: "Pannekaker", Ingredients: []string{"melk", "egg", "mel"}},
	}
	names := func(hs []Hit) string {
		var out []string
		for _, h := range hs {
			out = append(out, h.Recipe.Name)
		}
		return strings.Join(out, ", ")
	}
	// Both foods beat one; recipes using neither are left out.
	if got := names(Search(recipes, []string{"søtpotet", "fløte"}, "", nil, 0)); got != "Søtpotetsuppe, Søtpotetfries, Fiskegrateng" {
		t.Errorf("have: %s", got)
	}
	// A disliked food removes the recipe.
	if got := names(Search(recipes, []string{"fløte"}, "", []string{"torsk"}, 0)); got != "Søtpotetsuppe" {
		t.Errorf("avoid: %s", got)
	}
	// A query must match.
	if got := names(Search(recipes, []string{"søtpotet"}, "middag", nil, 0)); got != "Søtpotetsuppe" {
		t.Errorf("query: %s", got)
	}
	if h := Search(recipes, []string{"søtpotet", "fløte"}, "", nil, 1); len(h) != 1 || strings.Join(h[0].Uses, ",") != "søtpotet,fløte" {
		t.Errorf("uses: %+v", h)
	}
}
