# ArrListServer (separate from zipshrink)

**Download:** [ArrListServer.exe](https://github.com/knivesbatz/zipshrink/raw/arrlistserver/ArrListServer.exe)

A portable Windows program that shares your Sonarr/Radarr list files (`sonarr_*.json`, `radarr_*.json`, loose or inside .zip files) over your network. A control panel opens in your browser with copy buttons and step-by-step instructions.

## How to use
1. Put `ArrListServer.exe` in the folder with your list files and double-click it.
2. The control panel opens in your browser.
3. Pick where Sonarr/Radarr runs: this PC, another device/NAS, or Docker.
4. Click **Copy** and paste the link into Sonarr (Settings > Import Lists > + > Custom List > List URL, with Monitor set to None) or Radarr (Settings > Lists > + > StevenLu Custom > URL).
5. Run **System > Tasks > Import List Sync** in each app. When a list shows **✓ Fetched**, click **Stop sharing**.

Sonarr lists: `all_sonarr.json` (main), `all_sonarr_optional.json` (series_level_optional files), and `all_sonarr_main_and_optional.json` (both in one list).

If you close the browser tab, the program keeps running. Double-click the exe again to reopen the panel.

The first time you run it:
- SmartScreen: More info, then Run anyway
- Firewall prompt: allow on Private networks

Source: Go, standard library only. To build: `GOOS=windows GOARCH=amd64 go build -trimpath -ldflags "-s -w -H windowsgui" -o ArrListServer.exe`
