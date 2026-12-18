package lanes

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"time"
)

// Per-lane computer-use agent: every lane (one quadrant of one screen) gets
// ONE agent with ONE persistent context (lane.history). On each turn the agent
// sees its lane's cropped view (PNG + OCR text) and can mutate that view
// through the computer-use I/O (skyengine /act on the lane's Mac) until it
// replies done.

const laneAgentMaxSteps = 4

type laneOCRItem struct {
	Text string  `json:"text"`
	NX   float64 `json:"nx"`
	NY   float64 `json:"ny"`
}

var laneJSONBlockRE = regexp.MustCompile(`(?s)\{.*\}`)

func extractLaneJSON(reply string) map[string]any {
	trimmed := strings.TrimSpace(reply)
	if strings.HasPrefix(trimmed, "```") {
		if i := strings.Index(trimmed, "\n"); i >= 0 {
			trimmed = trimmed[i+1:]
		}
		if i := strings.LastIndex(trimmed, "```"); i >= 0 {
			trimmed = trimmed[:i]
		}
	}
	block := laneJSONBlockRE.FindString(trimmed)
	if block == "" {
		return nil
	}
	var m map[string]any
	if json.Unmarshal([]byte(block), &m) == nil {
		return m
	}
	return nil
}

func (manager *Manager) laneOCR(frame []byte) []laneOCRItem {
	bin := os.Getenv("SKY_OCR_BIN")
	if bin == "" {
		home := manager.home
		if home == "" {
			home, _ = os.UserHomeDir()
		}
		bin = filepath.Join(home, ".unreal-agent", "bin", "skyocr")
	}
	if _, err := os.Stat(bin); err != nil {
		return nil
	}
	dir, err := os.MkdirTemp("", "lane-ocr-")
	if err != nil {
		return nil
	}
	defer os.RemoveAll(dir)
	path := filepath.Join(dir, "lane.png")
	if err := os.WriteFile(path, frame, 0o600); err != nil {
		return nil
	}
	ctx, cancel := context.WithTimeout(context.Background(), 1500*time.Millisecond)
	defer cancel()
	out, err := exec.CommandContext(ctx, bin, path).Output()
	if err != nil {
		return nil
	}
	var items []laneOCRItem
	if json.Unmarshal(out, &items) != nil {
		return nil
	}
	return items
}

