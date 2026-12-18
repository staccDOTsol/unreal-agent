package main

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/binary"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"math"
	"mime/multipart"
	"net"
	"net/http"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"time"

	"github.com/pion/logging"
	"github.com/pion/rtcp"
	"github.com/pion/webrtc/v4"

	"github.com/unreallabsai/unreal-agent/internal/preflight"
	"github.com/unreallabsai/unreal-agent/internal/settings"
)

var skyCfg settings.Settings
var skyHome string

var pionAPI *webrtc.API
var currentSessionID string
var currentSdpSID, currentSdpVer, currentOfferSID, currentOfferVer, currentHistoryID, currentStateID string
var currentHistoryRaw string
var videoMu sync.Mutex
var videoSRNtpRaw uint64
var videoSRRtp uint32
var latestVideoRtp uint32
var haveVideoSR, haveVideoPkt bool
var audioTrack *webrtc.TrackLocalStaticSample
var currentStateRevision int64
var currentHistoryNumber int64

var attemptMu sync.Mutex
var attemptN int
var dcBatchSeq int64

func nextBatchSeq() int64 { return atomic.AddInt64(&dcBatchSeq, 1) }

type cmdResult struct {
	ID     string
	Status string
	Code   string
	Msg    string
	At     time.Time
}

var resultCh = make(chan cmdResult, 256)

func wrapAnswer(text string, width, maxLines int) []string {
	text = strings.TrimSpace(strings.ReplaceAll(text, "\n", " "))
	var lines []string
	var cur []rune
	for _, w := range strings.Fields(text) {
		r := []rune(w)
		if len(cur)+len(r)+1 > width && len(cur) > 0 {
			lines = append(lines, string(cur))
			cur = nil
		}
		if len(cur) > 0 {
			cur = append(cur, ' ')
		}
		cur = append(cur, r...)
		if len(lines) >= maxLines {
			break
		}
	}
	if len(cur) > 0 && len(lines) < maxLines {
		lines = append(lines, string(cur))
	}
	if len(lines) == maxLines {
		if rest := strings.TrimSpace(strings.Join(strings.Fields(text), " ")); len(rest) > 0 {
			// ellipsis on last line if truncated
			if idx := strings.Index(rest, lines[len(lines)-1]); idx >= 0 && idx+len(lines[len(lines)-1]) < len(rest)-1 {
				lines[len(lines)-1] += "…"
			}
		}
	}
	return lines
}

var ttsUntil time.Time
var ttsBusy bool
var ttsPlayMu sync.Mutex
var playCmdMu sync.Mutex
var currentPlayCmd *exec.Cmd
var bargeInEnabled atomic.Bool
var lastEchoRMS atomic.Int64
var lastAmbientRMS atomic.Int64
var ttsVolumeMu sync.RWMutex
var ttsVolume = 1.0

func getTTSVolume() float64 {
	ttsVolumeMu.RLock()
	defer ttsVolumeMu.RUnlock()
	return ttsVolume
}

func setTTSVolume(v float64) float64 {
	if v < 0 {
		v = 0
	}
	if v > 1.5 {
		v = 1.5
	}
	ttsVolumeMu.Lock()
	ttsVolume = v
	ttsVolumeMu.Unlock()
	return v
}

// bargeAllowed decides whether in-speech interruption is safe based on the
// measured acoustic echo level during TTS playback (headphones/low coupling
// allow it; built-in speakers at 1k+ RMS do not).
func bargeAllowed(echoRMS, ambientRMS int) bool {
	limit := 80
	if ambientRMS > 0 {
		if a := ambientRMS + 60; a > limit {
			limit = a
		}
	}
	if v := strings.TrimSpace(os.Getenv("SKY_BARGE_ECHO_MAX")); v != "" {
		if n, err := strconv.Atoi(v); err == nil && n > 0 {
			limit = n
		}
	}
	return echoRMS > 0 && echoRMS <= limit
}

var ttsInterrupted atomic.Bool

func interruptTTS() {
	ttsInterrupted.Store(true)
	playCmdMu.Lock()
	cmd := currentPlayCmd
	playCmdMu.Unlock()
	if cmd != nil && cmd.Process != nil {
		_ = cmd.Process.Kill()
	}
	// Also stop the user-session afplay fallback if it is the one playing.
	_ = exec.Command("pkill", "-x", "afplay").Run()
}

var lastAudioAt time.Time
var audioDbgN int
var frameMu sync.Mutex
var knownFrameTS int64
var knownFrameAt time.Time

type namedCmd struct {
	Name    string         `json:"name"`
	Command map[string]any `json:"command"`
	Stale   bool           `json:"stale"`
}

var suiteMu sync.Mutex
var suiteQueue []namedCmd
var forcedAnswer string

var (
	audioGen       int
	currentDC      *webrtc.DataChannel
	micMu          sync.Mutex
	micPackets     [][]byte
	ttsEchoPackets [][]byte
	micBusy        bool
	micCooldown    time.Time
	micStarted     bool
	// voice-activity state for utterance segmentation (continuous mic stream)
	speechOn          bool
	speechPackets     [][]byte
	speechSilentTicks int
	speechStartedAt   time.Time
	// utterances salvaged when the app closes a session mid/right-after speech
	pendingSpeechQueue []pendingUtterance
)

func nextAttempt() int { attemptMu.Lock(); attemptN++; n := attemptN; attemptMu.Unlock(); return n }

var (
	logMu   sync.Mutex
	logPath = envOr("SKY_LOG", "/tmp/sky_engine.log")
	dcPath  = envOr("SKY_DC_LOG", "/tmp/sky_dc.log")
)

func envOr(k, d string) string {
	if v := os.Getenv(k); v != "" {
		return v
	}
	return d
}

func appendLog(path, line string) {
	logMu.Lock()
	defer logMu.Unlock()
	f, err := os.OpenFile(path, os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0o644)
	if err != nil {
		return
	}
	defer f.Close()
	fmt.Fprintln(f, line)
}

func logf(format string, args ...any) {
	appendLog(logPath, fmt.Sprintf(`{"t":%d,`, time.Now().UnixMilli())+fmt.Sprintf(format, args...))
}

func randomID() string {
	buf := make([]byte, 16)
	_, _ = rand.Read(buf)
	return hex.EncodeToString(buf)
}

type signalRequest struct {
	Session   json.RawMessage `json:"session"`
	Transport struct {
		Type string          `json:"type"`
		SDP  string          `json:"sdp"`
		DCID json.RawMessage `json:"dcid"`
	} `json:"transport"`
}

func resolveRealIP(ctx context.Context) string {
	dohReq, _ := http.NewRequestWithContext(ctx, http.MethodGet, "https://1.1.1.1/dns-query?name=chatgpt.com&type=A", nil)
	dohReq.Header.Set("Accept", "application/dns-json")
	dohResp, err := (&http.Client{Timeout: 5 * time.Second}).Do(dohReq)
	if err != nil {
		return ""
	}
	defer dohResp.Body.Close()
	var doh struct {
		Answer []struct {
			Type int    `json:"type"`
			Data string `json:"data"`
		} `json:"Answer"`
	}
	_ = json.NewDecoder(dohResp.Body).Decode(&doh)
	for _, ans := range doh.Answer {
		if ans.Type == 1 {
			return ans.Data
		}
	}
	return ""
}

func newRealClient(realIP string) *http.Client {
	transport := &http.Transport{DialContext: func(ctx context.Context, network, _ string) (conn net.Conn, err error) {
		return (&net.Dialer{Timeout: 5 * time.Second}).DialContext(ctx, "tcp", realIP+":443")
	}}
	return &http.Client{Transport: transport, Timeout: 30 * time.Second}
}

func forwardReal(ctx context.Context, body []byte, headers http.Header) ([]byte, int, error) {
	realIP := resolveRealIP(ctx)
	if realIP == "" {
		return nil, 0, fmt.Errorf("no real ip")
	}
	client := newRealClient(realIP)
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, "https://chatgpt.com/realtime/sd", strings.NewReader(string(body)))
	if err != nil {
		return nil, 0, err
	}
	req.Host = "chatgpt.com"
	for k, vs := range headers {
		for _, v := range vs {
			req.Header.Add(k, v)
		}
	}
	resp, err := client.Do(req)
	if err != nil {
		return nil, 0, err
	}
	defer resp.Body.Close()
	data, _ := io.ReadAll(io.LimitReader(resp.Body, 4<<20))
	return data, resp.StatusCode, nil
}

