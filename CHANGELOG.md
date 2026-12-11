# Changelog

## 2.6.0
- A health check for the web UI's VPN panel: the VPN, whether the helper starts after a restart of the NAS, Transmission and the login saved for automation, backups on schedule, and free space on the download volume (below the low-disk guard's limit, or under 1 GB when the guard is off), each with what to do when it isn't right
- Each time the package is stopped outside a shutdown, what the NAS was doing is noted, with the names of the programs running but never their arguments (Logs → Package stops in the web UI), to find out for certain how a DSM update stops the package so the VPN can stay on through it

## 2.5.1
- Talks to Transmission with one request per call instead of two, and reads large torrent lists as they arrive instead of holding them twice in memory
- Writes to the NAS's disks far less often (status and history every 30 to 60 minutes, feed checks that add nothing at most hourly), so the disks can sleep
- After an internet outage, reconnects within a minute
- The 10-minute housekeeping reads the torrent list once instead of up to six times; waiting cross-seeds are checked by themselves, not with the whole list
- A slow Transmission no longer holds up the settings page or the VPN loop
- Large answers to the web UI and the settings window are compressed
- Fixed: "Download finished" was announced again for every finished torrent after Transmission restarted

## 2.5.0
- Check for leaks: looks at the address others see compared with your own, every connection Transmission has open, the kill switch and name lookups, and gives each a plain verdict
- Reconnects during a NordVPN outage: when NordVPN's service can't be reached, the last server list it gave is used
- Torrents the tracker no longer has are removed only after a full day of being gone, and never in bulk: when many turn up at once (a tracker in trouble), removal waits and you are told
- Cross-seeds are added paused and checked first; they start only when every piece is already here, so nothing is written into shared files
- The streaming guard always undoes what it did: also after the helper restarts, after Transmission restarts, and when Jellyfin stops answering mid-film
- A feed that is switched off is never checked, also not by "check now" or when the feed list is saved
- Leftover files: a scan older than 15 minutes has to be repeated before deleting, and anything a torrent has started using since is kept
- Low-disk guard: below the free space you choose, downloads are paused (seeding goes on) and start again by themselves when there is room
- Put back: what cleanup removes is kept for two weeks (the torrent, where it was, its labels) and can be put back from the web UI
- Large libraries: between full checks every 10 minutes, sorting only looks at what Transmission reports as recently active, and torrent lists are read in one pass
- Saved API keys can be recognised by their last four characters
- "VPN lost" is also sent when the access token is refused or the tunnel can't be brought up
- A refused or unreachable NordVPN account is asked again less and less often (up to every 5 minutes), not every 5 seconds
- Fixed: finding services on the NAS failed when one of them ran in Docker
- Fixed: a damaged .torrent file from an indexer could stop the helper; background jobs now restart on their own after any fault
- Fixed: restoring a backup could move the control port away from the one in use; a refused mail password no longer leaves settings half saved
- Files the helper writes into folders other users can write to can no longer be redirected by a planted link
- Removing the package also removes the saved logins and keys
- Clearer messages throughout ("Pick a server from the list", what to do when NordVPN, Prowlarr, Radarr or a feed reports an error; the settings window says when something took too long)

## 2.4.1
- The web UI can ask which services run on the NAS without setting them up, so it only shows Jellyfin, Prowlarr, Jackett, Radarr or Sonarr when they are there or set up
- Messages point to Settings → Sorting & cleanup, where those settings now are in Transmissionic

