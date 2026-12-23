# Noti Hub 1.0.0 for macOS

A floating Hammerspoon inbox for Divebar and your local scripts. See unread alerts, gateway availability, free disk space and battery or thermal status.

## Open the HUD

1. With [Hammerspoon](https://www.hammerspoon.org/) installed, unzip the download. Put the entire `NotiHub.spoon` folder in `~/.hammerspoon/Spoons/`. Keep a backup if you already have a copy.
2. Open the Hammerspoon Console and run the line below. Add the same line to your Hammerspoon configuration if you want it on every launch.

```lua
hs.loadSpoon("NotiHub"):start()
```

The **Hub** menu shows the unread count. Use it to reopen the window after closing it. Resize by dragging the window edge. Use Command and plus or minus to zoom, or Command and 0 to reset. Click a row's cross to dismiss it. **Mark read** keeps the rows.

## Send a local alert

Run this in the Hammerspoon Console or call it from an existing Lua automation.

```lua
spoon.NotiHub:push({source="Build", title="Finished", body="Checks passed"})
```

The same source and title within 90 seconds update the existing row and increase its count. The inbox holds the latest 80 rows. Optional levels are `info`, `warn` and `critical`. To check your running version, use `spoon.NotiHub:status()`.

## What stays on this Mac

The inbox lives in memory by default. To keep alerts and zoom across restarts, use `hs.loadSpoon("NotiHub"):start({retain=true})` on startup. This stores the text locally in Hammerspoon preferences. Keep sensitive information out of alerts.

Every 30 seconds the HUD checks Divebar with a local GET to `http://127.0.0.1:8484/health`. Only an OK gateway response counts as online. This indicates gateway availability alone. The HUD starts no services, requests no inference and opens no listening port. You can keep using local alerts when Divebar is offline.

## Stop or roll back

Choose **Stop Noti Hub** in the Hub menu or run `spoon.NotiHub:stop()`. Remove its startup line if present. Move the Spoon folder aside, restore your previous copy if any, then reload Hammerspoon when convenient. Opted-in history remains in the `NotiHub.desktop.v1` preference until you clear it. This desktop package requires no account, phone pairing or app signing.