func handleSignal(w http.ResponseWriter, r *http.Request) {
	body, _ := io.ReadAll(io.LimitReader(r.Body, 32<<20))
	if os.Getenv("SKY_FORWARD") == "1" {
		data, status, err := forwardReal(r.Context(), body, r.Header)
		if err != nil {
			logf(`{"forward_error":%q}`, err.Error())
		} else {
			_ = os.WriteFile("/tmp/sky_real_response.json", data, 0o666)
			logf(`{"forward_status":%d,"forward_len":%d,"preview":%q}`, status, len(data), string(data[:min(len(data), 300)]))
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(status)
			w.Write(data)
			return
		}
	}
	var req signalRequest
	if err := json.Unmarshal(body, &req); err != nil {
		logf(`{"signal_error":%q}`, err.Error())
		http.Error(w, "bad json", 400)
		return
	}
	var raw map[string]json.RawMessage
	_ = json.Unmarshal(body, &raw)
	{
		var sm map[string]json.RawMessage
		if json.Unmarshal(req.Session, &sm) == nil {
			if h, ok := sm["history"]; ok {
				currentHistoryRaw = string(h)
				var hm map[string]any
				if json.Unmarshal(h, &hm) == nil {
					if v, ok := hm["number"].(float64); ok {
						currentHistoryNumber = int64(v)
					}
				}
			}
			if ss, ok := sm["state_snapshot"]; ok {
				var sm2 map[string]any
				if json.Unmarshal(ss, &sm2) == nil {
					if v, ok := sm2["revision"].(float64); ok {
						currentStateRevision = int64(v)
					}
				}
			}
		}
	}
	var sess map[string]json.RawMessage
	_ = json.Unmarshal(req.Session, &sess)
	keys := make([]string, 0, len(raw))
	for k := range raw {
		keys = append(keys, k)
	}
	skeys := make([]string, 0, len(sess))
	for k := range sess {
		skeys = append(skeys, k)
	}
	if os.Getenv("SKY_SNIFF") == "1" {
		go startEngineSniffer(context.Background(), body, r.Header.Clone(), logf)
	}
	_ = os.WriteFile("/tmp/sky_last_signal.json", body, 0o666)
	if hb, herr := json.Marshal(r.Header); herr == nil {
		_ = os.WriteFile("/tmp/sky_last_headers.json", hb, 0o666)
	}
	attempt := nextAttempt()
	_ = os.WriteFile(fmt.Sprintf("/tmp/sky_req_%d.json", attempt), body, 0o666)
	_ = os.WriteFile(fmt.Sprintf("/tmp/sky_offer_%d.sdp", attempt), []byte(req.Transport.SDP), 0o666)
	safeHeaders := map[string]string{}
	for k, v := range r.Header {
		if strings.EqualFold(k, "Authorization") {
			safeHeaders[k] = "<redacted>"
		} else {
			safeHeaders[k] = strings.Join(v, ",")
		}
	}
	meta, _ := json.MarshalIndent(map[string]any{"attempt": attempt, "headers": safeHeaders, "top_keys": keys, "session_keys": skeys}, "", "  ")
	_ = os.WriteFile(fmt.Sprintf("/tmp/sky_meta_%d.json", attempt), meta, 0o666)
	logf(`{"signal_offer":%d,"sdp_len":%d,"type":%q,"headers":%q}`, attempt, len(req.Transport.SDP), req.Transport.Type, safeHeaders)
	pc, err := pionAPI.NewPeerConnection(webrtc.Configuration{})
	if err != nil {
		logf(`{"pc_error":%q}`, err.Error())
		http.Error(w, "pc error", 500)
		return
	}
	pc.OnConnectionStateChange(func(state webrtc.PeerConnectionState) {
		logf(`{"pc_state":%q}`, state.String())
		if state == webrtc.PeerConnectionStateClosed || state == webrtc.PeerConnectionStateFailed || state == webrtc.PeerConnectionStateDisconnected {
			micMu.Lock()
			queueSpeechLocked()
			micMu.Unlock()
		}
	})
	var negotiatedDC *webrtc.DataChannel
	{
		neg := true
		streamID := uint16(0)
		var dcErr error
		negotiatedDC, dcErr = pc.CreateDataChannel("", &webrtc.DataChannelInit{Negotiated: &neg, ID: &streamID})
		if dcErr != nil {
			logf(`{"negotiated_dc_error":%q}`, dcErr.Error())
		} else {
			negotiatedDC.OnOpen(func() {
				appendLog(dcPath, "negotiated dc0 open")
				micMu.Lock()
				audioGen++
				currentDC = negotiatedDC
				micPackets = nil
				micCooldown = time.Time{}
				micMu.Unlock()
				if pendingClear.Load() {
					go func(dc *webrtc.DataChannel) {
						for i := 0; i < 8 && pendingClear.Load(); i++ {
							time.Sleep(250 * time.Millisecond)
							sendFreshCommand(dc, "clr_done", map[string]any{"type": "computer.annotations.clear"})
						}
					}(negotiatedDC)
				}
				id := currentSessionID
				ev := "event_" + randomID()
				ts := time.Now().Unix()
				variant := readVariantIndex()
				var payload string
				evJSON := fmt.Sprintf(`"event_id":%q,"type":"session.created"`, ev)
				switch variant {
				case 0:
					payload = fmt.Sprintf(`{%s,"session":{"id":%q}}`, evJSON, id)
				case 1:
					payload = fmt.Sprintf(`{%s,"id":%q}`, evJSON, id)
				case 2:
					payload = fmt.Sprintf(`{%s,"session_id":%q}`, evJSON, id)
				case 3:
					payload = fmt.Sprintf(`{%s,"session":%q}`, evJSON, id)
				case 4:
					payload = fmt.Sprintf(`{%s,"session":{"id":%q,"created":%d}}`, evJSON, id, ts)
				case 5:
					payload = fmt.Sprintf(`{%s,"id":%q,"created":%d}`, evJSON, id, ts)
				case 6:
					payload = fmt.Sprintf(`{%s,"session":{"id":%q},"created":%d}`, evJSON, id, ts)
				case 7:
					payload = fmt.Sprintf(`{%s,"session":{"id":%q,"object":"session"},"created":%d}`, evJSON, id, ts)
				case 8:
					payload = fmt.Sprintf(`{%s,"created":%d}`, evJSON, ts)
				case 9:
					payload = fmt.Sprintf(`{%s,"id":%q,"created":%s}`, evJSON, id, currentSdpVer)
				case 10:
					payload = fmt.Sprintf(`{%s,"session":{"id":%q,"created":%s}}`, evJSON, id, currentSdpVer)
				case 11:
					payload = fmt.Sprintf(`{%s,"session_id":%q,"created":%s}`, evJSON, id, currentSdpVer)
				case 12:
					payload = fmt.Sprintf(`{%s,"id":%q,"created":%s}`, evJSON, id, currentSdpSID)
				case 13:
					payload = fmt.Sprintf(`{%s,"session":{"id":%q,"created":%s}}`, evJSON, id, currentSdpSID)
				case 14:
					payload = fmt.Sprintf(`{%s,"created":%s}`, evJSON, currentSdpSID)
				case 15:
					payload = fmt.Sprintf(`{%s,"session":{"id":%q},"created":%s,"engine_session":%q}`, evJSON, id, currentSdpVer, id)
				case 16:
					payload = fmt.Sprintf(`{"event_id":%q,"type":"session","session":{"id":%q}}`, ev, id)
				case 17:
					payload = fmt.Sprintf(`{"event_id":%q,"type":"session_created","session":{"id":%q}}`, ev, id)
				case 18:
					payload = fmt.Sprintf(`{"event_id":%q,"type":"session.ready","session":{"id":%q}}`, ev, id)
				case 19:
					payload = fmt.Sprintf(`{%s,"session":{"id":%q,"created":%s}}`, evJSON, id, currentSdpVer+"000")
				case 20:
					payload = fmt.Sprintf(`{%s,"id":%q,"session_id":%q,"created":%s,"created_at":%s,"session":{"id":%q}}`, evJSON, id, id, currentSdpVer, currentSdpVer, id)
				case 21:
					payload = fmt.Sprintf(`{%s,"session":{"id":%q,"created_at":%s}}`, evJSON, id, currentSdpVer)
				case 22:
					payload = fmt.Sprintf(`{%s,"created":%s}`, evJSON, currentSdpVer+"000")
				case 23:
					payload = fmt.Sprintf(`{%s,"session":{"id":%q,"session_id":%q,"object":"session","model":"sd-fast","created":%s}}`, evJSON, id, id, currentSdpVer)
				case 24:
					payload = fmt.Sprintf(`{"type":"session.created","session":{"id":%q}}`, id)
				case 25:
					payload = fmt.Sprintf(`{%s,"answer":{"session":{"id":%q}}}`, evJSON, id)
				case 26:
					payload = fmt.Sprintf(`{%s,"commands":[]}`, evJSON)
				case 27:
					payload = fmt.Sprintf(`{%s,"session":{"id":%s}}`, evJSON, currentSdpSID)
				case 28:
					payload = fmt.Sprintf(`{%s,"id":%s}`, evJSON, currentSdpSID)
				case 29:
					payload = fmt.Sprintf(`{%s,"created":%s}`, evJSON, currentSdpSID)
				case 30:
					payload = fmt.Sprintf(`{%s,"session":{"id":%q,"created":%s},"created":%s}`, evJSON, id, currentSdpVer, currentSdpVer)
				case 31:
					payload = fmt.Sprintf(`{%s,"session_id":%q,"created":%s}`, evJSON, id, currentSdpVer+"000")
				case 32:
					payload = fmt.Sprintf(`{%s,"id":%q,"session_id":%q,"sessionId":%q,"created":%s,"created_at":%s,"engine_session":%q,"session":{"id":%q,"session_id":%q,"object":"session","model":"sd-fast","type":"skydive","created":%s,"created_at":%s}}`, evJSON, id, id, id, currentSdpVer, currentSdpVer, id, id, id, currentSdpVer, currentSdpVer)
				case 33:
					payload = fmt.Sprintf(`{%s,"id":%q,"session_id":%q,"sessionId":%q,"created":%s,"created_at":%s,"engine_session":%q,"session":{"id":%q,"session_id":%q,"object":"session","model":"sd-fast","type":"skydive","created":%s,"created_at":%s}}`, evJSON, id, id, id, currentSdpSID, currentSdpSID, id, id, id, currentSdpSID, currentSdpSID)
				case 36:
					payload = `{"type":"error","event_id":"event_test","error":{"message":"test","type":"test_error","code":"test","param":""}}`
				case 37:
					payload = `{}`
				case 38:
					payload = fmt.Sprintf(`{%s,"session":{"id":%q,"type":"session.created","event_id":%q},"answer":{"session":{"id":%q}},"sessionID":%q}`, evJSON, id, ev, id, id)
				case 40:
					payload = fmt.Sprintf(`{%s,"id":%q,"session_id":%q,"sessionID":%q,"sessionId":%q,"app_session_id":%q,"appSessionID":%q,"app_server_session_id":%q,"appServerSessionID":%q,"engine_session_id":%q,"answer_session_id":%q,"transceiver_session_id":%q,"created":%s,"created_at":%s,"session":{"id":%q,"session_id":%q,"sessionID":%q,"object":"session","created":%s,"created_at":%s}}`, evJSON, id, id, id, id, id, id, id, id, id, id, id, currentSdpVer, currentSdpVer, id, id, id, currentSdpVer, currentSdpVer)
				case 41:
					payload = fmt.Sprintf(`{%s,"id":%q,"session_id":%q,"sessionID":%q,"app_session_id":%q,"app_server_session_id":%q,"created":true,"session":{"id":%q,"session_id":%q,"sessionID":%q,"created":true}}`, evJSON, id, id, id, id, id, id, id, id)
				case 42:
					payload = fmt.Sprintf(`{%s,"created":%f,"session":{"id":%q}}`, evJSON, float64(time.Now().Unix()-978307200), id)
				case 43:
					payload = fmt.Sprintf(`{%s,"created":%f,"session":{"id":%q}}`, evJSON, float64(time.Now().Unix()), id)
				case 44:
					payload = fmt.Sprintf(`{%s,"created":%d,"session":{"id":%q}}`, evJSON, time.Now().UnixMilli(), id)
				case 45:
					payload = fmt.Sprintf(`{%s,"created":%q,"session":{"id":%q}}`, evJSON, time.Now().UTC().Format("2006-01-02T15:04:05Z"), id)
				case 46:
					payload = fmt.Sprintf(`{%s,"created":%f,"id":%q,"session_id":%q}`, evJSON, float64(time.Now().Unix()-978307200), id, id)
				case 47:
					payload = fmt.Sprintf(`{%s,"created":%s,"session":{"id":%q}}`, evJSON, currentOfferVer, id)
				case 48:
					payload = fmt.Sprintf(`{%s,"created":%s,"id":%q,"session_id":%q,"session":{"id":%q,"created":%s}}`, evJSON, currentOfferVer, id, id, id, currentOfferVer)
				case 49:
					payload = fmt.Sprintf(`{%s,"created":%s,"session":{"id":%q}}`, evJSON, currentOfferSID, id)
				case 50:
					payload = fmt.Sprintf(`{%s,"created":%s}`, evJSON, currentOfferVer)
				case 52:
					payload = fmt.Sprintf(`{%s,"session":%q,"created":%s}`, evJSON, id, currentSdpVer)
				case 53:
					payload = fmt.Sprintf(`{%s,"session":%q,"created":%f}`, evJSON, id, float64(time.Now().Unix()-978307200))
				case 54:
					payload = fmt.Sprintf(`{%s,"session":%q,"created":%d}`, evJSON, id, time.Now().UnixMilli())
				case 55:
					payload = fmt.Sprintf(`{%s,"sessionID":%q,"session":%q,"session_id":%q,"created":%s}`, evJSON, id, id, id, currentSdpVer)
				case 56:
					payload = fmt.Sprintf(`{%s,"session":%q,"created":0}`, evJSON, id)
				case 57:
					payload = fmt.Sprintf(`{%s,"session":%q,"created":1}`, evJSON, id)
				case 60:
					obj := fmt.Sprintf(`"id":%q,"session_id":%q,"sessionID":%q,"sessionId":%q,"created":%s,"created_at":%s,"session":{"id":%q,"session_id":%q,"sessionID":%q,"created":%s}}`, id, id, id, id, currentSdpVer, currentSdpVer, id, id, id, currentSdpVer)
					payload = fmt.Sprintf(`{%s,"id":%q,"session_id":%q,"sessionID":%q,"sessionId":%q,"created":%s,"created_at":%s,"session":{"id":%q,"session_id":%q,"sessionID":%q,"created":%s},"payload":{%s},"data":{%s},"body":{%s},"content":{%s},"created":{%s},"session_created":{%s},"result":{%s},"info":{%s},"metadata":{%s},"details":{%s},"event_data":{%s},"message":{%s}}`, evJSON, id, id, id, id, currentSdpVer, currentSdpVer, id, id, id, currentSdpVer, obj, obj, obj, obj, obj, obj, obj, obj, obj, obj, obj, obj)
				case 61:
					obj := fmt.Sprintf(`"id":%q,"session_id":%q,"created":%s}`, id, id, currentOfferVer)
					payload = fmt.Sprintf(`{%s,"payload":{%s},"data":{%s},"session_created":{%s},"created":{%s},"session":{"id":%q,"session_id":%q,"created":%s}}`, evJSON, obj, obj, obj, obj, id, id, currentOfferVer)
				case 62:
					payload = fmt.Sprintf(`{%s,"created":%q}`, evJSON, id)
				case 63:
					payload = fmt.Sprintf(`{%s,"created":%q,"session":{"id":%q}}`, evJSON, id, id)
				case 64:
					payload = fmt.Sprintf(`{%s,"created":%q}`, evJSON, currentOfferSID)
				case 65:
					payload = fmt.Sprintf(`{%s,"created":%q}`, evJSON, currentSdpSID)
				case 66:
					payload = fmt.Sprintf(`{%s,"created":%q}`, evJSON, currentHistoryID)
				case 67:
					payload = fmt.Sprintf(`{%s,"created":%q}`, evJSON, currentStateID)
				case 68:
					payload = fmt.Sprintf(`{%s,"created":%q,"session":%q,"id":%q}`, evJSON, id, id, id)
				case 69:
					payload = fmt.Sprintf(`{"type":"session.created","created":%q}`, id)
				case 70:
					payload = fmt.Sprintf(`{%s,"created":{"id":%q}}`, evJSON, id)
				case 71:
					payload = fmt.Sprintf(`{%s,"created":{"session":{"id":%q}}}`, evJSON, id)
				case 72:
					payload = fmt.Sprintf(`{%s,"created":%q}`, evJSON, strings.TrimPrefix(id, "rtc_u187_"))
				case 73:
					payload = fmt.Sprintf(`{%s,"session":{"created":%q}}`, evJSON, id)
				case 74:
					payload = fmt.Sprintf(`{%s,"created":%q,"event":"session.created"}`, evJSON, id)
				case 75:
					payload = fmt.Sprintf(`{%s,"created":%q,"payload":%q}`, evJSON, id, id)
				case 76:
					payload = fmt.Sprintf(`{%s,"created":[%q,%q,null]}`, evJSON, id, id)
				case 77:
					payload = fmt.Sprintf(`{%s,"created":[%q,%q,0]}`, evJSON, id, id)
				case 78:
					payload = fmt.Sprintf(`{%s,"created":{"_0":%q,"_1":%q,"stateRevision":0}}`, evJSON, id, id)
				case 79:
					payload = fmt.Sprintf(`{%s,"created":{"sessionID":%q,"requestID":%q,"stateRevision":0}}`, evJSON, id, id)
				case 80:
					payload = fmt.Sprintf(`{%s,"created":[%q,null,null]}`, evJSON, id)
				case 81:
					payload = fmt.Sprintf(`{%s,"created":{"session":%q,"history":%q,"stateRevision":0}}`, evJSON, id, id)
				case 82:
					payload = fmt.Sprintf(`{"type":"created","event_id":%q,"created":[%q,%q,null]}`, ev, id, id)
				case 83:
					payload = fmt.Sprintf(`{"type":"created","event_id":%q,"created":%q}`, ev, id)
				case 84:
					payload = fmt.Sprintf(`{"type":"created","event_id":%q,"session":%q}`, ev, id)
				case 85:
					payload = fmt.Sprintf(`{%s,"created":{"_0":%q,"_1":%q,"stateRevision":null}}`, evJSON, id, id)
				case 86:
					payload = fmt.Sprintf(`{%s,"created":{"session":%q,"request":%q,"stateRevision":0}}`, evJSON, id, id)
				case 88:
					payload = fmt.Sprintf(`{"type":"created","event_id":%q,"created":{"session_id":%q,"session":%q,"id":%q,"stateRevision":0,"state_revision":0,"history":{"windowIndex":0},"windowIndex":0}}`, ev, id, id, id)
				case 89:
					payload = fmt.Sprintf(`{%s,"created":{"session_id":%q,"session":%q,"id":%q,"stateRevision":0,"state_revision":0,"history":{"windowIndex":0},"windowIndex":0}}`, evJSON, id, id, id)
				case 90:
					payload = fmt.Sprintf(`{"type":"created","event_id":%q,"created":[%q,%q,0,{"windowIndex":0}]}`, ev, id, id)
				case 91:
					payload = fmt.Sprintf(`{"type":"session.created","event_id":%q,"session":%q,"stateRevision":0,"history":{"windowIndex":0}}`, ev, id)
				case 92:
					payload = fmt.Sprintf(`{%s,"created":{"_0":%q,"_1":%q,"stateRevision":0,"history":[{"windowIndex":0}],"windowIndex":0}}`, evJSON, id, id)
				case 93:
					payload = fmt.Sprintf(`{%s,"created":[%q,%q,0,{"stateRevision":0,"history":[{"windowIndex":0}]}]}`, evJSON, id, id)
				case 94:
					payload = fmt.Sprintf(`{%s,"created":{"session":%q,"id":%q,"stateRevision":0,"history":[{"windowIndex":0}]}}`, evJSON, id, id)
				case 95:
					payload = fmt.Sprintf(`{%s,"created":{"_0":%q,"_1":%q,"stateRevision":null,"history":[]}}`, evJSON, id, id)
				case 96:
					payload = fmt.Sprintf(`{%s,"created":{"_0":%q,"_1":%q,"stateRevision":0,"history":[[{"windowIndex":0}]]}}`, evJSON, id, id)
				case 97:
					payload = fmt.Sprintf(`{%s,"created":{"session":%q,"stateRevision":0,"history":[[0]]}}`, evJSON, id)
				case 98:
					payload = fmt.Sprintf(`{%s,"created":[%q,%q,0,[[0]]]}`, evJSON, id, id)
				case 99:
					payload = fmt.Sprintf(`{%s,"created":{"session":%q,"id":%q,"history":[[{"windowIndex":0}]],"windowIndex":0,"stateRevision":0}}`, evJSON, id, id)
				case 100:
					payload = fmt.Sprintf(`{"type":"session.created","event_id":%q,"session":%q,"stateRevision":0,"history":[]}`, ev, id)
				case 101:
					payload = fmt.Sprintf(`{"type":"session.created","event_id":%q,"session":%q,"id":%q,"submissionID":%q,"stateRevision":0,"history":[]}`, ev, id, id, id)
				case 102:
					payload = fmt.Sprintf(`{"type":"session.created","event_id":%q,"session":{"id":%q},"stateRevision":0,"history":{"windowIndex":0}}`, ev, id)
				case 103:
					payload = fmt.Sprintf(`{"type":"session.created","event_id":%q,"session":%q,"stateRevision":0,"history":[[{"windowIndex":0}]]}`, ev, id)
				case 104:
					payload = fmt.Sprintf(`{"type":"session.created","event_id":%q,"created":{"session":%q,"stateRevision":0,"history":[]}}`, ev, id)
				case 105:
					payload = fmt.Sprintf(`{"type":"session.created","event_id":%q,"created":{"session":%q,"id":%q,"stateRevision":0,"history":[],"windowIndex":0}}`, ev, id, id)
				case 106:
					payload = fmt.Sprintf(`{"type":"created","event_id":%q,"session":%q,"stateRevision":0,"history":[]}`, ev, id)
				case 107:
					payload = fmt.Sprintf(`{"type":"session.created","event_id":%q,"created":[%q,{"stateRevision":0,"history":[[{"windowIndex":0}]]}]}`, ev, id)
				case 108:
					payload = fmt.Sprintf(`{"type":"session.created","event_id":%q,"created":{"_0":%q,"_1":%q,"stateRevision":null,"history":null}}`, ev, id, id)
				case 110:
					payload = fmt.Sprintf(`{"type":"session.created","event_id":%q,"created":{"session":%q,"stateRevision":0,"history":[[{"windowIndex":0}]]}}`, ev, id)
				case 111:
					payload = fmt.Sprintf(`{"type":"session.created","event_id":%q,"created":{"sessionID":%q,"submissionID":%q,"stateRevision":0,"history":[[{"windowIndex":0}]]}}`, ev, id, id)
				case 112:
					payload = fmt.Sprintf(`{"type":"session.created","event_id":%q,"created":{"sessionID":%q,"id":%q,"stateRevision":0,"history":[[{"windowIndex":0}]]}}`, ev, id, id)
				case 113:
					payload = fmt.Sprintf(`{"type":"session.created","event_id":%q,"created":[%q,0,[[{"windowIndex":0}]]]}`, ev, id)
				case 114:
					payload = fmt.Sprintf(`{"type":"session.created","event_id":%q,"created":{"_0":%q,"_1":%q,"stateRevision":0,"history":[{"windowIndex":0}]}}`, ev, id, id)
				case 115:
					payload = fmt.Sprintf(`{"type":"session.created","event_id":%q,"created":{"_0":%q,"_1":%q,"stateRevision":0,"history":[[{"windowIndex":0}]]}}`, ev, id, id)
				case 120:
					payload = fmt.Sprintf(`{"type":"session.created","event_id":%q,"session":{"id":%q}}`, ev, id)
				case 121:
					payload = fmt.Sprintf(`{"type":"session.created","event_id":%q,"session":{"id":%q,"stateRevision":0,"history":null,"windowIndex":0}}`, ev, id)
				case 122:
					payload = fmt.Sprintf(`{"type":"session.created","event_id":%q,"session":{"id":%q,"stateRevision":1,"windowIndex":0,"history":{"windowIndex":0}}}`, ev, id)
				case 124:
					payload = fmt.Sprintf(`{"type":"session.created","event_id":%q,"session":{"id":%q,"state_revision":0,"history":null,"window_index":0}}`, ev, id)
				case 125:
					payload = fmt.Sprintf(`{"type":"session.created","event_id":%q,"session":{"id":%q,"state_revision":0,"window_index":0}}`, ev, id)
				case 126:
					payload = fmt.Sprintf(`{"type":"session.created","event_id":%q,"session":{"id":%q,"state_revision":0,"history":{"window_index":0,"session_id":%q,"id":%q},"window_index":0}}`, ev, id, id, id)
				case 127:
					payload = fmt.Sprintf(`{"type":"session.created","event_id":%q,"session":{"id":%q,"state_revision":0,"window_index":0}}`, ev, currentSdpSID)
				case 128:
					payload = fmt.Sprintf(`{"type":"session.created","event_id":%q,"session":{"id":%q,"state_revision":0,"window_index":0}}`, ev, currentOfferSID)
				case 130:
					payload = fmt.Sprintf(`{"type":"session.created","event_id":%q,"session":{"id":%q,"state_revision":%d,"history":%s,"window_index":0}}`, ev, id, currentStateRevision, currentHistoryRaw)
				case 131:
					payload = fmt.Sprintf(`{"type":"session.created","event_id":%q,"session":{"id":%q,"state_revision":%d,"history":%s,"window_index":%d}}`, ev, id, currentStateRevision, currentHistoryRaw, currentHistoryNumber)
				case 132:
					payload = fmt.Sprintf(`{"type":"session.created","event_id":%q,"session":{"id":%q,"state_revision":0,"history":%s,"window_index":0}}`, ev, id, currentHistoryRaw)
				case 133:
					var hm map[string]any
					_ = json.Unmarshal([]byte(currentHistoryRaw), &hm)
					hid, _ := hm["id"].(string)
					payload = fmt.Sprintf(`{"type":"session.created","event_id":%q,"session":{"id":%q,"state_revision":%d,"history":%s,"window_index":0}}`, ev, hid, currentStateRevision, currentHistoryRaw)
				default:
					payload = fmt.Sprintf(`{%s,"created":%q}`, evJSON, id)
				}
				appendLog(dcPath, fmt.Sprintf("variant=%d", variant))
				if err := negotiatedDC.SendText(payload); err != nil {
					appendLog(dcPath, "dc0 send error: "+err.Error())
				} else {
					appendLog(dcPath, "dc0 sent: "+payload)
				}
			})
			negotiatedDC.OnClose(func() {
				micMu.Lock()
				if currentDC == negotiatedDC {
					currentDC = nil
				}
				queueSpeechLocked()
				micMu.Unlock()
				mirrorRemoteInk(map[string]any{"type": "computer.annotations.clear"})
				appendLog(dcPath, "dc0 closed")
			})
			negotiatedDC.OnMessage(func(msg webrtc.DataChannelMessage) {
				preview := msg.Data
				if len(preview) > 900 {
					preview = preview[:900]
				}
				appendLog(dcPath, fmt.Sprintf("dc0 msg binary=%v len=%d data=%s", msg.IsString, len(msg.Data), string(preview)))
				var in map[string]any
				if json.Unmarshal(msg.Data, &in) == nil {
					if t, _ := in["type"].(string); t == "computer.command.results" || t == "client.error" {
						// publish results to the in-memory bus for low-latency agent feedback
						if t == "computer.command.results" {
							if rs, ok := in["results"].([]any); ok {
								for _, ri := range rs {
									if rm, ok := ri.(map[string]any); ok {
										code, _ := rm["code"].(string)
										if code == "stale_context" {
											continue
										}
										st, _ := rm["status"].(string)
										cid, _ := rm["command_id"].(string)
										if strings.HasPrefix(cid, "clr_done") && st == "succeeded" {
											pendingClear.Store(false)
										}
										select {
										case resultCh <- cmdResult{ID: cid, Status: st, Code: code, At: time.Now()}:
										default:
										}
									}
								}
							}
						} else {
							cid, _ := in["command_id"].(string)
							msg, _ := in["message"].(string)
							code, _ := in["code"].(string)
							select {
							case resultCh <- cmdResult{ID: cid, Status: "error", Code: code, Msg: msg, At: time.Now()}:
							default:
							}
						}
						var cids []string
						if rs, ok := in["results"].([]any); ok {
							for _, ri := range rs {
								if rm, ok := ri.(map[string]any); ok {
									code, _ := rm["code"].(string)
									if code == "stale_context" || code == "invalid_command" {
										continue
									}
									if cid, ok := rm["command_id"].(string); ok {
										cids = append(cids, cid)
									}
								}
							}
						}
						if t == "client.error" {
							if cid, ok := in["command_id"].(string); ok {
								cids = append(cids, cid)
							}
						}
						for _, cid := range cids {
							idx := strings.LastIndex(cid, "_")
							if idx < 0 {
								continue
							}
							var v int64
							if _, err := fmt.Sscanf(cid[idx+1:], "%d", &v); err == nil && v > 1000000000000 {
								frameMu.Lock()
								knownFrameTS = v
								knownFrameAt = time.Now()
								frameMu.Unlock()
							}
						}
					}
					if t, _ := in["type"].(string); t == "session.close" {
						appendLog(dcPath, "app session.close - waiting for reconnect")
						micMu.Lock()
						if currentDC == negotiatedDC {
							currentDC = nil
						}
						queueSpeechLocked()
						micMu.Unlock()
						mirrorRemoteInk(map[string]any{"type": "computer.annotations.clear"})
					}
					if t, _ := in["type"].(string); t == "input.text.append" {
						text, _ := in["text"].(string)
						ev, _ := in["event_id"].(string)
						sub, _ := in["submission_id"].(string)
						accepted := map[string]any{
							"type": "input.accepted", "event_id": "event_" + randomID(),
							"delivery": "inference_transport", "client_event_id": ev,
						}
						if sub != "" {
							accepted["submission_id"] = sub
						}
						ab, _ := json.Marshal(accepted)
						appendLog(dcPath, "send accepted: "+string(ab))
						_ = negotiatedDC.SendText(string(ab))
						go handlePrompt(text, negotiatedDC)
					}
				}
			})
		}
	}
	// negotiated extra
	for extraID := uint16(1); extraID <= 4; extraID++ {
		idc := extraID
		neg2 := true
		edc, eerr := pc.CreateDataChannel("", &webrtc.DataChannelInit{Negotiated: &neg2, ID: &idc})
		if eerr == nil {
			edc.OnMessage(func(msg webrtc.DataChannelMessage) {
				pv := msg.Data
				if len(pv) > 900 {
					pv = pv[:900]
				}
				appendLog(dcPath, fmt.Sprintf("dc%d msg binary=%v len=%d data=%s", idc, msg.IsString, len(msg.Data), string(pv)))
			})
		}
	}
	pc.OnTrack(func(track *webrtc.TrackRemote, receiver *webrtc.RTPReceiver) {
		logf(`{"track":%q,"codec":%q,"ssrc":%d}`, track.Kind().String(), track.Codec().MimeType, track.SSRC())
		isAudio := track.Kind().String() == "audio"
		if !isAudio {
			go func(recv *webrtc.RTPReceiver) {
				n := 0
				for {
					pkts, _, err := recv.ReadRTCP()
					if err != nil {
						return
					}
					for _, p := range pkts {
						if sr, ok := p.(*rtcp.SenderReport); ok {
							videoMu.Lock()
							videoSRNtpRaw = sr.NTPTime
							videoSRRtp = sr.RTPTime
							haveVideoSR = true
							videoMu.Unlock()
							logf(`{"rtcp_sr":true,"ssrc":%d,"ntp":%d,"rtp":%d,"packets":%d,"octets":%d,"wallms":%d}`, sr.SSRC, sr.NTPTime, sr.RTPTime, sr.PacketCount, sr.OctetCount, time.Now().UnixMilli()+2208988800000)
						} else if n < 5 {
							logf(`{"rtcp_other":%q}`, fmt.Sprintf("%T", p))
						}
					}
					n++
				}
			}(receiver)
		}
		if isAudio {
			micMu.Lock()
			if !micStarted {
				micStarted = true
				go micLoop()
			}
			micMu.Unlock()
		}
		go func() {
			n := 0
			for {
				pkt, attrs, err := track.ReadRTP()
				if err != nil {
					return
				}
				if !isAudio && pkt != nil {
					videoMu.Lock()
					latestVideoRtp = pkt.Timestamp
					haveVideoPkt = true
					videoMu.Unlock()
					if len(pkt.Payload) > 0 {
						h264OnRTP(pkt.Payload, pkt.Marker)
					}
				}
				if !isAudio && pkt != nil && n < 3 {
					extHex := ""
					for _, eid := range pkt.GetExtensionIDs() {
						extHex += fmt.Sprintf("%d:%s,", eid, hex.EncodeToString(pkt.GetExtension(eid)))
					}
					payloadPrefix := ""
					if len(pkt.Payload) > 0 {
						l := len(pkt.Payload)
						if l > 32 {
							l = 32
						}
						payloadPrefix = hex.EncodeToString(pkt.Payload[:l])
					}
					logf(`{"video_pkt":%d,"ts":%d,"seq":%d,"marker":%v,"ext":%q,"attrs":%q,"payload":%q,"extflag":%v,"wallms":%d}`, n, pkt.Timestamp, pkt.SequenceNumber, pkt.Marker, extHex, fmt.Sprintf("%v", attrs), payloadPrefix, pkt.Header.Extension, time.Now().UnixMilli()+2208988800000)
				}
				if isAudio && pkt != nil && len(pkt.Payload) > 0 {
					audioDbgN++
					if audioDbgN <= 12 {
						extHex := ""
						for _, eid := range pkt.GetExtensionIDs() {
							extHex += fmt.Sprintf("%d:%s,", eid, hex.EncodeToString(pkt.GetExtension(eid)))
						}
						logf(`{"audio_pkt":%d,"seq":%d,"ts":%d,"mk":%v,"extflag":%v,"ext":%q,"payload_len":%d}`, audioDbgN, pkt.SequenceNumber, pkt.Timestamp, pkt.Marker, pkt.Header.Extension, extHex, len(pkt.Payload))
					}
					micMu.Lock()
					cp := append([]byte(nil), pkt.Payload...)
					inTTS := ttsBusy || time.Now().Before(ttsUntil)
					if inTTS {
						ttsEchoPackets = append(ttsEchoPackets, cp)
						if len(ttsEchoPackets) > 1200 {
							ttsEchoPackets = ttsEchoPackets[len(ttsEchoPackets)-1200:]
						}
					}
					if !inTTS || bargeInEnabled.Load() {
						lastAudioAt = time.Now()
						micPackets = append(micPackets, cp)
						if len(micPackets) > 250 {
							micPackets = micPackets[len(micPackets)-250:]
						}
						if speechOn && len(speechPackets) < 700 {
							speechPackets = append(speechPackets, cp)
						}
					}
					micMu.Unlock()
				}
				n++
				if n == 1 || n%200 == 0 {
					logf(`{"rtp":%q,"count":%d}`, track.Kind().String(), n)
				}
			}
		}()
	})
	pc.OnDataChannel(func(dc *webrtc.DataChannel) {
		appendLog(dcPath, fmt.Sprintf("datachannel fired label=%s id=%d", dc.Label(), dc.ID()))
		dc.OnOpen(func() {
			appendLog(dcPath, "datachannel onopen")
		})
		dc.OnMessage(func(msg webrtc.DataChannelMessage) {
			text := ""
			preview := msg.Data
			if len(preview) > 400 {
				preview = preview[:400]
			}
			text = string(preview)
			appendLog(dcPath, fmt.Sprintf("dc msg binary=%v len=%d utf8=%q hex=%s", msg.IsString, len(msg.Data), text, hex.EncodeToString(preview[:min(len(preview), 80)])))
		})
	})
	_ = os.WriteFile("/tmp/sky_offer.sdp", []byte(req.Transport.SDP), 0o666)
	for _, line := range strings.Split(req.Transport.SDP, "\r\n") {
		if strings.HasPrefix(line, "o=") {
			parts := strings.Fields(line)
			if len(parts) >= 3 {
				currentOfferSID, currentOfferVer = parts[1], parts[2]
			}
		}
	}
	logf(`{"offer_sid":%q,"offer_ver":%q}`, currentOfferSID, currentOfferVer)
	{
		var sess map[string]json.RawMessage
		_ = json.Unmarshal(req.Session, &sess)
		var hist struct {
			ID string `json:"id"`
		}
		if raw, ok := sess["history"]; ok {
			_ = json.Unmarshal(raw, &hist)
		}
		currentHistoryID = hist.ID
		var snap struct {
			LastUpdate string `json:"last_update_id"`
		}
		if raw, ok := sess["state_snapshot"]; ok {
			_ = json.Unmarshal(raw, &snap)
		}
		currentStateID = snap.LastUpdate
		logf(`{"history_id":%q,"state_id":%q}`, currentHistoryID, currentStateID)
	}
	logf(`{"ondatachannel_hooked":true}`)
	offer := webrtc.SessionDescription{Type: webrtc.SDPTypeOffer, SDP: req.Transport.SDP}
	if err := pc.SetRemoteDescription(offer); err != nil {
		logf(`{"srd_error":%q}`, err.Error())
		http.Error(w, "srd error", 500)
		return
	}
	if tr, terr := webrtc.NewTrackLocalStaticSample(webrtc.RTPCodecCapability{MimeType: webrtc.MimeTypeOpus, ClockRate: 48000, Channels: 2}, "audio", "skydive"); terr == nil {
		audioTrack = tr
		_, _ = pc.AddTrack(tr)
	}
	answer, err := pc.CreateAnswer(nil)
	if err != nil {
		logf(`{"answer_error":%q}`, err.Error())
		http.Error(w, "answer error", 500)
		return
	}
	gatherComplete := webrtc.GatheringCompletePromise(pc)
	if err := pc.SetLocalDescription(answer); err != nil {
		logf(`{"sld_error":%q}`, err.Error())
		http.Error(w, "sld error", 500)
		return
	}
	<-gatherComplete
	local := pc.LocalDescription()
	_ = os.WriteFile("/tmp/sky_answer.sdp", []byte(local.SDP), 0o666)
	sessionID := "rtc_u187_" + randomID()
	currentSessionID = sessionID
	for _, line := range strings.Split(local.SDP, "\r\n") {
		if strings.HasPrefix(line, "o=") {
			parts := strings.Fields(line)
			if len(parts) >= 3 {
				currentSdpSID, currentSdpVer = parts[1], parts[2]
			}
		}
	}
	logf(`{"sdp_sid":%q,"sdp_ver":%q}`, currentSdpSID, currentSdpVer)
	answerSDP := local.SDP
	if idx := strings.Index(req.Transport.SDP, "a=sctp-init:"); idx >= 0 {
		rest := req.Transport.SDP[idx:]
		line := rest
		if nl := strings.Index(rest, "\r\n"); nl >= 0 {
			line = rest[:nl]
		}
		if !strings.Contains(answerSDP, "a=sctp-init:") {
			answerSDP = strings.Replace(answerSDP, "a=sctp-port:5000\r\n", "a=sctp-port:5000\r\n"+line+"\r\n", 1)
		}
		logf(`{"sctp_init_copied":%q}`, line)
	}
	response := map[string]any{
		"session":   map[string]any{"id": sessionID},
		"transport": map[string]any{"type": "webrtc", "sdp": answerSDP},
	}
	enc, _ := json.Marshal(response)
	logf(`{"signal_response_len":%d}`, len(enc))
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(201)
	w.Write(enc)
	return
}

