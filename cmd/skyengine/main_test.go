package main

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/unreallabsai/unreal-agent/internal/settings"
)

func TestWhisperModelCandidatesOrder(t *testing.T) {
	home := t.TempDir()
	models := filepath.Join(home, "fullstacc-factory", "models")
	if err := os.MkdirAll(models, 0o755); err != nil {
		t.Fatal(err)
	}
	large := filepath.Join(models, "ggml-large-v3-turbo-q5_0.bin")
	small := filepath.Join(models, "ggml-small.en.bin")
	if err := os.WriteFile(large, []byte("large"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(small, []byte("small"), 0o600); err != nil {
		t.Fatal(err)
	}
	oldHome, oldCfg := skyHome, skyCfg
	defer func() { skyHome, skyCfg = oldHome, oldCfg }()
	skyHome = home
	skyCfg = settings.Settings{}

	t.Setenv("SKY_WHISPER_MODEL", "")
	got := whisperModelPath()
	if got != large {
		t.Fatalf("fallback should prefer large-v3-turbo, got %q", got)
	}

	skyCfg.WhisperModel = "~/custom-model.bin"
	if got := whisperModelCandidates()[0]; got != filepath.Join(home, "custom-model.bin") {
		t.Fatalf("config model should expand ~, got %q", got)
	}

	if err := os.Remove(large); err != nil {
		t.Fatal(err)
	}
	if got := whisperModelPath(); got != small {
		t.Fatalf("missing large model should fall back to small.en, got %q", got)
	}

	envPath := filepath.Join(home, "env.bin")
	if err := os.WriteFile(envPath, []byte("env"), 0o600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("SKY_WHISPER_MODEL", envPath)
	if got := whisperModelPath(); got != envPath {
		t.Fatalf("env model should win, got %q", got)
	}
}

func TestInkMirrorQueuePreservesOrder(t *testing.T) {
	var mu sync.Mutex
	var got []string
	done := make(chan struct{}, 3)
	oldSender := sendInkMirrorSSH
	defer func() {
		sendInkMirrorSSH = oldSender
		inkMirrorMu.Lock()
		inkMirrorQueues = map[string]*inkMirrorQueue{}
		inkMirrorMu.Unlock()
	}()
	sendInkMirrorSSH = func(host string, data []byte) {
		mu.Lock()
		got = append(got, host+":"+string(data))
		n := len(got)
		mu.Unlock()
		done <- struct{}{}
		_ = n
	}

	q := inkQueueFor("mac1")
	for _, s := range []string{"ink1", "ink2", "clear"} {
		q.push([]byte(s))
	}
	for i := 0; i < 3; i++ {
		select {
		case <-done:
		case <-time.After(2 * time.Second):
			t.Fatal("timed out waiting for mirror worker")
		}
	}
	mu.Lock()
	defer mu.Unlock()
	want := []string{"mac1:ink1", "mac1:ink2", "mac1:clear"}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("queue order = %v, want %v", got, want)
	}
}

func TestOrderedChatRoutesRespectInferenceMode(t *testing.T) {
	oldCfg := skyCfg
	defer func() { skyCfg = oldCfg }()
	skyCfg = settings.Settings{Listen: "127.0.0.1:8484", Model: "deepseek-flash"}
	t.Setenv("SKY_AGENT_BASE", "http://127.0.0.1:9999/v1")
	t.Setenv("SKY_AGENT_MODEL", "local-test")

	skyCfg.InferenceMode = "local"
	routes := orderedChatRoutes(300, time.Second, 2*time.Second)
	if len(routes) != 2 || routes[0].Name != "local" || routes[1].Name != "gateway" {
		t.Fatalf("local mode order = %+v", routes)
	}
	if routes[0].Base != "http://127.0.0.1:9999/v1" || routes[0].Model != "local-test" || routes[0].MaxTokens != 200 {
		t.Fatalf("local route = %+v", routes[0])
	}
	if routes[1].Base != "http://127.0.0.1:8484/v1" || routes[1].Model != "deepseek-flash" || routes[1].MaxTokens != 300 {
		t.Fatalf("gateway route = %+v", routes[1])
	}

	skyCfg.InferenceMode = "remote"
	routes = orderedChatRoutes(300, time.Second, 2*time.Second)
	if len(routes) != 2 || routes[0].Name != "gateway" || routes[1].Name != "local" {
		t.Fatalf("remote mode order = %+v", routes)
	}
}

func TestActionToCommandFullWireAlphabet(t *testing.T) {
	cases := []struct {
		tool string
		act  map[string]any
		want string
	}{
		{"release", map[string]any{}, "computer.release"},
		{"stop", map[string]any{}, "computer.stop"},
		{"hangup", map[string]any{}, "computer.hangup"},
		{"canvaslist", map[string]any{}, "computer.canvas.list"},
		{"confirmcancel", map[string]any{}, "computer.confirm.cancel"},
		{"wait", map[string]any{"timestamp": float64(1234.5)}, "computer.wait"},
		{"angle", map[string]any{"degrees": float64(45)}, "computer.angle"},
		{"task.activate", map[string]any{"task_id": float64(7)}, "computer.task.activate"},
		{"task.dismiss", map[string]any{"task_id": float64(8)}, "computer.task.dismiss"},
		{"task.finish", map[string]any{"task_id": float64(9)}, "computer.task.finish"},
		{"move", map[string]any{"x": float64(500), "y": float64(300)}, "computer.move"},
		{"hotkey", map[string]any{"key": "spotlight"}, "computer.hotkey"},
		{"polyline", map[string]any{"points": []any{"100,100", "200,200"}, "color": "red", "width": float64(6)}, "computer.polyline"},
		{"canvas", map[string]any{"canvas_id": "c1", "title": "Scratch", "origin": []any{float64(100), float64(80)}}, "computer.canvas"},
	}
	for _, c := range cases {
		cmd, desc := actionToCommand(c.tool, c.act, 1024, 660)
		m, ok := cmd.(map[string]any)
		if !ok || m["type"] != c.want || desc == "" {
			t.Errorf("actionToCommand(%s) = %#v %q, want type %s", c.tool, cmd, desc, c.want)
		}
	}
	if cmd, _ := actionToCommand("wait", map[string]any{}, 1024, 660); cmd != nil {
		t.Fatalf("wait without timestamp should be rejected, got %#v", cmd)
	}
	if cmd, _ := actionToCommand("task.finish", map[string]any{"task_id": float64(0)}, 1024, 660); cmd != nil {
		t.Fatalf("task without positive id should be rejected, got %#v", cmd)
	}
	cmd, _ := actionToCommand("wait", map[string]any{"timestamp": float64(1234.5)}, 1024, 660)
	if cmd.(map[string]any)["timestamp"] != 1234.5 {
		t.Fatalf("wait timestamp = %#v", cmd)
	}
	cmd, _ = actionToCommand("task.activate", map[string]any{"task_id": float64(7)}, 1024, 660)
	if cmd.(map[string]any)["task_id"] != 7 {
		t.Fatalf("task_id = %#v", cmd)
	}
	cmd, _ = actionToCommand("angle", map[string]any{"degrees": float64(900)}, 1024, 660)
	if cmd.(map[string]any)["degrees"] != 360 {
		t.Fatalf("angle clamp = %#v", cmd)
	}
	cmd, _ = actionToCommand("click", map[string]any{"x": float64(50), "y": float64(60), "count": float64(2)}, 1024, 660)
	if cmd.(map[string]any)["count"] != 2 {
		t.Fatalf("double click count = %#v", cmd)
	}
	cmd, _ = actionToCommand("click", map[string]any{"x": float64(50), "y": float64(60)}, 1024, 660)
	if _, ok := cmd.(map[string]any)["count"]; ok {
		t.Fatalf("single click should keep the validated payload shape: %#v", cmd)
	}

	move, _ := actionToCommand("move", map[string]any{"x": float64(500), "y": float64(300)}, 1024, 660)
	mm := move.(map[string]any)
	xObj, _ := mm["x"].(map[string]any)
	yObj, _ := mm["y"].(map[string]any)
	if xObj["absolute"] != 500 || yObj["absolute"] != 300 {
		t.Fatalf("move payload = %#v", mm)
	}
	relMove, _ := actionToCommand("move", map[string]any{"x": float64(10), "y": float64(-5), "relative": true}, 1024, 660)
	rm := relMove.(map[string]any)
	if rm["x"].(map[string]any)["relative"] != 10 || rm["y"].(map[string]any)["relative"] != -5 {
		t.Fatalf("relative move payload = %#v", rm)
	}
	if cmd, _ := actionToCommand("hotkey", map[string]any{"key": "not_a_hotkey"}, 1024, 660); cmd != nil {
		t.Fatalf("unknown hotkey should be rejected: %#v", cmd)
	}
	hk, _ := actionToCommand("hotkey", map[string]any{"key": "spotlight"}, 1024, 660)
	if hk.(map[string]any)["type"] != "computer.hotkey" || hk.(map[string]any)["name"] != "spotlight" {
		t.Fatalf("hotkey payload = %#v", hk)
	}
	// cu sends {"name":"hotkey","tool":"hotkey","key":"spotlight"}: the command
	// name must not shadow the symbolic hotkey value.
	cuHK, _ := actionToCommand("hotkey", map[string]any{"name": "hotkey", "tool": "hotkey", "key": "spotlight"}, 1024, 660)
	if cuHK == nil || cuHK.(map[string]any)["name"] != "spotlight" {
		t.Fatalf("cu hotkey payload = %#v", cuHK)
	}
	if cmd, _ := actionToCommand("polyline", map[string]any{"points": []any{"100,100"}}, 1024, 660); cmd != nil {
		t.Fatalf("polyline with one point should be rejected: %#v", cmd)
	}
	pl, _ := actionToCommand("polyline", map[string]any{"points": []any{"100,100", "200,200"}, "color": "red", "width": float64(5)}, 1024, 660)
	plm := pl.(map[string]any)
	pts := plm["points"].([][]int)
	if len(pts) != 2 || pts[0][0] != 100 || pts[1][1] != 200 || plm["drawing_id"] != "polyline1" || plm["style"].(map[string]any)["width"] != 5 {
		t.Fatalf("polyline payload = %#v", plm)
	}
	// live probe winners use nested arrays
	pl2, _ := actionToCommand("polyline", map[string]any{"points": []any{[]any{float64(100), float64(100)}, []any{float64(200), float64(200)}}}, 1024, 660)
	if got := pl2.(map[string]any)["points"].([][]int); len(got) != 2 || got[0][0] != 100 || got[1][1] != 200 {
		t.Fatalf("polyline array points = %#v", pl2)
	}
	if cmd, _ := actionToCommand("canvas", map[string]any{"title": "x"}, 1024, 660); cmd != nil {
		t.Fatalf("canvas without canvas_id should be rejected: %#v", cmd)
	}
	cv, _ := actionToCommand("canvas", map[string]any{"canvas_id": "c1", "title": "Scratch", "origin": []any{float64(10), float64(20)}}, 1024, 660)
	cvm := cv.(map[string]any)
	if cvm["canvas_id"] != "c1" || cvm["title"] != "Scratch" || len(cvm["origin"].([]int)) != 2 || len(cvm["size"].([]int)) != 2 {
		t.Fatalf("canvas payload = %#v", cvm)
	}
	if cvm["size"].([]int)[0] != 400 || cvm["size"].([]int)[1] != 300 {
		t.Fatalf("canvas default size = %#v", cvm["size"])
	}
}

func TestChatWithFallbackUsesNextRoute(t *testing.T) {
	var firstCalls, secondCalls atomic.Int32
	first := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		firstCalls.Add(1)
		http.Error(w, "down", http.StatusInternalServerError)
	}))
	defer first.Close()
	second := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		secondCalls.Add(1)
		if r.URL.Path != "/v1/chat/completions" {
			t.Errorf("unexpected path %s", r.URL.Path)
		}
		var req struct {
			Model     string `json:"model"`
			MaxTokens int    `json:"max_tokens"`
		}
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			t.Errorf("decode request: %v", err)
		}
		if req.Model != "gateway-model" || req.MaxTokens != 300 {
			t.Errorf("request = %+v", req)
		}
		_ = json.NewEncoder(w).Encode(map[string]any{
			"choices": []map[string]any{{"message": map[string]any{"content": " second reply "}}},
		})
	}))
	defer second.Close()

	routes := []chatRoute{
		{Name: "local", Base: first.URL + "/v1", Model: "local-model", Timeout: time.Second, MaxTokens: 200},
		{Name: "gateway", Base: second.URL + "/v1", Model: "gateway-model", Timeout: time.Second, MaxTokens: 300},
	}
	reply, err := chatWithFallback(routes, "sys", "user", 0.1)
	if err != nil {
		t.Fatalf("chatWithFallback: %v", err)
	}
	if reply != "second reply" {
		t.Fatalf("reply = %q", reply)
	}
	if firstCalls.Load() != 1 || secondCalls.Load() != 1 {
		t.Fatalf("calls first=%d second=%d", firstCalls.Load(), secondCalls.Load())
	}
}