func laneToolToCommand(lane *Lane, screen Screen, act map[string]any) (map[string]any, string) {
	tool := strings.ToLower(strings.TrimSpace(fmt.Sprint(act["tool"])))
	if tool == "" {
		tool = strings.ToLower(strings.TrimSpace(fmt.Sprint(act["name"])))
	}
	num := func(k string, def int) int {
		switch v := act[k].(type) {
		case float64:
			return int(v)
		case string:
			if n, err := strconv.Atoi(v); err == nil {
				return n
			}
		}
		return def
	}
	str := func(k string) string {
		if v, ok := act[k].(string); ok {
			return v
		}
		return ""
	}
	mapPoint := func(x, y int) (int, int) {
		// x,y are lane-crop point coords (0..lane.Rect.Width/Height); map to
		// the engine's control-picture coordinates (1024x660 default).
		fullX := float64(lane.Rect.X + x)
		fullY := float64(lane.Rect.Y + y)
		sw, sh := float64(screen.Width), float64(screen.Height)
		if sw <= 0 {
			sw = 1728
		}
		if sh <= 0 {
			sh = 1117
		}
		px := int(fullX / sw * 1024)
		py := int(fullY / sh * 660)
		if px < 1 {
			px = 1
		}
		if px > 1022 {
			px = 1022
		}
		if py < 1 {
			py = 1
		}
		if py > 658 {
			py = 658
		}
		return px, py
	}
	switch tool {
	case "click", "doubleclick", "rightclick", "tap":
		x, y := mapPoint(num("x", lane.Rect.Width/2), num("y", lane.Rect.Height/2))
		button := strings.ToLower(str("button"))
		if button != "right" && button != "middle" {
			button = "left"
		}
		count := num("count", 1)
		if tool == "doubleclick" {
			count = 2
		}
		if tool == "rightclick" {
			button = "right"
		}
		cmd := map[string]any{"type": "computer.click", "x": x, "y": y, "button": button}
		if count > 1 {
			cmd["count"] = count
		}
		return cmd, fmt.Sprintf("clicked %s at picture %d,%d", button, x, y)
	case "type", "write", "insert":
		text := str("text")
		if text == "" {
			text = fmt.Sprint(act["text"])
		}
		if text == "" || text == "<nil>" {
			return nil, ""
		}
		return map[string]any{"type": "computer.text", "text": text}, "typed text"
	case "press", "key":
		key := strings.ToLower(strings.TrimSpace(str("key")))
		if key == "" {
			key = strings.ToLower(strings.TrimSpace(str("character")))
		}
		if key == "" {
			return nil, ""
		}
		if key == "enter" {
			key = "return"
		}
		if len([]rune(key)) == 1 {
			return map[string]any{"type": "computer.press", "character": key}, "pressed " + key
		}
		return map[string]any{"type": "computer.press", "key": key}, "pressed " + key
	case "hotkey":
		name := strings.TrimSpace(str("name"))
		if name == "" {
			return nil, ""
		}
		return map[string]any{"type": "computer.hotkey", "name": name}, "hotkey " + name
	case "scroll":
		return map[string]any{"type": "computer.scroll", "dy": num("dy", 120), "dx": num("dx", 0)}, "scrolled"
	case "drag":
		x1, y1 := mapPoint(num("x1", 0), num("y1", 0))
		x2, y2 := mapPoint(num("x2", lane.Rect.Width), num("y2", lane.Rect.Height))
		button := strings.ToLower(str("button"))
		if button != "right" && button != "middle" {
			button = "left"
		}
		return map[string]any{"type": "computer.drag", "x1": x1, "y1": y1, "x2": x2, "y2": y2, "button": button}, "dragged"
	case "move":
		x, y := mapPoint(num("x", lane.Rect.Width/2), num("y", lane.Rect.Height/2))
		return map[string]any{"type": "computer.move", "x": x, "y": y}, fmt.Sprintf("moved to %d,%d", x, y)
	case "sleep", "wait":
		ms := num("ms", 300)
		if ms < 50 {
			ms = 50
		}
		if ms > 3000 {
			ms = 3000
		}
		return map[string]any{"type": "computer.sleep", "ms": ms}, fmt.Sprintf("slept %dms", ms)
	case "inspect", "read", "observe":
		return map[string]any{"type": "computer.inspect"}, "inspected"
	}
	return nil, ""
}

func summarizeActResult(data []byte) string {
	var res map[string]any
	if json.Unmarshal(data, &res) != nil {
		s := strings.TrimSpace(string(data))
		if len(s) > 160 {
			s = s[:160]
		}
		return s
	}
	if err, ok := res["error"].(string); ok && err != "" {
		return "error: " + err
	}
	if okv, exists := res["ok"]; exists {
		return fmt.Sprintf("ok=%v", okv)
	}
	if st, ok := res["status"].(string); ok && st != "" {
		return "status=" + st
	}
	b, _ := json.Marshal(res)
	s := string(b)
	if len(s) > 180 {
		s = s[:180]
	}
	return s
}