func handler(w http.ResponseWriter, r *http.Request) {
	pre, _ := json.Marshal(map[string]any{"host": r.Host, "method": r.Method, "path": r.URL.String()})
	logf("%s", pre)
	if r.Body != nil && r.URL.Path != "/realtime/sd" {
		body, _ := io.ReadAll(io.LimitReader(r.Body, 1<<20))
		if len(body) > 0 && !strings.Contains(r.URL.Path, "otlp") && !strings.Contains(r.URL.Path, "rgstr") {
			cap := body
			if len(cap) > 256 {
				cap = cap[:256]
			}
			post, _ := json.Marshal(map[string]any{"path": r.URL.Path, "body": string(cap)})
			logf("%s", post)
		}
	}
	w.Header().Set("Content-Type", "application/json")
	switch {
	case strings.Contains(r.URL.Path, "wham/usage"):
		now := time.Now().Unix()
		win := func(sec int64) map[string]any {
			return map[string]any{
				"used_percent": 0, "limit_window_seconds": sec, "reset_after_seconds": sec,
				"reset_at": now + sec,
				// camelCase aliases for good measure
				"usedPercent": 0, "limitWindowSeconds": sec, "resetAfterSeconds": sec, "resetAt": now + sec,
			}
		}
		pw, sw := win(18000), win(604800)
		usage := map[string]any{
			"plan_type": "pro", "planType": "pro",
			"rate_limit": map[string]any{
				"allowed": true, "limit_reached": false,
				"primary_window": pw, "secondary_window": sw,
				"has_credits": true, "exhausted_reset_at": nil,
				"limitReached": false, "primaryWindow": pw, "secondaryWindow": sw,
			},
			"rateLimit": map[string]any{
				"allowed": true, "limit_reached": false, "limitReached": false,
				"primary_window": pw, "secondary_window": sw,
				"primaryWindow": pw, "secondaryWindow": sw, "has_credits": true, "hasCredits": true,
			},
			"primary_window": pw, "secondary_window": sw, "primaryWindow": pw, "secondaryWindow": sw,
			"credits":     map[string]any{"balance": 999, "has_credits": true, "unlimited": true, "hasCredits": true},
			"has_credits": true, "hasCredits": true, "unlimited": true,
			"rate_limit_reached": false, "rateLimitReached": false,
			"rate_limit_reached_type": nil, "rateLimitReachedType": nil,
			"rate_limit_upsell": nil, "rateLimitUpsell": nil,
			"rate_limit_warning": nil, "rateLimitWarning": nil,
			"sidebar_usage_warnings": []any{}, "credit_warnings": []any{}, "creditWarnings": []any{},
			"blocked_model_slug": nil, "blockedModelSlug": nil,
			"exhausted_reset_at": nil, "exhaustedResetAt": nil,
			"used_percent": 0, "usedPercent": 0, "limit_reached": false,
			"limit_window_seconds": 18000, "reset_at": now + 18000,
			"allowed": true, "confirmed": true, "confirmed_with_voice": true, "stay_disconnected": false,
			"recovery": "allowed",
		}
		w.WriteHeader(200)
		_ = json.NewEncoder(w).Encode(usage)
	case strings.Contains(r.URL.Path, "tbo/primary"):
		w.WriteHeader(200)
		io.WriteString(w, `{}`)
	case strings.Contains(r.URL.Path, "/realtime/sd"):
		handleSignal(w, r)
	case strings.Contains(r.URL.Path, "rgstr") || strings.Contains(r.URL.Path, "initialize"):
		w.WriteHeader(200)
		io.WriteString(w, `{}`)
	default:
		w.WriteHeader(200)
		io.WriteString(w, `{}`)
	}
}

// ---- local admin / UAT API (plain HTTP on 127.0.0.1:8599) ----
func waitDC(d time.Duration) *webrtc.DataChannel {
	deadline := time.Now().Add(d)
	for time.Now().Before(deadline) {
		micMu.Lock()
		dc := currentDC
		busy := micBusy
		micMu.Unlock()
		if dc != nil && !busy {
			return dc
		}
		time.Sleep(120 * time.Millisecond)
	}
	return nil
}

func startAdmin() {
	mux := http.NewServeMux()
	mux.HandleFunc("/obs", handleObs)
	mux.HandleFunc("/fused.png", func(w http.ResponseWriter, r *http.Request) {
		http.ServeFile(w, r, "/tmp/sky_fused.png")
	})
	mux.HandleFunc("/fused.json", func(w http.ResponseWriter, r *http.Request) {
		http.ServeFile(w, r, "/tmp/sky_fused.json")
	})
	mux.HandleFunc("/sim_mic", handleSimMic)
	mux.HandleFunc("/display", handleDisplay)
	mux.HandleFunc("/listen", handleListen)
	mux.HandleFunc("/self", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(selfAwareness())
	})
	mux.HandleFunc("/interrupt", func(w http.ResponseWriter, r *http.Request) {
		interruptTTS()
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, `{"ok":true}`)
	})
	mux.HandleFunc("/restart", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{"ok": true, "restarting": true})
		if f, ok := w.(http.Flusher); ok {
			f.Flush()
		}
		logf(`{"restart_requested":true}`)
		go func() {
			time.Sleep(300 * time.Millisecond)
			clearAnnotations(currentDC)
			time.Sleep(150 * time.Millisecond)
			os.Exit(1)
		}()
	})
	mux.HandleFunc("/tts_volume", func(w http.ResponseWriter, r *http.Request) {
		v := 0.0
		if q := r.URL.Query().Get("v"); q != "" {
			fmt.Sscanf(q, "%f", &v)
		} else if r.Method == http.MethodPost {
			var req struct {
				Volume float64 `json:"volume"`
			}
			if json.NewDecoder(r.Body).Decode(&req) == nil {
				v = req.Volume
			}
		}
		got := setTTSVolume(v)
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{"ok": true, "volume": got})
	})
	mux.HandleFunc("/window", func(w http.ResponseWriter, r *http.Request) {
		name := r.URL.Query().Get("name")
		win, obs, found := observeLocalWindow(name)
		w.Header().Set("Content-Type", "application/json")
		if !found {
			_ = json.NewEncoder(w).Encode(map[string]any{"ok": true, "found": false})
			return
		}
		_ = json.NewEncoder(w).Encode(map[string]any{"ok": true, "found": true, "app": win.App, "title": win.Title, "items": obs.Items})
	})
	mux.HandleFunc("/act", handleAct)
	mux.HandleFunc("/agent", handleAgent)
	mux.HandleFunc("/status", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		micMu.Lock()
		has := currentDC != nil
		micMu.Unlock()
		micMu.Lock()
		busy := micBusy
		micMu.Unlock()
		_ = json.NewEncoder(w).Encode(map[string]any{
			"dc": has, "busy": busy, "session": currentSessionID, "frame_ntp_ms": latestFrameNTPms(),
			"videoSR": haveVideoSR, "videoPkt": haveVideoPkt, "cairn": cairnURL(),
			"inference_mode": skyCfg.InferenceMode, "variant": skyCfg.Skydive.Variant,
		})
	})
	mux.HandleFunc("/event", func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(io.LimitReader(r.Body, 1<<20))
		micMu.Lock()
		dc := currentDC
		micMu.Unlock()
		if dc == nil {
			http.Error(w, "no dc", 503)
			return
		}
		err := dc.SendText(string(body))
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{"sent": err == nil, "err": fmt.Sprint(err)})
	})
	mux.HandleFunc("/send", func(w http.ResponseWriter, r *http.Request) {
		var req struct {
			Name    string `json:"name"`
			Command any    `json:"command"`
			Base    int64  `json:"base_ms"`
			Stale   bool   `json:"stale"`
		}
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			http.Error(w, "bad json", 400)
			return
		}
		var dc *webrtc.DataChannel
		if req.Stale {
			// wire-validity probes only need a live channel, not an idle turn
			dl := time.Now().Add(8 * time.Second)
			for time.Now().Before(dl) {
				micMu.Lock()
				dc = currentDC
				micMu.Unlock()
				if dc != nil {
					break
				}
				time.Sleep(80 * time.Millisecond)
			}
		} else {
			dc = waitDC(12 * time.Second)
		}
		if dc == nil {
			http.Error(w, "no dc", 503)
			return
		}
		if req.Name == "" {
			req.Name = "t"
		}
		baseOff := req.Base
		if baseOff == 0 {
			baseOff = -1600
		}
		if req.Stale {
			ts := latestFrameNTPms() - 60000
			ev := map[string]any{"type": "computer.commands", "event_id": "event_" + randomID(), "batch_seq": nextBatchSeq(), "updates": []map[string]any{{
				"op": "ready", "command_id": req.Name + "_stale",
				"input_video_capture_ntp_ms": ts,
				"command":                    req.Command,
			}}}
			cb, _ := json.Marshal(ev)
			_ = dc.SendText(string(cb))
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(map[string]any{"ok": true, "stale": true, "name": req.Name})
			return
		}
		seq := 0
		baseTS := latestFrameNTPms()
		for b := baseOff; b < 200; b += 150 {
			ts := baseTS
			updates := []map[string]any{}
			for k := 0; k < 150; k++ {
				off := b + int64(k)
				updates = append(updates, map[string]any{
					"op": "ready", "command_id": fmt.Sprintf("%s_%d_%d", req.Name, seq, off+2000),
					"input_video_capture_ntp_ms": ts + off,
					"command":                    req.Command,
				})
			}
			ev := map[string]any{"type": "computer.commands", "event_id": "event_" + randomID(), "batch_seq": nextBatchSeq(), "updates": updates}
			cb, _ := json.Marshal(ev)
			_ = dc.SendText(string(cb))
			seq++
			time.Sleep(85 * time.Millisecond)
		}
		appendLog(dcPath, "admin send "+req.Name)
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{"ok": true, "batches": seq, "name": req.Name})
	})
	mux.HandleFunc("/coord", func(w http.ResponseWriter, r *http.Request) {
		var req struct {
			Text string `json:"text"`
		}
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil || strings.TrimSpace(req.Text) == "" {
			http.Error(w, "bad json", 400)
			return
		}
		ans, pid, facts, ok := askCairn(req.Text, 25*time.Second)
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{"ok": ok, "answer": ans, "project": pid, "facts": facts})
	})
	mux.HandleFunc("/queue", func(w http.ResponseWriter, r *http.Request) {
		var req struct {
			Answer   string     `json:"answer"`
			Commands []namedCmd `json:"commands"`
		}
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			http.Error(w, "bad json", 400)
			return
		}
		suiteMu.Lock()
		suiteQueue = append(suiteQueue, req.Commands...)
		if req.Answer != "" {
			forcedAnswer = req.Answer
		}
		suiteMu.Unlock()
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, `{"ok":true}`)
	})
	mux.HandleFunc("/turn", func(w http.ResponseWriter, r *http.Request) {
		var req struct {
			Text     string     `json:"text"`
			Answer   string     `json:"answer"`
			Commands []namedCmd `json:"commands"`
		}
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil || strings.TrimSpace(req.Text) == "" {
			http.Error(w, "bad json", 400)
			return
		}
		dc := waitDC(20 * time.Second)
		if dc == nil {
			http.Error(w, "no dc", 503)
			return
		}
		suiteMu.Lock()
		suiteQueue = append(suiteQueue, req.Commands...)
		forcedAnswer = req.Answer
		suiteMu.Unlock()
		ab, _ := json.Marshal(map[string]any{"type": "input.accepted", "event_id": "event_" + randomID(),
			"delivery": "inference_transport", "client_event_id": "event_" + randomID()})
		_ = dc.SendText(string(ab))
		appendLog(dcPath, "admin turn: "+req.Text)
		go handlePrompt(req.Text, dc)
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, `{"ok":true}`)
	})
	mux.HandleFunc("/prompt", func(w http.ResponseWriter, r *http.Request) {
		var req struct {
			Text string `json:"text"`
		}
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil || strings.TrimSpace(req.Text) == "" {
			http.Error(w, "bad json", 400)
			return
		}
		// Admin UAT prompt: don't block 20s for a dead app channel; local voice
		// now works with dc nil via skyctl fallback.
		dc := waitDC(2 * time.Second)
		appendLog(dcPath, "admin prompt: "+req.Text)
		go handlePrompt(req.Text, dc)
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, `{"ok":true}`)
	})
	addr := skyCfg.Skydive.AdminListen
	if v := os.Getenv("SKY_ADMIN"); v != "" {
		addr = v
	}
	if addr == "" {
		addr = "127.0.0.1:8599"
	}
	go func() { _ = http.ListenAndServe(addr, mux) }()
	logf(`{"admin_listen":%q}`, addr)
}

