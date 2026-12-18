# Skydive realtime hijack (engine + UAT)

Local MITM reimplementation of the Skydive realtime backend for `com.openai.sky.dive`.
The installed Skydive.app talks to `chatgpt.com` (hosts file -> 127.0.0.1); this Go
engine terminates TLS on `127.0.0.1:443`, answers the signaling offer with our own
WebRTC peer, and drives the app's data channel protocol directly.

## Run
- `restart_engine.sh` (root; binds :443) — canonical launcher for
  `~/.unreal-agent/bin/skyengine` (override with `SKY_ENGINE_BIN`).
  `uat.sh` materializes a `/tmp/restart_engine.sh` copy with the invoking
  user's home expanded because the root osascript cannot rely on `$HOME`.
- `bash uat.sh` — fast-fail full E2E UAT, target ~21s. Builds `skyengine`,
  `divebar`, and the Swift helpers (`hack/skydive/bin/` + `~/.unreal-agent/bin/skyocr`,
  `skywindows`), writes `uat_report.json`, `uat_screen.png`.
- Admin/UAT HTTP API (plain) on `127.0.0.1:8599`:
  - `GET /status` {dc, busy, session, frame_ntp_ms}
  - `POST /send` {name, command, stale?} raw `computer.commands` scan
  - `POST /prompt` {text} admin-driven model turn
  - `POST /turn` {text, answer?, commands[]} admin turn with extra commands
  - `POST /queue` {answer?, commands[]} queue commands; executed inside next real app prompt turn
  - `GET /obs`, `POST /act`, `POST /agent` computer-use endpoints (below)
  - `POST /event` raw event; `POST /coord` Cairn ask
- `bin/` AX helpers are compiled on first UAT run from `hack/skydive/tools/*.swift`
  (axdump, pressbtn, typefocus, key, pressname); `skyocr`/`skywindows` install to
  `~/.unreal-agent/bin/`.

## How the hijack works
- `/etc/hosts` maps chatgpt.com/ab.chatgpt.com -> 127.0.0.1 (divebar entries).
- Engine answers `tbo/primary` (`{}`), `wham/usage` (fake usage: 0% used, allowed, credits 999;
  superset schema for both snake/camel keys) and `realtime/sd` (signaling).
- WebRTC: twin works with the app's offer; first negotiated DC id 0.
- On DC open send `session.created` variant 130:
  `{"type":"session.created","event_id":...,"session":{"id":<offer sid>,"state_revision":<from offer
  state_snapshot>,"history":<offer history>,"window_index":0}}`.
  Variant 131 sends `window_index:<history.number>`. Pinned to 130 (`SKY_VARIANT` env or
  config `skydive.variant`); `SKY_VARIANT_SCAN=1` scans variants and takes precedence over
  the pinned config value.
- App -> engine events seen: `input.text.append`, `telemetry.report`, `computer.command.results`,
  `computer.input.nack`, `client.error`, `session.close` (end of turn; app reconnects ~2s later).
- Engine -> app: `input.accepted`, `computer.commands`, `computer.label.updated`,
  `computer.inspect.started`, plus TTS audio over the outbound Opus track, mic/STT loop inbound.

