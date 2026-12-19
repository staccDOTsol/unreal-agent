// Package cairncfg derives all Cairn runtime files (port, dispatch.yaml, pi
// config) from the single unified ~/.unreal-agent/config.json so the swarm
// needs no hand-maintained side configs.
package cairncfg

import (
	"bytes"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"

	"github.com/unreallabsai/unreal-agent/internal/settings"
)

// dispatchDynamicMarker marks dispatch.yaml files generated from the live
// capability/plan topology; Sync preserves these instead of reverting to the
// static pi-only layout.
const dispatchDynamicMarker = "managed-by: divebar-capabilities"

type Runtime struct {
	StateDir      string
	Port          int
	ServerURL     string
	DispatchPath  string
	PiDir         string
	DBPath        string
	Workers       int
	ServerLog     string
	DispatcherLog string
}

// Sync writes the derived runtime config files for the given settings and
// returns the resolved paths. Safe to call on every startup.
func Sync(home string, cfg settings.Settings) (Runtime, error) {
	stateDir := cfg.CairnStateDir(home)
	logsDir := filepath.Join(settings.Dir(home), "logs")
	piDir := filepath.Join(stateDir, "pi")
	for _, dir := range []string{stateDir, logsDir, piDir} {
		if err := os.MkdirAll(dir, 0o755); err != nil {
			return Runtime{}, err
		}
	}
	rt := Runtime{
		StateDir: stateDir, Port: cfg.Cairn.Port, ServerURL: cfg.CairnServerURL(),
		DispatchPath: filepath.Join(stateDir, "dispatch.yaml"), PiDir: piDir,
		DBPath: cfg.CairnDBPath(home), Workers: cfg.Cairn.Workers,
		ServerLog:     filepath.Join(logsDir, "cairn-server.log"),
		DispatcherLog: filepath.Join(logsDir, "cairn-dispatcher.log"),
	}
	if rt.Workers <= 0 {
		// one logical lane per quadrant per display (physical min + virtual)
		rt.Workers = cfg.Lanes()
	}
	if rt.Workers < 2 {
		rt.Workers = 2
	}
	// derived port file kept in sync for older scripts
	_ = os.WriteFile(filepath.Join(stateDir, "port"), []byte(fmt.Sprintf("%d\n", rt.Port)), 0o644)
	if err := writePiConfig(rt.PiDir, cfg); err != nil {
		return rt, err
	}
	if existing, err := os.ReadFile(rt.DispatchPath); err != nil || !bytes.Contains(existing, []byte(dispatchDynamicMarker)) {
		if err := os.WriteFile(rt.DispatchPath, []byte(dispatchYAML(rt, cfg)), 0o644); err != nil {
			return rt, err
		}
	}
	return rt, nil
}

func writePiConfig(piDir string, cfg settings.Settings) error {
	model := cfg.Model
	if strings.TrimSpace(model) == "" {
		model = "deepseek-flash"
	}
	models := map[string]any{
		"providers": map[string]any{
			"divebar": map[string]any{
				"baseUrl": "http://" + cfg.Listen + "/v1",
				"apiKey":  "sk-divebar",
				"api":     "openai-completions",
				"models": []any{map[string]any{
					"id": model, "name": model + " (divebar gateway)",
					"reasoning": false, "input": []string{"text"},
					"contextWindow": 131072, "maxTokens": 8192,
					"cost": map[string]any{"input": 0, "output": 0, "cacheRead": 0, "cacheWrite": 0},
				}},
			},
		},
	}
	modelsData, _ := json.MarshalIndent(models, "", "  ")
	if err := os.WriteFile(filepath.Join(piDir, "models.json"), append(modelsData, '\n'), 0o644); err != nil {
		return err
	}
	settingsData, _ := json.MarshalIndent(map[string]any{
		"defaultProvider": "divebar", "defaultModel": model,
	}, "", "  ")
	return os.WriteFile(filepath.Join(piDir, "settings.json"), append(settingsData, '\n'), 0o644)
}

func dispatchYAML(rt Runtime, cfg settings.Settings) string {
	return fmt.Sprintf(`server: "%s"

runtime:
  execution: local
  worker_healthcheck: disabled
  max_workers: %d
  max_running_projects: 1
  max_project_workers: %d
  interval: 3
  healthcheck_timeout: 15
  prompt_group: "default"

tasks:
  bootstrap:
    timeout: 180
    conclude_timeout: 60
  reason:
    timeout: 60
  explore:
    timeout: 900
    conclude_timeout: 180

local:
  completed_action: keep

common_env:
  PI_CODING_AGENT_DIR: %q

workers:
  - name: "divebar-pi"
    type: "pi"
    task_types: [bootstrap, reason, explore]
    max_running: %d
    priority: 0
`, rt.ServerURL, rt.Workers, rt.Workers, rt.PiDir, rt.Workers)
}