func TestResolveAppTargetSTTConfusions(t *testing.T) {
	cases := map[string]string{
		"code to desktop": "Claude",
		"closed desktop":  "Claude",
		"cloud":           "Claude",
		"text edit":       "TextEdit",
		"textedit":        "TextEdit",
		"spot if i":       "Spotify",
		"chat gpt":        "ChatGPT",
	}
	for in, want := range cases {
		got, _, _, ok := resolveAppTarget(in, 0, 0)
		if !ok || got != want {
			t.Errorf("resolveAppTarget(%q) = %q,%v; want %q", in, got, ok, want)
		}
	}
}

func TestCleanAppTarget(t *testing.T) {
	cases := map[string]string{
		"my claude code up":  "claude code",
		"the text edit app":  "text edit",
		"app Claude desktop": "claude desktop",
		"my notes app":       "notes",
	}
	for in, want := range cases {
		if got := cleanAppTarget(in); got != want {
			t.Errorf("cleanAppTarget(%q) = %q; want %q", in, got, want)
		}
	}
}

func TestIsNonSpeechText(t *testing.T) {
	bad := []string{"", " ", "[BLANK_AUDIO]", "(beep)", "[music]", "*thud*", "*painful music*", "*sigh*"}
	for _, in := range bad {
		if !isNonSpeechText(in) {
			t.Errorf("isNonSpeechText(%q) = false; want true", in)
		}
	}
	good := []string{"I love you", "open Claude", "what's the capital of Japan?"}
	for _, in := range good {
		if isNonSpeechText(in) {
			t.Errorf("isNonSpeechText(%q) = true; want false", in)
		}
	}
}

