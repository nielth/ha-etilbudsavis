// Package tjek is a small client for the public Tjek "squid" API that
// powers etilbudsavis.no. No API key is needed for read access.
package tjek

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strconv"
	"time"
)

const (
	DefaultBaseURL = "https://squid-api.tjek.com/v2"
	pageSize       = 100 // the API maximum
	maxPages       = 50  // safety stop: 5000 items
)

// Client talks to the API. The zero value is not usable; use New.
type Client struct {
	BaseURL   string
	HTTP      *http.Client
	UserAgent string
	// Delay between requests, to be polite.
	Delay time.Duration
	last  time.Time
}

func New() *Client {
	return &Client{
		BaseURL:   DefaultBaseURL,
		HTTP:      &http.Client{Timeout: 30 * time.Second},
		UserAgent: "ha-etilbudsavis/1.0 (personal grocery price tracker)",
		Delay:     300 * time.Millisecond,
	}
}

// Location limits catalogs to stores near a point.
type Location struct {
	Lat, Lng float64
	RadiusM  int
}

func (l Location) values(v url.Values) {
	v.Set("r_lat", strconv.FormatFloat(l.Lat, 'f', 6, 64))
	v.Set("r_lng", strconv.FormatFloat(l.Lng, 'f', 6, 64))
	v.Set("r_radius", strconv.Itoa(l.RadiusM))
}

// Time is the API timestamp format: 2026-12-12T23:00:00+0000.
type Time struct{ time.Time }

func (t *Time) UnmarshalJSON(b []byte) error {
	var s string
	if err := json.Unmarshal(b, &s); err != nil || s == "" {
		return nil
	}
	for _, layout := range []string{"2006-01-02T15:04:05-0700", time.RFC3339} {
		if v, err := time.Parse(layout, s); err == nil {
			t.Time = v
			return nil
		}
	}
	return fmt.Errorf("tjek: bad time %q", s)
}

type Dealer struct {
	ID      string `json:"id"`
	Name    string `json:"name"`
	Website string `json:"website"`
	Logo    string `json:"logo"`
	Color   string `json:"color"`
	Country struct {
		ID string `json:"id"`
	} `json:"country"`
}

type Catalog struct {
	ID         string   `json:"id"`
	Label      string   `json:"label"`
	RunFrom    Time     `json:"run_from"`
	RunTill    Time     `json:"run_till"`
	Publish    Time     `json:"publish"`
	PageCount  int      `json:"page_count"`
	OfferCount int      `json:"offer_count"`
	DealerID   string   `json:"dealer_id"`
	Dealer     Dealer   `json:"dealer"`
	Types      []string `json:"types"`
}