func main() {
	skyHome, _ = os.UserHomeDir()
	if v := strings.TrimSpace(os.Getenv("HOME")); v != "" {
		skyHome = v
	}
	initLocalListen()
	cfg, err := settings.LoadOrMigrate(skyHome)
	if err == nil {
		skyCfg = cfg
	}
	// Unified config is the single source of truth; explicit env vars still win.
	if os.Getenv("SKY_LOG") == "" && strings.TrimSpace(skyCfg.Skydive.Log) != "" {
		logPath = skyCfg.Skydive.Log
	}
	if os.Getenv("SKY_DC_LOG") == "" && strings.TrimSpace(skyCfg.Skydive.DCLog) != "" {
		dcPath = skyCfg.Skydive.DCLog
	}
	if skyCfg.Preflight.Auto {
		preflight.RefreshAsync(skyHome, false)
	}
	startTopologyDiscovery(skyHome)
	go laneViewsLoop()
	go startAdmin()
	go startPhoneServer()
	go startVPIOListener()
	go startWorkflowRunner()
	go func() {
		ch := make(chan os.Signal, 1)
		signal.Notify(ch, syscall.SIGINT, syscall.SIGTERM)
		<-ch
		clearAnnotations(currentDC)
		time.Sleep(200 * time.Millisecond)
		os.Exit(0)
	}()
	factory := logging.NewDefaultLoggerFactory()
	factory.Writer = os.Stderr
	factory.DefaultLogLevel = logging.LogLevelError
	settingEngine := webrtc.SettingEngine{LoggerFactory: factory}
	pionAPI = webrtc.NewAPI(webrtc.WithSettingEngine(settingEngine))
	certDefault := skyCfg.Skydive.Cert
	if certDefault == "" {
		certDefault = "/Users/stacc/.unreal-agent/mitm/chain2.pem"
	}
	keyDefault := skyCfg.Skydive.Key
	if keyDefault == "" {
		keyDefault = "/Users/stacc/.unreal-agent/mitm/server2.key"
	}
	certPath := envOr("SKY_CERT", certDefault)
	keyPath := envOr("SKY_KEY", keyDefault)
	mux := http.NewServeMux()
	mux.HandleFunc("/", handler)
	server := &http.Server{Addr: "127.0.0.1:443", Handler: mux}
	go func() {
		s6 := &http.Server{Addr: "[::1]:443", Handler: mux}
		_ = s6.ListenAndServeTLS(certPath, keyPath)
	}()
	logf(`{"engine_listen":"127.0.0.1:443"}`)
	if err := server.ListenAndServeTLS(certPath, keyPath); err != nil {
		logf(`{"engine_error":%q}`, err.Error())
	}
}

func min(a, b int) int {
	if a < b {
		return a
	}
	return b
}

func readVariantIndex() int {
	if v := os.Getenv("SKY_VARIANT"); v != "" {
		n := 0
		fmt.Sscanf(strings.TrimSpace(v), "%d", &n)
		return n % 200
	}
	// Explicit scan flag wins over the pinned config variant so SKY_VARIANT_SCAN=1
	// actually scans even though the unified config defaults to variant 130.
	if os.Getenv("SKY_VARIANT_SCAN") == "1" {
		attemptMu.Lock()
		defer attemptMu.Unlock()
		data, _ := os.ReadFile("/tmp/sky_variant_idx")
		n := 0
		fmt.Sscanf(strings.TrimSpace(string(data)), "%d", &n)
		_ = os.WriteFile("/tmp/sky_variant_idx", []byte(fmt.Sprintf("%d\n", n+1)), 0o666)
		return n % 200
	}
	// Pinned to variant 130 (session.created matching the app's state revision +
	// history window) so reconnects/reopens never fall off the protocol.
	if skyCfg.Skydive.Variant > 0 {
		return skyCfg.Skydive.Variant
	}
	return 130
}

// safeTTSWav is a defense-in-depth loudness/runaway guard on TTS WAV data:
// rejects malformed, ultra-long (>10s), silent, or clipping output.
func safeTTSWav(data []byte, text string) (bool, float64) {
	if len(data) < 44 || string(data[:4]) != "RIFF" || string(data[8:12]) != "WAVE" {
		return false, 0
	}
	var sr, ch, bits int
	var dataOff, dataSize int
	for i := 12; i+8 <= len(data); {
		id := string(data[i : i+4])
		sz := int(binary.LittleEndian.Uint32(data[i+4 : i+8]))
		if id == "fmt " && i+8+16 <= len(data) {
			ch = int(binary.LittleEndian.Uint16(data[i+10 : i+12]))
			sr = int(binary.LittleEndian.Uint32(data[i+12 : i+16]))
			bits = int(binary.LittleEndian.Uint16(data[i+22 : i+24]))
		}
		if id == "data" {
			dataOff = i + 8
			dataSize = sz
			if dataOff+dataSize > len(data) {
				dataSize = len(data) - dataOff
			}
			break
		}
		i += 8 + sz + (sz & 1)
	}
	if sr <= 0 || ch <= 0 || bits != 16 || dataSize < 32 {
		return false, 0
	}
	dur := float64(dataSize) / float64(sr*ch*2)
	words := len(strings.Fields(text))
	// Match the TTS server guard: Soprano speaks numbers/acronyms slowly, so
	// allow up to ~0.9s per word (capped at 20s) to avoid cutting sentences.
	maxDur := 2.0 + float64(max(1, words))*0.9
	if maxDur > 20.0 {
		maxDur = 20.0
	}
	if dur <= 0.05 || dur > maxDur {
		return false, dur
	}
	peak := 0
	for i := dataOff; i+1 < dataOff+dataSize; i += 2 {
		v := int(int16(binary.LittleEndian.Uint16(data[i : i+2])))
		if v < 0 {
			v = -v
		}
		if v > peak {
			peak = v
		}
	}
	if peak == 0 || peak > 26000 {
		return false, dur
	}
	return true, dur
}

func playTTS(text string, tr *webrtc.TrackLocalStaticSample) {
	ttsPlayMu.Lock()
	defer ttsPlayMu.Unlock()
	bargeInEnabled.Store(false)
	defer func() {
		bargeInEnabled.Store(false)
		micMu.Lock()
		ttsBusy = false
		ttsUntil = time.Now().Add(200 * time.Millisecond)
		micMu.Unlock()
	}()
	t0 := time.Now()
	playPath := "/tmp/sky_tts_mlx.wav"
	backend := "mlx"
	data, terr := mlxTTSWav(text)
	if terr != nil || len(data) < 500 {
		// Never fall back to the macOS `say` voice; try peer again via the
		// audioServerBases loop in mlxTTSWav, otherwise just log and stay quiet.
		logf(`{"tts_unavailable":%q}`, fmt.Sprint(terr))
		return
	}
	if ok, dur := safeTTSWav(data, text); !ok {
		logf(`{"tts_rejected":true,"dur":%.2f,"bytes":%d,"text":%q}`, dur, len(data), truncRunes(text, 80))
		return
	}
	if werr := os.WriteFile(playPath, data, 0o644); werr != nil {
		logf(`{"tts_write_file_error":%q}`, werr.Error())
		return
	}
	if err := exec.Command("ffmpeg", "-y", "-loglevel", "error", "-i", playPath, "-ar", "48000", "-ac", "2", "-c:a", "libopus", "-b:a", "32k", "-frame_duration", "20", "-f", "ogg", "/tmp/sky_tts.opus").Run(); err != nil {
		logf(`{"tts_ffmpeg_error":%q}`, err.Error())
		return
	}
	data, err := os.ReadFile("/tmp/sky_tts.opus")
	if err != nil {
		return
	}
	if bytes.HasPrefix(data, []byte("ID3")) || bytes.HasPrefix(data, []byte("OggS")) == false {
		logf(`{"tts_bad_opus":true}`)
	}
	packets := parseOggPackets(data)
	audioPkts := 0
	for _, pkt := range packets {
		if len(pkt) > 0 && !bytes.HasPrefix(pkt, []byte("OpusHead")) && !bytes.HasPrefix(pkt, []byte("OpusTags")) {
			audioPkts++
		}
	}
	duration := time.Duration(audioPkts) * 20 * time.Millisecond
	ttsUntil = time.Now().Add(duration + 600*time.Millisecond)
	logf(`{"tts_start":true,"backend":%q,"synth_ms":%d,"packets":%d,"text":%q}`, backend, time.Since(t0).Milliseconds(), audioPkts, text)
	// Audible host playback: the Skydive app's remote-audio playback never
	// produced sound on mac1, so play the same synthesized file locally.
	micMu.Lock()
	ttsEchoPackets = nil
	micMu.Unlock()
	go func() {
		time.Sleep(650 * time.Millisecond)
		micMu.Lock()
		buf := append([][]byte(nil), ttsEchoPackets...)
		micMu.Unlock()
		if len(buf) >= 8 {
			if r, e := vadRMS(buf); e == nil {
				lastEchoRMS.Store(int64(r))
				allowed := bargeAllowed(r, int(lastAmbientRMS.Load()))
				bargeInEnabled.Store(allowed)
				logf(`{"tts_echo_rms":%d,"pkts":%d,"barge_in":%v}`, r, len(buf), allowed)
			}
		}
	}()
	playDone := make(chan error, 1)
	volStr := fmt.Sprintf("%.3f", getTTSVolume())
	ttsInterrupted.Store(false)
	playCmdMu.Lock()
	cmd := exec.Command("afplay", "-v", volStr, playPath)
	currentPlayCmd = cmd
	playCmdMu.Unlock()
	go func() {
		err := cmd.Run()
		if err != nil && !ttsInterrupted.Load() {
			// fall back to the logged-in user's audio session (tracked so
			// barge-in can stop it too)
			cmd2 := exec.Command("su", "stacc", "-c", "exec afplay -v "+volStr+" "+playPath)
			playCmdMu.Lock()
			currentPlayCmd = cmd2
			playCmdMu.Unlock()
			err = cmd2.Run()
		}
		playCmdMu.Lock()
		currentPlayCmd = nil
		playCmdMu.Unlock()
		playDone <- err
	}()
	// Do NOT send RTP on the WebRTC audio track: the Skydive app drops and
	// reconnects its session when server audio RTP arrives (observed right
	// after TTS), while we already play Soprano locally via afplay.
	_ = tr
	sent := audioPkts
	var playErr error
	select {
	case playErr = <-playDone:
	case <-time.After(duration + 4*time.Second):
		playErr = fmt.Errorf("afplay timeout")
	}
	if playErr != nil {
		logf(`{"tts_play_error":%q}`, playErr.Error())
	}
	ttsUntil = time.Now().Add(250 * time.Millisecond)
	// AEC debug capture: latest TTS echo heard by the mic + reference WAV.
	micMu.Lock()
	eb := append([][]byte(nil), ttsEchoPackets...)
	micMu.Unlock()
	if len(eb) >= 20 {
		_ = os.WriteFile("/tmp/sky_aec_mic.ogg", buildOggOpus(eb), 0o644)
		if d, e := os.ReadFile(playPath); e == nil {
			_ = os.WriteFile("/tmp/sky_aec_ref.wav", d, 0o644)
		}
		logf(`{"aec_capture":true,"pkts":%d}`, len(eb))
	}
	logf(`{"tts_sent":%d,"text":%q,"play_ms":%d}`, sent, text, time.Since(t0).Milliseconds())
}

func parseOggPackets(data []byte) [][]byte {
	var out [][]byte
	var pending []byte
	i := 0
	for i+27 <= len(data) {
		if !bytes.Equal(data[i:i+4], []byte("OggS")) {
			i++
			continue
		}
		nseg := int(data[i+26])
		if i+27+nseg > len(data) {
			break
		}
		segs := data[i+27 : i+27+nseg]
		body := i + 27 + nseg
		pos := body
		for _, l := range segs {
			l := int(l)
			if pos+l > len(data) {
				return out
			}
			pending = append(pending, data[pos:pos+l]...)
			pos += l
			if l < 255 {
				cp := make([]byte, len(pending))
				copy(cp, pending)
				out = append(out, cp)
				pending = pending[:0]
			}
		}
		i = pos
	}
	return out
}

func cairnURL() string {
	if v := os.Getenv("SKY_CAIRN_URL"); v != "" {
		return strings.TrimRight(v, "/")
	}
	return skyCfg.CairnServerURL()
}

// askCairn coordinates a prompt through the Cairn fact/intent/hint swarm
// (pi workers behind the local divebar gateway). Returns the best answer,
// the Cairn project id and the collected facts.
func askCairn(prompt string, budget time.Duration) (string, string, []string, bool) {
	base := cairnURL()
	client := &http.Client{Timeout: 3 * time.Second}
	title := strings.TrimSpace(prompt)
	if r := []rune(title); len(r) > 60 {
		title = string(r[:60])
	}
	payload, _ := json.Marshal(map[string]any{
		"title":  title,
		"origin": "Local Mac controlled by divebar lanes, local tools and the hijacked Skydive session",
		"goal":   prompt, "bootstrap_enabled": true,
	})
	resp, err := client.Post(base+"/projects", "application/json", bytes.NewReader(payload))
	if err != nil {
		return "", "", nil, false
	}
	defer resp.Body.Close()
	var created struct {
		Project struct {
			ID string `json:"id"`
		} `json:"project"`
		ID string `json:"id"`
	}
	_ = json.NewDecoder(resp.Body).Decode(&created)
	pid := created.Project.ID
	if pid == "" {
		pid = created.ID
	}
	if pid == "" {
		return "", "", nil, false
	}
	deadline := time.Now().Add(budget)
	for time.Now().Before(deadline) {
		time.Sleep(700 * time.Millisecond)
		r, err := client.Get(base + "/projects/" + pid)
		if err != nil {
			continue
		}
		var d struct {
			Project struct {
				Status string `json:"status"`
			} `json:"project"`
			Facts []struct {
				ID          string `json:"id"`
				Description string `json:"description"`
			} `json:"facts"`
			Intents []struct {
				To          string `json:"to"`
				Description string `json:"description"`
				ConcludedAt string `json:"concluded_at"`
			} `json:"intents"`
		}
		err = json.NewDecoder(r.Body).Decode(&d)
		r.Body.Close()
		if err != nil {
			continue
		}
		var facts []string
		for _, f := range d.Facts {
			if f.ID == "origin" || f.ID == "goal" {
				continue
			}
			if strings.TrimSpace(f.Description) != "" {
				facts = append(facts, strings.TrimSpace(f.Description))
			}
		}
		if d.Project.Status == "completed" {
			answer := ""
			if len(facts) > 0 {
				answer = facts[len(facts)-1]
			}
			for _, in := range d.Intents {
				if in.To == "goal" && strings.TrimSpace(in.Description) != "" && answer == "" {
					answer = strings.TrimSpace(in.Description)
				}
			}
			if answer != "" {
				return answer, pid, facts, true
			}
		}
	}
	return "", pid, nil, false
}

func askDivebar(prompt string) string {
	trimmed := strings.TrimSpace(prompt)
	if trimmed == "" {
		return "I didn't catch that."
	}
	client := &http.Client{Timeout: 120 * time.Second}
	body, _ := json.Marshal(map[string]any{"text": trimmed, "max_rounds": 1, "speak": false})
	resp, err := client.Post("http://127.0.0.1:8494/api/command", "application/json", bytes.NewReader(body))
	if err != nil {
		logf(`{"divebar_command_error":%q}`, err.Error())
		return fallbackAnswer(trimmed)
	}
	defer resp.Body.Close()
	var cmd struct {
		ID string `json:"id"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&cmd); err != nil || cmd.ID == "" {
		logf(`{"divebar_command_decode_error":%q}`, fmt.Sprint(err))
		return fallbackAnswer(trimmed)
	}
	deadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) {
		time.Sleep(400 * time.Millisecond)
		r, err := client.Get("http://127.0.0.1:8494/api/command/" + cmd.ID)
		if err != nil {
			continue
		}
		var snap struct {
			Status string `json:"status"`
			Answer string `json:"answer"`
			Error  string `json:"error"`
		}
		_ = json.NewDecoder(r.Body).Decode(&snap)
		r.Body.Close()
		if snap.Status == "done" && strings.TrimSpace(snap.Answer) != "" {
			return snap.Answer
		}
		if snap.Status == "error" {
			logf(`{"divebar_command_status":"error","error":%q}`, snap.Error)
			return fallbackAnswer(trimmed)
		}
	}
	logf(`{"divebar_command_timeout":true}`)
	return fallbackAnswer(trimmed)
}

func fallbackAnswer(prompt string) string {
	body, _ := json.Marshal(map[string]any{
		"model": "deepseek-flash",
		"messages": []map[string]string{
			{"role": "system", "content": "You are divebar, a concise voice assistant."},
			{"role": "user", "content": prompt},
		},
	})
	client := &http.Client{Timeout: 60 * time.Second}
	resp, err := client.Post("http://127.0.0.1:8484/v1/chat/completions", "application/json", bytes.NewReader(body))
	if err != nil {
		return "Sorry, I didn't get that."
	}
	defer resp.Body.Close()
	var out struct {
		Choices []struct {
			Message struct {
				Content string `json:"content"`
			} `json:"message"`
		} `json:"choices"`
	}
	if json.NewDecoder(resp.Body).Decode(&out) == nil && len(out.Choices) > 0 && strings.TrimSpace(out.Choices[0].Message.Content) != "" {
		return strings.TrimSpace(out.Choices[0].Message.Content)
	}
	return "Sorry, I didn't get that."
}

func shapePoints(shape string) []string {
	var pts [][2]int
	switch shape {
	case "circle", "ring", "oval":
		cx, cy, r := 420, 280, 120
		for i := 0; i <= 32; i++ {
			a := float64(i) * 2 * math.Pi / 32
			pts = append(pts, [2]int{cx + int(float64(r)*math.Cos(a)), cy + int(float64(r)*math.Sin(a))})
		}
	case "heart":
		raw := [][2]int{{412, 212}, {372, 172}, {332, 172}, {302, 202}, {302, 242}, {332, 282}, {412, 352}, {492, 282}, {522, 242}, {522, 202}, {492, 172}, {452, 172}, {412, 212}}
		pts = raw
	case "line":
		pts = [][2]int{{220, 240}, {620, 380}}
	case "triangle":
		pts = [][2]int{{400, 160}, {560, 380}, {240, 380}, {400, 160}}
	default: // box / rectangle / square
		pts = [][2]int{{300, 200}, {560, 200}, {560, 400}, {300, 400}, {300, 200}}
	}
	out := make([]string, 0, len(pts))
	for _, p := range pts {
		out = append(out, fmt.Sprintf("%d,%d", p[0], p[1]))
	}
	return out
}

func parseColor(lower, raw string) string {
	colors := map[string]string{"red": "#ff3b30", "green": "#00ff66", "blue": "#0a84ff", "yellow": "#ffd60a",
		"cyan": "#00e5ff", "magenta": "#ff00ff", "purple": "#bf5af2", "white": "#ffffff", "orange": "#ff9f0a", "pink": "#ff2d95"}
	for name, hex := range colors {
		if strings.Contains(lower, name) {
			return hex
		}
	}
	if m := regexp.MustCompile(`#[0-9a-fA-F]{6}`).FindString(raw); m != "" {
		return m
	}
	return "#22ccff"
}

