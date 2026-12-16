package main

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"github.com/unreallabsai/unreal-agent/internal/remotes"
	"github.com/unreallabsai/unreal-agent/internal/settings"
)

func remoteCommand(home string, args []string, stdout, stderr io.Writer) int {
	cfg, err := settings.Load(home)
	if err != nil {
		fmt.Fprintf(stderr, "divebar: %v\n", err)
		return 1
	}
	sub := "list"
	if len(args) > 0 {
		sub = args[0]
		args = args[1:]
	}
	switch sub {
	case "list", "ls", "probe":
		return remoteList(home, cfg, args, stdout, stderr)
	case "deploy":
		return remoteDeployCommand(home, cfg, args, stdout, stderr)
	case "add":
		if len(args) == 0 {
			fmt.Fprintln(stderr, "usage: divebar remote add <ssh-host> [--user U] [--port N]")
			return 2
		}
		name := args[0]
		info := settings.RemoteConfig{Name: name}
		for i := 1; i < len(args); i++ {
			switch args[i] {
			case "--user":
				if i+1 < len(args) {
					info.User = args[i+1]
					i++
				}
			case "--port":
				if i+1 < len(args) {
					info.Port, _ = strconv.Atoi(args[i+1])
					i++
				}
			}
		}
		target := name
		if info.User != "" && !strings.Contains(target, "@") {
			target = info.User + "@" + target
		}
		device := remotes.Probe(context.Background(), remotes.Candidate{Name: name, Target: target})
		if !device.Online {
			fmt.Fprintf(stderr, "divebar: remote %s unreachable: %s\n", name, device.Error)
			return 1
		}
		info.Screen = device.Screen
		info.Mic = device.Mic
		if device.ModelPort != 0 {
			info.ModelPort = device.ModelPort
		}
		updated := false
		for i := range cfg.Remotes {
			if cfg.Remotes[i].Name == name {
				cfg.Remotes[i] = info
				updated = true
				break
			}
		}
		if !updated {
			cfg.Remotes = append(cfg.Remotes, info)
		}
		if err := settings.Save(home, cfg); err != nil {
			fmt.Fprintf(stderr, "divebar: %v\n", err)
			return 1
		}
		printDevice(stdout, device, true)
		fmt.Fprintf(stdout, "saved remote %s (screen=%v mic=%v)\n", name, info.Screen, info.Mic)
		return 0
	case "remove", "rm":
		if len(args) == 0 {
			return 2
		}
		name := args[0]
		var kept []settings.RemoteConfig
		for _, r := range cfg.Remotes {
			if r.Name != name && r.Host != name {
				kept = append(kept, r)
			}
		}
		cfg.Remotes = kept
		if err := settings.Save(home, cfg); err != nil {
			fmt.Fprintf(stderr, "divebar: %v\n", err)
			return 1
		}
		fmt.Fprintf(stdout, "removed remote %s\n", name)
		return 0
	case "screen":
		if len(args) == 0 {
			fmt.Fprintln(stderr, "usage: divebar remote screen <host> [out.png]")
			return 2
		}
		name := args[0]
		target := remoteTarget(cfg, name)
		png, err := remotes.CaptureScreen(context.Background(), target)
		if err != nil {
			fmt.Fprintf(stderr, "divebar: %v\n", err)
			return 1
		}
		out := filepath.Join(os.TempDir(), "divebar-remote-"+sanitize(name)+".png")
		if len(args) > 1 {
			out = args[1]
		}
		if err := os.WriteFile(out, png, 0o644); err != nil {
			fmt.Fprintf(stderr, "divebar: %v\n", err)
			return 1
		}
		fmt.Fprintf(stdout, "remote screen %s -> %s (%d bytes)\n", target, out, len(png))
		return 0
	case "audio", "listen":
		if len(args) == 0 {
			fmt.Fprintln(stderr, "usage: divebar remote listen <host> [seconds]")
			return 2
		}
		name := args[0]
		target := remoteTarget(cfg, name)
		seconds := 5
		if len(args) > 1 {
			if n, err := strconv.Atoi(args[1]); err == nil && n > 0 && n <= 60 {
				seconds = n
			}
		}
		fmt.Fprintf(stdout, "recording %ds from remote mic %s…\n", seconds, target)
		audio, err := remotes.CaptureAudio(context.Background(), target, seconds)
		if err != nil {
			fmt.Fprintf(stderr, "divebar: %v\n", err)
			return 1
		}
		outPath := filepath.Join(os.TempDir(), "divebar-remote-"+sanitize(name)+".wav")
		if sub == "audio" {
			_ = os.WriteFile(outPath, audio, 0o644)
			fmt.Fprintf(stdout, "saved %s (%d bytes)\n", outPath, len(audio))
			return 0
		}
		// Send the recorded WAV to the lanes daemon: it transcribes locally and runs the swarm.
		response := httpPostAudio("http://"+cfg.LanesListen+"/api/command", audio)
		if response == nil {
			fmt.Fprintln(stderr, "divebar: lanes daemon not reachable; run `divebar go`")
			return 1
		}
		defer response.Body.Close()
		var command struct {
			ID         string `json:"id"`
			Transcript string `json:"transcript"`
		}
		if err := json.NewDecoder(response.Body).Decode(&command); err != nil || command.ID == "" {
			fmt.Fprintf(stderr, "divebar: remote audio rejected (%v)\n", err)
			return 1
		}
		if command.Transcript != "" {
			fmt.Fprintf(stdout, "heard: %s\n", command.Transcript)
		}
		return waitCommand(cfg.LanesListen, command.ID, stdout, stderr)
	case "model", "gpu":
		if len(args) == 0 {
			fmt.Fprintln(stderr, "usage: divebar remote model <host> [model]")
			return 2
		}
		name := args[0]
		model := ""
		if len(args) > 1 {
			model = strings.Join(args[1:], " ")
		}
		target := remoteTarget(cfg, name)
		device := remotes.Probe(context.Background(), remotes.Candidate{Name: name, Target: target})
		if !device.Online {
			fmt.Fprintf(stderr, "divebar: remote %s unreachable: %s\n", target, device.Error)
			return 1
		}
		if device.ModelPort == 0 {
			fmt.Fprintf(stderr, "divebar: %s (%s) has no local model server on :11434/:8080/:8000\n  start `ollama serve` or `llama-server` (or vLLM) on %s, then rerun `divebar remote model %s`\n", name, device.GPU, name, name)
			return 1
		}
		if model == "" && len(device.Models) > 0 {
			model = device.Models[0]
		}
		if model == "" {
			if device.OllamaPort != 0 {
				model = "llama3.2"
			} else {
				model = "local-model"
			}
		}
		localPort := remotes.DefaultLocalPort(device.ModelPort)
		// Find existing remote entry or add one.
		idx := -1
		for i := range cfg.Remotes {
			if cfg.Remotes[i].Name == name || cfg.Remotes[i].Host == name {
				idx = i
				break
			}
		}
		if idx < 0 {
			cfg.Remotes = append(cfg.Remotes, settings.RemoteConfig{Name: name, Screen: device.Screen, Mic: device.Mic})
			idx = len(cfg.Remotes) - 1
		}
		cfg.Remotes[idx].ModelPort = device.ModelPort
		cfg.Remotes[idx].LocalPort = localPort
		cfg.Remotes[idx].Model = model
		routeName := "remote-" + sanitize(name)
		cfg.Provider = routeName
		cfg.Model = model
		if err := settings.Save(home, cfg); err != nil {
			fmt.Fprintf(stderr, "divebar: %v\n", err)
			return 1
		}
		if err := saveRemoteGatewayRoute(home, routeName, fmt.Sprintf("http://127.0.0.1:%d/v1", localPort), model); err != nil {
			fmt.Fprintf(stderr, "divebar: gateway config: %v\n", err)
			return 1
		}
		_ = os.MkdirAll(settings.Dir(home), 0o755)
		selection, _ := json.MarshalIndent(map[string]any{"provider": routeName, "model": model}, "", "  ")
		_ = os.WriteFile(settings.SelectionPath(home), append(selection, '\n'), 0o644)
		if !remotes.LocalPortOpen(localPort) {
			if _, err := remotes.EnsureTunnel(context.Background(), cfg.Remotes[idx]); err != nil {
				fmt.Fprintf(stderr, "divebar: tunnel: %v\n", err)
				return 1
			}
		}
		fmt.Fprintf(stdout, "remote model %s:%s on %s (%s) → tunnel 127.0.0.1:%d → GPU %s\nprovider=%s model=%s\n", name, model, target, device.OS, localPort, firstNonEmpty(device.GPU, device.CPU, "unknown"), routeName, model)
		fmt.Fprintln(stdout, "run `divebar go` to (re)start gateway/lanes with this route")
		return 0
	case "help", "-h", "--help":
		fmt.Fprintln(stdout, `divebar remote — use screens, microphones and GPUs on SSH machines

  divebar remote list                 probe configured + ~/.ssh/config hosts
  divebar remote add <host>           add an SSH host (detects screen/mic/GPU/models)
  divebar remote remove <host>        remove a remote
  divebar remote screen <host> [png]  capture a remote screen to PNG
  divebar remote listen <host> [secs] record remote mic -> whisper STT -> divebar swarm -> answer
  divebar remote audio <host> [secs]  record remote mic to a wav file
  divebar remote model <host> [model] tunnel a remote local-model server into the gateway

Remote screens configured with Screen=true become extra 4-quadrant lane groups on the next divebar go.`)
		return 0
	default:
		fmt.Fprintf(stderr, "divebar: unknown remote command %q\n", sub)
		return 2
	}
}