type Offer struct {
	ID          string `json:"id"`
	Heading     string `json:"heading"`
	Description string `json:"description"`
	CatalogPage int    `json:"catalog_page"`
	Pricing     struct {
		Price    float64  `json:"price"`
		PrePrice *float64 `json:"pre_price"`
		Currency string   `json:"currency"`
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
	Images struct {
		Thumb string `json:"thumb"`
		View  string `json:"view"`
		Zoom  string `json:"zoom"`
	} `json:"images"`
	Links struct {
		Webshop *string `json:"webshop"`
	} `json:"links"`
	RunFrom   Time   `json:"run_from"`
	RunTill   Time   `json:"run_till"`
	Publish   Time   `json:"publish"`
	DealerID  string `json:"dealer_id"`
	Dealer    Dealer `json:"dealer"`
	CatalogID string `json:"catalog_id"`
}

// APIError is the error body the API returns.
type APIError struct {
	Status  int    `json:"-"`
	Code    int    `json:"code"`
	Name    string `json:"name"`
	Message string `json:"message"`
	Details string `json:"details"`
}

func (e *APIError) Error() string {
	return fmt.Sprintf("tjek: HTTP %d %s: %s %s", e.Status, e.Name, e.Message, e.Details)
}

func (c *Client) get(ctx context.Context, path string, q url.Values, out any) error {
	u := c.BaseURL + path + "?" + q.Encode()
	var lastErr error
	for attempt := 0; attempt < 4; attempt++ {
		if attempt > 0 {
			backoff := time.Duration(1<<attempt) * time.Second
			select {
			case <-ctx.Done():
				return ctx.Err()
			case <-time.After(backoff):
			}
		}
		if wait := c.Delay - time.Since(c.last); wait > 0 {
			select {
			case <-ctx.Done():
				return ctx.Err()
			case <-time.After(wait):
			}
		}
		c.last = time.Now()

		req, err := http.NewRequestWithContext(ctx, http.MethodGet, u, nil)
		if err != nil {
			return err
		}
		req.Header.Set("User-Agent", c.UserAgent)
		req.Header.Set("Accept", "application/json")
		resp, err := c.HTTP.Do(req)
		if err != nil {
			lastErr = err
			continue
		}
		body, err := io.ReadAll(io.LimitReader(resp.Body, 32<<20))
		resp.Body.Close()
		if err != nil {
			lastErr = err
			continue
		}
		if resp.StatusCode == http.StatusTooManyRequests || resp.StatusCode >= 500 {
			lastErr = fmt.Errorf("tjek: HTTP %d for %s", resp.StatusCode, path)
			continue
		}
		if resp.StatusCode != http.StatusOK {
			apiErr := &APIError{Status: resp.StatusCode}
			_ = json.Unmarshal(body, apiErr)
			return apiErr
		}
		return json.Unmarshal(body, out)
	}
	return lastErr
}

// paginate calls fetch with increasing offsets until a short page.
func paginate[T any](ctx context.Context, c *Client, path string, q url.Values) ([]T, error) {
	var all []T
	for page := 0; page < maxPages; page++ {
		q.Set("limit", strconv.Itoa(pageSize))
		q.Set("offset", strconv.Itoa(page*pageSize))
		var batch []T
		if err := c.get(ctx, path, q, &batch); err != nil {
			return all, err
		}
		all = append(all, batch...)
		if len(batch) < pageSize {
			return all, nil
		}
	}
	return all, errors.New("tjek: too many pages for " + path)
}

// Catalogs lists active catalogs near a location.
func (c *Client) Catalogs(ctx context.Context, loc Location) ([]Catalog, error) {
	q := url.Values{}
	loc.values(q)
	return paginate[Catalog](ctx, c, "/catalogs", q)
}

// Catalog fetches one catalog by id (also works after it expired).
func (c *Client) Catalog(ctx context.Context, id string) (Catalog, error) {
	var out Catalog
	err := c.get(ctx, "/catalogs/"+url.PathEscape(id), url.Values{}, &out)
	return out, err
}

// CatalogOffers lists every offer in a catalog.
func (c *Client) CatalogOffers(ctx context.Context, catalogID string) ([]Offer, error) {
	q := url.Values{}
	q.Set("catalog_ids", catalogID)
	return paginate[Offer](ctx, c, "/offers", q)
}

// Search is the API's own fuzzy offer search (max 10 hits). Prefer the
// local database, which holds every offer and its history.
func (c *Client) Search(ctx context.Context, query string, loc Location) ([]Offer, error) {
	q := url.Values{}
	q.Set("query", query)
	loc.values(q)
	q.Set("limit", "100")
	var out []Offer
	err := c.get(ctx, "/offers/search", q, &out)
	return out, err
}

// PageImages are one leaflet page in three sizes.
type PageImages struct {
	Thumb string `json:"thumb"`
	View  string `json:"view"`
	Zoom  string `json:"zoom"`
}

// CatalogPages lists a catalog's pages in order (page 1 first).
func (c *Client) CatalogPages(ctx context.Context, catalogID string) ([]PageImages, error) {
	var out []PageImages
	err := c.get(ctx, "/catalogs/"+url.PathEscape(catalogID)+"/pages", url.Values{}, &out)
	return out, err
}
