// Package config loads ha-etilbudsavis.yaml. ${VAR} references are expanded from
// the environment so secrets can stay out of the file.
package config

import (
	"errors"
	"fmt"
	"io"
	"os"
	"strings"
	"time"

	"gopkg.in/yaml.v3"
)

type Config struct {
	Location     Location      `yaml:"location"`
	Dealers      []string      `yaml:"dealers"`
	SyncInterval time.Duration `yaml:"sync_interval"`
	Database     string        `yaml:"database"`
	TimeZone     string        `yaml:"timezone"`
	Language     string        `yaml:"language"` // nb or en: advice, notifications, HA names, web UI
	HTTP         HTTP          `yaml:"http"`
	MQTT         MQTT          `yaml:"mqtt"`
	HA           HA            `yaml:"homeassistant"`
	Notify       Notify        `yaml:"notifications"`
	Deals        Deals         `yaml:"deals"`
	AI           AI            `yaml:"ai"`
	Recipes      Recipes       `yaml:"recipes"`
	Nutrition    Nutrition     `yaml:"nutrition"`
}

// Nutrition connects to a meny-scrape database (MySQL): nutrition per
// product, and the user's calorie tracking (recipes and food diary) kept
// there. Off without a DSN.
type Nutrition struct {
	// go-sql-driver DSN, e.g. "etilbudsavis:secret@tcp(host.docker.internal:3307)/meny"
	MySQLDSN string `yaml:"mysql_dsn"`
	// The meny-scrape user (users.id) whose recipes and diary are used.
	UserID int `yaml:"user_id"`
}

// Recipes are recipe websites to read (schema.org Recipe pages listed in
// their sitemaps). They are checked for new recipes every Every.
type Recipes struct {
	Sources []RecipeSource `yaml:"sources"`
	Every   time.Duration  `yaml:"every"`
}

type RecipeSource struct {
	Name    string `yaml:"name"`
	Sitemap string `yaml:"sitemap"`
}

type Location struct {
	Lat      float64 `yaml:"lat"`
	Lng      float64 `yaml:"lng"`
	RadiusKm float64 `yaml:"radius_km"`
}

type HTTP struct {
	Addr string `yaml:"addr"`
	// PublicURL is how Home Assistant / your phone reaches the web UI
	// (used for links in notifications).
	PublicURL string `yaml:"public_url"`
	// Token protects /mcp and the JSON API (Authorization: Bearer ...).
	// Empty: no auth (only on a trusted network).
	Token string `yaml:"token"`
}

type MQTT struct {
	URL             string `yaml:"url"` // tcp://host:1883, empty disables MQTT
	Username        string `yaml:"username"`
	Password        string `yaml:"password"`
	ClientID        string `yaml:"client_id"`
	DiscoveryPrefix string `yaml:"discovery_prefix"`
	BaseTopic       string `yaml:"base_topic"`
}

type HA struct {
	URL   string `yaml:"url"` // http://homeassistant.local:8123, empty disables
	Token string `yaml:"token"`
	// TodoEntity is the HA to-do list mirrored from the shopping list.
	TodoEntity string `yaml:"todo_entity"`
	// CheckoffAddsStock: ticking an item in HA adds it to inventory.
	CheckoffAddsStock *bool         `yaml:"checkoff_adds_stock"`
	TodoPoll          time.Duration `yaml:"todo_poll"`
	// NotifyServices are called directly (e.g. notify.mobile_app_pixel).
	// Events are always fired too, for your own automations.
	NotifyServices []string `yaml:"notify_services"`
}

type Notify struct {
	// MinRating for deal notifications: excellent or good.
	MinRating string `yaml:"min_rating"`
	// ExpiryDays: warn about stock expiring within this many days.
	ExpiryDays int `yaml:"expiry_days"`
	// DailyAt is the local time for the daily expiry/low-stock check.
	DailyAt string `yaml:"daily_at"`
	// WeeklyDay and WeeklyAt: when the weekly "worth buying" digest goes
	// out (local time), once the week's leaflets are in.
	WeeklyDay string `yaml:"weekly_day"`
	WeeklyAt  string `yaml:"weekly_at"`
}

var weekdays = map[string]time.Weekday{"monday": time.Monday, "tuesday": time.Tuesday, "wednesday": time.Wednesday,
	"thursday": time.Thursday, "friday": time.Friday, "saturday": time.Saturday, "sunday": time.Sunday}

// Weekday is WeeklyDay as a time.Weekday.
func (n Notify) Weekday() time.Weekday { return weekdays[strings.ToLower(n.WeeklyDay)] }

// AI: Claude checks that word-matched offers really are the product and
// reads their package size. Off without an API key.
type AI struct {
	APIKey string `yaml:"api_key"`
	Model  string `yaml:"model"`
}

type Deals struct {
	LookbackDays          int     `yaml:"lookback_days"`
	ExcellentTolerancePct float64 `yaml:"excellent_tolerance_pct"`
	AverageMarginPct      float64 `yaml:"average_margin_pct"`
	MinHistory            int     `yaml:"min_history"`
}