## 2.4.0
- Find automatically: Prowlarr, Jackett, Radarr, Sonarr and Jellyfin running on the NAS (as packages, in Docker or as plain programs) are found, with their address and, for all but Jellyfin, their API key read from their own settings, and checked
- Leftover files: what sits in Transmission's download folders without belonging to any torrent, with sizes; deleted items go to the shared folder's Recycle Bin when it has one
- Removed by the tracker: torrents every tracker reports as deleted or unregistered are removed, optionally with their files (never when another torrent seeds the same files), with a preview
- Cleanup rules can wait until the files are out of the library: no Radarr, Sonarr or Jellyfin hard link left
- Stuck downloads: no progress for a chosen number of hours, and Radarr's or Sonarr's download is swapped for another release (this one blocklisted); others are reported
- Tracker rules: new torrents from a tracker get a label and their own ratio, idle and upload limits
- Cross-seed: finished torrents are looked up on your indexers, and an identical release (same files, same sizes) is added and seeded from the files already here, labelled cross-seed; automatically or from a torrent's menu
- Create a torrent from a file or folder on the NAS, saved next to it, and start seeding it
- Backups of the VPN, RSS and automation settings (with a copy of Transmission's settings) to a NAS folder, by hand or every day, week or month, keeping the newest few; keys and logins only when asked, and then readable by root only; restore from the list
- Logs of the helper and of Transmission, in the web UI
- Server latency: measure NordVPN's recommended servers and choose one; Automatic goes back to the best at each connection
- AdGuard DNS for Transmission's lookups, which also blocks ads, trackers and malware (where the NAS can route by user)
- Clearer errors when Jellyfin, Prowlarr, Jackett, Radarr or Sonarr can't be reached (a QuickConnect address, a wrong port, a typo)

## 2.3.2
- Texts brought up to date: the search setup message points to Sorting & cleanup, and the DSM desktop notifications setting says they are short fixed sentences, with the details by email and on your devices
- README: notifications on your devices, Radarr and Sonarr, Transmissionic put back after a Transmission update, routing by user where the kernel allows it, and the boot service

## 2.3.1
- Routing by user on NAS models whose kernel has no owner match (DS720+ on DSM 7.2, among others): the helper sees that once and stops trying, with no more firewall errors in the log. The panel says plainly that DNS lookups use the NAS's own DNS there; Transmission's connections still go through the VPN by its bind address, with the kill switch

## 2.3.0
- Radarr and Sonarr: search movies and TV shows from Transmissionic's Search page. Tap one to add it to Radarr or Sonarr with your chosen quality profile and root folder; it searches right away and sends the download to Transmission. Something already in your library is searched for again instead of being added twice
- Set up under Sorting & cleanup → Radarr & Sonarr (address, API key, Test, then quality profile and root folder). The API keys are kept where only root can read them

## 2.2.4
- Updating from Package Center works again: 2.2.2 and 2.2.3 asked DSM for its notification-string resource, which DSM keeps for Synology's own packages, and Package Center refused the update
- DSM desktop notifications use the package's own translated sentences (one per kind of event: VPN lost or back, download finished, added from RSS, moved, cleanup, web UI restored). Email and device notifications still carry the details, such as the torrent's name

## 2.2.3
- Routing by user: the helper loads DSM's firewall modules it needs (the owner match among them) before setting up the rules; DSM ships them but doesn't always load them. If they still can't be used, Transmission stays on the VPN by its bind address as before, and the log says so once instead of every 10 minutes
- Package Center updates: no more false "answers DSM's POST with HTTP 405" warning. GitHub Pages refuses POST, but Package Center gets updates from this source with a GET

## 2.2.2
- DSM desktop notifications work again on DSM 7, which refuses plain text: the package now brings its own notification texts (a DSM notification string with the title and message filled in, plus fixed-wording translations as a fallback). "Send a test" says if DSM is still on the fixed wording, which a restart of the package in Package Center fixes
- The default Transmission web UI no longer hides Transmissionic: Transmission serves the first web folder it finds, and a copy of its default interface in its home folder (~/.local/share/transmission/public_html) or /usr/local/share comes before the package folder. The helper now searches in Transmission's own order, archives such a copy (renamed to public_html.stock-<date>), restarts Transmission and tells you. A folder with a .keep-original next to it is left alone

## 2.2.1
- Transmissionic survives Transmission updates: a Transmission package update replaces its web folder, and the helper now puts Transmissionic back within about a minute (and tells you). It does so when Transmissionic is in use here (seen before, or a Transmissionic updater task in Task Scheduler), never when you restored Transmission's own web UI on purpose
- After such an update, the backup of Transmission's own web UI is the new version's, not the old one's

## 2.2.0
- Notifications on your phone from the web UI itself: turn them on in Transmissionic's Settings → This device (on iPhone, in the web UI added to the Home Screen and opened over HTTPS). VPN lost and back, finished downloads, RSS and cleanup, as set here
- Messages are encrypted for each device and signed with this NAS's own key (standard Web Push); a device that unsubscribes is forgotten automatically
- A newer VPN message replaces the older one on the Lock Screen ("back" replaces "lost")

## 2.1.0
- Sorting for Jellyfin: a finished download with a label moves to that label's folder (Transmission keeps seeding it from there), then Jellyfin rescans its libraries
- While Jellyfin is playing, Transmission switches to its slow speeds or pauses, and goes back 90 seconds after playback stops
- Cleanup rules: finished torrents are removed after a ratio or a number of days seeding, per label, optionally with their files; a preview shows what a rule would remove
- Search Prowlarr or Jackett from Transmissionic and add results with a tap
- Usage history: what Transmission downloaded and uploaded per day and per month
- Siri Shortcuts: status (read out by Siri), pause and resume all, slow speeds, VPN on and off, and adding a torrent from the share sheet
- A widget page with speeds, the VPN and active downloads, for widget apps
- Jellyfin and search API keys are kept where only root can read them; Shortcuts and the widget use their own key, which can be replaced at any time

## 2.0.3
- Lets the NAS's disks sleep: status files are written when something changes and otherwise every 10 minutes (was every minute), the 7-day history every 15 minutes, and RSS files only when a feed has something new
- Much less work in the background: the tunnel's routing and firewall are checked in full once a minute (or straight away when something looks wrong), with quick in-process checks in between; Transmission's process is remembered instead of looked for among all processes every 5 seconds. About 70 commands a minute became about 15
- A dead server is noticed sooner (about 40 seconds)
- Finished downloads: only resume files that changed are read again
- Fix: memory crept up over time (a cache of DSM sign-ins and others kept every old entry)

## 2.0.2
- Fix: DNS and other traffic from Transmission's user still weren't sent through the VPN on DSM: its iptables can't match marks either. The rules now use only what DSM's firewall has (owner match, MARK, DNAT, SNAT), with the leak protection checked after routing by owner
- Same logo as Transmissionic everywhere: Package Center, the main menu, the settings window and the website

## 2.0.1
- Fix: DNS and other traffic from Transmission's user weren't sent through the VPN on DSM: its iptables has no CONNMARK. The rules no longer need it
- If DSM's firewall can't do it after all, the panel says which feature is missing in a short line (details in the log), and it's retried every 10 minutes instead of every few seconds
- Settings panel: a long status no longer squeezes its row's title into one word per line, and short values no longer break mid-word on phones

## 2.0.0
- RSS automation: the NAS reads your feeds and adds new items that match to Transmission, with or without a browser open. Each feed has words (or a regular expression) to look for and to skip, its own download folder and how often to check; what a feed lists when you add it counts as already seen. Set up in Transmissionic, with a live preview of what would download
- Notifications when the VPN is lost (after a minute and a half) and when it's back, when a download finishes and when RSS adds something: on the DSM desktop, and by email. For your phone, use your Pushover email address; Pushover shows the subject as the title. The mail password is kept where only root can read it
- Transmissionic updates from the web page: when an update is available, Update now installs it on the NAS and reloads the page. No SSH or scheduled task needed for that
- Everything Transmission's user sends goes through the VPN, DNS lookups included (to NordVPN's DNS); your home network stays reachable. Shown in the panel as "DNS and other traffic"
- The fastest server is picked by measured response time and load, not load alone
- Last 7 days in the panel: how much of the time Transmission was protected, outages, and what went through the VPN
- The panel shows whether Package Center can reach this package's source, as the NAS sees it
- Settings panel: labelled controls for screen readers, readable contrast for every button and badge

