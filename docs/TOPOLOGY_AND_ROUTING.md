# Topology, Routing, Preflight & Resource Policy

Spec shape: **2, 4, 2** — two checkpoints (not sessions), four quadrants on every
display (physical or virtual), two physical displays minimum. One window, one
writer, one logical lane per quadrant. Cairn coordinates the lanes.

## Machines and checkpoints

| Machine | Pool | Role | Checkpoint |
|---|---|---|---|
| M3 (local, 36 GB) | unified | hosts the one window, writer lock, panel A | Qwen3.5-9B-Ablit-Qwencoin Q4 (`-np 1`, loopback) |
| M5 (`mac1`, 24 GB) | unified | doer, panel B | same 9B Q4 (`-np 1`, loopback) |
| Halo (`amd`/`win1`, 128 GB target) | unified | plan model only, never pointer, read-only crops | Qwen4 UD-Q4_K_XL 36.2 GB (both shards, `-np 1`, loopback) |

- Two checkpoints total. Spare RAM is context for the one window, not another GGUF.
- Model ports bind `127.0.0.1` only; remote ports are reached through the existing
  SSH session. No LAN/WiFi model ports.
- `divebar topology` prints this mapping; `GET /api/topology` on the lanes daemon
  returns the live window/display/quadrant/lane table.

## Displays, quadrants, lanes

- Every display splits into 4 quadrants, row-major: `Q0 Q1` over `Q2 Q3`.
- A **lane** is a look: one crop of one quadrant of the one window. Not a session.
- One logical lane per quadrant. Lanes exist for physical, remote and virtual
  displays; a virtual display is four more tiles of the same window (no extra
  chat, model, or lane budget of its own).
- `Manager.Sync()` is the topology mapper: it reconciles live screens (local
  CoreGraphics displays, SSH remotes, virtual displays) with lanes and drops
  frames for removed screens (resource freeing on layout change).

## Picking (how often)

Picking happens **once per turn**, not per frame:

1. explicit `display` + `quadrant` on the turn wins;
2. else pointer position → display under pointer → row-major quadrant
   (pointer read cached for 250 ms);
3. else fallback: main display `Q0`.

`POST /api/pick {display?, quadrant?, x?, y?}` resolves the lane without running
a turn. `POST /api/turn {prompt, display?, quadrant?, x?, y?, op?}` routes to
exactly one picked lane (an explicit `lanes` array is still accepted for
compat). Topology is re-synced on startup, on display change, and on virtual
display count change — not on every turn.

Ops: `look` (crop/read; no lock), `click`, `insert`, `plan` (take the writer
lock for the whole turn, enforced by `POST /api/turn` via `StartRoutedTurn` as
well as the synchronous `RouteTurn`; held on the M3 next to the window buffer).
Halo never holds the pointer.

## Resource governor (`internal/lanes/topology.go`)

Started with the lanes daemon. Cadences:

| Cadence | Action |
|---|---|
| 60 s (light) | prune old command snapshots (keep latest 32 of >64), keep maps bounded |
| 5 min (medium) | prune resources, check disk free; if < 8 GB free run stale-artifact purge |
| 30 min (heavy) | purge stale `/tmp/sky*` + `divebar-listen-*` artifacts (> 1 h old), truncate > 32 MB logs, check disk |
| layout change | `Sync()` clears frame buffers of removed screens/virtual displays |

Manual trigger: `POST /api/gov` or `divebar` lanes API. Stats appear in
`GET /api/state` under `gov`.

## Config coalescing (single source of truth)

`~/.unreal-agent/config.json` holds **everything**:

```json
{
  "provider": "deepseek", "model": "deepseek-flash",
  "listen": "127.0.0.1:8484", "lanes_listen": "127.0.0.1:8494",
  "virtual_displays": 1, "quadrants": 4, "inference_mode": "local",
  "remotes": [...],
  "skydive": { "enabled": true, "admin_listen": "127.0.0.1:8599", "variant": 130,
               "cert": "...", "key": "...", "log": "...", "dc_log": "..." },
  "cairn": { "enabled": true, "port": 8099, "state_dir": "...", "workers": 0 },
  "screencontroller": { "listen": "127.0.0.1:8790", "hosts": ["mac1"] },
  "preflight": { "auto": true, "timeout_ms": 8000 }
}
```

