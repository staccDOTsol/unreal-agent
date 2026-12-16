// Package screencontroller is a tiny loopback screen-capture service that runs
// on every Mac (local + LAN SSH peers). It serves PNG frames of the main
// display so lanes/remotes never need to shell out per capture.
package screencontroller

import (
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"os/exec"
	"runtime"
	"time"
)

type Info struct {
	OK       bool   `json:"ok"`
	Hostname string `json:"hostname"`
	OS       string `json:"os"`
	Endpoint string `json:"endpoint,omitempty"`
}

func capturePNG() ([]byte, error) {
	if runtime.GOOS != "darwin" {
		return nil, fmt.Errorf("screencontroller: unsupported os %s", runtime.GOOS)
	}
	ctx, cancel := contextWithTimeout(8 * time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, "screencapture", "-x", "-t", "png", "-")
	out, err := cmd.Output()
	if err != nil || len(out) == 0 {
		return nil, fmt.Errorf("screencapture failed: %v", err)
	}
	return out, nil
}

func Serve(listen string) error {
	mux := http.NewServeMux()
	mux.HandleFunc("/health", func(w http.ResponseWriter, r *http.Request) {
		host, _ := exec.Command("hostname").Output()
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(Info{OK: true, Hostname: trimNL(string(host)), OS: runtime.GOOS, Endpoint: listen})
	})
	mux.HandleFunc("/screen.png", func(w http.ResponseWriter, r *http.Request) {
		png, err := capturePNG()
		if err != nil {
			http.Error(w, err.Error(), http.StatusInternalServerError)
			return
		}
		w.Header().Set("Content-Type", "image/png")
		w.Header().Set("Cache-Control", "no-store")
		_, _ = w.Write(png)
	})
	mux.HandleFunc("/info", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		h := map[string]any{"ok": true, "os": runtime.GOOS, "listen": listen, "time": time.Now().Unix()}
		if png, err := capturePNG(); err == nil {
			h["png_bytes"] = len(png)
		}
		_ = json.NewEncoder(w).Encode(h)
	})
	mux.HandleFunc("/", func(w http.ResponseWriter, r *http.Request) { _, _ = io.WriteString(w, "screencontroller\n") })
	return http.ListenAndServe(listen, mux)
}

func trimNL(s string) string {
	for len(s) > 0 && (s[len(s)-1] == '\n' || s[len(s)-1] == '\r') {
		s = s[:len(s)-1]
	}
	return s
}