// planTools maps an imperative prompt to concrete Skydive computer commands
// (click/type/press/ink draw/clear/inspect) so the hijacked session really
// acts instead of a text-only LLM answering "I can't see your screen".
func planTools(prompt string) ([]namedCmd, string) {
	raw := strings.TrimSpace(prompt)
	lower := strings.ToLower(raw)
	clean := strings.TrimLeft(lower, " !.")
	for _, pre := range []string{"please ", "just ", "can you ", "could you ", "go ahead and ", "literally ", "ok ", "hey divebar ", "hey skydive ", "skydive ", "divebar "} {
		for strings.HasPrefix(clean, pre) {
			clean = strings.TrimSpace(strings.TrimPrefix(clean, pre))
		}
	}
	var tools []namedCmd

	// clear / erase
	if regexp.MustCompile(`\b(clear|erase)\b.*\b(draw|ink|annot|screen|all)\b`).MatchString(clean) || clean == "clear" || clean == "clear it" {
		tools = append(tools, namedCmd{Name: "tool_clear", Command: map[string]any{"type": "computer.annotations.clear"}})
		return tools, "Cleared."
	}
	// inspect / look
	if regexp.MustCompile(`^(look|inspect|peek|screenshot)\b`).MatchString(clean) {
		tools = append(tools, namedCmd{Name: "tool_inspect", Command: map[string]any{"type": "computer.inspect"}})
		return tools, "Taking a look."
	}

	// click
	if m := regexp.MustCompile(`\bclick\b`).FindString(clean); m != "" {
		button := "left"
		if strings.Contains(clean, "right") {
			button = "right"
		} else if strings.Contains(clean, "middle") {
			button = "middle"
		}
		x, y := 0, 0
		found := false
		if cm := regexp.MustCompile(`(?:at|on)\s+(-?\d{1,4})\s*[,\s]\s*(-?\d{1,4})`).FindStringSubmatch(clean); len(cm) == 3 {
			fmt.Sscanf(cm[1], "%d", &x)
			fmt.Sscanf(cm[2], "%d", &y)
			found = true
		}
		if !found {
			// "anything/anywhere/somewhere": pick a varied but safe point in the picture (1024x660)
			seed := len(raw)*37 + int(time.Now().Unix()%251)
			x = 260 + seed%520
			y = 120 + (seed*7)%380
			found = true
		}
		if x < 8 {
			x = 8
		}
		if y < 8 {
			y = 8
		}
		if x > 1015 {
			x = 1015
		}
		if y > 650 {
			y = 650
		}
		n := 1
		if strings.Contains(clean, "double click") || strings.Contains(clean, "double-click") || strings.Contains(clean, "twice") {
			n = 2
		}
		for i := 0; i < n; i++ {
			tools = append(tools, namedCmd{Name: fmt.Sprintf("tool_click%d", i+1), Command: map[string]any{
				"type": "computer.click", "x": x, "y": y, "button": button,
			}})
		}
		return tools, fmt.Sprintf("Clicked %s at %d,%d.", button, x, y)
	}

	// press <key>
	if pm := regexp.MustCompile(`^press\s+([a-z0-9])\b`).FindStringSubmatch(clean); len(pm) == 2 {
		tools = append(tools, namedCmd{Name: "tool_press", Command: map[string]any{"type": "computer.press", "character": pm[1]}})
		return tools, "Pressed " + pm[1] + "."
	}
	if pm := regexp.MustCompile(`^press\s+(enter|return|space|tab|escape)\b`).FindStringSubmatch(clean); len(pm) == 2 {
		key := pm[1]
		if key == "enter" {
			key = "return"
		}
		tools = append(tools, namedCmd{Name: "tool_press", Command: map[string]any{"type": "computer.press", "key": key}})
		return tools, "Pressed " + pm[1] + "."
	}

	// type / write literal text
	if tm := regexp.MustCompile(`^(?:type|write|input|enter)\s+(?:out\s+)?[:"']?(.+?)["']?$`).FindStringSubmatch(raw); len(tm) == 2 && !strings.HasPrefix(clean, "type of") && !strings.Contains(clean, "a poem") {
		text := strings.TrimSpace(tm[1])
		if text != "" {
			tools = append(tools, namedCmd{Name: "tool_type", Command: map[string]any{"type": "computer.text", "text": text}})
			return tools, "Typing " + text + "."
		}
	}

	// draw shapes / text
	if strings.HasPrefix(clean, "draw ") || strings.Contains(clean, " draw ") {
		color := parseColor(clean, raw)
		if strings.Contains(clean, "text") || strings.Contains(clean, "word") {
			if wm := regexp.MustCompile(`(?:draw\s+(?:the\s+)?(?:word|text)\s+)(.+)$`).FindStringSubmatch(raw); len(wm) == 2 {
				txt := strings.TrimSpace(wm[1])
				tools = append(tools, namedCmd{Name: "tool_textdraw", Command: map[string]any{
					"type": "computer.ink", "tool": "text1", "color": color, "size": 28,
					"points": []string{"180,260"}, "text": txt,
				}})
				return tools, "Drew the text."
			}
		}
		shape := "box"
		for _, cand := range []string{"circle", "ring", "heart", "triangle", "line", "rectangle", "square", "box"} {
			if strings.Contains(clean, cand) {
				shape = cand
				break
			}
		}
		pts := shapePoints(shape)
		tools = append(tools, namedCmd{Name: "tool_draw_" + shape, Command: map[string]any{
			"type": "computer.ink", "tool": "pen", "color": color, "size": 7, "points": pts,
		}})
		return tools, "Drew a " + shape + "."
	}
	return nil, ""
}

// turnGen increments on every prompt so a delayed end-of-turn clear never
// erases the ink of a newer turn.
var turnGen atomic.Int64

// pendingClear is set when the local annotations still need undrawing; it is
// retried on each fresh data channel because the client often closes its
// session right as the answer finishes.
var pendingClear atomic.Bool

// freshSeq keeps sendFreshCommand command ids unique across turns.
var freshSeq atomic.Int64

// sendFreshCommand delivers one computer.commands update pinned to a live frame
// timestamp so the client accepts it, sweeping/retrying across frames when the
// first attempt is skipped as stale context.
func sendFreshCommand(dc *webrtc.DataChannel, name string, cmd any) bool {
	if dc == nil {
		return false
	}
	hit := false
	send := func(updates []map[string]any) {
		ev := map[string]any{"type": "computer.commands", "event_id": "event_" + randomID(), "batch_seq": nextBatchSeq(), "updates": updates}
		cb, _ := json.Marshal(ev)
		before := time.Now()
		_ = dc.SendText(string(cb))
		time.Sleep(45 * time.Millisecond)
		frameMu.Lock()
		if knownFrameAt.After(before) {
			hit = true
		}
		frameMu.Unlock()
	}
	build := func(base int64) []map[string]any {
		updates := []map[string]any{}
		for k := int64(0); k < 120; k++ {
			tsv := base + k
			updates = append(updates, map[string]any{
				"op": "ready", "command_id": fmt.Sprintf("%s_%d_%d", name, freshSeq.Add(1), tsv),
				"input_video_capture_ntp_ms": tsv,
				"command":                    cmd,
			})
		}
		return updates
	}
	frameMu.Lock()
	kts, kat := knownFrameTS, knownFrameAt
	frameMu.Unlock()
	if kts > 0 && time.Since(kat) < 6*time.Second {
		elapsed := time.Since(kat).Milliseconds()
		lo := kts - 10
		hi := kts + elapsed + 120
		if hi-lo > 700 {
			lo = kts + elapsed - 350
			hi = kts + elapsed + 350
		}
		for c0 := lo; c0 <= hi && !hit; c0 += 120 {
			send(build(c0))
		}
	}
	if !hit {
		for attempt := 0; attempt < 3 && !hit; attempt++ {
			if attempt > 0 {
				time.Sleep(120 * time.Millisecond)
			}
			base := latestFrameNTPms() - 350
			for b := int64(0); b < 1150 && !hit; b += 120 {
				send(build(base + b))
			}
		}
	}
	return hit
}

// clearAnnotations removes all ink on the local client and mirrors the clear to
// every remote RemoteInk overlay (undraw both screens).
func clearAnnotations(dc *webrtc.DataChannel) {
	cmd := map[string]any{"type": "computer.annotations.clear"}
	mirrorRemoteInk(cmd)
	pendingClear.Store(true)
	if dc == nil {
		return
	}
	if sendFreshCommand(dc, "clr_done", cmd) {
		appendLog(dcPath, "send draw clear")
	}
}

var maxMacRE = regexp.MustCompile(`(?i)\b(both|two|on|my|across|between|all)\s+max\b`)
var spokenDotRE = regexp.MustCompile(`(?i)\s+dot\s+(com|org|net|io|ai|dev|app|co)\b`)
var maxNounRE = regexp.MustCompile(`(?i)\bmax\s+(screens?|windows?|apps?|computers?|machines?)\b`)
var maxsRE = regexp.MustCompile(`(?i)\bmaxs\b`)

// normalizeTranscript fixes common STT homophones/repeats before routing.
// "both Max" is almost always "both Macs" in this voice-controlled two-Mac setup.
func normalizeTranscript(text string) string {
	s := strings.TrimSpace(text)
	s = maxMacRE.ReplaceAllString(s, "$1 Macs")
	s = maxNounRE.ReplaceAllString(s, "Mac $1")
	s = maxsRE.ReplaceAllString(s, "Macs")
	s = spokenDotRE.ReplaceAllString(s, ".$1")
	s = regexp.MustCompile(`(?i)\b(open|go to|navigate to|visit)\s+(?:acts|axe)\.com\b`).ReplaceAllString(s, "$1 x.com")
	s = regexp.MustCompile(`(?i)\b(acts|axe)\s+dot\s+com\b`).ReplaceAllString(s, "x.com")
	s = regexp.MustCompile(`(?i)\bopenx\.com\b`).ReplaceAllString(s, "open x.com")
	s = regexp.MustCompile(`(?i)\bopen\s+x\s+dot\s+com\b`).ReplaceAllString(s, "open x.com")
	words := strings.Fields(s)
	if len(words) > 1 {
		// Drop immediately repeated words and repeated 2-word phrases
		// ("all my all my current" -> "all my current").
		out := make([]string, 0, len(words))
		for i := 0; i < len(words); i++ {
			if len(out) >= 1 && strings.EqualFold(out[len(out)-1], words[i]) {
				continue
			}
			if i+1 < len(words) && len(out) >= 2 && strings.EqualFold(out[len(out)-2], words[i]) && strings.EqualFold(out[len(out)-1], words[i+1]) {
				i++
				continue
			}
			out = append(out, words[i])
		}
		s = strings.Join(out, " ")
	}
	return s
}

var openDomainRE = regexp.MustCompile(`\b(?:go to|navigate to|visit|open)\s+(?:a\s+new\s+tab\s+(?:and\s+)?(?:go\s+to\s+|to\s+)?)?(?:https?://)?([a-z0-9][a-z0-9.-]*\.[a-z]{2,}(?::[0-9]+)?(?:/\S*)?)`)

// extractOpenDomain pulls a URL/domain out of "open x.com" / "go to x.com" /
// "open a new tab and go to x.com" style requests.
func extractOpenDomain(low string) string {
	low = strings.ToLower(strings.TrimSpace(low))
	if m := openDomainRE.FindStringSubmatch(low); len(m) >= 2 {
		d := strings.TrimRight(m[1], ".,!?")
		if strings.Contains(d, ".") && !strings.HasSuffix(d, ".") {
			return d
		}
	}
	return ""
}

