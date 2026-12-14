package ha

import (
	"encoding/json"
	"fmt"
	"log/slog"
	"math"
	"strconv"
	"strings"
	"sync"
	"time"

	paho "github.com/eclipse/paho.mqtt.golang"

	"ha-etilbudsavis/internal/deals"
	"ha-etilbudsavis/internal/i18n"
	"ha-etilbudsavis/internal/pantry"
	"ha-etilbudsavis/internal/store"
)

const nodeID = "etilbudsavis"

// State is everything published to Home Assistant.
type State struct {
	Evaluations []deals.Evaluation
	Stock       map[int64]pantry.StockLevel
	Shopping    []store.ShoppingItem
	Expiring    []pantry.ExpiringLot
	LastSync    *store.SyncRun
	Stats       store.OfferStats
	PublicURL   string
	MinRating   deals.Rating
}

// Publisher owns the MQTT connection and the discovery entities.
type Publisher struct {
	Prefix string // discovery prefix, "homeassistant"
	Base   string // our topic root, "etilbudsavis"
	Log    *slog.Logger
	// Callbacks from HA. They run on the MQTT goroutine; keep them short.
	OnStockSet func(slug string, value float64)
	OnCommand  func(cmd string)
	// Current returns the state to (re)publish, e.g. after an HA restart.
	Current func() (State, error)

	client paho.Client
	mu     sync.Mutex
	// discovery config topics seen on the broker (retained) and published
	// by us, to remove entities of deleted products.
	seen      map[string]bool
	published map[string]bool
}

type MQTTOptions struct {
	URL, Username, Password, ClientID string
}

// Connect connects and keeps reconnecting in the background.
func (p *Publisher) Connect(o MQTTOptions) error {
	p.seen, p.published = map[string]bool{}, map[string]bool{}
	opts := paho.NewClientOptions().
		AddBroker(o.URL).
		SetClientID(o.ClientID).
		SetUsername(o.Username).
		SetPassword(o.Password).
		SetAutoReconnect(true).
		SetConnectRetry(true).
		SetConnectRetryInterval(10*time.Second).
		SetOrderMatters(false).
		SetWill(p.availability(), "offline", 1, true).
		SetOnConnectHandler(p.onConnect).
		SetConnectionLostHandler(func(_ paho.Client, err error) { p.Log.Warn("mqtt connection lost", "err", err) })
	p.client = paho.NewClient(opts)
	tok := p.client.Connect()
	// With ConnectRetry the token completes only once connected; do not
	// block startup on a broker that is down.
	if tok.WaitTimeout(10*time.Second) && tok.Error() != nil {
		return tok.Error()
	}
	return nil
}

func (p *Publisher) Close() {
	if p.client == nil {
		return
	}
	p.publish(p.availability(), "offline", true)
	p.client.Disconnect(500)
}

func (p *Publisher) availability() string { return p.Base + "/status" }

func (p *Publisher) onConnect(c paho.Client) {
	p.Log.Info("mqtt connected")
	p.publish(p.availability(), "online", true)
	sub := func(topic string, h paho.MessageHandler) {
		if t := c.Subscribe(topic, 1, h); t.Wait() && t.Error() != nil {
			p.Log.Error("mqtt subscribe failed", "topic", topic, "err", t.Error())
		}
	}
	sub(fmt.Sprintf("%s/+/%s/+/config", p.Prefix, nodeID), func(_ paho.Client, m paho.Message) {
		if len(m.Payload()) > 0 {
			p.mu.Lock()
			p.seen[m.Topic()] = true
			p.mu.Unlock()
		}
	})
	sub(p.Base+"/p/+/stock/set", func(_ paho.Client, m paho.Message) {
		parts := strings.Split(m.Topic(), "/")
		if len(parts) < 4 || p.OnStockSet == nil {
			return
		}
		v, err := strconv.ParseFloat(strings.TrimSpace(string(m.Payload())), 64)
		if err != nil {
			p.Log.Warn("bad stock value", "payload", string(m.Payload()))
			return
		}
		go p.OnStockSet(parts[len(parts)-3], v)
	})
	sub(p.Base+"/cmd/+", func(_ paho.Client, m paho.Message) {
		parts := strings.Split(m.Topic(), "/")
		if p.OnCommand != nil {
			go p.OnCommand(parts[len(parts)-1])
		}
	})
	// HA restarted: send discovery again.
	sub(p.Prefix+"/status", func(_ paho.Client, m paho.Message) {
		if string(m.Payload()) == "online" {
			go p.Refresh()
		}
	})
	go func() {
		// Give retained config messages a moment to arrive, then publish.
		time.Sleep(2 * time.Second)
		p.Refresh()
	}()
}

