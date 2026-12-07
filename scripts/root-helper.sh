#!/bin/sh
# Keeps the root helper of NordVPN for Transmission installed and running.
#
# DSM 7 doesn't let third-party packages run anything as root, and the VPN
# needs root to create its network interface. This script runs from a task
# that already runs as root (the Transmissionic updater, every hour), and:
#   - installs a systemd service so the helper starts at every boot,
#   - starts the helper if it isn't running,
#   - removes the service again once the package is uninstalled.
# The helper restarts itself when Package Center installs a new version.

PKG=/var/packages/NordVPNTransmission
BIN=$PKG/target/bin/nordvpnd
UNIT=/etc/systemd/system/nordvpnd.service

say() { echo "[nordvpn-helper] $*"; }

[ "$(id -u)" = 0 ] || { say "needs root"; exit 1; }

if [ ! -x "$BIN" ]; then
    if [ -f "$UNIT" ]; then
        systemctl disable --now nordvpnd >/dev/null 2>&1
        rm -f "$UNIT"
        systemctl daemon-reload >/dev/null 2>&1
        say "package removed; boot service removed"
    fi
    exit 0
fi

if command -v systemctl >/dev/null 2>&1 && [ -d /etc/systemd/system ]; then
    cat > "$UNIT.new" <<UNITEOF
[Unit]
Description=NordVPN for Transmission (root helper)
After=network-online.target
Wants=network-online.target
ConditionPathExists=$BIN

[Service]
ExecStart=$BIN run
Restart=on-failure
RestartSec=15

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
        # Stop a copy started by hand, so systemd owns the helper.
        pkill -f "$BIN run" 2>/dev/null && sleep 2
        systemctl start nordvpnd && say "helper started"
    fi
else
    pgrep -f "$BIN run" >/dev/null 2>&1 || { "$BIN" start && say "helper started"; }
fi
exit 0
