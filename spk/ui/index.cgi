#!/bin/sh
# Passes the DSM settings window's requests to the root helper on this NAS.
# The helper checks the DSM sign-in itself (it runs DSM's authenticate.cgi
# with the session cookie and token forwarded here). The reply always has
# status 200 and wraps the helper's real status, because DSM's web server
# replaces error pages of CGI scripts with its own.
DIR=$(dirname "$0")
PORT=$(cat "$DIR/port" 2>/dev/null)
[ -n "$PORT" ] || PORT=9095

reply() { printf 'Status: 200 OK\r\nContent-Type: application/json\r\nCache-Control: no-store\r\n\r\n{"status":%s,"body":%s}' "$1" "$2"; exit 0; }

P=$(printf '%s' "$QUERY_STRING" | sed -n 's/^.*p=\([^&]*\).*$/\1/p' | sed 's/%2F/\//g; s/%2f/\//g')
case "$P" in
    vpn/[a-z]*) ;;
    *) reply 404 '{"error":"not found"}' ;;
esac
case "$P" in *..*|*[!a-z/]*) reply 404 '{"error":"not found"}' ;; esac

OUT=$(mktemp /tmp/nordvpn-cgi.XXXXXX) || reply 500 '{"error":"no temp file"}'
trap 'rm -f "$OUT"' EXIT
if [ "$REQUEST_METHOD" = "POST" ]; then
    CODE=$(head -c "${CONTENT_LENGTH:-0}" | curl -s -m 25 -o "$OUT" -w '%{http_code}' -X POST \
        -H 'Content-Type: application/json' --data-binary @- \
        -H "X-Dsm-Cookie: $HTTP_COOKIE" -H "X-Dsm-Token: $HTTP_X_SYNO_TOKEN" \
        -H "X-Dsm-Remote: $REMOTE_ADDR" -H "X-Dsm-Server: $SERVER_ADDR" \
        "http://127.0.0.1:$PORT/$P")
else
    CODE=$(curl -s -m 25 -o "$OUT" -w '%{http_code}' \
        -H "X-Dsm-Cookie: $HTTP_COOKIE" -H "X-Dsm-Token: $HTTP_X_SYNO_TOKEN" \
        -H "X-Dsm-Remote: $REMOTE_ADDR" -H "X-Dsm-Server: $SERVER_ADDR" \
        "http://127.0.0.1:$PORT/$P")
fi
if [ "$CODE" = "000" ] || [ ! -s "$OUT" ]; then
    reply 503 '{"error":"helper_down"}'
fi
reply "$CODE" "$(cat "$OUT")"