// Refresh publishes the current state.
func (p *Publisher) Refresh() {
	if p.Current == nil {
		return
	}
	st, err := p.Current()
	if err != nil {
		p.Log.Error("mqtt: build state", "err", err)
		return
	}
	p.Publish(st)
}

func (p *Publisher) publish(topic string, payload any, retain bool) {
	if p.client == nil || !p.client.IsConnectionOpen() {
		return
	}
	var b []byte
	switch v := payload.(type) {
	case string:
		b = []byte(v)
	case []byte:
		b = v
	default:
		var err error
		if b, err = json.Marshal(v); err != nil {
			p.Log.Error("mqtt marshal", "topic", topic, "err", err)
			return
		}
	}
	p.client.Publish(topic, 1, retain, b)
}

func (p *Publisher) config(component, objectID string, cfg map[string]any) {
	topic := fmt.Sprintf("%s/%s/%s/%s/config", p.Prefix, component, nodeID, objectID)
	cfg["unique_id"] = nodeID + "_" + objectID
	cfg["default_entity_id"] = component + "." + nodeID + "_" + objectID
	cfg["availability_topic"] = p.availability()
	p.published[topic] = true
	p.publish(topic, cfg, true)
}

func (p *Publisher) hubDevice(url string) map[string]any {
	d := map[string]any{"identifiers": []string{"etilbudsavis_hub"}, "name": "Etilbudsavis", "manufacturer": "Etilbudsavis",
		"model": i18n.T("Grocery prices & pantry"), "sw_version": "1.0"}
	if url != "" {
		d["configuration_url"] = url
	}
	return d
}

// Publish sends discovery configs and states, and removes entities of
// products that no longer exist.
func (p *Publisher) Publish(st State) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.client == nil || !p.client.IsConnectionOpen() {
		return
	}
	p.published = map[string]bool{}
	hub := p.hubDevice(st.PublicURL)
	h := p.Base + "/hub"

	p.config("sensor", "deals", map[string]any{"name": i18n.T("Good deals"), "state_topic": h + "/deals", "json_attributes_topic": h + "/deals_attr",
		"icon": "mdi:tag-heart", "state_class": "measurement", "device": hub})
	p.config("sensor", "shopping", map[string]any{"name": i18n.T("Shopping list"), "state_topic": h + "/shopping", "json_attributes_topic": h + "/shopping_attr",
		"icon": "mdi:cart", "device": hub})
	p.config("sensor", "expiring", map[string]any{"name": i18n.T("Expiring soon"), "state_topic": h + "/expiring", "json_attributes_topic": h + "/expiring_attr",
		"icon": "mdi:clock-alert", "device": hub})
	p.config("sensor", "low_stock", map[string]any{"name": i18n.T("Low stock"), "state_topic": h + "/low", "json_attributes_topic": h + "/low_attr",
		"icon": "mdi:package-variant-remove", "device": hub})
	p.config("sensor", "last_sync", map[string]any{"name": i18n.T("Last sync"), "state_topic": h + "/last_sync", "json_attributes_topic": h + "/sync_attr",
		"device_class": "timestamp", "entity_category": "diagnostic", "device": hub})
	p.config("sensor", "offers", map[string]any{"name": i18n.T("Offers tracked"), "state_topic": h + "/offers", "json_attributes_topic": h + "/offers_attr",
		"icon": "mdi:database", "state_class": "measurement", "entity_category": "diagnostic", "device": hub})
	p.config("button", "sync", map[string]any{"name": i18n.T("Sync offers now"), "command_topic": p.Base + "/cmd/sync", "icon": "mdi:cloud-sync", "device": hub})
	p.config("button", "fill_shopping", map[string]any{"name": i18n.T("Fill shopping list"), "command_topic": p.Base + "/cmd/generate",
		"icon": "mdi:cart-plus", "device": hub})

	var dealList []map[string]any
	var lowList []map[string]any
	for _, ev := range st.Evaluations {
		p.publishProduct(ev, st)
		if ev.Product.Watch && ev.Best != nil && ev.Rating.Rank() >= st.MinRating.Rank() {
			dealList = append(dealList, compactDeal(ev))
		}
		if lv, ok := st.Stock[ev.Product.ID]; ok && lv.Low {
			lowList = append(lowList, map[string]any{"name": ev.Product.Name, "quantity": lv.Quantity, "unit": lv.Unit, "min": ev.Product.MinStock})
		}
	}
	p.publish(h+"/deals", strconv.Itoa(len(dealList)), true)
	p.publish(h+"/deals_attr", map[string]any{"deals": nonNil(dealList)}, true)

	var shop []map[string]any
	for _, it := range st.Shopping {
		if !it.Done {
			shop = append(shop, map[string]any{"name": it.Name, "quantity": it.Quantity, "unit": it.Unit, "reason": it.Reason, "note": it.Note})
		}
	}
	p.publish(h+"/shopping", strconv.Itoa(len(shop)), true)
	p.publish(h+"/shopping_attr", map[string]any{"items": nonNil(shop)}, true)

	var exp []map[string]any
	for _, l := range st.Expiring {
		exp = append(exp, map[string]any{"name": l.Product, "quantity": l.Quantity, "unit": l.Unit, "best_before": dateStr(l.BestBefore),
			"days_left": l.DaysLeft, "location": l.Location})
	}
	p.publish(h+"/expiring", strconv.Itoa(len(exp)), true)
	p.publish(h+"/expiring_attr", map[string]any{"items": nonNil(exp)}, true)
	p.publish(h+"/low", strconv.Itoa(len(lowList)), true)
	p.publish(h+"/low_attr", map[string]any{"items": nonNil(lowList)}, true)
	if st.LastSync != nil && st.LastSync.FinishedAt != nil {
		p.publish(h+"/last_sync", st.LastSync.FinishedAt.UTC().Format(time.RFC3339), true)
		p.publish(h+"/sync_attr", map[string]any{"catalogs": st.LastSync.Catalogs, "new_offers": st.LastSync.OffersNew, "error": st.LastSync.Error}, true)
	} else {
		p.publish(h+"/last_sync", "None", true)
	}
	p.publish(h+"/offers", strconv.Itoa(st.Stats.Offers), true)
	p.publish(h+"/offers_attr", map[string]any{"active": st.Stats.ActiveOffers, "dealers": st.Stats.Dealers, "catalogs": st.Stats.Catalogs,
		"history_since": dateStr(&st.Stats.Oldest)}, true)

	// Remove entities that we did not publish this round.
	for topic := range p.seen {
		if !p.published[topic] {
			p.Log.Info("mqtt: removing stale entity", "topic", topic)
			p.publish(topic, "", true)
			delete(p.seen, topic)
		}
	}
	for topic := range p.published {
		p.seen[topic] = true
	}
}