func firstNonEmpty(values ...string) string {
	for _, value := range values {
		if strings.TrimSpace(value) != "" {
			return value
		}
	}
	return ""
}

func sanitize(value string) string {
	value = strings.ReplaceAll(value, "@", "-")
	value = strings.ReplaceAll(value, ".", "-")
	value = strings.ReplaceAll(value, ":", "-")
	return strings.Trim(value, "-")
}

func remoteTarget(cfg settings.Settings, name string) string {
	for _, remote := range cfg.Remotes {
		if remote.Name == name || remote.Host == name {
			remote.Name = name
			return remote.Target()
		}
	}
	return name
}

func printDevice(w io.Writer, device remotes.Device, verbose bool) {
	status := "offline"
	if device.Online {
		status = "online"
	}
	extras := []string{}
	if device.GPU != "" {
		extras = append(extras, "gpu="+device.GPU)
	} else if device.CPU != "" {
		extras = append(extras, "cpu="+device.CPU)
	}
	if device.Screen {
		if device.ScreenW > 0 {
			extras = append(extras, fmt.Sprintf("screen=%dx%d", device.ScreenW, device.ScreenH))
		} else {
			extras = append(extras, "screen=yes")
		}
	}
	if device.Mic {
		extras = append(extras, "mic="+firstNonEmpty(device.MicTool, "yes"))
	}
	if device.Whisper {
		extras = append(extras, "whisper=yes")
	}
	if device.ModelPort != 0 {
		modelList := strings.Join(device.Models, ",")
		if modelList != "" {
			extras = append(extras, fmt.Sprintf("models@%d=[%s]", device.ModelPort, modelList))
		} else {
			extras = append(extras, fmt.Sprintf("models@%d", device.ModelPort))
		}
	}
	if device.Error != "" {
		extras = append(extras, "error="+device.Error)
	}
	fmt.Fprintf(w, "%-10s %-7s %s\n", device.Name, status, strings.Join(extras, " "))
}

