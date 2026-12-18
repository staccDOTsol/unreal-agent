package main

import (
	"encoding/json"
	"fmt"
	"net/http"
	"os"
	"strconv"
	"strings"
	"time"
)

// selfAwareness collects a compact snapshot of this engine's own pipeline,
// model routes, lanes, lane-wise views and peer topology so the agent can
// answer questions about itself and operate with full end-to-end awareness.
func selfAwareness() map[string]any {
	client := &http.Client{Timeout: 350 * time.Millisecond}
	out := map[string]any{
		"lane":           voiceLaneID(),
		"inference_mode": inferenceMode(),
		"local_model":    localModelName(),
		"local_base":     localBaseURL(),
		"gateway_model":  gatewayModelName(),
		"provider":       skyCfg.Provider,
		"tts_volume":     getTTSVolume(),
		"barge_echo_max": bargeEchoMax(),
		"tts_busy":       ttsBusy,
	}
	// Local 9B availability (first route in local mode).
	if resp, err := client.Get(localBaseURL() + "/models"); err == nil {
		out["local_model_up"] = resp.StatusCode == http.StatusOK
		resp.Body.Close()
	} else {
		out["local_model_up"] = false
	}
	// Audio server models (STT/TTS) + timeout.
	if resp, err := client.Get(envOr("SKY_AUDIO_SERVER", "http://127.0.0.1:8180") + "/health"); err == nil {
		var h struct {
			OK          bool   `json:"ok"`
			STT         string `json:"stt"`
			TTS         string `json:"tts"`
			STTTimeoutS any    `json:"stt_timeout_s"`
		}
		if json.NewDecoder(resp.Body).Decode(&h) == nil {
			out["stt_model"] = h.STT
			out["tts_model"] = h.TTS
			out["audio_ok"] = h.OK
		}
		resp.Body.Close()
	}
	// Lanes service: screens/lane status/busy/errors.
	if resp, err := client.Get(lanesURL() + "/api/state"); err == nil {
		var st struct {
			Screens []struct {
				ID       string `json:"id"`
				Kind     string `json:"kind"`
				Online   bool   `json:"online"`
				HasFrame bool   `json:"has_frame"`
			} `json:"screens"`
			Lanes []struct {
				ID     string `json:"id"`
				Status string `json:"status"`
				Turns  int    `json:"turns"`
				Error  string `json:"error"`
			} `json:"lanes"`
			Busy int `json:"busy"`
		}
		if json.NewDecoder(resp.Body).Decode(&st) == nil {
			busyLanes := []string{}
			errors := []string{}
			turns := 0
			for _, l := range st.Lanes {
				turns += l.Turns
				if l.Status == "busy" {
					busyLanes = append(busyLanes, l.ID)
				}
				if strings.TrimSpace(l.Error) != "" {
					errors = append(errors, l.ID+": "+l.Error)
				}
			}
			screens := []string{}
			for _, sc := range st.Screens {
				screens = append(screens, fmt.Sprintf("%s(%s,frame=%v)", sc.ID, sc.Kind, sc.HasFrame))
			}
			out["lanes"] = map[string]any{
				"count": len(st.Lanes), "busy": len(busyLanes), "busy_ids": busyLanes,
				"turns": turns, "errors": errors, "screens": screens,
			}
		}
		resp.Body.Close()
	}
	// Lane-wise views cache + peers.
	views := currentLaneViews()
	out["lane_views"] = map[string]any{"lanes": len(views.Lanes), "at": views.At.Format(time.RFC3339)}
	topoMu.RLock()
	nodes := append([]TopoNode(nil), topoSnapshot.Nodes...)
	topoMu.RUnlock()
	peers := []string{}
	for _, n := range nodes {
		if n.Online && !n.Self {
			peers = append(peers, n.Alias)
		}
	}
	out["online_peers"] = peers
	topoMu.RLock()
	out["mirrors"] = append([]string(nil), topoMirrors...)
	topoMu.RUnlock()
	return out
}

func selfAwarenessText() string {
	s := selfAwareness()
	b, _ := json.Marshal(s)
	str := string(b)
	if len(str) > 1100 {
		str = str[:1100] + "…"
	}
	return "SELF-STATE (this engine is self-aware of its own pipeline/lanes/peers): " + str
}

func bargeEchoMax() int {
	if v := strings.TrimSpace(os.Getenv("SKY_BARGE_ECHO_MAX")); v != "" {
		if n, err := strconv.Atoi(v); err == nil && n > 0 {
			return n
		}
	}
	return 80
}