func (p *Publisher) publishProduct(ev deals.Evaluation, st State) {
	pr := ev.Product
	slug := pr.Slug
	t := p.Base + "/p/" + slug
	dev := map[string]any{"identifiers": []string{"etilbudsavis_p_" + slug}, "name": pr.Name, "manufacturer": "Etilbudsavis",
		"model": strings.TrimSpace(i18n.T("Product") + " " + pr.Category), "via_device": "etilbudsavis_hub"}
	if st.PublicURL != "" {
		dev["configuration_url"] = fmt.Sprintf("%s/product/%d", strings.TrimRight(st.PublicURL, "/"), pr.ID)
	}
	unit := "kr/" + string(ev.Base)
	if ev.Base == "100m" {
		unit = "kr/100 m"
	}
	p.config("sensor", slug+"_price", map[string]any{"name": i18n.T("Best price"), "state_topic": t + "/price", "json_attributes_topic": t + "/attr",
		"unit_of_measurement": unit, "state_class": "measurement", "suggested_display_precision": 2, "icon": "mdi:tag", "device": dev})
	p.config("sensor", slug+"_lowest", map[string]any{"name": i18n.T("Lowest seen"), "state_topic": t + "/lowest", "unit_of_measurement": unit,
		"state_class": "measurement", "suggested_display_precision": 2, "icon": "mdi:arrow-collapse-down", "device": dev})
	p.config("sensor", slug+"_rating", map[string]any{"name": i18n.T("Deal"), "state_topic": t + "/rating", "device_class": "enum",
		"options": []string{"excellent", "good", "average", "poor", "unknown", "none"}, "icon": "mdi:thumbs-up-down", "device": dev})

	lv := st.Stock[pr.ID]
	step, max := stockStep(pr.StockUnit)
	p.config("number", slug+"_stock", map[string]any{"name": i18n.T("Stock"), "state_topic": t + "/stock", "command_topic": t + "/stock/set",
		"unit_of_measurement": pr.StockUnit, "min": 0, "max": max, "step": step, "mode": "box", "icon": "mdi:fridge", "device": dev})
	if pr.MinStock > 0 {
		p.config("binary_sensor", slug+"_low", map[string]any{"name": i18n.T("Low stock"), "state_topic": t + "/low", "device_class": "problem",
			"payload_on": "ON", "payload_off": "OFF", "device": dev})
	}
	p.config("sensor", slug+"_expiry", map[string]any{"name": i18n.T("Best before"), "state_topic": t + "/expiry", "device_class": "date",
		"icon": "mdi:calendar-clock", "device": dev})

	if ev.Best != nil {
		p.publish(t+"/price", fmt.Sprintf("%.2f", ev.Best.Value()), true)
	} else {
		p.publish(t+"/price", "None", true)
	}
	if ev.Stats.Lowest != nil {
		p.publish(t+"/lowest", fmt.Sprintf("%.2f", ev.Stats.Lowest.Value()), true)
	} else {
		p.publish(t+"/lowest", "None", true)
	}
	p.publish(t+"/rating", string(ev.Rating), true)
	p.publish(t+"/stock", trimFloat(lv.Quantity), true)
	if lv.Low {
		p.publish(t+"/low", "ON", true)
	} else {
		p.publish(t+"/low", "OFF", true)
	}
	if lv.NextExpiry != nil {
		p.publish(t+"/expiry", lv.NextExpiry.Local().Format("2006-01-02"), true)
	} else {
		p.publish(t+"/expiry", "None", true)
	}
	p.publish(t+"/attr", productAttributes(ev, lv, st.PublicURL), true)
}