func remoteList(home string, cfg settings.Settings, args []string, stdout, stderr io.Writer) int {
	candidates := remotes.Candidates(home, cfg)
	filter := map[string]bool{}
	for _, arg := range args {
		filter[arg] = true
	}
	type result struct {
		device remotes.Device
	}
	var results []result
	done := make(chan remotes.Device, len(candidates))
	started := 0
	for _, candidate := range candidates {
		if len(filter) > 0 && !filter[candidate.Name] {
			continue
		}
		started++
		go func(c remotes.Candidate) { done <- remotes.Probe(context.Background(), c) }(candidate)
	}
	for i := 0; i < started; i++ {
		results = append(results, result{device: <-done})
	}
	if len(results) == 0 {
		fmt.Fprintln(stdout, "no SSH remotes found (add one with `divebar remote add <host>`)")
		return 0
	}
	for _, item := range results {
		printDevice(stdout, item.device, true)
	}
	return 0
}

func saveRemoteGatewayRoute(home, routeName, baseURL, model string) error {
	path := settings.GatewayConfigPath(home)
	doc := map[string]any{}
	if data, err := os.ReadFile(path); err == nil && len(data) > 0 {
		_ = json.Unmarshal(data, &doc)
	}
	routes, _ := doc["routes"].(map[string]any)
	if routes == nil {
		routes = map[string]any{}
	}
	routes[routeName] = map[string]any{
		"base_url": strings.TrimRight(baseURL, "/"),
		"model":    model,
		"wire":     "chat",
	}
	doc["routes"] = routes
	data, err := json.MarshalIndent(doc, "", "  ")
	if err != nil {
		return err
	}
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		return err
	}
	return os.WriteFile(path, append(data, '\n'), 0o644)
}