func TestIsScreenQuery(t *testing.T) {
	yes := []string{"what's on my screen?", "what do you see", "can you see both my mac screens?", "summarize the word come both my screens.", "read my screen", "describe my display"}
	for _, in := range yes {
		if !isScreenQuery(in) {
			t.Errorf("isScreenQuery(%q) = false; want true", in)
		}
	}
	no := []string{"open screen recorder", "what's 17 times 23?", "open Claude", "close TextEdit"}
	for _, in := range no {
		if isScreenQuery(in) {
			t.Errorf("isScreenQuery(%q) = true; want false", in)
		}
	}
}

func TestBargeAllowed(t *testing.T) {
	if !bargeAllowed(60, 0) || !bargeAllowed(88, 130) || !bargeAllowed(150, 120) {
		t.Error("echo near ambient level (headphones/muted) should allow barge-in")
	}
	if bargeAllowed(226, 130) || bargeAllowed(302, 130) || bargeAllowed(993, 130) || bargeAllowed(3495, 130) || bargeAllowed(0, 0) {
		t.Error("echo well above ambient (speaker bleed) / zero must not allow barge-in")
	}
}

func TestNormalizeTranscript(t *testing.T) {
	cases := map[string]string{
		"Situation report all my all my current works in progress on both Max": "Situation report all my current works in progress on both Macs",
		"what is open on Max":    "what is open on Macs",
		"open the Max app":       "open the Mac app",
		"check both max screens": "check both Macs screens",
		"hello hello there":      "hello there",
		"open x dot com":         "open x.com",
		"can you open acts.com":  "can you open x.com",
	}
	for in, want := range cases {
		if got := normalizeTranscript(in); got != want {
			t.Errorf("normalizeTranscript(%q) = %q, want %q", in, got, want)
		}
	}
}

