package main

import (
	"context"
	"crypto/rand"
	"crypto/subtle"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"
	"sync/atomic"
	"time"
)

// Tailscale iPhone companion server: lets the SkyPhone app stream voice/chat
// over Tailscale without depending on Skydive/WebRTC on either Mac.
// Bound to the Mac's Tailscale IPv4 (or SKY_PHONE_LISTEN), bearer-token auth.

func phoneToken() string {
	home := skyHome
	if home == "" {
		home, _ = os.UserHomeDir()
	}
	path := filepath.Join(home, ".unreal-agent", "phone_token")
	if data, err := os.ReadFile(path); err == nil {
		if t := strings.TrimSpace(string(data)); len(t) >= 16 {
			_ = os.Chmod(path, 0o644)
			return t
		}
	}
	buf := make([]byte, 24)
	_, _ = rand.Read(buf)
	tok := hex.EncodeToString(buf)
	_ = os.MkdirAll(filepath.Dir(path), 0o755)
	_ = os.WriteFile(path, []byte(tok+"\n"), 0o644)
	return tok
}

func isTailscaleIPv4(ip net.IP) bool {
	v4 := ip.To4()
	if v4 == nil {
		return false
	}
	// Tailscale CGNAT range 100.64.0.0/10.
	return v4[0] == 100 && v4[1] >= 64 && v4[1] <= 127
}

func tailscaleIPv4() string {
	ifaces, err := net.Interfaces()
	if err != nil {
		return ""
	}
	for _, ifc := range ifaces {
		if ifc.Flags&net.FlagUp == 0 || ifc.Flags&net.FlagLoopback != 0 {
			continue
		}
		addrs, err := ifc.Addrs()
		if err != nil {
			continue
		}
		for _, a := range addrs {
			var ip net.IP
			switch v := a.(type) {
			case *net.IPNet:
				ip = v.IP
			case *net.IPAddr:
				ip = v.IP
			}
			if isTailscaleIPv4(ip) {
				return ip.To4().String()
			}
		}
	}
	return ""
}

func wavIs16kMono16(wav []byte) bool {
	if len(wav) < 44 || string(wav[0:4]) != "RIFF" || string(wav[8:12]) != "WAVE" {
		return false
	}
	for i := 12; i+8 <= len(wav); {
		id := string(wav[i : i+4])
		sz := int(uint32(wav[i+4]) | uint32(wav[i+5])<<8 | uint32(wav[i+6])<<16 | uint32(wav[i+7])<<24)
		if id == "fmt " && sz >= 16 && i+8+16 <= len(wav) {
			af := int(uint16(wav[i+8]) | uint16(wav[i+9])<<8)
			ch := int(uint16(wav[i+10]) | uint16(wav[i+11])<<8)
			sr := int(uint32(wav[i+12]) | uint32(wav[i+13])<<8 | uint32(wav[i+14])<<16 | uint32(wav[i+15])<<24)
			bits := int(uint16(wav[i+22]) | uint16(wav[i+23])<<8)
			return af == 1 && ch == 1 && sr == 16000 && bits == 16
		}
		if sz < 0 {
			return false
		}
		i += 8 + sz + (sz & 1)
	}
	return false
}

func wavTo16kMono(wav []byte) ([]byte, error) {
	// Fast path: SkyPhone already streams 16k mono PCM16 WAV; skip
	// tempfile + ffmpeg subprocess entirely for the common case.
	if wavIs16kMono16(wav) {
		return wav, nil
	}
	dir, err := os.MkdirTemp("", "sky-phone-")
	if err != nil {
		return nil, err
	}
	defer os.RemoveAll(dir)
	in := filepath.Join(dir, "in.wav")
	out := filepath.Join(dir, "out.wav")
	if err := os.WriteFile(in, wav, 0o600); err != nil {
		return nil, err
	}
	ctx, cancel := context.WithTimeout(context.Background(), 4*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, "ffmpeg", "-y", "-loglevel", "error", "-i", in, "-ar", "16000", "-ac", "1", "-c:a", "pcm_s16le", out)
	if b, err := cmd.CombinedOutput(); err != nil {
		return nil, fmt.Errorf("ffmpeg: %v %s", err, strings.TrimSpace(string(b)))
	}
	return os.ReadFile(out)
}

