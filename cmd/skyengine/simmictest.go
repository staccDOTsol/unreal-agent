package main

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"net/http"
	"os"
	"os/exec"
	"strings"
	"time"
)

// handleSimMic injects synthesized speech directly into the microphone packet
// queue, paced like 20ms RTP Opus packets. It exists for end-to-end barge-in
// verification without a second physical speaker near the Mac.
func handleSimMic(w http.ResponseWriter, r *http.Request) {
	var req struct {
		Text      string `json:"text"`
		WavBase64 string `json:"wav_base64"`
	}
	if json.NewDecoder(r.Body).Decode(&req) != nil {
		http.Error(w, "bad json", 400)
		return
	}
	var wav []byte
	if req.WavBase64 != "" {
		b, err := base64.StdEncoding.DecodeString(req.WavBase64)
		if err != nil {
			http.Error(w, "bad wav_base64", 400)
			return
		}
		wav = b
	} else if req.Text != "" {
		b, err := mlxTTSWav(req.Text)
		if err != nil {
			http.Error(w, "synth: "+err.Error(), 500)
			return
		}
		wav = b
	} else {
		http.Error(w, "text or wav_base64 required", 400)
		return
	}
	dir, err := os.MkdirTemp("", "sky-simmictest-")
	if err != nil {
		http.Error(w, err.Error(), 500)
		return
	}
	defer os.RemoveAll(dir)
	wavPath := dir + "/in.wav"
	oggPath := dir + "/in.opus"
	if err := os.WriteFile(wavPath, wav, 0o600); err != nil {
		http.Error(w, err.Error(), 500)
		return
	}
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, "ffmpeg", "-y", "-loglevel", "error", "-i", wavPath, "-ar", "48000", "-ac", "2", "-c:a", "libopus", "-b:a", "32k", "-frame_duration", "20", "-f", "ogg", oggPath)
	if out, err := cmd.CombinedOutput(); err != nil {
		http.Error(w, fmt.Sprintf("ffmpeg: %v %s", err, string(out)), 500)
		return
	}
	data, err := os.ReadFile(oggPath)
	if err != nil {
		http.Error(w, err.Error(), 500)
		return
	}
	var pkts [][]byte
	for _, p := range parseOggPackets(data) {
		if len(p) == 0 || strings.HasPrefix(string(p), "OpusHead") || strings.HasPrefix(string(p), "OpusTags") {
			continue
		}
		pkts = append(pkts, append([]byte(nil), p...))
	}
	logf(`{"sim_mic_packets":%d,"text":%q}`, len(pkts), req.Text)
	go func() {
		for _, p := range pkts {
			time.Sleep(20 * time.Millisecond)
			micMu.Lock()
			micPackets = append(micPackets, p)
			if len(micPackets) > 300 {
				micPackets = micPackets[len(micPackets)-300:]
			}
			if speechOn && len(speechPackets) < 700 {
				speechPackets = append(speechPackets, p)
			}
			micMu.Unlock()
		}
	}()
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(map[string]any{"ok": true, "packets": len(pkts)})
}
