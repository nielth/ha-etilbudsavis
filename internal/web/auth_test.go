package web

import (
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"testing"

	"ha-etilbudsavis/internal/app"
	"ha-etilbudsavis/internal/config"
)

func TestMCPAuth(t *testing.T) {
	cfg := config.Default()
	cfg.Database = ":memory:"
	cfg.HTTP.Token = "secret"
	log := slog.New(slog.NewTextHandler(io.Discard, nil))
	a, err := app.New(cfg, log)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(a.Close)
	ok := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { w.WriteHeader(200) })
	s, err := New(a, ok, log)
	if err != nil {
		t.Fatal(err)
	}
	h := s.Handler()
	for _, tc := range []struct {
		name, url, header, xff string
		want                   int
	}{
		{"header", "/mcp", "Bearer secret", "", 200},
		{"none", "/mcp", "", "", 401},
		{"wrong", "/mcp?token=nope", "", "", 401},
		{"url token (HA)", "/mcp?token=secret", "", "", 200},
		{"url token through proxy", "/mcp?token=secret", "", "1.2.3.4", 401},
	} {
		r := httptest.NewRequest("POST", tc.url, nil)
		if tc.header != "" {
			r.Header.Set("Authorization", tc.header)
		}
		if tc.xff != "" {
			r.Header.Set("X-Forwarded-For", tc.xff)
		}
		w := httptest.NewRecorder()
		h.ServeHTTP(w, r)
		if w.Code != tc.want {
			t.Errorf("%s: got %d, want %d", tc.name, w.Code, tc.want)
		}
	}
}