func TestExtractActionJSONDSML(t *testing.T) {
	reply := "<｜｜DSML｜｜ calls>\n<｜｜DSML｜｜ invoke name=\"read\">\n<｜｜DSML｜｜ parameter name=\"target\" string=\"true\">OpenCode</｜｜DSML｜｜ parameter>\n</｜｜DSML｜｜ invoke>"
	act := extractActionJSON(reply)
	if act == nil || act["tool"] != "read" || act["target"] != "OpenCode" {
		t.Fatalf("DSML parse failed: %#v", act)
	}
	reply2 := "<｜｜DSML｜｜ invoke name=\"click\">\n<parameter name=\"x\">512</parameter>\n<parameter name=\"y\">330</parameter>\n</invoke>"
	act2 := extractActionJSON(reply2)
	if act2 == nil || act2["tool"] != "click" || act2["x"] != float64(512) || act2["y"] != float64(330) {
		t.Fatalf("DSML numeric parse failed: %#v", act2)
	}
}

func TestChooseSTT(t *testing.T) {
	if tx, src := chooseSTT("Hello there", true, "Hello dare", true); tx != "Hello there" || src != "whisper-server" {
		t.Fatalf("whisper preferred: %q %q", tx, src)
	}
	if tx, src := chooseSTT("", true, "One seven plus seven", true); tx != "One seven plus seven" || src != "nemotron" {
		t.Fatalf("nemotron fallback: %q %q", tx, src)
	}
	if tx, src := chooseSTT("", false, "hi", true); tx != "hi" || src != "nemotron" {
		t.Fatalf("server-down fallback: %q %q", tx, src)
	}
	if tx, _ := chooseSTT(" ", true, " ", true); tx != "" {
		t.Fatalf("empty expected, got %q", tx)
	}
	long := "Put your cursor to the top left and click on the tab."
	if tx, src := chooseSTT("My guy.", true, long, true); tx != long || src != "nemotron" {
		t.Fatalf("short whisper hallucination should defer to nemotron: %q %q", tx, src)
	}
	if tx, src := chooseSTT("Thank you.", true, "We'll get you those lanes up.", true); tx != "We'll get you those lanes up." || src != "nemotron" {
		t.Fatalf("thank-you hallucination should defer: %q %q", tx, src)
	}
	if tx, src := chooseSTT("Which computer are you on that you're looking at that time?", true, "Which computer are you on that you're looking at that tab?", true); !strings.Contains(tx, "tab") || src != "nemotron" {
		t.Fatalf("tab/time disambiguation failed: %q %q", tx, src)
	}
}