func httpPostAudio(url string, audio []byte) *http.Response {
	request, err := http.NewRequest(http.MethodPost, url, strings.NewReader(string(audio)))
	if err != nil {
		return nil
	}
	request.Header.Set("Content-Type", "audio/wav")
	response, err := (&http.Client{Timeout: 120 * time.Second}).Do(request)
	if err != nil {
		return nil
	}
	return response
}

// remoteDeployCommand installs the divebar binary's screencontroller service on
// LAN SSH Macs and verifies it over a short-lived SSH check.
func remoteDeployCommand(home string, cfg settings.Settings, args []string, stdout, stderr io.Writer) int {
	hosts := args
	if len(hosts) == 0 {
		hosts = cfg.Screencontroller.Hosts
	}
	if len(hosts) == 0 {
		for _, rc := range cfg.Remotes {
			if rc.Screen || rc.Name != "" {
				hosts = append(hosts, rc.Name)
			}
		}
	}
	if len(hosts) == 0 {
		fmt.Fprintln(stderr, "divebar: no hosts; usage: divebar remote deploy <ssh-host> [host...]")
		return 2
	}
	exe, err := os.Executable()
	if err != nil {
		fmt.Fprintf(stderr, "divebar: cannot locate self: %v\n", err)
		return 1
	}
	exe, _ = filepath.EvalSymlinks(exe)
	listen := cfg.Screencontroller.Listen
	if strings.TrimSpace(listen) == "" {
		listen = "127.0.0.1:8790"
	}
	okCount := 0
	inkCount := 0
	for _, host := range hosts {
		device := remotes.Probe(context.Background(), remotes.Candidate{Name: host, Target: host})
		if !device.Online {
			fmt.Fprintf(stdout, "%-8s OFFLINE %s\n", host, device.Error)
			continue
		}
		if device.OS != "" && device.OS != "Darwin" {
			fmt.Fprintf(stdout, "%-8s SKIP    screencontroller deploy is macOS-only (os=%s)\n", host, device.OS)
			continue
		}
		// copy binary + start loopback service
		install := "mkdir -p ~/.local/bin && cat > ~/.local/bin/divebar.tmp && chmod +x ~/.local/bin/divebar.tmp && mv ~/.local/bin/divebar.tmp ~/.local/bin/divebar"
		cp := exec.Command("ssh", "-o", "BatchMode=yes", "-o", "ConnectTimeout=5", "-o", "StrictHostKeyChecking=accept-new", host, install)
		cp.Stdin, _ = os.Open(exe)
		var cpErr bytes.Buffer
		cp.Stderr = &cpErr
		if err := cp.Run(); err != nil {
			fmt.Fprintf(stdout, "%-8s FAIL    copy: %v %s\n", host, err, strings.TrimSpace(cpErr.String()))
			continue
		}
		startCmd := fmt.Sprintf("pkill -f 'divebar screencontroller' >/dev/null 2>&1 || true; mkdir -p ~/.unreal-agent/logs; nohup ~/.local/bin/divebar screencontroller --listen %s > ~/.unreal-agent/logs/screencontroller.log 2>&1 < /dev/null & sleep 0.6; curl -s -m 2 http://%s/health || true", listen, listen)
		ctx, cancel := context.WithTimeout(context.Background(), 12*time.Second)
		cmd := exec.CommandContext(ctx, "ssh", "-o", "BatchMode=yes", "-o", "ConnectTimeout=5", "-o", "StrictHostKeyChecking=accept-new", host, startCmd)
		out, err := cmd.CombinedOutput()
		cancel()
		health := strings.TrimSpace(string(out))
		good := err == nil && strings.Contains(health, `"ok":true`)
		if good {
			okCount++
			fmt.Fprintf(stdout, "%-8s OK      screencontroller %s (%s)\n", host, listen, health)
		} else {
			fmt.Fprintf(stdout, "%-8s FAIL    start: %v %s\n", host, err, health)
		}
		// RemoteInk receiver + overlay: where the engine mirrors computer.ink strokes.
		inkStart := "pkill -f 'divebar remoteink' >/dev/null 2>&1 || true; nohup ~/.local/bin/divebar remoteink --listen 127.0.0.1:8791 > ~/.unreal-agent/logs/remoteink.log 2>&1 < /dev/null & for i in 1 2 3 4 5 6; do sleep 0.5; out=$(curl -s -m 2 http://127.0.0.1:8791/health 2>/dev/null) && [ -n \"$out\" ] && { echo \"$out\"; break; }; done"
		inkCtx, inkCancel := context.WithTimeout(context.Background(), 12*time.Second)
		inkCmd := exec.CommandContext(inkCtx, "ssh", "-o", "BatchMode=yes", "-o", "ConnectTimeout=5", "-o", "StrictHostKeyChecking=accept-new", host, inkStart)
		inkOut, inkErr := inkCmd.CombinedOutput()
		inkCancel()
		inkHealth := strings.TrimSpace(string(inkOut))
		if inkErr == nil && strings.Contains(inkHealth, `"ok":true`) {
			inkCount++
			fmt.Fprintf(stdout, "%-8s OK      remoteink 127.0.0.1:8791 (%s)\n", host, inkHealth)
		} else {
			fmt.Fprintf(stdout, "%-8s WARN    remoteink start: %v %s\n", host, inkErr, inkHealth)
		}
		// persist configuration on success/failure of probe
		updateRemoteConfig(&cfg, host, good)
	}
	// remember deployed hosts under screencontroller.hosts + remotes list
	for _, host := range hosts {
		found := false
		for _, h := range cfg.Screencontroller.Hosts {
			if h == host {
				found = true
				break
			}
		}
		if !found {
			cfg.Screencontroller.Hosts = append(cfg.Screencontroller.Hosts, host)
		}
	}
	if err := settings.Save(home, cfg); err != nil {
		fmt.Fprintf(stderr, "divebar: save config: %v\n", err)
		return 1
	}
	fmt.Fprintf(stdout, "deployed %d/%d screencontrollers, %d/%d remoteink overlays\n", okCount, len(hosts), inkCount, len(hosts))
	if okCount == 0 {
		return 1
	}
	return 0
}

func updateRemoteConfig(cfg *settings.Settings, name string, screen bool) {
	for i := range cfg.Remotes {
		if cfg.Remotes[i].Name == name {
			if screen {
				cfg.Remotes[i].Screen = true
			}
			return
		}
	}
	info := settings.RemoteConfig{Name: name}
	if device := remotes.Probe(context.Background(), remotes.Candidate{Name: name, Target: name}); device.Online {
		info.Screen = screen || device.Screen
		info.Mic = device.Mic
		info.ModelPort = device.ModelPort
	}
	cfg.Remotes = append(cfg.Remotes, info)
}
