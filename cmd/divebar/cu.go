package main

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"os"
	"strconv"
	"strings"
	"time"

	"github.com/unreallabsai/unreal-agent/internal/settings"
)

// cuCommand is the agent-in-the-loop computer-use driver: the agent observes
// via `divebar cu obs` and acts via `divebar cu click/type/...`, getting the
// executed command feedback back synchronously. Nothing autonomous here.
func cuCommand(home string, args []string, stdout, stderr io.Writer) int {
	cfg, err := settings.LoadOrMigrate(home)
	if err != nil {
		fmt.Fprintf(stderr, "divebar: %v\n", err)
		return 1
	}
	base := "http://" + cfg.Skydive.AdminListen
	if v := os.Getenv("SKY_ADMIN_URL"); v != "" {
		base = strings.TrimRight(v, "/")
	}
	if len(args) == 0 {
		fmt.Fprintln(stderr, "usage: divebar cu obs [--png] | click x y [right|middle|double] | dblclick x y | rightclick x y | type <text> | press <key> | draw <shape> [color] | drawtext <text> | erase | clear | inspect | sleep <ms> | scroll [dy] [dx] | drag x1 y1 x2 y2 [button] | label x y <text> | fill [color] | angle <degrees> | move <x> <y> [--relative] | hotkey <symbolic> | polyline x1,y1 x2,y2 [...] [color] | canvas <id> [title] | wait <ts> | release | stop | hangup | canvaslist | confirmcancel | task <activate|dismiss|finish> <id> | act <json> | agent <goal> | raw <json>")
		return 2
	}
	sub := args[0]
	rest := args[1:]
	client := &http.Client{Timeout: 60 * time.Second}
	switch sub {
	case "obs":
		url := base + "/obs"
		for _, a := range rest {
			if a == "--png" {
				url += "?png=1"
			}
		}
		body, err := httpGet(client, url)
		if err != nil {
			fmt.Fprintf(stderr, "divebar cu obs: %v\n", err)
			return 1
		}
		var obs struct {
			PictureW int      `json:"picture_w"`
			PictureH int      `json:"picture_h"`
			App      string   `json:"app"`
			Windows  []string `json:"windows"`
			Items    []struct {
				Text string `json:"text"`
				X    int    `json:"x"`
				Y    int    `json:"y"`
			} `json:"items"`
		}
		_ = json.Unmarshal(body, &obs)
		fmt.Fprintf(stdout, "picture %dx%d app=%s\n", obs.PictureW, obs.PictureH, obs.App)
		if len(obs.Windows) > 0 {
			fmt.Fprintf(stdout, "windows: %s\n", strings.Join(obs.Windows, " | "))
		}
		for _, it := range obs.Items {
			fmt.Fprintf(stdout, "%4d,%4d  %s\n", it.X, it.Y, it.Text)
		}
		return 0
	case "click", "dblclick", "rightclick":
		if len(rest) < 2 {
			fmt.Fprintln(stderr, "usage: divebar cu click <x> <y> [right|middle|double]")
			return 2
		}
		x, _ := strconv.Atoi(rest[0])
		y, _ := strconv.Atoi(rest[1])
		button := "left"
		count := 1
		for _, a := range rest[2:] {
			switch strings.ToLower(a) {
			case "right":
				button = "right"
			case "middle":
				button = "middle"
			case "double":
				count = 2
			}
		}
		if sub == "dblclick" {
			count = 2
		}
		if sub == "rightclick" {
			button = "right"
		}
		return cuAct(client, base, stdout, stderr, map[string]any{"name": "click", "tool": "click", "x": x, "y": y, "button": button, "count": count})
	case "type", "write":
		return cuAct(client, base, stdout, stderr, map[string]any{"name": "type", "tool": "type", "text": strings.Join(rest, " ")})
	case "press":
		if len(rest) == 0 {
			fmt.Fprintln(stderr, "usage: divebar cu press <key>")
			return 2
		}
		return cuAct(client, base, stdout, stderr, map[string]any{"name": "press", "tool": "press", "key": rest[0]})
	case "draw":
		if len(rest) == 0 {
			fmt.Fprintln(stderr, "usage: divebar cu draw <shape> [color]")
			return 2
		}
		color := ""
		if len(rest) > 1 {
			color = rest[1]
		}
		return cuAct(client, base, stdout, stderr, map[string]any{"name": "draw", "tool": "draw", "shape": rest[0], "color": color})
	case "drawtext":
		return cuAct(client, base, stdout, stderr, map[string]any{"name": "drawtext", "tool": "drawtext", "text": strings.Join(rest, " ")})
	case "erase", "clear", "inspect", "release", "stop", "hangup", "canvaslist", "confirmcancel":
		return cuAct(client, base, stdout, stderr, map[string]any{"name": sub, "tool": sub})
	case "wait":
		if len(rest) == 0 {
			fmt.Fprintln(stderr, "usage: divebar cu wait <timestamp-seconds>")
			return 2
		}
		ts, err := strconv.ParseFloat(rest[0], 64)
		if err != nil || ts < 0 {
			fmt.Fprintln(stderr, "divebar cu wait: timestamp must be a nonnegative number")
			return 2
		}
		return cuAct(client, base, stdout, stderr, map[string]any{"name": "wait", "tool": "wait", "timestamp": ts})
	case "task":
		if len(rest) < 2 {
			fmt.Fprintln(stderr, "usage: divebar cu task <activate|dismiss|finish> <task-id>")
			return 2
		}
		action := strings.TrimPrefix(strings.ToLower(rest[0]), "task.")
		if action != "activate" && action != "dismiss" && action != "finish" {
			fmt.Fprintln(stderr, "divebar cu task: action must be activate, dismiss or finish")
			return 2
		}
		id, err := strconv.Atoi(rest[1])
		if err != nil || id <= 0 {
			fmt.Fprintln(stderr, "divebar cu task: task id must be a positive integer")
			return 2
		}
		return cuAct(client, base, stdout, stderr, map[string]any{"name": "task_" + action, "tool": "task." + action, "task_id": id})
	case "sleep":
		ms := 300
		if len(rest) > 0 {
			ms, _ = strconv.Atoi(rest[0])
		}
		return cuAct(client, base, stdout, stderr, map[string]any{"name": "sleep", "tool": "sleep", "ms": ms})
	case "scroll":
		dy, dx := 120, 0
		if len(rest) > 0 {
			dy, _ = strconv.Atoi(rest[0])
		}
		if len(rest) > 1 {
			dx, _ = strconv.Atoi(rest[1])
		}
		return cuAct(client, base, stdout, stderr, map[string]any{"name": "scroll", "tool": "scroll", "dy": dy, "dx": dx})
	case "drag":
		if len(rest) < 4 {
			fmt.Fprintln(stderr, "usage: divebar cu drag x1 y1 x2 y2 [left|right|middle]")
			return 2
		}
		n := func(s string) int { v, _ := strconv.Atoi(s); return v }
		button := "left"
		if len(rest) > 4 {
			button = rest[4]
		}
		return cuAct(client, base, stdout, stderr, map[string]any{"name": "drag", "tool": "drag", "x1": n(rest[0]), "y1": n(rest[1]), "x2": n(rest[2]), "y2": n(rest[3]), "button": button})
	case "label":
		if len(rest) < 3 {
			fmt.Fprintln(stderr, "usage: divebar cu label x y text")
			return 2
		}
		x, _ := strconv.Atoi(rest[0])
		y, _ := strconv.Atoi(rest[1])
		return cuAct(client, base, stdout, stderr, map[string]any{"name": "label", "tool": "label", "x": x, "y": y, "text": strings.Join(rest[2:], " ")})
	case "fill":
		return cuAct(client, base, stdout, stderr, map[string]any{"name": "fill", "tool": "fill", "color": strings.Join(rest, " ")})
	case "angle":
		degrees := 30
		if len(rest) > 0 {
			degrees, _ = strconv.Atoi(rest[0])
		}
		return cuAct(client, base, stdout, stderr, map[string]any{"name": "angle", "tool": "angle", "degrees": degrees})
	case "move":
		if len(rest) < 2 {
			fmt.Fprintln(stderr, "usage: divebar cu move <x> <y> [--relative]")
			return 2
		}
		req := map[string]any{"name": "move", "tool": "move", "x": atoi(rest[0]), "y": atoi(rest[1])}
		for _, a := range rest[2:] {
			if a == "--relative" || a == "relative" {
				req["relative"] = true
			}
		}
		return cuAct(client, base, stdout, stderr, req)
	case "hotkey":
		if len(rest) == 0 {
			fmt.Fprintln(stderr, "usage: divebar cu hotkey <symbolic-name>")
			return 2
		}
		return cuAct(client, base, stdout, stderr, map[string]any{"name": "hotkey", "tool": "hotkey", "key": rest[0]})
	case "polyline":
		if len(rest) < 2 {
			fmt.Fprintln(stderr, "usage: divebar cu polyline x1,y1 x2,y2 [x3,y3 ...] [color]")
			return 2
		}
		pts := []string{}
		color := ""
		for _, a := range rest {
			if strings.Contains(a, ",") {
				pts = append(pts, a)
			} else {
				color = a
			}
		}
		if len(pts) < 2 {
			fmt.Fprintln(stderr, "divebar cu polyline: need at least two x,y points")
			return 2
		}
		return cuAct(client, base, stdout, stderr, map[string]any{"name": "polyline", "tool": "polyline", "points": pts, "color": color})
	case "canvas":
		if len(rest) == 0 {
			fmt.Fprintln(stderr, "usage: divebar cu canvas <canvas_id> [title]")
			return 2
		}
		req := map[string]any{"name": "canvas", "tool": "canvas", "canvas_id": rest[0]}
		if len(rest) > 1 {
			req["title"] = strings.Join(rest[1:], " ")
		}
		return cuAct(client, base, stdout, stderr, req)
	case "act":
		var req map[string]any
		if json.Unmarshal([]byte(strings.Join(rest, " ")), &req) != nil {
			fmt.Fprintln(stderr, "divebar cu act: invalid json")
			return 2
		}
		body, _ := json.Marshal(req)
		return cuPost(client, base+"/act", body, stdout, stderr)
	case "agent":
		body, _ := json.Marshal(map[string]any{"text": strings.Join(rest, " ")})
		return cuPost(client, base+"/agent", body, stdout, stderr)
	case "raw":
		return cuPost(client, base+"/act", []byte(strings.Join(rest, " ")), stdout, stderr)
	default:
		fmt.Fprintf(stderr, "divebar cu: unknown subcommand %q\n", sub)
		return 2
	}
}

func atoi(s string) int {
	v, _ := strconv.Atoi(s)
	return v
}

func cuAct(client *http.Client, base string, stdout, stderr io.Writer, req map[string]any) int {
	body, _ := json.Marshal(req)
	return cuPost(client, base+"/act", body, stdout, stderr)
}

func cuPost(client *http.Client, url string, body []byte, stdout, stderr io.Writer) int {
	resp, err := client.Post(url, "application/json", bytes.NewReader(body))
	if err != nil {
		fmt.Fprintf(stderr, "divebar cu: %v\n", err)
		return 1
	}
	defer resp.Body.Close()
	data, _ := io.ReadAll(resp.Body)
	var m map[string]any
	if json.Unmarshal(data, &m) == nil {
		if ok, _ := m["ok"].(bool); ok || m["answer"] != nil {
			fmt.Fprintln(stdout, strings.TrimSpace(string(data)))
			return 0
		}
	}
	fmt.Fprintln(stdout, strings.TrimSpace(string(data)))
	if resp.StatusCode >= 400 {
		return 1
	}
	return 1
}

func httpGet(client *http.Client, url string) ([]byte, error) {
	resp, err := client.Get(url)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	return io.ReadAll(resp.Body)
}
