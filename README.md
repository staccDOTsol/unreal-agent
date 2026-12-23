# Noti Hub for macOS

[**Download Noti Hub 1.0.0**](https://github.com/staccDOTsol/unreal-agent/releases/download/noti-hub-v1.0.0/NotiHub-1.0.0.spoon.zip)

A local Hammerspoon companion for Divebar. Keep an eye on your gateway, disk space and battery. Receive alerts from your own scripts, combine duplicates, zoom and dismiss rows. The HUD works without a running gateway.

**Requires Hammerspoon.** This download contains Lua, HTML and installation instructions. It checks only the local Divebar health endpoint. Alerts stay in memory unless you opt into local retention.

### Install

Download the [checksum](https://github.com/staccDOTsol/unreal-agent/releases/download/noti-hub-v1.0.0/NotiHub-1.0.0.sha256) alongside the ZIP. Run this in the download folder.

```sh
shasum -a 256 -c NotiHub-1.0.0.sha256
```

After the check passes, unzip and place `NotiHub.spoon` in `~/.hammerspoon/Spoons/`. Keep a backup if upgrading. Open the Hammerspoon Console and run

```lua
hs.loadSpoon("NotiHub"):start()
```

[Send an alert or roll back](NotiHub.spoon/README.md) · [Release notes](https://github.com/staccDOTsol/unreal-agent/releases/tag/noti-hub-v1.0.0)

### Reproduce the archive

The standalone companion tag contains the three runtime files and a deterministic Python 3.9+ packager. Run from a clean copy of this tag.

```sh
python3 -B package.py --output dist
(cd dist && shasum -a 256 -c NotiHub-1.0.0.sha256)
```
