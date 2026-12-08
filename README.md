<p align="center"><img src="site/icon.png" width="128" alt=""></p>

<h1 align="center">NordVPN for Transmission</h1>

<p align="center">A Synology DSM 7 package that sends Transmission's traffic, and only Transmission's, through NordVPN.</p>

<p align="center">
  <img src="docs/settings.png" width="100%" alt="The settings window in dark and light mode">
</p>

* **Only torrents use the VPN.** DSM, remote access, backups and everything else keep your normal connection.
* **NordLynx (WireGuard)** with your NordVPN access token. No NordVPN app, and your password is never stored.
* **P2P servers only**, in the country you choose or the fastest near you. A server that stops answering is replaced automatically.
* **Kill switch.** Whenever the VPN is down, Transmission's traffic is blocked instead of leaking out of your normal connection.
* **Settings panel** in the DSM main menu, and status and controls in [Transmissionic](https://github.com/dtheofilopoulos/Transmissionic).
* **Updates itself.** The helper checks for new versions every few hours and installs them, without dropping the VPN. You can turn this off in the settings panel; Package Center also lists updates when it notices them.

Made for the DS720+ and other Intel/AMD (x86_64) models on DSM 7.

# Install

1. In **Package Center → Settings → Package Sources**, choose **Add**:
   * Name: `NordVPN for Transmission`
   * Location: `https://dtheofilopoulos.github.io/nordvpn-transmission/index.json`
2. Open **Community**, select **NordVPN for Transmission** and install it. DSM warns that it isn't from Synology; that's expected for every third-party package.
3. In the wizard, paste a NordVPN **access token** (my.nordaccount.com → NordVPN → Manual setup → Access token), and optionally a country such as `GR` or `NL`.

That's all if you use the [Transmissionic updater](https://github.com/dtheofilopoulos/Transmissionic#install-on-synology) task: within the hour it starts the VPN helper, and from then on the helper starts at every boot. To start it right away, select the updater task in Task Scheduler and click **Run**.

Settings and status: **Main menu → NordVPN for Transmission** opens in a DSM window; DSM administrators only.

## Why a helper?

DSM 7 doesn't let third-party packages run as root, and creating the VPN's network interface needs root. The package itself only records whether the VPN is on; a small helper running as root does the rest. The Transmissionic updater task, which already runs as root, installs it as a boot service, so there's nothing to set up by hand.

Without the Transmissionic updater, add one Task Scheduler task yourself: **Control Panel → Task Scheduler → Create → Triggered Task → User-defined script**, user **root**, event **Boot-up**, command:

```sh
sh /var/packages/NordVPNTransmission/target/bin/root-helper.sh
```

Then select it and click **Run** once.

## Docker

The helper is also published as a container image on GitHub Packages, for Linux hosts that run Transmission directly or in Docker (on the **host** network):

```sh
docker run -d --name nordvpn-transmission --restart unless-stopped \
  --network host --pid host --cap-add NET_ADMIN --device /dev/net/tun \
  -v /path/to/nordvpn:/config \
  -e NORDVPN_TOKEN=<access token> -e NORDVPN_COUNTRY=NL \
  ghcr.io/dtheofilopoulos/nordvpn-transmission
```

`--pid host` lets it find Transmission and bind it to the tunnel. Settings are kept in `/config`; the control port (9095) serves the same settings page as on Synology. From a container the helper can't restart Transmission's own service, so restart Transmission once after the VPN first connects.

# Using it

* **Turn it on or off** in Package Center (Run / Stop), in the settings panel, or from Transmissionic's status bar.
* **The port test in Transmission reports a closed port** while the VPN is on. NordVPN doesn't offer port forwarding; downloads still work.
* **Transmission in Docker** must use the container's **host** network, otherwise it can't use the tunnel. The panel says so if that's the case.

# How it works

* A userspace WireGuard interface, `nordlynx`, holds the address `10.5.0.2`.
* A routing rule sends everything from `10.5.0.2` through the tunnel, with a blackhole route behind it: that's the kill switch.
* Transmission is bound to `10.5.0.2` (`bind-address-ipv4`), so its peers, trackers, DHT and µTP all use the tunnel. Its IPv6 is bound to `::1`, so nothing leaks over IPv6. Its original settings are saved and put back when the VPN is turned off or the package is removed.
* The DSM settings window is served by DSM; its `index.cgi` passes requests to the helper on `127.0.0.1`, which asks DSM whether the session belongs to an administrator.
* Transmissionic's controls talk to the helper on the control port (9095 by default, chosen at install). A request there is accepted only if Transmission accepts the same login.
* Status for the web interface is also written to `vpn.json` in Transmission's web folder.

Log: `/var/log/nordvpnd.log`. Status from SSH: `sudo /var/packages/NordVPNTransmission/target/bin/nordvpnd status`.

# Build

Go 1.24 or later. `./build.sh` writes `out/NordVPNTransmission-<version>.spk`. Pushing to `main` builds a release and updates the Package Center source through GitHub Actions.

# Licence

MIT. Includes [wireguard-go](https://git.zx2c4.com/wireguard-go) and the Go x/ libraries (see THIRD_PARTY_NOTICES). NordVPN and NordLynx are trademarks of Nord Security; this package isn't made or endorsed by Nord Security.
