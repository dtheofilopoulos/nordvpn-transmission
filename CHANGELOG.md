# Changelog

## 1.2.7
- Installs its own updates: the helper checks for new versions every few hours, verifies the download and installs it, since Package Center often doesn't notice them. Turn it off under Updates in the settings panel
- Upgrades no longer turn the VPN off and on, so Transmission isn't restarted during an update

## 1.2.6
- Transmission's port forwarding setting is left as you set it (it was switched off while the VPN was on); older versions' change is undone when the VPN is turned off
- A new country no longer marks the current server as unreachable; only Switch server does

## 1.2.5
- Fetches NordVPN's country list at start and daily, so the country picker in Transmissionic is filled straight away

## 1.2.4
- Settings: the account row shows one clear state (Signed in, Checking, Token rejected) and the token ending; changing the token or port opens a small editor instead of an always-empty box

## 1.2.3
- Fix: restarting a Transmission DSM package (the helper couldn't find Synology's package tool)
- Container image on GitHub Packages for Docker hosts

## 1.2.2
- New icon: a shield holding the Transmissionic logo

## 1.2.1
- Settings window: shows "helper not running" instead of HTTP 503 (DSM's web server was replacing the message)
- The helper checks the DSM sign-in itself; no shared key on disk

## 1.2.0
- Settings open in a DSM window (DSM serves the page and checks your DSM login) instead of a browser tab on a separate port
- Clear message in the settings window when the helper isn't running yet
- New icon

## 1.1.0
- Settings panel in the DSM main menu: switch the VPN on or off, pick a country, switch server, replace the access token, see the log
- Status and controls in the Transmissionic web interface
- Starts by itself through the Transmissionic updater task, and at every boot
- Updates through Package Center; the helper restarts itself on a new version

## 1.0.0
- First release: Transmission through NordVPN over NordLynx, with a kill switch
