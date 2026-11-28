# ArrListServer (separate from zipshrink)

**Download:** [ArrListServer.exe](https://github.com/knivesbatz/zipshrink/raw/arrlistserver/ArrListServer.exe)

A portable Windows program. Put `ArrListServer.exe` in the folder with your `sonarr_*.json` / `radarr_*.json` files (or zips of them) and double-click it. It serves the lists over your network and shows the URLs to paste into Sonarr and Radarr.

The first time you run it:
- SmartScreen: More info, then Run anyway
- Firewall prompt: allow on Private networks

Source: `main.go` (Go, standard library only). To build: `GOOS=windows GOARCH=amd64 go build -trimpath -ldflags "-s -w" -o ArrListServer.exe`
