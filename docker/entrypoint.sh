#!/bin/sh
# Settings come from the environment the first time and live in /config:
#   NORDVPN_TOKEN    NordVPN access token (required the first time)
#   NORDVPN_COUNTRY  two-letter country code, empty for the fastest server
#   CONTROL_PORT     port of the control service (default 9095)
set -e
mkdir -p /config/state
CFG=/config/config.json
if [ -n "$NORDVPN_TOKEN" ] || [ ! -f "$CFG" ]; then
    [ -n "$NORDVPN_TOKEN" ] || { echo "Set NORDVPN_TOKEN to a NordVPN access token" >&2; exit 1; }
    country=$(printf '%s' "$NORDVPN_COUNTRY" | tr -cd 'A-Za-z' | tr 'a-z' 'A-Z' | cut -c1-2)
    port=$(printf '%s' "${CONTROL_PORT:-9095}" | tr -cd '0-9')
    umask 077
    printf '{\n  "token": "%s",\n  "country": "%s",\n  "api_port": %s\n}\n' "$NORDVPN_TOKEN" "$country" "${port:-9095}" > "$CFG"
fi
[ -f /config/state ] || echo on > /config/state
exec /usr/local/bin/nordvpnd run
