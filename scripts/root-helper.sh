#!/bin/sh
# Keeps the root helper of NordVPN Transmission installed and running.
#
# DSM 7 doesn't let third-party packages run anything as root, and the VPN
# needs root to create its network interface. This script runs from a task
# that already runs as root (the Transmissionic updater, every hour), and:
#   - installs a systemd service so the helper starts at every boot,
#   - starts the helper if it isn't running,
#   - removes the service again once the package is uninstalled.
# The helper switches to a new version by itself after Package Center
# installs it.

PKG=/var/packages/NordVPNTransmission
BIN=$PKG/target/bin/nordvpnd
UNIT=/etc/systemd/system/nordvpnd.service

say() { echo "[nordvpn-helper] $*"; }

[ "$(id -u)" = 0 ] || { say "needs root"; exit 1; }

# Package Center replaces the package's files during an upgrade; only a
# package that has really gone (no INFO either) removes the boot service.
if [ ! -x "$BIN" ]; then
    if [ ! -f "$PKG/INFO" ] && [ -f "$UNIT" ]; then
        systemctl disable --now nordvpnd >/dev/null 2>&1
        rm -f "$UNIT"
        systemctl daemon-reload >/dev/null 2>&1
        say "package removed; boot service removed"
    fi
    exit 0
fi

# The helper runs as root: never start a copy that others could have changed.
for f in "$BIN" "$0"; do
    case "$(stat -c '%a' "$f" 2>/dev/null)" in
        *[2367]) say "$f is writable by other users; not starting it"; exit 1 ;;
    esac
done

running() {
    pid=$(cat /run/nordvpnd.pid 2>/dev/null)
    [ -n "$pid" ] && [ "$(cat /proc/"$pid"/comm 2>/dev/null)" = nordvpnd ]
}

if command -v systemctl >/dev/null 2>&1 && [ -d /etc/systemd/system ]; then
    cat > "$UNIT.new" <<UNITEOF
[Unit]
Description=NordVPN Transmission (root helper)
After=network-online.target
Wants=network-online.target
ConditionPathExists=$BIN

[Service]
ExecStart=$BIN run
Restart=always
RestartSec=10

[Install]
WantedBy=multi-user.target
UNITEOF
    if ! cmp -s "$UNIT.new" "$UNIT" 2>/dev/null; then
        mv "$UNIT.new" "$UNIT"
        systemctl daemon-reload
        systemctl enable nordvpnd >/dev/null 2>&1
        say "boot service installed"
    else
        rm -f "$UNIT.new"
    fi
    if ! systemctl is-active --quiet nordvpnd; then
        # A copy started by hand: stop it, so systemd owns the helper.
        if running; then
            kill "$pid" 2>/dev/null
            i=0; while running && [ $i -lt 20 ]; do sleep 0.5; i=$((i + 1)); done
        fi
        systemctl start nordvpnd && say "helper started"
    fi
else
    running || { "$BIN" start && say "helper started"; }
fi
exit 0