- `settings.LoadOrMigrate` runs on **every startup** of divebar/gateway/lanes/swarm/
  skyengine: fills defaults, absorbs legacy files (e.g. `cairn/port`), saves the
  merged file.
- `internal/cairncfg.Sync` derives all Cairn runtime files from config on startup:
  `cairn/port`, `cairn/dispatch.yaml`, `cairn/pi/{models.json,settings.json}`.
  Workers default to `quadrants × (1 physical + virtual_displays)` = 8 lanes.
- `divebar config` prints the merged JSON; `divebar config set <key> <value>`
  supports `provider model listen lanes_listen virtual_displays quadrants
  system_prompt whisper_model inference_mode cairn_port cairn_dir cairn_workers
  cairn_enabled cairn_autostart skydive_enabled skydive_variant skydive_admin
  skydive_cert skydive_key skydive_log skydive_dc_log skydive_binary
  skydive_restart screencontroller_port preflight_auto`. The engine honors
  `skydive.log` / `skydive.dc_log` (env `SKY_LOG`/`SKY_DC_LOG` still win) and
  `whisper_model` for STT; lanes/remote-audio STT also read `whisper_model`.
  `inference_mode` (local|remote) controls skyengine's local-9B/gateway inference
  order for both answer and agent-planner calls (gateway routes speak the new
  Responses API or local OpenAI/Ollama; each mode falls back to the other).

## Startup sus / inference smoke (`internal/preflight`)

Quick on start, async in background (`preflight.RefreshAsync`), cached at
`~/.unreal-agent/preflight.json`:

- **Phase 1 (quick, parallel, bounded ~3–7 s):** local host info; SSH probe of
  every host in `~/.ssh/config` + configured remotes (deduped by resolved
  `HostName`, Unix + PowerShell probes); model-server HTTP probes (8088 9B,
  8877 ASR, 8484 gateway, 11434 ollama); screencontroller health; CLI
  presence/config detection.
- **Phase 2 (background, parallel):** CLI inference smoke tests with tiny
  prompts: pi, opencode, hermes, claude, claude-ablit, codex, goose. Classified
  `ok | quota | unpaid | error | present | missing`; results memoized for
  600 s (TTL) so startup/repeat runs do not re-spend tokens; `--refresh` forces.
- Model coverage summary lists every working inference route
  (`cli[model]`, `llama:<model>@url`).
- `divebar preflight` prints the cached report instantly and refreshes in
  background; `--wait` blocks; `--json` raw output.

## Screencontroller on LAN SSH Macs

`cmd/divebar screencontroller` (loopback HTTP `127.0.0.1:8790`): `/health`,
`/info`, `/screen.png` (macOS `screencapture`). `divebar remote deploy mac1`
copies the divebar binary over LAN SSH, starts `screencontroller` and
`remoteink` (:8791 overlay) detached, verifies `/health` on both, and records
the host in `remotes` + `screencontroller.hosts` (the engine mirrors ink/clear
to those hosts in FIFO order). Preflight reports which hosts have it live.

## UAT

- `bash hack/skydive/uat.sh` — full hijack E2E in ~20–24 s, fail-fast:
  engine build/restart → Skydive session → real UI prompt → input.accepted →
  answer → ink (clear/text1/pen) → 35-check feature suite → label → TTS.
- `divebar preflight --wait --json` — CLI/SSH/model smoke report.
- `divebar topology` + lanes `/api/topology`, `/api/pick`, `/api/gov`.

## Window → quadrant mapping
- `hack/skydive/tools/skywindows.swift` (→ `~/.unreal-agent/bin/skywindows`) lists
  on-screen windows (app, title, bounds → display, quadrant, lane id by window center).
- `GET /api/topology` includes `windows: [{id,app,title,x,y,w,h,display,quadrant,lane_id}]`;
  `GET /api/windows` returns just that; `POST /api/pick {"window":"<app or title substring>"}`
  resolves the quadrant lane that currently holds that window.
- Remote Macs are mapped as `remote-<host>` displays with their own 4 quadrant lanes.
