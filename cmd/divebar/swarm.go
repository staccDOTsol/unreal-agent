package main

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"time"

	"github.com/unreallabsai/unreal-agent/internal/cairncfg"
	"github.com/unreallabsai/unreal-agent/internal/settings"
)

// swarmCommand starts Cairn (the vendored state-space search engine) in local
// mode with pi workers pointed at the local divebar gateway, then opens a
// project for the goal. Cairn's fact/intent/hint graph is the swarm brain:
// workers run an OODA loop over the shared blackboard instead of a single
// broadcast prompt.
func swarmCommand(home string, args []string, stdout, stderr io.Writer) int {
	goal := strings.TrimSpace(strings.Join(args, " "))
	if goal == "" {
		fmt.Fprintln(stderr, "usage: divebar swarm <goal>")
		return 2
	}
	config, err := settings.LoadOrMigrate(home)
	if err != nil {
		fmt.Fprintf(stderr, "divebar: %v\n", err)
		return 1
	}
	cairnDir := config.ResolveCairnDir(home)
	if cairnDir == "" {
		fmt.Fprintln(stderr, "divebar: Cairn source not found (set DIVEBAR_CAIRN_DIR or cairn.dir in config.json)")
		return 1
	}
	uv, err := exec.LookPath("uv")
	if err != nil {
		fmt.Fprintln(stderr, "divebar: uv not found (brew install uv)")
		return 1
	}
	gatewayURL := "http://" + config.Listen + "/v1"
	if !healthy(gatewayURL + "/health") {
		if code := spawnSelf(home, "gateway", filepath.Join(settings.Dir(home), "logs", "gateway.log"), stdout, stderr); code != 0 {
			return code
		}
		waitHealthy(gatewayURL+"/health", 6*time.Second)
	}
	rt, err := cairncfg.Sync(home, config)
	if err != nil {
		fmt.Fprintf(stderr, "divebar: cairn config: %v\n", err)
		return 1
	}
	serverURL := rt.ServerURL
	if !healthy(serverURL + "/projects") {
		if code := spawnDetached([]string{uv, "run", "--project", cairnDir, "cairn", "serve", "--host", "127.0.0.1", "--port", fmt.Sprint(rt.Port), "--db-path", rt.DBPath, "--no-access-log"},
			rt.ServerLog, filepath.Join(rt.StateDir, "server.pid"), stdout, stderr); code != 0 {
			return code
		}
		if !waitHealthy(serverURL+"/projects", 20*time.Second) {
			fmt.Fprintln(stderr, "divebar: cairn server did not become healthy; see "+rt.ServerLog)
			return 1
		}
	}
	if !cairnDispatcherRunning(home) {
		logFile, _ := os.OpenFile(rt.DispatcherLog, os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o644)
		if logFile != nil {
			logFile.Close()
		}
		if code := spawnDetached([]string{uv, "run", "--project", cairnDir, "cairn", "dispatch", "--config", rt.DispatchPath},
			rt.DispatcherLog, filepath.Join(rt.StateDir, "dispatcher.pid"), stdout, stderr); code != 0 {
			return code
		}
	}
	title := goal
	if r := []rune(title); len(r) > 60 {
		title = string(r[:60])
	}
	payload, _ := json.Marshal(map[string]any{
		"title": title, "origin": "Local Mac controlled by divebar lanes and local tools", "goal": goal, "bootstrap_enabled": true,
	})
	response, err := (&http.Client{Timeout: 10 * time.Second}).Post(serverURL+"/projects", "application/json", bytes.NewReader(payload))
	var projectID string
	if err == nil && response != nil {
		defer response.Body.Close()
		var created struct {
			ID      string `json:"id"`
			Project struct {
				ID string `json:"id"`
			} `json:"project"`
		}
		if json.NewDecoder(response.Body).Decode(&created) == nil {
			projectID = created.ID
			if projectID == "" {
				projectID = created.Project.ID
			}
		}
		if response.StatusCode >= 300 && projectID == "" {
			body, _ := io.ReadAll(io.LimitReader(response.Body, 2048))
			fmt.Fprintf(stderr, "divebar: cairn rejected project: %s\n", strings.TrimSpace(string(body)))
		}
	}
	fmt.Fprintf(stdout, "cairn server   %s/\n", serverURL)
	if projectID != "" {
		fmt.Fprintf(stdout, "project        %s/#/projects/%s\n", serverURL, projectID)
	}
	fmt.Fprintf(stdout, "workers        pi (%d lanes = %d quadrants x %d displays) -> %s model=%s\n", rt.Workers, config.Quadrants, config.Displays(), gatewayURL, config.Model)
	fmt.Fprintf(stdout, "logs           %s, %s\n", rt.ServerLog, rt.DispatcherLog)
	return 0
}

func findCairnDir(home string) string {
	cfg, _ := settings.Load(home)
	return cfg.ResolveCairnDir(home)
}

func spawnDetached(argv []string, logPath, pidPath string, stdout, stderr io.Writer) int {
	file, err := os.OpenFile(logPath, os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o644)
	if err != nil {
		fmt.Fprintf(stderr, "divebar: log: %v\n", err)
		return 1
	}
	defer file.Close()
	cmd := exec.Command(argv[0], argv[1:]...)
	cmd.Stdout = file
	cmd.Stderr = file
	detach(cmd)
	if err := cmd.Start(); err != nil {
		fmt.Fprintf(stderr, "divebar: start %s: %v\n", argv[0], err)
		return 1
	}
	if pidPath != "" {
		_ = os.WriteFile(pidPath, []byte(fmt.Sprintf("%d\n", cmd.Process.Pid)), 0o644)
	}
	fmt.Fprintf(stdout, "started %s (pid %d, log %s)\n", filepath.Base(argv[4]), cmd.Process.Pid, logPath)
	return 0
}

func cairnDispatcherRunning(home string) bool {
	pidPath := filepath.Join(settings.Dir(home), "cairn", "dispatcher.pid")
	if data, err := os.ReadFile(pidPath); err == nil {
		var pid int
		if _, err := fmt.Sscan(strings.TrimSpace(string(data)), &pid); err == nil && pid > 0 {
			if processAlive(pid) {
				return true
			}
		}
	}
	return false
}
