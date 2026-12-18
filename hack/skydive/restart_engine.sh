#!/bin/bash
# canonical engine binary (built from ~/unreal-agent cmd/skyengine)
killall -9 skyengine 2>/dev/null
sleep 0.5
rm -f /tmp/sky_engine.log /tmp/sky_dc.log
touch /tmp/sky_engine.log /tmp/sky_dc.log
chmod 666 /tmp/sky_engine.log /tmp/sky_dc.log
: > /tmp/skyengine.out
ENGINE="${SKY_ENGINE_BIN:-/Users/stacc/.unreal-agent/bin/skyengine}"
SKY_LOG=/tmp/sky_engine.log SKY_DC_LOG=/tmp/sky_dc.log "$ENGINE" </dev/null >>/tmp/skyengine.out 2>&1 &
sleep 1
ps aux | grep skyengine | grep -v grep > /tmp/restart.out
exit 0
