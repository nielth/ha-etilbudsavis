# Deploying next to Home Assistant

`compose.yaml` (repo root) runs **ha-etilbudsavis** and **mosquitto** (the MQTT broker HA needs for the Etilbudsavis
entities). It works with plain `docker compose up -d --build` and as a Komodo stack, like the other
stacks on the server. It expects:

- Home Assistant on the same server with `network_mode: host`;
- the external `public-caddy` network (only so a Caddy route can be added later; the UI is LAN-only now).

`deploy/ha-etilbudsavis.yaml` is the Etilbudsavis config (Stavanger, Norwegian, `todo.shopping_list`, both phones).
It has no secrets; those come from `.env`.

## 1. Environment

Copy `.env.example` to `.env` (or put the same variables in the Komodo stack's environment):

| Variable | Value |
|---|---|
| `ETILBUDSAVIS_TOKEN` | `openssl rand -hex 24`; protects `/mcp` and `/api` |
| `ETILBUDSAVIS_PUBLIC_URL` | `http://192.168.0.53:8090`, used for links in notifications |
| `ETILBUDSAVIS_PORT` | `8090`, the web UI port on the LAN |
| `HA_TOKEN` | HA: profile > Security > Long-lived access tokens > Create token |
| `MQTT_PASSWORD` | any password; Etilbudsavis uses it |
| `MQTT_HA_PASSWORD` | any password; you type it into HA's MQTT integration |
| `ANTHROPIC_API_KEY` | optional; Claude Haiku checks matched offers (see the main README) |

The MQTT users (`ha-etilbudsavis`, `homeassistant`) are created from these each time the broker starts.

## 2. Start

```sh
docker compose up -d --build
docker compose logs -f ha-etilbudsavis                 # first sync takes ~10 s
docker compose exec ha-etilbudsavis ha-etilbudsavis import /examples/household.yaml
```

## 3. Connect Home Assistant to the broker

Settings > Devices & services > Add integration > **MQTT**:
broker `127.0.0.1`, port `1883`, username `homeassistant`, password = `MQTT_HA_PASSWORD`.

An **Etilbudsavis** device and one device per product appear under the MQTT integration.

## 4. Claude (MCP)

```sh
claude mcp add --transport http ha-etilbudsavis http://192.168.0.53:8090/mcp \
  --header "Authorization: Bearer <ETILBUDSAVIS_TOKEN>"
```

## Updating

Pull the repo (Komodo: redeploy), then `docker compose up -d --build`. Data lives in the
`ha-etilbudsavis-data` volume and survives rebuilds.