func handlePrompt(prompt string, dc *webrtc.DataChannel) {
	micMu.Lock()
	if micBusy {
		micMu.Unlock()
		return
	}
	micBusy = true
	micPackets = nil
	micCooldown = time.Now().Add(250 * time.Millisecond)
	micMu.Unlock()
	prompt = normalizeTranscript(prompt)
	agentDriven := os.Getenv("SKY_AGENT_OFF") != "1"
	suiteMu.Lock()
	extras := suiteQueue
	suiteQueue = nil
	suiteMu.Unlock()
	defer func() {
		micMu.Lock()
		micBusy = false
		micPackets = nil
		micCooldown = time.Now().Add(400 * time.Millisecond)
		micMu.Unlock()
	}()
	suiteMu.Lock()
	answer := forcedAnswer
	forcedAnswer = ""
	suiteMu.Unlock()
	// Deterministic URL opener: "open x.com", "can you open x.com",
	// "open a new tab and go to x.com" must be instant and reliable, and
	// must work even when the Skydive app session/channel is down.
	if answer == "" {
		if a, ok := tryDeterministicOpen(prompt); ok {
			answer = a
		}
	}
	// Instant conversational fast path (greetings/acks/filler-only), no LLM.
	if answer == "" {
		if a, ok := tryFastSmalltalk(prompt); ok {
			answer = a
			appendLog(dcPath, "smalltalk_fast: "+strings.ToLower(strings.TrimSpace(prompt)))
		}
	}
	tools, toolAnswer := planTools(prompt)
	// Deterministic light smalltalk: short, instant, and prevents long
	// "You're welcome! ..." replies that loop and block the mic.
	if answer == "" && dc != nil && !agentDriven {
		low := stripGreetingPrefix(strings.ToLower(strings.TrimSpace(prompt)))
		fillers := []string{"hey skydive, ", "hey skydive ", "skydive, ", "skydive ", "hey divebar, ", "hey divebar ", "divebar, ", "divebar ", "please "}
		for changed := true; changed; {
			changed = false
			for _, f := range fillers {
				if strings.HasPrefix(low, f) {
					low = strings.TrimSpace(strings.TrimPrefix(low, f))
					changed = true
				}
			}
		}
		low = strings.Join(strings.Fields(strings.ReplaceAll(low, ",", " ")), " ")
		low = strings.Trim(low, ".!? ")
		switch low {
		case "thank you", "thanks", "thanks a lot", "thank you so much", "thanks so much", "cheers", "thx", "appreciate it", "many thanks":
			answer = "Anytime."
			appendLog(dcPath, "smalltalk: thanks")
		case "hello", "hi", "hey", "hello skydive", "hi skydive", "hey skydive", "hello divebar", "hi divebar", "hey divebar", "hello there", "hi there":
			answer = "Hey! What can I do for you?"
			appendLog(dcPath, "smalltalk: greeting")
		}
	}
	// Deterministic screen query: answer straight from OCR on the frame we
	// decoded from Skydive's video stream (no LLM round-trip, and works even
	// when screencapture lacks TCC permission).
	if answer == "" && dc != nil && !agentDriven {
		low := stripGreetingPrefix(strings.ToLower(strings.TrimSpace(prompt)))
		fillers := []string{"hey skydive, ", "hey skydive ", "skydive, ", "skydive ", "hey divebar, ", "hey divebar ", "divebar, ", "divebar ", "please ", "can you ", "could you ", "just "}
		for changed := true; changed; {
			changed = false
			for _, f := range fillers {
				if strings.HasPrefix(low, f) {
					low = strings.TrimSpace(strings.TrimPrefix(low, f))
					changed = true
				}
			}
		}
		low = strings.Join(strings.Fields(strings.ReplaceAll(low, ",", " ")), " ")
		low = strings.Trim(low, ".!? ")
		if isScreenQuery(low) {
			obs := observeScreen()
			localWin := getSkyWindowsLocal()
			needPeers := strings.Contains(low, "both") || strings.Contains(low, "screens") || strings.Contains(low, "macs") || strings.Contains(low, "other")
			topoMu.RLock()
			nodes := append([]TopoNode(nil), topoSnapshot.Nodes...)
			topoMu.RUnlock()
			var peerAliases []string
			for _, n := range nodes {
				if n.Online && !n.Self {
					peerAliases = append(peerAliases, n.Alias)
				}
			}
			peerWins := map[string]skyWindowsInfo{}
			for _, alias := range peerAliases {
				if wi, werr := getSkyWindowsPeer(skyHome, alias); werr == nil {
					peerWins[alias] = wi
				}
			}
			winLists := []skyWindowsInfo{localWin}
			for _, wi := range peerWins {
				winLists = append(winLists, wi)
			}
			target, wantWindow := detectWindowTarget(low, winLists...)
			if wantWindow {
				var parts []string
				win, wobs, found := observeLocalWindow(target)
				if found {
					if win.HiddenBehind != "" {
						parts = append(parts, "this Mac "+win.App+" is hidden behind "+win.HiddenBehind)
					} else {
						parts = append(parts, "this Mac "+win.App+": "+briefObs(wobs))
					}
				}
				for _, alias := range peerAliases {
					pres := observePeerWindow(skyHome, alias, target)
					if pres.Found {
						if strings.HasPrefix(pres.Err, "hidden behind ") {
							parts = append(parts, alias+" "+pres.App+" is "+pres.Err)
						} else {
							parts = append(parts, alias+" "+pres.App+": "+briefObs(screenObs{App: pres.App, Items: pres.Items}))
						}
					}
				}
				if len(parts) == 0 {
					answer = "I couldn't find that window."
				} else {
					answer = "Window: " + strings.Join(parts, "; ") + "."
				}
				appendLog(dcPath, fmt.Sprintf("window_summary: target=%q parts=%d", target, len(parts)))
			} else if needPeers {
				peers := observePeerScreens(skyHome)
				localPNG, _ := os.ReadFile("/tmp/sky_cu.png")
				if fused, ferr := fuseScreenPNGs(localPNG, peers); ferr == nil {
					logf(`{"screen_fused":true,"bytes":%d,"peers":%d}`, len(fused), len(peers))
				} else {
					logf(`{"screen_fused_error":%q}`, fmt.Sprint(ferr))
				}
				metaPeers := map[string]any{}
				for alias, wi := range peerWins {
					metaPeers[alias] = map[string]any{"apps": crowdApps(wi, 8), "windows": wi.Windows, "screens": wi.Screens}
				}
				meta := map[string]any{
					"at":        time.Now().Format(time.RFC3339),
					"this_mac":  map[string]any{"apps": crowdApps(localWin, 8), "windows": localWin.Windows, "screens": localWin.Screens},
					"peers":     metaPeers,
					"fused_png": "/tmp/sky_fused.png",
				}
				if data, merr := json.MarshalIndent(meta, "", " "); merr == nil {
					_ = os.WriteFile("/tmp/sky_fused.json", data, 0o644)
				}
				var parts []string
				if apps := crowdApps(localWin, 4); len(apps) > 0 {
					parts = append(parts, "this Mac: "+strings.Join(apps, ", "))
				} else if obs.App != "" || len(obs.Items) > 0 {
					parts = append(parts, "this Mac: "+screenAppLabel(obs))
				}
				for _, p := range peers {
					if p.Err != "" {
						parts = append(parts, p.Alias+" unavailable")
					} else if wi, ok := peerWins[p.Alias]; ok {
						if apps := crowdApps(wi, 4); len(apps) > 0 {
							parts = append(parts, p.Alias+": "+strings.Join(apps, ", "))
						}
					} else if p.Obs.App != "" || len(p.Obs.Items) > 0 {
						parts = append(parts, p.Alias+": "+screenAppLabel(p.Obs))
					}
				}
				if len(parts) == 0 {
					answer = "I can't read either screen right now."
				} else {
					answer = "Fused " + fmt.Sprint(1+len(peers)) + " screens — " + strings.Join(parts, "; ") + "."
				}
			} else {
				answer = summarizeObs(obs)
			}
			appendLog(dcPath, fmt.Sprintf("screen_summary: app=%q items=%d both=%v window=%v", obs.App, len(obs.Items), needPeers, wantWindow))
		}
	}
	// Deterministic "open/launch <app>": resolve against installed apps and
	// launch directly so voice commands like "just open textedit" are instant
	// and never depend on STT/LLM wording.
	if answer == "" && dc != nil && !agentDriven {
		low := stripGreetingPrefix(strings.ToLower(strings.TrimSpace(prompt)))
		fillers := []string{"hey skydive, ", "hey skydive ", "skydive, ", "skydive ", "hey divebar, ", "hey divebar ", "divebar, ", "divebar ", "please ", "can you ", "could you ", "would you ", "i want you to ", "go and ", "just ", "also ", "now "}
		for changed := true; changed; {
			changed = false
			for _, f := range fillers {
				if strings.HasPrefix(low, f) {
					low = strings.TrimSpace(strings.TrimPrefix(low, f))
					changed = true
				}
			}
		}
		low = strings.ReplaceAll(low, ",", " ")
		low = strings.Join(strings.Fields(low), " ")
		low = strings.TrimRight(low, ".!? ")
		for changed := true; changed; {
			changed = false
			for _, suf := range []string{" please", " for me", " now"} {
				if strings.HasSuffix(low, suf) {
					low = strings.TrimSpace(strings.TrimSuffix(low, suf))
					changed = true
				}
			}
		}
		openRE := regexp.MustCompile(`^(?:open|launch|start|focus|bring up|pull up|put on|turn on)\s+(?:up\s+)?(?:the\s+)?(.+)$`)
		if m := openRE.FindStringSubmatch(low); len(m) == 2 {
			target := cleanAppTarget(m[1])
			if target != "" && len(strings.Fields(target)) <= 4 {
				if appName, _, _, ok := resolveAppTarget(target, 0, 0); ok {
					if err := exec.Command("open", "-a", appName).Run(); err == nil {
						answer = "Opened " + appName + "."
						appendLog(dcPath, "open_resolver: "+appName)
					}
				}
			}
		}
	}
	// Verbless STT fallback: "the Claude desktop app for me, please" (the
	// speaker's "open" clipped or dropped) -> open the named app when the
	// phrase clearly requests an action.
	if answer == "" && dc != nil && !agentDriven {
		low := stripGreetingPrefix(strings.ToLower(strings.TrimSpace(prompt)))
		requestHint := strings.Contains(low, "please") || strings.Contains(low, "for me") || strings.HasSuffix(strings.TrimSpace(low), " now")
		fillers := []string{"hey skydive, ", "hey skydive ", "skydive, ", "skydive ", "hey divebar, ", "hey divebar ", "divebar, ", "divebar ", "please ", "can you ", "could you ", "would you ", "i want you to ", "go and ", "just ", "also ", "now "}
		for changed := true; changed; {
			changed = false
			for _, f := range fillers {
				if strings.HasPrefix(low, f) {
					low = strings.TrimSpace(strings.TrimPrefix(low, f))
					changed = true
				}
			}
		}
		low = strings.ReplaceAll(low, ",", " ")
		low = strings.Join(strings.Fields(low), " ")
		low = strings.TrimRight(low, ".!? ")
		for changed := true; changed; {
			changed = false
			for _, suf := range []string{" please", " for me", " now"} {
				if strings.HasSuffix(low, suf) {
					low = strings.TrimSpace(strings.TrimSuffix(low, suf))
					changed = true
				}
			}
		}
		low = strings.TrimSpace(strings.TrimPrefix(low, "the "))
		hasVerb := regexp.MustCompile(`\b(close|quit|exit|kill|shut|stop|open|launch|start|focus|click|tap|press|type|draw|put on|turn on)\b`).MatchString(low)
		if requestHint && !hasVerb && low != "" {
			low = cleanAppTarget(low)
			if low != "" && len(strings.Fields(low)) <= 4 {
				if appName, _, _, ok := resolveAppTarget(low, 0, 0); ok {
					if err := exec.Command("open", "-a", appName).Run(); err == nil {
						answer = "Opened " + appName + "."
						appendLog(dcPath, "open_resolver_verbless: "+appName)
					}
				}
			}
		}
	}
	// Deterministic "close/quit <app>": resolve against installed/running apps
	// and quit gracefully (AppleScript, killall fallback). STT may mishear
	// "Claude" as "closed"; the app-name fuzzy matcher handles that.
	if answer == "" && dc != nil && !agentDriven {
		low := stripGreetingPrefix(strings.ToLower(strings.TrimSpace(prompt)))
		fillers := []string{"hey skydive, ", "hey skydive ", "skydive, ", "skydive ", "hey divebar, ", "hey divebar ", "divebar, ", "divebar ", "please ", "can you ", "could you ", "would you ", "i want you to ", "go and ", "just ", "also ", "now "}
		for changed := true; changed; {
			changed = false
			for _, f := range fillers {
				if strings.HasPrefix(low, f) {
					low = strings.TrimSpace(strings.TrimPrefix(low, f))
					changed = true
				}
			}
		}
		low = strings.ReplaceAll(low, ",", " ")
		low = strings.Join(strings.Fields(low), " ")
		low = strings.TrimRight(low, ".!? ")
		for changed := true; changed; {
			changed = false
			for _, suf := range []string{" please", " for me", " now"} {
				if strings.HasSuffix(low, suf) {
					low = strings.TrimSpace(strings.TrimSuffix(low, suf))
					changed = true
				}
			}
		}
		closeRE := regexp.MustCompile(`^(?:close|quit|exit|kill|shut down|shut|stop)\s+(?:down\s+)?(?:the\s+)?(.+)$`)
		if m := closeRE.FindStringSubmatch(low); len(m) == 2 {
			target := cleanAppTarget(m[1])
			if target != "" && len(strings.Fields(target)) <= 4 {
				if appName, _, _, ok := resolveAppTarget(target, 0, 0); ok {
					if appName != "Skydive" && appName != "skyengine" {
						err := exec.Command("osascript", "-e", fmt.Sprintf(`tell application %q to quit`, appName)).Run()
						if err != nil {
							_ = exec.Command("killall", appName).Run()
						}
						answer = "Closed " + appName + "."
						appendLog(dcPath, "close_resolver: "+appName)
					}
				}
			}
		}
	}
	// One agent, one persistent context per lane: every live prompt goes
	// through the model-driven observe -> decide -> act loop (the agent reads
	// windows, opens/focuses apps, clicks around to gather context and answers).
	// Deterministic resolvers only run when SKY_AGENT_OFF=1 or an answer was
	// forced by the admin/UAT harness.
	wantAgent := false
	agentPrompt := prompt
	lowPrompt := strings.ToLower(strings.TrimSpace(prompt))
	if answer == "" && agentDriven {
		wantAgent = true
		if strings.HasPrefix(lowPrompt, "/agent ") {
			agentPrompt = strings.TrimSpace(prompt[len("/agent "):])
		}
	}
	if answer == "" && !wantAgent && len(tools) > 0 {
		answer = toolAnswer
		tj, _ := json.Marshal(map[string]any{"tools": len(tools), "answer": toolAnswer})
		appendLog(dcPath, "tools: "+string(tj))
	}
	if answer == "" && !wantAgent {
		// near-realtime voice path: local 9B (fast) -> gateway -> Cairn -> divebar
		if ca, err := llmChat("You are divebar, a concise voice assistant with full control of this Mac (you can open and close apps, click, type, and use the computer). Never claim you cannot open, close, or control apps. Reply in ONE short spoken sentence (max 14 words). No markdown, no code, no JSON, no tool calls, no <|...|> or DSML tokens.", prompt); err == nil && strings.TrimSpace(ca) != "" {
			ca = cleanAnswer(ca)
			if ca != "" && !looksLikeToolJunk(ca) && !looksLikeRefusal(ca) && len([]rune(ca)) <= 420 && !strings.Contains(ca, "DSML") && !strings.Contains(ca, "<｜") {
				answer = shortenSpoken(ca, 150)
				appendLog(dcPath, "fast_answer")
			} else {
				appendLog(dcPath, "fast_answer_rejected: "+truncRunes(ca, 120))
				if looksLikeRefusal(ca) && dc != nil && os.Getenv("SKY_AGENT_OFF") != "1" {
					wantAgent = true
					agentPrompt = prompt
				}
			}
		}
	}
	// Deterministic "click on <target>": resolve the target against visible OCR text
	// and windows first (fast, accurate), instead of letting the model free-pick.
	if answer == "" && dc != nil && !agentDriven {
		low := stripGreetingPrefix(strings.ToLower(strings.TrimSpace(prompt)))
		fillers := []string{"please ", "hey skydive ", "hey skydive, ", "skydive ", "skydive, ", "hey divebar ", "divebar ", "can you ", "could you ", "i want you to ", "go and ", "just "}
		for _, f := range fillers {
			for strings.HasPrefix(low, f) {
				low = strings.TrimSpace(strings.TrimPrefix(low, f))
			}
		}
		clickRE := regexp.MustCompile(`^(?:click|tap)\s+(?:on\s+)?(.+)$`)
		if m := clickRE.FindStringSubmatch(low); len(m) == 2 && !strings.Contains(low, "anything") && !strings.Contains(low, "anywhere") {
			target := strings.TrimSpace(m[1])
			for _, junk := range []string{"the ", "app ", "application ", "desktop app ", "window "} {
				target = strings.TrimPrefix(target, junk)
			}
			target = strings.TrimSpace(strings.TrimSuffix(target, " app"))
			if target != "" {
				obs := observeScreen()
				picW, picH := pictureSize()
				best := ocrItem{}
				found := false
				// fuzzy: exact substring first, then first 4 chars (covers STT "cloud" -> "claude"? no; substring only)
				for _, it := range obs.Items {
					txt := strings.ToLower(strings.TrimSpace(it.Text))
					if txt == "" {
						continue
					}
					if strings.Contains(txt, target) || strings.Contains(target, txt) && len(txt) >= 4 {
						best = it
						found = true
						break
					}
				}
				if found {
					x := clampInt(int(best.NX*float64(picW)), 2, picW-3)
					y := clampInt(int(best.NY*float64(picH)), 2, picH-3)
					tools = []namedCmd{{Name: "tool_click", Command: map[string]any{"type": "computer.click", "x": x, "y": y, "button": "left"}}}
					answer = fmt.Sprintf("Clicked %s at %d,%d.", target, x, y)
					wantAgent = false
					appendLog(dcPath, "click_resolver: "+target)
				} else if appName, x, y, ok := resolveAppTarget(target, picW, picH); ok {
					if x > 0 && y > 0 {
						_ = exec.Command("open", "-a", appName).Run()
						time.Sleep(350 * time.Millisecond)
						tools = []namedCmd{{Name: "tool_click", Command: map[string]any{"type": "computer.click", "x": x, "y": y, "button": "left"}}}
						answer = fmt.Sprintf("Clicked %s at %d,%d.", appName, x, y)
						appendLog(dcPath, "click_resolver_app: "+appName)
					} else {
						if err := exec.Command("open", "-a", appName).Run(); err == nil {
							answer = "Opened " + appName + "."
							appendLog(dcPath, "click_resolver_open: "+appName)
						}
					}
					wantAgent = false
				} else {
					// last resort: try launching/focusing it literally
					if out, err := exec.Command("open", "-a", target).CombinedOutput(); err == nil {
						_ = out
						answer = "Opened " + target + "."
						wantAgent = false
						appendLog(dcPath, "click_resolver_open: "+target)
					}
				}
			}
		}
	}
	if answer == "" && !wantAgent && os.Getenv("SKY_COORD") != "off" {
		if ca, pid, facts, ok := askCairn(prompt, 6*time.Second); ok {
			answer = ca
			fj, _ := json.Marshal(map[string]any{"coord": "cairn", "project": pid, "facts": len(facts)})
			appendLog(dcPath, "coord: "+string(fj))
		}
	}
	if answer == "" && !wantAgent {
		answer = shortenSpoken(cleanAnswer(askDivebar(prompt)), 240)
	}
	if answer != "" {
		answer = shortenSpoken(cleanAnswer(answer), 200)
	}
	if !wantAgent {
		appendLog(dcPath, "answer: "+answer)
	}
	var ttsOnce sync.Once
	launchTTS := func() {
		ttsOnce.Do(func() {
			if strings.TrimSpace(answer) == "" {
				return
			}
			gen := turnGen.Add(1)
			tr := audioTrack
			micMu.Lock()
			ttsBusy = true
			micPackets = nil
			speechOn = false
			speechPackets = nil
			speechSilentTicks = 0
			micMu.Unlock()
			go func(text string) {
				playTTS(text, tr)
				// undraw both screens once the answer has been spoken
				if turnGen.Load() == gen {
					clearAnnotations(dc)
				}
			}(answer)
		})
	}
	// Non-agent answers are final already: start TTS synthesis/playback now so
	// it overlaps the ink drawing instead of waiting for it to finish.
	if !wantAgent {
		launchTTS()
	}
	if dc != nil {
		ts := latestFrameNTPms()
		inspectEv := map[string]any{
			"type": "computer.inspect.started", "event_id": "event_" + randomID(),
			"input_video_capture_ntp_ms": ts,
		}
		ib, _ := json.Marshal(inspectEv)
		appendLog(dcPath, "send inspect: "+string(ib))
		_ = dc.SendText(string(ib))
		time.Sleep(40 * time.Millisecond)
		keepStop := make(chan struct{})
		go func() {
			t := time.NewTicker(1500 * time.Millisecond)
			defer t.Stop()
			for {
				select {
				case <-keepStop:
					return
				case <-t.C:
					kts := latestFrameNTPms()
					kev := map[string]any{"type": "computer.inspect.started", "event_id": "event_" + randomID(), "input_video_capture_ntp_ms": kts}
					kb, _ := json.Marshal(kev)
					_ = dc.SendText(string(kb))
				}
			}
		}()
		seq := 0
		sendScan := func(name string, cmd any, stale ...bool) {
			mirrorRemoteInk(cmd)
			if len(stale) > 0 && stale[0] {
				ts := latestFrameNTPms() - 60000
				ev := map[string]any{"type": "computer.commands", "event_id": "event_" + randomID(), "batch_seq": nextBatchSeq(), "updates": []map[string]any{{
					"op": "ready", "command_id": name + "_stale",
					"input_video_capture_ntp_ms": ts,
					"command":                    cmd,
				}}}
				cb, _ := json.Marshal(ev)
				_ = dc.SendText(string(cb))
				appendLog(dcPath, "send draw "+name)
				return
			}
			estimate := func() int64 {
				frameMu.Lock()
				kts, kat := knownFrameTS, knownFrameAt
				frameMu.Unlock()
				if kts > 0 && time.Since(kat) < 4000*time.Millisecond {
					return kts + time.Since(kat).Milliseconds()
				}
				return latestFrameNTPms()
			}
			sideEffect := true
			if m, ok := cmd.(map[string]any); ok {
				if t, _ := m["type"].(string); t == "computer.ink" || t == "computer.annotations.clear" || t == "computer.polyline" || t == "computer.canvas" || t == "computer.label.updated" {
					sideEffect = false
				}
			}
			// Send exactly ONE ready update per attempt (single timestamp) and wait
			// for its result before retrying. Blasting a window of timestamped
			// updates made the app execute the same type/hotkey/press command many
			// times (e.g. "Terminal" 8-13x). Offsets probe nearby frame stamps.
			offsets := []int64{0, -16, 16, -33}
			if !sideEffect {
				offsets = []int64{0, -16}
			}
			for attempt, off := range offsets {
				seq++
				prefix := fmt.Sprintf("%s_%d", name, seq)
				center := estimate() + off
				updates := []map[string]any{{
					"op": "ready", "command_id": fmt.Sprintf("%s_%d", prefix, center),
					"input_video_capture_ntp_ms": center, "command": cmd,
				}}
				ev := map[string]any{"type": "computer.commands", "event_id": "event_" + randomID(), "batch_seq": nextBatchSeq(), "updates": updates}
				cb, _ := json.Marshal(ev)
				_ = dc.SendText(string(cb))
				if !sideEffect {
					time.Sleep(40 * time.Millisecond)
					continue
				}
				deadline := time.Now().Add(350 * time.Millisecond)
				succeeded := false
				for time.Now().Before(deadline) && !succeeded {
					select {
					case r := <-resultCh:
						if strings.HasPrefix(r.ID, prefix+"_") && (r.Status == "succeeded" || r.Status == "interrupted") {
							succeeded = true
						}
					case <-time.After(8 * time.Millisecond):
					}
				}
				if succeeded {
					break
				}
				if attempt < len(offsets)-1 {
					time.Sleep(25 * time.Millisecond)
				}
			}
			appendLog(dcPath, "send draw "+name)
		}
		sendScan("clr", map[string]any{"type": "computer.annotations.clear"})
		if wantAgent {
			ans, summary := runComputerUse(agentPrompt, sendScan, 6)
			appendLog(dcPath, "agent: "+summary)
			if strings.TrimSpace(ans) == "" {
				// fallback to deterministic tool router if the model failed
				fbTools, fbAnswer := planTools(prompt)
				for _, t := range fbTools {
					sendScan(t.Name, t.Command, false)
				}
				if fbAnswer != "" {
					ans = fbAnswer
				} else if ca, err := llmChat("You are divebar, a concise voice assistant. Reply in ONE short spoken sentence (max 14 words).", prompt); err == nil && strings.TrimSpace(ca) != "" {
					ans = shortenSpoken(cleanAnswer(ca), 150)
				} else {
					ans = "Sorry, I couldn't finish that."
				}
			}
			answer = shortenSpoken(cleanAnswer(ans), 200)
			appendLog(dcPath, "answer: "+answer)
			launchTTS()
		} else {
			for _, t := range tools {
				sendScan(t.Name, t.Command, false)
			}
		}
		lines := wrapAnswer(answer, 68, 4)
		for i, line := range lines {
			sendScan("txt", map[string]any{
				"type": "computer.ink", "tool": "text1", "color": "#00e5ff", "size": 22,
				"points": []string{fmt.Sprintf("70,%d", 500+i*28)}, "text": line,
			})
		}
		sendScan("pen", map[string]any{
			"type": "computer.ink", "tool": "pen", "color": "#ff3355", "size": 7,
			"points": []string{"60,620", "60,642", "960,642", "960,620"},
		})
		for _, ex := range extras {
			sendScan(ex.Name, ex.Command, ex.Stale)
		}
		close(keepStop)
	}
	if dc == nil {
		// Local computer-use fallback: run the same lane agent loop with
		// direct CGEvent execution (skyctl) when the app channel is down.
		localSend := func(name string, cmd any, stale ...bool) {
			_ = execCUCommandLocal(name, cmd)
		}
		if wantAgent {
			ans, summary := runComputerUse(agentPrompt, localSend, 6)
			appendLog(dcPath, "agent_local: "+summary)
			if strings.TrimSpace(ans) == "" {
				fbTools, fbAnswer := planTools(prompt)
				for _, t := range fbTools {
					localSend(t.Name, t.Command, false)
				}
				if fbAnswer != "" {
					ans = fbAnswer
				} else if ca, err := llmChat("You are divebar, a concise voice assistant. Reply in ONE short spoken sentence (max 14 words).", prompt); err == nil && strings.TrimSpace(ca) != "" {
					ans = shortenSpoken(cleanAnswer(ca), 150)
				} else {
					ans = "Sorry, I couldn't finish that."
				}
			}
			answer = shortenSpoken(cleanAnswer(ans), 200)
			appendLog(dcPath, "answer: "+answer)
			launchTTS()
		} else {
			for _, t := range tools {
				localSend(t.Name, t.Command, false)
			}
			for _, ex := range extras {
				localSend(ex.Name, ex.Command, ex.Stale)
			}
		}
	}
	if dc != nil {
		label := map[string]any{
			"type": "computer.label.updated", "event_id": "event_" + randomID(),
			"label_id": randomID(), "title": answer,
		}
		lb, _ := json.Marshal(label)
		appendLog(dcPath, "send label: "+string(lb))
		_ = dc.SendText(string(lb))
	}
	launchTTS()
	micMu.Lock()
	micPackets = nil
	micCooldown = time.Now().Add(200 * time.Millisecond)
	micMu.Unlock()
}