// execLaneAction executes one tool action through the computer-use I/O of the
// Mac that owns the lane's screen (local skyengine /act or SSH to peer).
func (manager *Manager) execLaneAction(ctx context.Context, lane *Lane, screen Screen, cmd map[string]any) string {
	payload, _ := json.Marshal(map[string]any{"name": "lane_" + lane.ID, "command": cmd})
	if screen.Kind == "remote" && strings.TrimSpace(screen.RemoteHost) != "" {
		home := manager.home
		if home == "" {
			home, _ = os.UserHomeDir()
		}
		args := []string{"-o", "BatchMode=yes", "-o", "ConnectTimeout=5", "-o", "StrictHostKeyChecking=accept-new"}
		if _, err := os.Stat(filepath.Join(home, ".ssh", "config")); err == nil {
			args = append(args, "-F", filepath.Join(home, ".ssh", "config"))
		}
		if _, err := os.Stat(filepath.Join(home, ".ssh", "id_ed25519")); err == nil {
			args = append(args, "-i", filepath.Join(home, ".ssh", "id_ed25519"))
		}
		remoteCmd := "curl -s -m 10 -X POST http://127.0.0.1:8599/act -H 'Content-Type: application/json' -d " + shellQuote(string(payload))
		args = append(args, screen.RemoteHost, remoteCmd)
		cctx, cancel := context.WithTimeout(ctx, 12*time.Second)
		defer cancel()
		out, err := exec.CommandContext(cctx, "ssh", args...).Output()
		if err != nil {
			return "ssh act error: " + err.Error()
		}
		return summarizeActResult(out)
	}
	endpoint := os.Getenv("SKY_CU_ACT_URL")
	if endpoint == "" {
		endpoint = "http://127.0.0.1:8599/act"
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, endpoint, bytes.NewReader(payload))
	if err != nil {
		return "act request error: " + err.Error()
	}
	req.Header.Set("Content-Type", "application/json")
	client := &http.Client{Timeout: 12 * time.Second}
	resp, err := client.Do(req)
	if err != nil {
		return "act error: " + err.Error()
	}
	defer resp.Body.Close()
	var buf bytes.Buffer
	_, _ = buf.ReadFrom(resp.Body)
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return fmt.Sprintf("act status %d: %s", resp.StatusCode, strings.TrimSpace(buf.String()))
	}
	return summarizeActResult(buf.Bytes())
}

func shellQuote(s string) string {
	return "'" + strings.ReplaceAll(s, "'", "'\\''") + "'"
}

type laneAXItem struct {
	Text      string  `json:"text"`
	Role      string  `json:"role"`
	X         float64 `json:"x"`
	Y         float64 `json:"y"`
	W         float64 `json:"w"`
	H         float64 `json:"h"`
	HasBounds bool    `json:"has_bounds"`
}
type laneAXApp struct {
	App   string       `json:"app"`
	Items []laneAXItem `json:"items"`
}
type laneAXPayload struct {
	Apps []laneAXApp `json:"apps"`
}

// laneAXTexts returns exact accessibility text for elements whose centers sit
// in the lane's rectangle (skyax on the local Mac or over SSH for remote).
func (manager *Manager) laneAXTexts(lane *Lane, screen Screen) []string {
	if screen.Kind == "virtual" {
		return nil
	}
	home := manager.home
	if home == "" {
		home, _ = os.UserHomeDir()
	}
	bin := os.Getenv("SKY_AX_BIN")
	if bin == "" {
		bin = filepath.Join(home, ".unreal-agent", "bin", "skyax")
	}
	var out []byte
	var err error
	ctx, cancel := context.WithTimeout(context.Background(), 2500*time.Millisecond)
	defer cancel()
	if screen.Kind == "remote" && strings.TrimSpace(screen.RemoteHost) != "" {
		args := []string{"-o", "BatchMode=yes", "-o", "ConnectTimeout=5", "-o", "StrictHostKeyChecking=accept-new"}
		if _, e := os.Stat(filepath.Join(home, ".ssh", "config")); e == nil {
			args = append(args, "-F", filepath.Join(home, ".ssh", "config"))
		}
		if _, e := os.Stat(filepath.Join(home, ".ssh", "id_ed25519")); e == nil {
			args = append(args, "-i", filepath.Join(home, ".ssh", "id_ed25519"))
		}
		args = append(args, screen.RemoteHost, "~/.unreal-agent/bin/skyax")
		out, err = exec.CommandContext(ctx, "ssh", args...).Output()
	} else {
		if _, e := os.Stat(bin); e != nil {
			return nil
		}
		out, err = exec.CommandContext(ctx, bin).Output()
	}
	if err != nil {
		return nil
	}
	var payload laneAXPayload
	if json.Unmarshal(out, &payload) != nil {
		return nil
	}
	sx, sy := float64(screen.X), float64(screen.Y)
	sw, sh := float64(screen.Width), float64(screen.Height)
	if sw <= 0 {
		sw = 1728
	}
	if sh <= 0 {
		sh = 1117
	}
	x0, y0 := sx+float64(lane.Rect.X), sy+float64(lane.Rect.Y)
	x1, y1 := x0+float64(lane.Rect.Width), y0+float64(lane.Rect.Height)
	seen := map[string]bool{}
	texts := []string{}
	skip := map[string]bool{"AXScrollBar": true, "AXValueIndicator": true, "AXSplitter": true, "AXImage": true, "AXUnknown": true, "AXGroup": true, "AXMenuBar": true, "AXMenuItem": true, "AXMenuBarItem": true, "AXButton": true, "AXPopUpButton": true, "AXToolbar": true, "AXMenuButton": true}
	for _, app := range payload.Apps {
		for _, it := range app.Items {
			if skip[it.Role] || !it.HasBounds || it.W <= 0 || it.H <= 0 {
				continue
			}
			cx, cy := it.X+it.W/2, it.Y+it.H/2
			if cx < x0 || cx > x1 || cy < y0 || cy > y1 || cx < sx || cx > sx+sw || cy < sy || cy > sy+sh {
				continue
			}
			t := strings.Join(strings.Fields(it.Text), " ")
			if len([]rune(t)) < 2 {
				continue
			}
			if len([]rune(t)) > 90 {
				t = string([]rune(t)[:90]) + "…"
			}
			k := strings.ToLower(t)
			if seen[k] {
				continue
			}
			seen[k] = true
			texts = append(texts, t)
			if len(texts) >= 18 {
				return texts
			}
		}
	}
	return texts
}

