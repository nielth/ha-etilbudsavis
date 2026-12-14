package aicheck

import (
	"context"
	"encoding/json"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/anthropics/anthropic-sdk-go/v2"
	"github.com/anthropics/anthropic-sdk-go/v2/option"

	"ha-etilbudsavis/internal/match"
	"ha-etilbudsavis/internal/store"
	"ha-etilbudsavis/internal/unitprice"
)

// fakeClaude answers like the Messages API: rejects offers with "PÅLEGG"
// in the heading and reads "1 KG" as 1 kg.
type fakeClaude struct {
	requests []map[string]any
}

func (f *fakeClaude) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	var req map[string]any
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		http.Error(w, err.Error(), 400)
		return
	}
	f.requests = append(f.requests, req)
	msgs := req["messages"].([]any)
	content := msgs[0].(map[string]any)["content"].([]any)
	var in struct {
		Offers []struct {
			ID      int    `json:"id"`
			Heading string `json:"heading"`
		} `json:"offers"`
	}
	if err := json.Unmarshal([]byte(content[0].(map[string]any)["text"].(string)), &in); err != nil {
		http.Error(w, err.Error(), 400)
		return
	}
	type result struct {
		ID       int     `json:"id"`
		Match    bool    `json:"match"`
		Quantity float64 `json:"quantity"`
		Label    string  `json:"label"`
		Reason   string  `json:"reason"`
	}
	var out struct {
		Results []result `json:"results"`
	}
	for _, o := range in.Offers {
		r := result{ID: o.ID, Match: !strings.Contains(o.Heading, "PÅLEGG"), Label: "Prior " + strings.ToLower(o.Heading)}
		if !r.Match {
			r.Reason = "pålegg, ikke rå filet"
		}
		if strings.Contains(o.Heading, "1 KG") {
			r.Quantity = 1
		}
		out.Results = append(out.Results, r)
	}
	text, _ := json.Marshal(out)
	w.Header().Set("Content-Type", "application/json")
	json.NewEncoder(w).Encode(map[string]any{
		"id": "msg_1", "type": "message", "role": "assistant", "model": req["model"],
		"content":     []any{map[string]any{"type": "text", "text": string(text)}},
		"stop_reason": "end_turn",
		"usage":       map[string]any{"input_tokens": 100, "output_tokens": 50},
	})
}

func TestCheckProduct(t *testing.T) {
	ctx := context.Background()
	now := time.Now()
	fake := &fakeClaude{}
	srv := httptest.NewServer(fake)
	t.Cleanup(srv.Close)

	st, err := store.Open(":memory:")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { st.Close() })
	p := store.Product{Name: "Kyllingfilet", StockUnit: "g", Rule: match.Rule{Include: []string{"kyllingfilet"}, Base: unitprice.KG}}
	if err := st.SaveProduct(ctx, &p, now); err != nil {
		t.Fatal(err)
	}
	var offers []store.Offer
	for i, h := range []string{"KYLLINGFILET 1 KG", "KYLLINGFILETPÅLEGG", "KYLLINGFILET 1 KG", "LAKSEFILET"} {
		offers = append(offers, store.Offer{ID: string(rune('a' + i)), CatalogID: "c", DealerID: "d", DealerName: []string{"KIWI", "KIWI", "Extra", "KIWI"}[i],
			Heading: h, Price: 129, Currency: "NOK", RunFrom: now.Add(-24 * time.Hour), RunTill: now.Add(5 * 24 * time.Hour),
			SearchHead: match.Normalize(h)})
	}
	if _, err := st.UpsertOffers(ctx, offers, now); err != nil {
		t.Fatal(err)
	}

	c := &Checker{Store: st, Model: DefaultModel, Log: slog.New(slog.NewTextHandler(io.Discard, nil)),
		Client: anthropic.NewClient(option.WithAPIKey("test"), option.WithBaseURL(srv.URL))}
	if err := c.CheckProduct(ctx, p, now); err != nil {
		t.Fatal(err)
	}
	// One request; the same text at two chains is asked about once, and
	// LAKSEFILET never matched the word rule.
	if len(fake.requests) != 1 {
		t.Fatalf("%d requests, want 1", len(fake.requests))
	}
	req := fake.requests[0]
	if req["model"] != "claude-haiku-5-5" {
		t.Errorf("model %v", req["model"])
	}
	oc, _ := req["output_config"].(map[string]any)
	if f, _ := oc["format"].(map[string]any); f["type"] != "json_schema" || f["schema"] == nil {
		t.Errorf("output_config %v", oc)
	}
	checks, err := st.OfferChecks(ctx, p.ID)
	if err != nil {
		t.Fatal(err)
	}
	if len(checks) != 2 {
		t.Fatalf("%d checks, want 2: %+v", len(checks), checks)
	}
	if ck := checks[store.OfferCheckKey(p, offers[1])]; ck.Match || ck.Reason == "" {
		t.Errorf("pålegg: %+v", ck)
	}
	if ck := checks[store.OfferCheckKey(p, offers[0])]; !ck.Match || ck.Quantity != 1 || ck.Label != "Prior kyllingfilet 1 kg" {
		t.Errorf("1 kg fillet: %+v", ck)
	}

	// Checked offers are not asked about again.
	if err := c.CheckProduct(ctx, p, now); err != nil {
		t.Fatal(err)
	}
	if len(fake.requests) != 1 {
		t.Errorf("asked again: %d requests", len(fake.requests))
	}
}
