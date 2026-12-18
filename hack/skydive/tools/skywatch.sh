#!/bin/bash
# Keep Skydive's engine session alive without stealing focus: if dc stays
# disconnected for ~32s, relaunch Skydive, wait for reconnect, then restore the
# app the user had frontmost. Local voice itself is handled by skyvp/engine and
# no longer depends on this session.
export PATH=/opt/homebrew/bin:/usr/local/bin:/usr/bin:/bin:/usr/sbin:/sbin
export HOME=/Users/stacc
LOG=/tmp/skywatch.log
fails=0
stop_skydive_voice() {
  [ -f "$HOME/.unreal-agent/local_listen.off" ] || return 0
  osascript >/dev/null 2>&1 <<'APPLESCRIPT'
tell application "System Events"
  tell process "Skydive"
    if exists menu item "Stop Voice" of menu 1 of menu bar item "Session" of menu bar 1 then
      click menu item "Stop Voice" of menu 1 of menu bar item "Session" of menu bar 1
    end if
  end tell
end tell
APPLESCRIPT
}
front_app() {
  local asn
  asn=$(lsappinfo front 2>/dev/null)
  [ -n "$asn" ] || return 0
  lsappinfo info -only name "$asn" 2>/dev/null | sed -n 's/.*="\(.*\)"/\1/p'
}
# Keep Skydive's own Realtime voice capture off while SkyPhone owns voice.
stop_skydive_voice
while true; do
  st=$(curl -s -m 2 http://127.0.0.1:8599/status 2>/dev/null)
  if echo "$st" | grep -q '"dc":true'; then
    fails=0
  else
    fails=$((fails + 1))
    if [ "$fails" -ge 8 ]; then
      prev=$(front_app)
      echo "$(date) skywatch: dc:false for ~32s; relaunching Skydive (preserve focus: ${prev:-unknown})" >> "$LOG"
      killall Skydive SkydiveHelper 2>/dev/null
      sleep 1
      open -n /Users/stacc/.codex/skydive/Skydive.app 2>/dev/null
      osascript -e 'tell application "Skydive" to activate' 2>/dev/null
      reconnected=0
      for i in $(seq 1 20); do
        sleep 1
        if curl -s -m 2 http://127.0.0.1:8599/status 2>/dev/null | grep -q '"dc":true'; then
          reconnected=1
          break
        fi
        # Voice stopped state persists across launches; nudge Session > Start
        # Voice if the app has not auto-connected after ~5s.
        if [ "$i" -eq 6 ]; then
          osascript >/dev/null 2>&1 <<'APPLESCRIPT'
tell application "System Events"
  tell process "Skydive"
    if exists menu item "Start Voice" of menu 1 of menu bar item "Session" of menu bar 1 then
      click menu item "Start Voice" of menu 1 of menu bar item "Session" of menu bar 1
    end if
  end tell
end tell
APPLESCRIPT
        fi
      done
      stop_skydive_voice
      if [ -n "$prev" ] && [ "$prev" != "Skydive" ] && [ "$prev" != "skydive" ]; then
        open -a "$prev" 2>/dev/null
      fi
      echo "$(date) skywatch: relaunch done reconnected=$reconnected restored=${prev:-none}" >> "$LOG"
      fails=0
      sleep 8
    fi
  fi
  sleep 4
done
