package main

import (
	"bytes"
	"encoding/json"
	"fmt"
	"net/http"
	"os"
	"os/exec"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"time"
)

// Computer-use agent loop: observe screen (screenshot + OCR + windows),
// ask the model for the next tool action, execute it through the Skydive
// computer.commands protocol, observe again, until done.

type ocrItem struct {
	Text string  `json:"text"`
	NX   float64 `json:"nx"`
	NY   float64 `json:"ny"`
}

type screenObs struct {
	W       float64   `json:"w"`
	H       float64   `json:"h"`
	Items   []ocrItem `json:"items"`
	App     string    `json:"app"`
	Windows []string  `json:"windows"`
}

var screenSizeRE = regexp.MustCompile(`Screen\s+(\d+)\s*(?:×|x|X|\\u00d7)\s*(\d+)`)

// pictureSize returns the app's control-picture dimensions in points
// (parsed from the captured signaling context; fallback 1024x660).
func pictureSize() (int, int) {
	if data, err := os.ReadFile("/tmp/sky_last_signal.json"); err == nil {
		if m := screenSizeRE.FindSubmatch(data); len(m) == 3 {
			w, _ := strconv.Atoi(string(m[1]))
			h, _ := strconv.Atoi(string(m[2]))
			if w > 50 && h > 50 {
				return w, h
			}
		}
	}
	return 1024, 660
}

func observeScreen() screenObs {
	obs := screenObs{}
	shot := "/tmp/sky_cu.png"
	_ = os.Remove(shot)
	captured := false
	if os.Geteuid() == 0 {
		// faster + TCC-consistent: capture as the logged-in user
		if exec.Command("su", "stacc", "-c", "screencapture -x -t png /tmp/sky_cu.png").Run() == nil {
			if st, err := os.Stat(shot); err == nil && st.Size() > 1000 {
				captured = true
			}
		}
	} else {
		if exec.Command("screencapture", "-x", "-t", "png", shot).Run() == nil {
			if st, err := os.Stat(shot); err == nil && st.Size() > 1000 {
				captured = true
			}
		}
	}
	if !captured {
		// fallback: decode the latest frame from Skydive's own video stream
		captured = screenFrameFromVideo(shot)
	}
	if !captured {
		return obs
	}
	ocrBin := os.Getenv("SKY_OCR")
	if ocrBin == "" {
		home, _ := os.UserHomeDir()
		ocrBin = home + "/.unreal-agent/bin/skyocr"
	}
	out, err := exec.Command(ocrBin, shot).Output()
	if err != nil {
		return obs
	}
	_ = json.Unmarshal(out, &obs)
	return obs
}

func llmChatAt(base, model string, body []byte, timeout time.Duration) (string, error) {
	client := &http.Client{Timeout: timeout}
	resp, err := client.Post(base+"/chat/completions", "application/json", bytes.NewReader(body))
	if err != nil {
		return "", err
	}
	defer resp.Body.Close()
	var out struct {
		Choices []struct {
			Message struct {
				Content string `json:"content"`
			} `json:"message"`
		} `json:"choices"`
	}
	if json.NewDecoder(resp.Body).Decode(&out) != nil || len(out.Choices) == 0 {
		return "", fmt.Errorf("empty reply")
	}
	return strings.TrimSpace(out.Choices[0].Message.Content), nil
}

// chatRoute is one inference endpoint in the local/gateway fallback chain.
type chatRoute struct {
	Name      string
	Base      string
	Model     string
	Timeout   time.Duration
	MaxTokens int
}

func inferenceMode() string {
	if strings.EqualFold(strings.TrimSpace(skyCfg.InferenceMode), "remote") {
		return "remote"
	}
	return "local"
}

func localModelName() string {
	if v := strings.TrimSpace(os.Getenv("SKY_AGENT_MODEL")); v != "" {
		return v
	}
	return "staccs-qwen35-9b-ablit-qwencoin"
}

func localBaseURL() string {
	if v := strings.TrimSpace(os.Getenv("SKY_AGENT_BASE")); v != "" {
		return strings.TrimRight(v, "/")
	}
	return "http://127.0.0.1:8088/v1"
}

func gatewayModelName() string {
	if v := strings.TrimSpace(skyCfg.Model); v != "" {
		return v
	}
	return "deepseek-flash"
}

// orderedChatRoutes returns the inference chain for the configured
// inference_mode: "local" tries the local 9B llama-server first then the
// gateway (API/Responses API); "remote" tries the gateway first then local as
// a fallback. The gateway itself translates chat completions to the new
// Responses API or forwards to local/Ollama routes.
func orderedChatRoutes(maxTokens int, localTimeout, gatewayTimeout time.Duration) []chatRoute {
	local := chatRoute{
		Name: "local", Base: localBaseURL(), Model: localModelName(),
		Timeout: localTimeout, MaxTokens: min(maxTokens, 200),
	}
	gateway := chatRoute{
		Name: "gateway", Base: "http://" + skyCfg.Listen + "/v1", Model: gatewayModelName(),
		Timeout: gatewayTimeout, MaxTokens: maxTokens,
	}
	if inferenceMode() == "remote" {
		return []chatRoute{gateway, local}
	}
	return []chatRoute{local, gateway}
}

func chatCompletion(route chatRoute, system, user string, temperature float64) (string, error) {
	body, _ := json.Marshal(map[string]any{
		"model": route.Model,
		"messages": []map[string]string{
			{"role": "system", "content": system},
			{"role": "user", "content": user},
		},
		"temperature": temperature,
		"max_tokens":  route.MaxTokens,
	})
	return llmChatAt(route.Base, route.Model, body, route.Timeout)
}

