package main

import (
	"context"
	"encoding/json"
	"fmt"
	"os/exec"
	"strconv"
	"strings"
	"time"
)

// Local computer-use fallback: drives the logged-in desktop with CGEvent via
// skyctl when the Skydive WebRTC data channel is unavailable (app unfocused,
// session reconnecting, etc). Keeps voice/phone/workflow agents effective
// without requiring a live Skydive session.

func skyCtl(args ...string) map[string]any {
	ctx, cancel := context.WithTimeout(context.Background(), 4*time.Second)
	defer cancel()
	out, err := exec.CommandContext(ctx, skyBin("skyctl"), args...).CombinedOutput()
	res := map[string]any{}
	lines := strings.Split(strings.TrimSpace(string(out)), "\n")
	if len(lines) > 0 {
		_ = json.Unmarshal([]byte(lines[len(lines)-1]), &res)
	}
	if err != nil {
		res["ok"] = false
		if _, has := res["error"]; !has {
			res["error"] = strings.TrimSpace(err.Error() + " " + string(out))
		}
	}
	return res
}

func cuFloat(v any, def float64) float64 {
	switch t := v.(type) {
	case float64:
		return t
	case float32:
		return float64(t)
	case int:
		return float64(t)
	case int64:
		return float64(t)
	case json.Number:
		if f, err := t.Float64(); err == nil {
			return f
		}
	case string:
		if f, err := strconv.ParseFloat(t, 64); err == nil {
			return f
		}
	}
	return def
}

func cuInt(v any, def int) int {
	return int(cuFloat(v, float64(def)))
}

func cuStr(v any) string {
	if s, ok := v.(string); ok {
		return s
	}
	return ""
}

func cuIntPair(v any) (int, int, bool) {
	switch t := v.(type) {
	case []int:
		if len(t) >= 2 {
			return t[0], t[1], true
		}
	case []any:
		if len(t) >= 2 {
			return cuInt(t[0], 0), cuInt(t[1], 0), true
		}
	case []float64:
		if len(t) >= 2 {
			return int(t[0]), int(t[1]), true
		}
	}
	return 0, 0, false
}

func cuMoveXY(v any) (int, bool) {
	switch t := v.(type) {
	case map[string]any:
		if a, ok := t["absolute"]; ok {
			return cuInt(a, 0), false
		}
		if r, ok := t["relative"]; ok {
			return cuInt(r, 0), true
		}
	case float64:
		return int(t), false
	case int:
		return t, false
	case string:
		if n, err := strconv.Atoi(t); err == nil {
			return n, false
		}
	}
	return 0, false
}

func execCUCommandLocal(name string, cmd any) map[string]any {
	m, ok := cmd.(map[string]any)
	if !ok {
		return map[string]any{"ok": false, "error": "bad command"}
	}
	typ := strings.ToLower(cuStr(m["type"]))
	pw, ph := pictureSize()
	ps := func(n int) string { return strconv.Itoa(n) }
	switch typ {
	case "computer.click":
		x := cuInt(m["x"], pw/2)
		y := cuInt(m["y"], ph/2)
		button := strings.ToLower(cuStr(m["button"]))
		if button != "right" && button != "middle" {
			button = "left"
		}
		count := cuInt(m["count"], 1)
		if count < 1 {
			count = 1
		}
		res := skyCtl("click", ps(x), ps(y), ps(pw), ps(ph), button, ps(count))
		res["local"] = true
		res["name"] = name
		return res
	case "computer.text":
		txt := cuStr(m["text"])
		if txt == "" {
			return map[string]any{"ok": false, "error": "empty text"}
		}
		res := skyCtl("type", txt)
		res["local"] = true
		res["name"] = name
		return res
	case "computer.press":
		key := cuStr(m["key"])
		if key == "" {
			key = cuStr(m["character"])
		}
		if key == "" {
			return map[string]any{"ok": false, "error": "empty key"}
		}
		res := skyCtl("key", key)
		res["local"] = true
		res["name"] = name
		return res
	case "computer.hotkey":
		hk := strings.ToLower(strings.TrimSpace(cuStr(m["name"])))
		if hk == "" {
			hk = strings.ToLower(strings.TrimSpace(cuStr(m["key"])))
		}
		if hk == "" {
			return map[string]any{"ok": false, "error": "empty hotkey"}
		}
		res := skyCtl("hotkey", hk)
		res["local"] = true
		res["name"] = name
		return res
	case "computer.scroll":
		dy := cuInt(m["dy"], 0)
		dx := cuInt(m["dx"], 0)
		res := skyCtl("scroll", ps(dy), ps(dx))
		res["local"] = true
		res["name"] = name
		return res
	case "computer.drag":
		x1, y1, ok1 := cuIntPair(m["from"])
		x2, y2, ok2 := cuIntPair(m["to"])
		if !ok1 || !ok2 {
			return map[string]any{"ok": false, "error": "bad drag points"}
		}
		button := strings.ToLower(cuStr(m["button"]))
		if button != "right" && button != "middle" {
			button = "left"
		}
		res := skyCtl("drag", ps(x1), ps(y1), ps(x2), ps(y2), ps(pw), ps(ph), button)
		res["local"] = true
		res["name"] = name
		return res
	case "computer.move":
		x, xrel := cuMoveXY(m["x"])
		y, yrel := cuMoveXY(m["y"])
		if xrel || yrel {
			res := skyCtl("moverel", ps(x), ps(y))
			res["local"] = true
			res["name"] = name
			return res
		}
		res := skyCtl("move", ps(x), ps(y), ps(pw), ps(ph))
		res["local"] = true
		res["name"] = name
		return res
	case "computer.sleep":
		ms := cuInt(m["ms"], 300)
		if ms < 10 {
			ms = 10
		}
		if ms > 5000 {
			ms = 5000
		}
		time.Sleep(time.Duration(ms) * time.Millisecond)
		return map[string]any{"ok": true, "local": true, "name": name, "slept_ms": ms}
	case "computer.wait":
		time.Sleep(100 * time.Millisecond)
		return map[string]any{"ok": true, "local": true, "name": name}
	case "computer.ink", "computer.annotations.clear", "computer.polyline", "computer.label", "computer.label.updated", "computer.draw", "computer.fill", "computer.angle", "computer.canvas", "computer.canvas.list", "computer.inspect":
		// Annotation/overlay-only actions have no local surface; treat as ok.
		return map[string]any{"ok": true, "local": true, "skipped": true, "name": name}
	default:
		return map[string]any{"ok": false, "local": true, "error": fmt.Sprintf("unsupported local command %q", typ), "name": name}
	}
}