func transcribePhoneWav(wav []byte) (string, string) {
	norm, err := wavTo16kMono(wav)
	if err != nil {
		norm = wav
	}
	s := string(norm)
	wsText, wsOK := whisperServerWav(s)
	localText, localOK := mlxSTTWav(s)
	text, src := chooseSTT(wsText, wsOK, localText, localOK)
	if text == "" && localOK {
		text = strings.TrimSpace(localText)
		if text != "" {
			src = "nemotron"
		}
	}
	return normalizeTranscript(text), src
}

var phoneTurnSeq atomic.Int64

// phoneActionRE detects prompts that genuinely need the computer-use tool loop
// (screen actions, clicking, reading a target window, opening apps, emailing,
// etc). Conversational prompts answer in one LLM call with lane views+history.
var phoneActionRE = regexp.MustCompile(`(?i)\b(open|launch|click|tap|type|press|hotkey|scroll|drag|move|focus|close|quit|kill|start|stop|play|pause|resume|email|send|compose|reply|call|read|inspect|look at|look through|look for|check|search|find|navigate|visit|go to|turn on|turn off|turn down|turn up|set |enable|disable|delete|remove|create|edit|write|run |execute|schedule|remind|switch to|pull up|bring up|have (?:mac|the other)|make (?:mac|the other)|click on|open up|do it|do that|go ahead|take over|fix|repair|configure|config|build|deploy|install|upgrade|update|setup|set up|implement|diagnose|troubleshoot|debug|restore|sync|ensure|get .* (?:working|functional|running|to work))\b`)

var phoneOpenAdjectiveRE = regexp.MustCompile(`\b(?:are|is|currently|my)?\s*open\s+(tabs?|windows?|apps?|applications?|documents?|files?)\b|\b(?:are|is|currently)\s+open\b`)

func phoneNeedsTools(prompt string) bool {
	low := strings.ToLower(strings.TrimSpace(prompt))
	if low == "" {
		return false
	}
	// "my open tabs" / "what apps are open" is a question about state, not an
	// imperative "open <app>" action.
	low = phoneOpenAdjectiveRE.ReplaceAllString(low, " visible ")
	return phoneActionRE.MatchString(low)
}

// buildPhoneQuickMessages prepares the single-shot conversational context:
// persistent phone lane history + proactively organized lane views.
func buildPhoneQuickMessages(prompt string) []map[string]string {
	views := lanesViewsForPhone()
	sys := fmt.Sprintf("You are SkyPhone, a fast live voice assistant controlling this two-Mac setup. Reply in ONE short spoken sentence (max 20 words), plain text only, no markdown/JSON/tool markup. Answer directly from the prior conversation and the lane-wise views below; never say you cannot see or control things when the views contain the answer.\nLane-wise views:\n%s", views)
	conv := agentConvFor("phone")
	hist := conv.snapshot()
	msgs := []map[string]string{{"role": "system", "content": sys}}
	// keep last 8 messages to stay snappy while preserving follow-up context
	if len(hist) > 8 {
		hist = hist[len(hist)-8:]
	}
	msgs = append(msgs, hist...)
	msgs = append(msgs, map[string]string{"role": "user", "content": prompt})
	return msgs
}

func lanesViewsForPhone() string {
	if v := laneViewsSummary(8); strings.TrimSpace(v) != "" {
		return v
	}
	return "(lane views not ready yet)"
}

