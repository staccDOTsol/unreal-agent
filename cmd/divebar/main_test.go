package main

import (
	"bytes"
	"strings"
	"testing"

	"github.com/unreallabsai/unreal-agent/internal/settings"
)

func TestConfigSetCoverageKeys(t *testing.T) {
	home := t.TempDir()
	var out, errOut bytes.Buffer
	for _, kv := range [][2]string{
		{"whisper_model", "/tmp/model.bin"},
		{"skydive_log", "/tmp/e.log"},
		{"skydive_dc_log", "/tmp/dc.log"},
		{"skydive_binary", "/tmp/skyengine"},
		{"skydive_restart", "/tmp/restart.sh"},
		{"inference_mode", "remote"},
	} {
		out.Reset()
		errOut.Reset()
		if code := configCommand(home, []string{"set", kv[0], kv[1]}, &out, &errOut); code != 0 {
			t.Fatalf("config set %s: code=%d stderr=%s", kv[0], code, errOut.String())
		}
	}
	cfg, err := settings.Load(home)
	if err != nil {
		t.Fatal(err)
	}
	if cfg.WhisperModel != "/tmp/model.bin" || cfg.Skydive.Log != "/tmp/e.log" || cfg.Skydive.DCLog != "/tmp/dc.log" ||
		cfg.Skydive.Binary != "/tmp/skyengine" || cfg.Skydive.Restart != "/tmp/restart.sh" || cfg.InferenceMode != "remote" {
		t.Fatalf("saved config mismatch: %+v", cfg)
	}
	errOut.Reset()
	if code := configCommand(home, []string{"set", "inference_mode", "bogus"}, &out, &errOut); code == 0 || !strings.Contains(errOut.String(), "local or remote") {
		t.Fatalf("invalid inference_mode accepted: code=%d stderr=%q", code, errOut.String())
	}
}