func chatWithFallback(routes []chatRoute, system, user string, temperature float64) (string, error) {
	return chatWithFallbackMessages(routes, []map[string]string{
		{"role": "system", "content": system},
		{"role": "user", "content": user},
	}, temperature)
}

func chatCompletionMessages(route chatRoute, messages []map[string]string, temperature float64) (string, error) {
	body, _ := json.Marshal(map[string]any{
		"model":       route.Model,
		"messages":    messages,
		"temperature": temperature,
		"max_tokens":  route.MaxTokens,
	})
	return llmChatAt(route.Base, route.Model, body, route.Timeout)
}

func chatWithFallbackMessages(routes []chatRoute, messages []map[string]string, temperature float64) (string, error) {
	var lastErr error
	for _, route := range routes {
		reply, err := chatCompletionMessages(route, messages, temperature)
		if err == nil && strings.TrimSpace(reply) != "" {
			return strings.TrimSpace(reply), nil
		}
		if err == nil {
			err = fmt.Errorf("%s: empty reply", route.Name)
		}
		lastErr = err
	}
	if lastErr == nil {
		lastErr = fmt.Errorf("no inference routes configured")
	}
	return "", lastErr
}

// agentConversation is the single persistent context for the one agent on a
// lane (this Mac's engine). Every turn on the lane shares this context; there
// is exactly one agent and one context per lane.
type agentConversation struct {
	mu      sync.Mutex
	lane    string
	history []map[string]string
}

const agentHistoryMessages = 16

var agentConversations sync.Map

func voiceLaneID() string {
	if h := localHostShort(); h != "" {
		return h
	}
	return "this-mac"
}

func agentConvFor(lane string) *agentConversation {
	if v, ok := agentConversations.Load(lane); ok {
		return v.(*agentConversation)
	}
	c := &agentConversation{lane: lane}
	actual, _ := agentConversations.LoadOrStore(lane, c)
	return actual.(*agentConversation)
}

func (c *agentConversation) snapshot() []map[string]string {
	c.mu.Lock()
	defer c.mu.Unlock()
	return append([]map[string]string(nil), c.history...)
}

