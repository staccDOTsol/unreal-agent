#!/bin/bash
# Fast-fail end-to-end UAT for the Skydive realtime hijack. Target: < 40s.
set -u
D="$(cd "$(dirname "$0")" && pwd)"
REPO="$(cd "$D/../.." && pwd)"
DC=/tmp/sky_dc.log
ENG=/tmp/sky_engine.log
export PATH="/opt/homebrew/bin:$HOME/.local/bin:$PATH"
GO="$(command -v go || echo /opt/homebrew/bin/go)"
# build helper tools once
mkdir -p "$D/bin" "$HOME/.unreal-agent/bin" "$HOME/.local/bin"
for t in axdump pressbtn typefocus key pressname; do
  [ -x "$D/bin/$t" ] || swiftc -O "$D/tools/$t.swift" -o "$D/bin/$t" 2>/dev/null || true
done
for t in skyocr skywindows; do
  [ -x "$HOME/.unreal-agent/bin/$t" ] || swiftc -O "$D/tools/$t.swift" -o "$HOME/.unreal-agent/bin/$t" 2>/dev/null || true
done
T0=$(date +%s)
die() { echo "FAIL(early, +$(( $(date +%s) - T0 ))s): $*"; exit 1; }
ok()  { echo "PASS (+$(( $(date +%s) - T0 ))s) $*"; }
need() { local t=$1 desc=$2; shift 2; local end=$(( $(date +%s) + t ));
  while [ "$(date +%s)" -lt "$end" ]; do "$@" >/dev/null 2>&1 && return 0; sleep 0.2; done; die "$desc"; }

( cd "$REPO" && "$GO" build -o "$HOME/.unreal-agent/bin/skyengine" ./cmd/skyengine ) || die "go build cmd/skyengine"
( cd "$REPO" && "$GO" build -o "$HOME/.local/bin/divebar" ./cmd/divebar ) || die "go build cmd/divebar"
ok "build"
# Root (osascript) cannot rely on our HOME/shell; materialize the canonical
# restart script under /tmp with the engine path expanded for this user.
sed -e "s#/Users/stacc/#$HOME/#g" "$D/restart_engine.sh" > /tmp/restart_engine.sh
chmod 755 /tmp/restart_engine.sh
if [ "$(id -u)" = "0" ]; then
  bash /tmp/restart_engine.sh >/dev/null 2>&1
elif sudo -n true 2>/dev/null; then
  # password was entered for `sudo -v` in this terminal; reuse the timestamp
  sudo -n bash /tmp/restart_engine.sh >/dev/null 2>&1
else
  osascript -e 'do shell script "/tmp/restart_engine.sh" with administrator privileges' >/dev/null 2>&1
fi
need 8 "engine admin API" curl -s --max-time 1 http://127.0.0.1:8599/status
ok "engine up"
killall Skydive SkydiveHelper 2>/dev/null; sleep 0.4
: > "$DC"; : > "$ENG"
open -n ~/.codex/skydive/Skydive.app
( sleep 2.5; if ! curl -s --max-time 1 http://127.0.0.1:8599/status | grep -q '"dc":true'; then
    P0=$(pgrep -f 'Skydive.app/Contents/MacOS/Skydive' | head -1)
    [ -n "$P0" ] && "$D/bin/pressname" $P0 "Speak to Skydive" >/dev/null 2>&1; fi ) &
need 40 "data channel" bash -c "curl -s --max-time 1 http://127.0.0.1:8599/status | grep -q '\"dc\":true'"
need 6 "session.created" grep -q '"type":"session.created"' "$DC"
ok "session.created"

echo "== agent-in-the-loop cu smoke (obs + click) on the live listening session"
# Run before the one-turn suite: the suite ends with computer.hangup, which
# stops the app's listening session and prevents the reconnect the cu click
# smoke needs.
for i in $(seq 1 25); do
  curl -s -m 1 http://127.0.0.1:8599/status | grep -q '"dc":true' && curl -s -m 1 http://127.0.0.1:8599/status | grep -q '"busy":false' && break
  sleep 0.4
done
"$HOME/.local/bin/divebar" cu obs 2>/dev/null | grep -q '^picture ' || die "cu obs failed"
ok "cu obs (screenshot + OCR)"
"$HOME/.local/bin/divebar" cu click 500 330 2>/dev/null | grep -q '"ok":true' || die "cu click failed"
ok "cu click executed (agent-driven)"

echo "== one-turn E2E suite (real UI prompt -> answer -> ink -> commands -> tts)"
python3 "$D/uat_suite.py" || die "suite (see $D/uat_report.json)"

echo "== remote ink overlay check (LAN SSH mac hosts)"
for host in $(python3 -c "import json,os;c=json.load(open(os.path.expanduser('~/.unreal-agent/config.json')));print(' '.join(c.get('screencontroller',{}).get('hosts',[])))" 2>/dev/null); do
  if ssh -o BatchMode=yes -o ConnectTimeout=4 -o ServerAliveInterval=2 -o ServerAliveCountMax=2 "$host" "grep -q 'UAT OK' ~/.unreal-agent/ink.json ~/.unreal-agent/ink-history.jsonl 2>/dev/null" 2>/dev/null; then
    ok "remote ink mirrored on $host"
  else
    die "remote ink not mirrored on $host (overlay/ink_server or TCC)"
  fi
done

need 15 "tts_sent" grep -q 'tts_sent' "$ENG"
ok "tts_sent"
screencapture -x "$D/uat_screen.png" 2>/dev/null

python3 - "$D" <<'PY' || die "assertions"
import json, re, sys, os
D = sys.argv[1]
dc = open('/tmp/sky_dc.log', errors='replace').read()
eng = open('/tmp/sky_engine.log', errors='replace').read()
fails = []
def check(name, cond, detail=''):
    print(('PASS ' if cond else 'FAIL ') + name + ((' :: ' + str(detail)) if detail else ''))
    if not cond: fails.append(name)
check('session.created variant130', '"type":"session.created"' in dc and '"state_revision"' in dc)
check('input.text.append (app UI)', 'input.text.append' in dc)
check('input.accepted', 'input.accepted' in dc)
check('answer logged', 'answer:' in dc)
check('label.updated sent', 'computer.label.updated' in dc)
check('tts_sent', 'tts_sent' in eng)
check('inspect.started sent', 'computer.inspect.started' in dc)
check('annotations.clear executed', re.search(r'command_id":"clr_', dc) is not None and '"status":"succeeded"' in dc)
check('text1 ink executed', re.search(r'command_id":"txt_', dc) is not None and '"status":"succeeded"' in dc)
check('pen ink executed', re.search(r'command_id":"pen_', dc) is not None)
render_errs = [ln[:160] for ln in dc.splitlines()
               if '"type":"client.error"' in ln and any(f'"command_id":"{p}_' in ln for p in ('clr', 'txt', 'pen'))]
check('no client.error on answer render', not render_errs, render_errs[:2])
rpt = json.load(open(os.path.join(D, 'uat_report.json')))
check('feature suite clean', rpt['failed'] == 0, f"{rpt['passed']} passed / {rpt['failed']} failed")
print('== OVERALL:', 'FAIL' if fails else 'PASS')
sys.exit(1 if fails else 0)
PY
echo "DONE (+$(( $(date +%s) - T0 ))s) report: $D/uat_report.json"