func phoneAnswer(text string) string {
	t0 := time.Now()
	prompt := normalizeTranscript(strings.TrimSpace(text))
	if prompt == "" {
		return ""
	}
	gen := phoneTurnSeq.Add(1)
	superseded := func() bool { return phoneTurnSeq.Load() != gen }
	markPhoneTurn(prompt)
	var ans string
	mode := "fast"
	if a, ok := tryDeterministicOpen(prompt); ok {
		ans = a
	} else if a, ok := tryFastSmalltalk(prompt); ok {
		ans = a
	} else if a, ok := runPhoneWorkflowAction(prompt, superseded); ok {
		if superseded() {
			logf(`{"phone_answer_superseded":true,"prompt":%q,"mode":"action","ms":%d}`, prompt, time.Since(t0).Milliseconds())
			return ""
		}
		ans = a
		mode = "action"
	} else if a, ok := runPhoneRepairAction(prompt, superseded); ok {
		if superseded() {
			logf(`{"phone_answer_superseded":true,"prompt":%q,"mode":"action","ms":%d}`, prompt, time.Since(t0).Milliseconds())
			return ""
		}
		ans = a
		mode = "action"
	}
	// Fast conversational path: non-action prompts get ONE model call with
	// lane views + persistent history, no multi-step tool loop.
	if strings.TrimSpace(ans) == "" && !phoneNeedsTools(prompt) {
		mode = "quick"
		msgs := buildPhoneQuickMessages(prompt)
		reply, err := chatWithFallbackMessages(orderedChatRoutes(480, 3*time.Second, 15*time.Second), msgs, 0.2)
		if err == nil {
			ca := shortenSpoken(cleanAnswer(reply), 220)
			if superseded() {
				logf(`{"phone_answer_superseded":true,"prompt":%q,"mode":"quick","ms":%d}`, prompt, time.Since(t0).Milliseconds())
				return ""
			}
			if ca != "" && !looksLikeToolJunk(ca) && !looksLikeThoughts(ca) && !looksLikeRefusal(ca) {
				agentConvFor("phone").remember(prompt, ca)
				ans = ca
				logf(`{"phone_quick_answer":true,"prompt":%q,"answer":%q,"ms":%d}`, prompt, ans, time.Since(t0).Milliseconds())
			}
		} else {
			logf(`{"phone_quick_error":%q}`, err.Error())
		}
	}
	if strings.TrimSpace(ans) == "" {
		mode = "agent"
		// One agent context per lane; the phone is its own lane so phone chats do
		// not pollute the local voice lane's context. execCUCommand falls back to
		// direct local control immediately when no Skydive channel is live.
		send := func(name string, cmd any, stale ...bool) {
			_ = execCUCommand(name, cmd)
		}
		// Bound phone turns and let a newer phone utterance supersede an
		// older in-flight turn instead of running both interleaved on one lane.
		// NOTE: assign to the outer ans (do not shadow with :=).
		var summary string
		ans, summary = runComputerUseLaneCtx("phone", prompt, send, 5, superseded)
		if superseded() {
			logf(`{"phone_answer_superseded":true,"prompt":%q,"ms":%d}`, prompt, time.Since(t0).Milliseconds())
			return ""
		}
		_ = summary
		if strings.TrimSpace(ans) == "" {
			if ca, err := llmChat("You are divebar, a concise voice assistant with full control of this Mac. Reply in ONE short spoken sentence (max 18 words).", prompt); err == nil {
				ans = shortenSpoken(cleanAnswer(ca), 220)
			} else {
				logf(`{"phone_answer_fallback_error":%q}`, err.Error())
			}
		}
	}
	if strings.TrimSpace(ans) == "" {
		ans = "Sorry, I couldn't finish that."
	}
	ans = shortenSpoken(cleanAnswer(ans), 220)
	logf(`{"phone_answer":true,"prompt":%q,"answer":%q,"ms":%d,"mode":%q}`, prompt, ans, time.Since(t0).Milliseconds(), mode)
	return ans
}