// Default returns a configuration for Stavanger, in Norwegian, with
// everything optional off.
func Default() Config {
	return Config{
		Location:     Location{Lat: 58.9700, Lng: 5.7331, RadiusKm: 15},
		SyncInterval: 6 * time.Hour,
		Database:     "ha-etilbudsavis.db",
		TimeZone:     "Europe/Oslo",
		Language:     "nb",
		HTTP:         HTTP{Addr: ":8080"},
		MQTT:         MQTT{ClientID: "ha-etilbudsavis", DiscoveryPrefix: "homeassistant", BaseTopic: "etilbudsavis"},
		HA:           HA{TodoEntity: "todo.handleliste", TodoPoll: time.Minute},
		Notify:       Notify{MinRating: "excellent", ExpiryDays: 3, DailyAt: "08:00", WeeklyDay: "monday", WeeklyAt: "10:00"},
		Deals:        Deals{LookbackDays: 365, ExcellentTolerancePct: 3, AverageMarginPct: 10, MinHistory: 2},
		Recipes:      Recipes{Every: 7 * 24 * time.Hour},
	}
}

// Load reads path on top of the defaults. A missing file is an error
// unless path is empty.
func Load(path string) (Config, error) {
	c := Default()
	if path != "" {
		b, err := os.ReadFile(path)
		if err != nil {
			return c, err
		}
		expanded := os.Expand(string(b), func(k string) string { return os.Getenv(k) })
		dec := yaml.NewDecoder(strings.NewReader(expanded))
		dec.KnownFields(true)
		if err := dec.Decode(&c); err != nil && !errors.Is(err, io.EOF) {
			return c, fmt.Errorf("%s: %w", path, err)
		}
	}
	// A few environment overrides for container setups.
	if v := os.Getenv("ETILBUDSAVIS_DATABASE"); v != "" {
		c.Database = v
	}
	if v := os.Getenv("ETILBUDSAVIS_HTTP_ADDR"); v != "" {
		c.HTTP.Addr = v
	}
	if c.AI.APIKey == "" {
		c.AI.APIKey = os.Getenv("ANTHROPIC_API_KEY")
	}
	if v := os.Getenv("ETILBUDSAVIS_LANGUAGE"); v != "" {
		c.Language = v
	}
	return c, c.Validate()
}

func (c Config) Validate() error {
	var errs []error
	if c.Location.Lat < 57 || c.Location.Lat > 72 || c.Location.Lng < 4 || c.Location.Lng > 32 {
		errs = append(errs, fmt.Errorf("location %.4f,%.4f is not in Norway", c.Location.Lat, c.Location.Lng))
	}
	if c.Location.RadiusKm <= 0 || c.Location.RadiusKm > 200 {
		errs = append(errs, errors.New("location.radius_km must be between 0 and 200"))
	}
	if c.SyncInterval < 15*time.Minute {
		errs = append(errs, errors.New("sync_interval must be at least 15m"))
	}
	if c.Notify.MinRating != "excellent" && c.Notify.MinRating != "good" {
		errs = append(errs, errors.New("notifications.min_rating must be excellent or good"))
	}
	if _, err := time.Parse("15:04", c.Notify.DailyAt); err != nil {
		errs = append(errs, fmt.Errorf("notifications.daily_at: %w", err))
	}
	if _, err := time.Parse("15:04", c.Notify.WeeklyAt); err != nil {
		errs = append(errs, fmt.Errorf("notifications.weekly_at: %w", err))
	}
	if _, ok := weekdays[strings.ToLower(c.Notify.WeeklyDay)]; !ok {
		errs = append(errs, fmt.Errorf("notifications.weekly_day must be a weekday in English (monday ...), not %q", c.Notify.WeeklyDay))
	}
	if c.HA.URL != "" && c.HA.Token == "" {
		errs = append(errs, errors.New("homeassistant.token is required when homeassistant.url is set"))
	}
	if c.Language != "nb" && c.Language != "en" {
		errs = append(errs, fmt.Errorf("language must be nb or en, not %q", c.Language))
	}
	if _, err := time.LoadLocation(c.TimeZone); err != nil {
		errs = append(errs, fmt.Errorf("timezone: %w", err))
	}
	for _, r := range c.Recipes.Sources {
		if r.Name == "" || !strings.HasPrefix(r.Sitemap, "http") {
			errs = append(errs, errors.New("recipes.sources: each needs a name and a sitemap URL"))
		}
	}
	if c.Nutrition.MySQLDSN != "" && c.Nutrition.UserID <= 0 {
		errs = append(errs, errors.New("nutrition.user_id is required with nutrition.mysql_dsn"))
	}
	if len(c.Recipes.Sources) > 0 && c.Recipes.Every < time.Hour {
		errs = append(errs, errors.New("recipes.every must be at least 1h"))
	}
	return errors.Join(errs...)
}

// CheckoffAddsStock defaults to true.
func (h HA) CheckoffAddsStockOrDefault() bool {
	return h.CheckoffAddsStock == nil || *h.CheckoffAddsStock
}