func oggCRC(data []byte) uint32 {
	var crc uint32
	for _, b := range data {
		crc ^= uint32(b) << 24
		for i := 0; i < 8; i++ {
			if crc&0x80000000 != 0 {
				crc = (crc << 1) ^ 0x04c11db7
			} else {
				crc <<= 1
			}
		}
	}
	return crc
}

func oggPage(serial, seq uint32, flags byte, granule uint64, packet []byte) []byte {
	var segs []byte
	n := len(packet)
	for n >= 255 {
		segs = append(segs, 255)
		n -= 255
	}
	segs = append(segs, byte(n))
	hdr := make([]byte, 27+len(segs))
	copy(hdr, "OggS")
	hdr[4] = 0
	hdr[5] = flags
	binary.LittleEndian.PutUint64(hdr[6:], granule)
	binary.LittleEndian.PutUint32(hdr[14:], serial)
	binary.LittleEndian.PutUint32(hdr[18:], seq)
	hdr[26] = byte(len(segs))
	copy(hdr[27:], segs)
	page := append(hdr, packet...)
	binary.LittleEndian.PutUint32(page[22:], oggCRC(page))
	return page
}

func buildOggOpus(packets [][]byte) []byte {
	serial := uint32(0x64697665)
	var out []byte
	head := []byte("OpusHead")
	head = append(head, 1, 2)
	pre := make([]byte, 2)
	binary.LittleEndian.PutUint16(pre, 312)
	head = append(head, pre...)
	sr := make([]byte, 4)
	binary.LittleEndian.PutUint32(sr, 48000)
	head = append(head, sr...)
	head = append(head, 0, 0, 0)
	out = append(out, oggPage(serial, 0, 0x02, 0, head)...)
	tags := []byte("OpusTags")
	vl := make([]byte, 4)
	binary.LittleEndian.PutUint32(vl, 7)
	tags = append(tags, vl...)
	tags = append(tags, []byte("divebar")...)
	tags = append(tags, 0, 0, 0, 0)
	out = append(out, oggPage(serial, 1, 0, 0, tags)...)
	seq := uint32(2)
	var granule uint64
	for i, p := range packets {
		if len(p) == 0 || len(p) > 4000 {
			continue
		}
		granule += 960
		flags := byte(0)
		if i == len(packets)-1 {
			flags = 0x04
		}
		out = append(out, oggPage(serial, seq, flags, granule, p)...)
		seq++
	}
	return out
}

func decodeOggToWav(ogg []byte) (string, error) {
	dir, err := os.MkdirTemp("", "sky-mic-")
	if err != nil {
		return "", err
	}
	oggPath := dir + "/in.opus"
	wavPath := dir + "/out.wav"
	if err := os.WriteFile(oggPath, ogg, 0o600); err != nil {
		return "", err
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, "ffmpeg", "-y", "-loglevel", "error", "-i", oggPath, "-af", "highpass=f=80,lowpass=f=7500,dynaudnorm=f=150:g=15,apad=pad_dur=0.2", "-ar", "16000", "-ac", "1", "-c:a", "pcm_s16le", wavPath)
	if out, err := cmd.CombinedOutput(); err != nil {
		os.RemoveAll(dir)
		return "", fmt.Errorf("ffmpeg: %v %s", err, strings.TrimSpace(string(out)))
	}
	wav, err := os.ReadFile(wavPath)
	os.RemoveAll(dir)
	if err != nil {
		return "", err
	}
	// return wav bytes header+data
	return string(wav), nil
}

func wavRMS(wav []byte) int {
	start := 44
	for i := 12; i+8 < len(wav); {
		sz := int(binary.LittleEndian.Uint32(wav[i+4:]))
		if string(wav[i:i+4]) == "data" {
			start = i + 8
			break
		}
		i += 8 + sz + (sz & 1)
	}
	if start >= len(wav)-1 {
		return 0
	}
	var sum int64
	var count int64
	for i := start; i+1 < len(wav); i += 2 {
		v := int16(binary.LittleEndian.Uint16(wav[i:]))
		if v < 0 {
			sum -= int64(v)
		} else {
			sum += int64(v)
		}
		count++
	}
	if count == 0 {
		return 0
	}
	return int(sum / count)
}

// whisperModelCandidates returns the STT model search order: explicit env,
// unified config whisper_model, then local models (large-v3-turbo first, with
// smaller fallbacks for Macs that only have one downloaded). Leading "~/" is
// resolved against the engine user's home.
func whisperModelCandidates() []string {
	var out []string
	add := func(p string) {
		p = strings.TrimSpace(p)
		if p == "" {
			return
		}
		if strings.HasPrefix(p, "~/") {
			p = filepath.Join(skyHome, strings.TrimPrefix(p, "~/"))
		}
		out = append(out, p)
	}
	add(os.Getenv("SKY_WHISPER_MODEL"))
	add(skyCfg.WhisperModel)
	home := skyHome
	if home == "" {
		home, _ = os.UserHomeDir()
	}
	for _, name := range []string{"ggml-large-v3-turbo-q5_0.bin", "ggml-small.en.bin", "ggml-base.en.bin"} {
		add(filepath.Join(home, "fullstacc-factory", "models", name))
	}
	return out
}

func whisperModelPath() string {
	candidates := whisperModelCandidates()
	for _, c := range candidates {
		if info, err := os.Stat(c); err == nil && !info.IsDir() {
			return c
		}
	}
	if len(candidates) > 0 {
		return candidates[0]
	}
	return "/Users/stacc/fullstacc-factory/models/ggml-large-v3-turbo-q5_0.bin"
}

// mlxSTTWav transcribes via the local MLX audio server (Nemotron 3.5
// streaming 0.6B by default): ~50ms warm latency and much better accuracy
// than Whisper on names/numbers.
func audioServerBases() []string {
	base := envOr("SKY_AUDIO_SERVER", "http://127.0.0.1:8180")
	out := []string{strings.TrimRight(base, "/")}
	if fb := getAudioFallback(); fb != "" && fb != out[0] {
		out = append(out, fb)
	}
	return out
}

func mlxSTTWavAt(base string, wav string) (string, bool) {
	client := &http.Client{Timeout: 4 * time.Second}
	req, err := http.NewRequest(http.MethodPost, strings.TrimRight(base, "/")+"/stt", strings.NewReader(wav))
	if err != nil {
		return "", false
	}
	req.Header.Set("Content-Type", "audio/wav")
	resp, err := client.Do(req)
	if err != nil {
		return "", false
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return "", false
	}
	var out struct {
		Text string  `json:"text"`
		Ms   float64 `json:"ms"`
	}
	if json.NewDecoder(resp.Body).Decode(&out) != nil {
		return "", false
	}
	return strings.TrimSpace(out.Text), true
}

func mlxSTTWav(wav string) (string, bool) {
	for _, base := range audioServerBases() {
		if text, ok := mlxSTTWavAt(base, wav); ok {
			return text, true
		}
	}
	return "", false
}

// mlxSTTWavPeer retries transcription on the discovered peer audio server
// (e.g. Mac2 via SSH tunnel) when the local model returns an empty result.
func mlxSTTWavPeer(wav string) (string, bool) {
	fb := getAudioFallback()
	if fb == "" {
		return "", false
	}
	local := strings.TrimRight(envOr("SKY_AUDIO_SERVER", "http://127.0.0.1:8180"), "/")
	if strings.TrimRight(fb, "/") == local {
		return "", false
	}
	return mlxSTTWavAt(fb, wav)
}

// mlxTTSWav synthesizes speech via the local MLX TTS server (Soprano 80M).
func mlxTTSWav(text string) ([]byte, error) {
	body, _ := json.Marshal(map[string]string{"text": text})
	client := &http.Client{Timeout: 15 * time.Second}
	var lastErr error
	for _, base := range audioServerBases() {
		resp, err := client.Post(base+"/tts", "application/json", bytes.NewReader(body))
		if err != nil {
			lastErr = err
			continue
		}
		data, rerr := io.ReadAll(resp.Body)
		resp.Body.Close()
		if resp.StatusCode != http.StatusOK {
			lastErr = fmt.Errorf("tts status %d", resp.StatusCode)
			continue
		}
		if rerr != nil || len(data) < 100 {
			lastErr = fmt.Errorf("tts short response")
			continue
		}
		return data, nil
	}
	if lastErr == nil {
		lastErr = fmt.Errorf("no audio servers")
	}
	return nil, lastErr
}

// whisperServerWav transcribes via a persistent whisper-server (model stays
// loaded, ~0.3-0.5s faster than spawning whisper-cli per turn). ok=false means
// the server is unavailable and the caller should fall back to whisper-cli.
func whisperServerWav(wav string) (string, bool) {
	base := envOr("SKY_WHISPER_SERVER", "http://127.0.0.1:8178")
	var body bytes.Buffer
	mw := multipart.NewWriter(&body)
	fw, err := mw.CreateFormFile("file", "audio.wav")
	if err != nil {
		return "", false
	}
	if _, err := fw.Write([]byte(wav)); err != nil {
		return "", false
	}
	_ = mw.WriteField("response_format", "verbose_json")
	_ = mw.WriteField("temperature", "0.0")
	_ = mw.WriteField("language", "en")
	_ = mw.WriteField("prompt", "Mac voice control. Words: x.com, Brave, tab, click, OpenCode, Terminal, Mac, screen, window, blocker, lane.")
	_ = mw.Close()
	req, err := http.NewRequest(http.MethodPost, base+"/inference", &body)
	if err != nil {
		return "", false
	}
	req.Header.Set("Content-Type", mw.FormDataContentType())
	client := &http.Client{Timeout: 12 * time.Second}
	resp, err := client.Do(req)
	if err != nil {
		return "", false
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return "", false
	}
	data, err := io.ReadAll(resp.Body)
	if err != nil {
		return "", false
	}
	var parsed struct {
		Text     string `json:"text"`
		Segments []struct {
			Text         string  `json:"text"`
			NoSpeechProb float64 `json:"no_speech_prob"`
			AvgLogProb   float64 `json:"avg_logprob"`
			Words        []struct {
				Word        string  `json:"word"`
				Probability float64 `json:"probability"`
			} `json:"words"`
		} `json:"segments"`
	}
	if json.Unmarshal(data, &parsed) != nil {
		return "", false
	}
	text := strings.TrimSpace(parsed.Text)
	if text == "" {
		var sb strings.Builder
		for _, sg := range parsed.Segments {
			sb.WriteString(sg.Text)
		}
		text = strings.TrimSpace(sb.String())
	}
	if len(parsed.Segments) > 0 {
		maxNoSpeech := 0.0
		sumLog := 0.0
		probSum := 0.0
		probN := 0
		wordRE := regexp.MustCompile(`[A-Za-z0-9]`)
		for _, sg := range parsed.Segments {
			if sg.NoSpeechProb > maxNoSpeech {
				maxNoSpeech = sg.NoSpeechProb
			}
			sumLog += sg.AvgLogProb
			for _, w := range sg.Words {
				wt := strings.TrimSpace(w.Word)
				if wt == "" || !wordRE.MatchString(wt) {
					continue
				}
				probSum += w.Probability
				probN++
			}
		}
		avgLog := sumLog / float64(len(parsed.Segments))
		if maxNoSpeech > 0.55 || avgLog < -0.85 {
			logf(`{"stt_noise":%q,"no_speech":%.2f,"avg_logprob":%.2f}`, text, maxNoSpeech, avgLog)
			return "", true
		}
		if probN > 0 && probSum/float64(probN) < 0.35 {
			logf(`{"stt_noise":%q,"avg_p":%.2f}`, text, probSum/float64(probN))
			return "", true
		}
	}
	return text, true
}

func whisperWav(wav string) string {
	if text, ok := mlxSTTWav(wav); ok {
		return text
	}
	return whisperCLIWav(wav)
}

func whisperCLIWav(wav string) string {
	model := whisperModelPath()
	dir, err := os.MkdirTemp("", "sky-whisper-")
	if err != nil {
		return ""
	}
	defer os.RemoveAll(dir)
	wavPath := dir + "/audio.wav"
	if err := os.WriteFile(wavPath, []byte(wav), 0o600); err != nil {
		return ""
	}
	outPrefix := dir + "/out"
	ctx, cancel := context.WithTimeout(context.Background(), 6*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, "whisper-cli", "-m", model, "-f", wavPath, "-nt", "-np", "-t", "8", "-ojf", "-of", outPrefix)
	cmd.Stdout = io.Discard
	cmd.Stderr = io.Discard
	if err := cmd.Run(); err != nil {
		logf(`{"whisper_error":%q}`, err.Error())
		return ""
	}
	data, err := os.ReadFile(outPrefix + ".json")
	if err != nil {
		return ""
	}
	var parsed struct {
		Text     string `json:"text"`
		Segments []struct {
			Text         string  `json:"text"`
			NoSpeechProb float64 `json:"no_speech_prob"`
			AvgLogProb   float64 `json:"avg_logprob"`
		} `json:"segments"`
		// whisper.cpp 1.9.x -ojf writes {"transcription":[...tokens]} instead
		// of the older top-level text/segments schema.
		Transcription []struct {
			Text   string `json:"text"`
			Tokens []struct {
				Text string  `json:"text"`
				P    float64 `json:"p"`
			} `json:"tokens"`
		} `json:"transcription"`
	}
	if json.Unmarshal(data, &parsed) != nil {
		return ""
	}
	if len(parsed.Segments) == 0 {
		var text strings.Builder
		probSum, probN := 0.0, 0
		for _, tr := range parsed.Transcription {
			text.WriteString(tr.Text)
			for _, tok := range tr.Tokens {
				t := strings.TrimSpace(tok.Text)
				if t == "" || strings.HasPrefix(t, "<|") || strings.HasPrefix(t, "[_") {
					continue
				}
				probSum += tok.P
				probN++
			}
		}
		out := strings.TrimSpace(text.String())
		if out == "" {
			return ""
		}
		if probN > 0 {
			avgP := probSum / float64(probN)
			if avgP < 0.30 {
				logf(`{"stt_noise":%q,"avg_p":%.2f}`, out, avgP)
				return ""
			}
		}
		return out
	}
	maxNoSpeech := 0.0
	sumLog, n := 0.0, 0
	for _, sg := range parsed.Segments {
		if sg.NoSpeechProb > maxNoSpeech {
			maxNoSpeech = sg.NoSpeechProb
		}
		sumLog += sg.AvgLogProb
		n++
	}
	avgLog := sumLog / float64(n)
	// Ambient noise (fans/storm/music beds): whisper flags high no-speech
	// probability or low confidence. Drop, don't answer the weather.
	if maxNoSpeech > 0.55 || avgLog < -0.85 {
		logf(`{"stt_noise":%q,"no_speech":%.2f,"avg_logprob":%.2f}`, strings.TrimSpace(parsed.Text), maxNoSpeech, avgLog)
		return ""
	}
	text := strings.TrimSpace(parsed.Text)
	if text == "" {
		for _, sg := range parsed.Segments {
			text += " " + sg.Text
		}
	}
	return strings.TrimSpace(text)
}

type pendingUtterance struct {
	pkts [][]byte
	ms   int64
}

func enqueuePendingSpeechLocked(pkts [][]byte, ms int64) {
	if len(pkts) < 15 {
		return
	}
	cp := append([][]byte(nil), pkts...)
	if len(cp) > 600 {
		cp = cp[len(cp)-600:]
	}
	pendingSpeechQueue = append(pendingSpeechQueue, pendingUtterance{pkts: cp, ms: ms})
	if len(pendingSpeechQueue) > 4 {
		pendingSpeechQueue = pendingSpeechQueue[len(pendingSpeechQueue)-4:]
	}
}

// queueSpeechLocked preserves an in-progress utterance when the app closes
// the session/peer-connection right after the user stops speaking, so the
// turn can still be transcribed and answered on the next connection.
func queueSpeechLocked() {
	if speechOn && len(speechPackets) >= 15 {
		pkts := append([][]byte(nil), speechPackets...)
		if len(pkts) > 600 {
			pkts = pkts[len(pkts)-600:]
		}
		enqueuePendingSpeechLocked(pkts, time.Since(speechStartedAt).Milliseconds())
	}
	speechOn = false
	speechPackets = nil
	speechSilentTicks = 0
	micPackets = nil
}

const vadSpeechRMS = 140

// vadRMS decodes the trailing ~500ms of mic Opus packets with no dynamics
// processing and returns the raw RMS, used to detect speech vs ambient noise
// on the app's continuous mic stream.
func vadRMS(pkts [][]byte) (int, error) {
	if len(pkts) > 25 {
		pkts = pkts[len(pkts)-25:]
	}
	ogg := buildOggOpus(pkts)
	dir, err := os.MkdirTemp("", "sky-vad-")
	if err != nil {
		return 0, err
	}
	defer os.RemoveAll(dir)
	oggPath := dir + "/in.opus"
	wavPath := dir + "/out.wav"
	if err := os.WriteFile(oggPath, ogg, 0o600); err != nil {
		return 0, err
	}
	ctx, cancel := context.WithTimeout(context.Background(), 1500*time.Millisecond)
	defer cancel()
	if out, err := exec.CommandContext(ctx, "ffmpeg", "-y", "-loglevel", "error", "-i", oggPath, "-af", "highpass=f=120,lowpass=f=4500", "-ar", "16000", "-ac", "1", "-c:a", "pcm_s16le", wavPath).CombinedOutput(); err != nil {
		return 0, fmt.Errorf("ffmpeg vad: %v %s", err, strings.TrimSpace(string(out)))
	}
	wav, err := os.ReadFile(wavPath)
	if err != nil {
		return 0, err
	}
	return wavRMS(wav), nil
}