func TestNormalizeOpenURL(t *testing.T) {
	cases := map[string]string{
		"https://x.com":         "https://x.com",
		"x.com":                 "https://x.com",
		"http://localhost:3000": "http://localhost:3000",
		"":                      "",
		"not a url":             "",
		"tab":                   "",
	}
	for in, want := range cases {
		if got := normalizeOpenURL(in); got != want {
			t.Errorf("normalizeOpenURL(%q)=%q want %q", in, got, want)
		}
	}
}

func TestExtractOpenDomain(t *testing.T) {
	cases := map[string]string{
		"can you open x.com":                          "x.com",
		"open a new tab and go to x.com":              "x.com",
		"go to https://github.com/ggml-org/llama.cpp": "github.com/ggml-org/llama.cpp",
		"open x.com.":                                 "x.com",
		"open TextEdit":                               "",
		"what is x.com":                               "",
	}
	for in, want := range cases {
		if got := extractOpenDomain(in); got != want {
			t.Errorf("extractOpenDomain(%q)=%q want %q", in, got, want)
		}
	}
}

func TestComputeNextRun(t *testing.T) {
	now := time.Date(2026, 12, 18, 9, 0, 0, 0, time.Local)
	if nr, ok := computeNextRun("every 15m", now); !ok || !nr.Equal(now.Add(15*time.Minute)) {
		t.Fatalf("every 15m => %v %v", nr, ok)
	}
	if nr, ok := computeNextRun("daily 10:30", now); !ok || nr.Hour() != 10 || nr.Minute() != 30 || nr.Day() != 18 {
		t.Fatalf("daily 10:30 => %v %v", nr, ok)
	}
	if nr, ok := computeNextRun("daily 08:00", now); !ok || nr.Day() != 19 {
		t.Fatalf("daily wrap => %v %v", nr, ok)
	}
	if _, ok := computeNextRun("bogus", now); ok {
		t.Fatal("bogus should fail")
	}
}