func (c *agentConversation) remember(prompt, answer string) {
	prompt = strings.TrimSpace(prompt)
	answer = strings.TrimSpace(answer)
	if prompt == "" || answer == "" {
		return
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	c.history = append(c.history,
		map[string]string{"role": "user", "content": prompt},
		map[string]string{"role": "assistant", "content": answer},
	)
	if len(c.history) > agentHistoryMessages {
		c.history = c.history[len(c.history)-agentHistoryMessages:]
	}
}

func (c *agentConversation) reset() {
	c.mu.Lock()
	c.history = nil
	c.mu.Unlock()
}

// agentLLMWithHistory sends the lane's persistent context + current task.
func agentLLMWithHistory(history []map[string]string, system, user string) (string, error) {
	msgs := []map[string]string{{"role": "system", "content": system}}
	msgs = append(msgs, history...)
	msgs = append(msgs, map[string]string{"role": "user", "content": user})
	return chatWithFallbackMessages(orderedChatRoutes(1100, 6*time.Second, 28*time.Second), msgs, 0.1)
}

// agentLLM is used for computer-use planning. Route order follows
// inference_mode (local-first in local mode, gateway-first in remote mode).
func agentLLM(system, user string) (string, error) {
	// 300 tokens was too small: reasoning consumed the budget and the JSON
	// tool call came back empty ("gateway: empty reply").
	return chatWithFallback(orderedChatRoutes(900, 6*time.Second, 18*time.Second), system, user, 0.1)
}

func looksLikeThoughts(s string) bool {
	if len([]rune(s)) > 260 {
		return true
	}
	low := strings.ToLower(s)
	for _, bad := range []string{"thinking process", "<think", "</think", "the user wants", "the user is asking", "the user asked", "i need to", "we need to", "let me ", "first, i", "step 1:", "dsml", "<｜", "```json"} {
		if strings.Contains(low, bad) {
			return true
		}
	}
	return false
}

func llmChat(system, user string) (string, error) {
	// DeepSeek reasoning models spend hidden reasoning tokens inside
	// max_tokens; a 300 cap can end with empty content.
	return chatWithFallback(orderedChatRoutes(700, 4*time.Second, 25*time.Second), system, user, 0.2)
}

func llmChatOld(system, user string) (string, error) {
	model := skyCfg.Model
	if strings.TrimSpace(model) == "" {
		model = "deepseek-flash"
	}
	body, _ := json.Marshal(map[string]any{
		"model": model,
		"messages": []map[string]string{
			{"role": "system", "content": system},
			{"role": "user", "content": user},
		},
		"temperature": 0.2,
		"max_tokens":  300,
	})
	client := &http.Client{Timeout: 30 * time.Second}
	resp, err := client.Post("http://"+skyCfg.Listen+"/v1/chat/completions", "application/json", bytes.NewReader(body))
	if err != nil {
		return "", err
	}
	defer resp.Body.Close()
	var out struct {
		Choices []struct {
			Message struct {
				Content string `json:"content"`
			} `json:"message"`
		} `json:"choices"`
	}
	if json.NewDecoder(resp.Body).Decode(&out) != nil || len(out.Choices) == 0 {
		return "", fmt.Errorf("empty reply")
	}
	return strings.TrimSpace(out.Choices[0].Message.Content), nil
}

var dsmlRE = regexp.MustCompile(`<[｜|][^>]*[｜|]>|<\|[^>]*\|>`)

// shortenSpoken trims a spoken answer at a sentence boundary so TTS and ink
// stay snappy.
func shortenSpoken(s string, maxRunes int) string {
	s = strings.TrimSpace(s)
	r := []rune(s)
	if len(r) <= maxRunes {
		return s
	}
	cut := string(r[:maxRunes])
	if i := strings.LastIndexAny(cut, ".!?"); i >= maxRunes/3 {
		return strings.TrimSpace(cut[:i+1])
	}
	if i := strings.LastIndex(cut, " "); i > 0 {
		return strings.TrimSpace(cut[:i]) + "."
	}
	return cut
}

func cleanAnswer(s string) string {
	s = dsmlRE.ReplaceAllString(s, " ")
	for _, tok := range []string{"**", "__", "`", "#"} {
		s = strings.ReplaceAll(s, tok, "")
	}
	s = strings.ReplaceAll(s, "\n", " ")
	s = strings.ReplaceAll(s, "\t", " ")
	s = strings.TrimSpace(strings.Join(strings.Fields(s), " "))
	return s
}

var (
	dsmlInvokeRE = regexp.MustCompile(`invoke\s+name="([^"]+)"`)
	dsmlParamRE  = regexp.MustCompile(`parameter\s+name="([^"]+)"[^>]*>([^<]*)`)
)

func extractActionJSON(reply string) map[string]any {
	s := strings.TrimSpace(reply)
	if i := strings.Index(s, "{"); i >= 0 {
		if j := strings.LastIndex(s, "}"); j > i {
			s = s[i : j+1]
		}
	}
	var m map[string]any
	if json.Unmarshal([]byte(s), &m) == nil {
		return m
	}
	// Some model routes fall back to DSML/function-call markup instead of the
	// requested JSON object; parse the invoke/parameter tags so tool calls still
	// work instead of dropping the turn.
	if inv := dsmlInvokeRE.FindStringSubmatch(reply); len(inv) == 2 {
		m = map[string]any{"tool": strings.TrimSpace(inv[1])}
		stringKeys := map[string]bool{"target": true, "app": true, "text": true, "answer": true, "key": true, "character": true, "name": true, "button": true, "shape": true, "color": true, "canvas_id": true, "title": true}
		for _, pm := range dsmlParamRE.FindAllStringSubmatch(reply, -1) {
			k, v := strings.TrimSpace(pm[1]), strings.TrimSpace(pm[2])
			if !stringKeys[k] {
				if n, err := strconv.ParseFloat(v, 64); err == nil {
					m[k] = n
					continue
				}
			}
			m[k] = v
		}
		return m
	}
	return nil
}

var agentVerbs = regexp.MustCompile(`(?i)\b(click|tap|type|write|press|draw|scroll|drag|move the mouse|move mouse|open|launch|select|focus|erase|clear|screenshot|inspect|look at|literally|do it|go ahead|use the tool|computer use|anything)\b`)

func looksLikeAction(prompt string) bool {
	return agentVerbs.MatchString(prompt)
}

// runComputerUse drives an observe -> decide -> act loop until the model says
// done (or maxSteps). It executes actions through sendScan and returns a
// concise answer for TTS/ink rendering plus a log summary.
// looksLikeToolJunk catches raw pseudo-tool-call/code/JSON text that a chat
// model may emit instead of a speakable answer (e.g. "computer = {...}").
func looksLikeToolJunk(s string) bool {
	low := strings.ToLower(s)
	for _, bad := range []string{`"action"`, `"actions"`, `"tool"`, `"keys"`, "computer.", "computer =", "computer.actions", "press_key", "type_text", "get_screen", "mouse_click", "key_press", "```", "dsml", "<｜"} {
		if strings.Contains(low, bad) {
			return true
		}
	}
	if strings.ContainsAny(s, "{}") {
		return true
	}
	return false
}

// looksLikeRefusal catches answers where the chat model wrongly claims it
// cannot control the computer/apps; such replies must never be spoken.
func looksLikeRefusal(s string) bool {
	low := strings.ToLower(s)
	for _, bad := range []string{"can't open", "can’t open", "cannot open", "can't launch", "can’t launch", "cannot launch", "can't close", "can’t close", "cannot close", "can't control", "can’t control", "cannot control", "can't directly", "can’t directly", "cannot directly", "don't have the ability", "do not have the ability", "not able to", "can't see your screen", "can’t see your screen"} {
		if strings.Contains(low, bad) {
			return true
		}
	}
	return false
}

// normalizeOpenURL validates/expands user/model URLs for the open tool.
func normalizeOpenURL(raw string) string {
	u := strings.TrimSpace(raw)
	if u == "" || strings.ContainsAny(u, " \t\n") {
		return ""
	}
	low := strings.ToLower(u)
	if strings.HasPrefix(low, "http://") || strings.HasPrefix(low, "https://") {
		return u
	}
	if strings.Contains(low, ".") && !strings.Contains(low, " ") {
		return "https://" + u
	}
	return ""
}

func runComputerUse(goal string, sendScan func(name string, cmd any, stale ...bool), maxSteps int) (string, string) {
	return runComputerUseLane(voiceLaneID(), goal, sendScan, maxSteps)
}

func runComputerUseLane(lane, goal string, sendScan func(name string, cmd any, stale ...bool), maxSteps int) (string, string) {
	return runComputerUseLaneCtx(lane, goal, sendScan, maxSteps, nil)
}

// runComputerUseLaneCtx is runComputerUseLane with an optional cancellation
// check (e.g. a newer phone utterance superseded this one).
func runComputerUseLaneCtx(lane, goal string, sendScan func(name string, cmd any, stale ...bool), maxSteps int, shouldStop func() bool) (string, string) {
	if maxSteps <= 0 {
		maxSteps = 3
	}
	deadline := time.Now().Add(75 * time.Second)
	picW, picH := pictureSize()
	conv := agentConvFor(lane)
	historyMsgs := conv.snapshot()
	home := skyHome
	if home == "" {
		home, _ = os.UserHomeDir()
	}
	system := fmt.Sprintf(`You are the single computer-use agent for the %q lane on this Mac, with one persistent conversation context. You are self-aware: SELF-STATE in each observation describes your own voice/model pipeline, lanes, lane views and peers, so use it when asked about your own setup. You drive everything yourself: inspect the visible space, read windows, open/switch apps, click, type and scroll to gather real context before answering. Never ask the user what is on screen or which apps they mean — go look, click around and gather it. You can also read the other Mac's lane-wise views in the observation, and use the read tool to inspect a specific app/window on this Mac or the other Mac.
Reply with ONE JSON object only, no prose, no tool-call/DSML markup, no <|...|> tokens. Never output anything except the JSON object. Available tools:
{"tool":"read","target":"<app or window name, e.g. Terminal, OpenCode, Brave Browser>"}
{"tool":"open","app":"<app name>","url":"<optional http(s) URL to open in that app/new tab>"}
{"tool":"open","app":"<app name to bring to the foreground on this Mac, e.g. Terminal>"}
{"tool":"click","x":<int>,"y":<int>,"button":"left|right|middle","count":1}
{"tool":"type","text":"<literal text to type into the focused element>"}
{"tool":"press","key":"<single character or return|tab|space|escape>"}
{"tool":"hotkey","name":"<system symbolic hotkey only: spotlight, mission_control, show_desktop, screenshot; NOT cmd+t/cmd+l — use open with url for tabs>"}
{"tool":"scroll","dy":120,"dx":0} {"tool":"drag","x1":<int>,"y1":<int>,"x2":<int>,"y2":<int>,"button":"left"}
{"tool":"move","x":<int>,"y":<int>,"relative":<optional true for signed offsets>}
{"tool":"sleep","ms":300}
{"tool":"draw","shape":"box|circle|heart|line|triangle","color":"red|green|blue|yellow|cyan|magenta|white|#rrggbb","x":<int>,"y":<int>,"w":<int>,"h":<int>,"size":4..9}
{"tool":"ink","points":["x,y","x,y",...],"color":"red","size":6}
{"tool":"drawtext","text":"<short text>"}
{"tool":"erase"} {"tool":"clear"} {"tool":"inspect"}
{"tool":"label","x":<int>,"y":<int>,"text":"<short>"} {"tool":"fill","color":"red"}
{"tool":"angle","degrees":<int -360..360>}
{"tool":"polyline","points":["x,y","x,y",...],"color":"red","width":6}
{"tool":"canvas","canvas_id":"<id>","title":"<title>","origin":[<x>,<y>]}
{"tool":"done","answer":"<one short spoken sentence, max 20 words>"}
Coordinates are picture pixels (0..%d, 0..%d) on this Mac; use OCR centers when clicking text. One action per step. The lane-wise views below already organize both Macs' visible space into quadrant lanes with apps and visible text; answer directly from them when they contain the answer. Be fast: use at most 2 read calls per turn and never re-read the same app/window; keep the whole turn under 5 steps. Never claim you cannot control the computer or apps. Only output the JSON object for the NEXT single action; finish with {"tool":"done","answer":"<short result>"}.`, lane, picW, picH)
	history := []string{}
	var finalAnswers []string
	lastTool := ""
	for step := 0; step < maxSteps; step++ {
		if shouldStop != nil && shouldStop() {
			history = append(history, "superseded")
			return "", "superseded"
		}
		if time.Now().After(deadline) {
			history = append(history, "time budget reached")
			break
		}
		// Fan out screenshot+OCR, window list, and AX tree concurrently: each
		// agent step used to spend ~2.5s serialized before the model call.
		var obs screenObs
		var lw skyWindowsInfo
		var axRes skyAXResult
		var stepWG sync.WaitGroup
		stepWG.Add(3)
		go func() { defer stepWG.Done(); obs = observeScreen() }()
		go func() { defer stepWG.Done(); lw = getSkyWindowsLocal() }()
		go func() { defer stepWG.Done(); axRes = runSkyAXLocal() }()
		stepWG.Wait()
		var sb strings.Builder
		fmt.Fprintf(&sb, "LANE: %s\nGOAL: %s\n", lane, goal)
		sb.WriteString(selfAwarenessText() + "\n")
		if laneViews := laneViewsSummary(8); laneViews != "" {
			sb.WriteString(laneViews)
		}
		if obs.App != "" {
			fmt.Fprintf(&sb, "Frontmost app on this Mac: %s\n", obs.App)
		}
		if apps := crowdApps(lw, 8); len(apps) > 0 {
			fmt.Fprintf(&sb, "Visible apps on this Mac: %s\n", strings.Join(apps, ", "))
		}
		if len(obs.Windows) > 0 {
			wl := strings.Join(obs.Windows, " | ")
			fmt.Fprintf(&sb, "Windows: %s\n", wl[:min(len(wl), 400)])
		}
		if len(axRes.Apps) > 0 {
			if lines := axClickableLines(axRes, picW, picH, 35); len(lines) > 0 {
				sb.WriteString("Clickable accessibility elements on this Mac (picture x,y: label [role]) — prefer these exact coords for tabs/buttons/links:\n")
				for _, ln := range lines {
					sb.WriteString(ln + "\n")
				}
			}
		}
		fmt.Fprintf(&sb, "This Mac OCR items (picture x,y: text):\n")
		n := 0
		for _, it := range obs.Items {
			txt := strings.TrimSpace(it.Text)
			if txt == "" {
				continue
			}
			x := int(it.NX * float64(picW))
			y := int(it.NY * float64(picH))
			fmt.Fprintf(&sb, "%d,%d: %s\n", clampInt(x, 0, picW-1), clampInt(y, 0, picH-1), truncRunes(txt, 60))
			n++
			if n >= 45 {
				break
			}
		}
		if len(history) > 0 {
			fmt.Fprintf(&sb, "Actions so far this turn:\n%s\n", strings.Join(history, "\n"))
			fmt.Fprintf(&sb, "Do NOT repeat an action already listed. Gather missing context with read/open/click if needed; otherwise finish with {\"tool\":\"done\",\"answer\":\"<one short spoken sentence, max 20 words>\"}.\n")
		} else if len(historyMsgs) > 0 {
			sb.WriteString("Use the earlier conversation context for follow-ups, but verify current visible state when relevant.\n")
		}
		reply, err := agentLLMWithHistory(historyMsgs, system, sb.String())
		_ = reply
		if err != nil {
			history = append(history, "model error: "+err.Error())
			break
		}
		act := extractActionJSON(reply)
		if act == nil {
			// model answered in prose instead of a tool call: treat as final answer
			cleaned := cleanAnswer(reply)
			if cleaned != "" && !looksLikeToolJunk(cleaned) && !strings.Contains(reply, "{") && !strings.Contains(reply, "DSML") && !strings.Contains(reply, "｜") && !looksLikeThoughts(cleaned) {
				finalAnswers = append(finalAnswers, cleaned)
				history = append(history, "final answer (prose)")
			} else {
				history = append(history, fmt.Sprintf("step %d: unparseable reply %q", step+1, truncRunes(reply, 80)))
			}
			break
		}
		tool, _ := act["tool"].(string)
		tool = strings.ToLower(strings.TrimSpace(tool))
		logf(`{"agent_step":true,"lane":%q,"step":%d,"tool":%q,"goal":%q}`, lane, step+1, tool, truncRunes(goal, 80))
		if tool == "" || tool == "done" || tool == "finish" {
			if a, _ := act["answer"].(string); strings.TrimSpace(a) != "" {
				finalAnswers = append(finalAnswers, strings.TrimSpace(a))
			}
			break
		}
		readCount := 0
		for _, h := range history {
			if strings.HasPrefix(h, "step ") && strings.Contains(h, ": read ") {
				readCount++
			}
		}
		if readCount >= 2 && (tool == "read" || tool == "look") {
			history = append(history, fmt.Sprintf("step %d: read skipped (already read 2 windows this turn; answer from lane views)", step+1))
			continue
		}
		switch tool {
		case "read", "look":
			target, _ := act["target"].(string)
			if strings.TrimSpace(target) == "" {
				target, _ = act["app"].(string)
			}
			res := agentReadTarget(home, target)
			history = append(history, fmt.Sprintf("step %d: read %q -> %s", step+1, target, res))
			lastTool = tool
			continue
		case "open", "focus", "launch":
			app, _ := act["app"].(string)
			if strings.TrimSpace(app) == "" {
				app, _ = act["target"].(string)
			}
			app = strings.TrimSpace(app)
			rawURL, _ := act["url"].(string)
			if strings.TrimSpace(rawURL) == "" && (strings.HasPrefix(strings.ToLower(app), "http://") || strings.HasPrefix(strings.ToLower(app), "https://")) {
				rawURL, app = app, ""
			}
			if u := normalizeOpenURL(rawURL); u != "" {
				openName := app
				if openName != "" {
					if resolved, _, _, ok := resolveAppTarget(openName, 0, 0); ok {
						openName = resolved
					}
				}
				var out []byte
				var oerr error
				if openName != "" {
					out, oerr = exec.Command("open", "-a", openName, u).CombinedOutput()
				} else {
					out, oerr = exec.Command("open", u).CombinedOutput()
				}
				if oerr != nil {
					history = append(history, fmt.Sprintf("step %d: open %s in %q failed: %s", step+1, u, openName, truncRunes(strings.TrimSpace(string(out)), 100)))
				} else {
					history = append(history, fmt.Sprintf("step %d: opened %s%s on this Mac", step+1, u, map[bool]string{true: " in " + openName, false: ""}[openName != ""]))
					time.Sleep(900 * time.Millisecond)
				}
				lastTool = tool
				continue
			}
			if app == "" {
				history = append(history, fmt.Sprintf("step %d: open missing app name", step+1))
				continue
			}
			openName := app
			if resolved, _, _, ok := resolveAppTarget(app, 0, 0); ok {
				openName = resolved
			}
			out, oerr := exec.Command("open", "-a", openName).CombinedOutput()
			if oerr != nil {
				history = append(history, fmt.Sprintf("step %d: open %q failed: %s", step+1, app, truncRunes(strings.TrimSpace(string(out)), 100)))
			} else {
				history = append(history, fmt.Sprintf("step %d: opened %s on this Mac", step+1, openName))
				time.Sleep(650 * time.Millisecond)
			}
			lastTool = tool
			continue
		}
		if tool == lastTool && (tool == "draw" || tool == "ink" || tool == "drawtext") {
			// model is looping on the same draw action; treat the goal as done
			break
		}
		lastTool = tool
		name := fmt.Sprintf("agent_%s%d", tool, step+1)
		cmd, desc := actionToCommand(tool, act, picW, picH)
		if cmd == nil {
			history = append(history, fmt.Sprintf("step %d: unsupported tool %s", step+1, tool))
			continue
		}
		sendScan(name, cmd)
		// action narrations are NOT user-facing answers; only an explicit
		// done/prose reply counts. This prevents "Inspecting." from being
		// spoken when the model fails right after the first step.
		history = append(history, fmt.Sprintf("step %d: %s -> %s", step+1, tool, desc))
		if tool == "sleep" {
			time.Sleep(50 * time.Millisecond)
		} else {
			time.Sleep(90 * time.Millisecond)
		}
	}
	joined := cleanAnswer(strings.Join(finalAnswers, " "))
	if joined == "" && len(history) > 0 {
		// Model stopped without a done answer; synthesize one from the context
		// it gathered instead of falling back to a blind/refusal answer.
		sys := "You are divebar, a concise voice assistant. Using the lane views and gathered actions, answer the user in ONE short spoken sentence (max 20 words). No markdown, no tool calls."
		user := fmt.Sprintf("Goal: %s\nLane-wise views:\n%s\nGathered context:\n%s", goal, laneViewsSummary(8), strings.Join(history, "\n"))
		if ca, err := llmChat(sys, user); err == nil {
			ca = cleanAnswer(ca)
			if ca != "" && !looksLikeToolJunk(ca) && !looksLikeRefusal(ca) && !looksLikeThoughts(ca) && !strings.Contains(ca, "DSML") {
				joined = ca
			}
		}
	}
	if shouldStop != nil && shouldStop() {
		return "", "superseded"
	}
	if joined == "" || looksLikeToolJunk(joined) || len([]rune(joined)) > 420 || strings.Contains(joined, "DSML") || strings.Contains(joined, "｜") || looksLikeThoughts(joined) {
		return "", strings.Join(history, " ; ")
	}
	conv.remember(goal, joined)
	return joined, strings.Join(history, " ; ")
}

func actionToCommand(tool string, act map[string]any, picW, picH int) (any, string) {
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
	switch tool {
	case "click":
		x := clampInt(num("x", picW/2), 2, picW-3)
		y := clampInt(num("y", picH/2), 2, picH-3)
		button := strings.ToLower(str("button"))
		if button != "right" && button != "middle" {
			button = "left"
		}
		cmd := map[string]any{"type": "computer.click", "x": x, "y": y, "button": button}
		count := num("count", 1)
		if count > 1 {
			cmd["count"] = count
		}
		return cmd, fmt.Sprintf("Clicked %s at %d,%d.", button, x, y)
	case "type":
		txt := str("text")
		if txt == "" {
			return nil, ""
		}
		return map[string]any{"type": "computer.text", "text": txt}, "Typed it."
	case "press":
		key := strings.ToLower(strings.TrimSpace(str("key")))
		if key == "" {
			key = strings.ToLower(strings.TrimSpace(str("character")))
		}
		if key == "" {
			return nil, ""
		}
		if len([]rune(key)) == 1 {
			return map[string]any{"type": "computer.press", "character": key}, "Pressed " + key + "."
		}
		if key == "enter" {
			key = "return"
		}
		return map[string]any{"type": "computer.press", "key": key}, "Pressed " + key + "."
	case "sleep":
		ms := num("ms", 300)
		if ms < 50 {
			ms = 50
		}
		if ms > 5000 {
			ms = 5000
		}
		return map[string]any{"type": "computer.sleep", "ms": ms}, fmt.Sprintf("Slept %dms.", ms)
	case "inspect":
		return map[string]any{"type": "computer.inspect"}, "Inspecting."
	case "clear":
		return map[string]any{"type": "computer.annotations.clear"}, "Cleared."
	case "release":
		return map[string]any{"type": "computer.release"}, "Released holds."
	case "stop":
		return map[string]any{"type": "computer.stop"}, "Stopped."
	case "hangup":
		return map[string]any{"type": "computer.hangup"}, "Hung up."
	case "canvaslist", "canvas.list", "canvases":
		return map[string]any{"type": "computer.canvas.list"}, "Listed canvases."
	case "confirmcancel", "confirm.cancel":
		return map[string]any{"type": "computer.confirm.cancel"}, "Cancelled review."
	case "wait":
		ts, ok := act["timestamp"].(float64)
		if !ok || ts < 0 {
			return nil, ""
		}
		return map[string]any{"type": "computer.wait", "timestamp": ts}, fmt.Sprintf("Waited until %.3f.", ts)
	case "task.activate", "taskactivate":
		id := num("task_id", 0)
		if id <= 0 {
			return nil, ""
		}
		return map[string]any{"type": "computer.task.activate", "task_id": id}, fmt.Sprintf("Activated task %d.", id)
	case "task.dismiss", "taskdismiss":
		id := num("task_id", 0)
		if id <= 0 {
			return nil, ""
		}
		return map[string]any{"type": "computer.task.dismiss", "task_id": id}, fmt.Sprintf("Dismissed task %d.", id)
	case "task.finish", "taskfinish":
		id := num("task_id", 0)
		if id <= 0 {
			return nil, ""
		}
		return map[string]any{"type": "computer.task.finish", "task_id": id}, fmt.Sprintf("Finished task %d.", id)
	case "erase":
		return map[string]any{"type": "computer.ink", "tool": "eraser", "points": []string{"200,200", "800,500"}}, "Erased."
	case "draw":
		shape := strings.ToLower(str("shape"))
		if shape == "" {
			shape = "box"
		}
		color := parseColor(strings.ToLower(str("color")), str("color"))
		bw := num("w", num("width", 280))
		bh := num("h", num("height", 220))
		bx := clampInt(num("x", (picW-bw)/2), 4, picW-20)
		by := clampInt(num("y", (picH-bh)/2), 4, picH-20)
		sz := num("size", 7)
		if sz < 4 {
			sz = 4
		} else if sz > 9 {
			sz = 9
		}
		return map[string]any{"type": "computer.ink", "tool": "pen", "color": color, "size": sz, "points": shapePointsAt(shape, bx, by, bw, bh)},
			fmt.Sprintf("Drew a %s at %d,%d.", shape, bx, by)
	case "ink":
		if ps, ok := act["points"].([]any); ok {
			pts := []string{}
			for _, v := range ps {
				if sv, ok := v.(string); ok {
					pts = append(pts, sv)
				}
			}
			if len(pts) >= 2 {
				sz := num("size", 7)
				if sz < 4 {
					sz = 4
				} else if sz > 9 {
					sz = 9
				}
				return map[string]any{"type": "computer.ink", "tool": "pen", "color": parseColor(strings.ToLower(str("color")), str("color")), "size": sz, "points": pts}, "Inked."
			}
		}
		return nil, ""
	case "scroll":
		dy := num("dy", 0)
		dx := num("dx", 0)
		if dy == 0 && dx == 0 {
			dy = 120
		}
		cmd := map[string]any{"type": "computer.scroll", "dy": dy, "dx": dx}
		if x, ok := act["x"].(float64); ok {
			cmd["x"] = int(x)
		}
		if y, ok := act["y"].(float64); ok {
			cmd["y"] = int(y)
		}
		return cmd, fmt.Sprintf("Scrolled dy=%d dx=%d.", dy, dx)
	case "drag":
		x1, y1 := clampInt(num("x1", picW/4), 2, picW-3), clampInt(num("y1", picH/3), 2, picH-3)
		x2, y2 := clampInt(num("x2", picW/2), 2, picW-3), clampInt(num("y2", picH/2), 2, picH-3)
		button := strings.ToLower(str("button"))
		if button != "right" && button != "middle" {
			button = "left"
		}
		return map[string]any{"type": "computer.drag", "from": []int{x1, y1}, "to": []int{x2, y2}, "button": button},
			fmt.Sprintf("Dragged %d,%d to %d,%d.", x1, y1, x2, y2)
	case "label":
		x, y := clampInt(num("x", picW/2), 2, picW-3), clampInt(num("y", picH/2), 2, picH-3)
		txt := str("text")
		if txt == "" {
			return nil, ""
		}
		return map[string]any{"type": "computer.label", "at": []int{x, y}, "text": txt, "style": map[string]any{"color": "#00e5ff", "width": 6}},
			"Labeled it."
	case "fill":
		return map[string]any{"type": "computer.fill", "from": []int{60, 60}, "to": []int{picW - 60, picH - 60}, "style": map[string]any{"fill": parseColor(strings.ToLower(str("color")), str("color"))}, "drawing_id": "agentfill"},
			"Filled."
	case "angle":
		degrees := num("degrees", 30)
		if degrees < -360 {
			degrees = -360
		}
		if degrees > 360 {
			degrees = 360
		}
		return map[string]any{"type": "computer.angle", "degrees": degrees},
			fmt.Sprintf("Angled cursor %d degrees.", degrees)
	case "move":
		// Live-verified: x/y are nested coordinate objects, not flat numbers:
		// {"x":{"absolute":500},"y":{"absolute":300}} or {"relative":+10}.
		x := num("x", picW/2)
		y := num("y", picH/2)
		rel, _ := act["relative"].(bool)
		var xObj, yObj map[string]any
		if rel {
			xObj = map[string]any{"relative": x}
			yObj = map[string]any{"relative": y}
		} else {
			x = clampInt(x, 0, picW-1)
			y = clampInt(y, 0, picH-1)
			xObj = map[string]any{"absolute": x}
			yObj = map[string]any{"absolute": y}
		}
		cmd := map[string]any{"type": "computer.move", "x": xObj, "y": yObj}
		return cmd, fmt.Sprintf("Moved cursor to %d,%d.", x, y)
	case "hotkey":
		// cu subcommands carry the command name in "name" and the symbolic
		// hotkey in "key"; generic act payloads may use either field.
		name := strings.ToLower(strings.TrimSpace(str("key")))
		if name == "" {
			name = strings.ToLower(strings.TrimSpace(str("name")))
		}
		if _, ok := symbolicHotkeys[name]; !ok {
			return nil, ""
		}
		return map[string]any{"type": "computer.hotkey", "name": name}, "Pressed hotkey " + name + "."
	case "polyline":
		// Live-verified: legacy polyline points are [[x,y], ...], unlike ink
		// points which are "x,y" strings; style{color,width} + drawing_id ok.
		pts := pointPairs(act["points"])
		if len(pts) < 2 {
			return nil, ""
		}
		cmd := map[string]any{"type": "computer.polyline", "points": pts}
		style := map[string]any{}
		if c := strings.TrimSpace(str("color")); c != "" {
			style["color"] = parseColor(strings.ToLower(c), c)
		}
		if w := num("width", 0); w > 0 {
			style["width"] = w
		}
		if len(style) > 0 {
			cmd["style"] = style
		}
		drawingID := strings.TrimSpace(str("drawing_id"))
		if drawingID == "" {
			drawingID = "polyline1"
		}
		cmd["drawing_id"] = drawingID
		return cmd, fmt.Sprintf("Drew polyline (%d points).", len(pts))
	case "canvas":
		// Live-verified: canvas requires canvas_id + title + origin + size.
		canvasID := strings.TrimSpace(str("canvas_id"))
		if canvasID == "" {
			canvasID = strings.TrimSpace(str("id"))
		}
		if canvasID == "" {
			return nil, ""
		}
		title := strings.TrimSpace(str("title"))
		if title == "" {
			title = "Canvas"
		}
		origin := intPoint(act["origin"])
		if origin == nil {
			origin = []int{60, 60}
		}
		size := intPoint(act["size"])
		if size == nil {
			w, h := num("w", num("width", 400)), num("h", num("height", 300))
			if w < 80 {
				w = 80
			}
			if h < 80 {
				h = 80
			}
			size = []int{w, h}
		}
		cmd := map[string]any{"type": "computer.canvas", "canvas_id": canvasID, "title": title, "origin": origin, "size": size}
		if action := strings.TrimSpace(str("action")); action != "" {
			cmd["action"] = action
		}
		return cmd, "Canvas " + canvasID + "."
	case "drawtext":
		txt := str("text")
		if txt == "" {
			return nil, ""
		}
		color := parseColor(strings.ToLower(str("color")), str("color"))
		x := clampInt(num("x", 120), 4, picW-60)
		y := clampInt(num("y", 260), 20, picH-20)
		return map[string]any{"type": "computer.ink", "tool": "text1", "color": color, "size": 28, "points": []string{fmt.Sprintf("%d,%d", x, y)}, "text": txt},
			fmt.Sprintf("Drew text at %d,%d.", x, y)
	}
	return nil, ""
}

// symbolicHotkeys are the symbolic hotkey names extracted from the Skydive
// binary (SkydiveSupport.SymbolicHotKey / SkydiveSettings symbolic_hotkeys).
var symbolicHotkeys = map[string]bool{
	"spotlight_window": true, "next_input_source": true, "previous_input_source": true,
	"toggle_voice_over": true, "focus_status_items": true, "toggle_dock_autohide": true,
	"character_viewer": true, "application_windows": true, "screenshot_region_to_clipboard": true,
	"screenshot_region": true, "screenshot_to_clipboard": true, "focus_application_window": true,
	"decrease_contrast": true, "increase_contrast": true, "toggle_zoom_smoothing": true,
	"focus_next_control": true, "toggle_full_keyboard_access": true, "focus_floating_window": true,
	"focus_next_window": true, "focus_menu_bar": true, "focus_dock": true, "focus_toolbar": true,
	"toggle_zoom": true, "zoom_in": true, "zoom_out": true, "invert_screen": true, "screenshot": true,
	"mission_control": true, "show_desktop": true, "spotlight": true, "look_up_word": true,
	"space_left": true, "space_right": true, "help": true,
}

func stringList(v any) []string {
	switch vals := v.(type) {
	case []string:
		out := make([]string, 0, len(vals))
		for _, s := range vals {
			if strings.TrimSpace(s) != "" {
				out = append(out, strings.TrimSpace(s))
			}
		}
		return out
	case []any:
		out := make([]string, 0, len(vals))
		for _, item := range vals {
			if s, ok := item.(string); ok && strings.TrimSpace(s) != "" {
				out = append(out, strings.TrimSpace(s))
			}
		}
		return out
	}
	return nil
}

// pointPairs accepts [[x,y], ...] or ["x,y", ...] and returns integer pairs.
func pointPairs(v any) [][]int {
	vals, ok := v.([]any)
	if !ok {
		if ss, ok := v.([]string); ok {
			out := make([][]int, 0, len(ss))
			for _, s := range ss {
				var x, y int
				if _, err := fmt.Sscanf(strings.TrimSpace(s), "%d,%d", &x, &y); err == nil {
					out = append(out, []int{x, y})
				}
			}
			return out
		}
		return nil
	}
	out := make([][]int, 0, len(vals))
	for _, item := range vals {
		switch p := item.(type) {
		case []any:
			if len(p) >= 2 {
				x, ok1 := p[0].(float64)
				y, ok2 := p[1].(float64)
				if ok1 && ok2 {
					out = append(out, []int{int(x), int(y)})
				}
			}
		case []int:
			if len(p) >= 2 {
				out = append(out, []int{p[0], p[1]})
			}
		case string:
			var x, y int
			if _, err := fmt.Sscanf(strings.TrimSpace(p), "%d,%d", &x, &y); err == nil {
				out = append(out, []int{x, y})
			}
		}
	}
	return out
}

func intPoint(v any) []int {
	switch vals := v.(type) {
	case []int:
		if len(vals) >= 2 {
			return []int{vals[0], vals[1]}
		}
	case []any:
		if len(vals) >= 2 {
			x, ok1 := vals[0].(float64)
			y, ok2 := vals[1].(float64)
			if ok1 && ok2 {
				return []int{int(x), int(y)}
			}
		}
	}
	return nil
}

func clampInt(v, lo, hi int) int {
	if v < lo {
		return lo
	}
	if v > hi {
		return hi
	}
	return v
}

func truncRunes(s string, n int) string {
	r := []rune(s)
	if len(r) <= n {
		return s
	}
	return string(r[:n])
}
