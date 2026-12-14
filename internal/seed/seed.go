// Package seed imports products, recipes and preferences from YAML, so a
// household setup can be kept in a file and re-applied.
package seed

import (
	"context"
	"errors"
	"fmt"
	"os"
	"strings"
	"time"

	"gopkg.in/yaml.v3"

	"ha-etilbudsavis/internal/match"
	"ha-etilbudsavis/internal/pantry"
	"ha-etilbudsavis/internal/store"
	"ha-etilbudsavis/internal/unitprice"
)

type File struct {
	Products    []Product    `yaml:"products"`
	Recipes     []Recipe     `yaml:"recipes"`
	Preferences []Preference `yaml:"preferences"`
}

type Product struct {
	Name          string   `yaml:"name"`
	Category      string   `yaml:"category"`
	Base          string   `yaml:"base"`
	Include       []string `yaml:"include"`
	Require       []string `yaml:"require"`
	Exclude       []string `yaml:"exclude"`
	Dealers       []string `yaml:"dealers"`
	MinUnitPrice  float64  `yaml:"min_unit_price"`
	MaxUnitPrice  float64  `yaml:"max_unit_price"`
	TargetPrice   float64  `yaml:"target_price"`
	Watch         *bool    `yaml:"watch"`
	Rating        int      `yaml:"rating"`
	Notes         string   `yaml:"notes"`
	StockUnit     string   `yaml:"stock_unit"`
	MinStock      float64  `yaml:"min_stock"`
	TargetStock   float64  `yaml:"target_stock"`
	Location      string   `yaml:"location"`
	ShelfLifeDays int      `yaml:"shelf_life_days"`
}

type Recipe struct {
	Name         string       `yaml:"name"`
	Servings     int          `yaml:"servings"`
	Tags         []string     `yaml:"tags"`
	Source       string       `yaml:"source"`
	Instructions string       `yaml:"instructions"`
	Notes        string       `yaml:"notes"`
	Rating       int          `yaml:"rating"`
	Ingredients  []Ingredient `yaml:"ingredients"`
}

type Ingredient struct {
	Name     string  `yaml:"name"`
	Product  string  `yaml:"product"` // product name, defaults to Name if it exists
	Quantity float64 `yaml:"quantity"`
	Unit     string  `yaml:"unit"`
	Optional bool    `yaml:"optional"`
	Note     string  `yaml:"note"`
}

type Preference struct {
	Kind    string `yaml:"kind"`
	Subject string `yaml:"subject"`
	Note    string `yaml:"note"`
}

// Result counts what was imported.
type Result struct {
	Products, Recipes, Preferences int
}

func Load(path string) (File, error) {
	var f File
	b, err := os.ReadFile(path)
	if err != nil {
		return f, err
	}
	dec := yaml.NewDecoder(strings.NewReader(string(b)))
	dec.KnownFields(true)
	if err := dec.Decode(&f); err != nil {
		return f, fmt.Errorf("%s: %w", path, err)
	}
	return f, nil
}

// ToProduct converts a seed entry; existing keeps id and created time.
func (sp Product) ToProduct(existing *store.Product) (store.Product, error) {
	if strings.TrimSpace(sp.Name) == "" {
		return store.Product{}, errors.New("product without name")
	}
	p := store.Product{}
	if existing != nil {
		p = *existing
	}
	p.Name = strings.TrimSpace(sp.Name)
	p.Slug = match.Slug(p.Name)
	p.Category = sp.Category
	stockUnit := pantry.NormalizeUnit(sp.StockUnit)
	if sp.StockUnit == "" {
		stockUnit = "stk"
	}
	base := pantry.BaseForUnit(stockUnit)
	if sp.Base != "" {
		b, ok := unitprice.ParseBase(sp.Base)
		if !ok {
			return p, fmt.Errorf("%s: unknown base %q (kg, l, stk, vask, 100m)", sp.Name, sp.Base)
		}
		base = b
	}
	include := sp.Include
	if len(include) == 0 {
		include = []string{strings.ToLower(p.Name)}
	}
	p.Rule = match.Rule{Include: include, Require: sp.Require, Exclude: sp.Exclude, Dealers: sp.Dealers, Base: base,
		MinUnitPrice: sp.MinUnitPrice, MaxUnitPrice: sp.MaxUnitPrice}
	p.TargetPrice = sp.TargetPrice
	p.Watch = sp.Watch == nil || *sp.Watch
	p.Rating, p.Notes = sp.Rating, sp.Notes
	p.StockUnit, p.MinStock, p.TargetStock = stockUnit, sp.MinStock, sp.TargetStock
	p.DefaultLocation, p.ShelfLifeDays = sp.Location, sp.ShelfLifeDays
	return p, nil
}

// Apply upserts everything in f by name.
func Apply(ctx context.Context, st *store.Store, f File, now time.Time) (Result, error) {
	var res Result
	for _, sp := range f.Products {
		var existing *store.Product
		if p, err := st.FindProduct(ctx, sp.Name); err == nil {
			existing = &p
		} else if !errors.Is(err, store.ErrNotFound) {
			return res, err
		}
		p, err := sp.ToProduct(existing)
		if err != nil {
			return res, err
		}
		if err := st.SaveProduct(ctx, &p, now); err != nil {
			return res, fmt.Errorf("product %s: %w", sp.Name, err)
		}
		res.Products++
	}
	for _, sr := range f.Recipes {
		r := store.Recipe{}
		if existing, err := st.FindRecipe(ctx, sr.Name); err == nil {
			r = existing
		} else if !errors.Is(err, store.ErrNotFound) {
			return res, err
		}
		r.Name, r.Servings, r.Tags, r.Source = sr.Name, sr.Servings, sr.Tags, sr.Source
		r.Instructions, r.Notes, r.Rating = sr.Instructions, sr.Notes, sr.Rating
		r.Ingredients = nil
		for _, si := range sr.Ingredients {
			ing := store.Ingredient{Name: si.Name, Quantity: si.Quantity, Unit: pantry.NormalizeUnit(si.Unit), Optional: si.Optional, Note: si.Note}
			if si.Unit == "" {
				ing.Unit = ""
			}
			ref := si.Product
			if ref == "" {
				ref = si.Name
			}
			if p, err := st.FindProduct(ctx, ref); err == nil {
				ing.ProductID = p.ID
			} else if si.Product != "" {
				return res, fmt.Errorf("recipe %s: product %q not found", sr.Name, si.Product)
			}
			r.Ingredients = append(r.Ingredients, ing)
		}
		if err := st.SaveRecipe(ctx, &r, now); err != nil {
			return res, fmt.Errorf("recipe %s: %w", sr.Name, err)
		}
		res.Recipes++
	}
	for _, sp := range f.Preferences {
		p := store.Preference{Kind: sp.Kind, Subject: sp.Subject, Note: sp.Note}
		if err := st.SavePreference(ctx, &p, now); err != nil {
			return res, err
		}
		res.Preferences++
	}
	return res, nil
}