## 1.3.3
- New icon: the Transmissionic logo with a green VPN shield in its corner

## 1.3.2
- Shows how long the VPN has been connected and how much has gone through it, and the server's country flag
- The kill switch's firewall rules are checked one by one, so none is ever added twice

## 1.3.1
- Fix: the firewall layer of the kill switch wasn't added on DSM (its iptables has no "comment" module), and the log repeated the error every 10 minutes. The routing kill switch was in place throughout

## 1.3.0
- Fix: Transmission wasn't moved onto the VPN on DSM. Synology's package tool wasn't found under the boot service, so Transmission kept using the normal connection. It's now found wherever DSM keeps it
- Fix: restarting or shutting down the NAS switched the VPN off, so Transmission started on the normal connection at the next boot. The VPN setting now only changes when you change it
- Fix: during a Package Center update the helper could take the package for removed, give Transmission back its own connection and stop
- Fix: a new access token kept using the old account's key until the helper restarted
- Fix: changing the control port to one already in use left the control service on no port at all; it's now checked first
- Fix: with DHT and µTP off, Transmission was restarted every few minutes; every restart is now limited and spaced out
- Fix: the settings panel's log was empty, and the status file was rewritten every 5 seconds (keeping the disks awake)
- Fix: the Docker image didn't start
- Kill switch: set up before the VPN address exists, with a firewall layer behind the routing rule, at a priority other VPNs can't jump ahead of
- "Protected" only when Transmission's own sockets are on the VPN, checked socket by socket
- A dead server is noticed within a minute (it took up to five) and replaced
- Damaged settings keep the kill switch and binding (fail closed), and the settings window can repair them
- Other websites can't use the control service; Transmission's address whitelist applies to it too
- Transmissionic can use the controls with the password the browser holds for Transmission, and opens the full settings already signed in
- Transmission run as a systemd service is restarted onto the VPN automatically
- Shorter name: NordVPN Transmission; the download is NordVPN_Transmission_<version>.spk
- Supports every Intel/AMD Synology platform

## 1.2.10
- Fix: the settings window could say you weren't signed in as an administrator when you were. It now checks your DSM sign-in the way DSM's own apps do
- If access is still refused, the window and the log say why

## 1.2.9
- After an update the VPN comes back on by itself if it was on before (an upgrade used to leave it switched off)
- The helper switches to a new version only once it's fully installed and runs

## 1.2.8
- Removes the self-installer from 1.2.7: updates come through Package Center only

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
