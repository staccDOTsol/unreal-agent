package main

import (
	"encoding/json"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
)

// localListenEnabled gates ALL local Mac microphone processing (VPIO stream
// and Skydive app mic Opus stream). When SkyPhone is the active voice client,
// local listening can be switched off so neither Mac mic is hot and there are
// no duplicate replies/echo. SkyPhone calls POST /api/listen {"enabled":bool};
// the setting persists across engine restarts via a marker file.

var localListenEnabled atomic.Bool

func listenMarkerPath() string {
	home := skyHome
	if home == "" {
		home, _ = os.UserHomeDir()
	}
	return filepath.Join(home, ".unreal-agent", "local_listen.off")
}

func initLocalListen() {
	if _, err := os.Stat(listenMarkerPath()); err == nil {
		localListenEnabled.Store(false)
	} else {
		localListenEnabled.Store(true)
	}
	logf(`{"local_listen_init":true,"enabled":%v}`, localListenEnabled.Load())
}

func setLocalListen(enabled bool) bool {
	localListenEnabled.Store(enabled)
	marker := listenMarkerPath()
	if enabled {
		_ = os.Remove(marker)
	} else {
		_ = os.MkdirAll(filepath.Dir(marker), 0o755)
		_ = os.WriteFile(marker, []byte("local listening disabled (SkyPhone active); POST /listen {\"enabled\":true} to resume\n"), 0o644)
		interruptTTS()
		vpMu.Lock()
		vpMode = vpIdle
		vpRec = nil
		vpPreRoll = nil
		vpLoud = 0
		vpSilent = 0
		vpMu.Unlock()
		micMu.Lock()
		micPackets = nil
		speechOn = false
		speechPackets = nil
		speechSilentTicks = 0
		pendingSpeechQueue = nil
		micMu.Unlock()
	}
	logf(`{"local_listen_set":true,"enabled":%v}`, enabled)
	return enabled
}

func handleListen(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Content-Type", "application/json")
	switch r.Method {
	case http.MethodGet:
		_ = json.NewEncoder(w).Encode(map[string]any{
			"ok": true, "enabled": localListenEnabled.Load(), "marker": listenMarkerPath(),
		})
	case http.MethodPost:
		var req struct {
			Enabled *bool `json:"enabled"`
		}
		body, _ := io.ReadAll(io.LimitReader(r.Body, 1<<20))
		_ = json.Unmarshal(body, &req)
		enabled := true
		if req.Enabled != nil {
			enabled = *req.Enabled
		} else {
			q := strings.ToLower(strings.TrimSpace(r.URL.Query().Get("enabled")))
			if q == "0" || q == "false" || q == "off" || q == "no" {
				enabled = false
			}
		}
		enabled = setLocalListen(enabled)
		_ = json.NewEncoder(w).Encode(map[string]any{"ok": true, "enabled": enabled})
	default:
		http.Error(w, "method not allowed", 405)
	}
}
