package main

import (
	"os"
	"path/filepath"
	"reflect"
	"sync"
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
