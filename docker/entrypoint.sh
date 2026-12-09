#!/bin/sh
# Settings come from the environment the first time and live in /config:
#   NORDVPN_TOKEN    NordVPN access token (required the first time)
#   NORDVPN_COUNTRY  two-letter country code, empty for the fastest server
#   CONTROL_PORT     port of the control service (default 9095)
# Later changes made in the settings panel are kept; a new NORDVPN_TOKEN
# replaces only the token.
set -e
mkdir -p /config/root
CFG=/config/config.json
token=$(printf '%s' "$NORDVPN_TOKEN" | tr -cd 'A-Za-z0-9_-')
if [ ! -f "$CFG" ]; then
    [ -n "$token" ] || { echo "Set NORDVPN_TOKEN to a NordVPN access token" >&2; exit 1; }
    country=$(printf '%s' "$NORDVPN_COUNTRY" | tr -cd 'A-Za-z' | tr 'a-z' 'A-Z' | cut -c1-2)
    port=$(printf '%s' "${CONTROL_PORT:-9095}" | tr -cd '0-9')
    { [ -n "$port" ] && [ "$port" -ge 1024 ] && [ "$port" -le 65535 ]; } 2>/dev/null || port=9095
    umask 077
    printf '{\n  "token": "%s",\n  "country": "%s",\n  "api_port": %s\n}\n' "$token" "$country" "$port" > "$CFG"
elif [ -n "$token" ] && ! grep -q "\"token\": \"$token\"" "$CFG"; then
    tmp=$(mktemp /config/.config.XXXXXX)
    sed "s/\"token\": \"[^\"]*\"/\"token\": \"$token\"/" "$CFG" > "$tmp" && mv "$tmp" "$CFG"
fi
[ -e /config/state ] || echo on > /config/state
exec /usr/local/bin/nordvpnd run
