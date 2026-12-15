# Kjøkkenhjelp

Grocery offers from [etilbudsavis.no](https://etilbudsavis.no) with **unit price history**, a pantry
(stock with best-before dates), recipes, a shopping list, preferences and calorie tracking. It publishes
everything to Home Assistant and lets Claude run it through MCP. Written in Go, one binary, SQLite.

It was called *ha-etilbudsavis* before; Home Assistant IDs, MQTT topics and event names still start with
`etilbudsavis`, so existing entities and automations keep working.

The point: **never be fooled by "on sale".** 150 kr for 1 kg one week and 150 kr for 500 g the next
are both "tilbud", but one is 300 kr/kg. Kjøkkenhjelp compares every offer in kr/kg, kr/l or kr/stk
against every sale seen before, and tells you **buy**, **good**, **average** or **wait (it was 150 kr/kg at KIWI in week 48)**.

```
PRODUCT           RATING     BEST NOW      WHERE       LOWEST SEEN
Kyllingfilet      good       146,53 kr/kg  REMA 1000   124,55 (REMA 1000)
Ribbe             excellent  57,00 kr/kg   Extra       57,00 (KIWI)
Kaffe             poor       159,60 kr/kg  KIWI        119,60 (Holdbart)
```

## What it does

- **Syncs every grocery leaflet** near you (REMA 1000, KIWI, Extra, Coop Mega/Prix/Obs/Marked, MENY, SPAR,
  Joker, Bunnpris, Holdbart, Jacobs, Gigaboks, …) every few hours and **keeps every offer forever**:
  that is your price history.
- **Unit prices you can trust** (see [below](#how-unit-prices-are-computed)): what the store printed
  ("pr. kg 155,80") is cross-checked against price ÷ quantity; disagreements are flagged, not hidden.
- **Products** you care about, with match rules ("kyllingfilet" but not "pålegg"), an optional target
  price, and stock settings.
- **Verdict per product**: best offer now, lowest seen, typical sale price, regular price, and advice.
- **Pantry**: stock in lots with best-before dates, uses what expires first, low-stock thresholds. Anything can be stocked: items you only keep at home (løk, melk) are pantry-only (`watch: false`), with stock but no deal alerts, until you track them.
- **Recipes**: what you can cook from stock, what it costs at this week's prices vs usual, suggestions
  that use food before it expires, and "cook" removes the ingredients from stock.
- **Shopping list**, mirrored **both ways** with a Home Assistant to-do list. Ticking an item in HA marks it bought
  **and adds it to stock**. Items you type in HA ("Melk 2 l") are imported.
- **Home Assistant**: a device per product with price, lowest-seen, deal rating, **editable stock**,
  low-stock and best-before entities; hub sensors; buttons; events and push notifications.
- **MCP server** (HTTP and stdio) with 32 tools (45 with calorie tracking), so you can say *"I bought 2 kg chicken"*,
  *"what's worth stocking up on this week?"*, *"add tacos for 4 to the list"*.
- **Recipe websites**: recipes (schema.org) read from sites you list, checked weekly, searchable by
  what you have: *"a recipe from Det glade kjøkken with søtpotet and fløte"*.
- **Calorie tracking** (optional) on a [meny-scrape](#calorie-tracking-meny-scrape) database: nutrition for
  every Meny product, recipes built ingredient by ingredient while you cook (*"I'm using 1 gul løk"*, taken
  out of the pantry too), portions or grams eaten written to a food diary, and kcal, protein, fat, carbs and
  fiber per portion for every recipe-website recipe, to choose by.
- **Web UI** with price history charts, search over all offers (current and past), inventory, recipes.

> **History starts at your first sync.** The etilbudsavis API only lists running leaflets, so there is
> no backfill. Run it early; ratings show "New" (unknown) until a product has two sale weeks of history.
> Set a `target_price` to get "Buy" verdicts from day one.

## Quick start (Docker)

`compose.yaml` runs Kjøkkenhjelp and a Mosquitto MQTT broker next to Home Assistant, with plain
`docker compose` or as a Komodo stack. Full steps: [`deploy/README.md`](deploy/README.md).

```sh
cp .env.example .env                  # tokens and MQTT passwords
docker compose up -d --build
docker compose exec kjokkenhjelp kjokkenhjelp import /examples/household.yaml
```

Open `http://<host>:8090`. The first sync runs at start-up (about 10 s, roughly 1,500 offers).

Without Docker: `go build ./cmd/kjokkenhjelp && ./kjokkenhjelp -config config/kjokkenhjelp.yaml serve`.

### Configuration

See [`config/kjokkenhjelp.example.yaml`](config/kjokkenhjelp.example.yaml). The important parts:

| Key | Meaning |
|---|---|
| `location.lat/lng/radius_km` | Where you shop; leaflets are regional. Default: Stavanger, 15 km (covers Sandnes and Sola). |
| `language` | `nb` (default) or `en`, for advice, notifications, HA entity names, shopping notes and the web UI. Change it and restart. Also `KJOKKENHJELP_LANGUAGE`. |
| `dealers` | Chains to track. Empty = all grocery chains. |
| `http.token` | Bearer token for `/mcp` and `/api`. The read-only UI stays open on your LAN. |
| `mqtt.url` | Your broker (e.g. the Mosquitto add-on). Empty disables MQTT. |
| `homeassistant.url/token` | For the to-do list, events and notifications. |
| `homeassistant.todo_entity` | The HA to-do list to mirror (create one with *Local To-do*). |
| `notifications.min_rating` | `excellent` (default) or `good`: which deals fire `etilbudsavis_deal`, and what the weekly digest lists without Claude. |
| `notifications.weekly_day/weekly_at` | When the weekly "worth buying" push goes out. Default `monday` `10:00`. |
| `recipes.sources` / `recipes.every` | Recipe websites to read: `name` and `sitemap` (sitemap or sitemap index URL). Only new and changed pages are fetched, one per second, respecting robots.txt; checked every `every` (default `168h`). Only add sites you may copy recipes from. |
| `ai.api_key` / `ai.model` | Optional Claude check of matched offers (see below). Also `ANTHROPIC_API_KEY`. Default model `claude-haiku-5-5`. |

`${VAR}` in the file is read from the environment.

## Home Assistant

1. Install the **Mosquitto broker** add-on and the **MQTT** integration (if you have not already).
2. Add a **Local To-do** list called *Handleliste* (`todo.handleliste`).
3. Create a **long-lived access token** (your profile → Security) and put it in `.env`.
4. Start Kjøkkenhjelp. An **Etilbudsavis** hub device and one device per product appear under the MQTT integration.

### Entities

Per product (e.g. *Kyllingfilet*):

| Entity | What |
|---|---|
| `sensor.etilbudsavis_kyllingfilet_price` | Best unit price now (kr/kg). Recorded as long-term statistics, so HA graphs it. Attributes: rating, advice, dealer, package price, valid till, lowest/median/regular price, current offers, last 12 sales, image, link. |
| `sensor.etilbudsavis_kyllingfilet_lowest` | Lowest unit price seen. |
| `sensor.etilbudsavis_kyllingfilet_rating` | `excellent`, `good`, `average`, `poor`, `unknown`, `none`. |
| `number.etilbudsavis_kyllingfilet_stock` | **Editable** stock in the product's unit. Lowering it takes from the lot that expires first. |
| `binary_sensor.etilbudsavis_kyllingfilet_low` | Below `min_stock` (only if set). |
| `sensor.etilbudsavis_kyllingfilet_expiry` | Next best-before date. |

Hub: `sensor.etilbudsavis_deals` (count, plus list in attributes), `sensor.etilbudsavis_shopping`,
`sensor.etilbudsavis_expiring`, `sensor.etilbudsavis_low_stock`, `sensor.etilbudsavis_last_sync`, `sensor.etilbudsavis_offers`,
`button.etilbudsavis_sync`, `button.etilbudsavis_fill_shopping` (adds low stock and stock-up deals to the list).

Entities of deleted products are removed automatically. Entity IDs, rating states (`excellent`, `poor`, …),
event names and event data keys are the same in every language, so automations keep working if you switch language.

### Events

| Event | When | Data |
|---|---|---|
| `etilbudsavis_deal` | A watched product has a deal at or above `min_rating` (once per offer) | `product`, `rating`, `unit_price`, `unit`, `price`, `dealer`, `heading`, `valid_till`, `advice`, `lowest_price`, `image`, `url` |
| `etilbudsavis_weekly` | Weekly at `weekly_day`/`weekly_at` | `title`, `message`, `picks` (`product`, `dealer`, `unit_price`, `buy`, `reason`), `source` (`claude` or `rules`), `week` |
| `etilbudsavis_expiring` | Daily at `daily_at`, if anything expires within `expiry_days` | `items` |
| `etilbudsavis_low_stock` | Daily, if anything is below its minimum | `items` |

If `notify_services` is set, two things are pushed to the phones: the **weekly digest** and the daily **use soon** list. Single deals are events only.

The weekly digest arrives as one notification per product, grouped (`etilbudsavis-weekly`): the title has the product, unit price and store, the text says how much to buy and why. The picture is the offer cut out of the leaflet; tapping it opens the whole leaflet page.

Each offer in a product's `offers` attribute has `page_image` (the leaflet page it is printed on) and `leaflet_url` (the leaflet on etilbudsavis.no). With the Claude check on, `label` names the exact offer with brand and size ("Unik tørkeruller 8 ruller").

**Weekly digest.** Once per leaflet week, at `weekly_day`/`weekly_at`. With an Anthropic API key, Claude gets every watched product's offers this week, price history, rating, stock (and target stock, shelf life, storage) and your preferences, picks what is worth buying now and how much, and writes the message. The prices and history come from the code; Claude only judges. Every pick must name a real product and offer, and every number in the message must appear in the data, or the rule digest is sent instead: products rated `min_rating` or better.

### Automation examples

```yaml
# Only bother me about deals for things I am low on.
automation:
  - alias: Kjøkkenhjelp – deal on something I'm low on
    trigger:
      - platform: event
        event_type: etilbudsavis_deal
    condition:
      - "{{ is_state('binary_sensor.etilbudsavis_' ~ trigger.event.data.slug ~ '_low', 'on') }}"
    action:
      - service: notify.mobile_app_your_phone
        data:
          title: "{{ trigger.event.data.product }}: {{ trigger.event.data.unit_price }} {{ trigger.event.data.unit }}"
          message: "{{ trigger.event.data.advice }}"
          data:
            image: "{{ trigger.event.data.image }}"
            url: "{{ trigger.event.data.url }}"

  # Reminder when arriving at a store with items on the list.
  - alias: Kjøkkenhjelp – shopping list at the store
    trigger:
      - platform: zone
        entity_id: person.you
        zone: zone.kiwi
        event: enter
    condition:
      - "{{ states('sensor.etilbudsavis_shopping') | int > 0 }}"
    action:
      - service: notify.mobile_app_your_phone
        data:
          title: "Handleliste ({{ states('sensor.etilbudsavis_shopping') }})"
          message: >
            {{ state_attr('sensor.etilbudsavis_shopping', 'items') | map(attribute='name') | join(', ') }}

  # Fill the shopping list every Sunday morning, when new leaflets are out.
  - alias: Kjøkkenhjelp – weekly shopping list
    trigger:
      - platform: time
        at: "09:00"
    condition:
      - condition: time
        weekday: [sun]
    action:
      - service: button.press
        target:
          entity_id: button.etilbudsavis_fill_shopping
```

### Dashboard cards

```yaml
# Deals this week
type: markdown
title: Worth buying
content: >
  {% for d in state_attr('sensor.etilbudsavis_deals', 'deals') %}
  **{{ d.name }}** {{ d.unit_price }} {{ d.unit }} at {{ d.dealer }} (until {{ d.till }})
  {{ d.advice }}
  {% else %}Nothing special this week.{% endfor %}
```

```yaml
# Unit price over time (built-in statistics graph)
type: statistics-graph
title: Kyllingfilet kr/kg
entities:
  - sensor.etilbudsavis_kyllingfilet_price
  - sensor.etilbudsavis_kyllingfilet_lowest
stat_types: [min]
period: week
days_to_show: 180
```

```yaml
# Full history chart and offer list from the web UI
type: iframe
url: http://kjokkenhjelp.lan:8080/product/kyllingfilet
aspect_ratio: 120%
```

```yaml
# Stock you can edit
type: entities
title: Fryser
entities:
  - number.etilbudsavis_kyllingfilet_stock
  - number.etilbudsavis_kjottdeig_storfe_stock
  - number.etilbudsavis_laksefilet_stock
```

## MCP (Claude)

Over HTTP (the server must be running):

```sh
claude mcp add --transport http kjokkenhjelp http://kjokkenhjelp.lan:8080/mcp \
  --header "Authorization: Bearer $KJOKKENHJELP_TOKEN"
```

**Home Assistant** (so its Claude agent, and Siri through Assist, can use the tools): add the *Model Context Protocol* integration with the URL `http://<server>:8090/mcp?token=<token>`, then pick it under the conversation agent's *Control Home Assistant* APIs. HA's client cannot send headers, so a direct request may carry the token in the URL; requests through a reverse proxy (with `X-Forwarded-For`) must use the header, so the token stays out of proxy logs.

Or over stdio, against a local database file:

```json
{
  "mcpServers": {
    "kjokkenhjelp": { "command": "/path/to/kjokkenhjelp", "args": ["-config", "/path/to/kjokkenhjelp.yaml", "mcp"] }
  }
}
```

Tools: `overview`, `search_offers`, `price_history`, `best_deals`, `preview_match`, `sync_offers`,
`list_dealers`, `list_products`, `save_product`, `delete_product`, `get_inventory`, `add_stock`,
`use_stock`, `set_stock`, `expiring_soon`, `list_recipes`, `get_recipe`, `save_recipe`,
`delete_recipe`, `suggest_recipes`, `meal_ideas`, `search_web_recipes`, `get_web_recipe`, `cook_recipe`, `get_shopping_list`, `add_to_shopping_list`,
`check_off_shopping_item`, `remove_shopping_item`, `fill_shopping_list`, `get_preferences`,
`set_preference`, `remove_preference`.
With calorie tracking also: `search_foods`, `list_tracked_recipes`, `get_tracked_recipe`,
`create_tracked_recipe`, `add_tracked_ingredient`, `change_tracked_ingredient`, `update_tracked_recipe`,
`log_meal`, `log_food`, `get_diary`, `delete_diary_entry`, `set_food_nutrition`, `set_tracked_recipe_photo`.

Things to say:

- *"What's a good deal this week? Anything I should stock up on?"*
- *"Is 189 kr/kg for laks good?"* (→ `price_history`)
- *"Track Grandiosa, but not the Big One."* (→ `preview_match`, then `save_product`)
- *"I bought 1.2 kg kyllingfilet, best before Friday, it's in the freezer."*
- *"Save this recipe for 4: …"* / *"What can I make tonight?"* / *"We made the taco."*
- *"I'm allergic to nuts. I don't like koriander."*
- *"Find a dinner from Det glade kjøkken under 600 kcal with lots of protein."*
- *"I'm making soup. I'm using 1 gul løk … 4 gulrøtter, about 300 g … 2 dl kremfløte. It makes 4 portions; I ate 1,5."*

## Calorie tracking (meny-scrape)

With `nutrition.mysql_dsn` set, the server reads a meny-scrape MySQL database (a separate scraper of
meny.no products with a calorie-tracking website): every Meny product with nutrition per 100 g (your corrections and own foods in meny-scrape
included). Your calorie tracking is kept there too, in your meny-scrape account (`nutrition.user_id`), so
the meny-scrape website shows the same recipes and food diary.

- **Cooking along**: `add_tracked_ingredient` finds the food (the plain item first: "melk" is Helmelk, not
  Melkesjokolade), works out grams (pieces of loose produce from Meny's weight per piece, dl and ss through
  the food's density), adds it to the recipe being cooked (the same food again adds to it), and takes it out
  of the pantry when it is there.
- **Eating**: `log_meal` with portions (1, 1.5, 2) or grams of the whole pot (*"1,5 kg, I ate 400 g"*).
  A meal put together once (a breakfast) is built the same way and logged with `one_off`: the diary keeps
  it with its ingredients, and the recipe is removed so the recipe list stays clean.
- **Missing nutrients**: Meny often lists no fiber (or 0) for vegetables. Foods say so (`check_nutrients`),
  and Claude sets a typical value with `set_food_nutrition`. It is stored as your override in meny-scrape
  (`user_product_overrides`, which the daily scrape does not touch), and your recipes and the last 7 days of
  the diary get it too. The background recipe nutrition fills in fiber the same way.
- **Photos**: a tracked recipe can have a photo, uploaded from your phone on the web UI's *My recipes* page,
  taken from a link, or from the recipe website it was copied from. They are kept here, not in meny-scrape.
- **Recipe websites**: in the background, Claude (`ai`) turns each recipe's ingredient lines into grams and
  picks the Meny product for each food (remembered per food, so each is looked up once). Search by
  `max_kcal`, `min_protein_g` and `sort`; `get_web_recipe` shows the nutrition per line. The first run over
  about 1,700 recipes takes a few hours and costs well under a dollar with Haiku.

The server needs its own MySQL user, allowed only from Docker's networks (`172.%`) and only the tables
it uses. Run once in the meny-scrape database (as root), with a password of your own:

```sql
CREATE USER 'kjokkenhjelp'@'172.%' IDENTIFIED BY 'a-long-random-password';
GRANT SELECT ON meny.products TO 'kjokkenhjelp'@'172.%';
GRANT SELECT, INSERT, UPDATE ON meny.user_product_overrides TO 'kjokkenhjelp'@'172.%';
GRANT SELECT (id, calorie_goal) ON meny.users TO 'kjokkenhjelp'@'172.%';
GRANT SELECT, INSERT, UPDATE ON meny.user_products TO 'kjokkenhjelp'@'172.%';
GRANT SELECT, INSERT, UPDATE, DELETE ON meny.recipes TO 'kjokkenhjelp'@'172.%';
GRANT SELECT, INSERT, UPDATE, DELETE ON meny.recipe_items TO 'kjokkenhjelp'@'172.%';
GRANT SELECT, INSERT, UPDATE, DELETE ON meny.diet_entries TO 'kjokkenhjelp'@'172.%';
```

Then set `MENY_MYSQL_DSN=kjokkenhjelp:<password>@tcp(host.docker.internal:3307)/meny` in `.env`.
The tests use a MySQL of their own: `MENY_TEST_DSN='root:test@tcp(127.0.0.1:33099)/' go test ./...`
(see `internal/meny/menytest`).

## How unit prices are computed

Each offer gets unit prices in every base it supports (kr/kg, kr/l, kr/stk, kr/vask, kr/100 m):

1. **Stated**: the price the store printed. Formats differ by chain, and all of these are parsed:
   `pr. kg 155,80` · `(174,75/kg)` · `147,50/KG` · `164,71 pr. kg` · `Enh.pris 87,38/97,08 pr. kg` ·
   `Pr kg fra 591,85` · `Fra 125,00/kg` · `19,93–74,75/kg` · `pr. hg 29,90` · `1,25/m` · `17.50 /STK`.
   Comparison prices (`Førpris 159,00 pr. kg`, `ORIGINAL 129,00 (10,75/L)`) are recognised and kept as the
   *regular* price, never mistaken for the offer.
2. **Computed**: price ÷ (size × pieces) from the API's structured quantity. Multipacks are fixed when
   the text says `10 x 0,33 l` but the API says one piece.
3. **Reconciled**:
   - agree within 3% → **verified**;
   - disagree → the printed price wins (it is the legally required one) and the offer is **flagged**,
     with the other value kept. Real causes are drained weight (sild, rødbeter, agurker), concentrate
     priced per finished litre (gløgg, snarkokt), and Coop member prices;
   - off by more than 5× → a leaflet typo (`Fra 125,00/l` for 13,33 kr/l soda): the computed value wins,
     still flagged;
   - sold by weight (`Hel. Pr kg / Skivet 249,00 pr kg`) → the range of both.

Tested against a full week of real leaflets (1,446 offers): 681 verified, 67 printed only,
698 computed only, 27 flagged mismatches, every one of them inspected.

## How deals are rated

For each product, every matching offer is an observation. Past observations (the cheapest per chain per week)
give the **lowest**, **typical** (median) and **regular** (from `førpris`) unit prices.

| Rating | When |
|---|---|
| **excellent** (*Buy*) | at or below your `target_price`, or within 3% of the lowest ever seen (or a new low) |
| **good** | at or below the typical sale price |
| **average** | up to 10% above the typical sale price |
| **poor** (*Wait*) | more than that: the advice says when and where it was cheaper |
| **unknown** (*New*) | fewer than 2 past sale weeks |
| **none** | not on offer now |

Comparisons use the cheapest variant's unit price (the lower end of "fra"/variant ranges).

## Matching products to offers

```yaml
- name: Kyllingfilet
  base: kg                      # compare in kr/kg
  include: [kyllingfilet, kyllingbryst]  # heading contains one of these
  exclude: [pålegg, "i skiver", "=lår"]  # none of these in heading or description
  max_unit_price: 300           # sliced chicken for bread is ~340 kr/kg
  target_price: 130             # always "Buy" at or below this
  stock_unit: g
  min_stock: 400
  target_stock: 2000            # "fill shopping list" stocks up to this on excellent deals
  location: fryser
  shelf_life_days: 180
```

- Terms are **substrings**, because Norwegian compounds words (`kyllingfilet` matches `kyllingfiletstrimler`).
- Prefix `=` for a **whole word** (`=egg` matches `EGG 12 STK`, not `påskeegg`).
- A term with several words needs all of them (`"evergood kaffe"`).
- `min_unit_price` / `max_unit_price` remove look-alikes that the price gives away.
- Use the `preview_match` MCP tool to see what a rule catches *and* what it rejects before saving.

[`examples/household.yaml`](examples/household.yaml) has 18 staples with rules tuned against real leaflets.

### Claude check (optional)

With an Anthropic API key, Claude Haiku looks at each offer the word rule matched, once per product and offer text, after every sync:

- **Is it really the product?** `KYLLINGFILETPÅLEGG` is cold cuts, not raw fillet. Rejected offers are left out of prices, history and ratings. The product's `notes` are passed along, so "bare storfe" or "ikke økologisk" steer it.
- **How much does the price buy?** When the leaflet did not confirm the unit price (source `computed` or none), Claude's reading of the package (`6-pk`, `4 x 1,5 l`, `3 for 2`) gives the unit price, marked `checked`. Prices the leaflet confirms (`verified`) are never replaced.

Only offers from the last three weeks are sent, and each text only once, so it is a few dozen small requests a week. Verdicts are stored in the `offer_checks` table. Without a key, or if a request fails, the word rules decide as before. `kjokkenhjelp check` runs it now and prints the verdicts.

## CLI

```
kjokkenhjelp serve          everything: sync loop, HA, web UI, MCP over HTTP
kjokkenhjelp mcp            MCP over stdio
kjokkenhjelp sync           fetch leaflets once
kjokkenhjelp import FILE    import products / recipes / preferences (upsert by name)
kjokkenhjelp reanalyze      recompute unit prices of stored offers (after parser updates)
kjokkenhjelp deals          print the verdict per product
kjokkenhjelp check          let Claude check this week's matched offers and print its verdicts
kjokkenhjelp recipes        read new and changed recipes from the recipe websites now
kjokkenhjelp health         container health check
```

## Development

```sh
go test ./...                     # unit, store, MCP end-to-end, HA to-do sync against a fake HA
EXPLORE=1 go test ./internal/unitprice -run Explore -v   # parser report over the real fixture week
EXPLORE=1 go test ./internal/seed -run Explore -v        # what each example product matches
```

`testdata/offers_2026w51.json` is a real week of leaflets (all Norwegian grocery chains, Oslo), used as a
regression fixture.

Layout: `internal/tjek` (API client) · `unitprice` (parser) · `match` · `store` (SQLite) · `ingest` ·
`deals` (ratings) · `pantry` (stock, recipes, shopping) · `ha` (MQTT, REST, to-do, notify) ·
`mcpserver` · `web` · `app` (wiring and loops).

To add a language: copy `internal/i18n/nb.go`, translate the values, and register it in `catalogs` and
`config.Validate`. `go test ./internal/i18n` fails on any text that has no translation.
