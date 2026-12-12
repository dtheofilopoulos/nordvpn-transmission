# Changelog

## 1.2.0
The releases are renumbered: this is the first under the new numbers, with everything from before in it. It installs over an older version only after uninstalling that one (see below); from here on, updates come through Package Center as usual.

- With Transmissionist installed, notifications on phones and computers go out through it (it reports finished downloads itself); the devices signed up here move over to it by themselves
- Only Transmission uses NordVPN (NordLynx, with your access token); DSM and everything else keep your normal connection
- P2P servers in the country you choose or the fastest near you; a server that stops answering is replaced within a minute, also during a NordVPN outage
- Kill switch in two layers, through upgrades, a stopped helper and reboots; "Protected" only when Transmission's own connections are on the VPN
- Check for leaks, a health check for the web UI's VPN panel (VPN, start after a restart, Transmission and its saved login, backups, free space) and a log of each time the package was stopped
- Notifications on your devices, by email and on the DSM desktop
- RSS automation, search through Prowlarr, Jackett, Radarr and Sonarr, found on the NAS by themselves
- Jellyfin: finished downloads sorted by label, Transmission slowed or paused while something plays
- Cleanup rules, torrents the tracker deleted, stuck downloads, tracker rules, cross-seeding, leftover files, a low-disk guard and Put back
- Tools: create a torrent, back up and restore the settings, logs, server speed tests; Siri Shortcuts and a widget page
- Update now for the Transmissionic web UI; a web UI from the old release numbers is replaced by the current one by itself
- Settings panel in the DSM main menu; low disk and network use, so the disks can sleep

**Coming from 2.x:** first keep your settings. In Transmissionic, open Settings → On the NAS → Backups, turn on "Include keys and logins", tap the tick to save, open Backups again and choose Back up now; the new backup should say "with keys". Then uninstall NordVPN Transmission in Package Center (Transmission uses your normal connection until the new version runs, so pause torrents first if that matters) and install 1.2.0. In Backups, enter the same folder, tap the tick, open Backups again and choose Restore on that backup. The web UI is brought to 1.9.1 by the helper within a few minutes.
