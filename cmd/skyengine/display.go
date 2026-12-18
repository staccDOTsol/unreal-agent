package main

import (
	"context"
	"encoding/json"
	"net/http"
	"os/exec"
	"strconv"
	"strings"
	"time"
)

// Display dim/wake control via skydim (DisplayServices brightness). Keeping
// display sleep prevented (com.divebar.keepawake) lets capture/control keep
// working while the screen is dark.

func runSkyDim(args ...string) map[string]any {
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	out, err := exec.CommandContext(ctx, skyBin("skydim"), args...).Output()
	res := map[string]any{}
	if len(out) > 0 {
		_ = json.Unmarshal(out, &res)
	}
	if err != nil {
		res["ok"] = false
		res["error"] = err.Error()
	}
	return res
}

func handleDisplay(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Content-Type", "application/json")
	switch r.Method {
	case http.MethodGet:
		_ = json.NewEncoder(w).Encode(runSkyDim("status"))
	case http.MethodPost:
		var req struct {
			Dim        *bool    `json:"dim"`
			Brightness *float64 `json:"brightness"`
		}
		_ = json.NewDecoder(r.Body).Decode(&req)
		if req.Brightness != nil {
			v := *req.Brightness
			if v < 0 {
				v = 0
			}
			if v > 1 {
				v = 1
			}
			_ = json.NewEncoder(w).Encode(runSkyDim("set", strconv.FormatFloat(v, 'f', 3, 64)))
			return
		}
		dim := false
		if req.Dim != nil {
			dim = *req.Dim
		} else {
			dim = strings.Contains(r.URL.Query().Get("dim"), "1") || strings.EqualFold(r.URL.Query().Get("dim"), "true")
		}
		if dim {
			_ = json.NewEncoder(w).Encode(runSkyDim("dim"))
		} else {
			_ = json.NewEncoder(w).Encode(runSkyDim("wake"))
		}
	default:
		http.Error(w, "method not allowed", 405)
	}
}
