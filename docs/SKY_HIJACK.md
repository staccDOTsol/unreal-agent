# Skydive realtime hijack (engine + UAT)

Local MITM reimplementation of the Skydive realtime backend for `com.openai.sky.dive`.
The installed Skydive.app talks to `chatgpt.com` (hosts file -> 127.0.0.1); this Go
engine terminates TLS on `127.0.0.1:443`, answers the signaling offer with our own
WebRTC peer, and drives the app's data channel protocol directly.

## Run
- `restart_engine.sh` (root; binds :443) — canonical binary in this dir.
  `/tmp/restart_engine.sh` is a thin wrapper used by the UAT (root can't read ~/Documents).
- `bash uat.sh` — fast-fail full E2E UAT, target ~21s. Writes `uat_report.json`, `uat_screen.png`.
- Admin/UAT HTTP API (plain) on `127.0.0.1:8599`:
  - `GET /status` {dc, busy, session, frame_ntp_ms}
  - `POST /send` {name, command, stale?} raw `computer.commands` scan
  - `POST /prompt` {text} admin-driven model turn
  - `POST /turn` {text, answer?, commands[]} admin turn with extra commands
  - `POST /queue` {answer?, commands[]} queue commands; executed inside next real app prompt turn
- `bin/` precompiled AX helpers (axdump, pressbtn, typefind/typefocus, key, pressname).

## How the hijack works
- `/etc/hosts` maps chatgpt.com/ab.chatgpt.com -> 127.0.0.1 (divebar entries).
- Engine answers `tbo/primary` (`{}`), `wham/usage` (fake usage: 0% used, allowed, credits 999;
  superset schema for both snake/camel keys) and `realtime/sd` (signaling).
- WebRTC: twin works with the app's offer; first negotiated DC id 0.
- On DC open send `session.created` variant 130:
  `{"type":"session.created","event_id":...,"session":{"id":<offer sid>,"state_revision":<from offer
  state_snapshot>,"history":<offer history>,"window_index":<history.number>}}`.
  Variant pinned (SKY_VARIANT env or 130; SKY_VARIANT_SCAN=1 enables scan).
- App -> engine events seen: `input.text.append`, `telemetry.report`, `computer.command.results`,
  `computer.input.nack`, `client.error`, `session.close` (end of turn; app reconnects ~2s later).
- Engine -> app: `input.accepted`, `computer.commands`, `computer.label.updated`,
  `computer.inspect.started`, plus TTS audio over the outbound Opus track, mic/STT loop inbound.

## Turn flow (handlePrompt)
1. prompt (typed/voice -> input.text.append -> input.accepted, or admin API -> synthetic input.accepted)
2. answer: divebar gateway :8494, fallback deepseek-flash :8484; admin /queue or /turn can force answer
3. `computer.inspect.started`
4. `computer.commands`:
   a. `computer.annotations.clear`
   b. `computer.ink` tool=text1: draws the answer text (cyan) at 70,560
   c. `computer.ink` tool=pen: red underline frame at y=590..620
   d. any queued extras (feature suite / user commands)
5. `computer.label.updated` {label_id,title=answer}
6. TTS: `say` -> ffmpeg Opus -> RTP; then 6s mic cooldown to avoid speaker feedback loops.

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
- Mic path: app->engine RTP Opus -> Ogg -> WAV -> whisper.cpp (model path SKY_WHISPER_MODEL or
  ~/fullstacc-factory/models/ggml-small.en.bin) -> handlePrompt. Speaker audio (TTS/music) feeds
  back through the mic; 6s cooldown after TTS mitigates self-loops.

## UAT matrix (`uat.sh`, ~21s, fail-fast)
- build; engine admin up; patched Skydive launcher starts session (presses "Speak to Skydive" if idle)
- real UI type + Enter -> input.text.append -> input.accepted -> answer -> inspect -> ink
  clear/text1/pen -> label -> tts_sent
- feature suite in same turn (22 checks, ~2-4s):
  clear, pen, text1, eraser, selection, task.activate/dismiss/finish (executor env errors ok),
  confirm.cancel, sleep, wait, canvas.list, inspect (inspection_pending ok),
  stale wire-valid checks for press(char/key), click, text, styled ink, rect,
  negatives: bare rect/ink -> invalid_command; ink size 16 -> "Invalid pen size".
- assertions over dc/engine logs + reports -> uat_report.json (last run: 22 passed, 0 failed,
  overall PASS in ~21s total).

## Agent-in-the-loop computer use (no autonomy)

The hijacked Skydive session is the executor + feedback channel; an external
agent drives it (nothing runs autonomously on normal prompts).

- `divebar cu obs [--png]` → screenshot + Vision OCR items in picture coords
  (1024x660), frontmost app, window list. (`GET /obs`)
- `divebar cu click X Y [right|middle|double]`, `type`, `press`, `draw`, `drawtext`,
  `erase`, `clear`, `inspect`, `sleep`, `act <json>` → executes through
  `computer.commands` and returns the app's `computer.command.results` /
  `client.error` feedback synchronously (`POST /act`).
- `divebar cu agent "<goal>"` or prompt prefix `/agent <goal>` → explicit
  model-driven observe→decide→act loop (local 9B at :8088 first, gateway
  fallback), up to 5 steps. Normal prompts never auto-run tools.
- Latency: in-memory result bus + calibrated frame-timestamp fast path; a click
  round-trip is typically 60–550 ms. `/obs` ≈ 0.8–2 s (screencapture + OCR).
- Tool alphabet exposed to the agent: click(left/right/middle, double), type
  literal text, press key, draw ink shapes/text, erase/clear ink, inspect,
  sleep, done. (Legacy wire verbs like move/scroll/drag have no validated
  payload on this app build and are intentionally not exposed.)

## Validated wire payloads (fuzz round 2, stale_context = wire-valid)
- scroll: `{"type":"computer.scroll","dy":10,"dx":0}` (both dy & dx required; optional at/absolute/relative/ms/from).
- drag: `{"type":"computer.drag","from":[100,100],"to":[300,300],"button":"left"}` (button required).
- angle: `{"type":"computer.angle","degrees":30}` (optional center/radius).
- label: `{"type":"computer.label","at":[100,100],"text":"hi"}` (optional style{color,width}).
- fill: from/to (+drawing_id/style); box/line/platter/circle(center+radius)/arc(center+radius+start_degrees+end_degrees) valid.
- still no validated payload: move (all x/y/at/from-to/points/strings variants invalid), hotkey (key/name/character/text/modifier variants invalid), canvas (name/title/action variants invalid), polyline variants invalid.
