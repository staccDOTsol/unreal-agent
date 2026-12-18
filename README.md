<a href="https://fullstacc.fun"><img src="https://fullstacc.fun/hero.svg" alt="FullStacc Radio — Night Shift 24/7. Listen live." width="100%"></a>

▶ **[Listen live — FullStacc Radio 24/7](https://fullstacc.fun)** · [Embed the player](https://fullstacc.fun/embed) · [Stream URL](https://fullstacc.fun/stream)

---

# unreal-agent · divebar

**Your Mac, hands-free — and hands-on.** One local control plane for multi-screen, multi-lane computer use: quadrants become lanes, the screen becomes the window, a model becomes the operator, and every action executes through the real desktop protocol.

> Think it. Say it. It clicks, types, draws, speaks, and reports back. No browser tabs, no copy-paste, no "I can't see your screen."

```sh
curl -fsSL https://raw.githubusercontent.com/staccDOTsol/unreal-agent/main/packaging/divebar/install.sh | sh
# or straight from source:
go build -o ~/.local/bin/divebar ./cmd/divebar
divebar go      # gateway + lanes up
divebar         # 60-second setup wizard
```

## Why divebar

- **Fast by default.** Startup is <50 ms of sync work; everything else (SSH probe, CLI smoke tests, model discovery) runs async in the background and caches.
- **Real computer use.** `divebar cu obs/click/type/draw/agent` drives the actual screen with near-realtime feedback (click round-trip ~60 ms): screenshot → OCR → decide → act → see the result.
- **Multi-lane, multi-screen, multi-machine.** Every display — physical, remote (LAN SSH), or virtual (spin up at will) — splits into 4 quadrants. One logical lane per quadrant. One window, one writer.
- **Agentic, not autonomous.** The agent drives; the engine executes and feeds results back. Point it at a goal or drive it a call at a time.
- **Talks and listens.** Local STT (whisper large-v3-turbo, noise-gated, fan-proof), local LLM first for snappy answers, TTS back through the session.
- **Coordinates.** Cairn fact/intent/hint graph + pi workers behind the gateway for multi-agent swarms; one worker per lane.
- **Remote ink.** Draw on the other Mac too: `RemoteInk` overlay deployed over SSH, mirrored strokes from the engine.
- **No vendor lock-in.** DeepSeek, OpenRouter, Anthropic, OpenAI, Ollama, llama-server, local GGUFs — pick per machine; the gateway speaks the OpenAI Responses API ("new API") or local OpenAI/Ollama routes, and `inference_mode` (`local`|`remote`) picks whether Skyengine tries local 9B or the gateway first for answers and planner calls (each falls back to the other).

## Feature matrix

| Area | What you get |
|---|---|
| **CLI** | `divebar setup/install/go`, `do`, `listen`, `swarm` (Cairn), `lanes`, `gateway`, `preflight`, `topology`, `cu`, `config`, `providers`, `remote`, `remoteink`, `screencontroller` |
| **Config** | Single source of truth `~/.unreal-agent/config.json` — coalesced & migrated on every startup; `divebar config set …` for everything |
| **Preflight sus** | Async startup audit: SSH hosts (deduped by resolved hostname, Unix+PowerShell), CLI install/config/smoke matrix (`pi`, `opencode`, `hermes`, `claude`, `codex`, `goose` + 17 detected CLIs), model server coverage (`8088` 9B, `8877` ASR, `8484` gateway, `11434` Ollama); 600 s memo |
| **Lanes** | 4 quadrants per display, virtual displays on demand (`POST /api/virtual-displays`, frames fed via `POST /api/screens/<id>/frame`), remote displays over SSH, per-turn picking (explicit → pointer 250 ms cache → main Q0), writer lock for click/insert/plan |
| **Topology** | One window id; window→quadrant placement (`skywindows`), `/api/topology`, `/api/windows`, `/api/pick` by window |
| **Governor** | 60 s prune commands, 5 min disk headroom check, 30 min purge stale `/tmp` + trim logs, layout-change frame freeing; `/api/gov` |
| **Computer use** | `/obs` (screenshot+OCR+windows), `/act` (click/type/press/scroll/drag/draw/ink/drawtext/label/fill/angle/erase/clear/inspect/sleep), `/agent` (observe→decide→act loop, gateway deepseek planner + local 9B fallback) |
| **Voice** | Mic RTP → Ogg → denoise → whisper large-v3-turbo (confidence-gated, silence-padded) → fast answer → multi-line ink text → TTS; echo guard, fan/ambient filter |
| **Skydive hijack** | `cmd/skyengine`: local realtime backend over TLS — session variants, prompt/answer, ink canvas (`pen`/`text1`/`eraser`/`selection`/`clear`), labels, TTS, command results; full wire matrix in `docs/SKY_HIJACK.md` |
| **Remote Macs** | `divebar remote deploy <host>` installs `screencontroller` (:8790) + `divebar remoteink` (:8791, click-through overlay window) over LAN/Tailscale SSH; `computer.ink`/`annotations.clear` mirrored from the engine |
| **Cairn swarm** | Fact/intent/hint blackboard, workers = quadrants × displays; `divebar swarm <goal>`; server+dispatcher config derived from unified config |
| **Releases** | Signed + notarized macOS builds, Linux/Windows binaries, `install.sh`, `SHA256SUMS` via GitHub Actions |

## Quickstart

```sh
divebar                      # wizard: provider, key, model, topology
divebar go                   # gateway :8484 + lanes :8494
divebar preflight            # instant cached sus, refreshes in background
divebar topology             # window / displays / quadrants / lanes
divebar cu obs               # see the screen (OCR + windows)
divebar cu click 500 330     # click it (feedback: succeeded, ~ms)
divebar cu agent "draw a red heart on the right and write hi at the top" 
divebar swarm "research X"   # Cairn multi-agent coordination
```

The hijacked Skydive engine lives in `cmd/skyengine`; its admin API (`127.0.0.1:8599`) and UAT (`hack/skydive/uat.sh`, fast-fail, 36 checks) keep it honest. `docs/SKY_HIJACK.md` maps the app's full command grammar (including the remaining unvalidated move/hotkey/canvas/polyline payloads) against what is already wired and tested.

## Docs

- [`docs/SKY_HIJACK.md`](docs/SKY_HIJACK.md) — Skydive wire protocol, ink/command payload matrix, voice pipeline
- [`docs/TOPOLOGY_AND_ROUTING.md`](docs/TOPOLOGY_AND_ROUTING.md) — 2/4/2 topology, picking cadence, resource policy, config coalescing, preflight
- `hack/skydive/` — E2E UAT + AX/OCR helpers

## Repo map

```
cmd/divebar              CLI + gateway + lanes + coordinator + remote deploy + preflight
cmd/skyengine            Skydive realtime hijack engine (manager/standalone)
internal/lanes           quadrants, lanes, topology, picking, governor, remote screens
internal/preflight       async startup sus (SSH + CLIs + models)
internal/remotes         SSH probes, tunnels, remote capture
internal/screencontroller loopback screen-capture service for LAN Macs
internal/cairncfg        Cairn runtime derivation from unified config
internal/gateway         OpenAI-compatible gateway (providers, model selection)
internal/settings        unified config + migration
third_party/cairn        vendored Cairn state-space engine
hack/skydive             hijack UAT + tools (ocr/windows/ax)
```

**One window. Two checkpoints. Four quadrants per display. Two physical displays minimum. Zero tabs.**
