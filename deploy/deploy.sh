#!/bin/sh
# deploy.sh - install the relay + its Cloudflare tunnel on the edge box, from this repo.
#
# = NOTHING PRIVATE IS IN THIS REPO ======================================================
#
# The domain names, the tunnel id, the box IP and the Cloudflare token are all given via the ENVIRONMENT
# and substituted into the templates here. The repo carries templates only.
#
# = THE SHAPE THIS PRODUCES ==============================================================
#
#   visitor  ──https──▶  box:443 (Caddy, free LE wildcard cert) ──▶ localhost:${RELAY_PORT} (the relay)
#   runner   ──wss://${RELAY_DOMAIN} (Cloudflare tunnel) ──▶ box cloudflared ──▶ localhost:${RELAY_PORT}
#
# = REQUIRED ENVIRONMENT =================================================================
#
#   GHACTRL_OPERATOR_KEY     the relay's shared secret (also the repo secret the operator key)
#   TUNNEL_TOKEN    the Cloudflare connector token (base64 of {a,t,s})
#   RELAY_DOMAIN    the runner-facing host, e.g. relay.example.com
#   VISITOR_DOMAIN  the visitor wildcard base, e.g. relay.example.com  (=> <name>.relay.example.com)
#   TUNNEL_ID       the Cloudflare tunnel uuid (from the connector token's `t`)
#   GHACTRL_SERVER_BIN       path to the relay binary   (default ./relay)
#   CFD_BIN         path to cloudflared        (default ./cloudflared)
#   RELAY_PORT      default 8080
#
# = WHAT IT DOES ========================================================================
#   1. install ghactrl-server + cloudflared to /usr/local/bin
#   2. /etc/ghactrl.env with GHACTRL_OPERATOR_KEY (0600); systemd unit enabled+started
#   3. /etc/cloudflared/{config.yml,creds.json} RENDERED from TUNNEL_ID/TUNNEL_TOKEN; its unit
#   4. render + append the visitor wildcard to the Caddyfile (once), validate, reload
set -eu

: "${GHACTRL_OPERATOR_KEY:?set GHACTRL_OPERATOR_KEY}"
: "${TUNNEL_TOKEN:?set TUNNEL_TOKEN}"
: "${RELAY_DOMAIN:?set RELAY_DOMAIN (runner-facing host)}"
: "${VISITOR_DOMAIN:?set VISITOR_DOMAIN (visitor wildcard base)}"
: "${TUNNEL_ID:?set TUNNEL_ID}"
GHACTRL_SERVER_BIN="${GHACTRL_SERVER_BIN:-./relay}"
CFD_BIN="${CFD_BIN:-./cloudflared}"
CADDYFILE="${CADDYFILE:-/etc/caddy/Caddyfile}"
RELAY_PORT="${RELAY_PORT:-8080}"

[ -x "$GHACTRL_SERVER_BIN" ] || { echo "no relay binary at $GHACTRL_SERVER_BIN (build: CGO_ENABLED=0 go build -o relay .)"; exit 1; }
[ -x "$CFD_BIN" ]   || { echo "no cloudflared at $CFD_BIN (download cloudflared-linux-amd64)"; exit 1; }

render() { # <template> <out> ; substitutes the four vars
  sed -e "s|\${TUNNEL_ID}|${TUNNEL_ID}|g" \
      -e "s|\${RELAY_DOMAIN}|${RELAY_DOMAIN}|g" \
      -e "s|\${VISITOR_DOMAIN}|${VISITOR_DOMAIN}|g" \
      -e "s|\${RELAY_PORT}|${RELAY_PORT}|g" \
      "$1" > "$2"
}

echo "=== 1. install binaries"
install -m 0755 "$GHACTRL_SERVER_BIN" /usr/local/bin/ghactrl-server
install -m 0755 "$CFD_BIN"   /usr/local/bin/cloudflared

echo "=== 2. relay env + service"
umask 077
printf 'GHACTRL_OPERATOR_KEY=%s\nGHACTRL_ADDR=%s\n' "$GHACTRL_OPERATOR_KEY" "wss://${RELAY_DOMAIN}/ws" > /etc/ghactrl.env
install -m 0644 deploy/ghactrl-server.service /etc/systemd/system/ghactrl-server.service
systemctl daemon-reload
systemctl enable --now ghactrl-server
systemctl restart ghactrl-server
sleep 2
curl -fsS "http://127.0.0.1:${RELAY_PORT}/healthz" >/dev/null && echo "  relay: ok"

echo "=== 3. cloudflared config + creds + service"
mkdir -p /etc/cloudflared
python3 - "$TUNNEL_TOKEN" > /etc/cloudflared/creds.json <<'PY'
import base64,json,sys
d=json.loads(base64.b64decode(sys.argv[1]))
print(json.dumps({"AccountTag":d["a"],"TunnelID":d["t"],"TunnelSecret":d["s"]}))
PY
chmod 600 /etc/cloudflared/creds.json
render deploy/cloudflared-config.yml.tmpl /etc/cloudflared/config.yml
install -m 0644 deploy/cloudflared-tunnel.service /etc/systemd/system/cloudflared-tunnel.service
systemctl daemon-reload
systemctl enable --now cloudflared-tunnel
systemctl restart cloudflared-tunnel
sleep 5
systemctl is-active cloudflared-tunnel

echo "=== 4. Caddy: the visitor wildcard (render + append once)"
if grep -qF "*.${VISITOR_DOMAIN}" "$CADDYFILE" 2>/dev/null; then
  echo "  already present"
else
  cp "$CADDYFILE" "${CADDYFILE}.bak.$(date +%Y%m%d-%H%M%S)"
  printf '\n' >> "$CADDYFILE"
  render deploy/Caddyfile.relay.tmpl /tmp/Caddyfile.relay.rendered
  cat /tmp/Caddyfile.relay.rendered >> "$CADDYFILE"
  echo "  appended"
fi
set -a; . /etc/caddy/env 2>/dev/null || true; set +a
/usr/local/bin/caddy validate --config "$CADDYFILE" --adapter caddyfile 2>&1 | tail -1
systemctl reload caddy

echo "=== 5. done"
echo "  runner control/proxy:  wss://${RELAY_DOMAIN}/ws"
echo "  visitor subdomains:    https://<name>.${VISITOR_DOMAIN}/   (DNS: grey A -> this box)"
echo "  health:                https://${RELAY_DOMAIN}/healthz"
