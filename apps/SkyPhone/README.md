# SkyPhone — Tailscale iPhone companion for divebar

Full-duplex voice chat with your Mac over Tailscale, independent of Skydive/WebRTC.

## Mac side (already running)

`skyengine` starts a companion server on the Mac's Tailscale IPv4 at port **8799**:

```
phone_listen = 100.108.126.3:8799
token file   = ~/.unreal-agent/phone_token
```

Endpoints (all except `/health` require `X-Sky-Token: <phone_token>`):

| Endpoint | Method | Body | Response |
|---|---|---|---|
| `/health` | GET | — | `{"ok":true,"lane":"...","tailscale_ip":"..."}` |
| `/api/stt` | POST | WAV (`audio/wav`) | `{"ok":true,"transcript":"...","src":"whisper-server"}` |
| `/api/chat` | POST | `{"text":"..."}` | `{"ok":true,"answer":"..."}` |
| `/api/voice_turn` | POST | WAV (`audio/wav`) | `{"ok":true,"transcript":"...","answer":"...","src":"..."}` |
| `/api/tts` | POST | `{"text":"..."}` | WAV (`audio/wav`) |

STT uses the persistent Whisper large-v3-turbo server with Nemotron fallback.
Chat uses the `phone` agent lane (one persistent context) and TTS uses local Soprano.

## iPhone app

Requirements: Xcode 16+ (built/tested with Xcode 26.5), iPhone on the same Tailscale account/tailnet, microphone permission.

```sh
cd apps/SkyPhone
cp Local.xcconfig.example Local.xcconfig   # edit URL + token if needed
xcodegen generate                          # optional: SkyPhone.xcodeproj is already generated
open SkyPhone.xcodeproj
```

In Xcode: select the **SkyPhone** target → Signing & Capabilities → choose your team → choose your iPhone → Run.
The default Mac URL and token are baked into Info.plist from `Local.xcconfig` (gitignored); you can also change them in-app via the gear button.

- `Local.xcconfig` format:
  ```
  SKY_PHONE_URL = http:/$()/100.108.126.3:8799
  SKY_PHONE_TOKEN = <contents of ~/.unreal-agent/phone_token on the Mac>
  ```
  (`$()` is the xcconfig escape so `//` is not parsed as a comment.)

## How duplex works

- `AVAudioSession` runs in `.playAndRecord` + `.voiceChat` mode and the input node enables
  voice processing (`setVoiceProcessingEnabled(true)`), giving hardware echo cancellation
  so the mic stays active while TTS plays.
- `VoiceEngine` runs a local VAD on the live mic. If you speak while the reply is playing,
  it immediately stops `AVAudioPlayer` (barge-in), records the interrupting utterance, and
  sends it as the next turn (`ChatModel` cancels the in-flight request).
- Utterance audio is encoded to 16 kHz mono WAV on-device and posted to `/api/voice_turn`;
  the reply is fetched from `/api/tts` and played through the speaker.
- Typed chat works too (text field) through `/api/chat`.

## Simulator build

```sh
xcodebuild -project SkyPhone.xcodeproj -scheme SkyPhone -sdk iphonesimulator \
  -destination 'generic/platform=iOS Simulator' -derivedDataPath build/DerivedData \
  CODE_SIGNING_ALLOWED=NO build
```