func startPhoneServer() {
	token := phoneToken()
	listen := strings.TrimSpace(os.Getenv("SKY_PHONE_LISTEN"))
	if listen == "" {
		// Bind all interfaces: reachable over Tailscale AND local Wi-Fi/LAN
		// (SkyPhone falls back to the LAN URL when Tailscale VPN is off).
		listen = "0.0.0.0:8799"
	}
	mux := http.NewServeMux()
	auth := func(r *http.Request) bool {
		got := strings.TrimSpace(r.Header.Get("X-Sky-Token"))
		if got == "" {
			if a := strings.TrimSpace(r.Header.Get("Authorization")); strings.HasPrefix(strings.ToLower(a), "bearer ") {
				got = strings.TrimSpace(a[7:])
			}
		}
		if got == "" {
			got = strings.TrimSpace(r.URL.Query().Get("token"))
		}
		return subtle.ConstantTimeCompare([]byte(got), []byte(token)) == 1
	}
	registerWorkflowRoutes(mux, auth)
	mux.HandleFunc("/api/display", func(w http.ResponseWriter, r *http.Request) {
		if !auth(r) {
			http.Error(w, "unauthorized", 401)
			return
		}
		handleDisplay(w, r)
	})
	mux.HandleFunc("/api/listen", func(w http.ResponseWriter, r *http.Request) {
		if !auth(r) {
			http.Error(w, "unauthorized", 401)
			return
		}
		handleListen(w, r)
	})
	mux.HandleFunc("/health", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{"ok": true, "lane": voiceLaneID(), "tailscale_ip": tailscaleIPv4()})
	})
	mux.HandleFunc("/api/stt", func(w http.ResponseWriter, r *http.Request) {
		if !auth(r) {
			http.Error(w, "unauthorized", 401)
			return
		}
		body, err := io.ReadAll(io.LimitReader(r.Body, 25<<20))
		if err != nil || len(body) < 100 {
			http.Error(w, "empty audio", 400)
			return
		}
		text, src := transcribePhoneWav(body)
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{"ok": true, "transcript": text, "src": src})
	})
	mux.HandleFunc("/api/chat", func(w http.ResponseWriter, r *http.Request) {
		if !auth(r) {
			http.Error(w, "unauthorized", 401)
			return
		}
		var req struct {
			Text string `json:"text"`
		}
		if json.NewDecoder(io.LimitReader(r.Body, 1<<20)).Decode(&req) != nil || strings.TrimSpace(req.Text) == "" {
			http.Error(w, "bad json", 400)
			return
		}
		ans := phoneAnswer(req.Text)
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{"ok": true, "answer": ans})
	})
	mux.HandleFunc("/api/voice_turn", func(w http.ResponseWriter, r *http.Request) {
		if !auth(r) {
			http.Error(w, "unauthorized", 401)
			return
		}
		body, err := io.ReadAll(io.LimitReader(r.Body, 25<<20))
		if err != nil || len(body) < 100 {
			http.Error(w, "empty audio", 400)
			return
		}
		text, src := transcribePhoneWav(body)
		if text == "" {
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(map[string]any{"ok": true, "transcript": "", "src": src, "answer": ""})
			return
		}
		ans := phoneAnswer(text)
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{"ok": true, "transcript": text, "src": src, "answer": ans})
	})
	mux.HandleFunc("/api/tts", func(w http.ResponseWriter, r *http.Request) {
		if !auth(r) {
			http.Error(w, "unauthorized", 401)
			return
		}
		var req struct {
			Text string `json:"text"`
		}
		if json.NewDecoder(io.LimitReader(r.Body, 1<<20)).Decode(&req) != nil || strings.TrimSpace(req.Text) == "" {
			http.Error(w, "bad json", 400)
			return
		}
		data, err := mlxTTSWav(req.Text)
		if err != nil || len(data) < 500 {
			http.Error(w, "tts unavailable", 503)
			return
		}
		if ok, _ := safeTTSWav(data, req.Text); !ok {
			http.Error(w, "tts rejected", 502)
			return
		}
		w.Header().Set("Content-Type", "audio/wav")
		w.Header().Set("Cache-Control", "no-store")
		_, _ = w.Write(data)
	})
	logged := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		remote := r.RemoteAddr
		if host, _, err := net.SplitHostPort(remote); err == nil {
			remote = host
		}
		logf(`{"phone_req":true,"remote":%q,"method":%q,"path":%q}`, remote, r.Method, r.URL.Path)
		mux.ServeHTTP(w, r)
	})
	srv := &http.Server{Addr: listen, Handler: logged, ReadHeaderTimeout: 10 * time.Second}
	logf(`{"phone_listen":%q,"tailscale_ip":%q,"token_file":"/Users/stacc/.unreal-agent/phone_token"}`, listen, tailscaleIPv4())
	go func() {
		if err := srv.ListenAndServe(); err != nil && err != http.ErrServerClosed {
			logf(`{"phone_server_error":%q}`, err.Error())
		}
	}()
}