// runLaneAgent runs the bounded observe -> decide -> act loop for one lane,
// using the lane's persistent history as the one context for its agent.
func (manager *Manager) runLaneAgent(ctx context.Context, lane *Lane, prompt string) (string, Usage, error) {
	manager.mu.RLock()
	screen, ok := manager.screensByID[lane.ScreenID]
	manager.mu.RUnlock()
	if !ok {
		return "", Usage{}, fmt.Errorf("screen %s not found", lane.ScreenID)
	}
	screenSnap := screen.snapshot()
	system := fmt.Sprintf(`You are the single persistent computer-use agent for lane %s (%s, screen %s, quadrant %d). You have ONE context for this lane.
You see your lane's cropped view as an image plus OCR text. You can mutate your lane through the computer-use tools (coordinates are lane-view points 0..%d x 0..%d, top-left origin).
Reply with ONE JSON object only, no prose, no markdown, no DSML.
Tools:
{"tool":"read"}  refresh your lane view and OCR
{"tool":"click","x":<int>,"y":<int>,"button":"left|right","count":1}
{"tool":"type","text":"<text to type into focused element>"}
{"tool":"press","key":"<return|tab|space|escape|single char>"}
{"tool":"hotkey","name":"<symbolic hotkey, e.g. spotlight>"}
{"tool":"scroll","dy":<int>,"dx":<int>}  {"tool":"drag","x1":<int>,"y1":<int>,"x2":<int>,"y2":<int>}
{"tool":"move","x":<int>,"y":<int>}  {"tool":"inspect"}
{"tool":"done","answer":"<short final reply to the lane prompt>"}
Act only inside your lane's view when possible; gather context with read/click before answering. Finish with done.answer.`, lane.ID, lane.Name, lane.ScreenID, lane.Quadrant, lane.Rect.Width, lane.Rect.Height)
	var total Usage
	var finalText string
	var trace []string
	maxSteps := laneAgentMaxSteps
	if v := strings.TrimSpace(os.Getenv("SKY_LANE_AGENT_STEPS")); v != "" {
		if n, err := strconv.Atoi(v); err == nil && n > 0 && n <= 12 {
			maxSteps = n
		}
	}
	axTexts := manager.laneAXTexts(lane, screenSnap)
	for step := 0; step < maxSteps; step++ {
		if ctx.Err() != nil {
			break
		}
		frame, err := manager.frameFor(lane)
		if err != nil {
			return "", total, err
		}
		ocr := manager.laneOCR(frame)
		var text strings.Builder
		fmt.Fprintf(&text, "LANE: %s (%s) screen=%s quadrant=%d rect=%dx%d @%d,%d\n", lane.ID, lane.Name, lane.ScreenID, lane.Quadrant, lane.Rect.Width, lane.Rect.Height, lane.Rect.X, lane.Rect.Y)
		fmt.Fprintf(&text, "PROMPT: %s\n", prompt)
		if len(axTexts) > 0 {
			text.WriteString("Lane accessibility text (exact UI text in your lane):\n")
			for _, t := range axTexts {
				text.WriteString("- " + t + "\n")
			}
		}
		if len(ocr) > 0 {
			text.WriteString("Lane OCR text (lane-relative normalized coords nx,ny):\n")
			n := 0
			for _, it := range ocr {
				t := strings.TrimSpace(it.Text)
				if t == "" {
					continue
				}
				if len([]rune(t)) > 80 {
					t = string([]rune(t)[:80]) + "…"
				}
				fmt.Fprintf(&text, "- %s (%.2f,%.2f)\n", t, it.NX, it.NY)
				n++
				if n >= 30 {
					break
				}
			}
		}
		if len(trace) > 0 {
			text.WriteString("Actions this turn:\n" + strings.Join(trace, "\n") + "\n")
			text.WriteString("Do not repeat a completed action; answer with done when the prompt is satisfied.\n")
		}
		userContent := []map[string]any{
			{"type": "text", "text": text.String()},
			{"type": "image_url", "image_url": map[string]any{"url": "data:image/png;base64," + base64.StdEncoding.EncodeToString(frame)}},
		}
		messages := []chatMessage{{Role: "system", Content: system}}
		messages = append(messages, lane.history...)
		messages = append(messages, chatMessage{Role: "user", Content: userContent})
		reply, usage, err := manager.callGateway(ctx, lane.Model, messages)
		if err != nil {
			return "", total, err
		}
		addUsage(&total, usage)
		act := extractLaneJSON(reply)
		if act == nil {
			cleaned := strings.TrimSpace(reply)
			if cleaned != "" && !strings.Contains(cleaned, "DSML") {
				finalText = cleaned
				break
			}
			trace = append(trace, fmt.Sprintf("step %d: unparseable reply", step+1))
			continue
		}
		tool := strings.ToLower(strings.TrimSpace(fmt.Sprint(act["tool"])))
		if tool == "" {
			tool = strings.ToLower(strings.TrimSpace(fmt.Sprint(act["name"])))
		}
		if tool == "" || tool == "done" || tool == "finish" {
			if a, ok := act["answer"].(string); ok && strings.TrimSpace(a) != "" {
				finalText = strings.TrimSpace(a)
			} else if a, ok := act["reply"].(string); ok && strings.TrimSpace(a) != "" {
				finalText = strings.TrimSpace(a)
			}
			break
		}
		if tool == "read" || tool == "observe" {
			axTexts = manager.laneAXTexts(lane, screenSnap)
			trace = append(trace, fmt.Sprintf("step %d: refreshed lane view", step+1))
			continue
		}
		if tool == "open" {
			// "open" isn't a computer.commands primitive; use spotlight hotkey + type + return.
			app := strings.TrimSpace(fmt.Sprint(act["app"]))
			if app == "" || app == "<nil>" {
				trace = append(trace, fmt.Sprintf("step %d: open missing app", step+1))
				continue
			}
			for _, cmd := range []map[string]any{
				{"type": "computer.hotkey", "name": "spotlight"},
				{"type": "computer.text", "text": app},
				{"type": "computer.press", "key": "return"},
			} {
				res := manager.execLaneAction(ctx, lane, screenSnap, cmd)
				trace = append(trace, fmt.Sprintf("step %d: open %s -> %s", step+1, app, res))
				time.Sleep(120 * time.Millisecond)
			}
			time.Sleep(500 * time.Millisecond)
			continue
		}
		cmd, desc := laneToolToCommand(lane, screenSnap, act)
		if cmd == nil {
			trace = append(trace, fmt.Sprintf("step %d: unsupported tool %q", step+1, tool))
			continue
		}
		res := manager.execLaneAction(ctx, lane, screenSnap, cmd)
		trace = append(trace, fmt.Sprintf("step %d: %s -> %s (%s)", step+1, desc, res, tool))
		time.Sleep(120 * time.Millisecond)
	}
	if finalText == "" {
		if len(trace) > 0 {
			finalText = "Lane " + lane.ID + ": " + strings.Join(trace, "; ")
		} else {
			finalText = "Lane " + lane.ID + " finished with no reply."
		}
	}
	return finalText, total, nil
}