## Turn flow (handlePrompt)
1. prompt (typed/voice -> `input.text.append` -> `input.accepted`, or admin API -> synthetic `input.accepted`)
2. routing:
   - forced `answer` from `/queue` or `/turn` short-circuits everything
   - deterministic `planTools` handles clear/inspect/click/press/type/draw text/shapes
   - imperative or screen-directed prompts (`/agent <goal>`, click/draw/scroll/what's on my screen…)
     run the model-driven observe→decide→act loop (`runComputerUse`, up to 3 steps, 16 s budget)
     unless `SKY_AGENT_OFF=1`.
   - plain questions: deterministic "click on <target>" OCR/window resolver -> model answer ->
     Cairn (`:8099`) -> `divebar` lanes gateway (`:8494/api/command`) -> deepseek-flash
     gateway fallback (`:8484/v1/chat/completions`).
   - inference routing follows `inference_mode` in `~/.unreal-agent/config.json`:
     `local` tries local 9B llama-server (`:8088`, `SKY_AGENT_MODEL`/`SKY_AGENT_BASE`)
     first then gateway `:8484`; `remote` tries gateway first then local 9B as fallback.
     The gateway speaks OpenAI Responses API ("new API") or local OpenAI/Ollama routes;
     `llmChat` (answers) and `agentLLM` (planner) share the same ordered fallback chain.
3. `computer.inspect.started`
4. `computer.commands`:
   a. `computer.annotations.clear` (local + mirrored remote ink; per-host FIFO queue)
   b. agent/tool commands (if any)
   c. `computer.ink` tool=text1: draws the answer text (cyan), wrapped up to 4×68 chars at y=500+
   d. `computer.ink` tool=pen: red underline frame at y=620..642
   e. any queued extras (feature suite / user commands)
5. `computer.label.updated` {label_id,title=answer}
6. TTS: `say` -> ffmpeg Opus -> RTP; `ttsUntil` echo guard covers the audio stream + 650 ms;
   post-turn mic cooldown is 2.5 s.
7. After TTS the same turn-generation clears local ink and mirrors clear to remote overlays
   (`pendingClear` retries on reconnect; dc close/exit also mirrors clear). A newer prompt
   bumps `turnGen` so a delayed clear never erases new ink.

## Wire protocol findings (empirical, version 26.1214.1002552)
- Capabilities advertised in signaling: `computer.drawing.supported = ["ink","annotations.clear"]`,
  keyboard keys, etc.
- `computer.commands` update keys: `op` (begin|delta|ready|cancelled), `command_id`,
  `input_video_capture_ntp_ms`, `command`, `preview`, `append`, `field`, `command_type`.
  `batch_seq` must increase monotonically per engine process (engine has global nextBatchSeq()).
- `command.type` = `"computer." + rawValue`; raw values include:
  move click drag scroll press hold hotkey text sleep wait stop hangup release inspect
  box fill rect line platter circle arc polyline label canvas ink angle confirm
  confirm.cancel canvas.list annotations.clear task.activate task.dismiss task.finish.
- Timing gate: `input_video_capture_ntp_ms` must equal the app's current input-frame
  capture timestamp (~ms precision) or result is `skipped/stale_context`.
  Engine calibrates: any non-stale result's command_id carries the accepted NTP ms
  (`<name>_<seq>_<ntp_ms>`); next scans target [lastAccepted-10 .. lastAccepted+elapsed+120]ms
  so each command needs only ~100-500 updates and executes in <1s.
- Observed valid payloads (flat object beside `type`):
  - ink: `{"tool":"pen","color":"#ff2200","size":8,"points":["300,300","800,300"]}`;
    points=[String] "x,y"; tool ∈ pen,pen2..pen7,eraser,selection,text1,bg;
    text1 requires `text`; pen size must be 4.0..9.0 (else executor error "Invalid pen size");
    coordinates must be inside picture (1024x660 here); optional color/size/speed; drawing_id ok.
  - annotations.clear / canvas.list / inspect / stop / hangup / release / confirm.cancel: bare.
  - sleep: ms; wait: timestamp; press: character|key; click: x,y,button; text: text;
    task.*: task_id (number); rect/box/fill/line/platter/circle/arc/polyline/label:
    legacy drawing verbs — wire-valid but executor rejects in this build ("Key rect ... unavailable
    in current keyboard layout") because supported drawing is ink only.
  - session-scoped commands (task.*) return "Could not execute ... No task session is available."
    on a hijacked (non-real) session — expected; wire-level valid.
  - invalid/missing args -> `client.error` "Invalid Skydive command." + status failed/invalid_command.
- App ends each turn with `session.close` then reconnects (~2s); engine clears currentDC on it
  and admin turns wait for a fresh DC + idle (waitDC). Running the whole suite inside the app's
  own prompt turn avoids that lifecycle entirely.
- Mic path: app->engine RTP Opus -> Ogg -> WAV (ffmpeg highpass/lowpass/afftdn/dynaudnorm +
  0.4 s silence pad) -> whisper-cli JSON confidence gate (`no_speech_prob>0.55` or
  `avg_logprob<-0.85` drops ambient noise) -> handlePrompt. Model resolution order:
  `SKY_WHISPER_MODEL` env -> config `whisper_model` -> local
  `~/fullstacc-factory/models/ggml-large-v3-turbo-q5_0.bin`, `ggml-small.en.bin`,
  `ggml-base.en.bin` (first existing). Speaker audio feeds back through the mic; `ttsUntil`
  plus post-turn mic cooldown mitigate self-loops.

## UAT matrix (`uat.sh`, ~21s, fail-fast)
- build skyengine+divebar (+ Swift helpers on first run); engine admin up; patched Skydive
  launcher starts session (presses "Speak to Skydive" if idle)
- real UI type + Enter -> input.text.append -> input.accepted -> answer -> inspect -> ink
  clear/text1/pen -> label -> tts_sent
- feature suite in same turn (40 checks, ~2-4 s):
  - fresh (11): clear, pen, text1, eraser, selection, task.activate/dismiss/finish
    (executor env errors ok), confirm.cancel, canvas.list, inspect (inspection_pending ok)
  - stale wire-valid (25) + hangup tail (1): press(char/key), click, double click (count:2),
    text, styled ink, rect, sleep, wait, scroll, drag, angle, label, fill, box, line,
    platter, circle, arc, release, stop, plus move (nested x/y coords), hotkey, polyline, canvas; `hangup` runs last because it ends the app turn/session even when stale
  - negatives (3): bare rect/ink -> invalid_command; ink size 16 -> "Invalid pen size"
- assertions over dc/engine logs + reports -> uat_report.json. Last live run
  (2026-12-18, mac2): suite 40/40 passed, cu obs/click smoke passed, remote ink on mac1
  passed, OVERALL: PASS (+13s).

## Computer use (agent-in-the-loop + prompt-routed agent)

The hijacked Skydive session is the executor + feedback channel. Plain questions are
answered directly; imperative/screen-directed prompts and `divebar cu agent` run the
model-driven observe→decide→act loop (explicitly disabled with `SKY_AGENT_OFF=1`).

- `divebar cu obs [--png]` → screenshot + Vision OCR items in picture coords
  (1024x660), frontmost app, window list. (`GET /obs`)
- `divebar cu click X Y [right|middle|double]`, `dblclick`, `rightclick`, `type`, `press`,
  `draw`, `drawtext`, `erase`, `clear`, `inspect`, `sleep`, `scroll [dy] [dx]`,
  `drag x1 y1 x2 y2 [button]`, `label x y <text>`, `fill [color]`, `angle <degrees>`,
  `move <x> <y> [speed]`, `hotkey <symbolic>`, `polyline x1,y1 x2,y2 ... [color]`,
  `canvas <id> [title]`, `wait <ts>`, `release`, `stop`, `hangup`, `canvaslist`,
  `confirmcancel`, `task <activate|dismiss|finish> <id>`, `act <json>`, `agent <goal>`, `raw <json>` →
  executes through `computer.commands` and returns the app's
  `computer.command.results` / `client.error` feedback synchronously (`POST /act`).
  Any other wire command can be sent verbatim with `divebar cu act '{"command":{...}}'`
  or `divebar cu raw '{"name":"...","command":{...}}'`.
- `divebar cu agent "<goal>"` or prompt prefix `/agent <goal>` → explicit model-driven
  observe→decide→act loop, up to 3 steps, 16 s budget. Planner: gateway deepseek first,
  local 9B fallback. Normal questions never use the tool loop.
- Latency: in-memory result bus + calibrated frame-timestamp fast path; a click
  round-trip is typically 60–550 ms. `/obs` ≈ 0.8–2 s (screencapture + OCR).
- Tool alphabet exposed to the agent: click(left/right/middle, count for double),
  type literal text, press key, draw ink shapes/text, ink, erase/clear, inspect,
  sleep, scroll, drag, label, fill, angle, release, stop, hangup, canvaslist,
  confirmcancel, wait, task.activate/dismiss/finish, move, hotkey, polyline, canvas,
  done. `divebar cu click X Y double` sends `count:2` (live-verified wire-valid).

## Validated wire payloads (fuzz round 2, stale_context = wire-valid)
- scroll: `{"type":"computer.scroll","dy":10,"dx":0}` (both dy & dx required; optional at/absolute/relative/ms/from).
- drag: `{"type":"computer.drag","from":[100,100],"to":[300,300],"button":"left"}` (button required).
- angle: `{"type":"computer.angle","degrees":30}` (optional center/radius).
- label: `{"type":"computer.label","at":[100,100],"text":"hi"}` (optional style{color,width}).
- fill: from/to (+drawing_id/style); box/line/platter/circle(center+radius)/arc(center+radius+start_degrees+end_degrees) valid.
- live-verified beyond the original matrix: move `{x:{absolute:n},y:{absolute:n}}` or
  `{x:{relative:n},y:{relative:n}}`, hotkey `{name}` (symbolic names), click `count:2`,
  polyline `{points:[[x,y],...],style,drawing_id}`, canvas `{canvas_id,title,origin:[x,y],size:[w,h]}`.

## Full command grammar from the app binary (coverage map)

Strings in `Skydive.app/Contents/MacOS/Skydive` (26.1214.1002552) expose the app's
text-command grammar and error constraints. Use this as the checklist for the
remaining command grammar (now live-verified):

- move: text `move X,Y [SPEED]` / `moveX,Y`; two finite coords inside the picture,
  `+`/`-` for relative offsets; speed finite ≥ 1 desktop pt/s; "Mouse move must end
  within a display." Live-verified JSON: `{"x":{"absolute":500},"y":{"absolute":300}}`
  (or `{"x":{"relative":10},"y":{"relative":-5}}`).
- hotkey: symbolic hotkeys with names `spotlight_window`, `next_input_source`,
  `previous_input_source`, `toggle_voice_over`, `focus_status_items`,
  `toggle_dock_autohide`, `character_viewer`, `application_windows`,
  `screenshot_region_to_clipboard`, `screenshot_region`, `screenshot_to_clipboard`,
  `focus_application_window`, `decrease_contrast`, `increase_contrast`,
  `toggle_zoom_smoothing`, `focus_next_control`, `toggle_full_keyboard_access`,
  `focus_floating_window`, `focus_next_window`, `focus_menu_bar`, `focus_dock`,
  `focus_toolbar`, `toggle_zoom`, `zoom_in`, `zoom_out`, `invert_screen`, `screenshot`,
  `mission_control`, `show_desktop`, `spotlight`, `look_up_word`, `space_left`,
  `space_right`, `help`. Requires `release` before symbolic hotkeys when keys/buttons
  held; symbolic hotkeys must be enabled in Settings. Live-verified: `{"name":"<symbolic>"}`.
- polyline: `polyline X1,Y1 X2,Y2 ... [COLOR] [stroke COLOR] [width N] [id NAME]`;
  at least two different points; invalid -> "Invalid Skydive polyline." Live-verified:
  `{points:[[x,y],...], style:{color,width}, drawing_id}` (nested arrays, not "x,y" strings).
- canvas: `canvas` command + bare `canvas.list`; canvases have `canvas_id`, `title`,
  `origin`; max 32 canvases ("too_many_canvases"); drawings may be ambiguous across
  desktop and canvas unless unique `drawing_id`. Live-verified:
  `{canvas_id, title, origin:[x,y], size:[w,h]}` (size is required).
- confirm / review: `confirm MILLISECONDS X,Y` with positive duration and absolute
  picture coordinates; `confirm.cancel` bare; pending review blocks other commands.
- ink extras: tool `bg` (`bg on [COLOR]`, `bg off`), `selection` clipboard
  (copy/cut/paste), marker actions `stroke`/`hold`/`lift`/`move`/`down`/`off`
  (background markers require move/down/lift); "Selection does not accept color, size
  or speed"; "Use @1 to @10000 on pens, bg or erase."
- task system v2: `task.activate`, `task.dismiss`, `task.finish` require a task
  session; hijacked sessions have none, so these stay wire-valid / env-error only.
- legacy drawing verbs (`rect`/`box`/`fill`/`line`/`platter`/`circle`/`arc`/`label`):
  JSON wire-valid (stale_context) but the local executor rejects drawing outside ink.
