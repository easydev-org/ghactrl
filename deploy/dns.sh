#!/bin/sh
# dns.sh - the two Cloudflare records the relay needs, and WHY each is proxied differently.
#
# NOTHING PRIVATE IS IN THIS REPO. The zone, the record names and the IP are all given via the
# ENVIRONMENT; this script just needs them.
#
#   ${RELAY_DOMAIN}    CNAME (ORANGE / proxied) -> <tunnel>.cfargotunnel.com
#       The runner's side. A GitHub runner is foreign and a China edge RSTs its TLS, so the runner must
#       reach Cloudflare and let the tunnel carry it in. Proxied is REQUIRED.
#
#   *.${VISITOR_DOMAIN} A (GREY / DNS-only) -> ${BOX_IP}
#       The visitor's side. Cloudflare's free Universal SSL does not cover two-label names, so a proxied
#       visitor wildcard gets a TLS handshake failure (measured). Grey means Caddy on the box terminates
#       TLS with a free Let's Encrypt wildcard (DNS-01) - exactly how a *.develop name is set up.
#
# usage:
#   CF_API_TOKEN=... ZONE_ID=... BOX_IP=... TUNNEL_ID=... \
#   RELAY_DOMAIN=relay.example.com VISITOR_DOMAIN=relay.example.com ./deploy/dns.sh
set -eu
: "${CF_API_TOKEN:?set CF_API_TOKEN (Zone:DNS edit)}"
: "${ZONE_ID:?set ZONE_ID}"
: "${BOX_IP:?set BOX_IP}"
: "${TUNNEL_ID:?set TUNNEL_ID}"
: "${RELAY_DOMAIN:?set RELAY_DOMAIN (runner-facing host, e.g. relay.example.com)}"
: "${VISITOR_DOMAIN:?set VISITOR_DOMAIN (visitor wildcard base, e.g. relay.example.com)}"
API="https://api.cloudflare.com/client/v4/zones/${ZONE_ID}/dns_records"

upsert() { # name type content proxied
  name="$1"; type="$2"; content="$3"; proxied="$4"
  id=$(curl -fsS "$API?name=${name}" -H "Authorization: Bearer ${CF_API_TOKEN}" \
        | python3 -c "import sys,json;r=json.load(sys.stdin).get('result') or [];print(r[0]['id'] if r else '')")
  body=$(printf '{"type":"%s","name":"%s","content":"%s","proxied":%s,"ttl":1}' "$type" "$name" "$content" "$proxied")
  if [ -n "$id" ]; then
    curl -fsS -X PUT "$API/$id" -H "Authorization: Bearer ${CF_API_TOKEN}" -H 'Content-Type: application/json' -d "$body" >/dev/null
    echo "  updated $name ($type, proxied=$proxied)"
  else
    curl -fsS -X POST "$API" -H "Authorization: Bearer ${CF_API_TOKEN}" -H 'Content-Type: application/json' -d "$body" >/dev/null
    echo "  created $name ($type, proxied=$proxied)"
  fi
}

echo "=== ${RELAY_DOMAIN} (runner side, orange -> tunnel)"
upsert "${RELAY_DOMAIN}" "CNAME" "${TUNNEL_ID}.cfargotunnel.com" true
echo "=== *.${VISITOR_DOMAIN} (visitor side, grey -> box, Caddy does TLS)"
upsert "*.${VISITOR_DOMAIN}" "A" "$BOX_IP" false
echo "done. Grey records take a minute to settle; then Caddy issues the LE cert on first request."
