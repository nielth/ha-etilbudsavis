# Deploying next to Home Assistant

`compose.yaml` (repo root) runs **kjokkenhjelp** and **mosquitto** (the MQTT broker HA needs for the Kjøkkenhjelp
entities). It works with plain `docker compose up -d --build` and as a Komodo stack, like the other
stacks on the server. It expects:

- Home Assistant on the same server with `network_mode: host`;
- the external `public-caddy` network (only so a Caddy route can be added later; the UI is LAN-only now).

`deploy/kjokkenhjelp.yaml` is the Kjøkkenhjelp config (Stavanger, Norwegian, `todo.shopping_list`, both phones).
It has no secrets; those come from `.env`.

## 1. Environment

Copy `.env.example` to `.env` (or put the same variables in the Komodo stack's environment):

| Variable | Value |
|---|---|
| `KJOKKENHJELP_TOKEN` | `openssl rand -hex 24`; protects `/mcp` and `/api` |
| `KJOKKENHJELP_PUBLIC_URL` | `http://192.168.0.53:8090`, used for links in notifications |
| `KJOKKENHJELP_PORT` | `8090`, the web UI port on the LAN |
| `HA_TOKEN` | HA: profile > Security > Long-lived access tokens > Create token |
| `MQTT_PASSWORD` | any password; Kjøkkenhjelp uses it |
| `MQTT_HA_PASSWORD` | any password; you type it into HA's MQTT integration |
| `ANTHROPIC_API_KEY` | optional; Claude Haiku checks matched offers (see the main README) |

The MQTT users (`kjokkenhjelp`, `homeassistant`) are created from these each time the broker starts.

## 2. Start

```sh
docker compose up -d --build
docker compose logs -f kjokkenhjelp                 # first sync takes ~10 s
docker compose exec kjokkenhjelp kjokkenhjelp import /examples/household.yaml
```

## 3. Connect Home Assistant to the broker

Settings > Devices & services > Add integration > **MQTT**:
broker `127.0.0.1`, port `1883`, username `homeassistant`, password = `MQTT_HA_PASSWORD`.

An **Etilbudsavis** device and one device per product appear under the MQTT integration.

## 4. Claude (MCP)

```sh
claude mcp add --transport http kjokkenhjelp http://192.168.0.53:8090/mcp \
  --header "Authorization: Bearer <KJOKKENHJELP_TOKEN>"
```

## Updating

Pull the repo (Komodo: redeploy), then `docker compose up -d --build`. Data lives in the
`kjokkenhjelp-data` volume and survives rebuilds.