// micLoop segments the app's continuous mic stream into utterances using
// short raw-energy windows: speech onset opens an utterance, ~500ms of
// silence closes it, and the whole utterance goes to whisper in one piece
// (instead of cutting the stream at fixed 2.4s boundaries, which chopped
// words in half and produced punctuation-only transcripts).
func micLoop() {
	idleTicks := 0
	loudTicks := 0
	for {
		time.Sleep(160 * time.Millisecond)
		if !localListenEnabled.Load() {
			micMu.Lock()
			micPackets = nil
			speechOn = false
			speechPackets = nil
			speechSilentTicks = 0
			pendingSpeechQueue = nil
			micMu.Unlock()
			idleTicks = 0
			loudTicks = 0
			continue
		}
		micMu.Lock()
		if time.Now().Before(micCooldown) || ((ttsBusy || time.Now().Before(ttsUntil)) && !bargeInEnabled.Load()) {
			// drop our own TTS/echo tail unless low-echo barge-in is enabled
			micPackets = nil
			speechOn = false
			speechPackets = nil
			speechSilentTicks = 0
			micMu.Unlock()
			continue
		}
		if len(pendingSpeechQueue) > 0 && !micBusy {
			if ttsBusy || time.Now().Before(ttsUntil) {
				// A previous turn's reply is still being spoken; keep the queued
				// follow-up until TTS finishes instead of colliding with it.
				micMu.Unlock()
				continue
			}
			item := pendingSpeechQueue[0]
			pendingSpeechQueue = pendingSpeechQueue[1:]
			micMu.Unlock()
			logf(`{"pending_speech_processed":true,"pkts":%d,"ms":%d,"left":%d}`, len(item.pkts), item.ms, len(pendingSpeechQueue))
			processUtterance(item.pkts, item.ms, true)
			continue
		}
		if len(micPackets) < 8 {
			micMu.Unlock()
			continue
		}
		window := append([][]byte(nil), micPackets...)
		if len(window) > 25 {
			window = window[len(window)-25:]
		}
		wasSpeech := speechOn
		micMu.Unlock()

		rms, err := vadRMS(window)
		if err != nil {
			logf(`{"vad_error":%q}`, err.Error())
			continue
		}
		thr := vadSpeechRMS
		if bargeInEnabled.Load() {
			if e := int(lastEchoRMS.Load()); e+60 > thr {
				thr = e + 60
			}
		}
		speak := rms >= thr

		if !wasSpeech {
			if !speak {
				lastAmbientRMS.Store(int64(rms))
				loudTicks = 0
				idleTicks++
				if rms > 18 {
					logf(`{"vad_lvl":true,"rms":%d}`, rms)
				}
				if idleTicks%40 == 0 {
					logf(`{"vad_idle":true,"rms":%d}`, rms)
				}
				micMu.Lock()
				if !speechOn && len(micPackets) > 80 {
					micPackets = micPackets[len(micPackets)-80:]
				}
				micMu.Unlock()
				continue
			}
			// require 2 consecutive loud windows so isolated noises/clicks
			// don't open phantom utterances; the pre-roll below still captures
			// the first ~160ms of speech that occurred before confirmation.
			loudTicks++
			if loudTicks < 2 {
				continue
			}
			loudTicks = 0
			micMu.Lock()
			if ((ttsBusy || time.Now().Before(ttsUntil)) && !bargeInEnabled.Load()) || time.Now().Before(micCooldown) {
				micMu.Unlock()
				continue
			}
			speechOn = true
			speechSilentTicks = 0
			speechStartedAt = time.Now()
			// Include a generous pre-roll (up to ~2.4s) because a new utterance
			// can begin while micLoop is blocked in whisper for the previous
			// segment; the 500ms detection window alone would clip its first
			// words. Leading silence is harmless to whisper.
			pre := len(micPackets)
			if pre > 60 {
				pre = 60
			}
			speechPackets = append([][]byte(nil), micPackets[len(micPackets)-pre:]...)
			micMu.Unlock()
			logf(`{"vad_start":true,"rms":%d}`, rms)
			continue
		}

		micMu.Lock()
		if !speechOn {
			micMu.Unlock()
			continue
		}
		tooLong := time.Since(speechStartedAt) > 12*time.Second || len(speechPackets) >= 600
		if speak && !tooLong {
			speechSilentTicks = 0
			micMu.Unlock()
			continue
		}
		if !tooLong {
			speechSilentTicks++
			if speechSilentTicks < 3 {
				micMu.Unlock()
				continue // wait ~480ms of silence so natural pauses don't clip words
			}
		} else {
			logf(`{"vad_force_finalize":true,"ms":%d,"pkts":%d}`, time.Since(speechStartedAt).Milliseconds(), len(speechPackets))
		}
		pkts := append([][]byte(nil), speechPackets...)
		speechOn = false
		speechPackets = nil
		speechSilentTicks = 0
		micPackets = nil
		gen := audioGen
		ttsHeld := ((ttsBusy || time.Now().Before(ttsUntil)) && !bargeInEnabled.Load()) || gen != audioGen
		durMs := time.Since(speechStartedAt).Milliseconds()
		if micBusy && !ttsHeld && len(pkts) >= 15 {
			// The agent is still working on the previous turn. Keep this whole
			// utterance in FIFO order instead of dropping it; queued utterances
			// run in order as soon as the lane is free and TTS is done.
			enqueuePendingSpeechLocked(pkts, durMs)
			micMu.Unlock()
			logf(`{"speech_queued_busy":true,"pkts":%d,"ms":%d,"queued":%d}`, len(pkts), durMs, len(pendingSpeechQueue))
			continue
		}
		micMu.Unlock()
		if ttsHeld || micBusy || len(pkts) < 15 {
			continue
		}
		processUtterance(pkts, durMs, false)
	}
}

// processUtterance transcribes one complete speech segment and hands the text
// to handlePrompt. When allowWaitDC is true (the app closed the session right
// after the user spoke), it waits for the app's reconnect before answering.

// isNonSpeechText filters whisper/STT non-speech annotations like "*thud*",
// "(beep)", "[BLANK_AUDIO]" and empty strings.
func isNonSpeechText(text string) bool {
	t := strings.TrimSpace(text)
	if t == "" || strings.EqualFold(t, "[BLANK_AUDIO]") {
		return true
	}
	return strings.HasPrefix(t, "(") || strings.HasPrefix(t, "[") || strings.HasPrefix(t, "*")
}

func sttWordCount(s string) int {
	return len(strings.Fields(strings.TrimSpace(s)))
}

var shortSTTHallucinations = map[string]bool{
	"my guy": true, "thank you": true, "thanks": true, "thank you very much": true,
	"thanks for watching": true, "please subscribe": true, "hmm": true, "hm": true,
	"you": true, "bye": true, "bye bye": true, "sorry": true, "i'm sorry": true,
	"okay": true, "ok": true, "yes": true, "no": true,
}

// chooseSTT prefers the stronger whisper-server transcript, but a tiny
// hallucinated/gated whisper result must never override a fuller Nemotron
// transcript (e.g. whisper "My guy." vs nemotron "Put your cursor ... click
// on the tab."). Also catches whisper "time" vs nemotron "tab" on commands.
func chooseSTT(wsText string, wsOK bool, localText string, localOK bool) (string, string) {
	ws := strings.TrimSpace(wsText)
	loc := strings.TrimSpace(localText)
	if wsOK && ws != "" {
		if localOK && loc != "" {
			wc, lc := sttWordCount(ws), sttWordCount(loc)
			key := strings.ToLower(strings.Trim(ws, ".!?, "))
			if wc < 4 && lc >= wc+3 {
				return loc, "nemotron"
			}
			if shortSTTHallucinations[key] && lc > wc {
				return loc, "nemotron"
			}
			// Command disambiguation: Whisper sometimes hears "tab" as "time".
			wsLow, locLow := strings.ToLower(ws), strings.ToLower(loc)
			if strings.Contains(locLow, "tab") && !strings.Contains(wsLow, "tab") &&
				(strings.Contains(wsLow, "time") || strings.Contains(wsLow, "tap")) && lc >= wc-1 {
				return loc, "nemotron"
			}
		}
		return ws, "whisper-server"
	}
	if localOK && loc != "" {
		return loc, "nemotron"
	}
	return "", ""
}

func processUtterance(pkts [][]byte, durMs int64, allowWaitDC bool) {
	if len(pkts) < 15 {
		return
	}
	if len(pkts) > 600 {
		pkts = pkts[len(pkts)-600:]
	}
	logf(`{"vad_end":true,"pkts":%d,"ms":%d,"deferred":%v}`, len(pkts), durMs, allowWaitDC)
	ogg := buildOggOpus(pkts)
	_ = os.WriteFile("/tmp/sky_last_utt.ogg", ogg, 0o666)
	rawRms, _ := vadRMS(pkts)
	wav, err := decodeOggToWav(ogg)
	if err != nil {
		logf(`{"mic_decode_error":%q,"pkts":%d}`, err.Error(), len(pkts))
		return
	}
	handleUtteranceWav([]byte(wav), durMs, allowWaitDC, rawRms, len(pkts))
}

// handleUtteranceWav is the STT + dispatch path shared by the app mic
// (Opus RTP) and the VoiceProcessingIO barge-in stream (16k WAV).
func handleUtteranceWav(wavBytes []byte, durMs int64, allowWaitDC bool, rawRms int, pktCount int) {
	wav := string(wavBytes)
	_ = os.WriteFile("/tmp/sky_last_utt.wav", wavBytes, 0o666)
	rms := wavRMS(wavBytes)
	logf(`{"utt_debug":true,"pkts":%d,"dur_ms":%d,"raw_rms":%d,"proc_rms":%d}`, pktCount, durMs, rawRms, rms)
	if rms < 35 {
		logf(`{"mic_rms_low":true,"rms":%d,"pkts":%d}`, rms, pktCount)
		return
	}
	t0 := time.Now()
	// Run the persistent whisper-server (large-v3-turbo, stronger accuracy) in
	// parallel with Nemotron; prefer whisper when it returns text, fall back to
	// Nemotron instantly if whisper is unavailable/noisy.
	type sttReply struct {
		text string
		ok   bool
	}
	wsCh := make(chan sttReply, 1)
	go func() {
		wt, wok := whisperServerWav(wav)
		wsCh <- sttReply{text: wt, ok: wok}
	}()
	localText, localOK := mlxSTTWav(wav)
	wsText, wsOK := "", false
	select {
	case r := <-wsCh:
		wsText, wsOK = r.text, r.ok
	case <-time.After(2500 * time.Millisecond):
	}
	text, src := chooseSTT(wsText, wsOK, localText, localOK)
	if text == "" && rms >= 130 {
		if pt, pok := mlxSTTWavPeer(wav); pok && strings.TrimSpace(pt) != "" {
			text = strings.TrimSpace(pt)
			src = "peer"
		} else if !wsOK {
			text = strings.TrimSpace(whisperCLIWav(wav))
			src = "whisper-cli"
		}
	}
	sttMs := time.Since(t0).Milliseconds()
	if src == "whisper-server" && strings.TrimSpace(localText) != "" && strings.TrimSpace(localText) != text {
		logf(`{"stt_alt":"nemotron","text":%q}`, strings.TrimSpace(localText))
	}
	if src == "" {
		src = "none"
	}
	_ = src
	text = normalizeTranscript(text)
	if isNonSpeechText(text) {
		logf(`{"mic_stt_empty":true,"rms":%d,"pkts":%d,"stt_ms":%d}`, rms, pktCount, sttMs)
		return
	}
	if !regexp.MustCompile(`[A-Za-z0-9]`).MatchString(text) {
		logf(`{"stt_dropped":%q,"rms":%d,"why":"punct","pkts":%d}`, text, rms, pktCount)
		return
	}
	fillerLow := strings.ToLower(strings.Trim(strings.TrimSpace(text), ".!?, "))
	switch fillerLow {
	case "mm-hmm", "mm hmm", "mhm", "mhmm", "uh-huh", "uh huh", "uhhuh", "hmm", "hm", "um", "umm", "uh", "uhh", "mm", "m", "huh", "ha", "ah", "ahh", "ahhh", "oh", "ooh", "ugh", "ughh", "eh", "ehh", "yo", "wow", "whoa", "you", "the", "a", "an", "and", "so", "to", "me", "my", "is", "it", "i", "we", "they", "he", "she", "this", "that":
		logf(`{"stt_dropped":%q,"rms":%d,"why":"filler","pkts":%d}`, text, rms, pktCount)
		return
	}
	micMu.Lock()
	if micBusy || time.Now().Before(micCooldown) {
		micMu.Unlock()
		logf(`{"stt_dropped":%q,"rms":%d,"why":"busy"}`, text, rms)
		return
	}
	micBusy = true
	micCooldown = time.Now().Add(400 * time.Millisecond)
	dc := currentDC
	micMu.Unlock()
	waited := false
	if dc == nil && allowWaitDC {
		deadline := time.Now().Add(18 * time.Second)
		for dc == nil && time.Now().Before(deadline) {
			time.Sleep(120 * time.Millisecond)
			micMu.Lock()
			dc = currentDC
			micMu.Unlock()
		}
		waited = dc != nil
	}
	logf(`{"stt":%q,"rms":%d,"stt_ms":%d,"pkts":%d,"waited_dc":%v,"src":%q}`, text, rms, sttMs, pktCount, waited, src)
	micMu.Lock()
	wasBarge := ttsBusy || time.Now().Before(ttsUntil)
	micBusy = false
	micMu.Unlock()
	if wasBarge {
		interruptTTS()
		logf(`{"barge_in":true,"text":%q}`, text)
		time.Sleep(120 * time.Millisecond)
	}
	if phoneTurnRecent(text, 5*time.Second) {
		logf(`{"stt_dedup_phone":true,"text":%q}`, text)
		return
	}
	markLocalTurn(text)
	handlePrompt(text, dc)
}

func latestFrameNTPms() int64 {
	videoMu.Lock()
	defer videoMu.Unlock()
	if haveVideoSR && haveVideoPkt {
		ntpSec := videoSRNtpRaw >> 32
		ntpFrac := videoSRNtpRaw & 0xffffffff
		srMs := int64(ntpSec)*1000 + int64((ntpFrac*1000)>>32)
		diff := int64(int32(latestVideoRtp - videoSRRtp))
		return srMs + (diff*1000)/90000
	}
	return time.Now().UnixMilli() + 2208988800000
}

func levenshtein(a, b string) int {
	ra, rb := []rune(a), []rune(b)
	if len(ra) == 0 {
		return len(rb)
	}
	if len(rb) == 0 {
		return len(ra)
	}
	prev := make([]int, len(rb)+1)
	for j := range prev {
		prev[j] = j
	}
	for i := 1; i <= len(ra); i++ {
		cur := make([]int, len(rb)+1)
		cur[0] = i
		for j := 1; j <= len(rb); j++ {
			cost := 1
			if ra[i-1] == rb[j-1] {
				cost = 0
			}
			m := prev[j] + 1
			if cur[j-1]+1 < m {
				m = cur[j-1] + 1
			}
			if prev[j-1]+cost < m {
				m = prev[j-1] + cost
			}
			cur[j] = m
		}
		prev = cur
	}
	return prev[len(rb)]
}

// stripGreetingPrefix removes "hello dude, " / "hey skydive, " style lead-ins
// before command parsing.
func stripGreetingPrefix(low string) string {
	for i := 0; i < 2; i++ {
		re := regexp.MustCompile(`^(?:hey|hello|hi|yo|ok|okay|alright|so)\b`)
		loc := re.FindStringIndex(low)
		if loc == nil {
			return low
		}
		rest := strings.TrimSpace(low[loc[1]:])
		if idx := strings.Index(rest, ","); idx >= 0 && idx <= 24 {
			low = strings.TrimSpace(rest[idx+1:])
			continue
		}
		low = rest
	}
	return low
}

// cleanAppTarget strips request filler words around an app name
// ("please open my claude code up" -> "claude code").
func cleanAppTarget(t string) string {
	t = strings.ToLower(strings.TrimSpace(t))
	for changed := true; changed; {
		changed = false
		for _, pre := range []string{"the ", "my ", "our ", "app ", "application "} {
			if strings.HasPrefix(t, pre) {
				t = strings.TrimSpace(strings.TrimPrefix(t, pre))
				changed = true
			}
		}
		for _, suf := range []string{" up", " open", " again", " please", " for me", " app", " application", " now"} {
			if strings.HasSuffix(t, suf) {
				t = strings.TrimSpace(strings.TrimSuffix(t, suf))
				changed = true
			}
		}
	}
	return strings.TrimSpace(t)
}

// resolveAppTarget fuzzy-matches an STT phrase (e.g. "cloud desktop apps code
// low code") to an installed app and, if a matching on-screen window exists,
// returns its center in picture coordinates.
func resolveAppTarget(target string, picW, picH int) (string, int, int, bool) {
	words := strings.Fields(strings.ToLower(target))
	if len(words) == 0 {
		return "", 0, 0, false
	}
	dirs := []string{"/Applications", "/System/Applications", "/Users/stacc/Applications"}
	var apps []string
	for _, d := range dirs {
		if entries, err := os.ReadDir(d); err == nil {
			for _, e := range entries {
				if strings.HasSuffix(e.Name(), ".app") {
					apps = append(apps, strings.TrimSuffix(e.Name(), ".app"))
				}
			}
		}
	}
	// common STT confusions for app names ("close Claude" -> "closed cloud")
	aliases := map[string]string{
		"closed": "claude", "cloud": "claude", "claud": "claude", "clawed": "claude", "clot": "claude",
		"clause": "claude", "claw": "claude", "clawd": "claude", "clod": "claude", "clode": "claude", "code to": "claude", "code two": "claude", "code 2": "claude", "code the": "claude",
		"chat gpt": "chatgpt", "chatgbt": "chatgpt", "chad gpt": "chatgpt",
		"code x": "codex", "kodex": "codex",
		"vs code": "visual studio code", "vscode": "visual studio code",
		"text edit": "textedit", "texted it": "textedit", "text at": "textedit",
		"whats app": "whatsapp", "spot if i": "spotify",
		"discord": "discord", "discord app": "discord",
	}
	tlRaw := strings.ToLower(strings.TrimSpace(target))
	for from, to := range aliases {
		if tlRaw == from || strings.HasPrefix(tlRaw, from+" ") || strings.HasSuffix(tlRaw, " "+from) {
			tlRaw = strings.ReplaceAll(tlRaw, from, to)
		}
	}
	words = strings.Fields(tlRaw)
	norm := func(s string) string {
		s = strings.ToLower(s)
		s = strings.NewReplacer(" ", "", "-", "", "_", "").Replace(s)
		return s
	}
	bestName := ""
	bestDist := 99
	tl := strings.ToLower(tlRaw)
	tln := norm(tlRaw)
	joined := norm(strings.Join(words, ""))
	for _, app := range apps {
		al := strings.ToLower(app)
		aln := norm(app)
		if (strings.Contains(tl, al) || strings.Contains(tln, aln) || strings.Contains(joined, aln)) && len(aln) >= 3 {
			bestName = app
			break
		}
		for _, w := range words {
			if len(w) < 3 {
				continue
			}
			d := levenshtein(w, al)
			if d <= 2 && d < bestDist {
				bestDist = d
				bestName = app
			}
			// multi-word app names (e.g. "visual studio code"): compare
			// against the joined target words too
			if len(words) >= 2 {
				if dj := levenshtein(joined, aln); dj <= 2 && dj < bestDist {
					bestDist = dj
					bestName = app
				}
			}
		}
	}
	if bestName == "" {
		return "", 0, 0, false
	}
	// look for a window of that app to click
	bin := "/Users/stacc/.unreal-agent/bin/skywindows"
	if data, err := exec.Command(bin).Output(); err == nil {
		var parsed struct {
			Windows []struct {
				App string  `json:"app"`
				X   float64 `json:"x"`
				Y   float64 `json:"y"`
				W   float64 `json:"w"`
				H   float64 `json:"h"`
			} `json:"windows"`
			Screens []struct {
				W    float64 `json:"w"`
				H    float64 `json:"h"`
				Main bool    `json:"main"`
			} `json:"screens"`
		}
		if json.Unmarshal(data, &parsed) == nil {
			screenW, screenH := 1728.0, 1117.0
			for _, s := range parsed.Screens {
				if s.Main {
					screenW, screenH = s.W, s.H
				}
			}
			for _, w := range parsed.Windows {
				if strings.EqualFold(w.App, bestName) {
					x := int((w.X + w.W/2) * float64(picW) / screenW)
					y := int((w.Y + w.H/2) * float64(picH) / screenH)
					return bestName, x, y, true
				}
			}
		}
	}
	return bestName, 0, 0, true
}