// productAttributes stays well under HA's 16 KB attribute limit.
func productAttributes(ev deals.Evaluation, lv pantry.StockLevel, publicURL string) map[string]any {
	a := map[string]any{
		"rating": ev.Rating, "advice": ev.Advice, "unit": ev.Label, "base": ev.Base,
		"history_weeks": ev.Stats.Weeks, "median_sale_price": nz(ev.Stats.Median), "regular_price": nz(ev.Stats.RegularPrice),
		"target_price": nz(ev.Product.TargetPrice), "vs_lowest_pct": ev.VsLowestPct, "vs_median_pct": ev.VsMedianPct,
		"saving_pct": ev.SavingPct, "stock": lv.Quantity, "stock_unit": lv.Unit, "category": ev.Product.Category,
		"tracked": ev.Product.Watch,
	}
	if b := ev.Best; b != nil {
		a["dealer"], a["heading"], a["description"] = b.Dealer, b.Heading, truncate(b.Description, 200)
		a["package_price"], a["pre_price"] = b.Price, nz(b.PrePrice)
		a["valid_from"], a["valid_till"] = b.RunFrom.UTC().Format(time.RFC3339), b.RunTill.UTC().Format(time.RFC3339)
		a["unit_price_max"], a["unit_price_source"], a["member_price"], a["multibuy"] = b.Unit.Max, b.Unit.Source, b.MemberOnly, b.Multibuy
		a["entity_picture"] = b.Image
	}
	if l := ev.Stats.Lowest; l != nil {
		a["lowest_price"], a["lowest_dealer"], a["lowest_date"] = l.Value(), l.Dealer, l.RunFrom.Local().Format("2006-01-02")
	}
	var cur []map[string]any
	for i, o := range ev.Current {
		if i == 6 {
			break
		}
		cur = append(cur, map[string]any{"dealer": o.Dealer, "unit_price": o.Value(), "price": o.Price, "heading": o.Heading,
			"label": o.Label, "till": o.RunTill.Local().Format("2006-01-02"),
			"page_image": o.PageImage, "leaflet_url": o.Leaflet})
	}
	a["offers"] = nonNil(cur)
	// Last 12 sale observations, newest first, for template cards.
	var hist []map[string]any
	for i, o := range ev.History {
		if i == 12 {
			break
		}
		hist = append(hist, map[string]any{"date": o.RunFrom.Local().Format("2006-01-02"), "dealer": o.Dealer, "unit_price": o.Value(), "price": o.Price})
	}
	a["history"] = nonNil(hist)
	if publicURL != "" {
		a["url"] = fmt.Sprintf("%s/product/%d", strings.TrimRight(publicURL, "/"), ev.Product.ID)
	}
	return a
}

func compactDeal(ev deals.Evaluation) map[string]any {
	b := ev.Best
	return map[string]any{"name": ev.Product.Name, "rating": ev.Rating, "unit_price": b.Value(), "unit": ev.Label, "price": b.Price,
		"dealer": b.Dealer, "till": b.RunTill.Local().Format("2006-01-02"), "vs_lowest_pct": ev.VsLowestPct, "advice": ev.Advice}
}

func stockStep(unit string) (step float64, max float64) {
	switch unit {
	case "g", "ml":
		return 1, 100000
	case "kg", "l":
		return 0.05, 1000
	case "dl", "hg":
		return 0.5, 1000
	}
	return 1, 1000
}

func trimFloat(v float64) string {
	return strconv.FormatFloat(math.Round(v*1000)/1000, 'f', -1, 64)
}

func nz(v float64) any {
	if v == 0 {
		return nil
	}
	return v
}

func nonNil(v []map[string]any) []map[string]any {
	if v == nil {
		return []map[string]any{}
	}
	return v
}

func dateStr(t *time.Time) string {
	if t == nil || t.IsZero() {
		return ""
	}
	return t.Local().Format("2006-01-02")
}

func truncate(s string, n int) string {
	r := []rune(s)
	if len(r) <= n {
		return s
	}
	return string(r[:n]) + "…"
}
