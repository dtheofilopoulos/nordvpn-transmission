<p align="center"><img src="site/icon.png" width="128" alt=""></p>

<h1 align="center">NordVPN Transmission</h1>

<p align="center">A Synology DSM 7 package that sends Transmission's traffic, and only Transmission's, through NordVPN.</p>

<p align="center">
  <img src="docs/settings.png" width="100%" alt="The settings window in dark and light mode">
</p>

* **Only torrents use the VPN.** DSM, remote access, backups and everything else keep your normal connection.
* **NordLynx (WireGuard)** with your NordVPN access token. No NordVPN app, and your password is never stored.
* **P2P servers only**, in the country you choose or the fastest near you. A server that stops answering is noticed within a minute and replaced.
* **Kill switch, two layers deep.** Whenever the VPN is down, through upgrades and a stopped helper, Transmission's traffic is blocked instead of leaking out of your normal connection. After a reboot, until the helper is back, Transmission is still bound to the VPN's address, which doesn't exist yet, so it can't reach the internet at all.
* **DNS too, where the NAS allows it.** Everything Transmission's user sends goes through the VPN, name lookups included, while your home network stays reachable. Some DSM kernels (the DS720+ on DSM 7.2, for one) can't route by user; there Transmission's own connections still use the VPN, and name lookups use the NAS's DNS.
* **See what it's doing:** the server and its flag, how long you've been connected, how much has gone through the VPN, and the last 7 days at a glance.
* **Low-disk guard and Put back.** Downloads pause before the volume fills up and start again by themselves; what cleanup removed in the last two weeks can be put back with one tap.
* **Health check.** An icon beside Protected in the web UI's VPN panel: a tick when everything is fine, otherwise the one thing to fix and where.
* **Check for leaks.** One tap looks, from the NAS, at where Transmission's traffic really goes: the address others see compared with your own, every connection Transmission has open, the kill switch and name lookups, each with a plain verdict.
* **Notifications** when the VPN drops or comes back, when a download finishes and when RSS adds something: on your phone or computer straight from the NAS (turned on in Transmissionic, Settings → This device; with [Transmissionist](https://github.com/dtheofilopoulos/Transmissionist) installed, it sends them and reports finished downloads itself), by email (which can go to your phone through Pushover), and on the DSM desktop in short fixed sentences.
* **RSS automation.** Feeds are checked on the NAS and matching new items are added to Transmission, set up from Transmissionic with a live preview.
* **One-click web UI updates.** Transmissionic's Update now installs a new version on the NAS for you, and when a Transmission update brings back its default web UI, Transmissionic is put back within a minute. A Transmissionic from release numbers that no longer exist is replaced by the current release by itself.
* **Package stops log.** Each time the package is stopped outside a shutdown, what the NAS was doing is noted (Logs → Package stops in Transmissionic), to find out how a DSM update stops it.
* **Made for Jellyfin.** Finished downloads move to a folder by label and Jellyfin rescans; while it plays something, Transmission slows down or pauses.
* **Cleanup rules, search, usage.** Remove torrents after a ratio or days seeding (or once they're out of your library); search Prowlarr or Jackett for torrents, or Radarr and Sonarr for movies and shows (added and searched for with a tap); see daily and monthly totals.
* **Set up by itself.** Prowlarr, Jackett, Radarr, Sonarr and Jellyfin on the NAS are found automatically, API keys included.
* **Housekeeping.** Torrents the tracker deleted are removed once they have been gone for a full day (and never in bulk while a tracker is having trouble), stuck downloads are swapped for another release through Radarr or Sonarr, trackers get their own labels and limits, leftover files are found, and identical releases on your other indexers are cross-seeded.
* **Tools.** Create a torrent from a folder on the NAS, back up and restore the settings to a NAS folder, read the logs, and measure NordVPN's servers to pick one.
* **Siri and widgets.** Ask Siri for the status, pause or resume everything, flip the VPN; a widget page shows speeds and downloads.
* **Protected means protected.** The status only says so when Transmission's own sockets are on the VPN, checked socket by socket, not just when the tunnel is up.
* **Settings panel** in the DSM main menu, and status and controls in [Transmissionic](https://github.com/dtheofilopoulos/Transmissionic), also through the sign-in page of [Transmissionist](https://github.com/dtheofilopoulos/Transmissionist).
* **Updates through Package Center**, without losing the VPN setting.

Made for the DS720+ and other Intel/AMD (x86_64) models on DSM 7.

# Install

1. In **Package Center → Settings → Package Sources**, choose **Add**:
   * Name: `NordVPN Transmission`
   * Location: `https://dtheofilopoulos.github.io/nordvpn-transmission/index.json`
2. Open **Community**, select **NordVPN Transmission** and install it. DSM warns that it isn't from Synology; that's expected for every third-party package.
3. In the wizard, paste a NordVPN **access token** (my.nordaccount.com → NordVPN → Manual setup → Access token), and optionally a country such as `GR` or `NL`.

That's all if you use the [Transmissionic updater](https://github.com/dtheofilopoulos/Transmissionic#install-on-synology) task: within the hour it starts the VPN helper and installs it as a boot service, so from then on it starts at every boot by itself. The hourly task also puts the service back if a DSM update removes it. To start it right away, select the updater task in Task Scheduler and click **Run**.

Settings and status: **Main menu → NordVPN Transmission** opens in a DSM window; DSM administrators only.

## Why a helper?

DSM 7 doesn't let third-party packages run as root, and creating the VPN's network interface needs root. The package itself only records whether the VPN is on; a small helper running as root does the rest. The Transmissionic updater task, which already runs as root, installs it as a boot service, so there's nothing to set up by hand.

Without the Transmissionic updater, add one Task Scheduler task yourself: **Control Panel → Task Scheduler → Create → Triggered Task → User-defined script**, user **root**, event **Boot-up**, command:

```sh
sh /var/packages/NordVPNTransmission/target/bin/root-helper.sh
```

Then select it and click **Run** once. With the Transmissionic updater task in place, this task isn't needed.

## Docker

The helper is also published as a container image on GitHub Packages, for Linux hosts that run Transmission directly or in Docker (on the **host** network):

```sh
docker run -d --name nordvpn-transmission --restart unless-stopped \
  --network host --pid host --cap-add NET_ADMIN --cap-add SYS_PTRACE --device /dev/net/tun \
  -v /path/to/nordvpn:/config \
  -e NORDVPN_TOKEN=<access token> -e NORDVPN_COUNTRY=NL \
  ghcr.io/dtheofilopoulos/nordvpn-transmission
```

`--pid host` lets it find Transmission and bind it to the tunnel, and `SYS_PTRACE` lets it look at Transmission's settings and sockets. Settings are kept in `/config`; the control port (9095) serves the same settings page as on Synology. A Transmission container, or Transmission running as a systemd service, is restarted onto the VPN automatically; a Transmission started by hand needs one restart after the VPN first connects.

# Using it

* **Turn it on or off** in Package Center (Run / Stop), in the settings panel, or from Transmissionic's status bar. Shutting down or restarting the NAS, and package updates, don't change it.
* **The port test in Transmission reports a closed port** while the VPN is on. NordVPN doesn't offer port forwarding; downloads still work.
* **Transmission in Docker** must use the container's **host** network, otherwise it can't use the tunnel. The panel says so if that's the case.

## Notifications by email (Pushover)

**Main menu → NordVPN Transmission → Notifications → By email → Set up.** Send to your Pushover email address (in the Pushover app or on pushover.net: *your-user-key@pomail.net*, or an alias you made), and enter a mail server that can send for you. For Gmail that's `smtp.gmail.com`, port `587`, your Gmail address as username and an [app password](https://myaccount.google.com/apppasswords). **Send a test** checks it straight away. Pushover shows the email's subject as the notification's title.

## RSS

In Transmissionic: **Settings → On the NAS → RSS feeds** (or the command bar). Add a feed's address, words the title must contain (all of them) and words it must not contain (any of them), or a regular expression between slashes such as `/S\d+E\d+/`. The preview shows what would be downloaded. If Transmission asks for a username and password, enter them once in the same screen; they're checked with Transmission and kept on the NAS, readable by root only.

# How it works

* A userspace WireGuard interface, `nordlynx`, holds the address `10.5.0.2`.
* A routing rule sends everything from `10.5.0.2` through the tunnel, with a blackhole route behind it: that's the kill switch. A firewall rule backs it up, dropping anything from `10.5.0.2` that tries to leave by another interface (should another VPN or routing rule ever take precedence). Both stay in place when the helper stops. They don't survive a reboot; the helper puts them back when it starts, and until then Transmission's bind to an address that isn't there yet keeps it offline.
* Transmission is bound to `10.5.0.2` (`bind-address-ipv4`), so its peers, trackers, DHT and µTP all use the tunnel. Its IPv6 is bound to `::1`, so nothing leaks over IPv6. Its original settings are saved and put back when the VPN is turned off or the package is removed.
* The DSM settings window is served by DSM; its `index.cgi` checks your DSM sign-in and passes requests to the helper on `127.0.0.1`, which lets DSM administrators in.
* Transmissionic's controls talk to the helper on the control port (9095 by default, chosen at install), or through a sign-in page that forwards `/vpn/`, such as [Transmissionist](https://github.com/dtheofilopoulos/Transmissionist). A request is accepted with Transmission's own login (and its address whitelist), or with a control key that the helper puts in `vpn.json`, a file Transmission only serves to someone signed in to it. Requests from other websites are refused.
* Status for the web interface is also written to `vpn.json` in Transmission's web folder.
* Traffic from Transmission's user that isn't bound to `10.5.0.2` (DNS lookups, tracker names, a .torrent download) is marked by owner and routed into the tunnel too; DNS goes to NordVPN's resolver, and private addresses stay on your network. This needs the kernel's owner match; where DSM has none, or Transmission runs as root, it's skipped and the panel says why.
* RSS feeds are kept in the package's own folder; the seen list and Transmission's login for RSS under the helper's root-only folder. Feeds are checked by the helper itself. A backup made without keys and logins still holds the feeds' addresses, which on private trackers carry your passkey: keep those backups to yourself.
* Removing the package also removes the NordLynx key and the saved logins and keys (Transmission's login, the mail password, the Jellyfin, search, Radarr and Sonarr keys, the notification keys).
* When NordVPN's own service can't be reached, the helper reconnects with the last server list it was given, so an outage there doesn't keep Transmission offline.
* Transmission serves the first web folder it finds (its home folder's `~/.local/share/transmission/public_html` before the package's own). Once Transmissionic is in use, a default web UI that comes back in front of it, after a Transmission update for example, is archived as `public_html.stock-<date>` (or Transmissionic reinstalled) and Transmission restarted; a `.keep-original` next to that folder stops this.
* **Update now** in Transmissionic asks the helper to download the latest release from GitHub, unpack it next to Transmission's web folder and swap the folders, keeping `default.json` and `vpn.json`.

Log: `/var/log/nordvpnd.log`. Status from SSH: `sudo /var/packages/NordVPNTransmission/target/bin/nordvpnd status`.

# Build

Go 1.24 or later. `./build.sh` writes `out/NordVPN_Transmission_<version>.spk`. Pushing to `main` builds a release and updates the Package Center source through GitHub Actions.

# Support

If it's useful to you, donations in Bitcoin are welcome:

`bc1qykrusqhkp6dhryfcvj2xvygavrala2yufl9a2n`

# Licence

MIT. Includes [wireguard-go](https://git.zx2c4.com/wireguard-go) and the Go x/ libraries (see THIRD_PARTY_NOTICES). NordVPN and NordLynx are trademarks of Nord Security; this package isn't made or endorsed by Nord Security.
